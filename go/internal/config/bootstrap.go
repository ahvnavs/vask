package config

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/llm"
)

type starterCommandSpec struct {
	Filename string
	Content  string
}

var starterCommands = []starterCommandSpec{
	{
		Filename: "review.md",
		Content: `---
description: Review code for correctness, edge cases, and security invariants
mode: plan
---
Review the requested files or recent workspace changes thoroughly in read-only mode.
Report concrete findings ordered by severity (High, Medium, Low), citing exact file paths and line numbers, and suggest minimal fixes.

Focus / target:
{{input}}
`,
	},
	{
		Filename: "fix.md",
		Content: `---
description: Diagnose an error or failing test and apply a minimal verified fix
mode: code
---
Diagnose the issue described below, inspect the relevant files, apply a minimal root-cause fix using fs_patch, and run the relevant verification tests to confirm it passes.

Issue details:
{{input}}
`,
	},
	{
		Filename: "test.md",
		Content: `---
description: Write or run focused tests and report exact pass/fail results
mode: code
---
Inspect the target package or changes, add or update focused tests covering both happy paths and failure cases, run the test suite inside the sandbox, and report exact commands and outcomes.

Target:
{{input}}
`,
	},
	{
		Filename: "commit.md",
		Content: `---
description: Inspect git diff and draft a concise conventional commit message
mode: ask
---
Inspect the current workspace changes (or provided diff) and produce a concise, accurate Conventional Commit message (type(scope): summary plus brief bullet points when helpful).

Context:
{{input}}
`,
	},
	{
		Filename: "explain.md",
		Content: `---
description: Explain architecture, symbol flow, and key files concisely
mode: ask
---
Inspect the referenced files or codebase area and explain how the components fit together, referencing exact file paths and symbol names.

Question / area:
{{input}}
`,
	},
}

// SeedStarterCommands seeds reusable slash commands (/review, /fix, /test, /commit, /explain)
// into <configDir>/commands/ on first run without ever overwriting user edits or recreating
// commands after initial seeding.
func SeedStarterCommands(configDir string) (int, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	cmdDir := filepath.Join(configDir, "commands")
	markerPath := filepath.Join(cmdDir, ".starter_seeded")
	if _, err := os.Stat(markerPath); err == nil {
		return 0, nil
	}
	if err := os.MkdirAll(cmdDir, 0o700); err != nil {
		return 0, fmt.Errorf("create commands dir: %w", err)
	}

	seeded := 0
	for _, spec := range starterCommands {
		target := filepath.Join(cmdDir, spec.Filename)
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return seeded, fmt.Errorf("seed %s: %w", spec.Filename, err)
		}
		_, werr := f.WriteString(spec.Content)
		cerr := f.Close()
		if werr != nil {
			_ = os.Remove(target)
			return seeded, fmt.Errorf("write %s: %w", spec.Filename, werr)
		}
		if cerr != nil {
			return seeded, fmt.Errorf("close %s: %w", spec.Filename, cerr)
		}
		seeded++
	}

	// Leave existing markers intact, including one created by another process.
	marker, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return seeded, nil
	}
	if err != nil {
		return seeded, fmt.Errorf("mark starter commands seeded: %w", err)
	}
	return seeded, marker.Close()
}

// DetectedProvider describes an auto-detected cloud environment key or local inference engine.
type DetectedProvider struct {
	Profile string
	Model   string
	BaseURL string
	EnvVar  string
	Source  string // "env" | "local"
}

// BootstrapResult reports what first-run initialization performed.
type BootstrapResult struct {
	ConfigExists   bool
	Bootstrapped   bool
	ConfigPath     string
	CommandsSeeded int
	Detected       DetectedProvider
}

var envDetectionOrder = []struct {
	EnvVar string
	Preset string
}{
	{EnvVar: "GEMINI_API_KEY", Preset: "gemini"},
	{EnvVar: "ANTHROPIC_API_KEY", Preset: "anthropic"},
	{EnvVar: "GROQ_API_KEY", Preset: "groq"},
	{EnvVar: "OPENROUTER_API_KEY", Preset: "openrouter"},
	{EnvVar: "OPENAI_API_KEY", Preset: "openai"},
	{EnvVar: "DEEPSEEK_API_KEY", Preset: "deepseek"},
	{EnvVar: "MISTRAL_API_KEY", Preset: "mistral"},
	{EnvVar: "TOGETHER_API_KEY", Preset: "together"},
	{EnvVar: "FIREWORKS_API_KEY", Preset: "fireworks"},
}

var localDetectionOrder = []string{"ollama", "lmstudio", "llamacpp", "vllm"}

// HasAnyProviderEnvVar reports whether any supported provider API key environment variable is set.
func HasAnyProviderEnvVar() bool {
	for _, spec := range envDetectionOrder {
		if strings.TrimSpace(os.Getenv(spec.EnvVar)) != "" {
			return true
		}
	}
	return false
}

// AutoDetectProvider checks standard provider API key environment variables first,
// then probes healthy local inference engines (ollama, lmstudio, llamacpp, vllm).
func AutoDetectProvider(ctx context.Context, ollamaBaseURL string, probeClient *http.Client) (DetectedProvider, bool) {
	for _, spec := range envDetectionOrder {
		if strings.TrimSpace(os.Getenv(spec.EnvVar)) != "" {
			if preset, ok := llm.LookupPreset(spec.Preset); ok {
				return DetectedProvider{
					Profile: preset.Name,
					Model:   preset.DefaultModel,
					BaseURL: preset.BaseURL,
					EnvVar:  spec.EnvVar,
					Source:  "env",
				}, true
			}
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	engines := llm.DiscoverLocalEngines(probeCtx, ollamaBaseURL, probeClient)
	byName := make(map[string]llm.LocalEngineStatus, len(engines))
	for _, e := range engines {
		byName[e.Name] = e
	}

	for _, name := range localDetectionOrder {
		eng, ok := byName[name]
		if !ok || !eng.Reachable || len(eng.Models) == 0 {
			continue
		}
		preset, _ := llm.LookupPreset(name)
		model := preset.DefaultModel
		if name == "ollama" {
			if len(eng.OllamaModels) > 0 {
				if sel := llm.SelectFallbackOllamaModel(eng.OllamaModels, model); sel != "" {
					model = sel
				}
			}
		} else if len(eng.Models) > 0 && strings.TrimSpace(eng.Models[0]) != "" {
			model = strings.TrimSpace(eng.Models[0])
		}
		if model == "" {
			model = "default"
		}
		return DetectedProvider{
			Profile: name,
			Model:   model,
			BaseURL: eng.BaseURL,
			Source:  "local",
		}, true
	}

	return DetectedProvider{}, false
}

// BootstrapFirstRun seeds starter slash commands and, when <configDir>/vask.toml does not
// exist yet, auto-detects an active environment key or healthy local inference engine to
// generate sensible defaults (tool_scope = "core_tools_first", approval_mode = "ask").
func BootstrapFirstRun(ctx context.Context, configDir, ollamaBaseURL string, probeClient *http.Client) (BootstrapResult, error) {
	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	seeded, err := SeedStarterCommands(configDir)
	if err != nil {
		return BootstrapResult{}, err
	}

	tomlPath := filepath.Join(configDir, "vask.toml")
	if _, statErr := os.Stat(tomlPath); statErr == nil {
		return BootstrapResult{
			ConfigExists:   true,
			ConfigPath:     tomlPath,
			CommandsSeeded: seeded,
		}, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return BootstrapResult{}, fmt.Errorf("stat %s: %w", tomlPath, statErr)
	}

	detected, found := AutoDetectProvider(ctx, ollamaBaseURL, probeClient)
	if !found {
		return BootstrapResult{
			ConfigExists:   false,
			Bootstrapped:   false,
			ConfigPath:     tomlPath,
			CommandsSeeded: seeded,
		}, nil
	}

	writtenPath, err := SaveInitConfig(configDir, InitConfigParams{
		Profile:      detected.Profile,
		Model:        detected.Model,
		BaseURL:      detected.BaseURL,
		ApprovalMode: DefaultApprovalMode,
	})
	if err != nil {
		return BootstrapResult{}, err
	}

	return BootstrapResult{
		ConfigExists:   true,
		Bootstrapped:   true,
		ConfigPath:     writtenPath,
		CommandsSeeded: seeded,
		Detected:       detected,
	}, nil
}
