package daemon

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
)

const (
	defaultDiffMaxBytes    = 64 * 1024
	maxCheckpointReadBytes = 4 * 1024 * 1024
	diffContextLines       = 3
)

type runnerFileState struct {
	Exists  bool
	SHA256  string
	Content string
}

func readFileViaRunner(ctx context.Context, runner *ipc.RunnerClient, relPath string) (runnerFileState, error) {
	maxBytes := maxCheckpointReadBytes
	res, err := runner.FSRead(ctx, ipc.FSReadParams{
		Path:     relPath,
		MaxBytes: &maxBytes,
	})
	if err != nil {
		var rpcErr *ipc.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == ipc.CodeInvalidParams && strings.Contains(rpcErr.Message, "path not found") {
			return runnerFileState{Exists: false}, nil
		}
		return runnerFileState{}, err
	}
	if res.Truncated {
		return runnerFileState{}, fmt.Errorf("file %q exceeds %d byte snapshot limit", relPath, maxCheckpointReadBytes)
	}
	return runnerFileState{
		Exists:  true,
		SHA256:  res.SHA256,
		Content: res.Content,
	}, nil
}

func (d *Daemon) sessionDiff(ctx context.Context, params ipc.SessionDiffParams) (*ipc.SessionDiffResult, *ipc.RPCError) {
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

	maxBytes := params.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultDiffMaxBytes
	}

	snaps, err := d.store.ListActiveTurnFileSnapshots(ctx, params.SessionID)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	runner, _, _, err := d.runners.Acquire(ctx, sess.WorkspaceRoot)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeSandboxUnavailable, err.Error())
	}

	if len(snaps) > 0 {
		earliestByPath := make(map[string]store.TurnFileSnapshot)
		var orderedPaths []string
		for _, s := range snaps {
			if _, ok := earliestByPath[s.Path]; !ok {
				earliestByPath[s.Path] = s
				orderedPaths = append(orderedPaths, s.Path)
			}
		}

		var diffBuf strings.Builder
		files := make([]ipc.DiffFileSummary, 0, len(orderedPaths))
		for _, path := range orderedPaths {
			orig := earliestByPath[path]
			cur, rerr := readFileViaRunner(ctx, runner, path)
			if rerr != nil {
				return nil, ipc.NewRPCError(ipc.CodeInternalError, fmt.Sprintf("read %s for diff: %v", path, rerr))
			}

			beforeText := ""
			if orig.ExistedBefore && orig.BeforeContent != nil {
				beforeText = *orig.BeforeContent
			}
			if orig.ExistedBefore == cur.Exists && beforeText == cur.Content {
				continue
			}

			status := "modified"
			if !orig.ExistedBefore && cur.Exists {
				status = "added"
			} else if orig.ExistedBefore && !cur.Exists {
				status = "deleted"
			}
			files = append(files, ipc.DiffFileSummary{
				Path:       path,
				Status:     status,
				BytesDelta: int64(len(cur.Content)) - int64(len(beforeText)),
			})

			udiff := buildUnifiedDiff(path, orig.ExistedBefore, beforeText, cur.Exists, cur.Content)
			if udiff != "" {
				if diffBuf.Len() > 0 {
					diffBuf.WriteByte('\n')
				}
				diffBuf.WriteString(udiff)
			}
		}

		if len(files) == 0 {
			return &ipc.SessionDiffResult{
				SessionID: params.SessionID,
				Source:    "snapshots",
				Diff:      "",
				Files:     []ipc.DiffFileSummary{},
			}, nil
		}

		rawDiff := diffBuf.String()
		if d.redactor != nil {
			rawDiff = d.redactor.Redact(rawDiff)
		}
		truncated := false
		if len(rawDiff) > maxBytes {
			rawDiff = truncateUTF8(rawDiff, maxBytes)
			truncated = true
		}
		return &ipc.SessionDiffResult{
			SessionID: params.SessionID,
			Source:    "snapshots",
			Diff:      rawDiff,
			Truncated: truncated,
			Files:     files,
		}, nil
	}

	// Fallback when no fs.patch snapshots exist: try read-only `git diff` via sandboxed exec.run.
	var stdout strings.Builder
	res, err := runner.ExecRun(ctx, ipc.ExecRunParams{
		CallID:         store.NewID("diff"),
		Argv:           []string{"git", "diff", "--no-color"},
		Cwd:            ".",
		SandboxProfile: "read_only",
		NetworkMode:    "deny",
		AllowGitWrite:  false,
		Env:            map[string]string{},
		TimeoutMs:      10000,
		MaxOutputBytes: int64(maxBytes),
	}, func(out ipc.ExecOutputParams) {
		if out.Stream == "stdout" && stdout.Len() < maxBytes {
			chunk := out.Data
			if out.Encoding == "base64" {
				if decoded, derr := base64.StdEncoding.DecodeString(out.Data); derr == nil {
					chunk = string(decoded)
				}
			}
			stdout.WriteString(chunk)
		}
	})
	if err == nil && res != nil && res.ExitCode != nil && *res.ExitCode == 0 && strings.TrimSpace(stdout.String()) != "" {
		diffText := stdout.String()
		if d.redactor != nil {
			diffText = d.redactor.Redact(diffText)
		}
		truncated := res.OutputTruncated
		if len(diffText) > maxBytes {
			diffText = truncateUTF8(diffText, maxBytes)
			truncated = true
		}
		return &ipc.SessionDiffResult{
			SessionID: params.SessionID,
			Source:    "git",
			Diff:      diffText,
			Truncated: truncated,
			Files:     []ipc.DiffFileSummary{},
		}, nil
	}

	return &ipc.SessionDiffResult{
		SessionID: params.SessionID,
		Source:    "none",
		Diff:      "",
		Files:     []ipc.DiffFileSummary{},
	}, nil
}

func validateRewindPath(root, name string) error {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00\r\n") || strings.TrimSpace(name) != name {
		return errors.New("expected a clean workspace-relative file path")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	prefix := ""
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".git") {
			return errors.New("cannot rewind .git")
		}
		prefix = filepath.Join(prefix, part)
		info, err := dir.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (prefix == name && !info.Mode().IsRegular()) {
			return errors.New("rewind requires a regular file without symlink components")
		}
	}
	return nil
}

func (d *Daemon) sessionRewind(ctx context.Context, params ipc.SessionRewindParams) (*ipc.SessionRewindResult, *ipc.RPCError) {
	if params.SessionID == "" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "sessionId must not be empty")
	}
	turnsToRewind := params.Turns
	if turnsToRewind == 0 {
		turnsToRewind = 1
	}
	if turnsToRewind < 0 {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "turns must be >= 1")
	}

	sess, err := d.store.GetSession(ctx, params.SessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return nil, ipc.NewRPCError(ipc.CodeSessionNotFound, err.Error())
		}
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}
	if sess.Status == "running" || sess.Status == "awaiting_approval" {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "cannot rewind while a turn is active")
	}
	actor := d.getOrCreateActor(params.SessionID)
	if actor == nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, "daemon shutting down")
	}
	if !actor.beginMaintenance() {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "cannot rewind while a turn or maintenance operation is active")
	}
	defer actor.endMaintenance()

	events, err := d.store.ReplayEvents(ctx, params.SessionID, 0)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	timeline := activeTimeline(events)
	turns := extractTurnsFromTimeline(timeline)
	if len(turns) == 0 {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "no turns to rewind")
	}
	if turnsToRewind > len(turns) {
		return nil, ipc.NewRPCError(ipc.CodeInvalidParams, fmt.Sprintf("cannot rewind %d turn(s); session has %d active turn(s)", turnsToRewind, len(turns)))
	}

	cutoffIdx := len(turns) - turnsToRewind
	rewoundSpans := turns[cutoffIdx:]
	firstRewoundSeq := rewoundSpans[0].StartSeq
	rewoundToSeq := int64(1)
	for _, ev := range timeline {
		if ev.Seq < firstRewoundSeq && ev.Seq > rewoundToSeq {
			rewoundToSeq = ev.Seq
		}
	}
	targetTurnID := ""
	if cutoffIdx > 0 {
		targetTurnID = turns[cutoffIdx-1].TurnID
	}

	rewoundTurnIDs := make([]string, len(rewoundSpans))
	for i, sp := range rewoundSpans {
		rewoundTurnIDs[i] = sp.TurnID
	}

	snaps, err := d.store.ListTurnFileSnapshotsForTurns(ctx, params.SessionID, rewoundTurnIDs)
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	if params.File != "" {
		if err := validateRewindPath(sess.WorkspaceRoot, params.File); err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, err.Error())
		}
		selected := snaps[:0]
		for _, s := range snaps {
			if s.Path == params.File {
				selected = append(selected, s)
			}
		}
		snaps = selected
		if len(snaps) == 0 {
			return nil, ipc.NewRPCError(ipc.CodeInvalidParams, "no active snapshot for this file in the selected turns")
		}
	}
	var restoredFiles, deletedFiles []string
	if len(snaps) > 0 {
		type fileRange struct {
			earliest store.TurnFileSnapshot
			latest   store.TurnFileSnapshot
		}
		byPath := make(map[string]fileRange)
		var paths []string
		for _, s := range snaps {
			if existing, ok := byPath[s.Path]; !ok {
				byPath[s.Path] = fileRange{earliest: s, latest: s}
				paths = append(paths, s.Path)
			} else {
				existing.latest = s
				byPath[s.Path] = existing
			}
		}
		sort.Strings(paths)

		runner, _, _, err := d.runners.Acquire(ctx, sess.WorkspaceRoot)
		if err != nil {
			return nil, ipc.NewRPCError(ipc.CodeSandboxUnavailable, err.Error())
		}

		var conflicts []ipc.RewindConflict
		var ops []ipc.FSPatchOperation

		for _, path := range paths {
			fr := byPath[path]
			cur, rerr := readFileViaRunner(ctx, runner, path)
			if rerr != nil {
				var rpcErr *ipc.RPCError
				if errors.As(rerr, &rpcErr) && rpcErr.Code == ipc.CodeSandboxPathDenied {
					return nil, rpcErr
				}
				return nil, ipc.NewRPCError(ipc.CodeInternalError, fmt.Sprintf("read %s for rewind: %v", path, rerr))
			}

			if !params.Force {
				if fr.latest.AfterExisted {
					if !cur.Exists {
						conflicts = append(conflicts, ipc.RewindConflict{
							Path:   path,
							Reason: "file was deleted externally after patch",
						})
						continue
					}
					if fr.latest.AfterSHA256 == nil || !strings.EqualFold(cur.SHA256, *fr.latest.AfterSHA256) {
						conflicts = append(conflicts, ipc.RewindConflict{
							Path:   path,
							Reason: "file was modified externally after patch",
						})
						continue
					}
				} else if cur.Exists {
					conflicts = append(conflicts, ipc.RewindConflict{
						Path:   path,
						Reason: "file was recreated externally after delete/rename",
					})
					continue
				}
			}

			if !fr.earliest.ExistedBefore {
				if cur.Exists {
					sha := cur.SHA256
					ops = append(ops, ipc.FSPatchOperation{
						Op:             "delete",
						Path:           path,
						ExpectedSHA256: &sha,
					})
					deletedFiles = append(deletedFiles, path)
				}
				continue
			}

			if fr.earliest.BeforeContent == nil {
				return nil, ipc.NewRPCError(ipc.CodePatchConflict, fmt.Sprintf("missing pre-patch content snapshot for %s", path))
			}
			origContent := *fr.earliest.BeforeContent
			if !cur.Exists {
				ops = append(ops, ipc.FSPatchOperation{
					Op:      "create",
					Path:    path,
					Content: &origContent,
				})
				restoredFiles = append(restoredFiles, path)
				continue
			}

			if cur.Content == origContent {
				continue
			}
			sha := cur.SHA256
			ops = append(ops, ipc.FSPatchOperation{
				Op:             "replace",
				Path:           path,
				ExpectedSHA256: &sha,
				Hunks: []ipc.FSPatchHunk{
					{
						OldStart: 1,
						OldLines: countLinesInclusive(cur.Content),
						OldText:  cur.Content,
						NewText:  origContent,
					},
				},
			})
			restoredFiles = append(restoredFiles, path)
		}

		if len(conflicts) > 0 {
			var parts []string
			for _, c := range conflicts {
				parts = append(parts, fmt.Sprintf("%s (%s)", c.Path, c.Reason))
			}
			return nil, ipc.NewRPCError(
				ipc.CodePatchConflict,
				fmt.Sprintf("rewind conflict (re-run with --force to overwrite): %s", strings.Join(parts, "; ")),
			)
		}

		if len(ops) > 0 {
			if _, err := runner.FSPatch(ctx, ipc.FSPatchParams{
				CallID:     store.NewID("rewind"),
				DryRun:     false,
				Operations: ops,
			}); err != nil {
				var rpcErr *ipc.RPCError
				if errors.As(err, &rpcErr) {
					return nil, rpcErr
				}
				return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
			}
		}
	}

	// Once FSPatch succeeds on disk, persist snapshot state and rewind event on a detached
	// bounded context so client timeouts cannot create disk/DB split-brain.
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer persistCancel()

	if err := d.store.MarkSnapshotsRewound(persistCtx, params.SessionID, rewoundTurnIDs, params.File); err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	if params.File != "" {
		// A file restore leaves the conversation and every other snapshot active.
		ev, err := actor.emitEvent(persistCtx, store.AppendEventInput{SessionID: params.SessionID, Type: "session.file_rewound", Payload: map[string]any{"file": params.File, "turns": turnsToRewind, "deleted": len(deletedFiles) > 0}})
		if err != nil {
			return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
		}
		return &ipc.SessionRewindResult{SessionID: params.SessionID, RewoundToSeq: ev.Seq, RestoredFiles: restoredFiles, DeletedFiles: deletedFiles}, nil
	}
	evPayload := sessionRewoundPayload{
		RewoundTurns:  turnsToRewind,
		TargetTurnID:  targetTurnID,
		RewoundToSeq:  rewoundToSeq,
		RestoredFiles: restoredFiles,
		DeletedFiles:  deletedFiles,
	}
	if actor != nil {
		_, err = actor.emitEvent(persistCtx, store.AppendEventInput{
			SessionID: params.SessionID,
			Type:      "session.rewound",
			Payload:   evPayload,
		})
	} else {
		_, err = d.store.AppendEvent(persistCtx, store.AppendEventInput{
			SessionID: params.SessionID,
			Type:      "session.rewound",
			Payload:   evPayload,
		})
	}
	if err != nil {
		return nil, ipc.NewRPCError(ipc.CodeInternalError, err.Error())
	}

	return &ipc.SessionRewindResult{
		SessionID:     params.SessionID,
		RewoundTurns:  turnsToRewind,
		TargetTurnID:  targetTurnID,
		RewoundToSeq:  rewoundToSeq,
		RestoredFiles: restoredFiles,
		DeletedFiles:  deletedFiles,
	}, nil
}

func countLinesInclusive(s string) int {
	if s == "" {
		return 0
	}
	return len(strings.SplitAfter(s, "\n")) - trailingEmpty(strings.SplitAfter(s, "\n"))
}

func trailingEmpty(lines []string) int {
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		return 1
	}
	return 0
}

func splitLinesNormalized(s string) []string {
	if s == "" {
		return nil
	}
	raw := strings.SplitAfter(s, "\n")
	if len(raw) > 0 && raw[len(raw)-1] == "" {
		raw = raw[:len(raw)-1]
	}
	out := make([]string, len(raw))
	for i, l := range raw {
		out[i] = strings.TrimSuffix(l, "\n")
	}
	return out
}

// buildUnifiedDiff produces a compact unified diff between two versions of a file.
func buildUnifiedDiff(path string, existedBefore bool, before string, existsNow bool, after string) string {
	oldLines := splitLinesNormalized(before)
	newLines := splitLinesNormalized(after)

	oldHeader := "a/" + path
	newHeader := "b/" + path
	if !existedBefore {
		oldHeader = "/dev/null"
	}
	if !existsNow {
		newHeader = "/dev/null"
	}

	type diffOp struct {
		kind byte // ' ', '-', '+'
		line string
	}

	// Compute LCS table for reasonable file sizes; fall back to full replace for very large files.
	var ops []diffOp
	if len(oldLines)*len(newLines) <= 2_000_000 {
		m, n := len(oldLines), len(newLines)
		dp := make([][]int, m+1)
		for i := range dp {
			dp[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				if oldLines[i] == newLines[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m && j < n {
			if oldLines[i] == newLines[j] {
				ops = append(ops, diffOp{' ', oldLines[i]})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				ops = append(ops, diffOp{'-', oldLines[i]})
				i++
			} else {
				ops = append(ops, diffOp{'+', newLines[j]})
				j++
			}
		}
		for ; i < m; i++ {
			ops = append(ops, diffOp{'-', oldLines[i]})
		}
		for ; j < n; j++ {
			ops = append(ops, diffOp{'+', newLines[j]})
		}
	} else {
		for _, l := range oldLines {
			ops = append(ops, diffOp{'-', l})
		}
		for _, l := range newLines {
			ops = append(ops, diffOp{'+', l})
		}
	}

	var changed []int
	for idx, op := range ops {
		if op.kind != ' ' {
			changed = append(changed, idx)
		}
	}
	if len(changed) == 0 {
		return ""
	}

	type hunkRange struct{ start, end int }
	var ranges []hunkRange
	for _, idx := range changed {
		s := idx - diffContextLines
		if s < 0 {
			s = 0
		}
		e := idx + diffContextLines + 1
		if e > len(ops) {
			e = len(ops)
		}
		if len(ranges) > 0 && s <= ranges[len(ranges)-1].end {
			ranges[len(ranges)-1].end = e
		} else {
			ranges = append(ranges, hunkRange{s, e})
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", oldHeader, newHeader)

	for _, r := range ranges {
		oldStart, newStart := 1, 1
		for k := 0; k < r.start; k++ {
			if ops[k].kind != '+' {
				oldStart++
			}
			if ops[k].kind != '-' {
				newStart++
			}
		}
		oldCount, newCount := 0, 0
		for k := r.start; k < r.end; k++ {
			if ops[k].kind != '+' {
				oldCount++
			}
			if ops[k].kind != '-' {
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart = 0
		}
		if newCount == 0 {
			newStart = 0
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for k := r.start; k < r.end; k++ {
			fmt.Fprintf(&b, "%c%s\n", ops[k].kind, ops[k].line)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
