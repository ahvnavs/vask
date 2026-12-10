package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vask-ai/vask/internal/ipc"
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
	unlock, err := acquireAutostartLock(ctx, sock)
	if err != nil {
		return nil, fmt.Errorf("acquire daemon startup lock: %w", err)
	}
	defer unlock()
	if c, _, err := WaitPing(ctx, sock, 400*time.Millisecond); err == nil {
		return c, nil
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

func acquireAutostartLock(ctx context.Context, sock string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return nil, err
	}
	fd, err := unix.Open(sock+".autostart.lock", unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return func() { _ = unix.Close(fd) }, nil
		} else if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = unix.Close(fd)
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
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
	fd, err := unix.Open(PIDPath(socketPath), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return 0
	}
	f := os.NewFile(uintptr(fd), PIDPath(socketPath))
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64 {
		return 0
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(raw) > 64 {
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

// RemoveStaleDaemonSocket checks the endpoint under the daemon lock before removal.
func RemoveStaleDaemonSocket(ctx context.Context, socketPath string) (bool, error) {
	if _, err := os.Lstat(socketPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	fd, err := unix.Open(socketPath+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, fmt.Errorf("daemon lock is unavailable: %w", err)
	}
	return ipc.RemoveStaleSocket(ctx, socketPath)
}

// StopDaemon verifies the server's process identity before requesting shutdown.
func StopDaemon(ctx context.Context, socketPath string) (stopped bool, pid int, err error) {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	pid = ReadDaemonPID(socketPath)
	if pid <= 0 {
		if c, _, pingErr := WaitPing(ctx, socketPath, 300*time.Millisecond); pingErr == nil {
			_ = c.Close()
			return false, 0, fmt.Errorf("vaskd is running at %s without a valid pid file (%s)", socketPath, PIDPath(socketPath))
		}
		return false, 0, ctx.Err()
	}

	pidfd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return false, pid, nil
	}
	if err != nil {
		return false, pid, fmt.Errorf("open daemon process descriptor for pid %d: %w", pid, err)
	}
	defer unix.Close(pidfd)

	c, _, err := WaitPing(ctx, socketPath, 500*time.Millisecond)
	if err != nil {
		return false, pid, fmt.Errorf("could not verify daemon at %s for pid %d: %w", socketPath, pid, err)
	}
	cred, err := unixPeerCredentials(c.conn)
	_ = c.Close()
	if err != nil {
		return false, pid, err
	}
	if int(cred.Pid) != pid || int(cred.Uid) != os.Getuid() {
		return false, pid, fmt.Errorf("daemon peer credentials do not match pid file %s", PIDPath(socketPath))
	}

	if err := unix.PidfdSendSignal(pidfd, unix.SIGTERM, nil, 0); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return false, pid, nil
		}
		return false, pid, fmt.Errorf("send SIGTERM to vaskd pid %d: %w", pid, err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for waitCtx.Err() == nil {
		n, err := unix.Poll(fds, 50)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return false, pid, fmt.Errorf("wait for vaskd pid %d: %w", pid, err)
		}
		if n > 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0 {
			return true, pid, nil
		}
	}
	return false, pid, fmt.Errorf("waiting for vaskd pid %d to exit: %w", pid, waitCtx.Err())
}

func unixPeerCredentials(conn net.Conn) (*unix.Ucred, error) {
	peer, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, errors.New("daemon connection is not a Unix socket")
	}
	raw, err := peer.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	return cred, sockErr
}
