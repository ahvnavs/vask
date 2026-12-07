package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/web"
)

func TestV03Phase1WebGatewayFSListAndEndToEndFlow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	_, runnerBin := resolveOrBuildDaemonAndRunner(t)

	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hello v03\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Refusing non-loopback --web-addr without --web-allow-remote.
	_, err := New(context.Background(), Config{
		SocketPath: filepath.Join(tmp, "bad.sock"),
		DataDir:    filepath.Join(tmp, "baddata"),
		ConfigDir:  filepath.Join(tmp, "badcfg"),
		RunnerBin:  runnerBin,
		WebAddr:    "0.0.0.0:8787",
	})
	if err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatalf("expected non-loopback web-addr refusal, got: %v", err)
	}

	// 2. Mock OpenAI-compatible LLM server.
	var (
		llmMu      sync.Mutex
		step       int
		firstReq   string
		listResult string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)

		llmMu.Lock()
		step++
		cur := step
		if cur == 1 {
			firstReq = bodyStr
		}
		if cur == 2 {
			listResult = bodyStr
		}
		llmMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch cur {
		case 1:
			// Step 1: call fs_list on "." (Tier 0 auto-allowed).
			tc, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_list_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "fs_list",
										"arguments": `{"path":".","depth":2}`,
									},
								},
							},
						},
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", tc)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":5}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

		case 2:
			// Step 2: call fs_patch (Tier 1 requires approval in ask mode).
			tc, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_patch_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "fs_patch",
										"arguments": `{"dryRun":false,"operations":[{"op":"create","path":"web_created.txt","content":"via web gateway\n"}]}`,
									},
								},
							},
						},
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", tc)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":8}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

		default:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Listed workspace and created web_created.txt.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":10}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer mockLLM.Close()

	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "cfg")

	d, err := New(context.Background(), Config{
		SocketPath:    sockPath,
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		RunnerBin:     runnerBin,
		OpenAIBaseURL: mockLLM.URL,
		WebAddr:       "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Close()

	srvErr := make(chan error, 1)
	go func() { srvErr <- d.ListenAndServe() }()

	webURL := strings.TrimRight(d.WebURL(), "/")
	webAddr := strings.TrimPrefix(webURL, "http://")
	tokenPath := d.WebTokenPath()
	expectedTokenPath := filepath.Join(tmp, "state", "vask", "web.token")
	if tokenPath != expectedTokenPath {
		t.Fatalf("tokenPath = %q, want %q", tokenPath, expectedTokenPath)
	}
	tinfo, err := os.Stat(tokenPath)
	if err != nil || tinfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 web.token, stat=%v err=%v", tinfo, err)
	}
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(tokenBytes))

	// 3. Verify unauthenticated /api/* -> 401, unauthenticated /ws -> 401, cross-origin /ws -> 403.
	httpClient := &http.Client{Timeout: 5 * time.Second}
	unauthResp, err := httpClient.Get(webURL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/sessions = %d, want 401", unauthResp.StatusCode)
	}

	_, wsCode, _ := web.DialWebSocketForTest("ws://"+webAddr+"/ws?sessionId=ses_x&afterSeq=0", nil)
	if wsCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /ws = %d, want 401", wsCode)
	}

	_, wsCode, _ = web.DialWebSocketForTest("ws://"+webAddr+"/ws?sessionId=ses_x&afterSeq=0", http.Header{
		"Authorization": {"Bearer " + token},
		"Origin":        {"https://evil.example"},
	})
	if wsCode != http.StatusForbidden {
		t.Fatalf("cross-origin /ws = %d, want 403", wsCode)
	}

	// 4. Authenticated POST /api/sessions -> create session.
	createBody, _ := json.Marshal(ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "ask",
		Title:           "Web UI E2E",
	})
	req, _ := http.NewRequest(http.MethodPost, webURL+"/api/sessions", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	cResp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var created ipc.SessionCreateResult
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated || created.SessionID == "" {
		t.Fatalf("create session status=%d res=%+v", cResp.StatusCode, created)
	}

	// 5. Connect WebSocket with afterSeq=0 and valid same-origin header.
	wc, wsCode, err := web.DialWebSocketForTest(
		"ws://"+webAddr+"/ws?sessionId="+created.SessionID+"&afterSeq=0",
		http.Header{
			"Authorization": {"Bearer " + token},
			"Origin":        {webURL},
		},
	)
	if err != nil || wsCode != http.StatusSwitchingProtocols {
		t.Fatalf("authenticated /ws failed: code=%d err=%v", wsCode, err)
	}
	defer wc.Close()

	// Read initial session.snapshot.
	_, snapRaw, err := wc.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(snapRaw), `"session.snapshot"`) {
		t.Fatalf("expected session.snapshot, got %s", string(snapRaw))
	}

	// 6. Submit turn via POST /api/sessions/{id}/turns.
	turnBody, _ := json.Marshal(map[string]string{"prompt": "List workspace and create web_created.txt"})
	tReq, _ := http.NewRequest(http.MethodPost, webURL+"/api/sessions/"+created.SessionID+"/turns", bytes.NewReader(turnBody))
	tReq.Header.Set("Authorization", "Bearer "+token)
	tReq.Header.Set("Content-Type", "application/json")
	tResp, err := httpClient.Do(tReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit turn status=%d, want 202", tResp.StatusCode)
	}

	// 7. Stream events over WS until approval.requested, approve via REST, then wait for turn.completed.
	var (
		sawListOK    bool
		sawCompleted bool
		approvedID   string
	)
	deadline := time.Now().Add(15 * time.Second)
	for !sawCompleted {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for WebSocket turn completion (sawListOK=%v approvedID=%q)", sawListOK, approvedID)
		}
		_, msgRaw, err := wc.ReadMessage()
		if err != nil {
			t.Fatalf("ws ReadMessage: %v", err)
		}
		var envelope struct {
			Type  string                 `json:"type"`
			Event ipc.EventEmittedParams `json:"event"`
		}
		if json.Unmarshal(msgRaw, &envelope) != nil || envelope.Type != "event.emitted" {
			continue
		}
		ev := envelope.Event
		switch ev.Type {
		case "tool.completed":
			var p struct {
				Tool string `json:"tool"`
				OK   bool   `json:"ok"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.Tool == "fs_list" && p.OK {
				sawListOK = true
			}
		case "approval.requested":
			var p struct {
				ApprovalID string `json:"approvalId"`
				Tier       int    `json:"tier"`
			}
			if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
				approvedID = p.ApprovalID
				aBody, _ := json.Marshal(map[string]string{"decision": "allow_once"})
				aReq, _ := http.NewRequest(
					http.MethodPost,
					webURL+"/api/sessions/"+created.SessionID+"/approvals/"+p.ApprovalID,
					bytes.NewReader(aBody),
				)
				aReq.Header.Set("Authorization", "Bearer "+token)
				aReq.Header.Set("Content-Type", "application/json")
				aResp, aerr := httpClient.Do(aReq)
				if aerr != nil {
					t.Fatal(aerr)
				}
				_ = aResp.Body.Close()
				if aResp.StatusCode != http.StatusOK {
					t.Fatalf("approval POST status=%d, want 200", aResp.StatusCode)
				}
			}
		case "turn.completed":
			sawCompleted = true
		case "turn.failed":
			t.Fatalf("unexpected turn.failed over WS: %s", string(ev.Payload))
		}
	}

	if !sawListOK || approvedID == "" {
		t.Fatalf("expected fs_list completion and approval flow: sawListOK=%v approvedID=%q", sawListOK, approvedID)
	}

	// Verify system prompt & fs_list output seen by mock LLM.
	llmMu.Lock()
	gotFirstReq := firstReq
	gotListRes := listResult
	llmMu.Unlock()
	if !strings.Contains(gotFirstReq, `"fs_list"`) || !strings.Contains(gotFirstReq, "reply directly without calling tools") {
		t.Fatalf("expected fs_list tool and direct-reply system prompt sentence in LLM request, got:\n%s", gotFirstReq)
	}
	if !strings.Contains(gotListRes, "hello.txt") || strings.Contains(gotListRes, `".git"`) {
		t.Fatalf("expected fs_list result to include hello.txt and omit .git, got:\n%s", gotListRes)
	}

	// 8. Fetch GET /api/sessions/{id}/diff and verify created file diff.
	dReq, _ := http.NewRequest(http.MethodGet, webURL+"/api/sessions/"+created.SessionID+"/diff", nil)
	dReq.Header.Set("Authorization", "Bearer "+token)
	dResp, err := httpClient.Do(dReq)
	if err != nil {
		t.Fatal(err)
	}
	var diffRes ipc.SessionDiffResult
	_ = json.NewDecoder(dResp.Body).Decode(&diffRes)
	_ = dResp.Body.Close()
	if dResp.StatusCode != http.StatusOK || !strings.Contains(diffRes.Diff, "+via web gateway") {
		t.Fatalf("unexpected /diff response: status=%d diff=%+v", dResp.StatusCode, diffRes)
	}

	// 9. Verify web.token never leaked into SQLite events table.
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "vaskd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var leakCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE payload_json LIKE ?`, "%"+token+"%").Scan(&leakCount); err != nil {
		t.Fatal(err)
	}
	if leakCount != 0 {
		t.Fatalf("web token leaked into %d SQLite event row(s)", leakCount)
	}

	// 10. Second vaskd startup against the same socket path must fail on flock without
	// removing web.token or the live daemon's UDS socket.
	tokenBefore, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read web.token before second daemon attempt: %v", err)
	}
	if _, err := New(context.Background(), Config{
		SocketPath:           sockPath,
		DataDir:              dataDir,
		ConfigDir:            cfgDir,
		RunnerBin:            runnerBin,
		AllowDegradedSandbox: false,
		WebAddr:              "127.0.0.1:0",
		HasWebAddr:           true,
		WebTokenPath:         tokenPath,
	}); err == nil {
		t.Fatalf("expected second daemon.New against same socket path to fail on flock")
	}
	tokenAfter, err := os.ReadFile(tokenPath)
	if err != nil || string(tokenAfter) != string(tokenBefore) {
		t.Fatalf("expected web.token preserved on failed second daemon start (err=%v)", err)
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("expected live daemon socket preserved on failed second daemon start: %v", err)
	}
}
