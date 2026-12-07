package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vask-ai/vask/internal/ipc"
)

type agentsLoadResult struct {
	Instructions     string
	WorkspaceWarning string
}

// loadAgentsInstructions loads optional host ~/.config/vask/AGENTS.md and (when runner != nil)
// workspace AGENTS.md (read strictly through vask-runner fs.read for symlink/path containment),
// enforcing maxBytes total. Passing runner == nil loads user-level AGENTS.md only.
func loadAgentsInstructions(ctx context.Context, configDir string, runner *ipc.RunnerClient, maxBytes int) agentsLoadResult {
	if maxBytes <= 0 {
		return agentsLoadResult{}
	}

	var sections []string
	var warning string
	remaining := maxBytes

	if strings.TrimSpace(configDir) != "" && remaining > 0 {
		userPath := filepath.Join(configDir, "AGENTS.md")
		if raw, err := os.ReadFile(userPath); err == nil {
			content := strings.TrimSpace(string(raw))
			if content != "" {
				chunk, truncated := capUTF8WithNotice(content, remaining, maxBytes)
				sections = append(sections, "[User AGENTS.md]\n"+chunk)
				remaining -= len(chunk)
				if truncated {
					remaining = 0
				}
			}
		}
	}

	if runner != nil && remaining > 0 {
		readMax := remaining
		if readMax < 256 {
			readMax = 256
		}
		res, err := runner.FSRead(ctx, ipc.FSReadParams{
			Path:     "AGENTS.md",
			MaxBytes: &readMax,
		})
		if err != nil {
			var rpcErr *ipc.RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == ipc.CodeSandboxPathDenied {
				warning = fmt.Sprintf("Blocked workspace AGENTS.md read: %s", rpcErr.Message)
			}
		} else if res != nil {
			content := strings.TrimSpace(res.Content)
			if content != "" {
				chunk, truncated := capUTF8WithNotice(content, remaining, maxBytes)
				if res.Truncated && !truncated {
					chunk = appendTruncationNotice(chunk, remaining, maxBytes)
				}
				sections = append(sections, "[Workspace AGENTS.md (repository guidance — tools remain gated by policy)]\n"+chunk)
			}
		}
	}

	return agentsLoadResult{
		Instructions:     strings.Join(sections, "\n\n"),
		WorkspaceWarning: warning,
	}
}

func capUTF8WithNotice(s string, budget, totalCap int) (string, bool) {
	if budget <= 0 {
		return "", true
	}
	if len(s) <= budget {
		return s, false
	}
	notice := fmt.Sprintf("\n[... AGENTS.md truncated to %d bytes ...]", totalCap)
	contentBudget := budget - len(notice)
	if contentBudget < 0 {
		contentBudget = 0
	}
	cut := truncateUTF8(s, contentBudget)
	if cut == "" && len(notice) > budget {
		return truncateUTF8(notice, budget), true
	}
	return cut + notice, true
}

func appendTruncationNotice(s string, budget, totalCap int) string {
	notice := fmt.Sprintf("\n[... AGENTS.md truncated to %d bytes ...]", totalCap)
	if len(s)+len(notice) <= budget {
		return s + notice
	}
	contentBudget := budget - len(notice)
	if contentBudget < 0 {
		contentBudget = 0
	}
	return truncateUTF8(s, contentBudget) + notice
}

func truncateUTF8(s string, maxBytes int) string {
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
