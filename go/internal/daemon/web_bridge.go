package daemon

import (
	"context"
	"errors"
	"strings"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/store"
	"github.com/vask-ai/vask/internal/web"
)

func (d *Daemon) Status(_ context.Context) web.StatusInfo {
	st := d.vault.Status()
	return web.StatusInfo{
		DaemonVersion:    DaemonVersion,
		VaultUnlocked:    !st.Locked,
		VaultMode:        st.Mode,
		RunnerReady:      d.runnerReady(),
		LandlockABI:      ipc.ProbeLandlockABI(),
		DefaultWorkspace: d.defaultWorkspace,
		Capabilities: ipc.DaemonCapabilities{
			Providers: []string{string(llm.ProviderOpenAICompat), string(llm.ProviderGemini), string(llm.ProviderAnthropic)},
			MCP:       true,
			ACP:       false,
		},
	}
}

func (d *Daemon) ListSessions(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, *ipc.RPCError) {
	sessions, err := d.store.ListSessions(ctx, params.Limit, params.Status)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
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
	return &ipc.SessionListResult{Sessions: summaries}, nil
}

func (d *Daemon) CreateSession(ctx context.Context, params ipc.SessionCreateParams) (*ipc.SessionCreateResult, *ipc.RPCError) {
	return d.createSession(ctx, params)
}

func (d *Daemon) AttachSessionSnapshot(ctx context.Context, sessionID string, afterSeq int64) (*ipc.SessionAttachResult, *ipc.RPCError) {
	if sessionID == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "sessionId must not be empty")
	}
	if afterSeq < 0 {
		return nil, ipc.NewRPCError(ipc.CodeInvalidCursor, "afterSeq must be >= 0")
	}
	sess, err := d.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	if afterSeq > sess.LastSeq {
		return nil, ipc.NewRPCError(ipc.CodeInvalidCursor, "afterSeq out of bounds")
	}
	pending, err := d.store.ListPendingApprovalsWithSubagents(ctx, sessionID)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.SessionAttachResult{
		SessionID:        sess.SessionID,
		Status:           sess.Status,
		LastSeq:          sess.LastSeq,
		PendingApprovals: toPendingSummaries(pending),
		ProviderProfile:  sess.ProviderProfile,
		Model:            sess.Model,
		Mode:             sess.Mode,
		ApprovalPolicy:   sess.ApprovalPolicy,
	}, nil
}

func (d *Daemon) SubscribeSession(ctx context.Context, sessionID string, afterSeq int64) (*store.Subscription, *ipc.RPCError) {
	if sessionID == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "sessionId must not be empty")
	}
	sub, err := d.store.Subscribe(ctx, sessionID, afterSeq)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrSessionNotFound):
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		case errors.Is(err, store.ErrInvalidCursor):
			return nil, ipc.NewRPCError(ipc.CodeInvalidCursor, err.Error())
		default:
			return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
		}
	}
	return sub, nil
}

func (d *Daemon) SubmitTurn(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, *ipc.RPCError) {
	return d.submitTurn(ctx, params)
}

func (d *Daemon) CancelTurn(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, *ipc.RPCError) {
	return d.cancelTurn(ctx, params)
}

func (d *Daemon) DecideApproval(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, *ipc.RPCError) {
	return d.decideApproval(ctx, params)
}

func (d *Daemon) SessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, *ipc.RPCError) {
	return d.sessionDiff(ctx, params)
}

func (d *Daemon) SessionCompact(ctx context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, *ipc.RPCError) {
	return d.compactSession(ctx, params.SessionID, params.Instructions, false, "", "")
}

func (d *Daemon) SessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, *ipc.RPCError) {
	return d.sessionRewind(ctx, params)
}

func (d *Daemon) ListModels(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, *ipc.RPCError) {
	return d.listModels(ctx, params)
}

func (d *Daemon) ListMCP(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, *ipc.RPCError) {
	return d.listMCP(ctx, params)
}

func (d *Daemon) ReloadMCP(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, *ipc.RPCError) {
	return d.reloadMCP(ctx, params)
}

func (d *Daemon) ListSubagents(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, *ipc.RPCError) {
	return d.listSubagentsRPC(ctx, params)
}

func (d *Daemon) CancelSubagent(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, *ipc.RPCError) {
	return d.cancelSubagentRPC(ctx, params)
}

func (d *Daemon) ListSchedules(ctx context.Context) (*ipc.ScheduleListResult, *ipc.RPCError) {
	return d.listSchedulesRPC(ctx)
}

func (d *Daemon) CreateSchedule(ctx context.Context, params ipc.ScheduleCreateParams) (*ipc.ScheduleCreateResult, *ipc.RPCError) {
	return d.createScheduleRPC(ctx, params)
}

func (d *Daemon) ToggleSchedule(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, *ipc.RPCError) {
	return d.toggleScheduleRPC(ctx, params)
}

func (d *Daemon) DeleteSchedule(ctx context.Context, params ipc.ScheduleDeleteParams) (*ipc.ScheduleDeleteResult, *ipc.RPCError) {
	return d.deleteScheduleRPC(ctx, params)
}

func (d *Daemon) RunScheduleNow(ctx context.Context, params ipc.ScheduleRunNowParams) (*ipc.ScheduleRunNowResult, *ipc.RPCError) {
	return d.runScheduleNowRPC(ctx, params)
}

func (d *Daemon) TrackSecret(secret string) {
	if d.redactor != nil && secret != "" {
		d.redactor.Track(secret)
	}
}

func (d *Daemon) RedactString(s string) string {
	if d.redactor != nil {
		return d.redactor.Redact(s)
	}
	return s
}

func (d *Daemon) webStatus() ipc.WebStatusResult {
	d.webMu.Lock()
	srv := d.webSrv
	d.webMu.Unlock()
	if srv == nil {
		return ipc.WebStatusResult{Enabled: false}
	}
	return ipc.WebStatusResult{
		Enabled:   true,
		Addr:      srv.Addr(),
		URL:       srv.URL(),
		TokenPath: srv.TokenPath(),
	}
}

func (d *Daemon) ensureWebServer(params ipc.WebEnsureParams) (*ipc.WebEnsureResult, *ipc.RPCError) {
	if d.isClosing() || d.ctx.Err() != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, "daemon shutting down")
	}

	d.webMu.Lock()
	defer d.webMu.Unlock()

	if d.ctx.Err() != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, "daemon shutting down")
	}

	if d.webSrv == nil {
		addr := strings.TrimSpace(params.Addr)
		if addr == "" {
			addr = web.DefaultWebAddr
		}
		// Dynamic web.ensure over UDS always enforces localhost-only (AllowRemote: false).
		srv, err := web.NewServer(d.ctx, web.Config{
			Addr:        addr,
			AllowRemote: false,
			TokenPath:   d.cfg.WebTokenPath,
		}, d)
		if err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		d.webSrv = srv
	}

	res := &ipc.WebEnsureResult{
		Enabled:   true,
		Addr:      d.webSrv.Addr(),
		URL:       d.webSrv.URL(),
		TokenPath: d.webSrv.TokenPath(),
	}
	if params.IssueLoginCode {
		code, err := d.webSrv.IssueLoginCode()
		if err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
		}
		res.LoginCode = code
	}
	return res, nil
}

// WebURL returns the active Web UI URL if enabled, or empty string otherwise.
func (d *Daemon) WebURL() string {
	d.webMu.Lock()
	srv := d.webSrv
	d.webMu.Unlock()
	if srv == nil {
		return ""
	}
	return srv.URL()
}

// WebTokenPath returns the active Web UI token file path if enabled, or empty string otherwise.
func (d *Daemon) WebTokenPath() string {
	d.webMu.Lock()
	srv := d.webSrv
	d.webMu.Unlock()
	if srv == nil {
		return ""
	}
	return srv.TokenPath()
}
