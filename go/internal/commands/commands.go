package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/vask-ai/vask/internal/config"
)

const maxCommandFileBytes = 128 * 1024

var builtinSlashCommands = map[string]bool{
	"help":      true,
	"mode":      true,
	"commands":  true,
	"sessions":  true,
	"models":    true,
	"mcp":       true,
	"agents":    true,
	"schedule":  true,
	"compact":   true,
	"diff":      true,
	"rewind":    true,
	"model":     true,
	"approval":  true,
	"reasoning": true,
	"copy":      true,
	"cancel":    true,
	"detach":    true,
	"quit":      true,
	"exit":      true,
}

// Command represents a reusable markdown prompt pattern from ~/.config/vask/commands/*.md
// or <workspace>/.vask/commands/*.md.
type Command struct {
	Name        string
	Description string
	Mode        string // optional mode hint from frontmatter
	Source      string // "user" or "workspace"
	Path        string
	Template    string
}

// Expand substitutes `{{input}}` (and `{{ input }}`) with input.
// If the template contains no `{{input}}` placeholder and input is non-empty,
// input is appended cleanly at the end.
func (c Command) Expand(input string) string {
	body := strings.TrimSpace(c.Template)
	trimmedIn := strings.TrimSpace(input)

	hasPlaceholder := strings.Contains(body, "{{input}}") || strings.Contains(body, "{{ input }}")
	if hasPlaceholder {
		replacer := strings.NewReplacer("{{input}}", trimmedIn, "{{ input }}", trimmedIn)
		return strings.TrimSpace(replacer.Replace(body))
	}
	if trimmedIn == "" {
		return body
	}
	if body == "" {
		return trimmedIn
	}
	return body + "\n\nInput:\n" + trimmedIn
}

// Discover loads custom markdown commands from <configDir>/commands/*.md and
// <workspaceRoot>/.vask/commands/*.md (with strict symlink containment inside workspaceRoot).
// Workspace commands cannot shadow built-in TUI slash commands.
func Discover(configDir, workspaceRoot string) ([]Command, []string) {
	if strings.TrimSpace(configDir) == "" {
		configDir = config.DefaultConfigDir()
	}

	byName := make(map[string]Command)
	var warnings []string

	userDir := filepath.Join(configDir, "commands")
	loadCommandsFromDir(userDir, "", "user", byName, &warnings)

	if strings.TrimSpace(workspaceRoot) != "" {
		canonWS := config.CanonicalWorkspaceRoot(workspaceRoot)
		if canonWS != "" {
			wsDir := filepath.Join(canonWS, ".vask", "commands")
			loadCommandsFromDir(wsDir, canonWS, "workspace", byName, &warnings)
		}
	}

	out := make([]Command, 0, len(byName))
	for _, c := range byName {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, warnings
}

// Lookup finds a custom command by name (case-insensitive, optional leading '/').
func Lookup(configDir, workspaceRoot, name string) (Command, bool, []string) {
	norm := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "/")))
	if norm == "" || builtinSlashCommands[norm] {
		return Command{}, false, nil
	}
	list, warnings := Discover(configDir, workspaceRoot)
	for _, c := range list {
		if c.Name == norm {
			return c, true, warnings
		}
	}
	return Command{}, false, warnings
}

// IsBuiltinSlashCommand reports whether name is reserved by built-in TUI slash commands.
func IsBuiltinSlashCommand(name string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "/")))
	return builtinSlashCommands[norm]
}

func loadCommandsFromDir(dir, canonWS, source string, dst map[string]Command, warnings *[]string) {
	open := os.OpenFile
	if canonWS != "" {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return
		}
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("skipped %s: %v", dir, err))
			return
		}
		if !isWithinRoot(canonWS, realDir) {
			*warnings = append(*warnings, fmt.Sprintf("blocked workspace commands dir %q resolving outside workspace", dir))
			return
		}
		dir = realDir
		root, err := os.OpenRoot(canonWS)
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("open workspace commands root %q: %v", canonWS, err))
			return
		}
		defer root.Close()
		open = func(name string, flag int, perm os.FileMode) (*os.File, error) {
			rel, err := filepath.Rel(canonWS, name)
			if err != nil {
				return nil, err
			}
			return root.OpenFile(rel, flag, perm)
		}
	}

	dirFile, err := open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	var entries []os.DirEntry
	if err == nil {
		entries, err = dirFile.ReadDir(-1)
		_ = dirFile.Close()
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			*warnings = append(*warnings, fmt.Sprintf("read commands dir %q: %v", dir, err))
		}
		return
	}

	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		base := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
		if !isValidCommandName(base) {
			*warnings = append(*warnings, fmt.Sprintf("ignored command %q: invalid command name", name))
			continue
		}
		if builtinSlashCommands[base] {
			*warnings = append(*warnings, fmt.Sprintf("ignored %s command %q: shadows built-in slash command", source, base))
			continue
		}

		fullPath := filepath.Join(dir, name)
		if canonWS != "" {
			realFile, err := filepath.EvalSymlinks(fullPath)
			if err != nil || !isWithinRoot(canonWS, realFile) {
				*warnings = append(*warnings, fmt.Sprintf("blocked workspace command %q resolving outside workspace", name))
				continue
			}
			fullPath = realFile
		}

		file, err := open(fullPath, unix.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("open command %q: %v", name, err))
			continue
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(file, maxCommandFileBytes+1))
		_ = file.Close()
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("read command %q: %v", name, err))
			continue
		}
		if len(raw) > maxCommandFileBytes {
			*warnings = append(*warnings, fmt.Sprintf("ignored command %q: exceeds %d bytes", name, maxCommandFileBytes))
			continue
		}

		desc, modeHint, body := parseCommandMarkdown(string(raw))
		if strings.TrimSpace(body) == "" {
			continue
		}
		dst[base] = Command{
			Name:        base,
			Description: desc,
			Mode:        modeHint,
			Source:      source,
			Path:        fullPath,
			Template:    body,
		}
	}
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isValidCommandName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlphaNum {
			return false
		}
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func parseCommandMarkdown(raw string) (desc, modeHint, body string) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")

	startIdx := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "---" {
				startIdx = i + 1
				break
			}
			if k, v, ok := strings.Cut(trimmed, ":"); ok {
				key := strings.ToLower(strings.TrimSpace(k))
				val := strings.Trim(strings.TrimSpace(v), `"'`)
				switch key {
				case "description":
					desc = val
				case "mode":
					if normMode, ok := config.NormalizeMode(val); ok {
						modeHint = normMode
					}
				}
			}
		}
	}

	body = strings.TrimSpace(strings.Join(lines[startIdx:], "\n"))
	if desc == "" {
		for _, line := range lines[startIdx:] {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			t = strings.TrimLeft(t, "# ")
			t = strings.TrimSpace(t)
			if len(t) > 72 {
				t = t[:69] + "..."
			}
			desc = t
			break
		}
	}
	return desc, modeHint, body
}
