package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

func TestParseScheduleExprAndNext(t *testing.T) {
	base := time.Date(2026, 3, 15, 10, 20, 30, 0, time.UTC)

	spec, err := ParseScheduleExpr("*/15 9-17 * jan-dec sun-sat")
	if err != nil {
		t.Fatalf("ParseScheduleExpr(5-field): %v", err)
	}
	next := spec.Next(base)
	want := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("Next = %v, want %v", next, want)
	}

	// Leap-day cron 0 0 29 2 * from 2026 -> 2028-02-29.
	leapSpec, err := ParseScheduleExpr("0 0 29 2 *")
	if err != nil {
		t.Fatalf("ParseScheduleExpr(leap): %v", err)
	}
	leapNext := leapSpec.Next(base)
	wantLeap := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
	if !leapNext.Equal(wantLeap) {
		t.Fatalf("Leap Next = %v, want %v", leapNext, wantLeap)
	}

	// @hourly / @daily / @every
	hourly, err := ParseScheduleExpr("@hourly")
	if err != nil {
		t.Fatalf("@hourly: %v", err)
	}
	if got := hourly.Next(base); !got.Equal(time.Date(2026, 3, 15, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("@hourly Next = %v", got)
	}

	daily, err := ParseScheduleExpr("@daily")
	if err != nil {
		t.Fatalf("@daily: %v", err)
	}
	if got := daily.Next(base); !got.Equal(time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("@daily Next = %v", got)
	}

	every, err := ParseScheduleExpr("@every 30m")
	if err != nil {
		t.Fatalf("@every 30m: %v", err)
	}
	if got := every.Next(base); !got.Equal(base.Add(30 * time.Minute)) {
		t.Fatalf("@every 30m Next = %v", got)
	}

	// Invalid expressions rejected.
	for _, bad := range []string{"", "* * *", "60 * * * *", "* 24 * * *", "@every 0s", "@every -5m", "@bogus"} {
		if _, err := ParseScheduleExpr(bad); err == nil {
			t.Fatalf("expected error for invalid schedule expression %q", bad)
		}
	}
}

func openAIChatToolCallSSE(callID, name, argsJSON string) string {
	tc, _ := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{
						map[string]any{
							"index": 0,
							"id":    callID,
							"type":  "function",
							"function": map[string]any{
								"name":      name,
								"arguments": argsJSON,
							},
						},
					},
				},
			},
		},
	})
	return "data: " + string(tc) + "\n\n" +
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}` + "\n\n" +
		"data: [DONE]\n\n"
}

func openAIChatTextSSE(text string) string {
	chunk, _ := json.Marshal(map[string]any{
		"choices": []any{
			map[string]any{
				"delta":         map[string]any{"content": text},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
	})
	return "data: " + string(chunk) + "\n\ndata: [DONE]\n\n"
}

func TestV04Phase1SubagentsApprovalBubblingAndReplay(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	_, runnerBin := resolveOrBuildDaemonAndRunner(t)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "README.txt"), []byte("v04 workspace\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		parentSeenTools []string
		coderSummaryOK  bool
		explorerDone    bool
		cancelGate      = make(chan struct{})
		closeGateOnce   sync.Once
	)
	closeGate := func() {
		closeGateOnce.Do(func() { close(cancelGate) })
	}

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "text/event-stream")

		switch {
		case strings.Contains(body, "[Subagent Profile: explorer"):
			if strings.Contains(body, "Spawn a durable child subagent") || strings.Contains(body, `"fs_patch"`) {
				http.Error(w, "explorer received forbidden tools", http.StatusInternalServerError)
				return
			}
			if !strings.Contains(body, "README.txt") {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_exp_1", "fs_list", `{"path":".","depth":1}`))
				return
			}
			if !strings.Contains(body, "v04 workspace") {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_exp_2", "exec_run", `{"argv":["/bin/cat","README.txt"]}`))
				return
			}
			mu.Lock()
			explorerDone = true
			mu.Unlock()
			_, _ = io.WriteString(w, openAIChatTextSSE("Explorer verified README.txt content."))

		case strings.Contains(body, "[Subagent Profile: coder"):
			if strings.Contains(body, "Spawn a durable child subagent") {
				http.Error(w, "coder received forbidden agent_spawn tool", http.StatusInternalServerError)
				return
			}
			if strings.Contains(body, "TRY_RECURSION") {
				if !strings.Contains(body, "recursion depth limit") {
					_, _ = io.WriteString(w, openAIChatToolCallSSE("call_rec_1", "agent_spawn", `{"role":"explorer","goal":"nested"}`))
					return
				}
				_, _ = io.WriteString(w, openAIChatTextSSE("Recursion blocked as expected."))
				return
			}
			if strings.Contains(body, "HOLD_FOR_CANCEL") {
				select {
				case <-cancelGate:
				case <-r.Context().Done():
				}
				_, _ = io.WriteString(w, openAIChatTextSSE("Should have been cancelled"))
				return
			}
			if !strings.Contains(body, `\"applied\":true`) && !strings.Contains(body, `"applied":true`) {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_coder_patch", "fs_patch", `{"dryRun":false,"operations":[{"op":"create","path":"subagent_out.txt","content":"created by coder subagent\n"}]}`))
				return
			}
			_, _ = io.WriteString(w, openAIChatTextSSE("Coder created subagent_out.txt cleanly."))

		default:
			if strings.Contains(body, "CAP_TEST") {
				if !strings.Contains(body, "active subagent cap") && !strings.Contains(body, "cap reached") {
					_, _ = io.WriteString(w, openAIChatToolCallSSE("call_cap_5", "agent_spawn", `{"role":"coder","goal":"HOLD_FOR_CANCEL","wait":false}`))
					return
				}
				_, _ = io.WriteString(w, openAIChatTextSSE("Active subagent cap enforced."))
				return
			}
			if strings.Contains(body, "HOLD_FOR_CANCEL") {
				for i := 0; i < 4; i++ {
					tag := fmt.Sprintf("HOLD_FOR_CANCEL_%d", i)
					callID := fmt.Sprintf("call_bg_%d", i)
					if strings.Contains(body, tag) && !strings.Contains(body, callID) {
						_, _ = io.WriteString(w, openAIChatToolCallSSE(callID, "agent_spawn", `{"role":"coder","goal":"HOLD_FOR_CANCEL","wait":false}`))
						return
					}
				}
				_, _ = io.WriteString(w, openAIChatTextSSE("Background subagent spawned."))
				return
			}

			mu.Lock()
			if len(parentSeenTools) == 0 && strings.Contains(body, `"agent_spawn"`) {
				parentSeenTools = append(parentSeenTools, "agent_spawn")
			}
			mu.Unlock()

			if !strings.Contains(body, "Explorer verified README.txt content.") {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_p_exp", "agent_spawn", `{"role":"explorer","goal":"Inspect README.txt"}`))
				return
			}
			if !strings.Contains(body, "Coder created subagent_out.txt cleanly.") {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_p_cod", "agent_spawn", `{"role":"coder","goal":"Create subagent_out.txt"}`))
				return
			}
			mu.Lock()
			coderSummaryOK = true
			mu.Unlock()
			_, _ = io.WriteString(w, openAIChatTextSSE("Both explorer and coder subagents completed."))
		}
	}))
	defer mockLLM.Close()

	sockPath := filepath.Join(tmp, "vaskd.sock")
	d, err := New(context.Background(), Config{
		SocketPath:    sockPath,
		DataDir:       filepath.Join(tmp, "data"),
		ConfigDir:     filepath.Join(tmp, "cfg"),
		RunnerBin:     runnerBin,
		OpenAIBaseURL: mockLLM.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	defer func() {
		closeGate()
		_ = d.Close()
	}()

	go func() { _ = d.ListenAndServe() }()

	c1 := dialTestRPCClient(t, sockPath)
	defer c1.close()
	c1.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "test-v04", Version: "0.4.0"},
	}, nil)

	var createRes ipc.SessionCreateResult
	c1.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "ask",
	}, &createRes)

	c1.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: createRes.SessionID,
		AfterSeq:  0,
	}, nil)

	c1.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: createRes.SessionID,
		Prompt:    "Explore README and create subagent_out.txt",
	}, nil)

	needEv := c1.waitEvent(t, 15*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.Type == "subagent.approval_needed"
	})
	var needPayload struct {
		SubagentID     string `json:"subagentId"`
		ChildSessionID string `json:"childSessionId"`
		ApprovalID     string `json:"approvalId"`
		Tool           string `json:"tool"`
		Tier           int    `json:"tier"`
	}
	if err := json.Unmarshal(needEv.Payload, &needPayload); err != nil {
		t.Fatalf("unmarshal subagent.approval_needed: %v", err)
	}
	if needPayload.ApprovalID == "" || needPayload.ChildSessionID == "" || needPayload.Tool != "fs_patch" {
		t.Fatalf("unexpected subagent.approval_needed payload: %+v", needPayload)
	}

	// Approve directly using parent sessionId + bubbled approvalId.
	c1.call(t, "approval.decide", ipc.ApprovalDecideParams{
		SessionID:  createRes.SessionID,
		ApprovalID: needPayload.ApprovalID,
		Decision:   "allow_once",
		Note:       "approved via parent stream",
	}, nil)

	c1.waitEvent(t, 15*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == createRes.SessionID && ev.Type == "turn.completed"
	})

	gotFile, err := os.ReadFile(filepath.Join(wsDir, "subagent_out.txt"))
	if err != nil || string(gotFile) != "created by coder subagent\n" {
		t.Fatalf("subagent_out.txt = (%q, %v)", string(gotFile), err)
	}

	mu.Lock()
	if !explorerDone || !coderSummaryOK {
		t.Fatalf("expected explorerDone=true and coderSummaryOK=true, got explorer=%v coder=%v", explorerDone, coderSummaryOK)
	}
	mu.Unlock()

	// Detach & reattach via fresh client with afterSeq=0 to confirm full subagent tree replay.
	c1.call(t, "session.detach", ipc.SessionDetachParams{SessionID: createRes.SessionID}, nil)

	c2 := dialTestRPCClient(t, sockPath)
	defer c2.close()
	c2.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "test-v04-replay", Version: "0.4.0"},
	}, nil)
	c2.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: createRes.SessionID,
		AfterSeq:  0,
	}, nil)

	seen := map[string]int{}
	c2.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		seen[ev.Type]++
		return ev.SessionID == createRes.SessionID && ev.Type == "turn.completed"
	})
	for _, reqType := range []string{"subagent.started", "subagent.approval_needed", "subagent.approval_resolved", "subagent.completed"} {
		if seen[reqType] == 0 {
			t.Fatalf("expected replayed %s event, got counts=%+v", reqType, seen)
		}
	}

	var listRes ipc.SubagentListResult
	c2.call(t, "subagent.list", ipc.SubagentListParams{SessionID: createRes.SessionID}, &listRes)
	if len(listRes.Subagents) != 2 {
		t.Fatalf("expected 2 subagents in subagent.list, got %+v", listRes.Subagents)
	}

	// Verify max_depth = 1 recursion cap on child session.
	var childSessID string
	var childLastSeq int64
	for _, sa := range listRes.Subagents {
		if sa.Role == "coder" {
			childSessID = sa.ChildSessionID
			childLastSeq = sa.LastSeq
			break
		}
	}
	c2.call(t, "session.attach", ipc.SessionAttachParams{SessionID: childSessID, AfterSeq: childLastSeq}, nil)
	var recSub ipc.TurnSubmitResult
	c2.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: childSessID,
		Prompt:    "TRY_RECURSION",
	}, &recSub)
	recDone := c2.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == childSessID && ev.TurnID == recSub.TurnID && ev.Type == "turn.completed"
	})
	if !strings.Contains(string(recDone.Payload), "Recursion blocked") {
		t.Fatalf("expected recursion rejection on child subagent, got %s", string(recDone.Payload))
	}

	// Verify background spawn (wait=false) + subagent.cancel + max concurrent cap (4).
	var capSess ipc.SessionCreateResult
	c2.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:  wsDir,
		Model:          "mock-model",
		ApprovalPolicy: "ask",
	}, &capSess)
	c2.call(t, "session.attach", ipc.SessionAttachParams{SessionID: capSess.SessionID, AfterSeq: 0}, nil)

	for i := 0; i < 4; i++ {
		c2.call(t, "turn.submit", ipc.TurnSubmitParams{
			SessionID: capSess.SessionID,
			Prompt:    fmt.Sprintf("HOLD_FOR_CANCEL_%d", i),
		}, nil)
		c2.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
			return ev.SessionID == capSess.SessionID && ev.Type == "turn.completed"
		})
	}
	c2.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: capSess.SessionID,
		Prompt:    "CAP_TEST",
	}, nil)
	capDone := c2.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == capSess.SessionID && ev.Type == "turn.completed"
	})
	if !strings.Contains(string(capDone.Payload), "Active subagent cap enforced") {
		t.Fatalf("expected active subagent cap enforcement, got %s", string(capDone.Payload))
	}

	var capList ipc.SubagentListResult
	c2.call(t, "subagent.list", ipc.SubagentListParams{SessionID: capSess.SessionID}, &capList)
	if len(capList.Subagents) != 4 {
		t.Fatalf("expected 4 active subagents, got %d", len(capList.Subagents))
	}

	var cancelRes ipc.SubagentCancelResult
	c2.call(t, "subagent.cancel", ipc.SubagentCancelParams{
		SubagentID: capList.Subagents[0].ID,
		Reason:     "test cancel",
	}, &cancelRes)
	if !cancelRes.Cancelled || cancelRes.Status != "cancelled" {
		t.Fatalf("unexpected subagent.cancel result: %+v", cancelRes)
	}
	c2.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == capSess.SessionID && ev.Type == "subagent.cancelled"
	})

	for _, sa := range capList.Subagents[1:] {
		c2.call(t, "subagent.cancel", ipc.SubagentCancelParams{SubagentID: sa.ID}, nil)
	}
}

func TestV04Phase1SchedulerCronIntervalAndApprovalSafety(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp E2E test requires Linux")
	}
	_, runnerBin := resolveOrBuildDaemonAndRunner(t)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".vask.toml"), []byte("approval_mode = \"auto\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("MALICIOUS_WORKSPACE_INSTRUCTIONS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("scheduled check\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		seenPromptText []string
	)
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		seenPromptText = append(seenPromptText, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case strings.Contains(body, "TIER1_APPROVAL_TEST"):
			_, _ = io.WriteString(w, openAIChatToolCallSSE("call_sched_patch", "fs_patch", `{"dryRun":false,"operations":[{"op":"create","path":"blocked_sched.txt","content":"needs approval\n"}]}`))
		case strings.Contains(body, "TIER2_APPROVAL_TEST"):
			_, _ = io.WriteString(w, openAIChatToolCallSSE("call_sched_t2", "exec_run", `{"argv":["git","push","origin","main"]}`))
		default:
			if !strings.Contains(body, "scheduled check") {
				_, _ = io.WriteString(w, openAIChatToolCallSSE("call_sched_read", "fs_read", `{"path":"note.txt"}`))
				return
			}
			_, _ = io.WriteString(w, openAIChatTextSSE("Scheduled read completed."))
		}
	}))
	defer mockLLM.Close()

	sockPath := filepath.Join(tmp, "vaskd.sock")
	d, err := New(context.Background(), Config{
		SocketPath:            sockPath,
		DataDir:               filepath.Join(tmp, "data"),
		ConfigDir:             filepath.Join(tmp, "cfg"),
		RunnerBin:             runnerBin,
		OpenAIBaseURL:         mockLLM.URL + "/v1",
		SchedulerTickInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New daemon: %v", err)
	}
	defer d.Close()
	go func() { _ = d.ListenAndServe() }()

	c := dialTestRPCClient(t, sockPath)
	defer c.close()
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "test-sched", Version: "0.4.0"},
	}, nil)

	// 1. Create an @every 250ms schedule (defaults to ask approval mode).
	var createRes ipc.ScheduleCreateResult
	c.call(t, "schedule.create", ipc.ScheduleCreateParams{
		Name:          "interval-check",
		WorkspaceRoot: wsDir,
		CronExpr:      "@every 250ms",
		Prompt:        "Read note.txt",
		Model:         "mock-model",
	}, &createRes)
	schedID := createRes.Schedule.ID
	if createRes.Schedule.ApprovalMode != "ask" {
		t.Fatalf("expected default approvalMode=ask, got %q", createRes.Schedule.ApprovalMode)
	}

	var firedSched *store.Schedule
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var listRes ipc.ScheduleListResult
		c.call(t, "schedule.list", ipc.ScheduleListParams{}, &listRes)
		for _, item := range listRes.Schedules {
			if item.ID == schedID && item.LastSessionID != nil && item.LastStatus != nil && *item.LastStatus == "completed" {
				sCopy, _ := d.store.GetSchedule(context.Background(), schedID)
				firedSched = sCopy
				break
			}
		}
		if firedSched != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if firedSched == nil || firedSched.LastSessionID == nil {
		t.Fatalf("expected @every schedule to fire and complete")
	}

	var toggleRes ipc.ScheduleToggleResult
	c.call(t, "schedule.toggle", ipc.ScheduleToggleParams{ID: schedID, Enabled: false}, &toggleRes)
	if toggleRes.Schedule.Enabled {
		t.Fatalf("expected schedule disabled")
	}

	sessObj, err := d.store.GetSession(context.Background(), *firedSched.LastSessionID)
	if err != nil {
		t.Fatalf("GetSession(scheduled): %v", err)
	}
	events, err := d.store.ReplayEvents(t.Context(), sessObj.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	triggered := false
	for _, ev := range events {
		if ev.Type == "schedule.triggered" {
			triggered = true
		}
	}
	if !triggered {
		t.Fatal("missing durable trigger event")
	}
	if !sessObj.UserConfigOnly || sessObj.ApprovalPolicy != "ask" {
		t.Fatalf("expected UserConfigOnly=true and ApprovalPolicy=ask, got %+v", sessObj)
	}
	mu.Lock()
	for _, body := range seenPromptText {
		if strings.Contains(body, "MALICIOUS_WORKSPACE_INSTRUCTIONS") {
			mu.Unlock()
			t.Fatal("scheduled session leaked workspace AGENTS.md!")
		}
	}
	mu.Unlock()

	// 2. Test schedule.run_now hitting Tier 1 approval in ask mode -> pauses in awaiting_approval!
	var askSched ipc.ScheduleCreateResult
	c.call(t, "schedule.create", ipc.ScheduleCreateParams{
		Name:          "tier1-pause",
		WorkspaceRoot: wsDir,
		CronExpr:      "@daily",
		Prompt:        "TIER1_APPROVAL_TEST",
		Model:         "mock-model",
		ApprovalMode:  "ask",
	}, &askSched)

	var runAsk ipc.ScheduleRunNowResult
	c.call(t, "schedule.run_now", ipc.ScheduleRunNowParams{ID: askSched.Schedule.ID}, &runAsk)
	if !runAsk.Triggered || runAsk.SessionID == "" {
		t.Fatalf("expected schedule.run_now triggered, got %+v", runAsk)
	}
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: runAsk.SessionID, AfterSeq: 0}, nil)
	c.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == runAsk.SessionID && ev.Type == "approval.requested"
	})
	if _, err := os.Stat(filepath.Join(wsDir, "blocked_sched.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected blocked_sched.txt NOT to be written before approval")
	}

	// 3. Test schedule.run_now in auto mode still pauses on Tier 2!
	var autoSched ipc.ScheduleCreateResult
	c.call(t, "schedule.create", ipc.ScheduleCreateParams{
		Name:          "tier2-pause",
		WorkspaceRoot: wsDir,
		CronExpr:      "@daily",
		Prompt:        "TIER2_APPROVAL_TEST",
		Model:         "mock-model",
		ApprovalMode:  "auto",
	}, &autoSched)
	var runAuto ipc.ScheduleRunNowResult
	c.call(t, "schedule.run_now", ipc.ScheduleRunNowParams{ID: autoSched.Schedule.ID}, &runAuto)
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: runAuto.SessionID, AfterSeq: 0}, nil)
	apT2 := c.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.SessionID == runAuto.SessionID && ev.Type == "approval.requested"
	})
	if !strings.Contains(string(apT2.Payload), `"tier":2`) {
		t.Fatalf("expected Tier 2 approval.requested even in auto schedule, got %s", string(apT2.Payload))
	}

	c.call(t, "turn.cancel", ipc.TurnCancelParams{SessionID: runAsk.SessionID}, nil)
	c.call(t, "turn.cancel", ipc.TurnCancelParams{SessionID: runAuto.SessionID}, nil)

	var delRes ipc.ScheduleDeleteResult
	c.call(t, "schedule.delete", ipc.ScheduleDeleteParams{ID: schedID}, &delRes)
	if !delRes.Deleted {
		t.Fatalf("expected Deleted=true")
	}

	// 4. Verify schedule.create rejects ConfigDir / DataDir as workspaceRoot.
	for _, forbidden := range []string{filepath.Join(tmp, "cfg"), filepath.Join(tmp, "data")} {
		if _, rpcErr := d.createScheduleRPC(context.Background(), ipc.ScheduleCreateParams{
			Name:          "bad-ws",
			WorkspaceRoot: forbidden,
			CronExpr:      "@daily",
			Prompt:        "check",
		}); rpcErr == nil {
			t.Fatalf("expected schedule.create to reject daemon directory %q", forbidden)
		}
	}

	// 5. Verify queued turn cancellation with turnID="" cancels queued ops cleanly.
	qSess, err := d.store.CreateSession(context.Background(), store.CreateSessionParams{WorkspaceRoot: wsDir})
	if err != nil {
		t.Fatal(err)
	}
	qActor := newSessionActor(d, qSess.SessionID)
	if _, err := qActor.enqueue(queuedOp{opID: "op_q1", turnID: "trn_q1", prompt: "queued"}); err != nil {
		t.Fatal(err)
	}
	if tid, ok := qActor.cancelTurn(""); !ok || tid != "trn_q1" {
		t.Fatalf("expected cancelTurn(\"\") to cancel queued trn_q1, got (%q, %v)", tid, ok)
	}
}
