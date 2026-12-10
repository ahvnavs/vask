package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vask-ai/vask/internal/llm"
)

// InitConfigParams configures writing or updating <configDir>/vask.toml from `vask init`.
type InitConfigParams struct {
	Profile      string
	Model        string
	BaseURL      string
	ApprovalMode string
}

// SaveInitConfig writes or updates <configDir>/vask.toml atomically while preserving
// existing MCP server entries and unrelated profile sections.
func SaveInitConfig(configDir string, params InitConfigParams) (string, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	profile := strings.TrimSpace(params.Profile)
	if profile == "" {
		return "", errors.New("profile must not be empty")
	}
	if preset, ok := llm.LookupPreset(profile); ok {
		profile = preset.Name
	}

	approval, ok := normalizeApproval(params.ApprovalMode)
	if !ok {
		return "", fmt.Errorf("invalid approval_mode %q (expected ask or auto)", params.ApprovalMode)
	}

	model := strings.TrimSpace(params.Model)
	baseURL := strings.TrimRight(strings.TrimSpace(params.BaseURL), "/")

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return "", fmt.Errorf("create config dir: %w", err)
	}

	tomlPath := filepath.Join(configDir, "vask.toml")
	var existing string
	perm := os.FileMode(0o600)
	if info, err := os.Stat(tomlPath); err == nil {
		perm = info.Mode().Perm()
		if perm == 0 {
			perm = 0o600
		}
		rawBytes, rerr := os.ReadFile(tomlPath)
		if rerr != nil {
			return "", fmt.Errorf("read %s: %w", tomlPath, rerr)
		}
		if _, perr := validateUserTOMLBytes(rawBytes); perr != nil {
			return "", fmt.Errorf("parse existing %s: %w", tomlPath, perr)
		}
		existing = string(rawBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", tomlPath, err)
	}

	updated := updateInitTOML(existing, profile, model, baseURL, approval)
	if _, err := validateUserTOMLBytes([]byte(updated)); err != nil {
		return "", fmt.Errorf("generated invalid config for %s: %w", tomlPath, err)
	}

	if err := writeFileAtomic(tomlPath, []byte(updated), perm); err != nil {
		return "", err
	}
	return tomlPath, nil
}

func updateInitTOML(existing, profile, model, baseURL, approval string) string {
	norm := strings.ReplaceAll(existing, "\r\n", "\n")
	sections := scanTOMLSections(norm)

	headerEnd := len(norm)
	if len(sections) > 0 {
		headerEnd = sections[0].start
	}
	topPart := norm[:headerEnd]
	restPart := norm[headerEnd:]

	topPart = upsertTopLevelKey(topPart, "provider", strconv.Quote(profile))
	if model != "" {
		topPart = upsertTopLevelKey(topPart, "model", strconv.Quote(model))
	}
	topPart = upsertTopLevelKey(topPart, "approval_mode", strconv.Quote(approval))
	if strings.TrimSpace(norm) == "" {
		topPart = upsertTopLevelKey(topPart, "tool_scope", strconv.Quote(DefaultToolScope))
		topPart = upsertTopLevelKey(topPart, "expose_mcp_tools", strconv.Quote(DefaultExposeMCPTools))
	}
	if profile == "ollama" && baseURL != "" {
		topPart = upsertTopLevelKey(topPart, "ollama_base_url", strconv.Quote(llm.NormalizeOllamaBaseURL(baseURL)))
	}
	if !strings.HasSuffix(topPart, "\n") {
		topPart += "\n"
	}

	combined := topPart
	if strings.TrimSpace(restPart) != "" {
		if !strings.HasSuffix(combined, "\n\n") {
			combined = strings.TrimRight(combined, "\n") + "\n\n"
		}
		combined += strings.TrimLeft(restPart, "\n")
	}

	// Write an explicit [profiles.<profile>] block when custom base_url is set or
	// when configuring a named preset so users can inspect/edit it directly.
	preset, isPreset := llm.LookupPreset(profile)
	if baseURL != "" || isPreset {
		effBaseURL := baseURL
		if effBaseURL == "" && isPreset {
			effBaseURL = preset.BaseURL
		}
		effProvider := string(llm.ProviderOpenAICompat)
		effSecretKey := ""
		effEnvVar := ""
		requireKey := false
		if isPreset {
			effProvider = string(preset.Kind)
			effSecretKey = preset.SecretKey
			effEnvVar = preset.EnvVar
			requireKey = preset.RequireAPIKey
			if model == "" {
				model = preset.DefaultModel
			}
		}
		block := renderProfileTOML(profile, ProfileConfig{
			Provider:      effProvider,
			Model:         model,
			BaseURL:       effBaseURL,
			SecretKey:     effSecretKey,
			EnvVar:        effEnvVar,
			RequireAPIKey: requireKey,
		})
		combined = upsertProfileBlockInTOML(combined, profile, block)
	}

	if !strings.HasSuffix(combined, "\n") {
		combined += "\n"
	}
	return combined
}

func upsertTopLevelKey(src, key, valueExpr string) string {
	lines := strings.Split(strings.TrimRight(src, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	targetLine := key + " = " + valueExpr
	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == key {
			if !replaced {
				lines[i] = targetLine
				replaced = true
			} else {
				lines[i] = ""
			}
		}
	}
	if !replaced {
		lines = append(lines, targetLine)
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if l != "" || len(out) == 0 || out[len(out)-1] != "" {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func renderProfileTOML(name string, p ProfileConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[profiles.%s]\n", formatTOMLKey(name))
	if p.Provider != "" {
		b.WriteString("provider = " + strconv.Quote(p.Provider) + "\n")
	}
	if p.Model != "" {
		b.WriteString("model = " + strconv.Quote(p.Model) + "\n")
	}
	if p.BaseURL != "" {
		b.WriteString("base_url = " + strconv.Quote(p.BaseURL) + "\n")
	}
	if p.SecretKey != "" {
		b.WriteString("secret_key = " + strconv.Quote(p.SecretKey) + "\n")
	}
	if p.EnvVar != "" {
		b.WriteString("env_var = " + strconv.Quote(p.EnvVar) + "\n")
	}
	if p.RequireAPIKey {
		b.WriteString("require_api_key = true\n")
	}
	return b.String()
}

func upsertProfileBlockInTOML(existing, profileName, block string) string {
	norm := strings.ReplaceAll(existing, "\r\n", "\n")
	sections := scanTOMLSections(norm)
	var matches []tomlSection
	for _, sec := range sections {
		if !sec.isArray && len(sec.keys) >= 2 && sec.keys[0] == "profiles" && sec.keys[1] == profileName {
			matches = append(matches, sec)
		}
	}
	if len(matches) == 0 {
		trimmed := strings.TrimRight(norm, "\n")
		if trimmed == "" {
			return block
		}
		return trimmed + "\n\n" + block
	}
	var b strings.Builder
	cursor := 0
	replaced := false
	for _, m := range matches {
		if m.start > cursor {
			b.WriteString(norm[cursor:m.start])
		}
		if !replaced {
			b.WriteString(block)
			if m.end < len(norm) && !strings.HasSuffix(block, "\n\n") {
				b.WriteByte('\n')
			}
			replaced = true
		}
		cursor = m.end
	}
	if cursor < len(norm) {
		b.WriteString(norm[cursor:])
	}
	return b.String()
}

func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, ".vask.toml.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("replace %s: %w", targetPath, err)
	}
	cleanup = false
	return nil
}
