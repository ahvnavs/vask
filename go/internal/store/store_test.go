package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStoreMigrationsWALAndSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "vaskd.db")

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	mode, err := s.JournalMode(ctx)
	if err != nil {
		t.Fatalf("JournalMode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	versions, err := s.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	if len(versions) != 5 || versions[4] != 5 || versions[0] != 1 || versions[1] != 2 || versions[2] != 3 || versions[3] != 4 {
		t.Fatalf("applied migrations = %v, want [1 2 3 4 5]", versions)
	}

	sess, err := s.CreateSession(ctx, CreateSessionParams{
		Title:         "Test Session",
		WorkspaceRoot: "/tmp/ws",
		Model:         "qwen2.5-coder:32b",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.LastSeq != 1 || sess.Status != "idle" {
		t.Fatalf("unexpected initial session state: %+v", sess)
	}

	got, err := s.GetSession(ctx, sess.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.Title != "Test Session" || got.WorkspaceRoot != "/tmp/ws" {
		t.Fatalf("GetSession mismatch: %+v", got)
	}

	list, err := s.ListSessions(ctx, 10, "")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(list) != 1 || list[0].SessionID != sess.SessionID {
		t.Fatalf("ListSessions = %+v, want 1 matching session", list)
	}

	// Reopening existing DB must be idempotent for schema_migrations.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	versions2, err := s2.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations after reopen: %v", err)
	}
	if len(versions2) != 5 || versions2[4] != 5 || versions2[0] != 1 || versions2[1] != 2 || versions2[2] != 3 || versions2[3] != 4 {
		t.Fatalf("applied migrations after reopen = %v, want [1 2 3 4 5]", versions2)
	}
}

func TestStoreConcurrentAppendsAndAfterSeqReplay(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sess, err := s.CreateSession(ctx, CreateSessionParams{
		WorkspaceRoot: "/tmp/ws",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	const writers = 8
	const perWriter = 30
	var wg sync.WaitGroup
	errCh := make(chan error, writers*perWriter)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_, err := s.AppendEvent(ctx, AppendEventInput{
					SessionID: sess.SessionID,
					Type:      "assistant.delta",
					Payload: map[string]any{
						"channel": "text",
						"delta":   fmt.Sprintf("w%d-i%d", worker, i),
					},
				})
				if err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	// Concurrent replay readers while writers are hammering SQLite.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if _, err := s.ReplayEvents(ctx, sess.SessionID, 0); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent store error (possible SQLITE_BUSY): %v", err)
	}

	events, err := s.ReplayEvents(ctx, sess.SessionID, 0)
	if err != nil {
		t.Fatalf("ReplayEvents(0): %v", err)
	}
	expectedTotal := 1 + writers*perWriter // 1 initial session.state_changed + appended
	if len(events) != expectedTotal {
		t.Fatalf("total events = %d, want %d", len(events), expectedTotal)
	}
	for i, ev := range events {
		wantSeq := int64(i + 1)
		if ev.Seq != wantSeq {
			t.Fatalf("event[%d].Seq = %d, want %d", i, ev.Seq, wantSeq)
		}
	}

	tail, err := s.ReplayEvents(ctx, sess.SessionID, int64(expectedTotal-10))
	if err != nil {
		t.Fatalf("ReplayEvents(tail): %v", err)
	}
	if len(tail) != 10 || tail[0].Seq != int64(expectedTotal-9) {
		t.Fatalf("unexpected tail replay: len=%d", len(tail))
	}

	if _, err := s.ReplayEvents(ctx, sess.SessionID, int64(expectedTotal+1)); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expected ErrInvalidCursor, got %v", err)
	}
}

func TestStoreSubscribeReplayAndSlowConsumerBackpressure(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "sub.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sess, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.AppendEvent(ctx, AppendEventInput{
			SessionID: sess.SessionID,
			Type:      "assistant.delta",
			Payload:   map[string]any{"delta": fmt.Sprintf("pre-%d", i)},
		}); err != nil {
			t.Fatalf("AppendEvent pre: %v", err)
		}
	}

	sub, err := s.Subscribe(ctx, sess.SessionID, 2)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	if len(sub.Replay) != 4 || sub.Replay[0].Seq != 3 || sub.ReplayMaxSeq != 6 {
		t.Fatalf("unexpected replay slice: len=%d replayMax=%d", len(sub.Replay), sub.ReplayMaxSeq)
	}

	// Emit one more event and verify live delivery.
	ev7, err := s.AppendEvent(ctx, AppendEventInput{
		SessionID: sess.SessionID,
		Type:      "assistant.delta",
		Payload:   map[string]any{"delta": "live-7"},
	})
	if err != nil {
		t.Fatalf("AppendEvent live: %v", err)
	}

	select {
	case got := <-sub.Events():
		if got.Seq != ev7.Seq {
			t.Fatalf("live event seq = %d, want %d", got.Seq, ev7.Seq)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live event")
	}

	// Slow subscriber test: attach a second subscriber and never drain it while emitting >256 events.
	slowSub, err := s.Subscribe(ctx, sess.SessionID, 0)
	if err != nil {
		t.Fatalf("Subscribe slow: %v", err)
	}
	defer slowSub.Close()

	start := time.Now()
	for i := 0; i < DefaultSubscriberBuffer+50; i++ {
		if _, err := s.AppendEvent(ctx, AppendEventInput{
			SessionID: sess.SessionID,
			Type:      "tool.output_delta",
			Payload:   json.RawMessage(`{"chunk":"x"}`),
		}); err != nil {
			t.Fatalf("AppendEvent flood %d: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("slow subscriber delayed AppendEvent excessively: %v", elapsed)
	}
	if !slowSub.Dropped() {
		t.Fatalf("expected slow subscriber to be marked dropped after exceeding %d-event buffer", DefaultSubscriberBuffer)
	}
}

func TestStoreTurnsAndApprovals(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sess, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	turnID := NewID("trn")
	if err := s.CreateTurn(ctx, Turn{
		TurnID:    turnID,
		SessionID: sess.SessionID,
		OpID:      NewID("op"),
		Prompt:    "patch file",
		Model:     "gemini-2.5-pro",
		Status:    "running",
	}); err != nil {
		t.Fatalf("CreateTurn: %v", err)
	}

	apID := NewID("apr")
	if err := s.CreateApproval(ctx, Approval{
		ApprovalID: apID,
		SessionID:  sess.SessionID,
		TurnID:     turnID,
		CallID:     "call_1",
		ToolName:   "fs_patch",
		Tier:       1,
		Summary:    "Write foo.txt",
		Paths:      []string{"foo.txt"},
		Args:       json.RawMessage(`{"path":"foo.txt"}`),
	}); err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	pending, err := s.ListPendingApprovals(ctx, sess.SessionID)
	if err != nil || len(pending) != 1 || pending[0].ApprovalID != apID {
		t.Fatalf("ListPendingApprovals = %+v, err=%v", pending, err)
	}

	resolved, err := s.ResolveApproval(ctx, apID, "allow_session", "session", "ok", "local-user")
	if err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	if resolved.Decision != "allow_session" || resolved.ResolvedAtUnixMs == nil {
		t.Fatalf("unexpected resolved approval: %+v", resolved)
	}

	hasGrant, err := s.HasSessionAllowGrant(ctx, sess.SessionID, "fs_patch")
	if err != nil || !hasGrant {
		t.Fatalf("HasSessionAllowGrant = %v, err=%v", hasGrant, err)
	}

	if _, err := s.ResolveApproval(ctx, apID, "deny", "", "", ""); !errors.Is(err, ErrApprovalResolved) {
		t.Fatalf("expected ErrApprovalResolved on double resolve, got %v", err)
	}

	// Test RecoverInterruptedState reconciles stale running/awaiting_approval sessions and pending approvals.
	turn2 := NewID("trn")
	if err := s.CreateTurn(ctx, Turn{
		TurnID:    turn2,
		SessionID: sess.SessionID,
		OpID:      NewID("op"),
		Prompt:    "interrupted turn",
		Status:    "awaiting_approval",
	}); err != nil {
		t.Fatalf("CreateTurn(2): %v", err)
	}
	await := "awaiting_approval"
	if _, err := s.AppendEvent(ctx, AppendEventInput{
		SessionID:    sess.SessionID,
		TurnID:       turn2,
		Type:         "session.state_changed",
		UpdateStatus: &await,
		ActiveTurnID: &turn2,
		Payload:      map[string]any{"from": "idle", "to": "awaiting_approval"},
	}); err != nil {
		t.Fatalf("AppendEvent(await): %v", err)
	}
	ap2 := NewID("apr")
	if err := s.CreateApproval(ctx, Approval{
		ApprovalID: ap2,
		SessionID:  sess.SessionID,
		TurnID:     turn2,
		CallID:     "call_2",
		ToolName:   "exec_run",
		Tier:       1,
		Summary:    "run test",
		Args:       json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("CreateApproval(2): %v", err)
	}

	recovered, err := s.RecoverInterruptedState(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverInterruptedState = (%d, %v), want (1, nil)", recovered, err)
	}
	sessAfter, _ := s.GetSession(ctx, sess.SessionID)
	if sessAfter.Status != "idle" || sessAfter.ActiveTurnID != nil {
		t.Fatalf("expected idle session after recovery, got %+v", sessAfter)
	}
	pendingAfter, _ := s.ListPendingApprovals(ctx, sess.SessionID)
	if len(pendingAfter) != 0 {
		t.Fatalf("expected 0 pending approvals after recovery, got %+v", pendingAfter)
	}
}

func TestStoreTurnFileSnapshotsPreserveFirstBeforeStateAndAuditLog(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "snap.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sess, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	turn1 := NewID("trn")
	if err := s.CreateTurn(ctx, Turn{
		TurnID:    turn1,
		SessionID: sess.SessionID,
		OpID:      NewID("op"),
		Prompt:    "edit foo.txt twice",
	}); err != nil {
		t.Fatalf("CreateTurn: %v", err)
	}

	bSHA1 := "sha_v1"
	bContent1 := "v1\n"
	aSHA1 := "sha_v2"
	if err := s.RecordTurnFileSnapshot(ctx, TurnFileSnapshot{
		SessionID:     sess.SessionID,
		TurnID:        turn1,
		SeqOrder:      1,
		Path:          "foo.txt",
		ExistedBefore: true,
		BeforeSHA256:  &bSHA1,
		BeforeContent: &bContent1,
		AfterExisted:  true,
		AfterSHA256:   &aSHA1,
	}); err != nil {
		t.Fatalf("RecordTurnFileSnapshot(1): %v", err)
	}

	// Second patch to same file in same turn must preserve v1 as before_* and update after_* to v3.
	bSHA2 := "sha_v2"
	bContent2 := "v2\n"
	aSHA2 := "sha_v3"
	if err := s.RecordTurnFileSnapshot(ctx, TurnFileSnapshot{
		SessionID:     sess.SessionID,
		TurnID:        turn1,
		SeqOrder:      2,
		Path:          "foo.txt",
		ExistedBefore: true,
		BeforeSHA256:  &bSHA2,
		BeforeContent: &bContent2,
		AfterExisted:  true,
		AfterSHA256:   &aSHA2,
	}); err != nil {
		t.Fatalf("RecordTurnFileSnapshot(2): %v", err)
	}

	active, err := s.ListActiveTurnFileSnapshots(ctx, sess.SessionID)
	if err != nil || len(active) != 1 {
		t.Fatalf("ListActiveTurnFileSnapshots = (%+v, %v)", active, err)
	}
	if active[0].BeforeContent == nil || *active[0].BeforeContent != "v1\n" {
		t.Fatalf("expected original before_content v1, got %+v", active[0].BeforeContent)
	}
	if active[0].AfterSHA256 == nil || *active[0].AfterSHA256 != "sha_v3" {
		t.Fatalf("expected updated after_sha256 sha_v3, got %+v", active[0].AfterSHA256)
	}

	if err := s.MarkTurnFileSnapshotsRewound(ctx, sess.SessionID, []string{turn1}); err != nil {
		t.Fatalf("MarkTurnFileSnapshotsRewound: %v", err)
	}
	activeAfter, err := s.ListActiveTurnFileSnapshots(ctx, sess.SessionID)
	if err != nil || len(activeAfter) != 0 {
		t.Fatalf("expected 0 active snapshots after rewind, got %+v", activeAfter)
	}
}

func TestStoreSubagentsSchedulesAndRestartRecovery(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v04.db")

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	parent, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws", Title: "Parent"})
	if err != nil {
		t.Fatalf("CreateSession(parent): %v", err)
	}
	child1, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws", Title: "Child 1"})
	if err != nil {
		t.Fatalf("CreateSession(child1): %v", err)
	}
	child2, err := s.CreateSession(ctx, CreateSessionParams{WorkspaceRoot: "/tmp/ws", Title: "Child 2", UserConfigOnly: true})
	if err != nil {
		t.Fatalf("CreateSession(child2): %v", err)
	}
	if !child2.UserConfigOnly {
		t.Fatal("expected UserConfigOnly=true")
	}

	if err := s.CreateSubagent(ctx, Subagent{
		ID:              "sub_1",
		ParentSessionID: parent.SessionID,
		ParentTurnID:    "trn_parent_1",
		ChildSessionID:  child1.SessionID,
		Role:            "explorer",
		Goal:            "Inspect repo",
		Status:          "running",
	}); err != nil {
		t.Fatalf("CreateSubagent(sub_1): %v", err)
	}
	if err := s.CreateSubagent(ctx, Subagent{
		ID:              "sub_2",
		ParentSessionID: parent.SessionID,
		ParentTurnID:    "trn_parent_1",
		ChildSessionID:  child2.SessionID,
		Role:            "coder",
		Goal:            "Patch file",
		Status:          "awaiting_approval",
	}); err != nil {
		t.Fatalf("CreateSubagent(sub_2): %v", err)
	}

	cnt, err := s.CountActiveSubagents(ctx, parent.SessionID)
	if err != nil || cnt != 2 {
		t.Fatalf("CountActiveSubagents = (%d, %v), want 2", cnt, err)
	}

	// Child approval surfaces in ListPendingApprovalsWithSubagents for parent session.
	if err := s.CreateApproval(ctx, Approval{
		ApprovalID: "apr_child_1",
		SessionID:  child2.SessionID,
		TurnID:     "trn_child_2",
		CallID:     "call_1",
		ToolName:   "fs_patch",
		Tier:       1,
		Summary:    "Patch a.txt",
		Args:       json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	parentPending, err := s.ListPendingApprovalsWithSubagents(ctx, parent.SessionID)
	if err != nil || len(parentPending) != 1 || parentPending[0].ApprovalID != "apr_child_1" || parentPending[0].SubagentID != "sub_2" {
		t.Fatalf("ListPendingApprovalsWithSubagents = (%+v, %v)", parentPending, err)
	}

	// Create schedule in 'running' state to verify recovery.
	now := time.Now().UnixMilli()
	if err := s.CreateSchedule(ctx, Schedule{
		ID:            "sch_1",
		Name:          "test-job",
		WorkspaceRoot: "/tmp/ws",
		CronExpr:      "@every 5m",
		Prompt:        "Check status",
		ApprovalMode:  "ask",
		Enabled:       true,
		NextRunAt:     now - 1000,
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	claimed, err := s.ClaimDueSchedule(ctx, "sch_1", now-1000, now, now+300000)
	if err != nil || !claimed {
		t.Fatalf("ClaimDueSchedule = (%v, %v)", claimed, err)
	}
	// Second claim with same expected next_run_at must return false.
	claimed2, err := s.ClaimDueSchedule(ctx, "sch_1", now-1000, now, now+300000)
	if err != nil || claimed2 {
		t.Fatalf("duplicate ClaimDueSchedule = (%v, %v)", claimed2, err)
	}

	// Simulate daemon restart recovery.
	if _, err := s.RecoverInterruptedState(ctx); err != nil {
		t.Fatalf("RecoverInterruptedState: %v", err)
	}

	for _, id := range []string{"sub_1", "sub_2"} {
		sa, err := s.GetSubagent(ctx, id)
		if err != nil {
			t.Fatalf("GetSubagent(%s): %v", id, err)
		}
		if sa.Status != "failed" || sa.Summary != "daemon restarted while subagent was active" {
			t.Fatalf("recovered subagent %s = %+v", id, sa)
		}
	}

	evs, err := s.ReplayEvents(ctx, parent.SessionID, 1)
	if err != nil {
		t.Fatalf("ReplayEvents(parent): %v", err)
	}
	failedEvents := 0
	for _, ev := range evs {
		if ev.Type == "subagent.failed" {
			failedEvents++
		}
	}
	if failedEvents != 2 {
		t.Fatalf("expected 2 subagent.failed events on parent session, got %d (%+v)", failedEvents, evs)
	}

	sch, err := s.GetSchedule(ctx, "sch_1")
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if sch.LastStatus == nil || *sch.LastStatus != "failed" {
		t.Fatalf("expected recovered schedule last_status='failed', got %+v", sch.LastStatus)
	}

	if _, err := s.SetScheduleEnabled(ctx, "sch_1", false, 0); err != nil {
		t.Fatalf("SetScheduleEnabled: %v", err)
	}
	if ok, err := s.DeleteSchedule(ctx, "sch_1"); err != nil || !ok {
		t.Fatalf("DeleteSchedule = (%v, %v)", ok, err)
	}
}

func TestScheduleClaimDisassociatesPreviousRun(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	previous, running := "previous-session", "running"
	sched := Schedule{
		ID: "schedule", Name: "Audit schedule", WorkspaceRoot: t.TempDir(),
		CronExpr: "@every 5m", Prompt: "Review updates", Enabled: true, NextRunAt: 100,
		LastSessionID: &previous, LastStatus: &running,
	}
	if err := st.CreateSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimDueSchedule(ctx, sched.ID, 100, 101, 200); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := st.UpdateScheduleStatusBySession(ctx, previous, "completed"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSchedule(ctx, sched.ID)
	if err != nil || got.LastSessionID != nil || got.LastStatus == nil || *got.LastStatus != "running" {
		t.Fatalf("previous session changed newly claimed schedule: %+v, %v", got, err)
	}
}
