package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Subagent represents a durable child subagent run linked to a parent session and turn.
type Subagent struct {
	ID              string `json:"id"`
	ParentSessionID string `json:"parentSessionId"`
	ParentTurnID    string `json:"parentTurnId"`
	ChildSessionID  string `json:"childSessionId"`
	Role            string `json:"role"`
	Goal            string `json:"goal"`
	Status          string `json:"status"`
	Summary         string `json:"summary"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}

// PendingApprovalRecord pairs a pending Approval with optional parent-bubbled subagent metadata.
type PendingApprovalRecord struct {
	Approval
	SubagentID   string
	SubagentRole string
}

// Schedule represents a persistent cron or interval task definition in SQLite.
type Schedule struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	WorkspaceRoot string  `json:"workspaceRoot"`
	CronExpr      string  `json:"cronExpr"`
	Prompt        string  `json:"prompt"`
	Profile       string  `json:"profile"`
	Model         string  `json:"model"`
	ApprovalMode  string  `json:"approvalMode"`
	Enabled       bool    `json:"enabled"`
	LastRunAt     *int64  `json:"lastRunAt,omitempty"`
	NextRunAt     int64   `json:"nextRunAt"`
	LastSessionID *string `json:"lastSessionId,omitempty"`
	LastStatus    *string `json:"lastStatus,omitempty"`
	CreatedAt     int64   `json:"createdAt"`
}

// CreateSubagent inserts a durable subagent row.
func (s *Store) CreateSubagent(ctx context.Context, sub Subagent) error {
	if strings.TrimSpace(sub.ID) == "" {
		return errors.New("subagent id must not be empty")
	}
	if strings.TrimSpace(sub.ParentSessionID) == "" || strings.TrimSpace(sub.ChildSessionID) == "" {
		return errors.New("parentSessionId and childSessionId must not be empty")
	}
	now := time.Now().UnixMilli()
	if sub.CreatedAt == 0 {
		sub.CreatedAt = now
	}
	if sub.UpdatedAt == 0 {
		sub.UpdatedAt = sub.CreatedAt
	}
	if sub.Status == "" {
		sub.Status = "queued"
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writerDB.ExecContext(ctx, `
		INSERT INTO subagents (
			id, parent_session_id, parent_turn_id, child_session_id,
			role, goal, status, summary, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sub.ID,
		sub.ParentSessionID,
		sub.ParentTurnID,
		sub.ChildSessionID,
		sub.Role,
		sub.Goal,
		sub.Status,
		sub.Summary,
		sub.CreatedAt,
		sub.UpdatedAt,
	)
	return err
}

// GetSubagent fetches a subagent record by ID.
func (s *Store) GetSubagent(ctx context.Context, id string) (*Subagent, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT id, parent_session_id, parent_turn_id, child_session_id,
		       role, goal, status, summary, created_at, updated_at
		FROM subagents WHERE id = ?`, id)
	sub, err := scanSubagent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSubagentNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

// GetSubagentByChildSession fetches the subagent record owning childSessionID, if any.
func (s *Store) GetSubagentByChildSession(ctx context.Context, childSessionID string) (*Subagent, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT id, parent_session_id, parent_turn_id, child_session_id,
		       role, goal, status, summary, created_at, updated_at
		FROM subagents WHERE child_session_id = ?`, childSessionID)
	sub, err := scanSubagent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSubagentNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

// ListSubagents lists subagent runs, optionally filtered by parentSessionID.
func (s *Store) ListSubagents(ctx context.Context, parentSessionID string, limit int) ([]Subagent, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `
		SELECT id, parent_session_id, parent_turn_id, child_session_id,
		       role, goal, status, summary, created_at, updated_at
		FROM subagents`
	var args []any
	if strings.TrimSpace(parentSessionID) != "" {
		query += ` WHERE parent_session_id = ?`
		args = append(args, parentSessionID)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.readerDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Subagent, 0)
	for rows.Next() {
		sub, err := scanSubagent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// CountActiveSubagents returns the count of non-terminal subagents for parentSessionID.
func (s *Store) CountActiveSubagents(ctx context.Context, parentSessionID string) (int, error) {
	var count int
	err := s.readerDB.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM subagents
		WHERE parent_session_id = ? AND status IN ('queued', 'running', 'awaiting_approval')`,
		parentSessionID,
	).Scan(&count)
	return count, err
}

// UpdateSubagentStatus updates status, optional summary (preserved if empty), and updated_at
// only while the subagent is in a non-terminal state so late updates cannot clobber terminal state.
func (s *Store) UpdateSubagentStatus(ctx context.Context, id, status, summary string) error {
	now := time.Now().UnixMilli()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var res sql.Result
	var err error
	if summary != "" {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE subagents
			SET status = ?, summary = ?, updated_at = ?
			WHERE id = ? AND status IN ('queued', 'running', 'awaiting_approval')`, status, summary, now, id)
	} else {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE subagents
			SET status = ?, updated_at = ?
			WHERE id = ? AND status IN ('queued', 'running', 'awaiting_approval')`, status, now, id)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// Distinguish missing row from already-terminal row.
		var exists int
		if qerr := s.writerDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM subagents WHERE id = ?`, id).Scan(&exists); qerr == nil && exists == 0 {
			return ErrSubagentNotFound
		}
	}
	return nil
}

// ResumeSubagentFromApproval transitions a subagent from awaiting_approval back to running.
func (s *Store) ResumeSubagentFromApproval(ctx context.Context, id string) error {
	now := time.Now().UnixMilli()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.writerDB.ExecContext(ctx, `
		UPDATE subagents
		SET status = 'running', updated_at = ?
		WHERE id = ? AND status = 'awaiting_approval'`, now, id)
	return err
}

// MarkSubagentTerminal atomically transitions a non-terminal subagent to a terminal status
// ('completed', 'failed', or 'cancelled'). Returns transitioned=true only for the caller that
// wins the terminal transition, guaranteeing exactly-once terminal events.
func (s *Store) MarkSubagentTerminal(ctx context.Context, id, status, summary string) (bool, error) {
	now := time.Now().UnixMilli()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.writerDB.ExecContext(ctx, `
		UPDATE subagents
		SET status = ?, summary = ?, updated_at = ?
		WHERE id = ? AND status IN ('queued', 'running', 'awaiting_approval')`,
		status, summary, now, id,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListPendingApprovalsWithSubagents returns unresolved approvals for sessionID as well as
// any unresolved approvals on active child subagents spawned by sessionID.
func (s *Store) ListPendingApprovalsWithSubagents(ctx context.Context, sessionID string) ([]PendingApprovalRecord, error) {
	direct, err := s.ListPendingApprovals(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]PendingApprovalRecord, 0, len(direct))
	for _, ap := range direct {
		out = append(out, PendingApprovalRecord{Approval: ap})
	}

	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT a.approval_id, a.session_id, a.turn_id, a.call_id, a.tool_name, a.tier,
		       a.summary, a.command, a.paths_json, a.args_json, a.decision, a.scope, a.note,
		       a.resolved_by, a.created_at_unix_ms, a.resolved_at_unix_ms,
		       sa.id, sa.role
		FROM approvals a
		JOIN subagents sa ON sa.child_session_id = a.session_id
		WHERE sa.parent_session_id = ? AND a.decision = 'pending'
		ORDER BY a.created_at_unix_ms ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var ap Approval
		var cmd, pathsJSON, scope, note, resolvedBy sql.NullString
		var argsStr string
		var resolvedAt sql.NullInt64
		var subID, subRole string
		if err := rows.Scan(
			&ap.ApprovalID,
			&ap.SessionID,
			&ap.TurnID,
			&ap.CallID,
			&ap.ToolName,
			&ap.Tier,
			&ap.Summary,
			&cmd,
			&pathsJSON,
			&argsStr,
			&ap.Decision,
			&scope,
			&note,
			&resolvedBy,
			&ap.CreatedAtUnixMs,
			&resolvedAt,
			&subID,
			&subRole,
		); err != nil {
			return nil, err
		}
		if cmd.Valid {
			v := cmd.String
			ap.Command = &v
		}
		if pathsJSON.Valid && pathsJSON.String != "" {
			_ = json.Unmarshal([]byte(pathsJSON.String), &ap.Paths)
		}
		ap.Args = []byte(argsStr)
		if scope.Valid {
			v := scope.String
			ap.Scope = &v
		}
		if note.Valid {
			v := note.String
			ap.Note = &v
		}
		if resolvedBy.Valid {
			v := resolvedBy.String
			ap.ResolvedBy = &v
		}
		if resolvedAt.Valid {
			v := resolvedAt.Int64
			ap.ResolvedAtUnixMs = &v
		}
		out = append(out, PendingApprovalRecord{
			Approval:     ap,
			SubagentID:   subID,
			SubagentRole: subRole,
		})
	}
	return out, rows.Err()
}

func (s *Store) recoverInterruptedSubagents(ctx context.Context, now int64) error {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT id, parent_session_id, parent_turn_id, child_session_id,
		       role, goal, status, summary, created_at, updated_at
		FROM subagents
		WHERE status IN ('queued', 'running', 'awaiting_approval')
		ORDER BY created_at ASC`)
	if err != nil {
		return err
	}
	var stale []Subagent
	for rows.Next() {
		sub, serr := scanSubagent(rows)
		if serr != nil {
			_ = rows.Close()
			return serr
		}
		stale = append(stale, sub)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(stale) == 0 {
		return nil
	}

	const reason = "daemon restarted while subagent was active"
	s.writeMu.Lock()
	_, err = s.writerDB.ExecContext(ctx, `
		UPDATE subagents
		SET status = 'failed', summary = ?, updated_at = ?
		WHERE status IN ('queued', 'running', 'awaiting_approval')`,
		reason, now,
	)
	s.writeMu.Unlock()
	if err != nil {
		return err
	}

	for _, sub := range stale {
		_, _ = s.AppendEvent(ctx, AppendEventInput{
			SessionID: sub.ParentSessionID,
			TurnID:    sub.ParentTurnID,
			Type:      "subagent.failed",
			Payload: map[string]any{
				"subagentId":     sub.ID,
				"childSessionId": sub.ChildSessionID,
				"role":           sub.Role,
				"goal":           sub.Goal,
				"error":          reason,
			},
		})
	}
	s.writeMu.Lock()
	_, err = s.writerDB.ExecContext(ctx, `
		UPDATE schedules
		SET last_status = 'failed'
		WHERE last_status IN ('running', 'awaiting_approval')`)
	s.writeMu.Unlock()
	return err
}

func scanSubagent(row scannable) (Subagent, error) {
	var sub Subagent
	if err := row.Scan(
		&sub.ID,
		&sub.ParentSessionID,
		&sub.ParentTurnID,
		&sub.ChildSessionID,
		&sub.Role,
		&sub.Goal,
		&sub.Status,
		&sub.Summary,
		&sub.CreatedAt,
		&sub.UpdatedAt,
	); err != nil {
		return Subagent{}, err
	}
	return sub, nil
}

// CreateSchedule inserts a persistent schedule into SQLite.
func (s *Store) CreateSchedule(ctx context.Context, sched Schedule) error {
	if strings.TrimSpace(sched.ID) == "" {
		return errors.New("schedule id must not be empty")
	}
	if strings.TrimSpace(sched.Name) == "" || strings.TrimSpace(sched.WorkspaceRoot) == "" ||
		strings.TrimSpace(sched.CronExpr) == "" || strings.TrimSpace(sched.Prompt) == "" {
		return errors.New("name, workspaceRoot, cronExpr, and prompt are required")
	}
	if sched.ApprovalMode == "" {
		sched.ApprovalMode = "ask"
	}
	if sched.CreatedAt == 0 {
		sched.CreatedAt = time.Now().UnixMilli()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.writerDB.ExecContext(ctx, `
		INSERT INTO schedules (
			id, name, workspace_root, cron_expr, prompt, profile, model,
			approval_mode, enabled, last_run_at, next_run_at, last_session_id, last_status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sched.ID,
		sched.Name,
		sched.WorkspaceRoot,
		sched.CronExpr,
		sched.Prompt,
		sched.Profile,
		sched.Model,
		sched.ApprovalMode,
		boolToInt(sched.Enabled),
		sched.LastRunAt,
		sched.NextRunAt,
		sched.LastSessionID,
		sched.LastStatus,
		sched.CreatedAt,
	)
	return err
}

// GetSchedule retrieves a schedule by ID.
func (s *Store) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	row := s.readerDB.QueryRowContext(ctx, `
		SELECT id, name, workspace_root, cron_expr, prompt, profile, model,
		       approval_mode, enabled, last_run_at, next_run_at, last_session_id, last_status, created_at
		FROM schedules WHERE id = ?`, id)
	sched, err := scanSchedule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrScheduleNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sched, nil
}

// ListSchedules lists all schedules ordered by creation time descending.
func (s *Store) ListSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT id, name, workspace_root, cron_expr, prompt, profile, model,
		       approval_mode, enabled, last_run_at, next_run_at, last_session_id, last_status, created_at
		FROM schedules
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Schedule, 0)
	for rows.Next() {
		sched, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

// ListDueSchedules returns enabled schedules whose next_run_at <= nowUnixMs.
func (s *Store) ListDueSchedules(ctx context.Context, nowUnixMs int64) ([]Schedule, error) {
	rows, err := s.readerDB.QueryContext(ctx, `
		SELECT id, name, workspace_root, cron_expr, prompt, profile, model,
		       approval_mode, enabled, last_run_at, next_run_at, last_session_id, last_status, created_at
		FROM schedules
		WHERE enabled = 1 AND next_run_at <= ?
		ORDER BY next_run_at ASC, id ASC`, nowUnixMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Schedule, 0)
	for rows.Next() {
		sched, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

// ClaimDueSchedule atomically advances a due schedule's next_run_at and last_run_at so
// a single due window cannot fire twice even across concurrent ticks.
func (s *Store) ClaimDueSchedule(ctx context.Context, id string, expectedNextRunAt, nowUnixMs, newNextRunAt int64) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.writerDB.ExecContext(ctx, `
		UPDATE schedules
		SET last_run_at = ?, next_run_at = ?, last_session_id = NULL, last_status = 'running'
		WHERE id = ? AND enabled = 1 AND next_run_at = ?`,
		nowUnixMs, newNextRunAt, id, expectedNextRunAt,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// SetScheduleEnabled toggles a schedule's enabled state and updates next_run_at when re-enabled.
func (s *Store) SetScheduleEnabled(ctx context.Context, id string, enabled bool, nextRunAt int64) (*Schedule, error) {
	s.writeMu.Lock()
	var res sql.Result
	var err error
	if enabled && nextRunAt > 0 {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE schedules SET enabled = 1, next_run_at = ? WHERE id = ?`, nextRunAt, id)
	} else {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE schedules SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	}
	s.writeMu.Unlock()
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrScheduleNotFound
	}
	return s.GetSchedule(ctx, id)
}

// RecordScheduleTrigger records last_run_at, last_session_id, and last_status (e.g., for run_now or after session creation).
func (s *Store) RecordScheduleTrigger(ctx context.Context, id string, lastRunAt int64, lastSessionID, lastStatus string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var sessNull sql.NullString
	if lastSessionID != "" {
		sessNull = sql.NullString{String: lastSessionID, Valid: true}
	}
	var res sql.Result
	var err error
	if lastRunAt > 0 {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE schedules
			SET last_run_at = ?, last_session_id = ?, last_status = ?
			WHERE id = ?`,
			lastRunAt, sessNull, lastStatus, id,
		)
	} else {
		res, err = s.writerDB.ExecContext(ctx, `
			UPDATE schedules
			SET last_session_id = ?, last_status = ?
			WHERE id = ?`,
			sessNull, lastStatus, id,
		)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrScheduleNotFound
	}
	return nil
}

// UpdateScheduleStatusBySession updates last_status for any schedule whose last_session_id matches sessionID.
func (s *Store) UpdateScheduleStatusBySession(ctx context.Context, sessionID, lastStatus string) error {
	_, err := s.ChangeScheduleStatus(ctx, sessionID, lastStatus)
	return err
}

// ChangeScheduleStatus returns the affected schedule ID only for a transition.
func (s *Store) ChangeScheduleStatus(ctx context.Context, sessionID, lastStatus string) (string, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(lastStatus) == "" {
		return "", nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var id string
	err := s.writerDB.QueryRowContext(ctx, "UPDATE schedules SET last_status = ? WHERE last_session_id = ? AND last_status IS NOT ? RETURNING id", lastStatus, sessionID, lastStatus).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// DeleteSchedule deletes a schedule by ID.
func (s *Store) DeleteSchedule(ctx context.Context, id string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.writerDB.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func scanSchedule(row scannable) (Schedule, error) {
	var sched Schedule
	var enabledInt int
	var lastRun sql.NullInt64
	var lastSession, lastStatus sql.NullString
	if err := row.Scan(
		&sched.ID,
		&sched.Name,
		&sched.WorkspaceRoot,
		&sched.CronExpr,
		&sched.Prompt,
		&sched.Profile,
		&sched.Model,
		&sched.ApprovalMode,
		&enabledInt,
		&lastRun,
		&sched.NextRunAt,
		&lastSession,
		&lastStatus,
		&sched.CreatedAt,
	); err != nil {
		return Schedule{}, fmt.Errorf("scan schedule: %w", err)
	}
	sched.Enabled = enabledInt != 0
	if lastRun.Valid {
		v := lastRun.Int64
		sched.LastRunAt = &v
	}
	if lastSession.Valid {
		v := lastSession.String
		sched.LastSessionID = &v
	}
	if lastStatus.Valid {
		v := lastStatus.String
		sched.LastStatus = &v
	}
	return sched, nil
}
