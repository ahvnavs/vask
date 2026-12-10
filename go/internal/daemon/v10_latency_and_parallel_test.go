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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/store"
)

func TestKVCachePromptAndToolStability(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp test requires Linux")
	}

	_, runnerBin := resolveOrBuildDaemonAndRunner(t)

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "alpha.txt"), []byte("hello cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	type capturedStep struct {
		systemJSON string
		toolsJSON  string
		toolNames  []string
	}
	var (
		mu       sync.Mutex
		stepNum  int
		captured []capturedStep
	)

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []json.RawMessage `json:"messages"`
			Tools    []json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolsRaw, _ := json.Marshal(req.Tools)
		var parsedTools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(toolsRaw, &parsedTools)
		names := make([]string, len(parsedTools))
		for i, pt := range parsedTools {
			names[i] = pt.Function.Name
		}

		var sysJSON string
		if len(req.Messages) > 0 {
			sysJSON = string(req.Messages[0])
		}

		mu.Lock()
		stepNum++
		curStep := stepNum
		captured = append(captured, capturedStep{
			systemJSON: sysJSON,
			toolsJSON:  string(toolsRaw),
			toolNames:  names,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curStep {
		case 1:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_kv_1\",\"type\":\"function\",\"function\":{\"name\":\"fs_list\",\"arguments\":\"{\\\"path\\\":\\\".\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		case 2:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_kv_2\",\"type\":\"function\",\"function\":{\"name\":\"fs_read\",\"arguments\":\"{\\\"path\\\":\\\"alpha.txt\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer mockLLM.Close()

	d, err := New(context.Background(), Config{
		SocketPath:    filepath.Join(tmp, "vaskd.sock"),
		DataDir:       filepath.Join(tmp, "data"),
		ConfigDir:     filepath.Join(tmp, "cfg"),
		RunnerBin:     runnerBin,
		OpenAIBaseURL: mockLLM.URL,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Close()

	go func() { _ = d.ListenAndServe() }()

	c := dialTestRPCClient(t, d.SocketPath())
	defer c.close()

	var initRes ipc.InitializeClientResult
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "kv-test", Version: "0.6.0"},
	}, &initRes)

	var created ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "ask",
	}, &created)

	sub := true
	var attachRes ipc.SessionAttachResult
	c.call(t, "session.attach", ipc.SessionAttachParams{
		SessionID: created.SessionID,
		Subscribe: &sub,
	}, &attachRes)

	var turnRes ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: created.SessionID,
		Prompt:    "Inspect alpha.txt",
	}, &turnRes)

	c.waitEvent(t, 10*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.TurnID == turnRes.TurnID && ev.Type == "turn.completed"
	})

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 LLM steps, got %d", len(captured))
	}
	if !sort.StringsAreSorted(captured[0].toolNames) {
		t.Fatalf("expected sorted tool names, got %v", captured[0].toolNames)
	}
	for i := 1; i < len(captured); i++ {
		if captured[i].systemJSON != captured[0].systemJSON {
			t.Fatalf("system prompt drifted on step %d:\nSTEP 1: %s\nSTEP %d: %s", i+1, captured[0].systemJSON, i+1, captured[i].systemJSON)
		}
		if captured[i].toolsJSON != captured[0].toolsJSON {
			t.Fatalf("tools JSON drifted on step %d:\nSTEP 1: %s\nSTEP %d: %s", i+1, captured[0].toolsJSON, i+1, captured[i].toolsJSON)
		}
	}
}

func TestParallelTier0ExecutionAndDeterministicOrder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Landlock/seccomp test requires Linux")
	}

	_, runnerBin := resolveOrBuildDaemonAndRunner(t)
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "a.txt"), []byte("AAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "b.txt"), []byte("BBB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Slow Tier 0 MCP tool to verify bounded concurrency (2..4) and deterministic ordering.
	var inFlight, maxInFlight atomic.Int64
	type probeInput struct {
		ID int `json:"id"`
	}
	readOnlyTrue := true
	openWorldFalse := false
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "parallel-ro", Version: "0.6.0"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "slow_probe",
		Description: "Read-only probe",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  readOnlyTrue,
			OpenWorldHint: &openWorldFalse,
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in probeInput) (*mcp.CallToolResult, map[string]any, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		// Vary sleep durations inversely with ID so completion time order differs from call index order.
		time.Sleep(time.Duration(140-in.ID*15) * time.Millisecond)
		inFlight.Add(-1)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("probe-%d", in.ID)}},
		}, map[string]any{"probeId": in.ID}, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil))
	defer mcpHTTP.Close()

	userTOML := fmt.Sprintf(`
[mcp.servers.ro]
transport = "streamable_http"
enabled = true
url = %q
trust_readonly_annotations = true
`, mcpHTTP.URL)
	if err := os.WriteFile(filepath.Join(cfgDir, "vask.toml"), []byte(userTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		mode            string
		step            int
		followUpToolIDs []string
	)

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		curMode := mode
		step++
		curStep := step
		if curStep == 2 {
			followUpToolIDs = nil
			for _, m := range req.Messages {
				if m.Role == "tool" {
					followUpToolIDs = append(followUpToolIDs, m.ToolCallID)
				}
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch curMode {
		case "mcp_parallel":
			if curStep == 1 {
				var tcs []map[string]any
				for i := 0; i < 6; i++ {
					tcs = append(tcs, map[string]any{
						"index": i,
						"id":    fmt.Sprintf("call_ro_%d", i),
						"type":  "function",
						"function": map[string]any{
							"name":      "mcp__ro__slow_probe",
							"arguments": fmt.Sprintf(`{"id":%d}`, i),
						},
					})
				}
				payload, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta":         map[string]any{"tool_calls": tcs},
							"finish_reason": "tool_calls",
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"all 6 probes complete\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")

		case "fs_parallel":
			if curStep == 1 {
				tcs := []map[string]any{
					{"index": 0, "id": "call_fs_0", "type": "function", "function": map[string]any{"name": "fs_list", "arguments": `{"path":"."}`}},
					{"index": 1, "id": "call_fs_1", "type": "function", "function": map[string]any{"name": "fs_read", "arguments": `{"path":"a.txt"}`}},
					{"index": 2, "id": "call_fs_2", "type": "function", "function": map[string]any{"name": "fs_read", "arguments": `{"path":"b.txt"}`}},
					{"index": 3, "id": "call_fs_3", "type": "function", "function": map[string]any{"name": "fs_search", "arguments": `{"query":"AAA"}`}},
				}
				payload, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta":         map[string]any{"tool_calls": tcs},
							"finish_reason": "tool_calls",
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fs reads complete\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")

		case "tier1_sequential":
			if curStep == 1 {
				tcs := []map[string]any{
					{"index": 0, "id": "call_seq_0", "type": "function", "function": map[string]any{"name": "fs_patch", "arguments": `{"dryRun":false,"operations":[{"op":"create","path":"seq1.txt","content":"1\n"}]}`}},
					{"index": 1, "id": "call_seq_1", "type": "function", "function": map[string]any{"name": "fs_patch", "arguments": `{"dryRun":false,"operations":[{"op":"create","path":"seq2.txt","content":"2\n"}]}`}},
				}
				payload, _ := json.Marshal(map[string]any{
					"choices": []any{
						map[string]any{
							"delta":         map[string]any{"tool_calls": tcs},
							"finish_reason": "tool_calls",
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"patches sequential\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer mockLLM.Close()

	d, err := New(context.Background(), Config{
		SocketPath:    filepath.Join(tmp, "vaskd.sock"),
		DataDir:       filepath.Join(tmp, "data"),
		ConfigDir:     cfgDir,
		RunnerBin:     runnerBin,
		OpenAIBaseURL: mockLLM.URL,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Close()

	go func() { _ = d.ListenAndServe() }()

	c := dialTestRPCClient(t, d.SocketPath())
	defer c.close()

	var initRes ipc.InitializeClientResult
	c.call(t, "initialize", ipc.InitializeClientParams{
		ProtocolVersion: ipc.ProtocolVersion,
		Client:          ipc.ClientInfo{Name: "parallel-test", Version: "0.6.0"},
	}, &initRes)

	// 1. Parallel Tier 0 MCP batch (6 calls, max 4 concurrent, deterministic SQLite & LLM order).
	mu.Lock()
	mode = "mcp_parallel"
	step = 0
	followUpToolIDs = nil
	mu.Unlock()

	var sess1 ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "ask",
	}, &sess1)

	sub := true
	var att1 ipc.SessionAttachResult
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sess1.SessionID, Subscribe: &sub}, &att1)

	var tr1 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sess1.SessionID,
		Prompt:    "Run slow_probe 6 times",
		WithMCP:   true,
	}, &tr1)

	c.waitEvent(t, 15*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.TurnID == tr1.TurnID && ev.Type == "turn.completed"
	})

	peak := maxInFlight.Load()
	if peak < 2 || peak > maxParallelReadOnlyTools {
		t.Fatalf("expected bounded parallel concurrency in [2..%d], got %d", maxParallelReadOnlyTools, peak)
	}

	mu.Lock()
	gotFollowUp := append([]string(nil), followUpToolIDs...)
	mu.Unlock()
	wantIDs := []string{"call_ro_0", "call_ro_1", "call_ro_2", "call_ro_3", "call_ro_4", "call_ro_5"}
	if strings.Join(gotFollowUp, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("follow-up LLM tool_call_id order = %v, want %v", gotFollowUp, wantIDs)
	}

	evs1, err := d.store.ReplayEvents(context.Background(), sess1.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var proposedOrder, startedOrder, completedOrder []string
	for _, ev := range evs1 {
		var p struct {
			CallID string `json:"callId"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		switch ev.Type {
		case "tool.proposed":
			proposedOrder = append(proposedOrder, p.CallID)
		case "tool.started":
			startedOrder = append(startedOrder, p.CallID)
		case "tool.completed":
			completedOrder = append(completedOrder, p.CallID)
		}
	}
	if strings.Join(proposedOrder, ",") != strings.Join(wantIDs, ",") ||
		strings.Join(startedOrder, ",") != strings.Join(wantIDs, ",") ||
		strings.Join(completedOrder, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("non-deterministic SQLite event order: proposed=%v started=%v completed=%v", proposedOrder, startedOrder, completedOrder)
	}

	// 2. Parallel Tier 0 workspace fs_list + fs_read + fs_search batch.
	mu.Lock()
	mode = "fs_parallel"
	step = 0
	followUpToolIDs = nil
	mu.Unlock()

	var sess2 ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "ask",
	}, &sess2)
	var att2 ipc.SessionAttachResult
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sess2.SessionID, Subscribe: &sub}, &att2)

	var tr2 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sess2.SessionID,
		Prompt:    "Inspect files",
	}, &tr2)
	c.waitEvent(t, 15*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.TurnID == tr2.TurnID && ev.Type == "turn.completed"
	})
	mu.Lock()
	gotFSFollowUp := append([]string(nil), followUpToolIDs...)
	mu.Unlock()
	wantFSIDs := []string{"call_fs_0", "call_fs_1", "call_fs_2", "call_fs_3"}
	if strings.Join(gotFSFollowUp, ",") != strings.Join(wantFSIDs, ",") {
		t.Fatalf("fs parallel follow-up order = %v, want %v", gotFSFollowUp, wantFSIDs)
	}

	// 3. Mutating Tier 1 fs_patch calls under approval=auto must execute strictly sequentially.
	mu.Lock()
	mode = "tier1_sequential"
	step = 0
	followUpToolIDs = nil
	mu.Unlock()

	var sess3 ipc.SessionCreateResult
	c.call(t, "session.create", ipc.SessionCreateParams{
		WorkspaceRoot:   wsDir,
		ProviderProfile: "coding",
		Model:           "mock-model",
		ApprovalPolicy:  "auto",
	}, &sess3)
	var att3 ipc.SessionAttachResult
	c.call(t, "session.attach", ipc.SessionAttachParams{SessionID: sess3.SessionID, Subscribe: &sub}, &att3)

	var tr3 ipc.TurnSubmitResult
	c.call(t, "turn.submit", ipc.TurnSubmitParams{
		SessionID: sess3.SessionID,
		Prompt:    "Create seq1 and seq2",
	}, &tr3)
	c.waitEvent(t, 15*time.Second, func(ev ipc.EventEmittedParams) bool {
		return ev.TurnID == tr3.TurnID && ev.Type == "turn.completed"
	})

	evs3, err := d.store.ReplayEvents(context.Background(), sess3.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seqLifecycle []string
	for _, ev := range evs3 {
		if ev.Type == "tool.proposed" || ev.Type == "tool.started" || ev.Type == "tool.completed" {
			var p struct {
				CallID string `json:"callId"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			seqLifecycle = append(seqLifecycle, ev.Type+":"+p.CallID)
		}
	}
	wantSeq := []string{
		"tool.proposed:call_seq_0", "tool.started:call_seq_0", "tool.completed:call_seq_0",
		"tool.proposed:call_seq_1", "tool.started:call_seq_1", "tool.completed:call_seq_1",
	}
	if strings.Join(seqLifecycle, ",") != strings.Join(wantSeq, ",") {
		t.Fatalf("Tier 1 mutating tools were not strictly sequential:\ngot:  %v\nwant: %v", seqLifecycle, wantSeq)
	}
}

func TestPreviousTurnToolUsageAndGreetingCacheStability(t *testing.T) {
	events := []store.Event{
		{Seq: 1, TurnID: "trn_1", Type: "op.accepted", Payload: mustMarshalJSON(map[string]any{"prompt": "use mcp"})},
		{Seq: 2, TurnID: "trn_1", Type: "tool.completed", Payload: mustMarshalJSON(map[string]any{"tool": "mcp__ro__slow_probe"})},
		{Seq: 3, TurnID: "trn_1", Type: "turn.completed", Payload: json.RawMessage(`{}`)},
		{Seq: 4, TurnID: "trn_2", Type: "op.accepted", Payload: mustMarshalJSON(map[string]any{"prompt": "thanks"})},
		{Seq: 5, TurnID: "trn_2", Type: "turn.completed", Payload: json.RawMessage(`{}`)},
	}
	usedMCP, usedSub := previousTurnToolUsage(events, "trn_3")
	if !usedMCP || usedSub {
		t.Fatalf("expected usedMCP=true across multi-turn history, got usedMCP=%v usedSub=%v", usedMCP, usedSub)
	}

	// Greeting with HasPriorHistory=true must retain tool schemas to preserve KV cache prefix.
	sel := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope:       "core_tools_first",
		IsLocalProvider: true,
		HasPriorHistory: true,
		Prompt:          "thanks",
	}, nil)
	if len(sel.Tools) != 6 {
		t.Fatalf("expected 6 core tools retained on mid-session greeting, got %d", len(sel.Tools))
	}
}

func TestTurnLoopGuardAndMidTurnCompaction(t *testing.T) {
	// 1. Verify turnLoopGuard blocks identical repeated failing calls after 2 failures.
	g := newTurnLoopGuard()
	call := classifiedToolCall{
		tc:       llm.ToolCall{ID: "c1", Name: "fs_patch"},
		safeArgs: json.RawMessage(`{"operations": [{"op":"replace","path":"a.go"}]}`),
	}
	if blocked, _ := g.check(call); blocked {
		t.Fatal("first call should not be blocked")
	}
	g.record(call, false)
	if blocked, _ := g.check(call); blocked {
		t.Fatal("second call should not be blocked")
	}
	g.record(call, false)
	blocked, reason := g.check(call)
	if !blocked || !strings.Contains(reason, "Doom-loop guard") {
		t.Fatalf("expected 3rd identical failing call to be blocked by doom-loop guard, got blocked=%v reason=%q", blocked, reason)
	}

	// 2. Verify compactInTurnMessages preserves head user prompt, recent 6 messages, and tool pairing.
	bigOut := json.RawMessage(fmt.Sprintf(`{"content":%q}`, strings.Repeat("x", 2000)))
	msgs := []llm.Message{
		llm.TextMessage(llm.RoleSystem, "sys"),
		llm.TextMessage(llm.RoleUser, "initial prompt"),
	}
	for i := 0; i < 6; i++ {
		cid := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{{Kind: llm.PartToolCall, ToolCall: &llm.ToolCall{ID: cid, Name: "fs_read"}}}},
			llm.Message{Role: llm.RoleToolResult, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{CallID: cid, Name: "fs_read", Content: bigOut}}}},
		)
	}
	compacted, changed := compactInTurnMessages(msgs, 500)
	if !changed {
		t.Fatal("expected mid-turn compaction to trigger")
	}
	if len(compacted) != len(msgs) {
		t.Fatalf("expected message count preserved (%d vs %d)", len(compacted), len(msgs))
	}
	// Earlier tool result (index 3) should be compacted, while tail (last 6 messages) stays verbatim.
	if !strings.Contains(string(compacted[3].Parts[0].ToolResult.Content), `"compacted":true`) {
		t.Fatalf("expected middle tool result compacted, got %s", string(compacted[3].Parts[0].ToolResult.Content))
	}
	lastIdx := len(compacted) - 1
	if string(compacted[lastIdx].Parts[0].ToolResult.Content) != string(bigOut) {
		t.Fatalf("expected recent tail tool result preserved verbatim")
	}

	// 3. Verify consecutiveBlocked is not cleared inside record() by a companion tool call.
	g.consecutiveBlocked = 2
	g.record(classifiedToolCall{tc: llm.ToolCall{ID: "c2", Name: "fs_list"}, safeArgs: json.RawMessage(`{"path":"."}`)}, true)
	if g.consecutiveBlocked != 2 {
		t.Fatalf("expected consecutiveBlocked to stay 2 across companion call, got %d", g.consecutiveBlocked)
	}

	// 4. Verify compactInTurnMessages stops once messages fit under maxTokens.
	beforeAll := estimateMessagesTokens(msgs)
	targetBudget := beforeAll - 200
	partialCompacted, partialChanged := compactInTurnMessages(msgs, targetBudget)
	if !partialChanged {
		t.Fatal("expected partial mid-turn compaction to trigger")
	}
	if estimateMessagesTokens(partialCompacted) > targetBudget {
		t.Fatalf("expected compacted tokens <= %d, got %d", targetBudget, estimateMessagesTokens(partialCompacted))
	}
	// Last middle tool result (index 7) should remain uncompacted since compacting index 3 already brought total under budget.
	if strings.Contains(string(partialCompacted[7].Parts[0].ToolResult.Content), `"compacted":true`) {
		t.Fatalf("expected compactInTurnMessages to stop once under budget, but index 7 was compacted")
	}
}
