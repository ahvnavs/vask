package daemon

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/vault"
)

const (
	maxContextMentions     = 8
	maxContextPerFileBytes = 24 * 1024
	maxContextTotalBytes   = 64 * 1024
	maxRepoMapBytes        = 2048
)

type contextMention struct {
	Path      string
	IsDirHint bool
	Explicit  bool
}

// ExtractContextMentions parses `@path/to/file` and `@dir/` references from a user prompt.
// Email addresses (e.g. user@example.com) are ignored by requiring `@` to be at the start
// of the prompt or preceded by whitespace / opening punctuation.
func ExtractContextMentions(prompt string) []contextMention {
	// When piped stdin is attached as `<stdin>...</stdin>`, do not treat `@tokens` inside
	// arbitrary log/diff output as workspace file mentions.
	if idx := strings.Index(prompt, "\n\n<stdin"); idx >= 0 {
		prompt = prompt[:idx]
	}
	if !strings.ContainsRune(prompt, '@') {
		return nil
	}
	var out []contextMention
	seen := make(map[string]bool)

	for i := 0; i < len(prompt); i++ {
		if prompt[i] != '@' {
			continue
		}
		if i > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(prompt[:i])
			if !isMentionBoundaryBefore(prevRune) {
				continue
			}
		}
		start := i + 1
		if start >= len(prompt) {
			continue
		}
		var cleaned string
		quoted := prompt[start] == '"'
		if quoted {
			literal, err := strconv.QuotedPrefix(prompt[start:])
			if err != nil {
				continue
			}
			cleaned, err = strconv.Unquote(literal)
			if err != nil {
				continue
			}
			i = start + len(literal) - 1
		} else {
			end := start
			for end < len(prompt) && !isMentionDelimiter(prompt[end]) {
				end++
			}
			cleaned = trimTrailingMentionPunct(prompt[start:end])
			i = end - 1
		}
		if cleaned == "" {
			continue
		}
		isDir := strings.HasSuffix(cleaned, "/")
		norm := strings.TrimPrefix(cleaned, "./")
		if isDir && norm != "/" {
			norm = strings.TrimRight(norm, "/")
			if norm == "" {
				norm = "."
			}
		}
		if norm == "" {
			continue
		}
		key := norm
		if isDir {
			key += "/"
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, contextMention{
			Path:      norm,
			IsDirHint: isDir,
			Explicit:  quoted || looksLikePathToken(cleaned),
		})
		if len(out) >= maxContextMentions {
			break
		}
	}
	return out
}

func isMentionBoundaryBefore(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '(', '[', '{', '"', '\'', ',', ':':
		return true
	default:
		return false
	}
}

func isMentionDelimiter(b byte) bool {
	if b <= ' ' {
		return true
	}
	switch b {
	case ',', ';', ')', ']', '}', '"', '\'', '`', '<', '>':
		return true
	default:
		return false
	}
}

func trimTrailingMentionPunct(s string) string {
	for len(s) > 0 {
		last := s[len(s)-1]
		if last == '.' || last == ':' || last == '?' || last == '!' {
			if last == '.' && (s == "." || s == ".." || strings.HasSuffix(s, "/.") || strings.HasSuffix(s, "/..")) {
				break
			}
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

func looksLikePathToken(tok string) bool {
	return strings.Contains(tok, "/") || strings.Contains(tok, ".") || strings.Contains(tok, `\`)
}

// ResolveTurnContextMentions resolves explicit TurnAttachments and inline `@file` / `@dir/`
// mentions strictly through vask-runner so Landlock and path containment always apply.
func ResolveTurnContextMentions(
	ctx context.Context,
	runner *ipc.RunnerClient,
	redactor *vault.Redactor,
	prompt string,
	attachments []ipc.TurnAttachment,
) string {
	if runner == nil {
		return ""
	}

	var queue []contextMention
	seen := make(map[string]bool)
	for _, att := range attachments {
		if len(queue) >= maxContextMentions {
			break
		}
		p := strings.TrimSpace(att.Path)
		if p == "" {
			continue
		}
		isDir := att.Type == "dir_ref" || strings.HasSuffix(p, "/")
		norm := strings.TrimRight(p, "/")
		if norm == "" {
			norm = "."
		}
		key := fmt.Sprintf("%v:%s", isDir, norm)
		if !seen[key] {
			seen[key] = true
			queue = append(queue, contextMention{Path: norm, IsDirHint: isDir, Explicit: true})
		}
	}
	for _, m := range ExtractContextMentions(prompt) {
		if len(queue) >= maxContextMentions {
			break
		}
		key := fmt.Sprintf("%v:%s", m.IsDirHint, m.Path)
		if !seen[key] {
			seen[key] = true
			queue = append(queue, m)
		}
	}
	if len(queue) == 0 {
		return ""
	}

	const mentionWrapperAllowance = 160
	var b strings.Builder
	totalBytes := 0
	for _, item := range queue {
		if totalBytes >= maxContextTotalBytes {
			break
		}
		remain := maxContextTotalBytes - totalBytes - mentionWrapperAllowance
		if remain <= 0 {
			break
		}
		perCap := maxContextPerFileBytes
		if remain < perCap {
			perCap = remain
		}

		block := resolveSingleContextMention(ctx, runner, redactor, item, perCap)
		if block == "" {
			continue
		}
		if totalBytes+len(block) > maxContextTotalBytes {
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(block)
		totalBytes += len(block)
	}
	return b.String()
}

func resolveSingleContextMention(ctx context.Context, runner *ipc.RunnerClient, redactor *vault.Redactor, item contextMention, maxBytes int) string {
	redact := func(s string) string {
		if redactor == nil {
			return s
		}
		return redactor.Redact(s)
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if item.IsDirHint {
		depth := 2
		maxEntries := 100
		res, err := runner.FSList(callCtx, ipc.FSListParams{
			Path:       item.Path,
			Depth:      &depth,
			MaxEntries: &maxEntries,
		})
		if err != nil {
			if item.Explicit {
				return fmt.Sprintf("<workspace_context type=\"dir\" path=%q error=%q />", item.Path, redact(err.Error()))
			}
			return ""
		}
		listing := redact(formatDirListingForContext(res, maxBytes))
		return fmt.Sprintf("<workspace_context type=\"dir\" path=%q truncated=\"%v\">\n%s\n</workspace_context>", res.Path, res.Truncated, listing)
	}

	maxB := maxBytes
	readRes, err := runner.FSRead(callCtx, ipc.FSReadParams{
		Path:     item.Path,
		MaxBytes: &maxB,
	})
	if err == nil {
		return fmt.Sprintf("<workspace_context type=\"file\" path=%q lines=\"%d\" truncated=\"%v\">\n%s\n</workspace_context>",
			readRes.Path, readRes.TotalLines, readRes.Truncated, redact(strings.TrimRight(readRes.Content, "\n")))
	}

	// If path is actually a directory referenced without trailing slash, try FSList.
	if strings.Contains(strings.ToLower(err.Error()), "not a regular file") {
		depth := 2
		maxEntries := 100
		if listRes, lerr := runner.FSList(callCtx, ipc.FSListParams{
			Path:       item.Path,
			Depth:      &depth,
			MaxEntries: &maxEntries,
		}); lerr == nil {
			listing := redact(formatDirListingForContext(listRes, maxBytes))
			return fmt.Sprintf("<workspace_context type=\"dir\" path=%q truncated=\"%v\">\n%s\n</workspace_context>", listRes.Path, listRes.Truncated, listing)
		}
	}

	if item.Explicit {
		return fmt.Sprintf("<workspace_context type=\"file\" path=%q error=%q />", item.Path, redact(err.Error()))
	}
	return ""
}

func formatDirListingForContext(res *ipc.FSListResult, maxBytes int) string {
	if res == nil || len(res.Entries) == 0 {
		return "(empty directory)"
	}
	var b strings.Builder
	for _, e := range res.Entries {
		p := e.Path
		if p == "" {
			p = e.Name
		}
		line := p
		if e.Kind == "dir" {
			line += "/"
		}
		if b.Len()+len(line)+1 > maxBytes {
			b.WriteString("... (truncated)")
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

// BuildRepoMap creates a compact top-level repository outline via vask-runner fs.list
// to orient the model on initial non-greeting turns without touching the system prompt.
func BuildRepoMap(ctx context.Context, runner *ipc.RunnerClient) string {
	if runner == nil {
		return ""
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	depth := 2
	maxEntries := 80
	res, err := runner.FSList(callCtx, ipc.FSListParams{
		Path:       ".",
		Depth:      &depth,
		MaxEntries: &maxEntries,
	})
	if err != nil || res == nil || len(res.Entries) == 0 {
		return ""
	}

	var b strings.Builder
	for _, e := range res.Entries {
		p := e.Path
		if p == "" {
			p = e.Name
		}
		if shouldSkipRepoMapEntry(p) {
			continue
		}
		line := p
		if e.Kind == "dir" {
			line += "/"
		}
		if b.Len()+len(line)+1 > maxRepoMapBytes {
			b.WriteString("...\n")
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	body := strings.TrimSpace(b.String())
	if body == "" {
		return ""
	}
	return "<repo_map>\n" + body + "\n</repo_map>"
}

func shouldSkipRepoMapEntry(rel string) bool {
	clean := path.Clean(rel)
	first := strings.SplitN(clean, "/", 2)[0]
	switch first {
	case "node_modules", "target", ".venv", "__pycache__", ".cache", "dist":
		return true
	default:
		return false
	}
}
