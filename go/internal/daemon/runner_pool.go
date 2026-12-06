package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
)

type managedRunner struct {
	workspaceRoot string
	client        *ipc.RunnerClient
	initResult    *ipc.InitializeRunnerResult
}

type workspaceRunnerSlot struct {
	initMu sync.Mutex
	runner *managedRunner
}

// RunnerPool manages one long-lived vask-runner process per active workspaceRoot.
type RunnerPool struct {
	mu                   sync.Mutex
	daemonCtx            context.Context
	runnerBin            string
	allowDegradedSandbox bool
	slots                map[string]*workspaceRunnerSlot
	violationHandler     func(workspaceRoot string, v ipc.SandboxViolationParams)
}

// NewRunnerPool constructs a workspace runner manager.
func NewRunnerPool(
	daemonCtx context.Context,
	runnerBin string,
	allowDegradedSandbox bool,
	violationHandler func(workspaceRoot string, v ipc.SandboxViolationParams),
) *RunnerPool {
	return &RunnerPool{
		daemonCtx:            daemonCtx,
		runnerBin:            runnerBin,
		allowDegradedSandbox: allowDegradedSandbox,
		slots:                make(map[string]*workspaceRunnerSlot),
		violationHandler:     violationHandler,
	}
}

func (p *RunnerPool) slotFor(absRoot string) *workspaceRunnerSlot {
	p.mu.Lock()
	defer p.mu.Unlock()
	slot := p.slots[absRoot]
	if slot == nil {
		slot = &workspaceRunnerSlot{}
		p.slots[absRoot] = slot
	}
	return slot
}

// Acquire returns a healthy, initialized RunnerClient for workspaceRoot, spawning one if needed.
// restarted is true when an existing dead runner had to be replaced.
func (p *RunnerPool) Acquire(ctx context.Context, workspaceRoot string) (client *ipc.RunnerClient, initRes *ipc.InitializeRunnerResult, restarted bool, err error) {
	if err := p.daemonCtx.Err(); err != nil {
		return nil, nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, nil, false, fmt.Errorf("resolve workspaceRoot %q: %w", workspaceRoot, err)
	}

	slot := p.slotFor(absRoot)
	slot.initMu.Lock()
	defer slot.initMu.Unlock()

	if err := p.daemonCtx.Err(); err != nil {
		return nil, nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}

	if slot.runner != nil {
		pingCtx, cancel := context.WithTimeout(p.daemonCtx, 2*time.Second)
		_, pingErr := slot.runner.client.Ping(pingCtx)
		cancel()
		if pingErr == nil {
			return slot.runner.client, slot.runner.initResult, false, nil
		}
		restarted = true
		_ = slot.runner.client.Close()
		slot.runner = nil
	}

	rc, err := ipc.StartRunner(p.daemonCtx, p.runnerBin)
	if err != nil {
		return nil, nil, restarted, err
	}
	if p.violationHandler != nil {
		ws := absRoot
		rc.SetViolationHandler(func(v ipc.SandboxViolationParams) {
			p.violationHandler(ws, v)
		})
	}

	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	res, err := rc.Initialize(initCtx, ipc.InitializeRunnerParams{
		ProtocolVersion:      ipc.ProtocolVersion,
		WorkspaceRoot:        absRoot,
		AllowDegradedSandbox: p.allowDegradedSandbox,
	})
	cancel()
	if err != nil {
		_ = rc.Close()
		return nil, nil, restarted, fmt.Errorf("initialize runner for %q: %w", absRoot, err)
	}

	if p.daemonCtx.Err() != nil {
		_ = rc.Close()
		return nil, nil, restarted, p.daemonCtx.Err()
	}

	slot.runner = &managedRunner{
		workspaceRoot: absRoot,
		client:        rc,
		initResult:    res,
	}
	return rc, res, restarted, nil
}

// Invalidate closes and removes a crashed or unresponsive runner for workspaceRoot.
func (p *RunnerPool) Invalidate(workspaceRoot string, expected *ipc.RunnerClient) {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return
	}
	slot := p.slotFor(absRoot)
	slot.initMu.Lock()
	var toClose *ipc.RunnerClient
	if slot.runner != nil && (expected == nil || slot.runner.client == expected) {
		toClose = slot.runner.client
		slot.runner = nil
	}
	slot.initMu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
	}
}

// CloseAll terminates all managed vask-runner processes cleanly.
func (p *RunnerPool) CloseAll() {
	p.mu.Lock()
	slots := make([]*workspaceRunnerSlot, 0, len(p.slots))
	for _, s := range p.slots {
		slots = append(slots, s)
	}
	p.mu.Unlock()

	for _, s := range slots {
		s.initMu.Lock()
		if s.runner != nil {
			_ = s.runner.client.Close()
			s.runner = nil
		}
		s.initMu.Unlock()
	}
}
