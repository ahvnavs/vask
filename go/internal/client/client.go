package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/version"
)

var (
	// DefaultClientVersion is reported in the `initialize` handshake.
	DefaultClientVersion = version.Version
)

const (
	// eventChannelCapacity bounds buffered event.emitted notifications without
	// blocking the socket reader goroutine.
	eventChannelCapacity = 1024
)

type rpcResult struct {
	frame *ipc.Frame
	err   error
}

// Client is a thread-safe NDJSON JSON-RPC 2.0 client over a vaskd Unix domain socket.
// It multiplexes concurrent RPC requests with incoming `event.emitted` notifications.
type Client struct {
	socketPath string
	conn       net.Conn
	reader     *ipc.NDJSONReader
	writer     *ipc.NDJSONWriter

	events        chan ipc.EventEmittedParams
	droppedEvents atomic.Int64

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan rpcResult
	readDead  bool
	readErr   error
}

// Dial connects to vaskd over the Unix domain socket at socketPath.
// If socketPath is empty, DefaultSocketPath() is used.
func Dial(ctx context.Context, socketPath string) (*Client, error) {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial vaskd socket %q: %w", socketPath, err)
	}

	c := &Client{
		socketPath: socketPath,
		conn:       conn,
		reader:     ipc.NewNDJSONReader(conn),
		writer:     ipc.NewNDJSONWriter(conn),
		events:     make(chan ipc.EventEmittedParams, eventChannelCapacity),
		done:       make(chan struct{}),
		pending:    make(map[int64]chan rpcResult),
	}
	c.wg.Add(1)
	go c.readLoop()
	return c, nil
}

// SocketPath returns the connected Unix domain socket path.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// Events returns the bounded channel of incoming `event.emitted` notifications.
// The channel closes when the socket reader exits or when the client falls
// behind. The caller can reconnect from its last sequence after an overflow.
func (c *Client) Events() <-chan ipc.EventEmittedParams {
	return c.events
}

// DroppedEvents returns the count of `event.emitted` notifications dropped due to
// a full client event buffer.
func (c *Client) DroppedEvents() int64 {
	return c.droppedEvents.Load()
}

// Done is closed when the client connection shuts down or disconnects.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Err returns the underlying reader/disconnect error, if any.
func (c *Client) Err() error {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.readErr
}

// Close closes the underlying connection and waits for the reader goroutine to exit.
func (c *Client) Close() error {
	c.closeTransport()
	c.wg.Wait()
	return nil
}

func (c *Client) closeTransport() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	eventsClosed := false
	defer func() {
		if !eventsClosed {
			close(c.events)
		}
	}()
	defer c.closeTransport()

	for {
		frame, kind, err := c.reader.ReadFrame()
		if err != nil {
			c.failAllPending(err)
			return
		}

		switch kind {
		case ipc.FrameNotification:
			if frame.Method == "event.emitted" {
				var ev ipc.EventEmittedParams
				if json.Unmarshal(frame.Params, &ev) == nil {
					if eventsClosed {
						c.droppedEvents.Add(1)
						continue
					}
					select {
					case c.events <- ev:
					case <-c.done:
						return
					default:
						c.droppedEvents.Add(1)
						eventsClosed = true
						close(c.events)
					}
				}
			}
			// Ignore daemon.heartbeat and unknown additive notifications without blocking.
		case ipc.FrameResponse, ipc.FrameErrorResponse:
			if kind == ipc.FrameErrorResponse && frame.ID.IsNull() && frame.Error != nil {
				c.failAllPending(frame.Error)
				continue
			}
			id, ok := frame.ID.Int64()
			if !ok {
				continue
			}
			c.pendingMu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.pendingMu.Unlock()
			if ch != nil {
				ch <- rpcResult{frame: frame}
			}
		}
	}
}

func (c *Client) failAllPending(err error) {
	if err == nil {
		err = io.EOF
	}
	c.pendingMu.Lock()
	if !c.readDead {
		c.readDead = true
		c.readErr = err
	}
	pending := c.pending
	c.pending = make(map[int64]chan rpcResult)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		ch <- rpcResult{err: err}
	}
}

// Call invokes a JSON-RPC 2.0 request and decodes the result into out (if non-nil).
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	id := c.nextID.Add(1)
	req, err := ipc.NewRequest(ipc.IntID(id), method, params)
	if err != nil {
		return err
	}

	ch := make(chan rpcResult, 1)
	c.pendingMu.Lock()
	if c.readDead {
		rerr := c.readErr
		c.pendingMu.Unlock()
		if rerr == nil {
			rerr = errors.New("connection closed")
		}
		return fmt.Errorf("rpc %s: %w", method, rerr)
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	removePending := func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}

	if err := c.writer.WriteFrame(req); err != nil {
		removePending()
		return fmt.Errorf("write rpc %s: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return fmt.Errorf("rpc %s: %w", method, res.err)
		}
		if res.frame.Error != nil {
			return res.frame.Error
		}
		if out != nil && len(res.frame.Result) > 0 {
			if err := json.Unmarshal(res.frame.Result, out); err != nil {
				return fmt.Errorf("decode rpc %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		removePending()
		return ctx.Err()
	case <-c.done:
		removePending()
		if rerr := c.Err(); rerr != nil {
			return fmt.Errorf("rpc %s: %w", method, rerr)
		}
		return fmt.Errorf("rpc %s: connection closed", method)
	}
}

// Initialize performs the mandatory protocol handshake with vaskd.
func (c *Client) Initialize(ctx context.Context, clientName, clientVersion string) (*ipc.InitializeClientResult, error) {
	if clientName == "" {
		clientName = "vask"
	}
	if clientVersion == "" {
		clientVersion = DefaultClientVersion
	}
	var res ipc.InitializeClientResult
	err := c.Call(ctx, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client: ipc.ClientInfo{
			Name:    clientName,
			Version: clientVersion,
			Capabilities: ipc.ClientCapabilities{
				StreamingDeltas:      true,
				InteractiveApprovals: true,
			},
		},
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Ping checks daemon responsiveness via `daemon.ping`.
func (c *Client) Ping(ctx context.Context) (*ipc.DaemonPingResult, error) {
	var res ipc.DaemonPingResult
	if err := c.Call(ctx, "daemon.ping", ipc.DaemonPingParams{}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionCreate creates a new persistent session in vaskd.
func (c *Client) SessionCreate(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, error) {
	var res ipc.SessionCreateResult
	if err := c.Call(ctx, "session.create", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionList lists persisted sessions from vaskd.
func (c *Client) SessionList(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, error) {
	var res ipc.SessionListResult
	if err := c.Call(ctx, "session.list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionAttach attaches to a session for event replay and live streaming.
func (c *Client) SessionAttach(ctx context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error) {
	var res ipc.SessionAttachResult
	if err := c.Call(ctx, "session.attach", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionDetach unsubscribes from a session without interrupting active turns.
func (c *Client) SessionDetach(ctx context.Context, sessionID string) (*ipc.SessionDetachResult, error) {
	var res ipc.SessionDetachResult
	if err := c.Call(ctx, "session.detach", ipc.SessionDetachParams{SessionID: sessionID}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// TurnSubmit enqueues a user prompt turn on a session.
func (c *Client) TurnSubmit(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error) {
	var res ipc.TurnSubmitResult
	if err := c.Call(ctx, "turn.submit", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// TurnCancel requests cooperative cancellation of the active turn.
func (c *Client) TurnCancel(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error) {
	var res ipc.TurnCancelResult
	if err := c.Call(ctx, "turn.cancel", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ApprovalDecide resolves a pending Tier 1 or Tier 2 approval request.
func (c *Client) ApprovalDecide(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error) {
	var res ipc.ApprovalDecideResult
	if err := c.Call(ctx, "approval.decide", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// AuthSet stores or overwrites a secret in vaskd's encrypted vault.
func (c *Client) AuthSet(ctx context.Context, key, value string) (*ipc.SecretSetResult, error) {
	var res ipc.SecretSetResult
	if err := c.Call(ctx, "auth.set", ipc.SecretSetParams{Key: key, Value: value}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// AuthStatus retrieves vault lock status and configured provider key names.
func (c *Client) AuthStatus(ctx context.Context) (*ipc.AuthStatusResult, error) {
	var res ipc.AuthStatusResult
	if err := c.Call(ctx, "auth.status", ipc.AuthStatusParams{}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// AuthLock locks the vault (and optionally converts keyfile mode to Argon2id passphrase mode).
func (c *Client) AuthLock(ctx context.Context, passphrase string) (*ipc.AuthLockResult, error) {
	var res ipc.AuthLockResult
	if err := c.Call(ctx, "auth.lock", ipc.AuthLockParams{Passphrase: passphrase}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// AuthUnlock unlocks a passphrase-protected vault.
func (c *Client) AuthUnlock(ctx context.Context, passphrase string) (*ipc.AuthUnlockResult, error) {
	var res ipc.AuthUnlockResult
	if err := c.Call(ctx, "auth.unlock", ipc.AuthUnlockParams{Passphrase: passphrase}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ModelsList queries configured profiles and live Ollama model discovery.
func (c *Client) ModelsList(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, error) {
	var res ipc.ModelsListResult
	if err := c.Call(ctx, "models.list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// MCPList queries configured MCP servers, trust state, connection status, and discovered tools.
func (c *Client) MCPList(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, error) {
	var res ipc.MCPListResult
	if err := c.Call(ctx, "mcp.list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// MCPReload reloads MCP server configurations and reconnects cleanly without restarting vaskd.
func (c *Client) MCPReload(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, error) {
	var res ipc.MCPReloadResult
	if err := c.Call(ctx, "mcp.reload", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// MCPCall invokes a single MCP tool on a trusted connected server (used by `vask mcp inspect --call`).
func (c *Client) MCPCall(ctx context.Context, params ipc.MCPCallParams) (*ipc.MCPCallResult, error) {
	var res ipc.MCPCallResult
	if err := c.Call(ctx, "mcp.call", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// WorkspaceIndex builds or refreshes the per-workspace SQLite FTS5 RAG index via vask-runner.
func (c *Client) WorkspaceIndex(ctx context.Context, params ipc.WorkspaceIndexParams) (*ipc.WorkspaceIndexResult, error) {
	var res ipc.WorkspaceIndexResult
	if err := c.Call(ctx, "workspace.index", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// WorkspaceRAGSearch queries the per-workspace SQLite FTS5 RAG index.
func (c *Client) WorkspaceRAGSearch(ctx context.Context, params ipc.WorkspaceRAGSearchParams) (*ipc.WorkspaceRAGSearchResult, error) {
	var res ipc.WorkspaceRAGSearchResult
	if err := c.Call(ctx, "workspace.rag_search", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionCompact summarizes older turns of a session into a durable compaction event.
func (c *Client) SessionCompact(ctx context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, error) {
	var res ipc.SessionCompactResult
	if err := c.Call(ctx, "session.compact", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionDiff returns a bounded unified diff of workspace edits in a session.
func (c *Client) SessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, error) {
	var res ipc.SessionDiffResult
	if err := c.Call(ctx, "session.diff", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionRewind reverts workspace edits and truncates active LLM context back by N turns.
func (c *Client) SessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, error) {
	var res ipc.SessionRewindResult
	method := "session.rewind"
	if params.File != "" {
		method = "session.rewind_file"
	}
	if err := c.Call(ctx, method, params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SessionExport returns session metadata plus the full event log for export.
func (c *Client) SessionExport(ctx context.Context, params ipc.SessionExportParams) (*ipc.SessionExportResult, error) {
	var res ipc.SessionExportResult
	if err := c.Call(ctx, "session.export", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// WebStatus queries whether the embedded Web UI HTTP/WebSocket gateway is active.
func (c *Client) WebStatus(ctx context.Context) (*ipc.WebStatusResult, error) {
	var res ipc.WebStatusResult
	if err := c.Call(ctx, "web.status", ipc.WebStatusParams{}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// WebEnsure ensures the localhost Web UI gateway is active in vaskd and optionally issues a single-use login code.
func (c *Client) WebEnsure(ctx context.Context, params ipc.WebEnsureParams) (*ipc.WebEnsureResult, error) {
	var res ipc.WebEnsureResult
	if err := c.Call(ctx, "web.ensure", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SubagentList lists durable subagent runs (optionally filtered by parent sessionId).
func (c *Client) SubagentList(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, error) {
	var res ipc.SubagentListResult
	if err := c.Call(ctx, "subagent.list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SubagentCancel cancels an active background subagent and its child session turn.
func (c *Client) SubagentCancel(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, error) {
	var res ipc.SubagentCancelResult
	if err := c.Call(ctx, "subagent.cancel", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScheduleCreate creates a persistent cron or interval schedule in vaskd.
func (c *Client) ScheduleCreate(ctx context.Context, params ipc.ScheduleCreateParams) (*ipc.ScheduleCreateResult, error) {
	var res ipc.ScheduleCreateResult
	if err := c.Call(ctx, "schedule.create", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScheduleList lists all persistent schedules in vaskd.
func (c *Client) ScheduleList(ctx context.Context) (*ipc.ScheduleListResult, error) {
	var res ipc.ScheduleListResult
	if err := c.Call(ctx, "schedule.list", ipc.ScheduleListParams{}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScheduleToggle enables or disables an existing schedule.
func (c *Client) ScheduleToggle(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, error) {
	var res ipc.ScheduleToggleResult
	if err := c.Call(ctx, "schedule.toggle", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScheduleDelete deletes a persistent schedule by ID.
func (c *Client) ScheduleDelete(ctx context.Context, id string) (*ipc.ScheduleDeleteResult, error) {
	var res ipc.ScheduleDeleteResult
	if err := c.Call(ctx, "schedule.delete", ipc.ScheduleDeleteParams{ID: id}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ScheduleRunNow immediately triggers a persistent schedule in a dedicated sandboxed session.
func (c *Client) ScheduleRunNow(ctx context.Context, id string) (*ipc.ScheduleRunNowResult, error) {
	var res ipc.ScheduleRunNowResult
	if err := c.Call(ctx, "schedule.run_now", ipc.ScheduleRunNowParams{ID: id}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// DefaultSocketPath returns the default vaskd UDS path per docs/SPEC-IPC.md.
func DefaultSocketPath() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "vask", "vaskd.sock")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "vask", "vaskd.sock")
}

// DefaultLogPath returns the default background vaskd log file path.
func DefaultLogPath() string {
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		return filepath.Join(state, "vask", "vaskd.log")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "vask", "vaskd.log")
}

// PIDPath returns the PID file path associated with socketPath.
func PIDPath(socketPath string) string {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	return socketPath + ".pid"
}

// WaitPing tries to dial and ping vaskd once within timeout.
func WaitPing(ctx context.Context, socketPath string, timeout time.Duration) (*Client, *ipc.DaemonPingResult, error) {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c, err := Dial(pingCtx, socketPath)
	if err != nil {
		return nil, nil, err
	}
	res, err := c.Ping(pingCtx)
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	return c, res, nil
}
