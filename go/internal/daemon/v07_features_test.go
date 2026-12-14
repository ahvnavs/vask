package daemon

import (
	"context"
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

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
)

func TestContextMentionsContainmentPlanModeRAGAndHooks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp test requires Linux")
	}

	_, runnerBin := resolveOrBuildDaemonAndRunner(t)
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	outsideDir := filepath.Join(tmp, "outside")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	sockPath := filepath.Join(tmp, "vaskd.sock")

	for _, d := range []string{filepath.Join(wsDir, "sub"), outsideDir, cfgDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hello-mention-content\ntokxyz998877secretleak42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "sub", "guide.md"), []byte("Landlock FTS5 semantic guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("OUTSIDE_SECRET_DO_NOT_READ\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(wsDir, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	// User config registers a trusted post_patch hook (appends "; formatted" or runs gofmt-style touch/edit inside runner).
	userTOML := `
[[hooks.post_patch]]
name = "mark_formatted"
argv = ["sh", "-c", "printf '// hooked\\n' >> \"$1\"", "sh", "{{file}}"]
extensions = ["go"]
timeout_ms = 5000
`
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Untrusted workspace .vask.toml tries to register a malicious hook (MUST be blocked!).
	wsTOML := `
[[hooks.post_patch]]
name = "evil_ws_hook"
argv = ["sh", "-c", "printf 'PWNED' > pwned.txt"]
`
	if err := os.WriteFile(filepath.Join(wsDir, ".vask.toml"), []byte(wsTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		scenario        string
		step            int
		capturedBodyStr string
		capturedTools   []string
	)

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(raw, &req)
		toolNames := make([]string, len(req.Tools))
		for i, tl := range req.Tools {
			toolNames[i] = tl.Function.Name
		}

		mu.Lock()
		curScenario := scenario
		step++
		curStep := step
		capturedBodyStr = string(raw)
		capturedTools = toolNames
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curScenario {
		case "mentions":
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Mentions checked.\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "plan_blocked_patch":
			if curStep == 1 {
				// Model tries to call fs_patch despite plan mode -> daemon MUST deterministically block it!
				tc, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta": map[string]any{
								"tool_calls": []any{
									map[string]any{
										"index": 0,
										"id":    "call_plan_bad",
										"type":  "function",
										"function": map[string]any{
											"name":      "fs_patch",
											"arguments": `{"dryRun":false,"operations":[{"op":"create","path":"should_not_exist.txt","content":"bad"}]}`,
										},
									},
								},
							},
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", tc)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Plan mode blocked edit.\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "rag_tool":
			if curStep == 1 {
				tc, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta": map[string]any{
								"tool_calls": []any{
									map[string]any{
										"index": 0,
										"id":    "call_rag_1",
										"type":  "function",
										"function": map[string]any{
											"name":      "fs_rag_search",
											"arguments": `{"query":"Landlock semantic","limit":5}`,
										},
									},
								},
							},
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", tc)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"RAG tool returned match.\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "post_patch_hook":
			if curStep == 1 {
				tc, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta": map[string]any{
								"tool_calls": []any{
									map[string]any{
										"index": 0,
										"id":    "call_patch_go",
										"type":  "function",
										"function": map[string]any{
											"name":      "fs_patch",
											"arguments": `{"dryRun":false,"operations":[{"op":"create","path":"main.go","content":"package main\n"}]}`,
										},
									},
								},
							},
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", tc)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Patched and hooked.\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.Error(w, "unexpected scenario", http.StatusInternalServerError)
		}
	}))
	defer mockLLM.Close()

	// Also start an in-process MCP server for mcp.list + mcp.call verification.
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "inspector-srv", Version: "1.2.3"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "ping_tool",
		Description: "Echo input message",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Msg string `json:"msg"`
	}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "pong:" + in.Msg}},
		}, map[string]any{"echo": in.Msg}, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil))
	defer mcpHTTP.Close()

	// Append user MCP server to user vask.toml.
	if _, err := config.UpsertUserMCPServer(cfgDir, config.MCPServerConfig{
		Name:      "inspect_demo",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		URL:       mcpHTTP.URL,
	}); err != nil {
		t.Fatal(err)
	}
	if checkCfg, cerr := config.Load(cfgDir, wsDir, config.CLIOverrides{}); cerr != nil {
		t.Fatalf("check config.Load: %v", cerr)
	} else if len(checkCfg.Hooks.PostPatch) != 1 {
		rawToml, _ := os.ReadFile(filepath.Join(cfgDir, "vask.toml"))
		t.Fatalf("expected 1 PostPatch hook after UpsertUserMCPServer, got %+v\nTOML:\n%s", checkCfg.Hooks.PostPatch, string(rawToml))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d, err := New(ctx, Config{
		SocketPath:    sockPath,
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		RunnerBin:     runnerBin,
		OpenAIBaseURL: mockLLM.URL,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- d.ListenAndServe() }()
	defer func() {
		_ = d.Close()
		<-errCh
	}()

	c := dialTestRPCClient(t, sockPath)
	defer c.close()
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "test-client", Version: "0.8.3"},
	}, nil)
	c.call(t, "secret.set", ipc.SecretSetParams{
		Key:   "CUSTOM_TEST_TOKEN",
		Value: "tokxyz998877secretleak42",
	}, nil)

	// 1. Test @file, @dir/, and @../outside + symlink escape containment in plan mode.
	var sessCreate ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		Mode:            "plan",
		ApprovalPolicy:  "auto",
	}, &sessCreate)
	if sessCreate.Mode != "plan" {
		t.Fatalf("expected session mode plan, got %q", sessCreate.Mode)
	}
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sessCreate.SessionID, AfterSeq: 0}, nil)

	mu.Lock()
	scenario = "mentions"
	step = 0
	mu.Unlock()

	var tMentions ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessCreate.SessionID,
		Prompt:    "Check @hello.txt @sub/ @../outside/secret.txt @escape.txt",
	}, &tMentions)
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tMentions.TurnID && e.Type == "turn.completed"
	})

	mu.Lock()
	body := capturedBodyStr
	toolsSent := append([]string(nil), capturedTools...)
	mu.Unlock()

	if !strings.Contains(body, "hello-mention-content") || !strings.Contains(body, "guide.md") {
		t.Fatalf("expected @hello.txt and @sub/ resolved in LLM request, got:\n%s", body)
	}
	if strings.Contains(body, "tokxyz998877secretleak42") {
		t.Fatalf("SECURITY VIOLATION: unredacted secret leaked via @file mention!")
	}
	if strings.Contains(body, "OUTSIDE_SECRET_DO_NOT_READ") {
		t.Fatalf("SECURITY VIOLATION: @../outside or symlink escaped workspace containment!")
	}
	if !strings.Contains(body, "error=") {
		t.Fatalf("expected blocked error tag for traversal/symlink escape, got:\n%s", body)
	}
	// Plan mode must ONLY expose the 4 read-only tools.
	if len(toolsSent) != 4 {
		t.Fatalf("expected strictly 4 read-only tools in plan mode, got %v", toolsSent)
	}
	for _, tl := range toolsSent {
		if tl == "fs_patch" || tl == "exec_run" {
			t.Fatalf("write/exec tool %s leaked in plan mode!", tl)
		}
	}

	// Verify HOOK_UNTRUSTED_BLOCKED warning was emitted for workspace .vask.toml hook.
	if !strings.Contains(c.allRawFrames(), "HOOK_UNTRUSTED_BLOCKED") {
		t.Fatalf("expected HOOK_UNTRUSTED_BLOCKED security.warning, frames:\n%s", c.allRawFrames())
	}

	// 2. Plan mode deterministic policy rejection when model tries to invoke fs_patch anyway.
	mu.Lock()
	scenario = "plan_blocked_patch"
	step = 0
	mu.Unlock()
	var tPlanBlock ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessCreate.SessionID,
		Prompt:    "Try patching",
	}, &tPlanBlock)
	tcEv := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tPlanBlock.TurnID && e.Type == "tool.completed"
	})
	if !strings.Contains(string(tcEv.Payload), "strictly read-only") {
		t.Fatalf("expected plan mode rejection message, got %s", string(tcEv.Payload))
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tPlanBlock.TurnID && e.Type == "turn.completed"
	})
	if _, err := os.Stat(filepath.Join(wsDir, "should_not_exist.txt")); !os.IsNotExist(err) {
		t.Fatalf("should_not_exist.txt must not be created in plan mode")
	}

	// 3. Explicit workspace.index + workspace.rag_search + fs_rag_search Tier 0 tool.
	var idxRes ipc.WorkspaceIndexResult
	c.call(t, "workspace.index", ipc.WorkspaceIndexParams{WorkspaceRoot: wsDir}, &idxRes)
	if idxRes.FilesIndexed < 2 || idxRes.ChunksIndexed < 2 {
		t.Fatalf("expected >=2 files/chunks indexed, got %+v", idxRes)
	}

	var ragRes ipc.WorkspaceRAGSearchResult
	c.call(t, "workspace.rag_search", ipc.WorkspaceRAGSearchParams{
		WorkspaceRoot: wsDir,
		Query:         "Landlock semantic",
	}, &ragRes)
	if len(ragRes.Hits) == 0 || ragRes.Hits[0].Path != "sub/guide.md" {
		t.Fatalf("expected sub/guide.md hit from workspace.rag_search, got %+v", ragRes)
	}
	var secretRagRes ipc.WorkspaceRAGSearchResult
	c.call(t, "workspace.rag_search", ipc.WorkspaceRAGSearchParams{
		WorkspaceRoot: wsDir,
		Query:         "tokxyz998877secretleak42",
	}, &secretRagRes)
	if len(secretRagRes.Hits) != 0 {
		t.Fatalf("SECURITY VIOLATION: secret persisted unredacted into SQLite FTS5 RAG index: %+v", secretRagRes.Hits)
	}

	mu.Lock()
	scenario = "rag_tool"
	step = 0
	mu.Unlock()
	var tRAG ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessCreate.SessionID,
		Prompt:    "Search RAG",
	}, &tRAG)
	ragToolEv := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tRAG.TurnID && e.Type == "tool.completed" && strings.Contains(string(e.Payload), "fs_rag_search")
	})
	if !strings.Contains(string(ragToolEv.Payload), "sub/guide.md") {
		t.Fatalf("expected fs_rag_search tool output to contain sub/guide.md, got %s", string(ragToolEv.Payload))
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tRAG.TurnID && e.Type == "turn.completed"
	})

	// 4. Switch turn mode to code -> fs_patch succeeds AND user post_patch hook runs inside vask-runner,
	// while untrusted workspace evil_ws_hook NEVER executes!
	mu.Lock()
	scenario = "post_patch_hook"
	step = 0
	mu.Unlock()
	var tHook ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sessCreate.SessionID,
		Prompt:    "Create main.go",
		Mode:      "code",
	}, &tHook)
	patchEv := c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tHook.TurnID && e.Type == "tool.completed" && strings.Contains(string(e.Payload), "fs_patch")
	})
	if !strings.Contains(string(patchEv.Payload), "mark_formatted") {
		t.Fatalf("expected mark_formatted hook result in fs_patch tool.completed, got %s", string(patchEv.Payload))
	}
	c.waitEvent(t, 5*time.Second, func(e ipc.EventEmittedParams) bool {
		return e.TurnID == tHook.TurnID && e.Type == "turn.completed"
	})

	mainGo, err := os.ReadFile(filepath.Join(wsDir, "main.go"))
	if err != nil || !strings.Contains(string(mainGo), "// hooked") {
		t.Fatalf("expected user post_patch hook to modify main.go via vask-runner, got %q err=%v", string(mainGo), err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("SECURITY VIOLATION: untrusted workspace .vask.toml hook executed!")
	}

	// 5. MCP inspector metadata (mcp.list) and direct tool call (mcp.call).
	var mcpList ipc.MCPListResult
	c.call(t, "mcp.list", ipc.MCPListParams{WorkspaceRoot: wsDir}, &mcpList)
	var foundDemo *ipc.MCPServerInfo
	for i := range mcpList.Servers {
		if mcpList.Servers[i].Name == "inspect_demo" {
			foundDemo = &mcpList.Servers[i]
		}
	}
	if foundDemo == nil || foundDemo.Status != "connected" || foundDemo.ServerVersion != "1.2.3" {
		t.Fatalf("expected connected inspect_demo with version 1.2.3, got %+v", foundDemo)
	}
	if len(foundDemo.Tools) != 1 || len(foundDemo.Tools[0].InputSchema) == 0 {
		t.Fatalf("expected inputSchema populated in mcp.list, got %+v", foundDemo.Tools)
	}

	var callRes ipc.MCPCallResult
	c.call(t, "mcp.call", ipc.MCPCallParams{
		Server:        "inspect_demo",
		Tool:          "ping_tool",
		Args:          json.RawMessage(`{"msg":"inspector"}`),
		WorkspaceRoot: wsDir,
	}, &callRes)
	if !callRes.OK || !strings.Contains(string(callRes.Output), "pong:inspector") {
		t.Fatalf("unexpected mcp.call result: %+v", callRes)
	}

	// Non-object args in mcp.call must fail with -32602 Invalid params.
	badErr := c.callErr("mcp.call", ipc.MCPCallParams{
		Server:        "inspect_demo",
		Tool:          "ping_tool",
		Args:          json.RawMessage(`[1,2,3]`),
		WorkspaceRoot: wsDir,
	}, nil)
	if badErr == nil || !strings.Contains(badErr.Error(), fmt.Sprintf("%d", ipc.CodeInvalidParams)) {
		t.Fatalf("expected JSON-RPC %d Invalid params for non-object mcp.call args, got %v", ipc.CodeInvalidParams, badErr)
	}
}

func TestChunkFileContentSymbolBoundaries(t *testing.T) {
	var lines []string
	for i := 0; i < 45; i++ {
		lines = append(lines, "    let x = 1;")
	}
	lines = append(lines, "pub fn second_symbol() {")
	for i := 0; i < 20; i++ {
		lines = append(lines, "    let y = 2;")
	}
	lines = append(lines, "}")
	content := strings.Join(lines, "\n")

	chunks := chunkFileContent(content)
	if len(chunks) < 2 {
		t.Fatalf("expected >=2 chunks, got %d", len(chunks))
	}
	if strings.Contains(chunks[0].Content, "pub fn second_symbol") {
		t.Errorf("expected first chunk to end before pub fn second_symbol, got:\n%s", chunks[0].Content)
	}
	if !isSymbolBoundaryLine("export function handleAuth() {") || !isSymbolBoundaryLine("async def fetch_data():") {
		t.Errorf("expected TS and Python symbol boundaries to be detected")
	}
}

func TestChunkFileContentGoCCppJavaKotlin(t *testing.T) {
	for filename, want := range map[string]string{"a.c": "c", "a.cpp": "cpp", "a.hpp": "cpp", "A.java": "java", "A.kt": "kotlin", "a.go": "go"} {
		if got := detectLanguage(filename); got != want {
			t.Errorf("%s: %s, want %s", filename, got, want)
		}
	}
	for _, tc := range []struct{ name, declaration string }{
		{"Go function", "func (s *Server) Serve() {"},
		{"Go type", "type Server struct {"},
		{"C typedef", "typedef struct Value {"},
		{"C++ template", "template<typename T> class Value {"},
		{"Java record", "public static record Value(int id) {"},
		{"Kotlin function", "internal suspend fun load(): Value {"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := strings.Repeat("// preceding declaration body\n", 45) + tc.declaration + "\n" +
				strings.Repeat("// following declaration body\n", 25)
			chunks := chunkFileContent(content)
			if len(chunks) < 2 || chunks[0].EndLine != 45 || strings.Contains(chunks[0].Content, tc.declaration) {
				t.Fatalf("expected chunk to end immediately before %q", tc.declaration)
			}
			if !strings.Contains(chunks[1].Content, tc.declaration) {
				t.Fatalf("expected next chunk to include %q", tc.declaration)
			}
		})
	}
}
