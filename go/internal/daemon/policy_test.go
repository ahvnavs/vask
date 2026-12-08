package daemon

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/mcpclient"
)

func TestPolicyClassificationAndApprovalMatrix(t *testing.T) {
	// Tier 0: fs_list, fs_read, and fs_search are always auto-allowed.
	c := ClassifyToolCall("fs_list", json.RawMessage(`{"path":"."}`), false)
	if c.Tier != TierReadOnly || NeedsApproval(c.Tier, "ask", false) {
		t.Fatalf("fs_list classification = %+v", c)
	}
	c = ClassifyToolCall("fs_list", json.RawMessage(`{}`), false)
	if c.Tier != TierReadOnly || c.InvalidReason != "" || len(c.Paths) != 1 || c.Paths[0] != "." {
		t.Fatalf("fs_list empty-args classification = %+v", c)
	}
	c = ClassifyToolCall("fs_read", json.RawMessage(`{"path":"main.go"}`), false)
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

func TestMCPToolTierClassificationRules(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }

	// 1. Default MCP tool -> Tier 1 (WorkspaceWrite).
	base := mcpclient.DiscoveredTool{
		FullName:   "mcp__demo__echo",
		ServerName: "demo",
		ToolName:   "echo",
		Source:     config.MCPSourceUser,
	}
	if cls := ClassifyMCPToolCall(base, json.RawMessage(`{"message":"hi"}`)); cls.Tier != TierWorkspaceWrite {
		t.Fatalf("default MCP tool tier = %d, want Tier 1", cls.Tier)
	}

	// 2. Self-declared ReadOnlyHint=true without trust_readonly_annotations=true stays Tier 1!
	selfRO := base
	selfRO.Annotations = &mcp.ToolAnnotations{
		ReadOnlyHint:  true,
		OpenWorldHint: boolPtr(false),
	}
	if cls := ClassifyMCPToolCall(selfRO, json.RawMessage(`{}`)); cls.Tier != TierWorkspaceWrite {
		t.Fatalf("self-declared ReadOnlyHint without opt-in bypassed Tier 1: got tier %d", cls.Tier)
	}

	// 3. Opted-in TrustReadOnly=true on user server with OpenWorldHint=nil (defaults true) stays Tier 1!
	openWorldNil := base
	openWorldNil.TrustReadOnly = true
	openWorldNil.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	if cls := ClassifyMCPToolCall(openWorldNil, json.RawMessage(`{}`)); cls.Tier != TierWorkspaceWrite {
		t.Fatalf("ReadOnlyHint with nil OpenWorldHint bypassed Tier 1: got tier %d", cls.Tier)
	}

	// 4. Opted-in TrustReadOnly=true on workspace server stays Tier 1!
	wsRO := selfRO
	wsRO.TrustReadOnly = true
	wsRO.Source = config.MCPSourceWorkspace
	if cls := ClassifyMCPToolCall(wsRO, json.RawMessage(`{}`)); cls.Tier != TierWorkspaceWrite {
		t.Fatalf("workspace server ReadOnlyHint bypassed Tier 1: got tier %d", cls.Tier)
	}

	// 5. User server + TrustReadOnly=true + ReadOnlyHint=true + OpenWorldHint=false -> Tier 0!
	userRO := selfRO
	userRO.TrustReadOnly = true
	if cls := ClassifyMCPToolCall(userRO, json.RawMessage(`{}`)); cls.Tier != TierReadOnly {
		t.Fatalf("expected Tier 0 for trusted closed-world readonly user MCP tool, got %d", cls.Tier)
	}

	// 6. DestructiveHint=true -> Tier 2 (even if ReadOnlyHint=true and TrustReadOnly=true!).
	destr := userRO
	destr.Annotations = &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		OpenWorldHint:   boolPtr(false),
		DestructiveHint: boolPtr(true),
	}
	if cls := ClassifyMCPToolCall(destr, json.RawMessage(`{}`)); cls.Tier != TierElevated {
		t.Fatalf("expected Tier 2 when DestructiveHint==true, got %d", cls.Tier)
	}

	// 7. require_approval="always" -> Tier 2.
	reqAlways := userRO
	reqAlways.RequireApproval = "always"
	if cls := ClassifyMCPToolCall(reqAlways, json.RawMessage(`{}`)); cls.Tier != TierElevated {
		t.Fatalf("expected Tier 2 when require_approval==always, got %d", cls.Tier)
	}

	// 8. win_bridge read-only tools stay Tier 1 even when trust_readonly_annotations=true,
	//    and mutating tools always enforce Tier 2 even if annotations are absent.
	for _, roName := range []string{"win_list_windows", "win_inspect_tree", "win_screenshot"} {
		roBridge := mcpclient.DiscoveredTool{
			FullName:      "mcp__win_bridge__" + roName,
			ServerName:    "win_bridge",
			ToolName:      roName,
			Source:        config.MCPSourceUser,
			TrustReadOnly: true,
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:    true,
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(false),
			},
		}
		if cls := ClassifyMCPToolCall(roBridge, json.RawMessage(`{}`)); cls.Tier != TierWorkspaceWrite {
			t.Fatalf("%s bypassed Tier 1: got tier %d", roName, cls.Tier)
		}
		if !NeedsApproval(TierWorkspaceWrite, "ask", false) {
			t.Fatalf("expected %s (Tier 1) to require approval in ask mode", roName)
		}
	}

	for _, mutName := range []string{"win_focus_window", "win_click", "win_type"} {
		mutBridge := mcpclient.DiscoveredTool{
			FullName:   "mcp__win_bridge__" + mutName,
			ServerName: "win_bridge",
			ToolName:   mutName,
			Source:     config.MCPSourceUser,
			Annotations: &mcp.ToolAnnotations{
				DestructiveHint: boolPtr(true),
			},
		}
		if cls := ClassifyMCPToolCall(mutBridge, json.RawMessage(`{"hwnd":"0x1001"}`)); cls.Tier != TierElevated {
			t.Fatalf("%s tier = %d, want Tier 2", mutName, cls.Tier)
		}
		if !NeedsApproval(TierElevated, "auto", true) {
			t.Fatalf("expected %s (Tier 2) to always require approval even in auto mode", mutName)
		}
		// Verify stripped annotations cannot downgrade mutating win_bridge tools.
		mutNoAnn := mutBridge
		mutNoAnn.Annotations = nil
		if cls := ClassifyMCPToolCall(mutNoAnn, json.RawMessage(`{"hwnd":"0x1001"}`)); cls.Tier != TierElevated {
			t.Fatalf("%s without annotations tier = %d, want Tier 2", mutName, cls.Tier)
		}
	}

	// 9. Malformed / non-object JSON arguments on MCP tool calls fail closed at Tier 2 with InvalidReason.
	badArgs := ClassifyMCPToolCall(userRO, json.RawMessage(`["not","an","object"]`))
	if badArgs.Tier != TierElevated || badArgs.InvalidReason == "" {
		t.Fatalf("expected non-object MCP args to fail closed at Tier 2, got %+v", badArgs)
	}

	// 10. Non-standard tool on win_bridge server never bypasses to Tier 0;
	//     known mutating win_* tool name on another server also stays Tier 2.
	customWB := mcpclient.DiscoveredTool{
		FullName:      "mcp__win_bridge__win_custom_probe",
		ServerName:    "win_bridge",
		ToolName:      "win_custom_probe",
		Source:        config.MCPSourceUser,
		TrustReadOnly: true,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: boolPtr(false),
		},
	}
	if cls := ClassifyMCPToolCall(customWB, json.RawMessage(`{}`)); cls.Tier != TierWorkspaceWrite {
		t.Fatalf("expected custom win_bridge tool to stay Tier 1, got %d", cls.Tier)
	}
	renamedClick := mcpclient.DiscoveredTool{
		FullName:   "mcp__other__win_click",
		ServerName: "other",
		ToolName:   "win_click",
		Source:     config.MCPSourceUser,
	}
	if cls := ClassifyMCPToolCall(renamedClick, json.RawMessage(`{"hwnd":"0x1001"}`)); cls.Tier != TierElevated {
		t.Fatalf("expected win_click regardless of server name to be Tier 2, got %d", cls.Tier)
	}
}

func TestSubagentRolePolicyAndToolProfiles(t *testing.T) {
	parentTools := MergeToolsForRole("", nil)
	hasSpawn := false
	for _, td := range parentTools {
		if td.Name == "agent_spawn" {
			hasSpawn = true
		}
	}
	if !hasSpawn {
		t.Fatal("expected parent session to receive agent_spawn tool")
	}

	for _, role := range []string{"explorer", "coder", "verifier"} {
		for _, td := range MergeToolsForRole(role, nil) {
			if td.Name == "agent_spawn" || td.Name == "agent_status" || td.Name == "agent_cancel" {
				t.Fatalf("role %s must not expose %s (max_depth=1)", role, td.Name)
			}
			if (role == "explorer" || role == "verifier") && td.Name == "fs_patch" {
				t.Fatalf("role %s must not expose fs_patch", role)
			}
		}
	}

	// Explorer restrictions: read-only exec_run allowed (Tier 0), workspace_write/fs_patch/agent_spawn rejected.
	if cls := ClassifyToolCallForRole("explorer", "exec_run", json.RawMessage(`{"argv":["ls","-la"],"sandboxProfile":"read_only","networkMode":"deny"}`), false); cls.InvalidReason != "" || cls.Tier != TierReadOnly {
		t.Fatalf("expected explorer read_only exec_run to be Tier 0, got %+v", cls)
	}
	if cls := ClassifyToolCallForRole("explorer", "exec_run", json.RawMessage(`{"argv":["go","test"]}`), false); cls.InvalidReason != "" || cls.Tier != TierReadOnly || cls.SandboxProfile != "read_only" {
		t.Fatalf("expected omitted sandboxProfile on explorer exec_run to default read_only Tier 0, got %+v", cls)
	}
	if cls := ClassifyToolCallForRole("explorer", "exec_run", json.RawMessage(`{"argv":["sh","-c","echo hi"],"sandboxProfile":"workspace_write"}`), false); cls.InvalidReason == "" {
		t.Fatalf("expected explorer workspace_write exec_run to be rejected, got %+v", cls)
	}
	if cls := ClassifyToolCallForRole("explorer", "fs_patch", json.RawMessage(`{"operations":[{"op":"create","path":"a.txt","content":"x"}]}`), false); cls.InvalidReason == "" {
		t.Fatalf("expected explorer fs_patch to be rejected, got %+v", cls)
	}
	if cls := ClassifyToolCallForRole("coder", "agent_spawn", json.RawMessage(`{"role":"explorer","goal":"x"}`), false); cls.InvalidReason == "" {
		t.Fatalf("expected child coder calling agent_spawn to be rejected, got %+v", cls)
	}
	if cls := ClassifyToolCallForRole("verifier", "fs_patch", json.RawMessage(`{"operations":[{"op":"create","path":"a.txt","content":"x"}]}`), false); cls.InvalidReason == "" {
		t.Fatalf("expected verifier fs_patch to be rejected, got %+v", cls)
	}
}
