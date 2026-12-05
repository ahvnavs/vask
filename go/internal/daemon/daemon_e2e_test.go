package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/vask-ai/vask/internal/ipc"
)

type testRPCClient struct {
	conn   net.Conn
	reader *ipc.NDJSONReader
	writer *ipc.NDJSONWriter

	mu        sync.Mutex
	nextID    int64
	pending   map[int64]chan *ipc.Frame
	events    chan ipc.EventEmittedParams
	rawFrames []string
	done      chan struct{}
	closeOnce sync.Once
}

func dialTestRPCClient(t *testing.T, sockPath string) *testRPCClient {
	t.Helper()
	var conn net.Conn
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err = net.Dial("unix", sockPath)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial unix %s: %v", sockPath, err)
	}

	c := &testRPCClient{
		conn:    conn,
		reader:  ipc.NewNDJSONReader(conn),
		writer:  ipc.NewNDJSONWriter(conn),
		pending: make(map[int64]chan *ipc.Frame),
		events:  make(chan ipc.EventEmittedParams, 512),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

func (c *testRPCClient) readLoop() {
	defer c.close()
	for {
		f, k, err := c.reader.ReadFrame()
		if err != nil {
			return
		}
		if raw, merr := ipc.MarshalNDJSON(f); merr == nil {
			c.mu.Lock()
			c.rawFrames = append(c.rawFrames, string(raw))
			c.mu.Unlock()
		}
		if k == ipc.FrameNotification {
			if f.Method == "event.emitted" {
				var ev ipc.EventEmittedParams
				if json.Unmarshal(f.Params, &ev) == nil {
					c.events <- ev
				}
			}
			continue
		}
		if id, ok := f.ID.Int64(); ok {
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		}
	}
}

func (c *testRPCClient) call(t *testing.T, method string, params any, out any) {
	t.Helper()
	if err := c.callErr(method, params, out); err != nil {
		t.Fatalf("RPC %s failed: %v", method, err)
	}
}

func (c *testRPCClient) callErr(method string, params any, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan *ipc.Frame, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	req, err := ipc.NewRequest(ipc.IntID(id), method, params)
	if err != nil {
		return err
	}
	if err := c.writer.WriteFrame(req); err != nil {
		return err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("connection closed waiting for %s", method)
	case <-time.After(5 * time.Second):
		return fmt.Errorf("timeout waiting for %s", method)
	}
}

func (c *testRPCClient) waitEvent(t *testing.T, timeout time.Duration, pred func(ipc.EventEmittedParams) bool) ipc.EventEmittedParams {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-c.events:
			if pred(ev) {
				return ev
			}
		case <-c.done:
			t.Fatal("client connection closed while waiting for event")
		case <-timer.C:
			t.Fatal("timed out waiting for matching event.emitted")
		}
	}
}

func (c *testRPCClient) allRawFrames() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.rawFrames, "\n")
}

func (c *testRPCClient) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

func resolveOrBuildDaemonAndRunner(t *testing.T) (vaskdBin, runnerBin string) {
	t.Helper()
	goRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve go root: %v", err)
	}
	repoRoot := filepath.Dir(goRoot)

	if p := os.Getenv("VASK_RUNNER_BIN"); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("VASK_RUNNER_BIN=%q invalid: %v", p, err)
		}
		runnerBin = p
	} else {
		debugRunner := filepath.Join(repoRoot, "runner", "target", "debug", "vask-runner")
		if info, err := os.Stat(debugRunner); err == nil && !info.IsDir() {
			runnerBin = debugRunner
		} else {
			cmd := exec.Command("cargo", "build", "--manifest-path", filepath.Join(repoRoot, "runner", "Cargo.toml"), "--bin", "vask-runner")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("build vask-runner: %v\n%s", err, string(out))
			}
			runnerBin = debugRunner
		}
	}

	vaskdBin = filepath.Join(t.TempDir(), "vaskd")
	buildCmd := exec.Command("go", "build", "-o", vaskdBin, "./cmd/vaskd")
	buildCmd.Dir = goRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build vaskd: %v\n%s", err, string(out))
	}
	return vaskdBin, runnerBin
}

func TestDaemonEndToEndPatchExecDetachReattachAndRedaction(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}

	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)
	const vaultSecret = "AIzaSyE2EVaultSecretKey999888777"

	// Mock Gemini SSE server verifying thoughtSignature round-trip across multi-step tool turns
	// and checking that vaultSecret is sent only in x-goog-api-key header.
	var mu sync.Mutex
	var llmStep int
	var runnerEnvLeakDetected bool

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != vaultSecret {
			http.Error(w, "missing expected api key", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(raw, &reqBody)

		mu.Lock()
		llmStep++
		step := llmStep
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			// Propose Tier 1 fs_patch with Gemini thoughtSignature.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_patch_1","name":"fs_patch","args":{"dryRun":false,"operations":[{"op":"create","path":"hello.txt","content":"hello from vask\n"}]}},"thoughtSignature":"sig-patch-1"}]},"finishReason":"STOP"}]}`)
		case 2:
			// Verify thoughtSignature from step 1 was preserved verbatim on functionCall part.
			if !strings.Contains(string(raw), `"thoughtSignature":"sig-patch-1"`) {
				http.Error(w, "missing thoughtSignature sig-patch-1 on follow-up request", http.StatusBadRequest)
				return
			}
			// Propose Tier 1 exec_run running inside sandbox to inspect file and env.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_exec_2","name":"exec_run","args":{"argv":["/bin/sh","-c","cat hello.txt && env"],"sandboxProfile":"workspace_write","networkMode":"deny"}},"thoughtSignature":"sig-exec-2"}]},"finishReason":"STOP"}]}`)
		case 3:
			if !strings.Contains(string(raw), `"thoughtSignature":"sig-exec-2"`) {
				http.Error(w, "missing thoughtSignature sig-exec-2 on follow-up request", http.StatusBadRequest)
				return
			}
			if strings.Contains(string(raw), vaultSecret) {
				mu.Lock()
				runnerEnvLeakDetected = true
				mu.Unlock()
			}
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Created hello.txt and verified sandboxed execution."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":25}}`)
		default:
			// Used by turn.cancel test: sleep long enough for client to cancel mid-turn.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_sleep_3","name":"exec_run","args":{"argv":["/bin/sh","-c","sleep 30"],"sandboxProfile":"workspace_write","networkMode":"deny"}},"thoughtSignature":"sig-sleep-3"}]},"finishReason":"STOP"}]}`)
		}
	}))
	defer mockLLM.Close()

	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "data")
	sockPath := filepath.Join(baseDir, "vaskd.sock")
	workspace := filepath.Join(baseDir, "ws")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := exec.CommandContext(ctx, vaskdBin,
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--runner-bin", runnerBin,
		"--gemini-base-url", mockLLM.URL,
	)
	var daemonOut strings.Builder
	cmd.Stdout = &daemonOut
	cmd.Stderr = &daemonOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("start vaskd: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	// Client 1 connects, initializes, stores vault secret, creates session, attaches, submits turn.
	c1 := dialTestRPCClient(t, sockPath)
	defer c1.close()

	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %o, want 0600", perm)
	}

	var initRes ipc.InitializeClientResult
	c1.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client: ipc.ClientInfo{
			Name:    "e2e-client-1",
			Version: "0.1.0",
			Capabilities: ipc.ClientCapabilities{
				StreamingDeltas:      true,
				InteractiveApprovals: true,
			},
		},
	}, &initRes)
	if !initRes.VaultUnlocked || !initRes.RunnerReady {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}

	var setRes ipc.SecretSetResult
	c1.call(t, "auth.set", ipc.SecretSetParams{Key: "GEMINI_API_KEY", Value: vaultSecret}, &setRes)
	if !setRes.Stored {
		t.Fatal("expected auth.set stored=true")
	}

	var authSt ipc.AuthStatusResult
	c1.call(t, "auth.status", ipc.AuthStatusParams{}, &authSt)
	if authSt.Locked || len(authSt.ConfiguredProviders) != 1 || authSt.ConfiguredProviders[0] != "GEMINI_API_KEY" {
		t.Fatalf("unexpected auth.status: %+v", authSt)
	}

	var sessRes ipc.SessionCreateResult
	c1.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   workspace,
		ProviderProfile: "reasoning",
		Model:           "gemini-2.5-pro",
		ApprovalPolicy:  "ask",
		Title:           "E2E Test",
	}, &sessRes)

	var attach1 ipc.SessionAttachResult
	c1.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessRes.SessionID,
		AfterSeq:  0,
	}, &attach1)

	var submitRes ipc.TurnSubmitResult
	c1.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessRes.SessionID,
		Prompt:    "Create hello.txt and run cat hello.txt",
	}, &submitRes)

	// Wait for fs_patch approval request, approve with "approve".
	evPatchReq := c1.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var patchApproval struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(evPatchReq.Payload, &patchApproval)
	if patchApproval.Tier != TierWorkspaceWrite {
		t.Fatalf("expected Tier 1 for fs_patch, got %d", patchApproval.Tier)
	}

	var decRes ipc.ApprovalDecideResult
	c1.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessRes.SessionID,
		ApprovalID: patchApproval.ApprovalID,
		Decision:   "approve",
	}, &decRes)

	// Wait for second approval request (exec_run), then DETACH client 1 mid-turn!
	evExecReq := c1.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var execApproval struct {
		ApprovalID string `json:"approvalId"`
	}
	_ = json.Unmarshal(evExecReq.Payload, &execApproval)
	detachSeq := evExecReq.Seq
	c1RawFrames := c1.allRawFrames()
	c1.close()

	// Client 2 connects after client 1 detached and attaches from detachSeq - 1 to catch missed/pending state.
	c2 := dialTestRPCClient(t, sockPath)
	defer c2.close()

	c2.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "e2e-client-2", Version: "0.1.0"},
	}, &initRes)

	var attach2 ipc.SessionAttachResult
	c2.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessRes.SessionID,
		AfterSeq:  detachSeq - 1,
	}, &attach2)
	if attach2.Status != "awaiting_approval" || len(attach2.PendingApprovals) != 1 || attach2.PendingApprovals[0].ApprovalID != execApproval.ApprovalID {
		t.Fatalf("unexpected reattach state: %+v", attach2)
	}

	// Approve exec_run via client 2.
	c2.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessRes.SessionID,
		ApprovalID: execApproval.ApprovalID,
		Decision:   "approve",
	}, &decRes)

	// Verify tool output delta and turn completion arrive on client 2.
	c2.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "tool.output_delta" && strings.Contains(string(e.Payload), "hello from vask")
	})
	evDone := c2.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed"
	})
	if !strings.Contains(string(evDone.Payload), "Created hello.txt") {
		t.Fatalf("unexpected turn.completed payload: %s", string(evDone.Payload))
	}

	// Verify hello.txt was created on disk by real vask-runner.
	content, err := os.ReadFile(filepath.Join(workspace, "hello.txt"))
	if err != nil || string(content) != "hello from vask\n" {
		t.Fatalf("hello.txt = (%q, %v), want %q", string(content), err, "hello from vask\n")
	}

	// Verify full afterSeq=0 replay produces strictly monotonic 1..N with zero gaps.
	c3 := dialTestRPCClient(t, sockPath)
	defer c3.close()
	c3.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "e2e-replay", Version: "0.1.0"},
	}, &initRes)
	var attach3 ipc.SessionAttachResult
	c3.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessRes.SessionID,
		AfterSeq:  0,
	}, &attach3)
	for seq := int64(1); seq <= attach3.LastSeq; seq++ {
		ev := c3.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool { return true })
		if ev.Seq != seq {
			t.Fatalf("replay gap/mismatch: got seq %d, want %d", ev.Seq, seq)
		}
	}

	// Test turn.cancel against an in-flight exec_run command.
	c3.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessRes.SessionID,
		Prompt:    "Run sleep 30",
	}, &submitRes)
	evSleepReq := c3.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var sleepAp struct {
		ApprovalID string `json:"approvalId"`
	}
	_ = json.Unmarshal(evSleepReq.Payload, &sleepAp)
	c3.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessRes.SessionID,
		ApprovalID: sleepAp.ApprovalID,
		Decision:   "approve",
	}, &decRes)
	c3.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "tool.started" && e.TurnID == submitRes.TurnID
	})

	var cancelRes ipc.TurnCancelResult
	c3.call(t, "turn.cancel", ipc.TurnCancelParams{
		SessionID: sessRes.SessionID,
		TurnID:    submitRes.TurnID,
	}, &cancelRes)
	if !cancelRes.Interrupting || cancelRes.TurnID != submitRes.TurnID {
		t.Fatalf("unexpected turn.cancel result: %+v", cancelRes)
	}
	c3.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.failed" && e.TurnID == submitRes.TurnID
	})

	// Test auth.lock -> auth.unlock over UDS.
	var lockRes ipc.AuthLockResult
	c3.call(t, "auth.lock", ipc.AuthLockParams{Passphrase: "e2e-passphrase"}, &lockRes)
	if !lockRes.Locked || lockRes.Mode != "passphrase" {
		t.Fatalf("unexpected auth.lock result: %+v", lockRes)
	}
	var unlockRes ipc.AuthUnlockResult
	c3.call(t, "auth.unlock", ipc.AuthUnlockParams{Passphrase: "e2e-passphrase"}, &unlockRes)
	if !unlockRes.Unlocked {
		t.Fatalf("unexpected auth.unlock result: %+v", unlockRes)
	}

	// Verify vault secret never leaked into runner env, IPC frames, or SQLite DB.
	mu.Lock()
	leakedToRunner := runnerEnvLeakDetected
	mu.Unlock()
	if leakedToRunner {
		t.Fatal("vault secret leaked into vask-runner process environment")
	}
	if strings.Contains(c1RawFrames, vaultSecret) || strings.Contains(c2.allRawFrames(), vaultSecret) || strings.Contains(c3.allRawFrames(), vaultSecret) {
		t.Fatal("vault secret appeared in Client <-> Daemon IPC frames")
	}

	db, err := sql.Open("sqlite", filepath.Join(dataDir, "vaskd.db"))
	if err != nil {
		t.Fatalf("open sqlite for audit: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT payload_json FROM events`)
	if err != nil {
		t.Fatalf("query events for audit: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatalf("scan payload: %v", err)
		}
		if strings.Contains(payload, vaultSecret) {
			t.Fatalf("vault secret leaked into SQLite events table: %s", payload)
		}
	}
}
