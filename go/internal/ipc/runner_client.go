package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (lb *lockedBuffer) Write(p []byte) (int, error) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.buf.Write(p)
}

func (lb *lockedBuffer) String() string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.buf.String()
}

type readFrameResult struct {
	frame *Frame
	kind  FrameKind
	err   error
}

// RunnerClient manages a spawned vask-runner subprocess over NDJSON stdio pipes.
type RunnerClient struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writer    *NDJSONWriter
	reader    *NDJSONReader
	stderrBuf lockedBuffer
	frames    chan readFrameResult
	pipeWg    sync.WaitGroup
	watchWg   sync.WaitGroup
	done      chan struct{}
	callMu    sync.Mutex
	nextID    atomic.Int64
	closed    atomic.Bool
}

// StartRunner spawns vask-runner with a sanitized environment and stdio NDJSON pipes.
// The provided ctx governs the long-lived runner process lifetime (separate from per-RPC
// call timeouts passed to Initialize, Ping, or Call).
func StartRunner(ctx context.Context, binaryPath string, extraArgs ...string) (*RunnerClient, error) {
	if binaryPath == "" {
		return nil, errors.New("runner binary path must not be empty")
	}
	cmd := exec.Command(binaryPath, extraArgs...)
	// Enforce minimal sanitized environment across the Daemon -> Runner boundary.
	cmd.Env = sanitizedRunnerEnv()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create runner stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create runner stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("create runner stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start runner %q: %w", binaryPath, err)
	}

	rc := &RunnerClient{
		cmd:    cmd,
		stdin:  stdin,
		writer: NewNDJSONWriter(stdin),
		reader: NewNDJSONReader(stdout),
		frames: make(chan readFrameResult, 16),
		done:   make(chan struct{}),
	}

	rc.pipeWg.Add(1)
	go func() {
		defer rc.pipeWg.Done()
		// Capture up to 64 KiB of fatal pre-IPC diagnostics, then drain remaining bytes
		// so the child can never deadlock on a full stderr pipe buffer.
		_, _ = io.Copy(&rc.stderrBuf, io.LimitReader(stderr, 64*1024))
		_, _ = io.Copy(io.Discard, stderr)
	}()

	rc.pipeWg.Add(1)
	go func() {
		defer rc.pipeWg.Done()
		defer close(rc.frames)
		for {
			f, k, rerr := rc.reader.ReadFrame()
			if rerr != nil {
				select {
				case rc.frames <- readFrameResult{err: rerr}:
				case <-rc.done:
				}
				return
			}
			// Ignore asynchronous notifications while awaiting synchronous Phase 1 calls.
			if k == FrameNotification {
				continue
			}
			select {
			case rc.frames <- readFrameResult{frame: f, kind: k}:
			case <-rc.done:
				return
			}
		}
	}()

	if ctx.Done() != nil {
		rc.watchWg.Add(1)
		go func() {
			defer rc.watchWg.Done()
			select {
			case <-ctx.Done():
				if !rc.closed.Load() && cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			case <-rc.done:
			}
		}()
	}

	return rc, nil
}

func sanitizedRunnerEnv() []string {
	env := []string{
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	if p := os.Getenv("PATH"); p != "" {
		env = append(env, "PATH="+p)
	}
	return env
}

// Initialize performs the JSON-RPC 2.0 `initialize` handshake with vask-runner.
func (rc *RunnerClient) Initialize(ctx context.Context, params InitializeRunnerParams) (*InitializeRunnerResult, error) {
	var result InitializeRunnerResult
	if err := rc.Call(ctx, "initialize", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Ping executes `runner.ping` against vask-runner.
func (rc *RunnerClient) Ping(ctx context.Context) (*RunnerPingResult, error) {
	var result RunnerPingResult
	if err := rc.Call(ctx, "runner.ping", RunnerPingParams{}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Call sends a synchronous JSON-RPC 2.0 request and awaits its matching response.
func (rc *RunnerClient) Call(ctx context.Context, method string, params any, out any) error {
	rc.callMu.Lock()
	defer rc.callMu.Unlock()

	if rc.closed.Load() {
		return errors.New("runner client is closed")
	}

	reqID := IntID(rc.nextID.Add(1))
	req, err := NewRequest(reqID, method, params)
	if err != nil {
		return err
	}
	if err := rc.writer.WriteFrame(req); err != nil {
		return fmt.Errorf("write %s request: %w", method, err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case res, ok := <-rc.frames:
		if !ok {
			stderrMsg := strings.TrimSpace(rc.stderrBuf.String())
			if stderrMsg != "" {
				return fmt.Errorf("read %s response: %w (stderr: %s)", method, io.EOF, stderrMsg)
			}
			return fmt.Errorf("read %s response: %w", method, io.EOF)
		}
		if res.err != nil {
			stderrMsg := strings.TrimSpace(rc.stderrBuf.String())
			if stderrMsg != "" {
				return fmt.Errorf("read %s response: %w (stderr: %s)", method, res.err, stderrMsg)
			}
			return fmt.Errorf("read %s response: %w", method, res.err)
		}
		if !res.frame.ID.Equal(reqID) {
			return fmt.Errorf("mismatched response id: got %+v, want %+v", res.frame.ID, reqID)
		}
		if res.kind == FrameErrorResponse {
			return res.frame.Error
		}
		if out != nil {
			if err := json.Unmarshal(res.frame.Result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	}
}

// Close closes stdin, drains pipe readers before cmd.Wait per os/exec contract,
// and waits for vask-runner to exit.
func (rc *RunnerClient) Close() error {
	if !rc.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(rc.done)
	_ = rc.stdin.Close()
	rc.pipeWg.Wait()
	err := rc.cmd.Wait()
	rc.watchWg.Wait()
	return err
}
