package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

const defaultSchedulerTick = 500 * time.Millisecond

// ScheduleSpec represents a parsed 5-field cron expression or @every interval.
type ScheduleSpec struct {
	interval time.Duration
	isCron   bool

	minutes [60]bool
	hours   [24]bool
	dom     [32]bool // 1..31
	months  [13]bool // 1..12
	dow     [7]bool  // 0..6 (0=Sun)
	domWild bool
	dowWild bool
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// ParseScheduleExpr parses a standard 5-field cron expression ("min hour dom mon dow")
// or an interval/macro (@every <duration>, @hourly, @daily, @midnight, @weekly, @monthly, @yearly).
func ParseScheduleExpr(expr string) (*ScheduleSpec, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return nil, errors.New("cronExpr must not be empty")
	}

	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "@every") {
		fields := strings.Fields(raw)
		if len(fields) != 2 || !strings.EqualFold(fields[0], "@every") {
			return nil, fmt.Errorf("invalid @every expression %q (expected '@every <duration>')", expr)
		}
		d, err := time.ParseDuration(fields[1])
		if err != nil {
			return nil, fmt.Errorf("invalid @every duration %q: %w", fields[1], err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("@every duration must be positive: %s", fields[1])
		}
		return &ScheduleSpec{interval: d}, nil
	}

	switch lower {
	case "@hourly":
		raw = "0 * * * *"
	case "@daily", "@midnight":
		raw = "0 0 * * *"
	case "@weekly":
		raw = "0 0 * * 0"
	case "@monthly":
		raw = "0 0 1 * *"
	case "@yearly", "@annually":
		raw = "0 0 1 1 *"
	default:
		if strings.HasPrefix(lower, "@") {
			return nil, fmt.Errorf("unsupported schedule macro %q", expr)
		}
	}

	fields := strings.Fields(raw)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression %q must have 5 fields (min hour dom mon dow) or @every/@hourly/@daily", expr)
	}

	spec := &ScheduleSpec{isCron: true}
	var err error
	if _, err = parseCronField(fields[0], 0, 59, nil, spec.minutes[:]); err != nil {
		return nil, fmt.Errorf("invalid minute field %q: %w", fields[0], err)
	}
	if _, err = parseCronField(fields[1], 0, 23, nil, spec.hours[:]); err != nil {
		return nil, fmt.Errorf("invalid hour field %q: %w", fields[1], err)
	}
	if spec.domWild, err = parseCronField(fields[2], 1, 31, nil, spec.dom[:]); err != nil {
		return nil, fmt.Errorf("invalid day-of-month field %q: %w", fields[2], err)
	}
	if _, err = parseCronField(fields[3], 1, 12, monthNames, spec.months[:]); err != nil {
		return nil, fmt.Errorf("invalid month field %q: %w", fields[3], err)
	}
	if spec.dowWild, err = parseCronDowField(fields[4], spec.dow[:]); err != nil {
		return nil, fmt.Errorf("invalid day-of-week field %q: %w", fields[4], err)
	}
	return spec, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, out []bool) (bool, error) {
	isWild := field == "*"
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return false, errors.New("empty list item")
		}
		step := 1
		rangePart := part
		if idx := strings.Index(part, "/"); idx >= 0 {
			rangePart = part[:idx]
			stepStr := part[idx+1:]
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return false, fmt.Errorf("invalid step %q", stepStr)
			}
			step = s
		}

		var start, end int
		switch {
		case rangePart == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangePart, "-"):
			bounds := strings.SplitN(rangePart, "-", 2)
			if len(bounds) != 2 {
				return false, fmt.Errorf("invalid range %q", rangePart)
			}
			var err error
			start, err = parseCronAtom(bounds[0], minVal, maxVal, names)
			if err != nil {
				return false, err
			}
			end, err = parseCronAtom(bounds[1], minVal, maxVal, names)
			if err != nil {
				return false, err
			}
			if start > end {
				return false, fmt.Errorf("range start %d > end %d", start, end)
			}
		default:
			v, err := parseCronAtom(rangePart, minVal, maxVal, names)
			if err != nil {
				return false, err
			}
			start = v
			if step == 1 {
				end = v
			} else {
				// Standard Vixie syntax: "5/15" means 5..maxVal step 15.
				end = maxVal
			}
		}

		for v := start; v <= end; v += step {
			out[v] = true
		}
	}
	return isWild, nil
}

func parseCronDowField(field string, out []bool) (bool, error) {
	var raw [8]bool
	isWild, err := parseCronField(field, 0, 7, dowNames, raw[:])
	if err != nil {
		return false, err
	}
	for i := 0; i < 7; i++ {
		out[i] = raw[i]
	}
	if raw[7] {
		out[0] = true
	}
	return isWild, nil
}

func parseCronAtom(atom string, minVal, maxVal int, names map[string]int) (int, error) {
	atom = strings.TrimSpace(atom)
	if atom == "" {
		return 0, errors.New("empty value")
	}
	if names != nil {
		if v, ok := names[strings.ToLower(atom)]; ok {
			if v < minVal || v > maxVal {
				return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, maxVal)
			}
			return v, nil
		}
	}
	v, err := strconv.Atoi(atom)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", atom)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, maxVal)
	}
	return v, nil
}

// Next returns the next firing time strictly after `after`.
func (s *ScheduleSpec) Next(after time.Time) time.Time {
	if !s.isCron {
		return after.Add(s.interval)
	}

	loc := after.Location()
	t := after.Truncate(time.Minute).Add(time.Minute)
	// A non-leap century can leave eight years between February 29ths.
	limit := after.AddDate(8, 0, 1)

	for !t.After(limit) {
		if !s.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.matchesDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.hours[t.Hour()] || !s.minutes[t.Minute()] {
			// Advance in elapsed time so a skipped local hour cannot map
			// back to the same instant during a DST transition.
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (s *ScheduleSpec) matchesDay(t time.Time) bool {
	domMatch := s.dom[t.Day()]
	dowMatch := s.dow[int(t.Weekday())]
	if !s.domWild && !s.dowWild {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func validateScheduleWorkspace(raw string, forbiddenDirs ...string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", errors.New("workspaceRoot must not be empty")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid workspaceRoot: %w", err)
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve workspaceRoot %q: %w", abs, err)
	}
	if realPath == "/" || realPath == string(filepath.Separator) {
		return "", errors.New("refusing filesystem root as scheduled workspaceRoot")
	}
	for _, f := range forbiddenDirs {
		if strings.TrimSpace(f) == "" {
			continue
		}
		fAbs, err := filepath.Abs(f)
		if err != nil {
			continue
		}
		fReal := fAbs
		if resolved, rerr := filepath.EvalSymlinks(fAbs); rerr == nil {
			fReal = resolved
		}
		if pathsOverlap(realPath, fReal) {
			return "", fmt.Errorf("refusing workspaceRoot %q overlapping daemon state/config directory %q", realPath, fReal)
		}
	}
	cleanPath := filepath.Clean(realPath)
	if !filepath.IsAbs(cleanPath) {
		return "", fmt.Errorf("workspaceRoot %q must be absolute", cleanPath)
	}
	for _, sysDir := range []string{"/etc", "/proc", "/sys", "/dev", "/bin", "/sbin", "/usr", "/lib", "/lib64", "/boot", "/root", "/run", "/var/run"} {
		if cleanPath == sysDir || strings.HasPrefix(cleanPath, sysDir+string(os.PathSeparator)) {
			return "", fmt.Errorf("refusing system directory %q as scheduled workspaceRoot", cleanPath)
		}
	}
	parentDir := filepath.Dir(cleanPath)
	if parentDir == "" || parentDir == cleanPath || parentDir == string(os.PathSeparator) {
		return "", fmt.Errorf("invalid workspaceRoot parent directory %q", parentDir)
	}
	if !strings.HasPrefix(cleanPath, parentDir+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid workspaceRoot %q", cleanPath)
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return "", fmt.Errorf("stat workspaceRoot %q: %w", cleanPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspaceRoot %q is not a directory", cleanPath)
	}
	return cleanPath, nil
}

func pathsOverlap(a, b string) bool {
	return isSubpathOrEqual(a, b) || isSubpathOrEqual(b, a)
}

func isSubpathOrEqual(pathVal, base string) bool {
	rel, err := filepath.Rel(base, pathVal)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func normalizeScheduleApproval(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "ask", "tiered-default":
		return "ask", nil
	case "auto", "workspace-write":
		return "auto", nil
	default:
		return "", fmt.Errorf("invalid approvalMode %q (expected ask or auto)", raw)
	}
}

func scheduleToInfo(s store.Schedule) ipc.ScheduleInfo {
	return ipc.ScheduleInfo{
		ID:            s.ID,
		Name:          s.Name,
		WorkspaceRoot: s.WorkspaceRoot,
		CronExpr:      s.CronExpr,
		Prompt:        s.Prompt,
		Profile:       s.Profile,
		Model:         s.Model,
		ApprovalMode:  s.ApprovalMode,
		Enabled:       s.Enabled,
		LastRunAt:     s.LastRunAt,
		NextRunAt:     s.NextRunAt,
		LastSessionID: s.LastSessionID,
		LastStatus:    s.LastStatus,
		CreatedAt:     s.CreatedAt,
	}
}

func (d *Daemon) schedulerLoop() {
	interval := d.cfg.SchedulerTickInterval
	if interval <= 0 {
		interval = defaultSchedulerTick
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	d.runDueSchedules()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.runDueSchedules()
		}
	}
}

func (d *Daemon) runDueSchedules() {
	if d.isClosing() || d.ctx.Err() != nil {
		return
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	due, err := d.store.ListDueSchedules(d.ctx, nowMs)
	if err != nil || len(due) == 0 {
		return
	}

	for _, sched := range due {
		if d.ctx.Err() != nil {
			return
		}
		spec, err := ParseScheduleExpr(sched.CronExpr)
		if err != nil {
			_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, nowMs, "", "failed")
			continue
		}
		next := spec.Next(now)
		if next.IsZero() {
			_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, nowMs, "", "failed")
			continue
		}
		claimed, err := d.store.ClaimDueSchedule(d.ctx, sched.ID, sched.NextRunAt, nowMs, next.UnixMilli())
		if err != nil || !claimed {
			continue
		}
		_, _, _ = d.triggerSchedule(d.ctx, sched, nowMs, false)
	}
}

func (d *Daemon) triggerSchedule(ctx context.Context, sched store.Schedule, nowMs int64, recordRunTime bool) (string, string, *ipc.RPCError) {
	wsRoot, err := validateScheduleWorkspace(sched.WorkspaceRoot, d.cfg.ConfigDir, d.cfg.DataDir)
	if err != nil {
		var runTs int64
		if recordRunTime {
			runTs = nowMs
		}
		_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, runTs, "", "failed")
		return "", "", ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}

	// Scheduled jobs trust ONLY user-level configuration (~/.config/vask/vask.toml), never workspace .vask.toml.
	userCfg, err := d.loadWorkspaceConfig("")
	if err != nil {
		var runTs int64
		if recordRunTime {
			runTs = nowMs
		}
		_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, runTs, "", "failed")
		return "", "", ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}

	profile, model := d.resolveSessionDefaults(ctx, userCfg, sched.Profile, sched.Model)
	approvalMode := sched.ApprovalMode
	if approvalMode == "" {
		approvalMode = "ask"
	}

	sess, err := d.store.CreateSession(ctx, store.CreateSessionParams{
		Title:           "[schedule] " + sched.Name,
		WorkspaceRoot:   wsRoot,
		ProviderProfile: profile,
		Model:           model,
		ApprovalPolicy:  approvalMode,
		UserConfigOnly:  true,
	})
	if err != nil {
		var runTs int64
		if recordRunTime {
			runTs = nowMs
		}
		_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, runTs, "", "failed")
		return "", "", ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	var runTs int64
	if recordRunTime {
		runTs = nowMs
	}
	if err := d.store.RecordScheduleTrigger(ctx, sched.ID, runTs, sess.SessionID, "running"); err != nil {
		return "", "", ipc.NewRPCError(ipc.CodeInternalError, "record schedule trigger: "+err.Error())
	}

	_, err = d.store.AppendEvent(ctx, store.AppendEventInput{SessionID: sess.SessionID, Type: "schedule.triggered", Payload: map[string]any{"scheduleId": sched.ID, "manual": recordRunTime, "triggeredAt": nowMs}})
	if err != nil {
		_ = d.store.RecordScheduleTrigger(context.Background(), sched.ID, 0, sess.SessionID, "failed")
		return "", "", ipc.NewRPCError(ipc.CodeInternalError, "record schedule event")
	}
	subRes, rpcErr := d.submitTurn(ctx, ipc.TurnSubmitParams{
		SessionID: sess.SessionID,
		Prompt:    sched.Prompt,
	})
	if rpcErr != nil {
		d.notifyScheduleSessionStatus(context.Background(), sess.SessionID, "failed")
		return "", "", rpcErr
	}
	return sess.SessionID, subRes.TurnID, nil
}

func (d *Daemon) notifyScheduleSessionStatus(ctx context.Context, sessionID, status string) {
	id, err := d.store.ChangeScheduleStatus(ctx, sessionID, status)
	if err == nil && id != "" {
		_, _ = d.store.AppendEvent(ctx, store.AppendEventInput{SessionID: sessionID, Type: "schedule.status", Payload: map[string]string{"scheduleId": id, "status": status}})
	}
}

func (d *Daemon) createScheduleRPC(ctx context.Context, params ipc.ScheduleCreateParams) (*ipc.ScheduleCreateResult, *ipc.RPCError) {
	name := strings.TrimSpace(params.Name)
	prompt := strings.TrimSpace(params.Prompt)
	if name == "" || prompt == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "name and prompt must not be empty")
	}
	wsRoot, err := validateScheduleWorkspace(params.WorkspaceRoot, d.cfg.ConfigDir, d.cfg.DataDir)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}
	spec, err := ParseScheduleExpr(params.CronExpr)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}
	approvalMode, err := normalizeScheduleApproval(params.ApprovalMode)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
	}

	now := time.Now()
	next := spec.Next(now)
	if next.IsZero() {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "cron expression never fires")
	}

	sched := store.Schedule{
		ID:            store.NewID("sch"),
		Name:          name,
		WorkspaceRoot: wsRoot,
		CronExpr:      strings.TrimSpace(params.CronExpr),
		Prompt:        d.redactor.Redact(prompt),
		Profile:       strings.TrimSpace(params.Profile),
		Model:         strings.TrimSpace(params.Model),
		ApprovalMode:  approvalMode,
		Enabled:       true,
		NextRunAt:     next.UnixMilli(),
		CreatedAt:     now.UnixMilli(),
	}
	if err := d.store.CreateSchedule(ctx, sched); err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.ScheduleCreateResult{Schedule: scheduleToInfo(sched)}, nil
}

func (d *Daemon) listSchedulesRPC(ctx context.Context) (*ipc.ScheduleListResult, *ipc.RPCError) {
	list, err := d.store.ListSchedules(ctx)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	infos := make([]ipc.ScheduleInfo, 0, len(list))
	for _, s := range list {
		infos = append(infos, scheduleToInfo(s))
	}
	return &ipc.ScheduleListResult{Schedules: infos}, nil
}

func (d *Daemon) toggleScheduleRPC(ctx context.Context, params ipc.ScheduleToggleParams) (*ipc.ScheduleToggleResult, *ipc.RPCError) {
	id := strings.TrimSpace(params.ID)
	if id == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "id must not be empty")
	}
	existing, err := d.store.GetSchedule(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrScheduleNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	var nextRunAt int64
	if params.Enabled {
		spec, perr := ParseScheduleExpr(existing.CronExpr)
		if perr != nil {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, perr.Error())
		}
		next := spec.Next(time.Now())
		if next.IsZero() {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "cron expression never fires")
		}
		nextRunAt = next.UnixMilli()
	}

	updated, err := d.store.SetScheduleEnabled(ctx, id, params.Enabled, nextRunAt)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	return &ipc.ScheduleToggleResult{Schedule: scheduleToInfo(*updated)}, nil
}

func (d *Daemon) deleteScheduleRPC(ctx context.Context, params ipc.ScheduleDeleteParams) (*ipc.ScheduleDeleteResult, *ipc.RPCError) {
	id := strings.TrimSpace(params.ID)
	if id == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "id must not be empty")
	}
	deleted, err := d.store.DeleteSchedule(ctx, id)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	if !deleted {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, store.ErrScheduleNotFound.Error())
	}
	return &ipc.ScheduleDeleteResult{Deleted: true, ID: id}, nil
}

func (d *Daemon) runScheduleNowRPC(ctx context.Context, params ipc.ScheduleRunNowParams) (*ipc.ScheduleRunNowResult, *ipc.RPCError) {
	id := strings.TrimSpace(params.ID)
	if id == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "id must not be empty")
	}
	sched, err := d.store.GetSchedule(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrScheduleNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	sessID, turnID, rpcErr := d.triggerSchedule(ctx, *sched, time.Now().UnixMilli(), true)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return &ipc.ScheduleRunNowResult{
		Triggered:  true,
		ScheduleID: sched.ID,
		SessionID:  sessID,
		TurnID:     turnID,
	}, nil
}
