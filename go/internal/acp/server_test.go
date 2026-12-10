package acp

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"errors"
	"github.com/vask-ai/vask/internal/ipc"
)

type mockDaemonClient struct {
	mu          sync.Mutex
	events      chan ipc.EventEmittedParams
	seq         int64
	activeSess  string
	activeTurn  string
	cancelled   bool
	decisions   []ipc.ApprovalDecideParams
	detached    []string
	submitCount int
}

func newMockDaemonClient() *mockDaemonClient {
	return &mockDaemonClient{
		events: make(chan ipc.EventEmittedParams, 64),
	}
}

func (m *mockDaemonClient) emit(sessionID, turnID, typ string, payload any) {
	m.mu.Lock()
	m.seq++
	seq := m.seq
	m.mu.Unlock()
	raw, _ := json.Marshal(payload)
	m.events <- ipc.EventEmittedParams{
		SessionID: sessionID,
		Seq:       seq,
		TurnID:    turnID,
		TsUnixMs:  time.Now().UnixMilli(),
		Type:      typ,
		Payload:   raw,
	}
}

func (m *mockDaemonClient) Initialize(_ context.Context, _, _ string) (*ipc.InitializeClientResult, error) {
	return &ipc.InitializeClientResult{
		ProtocolVersion: ipc.ProtocolVersion,
		DaemonVersion:   "0.3.0-test",
		VaultUnlocked:   true,
		RunnerReady:     true,
	}, nil
}

func (m *mockDaemonClient) SessionCreate(_ context.Context, _ ipc.SessionCreateParams) (*ipc.SessionCreateResult, error) {
	m.mu.Lock()
	m.activeSess = "ses_acp_1"
	m.seq = 1
	m.mu.Unlock()
	return &ipc.SessionCreateResult{
		SessionID: "ses_acp_1",
		Status:    "idle",
		LastSeq:   1,
	}, nil
}

func (m *mockDaemonClient) SessionAttach(_ context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error) {
	m.mu.Lock()
	last := m.seq
	m.mu.Unlock()
	if params.Subscribe != nil && *params.Subscribe && last > 1 {
		m.emit(params.SessionID, "trn_prev", "assistant.message", map[string]any{"text": "loaded history"})
	}
	return &ipc.SessionAttachResult{
		SessionID:        params.SessionID,
		Status:           "idle",
		LastSeq:          last,
		PendingApprovals: []ipc.PendingApprovalSummary{},
	}, nil
}

func (m *mockDaemonClient) SessionDetach(_ context.Context, sessionID string) (*ipc.SessionDetachResult, error) {
	m.mu.Lock()
	m.detached = append(m.detached, sessionID)
	m.mu.Unlock()
	return &ipc.SessionDetachResult{Detached: true, SessionID: sessionID}, nil
}

func (m *mockDaemonClient) TurnSubmit(_ context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error) {
	m.mu.Lock()
	m.submitCount++
	n := m.submitCount
	turnID := "trn_acp_1"
	if n == 2 {
		turnID = "trn_acp_2"
	}
	m.activeTurn = turnID
	m.mu.Unlock()

	go func() {
		m.emit(params.SessionID, turnID, "turn.started", map[string]any{"provider": "openai_compat", "model": "test"})
		if n == 1 {
			m.emit(params.SessionID, turnID, "assistant.delta", map[string]any{"channel": "reasoning", "delta": "thinking"})
			m.emit(params.SessionID, turnID, "tool.proposed", map[string]any{
				"callId": "call_patch_1",
				"tool":   "fs_patch",
				"tier":   1,
				"args":   map[string]any{"operations": []any{}},
			})
			m.emit(params.SessionID, turnID, "approval.requested", map[string]any{
				"approvalId": "apr_acp_1",
				"callId":     "call_patch_1",
				"tier":       1,
				"summary":    "Patch main.go",
			})
		} else {
			m.emit(params.SessionID, turnID, "assistant.delta", map[string]any{"channel": "text", "delta": "working..."})
		}
	}()

	return &ipc.TurnSubmitResult{
		Accepted:    true,
		OpID:        "op_1",
		TurnID:      turnID,
		QueuedDepth: 1,
	}, nil
}

func (m *mockDaemonClient) TurnCancel(_ context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error) {
	m.mu.Lock()
	m.cancelled = true
	turnID := m.activeTurn
	m.mu.Unlock()

	go func() {
		m.emit(params.SessionID, turnID, "turn.failed", map[string]any{
			"code":      ipc.CodeExecCancelled,
			"message":   "turn cancelled",
			"retryable": true,
		})
	}()
	return &ipc.TurnCancelResult{Interrupting: true, TurnID: turnID}, nil
}

func (m *mockDaemonClient) ApprovalDecide(_ context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error) {
	m.mu.Lock()
	m.decisions = append(m.decisions, params)
	turnID := m.activeTurn
	m.mu.Unlock()

	go func() {
		m.emit(params.SessionID, turnID, "tool.started", map[string]any{"callId": "call_patch_1"})
		m.emit(params.SessionID, turnID, "tool.output_delta", map[string]any{"callId": "call_patch_1", "chunk": "patched\n"})
		m.emit(params.SessionID, turnID, "tool.completed", map[string]any{"callId": "call_patch_1", "ok": true, "summary": "patched 1 file"})
		m.emit(params.SessionID, turnID, "assistant.delta", map[string]any{"channel": "text", "delta": "Done!"})
		m.emit(params.SessionID, turnID, "turn.completed", map[string]any{"durationMs": 50, "finalText": "Done!"})
	}()
	return &ipc.ApprovalDecideResult{Accepted: true, ApprovalID: params.ApprovalID}, nil
}

func (m *mockDaemonClient) Events() <-chan ipc.EventEmittedParams { return m.events }
func (m *mockDaemonClient) Close() error                          { close(m.events); return nil }

func TestACPStdioLifecyclePromptPermissionLoadAndCancel(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	mock := newMockDaemonClient()
	srv, err := NewServer(clientToSrvR, srvToClientW, Config{
		Connect: func(_ context.Context) (DaemonClient, error) {
			return mock, nil
		},
		DefaultCwd: "/tmp/repo",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(ctx)
	}()

	writer := ipc.NewNDJSONWriter(clientToSrvW)
	reader := ipc.NewNDJSONReader(srvToClientR)

	readUntilID := func(wantID int64) (*ipc.Frame, []*ipc.Frame) {
		var updates []*ipc.Frame
		for {
			f, kind, rerr := reader.ReadFrame()
			if rerr != nil {
				t.Fatalf("ReadFrame: %v", rerr)
			}
			if kind == ipc.FrameNotification {
				updates = append(updates, f)
				continue
			}
			if kind == ipc.FrameRequest && f.Method == "session/request_permission" {
				// Reply approving once.
				resp, _ := ipc.NewResponse(f.ID, map[string]any{
					"outcome": map[string]any{
						"outcome":  "selected",
						"optionId": "allow_once",
					},
				})
				if werr := writer.WriteFrame(resp); werr != nil {
					t.Fatalf("write permission response: %v", werr)
				}
				continue
			}
			if n, ok := f.ID.Int64(); ok && n == wantID {
				return f, updates
			}
		}
	}

	// 1. initialize
	req, _ := ipc.NewRequest(ipc.IntID(1), "initialize", map[string]any{"protocolVersion": 1})
	if err := writer.WriteFrame(req); err != nil {
		t.Fatal(err)
	}
	initResp, _ := readUntilID(1)
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	// 2. session/new
	req, _ = ipc.NewRequest(ipc.IntID(2), "session/new", map[string]any{"cwd": "/tmp/repo"})
	if err := writer.WriteFrame(req); err != nil {
		t.Fatal(err)
	}
	newResp, _ := readUntilID(2)
	if newResp.Error != nil {
		t.Fatalf("session/new error: %+v", newResp.Error)
	}
	var newRes struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(newResp.Result, &newRes)
	if newRes.SessionID != "ses_acp_1" {
		t.Fatalf("sessionId = %q, want ses_acp_1", newRes.SessionID)
	}

	// 3. session/prompt with tool call + permission approval + streamed updates
	req, _ = ipc.NewRequest(ipc.IntID(3), "session/prompt", map[string]any{
		"sessionId": newRes.SessionID,
		"prompt": []map[string]any{
			{"type": "text", "text": "Patch main.go"},
		},
	})
	if err := writer.WriteFrame(req); err != nil {
		t.Fatal(err)
	}
	promptResp, updates := readUntilID(3)
	if promptResp.Error != nil {
		t.Fatalf("session/prompt error: %+v", promptResp.Error)
	}
	var promptRes struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(promptResp.Result, &promptRes)
	if promptRes.StopReason != "end_turn" {
		t.Fatalf("stopReason = %q, want end_turn", promptRes.StopReason)
	}

	var sawThought, sawMsg, sawToolCall, sawToolUpdate bool
	for _, u := range updates {
		if u.Method == "session/update" {
			s := string(u.Params)
			if containsAll(s, "agent_thought_chunk", "thinking") {
				sawThought = true
			}
			if containsAll(s, "agent_message_chunk", "Done!") {
				sawMsg = true
			}
			if containsAll(s, `"tool_call"`, "call_patch_1") {
				sawToolCall = true
			}
			if containsAll(s, "tool_call_update", `"completed"`) {
				sawToolUpdate = true
			}
		}
	}
	if !sawThought || !sawMsg || !sawToolCall || !sawToolUpdate {
		t.Fatalf("missing expected session/update notifications: thought=%v msg=%v toolCall=%v toolUpdate=%v",
			sawThought, sawMsg, sawToolCall, sawToolUpdate)
	}

	// 4. session/load
	req, _ = ipc.NewRequest(ipc.IntID(4), "session/load", map[string]any{"sessionId": newRes.SessionID, "cwd": "/tmp/repo"})
	if err := writer.WriteFrame(req); err != nil {
		t.Fatal(err)
	}
	loadResp, _ := readUntilID(4)
	if loadResp.Error != nil {
		t.Fatalf("session/load error: %+v", loadResp.Error)
	}

	// 5. session/prompt followed by session/cancel notification -> stopReason == cancelled
	req, _ = ipc.NewRequest(ipc.IntID(5), "session/prompt", map[string]any{
		"sessionId": newRes.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "Long running"}},
	})
	if err := writer.WriteFrame(req); err != nil {
		t.Fatal(err)
	}
	// Wait briefly for TurnSubmit to register before cancelling.
	time.Sleep(30 * time.Millisecond)
	cancelNotif, _ := ipc.NewNotification("session/cancel", map[string]any{"sessionId": newRes.SessionID})
	if err := writer.WriteFrame(cancelNotif); err != nil {
		t.Fatal(err)
	}
	cancelPromptResp, _ := readUntilID(5)
	if cancelPromptResp.Error != nil {
		t.Fatalf("cancelled prompt returned error: %+v", cancelPromptResp.Error)
	}
	var cancelRes struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(cancelPromptResp.Result, &cancelRes)
	if cancelRes.StopReason != "cancelled" {
		t.Fatalf("expected stopReason=cancelled, got %q", cancelRes.StopReason)
	}

	_ = clientToSrvW.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("Serve exited with error: %v", err)
	}
}

func containsAll(haystack string, needles ...string) bool {
	for _, n := range needles {
		if !containsStr(haystack, n) {
			return false
		}
	}
	return true
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestServeCancellationWhileEditorKeepsInputOpen(t *testing.T) {
	editor, stdin := io.Pipe()
	defer stdin.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := NewServer(editor, io.Discard, Config{
		Connect: func(context.Context) (DaemonClient, error) {
			return nil, errors.New("idle bridge should not connect")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("ACP Serve blocked with an open idle stdin after cancellation")
	}
}

type failingACPInput struct{ err error }

func (f failingACPInput) Read([]byte) (int, error) { return 0, f.err }

func TestServeReturnsPermanentInputError(t *testing.T) {
	want := errors.New("stdin interrupted by a transport failure")
	srv, err := NewServer(failingACPInput{want}, io.Discard, Config{
		Connect: func(context.Context) (DaemonClient, error) { return nil, want },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("Serve error = %v, want %v", err, want)
		}
	case <-time.After(time.Second):
		t.Fatal("ACP repeatedly retried a permanent input error")
	}
}
