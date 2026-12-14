package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

// ProfileConfig defines routing parameters for a named provider profile.
type ProfileConfig struct {
	Provider      ProviderKind
	Model         string
	BaseURL       string
	SecretKey     string
	EnvVar        string
	LocalOnly     bool
	RequireAPIKey bool
}

// ResolveOverrides supplies per-workspace or per-request routing overrides without
// mutating the Router's shared daemon-wide configuration.
type ResolveOverrides struct {
	DefaultProfile string
	DefaultModel   string
	OpenAIBaseURL  string
	GeminiBaseURL  string
	Profiles       map[string]ProfileConfig
}

// RouterConfig configures the model-neutral LLM Router.
type RouterConfig struct {
	OpenAIBaseURL    string
	GeminiBaseURL    string
	DefaultModel     string
	AllowEnvFallback bool
	HTTPClient       *http.Client
	Vault            *vault.Vault
	Redactor         *vault.Redactor
	Profiles         map[string]ProfileConfig
}

// ResolvedTarget holds the resolved adapter and model for a turn request.
type ResolvedTarget struct {
	Provider Provider
	Model    string
	APIKey   string
}

// Router maps provider profiles and model names to concrete Provider adapters,
// resolving credentials lazily from Vault without ever leaking them into turn events.
type Router struct {
	mu               sync.RWMutex
	vault            *vault.Vault
	redactor         *vault.Redactor
	allowEnvFallback bool
	defaultModel     string
	openAIBaseURL    string
	geminiBaseURL    string
	httpClient       *http.Client
	openAIHTTPClient *http.Client
	geminiHTTPClient *http.Client
	openAICompat     *OpenAICompatProvider
	gemini           *GeminiProvider
	extraOpenAI      map[string]*OpenAICompatProvider
	extraGemini      map[string]*GeminiProvider
	profiles         map[string]ProfileConfig
}

// NewRouter constructs a Router with OpenAI-compatible, Gemini, and Anthropic adapters.
func NewRouter(cfg RouterConfig) *Router {
	red := cfg.Redactor
	if red == nil && cfg.Vault != nil {
		red = cfg.Vault.Redactor()
	}

	if cfg.AllowEnvFallback && red != nil {
		for _, envName := range KnownSecretEnvVars() {
			if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
				red.Track(val)
			}
		}
	}

	openAIClient := cfg.HTTPClient
	if openAIClient == nil {
		openAIClient = NewTunedHTTPClient(120 * time.Second)
	}
	geminiClient := cfg.HTTPClient
	if geminiClient == nil {
		geminiClient = NewTunedHTTPClient(60 * time.Second)
	}

	profiles := map[string]ProfileConfig{
		"coding": {
			Provider:  ProviderOpenAICompat,
			Model:     "qwen2.5-coder:32b",
			BaseURL:   cfg.OpenAIBaseURL,
			SecretKey: "OPENAI_API_KEY",
			EnvVar:    "OPENAI_API_KEY",
		},
		"fast": {
			Provider:      ProviderGemini,
			Model:         "gemini-3.8-flash",
			BaseURL:       cfg.GeminiBaseURL,
			SecretKey:     "GEMINI_API_KEY",
			EnvVar:        "GEMINI_API_KEY",
			RequireAPIKey: true,
		},
		"reasoning": {
			Provider:      ProviderGemini,
			Model:         "gemini-3.8-pro",
			BaseURL:       cfg.GeminiBaseURL,
			SecretKey:     "GEMINI_API_KEY",
			EnvVar:        "GEMINI_API_KEY",
			RequireAPIKey: true,
		},
		"local-only": {
			Provider:  ProviderOpenAICompat,
			Model:     "qwen2.5-coder:32b",
			BaseURL:   cfg.OpenAIBaseURL,
			LocalOnly: true,
		},
	}
	for _, preset := range BuiltinPresets() {
		baseURL := preset.BaseURL
		if preset.Name == "gemini" && strings.TrimSpace(cfg.GeminiBaseURL) != "" {
			baseURL = cfg.GeminiBaseURL
		}
		if preset.Name == "openai_compat" && strings.TrimSpace(cfg.OpenAIBaseURL) != "" {
			baseURL = cfg.OpenAIBaseURL
		}
		profiles[preset.Name] = ProfileConfig{
			Provider:      preset.Kind,
			Model:         preset.DefaultModel,
			BaseURL:       baseURL,
			SecretKey:     preset.SecretKey,
			EnvVar:        preset.EnvVar,
			RequireAPIKey: preset.RequireAPIKey,
		}
	}
	for k, v := range cfg.Profiles {
		profiles[k] = v
	}

	return &Router{
		vault:            cfg.Vault,
		redactor:         red,
		allowEnvFallback: cfg.AllowEnvFallback,
		defaultModel:     cfg.DefaultModel,
		openAIBaseURL:    cfg.OpenAIBaseURL,
		geminiBaseURL:    cfg.GeminiBaseURL,
		httpClient:       cfg.HTTPClient,
		openAIHTTPClient: openAIClient,
		geminiHTTPClient: geminiClient,
		openAICompat: NewOpenAICompatProvider(OpenAICompatConfig{
			BaseURL:    cfg.OpenAIBaseURL,
			HTTPClient: openAIClient,
			Redactor:   red,
		}),
		gemini: NewGeminiProvider(GeminiConfig{
			BaseURL:    cfg.GeminiBaseURL,
			HTTPClient: geminiClient,
			Redactor:   red,
		}),
		extraOpenAI: make(map[string]*OpenAICompatProvider),
		extraGemini: make(map[string]*GeminiProvider),
		profiles:    profiles,
	}
}

// StreamTurn resolves the target provider and credentials lazily and initiates streaming.
func (r *Router) StreamTurn(ctx context.Context, profile, modelOverride string, req TurnRequest) (ProviderKind, string, <-chan StreamChunk, error) {
	return r.StreamTurnWithOverrides(ctx, profile, modelOverride, req, ResolveOverrides{})
}

// StreamTurnWithOverrides resolves the target provider with optional per-workspace overrides and initiates streaming.
func (r *Router) StreamTurnWithOverrides(ctx context.Context, profile, modelOverride string, req TurnRequest, overrides ResolveOverrides) (ProviderKind, string, <-chan StreamChunk, error) {
	target, err := r.ResolveWithOverrides(profile, modelOverride, req.Model, overrides)
	if err != nil {
		return "", "", nil, err
	}
	req.Model = target.Model
	req.APIKey = target.APIKey
	ch, err := target.Provider.StreamTurn(ctx, req)
	if err != nil {
		return target.Provider.Kind(), target.Model, nil, err
	}
	return target.Provider.Kind(), target.Model, ch, nil
}

// Resolve selects the concrete Provider, model name, and lazy API key.
func (r *Router) Resolve(profile, modelOverride, sessionModel string) (ResolvedTarget, error) {
	return r.ResolveWithOverrides(profile, modelOverride, sessionModel, ResolveOverrides{})
}

// ResolveWithOverrides selects the concrete Provider, model name, and lazy API key using optional overrides.
func (r *Router) ResolveWithOverrides(profile, modelOverride, sessionModel string, overrides ResolveOverrides) (ResolvedTarget, error) {
	if strings.TrimSpace(profile) == "" && strings.TrimSpace(overrides.DefaultProfile) != "" {
		profile = overrides.DefaultProfile
	}
	if _, ok := overrides.Profiles[profile]; !ok {
		r.mu.RLock()
		_, hasDirect := r.profiles[profile]
		r.mu.RUnlock()
		if !hasDirect {
			if preset, ok := LookupPreset(profile); ok {
				profile = preset.Name
			}
		}
	}

	r.mu.RLock()
	prof, hasProf := r.profiles[profile]
	r.mu.RUnlock()
	if ovProf, ok := overrides.Profiles[profile]; ok {
		prof = ovProf
		hasProf = true
	}

	// A picker selection names an existing profile, never an arbitrary endpoint.
	selection, picked := strings.CutPrefix(modelOverride, "profile/")
	if picked {
		name, id, valid := strings.Cut(selection, "/")
		target, found := overrides.Profiles[name]
		if !found {
			r.mu.RLock()
			target, found = r.profiles[name]
			r.mu.RUnlock()
		}
		if !valid || !found || id == "" {
			return ResolvedTarget{}, errors.New("invalid model profile selection")
		}
		if prof.LocalOnly && !target.LocalOnly {
			return ResolvedTarget{}, errors.New("cannot leave local-only profile")
		}
		profile, prof, hasProf, modelOverride = name, target, true, id
	}
	rawModel := strings.TrimSpace(modelOverride)
	if rawModel == "" {
		rawModel = strings.TrimSpace(sessionModel)
	}
	if rawModel == "" && hasProf {
		rawModel = prof.Model
	}
	if rawModel == "" {
		rawModel = strings.TrimSpace(overrides.DefaultModel)
	}
	if rawModel == "" {
		rawModel = r.defaultModel
	}
	if rawModel == "" {
		rawModel = "qwen2.5-coder:32b"
	}

	model := rawModel
	kind := ProviderOpenAICompat
	if hasProf && prof.Provider != "" {
		kind = prof.Provider
	}

	// Allow explicit provider prefix or gemini-* model inference unless strict local-only
	// or targeting a specific OpenAI-compatible gateway profile with its own base URL.
	localOnly := hasProf && prof.LocalOnly
	explicitOpenAI := strings.EqualFold(strings.TrimSpace(profile), "openai")
	hasDedicatedOpenAIBase := hasProf && prof.Provider == ProviderOpenAICompat && strings.TrimSpace(prof.BaseURL) != ""
	switch {
	case picked:
	// Treat the selected model ID as opaque, even when it contains a provider prefix.
	case strings.HasPrefix(model, "anthropic:"), strings.HasPrefix(model, "claude:"):
		if localOnly {
			return ResolvedTarget{}, errors.New("anthropic forbidden in local-only profile")
		}
		_, model, _ = strings.Cut(model, ":")
		if kind != ProviderAnthropic {
			r.mu.RLock()
			prof = r.profiles["anthropic"]
			r.mu.RUnlock()
			profile = "anthropic"
			if override, ok := overrides.Profiles["anthropic"]; ok {
				prof = override
			}
			hasProf = true
		}
		kind = ProviderAnthropic
	case kind == ProviderAnthropic:
	// Native profiles own their endpoint and credential even for custom model IDs.
	case strings.HasPrefix(model, "gemini:"):
		if localOnly {
			return ResolvedTarget{}, &ProviderError{Provider: ProviderGemini, Message: "cloud gemini model forbidden in local-only profile"}
		}
		kind = ProviderGemini
		model = strings.TrimPrefix(model, "gemini:")
	case strings.HasPrefix(model, "openai:"):
		kind = ProviderOpenAICompat
		model = strings.TrimPrefix(model, "openai:")
		explicitOpenAI = true
	case strings.HasPrefix(model, "openai_compat:"):
		kind = ProviderOpenAICompat
		model = strings.TrimPrefix(model, "openai_compat:")
	case strings.HasPrefix(strings.ToLower(model), "gemini-") && !hasDedicatedOpenAIBase:
		if localOnly {
			return ResolvedTarget{}, &ProviderError{Provider: ProviderGemini, Message: "cloud gemini model forbidden in local-only profile"}
		}
		kind = ProviderGemini
	}

	effectiveBaseURL := ""
	if hasProf && strings.TrimSpace(prof.BaseURL) != "" {
		effectiveBaseURL = strings.TrimSpace(prof.BaseURL)
	}

	var provider Provider
	var secretKeys []string
	var envVar string
	var requireAPIKey bool
	var missingHintProvider string
	switch kind {
	case ProviderAnthropic:
		if prof.LocalOnly {
			return ResolvedTarget{}, errors.New("anthropic forbidden in local-only profile")
		}
		provider = &anthropicProvider{base: effectiveBaseURL, client: r.openAIHTTPClient, redactor: r.redactor}
		secretKeys = []string{"ANTHROPIC_API_KEY", "anthropic", "claude"}
		envVar = "ANTHROPIC_API_KEY"
		requireAPIKey = true
		missingHintProvider = "anthropic"
	case ProviderGemini:
		if effectiveBaseURL == "" {
			effectiveBaseURL = strings.TrimSpace(overrides.GeminiBaseURL)
		}
		provider = r.geminiForBaseURL(effectiveBaseURL)
		secretKeys = []string{"GEMINI_API_KEY", "gemini", "google"}
		envVar = "GEMINI_API_KEY"
		requireAPIKey = true
		missingHintProvider = "gemini"
	case ProviderOpenAICompat:
		if effectiveBaseURL == "" {
			effectiveBaseURL = strings.TrimSpace(overrides.OpenAIBaseURL)
		}
		if effectiveBaseURL == "" {
			effectiveBaseURL = r.openAIBaseURL
		}
		if localOnly && effectiveBaseURL != "" && !IsLoopbackBaseURL(effectiveBaseURL) {
			return ResolvedTarget{}, &ProviderError{Provider: ProviderOpenAICompat, Message: "non-loopback endpoint forbidden in local-only profile"}
		}
		provider = r.openAIForBaseURL(effectiveBaseURL)
		secretKeys = []string{"OPENAI_API_KEY", "openai", "openai_compat"}
		envVar = "OPENAI_API_KEY"
		requireAPIKey = explicitOpenAI || (hasProf && prof.RequireAPIKey) || IsCloudBaseURL(effectiveBaseURL)
		missingHintProvider = hintProviderForProfile(profile, prof)
	default:
		return ResolvedTarget{}, fmt.Errorf("unsupported provider kind %q", kind)
	}

	if hasProf && prof.SecretKey != "" {
		secretKeys = append([]string{prof.SecretKey}, secretKeys...)
		if strings.TrimSpace(profile) != "" {
			secretKeys = append(secretKeys, strings.ToLower(strings.TrimSpace(profile)))
		}
	}
	if hasProf && prof.EnvVar != "" {
		envVar = prof.EnvVar
	}

	apiKey, err := r.resolveAPIKey(kind, secretKeys, envVar, localOnly, requireAPIKey)
	if err != nil {
		return ResolvedTarget{}, err
	}
	if requireAPIKey && apiKey == "" {
		return ResolvedTarget{}, &ProviderError{
			Provider: kind,
			Message:  fmt.Sprintf("missing API key for provider %q; run: vask auth set %s", missingHintProvider, missingHintProvider),
		}
	}

	return ResolvedTarget{
		Provider: provider,
		Model:    model,
		APIKey:   apiKey,
	}, nil
}

func (r *Router) openAIForBaseURL(baseURL string) *OpenAICompatProvider {
	norm := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if norm == "" || norm == strings.TrimRight(strings.TrimSpace(r.openAIBaseURL), "/") {
		return r.openAICompat
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.extraOpenAI[norm]; ok {
		return p
	}
	p := NewOpenAICompatProvider(OpenAICompatConfig{
		BaseURL:    norm,
		HTTPClient: r.openAIHTTPClient,
		Redactor:   r.redactor,
	})
	r.extraOpenAI[norm] = p
	return p
}

func (r *Router) geminiForBaseURL(baseURL string) *GeminiProvider {
	norm := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if norm == "" || norm == strings.TrimRight(strings.TrimSpace(r.geminiBaseURL), "/") {
		return r.gemini
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.extraGemini[norm]; ok {
		return p
	}
	p := NewGeminiProvider(GeminiConfig{
		BaseURL:    norm,
		HTTPClient: r.geminiHTTPClient,
		Redactor:   r.redactor,
	})
	r.extraGemini[norm] = p
	return p
}

func hintProviderForProfile(profile string, prof ProfileConfig) string {
	switch strings.ToUpper(strings.TrimSpace(prof.SecretKey)) {
	case "GROQ_API_KEY":
		return "groq"
	case "OPENROUTER_API_KEY":
		return "openrouter"
	case "DEEPSEEK_API_KEY":
		return "deepseek"
	case "GEMINI_API_KEY":
		return "gemini"
	}
	if preset, ok := LookupPreset(profile); ok && !preset.Local {
		return preset.Name
	}
	return "openai"
}

func (r *Router) resolveAPIKey(kind ProviderKind, secretKeys []string, envVar string, localOnly, requireAPIKey bool) (string, error) {
	if r.vault != nil {
		for _, k := range secretKeys {
			val, ok, err := r.vault.Get(k)
			if err == nil && ok && val != "" {
				return val, nil
			}
			if errors.Is(err, vault.ErrVaultLocked) {
				if kind == ProviderGemini || requireAPIKey {
					return "", vault.ErrVaultLocked
				}
				// Local OpenAI-compatible servers (Ollama/vLLM) may run keyless.
				break
			}
		}
	}
	if !localOnly && r.allowEnvFallback && envVar != "" {
		if val := strings.TrimSpace(os.Getenv(envVar)); val != "" {
			if r.redactor != nil {
				r.redactor.Track(val)
			}
			return val, nil
		}
	}
	return "", nil
}
