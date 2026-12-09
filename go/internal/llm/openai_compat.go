package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

// OpenAICompatConfig configures the OpenAI-compatible /v1/chat/completions adapter.
type OpenAICompatConfig struct {
	BaseURL           string
	HTTPClient        *http.Client
	Redactor          *vault.Redactor
	StreamIdleTimeout time.Duration
	StreamMaxDuration time.Duration
}

// OpenAICompatProvider implements Provider for Ollama, vLLM, LM Studio, and OpenAI-compatible APIs.
type OpenAICompatProvider struct {
	baseURL     string
	client      *http.Client
	redactor    *vault.Redactor
	idleTimeout time.Duration
	maxDuration time.Duration
}

// NewOpenAICompatProvider creates an OpenAI-compatible Provider.
func NewOpenAICompatProvider(cfg OpenAICompatConfig) *OpenAICompatProvider {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:11434"
	}
	client := cfg.HTTPClient
	if client == nil {
		client = NewTunedHTTPClient(120 * time.Second)
	}
	idle := cfg.StreamIdleTimeout
	if idle <= 0 {
		idle = DefaultStreamIdleTimeout
	}
	maxDur := cfg.StreamMaxDuration
	if maxDur <= 0 {
		maxDur = DefaultStreamMaxDuration
	}
	return &OpenAICompatProvider{
		baseURL:     baseURL,
		client:      client,
		redactor:    cfg.Redactor,
		idleTimeout: idle,
		maxDuration: maxDur,
	}
}

func (p *OpenAICompatProvider) Kind() ProviderKind {
	return ProviderOpenAICompat
}

func (p *OpenAICompatProvider) endpointURL() string {
	if strings.HasSuffix(p.baseURL, "/v1") {
		return p.baseURL + "/chat/completions"
	}
	return p.baseURL + "/v1/chat/completions"
}

type openAIChatRequest struct {
	Model           string              `json:"model"`
	Messages        []openAIChatMessage `json:"messages"`
	Tools           []openAIToolDef     `json:"tools,omitempty"`
	Stream          bool                `json:"stream"`
	StreamOptions   *openAIStreamOpts   `json:"stream_options,omitempty"`
	Temperature     *float64            `json:"temperature,omitempty"`
	MaxTokens       int                 `json:"max_tokens,omitempty"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
}

type openAIStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIChatMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Name       string           `json:"name,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	Index    int                `json:"index,omitempty"`
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFunctionCall `json:"function"`
}

type openAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIToolDef struct {
	Type     string            `json:"type"`
	Function openAIToolDefFunc `json:"function"`
}

type openAIToolDefFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIStreamEvent struct {
	Choices []struct {
		Delta struct {
			Content          string           `json:"content"`
			ReasoningContent string           `json:"reasoning_content"`
			Reasoning        string           `json:"reasoning"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func (p *OpenAICompatProvider) StreamTurn(ctx context.Context, req TurnRequest) (<-chan StreamChunk, error) {
	if req.Model == "" {
		return nil, &ProviderError{Provider: ProviderOpenAICompat, Message: "model must not be empty"}
	}

	payload := openAIChatRequest{
		Model:           req.Model,
		Messages:        toOpenAIMessages(req.Messages),
		Tools:           toOpenAITools(req.Tools),
		Stream:          true,
		StreamOptions:   &openAIStreamOpts{IncludeUsage: true},
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: req.ReasoningEffort,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal openai request: %w", err)
	}

	streamCtx, cancelStream, cleanupStream := withStreamTimeouts(ctx, p.idleTimeout, p.maxDuration)

	httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, p.endpointURL(), bytes.NewReader(body))
	if err != nil {
		cleanupStream()
		return nil, fmt.Errorf("build openai http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if req.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+req.APIKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		cleanupStream()
		msg := err.Error()
		if p.redactor != nil {
			msg = p.redactor.Redact(msg)
		}
		return nil, &ProviderError{Provider: ProviderOpenAICompat, Retryable: true, Message: msg}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		cleanupStream()
		return nil, readHTTPError(ProviderOpenAICompat, resp, p.redactor)
	}

	ch := make(chan StreamChunk, 32)
	go func() {
		defer cleanupStream()
		defer resp.Body.Close()
		defer close(ch)
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
			p.consumeJSONResponse(ctx, resp, ch)
			return
		}
		p.consumeSSE(ctx, streamCtx, cancelStream, resp, ch)
	}()
	return ch, nil
}

type openAINonStreamResponse struct {
	Choices []struct {
		Message *struct {
			Content          string           `json:"content"`
			ReasoningContent string           `json:"reasoning_content"`
			Reasoning        string           `json:"reasoning"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
		Delta *struct {
			Content          string           `json:"content"`
			ReasoningContent string           `json:"reasoning_content"`
			Reasoning        string           `json:"reasoning"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func (p *OpenAICompatProvider) consumeJSONResponse(parentCtx context.Context, resp *http.Response, ch chan<- StreamChunk) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		msg := err.Error()
		if p.redactor != nil {
			msg = p.redactor.Redact(msg)
		}
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  &ProviderError{Provider: ProviderOpenAICompat, Retryable: true, Message: msg},
		})
		return
	}

	var parsed openAINonStreamResponse
	if err := json.Unmarshal(bytes.TrimSpace(body), &parsed); err != nil {
		msg := fmt.Sprintf("decode openai json response: %v", err)
		if p.redactor != nil {
			msg = p.redactor.Redact(msg)
		}
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  &ProviderError{Provider: ProviderOpenAICompat, Message: msg},
		})
		return
	}

	if parsed.Error != nil {
		msg := strings.TrimSpace(parsed.Error.Message)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error.Type)
		}
		if msg == "" {
			msg = "unknown provider error"
		}
		if p.redactor != nil {
			msg = p.redactor.Redact(msg)
		}
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  &ProviderError{Provider: ProviderOpenAICompat, Message: msg},
		})
		return
	}

	if parsed.Usage != nil {
		var cached int64
		if parsed.Usage.PromptTokensDetails != nil {
			cached = parsed.Usage.PromptTokensDetails.CachedTokens
		}
		if !sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkUsage,
			Usage: &Usage{
				InputTokens:  parsed.Usage.PromptTokens,
				OutputTokens: parsed.Usage.CompletionTokens,
				CachedTokens: cached,
			},
		}) {
			return
		}
	}

	if len(parsed.Choices) == 0 {
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  &ProviderError{Provider: ProviderOpenAICompat, Message: "provider returned JSON response with no choices"},
		})
		return
	}

	c := parsed.Choices[0]
	var stopReason string
	if c.FinishReason != nil {
		stopReason = *c.FinishReason
	}
	if stopReason == "error" {
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  &ProviderError{Provider: ProviderOpenAICompat, Message: "provider terminated response with finish_reason=error"},
		})
		return
	}

	var content, reasoning string
	var toolCalls []openAIToolCall
	if c.Message != nil {
		content = c.Message.Content
		reasoning = c.Message.ReasoningContent
		if reasoning == "" {
			reasoning = c.Message.Reasoning
		}
		toolCalls = c.Message.ToolCalls
	} else if c.Delta != nil {
		content = c.Delta.Content
		reasoning = c.Delta.ReasoningContent
		if reasoning == "" {
			reasoning = c.Delta.Reasoning
		}
		toolCalls = c.Delta.ToolCalls
	}

	if reasoning != "" {
		if !sendChunk(parentCtx, ch, StreamChunk{Type: ChunkReasoningDelta, Delta: reasoning}) {
			return
		}
	}
	if content != "" {
		if !sendChunk(parentCtx, ch, StreamChunk{Type: ChunkTextDelta, Delta: content}) {
			return
		}
	}
	for _, tc := range toolCalls {
		rawArgs := strings.TrimSpace(tc.Function.Arguments)
		if rawArgs == "" {
			rawArgs = `{}`
		}
		var argsJSON json.RawMessage
		if json.Valid([]byte(rawArgs)) {
			argsJSON = json.RawMessage(rawArgs)
		} else {
			wrapped, _ := json.Marshal(map[string]any{"_invalidArgumentsJson": rawArgs})
			argsJSON = wrapped
		}
		if !sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkToolCall,
			ToolCall: &ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: argsJSON,
			},
		}) {
			return
		}
	}
	sendChunk(parentCtx, ch, StreamChunk{Type: ChunkDone, StopReason: stopReason})
}

type pendingOpenAITool struct {
	id   string
	name string
	args strings.Builder
}

func (p *OpenAICompatProvider) consumeSSE(parentCtx, streamCtx context.Context, cancelStream func(error), resp *http.Response, ch chan<- StreamChunk) {
	pendingCalls := make(map[int]*pendingOpenAITool)
	var completedBeforeReuse []*pendingOpenAITool
	var stopReason string
	var toolsFlushed bool

	emitTool := func(tc *pendingOpenAITool) bool {
		rawArgs := strings.TrimSpace(tc.args.String())
		if rawArgs == "" {
			rawArgs = `{}`
		}
		var argsJSON json.RawMessage
		if json.Valid([]byte(rawArgs)) {
			argsJSON = json.RawMessage(rawArgs)
		} else {
			wrapped, _ := json.Marshal(map[string]any{"_invalidArgumentsJson": rawArgs})
			argsJSON = wrapped
		}
		return sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkToolCall,
			ToolCall: &ToolCall{
				ID:        tc.id,
				Name:      tc.name,
				Arguments: argsJSON,
			},
		})
	}

	flushTools := func() bool {
		if toolsFlushed {
			return true
		}
		toolsFlushed = true
		for _, tc := range completedBeforeReuse {
			if !emitTool(tc) {
				return false
			}
		}
		if len(pendingCalls) == 0 {
			return true
		}
		indices := make([]int, 0, len(pendingCalls))
		for idx := range pendingCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			if !emitTool(pendingCalls[idx]) {
				return false
			}
		}
		return true
	}

	doneSent := false
	sawSSEData := false
	err := readSSEEvents(streamCtx, resp.Body, p.idleTimeout, cancelStream, func(data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			return nil
		}
		sawSSEData = true
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			if !flushTools() {
				return context.Canceled
			}
			if !doneSent {
				doneSent = true
				sendChunk(parentCtx, ch, StreamChunk{Type: ChunkDone, StopReason: stopReason})
			}
			return nil
		}

		var ev openAIStreamEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return fmt.Errorf("decode openai sse chunk: %w", err)
		}
		if ev.Error != nil {
			msg := strings.TrimSpace(ev.Error.Message)
			if msg == "" {
				msg = strings.TrimSpace(ev.Error.Type)
			}
			if msg == "" {
				msg = "unknown provider stream error"
			}
			if p.redactor != nil {
				msg = p.redactor.Redact(msg)
			}
			return &ProviderError{Provider: ProviderOpenAICompat, Message: msg}
		}

		if ev.Usage != nil {
			var cached int64
			if ev.Usage.PromptTokensDetails != nil {
				cached = ev.Usage.PromptTokensDetails.CachedTokens
			}
			if !sendChunk(parentCtx, ch, StreamChunk{
				Type: ChunkUsage,
				Usage: &Usage{
					InputTokens:  ev.Usage.PromptTokens,
					OutputTokens: ev.Usage.CompletionTokens,
					CachedTokens: cached,
				},
			}) {
				return context.Canceled
			}
		}

		if len(ev.Choices) > 0 {
			c := ev.Choices[0]
			reasoning := c.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = c.Delta.Reasoning
			}
			if reasoning != "" {
				if !sendChunk(parentCtx, ch, StreamChunk{
					Type:  ChunkReasoningDelta,
					Delta: reasoning,
				}) {
					return context.Canceled
				}
			}
			if c.Delta.Content != "" {
				if !sendChunk(parentCtx, ch, StreamChunk{
					Type:  ChunkTextDelta,
					Delta: c.Delta.Content,
				}) {
					return context.Canceled
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				entry := pendingCalls[tc.Index]
				if entry != nil && ((tc.ID != "" && entry.id != "" && tc.ID != entry.id) || (tc.ID == "" && tc.Function.Name != "" && entry.name != "")) {
					completedBeforeReuse = append(completedBeforeReuse, entry)
					entry = nil
				}
				if entry == nil {
					entry = &pendingOpenAITool{}
					pendingCalls[tc.Index] = entry
				}
				if tc.ID != "" {
					entry.id = tc.ID
				}
				if tc.Function.Name != "" {
					entry.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					entry.args.WriteString(tc.Function.Arguments)
				}
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				stopReason = *c.FinishReason
				if stopReason == "error" {
					return &ProviderError{Provider: ProviderOpenAICompat, Message: "provider terminated stream with finish_reason=error"}
				}
			}
		}
		return nil
	})

	if err != nil {
		var pErr *ProviderError
		if !errors.As(err, &pErr) {
			msg := err.Error()
			if p.redactor != nil {
				msg = p.redactor.Redact(msg)
			}
			retryable := errors.Is(err, errStreamIdleTimeout)
			pErr = &ProviderError{Provider: ProviderOpenAICompat, Retryable: retryable, Message: msg}
		}
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  pErr,
		})
		return
	}

	if !sawSSEData {
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err: &ProviderError{
				Provider:  ProviderOpenAICompat,
				Retryable: true,
				Message:   "provider closed stream without returning any response data",
			},
		})
		return
	}

	if !doneSent {
		if !flushTools() {
			return
		}
		sendChunk(parentCtx, ch, StreamChunk{Type: ChunkDone, StopReason: stopReason})
	}
}

func sendChunk(ctx context.Context, ch chan<- StreamChunk, chunk StreamChunk) bool {
	select {
	case ch <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

func toOpenAIMessages(msgs []Message) []openAIChatMessage {
	out := make([]openAIChatMessage, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem, RoleUser:
			var text strings.Builder
			for _, part := range m.Parts {
				if part.Kind == PartText {
					text.WriteString(part.Text)
				}
			}
			out = append(out, openAIChatMessage{
				Role:    string(m.Role),
				Content: text.String(),
			})
		case RoleAssistant:
			var text strings.Builder
			var calls []openAIToolCall
			for _, part := range m.Parts {
				switch part.Kind {
				case PartText:
					text.WriteString(part.Text)
				case PartToolCall:
					if part.ToolCall != nil {
						args := strings.TrimSpace(string(part.ToolCall.Arguments))
						if args == "" {
							args = "{}"
						}
						calls = append(calls, openAIToolCall{
							ID:   part.ToolCall.ID,
							Type: "function",
							Function: openAIFunctionCall{
								Name:      part.ToolCall.Name,
								Arguments: args,
							},
						})
					}
				}
			}
			out = append(out, openAIChatMessage{
				Role:      "assistant",
				Content:   text.String(),
				ToolCalls: calls,
			})
		case RoleToolResult:
			for _, part := range m.Parts {
				if part.Kind == PartToolResult && part.ToolResult != nil {
					out = append(out, openAIChatMessage{
						Role:       "tool",
						ToolCallID: part.ToolResult.CallID,
						Name:       part.ToolResult.Name,
						Content:    string(part.ToolResult.Content),
					})
				}
			}
		}
	}
	return out
}

func toOpenAITools(tools []ToolDefinition) []openAIToolDef {
	if len(tools) == 0 {
		return nil
	}
	sorted := make([]ToolDefinition, len(tools))
	copy(sorted, tools)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})
	out := make([]openAIToolDef, 0, len(sorted))
	for _, t := range sorted {
		out = append(out, openAIToolDef{
			Type: "function",
			Function: openAIToolDefFunc{
				Name:        t.Name,
				Description: strings.TrimSpace(t.Description),
				Parameters:  CompactOpenAISchema(t.Parameters),
			},
		})
	}
	return out
}

// ParseFallbackToolCall strictly parses a standalone JSON object emitted in plain assistant text
// matching `{"name": "<tool>", "parameters"|"arguments": {...}}`.
// It rejects malformed JSON, trailing characters, prose wrapping, or non-object arguments.
func ParseFallbackToolCall(text string) (ToolCall, bool) {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return ToolCall{}, false
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return ToolCall{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return ToolCall{}, false
	}

	for k := range obj {
		switch k {
		case "name", "parameters", "arguments", "type", "id":
		default:
			return ToolCall{}, false
		}
	}
	if typ, hasType := obj["type"]; hasType {
		typStr, ok := typ.(string)
		if !ok || typStr != "function" {
			return ToolCall{}, false
		}
	}

	rawName, ok := obj["name"].(string)
	if !ok {
		return ToolCall{}, false
	}
	name := strings.TrimSpace(rawName)
	if name == "" || strings.ContainsAny(name, " \t\r\n") {
		return ToolCall{}, false
	}

	var argsVal any
	var hasArgs bool
	if p, ok := obj["parameters"]; ok {
		argsVal = p
		hasArgs = true
	} else if a, ok := obj["arguments"]; ok {
		argsVal = a
		hasArgs = true
	}
	if !hasArgs {
		return ToolCall{}, false
	}

	var argsMap map[string]any
	switch v := argsVal.(type) {
	case map[string]any:
		argsMap = v
	case string:
		argTrim := strings.TrimSpace(v)
		if len(argTrim) < 2 || argTrim[0] != '{' || argTrim[len(argTrim)-1] != '}' {
			return ToolCall{}, false
		}
		argDec := json.NewDecoder(strings.NewReader(argTrim))
		argDec.UseNumber()
		if err := argDec.Decode(&argsMap); err != nil || argsMap == nil {
			return ToolCall{}, false
		}
		var argTrailing any
		if err := argDec.Decode(&argTrailing); err != io.EOF {
			return ToolCall{}, false
		}
	default:
		return ToolCall{}, false
	}

	argsBytes, err := json.Marshal(argsMap)
	if err != nil {
		return ToolCall{}, false
	}

	var id string
	if rawID, ok := obj["id"].(string); ok {
		id = strings.TrimSpace(rawID)
	}
	return ToolCall{
		ID:        id,
		Name:      name,
		Arguments: json.RawMessage(argsBytes),
	}, true
}
