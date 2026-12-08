package llm

import (
	"bytes"
	"encoding/json"
	"strings"
)

var geminiUnsupportedSchemaKeys = map[string]bool{
	"$schema":               true,
	"$id":                   true,
	"$defs":                 true,
	"definitions":           true,
	"$ref":                  true,
	"$comment":              true,
	"$vocabulary":           true,
	"$anchor":               true,
	"$dynamicRef":           true,
	"$dynamicAnchor":        true,
	"additionalProperties":  true,
	"unevaluatedProperties": true,
	"propertyNames":         true,
	"patternProperties":     true,
	"examples":              true,
	"default":               true,
	"title":                 true,
	"readOnly":              true,
	"writeOnly":             true,
	"deprecated":            true,
	"exclusiveMinimum":      true,
	"exclusiveMaximum":      true,
	"multipleOf":            true,
	"contentEncoding":       true,
	"contentMediaType":      true,
}

// SanitizeGeminiSchema removes JSON Schema keywords rejected by the Gemini API
// (such as $schema, additionalProperties, $defs, etc.) while preserving structure.
func SanitizeGeminiSchema(raw json.RawMessage) json.RawMessage {
	defaultSchema := json.RawMessage(`{"type":"object","properties":{}}`)
	if len(raw) == 0 {
		return defaultSchema
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return defaultSchema
	}
	cleaned := sanitizeGeminiSchemaNode(root, true)
	out, err := json.Marshal(cleaned)
	if err != nil {
		return defaultSchema
	}
	return out
}

func sanitizeGeminiSchemaNode(node map[string]any, isRoot bool) map[string]any {
	out := make(map[string]any, len(node))
	for k, v := range node {
		if geminiUnsupportedSchemaKeys[k] {
			continue
		}
		switch k {
		case "const":
			if _, hasEnum := node["enum"]; !hasEnum {
				out["enum"] = []any{v}
			}
		case "type":
			switch tv := v.(type) {
			case string:
				trimmed := strings.TrimSpace(tv)
				if trimmed == "null" {
					out["nullable"] = true
				} else if trimmed != "" {
					out["type"] = trimmed
				}
			case []any:
				var chosen string
				nullable := false
				for _, item := range tv {
					s, ok := item.(string)
					if !ok {
						continue
					}
					if s == "null" {
						nullable = true
					} else if chosen == "" {
						chosen = s
					}
				}
				if chosen != "" {
					out["type"] = chosen
				}
				if nullable {
					out["nullable"] = true
				}
			}
		case "properties":
			if props, ok := v.(map[string]any); ok {
				cleanedProps := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm, ok := pv.(map[string]any); ok {
						cleanedProps[pk] = sanitizeGeminiSchemaNode(pm, false)
					}
				}
				out["properties"] = cleanedProps
			}
		case "items":
			if itemMap, ok := v.(map[string]any); ok {
				out["items"] = sanitizeGeminiSchemaNode(itemMap, false)
			}
		case "anyOf", "oneOf", "allOf":
			if arr, ok := v.([]any); ok {
				cleanedArr := make([]map[string]any, 0, len(arr))
				sawNull := false
				for _, item := range arr {
					if m, ok := item.(map[string]any); ok {
						cm := sanitizeGeminiSchemaNode(m, false)
						if isNullOnlySchema(cm) {
							sawNull = true
							continue
						}
						cleanedArr = append(cleanedArr, cm)
					}
				}
				if len(cleanedArr) == 1 && sawNull && (k == "anyOf" || k == "oneOf") {
					// Collapse nullable single-type union into the inner schema with nullable: true.
					for ck, cv := range cleanedArr[0] {
						out[ck] = cv
					}
					out["nullable"] = true
				} else if len(cleanedArr) > 0 {
					asAny := make([]any, len(cleanedArr))
					for i, cm := range cleanedArr {
						if sawNull && (k == "anyOf" || k == "oneOf") {
							cm["nullable"] = true
						}
						asAny[i] = cm
					}
					out[k] = asAny
				}
			}
		default:
			out[k] = v
		}
	}

	if reqRaw, hasReq := out["required"]; hasReq {
		if props, hasProps := out["properties"].(map[string]any); hasProps {
			if reqArr, ok := reqRaw.([]any); ok {
				filtered := make([]any, 0, len(reqArr))
				for _, r := range reqArr {
					if rs, ok := r.(string); ok {
						if _, exists := props[rs]; exists {
							filtered = append(filtered, rs)
						}
					}
				}
				if len(filtered) > 0 {
					out["required"] = filtered
				} else {
					delete(out, "required")
				}
			}
		}
	}

	if isRoot {
		if _, hasType := out["type"]; !hasType {
			out["type"] = "object"
		}
		if t, ok := out["type"].(string); ok && t == "object" {
			if _, hasProps := out["properties"]; !hasProps {
				out["properties"] = map[string]any{}
			}
		}
	}
	return out
}

func isNullOnlySchema(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	if _, hasType := m["type"]; hasType {
		return false
	}
	if _, hasProps := m["properties"]; hasProps {
		return false
	}
	if _, hasItems := m["items"]; hasItems {
		return false
	}
	if _, hasEnum := m["enum"]; hasEnum {
		return false
	}
	nullable, ok := m["nullable"].(bool)
	return ok && nullable
}

var openAIStrippedSchemaKeys = map[string]bool{
	"$schema":               true,
	"$id":                   true,
	"$comment":              true,
	"$vocabulary":           true,
	"$anchor":               true,
	"$dynamicRef":           true,
	"$dynamicAnchor":        true,
	"title":                 true,
	"default":               true,
	"examples":              true,
	"readOnly":              true,
	"writeOnly":             true,
	"deprecated":            true,
	"additionalProperties":  true,
	"unevaluatedProperties": true,
}

// CompactOpenAISchema strips non-essential JSON Schema metadata, omits empty optional
// fields (empty description, properties, required, enum), collapses type unions into
// a single primary type, and serializes compact JSON for small/local model compatibility.
func CompactOpenAISchema(raw json.RawMessage) json.RawMessage {
	defaultSchema := json.RawMessage(`{"type":"object"}`)
	if len(bytes.TrimSpace(raw)) == 0 {
		return defaultSchema
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return defaultSchema
	}
	cleaned := compactOpenAISchemaNode(root, true)
	out, err := json.Marshal(cleaned)
	if err != nil {
		return defaultSchema
	}
	return out
}

func compactOpenAISchemaNode(node map[string]any, isRoot bool) map[string]any {
	out := make(map[string]any, len(node))
	for k, v := range node {
		if openAIStrippedSchemaKeys[k] {
			continue
		}
		switch k {
		case "description":
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out["description"] = trimmed
				}
			}
		case "type":
			switch tv := v.(type) {
			case string:
				if trimmed := strings.TrimSpace(tv); trimmed != "" {
					out["type"] = trimmed
				}
			case []any:
				for _, item := range tv {
					s, ok := item.(string)
					if !ok {
						continue
					}
					trimmed := strings.TrimSpace(s)
					if trimmed != "" && trimmed != "null" {
						out["type"] = trimmed
						break
					}
				}
			}
		case "properties":
			if props, ok := v.(map[string]any); ok && len(props) > 0 {
				cleanedProps := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm, ok := pv.(map[string]any); ok {
						cleanedProps[pk] = compactOpenAISchemaNode(pm, false)
					}
				}
				if len(cleanedProps) > 0 {
					out["properties"] = cleanedProps
				}
			}
		case "items":
			if itemMap, ok := v.(map[string]any); ok && len(itemMap) > 0 {
				out["items"] = compactOpenAISchemaNode(itemMap, false)
			}
		case "required", "enum":
			if arr, ok := v.([]any); ok && len(arr) > 0 {
				out[k] = arr
			}
		case "anyOf", "oneOf", "allOf":
			if arr, ok := v.([]any); ok && len(arr) > 0 {
				cleanedArr := make([]any, 0, len(arr))
				for _, item := range arr {
					if m, ok := item.(map[string]any); ok && len(m) > 0 {
						cleanedArr = append(cleanedArr, compactOpenAISchemaNode(m, false))
					}
				}
				if len(cleanedArr) > 0 {
					out[k] = cleanedArr
				}
			}
		default:
			if v != nil {
				out[k] = v
			}
		}
	}

	if reqRaw, hasReq := out["required"]; hasReq {
		if props, hasProps := out["properties"].(map[string]any); hasProps {
			if reqArr, ok := reqRaw.([]any); ok {
				filtered := make([]any, 0, len(reqArr))
				for _, r := range reqArr {
					if rs, ok := r.(string); ok {
						if _, exists := props[rs]; exists {
							filtered = append(filtered, rs)
						}
					}
				}
				if len(filtered) > 0 {
					out["required"] = filtered
				} else {
					delete(out, "required")
				}
			}
		} else {
			delete(out, "required")
		}
	}

	if isRoot {
		if _, hasType := out["type"]; !hasType {
			out["type"] = "object"
		}
	}
	return out
}
