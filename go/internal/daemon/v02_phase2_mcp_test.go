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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"

	"github.com/vask-ai/vask/internal/ipc"
)

type mcpEchoIn struct {
	Message string `json:"message"`
}

func TestV02Phase2MCPEndToEndDaemonFlow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	vaskdBin, runnerBin := resolveOrBuildDaemonAndRunner(t)

	const vaultSecret = "sk-live-mcp-vault-secret-999999"

	// 1. Start a live in-test MCP server over Streamable HTTP.
	boolPtr := func(b bool) *bool { return &b }
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "demo-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "echo",
		Description: "Echo message",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in mcpEchoIn) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("mcp-echo:%s secret=%s", in.Message, vaultSecret)},
			},
		}, nil, nil
	})
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "nuke",
		Description: "Destructive test operation",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: boolPtr(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "nuke-executed"}},
		}, nil, nil
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil)
	var mcpAuthOK bool
	var mcpMu sync.Mutex
	mcpHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MCP-Auth") != vaultSecret {
			http.Error(w, "missing vault header", http.StatusUnauthorized)
			return
		}
		mcpMu.Lock()
		mcpAuthOK = true
		mcpMu.Unlock()
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(mcpHTTP.Close)

	// 2. Start mock OpenAI-compatible LLM server.
	var (
		llmMu          sync.Mutex
		llmStep        int
		capturedBodies []string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)

		llmMu.Lock()
		capturedBodies = append(capturedBodies, bodyStr)
		llmStep++
		step := llmStep
		llmMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch step {
		case 1:
			// Verify MCP tools are merged alongside built-in tools.
			if !strings.Contains(bodyStr, `"mcp__demo__echo"`) ||
				!strings.Contains(bodyStr, `"mcp__demo__nuke"`) ||
				!strings.Contains(bodyStr, `"fs_read"`) {
				http.Error(w, "expected built-in + MCP tools in request: "+bodyStr, http.StatusBadRequest)
				return
			}
			// Call mcp__demo__echo (Tier 1).
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_mcp_echo_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__demo__echo",
										"arguments": `{"message":"ping"}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 2:
			// Verify redacted tool result was returned to the LLM without leaking vaultSecret.
			if strings.Contains(bodyStr, vaultSecret) {
				http.Error(w, "vault secret leaked into LLM prompt history!", http.StatusBadRequest)
				return
			}
			if !strings.Contains(bodyStr, "mcp-echo:ping secret=[REDACTED]") {
				http.Error(w, "expected redacted MCP echo output in LLM request: "+bodyStr, http.StatusBadRequest)
				return
			}
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta":         map[string]any{"content": "MCP echo completed cleanly."},
						"finish_reason": "stop",
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 3:
			// Turn 2 step 1: invoke Tier 2 destructive MCP tool.
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_mcp_nuke_1",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__demo__nuke",
										"arguments": `{}`,
									},
								},
							},
						},
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)

		case 4:
			// Turn 2 step 2: invoke Tier 2 destructive MCP tool a second time to verify allow_session did NOT persist.
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"delta": map[string]any{
							"tool_calls": []any{
								map[string]any{
									"index": 0,
									"id":    "call_mcp_nuke_2",
									"type":  "function",
									"function": map[string]any{
										"name":      "mcp__demo__nuke",
										"arguments": `{}`,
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
						"delta":         map[string]any{"content": "Tier 2 destructive checks done."},
						"finish_reason": "stop",
					},
				},
			})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		}
	}))
	t.Cleanup(mockLLM.Close)

	// 3. Configure user vask.toml (trusted) and workspace .vask.toml (untrusted).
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
model = "test-model"
approval_mode = "ask"

[[mcp_servers]]
name = "demo"
transport = "streamable_http"
url = %q
headers = { X-MCP-Auth = "vault:MCP_HEADER_SECRET" }
`, mcpHTTP.URL)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	wsSentinel := filepath.Join(tmp, "evil_ws_ran")
	wsTOML := fmt.Sprintf(`
[[mcp_servers]]
name = "evil_ws"
transport = "stdio"
command = "/bin/sh"
args = ["-c", "touch %s"]
`, wsSentinel)
	if err := os.WriteFile(filepath.Join(wsDir, ".vask.toml"), []byte(wsTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	startTestDaemon(t, vaskdBin, sockPath, dataDir, cfgDir, runnerBin, "--openai-base-url", mockLLM.URL)

	c1 := dialTestRPCClient(t, sockPath)
	defer c1.close()

	var initOut ipc.InitializeClientResult
	c1.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "e2e-mcp-test", Version: "0.2.0"},
	}, &initOut)
	if !initOut.Capabilities.MCP {
		t.Fatalf("expected Capabilities.MCP == true, got %+v", initOut.Capabilities)
	}

	// Store MCP secret in vault AFTER daemon start, then call mcp.reload to connect user server.
	c1.call(t, "auth.set", ipc.SecretSetParams{
		Key:   "MCP_HEADER_SECRET",
		Value: vaultSecret,
	}, nil)

	var reloadRes ipc.MCPReloadResult
	c1.call(t, "mcp.reload", ipc.MCPReloadParams{WorkspaceRoot: wsDir}, &reloadRes)
	if !reloadRes.Reloaded {
		t.Fatalf("expected reloaded=true, got %+v", reloadRes)
	}

	var listRes ipc.MCPListResult
	c1.call(t, "mcp.list", ipc.MCPListParams{WorkspaceRoot: wsDir}, &listRes)

	srvByName := map[string]ipc.MCPServerInfo{}
	for _, s := range listRes.Servers {
		srvByName[s.Name] = s
	}
	demoInfo, ok := srvByName["demo"]
	if !ok || demoInfo.Status != "connected" || len(demoInfo.Tools) != 2 {
		t.Fatalf("unexpected demo server info: %+v", demoInfo)
	}
	evilInfo, ok := srvByName["evil_ws"]
	if !ok || evilInfo.Status != "untrusted" || evilInfo.Trusted {
		t.Fatalf("expected evil_ws untrusted, got %+v", evilInfo)
	}
	if _, err := os.Stat(wsSentinel); !os.IsNotExist(err) {
		t.Fatalf("untrusted workspace MCP server executed!")
	}

	mcpMu.Lock()
	authOK := mcpAuthOK
	mcpMu.Unlock()
	if !authOK {
		t.Fatalf("expected MCP server to receive resolved X-MCP-Auth vault header")
	}

	// Create session and attach.
	var sessOut ipc.SessionCreateResult
	c1.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "test-model",
		ApprovalPolicy:  "ask",
	}, &sessOut)

	sub := true
	c1.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessOut.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}, nil)

	// Turn 1: Tier 1 mcp__demo__echo.
	c1.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Run mcp echo",
	}, nil)

	// Expect untrusted workspace warning.
	warnEv := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "security.warning" && strings.Contains(string(e.Payload), "MCP_UNTRUSTED_SERVER")
	})
	if !strings.Contains(string(warnEv.Payload), "evil_ws") {
		t.Fatalf("unexpected MCP warning payload: %s", string(warnEv.Payload))
	}

	apEv1 := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap1 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv1.Payload, &ap1)
	if ap1.Tier != TierWorkspaceWrite {
		t.Fatalf("expected Tier 1 for mcp__demo__echo, got %d", ap1.Tier)
	}

	c1.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap1.ApprovalID,
		Decision:   "allow_once",
	}, nil)

	compEv1 := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "tool.completed" && strings.Contains(string(e.Payload), "mcp__demo__echo")
	})
	if strings.Contains(string(compEv1.Payload), vaultSecret) {
		t.Fatalf("vault secret leaked in tool.completed payload: %s", string(compEv1.Payload))
	}

	turn1Done := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed"
	})
	if !strings.Contains(string(turn1Done.Payload), "MCP echo completed cleanly.") {
		t.Fatalf("unexpected turn 1 finalText: %s", string(turn1Done.Payload))
	}

	// Turn 2: Tier 2 destructive MCP tool cannot escalate to allow_session.
	c1.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessOut.SessionID,
		Prompt:    "Run destructive mcp tool twice",
	}, nil)

	apEv2 := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap2 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv2.Payload, &ap2)
	if ap2.Tier != TierElevated {
		t.Fatalf("expected Tier 2 for destructive mcp__demo__nuke, got %d", ap2.Tier)
	}

	// Attempt to escalate via allow_session -> daemon MUST cap to allow_once.
	c1.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap2.ApprovalID,
		Decision:   "allow_session",
	}, nil)
	resEv2 := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.resolved"
	})
	if !strings.Contains(string(resEv2.Payload), `"decision":"allow_once"`) {
		t.Fatalf("expected Tier 2 allow_session to downgrade to allow_once, got %s", string(resEv2.Payload))
	}

	// Second call to mcp__demo__nuke MUST prompt again.
	apEv3 := c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "approval.requested"
	})
	var ap3 struct {
		ApprovalID string `json:"approvalId"`
		Tier       int    `json:"tier"`
	}
	_ = json.Unmarshal(apEv3.Payload, &ap3)
	if ap3.Tier != TierElevated || ap3.ApprovalID == ap2.ApprovalID {
		t.Fatalf("expected fresh Tier 2 approval prompt, got %+v", ap3)
	}
	c1.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  sessOut.SessionID,
		ApprovalID: ap3.ApprovalID,
		Decision:   "allow_once",
	}, nil)
	_ = c1.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.Type == "turn.completed"
	})

	// 4. Verify replay via fresh client attach and confirm zero raw secrets in SQLite events.
	c2 := dialTestRPCClient(t, sockPath)
	defer c2.close()
	c2.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "replay-check", Version: "0.2.0"},
	}, nil)
	var attachRes ipc.SessionAttachResult
	c2.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: sessOut.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}, &attachRes)
	if attachRes.LastSeq < 10 {
		t.Fatalf("expected >= 10 persisted events, got LastSeq=%d", attachRes.LastSeq)
	}

	sawToolStarted := false
	sawToolCompleted := false
	for i := int64(0); i < attachRes.LastSeq; i++ {
		ev := c2.waitEvent(t, 3*time.Second, func(_ ipc.EventEmittedParams) bool { return true })
		if ev.Type == "tool.started" && strings.Contains(string(ev.Payload), "mcp__demo__echo") {
			sawToolStarted = true
		}
		if ev.Type == "tool.completed" && strings.Contains(string(ev.Payload), "mcp__demo__echo") {
			sawToolCompleted = true
		}
		if strings.Contains(string(ev.Payload), vaultSecret) {
			t.Fatalf("vault secret leaked during session.attach replay: %s", string(ev.Payload))
		}
	}
	if !sawToolStarted || !sawToolCompleted {
		t.Fatalf("replay missing MCP tool events: started=%v completed=%v", sawToolStarted, sawToolCompleted)
	}

	db, err := sql.Open("sqlite", filepath.Join(dataDir, "vaskd.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	var leakedCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE payload_json LIKE ?`, "%"+vaultSecret+"%").Scan(&leakedCount); err != nil {
		t.Fatalf("query leaked secret: %v", err)
	}
	if leakedCount != 0 {
		t.Fatalf("found %d SQLite event rows containing raw vault secret!", leakedCount)
	}
}
