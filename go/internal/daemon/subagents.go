package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

const (
	maxSubagentDepth             = 1
	maxActiveSubagentsPerSession = 4
)

type agentSpawnArgs struct {
	Role string `json:"role"`
	Goal string `json:"goal"`
	Wait *bool  `json:"wait,omitempty"`
}

type agentStatusArgs struct {
	SubagentID string `json:"subagentId,omitempty"`
}

type agentCancelArgs struct {
	SubagentID string `json:"subagentId"`
	Reason     string `json:"reason,omitempty"`
}

type subagentOutcome struct {
	Status  string
	Summary string
}

func subagentSystemPrompt(role string) string {
	switch role {
	case "explorer":
		return "[Subagent Profile: explorer (depth 1/1, read-only)]\n" +
			"You are a read-only explorer subagent. Inspect files and search code using fs_list, fs_read, fs_search, and read-only exec_run (sandboxProfile=read_only). " +
			"Do not attempt to modify files or spawn further subagents. Return a concise, factual summary with exact file paths and symbol names."
	case "verifier":
		return "[Subagent Profile: verifier (depth 1/1, read-only + test execution)]\n" +
			"You are a verifier subagent. Inspect files and run build/test/lint commands using fs_list, fs_read, fs_search, and exec_run. " +
			"Do not attempt to modify files or spawn further subagents. Report exact verification commands run and pass/fail results."
	case "coder":
		return "[Subagent Profile: coder (depth 1/1, workspace-write)]\n" +
			"You are a coder subagent. Implement the requested workspace changes cleanly using fs_list, fs_read, fs_search, fs_patch, and exec_run. " +
			"Do not attempt to spawn further subagents. Return a concise summary of files changed and checks run."
	default:
		return ""
	}
}

func (d *Daemon) registerSubagentWaiter(subagentID string) chan subagentOutcome {
	ch := make(chan subagentOutcome, 1)
	d.subagentWaitersMu.Lock()
	d.subagentWaiters[subagentID] = ch
	d.subagentWaitersMu.Unlock()
	return ch
}

func (d *Daemon) resolveSubagentWaiter(subagentID string, outcome subagentOutcome) {
	d.subagentWaitersMu.Lock()
	ch := d.subagentWaiters[subagentID]
	delete(d.subagentWaiters, subagentID)
	d.subagentWaitersMu.Unlock()
	if ch != nil {
		select {
		case ch <- outcome:
		default:
		}
		close(ch)
	}
}

func (d *Daemon) emitParentEvent(ctx context.Context, parentSessionID, parentTurnID, eventType string, payload any) {
	if actor := d.getOrCreateActor(parentSessionID); actor != nil {
		_, _ = actor.emitEvent(ctx, store.AppendEventInput{
			SessionID: parentSessionID,
			TurnID:    parentTurnID,
			Type:      eventType,
			Payload:   payload,
		})
		return
	}
	_, _ = d.store.AppendEvent(ctx, store.AppendEventInput{
		SessionID: parentSessionID,
		TurnID:    parentTurnID,
		Type:      eventType,
		Payload:   payload,
	})
}

func (d *Daemon) notifySubagentApprovalNeeded(ctx context.Context, childSessionID string, ap store.Approval) {
	sub, err := d.store.GetSubagentByChildSession(ctx, childSessionID)
	if err != nil || sub == nil {
		return
	}
	_ = d.store.UpdateSubagentStatus(ctx, sub.ID, "awaiting_approval", "")
	d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.approval_needed", map[string]any{
		"subagentId":     sub.ID,
		"childSessionId": childSessionID,
		"subagentRole":   sub.Role,
		"approvalId":     ap.ApprovalID,
		"childTurnId":    ap.TurnID,
		"callId":         ap.CallID,
		"tool":           ap.ToolName,
		"tier":           ap.Tier,
		"summary":        ap.Summary,
		"command":        ap.Command,
		"paths":          ap.Paths,
	})
}

func (d *Daemon) notifySubagentApprovalResolved(ctx context.Context, childSessionID string, ap *store.Approval) {
	if ap == nil {
		return
	}
	sub, err := d.store.GetSubagentByChildSession(ctx, childSessionID)
	if err != nil || sub == nil {
		return
	}
	if sub.Status == "awaiting_approval" {
		_ = d.store.ResumeSubagentFromApproval(ctx, sub.ID)
	}
	resolvedBy := "local-client"
	if ap.ResolvedBy != nil && *ap.ResolvedBy != "" {
		resolvedBy = *ap.ResolvedBy
	}
	d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.approval_resolved", map[string]any{
		"subagentId":     sub.ID,
		"childSessionId": childSessionID,
		"approvalId":     ap.ApprovalID,
		"decision":       ap.Decision,
		"resolvedBy":     resolvedBy,
	})
}

func (d *Daemon) notifySubagentFinished(ctx context.Context, childSessionID, status, summary string) {
	sub, err := d.store.GetSubagentByChildSession(ctx, childSessionID)
	if err != nil || sub == nil {
		return
	}
	if d.redactor != nil && summary != "" {
		summary = d.redactor.Redact(summary)
	}
	won, err := d.store.MarkSubagentTerminal(ctx, sub.ID, status, summary)
	if err != nil || !won {
		return
	}
	switch status {
	case "completed":
		d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.completed", map[string]any{
			"subagentId":     sub.ID,
			"childSessionId": childSessionID,
			"role":           sub.Role,
			"summary":        summary,
		})
	case "cancelled":
		d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.cancelled", map[string]any{
			"subagentId":     sub.ID,
			"childSessionId": childSessionID,
			"role":           sub.Role,
			"reason":         summary,
		})
	default:
		d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.failed", map[string]any{
			"subagentId":     sub.ID,
			"childSessionId": childSessionID,
			"role":           sub.Role,
			"error":          summary,
		})
	}
	d.resolveSubagentWaiter(sub.ID, subagentOutcome{Status: status, Summary: summary})
}

func (d *Daemon) spawnSubagentTool(
	turnCtx context.Context,
	parentSess *store.Session,
	parentTurnID string,
	modelOverride string,
	rawArgs json.RawMessage,
) (outputJSON json.RawMessage, ok bool, summary string, cancelled bool) {
	rawArgs = normalizeToolCallArgsForTool("agent_spawn", rawArgs)
	var args agentSpawnArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "invalid agent_spawn args", false
	}
	role := strings.ToLower(strings.TrimSpace(args.Role))
	goal := strings.TrimSpace(args.Goal)
	if role != "explorer" && role != "coder" && role != "verifier" {
		b, _ := json.Marshal(map[string]any{"error": fmt.Sprintf("invalid subagent role %q", args.Role)})
		return b, false, "invalid subagent role", false
	}
	if goal == "" {
		b, _ := json.Marshal(map[string]any{"error": "goal must not be empty"})
		return b, false, "missing subagent goal", false
	}

	// Enforce max_depth = 1 durably via SQLite subagents table.
	if parentSub, err := d.store.GetSubagentByChildSession(turnCtx, parentSess.SessionID); err == nil && parentSub != nil {
		b, _ := json.Marshal(map[string]any{
			"error": fmt.Sprintf("subagent recursion depth limit reached (max_depth = %d)", maxSubagentDepth),
		})
		return b, false, "recursion depth limit reached", false
	}

	activeCount, err := d.store.CountActiveSubagents(turnCtx, parentSess.SessionID)
	if err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "failed to check active subagents", false
	}
	if activeCount >= maxActiveSubagentsPerSession {
		b, _ := json.Marshal(map[string]any{
			"error": fmt.Sprintf("per-session active subagent cap (%d) reached", maxActiveSubagentsPerSession),
		})
		return b, false, "active subagent cap reached", false
	}

	childModel := parentSess.Model
	if strings.TrimSpace(modelOverride) != "" {
		childModel = strings.TrimSpace(modelOverride)
	}
	childSess, err := d.store.CreateSession(context.Background(), store.CreateSessionParams{
		Title:           fmt.Sprintf("[%s] %s", role, truncateUTF8(goal, 60)),
		WorkspaceRoot:   parentSess.WorkspaceRoot,
		ProviderProfile: parentSess.ProviderProfile,
		Model:           childModel,
		ApprovalPolicy:  parentSess.ApprovalPolicy,
		UserConfigOnly:  parentSess.UserConfigOnly,
	})
	if err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "failed to create child session", false
	}

	subID := store.NewID("sub")
	if err := d.store.CreateSubagent(context.Background(), store.Subagent{
		ID:              subID,
		ParentSessionID: parentSess.SessionID,
		ParentTurnID:    parentTurnID,
		ChildSessionID:  childSess.SessionID,
		Role:            role,
		Goal:            d.redactor.Redact(goal),
		Status:          "running",
	}); err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "failed to persist subagent", false
	}

	waitCh := d.registerSubagentWaiter(subID)
	d.emitParentEvent(context.Background(), parentSess.SessionID, parentTurnID, "subagent.started", map[string]any{
		"subagentId":     subID,
		"parentTurnId":   parentTurnID,
		"childSessionId": childSess.SessionID,
		"role":           role,
		"goal":           d.redactor.Redact(goal),
	})

	var mo *string
	if strings.TrimSpace(modelOverride) != "" {
		v := strings.TrimSpace(modelOverride)
		mo = &v
	}
	if _, rpcErr := d.submitTurn(context.Background(), ipc.TurnSubmitParams{
		SessionID:     childSess.SessionID,
		Prompt:        goal,
		ModelOverride: mo,
	}); rpcErr != nil {
		won, _ := d.store.MarkSubagentTerminal(context.Background(), subID, "failed", rpcErr.Message)
		if won {
			d.emitParentEvent(context.Background(), parentSess.SessionID, parentTurnID, "subagent.failed", map[string]any{
				"subagentId":     subID,
				"childSessionId": childSess.SessionID,
				"role":           role,
				"error":          rpcErr.Message,
			})
			d.resolveSubagentWaiter(subID, subagentOutcome{Status: "failed", Summary: rpcErr.Message})
		}
		b, _ := json.Marshal(map[string]any{"error": rpcErr.Message})
		return b, false, rpcErr.Message, false
	}

	waitForDone := true
	if args.Wait != nil {
		waitForDone = *args.Wait
	}
	if !waitForDone {
		b, _ := json.Marshal(map[string]any{
			"subagentId":     subID,
			"childSessionId": childSess.SessionID,
			"role":           role,
			"status":         "running",
		})
		return b, true, fmt.Sprintf("spawned %s (%s)", role, subID), false
	}

	select {
	case outcome := <-waitCh:
		var lastSeq int64
		if cs, cerr := d.store.GetSession(context.Background(), childSess.SessionID); cerr == nil && cs != nil {
			lastSeq = cs.LastSeq
		}
		resMap := map[string]any{
			"subagentId":     subID,
			"childSessionId": childSess.SessionID,
			"role":           role,
			"status":         outcome.Status,
			"summary":        outcome.Summary,
			"lastSeq":        lastSeq,
		}
		b, _ := json.Marshal(resMap)
		if outcome.Status == "completed" {
			return b, true, fmt.Sprintf("%s completed (%s)", role, subID), false
		}
		return b, false, fmt.Sprintf("%s %s (%s)", role, outcome.Status, subID), false

	case <-turnCtx.Done():
		_, _ = d.cancelSubagent(context.Background(), subID, "parent turn cancelled")
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
		return nil, false, "cancelled", true
	}
}

func (d *Daemon) subagentStatusTool(ctx context.Context, parentSessionID string, rawArgs json.RawMessage) (json.RawMessage, bool, string) {
	var args agentStatusArgs
	if trimmed := strings.TrimSpace(string(rawArgs)); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, false, "invalid agent_status args"
		}
	}

	var list []store.Subagent
	if strings.TrimSpace(args.SubagentID) != "" {
		sub, err := d.store.GetSubagent(ctx, strings.TrimSpace(args.SubagentID))
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, false, "subagent not found"
		}
		if sub.ParentSessionID != parentSessionID {
			b, _ := json.Marshal(map[string]any{"error": "subagent does not belong to current session"})
			return b, false, "subagent ownership mismatch"
		}
		list = []store.Subagent{*sub}
	} else {
		var err error
		list, err = d.store.ListSubagents(ctx, parentSessionID, 50)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, false, err.Error()
		}
	}

	infos := d.enrichSubagents(ctx, list)
	b, _ := json.Marshal(map[string]any{"subagents": infos})
	return b, true, fmt.Sprintf("%d subagent(s)", len(infos))
}

func (d *Daemon) subagentCancelTool(ctx context.Context, parentSessionID string, rawArgs json.RawMessage) (json.RawMessage, bool, string) {
	var args agentCancelArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "invalid agent_cancel args"
	}
	sub, err := d.store.GetSubagent(ctx, strings.TrimSpace(args.SubagentID))
	if err != nil {
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return b, false, "subagent not found"
	}
	if sub.ParentSessionID != parentSessionID {
		b, _ := json.Marshal(map[string]any{"error": "subagent does not belong to current session"})
		return b, false, "subagent ownership mismatch"
	}
	res, rpcErr := d.cancelSubagent(ctx, sub.ID, args.Reason)
	if rpcErr != nil {
		b, _ := json.Marshal(map[string]any{"error": rpcErr.Message})
		return b, false, rpcErr.Message
	}
	b, _ := json.Marshal(res)
	return b, true, fmt.Sprintf("cancelled %s", sub.ID)
}

func (d *Daemon) cancelSubagent(ctx context.Context, subagentID, reason string) (*ipc.SubagentCancelResult, *ipc.RPCError) {
	sub, err := d.store.GetSubagent(ctx, strings.TrimSpace(subagentID))
	if err != nil {
		if errors.Is(err, store.ErrSubagentNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "cancelled by user"
	}
	if d.redactor != nil {
		cleanReason = d.redactor.Redact(cleanReason)
	}

	won, err := d.store.MarkSubagentTerminal(ctx, sub.ID, "cancelled", cleanReason)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	_, _ = d.cancelTurn(ctx, ipc.TurnCancelParams{
		SessionID: sub.ChildSessionID,
		Reason:    cleanReason,
	})

	if won {
		d.emitParentEvent(ctx, sub.ParentSessionID, sub.ParentTurnID, "subagent.cancelled", map[string]any{
			"subagentId":     sub.ID,
			"childSessionId": sub.ChildSessionID,
			"role":           sub.Role,
			"reason":         cleanReason,
		})
		d.resolveSubagentWaiter(sub.ID, subagentOutcome{Status: "cancelled", Summary: cleanReason})
		return &ipc.SubagentCancelResult{
			Cancelled:      true,
			SubagentID:     sub.ID,
			ChildSessionID: sub.ChildSessionID,
			Status:         "cancelled",
		}, nil
	}

	latest, gerr := d.store.GetSubagent(ctx, sub.ID)
	status := sub.Status
	if gerr == nil && latest != nil {
		status = latest.Status
	}
	return &ipc.SubagentCancelResult{
		Cancelled:      false,
		SubagentID:     sub.ID,
		ChildSessionID: sub.ChildSessionID,
		Status:         status,
	}, nil
}

func (d *Daemon) enrichSubagents(ctx context.Context, list []store.Subagent) []ipc.SubagentInfo {
	out := make([]ipc.SubagentInfo, 0, len(list))
	for _, s := range list {
		var lastSeq int64
		if cs, err := d.store.GetSession(ctx, s.ChildSessionID); err == nil && cs != nil {
			lastSeq = cs.LastSeq
		}
		out = append(out, ipc.SubagentInfo{
			ID:              s.ID,
			ParentSessionID: s.ParentSessionID,
			ParentTurnID:    s.ParentTurnID,
			ChildSessionID:  s.ChildSessionID,
			Role:            s.Role,
			Goal:            s.Goal,
			Status:          s.Status,
			Summary:         s.Summary,
			LastSeq:         lastSeq,
			CreatedAt:       s.CreatedAt,
			UpdatedAt:       s.UpdatedAt,
		})
	}
	return out
}

func (d *Daemon) listSubagentsRPC(ctx context.Context, params ipc.SubagentListParams) (*ipc.SubagentListResult, *ipc.RPCError) {
	list, err := d.store.ListSubagents(ctx, params.SessionID, params.Limit)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.SubagentListResult{
		Subagents: d.enrichSubagents(ctx, list),
	}, nil
}

func (d *Daemon) cancelSubagentRPC(ctx context.Context, params ipc.SubagentCancelParams) (*ipc.SubagentCancelResult, *ipc.RPCError) {
	if strings.TrimSpace(params.SubagentID) == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "subagentId must not be empty")
	}
	return d.cancelSubagent(ctx, params.SubagentID, params.Reason)
}
