package vault

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const redactedMarker = "[REDACTED]"

var (
	secretPatterns = []*regexp.Regexp{
		regexp.MustCompile(`sk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`gsk_[A-Za-z0-9_]{16,}`),
		regexp.MustCompile(`AIza[0-9A-Za-z_-]{20,}`),
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9_]{20,}`),
	}
	bearerPattern  = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?bearer\s+|bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	envPassPattern = regexp.MustCompile(`(VASK_VAULT_PASSPHRASE\s*=\s*)([^\s"']+)`)
)

// Redactor deterministically scrubs known vault secrets and common API key patterns
// from strings, error messages, and JSON event payloads before persistence or broadcast.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string // sorted longest-first for deterministic prefix-safe replacement
	seen    map[string]struct{}
}

// NewRedactor constructs an empty Redactor.
func NewRedactor() *Redactor {
	return &Redactor{
		seen: make(map[string]struct{}),
	}
}

// Track registers a secret value for deterministic redaction.
// Values shorter than 6 bytes are ignored to prevent over-redacting common tokens.
func (r *Redactor) Track(secret string) {
	if r == nil || len(secret) < 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.seen[secret]; ok {
		return
	}
	r.seen[secret] = struct{}{}
	r.secrets = append(r.secrets, secret)
	sort.Slice(r.secrets, func(i, j int) bool {
		if len(r.secrets[i]) != len(r.secrets[j]) {
			return len(r.secrets[i]) > len(r.secrets[j])
		}
		return r.secrets[i] < r.secrets[j]
	})
}

// UntrackAll clears all dynamically tracked secret values (e.g., on vault lock).
// Wait: keeping tracked secrets or clearing? Wait: if a vault locks while a turn error
// still mentions an older key, actually keeping tracked hashes or clearing?
// Let's provide ResetSecrets if needed, though keeping known secret patterns during daemon
// lifetime prevents post-lock leakage; we don't store plaintext secrets outside Redactor or we can clear on Close.
func (r *Redactor) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.secrets = nil
	r.seen = make(map[string]struct{})
	r.mu.Unlock()
}

// Redact scrubs all tracked secrets and known API key patterns from input.
func (r *Redactor) Redact(input string) string {
	if input == "" {
		return ""
	}
	out := input
	if r != nil {
		r.mu.RLock()
		secrets := make([]string, len(r.secrets))
		copy(secrets, r.secrets)
		r.mu.RUnlock()

		for _, sec := range secrets {
			if strings.Contains(out, sec) {
				out = strings.ReplaceAll(out, sec, redactedMarker)
			}
		}
	}
	for _, pat := range secretPatterns {
		out = pat.ReplaceAllString(out, redactedMarker)
	}
	out = bearerPattern.ReplaceAllString(out, "${1}"+redactedMarker)
	out = envPassPattern.ReplaceAllString(out, "${1}"+redactedMarker)
	return out
}

// RedactError returns a redacted error message string, or "" if err is nil.
func (r *Redactor) RedactError(err error) string {
	if err == nil {
		return ""
	}
	return r.Redact(err.Error())
}

// RedactJSON scrubs string values inside a JSON payload while preserving valid JSON syntax.
func (r *Redactor) RedactJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		// Fallback to string redaction if not valid JSON.
		b, _ := json.Marshal(r.Redact(string(raw)))
		return b
	}
	cleaned := r.redactValue(v)
	b, err := json.Marshal(cleaned)
	if err != nil {
		return raw
	}
	return b
}

func (r *Redactor) redactValue(v any) any {
	switch val := v.(type) {
	case string:
		return r.Redact(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = r.redactValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[r.Redact(k)] = r.redactValue(item)
		}
		return out
	default:
		return v
	}
}
