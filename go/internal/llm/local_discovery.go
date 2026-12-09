package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultLocalProbeTimeout bounds probing each local inference server so discovery stays sub-second.
const DefaultLocalProbeTimeout = 750 * time.Millisecond

// LocalEngineStatus describes the live reachability and discovered models of a local inference engine.
type LocalEngineStatus struct {
	Name         string        `json:"name"`
	DisplayName  string        `json:"displayName"`
	BaseURL      string        `json:"baseUrl"`
	Reachable    bool          `json:"reachable"`
	Models       []string      `json:"models,omitempty"`
	Error        string        `json:"error,omitempty"`
	OllamaModels []OllamaModel `json:"-"`
}

type localEngineProbeSpec struct {
	Name        string
	DisplayName string
	DefaultURL  string
}

var defaultLocalEngines = []localEngineProbeSpec{
	{Name: "ollama", DisplayName: "Ollama", DefaultURL: "http://127.0.0.1:11434"},
	{Name: "lmstudio", DisplayName: "LM Studio", DefaultURL: "http://127.0.0.1:1234/v1"},
	{Name: "llamacpp", DisplayName: "llama.cpp / llamafile", DefaultURL: "http://127.0.0.1:8080/v1"},
	{Name: "vllm", DisplayName: "vLLM", DefaultURL: "http://127.0.0.1:8000/v1"},
}

// DiscoverOpenAICompatModels queries GET <baseURL>/models (appending /v1 if absent) for
// LM Studio, llama.cpp / llamafile, and vLLM servers.
func DiscoverOpenAICompatModels(ctx context.Context, baseURL string, client *http.Client) ([]string, bool, error) {
	norm := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if norm == "" {
		return nil, false, fmt.Errorf("empty base URL")
	}
	endpoint := norm + "/models"
	if !strings.HasSuffix(strings.ToLower(norm), "/v1") {
		endpoint = norm + "/v1/models"
	}

	probeCtx, cancel := context.WithTimeout(ctx, DefaultLocalProbeTimeout)
	defer cancel()

	if client == nil {
		client = NewLocalProbeHTTPClient(DefaultLocalProbeTimeout)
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
		return nil, false, fmt.Errorf("GET %s status %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("decode %s: %w", endpoint, err)
	}

	seen := make(map[string]bool)
	var models []string
	for _, d := range payload.Data {
		id := strings.TrimSpace(d.ID)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	for _, m := range payload.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			id = strings.TrimSpace(m.Name)
		}
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	return models, true, nil
}

// DiscoverLocalEngines concurrently probes Ollama (11434), LM Studio (1234),
// llama.cpp/llamafile (8080), and vLLM (8000).
func DiscoverLocalEngines(ctx context.Context, ollamaBaseURL string, client *http.Client, overrides ...map[string]string) []LocalEngineStatus {
	var ovMap map[string]string
	if len(overrides) > 0 {
		ovMap = overrides[0]
	}

	results := make([]LocalEngineStatus, len(defaultLocalEngines))
	var wg sync.WaitGroup
	for i, spec := range defaultLocalEngines {
		i, spec := i, spec
		baseURL := spec.DefaultURL
		if spec.Name == "ollama" && strings.TrimSpace(ollamaBaseURL) != "" {
			baseURL = NormalizeOllamaBaseURL(ollamaBaseURL)
		}
		if ov, ok := ovMap[spec.Name]; ok && strings.TrimSpace(ov) != "" {
			baseURL = strings.TrimRight(strings.TrimSpace(ov), "/")
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			st := LocalEngineStatus{
				Name:        spec.Name,
				DisplayName: spec.DisplayName,
				BaseURL:     baseURL,
			}
			if spec.Name == "ollama" {
				ollamaModels, ok, err := DiscoverOllamaModels(ctx, baseURL, client)
				st.Reachable = ok
				if ok {
					st.OllamaModels = ollamaModels
					for _, m := range ollamaModels {
						st.Models = append(st.Models, m.Name)
					}
				} else if err != nil {
					st.Error = err.Error()
				}
			} else {
				models, ok, err := DiscoverOpenAICompatModels(ctx, baseURL, client)
				st.Reachable = ok
				st.Models = models
				if !ok && err != nil {
					st.Error = err.Error()
				}
			}
			results[i] = st
		}()
	}
	wg.Wait()
	return results
}
