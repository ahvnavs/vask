package daemon

import (
	"encoding/json"
	"testing"
)

func TestPolicyClassificationAndApprovalMatrix(t *testing.T) {
	// Tier 0: fs_read and fs_search are always auto-allowed.
	c := ClassifyToolCall("fs_read", json.RawMessage(`{"path":"main.go"}`), false)
	if c.Tier != TierReadOnly || NeedsApproval(c.Tier, "ask", false) {
		t.Fatalf("fs_read classification = %+v", c)
	}
	c = ClassifyToolCall("fs_search", json.RawMessage(`{"query":"main"}`), false)
	if c.Tier != TierReadOnly || NeedsApproval(c.Tier, "ask", false) {
		t.Fatalf("fs_search classification = %+v", c)
	}

	// Tier 1: normal fs_patch follows ask vs auto / session grant.
	c = ClassifyToolCall("fs_patch", json.RawMessage(`{"operations":[{"op":"create","path":"a.txt","content":"hi"}]}`), false)
	if c.Tier != TierWorkspaceWrite {
		t.Fatalf("expected Tier 1 for workspace fs_patch, got %d", c.Tier)
	}
	if !NeedsApproval(c.Tier, "ask", false) {
		t.Fatal("expected ask policy to require approval for Tier 1")
	}
	if NeedsApproval(c.Tier, "ask", true) {
		t.Fatal("expected allow_session grant to skip Tier 1 prompt")
	}
	if NeedsApproval(c.Tier, "auto", false) {
		t.Fatal("expected auto policy to allow Tier 1 without prompt")
	}

	// Tier 2: .git fs_patch is always Tier 2 even in auto mode.
	c = ClassifyToolCall("fs_patch", json.RawMessage(`{"operations":[{"op":"create","path":".git/hooks/pre-commit","content":"x"}]}`), false)
	if c.Tier != TierElevated || !NeedsApproval(c.Tier, "auto", true) {
		t.Fatalf("expected Tier 2 for .git patch, got %+v", c)
	}

	// Tier 1 vs Tier 2 for exec_run.
	c = ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["go","test","./..."],"sandboxProfile":"workspace_write","networkMode":"deny"}`), false)
	if c.Tier != TierWorkspaceWrite {
		t.Fatalf("expected Tier 1 for sandboxed go test, got %+v", c)
	}
	cDegraded := ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["go","test","./..."]}`), true)
	if cDegraded.Tier != TierElevated || !NeedsApproval(cDegraded.Tier, "auto", true) {
		t.Fatalf("expected degraded exec_run to escalate to Tier 2, got %+v", cDegraded)
	}
	cNet := ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["curl","https://example.com"]}`), false)
	if cNet.Tier != TierElevated {
		t.Fatalf("expected curl to escalate to Tier 2, got %+v", cNet)
	}
	cGitPush := ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["git","push","origin","main"]}`), false)
	if cGitPush.Tier != TierElevated {
		t.Fatalf("expected git push to escalate to Tier 2, got %+v", cGitPush)
	}
	cGitC := ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["git","-C",".","push","origin","main"]}`), false)
	if cGitC.Tier != TierElevated {
		t.Fatalf("expected git -C . push to escalate to Tier 2, got %+v", cGitC)
	}
	cShell := ClassifyToolCall("exec_run", json.RawMessage(`{"argv":["/bin/sh","-ec","git  push"]}`), false)
	if cShell.Tier != TierElevated {
		t.Fatalf("expected sh -ec 'git  push' to escalate to Tier 2, got %+v", cShell)
	}
	cSubGit := ClassifyToolCall("fs_patch", json.RawMessage(`{"operations":[{"op":"create","path":"sub/.git","content":"x"}]}`), false)
	if cSubGit.Tier != TierElevated {
		t.Fatalf("expected sub/.git patch to escalate to Tier 2, got %+v", cSubGit)
	}
	cBadRead := ClassifyToolCall("fs_read", json.RawMessage(`{"path":""}`), false)
	if cBadRead.InvalidReason == "" {
		t.Fatal("expected empty fs_read path to set InvalidReason")
	}
}
