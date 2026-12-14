package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/mcpclient"
	"github.com/vask-ai/vask/internal/store"
	"github.com/vask-ai/vask/internal/vault"
	"github.com/vask-ai/vask/internal/version"
	"github.com/vask-ai/vask/internal/web"
)

var (
	DaemonVersion = version.Version
	DaemonCommit  = version.Commit
)

const (
	clientOutboundBufferSize = 256
	heartbeatInterval        = 15 * time.Second
)

// Config configures a Daemon instance.
type Config struct {
	SocketPath            string
	DataDir               string
	ConfigDir             string
	RunnerBin             string
	AllowDegradedSandbox  bool
	OllamaBaseURL         string
	OpenAIBaseURL         string
	GeminiBaseURL         string
	AllowEnvFallback      bool
	WebAddr               string
	HasWebAddr            bool
	WebAllowRemote        bool
	HasWebAllowRemote     bool
	WebTokenPath          string
	HTTPClient            *http.Client
	SchedulerTickInterval time.Duration
}

type violationNotice struct {
	workspaceRoot string
	violation     ipc.SandboxViolationParams
}

// Daemon hosts the vaskd control plane: SQLite store, encrypted vault, LLM router,
// per-workspace vask-runner pool, session actors, and UDS JSON-RPC 2.0 server.
type Daemon struct {
	cfg                  Config
	store                *store.Store
	vault                *vault.Vault
	redactor             *vault.Redactor
	router               *llm.Router
	runners              *RunnerPool
	mcp                  *mcpclient.Manager
	allowDegradedSandbox bool
	startTime            time.Time

	ctx    context.Context
	cancel context.CancelFunc

	wgMu    sync.RWMutex
	closing bool
	wg      sync.WaitGroup

	violationCh chan violationNotice

	sessionsMu sync.Mutex
	sessions   map[string]*sessionActor

	clientsMu sync.Mutex
	clients   map[*clientConn]struct{}

	listener         net.Listener
	lockFile         *os.File
	ownsSocket       bool
	pidPath          string
	defaultWorkspace string

	webMu  sync.Mutex
	webSrv *web.Server

	subagentWaitersMu sync.Mutex
	subagentWaiters   map[string]chan subagentOutcome

	ragMu    sync.Mutex
	ragLocks map[string]*sync.Mutex
}

// New initializes all vaskd subsystems without yet binding the Unix socket.
func New(parentCtx context.Context, cfg Config) (*Daemon, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir()
	}
	if cfg.ConfigDir == "" {
		cfg.ConfigDir = DefaultConfigDir()
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocketPath()
	}
	if cfg.RunnerBin == "" {
		cfg.RunnerBin = ResolveRunnerBinary()
	}

	sockDir := filepath.Dir(cfg.SocketPath)
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir %q: %w", sockDir, err)
	}
	lockPath := cfg.SocketPath + ".lock"
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open socket lock %q: %w", lockPath, err)
	}
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("another vaskd instance holds %q: %w", lockPath, err)
	}
	releaseLock := func() {
		_ = unix.Flock(int(lf.Fd()), unix.LOCK_UN)
		_ = lf.Close()
	}

	ctx, cancel := context.WithCancel(parentCtx)

	red := vault.NewRedactor()
	vlt, err := vault.Open(cfg.ConfigDir, red)
	if err != nil {
		cancel()
		releaseLock()
		return nil, fmt.Errorf("open vault: %w", err)
	}

	dbPath := filepath.Join(cfg.DataDir, "vaskd.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		_ = vlt.Close()
		cancel()
		releaseLock()
		return nil, fmt.Errorf("open store: %w", err)
	}

	if _, err := st.RecoverInterruptedState(ctx); err != nil {
		_ = st.Close()
		_ = vlt.Close()
		cancel()
		releaseLock()
		return nil, fmt.Errorf("recover interrupted state: %w", err)
	}

	wd, _ := os.Getwd()
	if absWd, werr := filepath.Abs(wd); werr == nil {
		wd = absWd
	}

	d := &Daemon{
		cfg:                  cfg,
		store:                st,
		vault:                vlt,
		redactor:             red,
		allowDegradedSandbox: cfg.AllowDegradedSandbox,
		startTime:            time.Now(),
		ctx:                  ctx,
		cancel:               cancel,
		violationCh:          make(chan violationNotice, 64),
		sessions:             make(map[string]*sessionActor),
		clients:              make(map[*clientConn]struct{}),
		lockFile:             lf,
		defaultWorkspace:     wd,
		subagentWaiters:      make(map[string]chan subagentOutcome),
	}

	baseCfg, err := config.Load(cfg.ConfigDir, "", config.CLIOverrides{
		OllamaBaseURL:     cfg.OllamaBaseURL,
		HasOllamaBaseURL:  cfg.OllamaBaseURL != "",
		OpenAIBaseURL:     cfg.OpenAIBaseURL,
		HasOpenAIBaseURL:  cfg.OpenAIBaseURL != "",
		GeminiBaseURL:     cfg.GeminiBaseURL,
		HasGeminiBaseURL:  cfg.GeminiBaseURL != "",
		WebAddr:           cfg.WebAddr,
		HasWebAddr:        cfg.HasWebAddr || cfg.WebAddr != "",
		WebAllowRemote:    cfg.WebAllowRemote,
		HasWebAllowRemote: cfg.HasWebAllowRemote || cfg.WebAllowRemote,
	})
	if err != nil {
		_ = st.Close()
		_ = vlt.Close()
		cancel()
		releaseLock()
		return nil, fmt.Errorf("load config: %w", err)
	}

	if strings.TrimSpace(baseCfg.WebAddr) != "" {
		webSrv, werr := web.NewServer(ctx, web.Config{
			Addr:        baseCfg.WebAddr,
			AllowRemote: baseCfg.WebAllowRemote,
			TokenPath:   cfg.WebTokenPath,
		}, d)
		if werr != nil {
			_ = st.Close()
			_ = vlt.Close()
			cancel()
			releaseLock()
			return nil, fmt.Errorf("start web server: %w", werr)
		}
		d.webSrv = webSrv
	}

	d.router = llm.NewRouter(llm.RouterConfig{
		OpenAIBaseURL:    baseCfg.EffectiveOpenAIBaseURL(),
		GeminiBaseURL:    baseCfg.GeminiBaseURL,
		DefaultModel:     baseCfg.Model,
		AllowEnvFallback: cfg.AllowEnvFallback,
		HTTPClient:       cfg.HTTPClient,
		Vault:            vlt,
		Redactor:         red,
		Profiles:         baseCfg.ToLLMOverrides().Profiles,
	})

	d.runners = NewRunnerPool(ctx, cfg.RunnerBin, cfg.AllowDegradedSandbox, d.handleSandboxViolation)
	d.mcp = mcpclient.NewManager(mcpclient.ManagerConfig{
		Vault:         vlt,
		Redactor:      red,
		DaemonVersion: DaemonVersion,
		HTTPClient:    cfg.HTTPClient,
	})
	if len(baseCfg.MCPServers) > 0 {
		mcpCtx, mcpCancel := context.WithTimeout(ctx, 15*time.Second)
		d.mcp.SyncConfig(mcpCtx, "", baseCfg.MCPServers)
		mcpCancel()
	}
	d.tryGo(d.violationWorker)
	d.tryGo(d.schedulerLoop)
	return d, nil
}

func (d *Daemon) isClosing() bool {
	d.wgMu.RLock()
	c := d.closing
	d.wgMu.RUnlock()
	return c
}

func (d *Daemon) tryGo(fn func()) bool {
	d.wgMu.RLock()
	if d.closing || d.ctx.Err() != nil {
		d.wgMu.RUnlock()
		return false
	}
	d.wg.Add(1)
	d.wgMu.RUnlock()

	go func() {
		defer d.wg.Done()
		fn()
	}()
	return true
}

func (d *Daemon) handleSandboxViolation(workspaceRoot string, v ipc.SandboxViolationParams) {
	// Never block RunnerClient.readLoop; drop rather than stall runner I/O if saturated.
	select {
	case d.violationCh <- violationNotice{workspaceRoot: workspaceRoot, violation: v}:
	default:
	}
}

func (d *Daemon) violationWorker() {
	for {
		select {
		case <-d.ctx.Done():
			return
		case notice := <-d.violationCh:
			d.persistSandboxViolation(notice.workspaceRoot, notice.violation)
		}
	}
}

func (d *Daemon) persistSandboxViolation(workspaceRoot string, v ipc.SandboxViolationParams) {
	d.sessionsMu.Lock()
	actors := make([]*sessionActor, 0, len(d.sessions))
	for _, a := range d.sessions {
		actors = append(actors, a)
	}
	d.sessionsMu.Unlock()

	for _, a := range actors {
		sess, err := d.store.GetSession(d.ctx, a.sessionID)
		if err != nil {
			continue
		}
		absWS, _ := filepath.Abs(sess.WorkspaceRoot)
		if absWS == workspaceRoot && sess.ActiveTurnID != nil {
			_, _ = a.emitEvent(d.ctx, store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    *sess.ActiveTurnID,
				Type:      "security.warning",
				Payload: map[string]any{
					"code":                 "SANDBOX_VIOLATION",
					"message":              fmt.Sprintf("%s blocked: %s", v.Mechanism, v.Detail),
					"degradedCapabilities": []string{v.Mechanism},
				},
			})
		}
	}
}

// SocketPath returns the bound or configured Unix domain socket path.
func (d *Daemon) SocketPath() string {
	return d.cfg.SocketPath
}

// ListenAndServe binds the 0600 Unix domain socket with PID/flock protection and serves
// until ctx is cancelled or Close is called.
func (d *Daemon) ListenAndServe() error {
	if d.lockFile == nil {
		sockDir := filepath.Dir(d.cfg.SocketPath)
		if err := os.MkdirAll(sockDir, 0o700); err != nil {
			return fmt.Errorf("create socket dir %q: %w", sockDir, err)
		}

		lockPath := d.cfg.SocketPath + ".lock"
		lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return fmt.Errorf("open socket lock %q: %w", lockPath, err)
		}
		if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = lf.Close()
			return fmt.Errorf("another vaskd instance holds %q: %w", lockPath, err)
		}
		d.lockFile = lf
	}

	// Confirm the existing endpoint is a disconnected socket while holding the lock.
	if _, err := ipc.RemoveStaleSocket(d.ctx, d.cfg.SocketPath); err != nil {
		return fmt.Errorf("prepare daemon socket: %w", err)
	}

	ln, err := net.Listen("unix", d.cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("listen unix %q: %w", d.cfg.SocketPath, err)
	}
	if err := os.Chmod(d.cfg.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod socket %q: %w", d.cfg.SocketPath, err)
	}
	pidPath := d.cfg.SocketPath + ".pid"
	if err := writeDaemonPID(pidPath); err != nil {
		_ = ln.Close()
		return fmt.Errorf("write daemon PID: %w", err)
	}
	d.pidPath = pidPath
	d.ownsSocket = true
	d.listener = ln

	d.tryGo(func() {
		<-d.ctx.Done()
		_ = ln.Close()
	})

	for {
		conn, err := ln.Accept()
		if err != nil {
			if d.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept unix connection: %w", err)
		}
		d.handleConn(conn)
	}
}

func writeDaemonPID(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".vaskd-pid-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := fmt.Fprintln(f, os.Getpid())
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Close gracefully shuts down the UDS server, connected clients, session actors,
// runner pool, vault, and SQLite store.
func (d *Daemon) Close() error {
	d.wgMu.Lock()
	d.closing = true
	d.wgMu.Unlock()

	d.cancel()

	if d.listener != nil {
		_ = d.listener.Close()
	}

	d.clientsMu.Lock()
	for cc := range d.clients {
		cc.close()
	}
	d.clientsMu.Unlock()

	d.sessionsMu.Lock()
	for _, a := range d.sessions {
		a.mu.Lock()
		a.closed = true
		if a.activeCancel != nil {
			a.activeCancel()
		}
		a.mu.Unlock()
	}
	d.sessionsMu.Unlock()

	d.wg.Wait()

	d.webMu.Lock()
	webSrv := d.webSrv
	d.webSrv = nil
	d.webMu.Unlock()
	if webSrv != nil {
		_ = webSrv.Close()
	}

	if d.runners != nil {
		d.runners.CloseAll()
	}
	if d.mcp != nil {
		d.mcp.Close()
	}
	var errs []error
	if d.vault != nil {
		if err := d.vault.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.store != nil {
		if err := d.store.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.ownsSocket && d.pidPath != "" {
		_ = os.Remove(d.pidPath)
	}
	if d.lockFile != nil {
		_ = unix.Flock(int(d.lockFile.Fd()), unix.LOCK_UN)
		_ = d.lockFile.Close()
		d.lockFile = nil
	}
	return errors.Join(errs...)
}

func (d *Daemon) handleConn(conn net.Conn) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return
	}
	if err := verifyPeerUID(unixConn); err != nil {
		w := ipc.NewNDJSONWriter(unixConn)
		if resp, rerr := ipc.NewErrorResponse(ipc.NullID(), ipc.NewRPCError(ipc.CodeUnauthorizedPeer, err.Error())); rerr == nil {
			_ = w.WriteFrame(resp)
		}
		_ = unixConn.Close()
		return
	}

	connCtx, connCancel := context.WithCancel(d.ctx)
	cc := &clientConn{
		daemon:     d,
		conn:       unixConn,
		reader:     ipc.NewNDJSONReader(unixConn),
		writer:     ipc.NewNDJSONWriter(unixConn),
		outbound:   make(chan *ipc.Frame, clientOutboundBufferSize),
		done:       make(chan struct{}),
		connCtx:    connCtx,
		connCancel: connCancel,
		subs:       make(map[string]*clientSubscription),
	}

	d.clientsMu.Lock()
	d.clients[cc] = struct{}{}
	d.clientsMu.Unlock()

	if !d.tryGo(cc.writeLoop) || !d.tryGo(cc.heartbeatLoop) || !d.tryGo(func() {
		cc.readLoop()
		d.clientsMu.Lock()
		delete(d.clients, cc)
		d.clientsMu.Unlock()
	}) {
		cc.close()
		d.clientsMu.Lock()
		delete(d.clients, cc)
		d.clientsMu.Unlock()
	}
}

func verifyPeerUID(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("inspect peer credentials: %w", err)
	}
	var cred *unix.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("syscall control: %w", err)
	}
	if sockErr != nil {
		return fmt.Errorf("SO_PEERCRED failed: %w", sockErr)
	}
	if int(cred.Uid) != os.Getuid() {
		return fmt.Errorf("peer UID %d does not match daemon UID %d", cred.Uid, os.Getuid())
	}
	return nil
}

type clientSubscription struct {
	sub    *store.Subscription
	cancel context.CancelFunc
}

type clientConn struct {
	daemon *Daemon
	conn   *net.UnixConn
	reader *ipc.NDJSONReader
	writer *ipc.NDJSONWriter

	outbound   chan *ipc.Frame
	done       chan struct{}
	connCtx    context.Context
	connCancel context.CancelFunc
	closeOnce  sync.Once

	mu          sync.Mutex
	initialized bool
	subs        map[string]*clientSubscription
}

func (cc *clientConn) close() {
	cc.closeOnce.Do(func() {
		if cc.connCancel != nil {
			cc.connCancel()
		}
		close(cc.done)
		_ = cc.conn.Close()

		cc.mu.Lock()
		for k, cs := range cc.subs {
			cs.cancel()
			cs.sub.Close()
			delete(cc.subs, k)
		}
		cc.mu.Unlock()
	})
}

func (cc *clientConn) enqueue(frame *ipc.Frame) bool {
	select {
	case <-cc.done:
		return false
	default:
	}
	select {
	case cc.outbound <- frame:
		return true
	case <-cc.done:
		return false
	default:
		// Slow client exceeded 256-event queue; disconnect cleanly so client can reconnect via afterSeq.
		cc.close()
		return false
	}
}

func (cc *clientConn) writeLoop() {
	defer cc.close()
	for {
		select {
		case <-cc.done:
			return
		case frame := <-cc.outbound:
			if frame == nil {
				continue
			}
			if err := cc.writer.WriteFrame(frame); err != nil {
				return
			}
		}
	}
}

func (cc *clientConn) heartbeatLoop() {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-cc.done:
			return
		case <-ticker.C:
			cc.mu.Lock()
			inited := cc.initialized
			cc.mu.Unlock()
			if !inited {
				continue
			}
			cc.daemon.sessionsMu.Lock()
			active := len(cc.daemon.sessions)
			cc.daemon.sessionsMu.Unlock()

			notif, err := ipc.NewNotification("daemon.heartbeat", ipc.DaemonHeartbeatParams{
				TsUnixMs:       time.Now().UnixMilli(),
				ActiveSessions: active,
			})
			if err == nil {
				cc.enqueue(notif)
			}
		}
	}
}

func (cc *clientConn) readLoop() {
	defer cc.close()
	for {
		frame, kind, err := cc.reader.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return
			}
			code := ipc.CodeParseError
			if errors.Is(err, ipc.ErrFrameTooLarge) {
				code = ipc.CodeFrameTooLarge
			} else if errors.Is(err, ipc.ErrInvalidFrame) {
				code = ipc.CodeInvalidRequest
			}
			if errResp, rerr := ipc.NewErrorResponse(ipc.NullID(), ipc.NewRPCError(code, err.Error())); rerr == nil {
				cc.enqueue(errResp)
			}
			if errors.Is(err, ipc.ErrFrameTooLarge) {
				return
			}
			continue
		}

		if kind != ipc.FrameRequest {
			continue
		}
		cc.dispatchRequest(frame)
	}
}

func (cc *clientConn) dispatchRequest(req *ipc.Frame) {
	sendErr := func(code int, msg string) {
		if cc.daemon.redactor != nil {
			msg = cc.daemon.redactor.Redact(msg)
		}
		if f, err := ipc.NewErrorResponse(req.ID, ipc.NewRPCError(code, msg)); err == nil {
			cc.enqueue(f)
		}
	}
	sendOK := func(result any) {
		f, err := ipc.NewResponse(req.ID, result)
		if err != nil {
			sendErr(ipc.CodeInternalError, err.Error())
			return
		}
		cc.enqueue(f)
	}

	if req.Method != "initialize" && req.Method != "daemon.ping" {
		cc.mu.Lock()
		inited := cc.initialized
		cc.mu.Unlock()
		if !inited {
			sendErr(ipc.CodeInvalidRequest, "connection must call initialize first")
			return
		}
	}

	ctx := cc.daemon.ctx
	switch req.Method {
	case "initialize":
		var params ipc.InitializeClientParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !isCompatibleProtocol(params.ProtocolVersion) {
			sendErr(ipc.CodeProtocolMismatch, fmt.Sprintf("unsupported protocolVersion %q (daemon supports %s)", params.ProtocolVersion, ipc.ProtocolVersion))
			return
		}
		cc.mu.Lock()
		cc.initialized = true
		cc.mu.Unlock()
		st := cc.daemon.vault.Status()
		sendOK(ipc.InitializeClientResult{
			ProtocolVersion: ipc.ProtocolVersion,
			DaemonVersion:   DaemonVersion,
			DaemonCommit:    DaemonCommit,
			VaultUnlocked:   !st.Locked,
			VaultMode:       st.Mode,
			RunnerReady:     cc.daemon.runnerReady(),
			Capabilities: ipc.DaemonCapabilities{
				Providers: []string{string(llm.ProviderOpenAICompat), string(llm.ProviderGemini), string(llm.ProviderAnthropic)},
				MCP:       true,
				ACP:       false,
			},
		})

	case "daemon.ping":
		sendOK(ipc.DaemonPingResult{
			OK:       true,
			UptimeMs: time.Since(cc.daemon.startTime).Milliseconds(),
		})

	case "auth.status":
		st := cc.daemon.vault.Status()
		sendOK(ipc.AuthStatusResult{
			Locked:              st.Locked,
			Mode:                st.Mode,
			ConfiguredProviders: st.ConfiguredProviders,
		})

	case "auth.lock":
		var params ipc.AuthLockParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		st, err := cc.daemon.vault.Lock(params.Passphrase)
		if err != nil {
			if errors.Is(err, vault.ErrVaultLocked) {
				sendErr(ipc.CodeVaultLocked, err.Error())
				return
			}
			sendErr(ipc.CodeInternalError, err.Error())
			return
		}
		sendOK(ipc.AuthLockResult{
			Locked: st.Locked,
			Mode:   st.Mode,
		})

	case "auth.unlock":
		var params ipc.AuthUnlockParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if err := cc.daemon.vault.Unlock(params.Passphrase); err != nil {
			if errors.Is(err, vault.ErrInvalidPassphrase) {
				sendErr(ipc.CodeUnauthorizedPeer, err.Error())
				return
			}
			sendErr(ipc.CodeInternalError, err.Error())
			return
		}
		sendOK(ipc.AuthUnlockResult{Unlocked: true})

	case "auth.set", "secret.set":
		var params ipc.SecretSetParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.Key == "" {
			sendErr(ipc.CodeInvalidParams, "key must not be empty")
			return
		}
		if strings.TrimSpace(params.Value) == "" {
			sendErr(ipc.CodeInvalidParams, "secret value must not be empty")
			return
		}
		if err := cc.daemon.vault.Set(params.Key, params.Value); err != nil {
			if errors.Is(err, vault.ErrVaultLocked) {
				sendErr(ipc.CodeVaultLocked, err.Error())
				return
			}
			sendErr(ipc.CodeInternalError, err.Error())
			return
		}
		sendOK(ipc.SecretSetResult{Stored: true})

	case "session.create":
		var params ipc.SessionCreateParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.WorkspaceRoot == "" {
			sendErr(ipc.CodeInvalidParams, "workspaceRoot must not be empty")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 15*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.createSession(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "models.list":
		var params ipc.ModelsListParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 10*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.listModels(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "mcp.list":
		var params ipc.MCPListParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.listMCP(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "mcp.reload":
		var params ipc.MCPReloadParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.reloadMCP(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "mcp.call":
		var params ipc.MCPCallParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(params.Server) == "" || strings.TrimSpace(params.Tool) == "" {
			sendErr(ipc.CodeInvalidParams, "server and tool are required")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.callMCP(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "workspace.index":
		var params ipc.WorkspaceIndexParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(params.WorkspaceRoot) == "" {
			sendErr(ipc.CodeInvalidParams, "workspaceRoot must not be empty")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 120*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.indexWorkspaceRPC(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "workspace.rag_search":
		var params ipc.WorkspaceRAGSearchParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(params.WorkspaceRoot) == "" || strings.TrimSpace(params.Query) == "" {
			sendErr(ipc.CodeInvalidParams, "workspaceRoot and query are required")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 60*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.searchWorkspaceRAGRPC(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "session.compact":
		var params ipc.SessionCompactParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.SessionID == "" {
			sendErr(ipc.CodeInvalidParams, "sessionId must not be empty")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 120*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.compactSession(reqCtx, params.SessionID, params.Instructions, false, "", "")
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "session.diff":
		var params ipc.SessionDiffParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.sessionDiff(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "session.rewind", "session.rewind_file":
		var params ipc.SessionRewindParams
		if err := unmarshalParams(req.Params, &params); err != nil || (req.Method == "session.rewind_file") != (params.File != "") {
			sendErr(ipc.CodeInvalidParams, "file must be supplied only for session.rewind_file")
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.sessionRewind(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "session.export":
		var params ipc.SessionExportParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.sessionExport(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	case "session.list":
		var params ipc.SessionListParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		sessions, err := cc.daemon.store.ListSessions(ctx, params.Limit, params.Status)
		if err != nil {
			sendErr(ipc.CodeInternalError, err.Error())
			return
		}
		summaries := make([]ipc.SessionSummary, 0, len(sessions))
		for _, s := range sessions {
			summaries = append(summaries, ipc.SessionSummary{
				SessionID:     s.SessionID,
				Title:         s.Title,
				WorkspaceRoot: s.WorkspaceRoot,
				Status:        s.Status,
				LastSeq:       s.LastSeq,
				UpdatedAt:     s.UpdatedAtUnixMs,
			})
		}
		sendOK(ipc.SessionListResult{Sessions: summaries})

	case "session.attach":
		var params ipc.SessionAttachParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.SessionID == "" {
			sendErr(ipc.CodeInvalidParams, "sessionId must not be empty")
			return
		}
		subscribe := true
		if params.Subscribe != nil {
			subscribe = *params.Subscribe
		}

		if !subscribe {
			if params.AfterSeq < 0 {
				sendErr(ipc.CodeInvalidCursor, "afterSeq must be >= 0")
				return
			}
			sess, err := cc.daemon.store.GetSession(ctx, params.SessionID)
			if err != nil {
				if errors.Is(err, store.ErrSessionNotFound) {
					sendErr(ipc.CodeSessionNotFound, err.Error())
					return
				}
				sendErr(ipc.CodeInternalError, err.Error())
				return
			}
			if params.AfterSeq > sess.LastSeq {
				sendErr(ipc.CodeInvalidCursor, "afterSeq out of bounds")
				return
			}
			pending, err := cc.daemon.store.ListPendingApprovalsWithSubagents(ctx, params.SessionID)
			if err != nil {
				sendErr(ipc.CodeInternalError, err.Error())
				return
			}
			sendOK(ipc.SessionAttachResult{
				SessionID:        sess.SessionID,
				Status:           sess.Status,
				LastSeq:          sess.LastSeq,
				PendingApprovals: toPendingSummaries(pending),
				ProviderProfile:  sess.ProviderProfile,
				Model:            sess.Model,
				Mode:             sess.Mode,
				ApprovalPolicy:   sess.ApprovalPolicy,
			})
			return
		}

		sub, err := cc.daemon.store.Subscribe(ctx, params.SessionID, params.AfterSeq)
		if err != nil {
			switch {
			case errors.Is(err, store.ErrSessionNotFound):
				sendErr(ipc.CodeSessionNotFound, err.Error())
			case errors.Is(err, store.ErrInvalidCursor):
				sendErr(ipc.CodeInvalidCursor, err.Error())
			default:
				sendErr(ipc.CodeInternalError, err.Error())
			}
			return
		}

		pumpCtx, pumpCancel := context.WithCancel(cc.connCtx)
		cc.mu.Lock()
		if prev := cc.subs[params.SessionID]; prev != nil {
			prev.cancel()
			prev.sub.Close()
		}
		cc.subs[params.SessionID] = &clientSubscription{
			sub:    sub,
			cancel: pumpCancel,
		}
		cc.mu.Unlock()

		// Enqueue attach RPC response BEFORE replay/live notifications on the same FIFO channel.
		sendOK(ipc.SessionAttachResult{
			SessionID:        sub.Session.SessionID,
			Status:           sub.Session.Status,
			LastSeq:          sub.Session.LastSeq,
			PendingApprovals: toPendingSummaries(sub.PendingApprovals),
			ProviderProfile:  sub.Session.ProviderProfile,
			Model:            sub.Session.Model,
			Mode:             sub.Session.Mode,
			ApprovalPolicy:   sub.Session.ApprovalPolicy,
		})

		if !cc.daemon.tryGo(func() {
			defer pumpCancel()
			cc.pumpSubscription(pumpCtx, sub)
		}) {
			pumpCancel()
			sub.Close()
		}

	case "session.detach":
		var params ipc.SessionDetachParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.SessionID == "" {
			sendErr(ipc.CodeInvalidParams, "sessionId must not be empty")
			return
		}
		cc.mu.Lock()
		if cs := cc.subs[params.SessionID]; cs != nil {
			cs.cancel()
			cs.sub.Close()
			delete(cc.subs, params.SessionID)
		}
		cc.mu.Unlock()
		sendOK(ipc.SessionDetachResult{
			Detached:  true,
			SessionID: params.SessionID,
		})

	case "turn.submit":
		var params ipc.TurnSubmitParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.SessionID == "" || strings.TrimSpace(params.Prompt) == "" {
			sendErr(ipc.CodeInvalidParams, "sessionId and prompt are required")
			return
		}
		res, rpcErr := cc.daemon.submitTurn(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "turn.cancel", "turn.interrupt":
		var params ipc.TurnCancelParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.SessionID == "" {
			sendErr(ipc.CodeInvalidParams, "sessionId must not be empty")
			return
		}
		res, rpcErr := cc.daemon.cancelTurn(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "approval.decide", "approval.respond":
		var params ipc.ApprovalDecideParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if params.ApprovalID == "" {
			sendErr(ipc.CodeInvalidParams, "approvalId must not be empty")
			return
		}
		res, rpcErr := cc.daemon.decideApproval(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "web.status":
		sendOK(cc.daemon.webStatus())

	case "web.ensure":
		var params ipc.WebEnsureParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.ensureWebServer(params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "subagent.list":
		var params ipc.SubagentListParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.listSubagentsRPC(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "subagent.cancel":
		var params ipc.SubagentCancelParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.cancelSubagentRPC(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "schedule.create":
		var params ipc.ScheduleCreateParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.createScheduleRPC(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "schedule.list":
		var params ipc.ScheduleListParams
		if err := unmarshalOptionalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.listSchedulesRPC(ctx)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "schedule.toggle":
		var params ipc.ScheduleToggleParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.toggleScheduleRPC(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "schedule.delete":
		var params ipc.ScheduleDeleteParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		res, rpcErr := cc.daemon.deleteScheduleRPC(ctx, params)
		if rpcErr != nil {
			sendErr(rpcErr.Code, rpcErr.Message)
			return
		}
		sendOK(res)

	case "schedule.run_now":
		var params ipc.ScheduleRunNowParams
		if err := unmarshalParams(req.Params, &params); err != nil {
			sendErr(ipc.CodeInvalidParams, err.Error())
			return
		}
		if !cc.daemon.tryGo(func() {
			reqCtx, cancel := context.WithTimeout(cc.connCtx, 30*time.Second)
			defer cancel()
			res, rpcErr := cc.daemon.runScheduleNowRPC(reqCtx, params)
			if rpcErr != nil {
				sendErr(rpcErr.Code, rpcErr.Message)
				return
			}
			sendOK(res)
		}) {
			sendErr(ipc.CodeInternalError, "daemon shutting down")
		}

	default:
		sendErr(ipc.CodeMethodNotFound, fmt.Sprintf("unknown method %q", req.Method))
	}
}

func (cc *clientConn) enqueueWait(ctx context.Context, frame *ipc.Frame, dropped <-chan struct{}) bool {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-cc.done:
		return false
	case <-ctx.Done():
		return false
	case <-dropped:
		cc.close()
		return false
	case cc.outbound <- frame:
		return true
	case <-timer.C:
		cc.close()
		return false
	}
}

func (cc *clientConn) pumpSubscription(ctx context.Context, sub *store.Subscription) {
	defer sub.Close()

	emit := func(ev store.Event, allowWait bool) bool {
		notif, err := ipc.NewNotification("event.emitted", ipc.EventEmittedParams{
			SessionID: ev.SessionID,
			Seq:       ev.Seq,
			TurnID:    ev.TurnID,
			OpID:      ev.OpID,
			TsUnixMs:  ev.TsUnixMs,
			Type:      ev.Type,
			Payload:   ev.Payload,
		})
		if err != nil {
			return true
		}
		if allowWait {
			return cc.enqueueWait(ctx, notif, sub.DroppedSignal())
		}
		return cc.enqueue(notif)
	}

	lastSent := sub.ReplayMaxSeq
	for _, ev := range sub.Replay {
		if !emit(ev, true) {
			return
		}
		if ev.Seq > lastSent {
			lastSent = ev.Seq
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-cc.done:
			return
		case <-sub.DroppedSignal():
			cc.close()
			return
		case ev := <-sub.Events():
			if ev.Seq <= lastSent {
				continue
			}
			lastSent = ev.Seq
			if !emit(ev, false) {
				return
			}
		}
	}
}

func (d *Daemon) getOrCreateActor(sessionID string) *sessionActor {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	if actor := d.sessions[sessionID]; actor != nil {
		return actor
	}
	d.wgMu.RLock()
	if d.closing || d.ctx.Err() != nil {
		d.wgMu.RUnlock()
		return nil
	}
	d.wg.Add(1)
	d.wgMu.RUnlock()

	actor := newSessionActor(d, sessionID)
	d.sessions[sessionID] = actor
	go func() {
		defer d.wg.Done()
		actor.runLoop(d.ctx)
	}()
	return actor
}

func (d *Daemon) submitTurn(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, *ipc.RPCError) {
	sess, err := d.store.GetSession(ctx, params.SessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	if params.ReplyOnly && (len(params.Attachments) != 0 || params.WithMCP || params.ToolScope != "") {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "replyOnly cannot be combined with attachments, withMcp, or toolScope")
	}

	opID := params.OpID
	if opID == "" {
		opID = store.NewID("op")
	}
	var normMode string
	if strings.TrimSpace(params.Mode) != "" {
		var ok bool
		normMode, ok = config.NormalizeMode(params.Mode)
		if !ok {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("invalid mode %q (expected code, plan, architect, or ask)", params.Mode))
		}
	}
	var normToolScope string
	if strings.TrimSpace(params.ToolScope) != "" {
		var ok bool
		normToolScope, ok = config.NormalizeToolScope(params.ToolScope)
		if !ok {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("invalid toolScope %q (expected core_tools_first, core, or all)", params.ToolScope))
		}
	}
	turnID := store.NewID("trn")
	model := sess.Model
	var modelOverride string
	if params.ModelOverride != nil && *params.ModelOverride != "" {
		modelOverride = *params.ModelOverride
		model = modelOverride
	}

	if err := d.store.CreateTurn(ctx, store.Turn{
		TurnID:    turnID,
		SessionID: sess.SessionID,
		OpID:      opID,
		Prompt:    d.redactor.Redact(params.Prompt),
		Model:     model,
		Status:    "queued",
	}); err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	var depth int
	for attempt := 0; attempt < 2; attempt++ {
		actor := d.getOrCreateActor(sess.SessionID)
		if actor == nil {
			err = errors.New("daemon shutting down")
			break
		}
		depth, err = actor.enqueue(queuedOp{
			opID:          opID,
			turnID:        turnID,
			prompt:        params.Prompt,
			attachments:   params.Attachments,
			modelOverride: modelOverride,
			mode:          normMode,
			withMCP:       params.WithMCP,
			toolScope:     normToolScope,
			replyOnly:     params.ReplyOnly,
		})
		if !errors.Is(err, errActorReaped) {
			break
		}
	}
	if err != nil {
		now := time.Now().UnixMilli()
		code := ipc.CodeInternalError
		var rpcErr *ipc.RPCError
		if errors.As(err, &rpcErr) {
			code = rpcErr.Code
		}
		msg := err.Error()
		_ = d.store.UpdateTurnStatus(context.Background(), turnID, "failed", nil, &now, &code, &msg)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	return &ipc.TurnSubmitResult{
		Accepted:    true,
		OpID:        opID,
		TurnID:      turnID,
		QueuedDepth: depth,
	}, nil
}

func (d *Daemon) cancelTurn(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, *ipc.RPCError) {
	if _, err := d.store.GetSession(ctx, params.SessionID); err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	d.sessionsMu.Lock()
	actor := d.sessions[params.SessionID]
	d.sessionsMu.Unlock()

	if actor == nil {
		return &ipc.TurnCancelResult{Interrupting: false, TurnID: params.TurnID}, nil
	}
	tid, ok := actor.cancelTurn(params.TurnID)
	return &ipc.TurnCancelResult{
		Interrupting: ok,
		TurnID:       tid,
	}, nil
}

func (d *Daemon) decideApproval(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, *ipc.RPCError) {
	normDecision, ok := NormalizeApprovalDecision(params.Decision)
	if !ok {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("invalid approval decision %q", params.Decision))
	}

	ap, err := d.store.GetApproval(ctx, params.ApprovalID)
	if err != nil {
		if errors.Is(err, store.ErrApprovalNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	if params.SessionID != "" && ap.SessionID != params.SessionID {
		sub, serr := d.store.GetSubagentByChildSession(ctx, ap.SessionID)
		if serr != nil || sub == nil || sub.ParentSessionID != params.SessionID {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "approvalId does not belong to sessionId")
		}
	}
	// Tier 2 never grants blanket allow_session scope.
	if ap.Tier >= TierElevated && normDecision == "allow_session" {
		normDecision = "allow_once"
	}

	scope := "once"
	switch normDecision {
	case "allow_session":
		scope = "session"
	case "deny":
		scope = "deny"
	}

	redNote := d.redactor.Redact(params.Note)
	resolved, err := d.store.ResolveApproval(ctx, ap.ApprovalID, normDecision, scope, redNote, "local-client")
	if err != nil {
		if errors.Is(err, store.ErrApprovalResolved) {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	actor := d.getOrCreateActor(ap.SessionID)
	if actor == nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, "daemon shutting down")
	}
	_, _ = actor.emitEvent(ctx, store.AppendEventInput{
		SessionID: ap.SessionID,
		TurnID:    ap.TurnID,
		Type:      "approval.resolved",
		Payload: map[string]any{
			"approvalId": resolved.ApprovalID,
			"decision":   resolved.Decision,
			"resolvedBy": "local-client",
		},
	})
	actor.resolveApproval(resolved.ApprovalID, approvalResolution{
		Decision:   resolved.Decision,
		Note:       redNote,
		ResolvedBy: "local-client",
	})
	d.notifySubagentApprovalResolved(ctx, ap.SessionID, resolved)
	d.notifyScheduleSessionStatus(ctx, ap.SessionID, "running")

	return &ipc.ApprovalDecideResult{
		Accepted:   true,
		ApprovalID: resolved.ApprovalID,
	}, nil
}

func (d *Daemon) loadWorkspaceConfig(workspaceRoot string) (config.Config, error) {
	return config.Load(d.cfg.ConfigDir, workspaceRoot, config.CLIOverrides{
		OllamaBaseURL:    d.cfg.OllamaBaseURL,
		HasOllamaBaseURL: d.cfg.OllamaBaseURL != "",
		OpenAIBaseURL:    d.cfg.OpenAIBaseURL,
		HasOpenAIBaseURL: d.cfg.OpenAIBaseURL != "",
		GeminiBaseURL:    d.cfg.GeminiBaseURL,
		HasGeminiBaseURL: d.cfg.GeminiBaseURL != "",
	})
}

func isLocalOpenAICompatProfile(cfg config.Config, profile string) bool {
	if p, ok := cfg.Profiles[profile]; ok {
		if p.RequireAPIKey || llm.IsCloudBaseURL(p.BaseURL) {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(profile)) {
		case "lmstudio", "llamacpp", "vllm":
			return false
		}
		if strings.TrimSpace(p.BaseURL) != "" && !llm.IsLoopbackBaseURL(p.BaseURL) {
			return false
		}
		return p.Provider == "" || p.Provider == string(llm.ProviderOpenAICompat)
	}
	return profile == "" || profile == "coding" || profile == "local-only" || profile == "ollama"
}

func effectiveOllamaProbeURL(cfg config.Config) string {
	raw := strings.TrimSpace(cfg.OllamaBaseURL)
	if (raw == "" || raw == config.DefaultOllamaBaseURL) && cfg.Profiles != nil {
		if p, ok := cfg.Profiles["ollama"]; ok && strings.TrimSpace(p.BaseURL) != "" {
			raw = strings.TrimSpace(p.BaseURL)
		}
	}
	return llm.NormalizeOllamaBaseURL(raw)
}

func (d *Daemon) resolveSessionDefaults(ctx context.Context, cfg config.Config, reqProfile, reqModel string) (profile, model string) {
	profile = strings.TrimSpace(reqProfile)
	if profile == "" {
		profile = cfg.Provider
	}
	if profile == "" {
		profile = config.DefaultProvider
	}

	model = strings.TrimSpace(reqModel)
	if model != "" {
		return profile, model
	}

	// If profile matches config's default provider and an explicit model was configured, use it.
	if cfg.ExplicitModel && strings.TrimSpace(cfg.Model) != "" && (reqProfile == "" || profile == cfg.Provider) {
		return profile, cfg.Model
	}
	if p, ok := cfg.Profiles[profile]; ok && strings.TrimSpace(p.Model) != "" {
		model = p.Model
	}

	// Smart local default fallback when no explicit model override is set for a local Ollama profile.
	if !cfg.HasExplicitModelForProfile(profile) && isLocalOpenAICompatProfile(cfg, profile) {
		baseURL := cfg.EffectiveOpenAIBaseURL()
		if p, ok := cfg.Profiles[profile]; ok && strings.TrimSpace(p.BaseURL) != "" {
			baseURL = p.BaseURL
		}
		if models, reachable, err := llm.DiscoverOllamaModels(ctx, baseURL, d.cfg.HTTPClient); err == nil && reachable && len(models) > 0 {
			preferred := model
			if preferred == "" {
				preferred = "qwen2.5-coder:32b"
			}
			if selected := llm.SelectFallbackOllamaModel(models, preferred); selected != "" {
				model = selected
			}
		}
	}
	return profile, model
}

func (d *Daemon) createSession(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, *ipc.RPCError) {
	cfg, err := d.loadWorkspaceConfig(params.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}

	profile, model := d.resolveSessionDefaults(ctx, cfg, params.ProviderProfile, params.Model)
	modeArg := params.Mode
	if strings.TrimSpace(modeArg) == "" {
		modeArg = cfg.Mode
	}
	mode, ok := config.NormalizeMode(modeArg)
	if !ok {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("invalid mode %q (expected code, plan, architect, or ask)", params.Mode))
	}
	approval := strings.ToLower(strings.TrimSpace(params.ApprovalPolicy))
	switch approval {
	case "":
		approval = cfg.ApprovalMode
	case "ask", "tiered-default":
		approval = "ask"
	case "auto", "workspace-write":
		approval = "auto"
	default:
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("invalid approvalPolicy %q (expected ask, tiered-default, auto, or workspace-write)", params.ApprovalPolicy))
	}

	sess, err := d.store.CreateSession(ctx, store.CreateSessionParams{
		Title:           params.Title,
		WorkspaceRoot:   params.WorkspaceRoot,
		ProviderProfile: profile,
		Model:           model,
		Mode:            mode,
		ApprovalPolicy:  approval,
	})
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.SessionCreateResult{
		SessionID:       sess.SessionID,
		Status:          sess.Status,
		LastSeq:         sess.LastSeq,
		ProviderProfile: sess.ProviderProfile,
		Model:           sess.Model,
		Mode:            sess.Mode,
		ApprovalPolicy:  sess.ApprovalPolicy,
	}, nil
}

func (d *Daemon) listModels(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, *ipc.RPCError) {
	cfg, err := d.loadWorkspaceConfig(params.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}

	ollamaURL := effectiveOllamaProbeURL(cfg)
	engines := llm.DiscoverLocalEngines(ctx, ollamaURL, d.cfg.HTTPClient)

	var models []llm.OllamaModel
	var reachable bool
	var errMsg string
	localEngines := make([]ipc.LocalEngineInfo, 0, len(engines))
	for _, eng := range engines {
		localEngines = append(localEngines, ipc.LocalEngineInfo{
			Name:        eng.Name,
			DisplayName: eng.DisplayName,
			BaseURL:     eng.BaseURL,
			Reachable:   eng.Reachable,
			Models:      eng.Models,
			Error:       eng.Error,
		})
		if eng.Name == "ollama" {
			reachable = eng.Reachable
			models = eng.OllamaModels
			if !reachable {
				errMsg = eng.Error
			}
		}
	}

	defaultProfile, defaultModel := d.resolveSessionDefaults(ctx, cfg, "", "")
	if defaultModel == "" {
		if p, ok := cfg.Profiles[defaultProfile]; ok {
			defaultModel = p.Model
		}
	}

	profiles := make([]ipc.ProfileInfo, 0, len(cfg.Profiles))
	for _, name := range cfg.SortedProfileNames() {
		p := cfg.Profiles[name]
		baseURL := p.BaseURL
		if baseURL == "" {
			if p.Provider == string(llm.ProviderAnthropic) {
				preset, _ := llm.LookupPreset("anthropic")
				baseURL = preset.BaseURL
			} else if p.Provider == string(llm.ProviderGemini) {
				baseURL = cfg.GeminiBaseURL
			} else {
				baseURL = cfg.EffectiveOpenAIBaseURL()
			}
		}
		profiles = append(profiles, ipc.ProfileInfo{
			Name:      name,
			Provider:  p.Provider,
			Model:     p.Model,
			BaseURL:   baseURL,
			LocalOnly: p.LocalOnly,
			Default:   name == defaultProfile,
		})
	}

	ollamaInfos := make([]ipc.OllamaModelInfo, 0, len(models))
	for _, m := range models {
		ollamaInfos = append(ollamaInfos, ipc.OllamaModelInfo{
			Name:       m.Name,
			Size:       m.Size,
			ModifiedAt: m.ModifiedAt,
		})
	}

	return &ipc.ModelsListResult{
		DefaultProfile:  defaultProfile,
		DefaultModel:    defaultModel,
		OllamaBaseURL:   ollamaURL,
		OllamaReachable: reachable,
		OllamaError:     errMsg,
		Profiles:        profiles,
		OllamaModels:    ollamaInfos,
		LocalEngines:    localEngines,
	}, nil
}

func (d *Daemon) listMCP(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, *ipc.RPCError) {
	cfg, err := d.loadWorkspaceConfig(params.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}
	if d.mcp != nil {
		d.mcp.SyncConfig(ctx, params.WorkspaceRoot, cfg.MCPServers)
	}
	servers, warnings := d.buildMCPList(params.WorkspaceRoot, cfg)
	return &ipc.MCPListResult{
		Servers:  servers,
		Warnings: warnings,
	}, nil
}

func (d *Daemon) reloadMCP(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, *ipc.RPCError) {
	cfg, err := d.loadWorkspaceConfig(params.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}
	if d.mcp != nil {
		d.mcp.Reload(ctx, params.WorkspaceRoot, cfg.MCPServers)
	}
	servers, warnings := d.buildMCPList(params.WorkspaceRoot, cfg)
	return &ipc.MCPReloadResult{
		Reloaded: true,
		Servers:  servers,
		Warnings: warnings,
	}, nil
}

func (d *Daemon) buildMCPList(workspaceRoot string, cfg config.Config) ([]ipc.MCPServerInfo, []string) {
	var infos []ipc.MCPServerInfo
	if d.mcp != nil {
		statuses := d.mcp.StatusList(workspaceRoot)
		infos = make([]ipc.MCPServerInfo, 0, len(statuses))
		for _, st := range statuses {
			tools := make([]ipc.MCPToolInfo, 0, len(st.Tools))
			for _, t := range st.Tools {
				var ann *ipc.MCPToolAnnotations
				if t.Annotations != nil {
					ann = &ipc.MCPToolAnnotations{
						ReadOnlyHint:    t.Annotations.ReadOnlyHint,
						DestructiveHint: t.Annotations.DestructiveHint,
						IdempotentHint:  t.Annotations.IdempotentHint,
						OpenWorldHint:   t.Annotations.OpenWorldHint,
					}
				}
				tools = append(tools, ipc.MCPToolInfo{
					Name:         t.FullName,
					OriginalName: t.ToolName,
					Title:        t.Title,
					Description:  t.Description,
					InputSchema:  t.InputSchema,
					Annotations:  ann,
					Tier:         ClassifyMCPToolTier(t),
				})
			}
			var caps *ipc.MCPServerCapabilitiesInfo
			if st.Capabilities != nil {
				caps = &ipc.MCPServerCapabilitiesInfo{
					Tools:     st.Capabilities.Tools,
					Resources: st.Capabilities.Resources,
					Prompts:   st.Capabilities.Prompts,
					Logging:   st.Capabilities.Logging,
				}
			}
			infos = append(infos, ipc.MCPServerInfo{
				Name:            st.Name,
				Transport:       st.Transport,
				Source:          st.Source,
				Enabled:         st.Enabled,
				Trusted:         st.Trusted,
				Status:          st.Status,
				ProtocolVersion: st.ProtocolVersion,
				ServerTitle:     st.ServerTitle,
				ServerVersion:   st.ServerVersion,
				Capabilities:    caps,
				LastError:       d.redactor.Redact(st.LastError),
				UntrustedReason: st.UntrustedReason,
				Tools:           tools,
			})
		}
	} else {
		infos = []ipc.MCPServerInfo{}
	}

	var warnings []string
	for _, w := range cfg.MCPWarnings {
		warnings = append(warnings, d.redactor.Redact(w))
	}
	if d.mcp != nil {
		for _, w := range d.mcp.UntrustedWarnings(workspaceRoot) {
			warnings = append(warnings, d.redactor.Redact(w))
		}
	}
	return infos, warnings
}

func (d *Daemon) acquireWorkspaceRAGLock(canonWS string) func() {
	d.ragMu.Lock()
	if d.ragLocks == nil {
		d.ragLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := d.ragLocks[canonWS]
	if !ok {
		mu = &sync.Mutex{}
		d.ragLocks[canonWS] = mu
	}
	d.ragMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (d *Daemon) callMCP(ctx context.Context, params ipc.MCPCallParams) (*ipc.MCPCallResult, *ipc.RPCError) {
	const maxMCPCallArgsBytes = 256 * 1024
	trimmedArgs := bytes.TrimSpace(params.Args)
	if len(trimmedArgs) > maxMCPCallArgsBytes {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("args payload exceeds %d bytes", maxMCPCallArgsBytes))
	}
	if len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) {
		var argsObj map[string]any
		if err := json.Unmarshal(trimmedArgs, &argsObj); err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "args must be a JSON object: "+err.Error())
		}
	}

	cfg, err := d.loadWorkspaceConfig(params.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}
	if d.mcp == nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, "mcp manager is not initialized")
	}
	d.mcp.SyncConfig(ctx, params.WorkspaceRoot, cfg.MCPServers)

	serverName := strings.TrimSpace(params.Server)
	toolName := strings.TrimSpace(params.Tool)

	var matchedSrv *mcpclient.ServerStatus
	statuses := d.mcp.StatusList(params.WorkspaceRoot)
	for i := range statuses {
		if statuses[i].Name == serverName {
			matchedSrv = &statuses[i]
			break
		}
	}
	if matchedSrv == nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("MCP server %q not found", serverName))
	}
	if !matchedSrv.Trusted {
		reason := matchedSrv.UntrustedReason
		if reason == "" {
			reason = fmt.Sprintf("workspace MCP server %q is untrusted", serverName)
		}
		return nil, ipc.NewRPCError(ipc.CodePolicyDenied, reason)
	}
	if !matchedSrv.Enabled || matchedSrv.Status == mcpclient.StatusDisabled {
		return nil, ipc.NewRPCError(ipc.CodePolicyDenied, fmt.Sprintf("MCP server %q is disabled", serverName))
	}
	if matchedSrv.Status != mcpclient.StatusConnected {
		msg := fmt.Sprintf("MCP server %q is %s", serverName, matchedSrv.Status)
		if matchedSrv.LastError != "" {
			msg += ": " + d.redactor.Redact(matchedSrv.LastError)
		}
		return nil, ipc.NewRPCError(ipc.CodeProviderFailed, msg)
	}

	var matchedTool *mcpclient.DiscoveredTool
	for i := range matchedSrv.Tools {
		if matchedSrv.Tools[i].ToolName == toolName || matchedSrv.Tools[i].FullName == toolName {
			matchedTool = &matchedSrv.Tools[i]
			break
		}
	}
	if matchedTool == nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("tool %q not found on MCP server %q", toolName, serverName))
	}

	normArgs := normalizeToolCallArgsWithSchema(params.Args, matchedTool.InputSchema)
	res := d.mcp.CallTool(ctx, params.WorkspaceRoot, matchedTool.FullName, normArgs)
	out := res.OutputJSON
	if d.redactor != nil && len(out) > 0 {
		out = d.redactor.RedactJSON(out)
	}
	return &ipc.MCPCallResult{
		Server:  matchedSrv.Name,
		Tool:    matchedTool.ToolName,
		OK:      !res.IsError,
		IsError: res.IsError,
		Summary: d.redactor.Redact(res.Summary),
		Output:  out,
	}, nil
}

func (d *Daemon) runnerReady() bool {
	if d.cfg.RunnerBin == "" {
		return false
	}
	_, err := exec.LookPath(d.cfg.RunnerBin)
	return err == nil
}

func toPendingSummaries(list []store.PendingApprovalRecord) []ipc.PendingApprovalSummary {
	out := make([]ipc.PendingApprovalSummary, 0, len(list))
	for _, a := range list {
		sum := ipc.PendingApprovalSummary{
			ApprovalID: a.ApprovalID,
			TurnID:     a.TurnID,
			CallID:     a.CallID,
			Tool:       a.ToolName,
			Tier:       a.Tier,
			Summary:    a.Summary,
			Command:    a.Command,
			Paths:      a.Paths,
		}
		if a.SubagentID != "" {
			sum.SessionID = a.SessionID
			sum.SubagentID = a.SubagentID
			sum.SubagentRole = a.SubagentRole
		}
		out = append(out, sum)
	}
	return out
}

func isCompatibleProtocol(version string) bool {
	major := strings.SplitN(strings.TrimSpace(version), ".", 2)[0]
	wantMajor := strings.SplitN(ipc.ProtocolVersion, ".", 2)[0]
	return major != "" && major == wantMajor
}

func unmarshalParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return errors.New("missing params")
	}
	return json.Unmarshal(raw, dst)
}

func unmarshalOptionalParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

// DefaultSocketPath returns the default vaskd UDS path per SPEC-IPC.md.
func DefaultSocketPath() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "vask", "vaskd.sock")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "vask", "vaskd.sock")
}

// DefaultDataDir returns the default vaskd SQLite directory.
func DefaultDataDir() string {
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "vask")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "vask")
}

// DefaultConfigDir returns the default vaskd vault/config directory.
func DefaultConfigDir() string {
	if cfg := os.Getenv("XDG_CONFIG_HOME"); cfg != "" {
		return filepath.Join(cfg, "vask")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "vask")
}

// ResolveRunnerBinary locates vask-runner via VASK_RUNNER_BIN, sibling executable dir, or PATH.
func ResolveRunnerBinary() string {
	if env := os.Getenv("VASK_RUNNER_BIN"); env != "" {
		return env
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "vask-runner")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return "vask-runner"
}
