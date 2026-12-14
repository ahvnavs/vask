package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/vask-ai/vask/internal/ipc"
)

var ansiRegexp = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func stripANSI(s string) string {
	return ansiRegexp.ReplaceAllString(s, "")
}

type recordedApproval struct {
	SessionID  string
	ApprovalID string
	Decision   string
}

type fakeBackend struct {
	mu           sync.Mutex
	events       chan ipc.EventEmittedParams
	submitted    []ipc.TurnSubmitParams
	cancelled    []ipc.TurnCancelParams
	approvals    []recordedApproval
	detached     []string
	sessionsList *ipc.SessionListResult
	modelsList   *ipc.ModelsListResult
	mcpList      *ipc.MCPListResult
	mcpReload    *ipc.MCPReloadResult
	compactRes   *ipc.SessionCompactResult
	diffRes      *ipc.SessionDiffResult
	rewindRes    *ipc.SessionRewindResult
	compactCalls []ipc.SessionCompactParams
	rewindCalls  []ipc.SessionRewindParams
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		events: make(chan ipc.EventEmittedParams, 64),
		sessionsList: &ipc.SessionListResult{
			Sessions: []ipc.SessionSummary{
				{
					SessionID:     "ses_test123",
					WorkspaceRoot: "/tmp/repo",
					Status:        "idle",
					LastSeq:       5,
				},
			},
		},
		modelsList: &ipc.ModelsListResult{
			DefaultProfile:  "coding",
			DefaultModel:    "llama3.2:latest",
			OllamaBaseURL:   "http://127.0.0.1:11434",
			OllamaReachable: true,
			Profiles: []ipc.ProfileInfo{
				{Name: "coding", Provider: "openai_compat", Model: "qwen2.5-coder:32b", Default: true},
			},
			OllamaModels: []ipc.OllamaModelInfo{
				{Name: "llama3.2:latest"},
			},
		},
		mcpList: &ipc.MCPListResult{
			Servers: []ipc.MCPServerInfo{
				{
					Name:      "demo",
					Transport: "stdio",
					Source:    "user",
					Enabled:   true,
					Trusted:   true,
					Status:    "connected",
					Tools: []ipc.MCPToolInfo{
						{Name: "mcp__demo__echo", OriginalName: "echo", Description: "Echo text", Tier: 1},
					},
				},
			},
		},
		mcpReload: &ipc.MCPReloadResult{
			Reloaded: true,
			Servers: []ipc.MCPServerInfo{
				{
					Name:      "demo",
					Transport: "stdio",
					Source:    "user",
					Enabled:   true,
					Trusted:   true,
					Status:    "connected",
					Tools: []ipc.MCPToolInfo{
						{Name: "mcp__demo__echo", OriginalName: "echo", Description: "Echo text", Tier: 1},
					},
				},
			},
		},
		compactRes: &ipc.SessionCompactResult{
			Compacted:             true,
			SessionID:             "ses_01TESTSESSION",
			CompactedThroughSeq:   10,
			EstimatedTokensBefore: 30000,
			EstimatedTokensAfter:  1200,
		},
		diffRes: &ipc.SessionDiffResult{
			SessionID: "ses_01TESTSESSION",
			Source:    "snapshots",
			Diff:      "--- a/foo.txt\n+++ b/foo.txt\n@@ -1,1 +1,1 @@\n-old\n+new",
			Files:     []ipc.DiffFileSummary{{Path: "foo.txt", Status: "modified"}},
		},
		rewindRes: &ipc.SessionRewindResult{
			SessionID:     "ses_01TESTSESSION",
			RewoundTurns:  1,
			RewoundToSeq:  4,
			RestoredFiles: []string{"foo.txt"},
		},
	}
}

func (f *fakeBackend) SessionList(_ context.Context, _ ipc.SessionListParams) (*ipc.SessionListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionsList, nil
}

func (f *fakeBackend) SessionAttach(_ context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error) {
	return &ipc.SessionAttachResult{SessionID: params.SessionID, Status: "idle"}, nil
}

func (f *fakeBackend) SessionDetach(_ context.Context, sessionID string) (*ipc.SessionDetachResult, error) {
	f.mu.Lock()
	f.detached = append(f.detached, sessionID)
	f.mu.Unlock()
	return &ipc.SessionDetachResult{Detached: true, SessionID: sessionID}, nil
}

func (f *fakeBackend) TurnSubmit(_ context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error) {
	f.mu.Lock()
	f.submitted = append(f.submitted, params)
	f.mu.Unlock()
	return &ipc.TurnSubmitResult{Accepted: true, OpID: "op_1", TurnID: "trn_1", QueuedDepth: 1}, nil
}

func (f *fakeBackend) TurnCancel(_ context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error) {
	f.mu.Lock()
	f.cancelled = append(f.cancelled, params)
	f.mu.Unlock()
	return &ipc.TurnCancelResult{Interrupting: true, TurnID: params.TurnID}, nil
}

func (f *fakeBackend) ApprovalDecide(_ context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error) {
	f.mu.Lock()
	f.approvals = append(f.approvals, recordedApproval{
		SessionID:  params.SessionID,
		ApprovalID: params.ApprovalID,
		Decision:   params.Decision,
	})
	f.mu.Unlock()
	return &ipc.ApprovalDecideResult{Accepted: true, ApprovalID: params.ApprovalID}, nil
}

func (f *fakeBackend) ModelsList(_ context.Context, _ ipc.ModelsListParams) (*ipc.ModelsListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelsList, nil
}

func (f *fakeBackend) MCPList(_ context.Context, _ ipc.MCPListParams) (*ipc.MCPListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mcpList, nil
}

func (f *fakeBackend) MCPReload(_ context.Context, _ ipc.MCPReloadParams) (*ipc.MCPReloadResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mcpReload, nil
}

func (f *fakeBackend) SessionCompact(_ context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, error) {
	f.mu.Lock()
	f.compactCalls = append(f.compactCalls, params)
	defer f.mu.Unlock()
	return f.compactRes, nil
}

func (f *fakeBackend) SessionDiff(_ context.Context, _ ipc.SessionDiffParams) (*ipc.SessionDiffResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.diffRes, nil
}

func (f *fakeBackend) SessionRewind(_ context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, error) {
	f.mu.Lock()
	f.rewindCalls = append(f.rewindCalls, params)
	defer f.mu.Unlock()
	return f.rewindRes, nil
}

func (f *fakeBackend) SubagentList(_ context.Context, _ ipc.SubagentListParams) (*ipc.SubagentListResult, error) {
	return &ipc.SubagentListResult{Subagents: []ipc.SubagentInfo{}}, nil
}

func (f *fakeBackend) SubagentCancel(_ context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, error) {
	return &ipc.SubagentCancelResult{Cancelled: true, SubagentID: params.SubagentID, Status: "cancelled"}, nil
}

func (f *fakeBackend) ScheduleList(_ context.Context) (*ipc.ScheduleListResult, error) {
	return &ipc.ScheduleListResult{Schedules: []ipc.ScheduleInfo{}}, nil
}

func (f *fakeBackend) ScheduleToggle(_ context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, error) {
	return &ipc.ScheduleToggleResult{Schedule: ipc.ScheduleInfo{ID: params.ID, Enabled: params.Enabled}}, nil
}

func (f *fakeBackend) ScheduleDelete(_ context.Context, id string) (*ipc.ScheduleDeleteResult, error) {
	return &ipc.ScheduleDeleteResult{Deleted: true, ID: id}, nil
}

func (f *fakeBackend) ScheduleRunNow(_ context.Context, id string) (*ipc.ScheduleRunNowResult, error) {
	return &ipc.ScheduleRunNowResult{Triggered: true, ScheduleID: id, SessionID: "ses_sched", TurnID: "trn_sched"}, nil
}

func (f *fakeBackend) Events() <-chan ipc.EventEmittedParams { return f.events }
func (f *fakeBackend) Close() error                          { return nil }

func newTestModel(fb *fakeBackend) Model {
	return NewModel(Options{
		Backend:         fb,
		SessionID:       "ses_01TESTSESSION",
		WorkspaceRoot:   "/home/user/myrepo",
		ProviderProfile: "coding",
		Model:           "qwen2.5-coder:32b",
		ApprovalMode:    "ask",
		RunnerReady:     true,
		LandlockABI:     5,
	})
}

func makeEvent(seq int64, turnID, typ string, payload any) ipc.EventEmittedParams {
	raw, _ := json.Marshal(payload)
	return ipc.EventEmittedParams{
		SessionID: "ses_01TESTSESSION",
		Seq:       seq,
		TurnID:    turnID,
		TsUnixMs:  1796502700000 + seq,
		Type:      typ,
		Payload:   raw,
	}
}

func TestModelWindowResizeAndBackgroundColor(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = updated.(Model)
	if m.width != 120 || m.height != 40 {
		t.Fatalf("expected 120x40, got %dx%d", m.width, m.height)
	}

	// Verify light/dark theme switching via BackgroundColorMsg (v2).
	updated, _ = m.Update(tea.BackgroundColorMsg{Color: color.RGBA{R: 255, G: 255, B: 255, A: 255}})
	m = updated.(Model)
	if m.hasDarkBg {
		t.Fatalf("expected white BackgroundColorMsg to set light mode")
	}
	updated, _ = m.Update(tea.BackgroundColorMsg{Color: color.RGBA{R: 13, G: 17, B: 23, A: 255}})
	m = updated.(Model)
	if !m.hasDarkBg {
		t.Fatalf("expected dark BackgroundColorMsg to set dark mode")
	}

	v := m.View()
	if v.AltScreen || v.MouseMode != tea.MouseModeNone || v.DisableBracketedPasteMode {
		t.Fatalf("expected native scrollback, mouse selection, and bracketed paste, got %+v", v)
	}
	if lipgloss.Height(v.Content) >= m.height {
		t.Fatalf("idle inline view consumed the entire terminal: %q", v.Content)
	}
	if !strings.Contains(v.Content, "myrepo") || !strings.Contains(stripANSI(v.Content), "● landlock") {
		t.Fatalf("expected header bar metadata in view, got:\n%s", v.Content)
	}
}

func TestModelStreamingEventsReasoningAndDegradedWarning(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 38})

	events := []ipc.EventEmittedParams{
		makeEvent(1, "trn_1", "op.accepted", map[string]any{"prompt": "inspect main.go"}),
		makeEvent(2, "trn_1", "session.state_changed", map[string]any{"from": "idle", "to": "running"}),
		makeEvent(3, "trn_1", "turn.started", map[string]any{"provider": "openai_compat", "model": "qwen2.5-coder:32b"}),
		makeEvent(4, "trn_1", "security.warning", map[string]any{
			"code":                 "DEGRADED_SANDBOX",
			"message":              "landlock missing",
			"degradedCapabilities": []string{"landlock"},
		}),
		makeEvent(5, "trn_1", "assistant.delta", map[string]any{"channel": "reasoning", "delta": "thinking quietly"}),
		makeEvent(6, "trn_1", "assistant.delta", map[string]any{"channel": "text", "delta": "Hello "}),
		makeEvent(7, "trn_1", "assistant.delta", map[string]any{"channel": "text", "delta": "world!"}),
		makeEvent(8, "trn_1", "tool.proposed", map[string]any{"callId": "c1", "tool": "exec_run", "tier": 1, "args": map[string]any{"argv": []string{"go", "test"}}}),
		makeEvent(9, "trn_1", "tool.started", map[string]any{"callId": "c1", "tool": "exec_run", "sandboxProfile": "workspace_write"}),
		makeEvent(10, "trn_1", "tool.output_delta", map[string]any{"callId": "c1", "stream": "stdout", "chunk": "PASS\n"}),
		makeEvent(11, "trn_1", "tool.completed", map[string]any{"callId": "c1", "tool": "exec_run", "ok": true, "exitCode": 0, "durationMs": 42, "summary": "exit 0"}),
		makeEvent(12, "trn_1", "runner.restarted", map[string]any{"workspaceRoot": "/home/user/myrepo"}),
		makeEvent(13, "trn_1", "turn.usage", map[string]any{"inputTokens": 100, "outputTokens": 25, "cachedTokens": 10, "provider": "openai_compat", "model": "qwen2.5-coder:32b"}),
		makeEvent(14, "trn_1", "turn.completed", map[string]any{"durationMs": 120, "finalText": "Hello world!"}),
	}

	for _, ev := range events[:len(events)-1] {
		m = updateModel(t, m, EventMsg{Event: ev})
	}
	if !strings.Contains(m.View().Content, "Hello world!") {
		t.Fatal("active response was missing from the inline view")
	}
	m.backend = nil
	updated, print := m.Update(EventMsg{Event: events[len(events)-1]})
	m = updated.(Model)
	if print == nil {
		t.Fatal("completed turn did not queue terminal output")
	}
	if _, duplicate := m.Update(EventMsg{Event: events[len(events)-1]}); duplicate != nil {
		t.Fatal("replayed completed event queued duplicate terminal output")
	}
	if strings.Contains(m.View().Content, "Hello world!") {
		t.Fatal("completed response is still in the live view")
	}
	view := m.transcript.renderFrom(m.theme, m.width-1, false, 0)
	for _, want := range []string{
		"landlock missing",
		"inspect main.go",
		"Hello world!",
		"exec_run [T1]",
		"PASS",
		"in=100 out=25 cached=10",
		"/reasoning to expand",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected view to contain %q, got:\n%s", want, view)
		}
	}
	if strings.Contains(view, "thinking quietly") {
		t.Fatalf("expected reasoning text to be collapsed initially")
	}

	// Ctrl+T expands reasoning.
	m = updateModel(t, m, tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	if !strings.Contains(m.View().Content, "thinking quietly") {
		t.Fatalf("expected reasoning text after Ctrl+T")
	}
}

func TestModelApprovalModalTier1AndTier2Enforcement(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 38})

	// Tier 1 approval requested.
	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "trn_1", "tool.proposed", map[string]any{
		"callId": "call_1", "tool": "fs_patch", "tier": 1,
	})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "trn_1", "approval.requested", map[string]any{
		"approvalId": "apr_t1",
		"callId":     "call_1",
		"tier":       1,
		"summary":    "Patch main.go",
		"paths":      []string{"main.go"},
	})})

	v1 := stripANSI(m.View().Content)
	if !strings.Contains(v1, "[s] Allow for session") {
		t.Fatalf("expected [s] Allow for session on Tier 1, got:\n%s", v1)
	}

	// Press 'a' -> executes allow_once cmd.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected tea.Cmd from pressing 'a' on approval modal")
	}
	msg := cmd()
	m = updateModel(t, m, msg)

	// Tier 2 approval requested: 's' MUST be hidden and rejected.
	m = updateModel(t, m, EventMsg{Event: makeEvent(3, "trn_1", "tool.proposed", map[string]any{
		"callId": "call_2", "tool": "exec_run", "tier": 2,
	})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(4, "trn_1", "approval.requested", map[string]any{
		"approvalId": "apr_t2",
		"callId":     "call_2",
		"tier":       2,
		"summary":    "Push git branch",
		"command":    "git push origin main",
	})})

	v2 := stripANSI(m.View().Content)
	if strings.Contains(v2, "[s] Allow for session") {
		t.Fatalf("Tier 2 approval modal must NOT show [s] Allow for session:\n%s", v2)
	}
	if !strings.Contains(v2, "session grant disabled on Tier 2") {
		t.Fatalf("expected Tier 2 notice in approval modal:\n%s", v2)
	}

	// Pressing 's' on Tier 2 must not trigger ApprovalDecide.
	updated, cmd = m.Update(tea.KeyPressMsg{Code: 's', Text: "s"})
	m = updated.(Model)
	if cmd != nil {
		t.Fatal("pressing 's' on Tier 2 must not emit an approval decision cmd")
	}

	// Pressing 'd' denies Tier 2.
	updated, cmd = m.Update(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected cmd on 'd' deny")
	}
	m = updateModel(t, m, cmd())

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.approvals) != 2 {
		t.Fatalf("expected 2 approval decisions recorded, got %d: %+v", len(fb.approvals), fb.approvals)
	}
	if fb.approvals[0].ApprovalID != "apr_t1" || fb.approvals[0].Decision != "allow_once" {
		t.Fatalf("unexpected first approval decision: %+v", fb.approvals[0])
	}
	if fb.approvals[1].ApprovalID != "apr_t2" || fb.approvals[1].Decision != "deny" {
		t.Fatalf("unexpected second approval decision: %+v", fb.approvals[1])
	}
}

func TestModelComposerSubmitCancelDetachAndSlashCommands(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 100, Height: 32})

	// Shift+Enter inserts a newline instead of submitting.
	m.ta.SetValue("line1")
	m.ta.MoveToEnd()
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	m = updateModel(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if !strings.Contains(m.ta.Value(), "\n") {
		t.Fatalf("expected Shift+Enter to insert newline, got %q", m.ta.Value())
	}

	// Slash command /model updates model override for subsequent turn.submit.
	m.ta.SetValue("/model gemini/gemini-3.5-flash-lite")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if cmd != nil {
		// /model updates local state synchronously without RPC
		_ = cmd
	}
	if m.modelOverride != "gemini:gemini-3.5-flash-lite" {
		t.Fatalf("expected normalized modelOverride gemini:gemini-3.5-flash-lite, got %q", m.modelOverride)
	}

	// Regular prompt + Enter submits turn via tea.Cmd.
	m.ta.SetValue("run tests")
	updated, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected submitTurnCmd on Enter")
	}
	m = updateModel(t, m, cmd())

	fb.mu.Lock()
	if len(fb.submitted) != 1 || fb.submitted[0].Prompt != "run tests" {
		fb.mu.Unlock()
		t.Fatalf("unexpected submitted turns: %+v", fb.submitted)
	}
	if fb.submitted[0].ModelOverride == nil || *fb.submitted[0].ModelOverride != "gemini:gemini-3.5-flash-lite" {
		fb.mu.Unlock()
		t.Fatalf("expected modelOverride propagated, got %+v", fb.submitted[0].ModelOverride)
	}
	fb.mu.Unlock()

	// Esc cancels active turn.
	updated, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected cancelTurnCmd on Esc during active turn")
	}
	m = updateModel(t, m, cmd())
	fb.mu.Lock()
	if len(fb.cancelled) != 1 || fb.cancelled[0].TurnID != "trn_1" {
		fb.mu.Unlock()
		t.Fatalf("expected TurnCancel for trn_1, got %+v", fb.cancelled)
	}
	fb.mu.Unlock()

	// Ctrl+D detaches cleanly without issuing TurnCancel.
	updated, cmd = m.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected detachCmd on Ctrl+D")
	}
	resMsg := cmd()
	if _, ok := resMsg.(DetachedMsg); !ok {
		t.Fatalf("expected DetachedMsg, got %T", resMsg)
	}
	_, quitCmd := m.Update(resMsg)
	if quitCmd == nil {
		t.Fatal("expected tea.Quit cmd after DetachedMsg")
	}
	if remaining := quitCmd(); remaining == nil {
		t.Fatal("expected scrollback flush and quit")
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.detached) != 1 || fb.detached[0] != "ses_01TESTSESSION" {
		t.Fatalf("expected SessionDetach called, got %+v", fb.detached)
	}
	if len(fb.cancelled) != 1 {
		t.Fatalf("Ctrl+D detach must not cancel active turn; cancelled count=%d", len(fb.cancelled))
	}
}

func TestModelSlashApprovalAutoOnlyAutoApprovesTier1(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 100, Height: 32})

	m.ta.SetValue("/approval auto")
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.approvalMode != "auto" {
		t.Fatalf("expected approvalMode auto, got %q", m.approvalMode)
	}

	// Live Tier 1 approval.requested (seq > replayCutoff) returns an auto-approve cmd.
	updated, cmd := m.Update(EventMsg{Event: makeEvent(1, "trn_1", "approval.requested", map[string]any{
		"approvalId": "apr_auto_1",
		"callId":     "c1",
		"tier":       1,
		"summary":    "Write file",
	})})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected auto-approve cmd for live Tier 1 approval")
	}
	// Close fb.events so waitForEventCmd inside tea.Batch returns immediately instead of blocking.
	close(fb.events)
	// Execute the batch to run decideApprovalCmd.
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, subCmd := range batch {
			if subCmd != nil {
				if msg := subCmd(); msg != nil {
					if dec, isDec := msg.(ApprovalDecidedMsg); isDec {
						m = updateModel(t, m, dec)
					}
				}
			}
		}
	}

	// Tier 2 must NEVER auto-approve even in /approval auto mode.
	updated, _ = m.Update(EventMsg{Event: makeEvent(2, "trn_1", "approval.requested", map[string]any{
		"approvalId": "apr_t2_manual",
		"callId":     "c2",
		"tier":       2,
		"summary":    "Write .git/config",
	})})
	m = updated.(Model)
	if len(m.pendingApprovals) != 1 || m.pendingApprovals[0].ApprovalID != "apr_t2_manual" {
		t.Fatalf("expected Tier 2 approval to remain pending for manual decision, got %+v", m.pendingApprovals)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.approvals) != 1 || fb.approvals[0].ApprovalID != "apr_auto_1" || fb.approvals[0].Decision != "allow_session" {
		t.Fatalf("expected only Tier 1 auto-approved via allow_session, got %+v", fb.approvals)
	}
}

func updateModel(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	updated, _ := m.Update(msg)
	res, ok := updated.(Model)
	if !ok {
		t.Fatalf("unexpected model type %T", updated)
	}
	return res
}

func TestModelV02SlashCommandsModelsCompactDiffRewind(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 38})

	runSlash := func(line string) {
		m.ta.SetValue(line)
		updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = updated.(Model)
		if cmd == nil {
			t.Fatalf("expected tea.Cmd for %q", line)
		}
		m = updateModel(t, m, cmd())
	}

	runSlash("/models")
	if view := stripANSI(m.View().Content); !strings.Contains(view, "llama3.2:latest") || !strings.Contains(view, "reachable") {
		t.Fatalf("expected /models output in transcript, got:\n%s", view)
	}

	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	runSlash("/compact focus on tests")
	if len(fb.compactCalls) != 1 || fb.compactCalls[0].Instructions != "focus on tests" {
		t.Fatalf("unexpected compactCalls: %+v", fb.compactCalls)
	}
	m = updateModel(t, m, EventMsg{Event: makeEvent(10, "", "session.compacted", map[string]any{
		"compactedThroughSeq":   10,
		"estimatedTokensBefore": 30000,
		"estimatedTokensAfter":  1200,
	})})
	if view := stripANSI(m.View().Content); !strings.Contains(view, "Context compacted through seq 10") {
		t.Fatalf("expected compaction notice in transcript, got:\n%s", view)
	}

	runSlash("/diff")
	if view := stripANSI(m.View().Content); !strings.Contains(view, "--- a/foo.txt") || !strings.Contains(view, "+new") {
		t.Fatalf("expected /diff output in transcript, got:\n%s", view)
	}

	runSlash("/rewind 2 --force")
	if len(fb.rewindCalls) != 1 || fb.rewindCalls[0].Turns != 2 || !fb.rewindCalls[0].Force {
		t.Fatalf("unexpected rewindCalls: %+v", fb.rewindCalls)
	}
	m = updateModel(t, m, EventMsg{Event: makeEvent(11, "", "session.rewound", map[string]any{
		"rewoundTurns":  1,
		"rewoundToSeq":  4,
		"restoredFiles": []string{"foo.txt"},
		"deletedFiles":  []string{},
	})})
	if view := stripANSI(m.View().Content); !strings.Contains(view, "Rewound 1 turn(s) to seq 4") {
		t.Fatalf("expected rewind notice in transcript, got:\n%s", view)
	}

	runSlash("/mcp")
	if view := stripANSI(m.View().Content); !strings.Contains(view, "mcp__demo__echo") || !strings.Contains(view, "connected") {
		t.Fatalf("expected /mcp output in transcript, got:\n%s", view)
	}

	runSlash("/mcp reload")
	if view := stripANSI(m.View().Content); !strings.Contains(view, "MCP servers reloaded:") {
		t.Fatalf("expected /mcp reload output in transcript, got:\n%s", view)
	}
}

func TestModelAggregatesMultiStepUsageIntoSingleTurnCompletedFooter(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 40})

	events := []ipc.EventEmittedParams{
		makeEvent(1, "trn_agg", "op.accepted", map[string]any{"prompt": "list files"}),
		makeEvent(2, "trn_agg", "turn.started", map[string]any{"provider": "openai_compat", "model": "qwen2.5-coder:32b"}),
		makeEvent(3, "trn_agg", "turn.usage", map[string]any{"inputTokens": 120, "outputTokens": 20, "cachedTokens": 5, "provider": "openai_compat", "model": "qwen2.5-coder:32b"}),
		makeEvent(4, "trn_agg", "tool.proposed", map[string]any{"callId": "c_list", "tool": "fs_list", "tier": 0, "args": map[string]any{"path": "."}}),
		makeEvent(5, "trn_agg", "tool.completed", map[string]any{"callId": "c_list", "tool": "fs_list", "ok": true, "durationMs": 5, "summary": "listed . (3 entries)"}),
		makeEvent(6, "trn_agg", "assistant.delta", map[string]any{"channel": "text", "delta": "Found 3 entries."}),
		makeEvent(7, "trn_agg", "turn.usage", map[string]any{"inputTokens": 180, "outputTokens": 45, "cachedTokens": 10, "provider": "openai_compat", "model": "qwen2.5-coder:32b"}),
		makeEvent(8, "trn_agg", "turn.completed", map[string]any{"durationMs": 250, "finalText": "Found 3 entries."}),
	}
	for _, ev := range events {
		m = updateModel(t, m, EventMsg{Event: ev})
	}

	view := stripANSI(m.transcript.renderFrom(m.theme, m.width-1, false, 0))
	if count := strings.Count(view, "usage ["); count != 1 {
		t.Fatalf("expected exactly 1 aggregated usage footer line, got %d:\n%s", count, view)
	}
	if !strings.Contains(view, "Turn completed in 250ms · usage [openai_compat/qwen2.5-coder:32b]: in=300 out=65 cached=15") {
		t.Fatalf("expected aggregated usage footer, got:\n%s", view)
	}
	if idxTool, idxUsage := strings.Index(view, "fs_list [T0]"), strings.Index(view, "usage ["); idxTool < 0 || idxUsage < idxTool {
		t.Fatalf("expected usage footer after tool card, got tool=%d usage=%d\n%s", idxTool, idxUsage, view)
	}
}

func TestModelSubagentApprovalBubblingAndSlashCommands(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 38})

	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "trn_p", "subagent.started", map[string]any{
		"subagentId":     "sub_1",
		"parentTurnId":   "trn_p",
		"childSessionId": "ses_child_1",
		"role":           "coder",
		"goal":           "Add helper",
	})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "trn_p", "subagent.approval_needed", map[string]any{
		"subagentId":     "sub_1",
		"childSessionId": "ses_child_1",
		"subagentRole":   "coder",
		"approvalId":     "apr_child_1",
		"childTurnId":    "trn_c",
		"callId":         "call_c",
		"tool":           "fs_patch",
		"tier":           1,
		"summary":        "Patch helper.go",
		"paths":          []string{"helper.go"},
	})})

	view := stripANSI(m.View().Content)
	if !strings.Contains(view, "subagent:coder") || !strings.Contains(view, "Patch helper.go") {
		t.Fatalf("expected bubbled subagent approval modal, got:\n%s", view)
	}

	// Pressing 'a' must dispatch approval.decide targeting the child sessionId.
	updated, cmd := m.Update(tea.KeyPressMsg{Text: "a", Code: 'a'})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected tea.Cmd on approval keypress")
	}
	m = updateModel(t, m, cmd())
	fb.mu.Lock()
	gotApprovals := append([]recordedApproval(nil), fb.approvals...)
	fb.mu.Unlock()
	if len(gotApprovals) != 1 || gotApprovals[0].SessionID != "ses_child_1" || gotApprovals[0].ApprovalID != "apr_child_1" {
		t.Fatalf("expected approval targeting child ses_child_1, got %+v", gotApprovals)
	}

	// /agents and /schedule slash commands execute cleanly.
	for _, slash := range []string{"/agents", "/schedule"} {
		m.ta.SetValue(slash)
		u2, scmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = u2.(Model)
		if scmd == nil {
			t.Fatalf("expected tea.Cmd for %q", slash)
		}
		m = updateModel(t, m, scmd())
	}
	view2 := stripANSI(m.View().Content)
	if !strings.Contains(view2, "No subagents found.") || !strings.Contains(view2, "No schedules configured.") {
		t.Fatalf("expected /agents and /schedule output in transcript, got:\n%s", view2)
	}
}

func TestModelSurfacesTurnFailedAndStreamClosedErrors(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 38})

	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "trn_err", "turn.started", map[string]any{"model": "llama3.2:latest"})})
	if !m.isTurnActive() {
		t.Fatal("expected active turn after turn.started")
	}

	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "trn_err", "turn.failed", map[string]any{
		"code":    -32010,
		"message": "model does not support tools",
	})})
	if m.isTurnActive() {
		t.Fatal("expected turn inactive after turn.failed")
	}
	view := stripANSI(m.transcript.renderFrom(m.theme, m.width-1, false, 0) + m.View().Content)
	if !strings.Contains(view, "Error (-32010): model does not support tools") || !strings.Contains(view, "Turn failed: model does not support tools") {
		t.Fatalf("expected clear error in transcript and status notice, got:\n%s", view)
	}

	m = updateModel(t, m, EventMsg{Event: makeEvent(3, "trn_err2", "turn.started", map[string]any{"model": "llama3.2:latest"})})
	m = updateModel(t, m, StreamClosedMsg{})
	if m.isTurnActive() || m.connStatus != "disconnected" {
		t.Fatalf("expected disconnected idle state on StreamClosedMsg, active=%v conn=%s", m.isTurnActive(), m.connStatus)
	}
	if view2 := stripANSI(m.View().Content); !strings.Contains(view2, "Daemon event stream disconnected.") {
		t.Fatalf("expected disconnect error in TUI view, got:\n%s", view2)
	}
}

func TestModelStepStartedSpinnerAndMCPToggle(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 38})

	// 1. step.started surfaces immediate cold-load waiting status next to the spinner.
	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "trn_cold", "turn.started", map[string]any{"model": "llama3.2:latest"})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "trn_cold", "step.started", map[string]any{
		"step":   1,
		"model":  "llama3.2:latest",
		"status": "Waiting for llama3.2:latest...",
	})})
	if view := stripANSI(m.View().Content); !strings.Contains(view, "Waiting for llama3.2:latest...") {
		t.Fatalf("expected step.started waiting status in header spinner badge, got:\n%s", view)
	}

	// Streaming first token clears stepStatus while turn stays active.
	m = updateModel(t, m, EventMsg{Event: makeEvent(3, "trn_cold", "assistant.delta", map[string]any{"channel": "text", "delta": "Hi"})})
	if strings.Contains(stripANSI(m.View().Content), "Waiting for llama3.2:latest...") {
		t.Fatalf("expected stepStatus cleared once assistant.delta arrives")
	}
	if !m.isTurnActive() {
		t.Fatal("expected turn still active while streaming")
	}
	m = updateModel(t, m, EventMsg{Event: makeEvent(4, "trn_cold", "turn.completed", map[string]any{"durationMs": 50, "finalText": "Hi"})})

	// 2. /mcp on enables WithMCP on subsequent TurnSubmit calls; /mcp off disables it.
	m.ta.SetValue("/mcp on")
	u1, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = u1.(Model)
	if !m.withMCP {
		t.Fatal("expected /mcp on to enable withMCP")
	}

	m.ta.SetValue("hello")
	u2, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = u2.(Model)
	if cmd == nil {
		t.Fatal("expected submitTurnCmd")
	}
	m = updateModel(t, m, cmd())

	m.ta.SetValue("/mcp off")
	u3, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = u3.(Model)
	if m.withMCP {
		t.Fatal("expected /mcp off to disable withMCP")
	}

	m.ta.SetValue("hello again")
	u4, cmd2 := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = u4.(Model)
	m = updateModel(t, m, cmd2())

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.submitted) != 2 || !fb.submitted[0].WithMCP || fb.submitted[1].WithMCP {
		t.Fatalf("unexpected TurnSubmit WithMCP sequence: %+v", fb.submitted)
	}
}

func TestModelV07ModesHelpOverlayAtCompletionAndCustomCommands(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(cfgDir, "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "src", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, ".vask", "commands"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "commands", "explain.md"), []byte("---\ndescription: Explain code\nmode: ask\n---\nExplain cleanly:\n{{input}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".vask", "commands", "ws-edit.md"), []byte("---\ndescription: Try code mode\nmode: code\n---\nEdit:\n{{input}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fb := newFakeBackend()
	m := NewModel(Options{
		Backend:         fb,
		SessionID:       "ses_01V07TEST",
		WorkspaceRoot:   wsDir,
		ConfigDir:       cfgDir,
		ProviderProfile: "coding",
		Model:           "qwen2.5-coder:32b",
		Mode:            "code",
		ApprovalMode:    "ask",
		RunnerReady:     true,
		LandlockABI:     5,
	})
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 38})

	// Simulate async init completions (MCP count + workspace files + custom commands).
	m = updateModel(t, m, MCPCountLoadedMsg{Workspace: wsDir, Count: 1})
	m = updateModel(t, m, WorkspaceFilesLoadedMsg{Workspace: wsDir, Files: []string{"src/", "src/main.go"}})
	m = updateModel(t, m, loadCustomCommandsCmd(cfgDir, wsDir)())
	// Refresh header pills: mcp:1 and mode:code must appear.
	hdrView := stripANSI(m.View().Content)
	if !strings.Contains(hdrView, "mode:code") || !strings.Contains(hdrView, "mcp:1") {
		t.Fatalf("expected mode:code and mcp:1 in status header, got:\n%s", hdrView)
	}

	// /mode plan switches mode pill to mode:plan (ro).
	m.ta.SetValue("/mode plan")
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != "plan" {
		t.Fatalf("expected mode=plan, got %q", m.mode)
	}
	if !strings.Contains(stripANSI(m.View().Content), "mode:plan (ro)") {
		t.Fatalf("expected mode:plan (ro) pill in header")
	}

	// /help opens interactive overlay and Esc closes it.
	m.ta.SetValue("/help")
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.showHelpOverlay {
		t.Fatal("expected /help to open interactive help overlay")
	}
	helpView := stripANSI(m.View().Content)
	if !strings.Contains(helpView, "vask Interactive Reference") {
		t.Fatalf("expected interactive help overlay with /explain custom command, got:\n%s", helpView)
	}
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	if m.helpOffset == 0 {
		t.Fatal("expected PgDn to page through help")
	}
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.showHelpOverlay {
		t.Fatal("expected Esc to close help overlay")
	}

	// @file Tab completion in composer completes @src/m -> @src/main.go.
	m.ta.SetValue("Check @src/m")
	m.ta.MoveToEnd()
	m.refreshAtSuggestions()
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	if !strings.Contains(m.ta.Value(), "@src/main.go") {
		t.Fatalf("expected Tab to complete @src/main.go, got %q", m.ta.Value())
	}

	// Custom slash command /explain expands {{input}} and propagates frontmatter mode="ask".
	m.ta.SetValue("/explain @src/main.go")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected submitTurnCmd from /explain")
	}
	m = updateModel(t, m, cmd())

	fb.mu.Lock()
	submitted := append([]ipc.TurnSubmitParams(nil), fb.submitted...)
	fb.mu.Unlock()
	if len(submitted) != 1 || submitted[0].Mode != "ask" || !strings.Contains(submitted[0].Prompt, "Explain cleanly:\n@src/main.go") {
		t.Fatalf("unexpected custom command submission: %+v", submitted)
	}

	// Workspace custom command requesting mode=code must NOT escalate out of read-only /mode plan.
	m.ta.SetValue("/ws-edit test")
	updatedEsc, escCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updatedEsc.(Model)
	if escCmd == nil {
		t.Fatal("expected submitTurnCmd from /ws-edit")
	}
	m = updateModel(t, m, escCmd())
	fb.mu.Lock()
	lastEsc := fb.submitted[len(fb.submitted)-1]
	fb.mu.Unlock()
	if lastEsc.Mode != "plan" {
		t.Fatalf("SECURITY VIOLATION: workspace custom command escalated mode from plan to %q", lastEsc.Mode)
	}

	// turn.completed updates latency ms pill in header.
	completed := makeEvent(1, "trn_1", "turn.completed", map[string]any{"durationMs": 321, "finalText": "done"})
	completed.SessionID = m.sessionID
	m = updateModel(t, m, EventMsg{Event: completed})
	if !strings.Contains(stripANSI(m.View().Content), "321ms") {
		t.Fatalf("expected 321ms latency in header after turn.completed")
	}
}

func TestModelMultiLinePasteCollapsingNewlineKeysAndPatchDiffPreview(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 40})

	// 1. Large bracketed paste (>= 6 lines) must collapse cleanly without submitting on newline.
	pasted := strings.Join([]string{
		"Line 1: Fix auth middleware",
		"Line 2: Inspect policy.go",
		"Line 3: Add regression test",
		"Line 4: Verify CGO_ENABLED=0",
		"Line 5: Run clippy",
		"Line 6: Summarize changes",
	}, "\n")
	m = updateModel(t, m, tea.PasteMsg{Content: pasted})
	fb.mu.Lock()
	subCount := len(fb.submitted)
	fb.mu.Unlock()
	if subCount != 0 {
		t.Fatalf("expected PasteMsg never to submit turn, got %d submission(s)", subCount)
	}
	if !strings.Contains(m.ta.Value(), "[Pasted #1 · 6 lines") {
		t.Fatalf("expected collapsed paste token in composer, got %q", m.ta.Value())
	}
	viewStr := stripANSI(m.View().Content)
	if !strings.Contains(viewStr, "Pasted 1 block(s) · 6 lines") {
		t.Fatalf("expected paste line-count indicator in composer view, got:\n%s", viewStr)
	}

	// 2. Shift+Enter and Alt+Enter insert newlines without submitting.
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	m.ta.InsertString("Extra line")
	fb.mu.Lock()
	subCount = len(fb.submitted)
	fb.mu.Unlock()
	if subCount != 0 {
		t.Fatalf("expected Shift+Enter / Alt+Enter never to submit, got %d submission(s)", subCount)
	}

	// 3. Enter expands collapsed paste block back to full multi-line prompt and submits.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if cmd == nil {
		t.Fatal("expected submitTurnCmd on Enter")
	}
	m = updateModel(t, m, cmd())
	fb.mu.Lock()
	submitted := append([]ipc.TurnSubmitParams(nil), fb.submitted...)
	fb.mu.Unlock()
	if len(submitted) != 1 {
		t.Fatalf("expected 1 submitted turn, got %d", len(submitted))
	}
	if !strings.Contains(submitted[0].Prompt, "Line 1: Fix auth middleware") ||
		!strings.Contains(submitted[0].Prompt, "Line 6: Summarize changes") ||
		!strings.Contains(submitted[0].Prompt, "Extra line") {
		t.Fatalf("expected expanded multi-line prompt on submit, got %q", submitted[0].Prompt)
	}

	// 4. fs_patch tool card renders live diff preview in transcript.
	m = updateModel(t, m, EventMsg{Event: makeEvent(1, "trn_diff", "tool.proposed", map[string]any{
		"callId": "call_patch_preview",
		"tool":   "fs_patch",
		"tier":   1,
		"args": map[string]any{
			"dryRun": false,
			"operations": []map[string]any{
				{
					"op":   "replace",
					"path": "policy.go",
					"hunks": []map[string]any{
						{"oldStart": 10, "oldLines": 1, "oldText": "return false", "newText": "return true"},
					},
				},
			},
		},
	})})
	m = updateModel(t, m, EventMsg{Event: makeEvent(2, "trn_diff", "tool.completed", map[string]any{
		"callId":     "call_patch_preview",
		"tool":       "fs_patch",
		"ok":         true,
		"durationMs": 5,
		"summary":    "patched 1 file(s)",
	})})
	tView := stripANSI(m.View().Content)
	if !strings.Contains(tView, "--- a/policy.go") || !strings.Contains(tView, "-return false") || !strings.Contains(tView, "+return true") {
		t.Fatalf("expected live fs_patch diff preview in TUI transcript, got:\n%s", tView)
	}

	// 5. Failed tool.completed surfaces structured output.error details on the tool card.
	m = updateModel(t, m, EventMsg{Event: makeEvent(3, "trn_diff", "tool.completed", map[string]any{
		"callId":     "call_doom_blocked",
		"tool":       "fs_patch",
		"ok":         false,
		"durationMs": 0,
		"summary":    "duplicate call blocked — change strategy",
		"output":     map[string]any{"error": "Doom-loop guard: identical fs_patch call failed 2 times"},
	})})
	tViewErr := stripANSI(m.View().Content)
	if !strings.Contains(tViewErr, "Doom-loop guard: identical fs_patch call failed 2 times") {
		t.Fatalf("expected failed tool output error details in TUI transcript, got:\n%s", tViewErr)
	}

	// 6. ModelsListedMsg formats LocalEngines alongside Ollama.
	m = updateModel(t, m, ModelsListedMsg{Result: &ipc.ModelsListResult{
		DefaultProfile: "groq",
		DefaultModel:   "llama-3.3-70b-versatile",
		OllamaBaseURL:  "http://127.0.0.1:11434",
		LocalEngines: []ipc.LocalEngineInfo{
			{Name: "lmstudio", BaseURL: "http://127.0.0.1:1234/v1", Reachable: true, Models: []string{"qwen2.5-coder-7b"}},
		},
	}})
	tViewModels := stripANSI(m.View().Content)
	if !strings.Contains(tViewModels, "lmstudio") || !strings.Contains(tViewModels, "qwen2.5-coder-7b") {
		t.Fatalf("expected LocalEngines in /models notice, got:\n%s", tViewModels)
	}

	// 7. `/approval auto` auto-approves live Tier 1 subagent approvals while keeping Tier 2 interactive.
	m.ta.SetValue("/approval auto")
	m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	autoCmd := m.handleEvent(makeEvent(4, "trn_diff", "subagent.approval_needed", map[string]any{
		"subagentId":     "sub_1",
		"childSessionId": "ses_child_1",
		"subagentRole":   "coder",
		"approvalId":     "apr_sub_t1",
		"callId":         "call_sub_t1",
		"tool":           "fs_patch",
		"tier":           1,
		"summary":        "patch child file",
	}))
	if autoCmd == nil {
		t.Fatal("expected auto-approve command for live Tier 1 subagent approval in /approval auto")
	}
	_ = autoCmd()
	fb.mu.Lock()
	autoCount := len(fb.approvals)
	fb.mu.Unlock()
	if autoCount == 0 || fb.approvals[autoCount-1].ApprovalID != "apr_sub_t1" || fb.approvals[autoCount-1].Decision != "allow_session" {
		t.Fatalf("expected Tier 1 subagent approval auto-decided as allow_session, got %+v", fb.approvals)
	}
	t2Cmd := m.handleEvent(makeEvent(5, "trn_diff", "subagent.approval_needed", map[string]any{
		"subagentId":     "sub_1",
		"childSessionId": "ses_child_1",
		"subagentRole":   "coder",
		"approvalId":     "apr_sub_t2",
		"callId":         "call_sub_t2",
		"tool":           "exec_run",
		"tier":           2,
		"summary":        "git push",
	}))
	if t2Cmd != nil || len(m.pendingApprovals) != 1 || m.pendingApprovals[0].ApprovalID != "apr_sub_t2" {
		t.Fatalf("expected Tier 2 subagent approval to remain interactive, pending=%+v", m.pendingApprovals)
	}
}

func TestSessionsOverlayNavigationFilterSwitchAndEsc(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m.sessionsOverlayOpen = true
	m.sessionsList = []ipc.SessionSummary{
		{SessionID: "ses_alpha", WorkspaceRoot: "/tmp/alpha", Title: "Alpha"},
		{SessionID: "ses_beta", WorkspaceRoot: "/tmp/beta", Title: "Beta"},
	}

	// Filter to beta
	next, _ := m.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	m = next.(Model)
	if len(m.filteredSessions()) != 1 || m.filteredSessions()[0].SessionID != "ses_beta" {
		t.Fatalf("expected filteredSessions to match ses_beta, got %+v", m.filteredSessions())
	}

	// Clear filter with backspace
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	m = next.(Model)
	if len(m.filteredSessions()) != 2 {
		t.Fatalf("expected 2 sessions after backspace, got %d", len(m.filteredSessions()))
	}

	// Navigate down with 'j'
	next, _ = m.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	m = next.(Model)
	if m.sessionsSelected != 1 {
		t.Fatalf("expected sessionsSelected=1, got %d", m.sessionsSelected)
	}

	// Copy command with 'c'
	next, copyCmd := m.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
	m = next.(Model)
	if copyCmd == nil {
		t.Fatal("session attach command did not use the clipboard")
	}

	// Switch session with Enter -> returns tea.Cmd
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatalf("expected async switchSessionCmd on Enter")
	}
	msg := cmd()
	next, _ = m.Update(msg)
	m = next.(Model)
	if m.sessionID != "ses_beta" || m.sessionsOverlayOpen {
		t.Fatalf("expected sessionID=ses_beta and overlay closed, got %q open=%v", m.sessionID, m.sessionsOverlayOpen)
	}

	// Re-open and dismiss with Esc
	m.sessionsOverlayOpen = true
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.sessionsOverlayOpen {
		t.Fatalf("expected Esc to close sessions overlay")
	}
}

func TestSlashCommandAutocompleteCyclingAndTab(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)

	m.ta.SetValue("/m")
	m.refreshAutocomplete()
	if len(m.acItems) < 2 {
		t.Fatalf("expected >=2 autocomplete items for /m, got %d", len(m.acItems))
	}
	first := m.acItems[0].Text

	// Cycle down
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(Model)
	if m.acIndex != 1 || m.acItems[m.acIndex].Text == first {
		t.Fatalf("expected Down to cycle acIndex to 1")
	}
	chosen := m.acItems[m.acIndex].Text

	// Accept with Tab
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	m = next.(Model)
	if m.ta.Value() != chosen+" " {
		t.Fatalf("expected composer value %q, got %q", chosen+" ", m.ta.Value())
	}
}

func TestSessionSwitchInstallsSnapshotAndReplaysEarlyEvent(t *testing.T) {
	fb := newFakeBackend()
	m := newTestModel(fb)
	m.lastSeq = 85
	m.mode = "code"
	m.pendingApprovals = []ipc.PendingApprovalSummary{{ApprovalID: "old", Tier: 1}}
	m.workspaceFiles = []string{"old.go"}
	m.sessionSwitch = &sessionSwitch{targetID: "target"}
	replay := makeEvent(2, "turn-target", "assistant.message", map[string]any{"text": "Target history"})
	replay.SessionID = "target"
	next, cmd := m.Update(EventMsg{Event: replay})
	m = next.(Model)
	if cmd != nil || m.sessionSwitch.first == nil || m.lastSeq != 85 {
		t.Fatal("incoming replay must wait for the new session snapshot")
	}
	target := ipc.SessionSummary{SessionID: "target", WorkspaceRoot: "/tmp/target"}
	snapshot := &ipc.SessionAttachResult{
		SessionID: target.SessionID, LastSeq: 7, Mode: "plan", Status: "idle", ApprovalPolicy: "ask",
		PendingApprovals: []ipc.PendingApprovalSummary{{ApprovalID: "new", Tier: 2}},
	}
	next, cmd = m.Update(sessionSwitchedMsg{Target: target, Result: snapshot})
	m = next.(Model)
	if cmd == nil || m.mode != "plan" || m.sessionID != "target" || m.workspaceRoot != target.WorkspaceRoot ||
		m.lastSeq != 2 || m.replayCutoff != 7 || len(m.pendingApprovals) != 1 || m.pendingApprovals[0].ApprovalID != "new" {
		t.Fatalf("switch applied stale or missing state: %+v", m)
	}
	if got := m.transcript.latestAssistantResponse("target"); got != "Target history" {
		t.Fatalf("target replay = %q", got)
	}
	m = updateModel(t, m, WorkspaceFilesLoadedMsg{Workspace: "/home/user/myrepo", Files: []string{"old.go"}})
	if len(m.workspaceFiles) != 0 {
		t.Fatalf("late scan for the old workspace was accepted: %v", m.workspaceFiles)
	}
	old := makeEvent(90, "turn-old", "assistant.message", map[string]any{"text": "Old session"})
	m = updateModel(t, m, EventMsg{Event: old})
	if m.lastSeq != 2 {
		t.Fatalf("old event advanced new session cursor to %d", m.lastSeq)
	}
}

func TestAutocompleteDismissesBeforeCancelAndQuotesFileNames(t *testing.T) {
	m := newTestModel(newFakeBackend())
	m.activeTurnID = "turn_running"
	m.ta.SetValue("/re")
	m.refreshAutocomplete()
	if len(m.acItems) == 0 {
		t.Fatal("expected slash suggestions")
	}
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if cmd != nil || !m.acDismissed {
		t.Fatal("Escape should close autocomplete before cancelling the turn")
	}

	m.ta.SetValue("Please read @notes")
	m.ta.MoveToEnd()
	m.workspaceFiles = []string{"notes/build plan.md", "notes/second.md"}
	m.refreshAtSuggestions()
	if !m.handleAtTabComplete() || m.ta.Value() != `Please read @"notes/build plan.md"` {
		t.Fatalf("completion result = %q", m.ta.Value())
	}
	if !m.handleAtTabComplete() || m.ta.Value() != "Please read @notes/second.md" {
		t.Fatalf("cycling after a quoted completion = %q", m.ta.Value())
	}
}

func TestModelResponsiveLayout(t *testing.T) {
	m := newTestModel(newFakeBackend())
	long := strings.Repeat("a long segment ", 24)
	m.model, m.workspaceBase = long, long
	m.activeMCPCount = 7
	for i := range 18 {
		m.sessionsList = append(m.sessionsList, ipc.SessionSummary{
			SessionID: fmt.Sprintf("ses_responsive_%d", i), Title: long, WorkspaceRoot: long,
		})
	}
	m.sessionsSelected = len(m.sessionsList) - 1
	m.ta.SetValue(strings.Repeat(long+"\n", 10))
	m.transcript.entries = append(m.transcript.entries,
		&transcriptEntry{Kind: entryUser, Text: long},
		&transcriptEntry{Kind: entryAssistant, Text: long + "\n```go\n" + strings.Repeat("x", 175) + "\n```"},
		&transcriptEntry{Kind: entryTool, Tool: &toolCardState{Tool: "fs_patch", Status: "completed", ArgsSummary: long, DiffPreview: []string{strings.Repeat("+", 230)}}},
	)
	command := strings.Repeat("inspect workspace ", 40)
	for _, size := range []tea.WindowSizeMsg{{Width: 60, Height: 24}, {Width: 160, Height: 40}, {Width: 200, Height: 50}, {Width: 48, Height: 18}, {Width: 80, Height: 24}} {
		updated, _ := m.Update(size)
		m = updated.(Model)
		for _, surface := range []string{"transcript", "help", "sessions", "approval", "autocomplete"} {
			m.showHelpOverlay = surface == "help"
			m.sessionsOverlayOpen = surface == "sessions"
			m.pendingApprovals = nil
			m.acItems = nil
			switch surface {
			case "approval":
				m.pendingApprovals = []ipc.PendingApprovalSummary{{Tier: 2, Command: &command, Summary: long}}
			case "autocomplete":
				m.acItems = []autocompleteItem{{Text: "/help", Desc: long}}
			}
			m.refreshViewport()
			view := m.View()
			if view.AltScreen || view.MouseMode != tea.MouseModeNone {
				t.Fatal("inline terminal ownership changed")
			}
			if rows := strings.Split(view.Content, "\n"); len(rows) > size.Height {
				t.Errorf("%s at %dx%d consumed %d lines (chrome %d, modal %d):\n%s", surface, size.Width, size.Height, len(rows), m.chromeHeight(), m.modalHeight(), ansi.Strip(view.Content))
			}
			for row := range strings.SplitSeq(view.Content, "\n") {
				if width := ansi.StringWidth(row); width > size.Width {
					t.Errorf("%s at %dx%d produced a %d-column line", surface, size.Width, size.Height, width)
				}
			}
		}
		if size.Width < 72 {
			header := ansi.Strip(m.renderHeader())
			if strings.Contains(header, "\n") || !strings.Contains(header, "landlock") || !strings.Contains(header, "mcp:7") {
				t.Errorf("invalid compact status strip: %q", header)
			}
		}
	}
}

func TestPickerAndHistory(t *testing.T) {
	for _, width := range []int{60, 80, 160} {
		m := newTestModel(newFakeBackend())
		m = updateModel(t, m, tea.WindowSizeMsg{Width: width, Height: 28})
		m.ta.SetValue("draft\nsecond")
		key := func(code rune) { m = updateModel(t, m, tea.KeyPressMsg{Code: code, Mod: tea.ModCtrl}) }
		key('r')
		m = updateModel(t, m, loaded{id: m.pick.id, rows: []choice{{label: "new\nneedle"}, {label: "old needle"}}})
		m = updateModel(t, m, tea.PasteMsg{Content: "needle"})
		key('r')
		if m.pick.pos != 1 || !strings.Contains(stripANSI(m.View().Content), "old needle") {
			t.Fatal("history cycle")
		}
		m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if m.ta.Value() != "draft\nsecond" {
			t.Fatal("lost draft")
		}
		key('r')
		m = updateModel(t, m, loaded{id: m.pick.id, rows: []choice{{label: "new\nneedle"}}})
		m = updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
		if m.ta.Value() != "new\nneedle" {
			t.Fatal("multiline acceptance")
		}
		u, cmd := m.handleSlashCommand("/models")
		m = updateModel(t, u.(Model), cmd())
		m = updateModel(t, m, tea.PasteMsg{Content: "llama3.2"})
		u, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if cmd == nil {
			t.Fatal("missing model selection command")
		}
		m = updateModel(t, u.(Model), cmd())
		if m.modelOverride != "profile/ollama/llama3.2:latest" {
			t.Fatal(m.modelOverride)
		}
	}
}
