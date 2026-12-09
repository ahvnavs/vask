package config

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

const (
	ModeCode      = "code"
	ModePlan      = "plan"
	ModeArchitect = "architect"
	ModeAsk       = "ask"

	DefaultHookTimeoutMs = 10000
	MaxHookTimeoutMs     = 30000
)

// NormalizeMode validates and canonicalizes an agent execution mode.
func NormalizeMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", ModeCode:
		return ModeCode, true
	case ModePlan:
		return ModePlan, true
	case ModeArchitect:
		return ModeArchitect, true
	case ModeAsk:
		return ModeAsk, true
	default:
		return "", false
	}
}

// IsReadOnlyMode reports whether mode restricts tools to read-only workspace inspection.
func IsReadOnlyMode(mode string) bool {
	norm, ok := NormalizeMode(mode)
	if !ok {
		return false
	}
	return norm == ModePlan || norm == ModeArchitect || norm == ModeAsk
}

// PostPatchHook configures a trusted user-level command executed inside vask-runner
// after `fs_patch` applies edits to matching workspace files.
type PostPatchHook struct {
	Name       string
	Argv       []string
	Extensions []string
	Glob       string
	TimeoutMs  int
	Enabled    bool
}

// HooksConfig holds user-level trusted lifecycle hooks from ~/.config/vask/vask.toml.
// Workspace .vask.toml files are never allowed to register hooks.
type HooksConfig struct {
	PostPatch []PostPatchHook
}

type rawHooksBlock struct {
	PostPatch []rawPostPatchHook `toml:"post_patch"`
}

type rawPostPatchHook struct {
	Name       string   `toml:"name"`
	Argv       []string `toml:"argv"`
	Extensions []string `toml:"extensions"`
	Glob       string   `toml:"glob"`
	TimeoutMs  int      `toml:"timeout_ms"`
	Enabled    *bool    `toml:"enabled"`
}

func normalizePostPatchHook(raw rawPostPatchHook, index int) (PostPatchHook, error) {
	name := strings.TrimSpace(raw.Name)
	if name == "" {
		name = fmt.Sprintf("post_patch_%d", index+1)
	}
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}

	argv := make([]string, 0, len(raw.Argv))
	for _, a := range raw.Argv {
		argv = append(argv, a)
	}
	if enabled && (len(argv) == 0 || strings.TrimSpace(argv[0]) == "") {
		return PostPatchHook{}, fmt.Errorf("post_patch hook %q requires non-empty argv", name)
	}

	exts := make([]string, 0, len(raw.Extensions))
	for _, e := range raw.Extensions {
		trimmed := strings.ToLower(strings.TrimSpace(e))
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, ".") {
			trimmed = "." + trimmed
		}
		exts = append(exts, trimmed)
	}

	glob := strings.TrimSpace(raw.Glob)
	if glob != "" {
		if _, err := path.Match(glob, "test"); err != nil {
			return PostPatchHook{}, fmt.Errorf("post_patch hook %q has invalid glob %q: %w", name, glob, err)
		}
	}

	timeoutMs := raw.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultHookTimeoutMs
	} else if timeoutMs > MaxHookTimeoutMs {
		timeoutMs = MaxHookTimeoutMs
	}

	return PostPatchHook{
		Name:       name,
		Argv:       argv,
		Extensions: exts,
		Glob:       glob,
		TimeoutMs:  timeoutMs,
		Enabled:    enabled,
	}, nil
}

// MatchesPath reports whether this post_patch hook applies to a workspace-relative path.
func (h PostPatchHook) MatchesPath(relPath string) bool {
	if !h.Enabled {
		return false
	}
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(relPath)))
	if clean == "" || clean == "." {
		return false
	}
	if len(h.Extensions) > 0 {
		ext := strings.ToLower(path.Ext(clean))
		matched := false
		for _, want := range h.Extensions {
			if ext == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if h.Glob != "" {
		base := path.Base(clean)
		okClean, _ := path.Match(h.Glob, clean)
		okBase, _ := path.Match(h.Glob, base)
		if !okClean && !okBase {
			return false
		}
	}
	return true
}

// ExpandArgv expands `{{file}}` or `{{files}}` placeholders for workspace-relative paths.
func (h PostPatchHook) ExpandArgv(files []string) ([][]string, error) {
	if len(h.Argv) == 0 || strings.TrimSpace(h.Argv[0]) == "" {
		return nil, errors.New("hook argv must not be empty")
	}
	hasSingleFile := false
	hasMultiFiles := false
	for _, a := range h.Argv {
		if strings.Contains(a, "{{file}}") {
			hasSingleFile = true
		}
		if a == "{{files}}" {
			hasMultiFiles = true
		}
	}

	if hasSingleFile {
		invocations := make([][]string, 0, len(files))
		for _, f := range files {
			argv := make([]string, len(h.Argv))
			for i, a := range h.Argv {
				argv[i] = strings.ReplaceAll(a, "{{file}}", f)
			}
			invocations = append(invocations, argv)
		}
		return invocations, nil
	}

	if hasMultiFiles {
		argv := make([]string, 0, len(h.Argv)+len(files))
		for _, a := range h.Argv {
			if a == "{{files}}" {
				argv = append(argv, files...)
			} else {
				argv = append(argv, a)
			}
		}
		return [][]string{argv}, nil
	}

	argv := append([]string(nil), h.Argv...)
	return [][]string{argv}, nil
}
