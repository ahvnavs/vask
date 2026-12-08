package daemon

import (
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
