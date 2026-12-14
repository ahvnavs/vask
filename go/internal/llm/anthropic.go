package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/vask-ai/vask/internal/vault"
)

type anthropicProvider struct {
	base     string
	client   *http.Client
	redactor *vault.Redactor
}

func (*anthropicProvider) Kind() ProviderKind { return ProviderAnthropic }

type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []map[string]any `json:"content"`
}

func anthropicBody(req TurnRequest) ([]byte, error) {
	var system []map[string]any
	var messages []anthropicMessage
	for _, m := range req.Messages {
		role := string(m.Role)
		if m.Role == RoleToolResult {
			role = "user"
		}
		for _, part := range m.Parts {
			var block map[string]any
			switch part.Kind {
			case PartText:
				if part.Text == "" {
					continue
				}
				block = map[string]any{"type": "text", "text": part.Text}
			case PartToolCall:
				c := part.ToolCall
				if c == nil || c.ID == "" || c.Name == "" || !isInputObject(c.Arguments) {
					return nil, errors.New("invalid Anthropic tool call")
				}
				block = map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": c.Arguments}
			case PartToolResult:
				r := part.ToolResult
				if r == nil || r.CallID == "" {
					return nil, errors.New("missing Anthropic tool result ID")
				}
				block = map[string]any{"type": "tool_result", "tool_use_id": r.CallID, "content": string(r.Content), "is_error": r.IsError}
			default:
				continue
			}
			if m.Role == RoleSystem {
				system = append(system, block)
				continue
			}
			if len(messages) == 0 || messages[len(messages)-1].Role != role {
				messages = append(messages, anthropicMessage{Role: role})
			}
			last := &messages[len(messages)-1]
			last.Content = append(last.Content, block)
		}
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	body := map[string]any{"model": req.Model, "max_tokens": maxTokens, "stream": true, "messages": messages}
	if len(system) > 0 {
		system[len(system)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
		body["system"] = system
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.Parameters})
		}
		body["tools"] = tools
	}
	return json.Marshal(body)
}

func isInputObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

func (p *anthropicProvider) StreamTurn(ctx context.Context, req TurnRequest) (<-chan StreamChunk, error) {
	if req.APIKey == "" {
		return nil, errors.New("missing Anthropic API key")
	}
	base := strings.TrimSuffix(strings.TrimRight(p.base, "/"), "/v1")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && IsLoopbackBaseURL(base))) {
		return nil, errors.New("invalid Anthropic endpoint")
	}
	body, err := anthropicBody(req)
	if err != nil {
		return nil, err
	}
	stream, cancel, cleanup := withStreamTimeouts(ctx, DefaultStreamIdleTimeout, DefaultStreamMaxDuration)
	request, err := http.NewRequestWithContext(stream, http.MethodPost, base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		cleanup()
		return nil, errors.New("invalid Anthropic request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("x-api-key", req.APIKey)
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
	// x-api-key is a custom header. Never forward it on redirects.
	client := *p.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(request)
	if err != nil {
		cause := context.Cause(stream)
		cleanup()
		if cause != nil {
			return nil, cause
		}
		return nil, &ProviderError{Provider: ProviderAnthropic, Retryable: true, Message: "request failed"}
	}
	if resp.StatusCode != http.StatusOK {
		defer cleanup()
		defer resp.Body.Close()
		return nil, &ProviderError{Provider: ProviderAnthropic, StatusCode: resp.StatusCode, Retryable: resp.StatusCode == 429 || resp.StatusCode >= 500, Message: "Messages request rejected"}
	}
	out := make(chan StreamChunk, 16)
	go func() {
		defer close(out)
		defer cleanup()
		defer resp.Body.Close()
		emit := func(c StreamChunk) error {
			select {
			case out <- c:
				return nil
			case <-stream.Done():
				return context.Cause(stream)
			}
		}
		state := anthropicStream{emit: emit, redactor: p.redactor, key: req.APIKey}
		err := readSSEEvents(stream, resp.Body, DefaultStreamIdleTimeout, cancel, state.consume)
		if !errors.Is(err, io.EOF) || !state.done {
			if cause := context.Cause(stream); cause != nil {
				err = cause
			} else {
				err = &ProviderError{Provider: ProviderAnthropic, Message: "invalid or incomplete Messages stream"}
			}
			select {
			case out <- StreamChunk{Type: ChunkError, Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return out, nil
}

type anthropicUsage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Read   int64 `json:"cache_read_input_tokens"`
	Write  int64 `json:"cache_creation_input_tokens"`
}
type anthropicEvent struct {
	Type    string
	Index   int
	Message struct{ Usage anthropicUsage }
	Usage   anthropicUsage
	Block   struct {
		Type, ID, Name, Text string
		Input                json.RawMessage
	} `json:"content_block"`
	Delta struct {
		Type, Text, Thinking string
		Partial              string `json:"partial_json"`
		Stop                 string `json:"stop_reason"`
	}
}
type anthropicStream struct {
	emit                       func(StreamChunk) error
	redactor                   *vault.Redactor
	key, pending, kind, reason string
	index                      int
	started, done              bool
	usage                      Usage
	call                       ToolCall
	input                      strings.Builder
}

var errAnthropicStream = errors.New("invalid Messages stream")

// Hold only a possible prefix of the credential across SSE frame boundaries.
func (s *anthropicStream) text(delta string, final bool) error {
	value := strings.ReplaceAll(s.pending+delta, s.key, "[REDACTED]")
	s.pending = ""
	if !final {
		for n := min(len(value), len(s.key)-1); n > 0; n-- {
			if strings.HasSuffix(value, s.key[:n]) {
				s.pending = value[len(value)-n:]
				value = value[:len(value)-n]
				break
			}
		}
	}
	if value == "" {
		return nil
	}
	if s.redactor != nil {
		value = s.redactor.Redact(value)
	}
	typ := ChunkTextDelta
	if s.kind == "thinking" {
		typ = ChunkReasoningDelta
	}
	return s.emit(StreamChunk{Type: typ, Delta: value})
}

func (s *anthropicStream) consume(data []byte) error {
	var e anthropicEvent
	if json.Unmarshal(data, &e) != nil {
		return errAnthropicStream
	}
	switch e.Type {
	case "error":
		return errAnthropicStream
	case "message_start":
		if s.started {
			return errAnthropicStream
		}
		s.started = true
		u := e.Message.Usage
		s.usage = Usage{InputTokens: u.Input + u.Read + u.Write, CachedTokens: u.Read, OutputTokens: u.Output}
	case "content_block_start":
		if !s.started || s.kind != "" || e.Index != s.index || e.Block.Type == "" {
			return errAnthropicStream
		}
		s.kind = e.Block.Type
		if s.kind == "tool_use" {
			s.call = ToolCall{ID: e.Block.ID, Name: e.Block.Name, Arguments: e.Block.Input}
			s.input.Reset()
		}
		if s.kind == "text" {
			return s.text(e.Block.Text, false)
		}
	case "content_block_delta":
		if s.kind == "" || e.Index != s.index {
			return errAnthropicStream
		}
		switch e.Delta.Type {
		case "text_delta":
			if s.kind != "text" {
				return errAnthropicStream
			}
			return s.text(e.Delta.Text, false)
		case "thinking_delta":
			if s.kind != "thinking" {
				return errAnthropicStream
			}
			return s.text(e.Delta.Thinking, false)
		case "input_json_delta":
			if s.kind != "tool_use" || s.input.Len()+len(e.Delta.Partial) > maxSSEEventBytes {
				return errAnthropicStream
			}
			s.input.WriteString(e.Delta.Partial)
		}
	case "content_block_stop":
		if s.kind == "" || e.Index != s.index {
			return errAnthropicStream
		}
		if s.kind == "tool_use" {
			c := s.call
			if s.input.Len() > 0 {
				c.Arguments = json.RawMessage(s.input.String())
			}
			if c.ID == "" || c.Name == "" || !isInputObject(c.Arguments) || strings.Contains(c.ID+c.Name+string(c.Arguments), s.key) {
				return errAnthropicStream
			}
			if s.redactor != nil {
				c.Arguments = s.redactor.RedactJSON(c.Arguments)
			}
			if err := s.emit(StreamChunk{Type: ChunkToolCall, ToolCall: &c}); err != nil {
				return err
			}
		} else if err := s.text("", true); err != nil {
			return err
		}
		s.index++
		s.kind = ""
	case "message_delta":
		s.reason = e.Delta.Stop
		s.usage.OutputTokens = e.Usage.Output
	case "message_stop":
		if !s.started || s.kind != "" {
			return errAnthropicStream
		}
		if err := s.emit(StreamChunk{Type: ChunkUsage, Usage: &s.usage}); err != nil {
			return err
		}
		if err := s.emit(StreamChunk{Type: ChunkDone, StopReason: s.reason}); err != nil {
			return err
		}
		s.done = true
		return io.EOF
	}
	return nil
}
