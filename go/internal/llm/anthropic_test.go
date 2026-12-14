package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

func TestAnthropicMessagesStream(t *testing.T) {
	const key = "unit-private-credential"
	t.Setenv("ANTHROPIC_API_KEY", key)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Method != "POST" || r.Header.Get("x-api-key") != key || r.Header.Get("anthropic-version") == "" || r.Header.Get("anthropic-beta") == "" {
			t.Error("unexpected request headers or path")
		}
		body, _ := io.ReadAll(r.Body)
		for _, v := range []string{`"cache_control":{"type":"ephemeral"}`, `"input_schema":{"type":"object"}`, `"type":"tool_result"`, `"tool_use_id":"c1"`, `"type":"tool_use"`, `"stream":true`} {
			if !strings.Contains(string(body), v) {
				t.Errorf("missing %s", v)
			}
		}
		if strings.Contains(string(body), key) {
			t.Error("secret in request body")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, s := range []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":4,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello unit-private-"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"credential"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c2","name":"fs_list","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\".\"}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}`,
			`{"type":"message_stop"}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", s)
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	router := NewRouter(RouterConfig{Redactor: vault.NewRedactor(), AllowEnvFallback: true, Profiles: map[string]ProfileConfig{"anthropic": {Provider: ProviderAnthropic, BaseURL: server.URL + "/v1", Model: "test"}}})
	req := TurnRequest{Messages: []Message{TextMessage(RoleSystem, "rules"), TextMessage(RoleUser, "list"),
		{Role: RoleAssistant, Parts: []Part{{Kind: PartToolCall, ToolCall: &ToolCall{ID: "c1", Name: "fs_list", Arguments: json.RawMessage(`{}`)}}}},
		{Role: RoleToolResult, Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{CallID: "c1", Content: json.RawMessage(`[]`)}}}}},
		Tools: []ToolDefinition{{Name: "fs_list", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	kind, model, ch, err := router.StreamTurn(t.Context(), "claude", "", req)
	if err != nil || kind != ProviderAnthropic || model != "test" {
		t.Fatalf("resolve: %v %v %v", err, kind, model)
	}
	var text string
	var tool, usage, done bool
	for c := range ch {
		if c.Err != nil {
			t.Fatal(c.Err)
		}
		text += c.Delta
		switch c.Type {
		case ChunkToolCall:
			tool = c.ToolCall.ID == "c2" && string(c.ToolCall.Arguments) == `{"path":"."}`
		case ChunkUsage:
			usage = *c.Usage == (Usage{InputTokens: 9, CachedTokens: 3, OutputTokens: 7})
		case ChunkDone:
			done = c.StopReason == "tool_use"
		}
	}
	if !tool || !usage || !done || text != "hello [REDACTED]" {
		t.Errorf("unexpected stream: tool=%v usage=%v done=%v redacted=%v", tool, usage, done, text == "hello [REDACTED]")
	}
	if _, err := router.Resolve("local-only", "anthropic:model", ""); err == nil {
		t.Fatal("local-only bypass")
	}
}
func TestAnthropicFailureCancellationAndTimeout(t *testing.T) {
	for _, mode := range []string{"http", "error", "truncated", "redirect", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			const secret = "never-print-key"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "http":
					http.Error(w, secret, 429)
				case "redirect":
					http.Redirect(w, r, "/leak", 307)
				case "error":
					fmt.Fprintf(w, "data: {\"type\":\"error\",\"error\":{\"message\":%q}}\n\n", secret)
				case "cancel", "timeout":
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				default:
					fmt.Fprint(w, "data: {\"type\":\"message_start\"}\n\n")
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			p := anthropicProvider{base: srv.URL, client: srv.Client()}
			ch, err := p.StreamTurn(ctx, TurnRequest{APIKey: secret, Model: "test"})
			if mode == "cancel" {
				cancel()
			}
			if err == nil {
				for c := range ch {
					if c.Type == ChunkDone {
						t.Fatal("accepted failed stream")
					}
					if c.Err != nil {
						err = c.Err
					}
				}
			}
			if err == nil {
				err = ctx.Err()
			}
			if err == nil || strings.Contains(err.Error(), secret) {
				t.Fatal("missing or unsafe error")
			}
			if mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("timeout: %v", err)
			}
		})
	}
}
