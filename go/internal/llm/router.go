package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/vask-ai/vask/internal/vault"
)

// ProfileConfig defines routing parameters for a named provider profile.
type ProfileConfig struct {
	Provider  ProviderKind
	Model     string
	BaseURL   string
	SecretKey string
	EnvVar    string
	LocalOnly bool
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
	openAICompat     *OpenAICompatProvider
	gemini           *GeminiProvider
	profiles         map[string]ProfileConfig
}

// NewRouter constructs a Router with OpenAI-compatible and native Gemini adapters.
func NewRouter(cfg RouterConfig) *Router {
	red := cfg.Redactor
	if red == nil && cfg.Vault != nil {
		red = cfg.Vault.Redactor()
	}

	if cfg.AllowEnvFallback && red != nil {
		for _, envName := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY"} {
			if val := os.Getenv(envName); val != "" {
				red.Track(val)
			}
		}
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
			Provider:  ProviderGemini,
			Model:     "gemini-2.5-flash",
			BaseURL:   cfg.GeminiBaseURL,
			SecretKey: "GEMINI_API_KEY",
			EnvVar:    "GEMINI_API_KEY",
		},
		"reasoning": {
			Provider:  ProviderGemini,
			Model:     "gemini-2.5-pro",
			BaseURL:   cfg.GeminiBaseURL,
			SecretKey: "GEMINI_API_KEY",
			EnvVar:    "GEMINI_API_KEY",
		},
		"local-only": {
			Provider:  ProviderOpenAICompat,
			Model:     "qwen2.5-coder:32b",
			BaseURL:   cfg.OpenAIBaseURL,
			LocalOnly: true,
		},
	}
	for k, v := range cfg.Profiles {
		profiles[k] = v
	}

	return &Router{
		vault:            cfg.Vault,
		redactor:         red,
		allowEnvFallback: cfg.AllowEnvFallback,
		defaultModel:     cfg.DefaultModel,
		openAICompat: NewOpenAICompatProvider(OpenAICompatConfig{
			BaseURL:    cfg.OpenAIBaseURL,
			HTTPClient: cfg.HTTPClient,
			Redactor:   red,
		}),
		gemini: NewGeminiProvider(GeminiConfig{
			BaseURL:    cfg.GeminiBaseURL,
			HTTPClient: cfg.HTTPClient,
			Redactor:   red,
		}),
		profiles: profiles,
	}
}

// StreamTurn resolves the target provider and credentials lazily and initiates streaming.
func (r *Router) StreamTurn(ctx context.Context, profile, modelOverride string, req TurnRequest) (ProviderKind, string, <-chan StreamChunk, error) {
	target, err := r.Resolve(profile, modelOverride, req.Model)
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
	r.mu.RLock()
	prof, hasProf := r.profiles[profile]
	r.mu.RUnlock()

	model := strings.TrimSpace(modelOverride)
	if model == "" {
		model = strings.TrimSpace(sessionModel)
	}
	if model == "" && hasProf {
		model = prof.Model
	}
	if model == "" {
		model = r.defaultModel
	}
	if model == "" {
		model = "qwen2.5-coder:32b"
	}

	kind := ProviderOpenAICompat
	if hasProf && prof.Provider != "" {
		kind = prof.Provider
	}

	// Allow explicit provider prefix or gemini-* model inference unless strict local-only.
	localOnly := hasProf && prof.LocalOnly
	switch {
	case strings.HasPrefix(model, "gemini:"):
		if localOnly {
			return ResolvedTarget{}, &ProviderError{Provider: ProviderGemini, Message: "cloud gemini model forbidden in local-only profile"}
		}
		kind = ProviderGemini
		model = strings.TrimPrefix(model, "gemini:")
	case strings.HasPrefix(model, "openai:"):
		kind = ProviderOpenAICompat
		model = strings.TrimPrefix(model, "openai:")
	case strings.HasPrefix(model, "openai_compat:"):
		kind = ProviderOpenAICompat
		model = strings.TrimPrefix(model, "openai_compat:")
	case strings.HasPrefix(strings.ToLower(model), "gemini-"):
		if localOnly {
			return ResolvedTarget{}, &ProviderError{Provider: ProviderGemini, Message: "cloud gemini model forbidden in local-only profile"}
		}
		kind = ProviderGemini
	}

	var provider Provider
	var secretKeys []string
	var envVar string
	switch kind {
	case ProviderGemini:
		provider = r.gemini
		secretKeys = []string{"GEMINI_API_KEY", "gemini", "google"}
		envVar = "GEMINI_API_KEY"
	case ProviderOpenAICompat:
		provider = r.openAICompat
		secretKeys = []string{"OPENAI_API_KEY", "openai", "openai_compat"}
		envVar = "OPENAI_API_KEY"
	default:
		return ResolvedTarget{}, fmt.Errorf("unsupported provider kind %q", kind)
	}

	if hasProf && prof.SecretKey != "" {
		secretKeys = append([]string{prof.SecretKey}, secretKeys...)
	}
	if hasProf && prof.EnvVar != "" {
		envVar = prof.EnvVar
	}

	apiKey, err := r.resolveAPIKey(kind, secretKeys, envVar, localOnly)
	if err != nil {
		return ResolvedTarget{}, err
	}

	return ResolvedTarget{
		Provider: provider,
		Model:    model,
		APIKey:   apiKey,
	}, nil
}

func (r *Router) resolveAPIKey(kind ProviderKind, secretKeys []string, envVar string, localOnly bool) (string, error) {
	if r.vault != nil {
		for _, k := range secretKeys {
			val, ok, err := r.vault.Get(k)
			if err == nil && ok && val != "" {
				return val, nil
			}
			if errors.Is(err, vault.ErrVaultLocked) {
				if kind == ProviderGemini {
					return "", vault.ErrVaultLocked
				}
				// Local OpenAI-compatible servers (Ollama/vLLM) may run keyless.
				break
			}
		}
	}
	if !localOnly && r.allowEnvFallback && envVar != "" {
		if val := os.Getenv(envVar); val != "" {
			if r.redactor != nil {
				r.redactor.Track(val)
			}
			return val, nil
		}
	}
	return "", nil
}
