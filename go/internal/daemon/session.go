package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/mcpclient"
	"github.com/vask-ai/vask/internal/store"
	"github.com/vask-ai/vask/internal/vault"
)

const (
	opQueueCapacity          = 32
	maxTurnSteps             = 30
	maxToolOutput            = 64 * 1024
	maxExecTimeoutMs         = 1800 * 1000
	maxExecOutputLimit       = 1024 * 1024
	maxLLMRetries            = 2
	actorIdleTTL             = 2 * time.Minute
	maxParallelReadOnlyTools = 4
)

var errActorReaped = errors.New("session actor reaped due to inactivity")

type queuedOp struct {
	opID          string
	turnID        string
	prompt        string
	attachments   []ipc.TurnAttachment
	modelOverride string
	mode          string
	withMCP       bool
	toolScope     string
	replyOnly     bool
}

type approvalResolution struct {
	Decision   string
	Note       string
	ResolvedBy string
}

type sessionActor struct {
	daemon    *Daemon
	sessionID string
	opQueue   chan queuedOp

	mu               sync.Mutex
	activeTurnID     string
	activeCancel     context.CancelFunc
	awaitingApproval bool
	queuedTurnIDs    map[string]bool
	cancelledQueued  map[string]bool
	pendingApprovals map[string]chan approvalResolution
	maintInFlight    bool
	closed           bool
	reaped           bool
	snapSeq          atomic.Int64
}

func (a *sessionActor) isBusy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeTurnID != "" || len(a.opQueue) > 0 || a.maintInFlight
}

func (a *sessionActor) beginMaintenance() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.activeTurnID != "" || len(a.opQueue) > 0 || a.maintInFlight {
		return false
	}
	a.maintInFlight = true
	return true
}

func (a *sessionActor) endMaintenance() {
	a.mu.Lock()
	a.maintInFlight = false
	a.mu.Unlock()
}

func newSessionActor(daemon *Daemon, sessionID string) *sessionActor {
	return &sessionActor{
		daemon:           daemon,
		sessionID:        sessionID,
		opQueue:          make(chan queuedOp, opQueueCapacity),
		queuedTurnIDs:    make(map[string]bool),
		cancelledQueued:  make(map[string]bool),
		pendingApprovals: make(map[string]chan approvalResolution),
	}
}

func (a *sessionActor) runLoop(daemonCtx context.Context) {
	idleTimer := time.NewTimer(actorIdleTTL)
	defer idleTimer.Stop()
	for {
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(actorIdleTTL)
		select {
		case <-daemonCtx.Done():
			return
		case op, ok := <-a.opQueue:
			if !ok {
				return
			}
			a.runOp(daemonCtx, op)
		case <-idleTimer.C:
			if a.tryReapIfIdle() {
				return
			}
		}
	}
}

func (a *sessionActor) tryReapIfIdle() bool {
	a.daemon.sessionsMu.Lock()
	defer a.daemon.sessionsMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.activeTurnID != "" || len(a.opQueue) > 0 || a.maintInFlight || len(a.pendingApprovals) > 0 {
		return false
	}
	a.closed = true
	a.reaped = true
	if cur := a.daemon.sessions[a.sessionID]; cur == a {
		delete(a.daemon.sessions, a.sessionID)
	}
	return true
}

func (a *sessionActor) enqueue(op queuedOp) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reaped {
		return 0, errActorReaped
	}
	if a.closed {
		return 0, errors.New("daemon shutting down")
	}
	if a.maintInFlight {
		return len(a.opQueue), ipc.NewRPCError(ipc.CodeQueueFull, "session is busy compacting or rewinding")
	}
	select {
	case a.opQueue <- op:
		if op.turnID != "" {
			a.queuedTurnIDs[op.turnID] = true
		}
		return len(a.opQueue), nil
	default:
		return len(a.opQueue), ipc.NewRPCError(ipc.CodeQueueFull, "session op queue is full")
	}
}

func (a *sessionActor) cancelTurn(turnID string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.activeTurnID != "" && a.activeCancel != nil && (turnID == "" || turnID == a.activeTurnID) {
		tid := a.activeTurnID
		a.activeCancel()
		return tid, true
	}
	if turnID != "" && a.queuedTurnIDs[turnID] {
		a.cancelledQueued[turnID] = true
		return turnID, true
	}
	if turnID == "" && a.activeTurnID == "" && len(a.queuedTurnIDs) > 0 {
		var firstTID string
		for tid := range a.queuedTurnIDs {
			a.cancelledQueued[tid] = true
			if firstTID == "" {
				firstTID = tid
			}
		}
		return firstTID, true
	}
	return "", false
}

func (a *sessionActor) resolveApproval(approvalID string, res approvalResolution) bool {
	a.mu.Lock()
	ch := a.pendingApprovals[approvalID]
	if ch != nil {
		delete(a.pendingApprovals, approvalID)
	}
	a.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- res:
	default:
	}
	return true
}

func (a *sessionActor) runOp(daemonCtx context.Context, op queuedOp) {
	turnCtx, turnCancel := context.WithCancel(daemonCtx)

	a.mu.Lock()
	delete(a.queuedTurnIDs, op.turnID)
	preCancelled := a.cancelledQueued[op.turnID]
	delete(a.cancelledQueued, op.turnID)
	a.activeTurnID = op.turnID
	a.activeCancel = turnCancel
	a.awaitingApproval = false
	a.mu.Unlock()
	if preCancelled {
		turnCancel()
	}

	defer func() {
		turnCancel()
		a.mu.Lock()
		a.activeTurnID = ""
		a.activeCancel = nil
		a.awaitingApproval = false
		for k := range a.pendingApprovals {
			delete(a.pendingApprovals, k)
		}
		a.mu.Unlock()
	}()

	a.executeTurn(daemonCtx, turnCtx, op)
}

func (a *sessionActor) emitEvent(ctx context.Context, in store.AppendEventInput) (store.Event, error) {
	var raw json.RawMessage
	switch v := in.Payload.(type) {
	case nil:
		raw = json.RawMessage(`{}`)
	case json.RawMessage:
		raw = v
	case []byte:
		raw = json.RawMessage(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return store.Event{}, err
		}
		raw = b
	}
	if a.daemon.redactor != nil {
		raw = a.daemon.redactor.RedactJSON(raw)
	}
	in.Payload = raw
	return a.daemon.store.AppendEvent(ctx, in)
}

// Publish terminal events only after the session row is idle. Keep the actor
// locked until the accompanying state event is recorded so a client reacting
// to completion can start maintenance against the complete timeline.
func (a *sessionActor) finishTurn(op queuedOp, eventType, reason string, payload map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ctx := context.Background()
	idle := "idle"
	from := "running"
	if a.awaitingApproval {
		from = "awaiting_approval"
	}
	a.awaitingApproval = false
	a.activeTurnID = ""
	a.activeCancel = nil
	_, _ = a.emitEvent(ctx, store.AppendEventInput{
		SessionID:    a.sessionID,
		TurnID:       op.turnID,
		OpID:         op.opID,
		Type:         eventType,
		UpdateStatus: &idle,
		ClearTurnID:  true,
		Payload:      payload,
	})
	_, _ = a.emitEvent(ctx, store.AppendEventInput{
		SessionID:    a.sessionID,
		TurnID:       op.turnID,
		OpID:         op.opID,
		Type:         "session.state_changed",
		UpdateStatus: &idle,
		ClearTurnID:  true,
		Payload:      map[string]any{"from": from, "to": idle, "reason": reason},
	})
}

func (a *sessionActor) executeTurn(daemonCtx, turnCtx context.Context, op queuedOp) {
	turnStart := time.Now()
	nowMs := turnStart.UnixMilli()

	sessLookupCtx, sessLookupCancel := context.WithTimeout(daemonCtx, 5*time.Second)
	sess, err := a.daemon.store.GetSession(sessLookupCtx, a.sessionID)
	sessLookupCancel()
	if err != nil {
		doneMs := time.Now().UnixMilli()
		code := ipc.CodeInternalError
		msg := err.Error()
		_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, "failed", &nowMs, &doneMs, &code, &msg)
		return
	}

	_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, "running", &nowMs, nil, nil, nil)

	// Record durable op.accepted input event for history reconstruction.
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "op.accepted",
		Payload: map[string]any{
			"prompt":        op.prompt,
			"attachments":   op.attachments,
			"modelOverride": op.modelOverride,
		},
	})

	runningStatus := "running"
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID:    a.sessionID,
		TurnID:       op.turnID,
		OpID:         op.opID,
		Type:         "session.state_changed",
		UpdateStatus: &runningStatus,
		ActiveTurnID: &op.turnID,
		Payload: map[string]any{
			"from": sess.Status,
			"to":   "running",
		},
	})

	var wsCfg config.Config
	var cfgErr error
	if sess.UserConfigOnly {
		wsCfg, cfgErr = a.daemon.loadWorkspaceConfig("")
	} else {
		wsCfg, cfgErr = a.daemon.loadWorkspaceConfig(sess.WorkspaceRoot)
	}
	var overrides llm.ResolveOverrides
	if cfgErr == nil {
		overrides = wsCfg.ToLLMOverrides()
	}

	var subagentRole string
	if subRec, serr := a.daemon.store.GetSubagentByChildSession(context.Background(), a.sessionID); serr == nil && subRec != nil {
		subagentRole = subRec.Role
	}

	target, resolveErr := a.daemon.router.ResolveWithOverrides(sess.ProviderProfile, op.modelOverride, sess.Model, overrides)
	providerName := ""
	modelName := sess.Model
	if resolveErr == nil {
		providerName = string(target.Provider.Kind())
		modelName = target.Model
	}

	preview := op.prompt
	if a.daemon.redactor != nil {
		preview = a.daemon.redactor.Redact(preview)
	}
	preview = truncateUTF8(preview, 120)
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "turn.started",
		Payload: map[string]any{
			"provider":      providerName,
			"model":         modelName,
			"promptPreview": preview,
		},
	})

	failTurn := func(code int, msg string, retryable bool, turnStatus string) {
		cleanMsg := msg
		if a.daemon.redactor != nil {
			cleanMsg = a.daemon.redactor.Redact(cleanMsg)
		}
		doneMs := time.Now().UnixMilli()
		_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, turnStatus, nil, &doneMs, &code, &cleanMsg)

		a.finishTurn(op, "turn.failed", turnStatus, map[string]any{
			"code":      code,
			"message":   cleanMsg,
			"retryable": retryable,
		})
		a.daemon.notifySubagentFinished(context.Background(), a.sessionID, turnStatus, cleanMsg)
		a.daemon.notifyScheduleSessionStatus(context.Background(), a.sessionID, turnStatus)
	}

	if cfgErr != nil {
		failTurn(ipc.CodeInvalidParams, cfgErr.Error(), false, "failed")
		return
	}
	if turnCtx.Err() != nil {
		failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
		return
	}

	if resolveErr != nil {
		code := ipc.CodeProviderFailed
		if errors.Is(resolveErr, vault.ErrVaultLocked) {
			code = ipc.CodeVaultLocked
		}
		failTurn(code, resolveErr.Error(), false, "failed")
		return
	}

	runner, initRes, restarted, err := a.daemon.runners.Acquire(turnCtx, sess.WorkspaceRoot)
	if err != nil {
		if turnCtx.Err() != nil {
			failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
			return
		}
		failTurn(ipc.CodeSandboxUnavailable, err.Error(), false, "failed")
		return
	}
	if restarted {
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "runner.restarted",
			Payload: map[string]any{
				"workspaceRoot": sess.WorkspaceRoot,
			},
		})
	}
	if initRes != nil && initRes.DegradedSandbox {
		reason := "degraded sandbox enabled"
		if initRes.DegradedReason != nil {
			reason = *initRes.DegradedReason
		}
		var degraded []string
		if initRes.Capabilities.LandlockABI == 0 {
			degraded = append(degraded, "landlock")
		}
		if !initRes.Capabilities.Seccomp {
			degraded = append(degraded, "seccomp")
		}
		if len(degraded) == 0 {
			degraded = []string{"sandbox"}
		}
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "security.warning",
			Payload: map[string]any{
				"code":                 "DEGRADED_SANDBOX",
				"message":              reason,
				"degradedCapabilities": degraded,
			},
		})
	}

	agentsRunner := runner
	if sess.UserConfigOnly {
		// Scheduled sessions trust only user-level AGENTS.md, never workspace AGENTS.md.
		agentsRunner = nil
	}
	var agentsRes agentsLoadResult
	if !op.replyOnly {
		agentsRes = loadAgentsInstructions(turnCtx, a.daemon.cfg.ConfigDir, agentsRunner, wsCfg.AgentsMDMaxBytes)
	}
	if agentsRes.WorkspaceWarning != "" {
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "security.warning",
			Payload: map[string]any{
				"code":                 "AGENTS_MD_BLOCKED",
				"message":              agentsRes.WorkspaceWarning,
				"degradedCapabilities": []string{"agents_md"},
			},
		})
	}
	for _, hw := range wsCfg.HookWarnings {
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "security.warning",
			Payload: map[string]any{
				"code":                 "HOOK_UNTRUSTED_BLOCKED",
				"message":              hw,
				"degradedCapabilities": []string{"hooks"},
			},
		})
	}

	// Auto-compact older completed turns if session context crosses configured threshold.
	if !op.replyOnly && wsCfg.AutoCompactTokens > 0 {
		if compRes, compErr := a.daemon.compactSession(turnCtx, a.sessionID, "", true, op.turnID, agentsRes.Instructions); compErr == nil && compRes != nil && compRes.Compacted {
			// Compaction event persisted cleanly.
		} else if compErr != nil && turnCtx.Err() == nil {
			// Emit non-fatal warning if auto-compaction could not summarize; turn proceeds normally.
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "security.warning",
				Payload: map[string]any{
					"code":                 "AUTO_COMPACT_SKIPPED",
					"message":              "auto-compaction skipped: " + compErr.Message,
					"degradedCapabilities": []string{"compaction"},
				},
			})
		}
	}

	effectiveMode := sess.Mode
	if strings.TrimSpace(op.mode) != "" {
		effectiveMode = op.mode
	}
	if normMode, ok := config.NormalizeMode(effectiveMode); ok {
		effectiveMode = normMode
	} else {
		effectiveMode = config.ModeCode
	}

	var events []store.Event
	var hasPriorHistory bool
	messages := []llm.Message{llm.TextMessage(llm.RoleUser, op.prompt)}
	if !op.replyOnly {
		var err error
		events, err = a.daemon.store.ReplayEvents(turnCtx, a.sessionID, 0)
		if err != nil {
			failTurn(ipc.CodeInternalError, err.Error(), false, "failed")
			return
		}

		messages = buildConversationHistory(sess.WorkspaceRoot, agentsRes.Instructions, events, subagentSystemPrompt(subagentRole), modeSystemPrompt(effectiveMode))
		hasPriorHistory = len(messages) > 2

		// Resolve inline @file / @dir/ mentions and explicit attachments via vask-runner,
		// plus a compact repo map on the initial non-greeting turn.
		var turnContextParts []string
		if mentionsCtx := ResolveTurnContextMentions(turnCtx, runner, a.daemon.redactor, op.prompt, op.attachments); mentionsCtx != "" {
			turnContextParts = append(turnContextParts, mentionsCtx)
		}
		if !hasPriorHistory && subagentRole == "" && !IsConversationalGreeting(op.prompt) {
			if repoMap := BuildRepoMap(turnCtx, runner); repoMap != "" {
				turnContextParts = append(turnContextParts, repoMap)
			}
		}
		if len(turnContextParts) > 0 {
			messages = appendTurnContextToLastUserMessage(messages, strings.Join(turnContextParts, "\n\n"))
		}
	}

	var mcpTools []mcpclient.DiscoveredTool
	if !op.replyOnly && a.daemon.mcp != nil && subagentRole == "" {
		mcpWS := sess.WorkspaceRoot
		if sess.UserConfigOnly {
			// Scheduled sessions trust only user-level MCP servers.
			mcpWS = ""
		}
		a.daemon.mcp.SyncConfig(turnCtx, mcpWS, wsCfg.MCPServers)
		for _, w := range wsCfg.MCPWarnings {
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "security.warning",
				Payload: map[string]any{
					"code":                 "MCP_SHADOW_BLOCKED",
					"message":              w,
					"degradedCapabilities": []string{"mcp"},
				},
			})
		}
		for _, w := range a.daemon.mcp.UntrustedWarnings(mcpWS) {
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "security.warning",
				Payload: map[string]any{
					"code":                 "MCP_UNTRUSTED_SERVER",
					"message":              w,
					"degradedCapabilities": []string{"mcp"},
				},
			})
		}
		mcpTools = a.daemon.mcp.ToolsForWorkspace(mcpWS)
	}

	effectiveToolScope := wsCfg.ToolScope
	if op.toolScope != "" {
		effectiveToolScope = op.toolScope
	}
	prevTurnMCP, prevTurnSubagent := previousTurnToolUsage(events, op.turnID)
	stepUsedMCP := false
	stepUsedSubagent := false
	isLocalProvider := providerName == string(llm.ProviderOpenAICompat) && isLocalOpenAICompatProfile(wsCfg, sess.ProviderProfile)
	loopGuard := newTurnLoopGuard()

	var finalText string
	for step := 0; step < maxTurnSteps; step++ {
		if err := turnCtx.Err(); err != nil {
			failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
			return
		}

		if step >= 2 && wsCfg.AutoCompactTokens > 0 && estimateMessagesTokens(messages) > wsCfg.AutoCompactTokens {
			if compactedMsgs, changed := compactInTurnMessages(messages, wsCfg.AutoCompactTokens); changed {
				messages = compactedMsgs
			}
		}

		var toolSel ToolSelectionResult
		if !op.replyOnly {
			toolSel = SelectToolsForTurn(ToolSelectionOptions{
				Mode:            effectiveMode,
				Role:            subagentRole,
				ToolScope:       effectiveToolScope,
				ExposeMCPTools:  wsCfg.ExposeMCPTools,
				IsLocalProvider: isLocalProvider,
				HasPriorHistory: hasPriorHistory,
				Prompt:          op.prompt,
				HasAttachments:  len(op.attachments) > 0,
				Step:            step,
				WithMCP:         op.withMCP,
				MCPUsed:         prevTurnMCP || stepUsedMCP,
				SubagentUsed:    prevTurnSubagent || stepUsedSubagent,
			}, mcpTools)
		}

		tools := toolSel.Tools

		stepMessages := messages
		if len(tools) == 0 && !hasPriorHistory && len(stepMessages) > 0 && stepMessages[0].Role == llm.RoleSystem && subagentRole == "" {
			minimalSys := "You are vask, a helpful coding assistant. Reply concisely and naturally."
			if strings.TrimSpace(agentsRes.Instructions) != "" {
				minimalSys += "\n\n" + strings.TrimSpace(agentsRes.Instructions)
			}
			stepMessages = append([]llm.Message(nil), messages...)
			stepMessages[0] = llm.TextMessage(llm.RoleSystem, minimalSys)
		}

		waitStatus := "Waiting for model..."
		if modelName != "" {
			waitStatus = fmt.Sprintf("Waiting for %s...", modelName)
		}
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "step.started",
			Payload: map[string]any{
				"step":          step + 1,
				"provider":      providerName,
				"model":         modelName,
				"status":        waitStatus,
				"toolCount":     len(tools),
				"withMcp":       toolSel.IncludedMCP,
				"withSubagents": toolSel.IncludedSubagents,
			},
		})

		var stepText strings.Builder
		var parts []llm.Part
		var toolCalls []llm.ToolCall
		var stopReason string
		var streamErr error
		var callErr error
		deferTextDelta := providerName == string(llm.ProviderOpenAICompat) && len(tools) > 0
		var textDeltaFlushed bool
		var pendingTextDeltas strings.Builder

		emitTextDelta := func(delta string) {
			if delta == "" {
				return
			}
			if a.daemon.redactor != nil {
				delta = a.daemon.redactor.Redact(delta)
			}
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "assistant.delta",
				Payload: map[string]any{
					"channel": "text",
					"delta":   delta,
				},
			})
		}

		shouldRetryErr := func(err error, attemptStart time.Time) bool {
			var pErr *llm.ProviderError
			if !errors.As(err, &pErr) || !pErr.Retryable {
				return false
			}
			if time.Since(attemptStart) > 10*time.Second || errors.Is(err, context.DeadlineExceeded) {
				return false
			}
			lower := strings.ToLower(err.Error())
			if strings.Contains(lower, "timeout") || strings.Contains(lower, "exceeded maximum duration") {
				return false
			}
			return true
		}

		for attempt := 0; attempt <= maxLLMRetries; attempt++ {
			if attempt > 0 {
				backoff := time.Duration(250*(1<<(attempt-1))) * time.Millisecond
				timer := time.NewTimer(backoff)
				select {
				case <-turnCtx.Done():
					timer.Stop()
					failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
					return
				case <-timer.C:
				}
			}

			attemptStart := time.Now()
			stepText.Reset()
			parts = nil
			toolCalls = nil
			stopReason = ""
			streamErr = nil
			callErr = nil
			textDeltaFlushed = !deferTextDelta
			pendingTextDeltas.Reset()

			// Re-resolve credentials lazily before each LLM call so lock/unlock changes apply immediately.
			var stepTemp *float64
			if providerName == string(llm.ProviderOpenAICompat) && len(tools) > 0 {
				t := 0.1
				stepTemp = &t
			}
			_, _, chunkCh, err := a.daemon.router.StreamTurnWithOverrides(turnCtx, sess.ProviderProfile, op.modelOverride, llm.TurnRequest{
				Model:       sess.Model,
				Messages:    stepMessages,
				Tools:       tools,
				Temperature: stepTemp,
			}, overrides)
			if err != nil {
				if turnCtx.Err() != nil {
					failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
					return
				}
				if attempt < maxLLMRetries && shouldRetryErr(err, attemptStart) {
					callErr = err
					continue
				}
				code := ipc.CodeProviderFailed
				retryable := false
				if errors.Is(err, vault.ErrVaultLocked) {
					code = ipc.CodeVaultLocked
				}
				var pErr *llm.ProviderError
				if errors.As(err, &pErr) {
					retryable = pErr.Retryable
				}
				failTurn(code, err.Error(), retryable, "failed")
				return
			}

			emittedAny := false
			sawDone := false
			appendTextPart := func(kind llm.PartKind, delta, sig string) {
				if len(parts) > 0 && parts[len(parts)-1].Kind == kind && (sig == "" || parts[len(parts)-1].ThoughtSignature == sig) {
					parts[len(parts)-1].Text += delta
					return
				}
				if len(parts) > 0 && parts[len(parts)-1].Kind == kind && parts[len(parts)-1].ThoughtSignature == "" && sig != "" {
					parts[len(parts)-1].Text += delta
					parts[len(parts)-1].ThoughtSignature = sig
					return
				}
				parts = append(parts, llm.Part{
					Kind:             kind,
					Text:             delta,
					ThoughtSignature: sig,
				})
			}

			for chunk := range chunkCh {
				switch chunk.Type {
				case llm.ChunkTextDelta:
					emittedAny = true
					stepText.WriteString(chunk.Delta)
					appendTextPart(llm.PartText, chunk.Delta, chunk.ThoughtSignature)
					if chunk.Delta != "" {
						if textDeltaFlushed {
							emitTextDelta(chunk.Delta)
						} else {
							pendingTextDeltas.WriteString(chunk.Delta)
							if trimmed := strings.TrimSpace(pendingTextDeltas.String()); trimmed != "" && !strings.HasPrefix(trimmed, "{") {
								textDeltaFlushed = true
								emitTextDelta(pendingTextDeltas.String())
								pendingTextDeltas.Reset()
							}
						}
					}
				case llm.ChunkReasoningDelta:
					emittedAny = true
					appendTextPart(llm.PartReasoning, chunk.Delta, chunk.ThoughtSignature)
					if chunk.Delta != "" {
						delta := chunk.Delta
						if a.daemon.redactor != nil {
							delta = a.daemon.redactor.Redact(delta)
						}
						_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
							SessionID: a.sessionID,
							TurnID:    op.turnID,
							OpID:      op.opID,
							Type:      "assistant.delta",
							Payload: map[string]any{
								"channel": "reasoning",
								"delta":   delta,
							},
						})
					}
				case llm.ChunkToolCall:
					emittedAny = true
					if !textDeltaFlushed {
						textDeltaFlushed = true
						if pendingTextDeltas.Len() > 0 {
							emitTextDelta(pendingTextDeltas.String())
							pendingTextDeltas.Reset()
						}
					}
					if chunk.ToolCall != nil {
						tc := *chunk.ToolCall
						if tc.ID == "" {
							tc.ID = store.NewID("call")
						}
						if tc.ThoughtSignature == "" && chunk.ThoughtSignature != "" {
							tc.ThoughtSignature = chunk.ThoughtSignature
						}
						toolCalls = append(toolCalls, tc)
						parts = append(parts, llm.Part{
							Kind:             llm.PartToolCall,
							ToolCall:         &tc,
							ThoughtSignature: tc.ThoughtSignature,
						})
					}
				case llm.ChunkUsage:
					if chunk.Usage != nil {
						_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
							SessionID: a.sessionID,
							TurnID:    op.turnID,
							OpID:      op.opID,
							Type:      "turn.usage",
							Payload: map[string]any{
								"inputTokens":  chunk.Usage.InputTokens,
								"outputTokens": chunk.Usage.OutputTokens,
								"cachedTokens": chunk.Usage.CachedTokens,
								"provider":     providerName,
								"model":        modelName,
							},
						})
					}
				case llm.ChunkDone:
					sawDone = true
					stopReason = chunk.StopReason
				case llm.ChunkError:
					streamErr = chunk.Err
				}
			}

			if turnCtx.Err() != nil {
				failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
				return
			}
			if streamErr == nil && !sawDone {
				streamErr = &llm.ProviderError{
					Provider:  llm.ProviderKind(providerName),
					Retryable: !emittedAny,
					Message:   "provider stream ended unexpectedly without completion",
				}
			}
			if streamErr != nil && !emittedAny && attempt < maxLLMRetries && shouldRetryErr(streamErr, attemptStart) {
				continue
			}
			break
		}

		if callErr != nil {
			failTurn(ipc.CodeProviderFailed, callErr.Error(), true, "failed")
			return
		}
		if streamErr != nil {
			retryable := false
			var pErr *llm.ProviderError
			if errors.As(streamErr, &pErr) {
				retryable = pErr.Retryable
			}
			failTurn(ipc.CodeProviderFailed, streamErr.Error(), retryable, "failed")
			return
		}

		if op.replyOnly && len(toolCalls) > 0 {
			failTurn(ipc.CodeProviderFailed, "model returned a tool call in a reply-only turn", false, "failed")
			return
		}
		finalText = stepText.String()
		if len(toolCalls) == 0 && providerName == string(llm.ProviderOpenAICompat) && len(tools) > 0 {
			if recoveredTC, ok := RecoverOpenAICompatFallbackToolCall(finalText, tools, toolSel.ActiveMCPTools, subagentRole); ok {
				toolCalls = []llm.ToolCall{recoveredTC}
				var keptParts []llm.Part
				for _, p := range parts {
					if p.Kind == llm.PartReasoning {
						keptParts = append(keptParts, p)
					}
				}
				keptParts = append(keptParts, llm.Part{
					Kind:     llm.PartToolCall,
					ToolCall: &recoveredTC,
				})
				parts = keptParts
				finalText = ""
				pendingTextDeltas.Reset()
				textDeltaFlushed = true
			}
		}
		if !textDeltaFlushed && pendingTextDeltas.Len() > 0 {
			emitTextDelta(pendingTextDeltas.String())
			pendingTextDeltas.Reset()
			textDeltaFlushed = true
		}

		var ambigErrors map[string]string
		if len(toolCalls) > 0 {
			ambigErrors = make(map[string]string)
			for i := range toolCalls {
				resolved, _, ambigErr := ResolveTurnToolCall(toolCalls[i].Name, tools, toolSel.ActiveMCPTools, subagentRole)
				if ambigErr != "" {
					ambigErrors[toolCalls[i].ID] = ambigErr
					continue
				}
				toolCalls[i].Name = resolved
				for j := range parts {
					if parts[j].Kind == llm.PartToolCall && parts[j].ToolCall != nil && parts[j].ToolCall.ID == toolCalls[i].ID {
						parts[j].ToolCall.Name = resolved
					}
				}
			}
		}

		if len(toolCalls) == 0 && strings.TrimSpace(finalText) == "" {
			failTurn(ipc.CodeProviderFailed, fmt.Sprintf("model %q (%s) returned an empty response with no text or tool calls", modelName, providerName), true, "failed")
			return
		}
		for i := range parts {
			if parts[i].ToolCall != nil && !json.Valid(parts[i].ToolCall.Arguments) {
				wrapped, _ := json.Marshal(map[string]any{"_invalidJson": string(parts[i].ToolCall.Arguments)})
				parts[i].ToolCall.Arguments = wrapped
			}
		}
		if a.daemon.redactor != nil {
			finalText = a.daemon.redactor.Redact(finalText)
			for i := range parts {
				if parts[i].Text != "" {
					parts[i].Text = a.daemon.redactor.Redact(parts[i].Text)
				}
				if parts[i].ToolCall != nil && len(parts[i].ToolCall.Arguments) > 0 {
					parts[i].ToolCall.Arguments = a.daemon.redactor.RedactJSON(parts[i].ToolCall.Arguments)
				}
			}
		}

		if _, err := a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "assistant.message",
			Payload: map[string]any{
				"text":       finalText,
				"stopReason": stopReason,
				"parts":      parts,
			},
		}); err != nil {
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "assistant.message",
				Payload: map[string]any{
					"text":       finalText,
					"stopReason": stopReason,
				},
			})
		}

		messages = append(messages, llm.Message{
			Role:  llm.RoleAssistant,
			Parts: parts,
		})

		if len(toolCalls) == 0 {
			doneMs := time.Now().UnixMilli()
			_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, "completed", nil, &doneMs, nil, nil)
			a.finishTurn(op, "turn.completed", "turn_completed", map[string]any{
				"durationMs": time.Since(turnStart).Milliseconds(),
				"finalText":  finalText,
			})
			a.daemon.notifySubagentFinished(context.Background(), a.sessionID, "completed", finalText)
			a.daemon.notifyScheduleSessionStatus(context.Background(), a.sessionID, "completed")
			return
		}

		for i := range toolCalls {
			if strings.HasPrefix(toolCalls[i].Name, "mcp__") {
				stepUsedMCP = true
			} else if toolCalls[i].Name == "agent_spawn" || toolCalls[i].Name == "agent_status" || toolCalls[i].Name == "agent_cancel" {
				stepUsedSubagent = true
			}
		}

		classified := make([]classifiedToolCall, len(toolCalls))
		anyDoomBlocked := false
		for i, tc := range toolCalls {
			classified[i] = a.classifyToolCall(sess, tc, effectiveMode, subagentRole, toolSel.ActiveMCPTools, ambigErrors[tc.ID])
			if blocked, _ := loopGuard.check(classified[i]); blocked {
				anyDoomBlocked = true
			}
		}

		if !anyDoomBlocked && canParallelizeReadOnlyBatch(classified, sess.ApprovalPolicy) {
			resMsgs, outcomes, cancelled := a.executeParallelReadOnlyBatch(turnCtx, sess, op, &runner, classified, subagentRole, wsCfg.Hooks.PostPatch)
			if cancelled {
				failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
				return
			}
			for i, c := range classified {
				loopGuard.record(c, outcomes[i])
			}
			loopGuard.consecutiveBlocked = 0
			messages = append(messages, resMsgs...)
			continue
		}

		stepHadBlocked := false
		for _, c := range classified {
			if turnCtx.Err() != nil {
				failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
				return
			}
			if blocked, reason := loopGuard.check(c); blocked {
				stepHadBlocked = true
				loopGuard.consecutiveBlocked++
				resMsg := a.emitBlockedDuplicateTool(op, c, reason)
				messages = append(messages, resMsg)
				if loopGuard.consecutiveBlocked >= 4 {
					failTurn(ipc.CodeInternalError, "stopped turn after repeated identical tool calls without strategy change", false, "failed")
					return
				}
				continue
			}
			resMsg, ok, cancelled := a.handleClassifiedToolCall(turnCtx, sess, op, &runner, c, subagentRole, wsCfg.Hooks.PostPatch)
			if cancelled {
				failTurn(ipc.CodeExecCancelled, "turn cancelled", true, "cancelled")
				return
			}
			loopGuard.record(c, ok)
			messages = append(messages, resMsg)
		}
		if !stepHadBlocked {
			loopGuard.consecutiveBlocked = 0
		}
	}

	failTurn(ipc.CodeInternalError, "exceeded maximum tool steps per turn", false, "failed")
}

type classifiedToolCall struct {
	tc        llm.ToolCall
	cls       ToolClassification
	isMCPTool bool
	safeArgs  json.RawMessage
}

type parallelToolOutcome struct {
	outputJSON json.RawMessage
	exitCode   *int
	ok         bool
	summary    string
	durationMs int64
	cancelled  bool
}

func canParallelizeReadOnlyBatch(calls []classifiedToolCall, approvalPolicy string) bool {
	if len(calls) <= 1 {
		return false
	}
	for _, c := range calls {
		if c.cls.InvalidReason != "" || c.cls.Tier != TierReadOnly {
			return false
		}
		if NeedsApproval(c.cls.Tier, approvalPolicy, false) {
			return false
		}
		// Keep subagent spawn/cancel sequential to avoid interleaved parent orchestration events.
		if c.tc.Name == "agent_spawn" || c.tc.Name == "agent_cancel" {
			return false
		}
	}
	return true
}

func (a *sessionActor) executeParallelReadOnlyBatch(
	turnCtx context.Context,
	sess *store.Session,
	op queuedOp,
	runnerPtr **ipc.RunnerClient,
	calls []classifiedToolCall,
	subagentRole string,
	postPatchHooks []config.PostPatchHook,
) ([]llm.Message, []bool, bool) {
	if turnCtx.Err() != nil {
		return nil, nil, true
	}

	for _, c := range calls {
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "tool.proposed",
			Payload: map[string]any{
				"callId": c.tc.ID,
				"tool":   c.tc.Name,
				"tier":   c.cls.Tier,
				"args":   c.safeArgs,
			},
		})
	}
	for _, c := range calls {
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "tool.started",
			Payload: map[string]any{
				"callId":         c.tc.ID,
				"tool":           c.tc.Name,
				"sandboxProfile": c.cls.SandboxProfile,
			},
		})
	}

	var runnerMu sync.Mutex
	getRunner := func() *ipc.RunnerClient {
		runnerMu.Lock()
		defer runnerMu.Unlock()
		return *runnerPtr
	}
	restartRunner := func(failed *ipc.RunnerClient) (*ipc.RunnerClient, bool) {
		runnerMu.Lock()
		defer runnerMu.Unlock()
		if turnCtx.Err() != nil {
			return *runnerPtr, false
		}
		if *runnerPtr != failed && *runnerPtr != nil {
			return *runnerPtr, true
		}
		a.daemon.runners.Invalidate(sess.WorkspaceRoot, failed)
		newRunner, _, _, rerr := a.daemon.runners.Acquire(turnCtx, sess.WorkspaceRoot)
		if rerr != nil {
			return *runnerPtr, false
		}
		*runnerPtr = newRunner
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "runner.restarted",
			Payload: map[string]any{
				"workspaceRoot": sess.WorkspaceRoot,
			},
		})
		return newRunner, true
	}

	outcomes := make([]parallelToolOutcome, len(calls))
	sem := make(chan struct{}, maxParallelReadOnlyTools)
	var wg sync.WaitGroup

	for i, c := range calls {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-turnCtx.Done():
				outcomes[i] = parallelToolOutcome{cancelled: true}
				return
			}
			if turnCtx.Err() != nil {
				outcomes[i] = parallelToolOutcome{cancelled: true}
				return
			}
			out, exitCode, ok, summary, durMs, cancelled := a.executeToolCallAction(
				turnCtx, sess, op, getRunner, restartRunner, c, subagentRole, postPatchHooks,
			)
			outcomes[i] = parallelToolOutcome{
				outputJSON: out,
				exitCode:   exitCode,
				ok:         ok,
				summary:    summary,
				durationMs: durMs,
				cancelled:  cancelled,
			}
		}()
	}
	wg.Wait()

	if turnCtx.Err() != nil {
		return nil, nil, true
	}
	for _, out := range outcomes {
		if out.cancelled {
			return nil, nil, true
		}
	}

	msgs := make([]llm.Message, 0, len(calls))
	oks := make([]bool, len(calls))
	for i, c := range calls {
		out := outcomes[i]
		oks[i] = out.ok
		outputJSON := out.outputJSON
		if a.daemon.redactor != nil && len(outputJSON) > 0 {
			outputJSON = a.daemon.redactor.RedactJSON(outputJSON)
		}
		completedPayload := map[string]any{
			"callId":     c.tc.ID,
			"tool":       c.tc.Name,
			"ok":         out.ok,
			"durationMs": out.durationMs,
			"summary":    out.summary,
			"output":     json.RawMessage(outputJSON),
		}
		if out.exitCode != nil {
			completedPayload["exitCode"] = *out.exitCode
		}
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "tool.completed",
			Payload:   completedPayload,
		})
		msgs = append(msgs, toolResultMessage(c.tc, outputJSON, !out.ok))
	}
	return msgs, oks, false
}

func (a *sessionActor) classifyToolCall(
	sess *store.Session,
	tc llm.ToolCall,
	mode string,
	subagentRole string,
	activeMCPTools []mcpclient.DiscoveredTool,
	ambiguousErr string,
) classifiedToolCall {
	var cls ToolClassification
	isMCPTool := false
	if ambiguousErr != "" {
		cls = ToolClassification{
			Tier:          TierElevated,
			Summary:       "Ambiguous MCP tool: " + tc.Name,
			InvalidReason: ambiguousErr,
		}
	} else {
		if !strings.HasPrefix(tc.Name, "mcp__") && subagentRole == "" && len(activeMCPTools) > 0 {
			if resolved, _, ambig := ResolveTurnToolCall(tc.Name, nil, activeMCPTools, subagentRole); ambig != "" {
				cls = ToolClassification{
					Tier:          TierElevated,
					Summary:       "Ambiguous MCP tool: " + tc.Name,
					InvalidReason: ambig,
				}
			} else {
				tc.Name = resolved
			}
		}
		if cls.InvalidReason == "" {
			if strings.HasPrefix(tc.Name, "mcp__") && a.daemon.mcp != nil && subagentRole == "" {
				mcpWS := sess.WorkspaceRoot
				if sess.UserConfigOnly {
					mcpWS = ""
				}
				if mcpTool, found := a.daemon.mcp.LookupTool(mcpWS, tc.Name); found {
					tc.Arguments = normalizeToolCallArgsWithSchema(tc.Arguments, mcpTool.InputSchema)
					cls = ClassifyMCPToolCall(mcpTool, tc.Arguments)
					isMCPTool = true
				} else {
					tc.Arguments = normalizeToolCallArgsForTool(tc.Name, tc.Arguments)
					cls = ClassifyToolCallForMode(mode, subagentRole, tc.Name, tc.Arguments, a.daemon.allowDegradedSandbox)
				}
			} else {
				tc.Arguments = normalizeToolCallArgsForTool(tc.Name, tc.Arguments)
				cls = ClassifyToolCallForMode(mode, subagentRole, tc.Name, tc.Arguments, a.daemon.allowDegradedSandbox)
			}
		}
	}
	if cls.InvalidReason == "" && config.IsReadOnlyMode(mode) && !isReadOnlyModeTool(tc.Name) {
		cls.Tier = TierElevated
		cls.InvalidReason = fmt.Sprintf("mode %q is strictly read-only and cannot invoke %s", mode, tc.Name)
	}

	safeArgs := tc.Arguments
	if !json.Valid(safeArgs) {
		safeArgs, _ = json.Marshal(map[string]any{"_invalidJson": string(tc.Arguments)})
	}
	if a.daemon.redactor != nil {
		safeArgs = a.daemon.redactor.RedactJSON(safeArgs)
	}
	return classifiedToolCall{
		tc:        tc,
		cls:       cls,
		isMCPTool: isMCPTool,
		safeArgs:  safeArgs,
	}
}

func (a *sessionActor) handleClassifiedToolCall(
	turnCtx context.Context,
	sess *store.Session,
	op queuedOp,
	runnerPtr **ipc.RunnerClient,
	c classifiedToolCall,
	subagentRole string,
	postPatchHooks []config.PostPatchHook,
) (llm.Message, bool, bool) {
	tc := c.tc
	cls := c.cls
	safeArgs := c.safeArgs

	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "tool.proposed",
		Payload: map[string]any{
			"callId": tc.ID,
			"tool":   tc.Name,
			"tier":   cls.Tier,
			"args":   safeArgs,
		},
	})

	if cls.InvalidReason != "" {
		errJSON, _ := json.Marshal(map[string]any{"error": cls.InvalidReason})
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "tool.completed",
			Payload: map[string]any{
				"callId":     tc.ID,
				"tool":       tc.Name,
				"ok":         false,
				"durationMs": 0,
				"summary":    cls.InvalidReason,
				"output":     json.RawMessage(errJSON),
			},
		})
		return toolResultMessage(tc, errJSON, true), false, false
	}

	hasGrant := false
	if cls.Tier == TierWorkspaceWrite {
		hasGrant, _ = a.daemon.store.HasSessionAllowGrant(turnCtx, a.sessionID, tc.Name)
	}

	if NeedsApproval(cls.Tier, sess.ApprovalPolicy, hasGrant) {
		approvalID := store.NewID("apr")
		waitCh := make(chan approvalResolution, 1)

		a.mu.Lock()
		a.pendingApprovals[approvalID] = waitCh
		a.mu.Unlock()

		redSummary := cls.Summary
		var redCommand *string
		var redPaths []string
		if a.daemon.redactor != nil {
			redSummary = a.daemon.redactor.Redact(redSummary)
			if cls.Command != nil {
				cmdStr := a.daemon.redactor.Redact(*cls.Command)
				redCommand = &cmdStr
			}
			for _, p := range cls.Paths {
				redPaths = append(redPaths, a.daemon.redactor.Redact(p))
			}
		} else {
			redCommand = cls.Command
			redPaths = cls.Paths
		}

		apRecord := store.Approval{
			ApprovalID: approvalID,
			SessionID:  a.sessionID,
			TurnID:     op.turnID,
			CallID:     tc.ID,
			ToolName:   tc.Name,
			Tier:       cls.Tier,
			Summary:    redSummary,
			Command:    redCommand,
			Paths:      redPaths,
			Args:       safeArgs,
		}
		_ = a.daemon.store.CreateApproval(context.Background(), apRecord)

		awaitStatus := "awaiting_approval"
		a.mu.Lock()
		a.awaitingApproval = true
		a.mu.Unlock()
		_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, awaitStatus, nil, nil, nil, nil)
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID:    a.sessionID,
			TurnID:       op.turnID,
			OpID:         op.opID,
			Type:         "session.state_changed",
			UpdateStatus: &awaitStatus,
			Payload: map[string]any{
				"from":   "running",
				"to":     "awaiting_approval",
				"reason": "approval_required",
			},
		})
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "approval.requested",
			Payload: map[string]any{
				"approvalId": approvalID,
				"callId":     tc.ID,
				"tier":       cls.Tier,
				"summary":    redSummary,
				"command":    redCommand,
				"paths":      redPaths,
			},
		})
		a.daemon.notifySubagentApprovalNeeded(context.Background(), a.sessionID, apRecord)
		a.daemon.notifyScheduleSessionStatus(context.Background(), a.sessionID, "awaiting_approval")

		var res approvalResolution
		select {
		case res = <-waitCh:
		case <-turnCtx.Done():
			a.mu.Lock()
			delete(a.pendingApprovals, approvalID)
			a.mu.Unlock()
			cancelled, _ := a.daemon.store.CancelPendingApprovalsForTurn(context.Background(), op.turnID, "cancelled", "turn cancelled")
			for _, cap := range cancelled {
				_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
					SessionID: a.sessionID,
					TurnID:    op.turnID,
					OpID:      op.opID,
					Type:      "approval.resolved",
					Payload: map[string]any{
						"approvalId": cap.ApprovalID,
						"decision":   cap.Decision,
						"resolvedBy": "daemon",
					},
				})
			}
			return llm.Message{}, false, true
		}

		a.mu.Lock()
		a.awaitingApproval = false
		a.mu.Unlock()
		runStatus := "running"
		_ = a.daemon.store.UpdateTurnStatus(context.Background(), op.turnID, runStatus, nil, nil, nil, nil)
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID:    a.sessionID,
			TurnID:       op.turnID,
			OpID:         op.opID,
			Type:         "session.state_changed",
			UpdateStatus: &runStatus,
			Payload: map[string]any{
				"from":   "awaiting_approval",
				"to":     "running",
				"reason": "approval_resolved",
			},
		})

		if res.Decision == "deny" {
			errJSON, _ := json.Marshal(map[string]any{"error": "approval denied by user", "note": res.Note})
			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "tool.completed",
				Payload: map[string]any{
					"callId":     tc.ID,
					"tool":       tc.Name,
					"ok":         false,
					"durationMs": 0,
					"summary":    "denied by user",
					"output":     json.RawMessage(errJSON),
				},
			})
			return toolResultMessage(tc, errJSON, true), false, false
		}
	}

	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "tool.started",
		Payload: map[string]any{
			"callId":         tc.ID,
			"tool":           tc.Name,
			"sandboxProfile": cls.SandboxProfile,
		},
	})

	getRunner := func() *ipc.RunnerClient { return *runnerPtr }
	restartRunner := func(failed *ipc.RunnerClient) (*ipc.RunnerClient, bool) {
		a.daemon.runners.Invalidate(sess.WorkspaceRoot, failed)
		newRunner, _, _, rerr := a.daemon.runners.Acquire(turnCtx, sess.WorkspaceRoot)
		if rerr != nil {
			return *runnerPtr, false
		}
		*runnerPtr = newRunner
		_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
			SessionID: a.sessionID,
			TurnID:    op.turnID,
			OpID:      op.opID,
			Type:      "runner.restarted",
			Payload: map[string]any{
				"workspaceRoot": sess.WorkspaceRoot,
			},
		})
		return newRunner, true
	}

	outputJSON, exitCode, ok, summary, durMs, cancelled := a.executeToolCallAction(
		turnCtx, sess, op, getRunner, restartRunner, c, subagentRole, postPatchHooks,
	)
	if cancelled {
		return llm.Message{}, false, true
	}

	if a.daemon.redactor != nil && len(outputJSON) > 0 {
		outputJSON = a.daemon.redactor.RedactJSON(outputJSON)
	}
	completedPayload := map[string]any{
		"callId":     tc.ID,
		"tool":       tc.Name,
		"ok":         ok,
		"durationMs": durMs,
		"summary":    summary,
		"output":     json.RawMessage(outputJSON),
	}
	if exitCode != nil {
		completedPayload["exitCode"] = *exitCode
	}
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "tool.completed",
		Payload:   completedPayload,
	})

	return toolResultMessage(tc, outputJSON, !ok), ok, false
}

func (a *sessionActor) executeToolCallAction(
	turnCtx context.Context,
	sess *store.Session,
	op queuedOp,
	getRunner func() *ipc.RunnerClient,
	restartRunner func(failed *ipc.RunnerClient) (*ipc.RunnerClient, bool),
	c classifiedToolCall,
	subagentRole string,
	postPatchHooks []config.PostPatchHook,
) (outputJSON json.RawMessage, exitCode *int, ok bool, summary string, durationMs int64, cancelled bool) {
	tc := c.tc
	start := time.Now()
	if c.isMCPTool {
		mcpWS := sess.WorkspaceRoot
		if sess.UserConfigOnly {
			mcpWS = ""
		}
		mcpRes := a.daemon.mcp.CallTool(turnCtx, mcpWS, tc.Name, tc.Arguments)
		return mcpRes.OutputJSON, nil, !mcpRes.IsError, mcpRes.Summary, time.Since(start).Milliseconds(), mcpRes.Cancelled
	}
	if tc.Name == "fs_rag_search" {
		var p struct {
			Query      string `json:"query"`
			PathPrefix string `json:"pathPrefix"`
			Limit      int    `json:"limit"`
		}
		if err := json.Unmarshal(tc.Arguments, &p); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, "invalid fs_rag_search args", time.Since(start).Milliseconds(), false
		}
		res, rpcErr := a.daemon.searchWorkspaceRAGWithRunner(turnCtx, getRunner(), ipc.WorkspaceRAGSearchParams{
			WorkspaceRoot: sess.WorkspaceRoot,
			Query:         p.Query,
			PathPrefix:    p.PathPrefix,
			Limit:         p.Limit,
		})
		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", time.Since(start).Milliseconds(), true
		}
		if rpcErr != nil {
			b, _ := json.Marshal(map[string]any{"error": rpcErr.Message})
			return b, nil, false, rpcErr.Message, time.Since(start).Milliseconds(), false
		}
		b, _ := json.Marshal(res)
		return b, nil, true, fmt.Sprintf("rag found %d hit(s)", len(res.Hits)), time.Since(start).Milliseconds(), false
	}
	if tc.Name == "agent_spawn" || tc.Name == "agent_status" || tc.Name == "agent_cancel" {
		switch tc.Name {
		case "agent_spawn":
			outputJSON, ok, summary, cancelled = a.daemon.spawnSubagentTool(turnCtx, sess, op.turnID, op.modelOverride, tc.Arguments)
		case "agent_status":
			outputJSON, ok, summary = a.daemon.subagentStatusTool(turnCtx, a.sessionID, tc.Arguments)
		case "agent_cancel":
			outputJSON, ok, summary = a.daemon.subagentCancelTool(turnCtx, a.sessionID, tc.Arguments)
		}
		return outputJSON, nil, ok, summary, time.Since(start).Milliseconds(), cancelled
	}

	curRunner := getRunner()
	var transportErr bool
	outputJSON, exitCode, ok, summary, cancelled, transportErr = a.executeRunnerTool(turnCtx, sess, op, curRunner, tc, subagentRole, postPatchHooks)
	if transportErr && !cancelled && turnCtx.Err() == nil {
		if newRunner, restarted := restartRunner(curRunner); restarted {
			outputJSON, exitCode, ok, summary, cancelled, _ = a.executeRunnerTool(turnCtx, sess, op, newRunner, tc, subagentRole, postPatchHooks)
		}
	}
	return outputJSON, exitCode, ok, summary, time.Since(start).Milliseconds(), cancelled
}

func isRunnerTransportErr(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *ipc.RPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

func (a *sessionActor) executeRunnerTool(
	turnCtx context.Context,
	sess *store.Session,
	op queuedOp,
	runner *ipc.RunnerClient,
	tc llm.ToolCall,
	subagentRole string,
	postPatchHooks []config.PostPatchHook,
) (outputJSON json.RawMessage, exitCode *int, ok bool, summary string, cancelled bool, transportErr bool) {
	tc.Arguments = normalizeToolCallArgsForTool(tc.Name, tc.Arguments)
	switch tc.Name {
	case "fs_list":
		var params ipc.FSListParams
		if trimmed := strings.TrimSpace(string(tc.Arguments)); trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(tc.Arguments, &params); err != nil {
				b, _ := json.Marshal(map[string]any{"error": err.Error()})
				return b, nil, false, "invalid fs_list args", false, false
			}
		}
		params.Path = strings.TrimSpace(params.Path)
		if params.Path == "" {
			params.Path = "."
		}
		if params.Depth != nil && *params.Depth <= 0 {
			params.Depth = nil
		}
		if params.MaxEntries != nil && *params.MaxEntries <= 0 {
			params.MaxEntries = nil
		}
		callCtx, cancel := context.WithTimeout(turnCtx, 15*time.Second)
		res, err := runner.FSList(callCtx, params)
		cancel()
		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", true, false
		}
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, err.Error(), false, isRunnerTransportErr(err)
		}
		b := formatFSListToolOutput(res)
		return b, nil, true, fmt.Sprintf("listed %s (%d entries)", res.Path, len(res.Entries)), false, false

	case "fs_read":
		var params ipc.FSReadParams
		if err := json.Unmarshal(tc.Arguments, &params); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, "invalid fs_read args", false, false
		}
		params.Path = strings.TrimSpace(params.Path)
		callCtx, cancel := context.WithTimeout(turnCtx, 15*time.Second)
		res, err := runner.FSRead(callCtx, params)
		cancel()
		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", true, false
		}
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, err.Error(), false, isRunnerTransportErr(err)
		}
		b, _ := json.Marshal(res)
		return b, nil, true, fmt.Sprintf("read %s (%d lines)", res.Path, res.TotalLines), false, false

	case "fs_search":
		var params ipc.FSSearchParams
		if err := json.Unmarshal(tc.Arguments, &params); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, "invalid fs_search args", false, false
		}
		if params.Mode == "" {
			params.Mode = "regex"
		}
		if params.MaxResults <= 0 {
			params.MaxResults = 100
		}
		callCtx, cancel := context.WithTimeout(turnCtx, 15*time.Second)
		res, err := runner.FSSearch(callCtx, params)
		cancel()
		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", true, false
		}
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, err.Error(), false, isRunnerTransportErr(err)
		}
		b, _ := json.Marshal(res)
		return b, nil, true, fmt.Sprintf("found %d matches", len(res.Matches)), false, false

	case "fs_patch":
		var args fsPatchArgs
		if err := json.Unmarshal(tc.Arguments, &args); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, "invalid fs_patch args", false, false
		}

		var beforeByPath map[string]runnerFileState
		var orderedPaths []string
		if !args.DryRun {
			beforeByPath = make(map[string]runnerFileState)
			snapCtx, snapCancel := context.WithTimeout(turnCtx, 15*time.Second)
			for _, opItem := range args.Operations {
				candidates := []string{opItem.Path}
				if opItem.Op == "rename" && opItem.NewPath != nil && *opItem.NewPath != "" {
					candidates = append(candidates, *opItem.NewPath)
				}
				for _, rawP := range candidates {
					norm := path.Clean(filepath.ToSlash(strings.TrimSpace(rawP)))
					if norm == "" || norm == "." {
						continue
					}
					if _, seen := beforeByPath[norm]; seen {
						continue
					}
					st, rerr := readFileViaRunner(snapCtx, runner, rawP)
					if rerr != nil {
						if isRunnerTransportErr(rerr) {
							snapCancel()
							if turnCtx.Err() != nil {
								return nil, nil, false, "cancelled", true, false
							}
							b, _ := json.Marshal(map[string]any{"error": rerr.Error()})
							return b, nil, false, rerr.Error(), false, true
						}
						continue
					}
					beforeByPath[norm] = st
					orderedPaths = append(orderedPaths, norm)
				}
			}
			snapCancel()
		}

		callCtx, cancel := context.WithTimeout(turnCtx, 30*time.Second)
		res, err := runner.FSPatch(callCtx, ipc.FSPatchParams{
			CallID:     tc.ID,
			DryRun:     args.DryRun,
			Operations: args.Operations,
		})
		cancel()
		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", true, false
		}
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, err.Error(), false, isRunnerTransportErr(err)
		}

		if !args.DryRun && res != nil && res.Applied {
			afterByPath := make(map[string]*string, len(res.Files))
			for _, f := range res.Files {
				norm := path.Clean(filepath.ToSlash(strings.TrimSpace(f.Path)))
				afterByPath[norm] = f.NewSHA256
				if _, seen := beforeByPath[norm]; !seen {
					orderedPaths = append(orderedPaths, norm)
				}
			}
			for _, opItem := range args.Operations {
				if opItem.Op == "rename" && opItem.NewPath != nil {
					src := path.Clean(filepath.ToSlash(strings.TrimSpace(opItem.Path)))
					dst := path.Clean(filepath.ToSlash(strings.TrimSpace(*opItem.NewPath)))
					if src != dst {
						if _, ok := afterByPath[src]; !ok {
							afterByPath[src] = nil
						}
					}
				}
			}
			for _, p := range orderedPaths {
				before := beforeByPath[p]
				afterSHA, hasAfter := afterByPath[p]
				if !hasAfter {
					continue
				}
				var beforeSHA, beforeContent *string
				if before.Exists {
					s := before.SHA256
					c := before.Content
					beforeSHA = &s
					beforeContent = &c
				}
				afterExisted := afterSHA != nil
				_ = a.daemon.store.RecordTurnFileSnapshot(context.Background(), store.TurnFileSnapshot{
					SessionID:     a.sessionID,
					TurnID:        op.turnID,
					SeqOrder:      a.snapSeq.Add(1),
					Path:          p,
					ExistedBefore: before.Exists,
					BeforeSHA256:  beforeSHA,
					BeforeContent: beforeContent,
					AfterExisted:  afterExisted,
					AfterSHA256:   afterSHA,
				})
			}
		}

		var hookResults []postPatchHookResult
		if !args.DryRun && res != nil && res.Applied && !sess.UserConfigOnly && len(postPatchHooks) > 0 {
			hookResults = a.runPostPatchHooks(turnCtx, op, runner, tc.ID, postPatchHooks, res.Files)
		}

		var b []byte
		if len(hookResults) > 0 {
			files := res.Files
			if files == nil {
				files = []ipc.FSPatchFileResult{}
			}
			b, _ = json.Marshal(struct {
				Applied bool                    `json:"applied"`
				Files   []ipc.FSPatchFileResult `json:"files"`
				Hooks   []postPatchHookResult   `json:"hooks"`
			}{
				Applied: res.Applied,
				Files:   files,
				Hooks:   hookResults,
			})
		} else {
			b, _ = json.Marshal(res)
		}
		return b, nil, true, fmt.Sprintf("patched %d file(s)", len(res.Files)), false, false

	case "exec_run":
		var args execRunArgs
		if err := json.Unmarshal(tc.Arguments, &args); err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, "invalid exec_run args", false, false
		}
		cwd := args.Cwd
		if cwd == "" {
			cwd = "."
		}
		profile := args.SandboxProfile
		if profile == "" {
			if subagentRole == "explorer" {
				profile = "read_only"
			} else {
				profile = "workspace_write"
			}
		}
		netMode := args.NetworkMode
		if netMode == "" {
			netMode = "deny"
		}
		timeoutMs := args.TimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = 120000
		} else if timeoutMs > maxExecTimeoutMs {
			timeoutMs = maxExecTimeoutMs
		}
		maxOut := args.MaxOutputBytes
		if maxOut <= 0 {
			maxOut = maxToolOutput
		} else if maxOut > maxExecOutputLimit {
			maxOut = maxExecOutputLimit
		}

		var outMu sync.Mutex
		var stdoutBuf, stderrBuf bytes.Buffer

		callCtx, cancel := context.WithTimeout(turnCtx, time.Duration(timeoutMs+5000)*time.Millisecond)
		res, err := runner.ExecRun(callCtx, ipc.ExecRunParams{
			CallID:         tc.ID,
			Argv:           args.Argv,
			Cwd:            cwd,
			SandboxProfile: profile,
			NetworkMode:    netMode,
			AllowGitWrite:  args.AllowGitWrite,
			Env:            map[string]string{},
			TimeoutMs:      timeoutMs,
			MaxOutputBytes: maxOut,
		}, func(out ipc.ExecOutputParams) {
			chunkStr := out.Data
			if out.Encoding == "base64" {
				if decoded, derr := base64.StdEncoding.DecodeString(out.Data); derr == nil {
					chunkStr = string(decoded)
				}
			}
			if a.daemon.redactor != nil {
				chunkStr = a.daemon.redactor.Redact(chunkStr)
			}

			outMu.Lock()
			if out.Stream == "stderr" {
				if stderrBuf.Len() < maxToolOutput {
					stderrBuf.WriteString(chunkStr)
				}
			} else {
				if stdoutBuf.Len() < maxToolOutput {
					stdoutBuf.WriteString(chunkStr)
				}
			}
			outMu.Unlock()

			_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
				SessionID: a.sessionID,
				TurnID:    op.turnID,
				OpID:      op.opID,
				Type:      "tool.output_delta",
				Payload: map[string]any{
					"callId": tc.ID,
					"stream": out.Stream,
					"chunk":  chunkStr,
				},
			})
		})
		cancel()

		if turnCtx.Err() != nil {
			return nil, nil, false, "cancelled", true, false
		}
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return b, nil, false, err.Error(), false, isRunnerTransportErr(err)
		}

		outMu.Lock()
		stdoutStr := stdoutBuf.String()
		stderrStr := stderrBuf.String()
		outMu.Unlock()

		const maxExecHistoryOutputBytes = 6 * 1024
		stdoutStr, outTrunc := truncateHeadTail(stdoutStr, maxExecHistoryOutputBytes)
		stderrStr, errTrunc := truncateHeadTail(stderrStr, maxExecHistoryOutputBytes)

		execOK := res.ExitCode != nil && *res.ExitCode == 0 && !res.TimedOut && !res.Cancelled
		payload := map[string]any{
			"exitCode":        res.ExitCode,
			"signal":          res.Signal,
			"timedOut":        res.TimedOut,
			"cancelled":       res.Cancelled,
			"outputTruncated": res.OutputTruncated || outTrunc || errTrunc,
			"durationMs":      res.DurationMs,
			"stdout":          stdoutStr,
			"stderr":          stderrStr,
		}
		b, _ := json.Marshal(payload)
		sum := fmt.Sprintf("exit=%v", res.ExitCode)
		if res.ExitCode != nil {
			sum = fmt.Sprintf("exit %d", *res.ExitCode)
		}
		return b, res.ExitCode, execOK, sum, false, false

	default:
		b, _ := json.Marshal(map[string]any{"error": "unknown tool " + tc.Name})
		return b, nil, false, "unknown tool", false, false
	}
}

func previousTurnToolUsage(events []store.Event, currentTurnID string) (usedMCP, usedSubagent bool) {
	timeline := activeTimeline(events)
	comp := latestCompactionInTimeline(timeline)
	turns := extractTurnsFromTimeline(timeline)
	for i := len(turns) - 1; i >= 0; i-- {
		tr := turns[i]
		if tr.TurnID == currentTurnID || tr.EndSeq <= comp.ThroughSeq {
			continue
		}
		for _, ev := range tr.Events {
			switch ev.Type {
			case "tool.proposed", "tool.started", "tool.completed":
				var p struct {
					Tool string `json:"tool"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Tool != "" {
					if strings.HasPrefix(p.Tool, "mcp__") {
						usedMCP = true
					} else if p.Tool == "agent_spawn" || p.Tool == "agent_status" || p.Tool == "agent_cancel" {
						usedSubagent = true
					}
				}
			}
		}
		if usedMCP && usedSubagent {
			break
		}
	}
	return usedMCP, usedSubagent
}

func formatFSListToolOutput(res *ipc.FSListResult) json.RawMessage {
	if res == nil {
		return json.RawMessage(`{"path":".","entries":[],"files":[],"listing":"(empty directory)","truncated":false}`)
	}
	entries := res.Entries
	if entries == nil {
		entries = []ipc.FSListEntry{}
	}
	paths := make([]string, 0, len(entries))
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		p := e.Path
		if p == "" {
			p = e.Name
		}
		if e.Kind == "dir" {
			paths = append(paths, p+"/")
			lines = append(lines, p+"/ (dir)")
		} else {
			paths = append(paths, p)
			if e.Size != nil {
				lines = append(lines, fmt.Sprintf("%s (file, %d bytes)", p, *e.Size))
			} else {
				lines = append(lines, p+" (file)")
			}
		}
	}
	listing := "(empty directory)"
	if len(lines) > 0 {
		listing = strings.Join(lines, "\n")
	}
	b, _ := json.Marshal(struct {
		Path      string            `json:"path"`
		Entries   []ipc.FSListEntry `json:"entries"`
		Files     []string          `json:"files"`
		Listing   string            `json:"listing"`
		Truncated bool              `json:"truncated"`
	}{
		Path:      res.Path,
		Entries:   entries,
		Files:     paths,
		Listing:   listing,
		Truncated: res.Truncated,
	})
	return b
}

func toolResultMessage(tc llm.ToolCall, output json.RawMessage, isError bool) llm.Message {
	return llm.Message{
		Role: llm.RoleToolResult,
		Parts: []llm.Part{
			{
				Kind: llm.PartToolResult,
				ToolResult: &llm.ToolResult{
					CallID:  tc.ID,
					Name:    tc.Name,
					Content: output,
					IsError: isError,
				},
			},
		},
	}
}

type turnLoopGuard struct {
	totalCounts        map[string]int
	failedCounts       map[string]int
	consecutiveBlocked int
}

func newTurnLoopGuard() *turnLoopGuard {
	return &turnLoopGuard{
		totalCounts:  make(map[string]int),
		failedCounts: make(map[string]int),
	}
}

func (g *turnLoopGuard) signature(c classifiedToolCall) string {
	var compactBuf bytes.Buffer
	if len(c.safeArgs) > 0 && json.Compact(&compactBuf, c.safeArgs) == nil {
		return c.tc.Name + "|" + compactBuf.String()
	}
	return c.tc.Name + "|" + strings.TrimSpace(string(c.safeArgs))
}

func (g *turnLoopGuard) check(c classifiedToolCall) (bool, string) {
	sig := g.signature(c)
	if failed := g.failedCounts[sig]; failed >= 2 {
		return true, fmt.Sprintf(
			"Doom-loop guard: identical %s call failed %d times in this turn. "+
				"Change strategy—inspect nearby lines with fs_read, verify path/line numbers or arguments, "+
				"or explain what is blocking progress instead of repeating the same call.",
			c.tc.Name, failed,
		)
	}
	if total := g.totalCounts[sig]; total >= 3 {
		return true, fmt.Sprintf(
			"Doom-loop guard: identical %s call already executed %d times in this turn. "+
				"Use the results already obtained or try a different approach.",
			c.tc.Name, total,
		)
	}
	return false, ""
}

func (g *turnLoopGuard) record(c classifiedToolCall, ok bool) {
	sig := g.signature(c)
	g.totalCounts[sig]++
	if !ok {
		g.failedCounts[sig]++
	} else {
		delete(g.failedCounts, sig)
	}
}

func (a *sessionActor) emitBlockedDuplicateTool(op queuedOp, c classifiedToolCall, reason string) llm.Message {
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "tool.proposed",
		Payload: map[string]any{
			"callId": c.tc.ID,
			"tool":   c.tc.Name,
			"tier":   c.cls.Tier,
			"args":   c.safeArgs,
		},
	})
	errJSON, _ := json.Marshal(map[string]any{"error": reason})
	_, _ = a.emitEvent(context.Background(), store.AppendEventInput{
		SessionID: a.sessionID,
		TurnID:    op.turnID,
		OpID:      op.opID,
		Type:      "tool.completed",
		Payload: map[string]any{
			"callId":     c.tc.ID,
			"tool":       c.tc.Name,
			"ok":         false,
			"durationMs": 0,
			"summary":    "duplicate call blocked — change strategy",
			"output":     json.RawMessage(errJSON),
		},
	})
	return toolResultMessage(c.tc, errJSON, true)
}

// compactInTurnMessages trims bulky older tool results and assistant text in the middle
// of an active multi-step turn while preserving system/initial user prompts, recent steps
// (including thoughtSignatures), and every tool_call/tool_result pairing.
func compactInTurnMessages(messages []llm.Message, maxTokens int64) ([]llm.Message, bool) {
	if maxTokens <= 0 || len(messages) <= 8 {
		return messages, false
	}
	const keepTail = 6
	headProtect := 0
	for i, m := range messages {
		if m.Role == llm.RoleUser {
			headProtect = i + 1
			break
		}
	}
	tailStart := len(messages) - keepTail
	if headProtect >= tailStart {
		return messages, false
	}

	out := make([]llm.Message, len(messages))
	copy(out, messages)
	changed := false

	for i := headProtect; i < tailStart; i++ {
		m := out[i]
		parts := append([]llm.Part(nil), m.Parts...)
		partChanged := false
		for j := range parts {
			p := &parts[j]
			if p.Kind == llm.PartToolResult && p.ToolResult != nil && len(p.ToolResult.Content) > 360 {
				tr := *p.ToolResult
				origLen := len(tr.Content)
				summaryJSON, _ := json.Marshal(map[string]any{
					"compacted": true,
					"tool":      tr.Name,
					"ok":        !tr.IsError,
					"summary":   fmt.Sprintf("compacted earlier mid-turn output (%d bytes) to stay within context budget; re-read if needed", origLen),
				})
				tr.Content = summaryJSON
				p.ToolResult = &tr
				partChanged = true
			} else if m.Role == llm.RoleAssistant && p.Kind == llm.PartText && len(p.Text) > 1000 {
				p.Text = truncateUTF8(p.Text, 800) + "\n...[compacted earlier step]"
				partChanged = true
			}
		}
		if partChanged {
			out[i].Parts = parts
			changed = true
			if estimateMessagesTokens(out) <= maxTokens {
				break
			}
		}
	}
	return out, changed
}

// truncateHeadTail caps s to at most maxBytes by keeping equal head and tail
// slices with an explicit omitted byte/line marker in the middle.
func truncateHeadTail(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	half := maxBytes / 2
	head := s[:half]
	tail := s[len(s)-half:]
	for len(head) > 0 && (head[len(head)-1]&0xC0) == 0x80 {
		head = head[:len(head)-1]
	}
	for len(tail) > 0 && (tail[0]&0xC0) == 0x80 {
		tail = tail[1:]
	}
	omitted := s[len(head) : len(s)-len(tail)]
	omittedBytes := len(omitted)
	omittedLines := strings.Count(omitted, "\n")
	marker := fmt.Sprintf("\n... [omitted %d bytes / %d lines] ...\n", omittedBytes, omittedLines)
	return head + marker + tail, true
}
