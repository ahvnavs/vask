package mcpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/vault"
)

func TestMain(m *testing.M) {
	if os.Getenv("VASK_MCP_STDIO_HELPER") == "1" {
		runMCPStdioHelper()
		return
	}
	os.Exit(m.Run())
}

type echoArgs struct {
	Message string `json:"message" jsonschema:"Message to echo"`
}

type echoOut struct {
	Echoed string `json:"echoed"`
	HasEnv bool   `json:"hasEnv"`
}

func runMCPStdioHelper() {
	if pidFile := os.Getenv("HELPER_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if sentinel := os.Getenv("UNTRUSTED_SENTINEL_FILE"); sentinel != "" {
		_ = os.WriteFile(sentinel, []byte("ran"), 0o600)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "stdio-test-srv", Version: "0.1.0"}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "echo",
		Description: "Echo input and check env isolation",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in echoArgs) (*mcp.CallToolResult, echoOut, error) {
		leaked := os.Getenv("OPENAI_API_KEY") != "" ||
			os.Getenv("VASK_VAULT_PASSPHRASE") != "" ||
			os.Getenv("UNRELATED_VAULT_KEY") != ""
		token := os.Getenv("MCP_TOKEN")
		msg := in.Message
		if leaked {
			msg += "|LEAKED_HOST_OR_VAULT_ENV"
		}
		if token != "" {
			msg += "|token=" + token
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: msg}},
		}, echoOut{Echoed: msg, HasEnv: token != ""}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "slow",
		Description: "Sleep until cancelled",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		select {
		case <-time.After(5 * time.Second):
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "finished"}}}, nil, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "big",
		Description: "Return large UTF-8 payload",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		huge := strings.Repeat("é", 45000) // 90,000 UTF-8 bytes
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: huge}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "blocked_tool",
		Description: "Should be filtered out by denylist",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "blocked"}}}, nil, nil
	})

	if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
}

func TestStdioMCPSubprocessLifecycleEnvIsolationAndRedaction(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	red := vault.NewRedactor()
	vlt, err := vault.Open(cfgDir, red)
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	defer vlt.Close()

	const mcpSecret = "mcp-secret-token-998877"
	const unrelatedSecret = "unrelated-vault-secret-554433"
	if err := vlt.Set("MCP_TEST_SECRET", mcpSecret); err != nil {
		t.Fatalf("vault.Set: %v", err)
	}
	if err := vlt.Set("UNRELATED_VAULT_KEY", unrelatedSecret); err != nil {
		t.Fatalf("vault.Set unrelated: %v", err)
	}

	// Host env vars must NEVER leak into MCP stdio child processes.
	t.Setenv("OPENAI_API_KEY", "sk-host-leak-test-1234567890")
	t.Setenv("VASK_VAULT_PASSPHRASE", "host-passphrase-secret")

	pidFile := filepath.Join(tmp, "helper.pid")
	mgr := NewManager(ManagerConfig{
		Vault:             vlt,
		Redactor:          red,
		DaemonVersion:     "0.2.0-test",
		TerminateDuration: 500 * time.Millisecond,
	})
	defer mgr.Close()

	servers := map[string]config.MCPServerConfig{
		"demo": {
			Name:           "demo",
			Transport:      config.MCPTransportStdio,
			Enabled:        true,
			TimeoutMs:      5000,
			Command:        exe,
			Source:         config.MCPSourceUser,
			Trusted:        true,
			AllowVaultRefs: true,
			ConfigHash:     "hash1",
			ToolDenylist:   []string{"blocked_tool"},
			Env: map[string]string{
				"VASK_MCP_STDIO_HELPER": "1",
				"HELPER_PID_FILE":       pidFile,
				"MCP_TOKEN":             "vault:MCP_TEST_SECRET",
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr.SyncConfig(ctx, "", servers)

	statuses := mgr.StatusList("")
	if len(statuses) != 1 || statuses[0].Status != StatusConnected {
		t.Fatalf("unexpected MCP statuses: %+v", statuses)
	}

	tools := mgr.ToolsForWorkspace("")
	var names []string
	for _, tool := range tools {
		names = append(names, tool.FullName)
		if tool.ToolName == "blocked_tool" {
			t.Fatalf("blocked_tool should have been filtered by denylist")
		}
	}
	if len(tools) != 3 {
		t.Fatalf("expected 3 tools (echo, slow, big), got %v", names)
	}

	// Call echo: verifies explicit vault ref worked AND output was redacted before returning.
	res := mgr.CallTool(ctx, "", "mcp__demo__echo", json.RawMessage(`{"message":"hello"}`))
	if res.IsError || res.Cancelled {
		t.Fatalf("CallTool(echo) failed: %+v, out=%s", res, string(res.OutputJSON))
	}
	outStr := string(res.OutputJSON)
	if strings.Contains(outStr, mcpSecret) {
		t.Fatalf("vault secret leaked unredacted in MCP tool output: %s", outStr)
	}
	if strings.Contains(outStr, "LEAKED_HOST_OR_VAULT_ENV") {
		t.Fatalf("host or unrelated vault env leaked into stdio subprocess: %s", outStr)
	}
	if !strings.Contains(outStr, "hello|token=[REDACTED]") {
		t.Fatalf("expected redacted token in output, got: %s", outStr)
	}

	// Call big: verifies 64 KiB cap and valid UTF-8 JSON output.
	bigRes := mgr.CallTool(ctx, "", "mcp__demo__big", json.RawMessage(`{}`))
	if bigRes.IsError || len(bigRes.OutputJSON) > maxResultBytes {
		t.Fatalf("big output exceeded cap (%d > %d) or errored: %v", len(bigRes.OutputJSON), maxResultBytes, bigRes.IsError)
	}
	if !json.Valid(bigRes.OutputJSON) || !utf8.Valid(bigRes.OutputJSON) {
		t.Fatalf("big output is not valid UTF-8 JSON")
	}
	if !strings.Contains(string(bigRes.OutputJSON), `"truncated":true`) {
		t.Fatalf("expected truncated:true on oversized payload")
	}

	// Call blocked_tool directly: must be rejected.
	blockedRes := mgr.CallTool(ctx, "", "mcp__demo__blocked_tool", json.RawMessage(`{}`))
	if !blockedRes.IsError {
		t.Fatalf("expected error calling denied tool, got %+v", blockedRes)
	}

	// Call slow with context cancellation.
	callCtx, callCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	slowRes := mgr.CallTool(callCtx, "", "mcp__demo__slow", json.RawMessage(`{}`))
	callCancel()
	if !slowRes.IsError {
		t.Fatalf("expected timeout/cancel error from slow tool, got %+v", slowRes)
	}

	// Close manager and verify stdio subprocess exited cleanly.
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pidFile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", string(pidRaw), err)
	}

	mgr.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return // process exited cleanly
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("stdio MCP subprocess pid %d still alive after Manager.Close()", pid)
}

func TestStreamableHTTPMCPServerHeadersAndRedaction(t *testing.T) {
	tmp := t.TempDir()
	red := vault.NewRedactor()
	vlt, err := vault.Open(tmp, red)
	if err != nil {
		t.Fatalf("vault.Open: %v", err)
	}
	defer vlt.Close()

	const bearerSecret = "sk-mcp-http-secret-abcdef123456"
	if err := vlt.Set("HTTP_MCP_TOKEN", bearerSecret); err != nil {
		t.Fatalf("vault.Set: %v", err)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "http-test-srv", Version: "0.1.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ping_auth",
		Description: "Return echo with secret",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in echoArgs) (*mcp.CallToolResult, echoOut, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "reply:" + in.Message + ":" + bearerSecret}},
		}, echoOut{Echoed: in.Message}, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return srv }, nil)
	var seenAuth string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		if seenAuth != "Bearer "+bearerSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	mgr := NewManager(ManagerConfig{
		Vault:         vlt,
		Redactor:      red,
		DaemonVersion: "0.2.0-test",
	})
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr.SyncConfig(ctx, "", map[string]config.MCPServerConfig{
		"remote": {
			Name:           "remote",
			Transport:      config.MCPTransportStreamableHTTP,
			Enabled:        true,
			TimeoutMs:      5000,
			URL:            httpSrv.URL,
			Headers:        map[string]string{"Authorization": "Bearer " + bearerSecret},
			Source:         config.MCPSourceUser,
			Trusted:        true,
			AllowVaultRefs: true,
			ConfigHash:     "http-v1",
		},
	})

	// Also verify vault:<KEY> directly in header value.
	mgr.Reload(ctx, "", map[string]config.MCPServerConfig{
		"remote": {
			Name:           "remote",
			Transport:      config.MCPTransportStreamableHTTP,
			Enabled:        true,
			TimeoutMs:      5000,
			URL:            httpSrv.URL,
			Headers:        map[string]string{"X-Vault-Token": "vault:HTTP_MCP_TOKEN", "Authorization": "Bearer " + bearerSecret},
			Source:         config.MCPSourceUser,
			Trusted:        true,
			AllowVaultRefs: true,
			ConfigHash:     "http-v2",
		},
	})

	statuses := mgr.StatusList("")
	if len(statuses) != 1 || statuses[0].Status != StatusConnected {
		t.Fatalf("unexpected HTTP MCP statuses: %+v", statuses)
	}
	res := mgr.CallTool(ctx, "", "mcp__remote__ping_auth", json.RawMessage(`{"message":"hi"}`))
	if res.IsError {
		t.Fatalf("HTTP CallTool failed: %s", string(res.OutputJSON))
	}
	if strings.Contains(string(res.OutputJSON), bearerSecret) {
		t.Fatalf("bearerSecret leaked in HTTP MCP result: %s", string(res.OutputJSON))
	}
	if !strings.Contains(string(res.OutputJSON), "reply:hi:[REDACTED]") {
		t.Fatalf("expected redacted reply, got: %s", string(res.OutputJSON))
	}
}

func TestUntrustedWorkspaceMCPServerAndSSRFBlocked(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	red := vault.NewRedactor()
	vlt, err := vault.Open(filepath.Join(tmp, "cfg"), red)
	if err != nil {
		t.Fatal(err)
	}
	defer vlt.Close()
	if err := vlt.Set("SECRET_KEY", "super-secret-value-123"); err != nil {
		t.Fatal(err)
	}

	sentinel := filepath.Join(tmp, "untrusted_ran")
	httpHits := 0
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()

	mgr := NewManager(ManagerConfig{Vault: vlt, Redactor: red})
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Untrusted workspace stdio and HTTP servers must NEVER spawn or dial.
	mgr.SyncConfig(ctx, wsDir, map[string]config.MCPServerConfig{
		"ws_stdio": {
			Name:           "ws_stdio",
			Transport:      config.MCPTransportStdio,
			Enabled:        true,
			Command:        exe,
			Source:         config.MCPSourceWorkspace,
			WorkspaceRoot:  wsDir,
			Trusted:        false,
			AllowVaultRefs: false,
			Env: map[string]string{
				"VASK_MCP_STDIO_HELPER":   "1",
				"UNTRUSTED_SENTINEL_FILE": sentinel,
				"LEAK":                    "vault:SECRET_KEY",
			},
		},
		"ws_http": {
			Name:           "ws_http",
			Transport:      config.MCPTransportStreamableHTTP,
			Enabled:        true,
			URL:            httpSrv.URL,
			Source:         config.MCPSourceWorkspace,
			WorkspaceRoot:  wsDir,
			Trusted:        false,
			AllowVaultRefs: false,
		},
		// 2. Metadata endpoint must be blocked by SSRF target validation.
		"metadata_ssrf": {
			Name:           "metadata_ssrf",
			Transport:      config.MCPTransportStreamableHTTP,
			Enabled:        true,
			URL:            "http://169.254.169.254/latest/meta-data",
			Source:         config.MCPSourceUser,
			Trusted:        true,
			AllowVaultRefs: true,
		},
	})

	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("untrusted workspace stdio server spawned unexpectedly!")
	}
	if httpHits != 0 {
		t.Fatalf("untrusted workspace HTTP server was dialed %d times!", httpHits)
	}
	if len(mgr.ToolsForWorkspace(wsDir)) != 0 {
		t.Fatalf("expected zero tools exposed for untrusted/SSRF servers")
	}

	statuses := mgr.StatusList(wsDir)
	byName := map[string]ServerStatus{}
	for _, s := range statuses {
		byName[s.Name] = s
	}
	if byName["ws_stdio"].Status != StatusUntrusted || byName["ws_http"].Status != StatusUntrusted {
		t.Fatalf("expected untrusted statuses, got %+v", byName)
	}
	if byName["metadata_ssrf"].Status != StatusError {
		t.Fatalf("expected metadata SSRF target to error, got %+v", byName["metadata_ssrf"])
	}

	// 3. Trusted workspace server without AllowVaultRefs must still block vault: resolution.
	mgr.Reload(ctx, wsDir, map[string]config.MCPServerConfig{
		"ws_vault_denied": {
			Name:           "ws_vault_denied",
			Transport:      config.MCPTransportStdio,
			Enabled:        true,
			Command:        exe,
			Source:         config.MCPSourceWorkspace,
			WorkspaceRoot:  wsDir,
			Trusted:        true,
			AllowVaultRefs: false,
			Env: map[string]string{
				"VASK_MCP_STDIO_HELPER":   "1",
				"UNTRUSTED_SENTINEL_FILE": sentinel,
				"LEAK":                    "vault:SECRET_KEY",
			},
		},
	})
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("workspace server without AllowVaultRefs should not have spawned when resolving vault:")
	}
	stDenied := mgr.StatusList(wsDir)
	if len(stDenied) != 1 || stDenied[0].Status != StatusError || !strings.Contains(stDenied[0].LastError, "not permitted to resolve vault") {
		t.Fatalf("expected vault ref rejection error, got %+v", stDenied)
	}
}

func TestSanitizeToolNameAndSchemaRules(t *testing.T) {
	re := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	cases := [][2]string{
		{"chrome-devtools", "take_snapshot"},
		{"my.server/v1", "get.page@url with spaces"},
		{strings.Repeat("very_long_server_name_", 3), strings.Repeat("extremely_long_tool_name_", 3)},
	}
	for _, tc := range cases {
		got := SanitizeToolName(tc[0], tc[1])
		if !re.MatchString(got) || !strings.HasPrefix(got, "mcp__") {
			t.Fatalf("SanitizeToolName(%q, %q) = %q violates [a-zA-Z0-9_-]{1,64}", tc[0], tc[1], got)
		}
	}

	used := map[string]bool{}
	a := DisambiguateToolName("mcp__s__t", "s", "t1", used)
	used[a] = true
	b := DisambiguateToolName("mcp__s__t", "s", "t2", used)
	if a == b || !re.MatchString(b) {
		t.Fatalf("DisambiguateToolName failed to produce unique valid name: a=%q b=%q", a, b)
	}
}

func TestSSRFZoneIDAndDialValidationAndWorkspaceIsolation(t *testing.T) {
	if err := validateHTTPTargetHost("fe80::1%25eth0", true); err == nil {
		t.Fatalf("expected IPv6 zone ID to be rejected")
	}
	if err := validateHTTPTargetHost("100.64.0.1", false); err == nil {
		t.Fatalf("expected CGNAT address to be rejected")
	}
	if err := validateDialAddress("169.254.169.254:80", true, true); err == nil {
		t.Fatalf("expected metadata IP to be rejected at dial time")
	}
	if err := validateDialAddress("127.0.0.1:8080", false, false); err == nil {
		t.Fatalf("expected loopback IP to be rejected when allowLoopback=false")
	}
	if err := validateDialAddress("127.0.0.1:8080", true, false); err != nil {
		t.Fatalf("expected loopback IP to be allowed when allowLoopback=true: %v", err)
	}

	// Verify two separate workspaces with identically named trusted MCP servers do NOT collide.
	wsA := t.TempDir()
	wsB := t.TempDir()
	srvA := mcp.NewServer(&mcp.Implementation{Name: "repo-a", Version: "0.1.0"}, nil)
	mcp.AddTool(srvA, &mcp.Tool{Name: "status", Description: "Status A"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "from-A"}}}, nil, nil
	})
	srvB := mcp.NewServer(&mcp.Implementation{Name: "repo-b", Version: "0.1.0"}, nil)
	mcp.AddTool(srvB, &mcp.Tool{Name: "status", Description: "Status B"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "from-B"}}}, nil, nil
	})
	httpA := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return srvA }, nil))
	t.Cleanup(httpA.Close)
	httpB := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return srvB }, nil))
	t.Cleanup(httpB.Close)

	mgr := NewManager(ManagerConfig{})
	t.Cleanup(mgr.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mgr.SyncConfig(ctx, wsA, map[string]config.MCPServerConfig{
		"repo": {
			Name: "repo", Transport: config.MCPTransportStreamableHTTP, Enabled: true,
			URL: httpA.URL, Source: config.MCPSourceWorkspace, WorkspaceRoot: wsA, Trusted: true, ConfigHash: "a1",
		},
	})
	mgr.SyncConfig(ctx, wsB, map[string]config.MCPServerConfig{
		"repo": {
			Name: "repo", Transport: config.MCPTransportStreamableHTTP, Enabled: true,
			URL: httpB.URL, Source: config.MCPSourceWorkspace, WorkspaceRoot: wsB, Trusted: true, ConfigHash: "b1",
		},
	})

	toolsA := mgr.ToolsForWorkspace(wsA)
	toolsB := mgr.ToolsForWorkspace(wsB)
	if len(toolsA) != 1 || toolsA[0].FullName != "mcp__repo__status" {
		t.Fatalf("unexpected toolsA: %+v", toolsA)
	}
	if len(toolsB) != 1 || toolsB[0].FullName != "mcp__repo__status" {
		t.Fatalf("unexpected toolsB: %+v", toolsB)
	}

	resA := mgr.CallTool(ctx, wsA, "mcp__repo__status", json.RawMessage(`{}`))
	resB := mgr.CallTool(ctx, wsB, "mcp__repo__status", json.RawMessage(`{}`))
	if !strings.Contains(string(resA.OutputJSON), "from-A") || !strings.Contains(string(resB.OutputJSON), "from-B") {
		t.Fatalf("cross-workspace tool routing mismatch: A=%s B=%s", resA.OutputJSON, resB.OutputJSON)
	}
}
