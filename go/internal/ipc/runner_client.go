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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

type rpcResult struct {
	frame *Frame
	kind  FrameKind
	err   error
}

// outputSink dispatches streaming exec.output notifications in strict arrival order
// without blocking the client's frame reader goroutine.
type outputSink struct {
	mu      sync.Mutex
	closed  bool
	discard bool
	queue   []ExecOutputParams
	cond    *sync.Cond
	done    chan struct{}
}

func newOutputSink(handler func(ExecOutputParams)) *outputSink {
	s := &outputSink{
		done: make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	go func() {
		defer close(s.done)
		for {
			s.mu.Lock()
			for len(s.queue) == 0 && !s.closed {
				s.cond.Wait()
			}
			if s.discard || (s.closed && len(s.queue) == 0) {
				s.queue = nil
				s.mu.Unlock()
				return
			}
			batch := s.queue
			s.queue = nil
			s.mu.Unlock()

			for _, item := range batch {
				s.mu.Lock()
				drop := s.discard
				s.mu.Unlock()
				if drop {
					return
				}
				handler(item)
			}
		}
	}()
	return s
}

func (s *outputSink) push(p ExecOutputParams) {
	s.mu.Lock()
	if !s.closed && !s.discard {
		s.queue = append(s.queue, p)
		s.cond.Signal()
	}
	s.mu.Unlock()
}

func (s *outputSink) closeAndDrain() {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
	<-s.done
}

func (s *outputSink) closeDiscard() {
	s.mu.Lock()
	s.closed = true
	s.discard = true
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	<-s.done
}

// RunnerClient manages a spawned vask-runner subprocess over NDJSON stdio pipes.
// It supports concurrent RPC requests (such as exec.cancel while exec.run is active)
// and per-call streaming exec.output notifications.
type RunnerClient struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writer    *NDJSONWriter
	reader    *NDJSONReader
	stderrBuf lockedBuffer

	pipeWg  sync.WaitGroup
	watchWg sync.WaitGroup
	done    chan struct{}

	closeMu sync.RWMutex
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult
	readDead  bool
	readErr   error

	sinksMu          sync.Mutex
	sinks            map[string]*outputSink
	violationHandler func(SandboxViolationParams)

	nextID atomic.Int64
	closed atomic.Bool
}

// StartRunner spawns vask-runner with a sanitized environment and stdio NDJSON pipes.
// The provided ctx governs the long-lived runner process lifetime (separate from per-RPC
// call timeouts passed to Initialize, Ping, ExecRun, or Call).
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
		_ = stdin.Close()
		return nil, fmt.Errorf("create runner stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("create runner stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("start runner %q: %w", binaryPath, err)
	}

	rc := &RunnerClient{
		cmd:     cmd,
		stdin:   stdin,
		writer:  NewNDJSONWriter(stdin),
		reader:  NewNDJSONReader(stdout),
		done:    make(chan struct{}),
		pending: make(map[string]chan rpcResult),
		sinks:   make(map[string]*outputSink),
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
	go rc.readLoop()

	if ctx.Done() != nil {
		rc.watchWg.Add(1)
		go func() {
			defer rc.watchWg.Done()
			select {
			case <-ctx.Done():
				// Close stdin first so vask-runner sees EOF and cleanly terminates active child
				// process groups via shutdown_all() before falling back to SIGKILL.
				rc.closeMu.Lock()
				alreadyClosed := rc.closed.Load()
				if !alreadyClosed {
					_ = rc.stdin.Close()
				}
				rc.closeMu.Unlock()
				if alreadyClosed {
					return
				}

				timer := time.NewTimer(250 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-rc.done:
					return
				case <-timer.C:
				}

				rc.closeMu.Lock()
				if !rc.closed.Load() && cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				rc.closeMu.Unlock()
			case <-rc.done:
			}
		}()
	}

	return rc, nil
}

func (rc *RunnerClient) readLoop() {
	defer rc.pipeWg.Done()
	for {
		f, k, rerr := rc.reader.ReadFrame()
		if rerr != nil {
			rc.failAllPending(rerr)
			return
		}
		if k == FrameNotification {
			rc.dispatchNotification(f)
			continue
		}
		key, ok := rpcIDKey(f.ID)
		if !ok {
			continue
		}
		rc.pendingMu.Lock()
		ch, exists := rc.pending[key]
		if exists {
			delete(rc.pending, key)
		}
		rc.pendingMu.Unlock()
		if exists {
			ch <- rpcResult{frame: f, kind: k}
		}
	}
}

func (rc *RunnerClient) failAllPending(err error) {
	rc.pendingMu.Lock()
	rc.readDead = true
	rc.readErr = err
	waiting := make([]chan rpcResult, 0, len(rc.pending))
	for k, ch := range rc.pending {
		waiting = append(waiting, ch)
		delete(rc.pending, k)
	}
	rc.pendingMu.Unlock()

	for _, ch := range waiting {
		ch <- rpcResult{err: err}
	}
}

func (rc *RunnerClient) dispatchNotification(f *Frame) {
	switch f.Method {
	case "exec.output":
		var out ExecOutputParams
		if err := json.Unmarshal(f.Params, &out); err != nil {
			return
		}
		rc.sinksMu.Lock()
		sink := rc.sinks[out.CallID]
		rc.sinksMu.Unlock()
		if sink != nil {
			sink.push(out)
		}
	case "sandbox.violation":
		var v SandboxViolationParams
		if err := json.Unmarshal(f.Params, &v); err != nil {
			return
		}
		rc.sinksMu.Lock()
		handler := rc.violationHandler
		rc.sinksMu.Unlock()
		if handler != nil {
			handler(v)
		}
	}
}

// SetViolationHandler registers an optional callback for `sandbox.violation` notifications.
// The callback executes on the client's reader loop and must not block or call Close()/RPC methods synchronously.
func (rc *RunnerClient) SetViolationHandler(fn func(SandboxViolationParams)) {
	rc.sinksMu.Lock()
	rc.violationHandler = fn
	rc.sinksMu.Unlock()
}

func rpcIDKey(id RpcID) (string, bool) {
	if n, ok := id.Int64(); ok {
		return "i:" + strconv.FormatInt(n, 10), true
	}
	if s, ok := id.String(); ok {
		return "s:" + s, true
	}
	return "", false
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

// FSRead executes `fs.read` against vask-runner.
func (rc *RunnerClient) FSRead(ctx context.Context, params FSReadParams) (*FSReadResult, error) {
	var result FSReadResult
	if err := rc.Call(ctx, "fs.read", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// FSList executes `fs.list` against vask-runner.
func (rc *RunnerClient) FSList(ctx context.Context, params FSListParams) (*FSListResult, error) {
	var result FSListResult
	if err := rc.Call(ctx, "fs.list", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// FSSearch executes `fs.search` against vask-runner.
func (rc *RunnerClient) FSSearch(ctx context.Context, params FSSearchParams) (*FSSearchResult, error) {
	var result FSSearchResult
	if err := rc.Call(ctx, "fs.search", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// FSPatch executes `fs.patch` against vask-runner.
func (rc *RunnerClient) FSPatch(ctx context.Context, params FSPatchParams) (*FSPatchResult, error) {
	var result FSPatchResult
	if err := rc.Call(ctx, "fs.patch", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ExecCancel sends `exec.cancel` to cancel an in-flight `exec.run` process group.
func (rc *RunnerClient) ExecCancel(ctx context.Context, params ExecCancelParams) (*ExecCancelResult, error) {
	var result ExecCancelResult
	if err := rc.Call(ctx, "exec.cancel", params, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ExecRun runs a sandboxed command via `exec.run` and dispatches incoming `exec.output`
// notifications to `onOutput` concurrently until completion or cancellation.
func (rc *RunnerClient) ExecRun(
	ctx context.Context,
	params ExecRunParams,
	onOutput func(ExecOutputParams),
) (*ExecRunResult, error) {
	if params.CallID == "" {
		return nil, errors.New("exec.run callId must not be empty")
	}
	var sink *outputSink
	if onOutput != nil {
		sink = newOutputSink(onOutput)
		rc.sinksMu.Lock()
		if _, exists := rc.sinks[params.CallID]; exists {
			rc.sinksMu.Unlock()
			sink.closeDiscard()
			return nil, fmt.Errorf("exec.run callId %q already has an active output stream", params.CallID)
		}
		rc.sinks[params.CallID] = sink
		rc.sinksMu.Unlock()
	}

	cleanupSink := func(drain bool) {
		if sink == nil {
			return
		}
		rc.sinksMu.Lock()
		delete(rc.sinks, params.CallID)
		rc.sinksMu.Unlock()
		if drain {
			sink.closeAndDrain()
		} else {
			sink.closeDiscard()
		}
	}

	var result ExecRunResult
	err := rc.Call(ctx, "exec.run", params, &result)
	if err != nil {
		cleanupSink(false)
		// If caller's ctx was canceled while the runner is still alive, issue a best-effort
		// exec.cancel so the child process group terminates promptly.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			rc.closeMu.RLock()
			if !rc.closed.Load() && params.CallID != "" {
				rc.watchWg.Add(1)
				go func(callID string) {
					defer rc.watchWg.Done()
					cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_, _ = rc.ExecCancel(cctx, ExecCancelParams{
						CallID:  callID,
						GraceMs: 2000,
					})
				}(params.CallID)
			}
			rc.closeMu.RUnlock()
		}
		return nil, err
	}

	cleanupSink(true)
	return &result, nil
}

// Call sends a JSON-RPC 2.0 request and awaits its matching response concurrently.
func (rc *RunnerClient) Call(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rc.closed.Load() {
		return errors.New("runner client is closed")
	}

	reqID := IntID(rc.nextID.Add(1))
	key, _ := rpcIDKey(reqID)
	req, err := NewRequest(reqID, method, params)
	if err != nil {
		return err
	}

	ch := make(chan rpcResult, 1)
	rc.pendingMu.Lock()
	if rc.readDead {
		deadErr := rc.readErr
		rc.pendingMu.Unlock()
		return rc.formatReadError(method, deadErr)
	}
	rc.pending[key] = ch
	rc.pendingMu.Unlock()

	rc.writeMu.Lock()
	writeErr := rc.writer.WriteFrame(req)
	rc.writeMu.Unlock()
	if writeErr != nil {
		rc.pendingMu.Lock()
		delete(rc.pending, key)
		rc.pendingMu.Unlock()
		return fmt.Errorf("write %s request: %w", method, writeErr)
	}

	select {
	case <-ctx.Done():
		rc.pendingMu.Lock()
		delete(rc.pending, key)
		rc.pendingMu.Unlock()
		return ctx.Err()
	case <-rc.done:
		rc.pendingMu.Lock()
		delete(rc.pending, key)
		rc.pendingMu.Unlock()
		return errors.New("runner client is closed")
	case res := <-ch:
		if rc.closed.Load() {
			return errors.New("runner client is closed")
		}
		if res.err != nil {
			return rc.formatReadError(method, res.err)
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

func (rc *RunnerClient) formatReadError(method string, err error) error {
	if err == nil {
		err = io.EOF
	}
	stderrMsg := strings.TrimSpace(rc.stderrBuf.String())
	if stderrMsg != "" {
		return fmt.Errorf("read %s response: %w (stderr: %s)", method, err, stderrMsg)
	}
	return fmt.Errorf("read %s response: %w", method, err)
}

// Close closes stdin, drains pipe readers before cmd.Wait per os/exec contract,
// and waits for vask-runner and any background watchers to exit.
func (rc *RunnerClient) Close() error {
	rc.closeMu.Lock()
	if !rc.closed.CompareAndSwap(false, true) {
		rc.closeMu.Unlock()
		return nil
	}
	close(rc.done)
	_ = rc.stdin.Close()
	rc.closeMu.Unlock()

	// Wait for background watchers (which may touch cmd.Process) BEFORE cmd.Wait() reaps it.
	rc.watchWg.Wait()
	rc.pipeWg.Wait()
	return rc.cmd.Wait()
}
