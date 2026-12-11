package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
)

const maxExportOutputChars = 2000

// runSessionsExportCmd implements `vask sessions export <session-id> --format md|json`.
// The daemon returns the session metadata plus the full immutable event log;
// --format json prints that payload verbatim, --format md renders a readable
// transcript (user prompts, assistant messages, tool calls/results, approvals).
func runSessionsExportCmd(opts commonOpts, args []string) int {
	fs := flag.NewFlagSet("vask sessions export", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bindCommonFlags(fs, &opts)
	format := fs.String("format", "md", "Export format: md|json")

	reordered, err := reorderFlagsBeforePositional(args, map[string]bool{
		"socket": true, "data-dir": true, "config-dir": true, "runner-bin": true,
		"ollama-base-url": true, "openai-base-url": true, "gemini-base-url": true,
		"format": true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		opts.setFlags[f.Name] = true
	})

	pos := fs.Args()
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: vask sessions export <session-id> [--format md|json]")
		return 2
	}
	format = formatFlag(format)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, _, err := connectAndInit(ctx, opts, "vask-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer c.Close()

	res, err := c.SessionExport(ctx, ipc.SessionExportParams{
		SessionID: strings.TrimSpace(pos[0]),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "session.export failed: %v\n", err)
		return 1
	}

	switch *format {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	case "md":
		fmt.Print(renderSessionExportMarkdown(res))
		return 0
	default:
		fmt.Fprintf(os.Stderr, "invalid --format %q (expected md|json)\n", *format)
		return 2
	}
}

func formatFlag(format *string) *string {
	*format = strings.ToLower(strings.TrimSpace(*format))
	return format
}

// renderSessionExportMarkdown renders a session export as Markdown. The
// transcript keeps user prompts, completed assistant messages, tool calls
// with arguments, tool results, and approval decisions; streaming deltas and
// internal lifecycle events are omitted here (they remain in the JSON export).
func renderSessionExportMarkdown(res *ipc.SessionExportResult) string {
	var b strings.Builder
	s := res.Session
	fmt.Fprintf(&b, "# Session %s\n\n", s.SessionID)
	if s.Title != "" {
		fmt.Fprintf(&b, "- **Title:** %s\n", s.Title)
	}
	fmt.Fprintf(&b, "- **Workspace:** %s\n", s.WorkspaceRoot)
	fmt.Fprintf(&b, "- **Status:** %s\n", s.Status)
	if res.ProviderProfile != "" {
		fmt.Fprintf(&b, "- **Provider:** %s\n", res.ProviderProfile)
	}
	if res.Model != "" {
		fmt.Fprintf(&b, "- **Model:** %s\n", res.Model)
	}
	if res.Mode != "" {
		fmt.Fprintf(&b, "- **Mode:** %s\n", res.Mode)
	}
	if res.ApprovalPolicy != "" {
		fmt.Fprintf(&b, "- **Approval:** %s\n", res.ApprovalPolicy)
	}
	if res.CreatedAt != 0 {
		fmt.Fprintf(&b, "- **Created:** %s\n", formatExportTime(res.CreatedAt))
	}
	fmt.Fprintf(&b, "- **Updated:** %s\n", formatExportTime(s.UpdatedAt))
	fmt.Fprintf(&b, "- **Events:** %d (last seq %d)\n", len(res.Events), s.LastSeq)

	b.WriteString("\n## Transcript\n")
	wroteAny := false
	for _, ev := range res.Events {
		if renderExportEvent(&b, ev) {
			wroteAny = true
		}
	}
	if !wroteAny {
		b.WriteString("\n_No events recorded for this session._\n")
	}
	return b.String()
}

func formatExportTime(unixMs int64) string {
	return time.UnixMilli(unixMs).Local().Format("2006-01-02 15:04:05")
}

// renderExportEvent appends one transcript section for ev and reports whether
// anything was written.
func renderExportEvent(b *strings.Builder, ev ipc.SessionExportEvent) bool {
	var payload map[string]any
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payload)
	}
	when := formatExportTime(ev.TsUnixMs)
	switch ev.Type {
	case "op.accepted":
		prompt := exportString(payload, "prompt")
		if strings.TrimSpace(prompt) == "" {
			return false
		}
		fmt.Fprintf(b, "\n### User — seq %d, %s\n\n%s\n", ev.Seq, when, prompt)
		return true
	case "assistant.message":
		text := exportString(payload, "text")
		if strings.TrimSpace(text) == "" {
			return false
		}
		fmt.Fprintf(b, "\n### Assistant — seq %d, %s\n\n%s\n", ev.Seq, when, text)
		return true
	case "tool.proposed":
		tool := exportString(payload, "tool")
		fmt.Fprintf(b, "\n### Tool call: %s — seq %d, %s\n", tool, ev.Seq, when)
		if callID := exportString(payload, "callId"); callID != "" {
			fmt.Fprintf(b, "- Call ID: `%s`\n", callID)
		}
		if tier, ok := payload["tier"]; ok {
			fmt.Fprintf(b, "- Tier: %v\n", tier)
		}
		if args, ok := payload["args"]; ok {
			fmt.Fprintf(b, "\n```json\n%s\n```\n", exportJSONIndent(args))
		}
		return true
	case "tool.completed":
		tool := exportString(payload, "tool")
		if tool == "" {
			tool = "(unknown tool)"
		}
		fmt.Fprintf(b, "\n### Tool result: %s — seq %d, %s\n", tool, ev.Seq, when)
		status := "failed"
		if ok, _ := payload["ok"].(bool); ok {
			status = "ok"
		}
		detail := status
		if code, ok := payload["exitCode"]; ok {
			detail += fmt.Sprintf(" (exit code %v", code)
			if dur, ok := payload["durationMs"]; ok {
				detail += fmt.Sprintf(", %vms", dur)
			}
			detail += ")"
		} else if dur, ok := payload["durationMs"]; ok {
			detail += fmt.Sprintf(" (%vms)", dur)
		}
		fmt.Fprintf(b, "- Status: %s\n", detail)
		if summary := exportString(payload, "summary"); summary != "" {
			fmt.Fprintf(b, "- Summary: %s\n", summary)
		}
		if out, ok := payload["output"]; ok {
			if rendered := exportJSONIndent(out); strings.TrimSpace(rendered) != "" && rendered != "null" {
				fmt.Fprintf(b, "\n```json\n%s\n```\n", truncateExportText(rendered, maxExportOutputChars))
			}
		}
		return true
	case "approval.requested":
		fmt.Fprintf(b, "\n### Approval requested — seq %d, %s\n", ev.Seq, when)
		if tool := exportString(payload, "tool"); tool != "" {
			fmt.Fprintf(b, "- Tool: %s\n", tool)
		}
		if tier, ok := payload["tier"]; ok {
			fmt.Fprintf(b, "- Tier: %v\n", tier)
		}
		if summary := exportString(payload, "summary"); summary != "" {
			fmt.Fprintf(b, "- Summary: %s\n", summary)
		}
		if cmd := exportString(payload, "command"); cmd != "" {
			fmt.Fprintf(b, "- Command: `%s`\n", cmd)
		}
		return true
	case "approval.resolved":
		decision := exportString(payload, "decision")
		if decision == "" {
			decision = "(unknown decision)"
		}
		fmt.Fprintf(b, "\n### Approval %s — seq %d, %s\n", decision, ev.Seq, when)
		if by := exportString(payload, "resolvedBy"); by != "" {
			fmt.Fprintf(b, "- Resolved by: %s\n", by)
		}
		return true
	case "turn.completed":
		if dur, ok := payload["durationMs"]; ok {
			fmt.Fprintf(b, "\n_Turn completed in %vms (seq %d)._\n", dur, ev.Seq)
			return true
		}
		return false
	case "turn.failed":
		fmt.Fprintf(b, "\n_Turn failed (seq %d): %s_\n", ev.Seq, exportString(payload, "message"))
		return true
	case "session.compacted":
		if summary := exportString(payload, "summary"); summary != "" {
			fmt.Fprintf(b, "\n_Session compacted through seq %v (seq %d): %s_\n",
				payload["compactedThroughSeq"], ev.Seq, summary)
			return true
		}
		return false
	default:
		return false
	}
}

func exportString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	s, _ := payload[key].(string)
	return s
}

func exportJSONIndent(v any) string {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(raw)
}

func truncateExportText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n... (truncated)"
}
