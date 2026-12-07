package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

type fakeBackend struct {
	mu      sync.Mutex
	store   *store.Store
	secrets []string
}

func (f *fakeBackend) Status(_ context.Context) StatusInfo {
	return StatusInfo{
		DaemonVersion:    "0.3.0-test",
		VaultUnlocked:    true,
		VaultMode:        "keyfile",
		RunnerReady:      true,
		DefaultWorkspace: "/tmp/ws",
		Capabilities: ipc.DaemonCapabilities{
			Providers: []string{"openai_compat", "gemini"},
			MCP:       true,
		},
	}
}

func (f *fakeBackend) ListSessions(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, *ipc.RPCError) {
	list, err := f.store.ListSessions(ctx, params.Limit, params.Status)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	out := make([]ipc.SessionSummary, 0, len(list))
	for _, s := range list {
		out = append(out, ipc.SessionSummary{
			SessionID:     s.SessionID,
			Title:         s.Title,
			WorkspaceRoot: s.WorkspaceRoot,
			Status:        s.Status,
			LastSeq:       s.LastSeq,
			UpdatedAt:     s.UpdatedAtUnixMs,
		})
	}
	return &ipc.SessionListResult{Sessions: out}, nil
}

func (f *fakeBackend) CreateSession(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, *ipc.RPCError) {
	sess, err := f.store.CreateSession(ctx, store.CreateSessionParams{
		Title:           params.Title,
		WorkspaceRoot:   params.WorkspaceRoot,
		ProviderProfile: "coding",
		Model:           "qwen2.5-coder:32b",
		ApprovalPolicy:  "ask",
	})
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.SessionCreateResult{
		SessionID: sess.SessionID,
		Status:    sess.Status,
		LastSeq:   sess.LastSeq,
	}, nil
}

func (f *fakeBackend) AttachSessionSnapshot(ctx context.Context, sessionID string, afterSeq int64) (*ipc.SessionAttachResult, *ipc.RPCError) {
	sess, err := f.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
	}
	return &ipc.SessionAttachResult{
		SessionID:        sess.SessionID,
		Status:           sess.Status,
		LastSeq:          sess.LastSeq,
		PendingApprovals: []ipc.PendingApprovalSummary{},
	}, nil
}

func (f *fakeBackend) SubscribeSession(ctx context.Context, sessionID string, afterSeq int64) (*store.Subscription, *ipc.RPCError) {
	sub, err := f.store.Subscribe(ctx, sessionID, afterSeq)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
	}
	return sub, nil
}

func (f *fakeBackend) SubmitTurn(_ context.Context, _ ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, *ipc.RPCError) {
	return &ipc.TurnSubmitResult{Accepted: true, OpID: "op_1", TurnID: "trn_1", QueuedDepth: 1}, nil
}

func (f *fakeBackend) CancelTurn(_ context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, *ipc.RPCError) {
	return &ipc.TurnCancelResult{Interrupting: true, TurnID: params.TurnID}, nil
}

func (f *fakeBackend) DecideApproval(_ context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, *ipc.RPCError) {
	return &ipc.ApprovalDecideResult{Accepted: true, ApprovalID: params.ApprovalID}, nil
}

func (f *fakeBackend) SessionDiff(_ context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, *ipc.RPCError) {
	return &ipc.SessionDiffResult{SessionID: params.SessionID, Source: "none", Files: []ipc.DiffFileSummary{}}, nil
}

func (f *fakeBackend) SessionCompact(_ context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, *ipc.RPCError) {
	return &ipc.SessionCompactResult{SessionID: params.SessionID, Compacted: false}, nil
}

func (f *fakeBackend) SessionRewind(_ context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, *ipc.RPCError) {
	return &ipc.SessionRewindResult{SessionID: params.SessionID}, nil
}

func (f *fakeBackend) ListModels(_ context.Context, _ ipc.ModelsListParams) (*ipc.ModelsListResult, *ipc.RPCError) {
	return &ipc.ModelsListResult{DefaultProfile: "coding", DefaultModel: "qwen2.5-coder:32b"}, nil
}

func (f *fakeBackend) ListMCP(_ context.Context, _ ipc.MCPListParams) (*ipc.MCPListResult, *ipc.RPCError) {
	return &ipc.MCPListResult{Servers: []ipc.MCPServerInfo{}}, nil
}

func (f *fakeBackend) ReloadMCP(_ context.Context, _ ipc.MCPReloadParams) (*ipc.MCPReloadResult, *ipc.RPCError) {
	return &ipc.MCPReloadResult{Reloaded: true, Servers: []ipc.MCPServerInfo{}}, nil
}

func (f *fakeBackend) ListSubagents(_ context.Context, _ ipc.SubagentListParams) (*ipc.SubagentListResult, *ipc.RPCError) {
	return &ipc.SubagentListResult{Subagents: []ipc.SubagentInfo{}}, nil
}

func (f *fakeBackend) CancelSubagent(_ context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, *ipc.RPCError) {
	return &ipc.SubagentCancelResult{Cancelled: true, SubagentID: params.SubagentID, Status: "cancelled"}, nil
}

func (f *fakeBackend) ListSchedules(_ context.Context) (*ipc.ScheduleListResult, *ipc.RPCError) {
	return &ipc.ScheduleListResult{Schedules: []ipc.ScheduleInfo{}}, nil
}

func (f *fakeBackend) CreateSchedule(_ context.Context, params ipc.ScheduleCreateParams) (*ipc.ScheduleCreateResult, *ipc.RPCError) {
	return &ipc.ScheduleCreateResult{Schedule: ipc.ScheduleInfo{ID: "sch_test", Name: params.Name, WorkspaceRoot: params.WorkspaceRoot, CronExpr: params.CronExpr, Prompt: params.Prompt, ApprovalMode: "ask", Enabled: true}}, nil
}

func (f *fakeBackend) ToggleSchedule(_ context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, *ipc.RPCError) {
	return &ipc.ScheduleToggleResult{Schedule: ipc.ScheduleInfo{ID: params.ID, Enabled: params.Enabled}}, nil
}

func (f *fakeBackend) DeleteSchedule(_ context.Context, params ipc.ScheduleDeleteParams) (*ipc.ScheduleDeleteResult, *ipc.RPCError) {
	return &ipc.ScheduleDeleteResult{Deleted: true, ID: params.ID}, nil
}

func (f *fakeBackend) RunScheduleNow(_ context.Context, params ipc.ScheduleRunNowParams) (*ipc.ScheduleRunNowResult, *ipc.RPCError) {
	return &ipc.ScheduleRunNowResult{Triggered: true, ScheduleID: params.ID, SessionID: "ses_sched", TurnID: "trn_sched"}, nil
}

func (f *fakeBackend) TrackSecret(secret string) {
	f.mu.Lock()
	f.secrets = append(f.secrets, secret)
	f.mu.Unlock()
}

func (f *fakeBackend) RedactString(s string) string {
	return s
}

func TestValidateWebAddrRefusesNonLoopbackUnlessAllowed(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:8787", ":8787", "[::]:8787", "192.168.1.10:8787"} {
		if err := ValidateWebAddr(bad, false); err == nil {
			t.Fatalf("expected non-loopback %q to be refused when allowRemote=false", bad)
		}
		if err := ValidateWebAddr(bad, true); err != nil {
			t.Fatalf("expected %q allowed when allowRemote=true, got %v", bad, err)
		}
	}
	for _, ok := range []string{"127.0.0.1:8787", "localhost:8787", "[::1]:8787"} {
		if err := ValidateWebAddr(ok, false); err != nil {
			t.Fatalf("expected loopback %q allowed, got %v", ok, err)
		}
	}
}

func TestWebServerAuthOriginOneTimeCodeAndWSReplay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fb := &fakeBackend{store: st}
	tokenPath := filepath.Join(tmp, "state", "web.token")
	srv, err := NewServer(ctx, Config{
		Addr:      "127.0.0.1:0",
		TokenPath: tokenPath,
	}, fb)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", info.Mode().Perm())
	}
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if len(token) != 64 {
		t.Fatalf("expected 64-char hex token (32 bytes), got len=%d", len(token))
	}

	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Unauthenticated /api/* -> 401.
	resp, err := httpClient.Get(srv.URL() + "api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/sessions = %d, want 401", resp.StatusCode)
	}

	// 2. Unauthenticated /ws -> 401.
	_, wsCode, err := DialWebSocketForTest("ws://"+srv.Addr()+"/ws?sessionId=ses_missing&afterSeq=0", nil)
	if err == nil || wsCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /ws status=%d err=%v, want 401", wsCode, err)
	}

	// 3. Cross-origin /ws even WITH valid bearer token -> 403.
	hdrCross := http.Header{
		"Authorization": {"Bearer " + token},
		"Origin":        {"https://evil.example"},
	}
	_, wsCode, err = DialWebSocketForTest("ws://"+srv.Addr()+"/ws?sessionId=ses_missing&afterSeq=0", hdrCross)
	if err == nil || wsCode != http.StatusForbidden {
		t.Fatalf("cross-origin /ws status=%d err=%v, want 403", wsCode, err)
	}

	// 4. Single-use login_code sets HttpOnly SameSite=Strict cookie and cannot be redeemed twice.
	code, err := srv.IssueLoginCode()
	if err != nil {
		t.Fatal(err)
	}
	r1, err := httpClient.Get(srv.URL() + "?login_code=" + code)
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusFound || len(r1.Cookies()) == 0 {
		t.Fatalf("expected 302 + cookie on valid login_code, got %d cookies=%v", r1.StatusCode, r1.Cookies())
	}
	sessCookie := r1.Cookies()[0]
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie must be HttpOnly SameSite=Strict: %+v", sessCookie)
	}

	// Second use of same login_code must fail (redirects with auth_error, sets no cookie).
	r2, err := httpClient.Get(srv.URL() + "?login_code=" + code)
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if len(r2.Cookies()) != 0 || !strings.Contains(r2.Header.Get("Location"), "auth_error") {
		t.Fatalf("expected single-use login_code rejection on replay, got loc=%q cookies=%v", r2.Header.Get("Location"), r2.Cookies())
	}

	// 4b. Cookie-authenticated POST without Origin must be rejected with 403 (CSRF guard),
	// and Bearer POST without Content-Type: application/json must be rejected with 400.
	csrfReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"api/sessions", strings.NewReader(`{"workspaceRoot":"`+tmp+`"}`))
	csrfReq.AddCookie(sessCookie)
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfResp, err := httpClient.Do(csrfReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie POST without Origin = %d, want 403", csrfResp.StatusCode)
	}

	ctReq, _ := http.NewRequest(http.MethodPost, srv.URL()+"api/sessions", strings.NewReader(`{"workspaceRoot":"`+tmp+`"}`))
	ctReq.Header.Set("Authorization", "Bearer "+token)
	ctResp, err := httpClient.Do(ctReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = ctResp.Body.Close()
	if ctResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST without Content-Type application/json = %d, want 400", ctResp.StatusCode)
	}

	// 5. Create session + emit event + verify WS replay & live delivery with matching Origin.
	sess, err := st.CreateSession(ctx, store.CreateSessionParams{
		WorkspaceRoot:   tmp,
		ProviderProfile: "coding",
		Model:           "qwen2.5-coder:32b",
		ApprovalPolicy:  "ask",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, store.AppendEventInput{
		SessionID: sess.SessionID,
		TurnID:    "trn_1",
		Type:      "op.accepted",
		Payload:   map[string]any{"prompt": "hello web"},
	}); err != nil {
		t.Fatal(err)
	}

	wsHdr := http.Header{
		"Cookie": {sessCookie.Name + "=" + sessCookie.Value},
		"Origin": {"http://" + srv.Addr()},
	}
	wc, wsCode, err := DialWebSocketForTest("ws://"+srv.Addr()+"/ws?sessionId="+sess.SessionID+"&afterSeq=0", wsHdr)
	if err != nil || wsCode != http.StatusSwitchingProtocols {
		t.Fatalf("authenticated same-origin /ws failed: code=%d err=%v", wsCode, err)
	}
	defer wc.Close()

	_, snapBytes, err := wc.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var snap map[string]any
	if err := json.Unmarshal(snapBytes, &snap); err != nil || snap["type"] != "session.snapshot" {
		t.Fatalf("expected session.snapshot, got %s", string(snapBytes))
	}

	_, ev1Bytes, err := wc.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ev1Bytes), "session.state_changed") {
		t.Fatalf("expected replayed seq 1 session.state_changed over WS, got %s", string(ev1Bytes))
	}

	_, evBytes, err := wc.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(evBytes), "hello web") {
		t.Fatalf("expected replayed op.accepted event over WS, got %s", string(evBytes))
	}

	// Live event arrives cleanly.
	if _, err := st.AppendEvent(ctx, store.AppendEventInput{
		SessionID: sess.SessionID,
		TurnID:    "trn_1",
		Type:      "assistant.delta",
		Payload:   map[string]any{"channel": "text", "delta": "live chunk"},
	}); err != nil {
		t.Fatal(err)
	}
	_, liveBytes, err := wc.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(liveBytes), "live chunk") {
		t.Fatalf("expected live assistant.delta over WS, got %s", string(liveBytes))
	}

	// Verify subagents and schedules REST endpoints work with auth + Origin checks.
	subReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.Addr()+"/api/subagents", nil)
	subReq.AddCookie(sessCookie)
	subResp, err := httpClient.Do(subReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = subResp.Body.Close()
	if subResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/subagents = %d, want 200", subResp.StatusCode)
	}

	schedReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+"/api/schedules", strings.NewReader(`{"name":"nightly","workspaceRoot":"`+tmp+`","cronExpr":"@daily","prompt":"check"}`))
	schedReq.AddCookie(sessCookie)
	schedReq.Header.Set("Content-Type", "application/json")
	schedReq.Header.Set("Origin", "http://"+srv.Addr())
	schedResp, err := httpClient.Do(schedReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = schedResp.Body.Close()
	if schedResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/schedules = %d, want 201", schedResp.StatusCode)
	}

	// Closing server removes token file cleanly.
	_ = srv.Close()
	if _, statErr := os.Stat(tokenPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected web.token removed on Close, got err=%v", statErr)
	}
	_ = time.Millisecond
}
