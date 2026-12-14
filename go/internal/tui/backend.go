package tui

import (
	"context"

	"github.com/vask-ai/vask/internal/client"
	"github.com/vask-ai/vask/internal/ipc"
)

// DaemonBackend abstracts the async RPC operations needed by the Bubble Tea v2 model.
// Implementations must never be called synchronously inside Model.Update; they are invoked
// strictly inside tea.Cmd closures.
type DaemonBackend interface {
	SessionList(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, error)
	SessionAttach(ctx context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error)
	SessionDetach(ctx context.Context, sessionID string) (*ipc.SessionDetachResult, error)
	TurnSubmit(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error)
	TurnCancel(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error)
	ApprovalDecide(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error)
	ModelsList(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, error)
	MCPList(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, error)
	MCPReload(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, error)
	SessionCompact(ctx context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, error)
	SessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, error)
	SessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, error)
	SubagentList(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, error)
	SubagentCancel(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, error)
	ScheduleList(ctx context.Context) (*ipc.ScheduleListResult, error)
	ScheduleToggle(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, error)
	ScheduleDelete(ctx context.Context, id string) (*ipc.ScheduleDeleteResult, error)
	ScheduleRunNow(ctx context.Context, id string) (*ipc.ScheduleRunNowResult, error)
	Events() <-chan ipc.EventEmittedParams
	Close() error
}

// ClientBackend adapts *client.Client to DaemonBackend.
type ClientBackend struct {
	c *client.Client
}

// NewClientBackend wraps an initialized *client.Client for use by the TUI.
func NewClientBackend(c *client.Client) *ClientBackend {
	return &ClientBackend{c: c}
}

func (b *ClientBackend) SessionList(ctx context.Context, params ipc.SessionListParams) (*ipc.SessionListResult, error) {
	return b.c.SessionList(ctx, params)
}

func (b *ClientBackend) SessionAttach(ctx context.Context, params ipc.SessionAttachParams) (*ipc.SessionAttachResult, error) {
	return b.c.SessionAttach(ctx, params)
}

func (b *ClientBackend) SessionDetach(ctx context.Context, sessionID string) (*ipc.SessionDetachResult, error) {
	return b.c.SessionDetach(ctx, sessionID)
}

func (b *ClientBackend) TurnSubmit(ctx context.Context, params ipc.TurnSubmitParams) (*ipc.TurnSubmitResult, error) {
	return b.c.TurnSubmit(ctx, params)
}

func (b *ClientBackend) TurnCancel(ctx context.Context, params ipc.TurnCancelParams) (*ipc.TurnCancelResult, error) {
	return b.c.TurnCancel(ctx, params)
}

func (b *ClientBackend) ApprovalDecide(ctx context.Context, params ipc.ApprovalDecideParams) (*ipc.ApprovalDecideResult, error) {
	return b.c.ApprovalDecide(ctx, params)
}

func (b *ClientBackend) ModelsList(ctx context.Context, params ipc.ModelsListParams) (*ipc.ModelsListResult, error) {
	return b.c.ModelsList(ctx, params)
}

func (b *ClientBackend) MCPList(ctx context.Context, params ipc.MCPListParams) (*ipc.MCPListResult, error) {
	return b.c.MCPList(ctx, params)
}

func (b *ClientBackend) MCPReload(ctx context.Context, params ipc.MCPReloadParams) (*ipc.MCPReloadResult, error) {
	return b.c.MCPReload(ctx, params)
}

func (b *ClientBackend) SessionCompact(ctx context.Context, params ipc.SessionCompactParams) (*ipc.SessionCompactResult, error) {
	return b.c.SessionCompact(ctx, params)
}

func (b *ClientBackend) SessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, error) {
	return b.c.SessionDiff(ctx, params)
}

func (b *ClientBackend) SessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, error) {
	return b.c.SessionRewind(ctx, params)
}

func (b *ClientBackend) SubagentList(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, error) {
	return b.c.SubagentList(ctx, params)
}

func (b *ClientBackend) SubagentCancel(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, error) {
	return b.c.SubagentCancel(ctx, params)
}

func (b *ClientBackend) ScheduleList(ctx context.Context) (*ipc.ScheduleListResult, error) {
	return b.c.ScheduleList(ctx)
}

func (b *ClientBackend) ScheduleToggle(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, error) {
	return b.c.ScheduleToggle(ctx, params)
}

func (b *ClientBackend) ScheduleDelete(ctx context.Context, id string) (*ipc.ScheduleDeleteResult, error) {
	return b.c.ScheduleDelete(ctx, id)
}

func (b *ClientBackend) ScheduleRunNow(ctx context.Context, id string) (*ipc.ScheduleRunNowResult, error) {
	return b.c.ScheduleRunNow(ctx, id)
}

func (b *ClientBackend) Events() <-chan ipc.EventEmittedParams {
	return b.c.Events()
}

func (b *ClientBackend) Close() error {
	return b.c.Close()
}

func (b *ClientBackend) SessionExport(ctx context.Context, params ipc.SessionExportParams) (*ipc.SessionExportResult, error) {
	return b.c.SessionExport(ctx, params)
}
