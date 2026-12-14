package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/vask-ai/vask/internal/ipc"
)

func mustExportPayload(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return raw
}

func TestRenderSessionExportMarkdown(t *testing.T) {
	res := &ipc.SessionExportResult{
		Session: ipc.SessionSummary{
			SessionID:     "ses_test123",
			Title:         "Export test",
			WorkspaceRoot: "/tmp/ws",
			Status:        "idle",
			LastSeq:       9,
			UpdatedAt:     1796502702000,
		},
		ProviderProfile: "fast",
		Model:           "gemini-3.5-flash-lite",
		Mode:            "code",
		ApprovalPolicy:  "ask",
		CreatedAt:       1796502600000,
		Events: []ipc.SessionExportEvent{
			{SessionID: "ses_test123", Seq: 1, Type: "op.accepted", TsUnixMs: 1796502600000,
				Payload: mustExportPayload(t, map[string]any{"prompt": "Create cli_note.txt"})},
			{SessionID: "ses_test123", Seq: 2, Type: "assistant.delta", TsUnixMs: 1796502601000,
				Payload: mustExportPayload(t, map[string]any{"channel": "text", "delta": "streaming chunk that must not appear"})},
			{SessionID: "ses_test123", Seq: 3, Type: "tool.proposed", TsUnixMs: 1796502602000,
				Payload: mustExportPayload(t, map[string]any{
					"callId": "call_1", "tool": "fs_patch", "tier": 0,
					"args": map[string]any{"path": "cli_note.txt"},
				})},
			{SessionID: "ses_test123", Seq: 4, Type: "tool.completed", TsUnixMs: 1796502603000,
				Payload: mustExportPayload(t, map[string]any{
					"callId": "call_1", "tool": "fs_patch", "ok": true, "exitCode": 0,
					"durationMs": 42, "summary": "patched cli_note.txt",
				})},
			{SessionID: "ses_test123", Seq: 5, Type: "assistant.message", TsUnixMs: 1796502604000,
				Payload: mustExportPayload(t, map[string]any{"text": "Created cli_note.txt cleanly.", "stopReason": "stop"})},
			{SessionID: "ses_test123", Seq: 6, Type: "approval.requested", TsUnixMs: 1796502605000,
				Payload: mustExportPayload(t, map[string]any{
					"approvalId": "appr_1", "callId": "call_2", "tier": 1,
					"tool": "exec_run", "summary": "run tests",
				})},
			{SessionID: "ses_test123", Seq: 7, Type: "approval.resolved", TsUnixMs: 1796502606000,
				Payload: mustExportPayload(t, map[string]any{
					"approvalId": "appr_1", "decision": "approved", "resolvedBy": "user",
				})},
			{SessionID: "ses_test123", Seq: 8, Type: "turn.completed", TsUnixMs: 1796502607000,
				Payload: mustExportPayload(t, map[string]any{"durationMs": 1234})},
			{SessionID: "ses_test123", Seq: 9, Type: "session.state_changed", TsUnixMs: 1796502608000,
				Payload: mustExportPayload(t, map[string]any{"from": "running", "to": "idle"})},
		},
	}

	md := renderSessionExportMarkdown(res)

	for _, want := range []string{
		"# Session ses_test123",
		"- **Title:** Export test",
		"- **Workspace:** /tmp/ws",
		"- **Provider:** fast",
		"- **Model:** gemini-3.5-flash-lite",
		"- **Events:** 9 (last seq 9)",
		"### User — seq 1",
		"Create cli_note.txt",
		"### Tool call: fs_patch — seq 3",
		"Call ID: `call_1`",
		`"path": "cli_note.txt"`,
		"### Tool result: fs_patch — seq 4",
		"ok (exit code 0, 42ms)",
		"patched cli_note.txt",
		"### Assistant — seq 5",
		"Created cli_note.txt cleanly.",
		"### Approval requested — seq 6",
		"### Approval approved — seq 7",
		"Turn completed in 1234ms (seq 8).",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("expected markdown to contain %q\nfull output:\n%s", want, md)
		}
	}
	// Streaming deltas and internal lifecycle events stay out of the Markdown
	// transcript (they remain in the JSON export).
	for _, unwanted := range []string{
		"streaming chunk that must not appear",
		"session.state_changed",
	} {
		if strings.Contains(md, unwanted) {
			t.Errorf("expected markdown to omit %q\nfull output:\n%s", unwanted, md)
		}
	}
}

func TestRenderSessionExportMarkdownEmpty(t *testing.T) {
	res := &ipc.SessionExportResult{
		Session: ipc.SessionSummary{SessionID: "ses_empty", Status: "idle"},
		Events:  []ipc.SessionExportEvent{},
	}
	md := renderSessionExportMarkdown(res)
	if !strings.Contains(md, "# Session ses_empty") {
		t.Fatalf("expected session header, got:\n%s", md)
	}
	if !strings.Contains(md, "No events recorded for this session.") {
		t.Fatalf("expected empty-transcript note, got:\n%s", md)
	}
}

func TestRenderSessionExportMarkdownTruncatesToolOutput(t *testing.T) {
	res := &ipc.SessionExportResult{
		Session: ipc.SessionSummary{SessionID: "ses_big", Status: "idle", LastSeq: 1},
		Events: []ipc.SessionExportEvent{
			{SessionID: "ses_big", Seq: 1, Type: "tool.completed", TsUnixMs: 1796502600000,
				Payload: mustExportPayload(t, map[string]any{
					"callId": "call_1", "tool": "exec_run", "ok": true,
					"durationMs": 7, "summary": "done",
					"output": map[string]any{"stdout": strings.Repeat("x", maxExportOutputChars+500)},
				})},
		},
	}
	md := renderSessionExportMarkdown(res)
	if !strings.Contains(md, "... (truncated)") {
		t.Fatalf("expected long tool output to be truncated, got:\n%s", md)
	}
	if strings.Contains(md, strings.Repeat("x", maxExportOutputChars+500)) {
		t.Fatalf("expected full tool output not to appear verbatim")
	}
}
