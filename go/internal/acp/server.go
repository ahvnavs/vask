package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/version"
)

var defaultAgentVersion = version.Version

// DaemonClient abstracts the vaskd UDS JSON-RPC client for the ACP stdio bridge.
type DaemonClient interface {
	Initialize(ctx context.Context, clientName, clientVersion string) (*ipc.InitializeClientResult, error)
	SessionCreate(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, error)
	SessionAttach(ctx context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error)
	SessionDetach(ctx context.Context, sessionID string) (*ipc.SessionDetachResult, error)
	TurnSubmit(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error)
	TurnCancel(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error)
	ApprovalDecide(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error)
	Events() <-chan ipc.EventEmittedParams
	Close() error
}

// Config configures the stdio ACP bridge server.
type Config struct {
	Connect      func(ctx context.Context) (DaemonClient, error)
	DefaultCwd   string
	AgentVersion string
	Provider     string
	Model        string
	ApprovalMode string
}

type turnOutcome struct {
	stopReason string
	err        *ipc.RPCError
}

type sessionState struct {
	mu             sync.Mutex
	sessionID      string
	workspaceRoot  string
	lastSeq        int64
	replayCutoff   int64
	activeTurnID   string
	streamedInStep bool
	toolNames      map[string]string
	waiters        map[string]chan turnOutcome
	finished       map[string]turnOutcome
	turnCancels    map[string]context.CancelFunc
	seenApprovals  map[string]bool
	permCancels    map[string]context.CancelFunc
	permTurns      map[string]string
	replayDone     chan struct{}
	replayOnce     sync.Once
}

func newSessionState(sessionID, workspaceRoot string, replayCutoff int64) *sessionState {
	return &sessionState{
		sessionID:     sessionID,
		workspaceRoot: workspaceRoot,
		replayCutoff:  replayCutoff,
		toolNames:     make(map[string]string),
		waiters:       make(map[string]chan turnOutcome),
		finished:      make(map[string]turnOutcome),
		turnCancels:   make(map[string]context.CancelFunc),
		seenApprovals: make(map[string]bool),
		permCancels:   make(map[string]context.CancelFunc),
		permTurns:     make(map[string]string),
		replayDone:    make(chan struct{}),
	}
}

func (st *sessionState) markReplayDone() {
	st.replayOnce.Do(func() {
		close(st.replayDone)
	})
}

// Server implements a stdio JSON-RPC 2.0 ACP bridge backed by vaskd.
type Server struct {
	cfg         Config
	reader      *ipc.NDJSONReader
	inputCloser io.Closer
	writer      *ipc.NDJSONWriter

	writeMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wgMu   sync.RWMutex
	closed atomic.Bool

	daemonMu sync.Mutex
	daemon   DaemonClient

	inited atomic.Bool
	nextID atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcResult

	sessionsMu sync.Mutex
	sessions   map[string]*sessionState
}

type rpcResult struct {
	frame *ipc.Frame
	err   error
}

// NewServer constructs an ACP stdio bridge reading NDJSON from in and writing to out.
func NewServer(in io.Reader, out io.Writer, cfg Config) (*Server, error) {
	if in == nil || out == nil {
		return nil, errors.New("acp server requires non-nil reader and writer")
	}
	if cfg.Connect == nil {
		return nil, errors.New("acp server requires non-nil Connect callback")
	}
	if cfg.AgentVersion == "" {
		cfg.AgentVersion = defaultAgentVersion
	}
	inputCloser, _ := in.(io.Closer)
	return &Server{
		cfg:         cfg,
		inputCloser: inputCloser,
		reader:      ipc.NewNDJSONReader(in),
		writer:      ipc.NewNDJSONWriter(out),
		pending:     make(map[string]chan rpcResult),
		sessions:    make(map[string]*sessionState),
	}, nil
}

// Serve runs the ACP stdio JSON-RPC 2.0 loop until stdin reaches EOF or parentCtx is cancelled.
func (s *Server) Serve(parentCtx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(parentCtx)
	defer s.shutdown()
	defer func() {
		if parentCtx.Err() != nil && s.inputCloser != nil {
			_ = s.inputCloser.Close()
		}
	}()

	type inputFrame struct {
		line []byte
		err  error
	}
	input := make(chan inputFrame)
	go func() {
		for {
			line, err := s.reader.ReadLine()
			select {
			case <-s.ctx.Done():
				return
			case input <- inputFrame{line, err}:
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		var item inputFrame
		select {
		case <-s.ctx.Done():
			return nil
		case item = <-input:
		}
		if errors.Is(item.err, io.EOF) || s.ctx.Err() != nil {
			return nil
		}
		if errors.Is(item.err, ipc.ErrFrameTooLarge) {
			s.sendError(ipc.NullID(), ipc.CodeFrameTooLarge, item.err.Error())
			return item.err
		}
		if item.err != nil {
			return item.err
		}
		if len(bytes.TrimSpace(item.line)) == 0 {
			continue
		}
		frame, kind, err := ipc.UnmarshalFrame(item.line)
		if err != nil {
			code := ipc.CodeParseError
			if errors.Is(err, ipc.ErrInvalidFrame) {
				code = ipc.CodeInvalidRequest
			}
			s.sendError(ipc.NullID(), code, err.Error())
			continue
		}

		switch kind {
		case ipc.FrameRequest:
			req := frame
			if !s.tryGo(func() {
				s.handleRequest(req)
			}) {
				return nil
			}
		case ipc.FrameNotification:
			notif := frame
			if !s.tryGo(func() {
				s.handleNotification(notif)
			}) {
				return nil
			}
		case ipc.FrameResponse, ipc.FrameErrorResponse:
			s.resolvePendingResponse(frame)
		}
	}
}

func (s *Server) shutdown() {
	s.wgMu.Lock()
	s.closed.Store(true)
	s.wgMu.Unlock()

	if s.cancel != nil {
		s.cancel()
	}
	s.failAllPending(errors.New("acp server closed"))

	// Detach active sessions cleanly before closing daemon connection.
	s.daemonMu.Lock()
	d := s.daemon
	s.daemon = nil
	s.daemonMu.Unlock()

	if d != nil {
		s.sessionsMu.Lock()
		sids := make([]string, 0, len(s.sessions))
		for sid := range s.sessions {
			sids = append(sids, sid)
		}
		s.sessionsMu.Unlock()

		for _, sid := range sids {
			dctx, dcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_, _ = d.SessionDetach(dctx, sid)
			dcancel()
		}
		_ = d.Close()
	}

	s.wg.Wait()
}

func (s *Server) tryGo(fn func()) bool {
	s.wgMu.RLock()
	if s.closed.Load() || s.ctx.Err() != nil {
		s.wgMu.RUnlock()
		return false
	}
	s.wg.Add(1)
	s.wgMu.RUnlock()

	go func() {
		defer s.wg.Done()
		fn()
	}()
	return true
}

func (s *Server) writeFrame(f *ipc.Frame) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writer.WriteFrame(f)
}

func (s *Server) sendResult(id ipc.RpcID, result any) {
	f, err := ipc.NewResponse(id, result)
	if err != nil {
		s.sendError(id, ipc.CodeInternalError, err.Error())
		return
	}
	_ = s.writeFrame(f)
}

func (s *Server) sendError(id ipc.RpcID, code int, msg string) {
	f, err := ipc.NewErrorResponse(id, ipc.NewRPCError(code, msg))
	if err == nil {
		_ = s.writeFrame(f)
	}
}

func (s *Server) sendNotification(method string, params any) {
	f, err := ipc.NewNotification(method, params)
	if err != nil {
		return
	}
	_ = s.writeFrame(f)
}

func (s *Server) callClient(ctx context.Context, method string, params any, out any) error {
	reqID := ipc.IntID(s.nextID.Add(1))
	key, _ := rpcIDKey(reqID)
	req, err := ipc.NewRequest(reqID, method, params)
	if err != nil {
		return err
	}

	ch := make(chan rpcResult, 1)
	s.pendingMu.Lock()
	if s.closed.Load() || s.ctx.Err() != nil {
		s.pendingMu.Unlock()
		return errors.New("acp server closed")
	}
	s.pending[key] = ch
	s.pendingMu.Unlock()

	cleanup := func() {
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
	}

	if err := s.writeFrame(req); err != nil {
		cleanup()
		return err
	}

	select {
	case <-ctx.Done():
		cleanup()
		return ctx.Err()
	case <-s.ctx.Done():
		cleanup()
		return s.ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if res.frame.Error != nil {
			return res.frame.Error
		}
		if out != nil && len(res.frame.Result) > 0 {
			if err := json.Unmarshal(res.frame.Result, out); err != nil {
				return err
			}
		}
		return nil
	}
}

func (s *Server) resolvePendingResponse(f *ipc.Frame) {
	key, ok := rpcIDKey(f.ID)
	if !ok {
		return
	}
	s.pendingMu.Lock()
	ch := s.pending[key]
	if ch != nil {
		delete(s.pending, key)
	}
	s.pendingMu.Unlock()
	if ch != nil {
		ch <- rpcResult{frame: f}
	}
}

func (s *Server) failAllPending(err error) {
	if err == nil {
		err = errors.New("acp transport closed")
	}
	s.pendingMu.Lock()
	items := make([]chan rpcResult, 0, len(s.pending))
	for k, ch := range s.pending {
		items = append(items, ch)
		delete(s.pending, k)
	}
	s.pendingMu.Unlock()
	for _, ch := range items {
		ch <- rpcResult{err: err}
	}
}

func rpcIDKey(id ipc.RpcID) (string, bool) {
	if n, ok := id.Int64(); ok {
		return "i:" + strconv.FormatInt(n, 10), true
	}
	if str, ok := id.String(); ok {
		return "s:" + str, true
	}
	return "", false
}

func (s *Server) ensureDaemon(ctx context.Context) (DaemonClient, error) {
	s.daemonMu.Lock()
	defer s.daemonMu.Unlock()

	if s.daemon != nil {
		return s.daemon, nil
	}
	d, err := s.cfg.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := d.Initialize(ctx, "vask-acp", s.cfg.AgentVersion); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("initialize vaskd: %w", err)
	}
	s.daemon = d
	s.tryGo(func() {
		s.pumpDaemonEvents(d)
	})
	return d, nil
}

func (s *Server) handleNotification(f *ipc.Frame) {
	switch f.Method {
	case "session/cancel":
		var params struct {
			SessionID string `json:"sessionId"`
			TurnID    string `json:"turnId,omitempty"`
		}
		if len(f.Params) > 0 && json.Unmarshal(f.Params, &params) == nil && params.SessionID != "" {
			_, _ = s.cancelSessionTurn(params.SessionID, params.TurnID)
		}
	case "initialized", "$/cancelRequest":
		// Accepted cleanly without response.
	}
}

func (s *Server) handleRequest(req *ipc.Frame) {
	if req.Method != "initialize" && !s.inited.Load() {
		s.sendError(req.ID, ipc.CodeInvalidRequest, "must call initialize first")
		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "session/new":
		s.handleSessionNew(req)
	case "session/load":
		s.handleSessionLoad(req)
	case "session/prompt":
		s.handleSessionPrompt(req)
	case "session/cancel":
		s.handleSessionCancelRequest(req)
	default:
		s.sendError(req.ID, ipc.CodeMethodNotFound, fmt.Sprintf("unsupported ACP method %q", req.Method))
	}
}

func (s *Server) handleInitialize(req *ipc.Frame) {
	var params struct {
		ProtocolVersion json.RawMessage `json:"protocolVersion"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.sendError(req.ID, ipc.CodeInvalidParams, err.Error())
			return
		}
	}

	protoResp := any(1)
	if len(params.ProtocolVersion) > 0 {
		var strVer string
		var intVer int
		if json.Unmarshal(params.ProtocolVersion, &intVer) == nil {
			if intVer != 1 {
				s.sendError(req.ID, ipc.CodeProtocolMismatch, fmt.Sprintf("unsupported ACP protocolVersion %d", intVer))
				return
			}
			protoResp = 1
		} else if json.Unmarshal(params.ProtocolVersion, &strVer) == nil {
			if strVer != "1" && strVer != "1.0" {
				s.sendError(req.ID, ipc.CodeProtocolMismatch, fmt.Sprintf("unsupported ACP protocolVersion %q", strVer))
				return
			}
			protoResp = strVer
		} else {
			s.sendError(req.ID, ipc.CodeInvalidParams, "invalid protocolVersion")
			return
		}
	}

	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	if _, err := s.ensureDaemon(ctx); err != nil {
		s.sendError(req.ID, ipc.CodeInternalError, err.Error())
		return
	}

	s.inited.Store(true)
	s.sendResult(req.ID, map[string]any{
		"protocolVersion": protoResp,
		"agentCapabilities": map[string]any{
			"loadSession": true,
			"promptCapabilities": map[string]any{
				"embeddedContext": true,
			},
		},
		"agentInfo": map[string]any{
			"name":    "vask",
			"title":   "vask",
			"version": s.cfg.AgentVersion,
		},
	})
}

func (s *Server) handleSessionNew(req *ipc.Frame) {
	var params struct {
		Cwd             string `json:"cwd"`
		WorkspaceRoot   string `json:"workspaceRoot"`
		ProviderProfile string `json:"providerProfile"`
		Model           string `json:"model"`
		ApprovalPolicy  string `json:"approvalPolicy"`
		Title           string `json:"title"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.sendError(req.ID, ipc.CodeInvalidParams, err.Error())
			return
		}
	}

	wsRoot := strings.TrimSpace(params.Cwd)
	if wsRoot == "" {
		wsRoot = strings.TrimSpace(params.WorkspaceRoot)
	}
	if wsRoot == "" {
		wsRoot = s.cfg.DefaultCwd
	}
	if wsRoot == "" {
		s.sendError(req.ID, ipc.CodeInvalidParams, "cwd or workspaceRoot is required")
		return
	}
	if abs, err := filepath.Abs(wsRoot); err == nil {
		wsRoot = abs
	}

	profile := strings.TrimSpace(params.ProviderProfile)
	if profile == "" {
		profile = s.cfg.Provider
	}
	model := strings.TrimSpace(params.Model)
	if model == "" {
		model = s.cfg.Model
	}
	approval := strings.TrimSpace(params.ApprovalPolicy)
	if approval == "" {
		approval = s.cfg.ApprovalMode
	}
	if approval == "" {
		approval = "ask"
	}

	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	d, err := s.ensureDaemon(ctx)
	if err != nil {
		s.sendError(req.ID, ipc.CodeInternalError, err.Error())
		return
	}

	created, err := d.SessionCreate(ctx, ipc.SessionCreateParams{
		WorkspaceRoot:   wsRoot,
		ProviderProfile: profile,
		Model:           model,
		ApprovalPolicy:  approval,
		Title:           params.Title,
	})
	if err != nil {
		s.sendRPCOrInternalError(req.ID, err)
		return
	}

	st := newSessionState(created.SessionID, wsRoot, created.LastSeq)
	s.sessionsMu.Lock()
	s.sessions[created.SessionID] = st
	s.sessionsMu.Unlock()

	sub := true
	if _, err := d.SessionAttach(ctx, ipc.SessionAttachParams{
		SessionID: created.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	}); err != nil {
		s.sessionsMu.Lock()
		delete(s.sessions, created.SessionID)
		s.sessionsMu.Unlock()
		s.sendRPCOrInternalError(req.ID, err)
		return
	}
	st.markReplayDone()

	s.sendResult(req.ID, map[string]any{
		"sessionId": created.SessionID,
	})
}

func (s *Server) handleSessionLoad(req *ipc.Frame) {
	var params struct {
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
	}
	if err := unmarshalParams(req.Params, &params); err != nil {
		s.sendError(req.ID, ipc.CodeInvalidParams, err.Error())
		return
	}
	if strings.TrimSpace(params.SessionID) == "" {
		s.sendError(req.ID, ipc.CodeInvalidParams, "sessionId is required")
		return
	}

	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	d, err := s.ensureDaemon(ctx)
	if err != nil {
		s.sendError(req.ID, ipc.CodeInternalError, err.Error())
		return
	}

	noSub := false
	snap, err := d.SessionAttach(ctx, ipc.SessionAttachParams{
		SessionID: params.SessionID,
		AfterSeq:  0,
		Subscribe: &noSub,
	})
	if err != nil {
		s.sendRPCOrInternalError(req.ID, err)
		return
	}

	st := newSessionState(params.SessionID, params.Cwd, math.MaxInt64)
	_ = snap
	s.sessionsMu.Lock()
	s.sessions[params.SessionID] = st
	s.sessionsMu.Unlock()

	sub := true
	attachRes, err := d.SessionAttach(ctx, ipc.SessionAttachParams{
		SessionID: params.SessionID,
		AfterSeq:  0,
		Subscribe: &sub,
	})
	if err != nil {
		s.sessionsMu.Lock()
		delete(s.sessions, params.SessionID)
		s.sessionsMu.Unlock()
		s.sendRPCOrInternalError(req.ID, err)
		return
	}

	st.mu.Lock()
	st.replayCutoff = attachRes.LastSeq
	alreadyCaughtUp := st.lastSeq >= attachRes.LastSeq || attachRes.LastSeq <= 1
	st.mu.Unlock()

	if alreadyCaughtUp {
		st.markReplayDone()
	} else {
		// Wait briefly for replay stream to catch up through attachRes.LastSeq.
		waitTimer := time.NewTimer(2 * time.Second)
		select {
		case <-st.replayDone:
			waitTimer.Stop()
		case <-waitTimer.C:
			st.markReplayDone()
		case <-s.ctx.Done():
			waitTimer.Stop()
			s.sendError(req.ID, ipc.CodeInternalError, "server shutting down")
			return
		}
	}

	for _, ap := range attachRes.PendingApprovals {
		s.dispatchPermissionRequest(d, st, ap.TurnID, ap.ApprovalID, ap.CallID, ap.Tool, ap.Tier, ap.Summary)
	}

	s.sendResult(req.ID, map[string]any{})
}

func (s *Server) handleSessionPrompt(req *ipc.Frame) {
	var params struct {
		SessionID string          `json:"sessionId"`
		Prompt    json.RawMessage `json:"prompt"`
	}
	if err := unmarshalParams(req.Params, &params); err != nil {
		s.sendError(req.ID, ipc.CodeInvalidParams, err.Error())
		return
	}
	if strings.TrimSpace(params.SessionID) == "" {
		s.sendError(req.ID, ipc.CodeInvalidParams, "sessionId is required")
		return
	}

	promptText, attachments, err := parseACPPrompt(params.Prompt)
	if err != nil || strings.TrimSpace(promptText) == "" {
		s.sendError(req.ID, ipc.CodeInvalidParams, "prompt must contain non-empty text")
		return
	}

	s.sessionsMu.Lock()
	st := s.sessions[params.SessionID]
	s.sessionsMu.Unlock()
	if st == nil {
		s.sendError(req.ID, ipc.CodeSessionNotFound, fmt.Sprintf("session %q is not loaded", params.SessionID))
		return
	}

	d, err := s.ensureDaemon(s.ctx)
	if err != nil {
		s.sendError(req.ID, ipc.CodeInternalError, err.Error())
		return
	}

	subCtx, subCancel := context.WithTimeout(s.ctx, 15*time.Second)
	turnRes, err := d.TurnSubmit(subCtx, ipc.TurnSubmitParams{
		SessionID:   params.SessionID,
		Prompt:      promptText,
		Attachments: attachments,
	})
	subCancel()
	if err != nil {
		s.sendRPCOrInternalError(req.ID, err)
		return
	}

	waitCh := make(chan turnOutcome, 1)
	turnCtx, turnCancel := context.WithCancel(s.ctx)
	defer turnCancel()

	st.mu.Lock()
	if doneOut, alreadyDone := st.finished[turnRes.TurnID]; alreadyDone {
		delete(st.finished, turnRes.TurnID)
		st.mu.Unlock()
		s.replyPromptOutcome(req.ID, doneOut)
		return
	}
	st.waiters[turnRes.TurnID] = waitCh
	st.turnCancels[turnRes.TurnID] = turnCancel
	st.mu.Unlock()

	defer func() {
		st.mu.Lock()
		delete(st.waiters, turnRes.TurnID)
		delete(st.turnCancels, turnRes.TurnID)
		st.mu.Unlock()
	}()

	select {
	case out := <-waitCh:
		s.replyPromptOutcome(req.ID, out)
	case <-turnCtx.Done():
		s.sendResult(req.ID, map[string]any{"stopReason": "cancelled"})
	case <-s.ctx.Done():
		s.sendError(req.ID, ipc.CodeInternalError, "acp server closing")
	}
}

func (s *Server) replyPromptOutcome(id ipc.RpcID, out turnOutcome) {
	if out.err != nil {
		s.sendError(id, out.err.Code, out.err.Message)
		return
	}
	stop := out.stopReason
	if stop == "" {
		stop = "end_turn"
	}
	s.sendResult(id, map[string]any{
		"stopReason": stop,
	})
}

func (s *Server) handleSessionCancelRequest(req *ipc.Frame) {
	var params struct {
		SessionID string `json:"sessionId"`
		TurnID    string `json:"turnId,omitempty"`
	}
	if err := unmarshalParams(req.Params, &params); err != nil {
		s.sendError(req.ID, ipc.CodeInvalidParams, err.Error())
		return
	}
	if strings.TrimSpace(params.SessionID) == "" {
		s.sendError(req.ID, ipc.CodeInvalidParams, "sessionId is required")
		return
	}
	if _, err := s.cancelSessionTurn(params.SessionID, params.TurnID); err != nil {
		s.sendRPCOrInternalError(req.ID, err)
		return
	}
	s.sendResult(req.ID, map[string]any{})
}

func (s *Server) cancelSessionTurn(sessionID, turnID string) (*ipc.TurnCancelResult, error) {
	s.sessionsMu.Lock()
	st := s.sessions[sessionID]
	s.sessionsMu.Unlock()
	if st != nil {
		st.cancelPermsForTurn(turnID)
	}

	d, err := s.ensureDaemon(s.ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	return d.TurnCancel(ctx, ipc.TurnCancelParams{
		SessionID: sessionID,
		TurnID:    turnID,
		Reason:    "acp session/cancel",
	})
}

func (st *sessionState) cancelPermByApproval(approvalID string) {
	if approvalID == "" {
		return
	}
	st.mu.Lock()
	cancel := st.permCancels[approvalID]
	delete(st.permCancels, approvalID)
	delete(st.permTurns, approvalID)
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (st *sessionState) cancelPermsForTurn(turnID string) {
	st.mu.Lock()
	var toCancel []context.CancelFunc
	for aid, tid := range st.permTurns {
		if turnID == "" || tid == turnID {
			if c := st.permCancels[aid]; c != nil {
				toCancel = append(toCancel, c)
			}
			delete(st.permCancels, aid)
			delete(st.permTurns, aid)
		}
	}
	st.mu.Unlock()
	for _, c := range toCancel {
		c()
	}
}

func (s *Server) pumpDaemonEvents(d DaemonClient) {
	for ev := range d.Events() {
		s.sessionsMu.Lock()
		st := s.sessions[ev.SessionID]
		s.sessionsMu.Unlock()
		if st == nil {
			continue
		}
		s.processSessionEvent(d, st, ev)
	}

	s.daemonMu.Lock()
	if s.daemon == d {
		s.daemon = nil
	}
	s.daemonMu.Unlock()

	// Wake any in-flight session/prompt waiters if the daemon stream closes unexpectedly.
	s.sessionsMu.Lock()
	states := make([]*sessionState, 0, len(s.sessions))
	for _, st := range s.sessions {
		states = append(states, st)
	}
	s.sessionsMu.Unlock()
	for _, st := range states {
		st.markReplayDone()
		st.cancelPermsForTurn("")
		st.mu.Lock()
		for tid, ch := range st.waiters {
			delete(st.waiters, tid)
			ch <- turnOutcome{err: ipc.NewRPCError(ipc.CodeInternalError, "daemon event stream closed")}
		}
		st.mu.Unlock()
	}
}

func (s *Server) processSessionEvent(d DaemonClient, st *sessionState, ev ipc.EventEmittedParams) {
	st.mu.Lock()
	if ev.Seq > 0 && ev.Seq <= st.lastSeq {
		st.mu.Unlock()
		return
	}
	if ev.Seq > st.lastSeq {
		st.lastSeq = ev.Seq
	}
	isReplay := ev.Seq > 0 && ev.Seq <= st.replayCutoff
	if ev.Seq >= st.replayCutoff {
		st.markReplayDone()
	}
	st.mu.Unlock()

	switch ev.Type {
	case "turn.started":
		st.mu.Lock()
		st.activeTurnID = ev.TurnID
		st.streamedInStep = false
		st.mu.Unlock()

	case "assistant.delta":
		var p struct {
			Channel string `json:"channel"`
			Delta   string `json:"delta"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Delta != "" {
			st.mu.Lock()
			st.streamedInStep = true
			st.mu.Unlock()
			updateType := "agent_message_chunk"
			if p.Channel == "reasoning" {
				updateType = "agent_thought_chunk"
			}
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": updateType,
					"content": map[string]any{
						"type": "text",
						"text": p.Delta,
					},
				},
			})
		}

	case "assistant.message":
		var p struct {
			Text string `json:"text"`
		}
		st.mu.Lock()
		streamed := st.streamedInStep
		st.streamedInStep = false
		st.mu.Unlock()
		if !streamed && json.Unmarshal(ev.Payload, &p) == nil && p.Text != "" {
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content": map[string]any{
						"type": "text",
						"text": p.Text,
					},
				},
			})
		}

	case "tool.proposed":
		var p struct {
			CallID string          `json:"callId"`
			Tool   string          `json:"tool"`
			Tier   int             `json:"tier"`
			Args   json.RawMessage `json:"args"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			st.mu.Lock()
			st.toolNames[p.CallID] = p.Tool
			st.mu.Unlock()
			var rawInput any
			if len(p.Args) > 0 {
				_ = json.Unmarshal(p.Args, &rawInput)
			}
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": "tool_call",
					"toolCallId":    p.CallID,
					"title":         p.Tool,
					"kind":          acpToolKind(p.Tool),
					"status":        "pending",
					"rawInput":      rawInput,
				},
			})
		}

	case "tool.started":
		var p struct {
			CallID string `json:"callId"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    p.CallID,
					"status":        "in_progress",
				},
			})
		}

	case "tool.output_delta":
		var p struct {
			CallID string `json:"callId"`
			Chunk  string `json:"chunk"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" && p.Chunk != "" {
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    p.CallID,
					"status":        "in_progress",
					"content": []map[string]any{
						{
							"type": "content",
							"content": map[string]any{
								"type": "text",
								"text": p.Chunk,
							},
						},
					},
				},
			})
		}

	case "tool.completed":
		var p struct {
			CallID  string          `json:"callId"`
			OK      bool            `json:"ok"`
			Summary string          `json:"summary"`
			Output  json.RawMessage `json:"output"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.CallID != "" {
			status := "completed"
			if !p.OK {
				status = "failed"
			}
			var rawOut any
			if len(p.Output) > 0 {
				_ = json.Unmarshal(p.Output, &rawOut)
			}
			s.sendNotification("session/update", map[string]any{
				"sessionId": ev.SessionID,
				"update": map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    p.CallID,
					"status":        status,
					"rawOutput":     rawOut,
				},
			})
		}

	case "approval.requested":
		if isReplay {
			return
		}
		var p struct {
			ApprovalID string `json:"approvalId"`
			CallID     string `json:"callId"`
			Tier       int    `json:"tier"`
			Summary    string `json:"summary"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			st.mu.Lock()
			toolName := st.toolNames[p.CallID]
			st.mu.Unlock()
			s.dispatchPermissionRequest(d, st, ev.TurnID, p.ApprovalID, p.CallID, toolName, p.Tier, p.Summary)
		}

	case "approval.resolved":
		var p struct {
			ApprovalID string `json:"approvalId"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.ApprovalID != "" {
			st.cancelPermByApproval(p.ApprovalID)
		}

	case "turn.completed":
		st.cancelPermsForTurn(ev.TurnID)
		st.mu.Lock()
		st.activeTurnID = ""
		st.streamedInStep = false
		out := turnOutcome{stopReason: "end_turn"}
		ch := st.waiters[ev.TurnID]
		if ch != nil {
			delete(st.waiters, ev.TurnID)
			st.mu.Unlock()
			ch <- out
		} else {
			if !isReplay && ev.TurnID != "" {
				st.finished[ev.TurnID] = out
			}
			st.mu.Unlock()
		}

	case "turn.failed":
		st.cancelPermsForTurn(ev.TurnID)
		var p struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		out := turnOutcome{stopReason: "cancelled"}
		if p.Code != ipc.CodeExecCancelled {
			out = turnOutcome{
				err: ipc.NewRPCError(p.Code, p.Message),
			}
		}
		st.mu.Lock()
		st.activeTurnID = ""
		st.streamedInStep = false
		ch := st.waiters[ev.TurnID]
		if ch != nil {
			delete(st.waiters, ev.TurnID)
			st.mu.Unlock()
			ch <- out
		} else {
			if !isReplay && ev.TurnID != "" {
				st.finished[ev.TurnID] = out
			}
			st.mu.Unlock()
		}
	}
}

func (s *Server) dispatchPermissionRequest(
	d DaemonClient,
	st *sessionState,
	turnID, approvalID, callID, toolName string,
	tier int,
	summary string,
) {
	if approvalID == "" {
		return
	}
	reqCtx, reqCancel := context.WithCancel(s.ctx)
	st.mu.Lock()
	if st.seenApprovals[approvalID] {
		st.mu.Unlock()
		reqCancel()
		return
	}
	st.seenApprovals[approvalID] = true
	st.permCancels[approvalID] = reqCancel
	st.permTurns[approvalID] = turnID
	st.mu.Unlock()

	if !s.tryGo(func() {
		defer func() {
			reqCancel()
			st.mu.Lock()
			delete(st.permCancels, approvalID)
			delete(st.permTurns, approvalID)
			st.mu.Unlock()
		}()

		options := []map[string]any{
			{
				"optionId": "allow_once",
				"name":     "Allow once",
				"kind":     "allow_once",
			},
		}
		if tier < 2 {
			options = append(options, map[string]any{
				"optionId": "allow_session",
				"name":     "Allow for session",
				"kind":     "allow_always",
			})
		}
		options = append(options, map[string]any{
			"optionId": "deny",
			"name":     "Deny",
			"kind":     "reject_once",
		})

		var resp struct {
			OptionID string `json:"optionId"`
			Outcome  struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}

		err := s.callClient(reqCtx, "session/request_permission", map[string]any{
			"sessionId": st.sessionID,
			"toolCall": map[string]any{
				"toolCallId": callID,
				"title":      summary,
				"kind":       acpToolKind(toolName),
				"status":     "pending",
			},
			"options": options,
		}, &resp)
		if reqCtx.Err() != nil {
			return
		}

		decision := "deny"
		if err == nil {
			selected := resp.Outcome.OptionID
			if selected == "" {
				selected = resp.OptionID
			}
			if !strings.EqualFold(resp.Outcome.Outcome, "cancelled") {
				switch strings.ToLower(strings.TrimSpace(selected)) {
				case "allow_once", "allow":
					decision = "allow_once"
				case "allow_session", "allow_always":
					if tier < 2 {
						decision = "allow_session"
					} else {
						decision = "allow_once"
					}
				}
			}
		}

		if s.ctx.Err() != nil {
			return
		}
		dctx, dcancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer dcancel()
		_, _ = d.ApprovalDecide(dctx, ipc.ApprovalDecideParams{
			SessionID:  st.sessionID,
			ApprovalID: approvalID,
			Decision:   decision,
		})
	}) {
		reqCancel()
		st.mu.Lock()
		delete(st.permCancels, approvalID)
		delete(st.permTurns, approvalID)
		st.mu.Unlock()
	}
}

func parseACPPrompt(raw json.RawMessage) (string, []ipc.TurnAttachment, error) {
	if len(raw) == 0 {
		return "", nil, errors.New("missing prompt")
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr, nil, nil
	}

	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		URI      string `json:"uri"`
		Resource *struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", nil, err
	}

	var textParts []string
	var attachments []ipc.TurnAttachment
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				textParts = append(textParts, b.Text)
			}
		case "resource_link":
			if p := fileURIToPath(b.URI); p != "" {
				attachments = append(attachments, ipc.TurnAttachment{Type: "file_ref", Path: p})
			} else if b.URI != "" {
				textParts = append(textParts, b.URI)
			}
		case "resource":
			if b.Resource != nil {
				if b.Resource.Text != "" {
					textParts = append(textParts, b.Resource.Text)
				} else if p := fileURIToPath(b.Resource.URI); p != "" {
					attachments = append(attachments, ipc.TurnAttachment{Type: "file_ref", Path: p})
				}
			}
		}
	}
	return strings.Join(textParts, "\n"), attachments, nil
}

func fileURIToPath(rawURI string) string {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || u.Scheme != "file" {
		return ""
	}
	return u.Path
}

func acpToolKind(tool string) string {
	switch tool {
	case "fs_read", "fs_list":
		return "read"
	case "fs_search":
		return "search"
	case "fs_patch":
		return "edit"
	case "exec_run":
		return "execute"
	default:
		return "other"
	}
}

func (s *Server) sendRPCOrInternalError(id ipc.RpcID, err error) {
	var rpcErr *ipc.RPCError
	if errors.As(err, &rpcErr) {
		s.sendError(id, rpcErr.Code, rpcErr.Message)
		return
	}
	s.sendError(id, ipc.CodeInternalError, err.Error())
}

func unmarshalParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return errors.New("missing params")
	}
	return json.Unmarshal(raw, dst)
}
