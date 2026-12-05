package ipc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if !res.Capabilities.GitReadOnlyProtected {
		t.Fatalf("expected gitReadOnlyProtected=true when Landlock is active")
	}

	t.Logf("live WSL2 runner handshake: platform=%s runnerVersion=%s landlockAbi=%d seccomp=%v netNamespace=%v",
		res.Platform, res.RunnerVersion, res.Capabilities.LandlockABI, res.Capabilities.Seccomp, res.Capabilities.NetNamespace)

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
