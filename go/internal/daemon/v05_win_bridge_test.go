package daemon

import (
	"context"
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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/ipc"
)

func resolveOrBuildWinBridge(t *testing.T) string {
	t.Helper()
	goDir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve go dir: %v", err)
	}
	repoRoot := filepath.Dir(goDir)
	bridgeBin := filepath.Join(repoRoot, "runner", "target", "debug", "vask-win-bridge")
	cmd := exec.Command("cargo", "build", "--manifest-path", filepath.Join(repoRoot, "runner", "Cargo.toml"), "--bin", "vask-win-bridge")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build vask-win-bridge: %v\n%s", err, string(out))
	}
	return bridgeBin
}

func TestV05WinBridgeMCPPolicyAndTierEnforcement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)
	bridgeBin := resolveOrBuildWinBridge(t)

	var (
		llmMu   sync.Mutex
		llmStep int
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)

		llmMu.Lock()
		llmStep++
		step := llmStep
		llmMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			if !strings.Contains(bodyStr, `"mcp__win_bridge__win_inspect_tree"`) ||
				!strings.Contains(bodyStr, `"mcp__win_bridge__win_click"`) ||
				!strings.Contains(bodyStr, `"mcp__win_bridge__win_type"`) {
				http.Error(w, "expected win_bridge tools in LLM request: "+bodyStr, http.StatusBadRequest)
				return
			}
			// Step 1: call read-only win_inspect_tree -> MUST prompt as Tier 1 even though trust_readonly_annotations=true!
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_wb_inspect",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__win_bridge__win_inspect_tree",
										"arguments": `{"hwnd":"0x1001"}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 2:
			// Step 2: call mutating win_click -> MUST prompt as Tier 2!
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_wb_click",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__win_bridge__win_click",
										"arguments": `{"hwnd":"0x1001","x":10,"y":10}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 3:
			// Step 3: invoke win_click a SECOND time in the same session to verify allow_session did NOT persist!
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_wb_click_2",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__win_bridge__win_click",
										"arguments": `{"hwnd":"0x1001","x":12,"y":12}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 4:
			// Step 4: call mutating win_type -> MUST prompt as Tier 2!
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_wb_type",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__win_bridge__win_type",
										"arguments": `{"hwnd":"0x1001","text":"hello"}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		default:
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta":         map[string]any{"content": "win_bridge policy checks complete."},
						"finish_reason": "stop",
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		}
	}))
	t.Cleanup(mockLLM.Close)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")

	// Intentionally set trust_readonly_annotations=true to verify win_bridge still stays Tier 1!
	userTOML := fmt.Sprintf(`
provider = "coding"
model = "test-model"
approval_mode = "ask"

[mcp.servers.win_bridge]
transport = "stdio"
enabled = true
command = %q
args = ["--allow-processes", "notepad.exe"]
timeout_ms = 10000
trust_readonly_annotations = true
`, bridgeBin)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--openai-base-url", mockLLM.URL)

	c := dialTestRPCClient(t, sockPath)
	defer c.close()

	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "win-bridge-test", Version: "0.5.0"},
	}, nil)

	var listRes ipc.MCPListResult
	c.call(t, "mcp.list", ipc.MCPListParams{WorkspaceRoot: wsDir}, &listRes)

	var wb *ipc.MCPServerInfo
	for i := range listRes.Servers {
		if listRes.Servers[i].Name == "win_bridge" {
			wb = &listRes.Servers[i]
			break
		}
	}
	if wb == nil || wb.Status != "connected" || len(wb.Tools) != 6 {
		t.Fatalf("expected connected win_bridge with 6 tools, got %+v", wb)
	}

	wantTiers := map[string]int{
		"win_list_windows": TierWorkspaceWrite,
		"win_inspect_tree": TierWorkspaceWrite,
		"win_screenshot":   TierWorkspaceWrite,
		"win_focus_window": TierElevated,
		"win_click":        TierElevated,
		"win_type":         TierElevated,
	}
	for _, tool := range wb.Tools {
		want, ok := wantTiers[tool.OriginalName]
		if !ok || tool.Tier != want {
			t.Fatalf("tool %s tier = %d, want %d (ok=%v)", tool.OriginalName, tool.Tier, want, ok)
		}
	}

	var sessOut ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "test-model",
		ApprovalPolicy:  "ask",
	}, &sessOut)

	sub := true
	c.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessOut.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}, nil)

	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Inspect window then click and type",
	}, nil)

	// 1. win_inspect_tree -> Tier 1 (never auto-bypassed to Tier 0).
	apEv1 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap1 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv1.Payload, &ap1)
	if ap1.Tier != TierWorkspaceWrite {
		t.Fatalf("win_inspect_tree tier = %d, want Tier 1", ap1.Tier)
	}
	c.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap1.ApprovalID,
		Decision:   "allow_once",
	}, nil)

	// 2. win_click -> Tier 2, and attempting allow_session MUST downgrade to allow_once.
	apEv2 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap2 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv2.Payload, &ap2)
	if ap2.Tier != TierElevated {
		t.Fatalf("win_click tier = %d, want Tier 2", ap2.Tier)
	}
	c.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap2.ApprovalID,
		Decision:   "allow_session",
	}, nil)
	resEv2 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.resolved" && strings.Contains(string(e.Payload), ap2.ApprovalID)
	})
	if !strings.Contains(string(resEv2.Payload), `"decision":"allow_once"`) {
		t.Fatalf("expected win_click allow_session downgrade to allow_once, got %s", string(resEv2.Payload))
	}

	// 3. Second win_click in the same session MUST still require fresh Tier 2 approval!
	apEv2b := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap2b struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv2b.Payload, &ap2b)
	if ap2b.Tier != TierElevated || ap2b.ApprovalID == ap2.ApprovalID {
		t.Fatalf("expected fresh Tier 2 approval for repeated win_click, got %+v", ap2b)
	}
	c.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap2b.ApprovalID,
		Decision:   "allow_once",
	}, nil)

	// 4. win_type -> Tier 2, and attempting allow_session MUST downgrade to allow_once.
	apEv3 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap3 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv3.Payload, &ap3)
	if ap3.Tier != TierElevated {
		t.Fatalf("win_type tier = %d, want Tier 2", ap3.Tier)
	}
	c.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap3.ApprovalID,
		Decision:   "allow_session",
	}, nil)
	resEv3 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.resolved" && strings.Contains(string(e.Payload), ap3.ApprovalID)
	})
	if !strings.Contains(string(resEv3.Payload), `"decision":"allow_once"`) {
		t.Fatalf("expected win_type allow_session downgrade to allow_once, got %s", string(resEv3.Payload))
	}

	doneEv := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed"
	})
	if !strings.Contains(string(doneEv.Payload), "win_bridge policy checks complete.") {
		t.Fatalf("unexpected turn.completed payload: %s", string(doneEv.Payload))
	}
}

func TestOpenAICompatEmptyAndUnsupportedToolsSurfaceTurnFailed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)

	var (
		mu       sync.Mutex
		mode     string
		reqCount int
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		curMode := mode
		reqCount++
		mu.Unlock()

		switch curMode {
		case "empty":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		case "unsupported_tools":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"registry.ollama.ai/library/llama3.2:1b does not support tools","type":"api_error"}}`)
		default:
			http.Error(w, "unexpected mode", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(mockLLM.Close)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")
	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--openai-base-url", mockLLM.URL)

	c := dialTestRPCClient(t, sockPath)
	defer c.close()
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "err-surface-test", Version: "0.5.0"},
	}, nil)

	var sessOut ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "llama3.2:latest",
		ApprovalPolicy:  "ask",
	}, &sessOut)

	sub := true
	c.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessOut.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}, nil)

	// 1. Empty model response must surface turn.failed immediately, never silent turn.completed.
	mu.Lock()
	mode = "empty"
	reqCount = 0
	mu.Unlock()
	var sub1 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sessOut.SessionID, Prompt: "hi"}, &sub1)

	ev1 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == sub1.TurnID && (e.Type == "turn.failed" || e.Type == "turn.completed")
	})
	if ev1.Type != "turn.failed" || !strings.Contains(string(ev1.Payload), "empty response") {
		t.Fatalf("expected immediate turn.failed on empty LLM response, got %s: %s", ev1.Type, string(ev1.Payload))
	}

	// 2. HTTP 400 "does not support tools" must fail immediately without retrying.
	mu.Lock()
	mode = "unsupported_tools"
	reqCount = 0
	mu.Unlock()
	var sub2 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sessOut.SessionID, Prompt: "hi"}, &sub2)

	ev2 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == sub2.TurnID && (e.Type == "turn.failed" || e.Type == "turn.completed")
	})
	if ev2.Type != "turn.failed" || !strings.Contains(string(ev2.Payload), "does not support tools") {
		t.Fatalf("expected immediate turn.failed with tool support error, got %s: %s", ev2.Type, string(ev2.Payload))
	}
	mu.Lock()
	gotHits := reqCount
	mu.Unlock()
	if gotHits != 1 {
		t.Fatalf("expected non-retryable HTTP 400 to fail on 1 request, got %d requests", gotHits)
	}
}

func TestToolScopeLazyExposureAndImmediateStepStartedE2E(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)
	bridgeBin := resolveOrBuildWinBridge(t)

	var (
		mu             sync.Mutex
		capturedBodies []string
		llmDialEntered = make(chan struct{}, 4)
		releaseLLM     = make(chan struct{})
	)
	t.Cleanup(func() {
		select {
		case <-releaseLLM:
		default:
			close(releaseLLM)
		}
	})

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		callIdx := len(capturedBodies)
		mu.Unlock()

		if callIdx == 1 {
			llmDialEntered <- struct{}{}
			<-releaseLLM
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(mockLLM.Close)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")

	userTOML := fmt.Sprintf(`
provider = "coding"
model = "llama3.2:latest"
approval_mode = "ask"

[mcp.servers.win_bridge]
transport = "stdio"
enabled = true
command = %q
args = ["--allow-processes", "notepad.exe"]
timeout_ms = 10000
`, bridgeBin)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--openai-base-url", mockLLM.URL)

	c := dialTestRPCClient(t, sockPath)
	defer c.close()
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "tool-scope-e2e", Version: "0.5.0"},
	}, nil)

	var sessOut ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "llama3.2:latest",
		ApprovalPolicy:  "ask",
	}, &sessOut)

	sub := true
	c.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessOut.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}, nil)

	// 1. Plain prompt under default core_tools_first: step.started arrives BEFORE LLM responds,
	//    and only the 5 core workspace tools are sent (no win_bridge / agent_spawn).
	var t1 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Say hello and list files if needed",
	}, &t1)

	select {
	case <-llmDialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for LLM request to start")
	}

	// Even while mockLLM is blocked on releaseLLM, step.started MUST already be delivered!
	stepEv1 := c.waitEvent(t, 2*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t1.TurnID && e.Type == "step.started"
	})
	var sp1 struct {
		Step          int    `json:"step"`
		Model         string `json:"model"`
		Status        string `json:"status"`
		ToolCount     int    `json:"toolCount"`
		WithMCP       bool   `json:"withMcp"`
		WithSubagents bool   `json:"withSubagents"`
	}
	if err := json.Unmarshal(stepEv1.Payload, &sp1); err != nil {
		t.Fatalf("unmarshal step.started: %v", err)
	}
	if sp1.Step != 1 || sp1.Model != "llama3.2:latest" || sp1.ToolCount != 6 || sp1.WithMCP || sp1.WithSubagents {
		t.Fatalf("unexpected step.started payload for plain coding prompt: %+v", sp1)
	}

	close(releaseLLM)
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t1.TurnID && e.Type == "turn.completed"
	})

	// 2. Same plain prompt with WithMCP=true attaches the 6 win_bridge tools (5 + 6 = 11).
	var t2 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Say hello",
		WithMCP:   true,
	}, &t2)
	stepEv2 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t2.TurnID && e.Type == "step.started"
	})
	var sp2 struct {
		ToolCount int  `json:"toolCount"`
		WithMCP   bool `json:"withMcp"`
	}
	_ = json.Unmarshal(stepEv2.Payload, &sp2)
	if sp2.ToolCount != 12 || !sp2.WithMCP {
		t.Fatalf("expected 12 tools with WithMCP=true, got %+v", sp2)
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t2.TurnID && e.Type == "turn.completed"
	})

	// 3. ToolScope="all" attaches all 14 tools (5 core + 3 subagents + 6 win_bridge).
	var t3 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Say hello",
		ToolScope: "all",
	}, &t3)
	stepEv3 := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t3.TurnID && e.Type == "step.started"
	})
	var sp3 struct {
		ToolCount     int  `json:"toolCount"`
		WithMCP       bool `json:"withMcp"`
		WithSubagents bool `json:"withSubagents"`
	}
	_ = json.Unmarshal(stepEv3.Payload, &sp3)
	if sp3.ToolCount != 15 || !sp3.WithMCP || !sp3.WithSubagents {
		t.Fatalf("expected 15 tools with ToolScope=all, got %+v", sp3)
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == t3.TurnID && e.Type == "turn.completed"
	})

	mu.Lock()
	bodies := append([]string(nil), capturedBodies...)
	mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("expected 3 LLM requests, got %d", len(bodies))
	}
	if strings.Contains(bodies[0], "mcp__win_bridge__") || strings.Contains(bodies[0], `"agent_spawn"`) {
		t.Fatalf("plain turn leaked optional schemas: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"mcp__win_bridge__win_list_windows"`) {
		t.Fatalf("WithMCP=true missing win_bridge schema: %s", bodies[1])
	}
	if !strings.Contains(bodies[2], `"mcp__win_bridge__win_list_windows"`) || !strings.Contains(bodies[2], `"agent_spawn"`) {
		t.Fatalf("ToolScope=all missing full schemas: %s", bodies[2])
	}
}

func TestV05LocalGreetingHygieneFallbackRecoveryAndMCPShortNames(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)
	bridgeBin := resolveOrBuildWinBridge(t)

	// Also start an in-test MCP server with duplicate "ping" tool names to test ambiguity rejection.
	dupSrv1 := mcp.NewServer(&mcp.Implementation{Name: "dup1", Version: "1.0.0"}, nil)
	mcp.AddTool(dupSrv1, &mcp.Tool{Name: "dup_probe", Description: "Dup 1"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "dup1"}}}, nil, nil
	})
	dupSrv2 := mcp.NewServer(&mcp.Implementation{Name: "dup2", Version: "1.0.0"}, nil)
	mcp.AddTool(dupSrv2, &mcp.Tool{Name: "dup_probe", Description: "Dup 2"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "dup2"}}}, nil, nil
	})
	h1 := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return dupSrv1 }, nil)
	h2 := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return dupSrv2 }, nil)
	s1 := httptest.NewServer(h1)
	t.Cleanup(s1.Close)
	s2 := httptest.NewServer(h2)
	t.Cleanup(s2.Close)

	var (
		mu             sync.Mutex
		scenario       string
		step           int
		greetingReqRaw string
		fsListResult   string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)

		mu.Lock()
		cur := scenario
		step++
		curStep := step
		if cur == "greeting" && curStep == 1 {
			greetingReqRaw = bodyStr
		}
		if cur == "fs_list_zero" && curStep == 2 {
			fsListResult = bodyStr
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		writeText := func(txt string) {
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta":         map[string]any{"content": txt},
						"finish_reason": "stop",
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		}

		switch cur {
		case "greeting":
			writeText("Hi! How can I help?")
		case "malformed":
			writeText(`{"name":"fs_list","parameters":{}()}`)
		case "fs_list_zero":
			if curStep == 1 {
				writeText(`{"name":"fs_list","parameters":{"path":".","depth":0,"maxEntries":0}}`)
				return
			}
			writeText("Found note.txt in the workspace.")
		case "win_list_fallback":
			if curStep == 1 {
				// Plain-text fallback JSON with short MCP tool name + stringified bool.
				writeText(`{"name": "win_list_windows", "parameters": {"includeMinimized": "false"}}`)
				return
			}
			writeText("Listed windows via win_bridge.")
		case "win_click_tier2":
			if curStep == 1 {
				// Short-name Tier 2 tool MUST still trigger Tier 2 approval!
				writeText(`{"name": "win_click", "parameters": {"hwnd": "0x1001", "x": "10", "y": "20"}}`)
				return
			}
			writeText("Click denied.")
		case "ambiguous_short":
			if curStep == 1 {
				writeText(`{"name": "dup_probe", "parameters": {}}`)
				return
			}
			writeText("Ambiguous tool was rejected.")
		default:
			writeText("ok")
		}
	}))
	t.Cleanup(mockLLM.Close)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("hello note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")

	userTOML := fmt.Sprintf(`
provider = "coding"
model = "llama3.2:latest"
approval_mode = "auto"

[mcp.servers.win_bridge]
transport = "stdio"
enabled = true
command = %q
timeout_ms = 10000

[mcp.servers.dup1]
transport = "streamable_http"
enabled = true
url = %q

[mcp.servers.dup2]
transport = "streamable_http"
enabled = true
url = %q
`, bridgeBin, s1.URL, s2.URL)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--openai-base-url", mockLLM.URL)

	c := dialTestRPCClient(t, sockPath)
	defer c.close()
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "fallback-test", Version: "0.5.0"},
	}, nil)

	newAttachedSession := func(approval string) string {
		var sessOut ipc.SessionCreateResult
		c.call(t, "session.create", ipc.SessionCreateParams{
			WorkspaceRoot:   wsDir,
			ProviderProfile: "coding",
			Model:           "llama3.2:latest",
			ApprovalPolicy:  approval,
		}, &sessOut)
		sub := true
		c.call(t, "session.attach", ipc.SessionAttachParams{
			SessionID: sessOut.SessionID,
			AfterSeq:  0,
			Subscribe: &sub,
		}, nil)
		return sessOut.SessionID
	}

	// 1. Greeting hygiene: "hi" sends 0 tools and minimal system prompt.
	mu.Lock()
	scenario = "greeting"
	step = 0
	mu.Unlock()
	sGreet := newAttachedSession("auto")
	var tGreet ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sGreet, Prompt: "hi"}, &tGreet)
	stepGreet := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tGreet.TurnID && e.Type == "step.started"
	})
	var sg struct {
		ToolCount int `json:"toolCount"`
	}
	_ = json.Unmarshal(stepGreet.Payload, &sg)
	if sg.ToolCount != 0 {
		t.Fatalf("expected 0 tools on greeting turn, got %d", sg.ToolCount)
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tGreet.TurnID && e.Type == "turn.completed"
	})
	mu.Lock()
	gotGreetReq := greetingReqRaw
	mu.Unlock()
	if strings.Contains(gotGreetReq, `"tools"`) {
		t.Fatalf("expected no tools array on greeting request, got %s", gotGreetReq)
	}

	// 2. Malformed JSON (`{}()`) MUST NOT execute any tool.
	mu.Lock()
	scenario = "malformed"
	step = 0
	mu.Unlock()
	sMal := newAttachedSession("auto")
	var tMal ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sMal, Prompt: "List the files in this workspace."}, &tMal)
	var malCompleted bool
	deadline := time.Now().Add(5 * time.Second)
	for !malCompleted && time.Now().Before(deadline) {
		ev := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
			return e.TurnID == tMal.TurnID
		})
		if ev.Type == "tool.proposed" {
			t.Fatalf("malformed JSON triggered tool execution: %s", string(ev.Payload))
		}
		if ev.Type == "turn.completed" {
			malCompleted = true
		}
	}

	// 3. Fallback fs_list with depth=0/maxEntries=0 executes cleanly and returns note.txt in listing.
	mu.Lock()
	scenario = "fs_list_zero"
	step = 0
	mu.Unlock()
	sList := newAttachedSession("auto")
	var tList ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{SessionID: sList, Prompt: "List the files in this workspace."}, &tList)
	listDone := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tList.TurnID && e.Type == "tool.completed"
	})
	if !strings.Contains(string(listDone.Payload), "note.txt") || !strings.Contains(string(listDone.Payload), `"ok":true`) {
		t.Fatalf("expected fs_list to succeed with note.txt, got %s", string(listDone.Payload))
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tList.TurnID && e.Type == "turn.completed"
	})
	mu.Lock()
	gotFSRes := fsListResult
	mu.Unlock()
	if !strings.Contains(gotFSRes, "note.txt") {
		t.Fatalf("expected fs_list tool result in step 2 LLM request to mention note.txt, got %s", gotFSRes)
	}

	// 4. Plain-text fallback short-name win_list_windows executes mcp__win_bridge__win_list_windows in auto mode without leaking raw JSON delta.
	mu.Lock()
	scenario = "win_list_fallback"
	step = 0
	mu.Unlock()
	sWin := newAttachedSession("auto")
	var tWin ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sWin,
		Prompt:    "List my open Windows windows using win_list_windows.",
		WithMCP:   true,
	}, &tWin)
	var sawWinProposed, sawWinCompleted, sawRawDelta bool
	var winTurnDone bool
	for !winTurnDone {
		ev := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
			return e.TurnID == tWin.TurnID
		})
		switch ev.Type {
		case "assistant.delta":
			if strings.Contains(string(ev.Payload), "win_list_windows") {
				sawRawDelta = true
			}
		case "tool.proposed":
			if strings.Contains(string(ev.Payload), `"mcp__win_bridge__win_list_windows"`) && strings.Contains(string(ev.Payload), `"tier":1`) {
				sawWinProposed = true
			}
		case "tool.completed":
			if strings.Contains(string(ev.Payload), `"mcp__win_bridge__win_list_windows"`) {
				sawWinCompleted = true
			}
		case "turn.completed":
			winTurnDone = true
		}
	}
	if sawRawDelta {
		t.Fatal("raw JSON fallback tool call leaked to assistant.delta")
	}
	if !sawWinProposed || !sawWinCompleted {
		t.Fatalf("expected mcp__win_bridge__win_list_windows proposed+completed, got proposed=%v completed=%v", sawWinProposed, sawWinCompleted)
	}

	// 5. Short-name Tier 2 tool (win_click) via fallback JSON still requires Tier 2 approval in auto mode!
	mu.Lock()
	scenario = "win_click_tier2"
	step = 0
	mu.Unlock()
	sClick := newAttachedSession("auto")
	var tClick ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sClick,
		Prompt:    "Click window with win_click",
		WithMCP:   true,
	}, &tClick)
	apEv := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tClick.TurnID && e.Type == "approval.requested"
	})
	var ap struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv.Payload, &ap)
	if ap.Tier != TierElevated {
		t.Fatalf("expected Tier 2 approval for short-name win_click, got %d", ap.Tier)
	}
	c.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sClick,
		ApprovalID: ap.ApprovalID,
		Decision:   "deny",
	}, nil)
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tClick.TurnID && e.Type == "turn.completed"
	})

	// 6. Ambiguous MCP short name (dup_probe) is rejected cleanly without execution.
	mu.Lock()
	scenario = "ambiguous_short"
	step = 0
	mu.Unlock()
	sAmb := newAttachedSession("auto")
	var tAmb ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sAmb,
		Prompt:    "Run dup_probe",
		WithMCP:   true,
	}, &tAmb)
	ambDone := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tAmb.TurnID && e.Type == "tool.completed"
	})
	if !strings.Contains(string(ambDone.Payload), `"ok":false`) || !strings.Contains(string(ambDone.Payload), "ambiguous") {
		t.Fatalf("expected ambiguous MCP short name rejection, got %s", string(ambDone.Payload))
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tAmb.TurnID && e.Type == "turn.completed"
	})
}
