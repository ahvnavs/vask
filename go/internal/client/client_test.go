package client

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"errors"
	"github.com/vask-ai/vask/internal/ipc"
	"strconv"
)

func TestClientConcurrentCallsAndBoundedEventOverflow(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "test.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		r := ipc.NewNDJSONReader(conn)
		w := ipc.NewNDJSONWriter(conn)

		for {
			f, kind, err := r.ReadFrame()
			if err != nil {
				return
			}
			if kind != ipc.FrameRequest {
				continue
			}
			switch f.Method {
			case "flood.events":
				// Send more notifications than eventChannelCapacity without reader draining,
				// then send the RPC response to verify readLoop never stalls.
				for i := 0; i < eventChannelCapacity+128; i++ {
					payload, _ := json.Marshal(map[string]any{"channel": "text", "delta": "x"})
					n, _ := ipc.NewNotification("event.emitted", ipc.EventEmittedParams{
						SessionID: "ses_1",
						Seq:       int64(i + 1),
						TsUnixMs:  time.Now().UnixMilli(),
						Type:      "assistant.delta",
						Payload:   payload,
					})
					_ = w.WriteFrame(n)
				}
				hb, _ := ipc.NewNotification("daemon.heartbeat", ipc.DaemonHeartbeatParams{
					TsUnixMs:       time.Now().UnixMilli(),
					ActiveSessions: 1,
				})
				_ = w.WriteFrame(hb)
				resp, _ := ipc.NewResponse(f.ID, ipc.DaemonPingResult{OK: true, UptimeMs: 42})
				_ = w.WriteFrame(resp)
			case "daemon.ping":
				resp, _ := ipc.NewResponse(f.ID, ipc.DaemonPingResult{OK: true, UptimeMs: 99})
				_ = w.WriteFrame(resp)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	var res ipc.DaemonPingResult
	if err := c.Call(ctx, "flood.events", struct{}{}, &res); err != nil {
		t.Fatalf("flood.events RPC failed while event buffer full: %v", err)
	}
	if !res.OK || res.UptimeMs != 42 {
		t.Fatalf("unexpected flood.events result: %+v", res)
	}
	if c.DroppedEvents() == 0 {
		t.Fatalf("expected dropped events > 0 when event channel was unconsumed")
	}

	read := 0
	events := c.Events()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				events = nil
			} else {
				read++
			}
		case <-ctx.Done():
			t.Fatal("event overflow left the consumer blocked")
		}
		if events == nil {
			break
		}
	}
	if read != eventChannelCapacity {
		t.Fatalf("drained %d events, want %d", read, eventChannelCapacity)
	}

	// Concurrent pings should succeed cleanly after closing the event feed.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := c.Ping(ctx)
			if err != nil || !p.OK {
				t.Errorf("concurrent ping failed: %v, %+v", err, p)
			}
		}()
	}
	wg.Wait()

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Events channel must close cleanly on Close().
	drainTimer := time.NewTimer(2 * time.Second)
	defer drainTimer.Stop()
	for {
		select {
		case _, ok := <-c.Events():
			if !ok {
				<-serverDone
				return
			}
		case <-drainTimer.C:
			t.Fatal("timed out waiting for Events() channel to close")
		}
	}
}

func TestEnsureDaemonRunningNoAutostartAndAutostartLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux UDS daemon lifecycle test requires Linux")
	}

	tmp := t.TempDir()
	sockPath := filepath.Join(tmp, "vaskd.sock")
	dataDir := filepath.Join(tmp, "data")
	cfgDir := filepath.Join(tmp, "config")
	logPath := filepath.Join(tmp, "state", "vaskd.log")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. --no-autostart must fail fast when socket is absent.
	if _, err := EnsureDaemonRunning(ctx, DaemonLaunchOptions{
		SocketPath:  sockPath,
		NoAutostart: true,
	}); err == nil {
		t.Fatal("expected error when NoAutostart is true and vaskd is not running")
	}

	// Build vaskd binary into temp dir for autostart test.
	goRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve go root: %v", err)
	}
	vaskdBin := filepath.Join(tmp, "vaskd")
	buildCmd := exec.Command("go", "build", "-o", vaskdBin, "./cmd/vaskd")
	buildCmd.Dir = goRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build vaskd: %v\n%s", err, string(out))
	}

	// 2. Autostart should spawn vaskd detached and return a healthy client.
	c, err := EnsureDaemonRunning(ctx, DaemonLaunchOptions{
		SocketPath:           sockPath,
		DataDir:              dataDir,
		ConfigDir:            cfgDir,
		LogPath:              logPath,
		DaemonBin:            vaskdBin,
		AllowDegradedSandbox: true,
	})
	if err != nil {
		t.Fatalf("EnsureDaemonRunning: %v", err)
	}
	initRes, err := c.Initialize(ctx, "vask-test", "0.1.0")
	if err != nil {
		_ = c.Close()
		t.Fatalf("Initialize: %v", err)
	}
	if initRes.ProtocolVersion != ipc.ProtocolVersion {
		_ = c.Close()
		t.Fatalf("unexpected protocolVersion %q", initRes.ProtocolVersion)
	}
	_ = c.Close()

	// Verify log file was created with 0600 permissions.
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat vaskd.log: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 log permissions, got %o", info.Mode().Perm())
	}

	status := GetDaemonStatus(ctx, sockPath)
	if !status.Running || status.PID <= 0 {
		t.Fatalf("expected running daemon status with PID, got %+v", status)
	}

	stopped, pid, err := StopDaemon(ctx, sockPath)
	if err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if !stopped || pid != status.PID {
		t.Fatalf("expected StopDaemon to stop pid %d, got stopped=%v pid=%d", status.PID, stopped, pid)
	}

	statusAfter := GetDaemonStatus(ctx, sockPath)
	if statusAfter.Running {
		t.Fatalf("expected daemon to be stopped, got %+v", statusAfter)
	}
}

func TestStopDaemonRefusesUnverifiedPID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.sock")
	process := exec.Command("sleep", "20")
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	}()
	if err := os.WriteFile(PIDPath(path), []byte(strconv.Itoa(process.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if stopped, _, err := StopDaemon(t.Context(), path); stopped || err == nil {
		t.Fatalf("unverified daemon stop = %v, %v", stopped, err)
	}
}

func TestAutostartLockRespectsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vaskd.sock")
	unlock, err := acquireAutostartLock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if second, err := acquireAutostartLock(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		if second != nil {
			second()
		}
		t.Fatalf("competing autostart lock error = %v", err)
	}
}

func TestStaleSocketCleanupRefusesLiveListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vaskd.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if removed, err := RemoveStaleDaemonSocket(t.Context(), path); removed || err == nil {
		t.Fatalf("removed=%v, err=%v for live socket", removed, err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("live socket was modified: %v, %v", info, err)
	}
}
