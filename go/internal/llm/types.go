package llm

import (
	"context"
	"encoding/json"
	"fmt"
)

// ProviderKind identifies an implemented LLM wire adapter.
type ProviderKind string

const (
	ProviderOpenAICompat ProviderKind = "openai_compat"
	ProviderAnthropic    ProviderKind = "anthropic"
	ProviderGemini       ProviderKind = "gemini"
)

// Role identifies the speaker/purpose of a normalized conversation message.
type Role string

const (
	RoleSystem     Role = "system"
	RoleUser       Role = "user"
	RoleAssistant  Role = "assistant"
	RoleToolResult Role = "tool_result"
)

// PartKind identifies the content kind of a normalized message part.
type PartKind string

const (
	PartText       PartKind = "text"
	PartReasoning  PartKind = "reasoning"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
)

// Part represents a single ordered element in a normalized message, preserving
// opaque provider metadata (such as Gemini thoughtSignature) across turns.
type Part struct {
	Kind             PartKind        `json:"kind"`
	Text             string          `json:"text,omitempty"`
	ToolCall         *ToolCall       `json:"toolCall,omitempty"`
	ToolResult       *ToolResult     `json:"toolResult,omitempty"`
	ThoughtSignature string          `json:"thoughtSignature,omitempty"`
	ProviderMeta     json.RawMessage `json:"providerMeta,omitempty"`
}

// ToolCall represents a normalized model-proposed tool invocation.
type ToolCall struct {
	ID               string          `json:"id,omitempty"`
	Name             string          `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
	ThoughtSignature string          `json:"thoughtSignature,omitempty"`
	ProviderMeta     json.RawMessage `json:"providerMeta,omitempty"`
}

// ToolResult represents the output returned to the model for a tool call.
type ToolResult struct {
	CallID  string          `json:"callId,omitempty"`
	Name    string          `json:"name"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"isError,omitempty"`
}

// Message is a normalized multi-part message in a turn conversation.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// TextMessage constructs a single-part text message.
func TextMessage(role Role, text string) Message {
	return Message{
		Role: role,
		Parts: []Part{
			{Kind: PartText, Text: text},
		},
	}
}

// ToolDefinition describes a tool JSON Schema exposed to the LLM.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// TurnRequest is the normalized input to Provider.StreamTurn.
type TurnRequest struct {
	Model           string           `json:"model"`
	Messages        []Message        `json:"messages"`
	Tools           []ToolDefinition `json:"tools,omitempty"`
	Temperature     *float64         `json:"temperature,omitempty"`
	MaxTokens       int              `json:"maxTokens,omitempty"`
	ReasoningEffort string           `json:"reasoningEffort,omitempty"`
	ThinkingBudget  *int             `json:"thinkingBudget,omitempty"`
	APIKey          string           `json:"-"` // Never serialize API keys
}

// ChunkType classifies a normalized stream event.
type ChunkType string

const (
	ChunkTextDelta      ChunkType = "stream.text_delta"
	ChunkReasoningDelta ChunkType = "stream.reasoning_delta"
	ChunkToolCall       ChunkType = "stream.tool_call_ready"
	ChunkUsage          ChunkType = "stream.usage"
	ChunkDone           ChunkType = "stream.done"
	ChunkError          ChunkType = "stream.error"
)

// Usage tracks token accounting reported by the provider.
type Usage struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	CachedTokens int64 `json:"cachedTokens"`
}

// StreamChunk represents one incremental item emitted by Provider.StreamTurn.
type StreamChunk struct {
	Type             ChunkType       `json:"type"`
	Delta            string          `json:"delta,omitempty"`
	ThoughtSignature string          `json:"thoughtSignature,omitempty"`
	ProviderMeta     json.RawMessage `json:"providerMeta,omitempty"`
	ToolCall         *ToolCall       `json:"toolCall,omitempty"`
	Usage            *Usage          `json:"usage,omitempty"`
	StopReason       string          `json:"stopReason,omitempty"`
	Err              error           `json:"-"`
}

// ProviderError represents an upstream HTTP or streaming failure from an LLM endpoint.
type ProviderError struct {
	Provider   ProviderKind
	StatusCode int
	Retryable  bool
	Message    string
}

func (e *ProviderError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s provider error (status %d): %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s provider error: %s", e.Provider, e.Message)
}

// Provider is the model-neutral streaming adapter contract.
type Provider interface {
	Kind() ProviderKind
	StreamTurn(ctx context.Context, req TurnRequest) (<-chan StreamChunk, error)
}
