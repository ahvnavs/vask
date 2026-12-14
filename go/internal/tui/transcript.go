package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/vask-ai/vask/internal/ipc"
)

const (
	maxToolOutputLines = 150
	maxToolOutputBytes = 24 * 1024
)

type entryKind uint8

const (
	entryUser entryKind = iota
	entryAssistant
	entryReasoning
	entryTool
	entryWarning
	entryError
	entryUsage
	entryNotice
	entryDiff
)

type toolCardState struct {
	CallID         string
	Tool           string
	Tier           int
	ArgsSummary    string
	DiffPreview    []string
	SandboxProfile string
	Status         string // "proposed", "running", "completed", "failed", "denied"
	ExitCode       *int
	DurationMs     int64
	Summary        string
	Output         strings.Builder
	OutputLines    int
	OutputTrimmed  bool
}

type transcriptEntry struct {
	Kind              entryKind
	TurnID            string
	SessionID         string
	Text              string
	Code              int
	Degraded          []string
	Tool              *toolCardState
	Usage             *usageInfo
	Streamed          bool // tracks whether assistant entry received streaming deltas
	Completed         bool
	DurationMs        int64
	DiffSource        string
	DiffFiles         int
	Truncated         bool
	rendered          string
	renderedWidth     int
	renderedReasoning bool
}

type usageInfo struct {
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CachedTokens int64  `json:"cachedTokens"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
}

type transcript struct {
	entries       []*transcriptEntry
	toolsByCallID map[string]*toolCardState
	turnUsage     map[string]*usageInfo
	activeAsst    *transcriptEntry
	activeReason  *transcriptEntry
}

func newTranscript() *transcript {
	return &transcript{
		toolsByCallID: make(map[string]*toolCardState),
		turnUsage:     make(map[string]*usageInfo),
	}
}

func (t *transcript) appendNotice(text string) {
	t.entries = append(t.entries, &transcriptEntry{
		Kind: entryNotice,
		Text: text,
	})
}

func (t *transcript) appendDiff(source string, files int, diffText string, truncated bool) {
	t.entries = append(t.entries, &transcriptEntry{
		Kind:       entryDiff,
		Text:       diffText,
		DiffSource: source,
		DiffFiles:  files,
		Truncated:  truncated,
	})
}

func (t *transcript) appendError(code int, msg string) {
	t.entries = append(t.entries, &transcriptEntry{
		Kind: entryError,
		Code: code,
		Text: msg,
	})
}

func (t *transcript) appendWarning(msg string, degraded []string) {
	t.entries = append(t.entries, &transcriptEntry{
		Kind:     entryWarning,
		Text:     msg,
		Degraded: degraded,
	})
}

func (t *transcript) ensureActiveAssistant(sessionID, turnID string) *transcriptEntry {
	if t.activeAsst != nil && t.activeAsst.TurnID == turnID && !t.activeAsst.Completed {
		return t.activeAsst
	}
	e := &transcriptEntry{
		Kind:      entryAssistant,
		TurnID:    turnID,
		SessionID: sessionID,
	}
	t.entries = append(t.entries, e)
	t.activeAsst = e
	return e
}

func (t *transcript) ensureActiveReasoning(turnID string) *transcriptEntry {
	if t.activeReason != nil && t.activeReason.TurnID == turnID && !t.activeReason.Completed {
		return t.activeReason
	}
	e := &transcriptEntry{
		Kind:   entryReasoning,
		TurnID: turnID,
	}
	t.entries = append(t.entries, e)
	t.activeReason = e
	return e
}

func (t *transcript) closeStepBuilders() {
	if t.activeAsst != nil {
		t.activeAsst.Completed = true
		t.activeAsst = nil
	}
	if t.activeReason != nil {
		t.activeReason.Completed = true
		t.activeReason = nil
	}
}

func (t *transcript) applyEvent(ev ipc.EventEmittedParams) {
	switch ev.Type {
	case "op.accepted":
		var p struct {
			Prompt      string               `json:"prompt"`
			Attachments []ipc.TurnAttachment `json:"attachments"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Prompt != "" {
			var b strings.Builder
			b.WriteString(p.Prompt)
			for _, att := range p.Attachments {
				if att.Path != "" {
					fmt.Fprintf(&b, "\n[attached %s: %s]", att.Type, att.Path)
				}
			}
			t.entries = append(t.entries, &transcriptEntry{
				Kind:   entryUser,
				TurnID: ev.TurnID,
				Text:   b.String(),
			})
		}

	case "turn.started":
		t.closeStepBuilders()

	case "assistant.delta":
		var p struct {
			Channel string `json:"channel"`
			Delta   string `json:"delta"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Delta != "" {
			if p.Channel == "reasoning" {
				e := t.ensureActiveReasoning(ev.TurnID)
				e.Text += p.Delta
				e.Streamed = true
			} else {
				e := t.ensureActiveAssistant(ev.SessionID, ev.TurnID)
				e.Text += p.Delta
				e.Streamed = true
			}
		}

	case "assistant.message":
		var p struct {
			Text       string `json:"text"`
			StopReason string `json:"stopReason"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			if p.Text != "" {
				if t.activeAsst != nil && t.activeAsst.TurnID == ev.TurnID && t.activeAsst.Streamed {
					// Already streamed via assistant.delta; mark finalized.
					t.activeAsst.Completed = true
				} else {
					e := t.ensureActiveAssistant(ev.SessionID, ev.TurnID)
					e.Text = p.Text
					e.Completed = true
				}
			}
		}
		t.closeStepBuilders()

	case "tool.proposed":
		t.closeStepBuilders()
		var p struct {
			CallID string          `json:"callId"`
			Tool   string          `json:"tool"`
			Tier   int             `json:"tier"`
			Args   json.RawMessage `json:"args"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			tc := t.toolsByCallID[p.CallID]
			if tc == nil {
				tc = &toolCardState{
					CallID:      p.CallID,
					Tool:        p.Tool,
					Tier:        p.Tier,
					ArgsSummary: summarizeToolArgs(p.Tool, p.Args),
					DiffPreview: extractPatchDiffPreview(p.Tool, p.Args),
					Status:      "proposed",
				}
				t.toolsByCallID[p.CallID] = tc
				t.entries = append(t.entries, &transcriptEntry{
					Kind:   entryTool,
					TurnID: ev.TurnID,
					Tool:   tc,
				})
			} else if len(tc.DiffPreview) == 0 {
				tc.DiffPreview = extractPatchDiffPreview(p.Tool, p.Args)
			}
		}

	case "tool.started":
		var p struct {
			CallID         string `json:"callId"`
			Tool           string `json:"tool"`
			SandboxProfile string `json:"sandboxProfile"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			tc := t.toolsByCallID[p.CallID]
			if tc == nil {
				tc = &toolCardState{
					CallID: p.CallID,
					Tool:   p.Tool,
				}
				t.toolsByCallID[p.CallID] = tc
				t.entries = append(t.entries, &transcriptEntry{
					Kind:   entryTool,
					TurnID: ev.TurnID,
					Tool:   tc,
				})
			}
			tc.SandboxProfile = p.SandboxProfile
			tc.Status = "running"
		}

	case "tool.output_delta":
		var p struct {
			CallID string `json:"callId"`
			Stream string `json:"stream"`
			Chunk  string `json:"chunk"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" && p.Chunk != "" {
			tc := t.toolsByCallID[p.CallID]
			if tc == nil {
				tc = &toolCardState{
					CallID: p.CallID,
					Tool:   "exec_run",
					Status: "running",
				}
				t.toolsByCallID[p.CallID] = tc
				t.entries = append(t.entries, &transcriptEntry{
					Kind:   entryTool,
					TurnID: ev.TurnID,
					Tool:   tc,
				})
			}
			appendBoundedOutput(tc, p.Chunk)
		}

	case "tool.completed":
		var p struct {
			CallID     string          `json:"callId"`
			Tool       string          `json:"tool"`
			OK         bool            `json:"ok"`
			ExitCode   *int            `json:"exitCode"`
			DurationMs int64           `json:"durationMs"`
			Summary    string          `json:"summary"`
			Output     json.RawMessage `json:"output"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			tc := t.toolsByCallID[p.CallID]
			if tc == nil {
				tc = &toolCardState{
					CallID: p.CallID,
					Tool:   p.Tool,
				}
				t.toolsByCallID[p.CallID] = tc
				t.entries = append(t.entries, &transcriptEntry{
					Kind:   entryTool,
					TurnID: ev.TurnID,
					Tool:   tc,
				})
			}
			tc.ExitCode = p.ExitCode
			tc.DurationMs = p.DurationMs
			tc.Summary = p.Summary
			if !p.OK && tc.Output.Len() == 0 && len(p.Output) > 0 {
				var errPayload struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(p.Output, &errPayload) == nil && strings.TrimSpace(errPayload.Error) != "" &&
					strings.TrimSpace(errPayload.Error) != strings.TrimSpace(p.Summary) {
					appendBoundedOutput(tc, errPayload.Error)
				}
			}
			switch {
			case p.OK:
				tc.Status = "completed"
			case strings.Contains(strings.ToLower(p.Summary), "denied"):
				tc.Status = "denied"
			default:
				tc.Status = "failed"
			}
		}

	case "approval.requested":
		var p struct {
			Tier    int    `json:"tier"`
			Summary string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Approval requested (Tier %d): %s", p.Tier, p.Summary))
		}

	case "approval.resolved":
		var p struct {
			ApprovalID string `json:"approvalId"`
			Decision   string `json:"decision"`
			ResolvedBy string `json:"resolvedBy"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Approval %s -> %s (%s)", shortID(p.ApprovalID), p.Decision, p.ResolvedBy))
		}

	case "runner.restarted":
		var p struct {
			WorkspaceRoot string `json:"workspaceRoot"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		t.appendWarning(fmt.Sprintf("vask-runner respawned for workspace %s", p.WorkspaceRoot), nil)

	case "security.warning":
		var p struct {
			Code                 string   `json:"code"`
			Message              string   `json:"message"`
			DegradedCapabilities []string `json:"degradedCapabilities"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendWarning(fmt.Sprintf("[%s] %s", p.Code, p.Message), p.DegradedCapabilities)
		}

	case "turn.usage":
		var u usageInfo
		if json.Unmarshal(ev.Payload, &u) == nil {
			agg := t.turnUsage[ev.TurnID]
			if agg == nil {
				agg = &usageInfo{}
				t.turnUsage[ev.TurnID] = agg
			}
			agg.InputTokens += u.InputTokens
			agg.OutputTokens += u.OutputTokens
			agg.CachedTokens += u.CachedTokens
			if u.Provider != "" {
				agg.Provider = u.Provider
			}
			if u.Model != "" {
				agg.Model = u.Model
			}
		}

	case "turn.completed":
		t.closeStepBuilders()
		var p struct {
			DurationMs int64  `json:"durationMs"`
			FinalText  string `json:"finalText"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			if p.FinalText != "" {
				var recent *transcriptEntry
				for i := len(t.entries) - 1; i >= 0; i-- {
					e := t.entries[i]
					if e.Kind == entryAssistant && e.TurnID == ev.TurnID {
						recent = e
						break
					}
				}
				if recent != nil {
					if recent.Text != p.FinalText {
						recent.Text = p.FinalText
						recent.rendered = ""
					}
				} else {
					t.entries = append(t.entries, &transcriptEntry{
						Kind: entryAssistant, TurnID: ev.TurnID, SessionID: ev.SessionID, Text: p.FinalText, Completed: true,
					})
				}
			}
			agg := t.turnUsage[ev.TurnID]
			delete(t.turnUsage, ev.TurnID)
			if agg != nil {
				t.entries = append(t.entries, &transcriptEntry{
					Kind:       entryUsage,
					TurnID:     ev.TurnID,
					Usage:      agg,
					DurationMs: p.DurationMs,
				})
			} else {
				t.appendNotice(fmt.Sprintf("Turn completed in %dms", p.DurationMs))
			}
		}

	case "turn.failed":
		t.closeStepBuilders()
		delete(t.turnUsage, ev.TurnID)
		var p struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.appendError(0, "Turn failed (malformed error payload)")
		} else {
			msg := strings.TrimSpace(p.Message)
			if msg == "" {
				msg = "turn failed"
			}
			t.appendError(p.Code, msg)
		}

	case "session.compacted":
		var p struct {
			CompactedThroughSeq   int64 `json:"compactedThroughSeq"`
			EstimatedTokensBefore int64 `json:"estimatedTokensBefore"`
			EstimatedTokensAfter  int64 `json:"estimatedTokensAfter"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Context compacted through seq %d (~%d -> ~%d tokens)",
				p.CompactedThroughSeq, p.EstimatedTokensBefore, p.EstimatedTokensAfter))
		}

	case "session.rewound":
		var p struct {
			RewoundTurns  int      `json:"rewoundTurns"`
			RewoundToSeq  int64    `json:"rewoundToSeq"`
			RestoredFiles []string `json:"restoredFiles"`
			DeletedFiles  []string `json:"deletedFiles"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Rewound %d turn(s) to seq %d (restored=%d, deleted=%d)",
				p.RewoundTurns, p.RewoundToSeq, len(p.RestoredFiles), len(p.DeletedFiles)))
		}

	case "subagent.started":
		var p struct {
			SubagentID     string `json:"subagentId"`
			ChildSessionID string `json:"childSessionId"`
			Role           string `json:"role"`
			Goal           string `json:"goal"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Subagent started [%s] %s (%s): %s", p.Role, shortID(p.SubagentID), shortID(p.ChildSessionID), p.Goal))
		}

	case "subagent.approval_needed":
		var p struct {
			SubagentID   string `json:"subagentId"`
			SubagentRole string `json:"subagentRole"`
			Tier         int    `json:"tier"`
			Summary      string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Subagent %s (%s) approval needed (Tier %d): %s", shortID(p.SubagentID), p.SubagentRole, p.Tier, p.Summary))
		}

	case "subagent.approval_resolved":
		var p struct {
			SubagentID string `json:"subagentId"`
			ApprovalID string `json:"approvalId"`
			Decision   string `json:"decision"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Subagent %s approval %s -> %s", shortID(p.SubagentID), shortID(p.ApprovalID), p.Decision))
		}

	case "subagent.completed":
		var p struct {
			SubagentID string `json:"subagentId"`
			Role       string `json:"role"`
			Summary    string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Subagent completed [%s] %s: %s", p.Role, shortID(p.SubagentID), truncateUTF8Bytes(strings.TrimSpace(p.Summary), 160)))
		}

	case "subagent.failed":
		var p struct {
			SubagentID string `json:"subagentId"`
			Role       string `json:"role"`
			Error      string `json:"error"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendWarning(fmt.Sprintf("Subagent failed [%s] %s: %s", p.Role, shortID(p.SubagentID), p.Error), nil)
		}

	case "subagent.cancelled":
		var p struct {
			SubagentID string `json:"subagentId"`
			Role       string `json:"role"`
			Reason     string `json:"reason"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			t.appendNotice(fmt.Sprintf("Subagent cancelled [%s] %s (%s)", p.Role, shortID(p.SubagentID), p.Reason))
		}
	}
}

func appendBoundedOutput(tc *toolCardState, chunk string) {
	if tc.Output.Len() >= maxToolOutputBytes || tc.OutputLines >= maxToolOutputLines {
		tc.OutputTrimmed = true
		return
	}
	remain := maxToolOutputBytes - tc.Output.Len()
	if len(chunk) > remain {
		chunk = truncateUTF8Bytes(chunk, remain)
		tc.OutputTrimmed = true
	}
	tc.Output.WriteString(chunk)
	tc.OutputLines += strings.Count(chunk, "\n")
	if tc.OutputLines >= maxToolOutputLines {
		tc.OutputTrimmed = true
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func summarizeToolArgs(tool string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	switch tool {
	case "fs_list":
		var p struct {
			Path  string `json:"path"`
			Depth *int   `json:"depth"`
		}
		if json.Unmarshal(raw, &p) == nil {
			target := p.Path
			if target == "" {
				target = "."
			}
			if p.Depth != nil {
				return fmt.Sprintf("%s (depth=%d)", target, *p.Depth)
			}
			return target
		}
	case "fs_read":
		var p struct {
			Path      string `json:"path"`
			StartLine *int   `json:"startLine"`
			EndLine   *int   `json:"endLine"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Path != "" {
			if p.StartLine != nil && p.EndLine != nil {
				return fmt.Sprintf("%s (L%d-%d)", p.Path, *p.StartLine, *p.EndLine)
			}
			return p.Path
		}
	case "fs_search":
		var p struct {
			Query string  `json:"query"`
			Glob  *string `json:"glob"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Query != "" {
			if p.Glob != nil && *p.Glob != "" {
				return fmt.Sprintf("%q (%s)", p.Query, *p.Glob)
			}
			return fmt.Sprintf("%q", p.Query)
		}
	case "fs_patch":
		var p struct {
			Operations []struct {
				Op   string `json:"op"`
				Path string `json:"path"`
			} `json:"operations"`
		}
		if json.Unmarshal(raw, &p) == nil && len(p.Operations) > 0 {
			parts := make([]string, 0, len(p.Operations))
			for _, op := range p.Operations {
				parts = append(parts, op.Op+":"+op.Path)
			}
			return strings.Join(parts, ", ")
		}
	case "exec_run":
		var p struct {
			Argv []string `json:"argv"`
			Cwd  string   `json:"cwd"`
		}
		if json.Unmarshal(raw, &p) == nil && len(p.Argv) > 0 {
			cmd := strings.Join(p.Argv, " ")
			if p.Cwd != "" && p.Cwd != "." {
				return fmt.Sprintf("%s (cwd=%s)", cmd, p.Cwd)
			}
			return cmd
		}
	case "agent_spawn":
		var p struct {
			Role string `json:"role"`
			Goal string `json:"goal"`
		}
		if json.Unmarshal(raw, &p) == nil && p.Role != "" {
			return fmt.Sprintf("[%s] %s", p.Role, truncateUTF8Bytes(p.Goal, 80))
		}
	case "agent_cancel":
		var p struct {
			SubagentID string `json:"subagentId"`
		}
		if json.Unmarshal(raw, &p) == nil && p.SubagentID != "" {
			return p.SubagentID
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 120 {
		return truncateUTF8Bytes(s, 117) + "..."
	}
	return s
}

func (t *transcript) latestAssistantResponse(sessionID string) string {
	for i := len(t.entries) - 1; i >= 0; i-- {
		entry := t.entries[i]
		if entry.Kind == entryAssistant && entry.Completed &&
			(entry.SessionID == "" || entry.SessionID == sessionID) && strings.TrimSpace(entry.Text) != "" {
			return entry.Text
		}
	}
	return ""
}

// Scrollback is written to the terminal directly, so strip control sequences
// from untrusted content before adding the application's styles.
func terminalText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, ansi.Strip(text))
}

func (t *transcript) latestReasoning(theme Theme, width, start, end int) string {
	var blocks []string
	for _, entry := range t.entries[start:end] {
		if entry.Kind == entryReasoning && strings.TrimSpace(entry.Text) != "" {
			blocks = append(blocks, theme.ReasoningText.Width(width).Render(terminalText(entry.Text)))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func (t *transcript) renderFrom(theme Theme, width int, showReasoning bool, start int) string {
	if width < 20 {
		width = 20
	}
	cardWidth := width
	proseWidth := min(width, 110)

	blocks := make([]string, 0, len(t.entries)-start)
	for i := start; i < len(t.entries); i++ {
		e := t.entries[i]
		isTailOrRunning := i == len(t.entries)-1 || (e.Kind == entryTool && e.Tool != nil && e.Tool.Status == "running")
		if !isTailOrRunning && e.rendered != "" && e.renderedWidth == width && e.renderedReasoning == showReasoning {
			blocks = append(blocks, e.rendered)
			continue
		}
		var block string
		switch e.Kind {
		case entryUser:
			gutter := theme.UserLabel.Render("▎") + " "
			lines := strings.Split(ansi.Wrap(terminalText(e.Text), proseWidth-2, ""), "\n")
			for i, line := range lines {
				lines[i] = gutter + theme.UserText.Render(line)
			}
			block = strings.Join(lines, "\n")

		case entryReasoning:
			text := strings.TrimSpace(terminalText(e.Text))
			if text == "" {
				continue
			}
			if !showReasoning {
				block = theme.ReasoningHeader.Render(
					fmt.Sprintf("▸ reasoning (%d chars — /reasoning to expand)", len(text)),
				)
			} else {
				header := theme.ReasoningHeader.Render("▾ reasoning:")
				body := theme.ReasoningText.Width(proseWidth).Render(text)
				block = header + "\n" + body
			}

		case entryAssistant:
			if strings.TrimSpace(e.Text) == "" {
				continue
			}
			header := theme.AssistantLabel.Render("vask:")
			body := renderAssistantText(theme, terminalText(e.Text), width)
			block = header + "\n" + body

		case entryTool:
			if e.Tool == nil {
				continue
			}
			block = renderToolCard(theme, e.Tool, cardWidth)

		case entryWarning:
			msg := "⚠ " + e.Text
			if len(e.Degraded) > 0 {
				msg += " (" + strings.Join(e.Degraded, ", ") + ")"
			}
			block = theme.WarningBanner.Width(cardWidth).Render(terminalText(msg))

		case entryError:
			prefix := "Error"
			if e.Code != 0 {
				prefix = fmt.Sprintf("Error (%d)", e.Code)
			}
			block = theme.ErrorText.Width(width).Render(prefix + ": " + terminalText(e.Text))

		case entryUsage:
			if e.Usage == nil {
				continue
			}
			u := e.Usage
			line := fmt.Sprintf("usage [%s/%s]: in=%d out=%d cached=%d",
				u.Provider, u.Model, u.InputTokens, u.OutputTokens, u.CachedTokens)
			if e.DurationMs > 0 {
				line = fmt.Sprintf("Turn completed in %dms · %s", e.DurationMs, line)
			}
			block = theme.UsageText.Render(terminalText(line))

		case entryNotice:
			block = theme.SystemNotice.Width(width).Render("• " + terminalText(e.Text))

		case entryDiff:
			block = renderUnifiedDiffCard(theme, e, cardWidth)
		}
		e.rendered = block
		e.renderedWidth = width
		e.renderedReasoning = showReasoning
		blocks = append(blocks, block)
	}

	return strings.Join(blocks, "\n\n")
}

var inlineCode = regexp.MustCompile("`[^`\n]+`")

func renderAssistantText(theme Theme, text string, width int) string {
	rawLines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	var fence byte
	var fenceCount int
	var fenceLang string
	var codeLines []string

	flushCodeBlock := func() {
		if len(codeLines) == 0 && fenceLang == "" {
			return
		}
		innerW := max(16, min(width, 106)-4)
		var content []string
		if fenceLang != "" {
			content = append(content, theme.ToolHeader.Render(fenceLang))
		}
		for _, cl := range codeLines {
			content = append(content, theme.AssistantText.Render(ansi.Hardwrap(strings.ReplaceAll(cl, "\t", "    "), innerW, true)))
		}
		box := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#2D2A26")).
			Padding(0, 1).
			Width(min(width, 108)).
			Render(strings.Join(content, "\n"))
		out = append(out, box)
		codeLines = nil
		fenceLang = ""
	}

	for _, line := range rawLines {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 && len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			run := len(trimmed) - len(strings.TrimLeft(trimmed, string(trimmed[0])))
			switch {
			case fenceCount == 0 && run >= 3 && (trimmed[0] == '~' || !strings.ContainsRune(trimmed[run:], '`')):
				fence, fenceCount = trimmed[0], run
				fenceLang = strings.TrimSpace(trimmed[run:])
				continue
			case trimmed[0] == fence && run >= fenceCount && strings.TrimSpace(trimmed[run:]) == "":
				fenceCount = 0
				flushCodeBlock()
				continue
			}
		}
		if fenceCount > 0 {
			codeLines = append(codeLines, line)
			continue
		}

		// Headings (#, ##, ###, ...)
		if strings.HasPrefix(trimmed, "#") {
			hashes := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			if hashes >= 1 && hashes <= 6 && len(trimmed) > hashes && trimmed[hashes] == ' ' {
				headingText := strings.TrimSpace(trimmed[hashes+1:])
				out = append(out, ansi.Wrap(theme.ToolHeader.Bold(true).Render(headingText), min(width, 110), ""))
				continue
			}
		}

		// Bullet lists (- or * )
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			indent := strings.Repeat(" ", len(line)-len(trimmed))
			body := renderInlineMarkdown(theme, trimmed[2:])
			out = append(out, ansi.Wrap(theme.AssistantText.Render(indent+"• ")+body, min(width, 110), ""))
			continue
		}

		out = append(out, ansi.Wrap(renderInlineMarkdown(theme, line), min(width, 110), ""))
	}
	if fenceCount > 0 {
		flushCodeBlock()
	}
	return strings.Join(out, "\n")
}

func renderInlineMarkdown(theme Theme, line string) string {
	var b strings.Builder
	i := 0
	n := len(line)
	for i < n {
		if line[i] == '`' {
			if end := strings.IndexByte(line[i+1:], '`'); end >= 0 {
				code := line[i+1 : i+1+end]
				b.WriteString(theme.InlineCode.Render(code))
				i = i + 1 + end + 1
				continue
			}
		}
		if i+1 < n && line[i] == '*' && line[i+1] == '*' {
			if end := strings.Index(line[i+2:], "**"); end >= 0 {
				bold := line[i+2 : i+2+end]
				b.WriteString(theme.AssistantText.Bold(true).Render(bold))
				i = i + 2 + end + 2
				continue
			}
		}
		next := n
		if idx := strings.IndexByte(line[i+1:], '`'); idx >= 0 && i+1+idx < next {
			next = i + 1 + idx
		}
		if idx := strings.Index(line[i+1:], "**"); idx >= 0 && i+1+idx < next {
			next = i + 1 + idx
		}
		b.WriteString(theme.AssistantText.Render(line[i:next]))
		i = next
	}
	return b.String()
}

func renderUnifiedDiffCard(theme Theme, e *transcriptEntry, width int) string {
	header := theme.DiffHeader.Render(fmt.Sprintf("Workspace diff (%s, %d file(s))", terminalText(e.DiffSource), e.DiffFiles))
	rawLines := strings.Split(strings.TrimRight(terminalText(e.Text), "\n"), "\n")
	rendered := make([]string, 0, len(rawLines)+2)
	rendered = append(rendered, header)
	innerW := width - theme.ToolCard.GetHorizontalFrameSize()
	if innerW < 16 {
		innerW = 16
	}
	for _, line := range rawLines {
		switch {
		case strings.HasPrefix(line, "diff --git "),
			strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "--- "),
			strings.HasPrefix(line, "+++ "):
			rendered = append(rendered, theme.DiffHeader.Render(line))
		case strings.HasPrefix(line, "@@"):
			rendered = append(rendered, theme.DiffHunk.Render(line))
		case strings.HasPrefix(line, "+"):
			rendered = append(rendered, theme.DiffAdd.Width(innerW).Render(line))
		case strings.HasPrefix(line, "-"):
			rendered = append(rendered, theme.DiffDel.Width(innerW).Render(line))
		default:
			rendered = append(rendered, theme.DiffContext.Render(line))
		}
	}
	if e.Truncated {
		rendered = append(rendered, theme.SystemNotice.Render("... (diff truncated)"))
	}
	return renderToolTranscript(theme, width, rendered)
}

func renderToolCard(theme Theme, tc *toolCardState, width int) string {
	var badge string
	switch tc.Status {
	case "completed":
		badge = theme.ToolStatusOK.Render("✓ OK")
	case "failed":
		badge = theme.ToolStatusErr.Render("ERR")
	case "denied":
		badge = theme.ToolStatusErr.Render("DENIED")
	case "running":
		badge = theme.ToolStatusRun.Render("◈ RUNNING")
	default:
		badge = theme.ToolStatusRun.Render("◈ PROPOSED")
	}

	title := theme.ToolHeader.Render(fmt.Sprintf("%s [T%d]", terminalText(tc.Tool), tc.Tier))
	if tc.ArgsSummary != "" {
		title += " " + theme.ToolOutput.Render(terminalText(tc.ArgsSummary))
	}
	header := badge + " " + title
	if tc.SandboxProfile != "" {
		header += " " + theme.SystemNotice.Render("("+terminalText(tc.SandboxProfile)+")")
	}

	var lines []string
	lines = append(lines, header)

	if len(tc.DiffPreview) > 0 {
		innerW := width - theme.ToolCard.GetHorizontalFrameSize()
		if innerW < 16 {
			innerW = 16
		}
		for _, raw := range tc.DiffPreview {
			dl := terminalText(raw)
			switch {
			case strings.HasPrefix(dl, "--- "), strings.HasPrefix(dl, "+++ "):
				lines = append(lines, theme.DiffHeader.Render(dl))
			case strings.HasPrefix(dl, "@@"):
				lines = append(lines, theme.DiffHunk.Render(dl))
			case strings.HasPrefix(dl, "+"):
				lines = append(lines, theme.DiffAdd.Width(innerW).Render(dl))
			case strings.HasPrefix(dl, "-"):
				lines = append(lines, theme.DiffDel.Width(innerW).Render(dl))
			default:
				lines = append(lines, theme.DiffContext.Render(dl))
			}
		}
	}

	if out := normalizeAndClampToolOutput(terminalText(tc.Output.String()), 14); out != "" {
		lines = append(lines, theme.ToolOutput.Render(out))
		if tc.OutputTrimmed {
			lines = append(lines, theme.SystemNotice.Render("... (output truncated in view)"))
		}
	}
	if tc.Summary != "" || tc.DurationMs > 0 || tc.ExitCode != nil {
		meta := tc.Summary
		if tc.DurationMs > 0 {
			if meta != "" {
				meta += fmt.Sprintf(" · %dms", tc.DurationMs)
			} else {
				meta = fmt.Sprintf("%dms", tc.DurationMs)
			}
		}
		if meta != "" {
			lines = append(lines, theme.SystemNotice.Render(terminalText(meta)))
		}
	}

	return renderToolTranscript(theme, width, lines)
}

func normalizeAndClampToolOutput(raw string, maxLines int) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	norm = strings.TrimRight(norm, "\n")
	if norm == "" {
		return ""
	}
	rawLines := strings.Split(norm, "\n")
	compact := make([]string, 0, len(rawLines))
	prevBlank := false
	for _, l := range rawLines {
		isBlank := strings.TrimSpace(l) == ""
		if isBlank && prevBlank {
			continue
		}
		compact = append(compact, l)
		prevBlank = isBlank
	}
	if maxLines > 0 && len(compact) > maxLines {
		omitted := len(compact) - maxLines
		compact = append(compact[:maxLines], fmt.Sprintf("… %d lines omitted", omitted))
	}
	return strings.Join(compact, "\n")
}

func renderToolTranscript(theme Theme, width int, lines []string) string {
	inner := strings.ReplaceAll(lipgloss.JoinVertical(lipgloss.Left, lines...), "\t", "    ")
	body := ansi.Hardwrap(inner, max(1, width-theme.ToolCard.GetHorizontalFrameSize()), true)
	return theme.ToolCard.Width(width).Render(body)
}

func shortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return id[:14]
}

func extractPatchDiffPreview(tool string, raw json.RawMessage) []string {
	if tool != "fs_patch" || len(raw) == 0 {
		return nil
	}
	var args struct {
		DryRun     bool `json:"dryRun"`
		Operations []struct {
			Op      string  `json:"op"`
			Path    string  `json:"path"`
			NewPath *string `json:"newPath"`
			Content *string `json:"content"`
			Hunks   []struct {
				OldStart int    `json:"oldStart"`
				OldLines int    `json:"oldLines"`
				OldText  string `json:"oldText"`
				NewText  string `json:"newText"`
			} `json:"hunks"`
		} `json:"operations"`
	}
	if json.Unmarshal(raw, &args) != nil || len(args.Operations) == 0 {
		return nil
	}

	const maxLines = 16
	var out []string
	addLine := func(s string) bool {
		if len(out) >= maxLines {
			return false
		}
		if len(s) > 160 {
			s = truncateUTF8Bytes(s, 157) + "..."
		}
		out = append(out, s)
		return true
	}

	for _, op := range args.Operations {
		if len(out) >= maxLines {
			break
		}
		switch op.Op {
		case "create":
			if !addLine("+++ b/" + op.Path + " (new file)") {
				break
			}
			if op.Content != nil {
				for _, l := range strings.Split(strings.TrimRight(*op.Content, "\n"), "\n") {
					if !addLine("+" + l) {
						break
					}
				}
			}
		case "replace":
			if !addLine("--- a/"+op.Path) || !addLine("+++ b/"+op.Path) {
				break
			}
			for _, h := range op.Hunks {
				if !addLine(fmt.Sprintf("@@ -%d,%d @@", h.OldStart, h.OldLines)) {
					break
				}
				if h.OldText != "" {
					for _, l := range strings.Split(strings.TrimRight(h.OldText, "\n"), "\n") {
						if !addLine("-" + l) {
							break
						}
					}
				}
				if h.NewText != "" {
					for _, l := range strings.Split(strings.TrimRight(h.NewText, "\n"), "\n") {
						if !addLine("+" + l) {
							break
						}
					}
				}
			}
		case "delete":
			_ = addLine("--- a/" + op.Path + " (deleted)")
		case "rename":
			dst := ""
			if op.NewPath != nil {
				dst = *op.NewPath
			}
			_ = addLine(fmt.Sprintf("rename %s -> %s", op.Path, dst))
		}
	}
	if len(out) >= maxLines {
		out[maxLines-1] = "... (diff preview truncated; run /diff for full diff)"
	}
	return out
}
