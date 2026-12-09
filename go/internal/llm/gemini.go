package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/vault"
)

// GeminiConfig configures the native Google Gemini streamGenerateContent adapter.
type GeminiConfig struct {
	BaseURL           string
	HTTPClient        *http.Client
	Redactor          *vault.Redactor
	StreamIdleTimeout time.Duration
	StreamMaxDuration time.Duration
}

// GeminiProvider implements Provider for the native Google Gemini API.
type GeminiProvider struct {
	baseURL     string
	client      *http.Client
	redactor    *vault.Redactor
	idleTimeout time.Duration
	maxDuration time.Duration
}

// NewGeminiProvider creates a native Gemini Provider.
func NewGeminiProvider(cfg GeminiConfig) *GeminiProvider {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	client := cfg.HTTPClient
	if client == nil {
		client = NewTunedHTTPClient(60 * time.Second)
	}
	idle := cfg.StreamIdleTimeout
	if idle <= 0 {
		idle = DefaultStreamIdleTimeout
	}
	maxDur := cfg.StreamMaxDuration
	if maxDur <= 0 {
		maxDur = DefaultStreamMaxDuration
	}
	return &GeminiProvider{
		baseURL:     baseURL,
		client:      client,
		redactor:    cfg.Redactor,
		idleTimeout: idle,
		maxDuration: maxDur,
	}
}

func (p *GeminiProvider) Kind() ProviderKind {
	return ProviderGemini
}

func (p *GeminiProvider) endpointURL(model string) string {
	escapedModel := url.PathEscape(strings.TrimPrefix(model, "models/"))
	prefix := p.baseURL
	if !strings.HasSuffix(prefix, "/v1beta") && !strings.HasSuffix(prefix, "/v1alpha") {
		prefix += "/v1beta"
	}
	return fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", prefix, escapedModel)
}

type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Thought          bool                    `json:"thought,omitempty"`
	Text             string                  `json:"text,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations,omitempty"`
}

type geminiFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type geminiGenerationConfig struct {
	Temperature     *float64              `json:"temperature,omitempty"`
	MaxOutputTokens int                   `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiThinkingConfig struct {
	IncludeThoughts bool `json:"includeThoughts,omitempty"`
	ThinkingBudget  *int `json:"thinkingBudget,omitempty"`
}

type geminiStreamResponse struct {
	Candidates []struct {
		Content *struct {
			Role  string       `json:"role"`
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func (p *GeminiProvider) StreamTurn(ctx context.Context, req TurnRequest) (<-chan StreamChunk, error) {
	if req.Model == "" {
		return nil, &ProviderError{Provider: ProviderGemini, Message: "model must not be empty"}
	}

	payload := buildGeminiRequest(req)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini request: %w", err)
	}

	streamCtx, cancelStream, cleanupStream := withStreamTimeouts(ctx, p.idleTimeout, p.maxDuration)

	httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, p.endpointURL(req.Model), bytes.NewReader(body))
	if err != nil {
		cleanupStream()
		return nil, fmt.Errorf("build gemini http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if req.APIKey != "" {
		httpReq.Header.Set("x-goog-api-key", req.APIKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		cleanupStream()
		msg := err.Error()
		if p.redactor != nil {
			msg = p.redactor.Redact(msg)
		}
		return nil, &ProviderError{Provider: ProviderGemini, Retryable: true, Message: msg}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		cleanupStream()
		return nil, readHTTPError(ProviderGemini, resp, p.redactor)
	}

	ch := make(chan StreamChunk, 32)
	go func() {
		defer cleanupStream()
		defer resp.Body.Close()
		defer close(ch)
		p.consumeSSE(ctx, streamCtx, cancelStream, resp, ch)
	}()
	return ch, nil
}

func (p *GeminiProvider) consumeSSE(parentCtx, streamCtx context.Context, cancelStream func(error), resp *http.Response, ch chan<- StreamChunk) {
	var finishReason string
	err := readSSEEvents(streamCtx, resp.Body, p.idleTimeout, cancelStream, func(data []byte) error {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			return nil
		}

		var ev geminiStreamResponse
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return fmt.Errorf("decode gemini sse chunk: %w", err)
		}
		if ev.Error != nil {
			msg := ev.Error.Message
			if p.redactor != nil {
				msg = p.redactor.Redact(msg)
			}
			return &ProviderError{
				Provider:   ProviderGemini,
				StatusCode: ev.Error.Code,
				Retryable:  ev.Error.Code == 429 || ev.Error.Code >= 500,
				Message:    msg,
			}
		}

		if ev.UsageMetadata != nil {
			if !sendChunk(parentCtx, ch, StreamChunk{
				Type: ChunkUsage,
				Usage: &Usage{
					InputTokens:  ev.UsageMetadata.PromptTokenCount,
					OutputTokens: ev.UsageMetadata.CandidatesTokenCount + ev.UsageMetadata.ThoughtsTokenCount,
					CachedTokens: ev.UsageMetadata.CachedContentTokenCount,
				},
			}) {
				return context.Canceled
			}
		}

		if len(ev.Candidates) > 0 {
			cand := ev.Candidates[0]
			if cand.FinishReason != "" {
				finishReason = cand.FinishReason
			}
			if cand.Content != nil {
				for _, part := range cand.Content.Parts {
					if part.FunctionCall != nil {
						args := bytes.TrimSpace(part.FunctionCall.Args)
						if len(args) == 0 {
							args = json.RawMessage(`{}`)
						}
						tc := &ToolCall{
							ID:               part.FunctionCall.ID,
							Name:             part.FunctionCall.Name,
							Arguments:        args,
							ThoughtSignature: part.ThoughtSignature,
						}
						if !sendChunk(parentCtx, ch, StreamChunk{
							Type:             ChunkToolCall,
							ThoughtSignature: part.ThoughtSignature,
							ToolCall:         tc,
						}) {
							return context.Canceled
						}
						continue
					}
					if part.Thought {
						if part.Text != "" || part.ThoughtSignature != "" {
							if !sendChunk(parentCtx, ch, StreamChunk{
								Type:             ChunkReasoningDelta,
								Delta:            part.Text,
								ThoughtSignature: part.ThoughtSignature,
							}) {
								return context.Canceled
							}
						}
						continue
					}
					if part.Text != "" || part.ThoughtSignature != "" {
						if !sendChunk(parentCtx, ch, StreamChunk{
							Type:             ChunkTextDelta,
							Delta:            part.Text,
							ThoughtSignature: part.ThoughtSignature,
						}) {
							return context.Canceled
						}
					}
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
			retryable := errors.Is(err, errStreamIdleTimeout) || errors.Is(err, errStreamMaxDuration)
			pErr = &ProviderError{Provider: ProviderGemini, Retryable: retryable, Message: msg}
		}
		sendChunk(parentCtx, ch, StreamChunk{
			Type: ChunkError,
			Err:  pErr,
		})
		return
	}

	sendChunk(parentCtx, ch, StreamChunk{
		Type:       ChunkDone,
		StopReason: finishReason,
	})
}

func buildGeminiRequest(req TurnRequest) geminiRequest {
	var sysParts []geminiPart
	var contents []geminiContent

	for _, msg := range req.Messages {
		switch msg.Role {
		case RoleSystem:
			for _, part := range msg.Parts {
				if part.Kind == PartText && part.Text != "" {
					sysParts = append(sysParts, geminiPart{Text: part.Text})
				}
			}
		case RoleUser:
			var parts []geminiPart
			for _, part := range msg.Parts {
				if part.Kind == PartText {
					parts = append(parts, geminiPart{Text: part.Text})
				}
			}
			if len(parts) > 0 {
				contents = append(contents, geminiContent{
					Role:  "user",
					Parts: parts,
				})
			}
		case RoleAssistant:
			var parts []geminiPart
			for _, part := range msg.Parts {
				switch part.Kind {
				case PartReasoning:
					parts = append(parts, geminiPart{
						Thought:          true,
						Text:             part.Text,
						ThoughtSignature: part.ThoughtSignature,
					})
				case PartText:
					parts = append(parts, geminiPart{
						Text:             part.Text,
						ThoughtSignature: part.ThoughtSignature,
					})
				case PartToolCall:
					if part.ToolCall != nil {
						sig := part.ToolCall.ThoughtSignature
						if sig == "" {
							sig = part.ThoughtSignature
						}
						args := bytes.TrimSpace(part.ToolCall.Arguments)
						if len(args) == 0 {
							args = json.RawMessage(`{}`)
						}
						parts = append(parts, geminiPart{
							ThoughtSignature: sig,
							FunctionCall: &geminiFunctionCall{
								ID:   part.ToolCall.ID,
								Name: part.ToolCall.Name,
								Args: args,
							},
						})
					}
				}
			}
			if len(parts) > 0 {
				contents = append(contents, geminiContent{
					Role:  "model",
					Parts: parts,
				})
			}
		case RoleToolResult:
			var parts []geminiPart
			for _, part := range msg.Parts {
				if part.Kind == PartToolResult && part.ToolResult != nil {
					parts = append(parts, geminiPart{
						FunctionResponse: &geminiFunctionResponse{
							ID:       part.ToolResult.CallID,
							Name:     part.ToolResult.Name,
							Response: wrapGeminiFunctionResponse(part.ToolResult.Content, part.ToolResult.IsError),
						},
					})
				}
			}
			if len(parts) > 0 {
				// Coalesce consecutive tool_result messages into one "user" content block.
				if len(contents) > 0 && contents[len(contents)-1].Role == "user" &&
					len(contents[len(contents)-1].Parts) > 0 &&
					contents[len(contents)-1].Parts[0].FunctionResponse != nil {
					contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, parts...)
				} else {
					contents = append(contents, geminiContent{
						Role:  "user",
						Parts: parts,
					})
				}
			}
		}
	}

	out := geminiRequest{
		Contents: contents,
	}
	if len(sysParts) > 0 {
		out.SystemInstruction = &geminiContent{Parts: sysParts}
	}
	if len(req.Tools) > 0 {
		sorted := make([]ToolDefinition, len(req.Tools))
		copy(sorted, req.Tools)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].Name < sorted[j].Name
		})
		decls := make([]geminiFunctionDecl, 0, len(sorted))
		for _, t := range sorted {
			decls = append(decls, geminiFunctionDecl{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  SanitizeGeminiSchema(t.Parameters),
			})
		}
		out.Tools = []geminiTool{{FunctionDeclarations: decls}}
	}

	var genCfg geminiGenerationConfig
	hasGenCfg := false
	if req.Temperature != nil {
		genCfg.Temperature = req.Temperature
		hasGenCfg = true
	}
	if req.MaxTokens > 0 {
		genCfg.MaxOutputTokens = req.MaxTokens
		hasGenCfg = true
	}
	if req.ThinkingBudget != nil || req.ReasoningEffort != "" {
		tc := &geminiThinkingConfig{IncludeThoughts: true}
		if req.ThinkingBudget != nil {
			b := *req.ThinkingBudget
			tc.ThinkingBudget = &b
		} else if b, ok := mapReasoningEffortToBudget(req.ReasoningEffort); ok {
			tc.ThinkingBudget = &b
		}
		genCfg.ThinkingConfig = tc
		hasGenCfg = true
	}
	if hasGenCfg {
		out.GenerationConfig = &genCfg
	}

	return out
}

func mapReasoningEffortToBudget(effort string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 1024, true
	case "medium":
		return 8192, true
	case "high":
		return 24576, true
	default:
		return 0, false
	}
}

func wrapGeminiFunctionResponse(raw json.RawMessage, isError bool) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		return trimmed
	}
	key := "result"
	if isError {
		key = "error"
	}
	var val any
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &val) == nil {
		b, _ := json.Marshal(map[string]any{key: val})
		return b
	}
	b, _ := json.Marshal(map[string]any{key: string(raw)})
	return b
}
