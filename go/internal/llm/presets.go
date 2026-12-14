package llm

import (
	"net"
	"net/url"
	"strings"
)

// ProviderPreset describes a built-in cloud or local provider configuration preset.
type ProviderPreset struct {
	Name          string
	DisplayName   string
	Aliases       []string
	Kind          ProviderKind
	BaseURL       string
	DefaultModel  string
	SecretKey     string
	EnvVar        string
	RequireAPIKey bool
	Local         bool
	Description   string
}

var builtinPresets = []ProviderPreset{
	{
		Name:          "groq",
		DisplayName:   "Groq",
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.groq.com/openai/v1",
		DefaultModel:  "llama-3.3-70b-versatile",
		SecretKey:     "GROQ_API_KEY",
		EnvVar:        "GROQ_API_KEY",
		RequireAPIKey: true,
		Description:   "Ultra-fast LPU inference (OpenAI-compatible)",
	},
	{
		Name:          "openrouter",
		DisplayName:   "OpenRouter",
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://openrouter.ai/api/v1",
		DefaultModel:  "google/gemini-3.5-flash-lite",
		SecretKey:     "OPENROUTER_API_KEY",
		EnvVar:        "OPENROUTER_API_KEY",
		RequireAPIKey: true,
		Description:   "Unified multi-model router (OpenAI-compatible)",
	},
	{
		Name:          "openai",
		DisplayName:   "OpenAI",
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.openai.com/v1",
		DefaultModel:  "gpt-4.1-mini",
		SecretKey:     "OPENAI_API_KEY",
		EnvVar:        "OPENAI_API_KEY",
		RequireAPIKey: true,
		Description:   "OpenAI API",
	},
	{
		Name:          "anthropic",
		DisplayName:   "Anthropic Claude",
		Aliases:       []string{"claude"},
		Kind:          ProviderAnthropic,
		BaseURL:       "https://api.anthropic.com",
		DefaultModel:  "claude-sonnet-5-5",
		SecretKey:     "ANTHROPIC_API_KEY",
		EnvVar:        "ANTHROPIC_API_KEY",
		RequireAPIKey: true,
		Description:   "Claude via the native Messages API",
	},
	{
		Name:          "gemini",
		DisplayName:   "Google Gemini",
		Aliases:       []string{"google"},
		Kind:          ProviderGemini,
		BaseURL:       "https://generativelanguage.googleapis.com",
		DefaultModel:  "gemini-3.5-flash-lite",
		SecretKey:     "GEMINI_API_KEY",
		EnvVar:        "GEMINI_API_KEY",
		RequireAPIKey: true,
		Description:   "Native Google Gemini API (fast tool calling & caching)",
	},
	{
		Name:          "deepseek",
		DisplayName:   "DeepSeek",
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.deepseek.com/v1",
		DefaultModel:  "deepseek-chat",
		SecretKey:     "DEEPSEEK_API_KEY",
		EnvVar:        "DEEPSEEK_API_KEY",
		RequireAPIKey: true,
		Description:   "DeepSeek API (OpenAI-compatible)",
	},
	{
		Name:          "mistral",
		DisplayName:   "Mistral AI",
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.mistral.ai/v1",
		DefaultModel:  "mistral-large-latest",
		SecretKey:     "MISTRAL_API_KEY",
		EnvVar:        "MISTRAL_API_KEY",
		RequireAPIKey: true,
		Description:   "Mistral AI API (OpenAI-compatible)",
	},
	{
		Name:          "together",
		DisplayName:   "Together AI",
		Aliases:       []string{"togetherai", "together-ai"},
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.together.xyz/v1",
		DefaultModel:  "meta-llama/Llama-3.3-70B-Instruct-Turbo",
		SecretKey:     "TOGETHER_API_KEY",
		EnvVar:        "TOGETHER_API_KEY",
		RequireAPIKey: true,
		Description:   "Together AI inference API (OpenAI-compatible)",
	},
	{
		Name:          "fireworks",
		DisplayName:   "Fireworks AI",
		Aliases:       []string{"fireworksai", "fireworks-ai"},
		Kind:          ProviderOpenAICompat,
		BaseURL:       "https://api.fireworks.ai/inference/v1",
		DefaultModel:  "accounts/fireworks/models/llama-v3p3-70b-instruct",
		SecretKey:     "FIREWORKS_API_KEY",
		EnvVar:        "FIREWORKS_API_KEY",
		RequireAPIKey: true,
		Description:   "Fireworks AI inference API (OpenAI-compatible)",
	},
	{
		Name:         "ollama",
		DisplayName:  "Ollama (local)",
		Kind:         ProviderOpenAICompat,
		BaseURL:      "http://127.0.0.1:11434",
		DefaultModel: "qwen2.5-coder:32b",
		Local:        true,
		Description:  "Local Ollama server (127.0.0.1:11434)",
	},
	{
		Name:         "lmstudio",
		DisplayName:  "LM Studio (local)",
		Aliases:      []string{"lm-studio"},
		Kind:         ProviderOpenAICompat,
		BaseURL:      "http://127.0.0.1:1234/v1",
		DefaultModel: "default",
		Local:        true,
		Description:  "Local LM Studio server (127.0.0.1:1234)",
	},
	{
		Name:         "llamacpp",
		DisplayName:  "llama.cpp / llamafile (local)",
		Aliases:      []string{"llama.cpp", "llamafile", "llama-cpp"},
		Kind:         ProviderOpenAICompat,
		BaseURL:      "http://127.0.0.1:8080/v1",
		DefaultModel: "default",
		Local:        true,
		Description:  "Local llama.cpp / llamafile server (127.0.0.1:8080)",
	},
	{
		Name:         "vllm",
		DisplayName:  "vLLM (local)",
		Kind:         ProviderOpenAICompat,
		BaseURL:      "http://127.0.0.1:8000/v1",
		DefaultModel: "default",
		Local:        true,
		Description:  "Local vLLM OpenAI-compatible server (127.0.0.1:8000)",
	},
	{
		Name:         "openai_compat",
		DisplayName:  "Custom OpenAI-compatible",
		Aliases:      []string{"openai-compat", "custom"},
		Kind:         ProviderOpenAICompat,
		BaseURL:      "",
		DefaultModel: "",
		SecretKey:    "OPENAI_API_KEY",
		EnvVar:       "OPENAI_API_KEY",
		Description:  "Custom OpenAI-compatible endpoint URL",
	},
}

// BuiltinPresets returns a copy of the ordered built-in provider presets.
func BuiltinPresets() []ProviderPreset {
	out := make([]ProviderPreset, len(builtinPresets))
	copy(out, builtinPresets)
	return out
}

// LookupPreset resolves a preset by canonical name or alias (case-insensitive).
func LookupPreset(name string) (ProviderPreset, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return ProviderPreset{}, false
	}
	for _, p := range builtinPresets {
		if strings.ToLower(p.Name) == key {
			return p, true
		}
		for _, alias := range p.Aliases {
			if strings.ToLower(alias) == key {
				return p, true
			}
		}
	}
	return ProviderPreset{}, false
}

// KnownSecretEnvVars returns all environment variable names used by built-in provider presets.
func KnownSecretEnvVars() []string {
	var names []string
	seen := make(map[string]bool)
	for _, preset := range BuiltinPresets() {
		if preset.EnvVar != "" && !seen[preset.EnvVar] {
			names = append(names, preset.EnvVar)
			seen[preset.EnvVar] = true
		}
	}
	return names
}

// IsLoopbackBaseURL reports whether baseURL parses cleanly and targets a loopback host
// (localhost, 127.0.0.0/8, or ::1).
func IsLoopbackBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsCloudBaseURL reports whether baseURL targets a remote (non-loopback) endpoint.
// Loopback proxy URLs (even with cloud hostnames in query parameters) return false.
func IsCloudBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || strings.TrimSpace(u.Hostname()) == "" {
		return false
	}
	return !IsLoopbackBaseURL(trimmed)
}
