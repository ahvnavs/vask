package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

type postPatchHookResult struct {
	Name       string `json:"name"`
	Argv       string `json:"argv"`
	OK         bool   `json:"ok"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	Output     string `json:"output,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

func (a *sessionActor) runPostPatchHooks(
	turnCtx context.Context,
	op queuedOp,
	runner *ipc.RunnerClient,
	callID string,
	hooks []config.PostPatchHook,
	patchedFiles []ipc.FSPatchFileResult,
) []postPatchHookResult {
	if runner == nil || len(hooks) == 0 || len(patchedFiles) == 0 {
		return nil
	}

	var existingPaths []string
	for _, f := range patchedFiles {
		if f.NewSHA256 == nil {
			// Skip deleted files.
			continue
		}
		clean := path.Clean(filepath.ToSlash(strings.TrimSpace(f.Path)))
		if clean == "" || clean == "." {
			continue
		}
		existingPaths = append(existingPaths, clean)
	}
	if len(existingPaths) == 0 {
		return nil
	}

	var results []postPatchHookResult
	for _, h := range hooks {
		if !h.Enabled || turnCtx.Err() != nil {
			continue
		}
		var matched []string
		for _, p := range existingPaths {
			if h.MatchesPath(p) {
				matched = append(matched, p)
			}
		}
		if len(matched) == 0 {
			continue
		}
		invocations, err := h.ExpandArgv(matched)
		if err != nil {
			results = append(results, postPatchHookResult{
				Name:   h.Name,
				OK:     false,
				Output: err.Error(),
			})
			continue
		}

		for _, argv := range invocations {
			if turnCtx.Err() != nil {
				break
			}
			timeoutMs := h.TimeoutMs
			if timeoutMs <= 0 {
				timeoutMs = config.DefaultHookTimeoutMs
			}
			start := time.Now()
			var outMu sync.Mutex
			var outBuf bytes.Buffer
			callCtx, cancel := context.WithTimeout(turnCtx, time.Duration(timeoutMs+3000)*time.Millisecond)
			res, rerr := runner.ExecRun(callCtx, ipc.ExecRunParams{
				CallID:         callID + "_hook_" + h.Name,
				Argv:           argv,
				Cwd:            ".",
				SandboxProfile: "workspace_write",
				NetworkMode:    "deny",
				AllowGitWrite:  false,
				Env:            map[string]string{},
				TimeoutMs:      int64(timeoutMs),
				MaxOutputBytes: 16 * 1024,
			}, func(out ipc.ExecOutputParams) {
				chunkStr := out.Data
				if out.Encoding == "base64" {
					if decoded, derr := base64.StdEncoding.DecodeString(out.Data); derr == nil {
						chunkStr = string(decoded)
					}
				}
				if a.daemon.redactor != nil {
					chunkStr = a.daemon.redactor.Redact(chunkStr)
				}
				outMu.Lock()
				if space := 8*1024 - outBuf.Len(); space > 0 {
					outBuf.WriteString(truncateUTF8(chunkStr, space))
				}
				outMu.Unlock()
			})
			cancel()

			outMu.Lock()
			outText := strings.TrimSpace(outBuf.String())
			outMu.Unlock()

			cmdLabel := strings.Join(argv, " ")
			if a.daemon.redactor != nil {
				cmdLabel = a.daemon.redactor.Redact(cmdLabel)
			}
			var exitCode *int
			ok := false
			if rerr != nil {
				outText = rerr.Error()
			} else if res != nil {
				exitCode = res.ExitCode
				ok = res.ExitCode != nil && *res.ExitCode == 0 && !res.TimedOut && !res.Cancelled
			}
			if a.daemon.redactor != nil && outText != "" {
				outText = a.daemon.redactor.Redact(outText)
			}

			results = append(results, postPatchHookResult{
				Name:       h.Name,
				Argv:       cmdLabel,
				OK:         ok,
				ExitCode:   exitCode,
				Output:     truncateUTF8(outText, 1024),
				DurationMs: time.Since(start).Milliseconds(),
			})

			statusStr := "ok"
			if !ok {
				statusStr = "failed"
			}
			deltaLine := fmt.Sprintf("[hook:%s] %s -> %s", h.Name, cmdLabel, statusStr)
			if outText != "" {
				deltaLine += ": " + truncateUTF8(outText, 240)
			}
			deltaLine += "\n"
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "tool.output_delta",
				Payload: map[string]any{
					"callId": callID,
					"stream": "stdout",
					"chunk":  deltaLine,
				},
			})
		}
	}
	return results
}
