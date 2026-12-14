package main

import (
	"bufio"
	"bytes"
	"context"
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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/version"
)

func buildTestBinariesWithVersion(t *testing.T, ver, commit, buildDate string) (vaskBin, vaskdBin, runnerBin string) {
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

	binDir := t.TempDir()
	vaskBin = filepath.Join(binDir, "vask")
	vaskdBin = filepath.Join(binDir, "vaskd")

	ldflags := fmt.Sprintf(
		"-X github.com/vask-ai/vask/internal/version.Version=%s -X github.com/vask-ai/vask/internal/version.Commit=%s -X github.com/vask-ai/vask/internal/version.BuildDate=%s",
		ver, commit, buildDate,
	)

	for target, pkg := range map[string]string{
		vaskBin:  "./cmd/vask",
		vaskdBin: "./cmd/vaskd",
	} {
		cmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", target, pkg)
		cmd.Dir = goRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, string(out))
		}
	}
	return vaskBin, vaskdBin, runnerBin
}

func buildTestBinaries(t *testing.T) (vaskBin, vaskdBin, runnerBin string) {
	t.Helper()
	return buildTestBinariesWithVersion(t, version.Version, version.Commit, version.BuildDate)
}

func TestVaskCLIEndToEndHeadlessSessionsAndAuth(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}

	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)
	const vaultSecret = "AIzaSyCLIE2ESecret123456789"

	var (
		mu   sync.Mutex
		mode string
		step int
	)

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != vaultSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.ReadAll(r.Body)

		mu.Lock()
		curMode := mode
		step++
		curStep := step
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curMode {
		case "text_patch":
			if curStep == 1 {
				fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_patch_cli","name":"fs_patch","args":{"dryRun":false,"operations":[{"op":"create","path":"cli_note.txt","content":"created via vask -p\n"}]}},"thoughtSignature":"sig-cli-1"}]},"finishReason":"STOP"}]}`)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"Created cli_note.txt cleanly."}]},"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":12,"cachedContentTokenCount":0},"finishReason":"STOP"}]}`)
		case "ndjson":
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"NDJSON streaming "}]},"finishReason":""}]}`)
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"response ok."}]},"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":8,"cachedContentTokenCount":0},"finishReason":"STOP"}]}`)
		case "ask_approval":
			fmt.Fprintf(w, "data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_ask_1","name":"fs_patch","args":{"dryRun":false,"operations":[{"op":"create","path":"blocked.txt","content":"nope\n"}]}},"thoughtSignature":"sig-ask-1"}]},"finishReason":"STOP"}]}`)
		default:
			http.Error(w, "unexpected test mode", http.StatusInternalServerError)
		}
	}))
	defer mockLLM.Close()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "config")
	stateDir := filepath.Join(tmp, "state")

	baseEnv := append(os.Environ(),
		"XDG_STATE_HOME="+stateDir,
		"VASKD_BIN="+vaskdBin,
		"VASK_RUNNER_BIN="+runnerBin,
		"VASK_GEMINI_BASE_URL="+mockLLM.URL,
	)

	runVask := func(stdinData string, args ...string) (string, string, error) {
		cmd := exec.Command(vaskBin, args...)
		cmd.Dir = wsDir
		cmd.Env = baseEnv
		if stdinData != "" {
			cmd.Stdin = strings.NewReader(stdinData)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}

	// Ensure daemon stops on test cleanup.
	defer func() {
		_, _, _ = runVask("", "daemon", "stop", "--socket", sockPath)
	}()

	// 1. --version and --health.
	out, errOut, err := runVask("", "--version")
	if err != nil || !strings.Contains(out, "vask "+version.Version) {
		t.Fatalf("--version failed: err=%v out=%q errOut=%q", err, out, errOut)
	}
	out, errOut, err = runVask("", "--health")
	if err != nil || !strings.Contains(out, "ok vask="+version.Version) {
		t.Fatalf("--health failed: err=%v out=%q errOut=%q", err, out, errOut)
	}

	// 2. Start daemon explicitly with workspace/test paths, configure secret via stdin, and verify `vask auth status`.
	out, errOut, err = runVask("", "daemon", "start",
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
	)
	if err != nil {
		t.Fatalf("daemon start failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}

	out, errOut, err = runVask(vaultSecret+"\n", "auth", "set", "gemini", "--socket", sockPath)
	if err != nil {
		t.Fatalf("auth set failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "Stored GEMINI_API_KEY in vault.") {
		t.Fatalf("expected concise confirmation in stdout, got %q", out)
	}
	if strings.Contains(out, vaultSecret) || strings.Contains(errOut, vaultSecret) {
		t.Fatalf("auth set leaked secret to output!")
	}

	// Empty and whitespace-only secrets must be rejected with non-zero exit code.
	for _, badSecret := range []string{"", "   \t  \n"} {
		_, badErrOut, badErr := runVask(badSecret, "auth", "set", "gemini", "--socket", sockPath)
		if badErr == nil {
			t.Fatalf("expected auth set to reject empty/whitespace secret %q", badSecret)
		}
		if !strings.Contains(badErrOut, "empty") {
			t.Fatalf("expected clear empty-secret error, got %q", badErrOut)
		}
	}

	out, errOut, err = runVask("", "auth", "status", "--socket", sockPath)
	if err != nil {
		t.Fatalf("auth status failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "GEMINI_API_KEY") || strings.Contains(out, vaultSecret) {
		t.Fatalf("unexpected auth status output: %q", out)
	}

	// 3. Headless `-p` mode with `--output-format text` and `--approval auto`.
	mu.Lock()
	mode = "text_patch"
	step = 0
	mu.Unlock()

	out, errOut, err = runVask("",
		"--socket", sockPath,
		"--no-autostart",
		"--provider", "fast",
		"--model", "gemini-3.5-flash-lite",
		"--approval", "auto",
		"--with-mcp",
		"--tool-scope", "core_tools_first",
		"--output-format", "text",
		"-p", "Create cli_note.txt",
	)
	if err != nil {
		t.Fatalf("headless -p text failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "Created cli_note.txt cleanly.") {
		t.Fatalf("expected final text in stdout, got %q", out)
	}
	if !strings.Contains(errOut, "Waiting for gemini-3.5-flash-lite...") {
		t.Fatalf("expected immediate step.started status in stderr during -p text mode, got %q", errOut)
	}
	noteBytes, rerr := os.ReadFile(filepath.Join(wsDir, "cli_note.txt"))
	if rerr != nil || string(noteBytes) != "created via vask -p\n" {
		t.Fatalf("expected cli_note.txt created by real vask-runner, got %q err=%v", string(noteBytes), rerr)
	}

	// 4. `vask sessions` lists the created session in an aligned table.
	out, errOut, err = runVask("", "sessions", "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask sessions failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "ses_") || !strings.Contains(out, wsDir) {
		t.Fatalf("expected session table with ses_ and %s, got:\n%s", wsDir, out)
	}

	// Extract session ID from `vask sessions --json` for attach/ndjson test.
	jsonOut, errOut, err := runVask("", "sessions", "--socket", sockPath, "--no-autostart", "--json")
	if err != nil {
		t.Fatalf("vask sessions --json failed: %v\nstderr: %s", err, errOut)
	}
	var listRes ipc.SessionListResult
	if err := json.Unmarshal([]byte(jsonOut), &listRes); err != nil || len(listRes.Sessions) == 0 {
		t.Fatalf("parse sessions json failed: %v raw=%q", err, jsonOut)
	}
	sessID := listRes.Sessions[0].SessionID
	if candidates, stderr, err := runVask("", "--socket", sockPath, "completion", "--values", "sessions"); err != nil || !strings.Contains(candidates, sessID) || stderr != "" {
		t.Fatalf("session candidates %q %q %v", candidates, stderr, err)
	}

	// 5. Headless `-p` mode with `--output-format ndjson` on existing session.
	mu.Lock()
	mode = "ndjson"
	step = 0
	mu.Unlock()

	out, errOut, err = runVask("",
		"--socket", sockPath,
		"--no-autostart",
		"--session", sessID,
		"--output-format", "ndjson",
		"-p", "Say ok",
	)
	if err != nil {
		t.Fatalf("headless -p ndjson failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	var sawCompleted, sawStepStarted bool
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		var ev ipc.EventEmittedParams
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", scanner.Text(), err)
		}
		if ev.Type == "step.started" {
			sawStepStarted = true
		}
		if ev.Type == "turn.completed" {
			sawCompleted = true
		}
	}
	if !sawStepStarted {
		t.Fatalf("expected step.started in NDJSON stream, got:\n%s", out)
	}
	if !sawCompleted {
		t.Fatalf("expected turn.completed in NDJSON stream, got:\n%s", out)
	}

	// 6. Headless `-p` mode with `--approval ask` on non-TTY stdin must fail fast instead of hanging.
	mu.Lock()
	mode = "ask_approval"
	step = 0
	mu.Unlock()

	out, errOut, err = runVask("",
		"--socket", sockPath,
		"--no-autostart",
		"--provider", "fast",
		"--model", "gemini-3.5-flash-lite",
		"--approval", "ask",
		"-p", "Create blocked.txt",
	)
	if err == nil {
		t.Fatalf("expected non-zero exit when -p with --approval ask hits approval on non-TTY stdin; stdout=%q", out)
	}
	if !strings.Contains(errOut, "non-interactive -p mode") {
		t.Fatalf("expected clear non-interactive approval error message, got stderr=%q", errOut)
	}

	// 7. Verify `vask models`, `vask diff`, and `vask rewind`.
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2019393189}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ollamaSrv.Close()

	modelsWS := t.TempDir()
	if err := os.WriteFile(filepath.Join(modelsWS, ".vask.toml"), []byte(fmt.Sprintf("ollama_base_url = %q\n", ollamaSrv.URL)), 0o644); err != nil {
		t.Fatal(err)
	}
	modelsOut, errOut, err := runVask("", "models", "--socket", sockPath, "--no-autostart", "--workspace", modelsWS)
	if err != nil {
		t.Fatalf("vask models failed: %v\nstdout: %s\nstderr: %s", err, modelsOut, errOut)
	}
	if !strings.Contains(modelsOut, "llama3.2:latest") || !strings.Contains(modelsOut, "coding") {
		t.Fatalf("expected llama3.2:latest and coding profile in vask models output, got:\n%s", modelsOut)
	}

	diffOut, errOut, err := runVask("", "diff", sessID, "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask diff failed: %v\nstdout: %s\nstderr: %s", err, diffOut, errOut)
	}
	if !strings.Contains(diffOut, "+created via vask -p") {
		t.Fatalf("expected cli_note.txt diff output, got:\n%s", diffOut)
	}

	statOut, stderr, err := runVask("", "diff", sessID, "--stat", "--json", "--socket", sockPath, "--no-autostart")
	var stats diffStat
	if err != nil || json.Unmarshal([]byte(statOut), &stats) != nil || stats.Insertions == 0 || stats.Files[0].Path != "cli_note.txt" {
		t.Fatalf("diff --stat: %s %s %v", statOut, stderr, err)
	}
	// 7a. Verify `vask sessions export <id> --format json|md`.
	exportJSON, errOut, err := runVask("", "sessions", "export", sessID, "--format", "json", "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask sessions export --format json failed: %v\nstdout: %s\nstderr: %s", err, exportJSON, errOut)
	}
	var exportRes ipc.SessionExportResult
	if err := json.Unmarshal([]byte(exportJSON), &exportRes); err != nil {
		t.Fatalf("parse sessions export json failed: %v raw=%q", err, exportJSON)
	}
	if exportRes.Session.SessionID != sessID {
		t.Fatalf("expected export session %s, got %s", sessID, exportRes.Session.SessionID)
	}
	if len(exportRes.Events) == 0 {
		t.Fatalf("expected export to contain events, got none")
	}
	var sawPrompt, sawToolCall, sawAssistant bool
	for _, ev := range exportRes.Events {
		var payload map[string]any
		_ = json.Unmarshal(ev.Payload, &payload)
		switch ev.Type {
		case "op.accepted":
			if payload["prompt"] == "Create cli_note.txt" {
				sawPrompt = true
			}
		case "tool.proposed":
			if payload["tool"] == "fs_patch" {
				sawToolCall = true
			}
		case "assistant.message":
			if s, _ := payload["text"].(string); strings.Contains(s, "Created cli_note.txt cleanly.") {
				sawAssistant = true
			}
		}
	}
	if !sawPrompt || !sawToolCall || !sawAssistant {
		t.Fatalf("expected export events to include prompt=%v tool call=%v assistant=%v\nraw=%s", sawPrompt, sawToolCall, sawAssistant, exportJSON)
	}

	exportMD, errOut, err := runVask("", "sessions", "export", sessID, "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask sessions export (default md) failed: %v\nstdout: %s\nstderr: %s", err, exportMD, errOut)
	}
	for _, want := range []string{"# Session " + sessID, "### User", "Create cli_note.txt", "### Tool call: fs_patch", "### Assistant", "Created cli_note.txt cleanly."} {
		if !strings.Contains(exportMD, want) {
			t.Fatalf("expected markdown export to contain %q, got:\n%s", want, exportMD)
		}
	}

	// Export rejects an unknown session and an unknown format.
	if _, _, err := runVask("", "sessions", "export", "ses_does_not_exist", "--socket", sockPath, "--no-autostart"); err == nil {
		t.Fatalf("expected vask sessions export to fail for unknown session")
	}
	if _, badErrOut, err := runVask("", "sessions", "export", sessID, "--format", "yaml", "--socket", sockPath, "--no-autostart"); err == nil || !strings.Contains(badErrOut, "invalid --format") {
		t.Fatalf("expected invalid --format error, got err=%v stderr=%q", err, badErrOut)
	}
	if _, _, err := runVask("", "sessions", "export", "--socket", sockPath, "--no-autostart"); err == nil {
		t.Fatalf("expected vask sessions export to fail without a session id")
	}

	for _, file := range []string{"", "../cli_note.txt", "/tmp/outside", ".git/config"} {
		if _, _, err := runVask("", "rewind", sessID, "--file", file, "--turns", "2", "--socket", sockPath, "--no-autostart"); err == nil {
			t.Fatalf("accepted file %q", file)
		}
	}
	rewindOut, errOut, err := runVask("", "rewind", sessID, "--file", "cli_note.txt", "--turns", "2", "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask rewind failed: %v\nstdout: %s\nstderr: %s", err, rewindOut, errOut)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "cli_note.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected cli_note.txt deleted after vask rewind, stat err=%v", statErr)
	}

	// 7b. Verify `vask mcp list`, `vask mcp test` (blocked while untrusted), `vask mcp trust`, `vask mcp reload`, `vask mcp untrust`.
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "cli-mcp", Version: "0.1.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "hello",
		Description: "Say hello",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "hi"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil))
	t.Cleanup(mcpHTTP.Close)

	mcpWS := t.TempDir()
	if err := os.WriteFile(filepath.Join(mcpWS, ".vask.toml"), []byte(fmt.Sprintf(`
[[mcp_servers]]
name = "cli_http"
transport = "streamable_http"
url = %q
`, mcpHTTP.URL)), 0o644); err != nil {
		t.Fatal(err)
	}

	mcpListOut, mcpListErr, err := runVask("", "mcp", "list", "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", mcpWS)
	if err != nil {
		t.Fatalf("vask mcp list failed: %v\nstdout: %s\nstderr: %s", err, mcpListOut, mcpListErr)
	}
	if !strings.Contains(mcpListOut, "cli_http") || !strings.Contains(mcpListOut, "untrusted") {
		t.Fatalf("expected untrusted cli_http in vask mcp list, got:\n%s", mcpListOut)
	}

	// `vask mcp test` must fail while untrusted.
	if _, _, err := runVask("", "mcp", "test", "cli_http", "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", mcpWS); err == nil {
		t.Fatalf("expected vask mcp test to fail for untrusted workspace server")
	}

	// Trust, reload, and test.
	trustOut, trustErr, err := runVask("", "mcp", "trust", "cli_http", "--socket", sockPath, "--config-dir", cfgDir, "--workspace", mcpWS)
	if err != nil {
		t.Fatalf("vask mcp trust failed: %v\nstdout: %s\nstderr: %s", err, trustOut, trustErr)
	}
	reloadOut, reloadErr, err := runVask("", "mcp", "reload", "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", mcpWS)
	if err != nil {
		t.Fatalf("vask mcp reload failed: %v\nstdout: %s\nstderr: %s", err, reloadOut, reloadErr)
	}
	if !strings.Contains(reloadOut, "connected") {
		t.Fatalf("expected connected cli_http after reload, got:\n%s", reloadOut)
	}
	testOut, testErr, err := runVask("", "mcp", "test", "cli_http", "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", mcpWS)
	if err != nil {
		t.Fatalf("vask mcp test failed: %v\nstdout: %s\nstderr: %s", err, testOut, testErr)
	}
	if !strings.Contains(testOut, "mcp__cli_http__hello") || !strings.Contains(testOut, "T1") {
		t.Fatalf("expected discovered tool mcp__cli_http__hello in vask mcp test, got:\n%s", testOut)
	}
	if untrustOut, untrustErr, err := runVask("", "mcp", "untrust", "cli_http", "--socket", sockPath, "--config-dir", cfgDir, "--workspace", mcpWS); err != nil {
		t.Fatalf("vask mcp untrust failed: %v\nstdout: %s\nstderr: %s", err, untrustOut, untrustErr)
	}

	// 8. Stop daemon cleanly via `vask daemon stop`.
	out, errOut, err = runVask("", "daemon", "stop", "--socket", sockPath)
	if err != nil || !strings.Contains(out, "vaskd stopped") {
		t.Fatalf("daemon stop failed: err=%v out=%q errOut=%q", err, out, errOut)
	}
}

func TestVaskCLIAcpAndWebEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}
	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)

	var (
		llmMu   sync.Mutex
		turnNum int
		stepNum int
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)

		llmMu.Lock()
		stepNum++
		curStep := stepNum
		curTurn := turnNum
		llmMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if curTurn <= 1 {
			if curStep == 1 {
				tc, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta": map[string]any{
								"tool_calls": []any{
									map[string]any{
										"index": 0,
										"id":    "call_acp_patch",
										"type":  "function",
										"function": map[string]any{
											"name":      "fs_patch",
											"arguments": `{"dryRun":false,"operations":[{"op":"create","path":"acp_note.txt","content":"created via vask acp\n"}]}`,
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
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ACP patch complete.\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}

		// Turn 2: stream a chunk and wait for cancellation.
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"waiting...\"},\"finish_reason\":null}]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer mockLLM.Close()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "cfg")
	stateDir := filepath.Join(tmp, "state")

	baseEnv := append(os.Environ(),
		"VASKD_BIN="+vaskdBin,
		"XDG_STATE_HOME="+stateDir,
	)

	// 1. `vask web` auto-starts vaskd with localhost Web UI and prints login URL & tokenPath.
	webCmd := exec.Command(vaskBin, "web",
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
		"--openai-base-url", mockLLM.URL,
		"--addr", "127.0.0.1:0",
		"--json",
	)
	webCmd.Dir = wsDir
	webCmd.Env = baseEnv
	webOut, err := webCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("vask web failed: %v\n%s", err, string(webOut))
	}
	var webRes struct {
		Enabled   bool   `json:"enabled"`
		Addr      string `json:"addr"`
		URL       string `json:"url"`
		LoginURL  string `json:"loginUrl"`
		TokenPath string `json:"tokenPath"`
	}
	if err := json.Unmarshal(webOut, &webRes); err != nil || !webRes.Enabled || webRes.URL == "" || webRes.LoginURL == "" {
		t.Fatalf("unexpected vask web JSON: err=%v raw=%s", err, string(webOut))
	}
	defer func() {
		stopCmd := exec.Command(vaskBin, "daemon", "stop", "--socket", sockPath)
		stopCmd.Env = baseEnv
		_ = stopCmd.Run()
	}()

	tokBytes, err := os.ReadFile(webRes.TokenPath)
	if err != nil {
		t.Fatalf("read web token: %v", err)
	}
	tok := strings.TrimSpace(string(tokBytes))
	statusReq, _ := http.NewRequest(http.MethodGet, strings.TrimRight(webRes.URL, "/")+"/api/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+tok)
	statusResp, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/status = %d, want 200", statusResp.StatusCode)
	}

	// 2. Spawn `vask acp` over stdio and run initialize -> session/new -> session/prompt -> permission -> session/cancel.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	acpCmd := exec.CommandContext(ctx, vaskBin, "acp",
		"--socket", sockPath,
		"--no-autostart",
		"--provider", "coding",
		"--model", "mock-model",
		"--approval", "ask",
	)
	acpCmd.Dir = wsDir
	acpCmd.Env = baseEnv

	stdinPipe, err := acpCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := acpCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf bytes.Buffer
	acpCmd.Stderr = &stderrBuf
	if err := acpCmd.Start(); err != nil {
		t.Fatalf("start vask acp: %v", err)
	}

	writer := ipc.NewNDJSONWriter(stdinPipe)
	reader := ipc.NewNDJSONReader(stdoutPipe)

	readUntil := func(wantID int64) (*ipc.Frame, []*ipc.Frame) {
		var notifs []*ipc.Frame
		for {
			f, kind, rerr := reader.ReadFrame()
			if rerr != nil {
				t.Fatalf("acp ReadFrame: %v (stderr=%s)", rerr, stderrBuf.String())
			}
			if kind == ipc.FrameNotification {
				notifs = append(notifs, f)
				continue
			}
			if kind == ipc.FrameRequest && f.Method == "session/request_permission" {
				resp, _ := ipc.NewResponse(f.ID, map[string]any{
					"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"},
				})
				if werr := writer.WriteFrame(resp); werr != nil {
					t.Fatal(werr)
				}
				continue
			}
			if id, ok := f.ID.Int64(); ok && id == wantID {
				return f, notifs
			}
		}
	}

	req, _ := ipc.NewRequest(ipc.IntID(1), "initialize", map[string]any{"protocolVersion": 1})
	_ = writer.WriteFrame(req)
	if r1, _ := readUntil(1); r1.Error != nil {
		t.Fatalf("acp initialize failed: %+v", r1.Error)
	}

	req, _ = ipc.NewRequest(ipc.IntID(2), "session/new", map[string]any{"cwd": wsDir})
	_ = writer.WriteFrame(req)
	r2, _ := readUntil(2)
	if r2.Error != nil {
		t.Fatalf("acp session/new failed: %+v", r2.Error)
	}
	var sessOut struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(r2.Result, &sessOut)
	if sessOut.SessionID == "" {
		t.Fatalf("empty sessionId from acp session/new: %s", string(r2.Result))
	}

	llmMu.Lock()
	turnNum = 1
	llmMu.Unlock()

	req, _ = ipc.NewRequest(ipc.IntID(3), "session/prompt", map[string]any{
		"sessionId": sessOut.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "Create acp_note.txt"}},
	})
	_ = writer.WriteFrame(req)
	r3, notifs3 := readUntil(3)
	if r3.Error != nil || !strings.Contains(string(r3.Result), "end_turn") {
		t.Fatalf("acp session/prompt failed: resp=%+v", r3)
	}
	var sawUpdate bool
	for _, n := range notifs3 {
		if n.Method == "session/update" && strings.Contains(string(n.Params), "ACP patch complete.") {
			sawUpdate = true
		}
	}
	if !sawUpdate {
		t.Fatalf("expected streamed session/update with final message, got %d notifs", len(notifs3))
	}
	if data, err := os.ReadFile(filepath.Join(wsDir, "acp_note.txt")); err != nil || string(data) != "created via vask acp\n" {
		t.Fatalf("expected acp_note.txt created by vask-runner, got %q err=%v", string(data), err)
	}

	// Second turn cancelled via session/cancel.
	llmMu.Lock()
	turnNum = 2
	llmMu.Unlock()
	req, _ = ipc.NewRequest(ipc.IntID(4), "session/prompt", map[string]any{
		"sessionId": sessOut.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "Wait"}},
	})
	_ = writer.WriteFrame(req)
	// Wait until first agent_message_chunk arrives before sending session/cancel.
	for {
		f, kind, rerr := reader.ReadFrame()
		if rerr != nil {
			t.Fatalf("ReadFrame waiting for chunk: %v", rerr)
		}
		if kind == ipc.FrameNotification && strings.Contains(string(f.Params), "waiting...") {
			break
		}
	}
	cNotif, _ := ipc.NewNotification("session/cancel", map[string]any{"sessionId": sessOut.SessionID})
	_ = writer.WriteFrame(cNotif)
	r4, _ := readUntil(4)
	if r4.Error != nil || !strings.Contains(string(r4.Result), "cancelled") {
		t.Fatalf("expected cancelled stopReason on session/cancel, got %+v", r4)
	}

	_ = stdinPipe.Close()
	if err := acpCmd.Wait(); err != nil {
		t.Fatalf("vask acp exited with error: %v\nstderr=%s", err, stderrBuf.String())
	}
}

func TestVaskCLIAgentsAndScheduleSubcommands(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS E2E test requires Linux")
	}

	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "cfg")

	daemonCmd := exec.Command(vaskdBin,
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start vaskd: %v", err)
	}
	defer func() {
		_, _ = exec.Command(vaskBin, "--socket", sockPath, "daemon", "stop").CombinedOutput()
		_ = daemonCmd.Wait()
	}()

	runCLI := func(args ...string) string {
		t.Helper()
		full := append([]string{"--socket", sockPath, "--no-autostart"}, args...)
		cmd := exec.Command(vaskBin, full...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("vask %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	// Wait for daemon readiness.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cmd := exec.Command(vaskBin, "--socket", sockPath, "--no-autostart", "daemon", "status")
		if err := cmd.Run(); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	outAgents := runCLI("agents", "--json")
	if !strings.Contains(outAgents, `"subagents"`) {
		t.Fatalf("unexpected vask agents --json output: %s", outAgents)
	}

	outAdd := runCLI("schedule", "add",
		"--name", "cli-check",
		"--cron", "@hourly",
		"--workspace", wsDir,
		"--prompt", "Summarize repo",
		"--approval", "ask",
		"--json",
	)
	var createRes ipc.ScheduleCreateResult
	if err := json.Unmarshal([]byte(outAdd), &createRes); err != nil || createRes.Schedule.ID == "" {
		t.Fatalf("decode schedule add: %v\n%s", err, outAdd)
	}

	outList := runCLI("schedule", "list")
	if !strings.Contains(outList, "cli-check") || !strings.Contains(outList, "@hourly") {
		t.Fatalf("unexpected vask schedule list output: %s", outList)
	}

	outDisable := runCLI("schedule", "disable", createRes.Schedule.ID)
	if !strings.Contains(outDisable, "enabled=false") {
		t.Fatalf("unexpected schedule disable output: %s", outDisable)
	}
	outEnable := runCLI("schedule", "enable", createRes.Schedule.ID)
	if !strings.Contains(outEnable, "enabled=true") {
		t.Fatalf("unexpected schedule enable output: %s", outEnable)
	}
	outDel := runCLI("schedule", "delete", createRes.Schedule.ID)
	if !strings.Contains(outDel, "Deleted schedule") {
		t.Fatalf("unexpected schedule delete output: %s", outDel)
	}
}

func TestVaskCLIWinBridgeStatusAndInstall(t *testing.T) {
	vaskBin, _, _ := buildTestBinaries(t)

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	targetDir := filepath.Join(tmp, "win_localappdata", "vask")
	srcExe := filepath.Join(tmp, "vask-win-bridge.exe")
	const dummyExeBytes = "MZ-test-win-bridge-binary"
	if err := os.WriteFile(srcExe, []byte(dummyExeBytes), 0o755); err != nil {
		t.Fatalf("write dummy exe: %v", err)
	}

	// Simulate WSL2 environment via WSL_DISTRO_NAME and check `win-bridge status --json`.
	statusCmd := exec.Command(vaskBin,
		"--config-dir", cfgDir,
		"win-bridge", "status",
		"--source", srcExe,
		"--target-dir", targetDir,
		"--json",
	)
	statusCmd.Env = append(os.Environ(), "WSL_DISTRO_NAME=Ubuntu-24.04")
	statusOut, err := statusCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("vask win-bridge status failed: %v\n%s", err, string(statusOut))
	}
	var st winBridgeStatusInfo
	if err := json.Unmarshal(statusOut, &st); err != nil {
		t.Fatalf("decode status json: %v\n%s", err, string(statusOut))
	}
	if !st.WSLDetected || st.WSLDistro != "Ubuntu-24.04" || !st.SourceFound || st.Installed || st.MCPRegistered {
		t.Fatalf("unexpected pre-install status: %+v", st)
	}

	// Install binary into targetDir and register win_bridge in vask.toml.
	installCmd := exec.Command(vaskBin,
		"--config-dir", cfgDir,
		"win-bridge", "install",
		"--source", srcExe,
		"--target-dir", targetDir,
		"--allow-processes", "notepad.exe,calc.exe",
		"--json",
	)
	installCmd.Env = append(os.Environ(), "WSL_DISTRO_NAME=Ubuntu-24.04")
	installOut, err := installCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("vask win-bridge install failed: %v\n%s", err, string(installOut))
	}
	var inst map[string]any
	if err := json.Unmarshal(installOut, &inst); err != nil {
		t.Fatalf("decode install json: %v\n%s", err, string(installOut))
	}
	if inst["installed"] != true || inst["mcpServer"] != "win_bridge" {
		t.Fatalf("unexpected install result: %+v", inst)
	}
	winPath, _ := inst["windowsPath"].(string)
	if !strings.HasSuffix(winPath, `vask\vask-win-bridge.exe`) {
		t.Fatalf("expected Windows backslash suffix in windowsPath, got %q", winPath)
	}

	destExe := filepath.Join(targetDir, "vask-win-bridge.exe")
	gotBytes, err := os.ReadFile(destExe)
	if err != nil || string(gotBytes) != dummyExeBytes {
		t.Fatalf("installed exe mismatch: err=%v content=%q", err, string(gotBytes))
	}

	// Verify status after install sees both installed binary and registered MCP server.
	statusCmd2 := exec.Command(vaskBin,
		"--config-dir", cfgDir,
		"win-bridge", "status",
		"--source", srcExe,
		"--target-dir", targetDir,
		"--json",
	)
	statusCmd2.Env = append(os.Environ(), "WSL_DISTRO_NAME=Ubuntu-24.04")
	statusOut2, err := statusCmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("vask win-bridge status after install failed: %v\n%s", err, string(statusOut2))
	}
	var st2 winBridgeStatusInfo
	if err := json.Unmarshal(statusOut2, &st2); err != nil {
		t.Fatalf("decode post-install status json: %v\n%s", err, string(statusOut2))
	}
	if !st2.Installed || !st2.MCPRegistered || !st2.MCPEnabled || st2.MCPCommand != destExe {
		t.Fatalf("unexpected post-install status: %+v", st2)
	}
	if len(st2.MCPArgs) != 2 || st2.MCPArgs[0] != "--allow-processes" || st2.MCPArgs[1] != "notepad.exe,calc.exe" {
		t.Fatalf("unexpected MCPArgs: %+v", st2.MCPArgs)
	}

	// Verify `--force` works when WSL env vars are cleared on non-WSL hosts.
	if isWSL, _, _ := detectWSL2(); !isWSL {
		noForceCmd := exec.Command(vaskBin,
			"--config-dir", cfgDir,
			"win-bridge", "install",
			"--source", srcExe,
			"--target-dir", targetDir,
		)
		if out, err := noForceCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected win-bridge install without WSL2 or --force to fail, got: %s", string(out))
		}
		forceCmd := exec.Command(vaskBin,
			"--config-dir", cfgDir,
			"win-bridge", "install",
			"--source", srcExe,
			"--target-dir", targetDir,
			"--force",
			"--json",
		)
		if out, err := forceCmd.CombinedOutput(); err != nil {
			t.Fatalf("expected win-bridge install --force to succeed, got %v\n%s", err, string(out))
		}
	}
}

func TestWinBridgePathHelpers(t *testing.T) {
	if got := winPathToWSL(`C:\Users\alice\AppData\Local\vask`); got != "/mnt/c/Users/alice/AppData/Local/vask" {
		t.Fatalf("winPathToWSL = %q", got)
	}
	if got := winPathToWSL(`d:/Work/Repo`); got != "/mnt/d/Work/Repo" {
		t.Fatalf("winPathToWSL forward slash = %q", got)
	}
	if got := wslPathToWindows("/mnt/c/Users/alice/AppData/Local/vask"); got != `C:\Users\alice\AppData\Local\vask` {
		t.Fatalf("wslPathToWindows = %q", got)
	}
	if got := wslPathToWindows("/mnt/c"); got != `C:\` {
		t.Fatalf("wslPathToWindows drive root = %q", got)
	}
	if got := wslPathToWindows("/tmp/local"); got != "/tmp/local" {
		t.Fatalf("wslPathToWindows non-mnt = %q", got)
	}
}

func TestVaskDoctorCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}

	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)

	// Mock Ollama tags + ps endpoint returning llama3.2:latest (3.2B, size_vram=0).
	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2019393189,"details":{"parameter_size":"3.2B"}}]}`)
		case "/api/ps":
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest","size":2567826307,"size_vram":0,"details":{"parameter_size":"3.2B"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockOllama.Close()

	// Mock Streamable HTTP MCP server so doctor reports a connected MCP server.
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "doc-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "ping", Description: "Ping"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil))
	defer mcpHTTP.Close()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")

	userTOML := fmt.Sprintf(`
[mcp.servers.demo_mcp]
transport = "streamable_http"
enabled = true
url = %q
`, mcpHTTP.URL)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"XDG_STATE_HOME="+stateDir,
		"VASKD_BIN="+vaskdBin,
		"VASK_RUNNER_BIN="+runnerBin,
		"VASK_OLLAMA_BASE_URL="+mockOllama.URL,
	)
	runVask := func(args ...string) (string, error) {
		cmd := exec.Command(vaskBin, args...)
		cmd.Dir = wsDir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	startOut, err := runVask("daemon", "start", "--socket", sockPath, "--data-dir", dataDir, "--config-dir", cfgDir, "--runner-bin", runnerBin)
	if err != nil {
		t.Fatalf("daemon start failed: %v\n%s", err, startOut)
	}
	defer func() {
		_, _ = runVask("daemon", "stop", "--socket", sockPath)
	}()

	textOut, err := runVask("doctor", "--socket", sockPath, "--config-dir", cfgDir, "--runner-bin", runnerBin)
	if err != nil {
		t.Fatalf("vask doctor failed: %v\n%s", err, textOut)
	}
	for _, want := range []string{
		"vaskd:",
		"running",
		"vask-runner: ok",
		"landlockAbi=",
		"llama3.2:latest",
		"reachable",
		"CPU-only",
		"demo_mcp: status=connected tools=1",
		"qwen2.5-coder:7b",
		"vask init",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("vask doctor output missing %q:\n%s", want, textOut)
		}
	}

	jsonOut, err := runVask("doctor", "--socket", sockPath, "--config-dir", cfgDir, "--runner-bin", runnerBin, "--json")
	if err != nil {
		t.Fatalf("vask doctor --json failed: %v\n%s", err, jsonOut)
	}
	var rep doctorReport
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("decode doctor json: %v\n%s", err, jsonOut)
	}
	if !rep.Daemon.Running || !rep.Runner.OK || !rep.Provider.OllamaReachable || !rep.Provider.SmallLocalModel || !rep.Provider.CPUOnly {
		t.Fatalf("unexpected doctor JSON report: %+v", rep)
	}
	if len(rep.MCP.Servers) != 1 || rep.MCP.Servers[0].Name != "demo_mcp" || rep.MCP.Servers[0].ToolCount != 1 {
		t.Fatalf("unexpected doctor MCP report: %+v", rep.MCP)
	}
}

func TestVersionLdflagsAndDoctorConsistency(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS test requires Linux")
	}
	const wantVer = "0.9.0"
	const wantCommit = "v0.9.0-rc1-gdeadbeef"
	const wantDate = "2026-12-09T12:00:00Z"

	vaskBin, vaskdBin, runnerBin := buildTestBinariesWithVersion(t, wantVer, wantCommit, wantDate)

	vaskVerOut, err := exec.Command(vaskBin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("vask --version failed: %v\n%s", err, string(vaskVerOut))
	}
	for _, tok := range []string{"vask " + wantVer, "commit=" + wantCommit, "built=" + wantDate, "ipc=1.0"} {
		if !strings.Contains(string(vaskVerOut), tok) {
			t.Fatalf("vask --version missing %q: %s", tok, string(vaskVerOut))
		}
	}

	vaskdVerOut, err := exec.Command(vaskdBin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("vaskd --version failed: %v\n%s", err, string(vaskdVerOut))
	}
	for _, tok := range []string{"vaskd " + wantVer, "commit=" + wantCommit, "built=" + wantDate, "ipc=1.0"} {
		if !strings.Contains(string(vaskdVerOut), tok) {
			t.Fatalf("vaskd --version missing %q: %s", tok, string(vaskdVerOut))
		}
	}

	runnerHealthOut, err := exec.Command(runnerBin, "--health").CombinedOutput()
	if err != nil {
		t.Fatalf("vask-runner --health failed: %v\n%s", err, string(runnerHealthOut))
	}
	if !strings.Contains(string(runnerHealthOut), "ok vask-runner=") || !strings.Contains(string(runnerHealthOut), "commit=") {
		t.Fatalf("unexpected vask-runner --health output: %s", string(runnerHealthOut))
	}

	tmp := t.TempDir()
	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "cfg")
	stateDir := filepath.Join(tmp, "state")
	env := append(os.Environ(),
		"XDG_STATE_HOME="+stateDir,
		"VASKD_BIN="+vaskdBin,
		"VASK_RUNNER_BIN="+runnerBin,
	)

	startCmd := exec.Command(vaskBin, "daemon", "start", "--socket", sockPath, "--data-dir", dataDir, "--config-dir", cfgDir, "--runner-bin", runnerBin)
	startCmd.Env = env
	if out, err := startCmd.CombinedOutput(); err != nil {
		t.Fatalf("daemon start: %v\n%s", err, string(out))
	}
	defer func() {
		stopCmd := exec.Command(vaskBin, "daemon", "stop", "--socket", sockPath)
		stopCmd.Env = env
		_ = stopCmd.Run()
	}()

	docCmd := exec.Command(vaskBin, "doctor", "--socket", sockPath, "--config-dir", cfgDir, "--runner-bin", runnerBin, "--json")
	docCmd.Env = env
	docOut, err := docCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("vask doctor --json failed: %v\n%s", err, string(docOut))
	}
	var rep doctorReport
	if err := json.Unmarshal(docOut, &rep); err != nil {
		t.Fatalf("decode doctor json: %v\n%s", err, string(docOut))
	}
	if rep.Client.Version != wantVer || rep.Client.Commit != wantCommit {
		t.Fatalf("doctor client version mismatch: %+v", rep.Client)
	}
	if !rep.Daemon.Running || rep.Daemon.Version != wantVer || rep.Daemon.Commit != wantCommit {
		t.Fatalf("doctor daemon version mismatch: %+v", rep.Daemon)
	}
	if !rep.Runner.OK || rep.Runner.Version == "" || rep.Runner.Commit == "" {
		t.Fatalf("doctor runner version mismatch: %+v", rep.Runner)
	}
}

func TestVaskInitAndBenchEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS test requires Linux")
	}
	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)

	const groqSecret = "gsk_test_init_secret_12345"
	var (
		mu              sync.Mutex
		baselineSamples int
	)
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+groqSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(raw, &req)

		w.Header().Set("Content-Type", "text/event-stream")
		lastUser := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
		}

		if strings.Contains(lastUser, "fs_list") {
			// Check 2 of vask bench: tool call on step 1, final reply on step 2.
			hasToolResult := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "tool"
			if !hasToolResult {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_bench_1\",\"type\":\"function\",\"function\":{\"name\":\"fs_list\",\"arguments\":\"{\\\"path\\\":\\\".\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Found workspace entries.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":10}}}\n\ndata: [DONE]\n\n")
			return
		}

		if strings.HasPrefix(lastUser, "Reply with exactly: OK") {
			if lastUser != "Reply with exactly: OK" || len(req.Messages) != 1 || len(req.Tools) != 0 {
				t.Errorf("benchmark baseline included extra context or tools: %s", raw)
				http.Error(w, "unexpected benchmark context", http.StatusBadRequest)
				return
			}
			mu.Lock()
			baselineSamples++
			mu.Unlock()
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n")
	}))
	defer mockOpenAI.Close()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "vaskd.sock")

	env := append(os.Environ(),
		"XDG_STATE_HOME="+stateDir,
		"VASKD_BIN="+vaskdBin,
		"VASK_RUNNER_BIN="+runnerBin,
	)

	runVask := func(stdinData string, args ...string) (string, string, error) {
		cmd := exec.Command(vaskBin, args...)
		cmd.Dir = wsDir
		cmd.Env = env
		if stdinData != "" {
			cmd.Stdin = strings.NewReader(stdinData)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}
	defer func() {
		_, _, _ = runVask("", "daemon", "stop", "--socket", sockPath)
	}()

	// 1. Non-interactive `vask init` with groq preset, piped API key, mock base URL, and live TTFT health check.
	out, errOut, err := runVask(groqSecret+"\n",
		"init",
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
		"--provider", "groq",
		"--model", "llama-3.3-70b-versatile",
		"--base-url", mockOpenAI.URL+"/v1",
		"--json",
	)
	if err != nil {
		t.Fatalf("vask init failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if strings.Contains(out, groqSecret) || strings.Contains(errOut, groqSecret) {
		t.Fatalf("vask init leaked API key to output!")
	}
	var initRes initResult
	if err := json.Unmarshal([]byte(out), &initRes); err != nil {
		t.Fatalf("decode init json: %v\n%s", err, out)
	}
	if initRes.Profile != "groq" || !initRes.SecretStored || initRes.SecretKey != "GROQ_API_KEY" || !initRes.HealthOK {
		t.Fatalf("unexpected initResult: %+v", initRes)
	}

	// Verify generated vask.toml loads cleanly and resolves groq preset.
	loadedCfg, err := config.Load(cfgDir, wsDir, config.CLIOverrides{})
	if err != nil {
		t.Fatalf("config.Load after init: %v", err)
	}
	if loadedCfg.Provider != "groq" || loadedCfg.Model != "llama-3.3-70b-versatile" {
		t.Fatalf("unexpected loaded config: provider=%q model=%q", loadedCfg.Provider, loadedCfg.Model)
	}

	// 2. Run `vask bench --json` against the configured groq preset + mock server.
	benchOut, benchErr, err := runVask("",
		"bench",
		"--socket", sockPath,
		"--config-dir", cfgDir,
		"--no-autostart",
		"--runs", "2",
		"--json",
	)
	if err != nil {
		t.Fatalf("vask bench failed: %v\nstdout: %s\nstderr: %s", err, benchOut, benchErr)
	}
	var schema struct {
		SchemaVersion int
		Checks        []map[string]json.RawMessage
	}
	if strings.Contains(benchOut, "\x1b") || json.Unmarshal([]byte(benchOut), &schema) != nil || schema.SchemaVersion != 1 || len(schema.Checks) != 4 {
		t.Fatal("benchmark JSON schema or styling changed")
	}
	for _, check := range schema.Checks {
		for _, field := range []string{"ttftMs", "totalMs", "tokensPerSec", "steps", "inputTokens", "outputTokens", "cachedTokens"} {
			var v float64
			if json.Unmarshal(check[field], &v) != nil || v < 0 {
				t.Fatalf("invalid metric %s", field)
			}
		}
	}
	var rep benchReport
	if err := json.Unmarshal([]byte(benchOut), &rep); err != nil {
		t.Fatalf("decode bench json: %v\n%s", err, benchOut)
	}
	mu.Lock()
	samples := baselineSamples
	mu.Unlock()
	if samples != 2 {
		t.Fatalf("provider received %d clean baseline requests, want 2", samples)
	}
	if rep.Profile != "groq" || len(rep.Checks) != 4 {
		t.Fatalf("unexpected bench report: %+v", rep)
	}
	if !rep.Checks[0].OK || rep.Checks[0].Name != "simple_reply" || rep.Checks[0].OutputTokens != 3 {
		t.Fatalf("unexpected simple_reply bench check: %+v", rep.Checks[0])
	}
	if !rep.Checks[1].OK || rep.Checks[1].Name != "fs_list_roundtrip" || rep.Checks[1].Steps != 2 ||
		len(rep.Checks[1].ToolCalls) != 1 || rep.Checks[1].ToolCalls[0] != "fs_list" || rep.Checks[1].CachedTokens != 10 {
		t.Fatalf("unexpected fs_list_roundtrip bench check: %+v", rep.Checks[1])
	}

	// Exercise CLI vault storage, alias resolution and a full native tool round trip.
	const anthropicKey = "unit-test-anthropic-secret"
	mockClaude := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != anthropicKey {
			t.Error("missing native Anthropic credentials or endpoint")
			w.WriteHeader(400)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte(anthropicKey)) {
			t.Error("secret in messages")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		write := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s) }
		write(`{"type":"message_start","message":{"usage":{"input_tokens":8}}}`)
		if bytes.Contains(raw, []byte("native list")) && !bytes.Contains(raw, []byte("tool_result")) {
			write(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"fs_list","id":"toolu_test","input":{"path":"."}}}`)
			write(`{"type":"content_block_stop","index":0}`)
			write(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`)
		} else {
			if bytes.Contains(raw, []byte("native list")) && !bytes.Contains(raw, []byte(`"tool_use_id":"toolu_test"`)) {
				t.Error("tool result lost call ID")
			}
			write(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
			write(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}`)
			write(`{"type":"content_block_stop","index":0}`)
			write(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
		}
		write(`{"type":"message_stop"}`)
	}))
	defer mockClaude.Close()
	if o, e, err := runVask(anthropicKey+"\n", "auth", "set", "anthropic", "--socket", sockPath); err != nil || strings.Contains(o+e, anthropicKey) {
		t.Fatal("native auth failed or leaked")
	}
	o, e, err := runVask("", "init", "--provider", "claude", "--base-url", mockClaude.URL, "--config-dir", cfgDir, "--socket", sockPath, "--json")
	if err != nil || strings.Contains(o+e, anthropicKey) || !strings.Contains(o, "anthropic") {
		t.Fatalf("native init: %v", err)
	}
	o, e, err = runVask("", "--config-dir", cfgDir, "--socket", sockPath, "--provider", "anthropic", "-p", "native list", "--quiet")
	if err != nil || !strings.Contains(o, "OK") || strings.Contains(o+e, anthropicKey) {
		t.Fatalf("native turn: %v", err)
	}

	// 3. Verify `vask init --skip-check` works across additional presets (openrouter, gemini, openai, lmstudio, vllm).
	for _, tc := range []struct {
		provider string
		model    string
	}{
		{"anthropic", "claude-sonnet-5-5"},
		{"openrouter", "google/gemini-3.5-flash-lite"},
		{"gemini", "gemini-3.5-flash-lite"},
		{"openai", "gpt-4.1-mini"},
		{"lmstudio", "qwen2.5-7b-instruct"},
		{"vllm", "Qwen/Qwen2.5-Coder-32B"},
	} {
		presetOut, presetErr, perr := runVask("test-key-for-"+tc.provider+"\n",
			"init",
			"--socket", sockPath,
			"--config-dir", cfgDir,
			"--no-autostart",
			"--provider", tc.provider,
			"--model", tc.model,
			"--skip-check",
			"--json",
		)
		if perr != nil {
			t.Fatalf("vask init --provider %s failed: %v\nstdout: %s\nstderr: %s", tc.provider, perr, presetOut, presetErr)
		}
		cfgLoaded, lerr := config.Load(cfgDir, "", config.CLIOverrides{})
		if lerr != nil || cfgLoaded.Provider != tc.provider || cfgLoaded.Model != tc.model {
			t.Fatalf("preset %s config mismatch: err=%v cfg=%+v", tc.provider, lerr, cfgLoaded)
		}
	}
}

func TestVaskCLIV07PipeRunIndexInspectAndPacks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS + Landlock/seccomp E2E test requires Linux")
	}

	vaskBin, vaskdBin, runnerBin := buildTestBinaries(t)

	var (
		mu             sync.Mutex
		capturedBodies []string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(raw))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"feat(cli): pipe and rag support\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer mockLLM.Close()

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "e2e-inspector", Version: "0.9.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "sum_pair",
		Description: "Add two numbers",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		A int `json:"a"`
		B int `json:"b"`
	}) (*mcp.CallToolResult, map[string]any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("%d", in.A+in.B)}},
		}, map[string]any{"sum": in.A + in.B}, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil))
	defer mcpHTTP.Close()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "vaskd.sock")

	for _, d := range []string{wsDir, cfgDir, dataDir, stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "router.go"), []byte("package main\n// HandleUnixPipe ingests bounded UTF-8 stdin.\nfunc HandleUnixPipe() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.UpsertUserMCPServer(cfgDir, config.MCPServerConfig{
		Name:      "calc",
		Transport: config.MCPTransportStreamableHTTP,
		Enabled:   true,
		URL:       mcpHTTP.URL,
	}); err != nil {
		t.Fatal(err)
	}

	baseEnv := append(os.Environ(),
		"XDG_STATE_HOME="+stateDir,
		"VASKD_BIN="+vaskdBin,
		"VASK_RUNNER_BIN="+runnerBin,
		"VASK_OPENAI_BASE_URL="+mockLLM.URL,
	)
	runVask := func(stdinData string, args ...string) (string, string, error) {
		cmd := exec.Command(vaskBin, args...)
		cmd.Dir = wsDir
		cmd.Env = baseEnv
		if stdinData != "" {
			cmd.Stdin = strings.NewReader(stdinData)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}

	defer func() {
		_, _, _ = runVask("", "daemon", "stop", "--socket", sockPath)
	}()

	// 1. Start daemon and test `vask pack list` + `vask pack install git-dev`.
	if out, errOut, err := runVask("", "daemon", "start",
		"--socket", sockPath,
		"--data-dir", dataDir,
		"--config-dir", cfgDir,
		"--runner-bin", runnerBin,
	); err != nil {
		t.Fatalf("daemon start failed: %v\nout=%s\nerr=%s", err, out, errOut)
	}

	packListOut, packListErr, err := runVask("", "pack", "list")
	if err != nil {
		t.Fatalf("vask pack list failed: %v\nout=%s\nerr=%s", err, packListOut, packListErr)
	}
	for _, want := range []string{"browser", "k8s", "mlops", "rag", "media", "inference", "git-dev"} {
		if !strings.Contains(packListOut, want) {
			t.Fatalf("expected pack %q in vask pack list output:\n%s", want, packListOut)
		}
	}

	packInstOut, packInstErr, err := runVask("", "pack", "install", "git-dev", "--config-dir", cfgDir, "--socket", sockPath)
	if err != nil {
		t.Fatalf("vask pack install git-dev failed: %v\nout=%s\nerr=%s", err, packInstOut, packInstErr)
	}
	if !strings.Contains(packInstOut, "/commit") || !strings.Contains(packInstOut, "github") {
		t.Fatalf("expected /commit and github server in pack install output:\n%s", packInstOut)
	}

	// 2. Unix pipe mode: `git diff | vask -p "write a commit message" --quiet --output-format text`.
	pipeOut, pipeErr, err := runVask("diff --git a/main.go b/main.go\n+func hello() {}\n",
		"--socket", sockPath,
		"--config-dir", cfgDir,
		"--no-autostart",
		"--provider", "coding",
		"--model", "mock-model",
		"--quiet",
		"--output-format", "text",
		"-p", "write a commit message",
	)
	if err != nil {
		t.Fatalf("piped vask -p failed: %v\nstdout=%s\nstderr=%s", err, pipeOut, pipeErr)
	}
	if strings.TrimSpace(pipeOut) != "feat(cli): pipe and rag support" {
		t.Fatalf("expected clean stdout-only output, got %q", pipeOut)
	}
	if strings.TrimSpace(pipeErr) != "" {
		t.Fatalf("expected empty stderr with --quiet, got %q", pipeErr)
	}

	// 3. `vask run commit` expands ~/.config/vask/commands/commit.md with piped stdin -> {{input}}.
	runOut, runErr, err := runVask("+func pipeTest() {}\n",
		"run", "commit",
		"--socket", sockPath,
		"--config-dir", cfgDir,
		"--no-autostart",
		"--provider", "coding",
		"--model", "mock-model",
		"--output-format", "text",
	)
	if err != nil {
		t.Fatalf("vask run commit failed: %v\nstdout=%s\nstderr=%s", err, runOut, runErr)
	}
	mu.Lock()
	if len(capturedBodies) < 2 || !strings.Contains(capturedBodies[0], "diff --git a/main.go") || !strings.Contains(capturedBodies[1], "+func pipeTest() {}") {
		mu.Unlock()
		t.Fatalf("expected piped stdin and expanded commit template in LLM requests, got %+v", capturedBodies)
	}
	mu.Unlock()

	// 4. `vask index` and `vask index --search`.
	idxOut, idxErr, err := runVask("", "index", "--socket", sockPath, "--no-autostart", "--workspace", wsDir, "--json")
	if err != nil {
		t.Fatalf("vask index failed: %v\nout=%s\nerr=%s", err, idxOut, idxErr)
	}
	var idxRes ipc.WorkspaceIndexResult
	if err := json.Unmarshal([]byte(idxOut), &idxRes); err != nil || idxRes.FilesIndexed < 1 {
		t.Fatalf("unexpected vask index json: err=%v out=%s", err, idxOut)
	}

	searchOut, searchErr, err := runVask("", "index", "--search", "HandleUnixPipe", "--socket", sockPath, "--no-autostart", "--workspace", wsDir)
	if err != nil {
		t.Fatalf("vask index --search failed: %v\nout=%s\nerr=%s", err, searchOut, searchErr)
	}
	if !strings.Contains(searchOut, "router.go") {
		t.Fatalf("expected router.go in vask index --search output:\n%s", searchOut)
	}

	for _, rule := range []string{"router.go\n", "!router.go\n"} {
		if err := os.WriteFile(filepath.Join(wsDir, ".vaskignore"), []byte(rule), 0600); err != nil {
			t.Fatal(err)
		}
		output, stderr, err := runVask("", "index", "--search", "HandleUnixPipe", "--socket", sockPath, "--no-autostart", "--workspace", wsDir, "--json")
		if err != nil || strings.Contains(output, "router.go") != strings.HasPrefix(rule, "!") {
			t.Fatalf("ignore rule %q: %s %s %v", rule, output, stderr, err)
		}
	}
	for _, name := range []string{"docker", "terraform"} {
		output, stderr, err := runVask("", "pack", "install", name, "--config-dir", cfgDir, "--socket", sockPath)
		if err != nil || !strings.Contains(output, name) {
			t.Fatalf("%s: %s %s %v", name, output, stderr, err)
		}
	}
	// 5. `vask mcp inspect calc` and `--call sum_pair --args '{"a":19,"b":23}'`.
	inspOut, inspErr, err := runVask("", "mcp", "inspect", "calc", "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", wsDir)
	if err != nil {
		t.Fatalf("vask mcp inspect failed: %v\nout=%s\nerr=%s", err, inspOut, inspErr)
	}
	if !strings.Contains(inspOut, "sum_pair") || !strings.Contains(inspOut, `"a"`) {
		t.Fatalf("expected tool schema in vask mcp inspect output:\n%s", inspOut)
	}

	callOut, callErr, err := runVask("", "mcp", "inspect", "calc", "--call", "sum_pair", "--args", `{"a":19,"b":23}`, "--socket", sockPath, "--config-dir", cfgDir, "--no-autostart", "--workspace", wsDir, "--json")
	if err != nil {
		t.Fatalf("vask mcp inspect --call failed: %v\nout=%s\nerr=%s", err, callOut, callErr)
	}
	if !strings.Contains(callOut, `"42"`) && !strings.Contains(callOut, `42`) {
		t.Fatalf("expected 42 in mcp inspect --call output:\n%s", callOut)
	}

	// 6. Verify `vask run --list` auto-seeds starter commands (/review, /fix, /test, /commit, /explain) on fresh configDir.
	freshCfg := filepath.Join(tmp, "fresh_cfg")
	runListOut, runListErr, err := runVask("", "run", "--list", "--config-dir", freshCfg)
	if err != nil {
		t.Fatalf("vask run --list failed: %v\nout=%s\nerr=%s", err, runListOut, runListErr)
	}
	for _, starter := range []string{"/review", "/fix", "/test", "/commit", "/explain"} {
		if !strings.Contains(runListOut, starter) {
			t.Fatalf("expected starter command %s in vask run --list output:\n%s", starter, runListOut)
		}
	}

	// 7. Verify `vask diff` without explicit session-id defaults cleanly to the latest workspace session.
	diffDefaultOut, diffDefaultErr, err := runVask("", "diff", "--socket", sockPath, "--no-autostart")
	if err != nil {
		t.Fatalf("vask diff (default latest session) failed: %v\nout=%s\nerr=%s", err, diffDefaultOut, diffDefaultErr)
	}

	// 8. Verify --help on subcommand dispatchers exits 0 with clear usage text.
	for _, sub := range []string{"daemon", "auth", "mcp", "pack", "schedule", "win-bridge"} {
		_, hErr, err := runVask("", sub, "--help")
		if err != nil {
			t.Fatalf("vask %s --help failed: %v\nerr=%s", sub, err, hErr)
		}
		if !strings.Contains(hErr, "usage: vask "+sub) {
			t.Fatalf("expected usage line for vask %s --help, got:\n%s", sub, hErr)
		}
	}
}

func TestCLICompletionSubcommand(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		code := runCLI([]string{"completion", sh})
		if code != 0 {
			t.Fatalf("completion %s exited with %d, want 0", sh, code)
		}
	}
	if code := runCLI([]string{"completion"}); code != 2 {
		t.Fatalf("completion with no args exited with %d, want 2", code)
	}
	if code := runCLI([]string{"completion", "powershell"}); code != 2 {
		t.Fatalf("completion powershell exited with %d, want 2", code)
	}
}

func TestCLIDoctorFixSafeRemediation(t *testing.T) {
	cfgDir := t.TempDir()
	sockPath := filepath.Join(t.TempDir(), "vaskd.sock")
	if err := os.WriteFile(sockPath, []byte("preserve this file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runCLI([]string{"--config-dir", cfgDir, "--socket", sockPath, "doctor", "--fix", "--json"}); code != 0 {
		t.Fatalf("doctor with regular file exited with %d", code)
	}
	if got, err := os.ReadFile(sockPath); err != nil || string(got) != "preserve this file" {
		t.Fatalf("doctor changed the regular file: %q, %v", got, err)
	}
	if err := os.Remove(sockPath); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	code := runCLI([]string{"--config-dir", cfgDir, "--socket", sockPath, "doctor", "--fix", "--json"})
	if code != 0 {
		t.Fatalf("doctor --fix exited with %d, want 0", code)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale socket %s to be removed", sockPath)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "commands", "review.md")); err != nil {
		t.Fatalf("expected starter commands to be seeded: %v", err)
	}
}

func TestCompletionFallbackAndDiffStat(t *testing.T) {
	dir := t.TempDir()
	opts := commonOpts{SocketPath: filepath.Join(dir, "stopped.sock"), ConfigDir: dir}
	if err := os.WriteFile(filepath.Join(dir, "vask.toml"), []byte("[profiles.custom]\nmodel = 'local/custom:9b'\n[profiles.untrusted]\nmodel = '$(id)'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if len(completionValues(opts, "sessions")) != 0 {
		t.Fatal("sessions returned while stopped")
	}
	models := strings.Join(completionValues(opts, "models"), " ")
	if !strings.Contains(models, "local/custom:9b") || strings.Contains(models, "$(id)") {
		t.Fatalf("models %q", models)
	}
	for _, script := range []string{fishCompletionScript(), zshCompletionScript()} {
		for _, s := range []string{"--values", "sessions", "models", "packs", "providers"} {
			if !strings.Contains(script, s) {
				t.Error(s)
			}
		}
	}
	if canonicalSecretKey("claude") != "ANTHROPIC_API_KEY" {
		t.Fatal("missing alias")
	}
	for _, name := range []string{"a b", "café"} {
		header := fmt.Sprintf("diff --git %q %q\n--- %q\t\n+++ %q\t\n@@ -0,0 +1 @@\n+first\n", "a/"+name, "b/"+name, "a/"+name, "b/"+name)
		if got := summarizeDiff(header); len(got.Files) != 1 || got.Files[0].Path != name || got.Insertions != 1 {
			t.Fatalf("quoted header: %+v", got)
		}
	}
	stats := summarizeDiff("--- a/example\n+++ b/example\n@@ -1 +1 @@\n--- old\n+++ new\n--- a/more\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-a\n-b\n")
	if len(stats.Files) != 2 || stats.Insertions != 1 || stats.Deletions != 3 {
		t.Fatalf("stats: %+v", stats)
	}
}
