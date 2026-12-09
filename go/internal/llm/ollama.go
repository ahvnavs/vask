package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultOllamaDiscoveryTimeout bounds live /api/tags probing so startup never stalls.
const DefaultOllamaDiscoveryTimeout = 1500 * time.Millisecond

// OllamaModelDetails captures model family and parameter-size metadata from Ollama APIs.
type OllamaModelDetails struct {
	ParameterSize     string `json:"parameter_size,omitempty"`
	QuantizationLevel string `json:"quantization_level,omitempty"`
	Family            string `json:"family,omitempty"`
}

// OllamaModel describes an installed local model reported by Ollama /api/tags.
type OllamaModel struct {
	Name       string             `json:"name"`
	Model      string             `json:"model,omitempty"`
	Size       int64              `json:"size,omitempty"`
	ModifiedAt string             `json:"modified_at,omitempty"`
	Details    OllamaModelDetails `json:"details,omitempty"`
}

// OllamaRunningModel describes an active model loaded in Ollama /api/ps.
type OllamaRunningModel struct {
	Name          string             `json:"name"`
	Model         string             `json:"model,omitempty"`
	Size          int64              `json:"size,omitempty"`
	SizeVRAM      int64              `json:"size_vram,omitempty"`
	ContextLength int                `json:"context_length,omitempty"`
	Runner        string             `json:"runner,omitempty"`
	Details       OllamaModelDetails `json:"details,omitempty"`
}

// NormalizeOllamaBaseURL strips any trailing /v1 suffix and defaults empty URLs to 127.0.0.1:11434.
func NormalizeOllamaBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return "http://127.0.0.1:11434"
	}
	if strings.HasSuffix(strings.ToLower(u), "/v1") {
		u = u[:len(u)-3]
	}
	return strings.TrimRight(u, "/")
}

// DiscoverOllamaModels queries GET <baseURL>/api/tags with a 1.5s timeout.
func DiscoverOllamaModels(ctx context.Context, baseURL string, client *http.Client) ([]OllamaModel, bool, error) {
	endpoint := NormalizeOllamaBaseURL(baseURL) + "/api/tags"
	probeCtx, cancel := context.WithTimeout(ctx, DefaultOllamaDiscoveryTimeout)
	defer cancel()

	if client == nil {
		client = NewLocalProbeHTTPClient(DefaultOllamaDiscoveryTimeout)
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, false, fmt.Errorf("ollama /api/tags status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Models []OllamaModel `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("decode ollama /api/tags: %w", err)
	}
	out := make([]OllamaModel, 0, len(payload.Models))
	for _, m := range payload.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = strings.TrimSpace(m.Model)
		}
		if name == "" {
			continue
		}
		m.Name = name
		out = append(out, m)
	}
	return out, true, nil
}

// DiscoverOllamaRunning queries GET <baseURL>/api/ps with a 1.5s timeout to inspect active
// CPU/VRAM placement for loaded models.
func DiscoverOllamaRunning(ctx context.Context, baseURL string, client *http.Client) ([]OllamaRunningModel, bool, error) {
	endpoint := NormalizeOllamaBaseURL(baseURL) + "/api/ps"
	probeCtx, cancel := context.WithTimeout(ctx, DefaultOllamaDiscoveryTimeout)
	defer cancel()

	if client == nil {
		client = NewLocalProbeHTTPClient(DefaultOllamaDiscoveryTimeout)
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, false, fmt.Errorf("ollama /api/ps status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Models []OllamaRunningModel `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("decode ollama /api/ps: %w", err)
	}
	out := make([]OllamaRunningModel, 0, len(payload.Models))
	for _, m := range payload.Models {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = strings.TrimSpace(m.Model)
		}
		if name == "" {
			continue
		}
		m.Name = name
		out = append(out, m)
	}
	return out, true, nil
}

// SelectFallbackOllamaModel returns preferred if installed in models; otherwise selects
// the best available local model (preferring coder, then instruct, then first installed).
func SelectFallbackOllamaModel(models []OllamaModel, preferred string) string {
	if len(models) == 0 {
		return ""
	}
	pref := strings.TrimSpace(preferred)
	if pref != "" {
		prefNoLatest := strings.TrimSuffix(pref, ":latest")
		for _, m := range models {
			if m.Name == pref || m.Name == prefNoLatest+":latest" || strings.TrimSuffix(m.Name, ":latest") == prefNoLatest {
				return m.Name
			}
		}
	}
	for _, m := range models {
		if strings.Contains(strings.ToLower(m.Name), "coder") {
			return m.Name
		}
	}
	for _, m := range models {
		if strings.Contains(strings.ToLower(m.Name), "instruct") {
			return m.Name
		}
	}
	return models[0].Name
}
