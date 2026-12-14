package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/vask-ai/vask/internal/llm"
)

const (
	DefaultProvider          = "coding"
	DefaultOllamaBaseURL     = "http://127.0.0.1:11434"
	DefaultGeminiBaseURL     = "https://generativelanguage.googleapis.com"
	DefaultApprovalMode      = "ask"
	DefaultToolScope         = "core_tools_first"
	ToolScopeCoreToolsFirst  = "core_tools_first"
	ToolScopeCore            = "core"
	ToolScopeAll             = "all"
	DefaultExposeMCPTools    = "auto"
	ExposeMCPAuto            = "auto"
	ExposeMCPAlways          = "always"
	ExposeMCPNever           = "never"
	DefaultAutoCompactTokens = int64(24000)
	DefaultAgentsMDMaxBytes  = 32 * 1024
)

// ProfileConfig represents a named provider profile in vask.toml.
type ProfileConfig struct {
	Provider      string `toml:"provider"`
	Model         string `toml:"model"`
	BaseURL       string `toml:"base_url"`
	SecretKey     string `toml:"secret_key"`
	EnvVar        string `toml:"env_var"`
	LocalOnly     bool   `toml:"local_only"`
	RequireAPIKey bool   `toml:"require_api_key"`

	modelDefined bool
}

// SandboxConfig holds optional sandbox configuration from vask.toml.
type SandboxConfig struct {
	AllowReadPaths []string `toml:"allow_read_paths"`
}

// Config holds merged configuration from built-in defaults, ~/.config/vask/vask.toml,
// workspace .vask.toml, environment variables, and CLI flags.
type Config struct {
	Terminal          Terminal
	Provider          string
	Model             string
	Mode              string
	ApprovalMode      string
	ToolScope         string
	ExposeMCPTools    string
	OllamaBaseURL     string
	OpenAIBaseURL     string
	GeminiBaseURL     string
	AutoCompactTokens int64
	AgentsMDMaxBytes  int
	WebAddr           string
	WebAllowRemote    bool
	Profiles          map[string]ProfileConfig
	MCPServers        map[string]MCPServerConfig
	MCPWarnings       []string
	Hooks             HooksConfig
	HookWarnings      []string
	Sandbox           SandboxConfig

	ExplicitProvider bool
	ExplicitModel    bool
	ExplicitMode     bool
	ExplicitApproval bool
}

// SanitizeAllowReadPaths filters out sensitive directories (~/.ssh, ~/.aws, ~/.gnupg, ~/.config/vask, or $HOME itself).
func SanitizeAllowReadPaths(paths []string) []string {
	home, _ := os.UserHomeDir()
	home = filepath.Clean(home)
	var out []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "~/") && home != "" {
			p = filepath.Join(home, p[2:])
		}
		clean := filepath.Clean(p)
		if home != "" {
			if clean == home {
				continue
			}
			blocked := false
			for _, sens := range []string{".ssh", ".aws", ".gnupg", filepath.Join(".config", "vask")} {
				sp := filepath.Join(home, sens)
				if clean == sp || strings.HasPrefix(clean, sp+string(filepath.Separator)) {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}
		out = append(out, clean)
	}
	return out
}

// CLIOverrides captures explicit CLI flags that take highest precedence.
type CLIOverrides struct {
	Provider    string
	HasProvider bool

	Model    string
	HasModel bool

	Mode    string
	HasMode bool

	ApprovalMode    string
	HasApprovalMode bool

	ToolScope    string
	HasToolScope bool

	OllamaBaseURL    string
	HasOllamaBaseURL bool

	OpenAIBaseURL    string
	HasOpenAIBaseURL bool

	GeminiBaseURL    string
	HasGeminiBaseURL bool

	WebAddr    string
	HasWebAddr bool

	WebAllowRemote    bool
	HasWebAllowRemote bool
}

// DefaultConfigDir returns the default user configuration directory ($XDG_CONFIG_HOME/vask or ~/.config/vask).
func DefaultConfigDir() string {
	if cfg := os.Getenv("XDG_CONFIG_HOME"); cfg != "" {
		return filepath.Join(cfg, "vask")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "vask")
}

// DefaultConfig returns the built-in default configuration.
func DefaultConfig() Config {
	profiles := map[string]ProfileConfig{
		"coding": {
			Provider:  string(llm.ProviderOpenAICompat),
			Model:     "qwen2.5-coder:32b",
			SecretKey: "OPENAI_API_KEY",
			EnvVar:    "OPENAI_API_KEY",
		},
		"fast": {
			Provider:      string(llm.ProviderGemini),
			Model:         "gemini-3.8-flash",
			SecretKey:     "GEMINI_API_KEY",
			EnvVar:        "GEMINI_API_KEY",
			RequireAPIKey: true,
		},
		"reasoning": {
			Provider:      string(llm.ProviderGemini),
			Model:         "gemini-3.8-pro",
			SecretKey:     "GEMINI_API_KEY",
			EnvVar:        "GEMINI_API_KEY",
			RequireAPIKey: true,
		},
		"local-only": {
			Provider:  string(llm.ProviderOpenAICompat),
			Model:     "qwen2.5-coder:32b",
			LocalOnly: true,
		},
	}
	for _, preset := range llm.BuiltinPresets() {
		profiles[preset.Name] = ProfileConfig{
			Provider:      string(preset.Kind),
			Model:         preset.DefaultModel,
			BaseURL:       preset.BaseURL,
			SecretKey:     preset.SecretKey,
			EnvVar:        preset.EnvVar,
			RequireAPIKey: preset.RequireAPIKey,
		}
	}
	return Config{
		Provider:          DefaultProvider,
		Mode:              ModeCode,
		ApprovalMode:      DefaultApprovalMode,
		ToolScope:         DefaultToolScope,
		ExposeMCPTools:    DefaultExposeMCPTools,
		OllamaBaseURL:     DefaultOllamaBaseURL,
		GeminiBaseURL:     DefaultGeminiBaseURL,
		AutoCompactTokens: DefaultAutoCompactTokens,
		AgentsMDMaxBytes:  DefaultAgentsMDMaxBytes,
		MCPServers:        make(map[string]MCPServerConfig),
		Profiles:          profiles,
	}
}

type rawTOMLConfig struct {
	TUI                        Terminal                 `toml:"tui"`
	Theme                      struct{ Accent string }  `toml:"theme"`
	Provider                   string                   `toml:"provider"`
	DefaultProvider            string                   `toml:"default_provider"`
	Model                      string                   `toml:"model"`
	DefaultModel               string                   `toml:"default_model"`
	Mode                       string                   `toml:"mode"`
	ApprovalMode               string                   `toml:"approval_mode"`
	Approval                   string                   `toml:"approval"`
	ToolScope                  string                   `toml:"tool_scope"`
	ExposeMCPTools             any                      `toml:"expose_mcp_tools"`
	LazyMCP                    *bool                    `toml:"lazy_mcp"`
	OllamaBaseURL              string                   `toml:"ollama_base_url"`
	OpenAIBaseURL              string                   `toml:"openai_base_url"`
	GeminiBaseURL              string                   `toml:"gemini_base_url"`
	AutoCompactTokens          int64                    `toml:"auto_compact_tokens"`
	AutoCompactThresholdTokens int64                    `toml:"auto_compact_threshold_tokens"`
	AgentsMDMaxBytes           int                      `toml:"agents_md_max_bytes"`
	WebAddr                    string                   `toml:"web_addr"`
	WebAllowRemote             bool                     `toml:"web_allow_remote"`
	Profiles                   map[string]ProfileConfig `toml:"profiles"`
	Sandbox                    SandboxConfig            `toml:"sandbox"`
	MCPServers                 []rawMCPServerConfig     `toml:"mcp_servers"`
	MCP                        rawMCPBlock              `toml:"mcp"`
	Hooks                      rawHooksBlock            `toml:"hooks"`
	PostPatch                  []rawPostPatchHook       `toml:"post_patch"`
}

// Load resolves configuration with precedence:
// CLI flags > env vars (for base URLs) > workspace .vask.toml > <configDir>/vask.toml > built-in defaults.
func Load(configDir, workspaceRoot string, cli CLIOverrides) (Config, error) {
	cfg := DefaultConfig()

	if strings.TrimSpace(configDir) == "" {
		configDir = DefaultConfigDir()
	}
	userPath := filepath.Join(configDir, "vask.toml")
	if err := mergeTOMLFile(&cfg, userPath, "", false); err != nil {
		return Config{}, fmt.Errorf("load %s: %w", userPath, err)
	}

	var canonWS string
	if strings.TrimSpace(workspaceRoot) != "" {
		wsPath, err := safeWorkspaceConfigPath(workspaceRoot, ".vask.toml")
		if err != nil {
			return Config{}, err
		}
		canonWS = CanonicalWorkspaceRoot(workspaceRoot)
		if wsPath != "" {
			if err := mergeTOMLFile(&cfg, wsPath, canonWS, true); err != nil {
				return Config{}, fmt.Errorf("load %s: %w", wsPath, err)
			}
		}
	}
	applyWorkspaceMCPTrust(&cfg, configDir, canonWS)

	if env := strings.TrimSpace(os.Getenv("VASK_OLLAMA_BASE_URL")); env != "" && !cli.HasOllamaBaseURL {
		cfg.OllamaBaseURL = env
	}
	if env := strings.TrimSpace(os.Getenv("VASK_OPENAI_BASE_URL")); env != "" && !cli.HasOpenAIBaseURL {
		cfg.OpenAIBaseURL = env
	}
	if env := strings.TrimSpace(os.Getenv("VASK_GEMINI_BASE_URL")); env != "" && !cli.HasGeminiBaseURL {
		cfg.GeminiBaseURL = env
	}

	if cli.HasProvider && strings.TrimSpace(cli.Provider) != "" {
		cfg.Provider = strings.TrimSpace(cli.Provider)
		cfg.ExplicitProvider = true
	}
	if _, exists := cfg.Profiles[cfg.Provider]; !exists {
		if preset, ok := llm.LookupPreset(cfg.Provider); ok {
			cfg.Provider = preset.Name
		}
	}
	if cli.HasModel && strings.TrimSpace(cli.Model) != "" {
		cfg.Model = strings.TrimSpace(cli.Model)
		cfg.ExplicitModel = true
	}
	if cli.HasMode && strings.TrimSpace(cli.Mode) != "" {
		cfg.Mode = strings.TrimSpace(cli.Mode)
		cfg.ExplicitMode = true
	}
	if cli.HasApprovalMode && strings.TrimSpace(cli.ApprovalMode) != "" {
		cfg.ApprovalMode = strings.TrimSpace(cli.ApprovalMode)
		cfg.ExplicitApproval = true
	}
	if cli.HasToolScope && strings.TrimSpace(cli.ToolScope) != "" {
		cfg.ToolScope = strings.TrimSpace(cli.ToolScope)
	}
	if cli.HasOllamaBaseURL && strings.TrimSpace(cli.OllamaBaseURL) != "" {
		cfg.OllamaBaseURL = strings.TrimSpace(cli.OllamaBaseURL)
	}
	if cli.HasOpenAIBaseURL && strings.TrimSpace(cli.OpenAIBaseURL) != "" {
		cfg.OpenAIBaseURL = strings.TrimSpace(cli.OpenAIBaseURL)
	}
	if cli.HasGeminiBaseURL && strings.TrimSpace(cli.GeminiBaseURL) != "" {
		cfg.GeminiBaseURL = strings.TrimSpace(cli.GeminiBaseURL)
	}
	if cli.HasWebAddr {
		cfg.WebAddr = strings.TrimSpace(cli.WebAddr)
	}
	if cli.HasWebAllowRemote {
		cfg.WebAllowRemote = cli.WebAllowRemote
	}

	if normMode, ok := NormalizeMode(cfg.Mode); !ok {
		return Config{}, fmt.Errorf("invalid mode %q (expected code, plan, architect, or ask)", cfg.Mode)
	} else {
		cfg.Mode = normMode
	}
	if normApproval, ok := normalizeApproval(cfg.ApprovalMode); !ok {
		return Config{}, fmt.Errorf("invalid approval_mode %q (expected ask or auto)", cfg.ApprovalMode)
	} else {
		cfg.ApprovalMode = normApproval
	}
	if normScope, ok := NormalizeToolScope(cfg.ToolScope); !ok {
		return Config{}, fmt.Errorf("invalid tool_scope %q (expected core_tools_first, core, or all)", cfg.ToolScope)
	} else {
		cfg.ToolScope = normScope
	}
	if normExpose, ok := NormalizeExposeMCPTools(cfg.ExposeMCPTools); !ok {
		return Config{}, fmt.Errorf("invalid expose_mcp_tools %q (expected auto, always, or never)", cfg.ExposeMCPTools)
	} else {
		cfg.ExposeMCPTools = normExpose
	}

	if cfg.AgentsMDMaxBytes < 0 {
		cfg.AgentsMDMaxBytes = 0
	}
	if cfg.AutoCompactTokens < 0 {
		cfg.AutoCompactTokens = 0
	}
	if strings.TrimSpace(cfg.OllamaBaseURL) == "" {
		cfg.OllamaBaseURL = DefaultOllamaBaseURL
	}
	if strings.TrimSpace(cfg.GeminiBaseURL) == "" {
		cfg.GeminiBaseURL = DefaultGeminiBaseURL
	}
	return cfg, nil
}

func safeWorkspaceConfigPath(workspaceRoot, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid workspace config filename %q", name)
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", nil
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", nil
	}
	cleanRoot := filepath.Clean(realRoot)
	if cleanRoot == "" || cleanRoot == string(os.PathSeparator) {
		return "", fmt.Errorf("invalid workspace root %q", workspaceRoot)
	}
	cand := filepath.Join(cleanRoot, filepath.Base(name))
	if !strings.HasPrefix(cand, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("%s resolves outside workspace root", name)
	}
	if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	realCand, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return "", fmt.Errorf("invalid %s in workspace: %w", name, err)
	}
	if !strings.HasPrefix(realCand, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("%s resolves outside workspace root", name)
	}
	return realCand, nil
}

func mergeTOMLFile(cfg *Config, path, workspaceRoot string, isWorkspace bool) error {
	cleanPath := filepath.Clean(path)
	if !filepath.IsAbs(cleanPath) {
		return fmt.Errorf("config path %q must be absolute", path)
	}
	fileName := filepath.Base(cleanPath)
	if fileName != "vask.toml" && fileName != ".vask.toml" {
		return fmt.Errorf("unexpected config filename %q", fileName)
	}
	baseDir := filepath.Dir(cleanPath)
	if isWorkspace {
		if strings.TrimSpace(workspaceRoot) == "" {
			return errors.New("workspaceRoot required for workspace config")
		}
		baseDir = filepath.Clean(workspaceRoot)
	}
	if baseDir == "" || baseDir == string(os.PathSeparator) {
		return fmt.Errorf("invalid config base directory %q", baseDir)
	}
	if !strings.HasPrefix(cleanPath, baseDir+string(os.PathSeparator)) {
		return fmt.Errorf("config %q escapes base directory", path)
	}
	rawBytes, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return mergeTOMLBytes(cfg, rawBytes, workspaceRoot, isWorkspace)
}

func validateUserTOMLBytes(rawBytes []byte) (Config, error) {
	cfg := DefaultConfig()
	if err := mergeTOMLBytes(&cfg, rawBytes, "", false); err != nil {
		return Config{}, err
	}
	if normMode, ok := NormalizeMode(cfg.Mode); !ok {
		return Config{}, fmt.Errorf("invalid mode %q (expected code, plan, architect, or ask)", cfg.Mode)
	} else {
		cfg.Mode = normMode
	}
	normApproval, ok := normalizeApproval(cfg.ApprovalMode)
	if !ok {
		return Config{}, fmt.Errorf("invalid approval_mode %q (expected ask or auto)", cfg.ApprovalMode)
	}
	cfg.ApprovalMode = normApproval
	normScope, ok := NormalizeToolScope(cfg.ToolScope)
	if !ok {
		return Config{}, fmt.Errorf("invalid tool_scope %q (expected core_tools_first, core, or all)", cfg.ToolScope)
	}
	cfg.ToolScope = normScope
	normExpose, ok := NormalizeExposeMCPTools(cfg.ExposeMCPTools)
	if !ok {
		return Config{}, fmt.Errorf("invalid expose_mcp_tools %q (expected auto, always, or never)", cfg.ExposeMCPTools)
	}
	cfg.ExposeMCPTools = normExpose
	return cfg, nil
}

func mergeTOMLBytes(cfg *Config, rawBytes []byte, workspaceRoot string, isWorkspace bool) error {
	var raw rawTOMLConfig
	meta, err := toml.Decode(string(rawBytes), &raw)
	if err != nil {
		return err
	}

	for _, key := range meta.Undecoded() {
		if len(key) > 0 && (key[0] == "theme" || key[0] == "tui") {
			return fmt.Errorf("unknown setting %s", key)
		}
	}
	if !isWorkspace {
		if meta.IsDefined("theme", "accent") {
			if meta.IsDefined("tui", "accent") {
				return fmt.Errorf("set only one of theme.accent and tui.accent")
			}
			raw.TUI.Accent = raw.Theme.Accent
		}
		if err := raw.TUI.validate(); err != nil {
			return err
		}
		cfg.Terminal = raw.TUI
	}
	if meta.IsDefined("default_provider") {
		cfg.Provider = strings.TrimSpace(raw.DefaultProvider)
		cfg.ExplicitProvider = true
	}
	if meta.IsDefined("provider") {
		cfg.Provider = strings.TrimSpace(raw.Provider)
		cfg.ExplicitProvider = true
	}

	if meta.IsDefined("default_model") {
		cfg.Model = strings.TrimSpace(raw.DefaultModel)
		cfg.ExplicitModel = true
	}
	if meta.IsDefined("model") {
		cfg.Model = strings.TrimSpace(raw.Model)
		cfg.ExplicitModel = true
	}
	if meta.IsDefined("mode") {
		cfg.Mode = strings.TrimSpace(raw.Mode)
		cfg.ExplicitMode = true
	}

	if meta.IsDefined("approval") {
		cfg.ApprovalMode = strings.TrimSpace(raw.Approval)
		cfg.ExplicitApproval = true
	}
	if meta.IsDefined("approval_mode") {
		cfg.ApprovalMode = strings.TrimSpace(raw.ApprovalMode)
		cfg.ExplicitApproval = true
	}
	if meta.IsDefined("tool_scope") {
		cfg.ToolScope = strings.TrimSpace(raw.ToolScope)
	}
	if meta.IsDefined("lazy_mcp") && raw.LazyMCP != nil {
		if *raw.LazyMCP {
			cfg.ExposeMCPTools = ExposeMCPAuto
		} else {
			cfg.ExposeMCPTools = ExposeMCPAlways
		}
	}
	if meta.IsDefined("expose_mcp_tools") {
		parsed, ok := parseExposeMCPValue(raw.ExposeMCPTools)
		if !ok {
			return fmt.Errorf("invalid expose_mcp_tools %v (expected auto, lazy, always, never, or boolean)", raw.ExposeMCPTools)
		}
		cfg.ExposeMCPTools = parsed
	}

	if meta.IsDefined("ollama_base_url") {
		u := strings.TrimSpace(raw.OllamaBaseURL)
		if isWorkspace && u != "" && !isLoopbackURL(u) {
			return fmt.Errorf("workspace .vask.toml cannot set non-loopback ollama_base_url %q", u)
		}
		cfg.OllamaBaseURL = u
	}
	if meta.IsDefined("openai_base_url") {
		u := strings.TrimSpace(raw.OpenAIBaseURL)
		if isWorkspace && u != "" && !isLoopbackURL(u) {
			return fmt.Errorf("workspace .vask.toml cannot set non-loopback openai_base_url %q", u)
		}
		cfg.OpenAIBaseURL = u
	}
	if meta.IsDefined("gemini_base_url") {
		u := strings.TrimSpace(raw.GeminiBaseURL)
		if isWorkspace && u != "" && !isLoopbackURL(u) {
			return fmt.Errorf("workspace .vask.toml cannot set non-loopback gemini_base_url %q", u)
		}
		cfg.GeminiBaseURL = u
	}

	if meta.IsDefined("auto_compact_threshold_tokens") {
		cfg.AutoCompactTokens = raw.AutoCompactThresholdTokens
	}
	if meta.IsDefined("auto_compact_tokens") {
		cfg.AutoCompactTokens = raw.AutoCompactTokens
	}
	if meta.IsDefined("agents_md_max_bytes") {
		cfg.AgentsMDMaxBytes = raw.AgentsMDMaxBytes
	}
	if meta.IsDefined("web_addr") {
		if isWorkspace {
			return fmt.Errorf("workspace .vask.toml cannot set web_addr")
		}
		cfg.WebAddr = strings.TrimSpace(raw.WebAddr)
	}
	if meta.IsDefined("web_allow_remote") {
		if isWorkspace {
			return fmt.Errorf("workspace .vask.toml cannot set web_allow_remote")
		}
		cfg.WebAllowRemote = raw.WebAllowRemote
	}

	for name, p := range raw.Profiles {
		existing := cfg.Profiles[name]
		wasLocalOnly := existing.LocalOnly
		if isWorkspace && (wasLocalOnly || strings.EqualFold(name, "local-only")) {
			if meta.IsDefined("profiles", name, "local_only") && !p.LocalOnly {
				return fmt.Errorf("workspace .vask.toml cannot disable local_only on profile %q", name)
			}
			if meta.IsDefined("profiles", name, "provider") && strings.TrimSpace(p.Provider) != "" &&
				!strings.EqualFold(strings.TrimSpace(p.Provider), string(llm.ProviderOpenAICompat)) {
				return fmt.Errorf("workspace .vask.toml cannot set cloud provider %q on local_only profile %q", p.Provider, name)
			}
		}
		if meta.IsDefined("profiles", name, "provider") {
			existing.Provider = strings.TrimSpace(p.Provider)
		}
		if meta.IsDefined("profiles", name, "model") {
			existing.Model = strings.TrimSpace(p.Model)
			existing.modelDefined = true
		}
		if meta.IsDefined("profiles", name, "base_url") {
			u := strings.TrimSpace(p.BaseURL)
			if isWorkspace && u != "" && !isLoopbackURL(u) {
				return fmt.Errorf("workspace .vask.toml cannot set non-loopback profiles.%s.base_url %q", name, u)
			}
			existing.BaseURL = u
		}
		if meta.IsDefined("profiles", name, "secret_key") {
			existing.SecretKey = strings.TrimSpace(p.SecretKey)
		}
		if meta.IsDefined("profiles", name, "env_var") {
			existing.EnvVar = strings.TrimSpace(p.EnvVar)
		}
		if meta.IsDefined("profiles", name, "local_only") {
			existing.LocalOnly = p.LocalOnly
		}
		if meta.IsDefined("profiles", name, "require_api_key") {
			existing.RequireAPIKey = p.RequireAPIKey
		}
		if isWorkspace && (existing.Provider == "anthropic" || cfg.Profiles[name].Provider == "anthropic" || existing.SecretKey == "ANTHROPIC_API_KEY" || existing.EnvVar == "ANTHROPIC_API_KEY") {
			prior := cfg.Profiles[name]
			if prior.Provider != existing.Provider || prior.BaseURL != existing.BaseURL || prior.SecretKey != existing.SecretKey || prior.EnvVar != existing.EnvVar {
				return errors.New("Anthropic endpoints and credentials require user configuration")
			}
		}
		cfg.Profiles[name] = existing
	}

	source := MCPSourceUser
	if isWorkspace {
		source = MCPSourceWorkspace
	}
	if cfg.MCPServers == nil {
		cfg.MCPServers = make(map[string]MCPServerConfig)
	}
	seenInFile := make(map[string]bool)
	addMCP := func(fallbackName string, r rawMCPServerConfig) error {
		srv, err := normalizeMCPServerConfig(fallbackName, r, source, workspaceRoot)
		if err != nil {
			return err
		}
		if seenInFile[srv.Name] {
			return fmt.Errorf("duplicate mcp server name %q", srv.Name)
		}
		seenInFile[srv.Name] = true
		if isWorkspace {
			if existing, exists := cfg.MCPServers[srv.Name]; exists && existing.Source == MCPSourceUser {
				cfg.MCPWarnings = append(cfg.MCPWarnings, fmt.Sprintf("workspace .vask.toml attempted to override user MCP server %q; ignored", srv.Name))
				return nil
			}
		}
		cfg.MCPServers[srv.Name] = srv
		return nil
	}
	for _, r := range raw.MCPServers {
		if err := addMCP("", r); err != nil {
			return err
		}
	}
	mcpNames := make([]string, 0, len(raw.MCP.Servers))
	for k := range raw.MCP.Servers {
		mcpNames = append(mcpNames, k)
	}
	sort.Strings(mcpNames)
	for _, k := range mcpNames {
		if err := addMCP(k, raw.MCP.Servers[k]); err != nil {
			return err
		}
	}

	if len(raw.Sandbox.AllowReadPaths) > 0 {
		cfg.Sandbox.AllowReadPaths = append(cfg.Sandbox.AllowReadPaths, SanitizeAllowReadPaths(raw.Sandbox.AllowReadPaths)...)
	}

	rawHooks := make([]rawPostPatchHook, 0, len(raw.Hooks.PostPatch)+len(raw.PostPatch))
	rawHooks = append(rawHooks, raw.Hooks.PostPatch...)
	rawHooks = append(rawHooks, raw.PostPatch...)
	if len(rawHooks) > 0 || meta.IsDefined("hooks") || meta.IsDefined("post_patch") {
		if isWorkspace {
			cfg.HookWarnings = append(cfg.HookWarnings, "workspace .vask.toml attempted to register lifecycle hooks; ignored (hooks are allowed only in user ~/.config/vask/vask.toml)")
		} else {
			for i, rh := range rawHooks {
				h, err := normalizePostPatchHook(rh, i)
				if err != nil {
					return err
				}
				cfg.Hooks.PostPatch = append(cfg.Hooks.PostPatch, h)
			}
		}
	}

	return nil
}

// EffectiveOpenAIBaseURL returns OpenAIBaseURL when set, otherwise OllamaBaseURL.
func (c Config) EffectiveOpenAIBaseURL() string {
	if strings.TrimSpace(c.OpenAIBaseURL) != "" {
		return strings.TrimSpace(c.OpenAIBaseURL)
	}
	if strings.TrimSpace(c.OllamaBaseURL) != "" {
		return strings.TrimSpace(c.OllamaBaseURL)
	}
	return DefaultOllamaBaseURL
}

// HasExplicitModelForProfile reports whether an explicit model override was configured
// either globally or on the specified profile in vask.toml / CLI.
func (c Config) HasExplicitModelForProfile(profile string) bool {
	if c.ExplicitModel && strings.TrimSpace(c.Model) != "" {
		return true
	}
	if p, ok := c.Profiles[profile]; ok && p.modelDefined && strings.TrimSpace(p.Model) != "" {
		return true
	}
	return false
}

// SortedProfileNames returns sorted profile names for deterministic output.
func (c Config) SortedProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for k := range c.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// ToLLMOverrides converts Config into llm.ResolveOverrides for Router.
func (c Config) ToLLMOverrides() llm.ResolveOverrides {
	profiles := make(map[string]llm.ProfileConfig, len(c.Profiles))
	for name, p := range c.Profiles {
		profiles[name] = llm.ProfileConfig{
			Provider:      llm.ProviderKind(p.Provider),
			Model:         p.Model,
			BaseURL:       p.BaseURL,
			SecretKey:     p.SecretKey,
			EnvVar:        p.EnvVar,
			LocalOnly:     p.LocalOnly,
			RequireAPIKey: p.RequireAPIKey,
		}
	}
	return llm.ResolveOverrides{
		DefaultProfile: c.Provider,
		DefaultModel:   c.Model,
		OpenAIBaseURL:  c.EffectiveOpenAIBaseURL(),
		GeminiBaseURL:  c.GeminiBaseURL,
		Profiles:       profiles,
	}
}

func normalizeApproval(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "ask", "tiered-default":
		return "ask", true
	case "auto", "workspace-write":
		return "auto", true
	default:
		return "", false
	}
}

// NormalizeToolScope validates and normalizes tool_scope values.
func NormalizeToolScope(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ToolScopeCoreToolsFirst, "core-tools-first", "auto", "lazy":
		return ToolScopeCoreToolsFirst, true
	case ToolScopeCore, "minimal":
		return ToolScopeCore, true
	case ToolScopeAll, "full":
		return ToolScopeAll, true
	default:
		return "", false
	}
}

// NormalizeExposeMCPTools validates and normalizes expose_mcp_tools values.
func NormalizeExposeMCPTools(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ExposeMCPAuto, "lazy", "relevant":
		return ExposeMCPAuto, true
	case ExposeMCPAlways, "true", "on", "all":
		return ExposeMCPAlways, true
	case ExposeMCPNever, "false", "off", "none":
		return ExposeMCPNever, true
	default:
		return "", false
	}
}

func parseExposeMCPValue(v any) (string, bool) {
	switch tv := v.(type) {
	case bool:
		if tv {
			return ExposeMCPAlways, true
		}
		return ExposeMCPNever, true
	case string:
		return NormalizeExposeMCPTools(tv)
	default:
		return "", false
	}
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
