package main

import (
	"bufio"
	"bytes"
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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/ipc"
)

func buildTestBinaries(t *testing.T) (vaskBin, vaskdBin, runnerBin string) {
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

	for target, pkg := range map[string]string{
		vaskBin:  "./cmd/vask",
		vaskdBin: "./cmd/vaskd",
	} {
		cmd := exec.Command("go", "build", "-o", target, pkg)
		cmd.Dir = goRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, string(out))
		}
	}
	return vaskBin, vaskdBin, runnerBin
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
	if err != nil || !strings.Contains(out, "vask 0.1.0") {
		t.Fatalf("--version failed: err=%v out=%q errOut=%q", err, out, errOut)
	}
	out, errOut, err = runVask("", "--health")
	if err != nil || !strings.Contains(out, "ok vask=0.1.0") {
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
		"--model", "gemini-2.5-flash",
		"--approval", "auto",
		"--output-format", "text",
		"-p", "Create cli_note.txt",
	)
	if err != nil {
		t.Fatalf("headless -p text failed: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "Created cli_note.txt cleanly.") {
		t.Fatalf("expected final text in stdout, got %q", out)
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
	var sawCompleted bool
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		var ev ipc.EventEmittedParams
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", scanner.Text(), err)
		}
		if ev.Type == "turn.completed" {
			sawCompleted = true
		}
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
		"--model", "gemini-2.5-flash",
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

	rewindOut, errOut, err := runVask("", "rewind", sessID, "--turns", "2", "--socket", sockPath, "--no-autostart")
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
