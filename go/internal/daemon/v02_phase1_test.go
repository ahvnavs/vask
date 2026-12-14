package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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

func startTestDaemon(t *testing.T, vaskdBin, sockPath, dataDir, cfgDir, runnerBin string, extraArgs ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	args := []string{
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
	}
	args = append(args, extraArgs...)

	cmd := exec.CommandContext(ctx, vaskdBin, args...)
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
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
		if t.Failed() && out.Len() > 0 {
			t.Logf("vaskd output:\n%s", out.String())
		}
	})
}

func TestV02OllamaFallbackConfigAgentsMDAndDiffRewind(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)

	var (
		mu             sync.Mutex
		capturedBodies []string
		turnNum        int
	)

	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2019393189}]}`)
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			bodyStr := string(raw)

			mu.Lock()
			capturedBodies = append(capturedBodies, bodyStr)
			turnNum++
			cur := turnNum
			mu.Unlock()

			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(raw, &req)
			if req.Model != "llama3.2:latest" {
				http.Error(w, "expected auto-fallback model llama3.2:latest, got "+req.Model, http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "text/event-stream")
			switch cur {
			case 1:
				// Turn 1 step 1: patch existing.txt and create created.txt.
				tcJSON, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta": map[string]any{
								"tool_calls": []any{
									map[string]any{
										"index": 0,
										"id":    "call_patch_t1",
										"type":  "function",
										"function": map[string]any{
											"name": "fs_patch",
											"arguments": `{"dryRun":false,"operations":[` +
												`{"op":"replace","path":"existing.txt","hunks":[{"oldStart":1,"oldLines":1,"oldText":"original line\n","newText":"modified line\n"}]},` +
												`{"op":"create","path":"created.txt","content":"brand new file\n"}` +
												`]}`,
										},
									},
								},
							},
							"finish_reason": "tool_calls",
						},
					},
				})
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", tcJSON)
			case 2:
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"Patched existing.txt and created created.txt."},"finish_reason":"STOP"}]}`)
			default:
				// Post-rewind turn: verify rewound turn context was excluded.
				if strings.Contains(bodyStr, "Patched existing.txt") {
					http.Error(w, "rewound turn leaked into subsequent LLM context", http.StatusBadRequest)
					return
				}
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"Fresh context after rewind."},"finish_reason":"STOP"}]}`)
			}
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer mockOllama.Close()

	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "data")
	cfgDir := filepath.Join(baseDir, "config")
	sockPath := filepath.Join(baseDir, "vaskd.sock")
	wsDir := filepath.Join(baseDir, "ws")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// User vask.toml sets approval_mode=ask and ollama_base_url; workspace .vask.toml overrides approval_mode=auto and agents_md_max_bytes=160.
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(fmt.Sprintf(`
approval_mode = "ask"
ollama_base_url = %q
`, mockOllama.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".vask.toml"), []byte(`
approval_mode = "auto"
agents_md_max_bytes = 160
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// User AGENTS.md + oversized UTF-8 workspace AGENTS.md to test byte-cap truncation.
	if err := os.WriteFile(filepath.Join(cfgDir, "AGENTS.md"), []byte("User rule: be concise."), 0o600); err != nil {
		t.Fatal(err)
	}
	wsAgents := "Workspace rule: " + strings.Repeat("α", 200)
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte(wsAgents), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "existing.txt"), []byte("original line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin)

	c := dialTestRPCClient(t, sockPath)
	defer c.close()

	var initRes ipc.InitializeClientResult
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "v02-test", Version: "0.1.0"},
	}, &initRes)

	// 1. models.list discovers llama3.2:latest and reflects smart fallback default.
	var modelsRes ipc.ModelsListResult
	c.call(t, "models.list", ipc.ModelsListParams{WorkspaceRoot: wsDir}, &modelsRes)
	if !modelsRes.OllamaReachable || len(modelsRes.OllamaModels) != 1 || modelsRes.OllamaModels[0].Name != "llama3.2:latest" {
		t.Fatalf("unexpected models.list: %+v", modelsRes)
	}
	if modelsRes.DefaultModel != "llama3.2:latest" {
		t.Fatalf("DefaultModel = %q, want llama3.2:latest", modelsRes.DefaultModel)
	}

	// 2. session.create without explicit model auto-falls back to llama3.2:latest and inherits .vask.toml approval_mode=auto.
	var sessRes ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot: wsDir,
	}, &sessRes)
	if sessRes.Model != "llama3.2:latest" || sessRes.ApprovalPolicy != "auto" {
		t.Fatalf("unexpected session.create defaults: %+v", sessRes)
	}

	var attachRes ipc.SessionAttachResult
	c.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessRes.SessionID,
		AfterSeq:  0,
	}, &attachRes)

	// 3. Submit turn: auto-approved fs_patch runs via vask-runner and snapshots pre-patch state.
	var submit1 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessRes.SessionID,
		Prompt:    "Modify existing.txt and create created.txt",
	}, &submit1)
	c.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed" && e.TurnID == submit1.TurnID
	})

	// Verify AGENTS.md was loaded with byte-cap truncation notice.
	mu.Lock()
	firstReq := capturedBodies[0]
	mu.Unlock()
	if !strings.Contains(firstReq, "User rule: be concise.") || !strings.Contains(firstReq, "AGENTS.md truncated to 160 bytes") {
		t.Fatalf("expected user AGENTS.md and truncated workspace AGENTS.md in system prompt, got:\n%s", firstReq)
	}

	// 4. session.diff shows both modified existing.txt and created created.txt.
	var diffRes ipc.SessionDiffResult
	c.call(t, "session.diff", ipc.SessionDiffParams{SessionID: sessRes.SessionID}, &diffRes)
	if diffRes.Source != "snapshots" || len(diffRes.Files) != 2 {
		t.Fatalf("unexpected session.diff result: %+v", diffRes)
	}
	if !strings.Contains(diffRes.Diff, "-original line") || !strings.Contains(diffRes.Diff, "+modified line") || !strings.Contains(diffRes.Diff, "+brand new file") {
		t.Fatalf("unexpected unified diff:\n%s", diffRes.Diff)
	}

	// 5. External modification causes session.rewind (without force) to fail safely with ERR_PATCH_CONFLICT (-32022).
	if err := os.WriteFile(filepath.Join(wsDir, "existing.txt"), []byte("external edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 0; i < 20; i++ {
		err = c.callErr("session.rewind", ipc.SessionRewindParams{
			SessionID: sessRes.SessionID,
			Turns:     1,
		}, &ipc.SessionRewindResult{})
		if err != nil && strings.Contains(err.Error(), "cannot rewind while a turn is active") {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		break
	}
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d", ipc.CodePatchConflict)) {
		t.Fatalf("expected ERR_PATCH_CONFLICT on external modification, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "created.txt")); statErr != nil {
		t.Fatalf("expected created.txt untouched after conflict rejection: %v", statErr)
	}

	// A scoped rewind leaves unrelated files and the active turn intact.
	for _, file := range []string{"", "../existing.txt", "/tmp/outside", "a/../existing.txt", ".git/config", "missing.txt", "existing.txt"} {
		if err := c.callErr("session.rewind_file", ipc.SessionRewindParams{SessionID: sessRes.SessionID, File: file}, &ipc.SessionRewindResult{}); err == nil {
			t.Fatalf("unexpected success for %q", file)
		}
	}
	var scoped ipc.SessionRewindResult
	c.call(t, "session.rewind_file", ipc.SessionRewindParams{SessionID: sessRes.SessionID, File: "created.txt"}, &scoped)
	if scoped.RewoundTurns != 0 || len(scoped.DeletedFiles) != 1 {
		t.Fatalf("bad scoped result: %+v", scoped)
	}
	if data, _ := os.ReadFile(filepath.Join(wsDir, "existing.txt")); string(data) != "external edit\n" {
		t.Fatal("unrelated file changed")
	}
	if _, err := os.Stat(filepath.Join(wsDir, "created.txt")); !os.IsNotExist(err) {
		t.Fatal("scoped file not removed")
	}
	// Full rewind still handles the remaining snapshot.

	var rewindRes ipc.SessionRewindResult
	c.call(t, "session.rewind", ipc.SessionRewindParams{
		SessionID: sessRes.SessionID,
		Turns:     1,
		Force:     true,
	}, &rewindRes)
	if rewindRes.RewoundTurns != 1 || len(rewindRes.RestoredFiles) != 1 || len(rewindRes.DeletedFiles) != 0 {
		t.Fatalf("unexpected rewind result: %+v", rewindRes)
	}
	restoredBytes, err := os.ReadFile(filepath.Join(wsDir, "existing.txt"))
	if err != nil || string(restoredBytes) != "original line\n" {
		t.Fatalf("existing.txt = (%q, %v), want %q", string(restoredBytes), err, "original line\n")
	}
	if _, err := os.Stat(filepath.Join(wsDir, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected created.txt deleted on rewind, stat err=%v", err)
	}

	// 7. Submit new turn after rewind and verify rewound turn is excluded from active LLM context while SQLite audit rows remain.
	var submit2 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessRes.SessionID,
		Prompt:    "What is the workspace state?",
	}, &submit2)
	c.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed" && e.TurnID == submit2.TurnID
	})

	db, err := sql.Open("sqlite", filepath.Join(dataDir, "vaskd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var snapRows int
	if err := db.QueryRow(`SELECT COUNT(1) FROM turn_file_snapshots WHERE session_id = ?`, sessRes.SessionID).Scan(&snapRows); err != nil {
		t.Fatal(err)
	}
	if snapRows != 2 {
		t.Fatalf("expected audit rows preserved in turn_file_snapshots, got %d", snapRows)
	}
}

func TestV02CompactionPreservesToolPairsAndThoughtSignature(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)
	const vaultSecret = "AIzaSyCompactTestSecret987654321"
	const recentSig = "EqQBCgIYAhABGkB9_recent-turn-sig-must-survive=="

	var (
		mu          sync.Mutex
		turnStep    int
		lastReqBody string
	)

	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != vaultSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)

		mu.Lock()
		turnStep++
		step := turnStep
		lastReqBody = bodyStr
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			// Turn 1: simple answer.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Turn 1 done: inspected project."}]},"finishReason":"STOP"}]}`)
		case 2:
			// Turn 2 step 1: tool call with thoughtSignature.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_read_2","name":"fs_read","args":{"path":"note.txt"}},"thoughtSignature":"`+recentSig+`"}]},"finishReason":"STOP"}]}`)
		case 3:
			// Turn 2 step 2: final answer.
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Turn 2 done: read note.txt."}]},"finishReason":"STOP"}]}`)
		case 4:
			// Compaction summarization request (Turn 1 summarized, Turn 2 kept verbatim).
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"- Turn 1 inspected project."}]},"finishReason":"STOP"}]}`)
		case 5:
			// Turn 3 after compaction + detach/reattach: must have compaction summary AND intact Turn 2 tool-call/result + thoughtSignature.
			if !strings.Contains(bodyStr, "Turn 1 inspected project.") {
				http.Error(w, "missing compaction summary in systemInstruction", http.StatusBadRequest)
				return
			}
			if strings.Contains(bodyStr, "OLD_TURN_1_UNIQUE_PROMPT") {
				http.Error(w, "compacted turn 1 prompt should not appear verbatim after compaction", http.StatusBadRequest)
				return
			}
			if !strings.Contains(bodyStr, recentSig) || !strings.Contains(bodyStr, `"functionResponse"`) {
				http.Error(w, "recent turn tool-call/result pair or thoughtSignature dropped", http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Turn 3 verified summary and recent tool state."}]},"finishReason":"STOP"}]}`)
		default:
			http.Error(w, "unexpected step", http.StatusInternalServerError)
		}
	}))
	defer mockGemini.Close()

	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "data")
	cfgDir := filepath.Join(baseDir, "config")
	sockPath := filepath.Join(baseDir, "vaskd.sock")
	wsDir := filepath.Join(baseDir, "ws")
	_ = os.MkdirAll(cfgDir, 0o700)
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("important note\n"), 0o644)

	// Symlink escape AGENTS.md -> /etc/passwd must be blocked cleanly without exposing /etc/passwd.
	_ = os.Symlink("/etc/passwd", filepath.Join(wsDir, "AGENTS.md"))

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--gemini-base-url", mockGemini.URL)

	c1 := dialTestRPCClient(t, sockPath)
	defer c1.close()
	c1.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "compact-c1", Version: "0.1.0"},
	}, &ipc.InitializeClientResult{})
	c1.call(t, "auth.set", ipc.SecretSetParams{Key: "GEMINI_API_KEY", Value: vaultSecret}, &ipc.SecretSetResult{})

	var sessRes ipc.SessionCreateResult
	c1.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "reasoning",
		Model:           "gemini-2.5-pro",
		ApprovalPolicy:  "auto",
	}, &sessRes)
	c1.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sessRes.SessionID, AfterSeq: 0}, &ipc.SessionAttachResult{})

	// Turn 1.
	var t1 ipc.TurnSubmitResult
	c1.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sessRes.SessionID, Prompt: "OLD_TURN_1_UNIQUE_PROMPT"}, &t1)
	c1.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed" && e.TurnID == t1.TurnID
	})

	// Turn 2 (with tool call + thoughtSignature).
	var t2 ipc.TurnSubmitResult
	c1.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sessRes.SessionID, Prompt: "Read note.txt"}, &t2)
	c1.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed" && e.TurnID == t2.TurnID
	})

	// The terminal notification is a reliable barrier for maintenance.
	noSub := false
	var snapshot ipc.SessionAttachResult
	c1.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sessRes.SessionID, Subscribe: &noSub}, &snapshot)
	if snapshot.Status != "idle" {
		t.Fatalf("session was %q after the completed notification", snapshot.Status)
	}

	// Compact older turns via session.compact.
	var compRes ipc.SessionCompactResult
	c1.call(t, "session.compact", ipc.SessionCompactParams{SessionID: sessRes.SessionID}, &compRes)
	if !compRes.Compacted || compRes.CompactedThroughSeq == 0 {
		t.Fatalf("expected session.compact to compact turn 1, got: %+v", compRes)
	}
	c1.close()

	// Detach & reattach via a new client and verify session.compacted is durable and replayed.
	c2 := dialTestRPCClient(t, sockPath)
	defer c2.close()
	c2.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "compact-c2", Version: "0.1.0"},
	}, &ipc.InitializeClientResult{})
	var attach2 ipc.SessionAttachResult
	c2.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sessRes.SessionID, AfterSeq: 0}, &attach2)
	c2.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "session.compacted"
	})

	// Turn 3: verify compacted summary + recent turn thoughtSignature & tool pair are intact,
	// and verify symlinked AGENTS.md never leaked /etc/passwd into the prompt.
	var t3 ipc.TurnSubmitResult
	c2.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sessRes.SessionID, Prompt: "Continue"}, &t3)
	c2.waitEvent(t, 10*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed" && e.TurnID == t3.TurnID
	})

	mu.Lock()
	req5 := lastReqBody
	mu.Unlock()
	if strings.Contains(req5, "root:x:0:0:") {
		t.Fatal("symlinked AGENTS.md leaked /etc/passwd into system prompt!")
	}
}
