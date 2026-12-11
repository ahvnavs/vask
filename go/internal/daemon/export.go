package daemon

import (
	"context"
	"errors"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

// sessionExport returns session metadata plus the full immutable event log
// (transcript input, assistant messages, tool calls/results, approvals, and
// turn lifecycle events) in ascending seq order. The export is read-only: it
// never mutates the event log or session state.
func (d *Daemon) sessionExport(ctx context.Context, params ipc.SessionExportParams) (*ipc.SessionExportResult, *ipc.RPCError) {
	if params.SessionID == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "sessionId must not be empty")
	}
	sess, err := d.store.GetSession(ctx, params.SessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	events, err := d.store.ReplayEvents(ctx, params.SessionID, 0)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	exported := make([]ipc.SessionExportEvent, 0, len(events))
	for _, ev := range events {
		if ev.Seq > sess.LastSeq {
			break
		}
		exported = append(exported, ipc.SessionExportEvent{
			SessionID: ev.SessionID,
			Seq:       ev.Seq,
			TurnID:    ev.TurnID,
			OpID:      d.redactor.Redact(ev.OpID),
			Type:      ev.Type,
			Payload:   d.redactor.RedactJSON(ev.Payload),
			TsUnixMs:  ev.TsUnixMs,
		})
	}
	return &ipc.SessionExportResult{
		Session: ipc.SessionSummary{
			SessionID:     sess.SessionID,
			Title:         d.redactor.Redact(sess.Title),
			WorkspaceRoot: d.redactor.Redact(sess.WorkspaceRoot),
			Status:        sess.Status,
			LastSeq:       sess.LastSeq,
			UpdatedAt:     sess.UpdatedAtUnixMs,
		},
		ProviderProfile: d.redactor.Redact(sess.ProviderProfile),
		Model:           d.redactor.Redact(sess.Model),
		Mode:            sess.Mode,
		ApprovalPolicy:  sess.ApprovalPolicy,
		CreatedAt:       sess.CreatedAtUnixMs,
		Events:          exported,
	}, nil
}
