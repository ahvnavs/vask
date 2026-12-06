package mcpclient

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	maxToolNameLen    = 64
	maxResultBytes    = 64 * 1024
	maxContentPreview = 60 * 1024
)

// SanitizeToolName formats an MCP server + tool pair as `mcp__<server>__<tool>`
// conforming to OpenAI and Gemini function-name rules: [a-zA-Z0-9_-]{1,64}.
func SanitizeToolName(serverName, toolName string) string {
	srv := sanitizeIdentPart(serverName, "server")
	tool := sanitizeIdentPart(toolName, "tool")
	full := "mcp__" + srv + "__" + tool
	if len(full) <= maxToolNameLen {
		return full
	}
	return truncateNameWithHash(full, serverName+"\x00"+toolName)
}

// DisambiguateToolName appends a deterministic short hash suffix when a sanitized
// tool name collides with an already-registered tool in the active table.
func DisambiguateToolName(base, serverName, toolName string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 0; i < 1000; i++ {
		seed := fmt.Sprintf("%s\x00%s\x00%d", serverName, toolName, i)
		cand := truncateNameWithHash(base, seed)
		if !used[cand] {
			return cand
		}
	}
	return base
}

func truncateNameWithHash(base, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	suffix := "_" + hex.EncodeToString(sum[:])[:6]
	keep := maxToolNameLen - len(suffix)
	if keep < 1 {
		return suffix[:maxToolNameLen]
	}
	prefix := base
	if len(prefix) > keep {
		prefix = prefix[:keep]
	}
	prefix = strings.TrimRight(prefix, "_-")
	if prefix == "" {
		prefix = "mcp"
		if len(prefix) > keep {
			prefix = prefix[:keep]
		}
	}
	return prefix + suffix
}

func sanitizeIdentPart(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(s))
	lastUnderscore := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isValid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-'
		if isValid {
			b.WriteByte(c)
			lastUnderscore = (c == '_')
		} else if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return fallback
	}
	return out
}

// NormalizeInputSchema converts an MCP Tool.InputSchema (any) into a clean JSON Schema
// object suitable for OpenAI-compatible and Gemini LLM tool declarations.
func NormalizeInputSchema(raw any) json.RawMessage {
	defaultSchema := json.RawMessage(`{"type":"object","properties":{}}`)
	if raw == nil {
		return defaultSchema
	}

	var b []byte
	switch v := raw.(type) {
	case json.RawMessage:
		b = v
	case []byte:
		b = v
	default:
		var err error
		b, err = json.Marshal(v)
		if err != nil {
			return defaultSchema
		}
	}

	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
		return defaultSchema
	}

	if _, hasType := obj["type"]; !hasType {
		obj["type"] = "object"
	}
	if t, ok := obj["type"].(string); ok && t == "object" {
		if _, hasProps := obj["properties"]; !hasProps {
			obj["properties"] = map[string]any{}
		}
	}

	out, err := json.Marshal(obj)
	if err != nil {
		return defaultSchema
	}
	return out
}

// TruncateUTF8Bytes truncates s to at most maxBytes without splitting a UTF-8 rune.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
