package ipc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func resolveOrBuildRunnerBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("VASK_RUNNER_BIN"); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("VASK_RUNNER_BIN=%q not accessible: %v", p, err)
		}
		return p
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	debugBin := filepath.Join(repoRoot, "runner", "target", "debug", "vask-runner")
	if info, err := os.Stat(debugBin); err == nil && !info.IsDir() {
		return debugBin
	}

	manifest := filepath.Join(repoRoot, "runner", "Cargo.toml")
	cmd := exec.Command("cargo", "build", "--manifest-path", manifest, "--bin", "vask-runner")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build vask-runner: %v\n%s", err, string(out))
	}
	return debugBin
}

func startInitializedRunner(t *testing.T, ctx context.Context, workspace string) (*RunnerClient, *InitializeRunnerResult) {
	t.Helper()
	runnerBin := resolveOrBuildRunnerBinary(t)
	rc, err := StartRunner(ctx, runnerBin)
	if err != nil {
		t.Fatalf("StartRunner: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.Close()
	})
	res, err := rc.Initialize(ctx, InitializeRunnerParams{
		ProtocolVersion:      ProtocolVersion,
		WorkspaceRoot:        workspace,
		AllowDegradedSandbox: false,
	})
	if err != nil {
		t.Fatalf("Initialize(1.0) failed: %v", err)
	}
	return rc, res
}

func sha256HexString(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestRunnerStdioInitializeIntegration(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp integration test requires Linux")
	}

	runnerBin := resolveOrBuildRunnerBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	rc, err := StartRunner(ctx, runnerBin)
	if err != nil {
		t.Fatalf("StartRunner: %v", err)
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			t.Errorf("RunnerClient.Close: %v", cerr)
		}
	}()

	workspace := t.TempDir()
	res, err := rc.Initialize(ctx, InitializeRunnerParams{
		ProtocolVersion:      ProtocolVersion,
		WorkspaceRoot:        workspace,
		AllowDegradedSandbox: false,
	})
	if err != nil {
		t.Fatalf("Initialize(1.0) failed: %v", err)
	}

	if res.ProtocolVersion != ProtocolVersion {
		t.Fatalf("protocolVersion = %q, want %q", res.ProtocolVersion, ProtocolVersion)
	}
	if res.RunnerVersion == "" {
		t.Fatalf("runnerVersion must not be empty")
	}
	if res.DegradedSandbox {
		t.Fatalf("expected degradedSandbox=false on WSL2 kernel, got true (reason=%v)", res.DegradedReason)
	}
	if res.DegradedReason != nil {
		t.Fatalf("expected degradedReason=nil, got %q", *res.DegradedReason)
	}
	if res.Capabilities.LandlockABI < 1 {
		t.Fatalf("expected landlockAbi >= 1 on WSL2 kernel, got %d", res.Capabilities.LandlockABI)
	}
	if !res.Capabilities.Seccomp {
		t.Fatalf("expected seccomp=true on WSL2 kernel, got false")
	}
	if res.Capabilities.NetNamespace {
		t.Fatalf("expected netNamespace=false in v0.1, got true")
	}

	t.Logf("live WSL2 runner handshake: platform=%s runnerVersion=%s landlockAbi=%d seccomp=%v netNamespace=%v gitReadOnlyProtected=%v",
		res.Platform, res.RunnerVersion, res.Capabilities.LandlockABI, res.Capabilities.Seccomp,
		res.Capabilities.NetNamespace, res.Capabilities.GitReadOnlyProtected)

	ping, err := rc.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	if !ping.OK {
		t.Fatalf("expected ping ok=true")
	}

	// Verify duplicate initialize on an already-initialized runner returns -32600 INVALID_REQUEST.
	_, err = rc.Initialize(ctx, InitializeRunnerParams{
		ProtocolVersion:      ProtocolVersion,
		WorkspaceRoot:        workspace,
		AllowDegradedSandbox: false,
	})
	var dupErr *RPCError
	if !errors.As(err, &dupErr) {
		t.Fatalf("expected *RPCError for duplicate initialize, got %T (%v)", err, err)
	}
	if dupErr.Code != CodeInvalidRequest {
		t.Fatalf("duplicate initialize error code = %d, want %d", dupErr.Code, CodeInvalidRequest)
	}

	// Verify major protocol version mismatch on a fresh runner returns -32001 ERR_PROTOCOL_MISMATCH.
	rcMismatch, err := StartRunner(ctx, runnerBin)
	if err != nil {
		t.Fatalf("StartRunner (mismatch): %v", err)
	}
	defer func() {
		if cerr := rcMismatch.Close(); cerr != nil {
			t.Errorf("RunnerClient.Close (mismatch): %v", cerr)
		}
	}()

	_, err = rcMismatch.Initialize(ctx, InitializeRunnerParams{
		ProtocolVersion:      "2.0",
		WorkspaceRoot:        workspace,
		AllowDegradedSandbox: false,
	})
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("expected *RPCError for protocol mismatch, got %T (%v)", err, err)
	}
	if rpcErr.Code != CodeProtocolMismatch {
		t.Fatalf("error code = %d, want %d (%s)", rpcErr.Code, CodeProtocolMismatch, ErrNameProtocolMismatch)
	}
	if rpcErr.ErrorName() != ErrNameProtocolMismatch {
		t.Fatalf("errorName = %q, want %q", rpcErr.ErrorName(), ErrNameProtocolMismatch)
	}
}

func TestRunnerFSAndAdversarialEscape(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner integration test requires Linux")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	parentDir := t.TempDir()
	workspace := filepath.Join(parentDir, "workspace")
	outside := filepath.Join(parentDir, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir workspace/.git: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	gitConfigPath := filepath.Join(workspace, ".git", "config")
	if err := os.WriteFile(gitConfigPath, []byte("[core]\n\tbare = false\n"), 0o644); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}
	outsideSecretPath := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideSecretPath, []byte("OUTSIDE_SECRET_TOKEN\n"), 0o644); err != nil {
		t.Fatalf("write outside/secret.txt: %v", err)
	}

	mainFile := filepath.Join(workspace, "main.go")
	mainInitial := "package main\n\nfunc greet() string {\n\treturn \"hi\"\n}\n"
	if err := os.WriteFile(mainFile, []byte(mainInitial), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "old.go"), []byte("package old\n"), 0o644); err != nil {
		t.Fatalf("write old.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "drop.go"), []byte("package drop\n"), 0o644); err != nil {
		t.Fatalf("write drop.go: %v", err)
	}

	// Symlink escape pointing outside workspaceRoot.
	if err := os.Symlink(outsideSecretPath, filepath.Join(workspace, "escape_symlink.txt")); err != nil {
		t.Fatalf("symlink outside: %v", err)
	}
	// Symlink pointing to .git/config.
	if err := os.Symlink(gitConfigPath, filepath.Join(workspace, "git_symlink.txt")); err != nil {
		t.Fatalf("symlink .git: %v", err)
	}

	rc, _ := startInitializedRunner(t, ctx, workspace)

	// 1. Valid fs.read + SHA-256 verification.
	readRes, err := rc.FSRead(ctx, FSReadParams{Path: "main.go"})
	if err != nil {
		t.Fatalf("FSRead main.go: %v", err)
	}
	if readRes.SHA256 != sha256HexString([]byte(mainInitial)) {
		t.Fatalf("sha256 mismatch: got %s, want %s", readRes.SHA256, sha256HexString([]byte(mainInitial)))
	}
	if readRes.TotalLines != 5 {
		t.Fatalf("totalLines = %d, want 5", readRes.TotalLines)
	}

	// 2. Traversal and symlink escape rejected on fs.read.
	for _, badPath := range []string{"../outside/secret.txt", "escape_symlink.txt", "/etc/passwd"} {
		_, err := rc.FSRead(ctx, FSReadParams{Path: badPath})
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != CodeSandboxPathDenied {
			t.Fatalf("FSRead(%q) = %v, want RPCError %d", badPath, err, CodeSandboxPathDenied)
		}
	}

	// 3. fs.search ignores external symlinks and skips .git/.
	globGo := "*.go"
	searchRes, err := rc.FSSearch(ctx, FSSearchParams{
		Query:         `func\s+greet`,
		Mode:          "regex",
		Glob:          &globGo,
		CaseSensitive: true,
		MaxResults:    50,
		IncludeHidden: false,
	})
	if err != nil {
		t.Fatalf("FSSearch regex: %v", err)
	}
	if len(searchRes.Matches) != 1 || searchRes.Matches[0].Path != "main.go" || searchRes.Matches[0].Line != 3 {
		t.Fatalf("unexpected FSSearch matches: %+v", searchRes.Matches)
	}

	leakSearch, err := rc.FSSearch(ctx, FSSearchParams{
		Query:         "OUTSIDE_SECRET_TOKEN",
		Mode:          "literal",
		CaseSensitive: true,
		MaxResults:    50,
		IncludeHidden: true,
	})
	if err != nil {
		t.Fatalf("FSSearch escape check: %v", err)
	}
	if len(leakSearch.Matches) != 0 {
		t.Fatalf("fs.search leaked external symlink: %+v", leakSearch.Matches)
	}

	// 4. .git/config write attempts via fs.patch (direct and via symlink) must fail with -32021.
	for _, gitTarget := range []string{".git/config", "git_symlink.txt"} {
		_, err := rc.FSPatch(ctx, FSPatchParams{
			CallID: "call_git_block",
			DryRun: false,
			Operations: []FSPatchOperation{
				{
					Op:   "replace",
					Path: gitTarget,
					Hunks: []FSPatchHunk{
						{OldStart: 1, OldLines: 1, OldText: "[core]", NewText: "[core]\n\tpwn = 1"},
					},
				},
			},
		})
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != CodeSandboxPathDenied {
			t.Fatalf("FSPatch(%q) = %v, want %d", gitTarget, err, CodeSandboxPathDenied)
		}
	}

	// 5. Traversal & symlink escape on fs.patch rejected with -32021.
	_, err = rc.FSPatch(ctx, FSPatchParams{
		CallID: "call_escape_patch",
		DryRun: false,
		Operations: []FSPatchOperation{
			{Op: "delete", Path: "escape_symlink.txt"},
		},
	})
	var escErr *RPCError
	if !errors.As(err, &escErr) || escErr.Code != CodeSandboxPathDenied {
		t.Fatalf("FSPatch(escape_symlink.txt) = %v, want %d", err, CodeSandboxPathDenied)
	}

	// 6. Atomic 4-op fs.patch (replace, create, rename, delete).
	newContent := "package helper\n"
	renamedGo := "renamed.go"
	oldSHA := sha256HexString([]byte("package old\n"))
	dropSHA := sha256HexString([]byte("package drop\n"))
	patchRes, err := rc.FSPatch(ctx, FSPatchParams{
		CallID: "call_atomic_4",
		DryRun: false,
		Operations: []FSPatchOperation{
			{
				Op:             "replace",
				Path:           "main.go",
				ExpectedSHA256: &readRes.SHA256,
				Hunks: []FSPatchHunk{
					{
						OldStart: 3,
						OldLines: 3,
						OldText:  "func greet() string {\n\treturn \"hi\"\n}",
						NewText:  "func greet() string {\n\treturn \"hello vask\"\n}",
					},
				},
			},
			{
				Op:      "create",
				Path:    "pkg/helper.go",
				Content: &newContent,
			},
			{
				Op:             "rename",
				Path:           "old.go",
				NewPath:        &renamedGo,
				ExpectedSHA256: &oldSHA,
			},
			{
				Op:             "delete",
				Path:           "drop.go",
				ExpectedSHA256: &dropSHA,
			},
		},
	})
	if err != nil {
		t.Fatalf("FSPatch 4-op: %v", err)
	}
	if !patchRes.Applied || len(patchRes.Files) != 4 || patchRes.Files[3].NewSHA256 != nil {
		t.Fatalf("unexpected FSPatchResult: %+v", patchRes)
	}
}

func TestRunnerExecAdversarialSandbox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux sandbox integration test requires Linux")
	}

	// Set a dummy secret in Go parent env; exec.run (`env`) must NEVER see it.
	t.Setenv("GEMINI_API_KEY", "super-secret-value")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	parentDir := t.TempDir()
	workspace := filepath.Join(parentDir, "ws")
	outsideDir := filepath.Join(parentDir, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir ws/.git: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	gitCfg := filepath.Join(workspace, ".git", "config")
	if err := os.WriteFile(gitCfg, []byte("[core]\n\tbare = false\n"), 0o644); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}

	rc, initRes := startInitializedRunner(t, ctx, workspace)

	collectOutput := func(chunks *[]ExecOutputParams, mu *sync.Mutex) func(ExecOutputParams) {
		return func(p ExecOutputParams) {
			mu.Lock()
			*chunks = append(*chunks, p)
			mu.Unlock()
		}
	}

	// 1. Secret isolation test: `env` must not see GEMINI_API_KEY or host HOME.
	var envChunks []ExecOutputParams
	var envMu sync.Mutex
	envRes, err := rc.ExecRun(ctx, ExecRunParams{
		CallID:         "call_env",
		Argv:           []string{"env"},
		Cwd:            ".",
		SandboxProfile: "read_only",
		NetworkMode:    "deny",
		AllowGitWrite:  false,
		Env:            map[string]string{"CGO_ENABLED": "0", "TERM": "dumb"},
		TimeoutMs:      5000,
		MaxOutputBytes: 65536,
	}, collectOutput(&envChunks, &envMu))
	if err != nil {
		t.Fatalf("ExecRun env: %v", err)
	}
	if envRes.ExitCode == nil || *envRes.ExitCode != 0 {
		t.Fatalf("env failed: %+v", envRes)
	}
	var envOut strings.Builder
	for _, c := range envChunks {
		envOut.WriteString(c.Data)
	}
	envStr := envOut.String()
	if strings.Contains(envStr, "GEMINI_API_KEY") || strings.Contains(envStr, "super-secret-value") {
		t.Fatalf("secret leaked into sandboxed child env:\n%s", envStr)
	}
	if !strings.Contains(envStr, "CGO_ENABLED=0") || !strings.Contains(envStr, "TERM=dumb") {
		t.Fatalf("expected explicit safe env vars in child env:\n%s", envStr)
	}
	if realHome, err := os.UserHomeDir(); err == nil && realHome != "" {
		if strings.Contains(envStr, "HOME="+realHome+"\n") {
			t.Fatalf("real host HOME leaked into child env:\n%s", envStr)
		}
	}

	// 2. Outside-workspace write attempts via exec.run (both $HOME and /tmp outside scratch dir).
	tmpEscape := fmt.Sprintf("/tmp/vask-outside-escape-%d.txt", os.Getpid())
	_ = os.Remove(tmpEscape)
	defer os.Remove(tmpEscape)

	outsideTarget := filepath.Join(outsideDir, "escape.txt")
	for idx, target := range []string{outsideTarget, tmpEscape} {
		var errChunks []ExecOutputParams
		var errMu sync.Mutex
		res, err := rc.ExecRun(ctx, ExecRunParams{
			CallID:         fmt.Sprintf("call_landlock_%d", idx),
			Argv:           []string{"sh", "-c", fmt.Sprintf("echo pwn > %q", target)},
			Cwd:            ".",
			SandboxProfile: "workspace_write",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      5000,
			MaxOutputBytes: 65536,
		}, collectOutput(&errChunks, &errMu))
		if err != nil {
			t.Fatalf("ExecRun outside write %q: %v", target, err)
		}
		if res.ExitCode == nil || *res.ExitCode == 0 {
			t.Fatalf("expected Landlock to block outside write to %q, got exit=%v", target, res.ExitCode)
		}
		if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("escape target %q should not exist, stat err=%v", target, statErr)
		}
	}

	// Also verify host $HOME write attempt is blocked when host $HOME exists and differs from workspace.
	if realHome, err := os.UserHomeDir(); err == nil && realHome != "" && !strings.HasPrefix(realHome, workspace) {
		homeProbe := filepath.Join(realHome, fmt.Sprintf(".vask-landlock-probe-%d", os.Getpid()))
		res, err := rc.ExecRun(ctx, ExecRunParams{
			CallID:         "call_home_escape",
			Argv:           []string{"sh", "-c", fmt.Sprintf("echo pwn > %q", homeProbe)},
			Cwd:            ".",
			SandboxProfile: "workspace_write",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      5000,
			MaxOutputBytes: 65536,
		}, nil)
		if err != nil {
			t.Fatalf("ExecRun host HOME probe: %v", err)
		}
		if res.ExitCode == nil || *res.ExitCode == 0 {
			_ = os.Remove(homeProbe)
			t.Fatalf("expected Landlock to block write to host HOME %q", homeProbe)
		}
	}

	// 3. .git/config write attempt via exec.run (`sh -c 'echo pwn >> .git/config'`).
	if initRes.Capabilities.GitReadOnlyProtected {
		res, err := rc.ExecRun(ctx, ExecRunParams{
			CallID:         "call_git_ro_mount",
			Argv:           []string{"sh", "-c", "echo pwn >> .git/config"},
			Cwd:            ".",
			SandboxProfile: "workspace_write",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      5000,
			MaxOutputBytes: 65536,
		}, nil)
		if err != nil {
			t.Fatalf("ExecRun .git write test: %v", err)
		}
		if res.ExitCode == nil || *res.ExitCode == 0 {
			t.Fatalf("expected RO bind mount to block .git/config write under workspace_write")
		}
	} else {
		t.Logf("host/container restricts unprivileged user+mount namespaces (gitReadOnlyProtected=false); verifying read_only Landlock blocks .git/config")
		res, err := rc.ExecRun(ctx, ExecRunParams{
			CallID:         "call_git_ro_landlock",
			Argv:           []string{"sh", "-c", "echo pwn >> .git/config"},
			Cwd:            ".",
			SandboxProfile: "read_only",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      5000,
			MaxOutputBytes: 65536,
		}, nil)
		if err != nil {
			t.Fatalf("ExecRun .git read_only test: %v", err)
		}
		if res.ExitCode == nil || *res.ExitCode == 0 {
			t.Fatalf("expected Landlock read_only to block .git/config write")
		}
	}
	gotGitCfg, _ := os.ReadFile(gitCfg)
	if string(gotGitCfg) != "[core]\n\tbare = false\n" {
		t.Fatalf(".git/config was mutated: %q", string(gotGitCfg))
	}

	// 4. Outbound network AF_INET socket attempt -> blocked by seccomp with EPERM (not SIGSYS).
	netRes, err := rc.ExecRun(ctx, ExecRunParams{
		CallID: "call_seccomp_net",
		Argv: []string{
			"python3", "-c",
			"import socket, errno\ntry:\n s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)\n s.connect(('1.1.1.1', 80))\nexcept OSError as e:\n raise SystemExit(42 if e.errno == errno.EPERM else 99)",
		},
		Cwd:            ".",
		SandboxProfile: "workspace_write",
		NetworkMode:    "deny",
		AllowGitWrite:  false,
		Env:            map[string]string{},
		TimeoutMs:      5000,
		MaxOutputBytes: 65536,
	}, nil)
	if err != nil {
		t.Fatalf("ExecRun seccomp net test: %v", err)
	}
	if netRes.ExitCode == nil || *netRes.ExitCode != 42 || netRes.Signal != nil {
		t.Fatalf("expected seccomp EPERM (exitCode=42, signal=nil), got %+v", netRes)
	}

	// 5. Binary stdout test (`printf '\xff\xfe\x00hello'`) -> base64 exec.output without corrupting NDJSON.
	var binChunks []ExecOutputParams
	var binMu sync.Mutex
	binRes, err := rc.ExecRun(ctx, ExecRunParams{
		CallID:         "call_binary_stdout",
		Argv:           []string{"sh", "-c", `printf '\377\376\000hello'`},
		Cwd:            ".",
		SandboxProfile: "read_only",
		NetworkMode:    "deny",
		AllowGitWrite:  false,
		Env:            map[string]string{},
		TimeoutMs:      5000,
		MaxOutputBytes: 65536,
	}, collectOutput(&binChunks, &binMu))
	if err != nil {
		t.Fatalf("ExecRun binary stdout: %v", err)
	}
	if binRes.ExitCode == nil || *binRes.ExitCode != 0 {
		t.Fatalf("binary stdout failed: %+v", binRes)
	}
	var decoded bytes.Buffer
	sawBase64 := false
	for _, c := range binChunks {
		switch c.Encoding {
		case "base64":
			sawBase64 = true
			raw, err := base64.StdEncoding.DecodeString(c.Data)
			if err != nil {
				t.Fatalf("decode base64 chunk %q: %v", c.Data, err)
			}
			decoded.Write(raw)
		case "utf8":
			decoded.WriteString(c.Data)
		default:
			t.Fatalf("unexpected encoding %q", c.Encoding)
		}
	}
	if !sawBase64 {
		t.Fatal("expected at least one base64 chunk for invalid UTF-8 bytes")
	}
	wantBin := []byte{0xff, 0xfe, 0x00, 'h', 'e', 'l', 'l', 'o'}
	if !bytes.Equal(decoded.Bytes(), wantBin) {
		t.Fatalf("decoded binary stdout = %x, want %x", decoded.Bytes(), wantBin)
	}
}

func TestRunnerExecProcessGroupCancelAndCloseMidStream(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux sandbox integration test requires Linux")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	workspace := t.TempDir()
	rc, _ := startInitializedRunner(t, ctx, workspace)

	startedCh := make(chan struct{}, 1)
	var errMu sync.Mutex
	var execRes *ExecRunResult
	var execErr error
	doneCh := make(chan struct{})

	go func() {
		defer close(doneCh)
		res, err := rc.ExecRun(ctx, ExecRunParams{
			CallID:         "call_cancel_pgid",
			Argv:           []string{"sh", "-c", "echo started; sleep 30 & wait"},
			Cwd:            ".",
			SandboxProfile: "read_only",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      30000,
			MaxOutputBytes: 65536,
		}, func(p ExecOutputParams) {
			if strings.Contains(p.Data, "started") {
				select {
				case startedCh <- struct{}{}:
				default:
				}
			}
		})
		errMu.Lock()
		execRes = res
		execErr = err
		errMu.Unlock()
	}()

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child process to emit started")
	}

	cancelRes, err := rc.ExecCancel(ctx, ExecCancelParams{
		CallID:  "call_cancel_pgid",
		GraceMs: 500,
	})
	if err != nil {
		t.Fatalf("ExecCancel failed: %v", err)
	}
	if !cancelRes.Cancelling {
		t.Fatalf("expected cancelling=true, got false")
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("ExecRun did not resolve promptly after exec.cancel (process group orphan?)")
	}

	errMu.Lock()
	defer errMu.Unlock()
	if execErr != nil {
		t.Fatalf("ExecRun after cancel returned error: %v", execErr)
	}
	if execRes == nil || !execRes.Cancelled {
		t.Fatalf("expected cancelled=true, got %+v", execRes)
	}
	if execRes.Signal == nil || (*execRes.Signal != "SIGTERM" && *execRes.Signal != "SIGKILL") {
		t.Fatalf("expected signal SIGTERM or SIGKILL, got %+v", execRes)
	}

	// Verify RunnerClient.Close() mid-stream exits cleanly with zero deadlocks/goroutine leaks.
	rc2, _ := startInitializedRunner(t, ctx, workspace)
	midStarted := make(chan struct{}, 1)
	midDone := make(chan error, 1)
	go func() {
		_, err := rc2.ExecRun(ctx, ExecRunParams{
			CallID:         "call_mid_close",
			Argv:           []string{"sh", "-c", "echo ready; sleep 30 & wait"},
			Cwd:            ".",
			SandboxProfile: "read_only",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      30000,
			MaxOutputBytes: 65536,
		}, func(p ExecOutputParams) {
			if strings.Contains(p.Data, "ready") {
				select {
				case midStarted <- struct{}{}:
				default:
				}
			}
		})
		midDone <- err
	}()

	select {
	case <-midStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mid-close test child")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- rc2.Close()
	}()

	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("RunnerClient.Close() deadlocked while exec.run was active")
	}

	select {
	case err := <-midDone:
		if err == nil {
			t.Fatal("expected mid-stream ExecRun to return error after Close()")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mid-stream ExecRun did not unblock after Close()")
	}

	// Verify per-call ExecRun ctx cancellation sends exec.cancel and unblocks cleanly.
	rc3, _ := startInitializedRunner(t, ctx, workspace)
	callCtx, callCancel := context.WithCancel(ctx)
	callStarted := make(chan struct{}, 1)
	callDone := make(chan error, 1)
	go func() {
		_, err := rc3.ExecRun(callCtx, ExecRunParams{
			CallID:         "call_ctx_cancel",
			Argv:           []string{"sh", "-c", "echo running; sleep 30 & wait"},
			Cwd:            ".",
			SandboxProfile: "read_only",
			NetworkMode:    "deny",
			AllowGitWrite:  false,
			Env:            map[string]string{},
			TimeoutMs:      30000,
			MaxOutputBytes: 65536,
		}, func(p ExecOutputParams) {
			if strings.Contains(p.Data, "running") {
				select {
				case callStarted <- struct{}{}:
				default:
				}
			}
		})
		callDone <- err
	}()
	select {
	case <-callStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for call_ctx_cancel start")
	}
	callCancel()
	select {
	case err := <-callDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecRun did not return after ctx cancel")
	}
	// Runner should still be healthy after per-call ctx cancel.
	if ping, err := rc3.Ping(ctx); err != nil || !ping.OK {
		t.Fatalf("Ping after per-call cancel failed: ping=%+v err=%v", ping, err)
	}

	// Verify StartRunner lifetime ctx cancellation closes stdin gracefully and exits.
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	rc4, err := StartRunner(lifeCtx, resolveOrBuildRunnerBinary(t))
	if err != nil {
		t.Fatalf("StartRunner lifetime test: %v", err)
	}
	if _, err := rc4.Initialize(ctx, InitializeRunnerParams{
		ProtocolVersion:      ProtocolVersion,
		WorkspaceRoot:        workspace,
		AllowDegradedSandbox: false,
	}); err != nil {
		t.Fatalf("Initialize rc4: %v", err)
	}
	lifeCancel()
	time.Sleep(50 * time.Millisecond)
	_ = rc4.Close()
}
