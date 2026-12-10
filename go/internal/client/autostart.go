package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const defaultStartTimeout = 5 * time.Second

// DaemonLaunchOptions configures connecting to or auto-starting vaskd.
type DaemonLaunchOptions struct {
	SocketPath           string
	DataDir              string
	ConfigDir            string
	RunnerBin            string
	AllowDegradedSandbox bool
	AllowEnvFallback     bool
	OllamaBaseURL        string
	OpenAIBaseURL        string
	GeminiBaseURL        string
	WebAddr              string
	WebAllowRemote       bool
	LogPath              string
	DaemonBin            string
	NoAutostart          bool
	StartTimeout         time.Duration
}

// DaemonInfo describes the live status of vaskd.
type DaemonInfo struct {
	Running    bool
	SocketPath string
	PID        int
	UptimeMs   int64
}

// ResolveDaemonBinary locates the vaskd executable by checking explicit override,
// VASKD_BIN, sibling executable directory, ./bin/vaskd, and PATH.
func ResolveDaemonBinary(explicit string) (string, error) {
	candidates := make([]string, 0, 5)
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if env := os.Getenv("VASKD_BIN"); env != "" {
		candidates = append(candidates, env)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "vaskd"))
	}
	candidates = append(candidates, filepath.Join(".", "bin", "vaskd"))

	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			abs, aerr := filepath.Abs(cand)
			if aerr == nil {
				return abs, nil
			}
			return cand, nil
		}
	}

	if pathBin, err := exec.LookPath("vaskd"); err == nil {
		return pathBin, nil
	}
	return "", errors.New("could not locate vaskd binary (checked executable dir, ./bin/vaskd, and PATH)")
}

// EnsureDaemonRunning connects to an already-running vaskd or starts it detached
// in the background and polls `daemon.ping` with bounded backoff until ready.
func EnsureDaemonRunning(ctx context.Context, opts DaemonLaunchOptions) (*Client, error) {
	sock := opts.SocketPath
	if sock == "" {
		sock = DefaultSocketPath()
	}

	if c, _, err := WaitPing(ctx, sock, 400*time.Millisecond); err == nil {
		return c, nil
	} else if opts.NoAutostart {
		return nil, fmt.Errorf("vaskd is not running at %s (--no-autostart): %w", sock, err)
	}

	// Serialize concurrent CLI autostart attempts so only one process spawns vaskd.
	if unlock, lockErr := acquireAutostartLock(sock); lockErr == nil {
		defer unlock()
		if c, _, err := WaitPing(ctx, sock, 400*time.Millisecond); err == nil {
			return c, nil
		}
	}

	waitCh, logPath, err := spawnDetachedDaemon(opts, sock)
	if err != nil {
		return nil, err
	}

	timeout := opts.StartTimeout
	if timeout <= 0 {
		timeout = defaultStartTimeout
	}
	deadline := time.Now().Add(timeout)
	backoff := 25 * time.Millisecond
	var lastErr error

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		select {
		case exitErr := <-waitCh:
			if c, _, pingErr := WaitPing(ctx, sock, 300*time.Millisecond); pingErr == nil {
				return c, nil
			}
			if exitErr != nil {
				return nil, fmt.Errorf("vaskd exited during startup (%v); see %s", exitErr, logPath)
			}
			return nil, fmt.Errorf("vaskd exited unexpectedly during startup; see %s", logPath)
		default:
		}

		c, _, err := WaitPing(ctx, sock, 300*time.Millisecond)
		if err == nil {
			return c, nil
		}
		lastErr = err

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("timed out waiting for vaskd at %s (%v); see %s", sock, lastErr, logPath)
		}
		sleep := backoff
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case exitErr := <-waitCh:
			timer.Stop()
			if c, _, pingErr := WaitPing(ctx, sock, 300*time.Millisecond); pingErr == nil {
				return c, nil
			}
			if exitErr != nil {
				return nil, fmt.Errorf("vaskd exited during startup (%v); see %s", exitErr, logPath)
			}
			return nil, fmt.Errorf("vaskd exited unexpectedly during startup; see %s", logPath)
		case <-timer.C:
		}
		if backoff < 250*time.Millisecond {
			backoff *= 2
			if backoff > 250*time.Millisecond {
				backoff = 250 * time.Millisecond
			}
		}
	}
}

func acquireAutostartLock(sock string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(sock+".autostart.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

func spawnDetachedDaemon(opts DaemonLaunchOptions, sock string) (<-chan error, string, error) {
	daemonBin, err := ResolveDaemonBinary(opts.DaemonBin)
	if err != nil {
		return nil, "", err
	}

	logPath := opts.LogPath
	if logPath == "" {
		logPath = DefaultLogPath()
	}
	logDir := filepath.Dir(logPath)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, "", fmt.Errorf("create vaskd log dir %q: %w", logDir, err)
	}
	if err := os.Chmod(logDir, 0o700); err != nil {
		return nil, "", fmt.Errorf("chmod vaskd log dir %q: %w", logDir, err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("open vaskd log %q: %w", logPath, err)
	}

	args := []string{"--socket", sock}
	if opts.DataDir != "" {
		args = append(args, "--data-dir", opts.DataDir)
	}
	if opts.ConfigDir != "" {
		args = append(args, "--config-dir", opts.ConfigDir)
	}
	if opts.RunnerBin != "" {
		args = append(args, "--runner-bin", opts.RunnerBin)
	}
	if opts.AllowDegradedSandbox {
		args = append(args, "--allow-degraded-sandbox")
	}
	if opts.AllowEnvFallback {
		args = append(args, "--allow-env-fallback")
	}
	if opts.OllamaBaseURL != "" {
		args = append(args, "--ollama-base-url", opts.OllamaBaseURL)
	}
	if opts.OpenAIBaseURL != "" {
		args = append(args, "--openai-base-url", opts.OpenAIBaseURL)
	}
	if opts.GeminiBaseURL != "" {
		args = append(args, "--gemini-base-url", opts.GeminiBaseURL)
	}
	if opts.WebAddr != "" {
		args = append(args, "--web-addr", opts.WebAddr)
	}
	if opts.WebAllowRemote {
		args = append(args, "--web-allow-remote")
	}

	cmd := exec.Command(daemonBin, args...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &unix.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, logPath, fmt.Errorf("start vaskd %q: %w", daemonBin, err)
	}
	// Child holds its own duplicated FD; close parent's handle immediately.
	_ = logFile.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	return waitCh, logPath, nil
}

// ReadDaemonPID reads the PID file corresponding to socketPath, returning 0 if absent/invalid.
func ReadDaemonPID(socketPath string) int {
	raw, err := os.ReadFile(PIDPath(socketPath))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// GetDaemonStatus probes vaskd via `daemon.ping` and returns its live status and PID.
func GetDaemonStatus(ctx context.Context, socketPath string) DaemonInfo {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	info := DaemonInfo{
		SocketPath: socketPath,
		PID:        ReadDaemonPID(socketPath),
	}
	c, res, err := WaitPing(ctx, socketPath, 500*time.Millisecond)
	if err != nil {
		return info
	}
	_ = c.Close()
	info.Running = res.OK
	info.UptimeMs = res.UptimeMs
	return info
}

// StopDaemon gracefully terminates a running vaskd via SIGTERM using its PID file
// and waits up to 5 seconds for shutdown.
func StopDaemon(ctx context.Context, socketPath string) (stopped bool, pid int, err error) {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	pid = ReadDaemonPID(socketPath)
	if pid <= 0 {
		// Verify whether socket is responding without a PID file.
		if c, _, pingErr := WaitPing(ctx, socketPath, 300*time.Millisecond); pingErr == nil {
			_ = c.Close()
			return false, 0, fmt.Errorf("vaskd is running at %s without a valid pid file (%s)", socketPath, PIDPath(socketPath))
		}
		return false, 0, nil
	}

	alive, err := isProcessAlive(pid)
	if err != nil {
		return false, pid, fmt.Errorf("probe vaskd pid %d: %w", pid, err)
	}
	if !alive {
		_ = os.Remove(PIDPath(socketPath))
		return false, pid, nil
	}

	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, pid, nil
		}
		return false, pid, fmt.Errorf("send SIGTERM to vaskd pid %d: %w", pid, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false, pid, ctx.Err()
		}
		alive, err := isProcessAlive(pid)
		if err == nil && !alive {
			return true, pid, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false, pid, fmt.Errorf("timed out waiting for vaskd pid %d to exit", pid)
}

func isProcessAlive(pid int) (bool, error) {
	if err := syscall.Kill(pid, 0); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, err
	}
	// On Linux containers where PID 1 does not reap reparented children,
	// a terminated daemon remains as a zombie ('Z') where kill(pid, 0) still succeeds.
	statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return true, nil
	}
	stat := string(statBytes)
	if idx := strings.LastIndexByte(stat, ')'); idx >= 0 && idx+2 < len(stat) {
		state := stat[idx+2]
		if state == 'Z' || state == 'X' {
			return false, nil
		}
	}
	return true, nil
}
