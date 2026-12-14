package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

func TestOpenAICompatSSEStreamingAndIncrementalToolCalls(t *testing.T) {
	var capturedAuth string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		capturedAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"delta":{"reasoning_content":"Checking file..."},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"content":"Let me inspect"},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"content":" foo.go."},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"fs_read","arguments":"{\"path\":"}}]},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"foo.go\"}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"fs_search","arguments":"{\"query\":\"main\"}"}}]},"finish_reason":null}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":42,"completion_tokens":19,"prompt_tokens_details":{"cached_tokens":8}}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "%s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	provider := NewOpenAICompatProvider(OpenAICompatConfig{BaseURL: srv.URL})
	ch, err := provider.StreamTurn(context.Background(), TurnRequest{
		Model:           "qwen2.5-coder:32b",
		ReasoningEffort: "high",
		APIKey:          "sk-test-key",
		Messages: []Message{
			TextMessage(RoleSystem, "You are helpful."),
			TextMessage(RoleUser, "Read foo.go"),
		},
		Tools: []ToolDefinition{
			{Name: "fs_read", Description: "Read file", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	})
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}

	var reasoning, text string
	var toolCalls []ToolCall
	var usage *Usage
	var stopReason string

	for chunk := range ch {
		switch chunk.Type {
		case ChunkReasoningDelta:
			reasoning += chunk.Delta
		case ChunkTextDelta:
			text += chunk.Delta
		case ChunkToolCall:
			if chunk.ToolCall != nil {
				toolCalls = append(toolCalls, *chunk.ToolCall)
			}
		case ChunkUsage:
			usage = chunk.Usage
		case ChunkDone:
			stopReason = chunk.StopReason
		case ChunkError:
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
	}

	if capturedAuth != "Bearer sk-test-key" {
		t.Fatalf("Authorization = %q, want Bearer sk-test-key", capturedAuth)
	}
	if capturedBody["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort = %v, want high", capturedBody["reasoning_effort"])
	}
	if reasoning != "Checking file..." {
		t.Fatalf("reasoning = %q", reasoning)
	}
	if text != "Let me inspect foo.go." {
		t.Fatalf("text = %q", text)
	}
	if len(toolCalls) != 2 || toolCalls[0].ID != "call_1" || toolCalls[0].Name != "fs_read" || string(toolCalls[0].Arguments) != `{"path":"foo.go"}` {
		t.Fatalf("unexpected toolCalls[0]: %+v", toolCalls)
	}
	if toolCalls[1].ID != "call_2" || toolCalls[1].Name != "fs_search" {
		t.Fatalf("unexpected toolCalls[1]: %+v", toolCalls[1])
	}
	if usage == nil || usage.InputTokens != 42 || usage.OutputTokens != 19 || usage.CachedTokens != 8 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	if stopReason != "tool_calls" {
		t.Fatalf("stopReason = %q, want tool_calls", stopReason)
	}
}

func TestGeminiThoughtSignatureRoundTripAndFunctionResponse(t *testing.T) {
	const opaqueThoughtSig = "EqQBCgIYAhABGkB9_opaque-signature-v4-must-not-mutate=="

	var mu sync.Mutex
	var requests []geminiRequest
	var capturedAPIKey string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
			http.Error(w, "unexpected URL: "+r.URL.String(), http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("key") != "" {
			http.Error(w, "API key must not be sent in query string", http.StatusBadRequest)
			return
		}
		capturedAPIKey = r.Header.Get("x-goog-api-key")

		raw, _ := io.ReadAll(r.Body)
		var reqBody geminiRequest
		if err := json.Unmarshal(raw, &reqBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		requests = append(requests, reqBody)
		turnNum := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if turnNum == 1 {
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Need to read file","thoughtSignature":"sig-thought-1"},{"functionCall":{"id":"gem_call_1","name":"fs_read","args":{"path":"README.md"}},"thoughtSignature":"`+opaqueThoughtSig+`"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":3,"cachedContentTokenCount":2}}`)
			return
		}

		// Turn 2: strictly validate that thoughtSignature was preserved verbatim on the functionCall part.
		foundSig := false
		foundFuncRespID := false
		for _, c := range reqBody.Contents {
			if c.Role == "model" {
				for _, p := range c.Parts {
					if p.FunctionCall != nil && p.FunctionCall.ID == "gem_call_1" && p.ThoughtSignature == opaqueThoughtSig {
						foundSig = true
					}
				}
			}
			if c.Role == "user" {
				for _, p := range c.Parts {
					if p.FunctionResponse != nil && p.FunctionResponse.ID == "gem_call_1" && p.FunctionResponse.Name == "fs_read" {
						foundFuncRespID = true
					}
				}
			}
		}
		if !foundSig || !foundFuncRespID {
			http.Error(w, fmt.Sprintf("400 INVALID_ARGUMENT: foundSig=%v foundFuncRespID=%v", foundSig, foundFuncRespID), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Done reading README.md."}]},"finishReason":"STOP"}]}`)
	}))
	defer srv.Close()

	provider := NewGeminiProvider(GeminiConfig{BaseURL: srv.URL})
	ctx := context.Background()

	tools := []ToolDefinition{
		{
			Name:        "fs_read",
			Description: "Read workspace file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		},
	}

	// Step 1: stream initial turn and capture model parts verbatim.
	ch1, err := provider.StreamTurn(ctx, TurnRequest{
		Model:           "gemini-2.5-pro",
		APIKey:          "AIzaSyDummyGeminiTestKey1234567890",
		ReasoningEffort: "medium",
		Messages: []Message{
			TextMessage(RoleSystem, "Be concise."),
			TextMessage(RoleUser, "Read README.md"),
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("StreamTurn(1): %v", err)
	}

	var assistantParts []Part
	var toolCall *ToolCall
	var usage *Usage
	for c := range ch1 {
		switch c.Type {
		case ChunkReasoningDelta:
			assistantParts = append(assistantParts, Part{
				Kind:             PartReasoning,
				Text:             c.Delta,
				ThoughtSignature: c.ThoughtSignature,
			})
		case ChunkToolCall:
			toolCall = c.ToolCall
			assistantParts = append(assistantParts, Part{
				Kind:             PartToolCall,
				ToolCall:         c.ToolCall,
				ThoughtSignature: c.ThoughtSignature,
			})
		case ChunkUsage:
			usage = c.Usage
		case ChunkError:
			t.Fatalf("turn 1 stream error: %v", c.Err)
		}
	}

	if capturedAPIKey != "AIzaSyDummyGeminiTestKey1234567890" {
		t.Fatalf("x-goog-api-key = %q", capturedAPIKey)
	}
	if toolCall == nil || toolCall.ThoughtSignature != opaqueThoughtSig {
		t.Fatalf("toolCall.ThoughtSignature = %+v, want %q", toolCall, opaqueThoughtSig)
	}
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 8 || usage.CachedTokens != 2 {
		t.Fatalf("unexpected Gemini usage: %+v", usage)
	}

	// Step 2: send multi-step tool follow-up with preserved assistantParts + functionResponse.
	ch2, err := provider.StreamTurn(ctx, TurnRequest{
		Model:           "gemini-2.5-pro",
		APIKey:          "AIzaSyDummyGeminiTestKey1234567890",
		ReasoningEffort: "medium",
		Messages: []Message{
			TextMessage(RoleSystem, "Be concise."),
			TextMessage(RoleUser, "Read README.md"),
			{Role: RoleAssistant, Parts: assistantParts},
			{
				Role: RoleToolResult,
				Parts: []Part{
					{
						Kind: PartToolResult,
						ToolResult: &ToolResult{
							CallID:  toolCall.ID,
							Name:    toolCall.Name,
							Content: json.RawMessage(`{"content":"# vask"}`),
						},
					},
				},
			},
		},
		Tools: tools,
	})
	if err != nil {
		t.Fatalf("StreamTurn(2): %v", err)
	}

	var finalText string
	for c := range ch2 {
		switch c.Type {
		case ChunkTextDelta:
			finalText += c.Delta
		case ChunkError:
			t.Fatalf("turn 2 stream error: %v", c.Err)
		}
	}
	if finalText != "Done reading README.md." {
		t.Fatalf("finalText = %q", finalText)
	}
	if len(requests) != 2 || requests[0].GenerationConfig == nil || requests[0].GenerationConfig.ThinkingConfig == nil {
		t.Fatalf("expected thinkingConfig in Gemini request, got %+v", requests)
	}
}

func TestRouterVaultKeyResolutionAndRedactedError(t *testing.T) {
	red := vault.NewRedactor()
	v, err := vault.Open(filepath.Join(t.TempDir(), "cfg"), red)
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	defer v.Close()

	const gemKey = "my-vault-gemini-secret-xyz"
	if err := v.Set("GEMINI_API_KEY", gemKey); err != nil {
		t.Fatalf("vault.Set: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid key "+r.Header.Get("x-goog-api-key"), http.StatusUnauthorized)
	}))
	defer srv.Close()

	router := NewRouter(RouterConfig{
		GeminiBaseURL: srv.URL,
		Vault:         v,
		Redactor:      red,
	})

	// local-only profile must block gemini models.
	if _, _, _, err := router.StreamTurn(context.Background(), "local-only", "gemini-3.5-flash-lite", TurnRequest{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}); err == nil {
		t.Fatal("expected local-only to reject gemini model")
	}

	_, _, _, err = router.StreamTurn(context.Background(), "fast", "", TurnRequest{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	if err == nil {
		t.Fatal("expected 401 error from mock server")
	}
	if strings.Contains(err.Error(), gemKey) {
		t.Fatalf("provider error leaked vault key: %v", err)
	}
}

func TestStreamIdleTimeoutAndOpenAIToolIndexReuse(t *testing.T) {
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"partial"}}]}`)
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer stalledSrv.Close()

	p := NewOpenAICompatProvider(OpenAICompatConfig{
		BaseURL:           stalledSrv.URL,
		StreamIdleTimeout: 80 * time.Millisecond,
	})
	ch, err := p.StreamTurn(context.Background(), TurnRequest{
		Model:    "test-model",
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	var gotErr error
	for c := range ch {
		if c.Type == ChunkError {
			gotErr = c.Err
		}
	}
	var pErr *ProviderError
	if !errors.As(gotErr, &pErr) || !pErr.Retryable {
		t.Fatalf("expected retryable ProviderError on stream idle timeout, got %v", gotErr)
	}

	// Verify distinct tool_call IDs reusing index 0 are never concatenated.
	reuseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"fs_read","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`)
		fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_b","type":"function","function":{"name":"fs_read","arguments":"{\"path\":\"b.txt\"}"}}]}}]}`)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer reuseSrv.Close()

	p2 := NewOpenAICompatProvider(OpenAICompatConfig{BaseURL: reuseSrv.URL})
	ch2, err := p2.StreamTurn(context.Background(), TurnRequest{
		Model:    "test-model",
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("StreamTurn(reuse): %v", err)
	}
	var calls []ToolCall
	for c := range ch2 {
		if c.Type == ChunkToolCall && c.ToolCall != nil {
			calls = append(calls, *c.ToolCall)
		}
	}
	if len(calls) != 2 || calls[0].ID != "call_a" || calls[1].ID != "call_b" {
		t.Fatalf("expected 2 distinct tool calls on index reuse, got %+v", calls)
	}
}

func TestRouterFailFastMissingCloudAPIKeysAndOllamaDiscovery(t *testing.T) {
	red := vault.NewRedactor()
	v, err := vault.Open(filepath.Join(t.TempDir(), "cfg"), red)
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	defer v.Close()

	var upstreamHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2019393189}]}`)
			return
		}
		upstreamHits++
		http.Error(w, "should not dial without key", http.StatusForbidden)
	}))
	defer srv.Close()

	router := NewRouter(RouterConfig{
		OpenAIBaseURL: srv.URL,
		GeminiBaseURL: srv.URL,
		Vault:         v,
		Redactor:      red,
	})

	// Gemini missing key must fail locally without dialing upstream.
	if _, _, _, err := router.StreamTurn(context.Background(), "fast", "", TurnRequest{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}); err == nil || !strings.Contains(err.Error(), `missing API key for provider "gemini"`) {
		t.Fatalf("expected fail-fast gemini missing key error, got: %v", err)
	}

	// Cloud OpenAI profile/prefix missing key must fail locally without dialing upstream.
	if _, _, _, err := router.StreamTurn(context.Background(), "openai", "gpt-4o", TurnRequest{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}); err == nil || !strings.Contains(err.Error(), `missing API key for provider "openai"`) {
		t.Fatalf("expected fail-fast openai missing key error, got: %v", err)
	}

	if upstreamHits != 0 {
		t.Fatalf("expected 0 upstream HTTP calls when cloud API keys are missing, got %d", upstreamHits)
	}

	// Local Ollama discovery should strip /v1 and parse /api/tags.
	models, reachable, err := DiscoverOllamaModels(context.Background(), srv.URL+"/v1", nil)
	if err != nil || !reachable || len(models) != 1 || models[0].Name != "llama3.2:latest" {
		t.Fatalf("DiscoverOllamaModels = (%+v, reachable=%v, err=%v)", models, reachable, err)
	}

	selected := SelectFallbackOllamaModel(models, "qwen2.5-coder:32b")
	if selected != "llama3.2:latest" {
		t.Fatalf("SelectFallbackOllamaModel = %q, want llama3.2:latest", selected)
	}

	coderFirst := SelectFallbackOllamaModel([]OllamaModel{
		{Name: "llama3.2:latest"},
		{Name: "qwen2.5-coder:7b"},
	}, "qwen2.5-coder:32b")
	if coderFirst != "qwen2.5-coder:7b" {
		t.Fatalf("expected coder preference, got %q", coderFirst)
	}
}

func TestSanitizeGeminiSchemaStripsUnsupportedKeywords(t *testing.T) {
	raw := json.RawMessage(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"$id": "https://example.com/tool.json",
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"mode": {
				"type": ["string", "null"],
				"const": "fast",
				"default": "fast",
				"examples": ["fast"]
			},
			"items": {
				"type": "array",
				"items": {
					"type": "string",
					"additionalProperties": false
				}
			},
			"opt": {
				"anyOf": [
					{"type": "string"},
					{"type": "null"}
				]
			}
		},
		"required": ["mode", "nonexistent"]
	}`)

	cleaned := SanitizeGeminiSchema(raw)
	var out map[string]any
	if err := json.Unmarshal(cleaned, &out); err != nil {
		t.Fatalf("unmarshal cleaned schema: %v", err)
	}
	for _, forbidden := range []string{"$schema", "$id", "additionalProperties"} {
		if _, ok := out[forbidden]; ok {
			t.Fatalf("expected %q to be stripped, got %s", forbidden, string(cleaned))
		}
	}
	props := out["properties"].(map[string]any)
	mode := props["mode"].(map[string]any)
	if mode["type"] != "string" || mode["nullable"] != true {
		t.Fatalf("unexpected mode schema: %+v", mode)
	}
	if _, hasConst := mode["const"]; hasConst {
		t.Fatalf("expected const converted to enum, got %+v", mode)
	}
	enumArr := mode["enum"].([]any)
	if len(enumArr) != 1 || enumArr[0] != "fast" {
		t.Fatalf("unexpected enum: %+v", enumArr)
	}
	reqArr := out["required"].([]any)
	if len(reqArr) != 1 || reqArr[0] != "mode" {
		t.Fatalf("expected stale required field stripped, got %+v", reqArr)
	}
	opt := props["opt"].(map[string]any)
	if opt["type"] != "string" || opt["nullable"] != true {
		t.Fatalf("expected anyOf [string, null] collapsed to nullable string, got %+v", opt)
	}

	// Verify buildGeminiRequest applies SanitizeGeminiSchema to tool parameters.
	gemReq := buildGeminiRequest(TurnRequest{
		Model:    "gemini-2.5-pro",
		Messages: []Message{TextMessage(RoleUser, "hi")},
		Tools: []ToolDefinition{
			{Name: "mcp__demo__echo", Description: "Echo", Parameters: raw},
		},
	})
	paramStr := string(gemReq.Tools[0].FunctionDeclarations[0].Parameters)
	if strings.Contains(paramStr, "$schema") || strings.Contains(paramStr, "additionalProperties") {
		t.Fatalf("Gemini tool parameters still contain unsupported keywords: %s", paramStr)
	}
}

func TestCompactOpenAISchemaAndErrorSurfacing(t *testing.T) {
	raw := json.RawMessage(`{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"title": "SampleTool",
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"hwnd": {
				"type": ["string", "integer"],
				"description": "  Window handle  ",
				"default": "0x1"
			},
			"nested": {
				"type": "object",
				"properties": {},
				"required": []
			}
		},
		"required": ["hwnd", "stale"]
	}`)
	compact := CompactOpenAISchema(raw)
	compactStr := string(compact)
	for _, forbidden := range []string{"$schema", "title", "additionalProperties", "default", "stale", `"properties":{}`, `"required":[]`, "\n", "\t"} {
		if strings.Contains(compactStr, forbidden) {
			t.Fatalf("CompactOpenAISchema still contains %q: %s", forbidden, compactStr)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal(compact, &parsed); err != nil {
		t.Fatalf("CompactOpenAISchema invalid JSON: %v", err)
	}
	props := parsed["properties"].(map[string]any)
	hwnd := props["hwnd"].(map[string]any)
	if hwnd["type"] != "string" || hwnd["description"] != "Window handle" {
		t.Fatalf("unexpected hwnd schema after compaction: %+v", hwnd)
	}

	// Empty schema collapses to minimal {"type":"object"}.
	emptyCompact := string(CompactOpenAISchema(json.RawMessage(`{"type":"object","properties":{},"required":[]}`)))
	if emptyCompact != `{"type":"object"}` {
		t.Fatalf("emptyCompact = %s, want {\"type\":\"object\"}", emptyCompact)
	}

	// 1. HTTP 400 JSON error (e.g. Ollama "does not support tools") extracts clean non-retryable error.
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"registry.ollama.ai/library/llama3.2:1b does not support tools","type":"api_error"}}`)
	}))
	defer srv400.Close()

	p400 := NewOpenAICompatProvider(OpenAICompatConfig{BaseURL: srv400.URL})
	_, err := p400.StreamTurn(context.Background(), TurnRequest{
		Model:    "llama3.2:1b",
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	var pErr *ProviderError
	if !errors.As(err, &pErr) || pErr.Retryable || pErr.StatusCode != 400 || !strings.Contains(pErr.Message, "does not support tools") {
		t.Fatalf("expected non-retryable 400 ProviderError with extracted message, got %v", err)
	}

	// 2. HTTP 200 application/json non-SSE error envelope surfaces ChunkError instead of silent ChunkDone.
	srv200JSONErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"message":"context length exceeded","type":"invalid_request_error"}}`)
	}))
	defer srv200JSONErr.Close()

	pJSONErr := NewOpenAICompatProvider(OpenAICompatConfig{BaseURL: srv200JSONErr.URL})
	chErr, err := pJSONErr.StreamTurn(context.Background(), TurnRequest{
		Model:    "llama3.2:latest",
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	var gotStreamErr error
	for c := range chErr {
		if c.Type == ChunkError {
			gotStreamErr = c.Err
		}
	}
	if gotStreamErr == nil || !strings.Contains(gotStreamErr.Error(), "context length exceeded") {
		t.Fatalf("expected ChunkError from 200 JSON error envelope, got %v", gotStreamErr)
	}

	// 3. HTTP 200 SSE stream with zero SSE data events surfaces ChunkError instead of silent ChunkDone.
	srvEmptySSE := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer srvEmptySSE.Close()

	pEmpty := NewOpenAICompatProvider(OpenAICompatConfig{BaseURL: srvEmptySSE.URL})
	chEmpty, err := pEmpty.StreamTurn(context.Background(), TurnRequest{
		Model:    "llama3.2:latest",
		Messages: []Message{TextMessage(RoleUser, "hi")},
	})
	if err != nil {
		t.Fatalf("StreamTurn: %v", err)
	}
	var emptyErr error
	for c := range chEmpty {
		if c.Type == ChunkError {
			emptyErr = c.Err
		}
	}
	if emptyErr == nil {
		t.Fatal("expected ChunkError when SSE stream closes with zero events")
	}
}

func TestParseFallbackToolCall(t *testing.T) {
	// Valid parameters object.
	tc, ok := ParseFallbackToolCall(`{"name": "win_list_windows", "parameters": {"includeMinimized": "false"}}`)
	if !ok || tc.Name != "win_list_windows" || string(tc.Arguments) != `{"includeMinimized":"false"}` {
		t.Fatalf("unexpected ParseFallbackToolCall(parameters): ok=%v tc=%+v", ok, tc)
	}

	// Valid arguments object and stringified JSON object.
	tcArgs, ok := ParseFallbackToolCall(`  {"name":"fs_list","arguments":{"path":"."}}  `)
	if !ok || tcArgs.Name != "fs_list" || string(tcArgs.Arguments) != `{"path":"."}` {
		t.Fatalf("unexpected ParseFallbackToolCall(arguments): ok=%v tc=%+v", ok, tcArgs)
	}
	tcStrArgs, ok := ParseFallbackToolCall(`{"name":"fs_read","arguments":"{\"path\":\"note.txt\"}"}`)
	if !ok || tcStrArgs.Name != "fs_read" || string(tcStrArgs.Arguments) != `{"path":"note.txt"}` {
		t.Fatalf("unexpected ParseFallbackToolCall(string arguments): ok=%v tc=%+v", ok, tcStrArgs)
	}

	// Invalid inputs MUST fail safe (return false).
	invalidInputs := []string{
		`{"name":"fs_list","parameters":{}()}`,
		`{"name":"fs_list","parameters":{"depth":2,"maxEntries":None,"path":"."}}`,
		`Here is the tool call: {"name":"fs_list","parameters":{"path":"."}}`,
		`{"name":"fs_list","parameters":{"path":"."}} trailing text`,
		`{"name":"fs_list"}`,
		`{"name":"fs_list","parameters":"not-an-object"}`,
		`{"name":"","parameters":{}}`,
		`{"name":"fs_list","parameters":{},"extra":1}`,
		`["not","an","object"]`,
		`hello`,
	}
	for _, raw := range invalidInputs {
		if got, ok := ParseFallbackToolCall(raw); ok {
			t.Fatalf("expected ParseFallbackToolCall(%q) to reject, got %+v", raw, got)
		}
	}
}

func TestDiscoverOllamaRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ps" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2567826307,"size_vram":0,"context_length":4096,"runner":"llamacpp","details":{"parameter_size":"3.2B"}}]}`)
	}))
	defer srv.Close()

	models, reachable, err := DiscoverOllamaRunning(context.Background(), srv.URL, nil)
	if err != nil || !reachable || len(models) != 1 {
		t.Fatalf("DiscoverOllamaRunning failed: models=%+v reachable=%v err=%v", models, reachable, err)
	}
	if models[0].Name != "llama3.2:latest" || models[0].SizeVRAM != 0 || models[0].Details.ParameterSize != "3.2B" {
		t.Fatalf("unexpected running model metadata: %+v", models[0])
	}
}

func TestTunedHTTPTransportAndConnectionReuse(t *testing.T) {
	tr := NewTunedHTTPTransport(45 * time.Second)
	if !tr.ForceAttemptHTTP2 || tr.MaxIdleConnsPerHost < 8 || tr.IdleConnTimeout <= 0 || tr.ResponseHeaderTimeout != 45*time.Second {
		t.Fatalf("unexpected tuned transport config: %+v", tr)
	}

	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	router := NewRouter(RouterConfig{OpenAIBaseURL: srv.URL})
	for i := 0; i < 3; i++ {
		_, _, ch, err := router.StreamTurn(context.Background(), "coding", "test-model", TurnRequest{
			Messages: []Message{TextMessage(RoleUser, "ping")},
		})
		if err != nil {
			t.Fatalf("step %d StreamTurn: %v", i, err)
		}
		for range ch {
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 reused TCP connection across 3 turns, got %d new connections", got)
	}
}

func TestBuiltinPresetsAndLocalEngineDiscovery(t *testing.T) {
	// Verify all required cloud & local presets resolve cleanly.
	for _, tc := range []struct {
		name        string
		wantKind    ProviderKind
		wantKeyHint string
		wantLocal   bool
	}{
		{"groq", ProviderOpenAICompat, "groq", false},
		{"openrouter", ProviderOpenAICompat, "openrouter", false},
		{"openai", ProviderOpenAICompat, "openai", false},
		{"gemini", ProviderGemini, "gemini", false},
		{"deepseek", ProviderOpenAICompat, "deepseek", false},
		{"ollama", ProviderOpenAICompat, "", true},
		{"lmstudio", ProviderOpenAICompat, "", true},
		{"llamacpp", ProviderOpenAICompat, "", true},
		{"llama.cpp", ProviderOpenAICompat, "", true},
		{"llamafile", ProviderOpenAICompat, "", true},
		{"vllm", ProviderOpenAICompat, "", true},
	} {
		p, ok := LookupPreset(tc.name)
		if !ok {
			t.Fatalf("LookupPreset(%q) returned false", tc.name)
		}
		if tc.name == "gemini" && p.DefaultModel != "gemini-3.5-flash-lite" {
			t.Fatalf("native Gemini default = %q", p.DefaultModel)
		}
		if p.Kind != tc.wantKind || p.Local != tc.wantLocal {
			t.Fatalf("LookupPreset(%q) = %+v", tc.name, p)
		}
		router := NewRouter(RouterConfig{})
		target, err := router.Resolve(tc.name, "", "")
		if tc.wantKeyHint != "" {
			if err == nil || !strings.Contains(err.Error(), `vask auth set `+tc.wantKeyHint) {
				t.Fatalf("Resolve(%q) expected missing key hint %q, got target=%+v err=%v", tc.name, tc.wantKeyHint, target, err)
			}
		} else if err != nil {
			t.Fatalf("Resolve(%q) unexpected error for local preset: %v", tc.name, err)
		}
	}

	// Verify DiscoverLocalEngines probes all 4 local engines concurrently.
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = io.WriteString(w, `{"models":[{"name":"qwen2.5-coder:7b"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ollamaSrv.Close()

	lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen2.5-7b-instruct"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer lmSrv.Close()

	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"Qwen/Qwen2.5-Coder-32B-Instruct"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer vllmSrv.Close()

	engines := DiscoverLocalEngines(context.Background(), ollamaSrv.URL, nil, map[string]string{
		"lmstudio": lmSrv.URL + "/v1",
		"llamacpp": "http://127.0.0.1:1", // unreachable
		"vllm":     vllmSrv.URL + "/v1",
	})
	if len(engines) != 4 {
		t.Fatalf("expected 4 local engines, got %d", len(engines))
	}
	byName := make(map[string]LocalEngineStatus, len(engines))
	for _, e := range engines {
		byName[e.Name] = e
	}
	if !byName["ollama"].Reachable || len(byName["ollama"].Models) != 1 || byName["ollama"].Models[0] != "qwen2.5-coder:7b" {
		t.Fatalf("unexpected ollama engine status: %+v", byName["ollama"])
	}
	if !byName["lmstudio"].Reachable || len(byName["lmstudio"].Models) != 1 || byName["lmstudio"].Models[0] != "qwen2.5-7b-instruct" {
		t.Fatalf("unexpected lmstudio engine status: %+v", byName["lmstudio"])
	}
	if byName["llamacpp"].Reachable {
		t.Fatalf("expected llamacpp unreachable, got %+v", byName["llamacpp"])
	}
	if !byName["vllm"].Reachable || len(byName["vllm"].Models) != 1 || byName["vllm"].Models[0] != "Qwen/Qwen2.5-Coder-32B-Instruct" {
		t.Fatalf("unexpected vllm engine status: %+v", byName["vllm"])
	}

	// Verify URL-based cloud/loopback classification and local-only enforcement.
	if IsCloudBaseURL("http://127.0.0.1:8080/proxy?host=api.openai.com") {
		t.Fatal("loopback proxy URL must not be misclassified as cloud")
	}
	if !IsCloudBaseURL("https://api.together.xyz/v1") {
		t.Fatal("custom remote URL must be classified as cloud")
	}
	localOnlyRouter := NewRouter(RouterConfig{OpenAIBaseURL: "https://api.together.xyz/v1"})
	if _, err := localOnlyRouter.Resolve("local-only", "", ""); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatalf("expected local-only to reject non-loopback custom endpoint, got: %v", err)
	}
}

func TestMistralTogetherFireworksPresets(t *testing.T) {
	cases := []struct {
		name      string
		baseURL   string
		secretKey string
	}{
		{name: "mistral", baseURL: "https://api.mistral.ai/v1", secretKey: "MISTRAL_API_KEY"},
		{name: "together", baseURL: "https://api.together.xyz/v1", secretKey: "TOGETHER_API_KEY"},
		{name: "fireworks", baseURL: "https://api.fireworks.ai/inference/v1", secretKey: "FIREWORKS_API_KEY"},
	}
	for _, tc := range cases {
		p, ok := LookupPreset(tc.name)
		if !ok {
			t.Fatalf("LookupPreset(%q) = false, want true", tc.name)
		}
		if p.BaseURL != tc.baseURL {
			t.Errorf("%s BaseURL = %q, want %q", tc.name, p.BaseURL, tc.baseURL)
		}
		if p.SecretKey != tc.secretKey || p.EnvVar != tc.secretKey {
			t.Errorf("%s SecretKey/EnvVar = %q/%q, want %q", tc.name, p.SecretKey, p.EnvVar, tc.secretKey)
		}
		if p.Kind != ProviderOpenAICompat {
			t.Errorf("%s Kind = %q, want %q", tc.name, p.Kind, ProviderOpenAICompat)
		}
	}
}

func TestSSERejectsAnOversizedMultilineEvent(t *testing.T) {
	line := "data: " + strings.Repeat("x", 1024*1024) + "\n"
	called := false
	err := readSSEEvents(t.Context(), strings.NewReader(strings.Repeat(line, 17)+"\n"), 0, nil, func([]byte) error {
		called = true
		return nil
	})
	if !errors.Is(err, errSSEEventTooLarge) || called {
		t.Fatalf("oversized event dispatched=%t, err=%v", called, err)
	}
	var got string
	err = readSSEEvents(t.Context(), strings.NewReader("data: first\ndata: second\n\n"), 0, nil, func(body []byte) error {
		got = string(body)
		return nil
	})
	if err != nil || got != "first\nsecond" {
		t.Fatalf("normal multiline event = %q, %v", got, err)
	}
}

func TestSecretPretrackingCoversAllProviderPresets(t *testing.T) {
	env := "  example-provider-key-that-must-be-redacted  "
	for _, preset := range BuiltinPresets() {
		if preset.EnvVar == "" {
			continue
		}
		if !slices.Contains(KnownSecretEnvVars(), preset.EnvVar) {
			t.Errorf("secret environment variable %s is missing from startup redaction", preset.EnvVar)
		}
	}
	t.Setenv("MISTRAL_API_KEY", env)
	v, err := vault.Open(t.TempDir(), vault.NewRedactor())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	_ = NewRouter(RouterConfig{Vault: v, AllowEnvFallback: true})
	if got := v.Redactor().Redact("before " + strings.TrimSpace(env) + " after"); strings.Contains(got, strings.TrimSpace(env)) {
		t.Fatal("provider key was not redacted before first model use")
	}
}

func TestPickerRouting(t *testing.T) {
	r := NewRouter(RouterConfig{})
	got, err := r.Resolve("fast", "profile/ollama/anthropic:example/1", "")
	if err != nil || got.Model != "anthropic:example/1" || got.Provider.Kind() != ProviderOpenAICompat {
		t.Fatalf("unexpected routing: %v %s", err, got.Model)
	}
	for _, id := range []string{"profile/unknown/id", "profile/anthropic/id", "profile/ollama/"} {
		if _, err := r.Resolve("local-only", id, ""); err == nil {
			t.Fatal(id)
		}
	}
}
