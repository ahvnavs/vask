package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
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

func TestCompactMergedToolSchemas(t *testing.T) {
	longDesc := strings.Repeat("verbose mcp description ", 20)
	mcpTools := []mcpclient.DiscoveredTool{
		{
			FullName:    "mcp__win_bridge__win_list_windows",
			ServerName:  "win_bridge",
			ToolName:    "win_list_windows",
			Description: longDesc,
			InputSchema: mcpclient.NormalizeInputSchema(map[string]any{
				"$schema":              "https://json-schema.org/draft/2020-12/schema",
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
				"required":             []string{},
			}),
		},
	}

	tools := MergeToolsForRole("", mcpTools)
	for _, td := range tools {
		if !json.Valid(td.Parameters) {
			t.Fatalf("tool %s has invalid JSON schema: %s", td.Name, string(td.Parameters))
		}
		raw := string(td.Parameters)
		if strings.ContainsAny(raw, "\n\t") {
			t.Fatalf("tool %s schema should be compact single-line JSON, got: %s", td.Name, raw)
		}
		if td.Name == "mcp__win_bridge__win_list_windows" {
			if raw != `{"type":"object"}` {
				t.Fatalf("expected empty optional fields omitted on MCP schema, got %s", raw)
			}
			if len(td.Description) > 220 {
				t.Fatalf("expected MCP description capped, got len=%d", len(td.Description))
			}
		}
	}
}

func TestToolScopeLazyExposure(t *testing.T) {
	mcpTools := []mcpclient.DiscoveredTool{
		{
			FullName:    "mcp__win_bridge__win_list_windows",
			ServerName:  "win_bridge",
			ToolName:    "win_list_windows",
			Description: "List open Windows.",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		{
			FullName:    "mcp__win_bridge__win_click",
			ServerName:  "win_bridge",
			ToolName:    "win_click",
			Description: "Click a window coordinate.",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
	}

	toolNames := func(defs []llm.ToolDefinition) map[string]bool {
		m := make(map[string]bool, len(defs))
		for _, d := range defs {
			m[d.Name] = true
		}
		return m
	}

	// 1. Default core_tools_first on plain coding prompt: ONLY 6 core workspace tools!
	plain := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		Prompt:    "Read go/internal/config/config.go, build it, and fix any type error",
	}, mcpTools)
	if plain.IncludedMCP || plain.IncludedSubagents || len(plain.Tools) != 6 {
		t.Fatalf("expected 6 core tools only on plain coding prompt, got len=%d mcp=%v sub=%v", len(plain.Tools), plain.IncludedMCP, plain.IncludedSubagents)
	}
	names := toolNames(plain.Tools)
	for _, core := range []string{"fs_list", "fs_read", "fs_search", "fs_rag_search", "fs_patch", "exec_run"} {
		if !names[core] {
			t.Fatalf("missing core tool %s", core)
		}
	}
	if names["agent_spawn"] || names["mcp__win_bridge__win_list_windows"] {
		t.Fatalf("unexpected optional tools attached on plain coding prompt: %+v", names)
	}

	// 2. Desktop / Windows prompt attaches MCP tools while keeping subagent tools off.
	desk := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		Prompt:    "Take a screenshot of the Notepad window",
	}, mcpTools)
	if !desk.IncludedMCP || desk.IncludedSubagents || len(desk.Tools) != 8 {
		t.Fatalf("expected 6 core + 2 MCP tools on desktop prompt, got len=%d mcp=%v sub=%v", len(desk.Tools), desk.IncludedMCP, desk.IncludedSubagents)
	}

	// 3. Explicit --with-mcp attaches MCP tools even on plain prompt.
	withMCP := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		Prompt:    "Check status",
		WithMCP:   true,
	}, mcpTools)
	if !withMCP.IncludedMCP || withMCP.IncludedSubagents || len(withMCP.Tools) != 8 {
		t.Fatalf("expected WithMCP=true to attach MCP tools, got len=%d mcp=%v sub=%v", len(withMCP.Tools), withMCP.IncludedMCP, withMCP.IncludedSubagents)
	}

	// 4. Subagent prompt attaches 3 subagent tools without MCP.
	sub := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		Prompt:    "Spawn an explorer subagent to inspect the repo",
	}, mcpTools)
	if sub.IncludedMCP || !sub.IncludedSubagents || len(sub.Tools) != 9 {
		t.Fatalf("expected 6 core + 3 subagent tools, got len=%d mcp=%v sub=%v", len(sub.Tools), sub.IncludedMCP, sub.IncludedSubagents)
	}

	// 5. MCPUsed=true (follow-up step/turn) preserves MCP schemas on generic follow-up prompt.
	followUp := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		Prompt:    "Now do the next step",
		MCPUsed:   true,
	}, mcpTools)
	if !followUp.IncludedMCP {
		t.Fatal("expected MCPUsed=true to keep MCP tools attached")
	}

	// 6. tool_scope="core" ignores prompt keywords unless WithMCP=true.
	coreOnly := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCore,
		Prompt:    "Inspect window and spawn a subagent",
	}, mcpTools)
	if coreOnly.IncludedMCP || coreOnly.IncludedSubagents || len(coreOnly.Tools) != 6 {
		t.Fatalf("expected strict core scope to expose 6 core tools only, got len=%d", len(coreOnly.Tools))
	}
	coreWithMCP := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCore,
		Prompt:    "Inspect window",
		WithMCP:   true,
	}, mcpTools)
	if !coreWithMCP.IncludedMCP || coreWithMCP.IncludedSubagents || len(coreWithMCP.Tools) != 8 {
		t.Fatalf("expected core + WithMCP=true to attach MCP tools only, got len=%d", len(coreWithMCP.Tools))
	}

	// 7. tool_scope="all" attaches all 6 + 3 + 2 = 11 tools unconditionally.
	allTools := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeAll,
		Prompt:    "hello",
	}, mcpTools)
	if !allTools.IncludedMCP || !allTools.IncludedSubagents || len(allTools.Tools) != 11 {
		t.Fatalf("expected all scope to attach all 11 tools, got len=%d mcp=%v sub=%v", len(allTools.Tools), allTools.IncludedMCP, allTools.IncludedSubagents)
	}

	// 8. Child subagent role still strips fs_patch (for explorer/verifier), subagents, and MCP even in "all".
	exp := SelectToolsForTurn(ToolSelectionOptions{
		Role:      "explorer",
		ToolScope: config.ToolScopeAll,
		Prompt:    "Inspect window and mcp",
		WithMCP:   true,
	}, mcpTools)
	if exp.IncludedMCP || exp.IncludedSubagents || len(exp.Tools) != 5 {
		t.Fatalf("expected explorer role to remain restricted to 5 read-only core tools, got len=%d", len(exp.Tools))
	}

	// 9. expose_mcp_tools = "never" suppresses MCP unless WithMCP=true; "always" includes MCP.
	never := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope:      config.ToolScopeAll,
		ExposeMCPTools: config.ExposeMCPNever,
		Prompt:         "Inspect window",
	}, mcpTools)
	if never.IncludedMCP {
		t.Fatal("expected expose_mcp_tools=never to suppress MCP without WithMCP")
	}
	neverForced := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope:      config.ToolScopeAll,
		ExposeMCPTools: config.ExposeMCPNever,
		Prompt:         "hello",
		WithMCP:        true,
	}, mcpTools)
	if !neverForced.IncludedMCP {
		t.Fatal("expected WithMCP=true to override expose_mcp_tools=never")
	}
	always := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope:      config.ToolScopeCoreToolsFirst,
		ExposeMCPTools: config.ExposeMCPAlways,
		Prompt:         "Read main.go",
	}, mcpTools)
	if !always.IncludedMCP {
		t.Fatal("expected expose_mcp_tools=always to attach MCP tools")
	}
}

func TestNormalizeToolCallArgsStringifiedPrimitives(t *testing.T) {
	// 1. Direct normalizeToolCallArgs coerces integers/booleans while preserving path/pattern/command/text.
	raw := json.RawMessage(`{"depth":"2","maxEntries":"0","dryRun":"true","path":"123","pattern":"true","command":"0","text":"false"}`)
	norm := normalizeToolCallArgs(raw)
	var obj map[string]any
	if err := json.Unmarshal(norm, &obj); err != nil {
		t.Fatalf("unmarshal normalized: %v", err)
	}
	if obj["depth"] != float64(2) || obj["maxEntries"] != float64(0) || obj["dryRun"] != true {
		t.Fatalf("expected coerced depth/maxEntries/dryRun, got %+v", obj)
	}
	if obj["path"] != "123" || obj["pattern"] != "true" || obj["command"] != "0" || obj["text"] != "false" {
		t.Fatalf("expected string fields preserved as strings, got %+v", obj)
	}

	// 2. fs_list with stringified depth & maxEntries unmarshals cleanly and classifies Tier 0.
	fsListRaw := json.RawMessage(`{"depth":"2","maxEntries":"0","path":"."}`)
	clsList := ClassifyToolCall("fs_list", fsListRaw, false)
	if clsList.InvalidReason != "" || clsList.Tier != TierReadOnly {
		t.Fatalf("fs_list with stringified ints failed: %+v", clsList)
	}
	var listParams ipc.FSListParams
	if err := json.Unmarshal(normalizeToolCallArgsForTool("fs_list", fsListRaw), &listParams); err != nil {
		t.Fatalf("unmarshal normalized fs_list: %v", err)
	}
	if listParams.Path != "." || listParams.Depth == nil || *listParams.Depth != 2 || listParams.MaxEntries == nil || *listParams.MaxEntries != 0 {
		t.Fatalf("unexpected normalized FSListParams: %+v", listParams)
	}

	// 3. fs_read with stringified startLine, endLine, maxBytes, and numeric-looking path.
	fsReadRaw := json.RawMessage(`{"path":"42","startLine":"10","endLine":"25","maxBytes":"4096"}`)
	clsRead := ClassifyToolCall("fs_read", fsReadRaw, false)
	if clsRead.InvalidReason != "" || clsRead.Tier != TierReadOnly {
		t.Fatalf("fs_read with stringified ints failed: %+v", clsRead)
	}
	var readParams ipc.FSReadParams
	if err := json.Unmarshal(normalizeToolCallArgsForTool("fs_read", fsReadRaw), &readParams); err != nil {
		t.Fatalf("unmarshal normalized fs_read: %v", err)
	}
	if readParams.Path != "42" || readParams.StartLine == nil || *readParams.StartLine != 10 || readParams.EndLine == nil || *readParams.EndLine != 25 || readParams.MaxBytes == nil || *readParams.MaxBytes != 4096 {
		t.Fatalf("unexpected normalized FSReadParams: %+v", readParams)
	}

	// 4. exec_run with stringified allowGitWrite, timeoutMs, maxOutputBytes, and numeric argv elements.
	execRaw := json.RawMessage(`{"argv":["echo","2","true"],"cwd":".","allowGitWrite":"true","timeoutMs":"5000","maxOutputBytes":"65536"}`)
	clsExec := ClassifyToolCall("exec_run", execRaw, false)
	if clsExec.InvalidReason != "" || clsExec.Tier != TierElevated {
		t.Fatalf("exec_run with stringified bool/ints failed (expected Tier 2 for allowGitWrite=true): %+v", clsExec)
	}
	var execParams execRunArgs
	if err := json.Unmarshal(normalizeToolCallArgsForTool("exec_run", execRaw), &execParams); err != nil {
		t.Fatalf("unmarshal normalized exec_run: %v", err)
	}
	if len(execParams.Argv) != 3 || execParams.Argv[1] != "2" || execParams.Argv[2] != "true" || !execParams.AllowGitWrite || execParams.TimeoutMs != 5000 || execParams.MaxOutputBytes != 65536 {
		t.Fatalf("unexpected normalized execRunArgs: %+v", execParams)
	}

	// 5. fs_search and fs_patch preserve string query/content/newText while coercing booleans/ints.
	searchRaw := json.RawMessage(`{"query":"true","caseSensitive":"false","maxResults":"25","includeHidden":"true"}`)
	var searchParams ipc.FSSearchParams
	if err := json.Unmarshal(normalizeToolCallArgsForTool("fs_search", searchRaw), &searchParams); err != nil {
		t.Fatalf("unmarshal normalized fs_search: %v", err)
	}
	if searchParams.Query != "true" || searchParams.CaseSensitive || searchParams.MaxResults != 25 || !searchParams.IncludeHidden {
		t.Fatalf("unexpected normalized FSSearchParams: %+v", searchParams)
	}

	patchRaw := json.RawMessage(`{"dryRun":"false","operations":[{"op":"replace","path":"a.txt","hunks":[{"oldStart":"1","oldLines":"2","oldText":"0","newText":"false"}]}]}`)
	var patchParams fsPatchArgs
	if err := json.Unmarshal(normalizeToolCallArgsForTool("fs_patch", patchRaw), &patchParams); err != nil {
		t.Fatalf("unmarshal normalized fs_patch: %v", err)
	}
	if patchParams.DryRun || len(patchParams.Operations) != 1 || patchParams.Operations[0].Hunks[0].OldStart != 1 || patchParams.Operations[0].Hunks[0].OldText != "0" || patchParams.Operations[0].Hunks[0].NewText != "false" {
		t.Fatalf("unexpected normalized fsPatchArgs: %+v", patchParams)
	}

	// 6. agent_spawn with stringified wait boolean.
	spawnRaw := json.RawMessage(`{"role":"explorer","goal":"123","wait":"false"}`)
	clsSpawn := ClassifyToolCall("agent_spawn", spawnRaw, false)
	if clsSpawn.InvalidReason != "" {
		t.Fatalf("agent_spawn with stringified bool failed: %+v", clsSpawn)
	}
	var spawnParams agentSpawnArgs
	if err := json.Unmarshal(normalizeToolCallArgsForTool("agent_spawn", spawnRaw), &spawnParams); err != nil {
		t.Fatalf("unmarshal normalized agent_spawn: %v", err)
	}
	if spawnParams.Goal != "123" || spawnParams.Wait == nil || *spawnParams.Wait {
		t.Fatalf("unexpected normalized agentSpawnArgs: %+v", spawnParams)
	}

	// 7. Malformed JSON passes through safely without panicking.
	malformed := json.RawMessage(`{"depth":"2",`)
	if got := normalizeToolCallArgs(malformed); string(got) != string(malformed) {
		t.Fatalf("expected malformed JSON returned unchanged, got %s", string(got))
	}
}

func TestGreetingHygieneToolSelection(t *testing.T) {
	mcpTools := []mcpclient.DiscoveredTool{
		{
			FullName:   "mcp__win_bridge__win_list_windows",
			ServerName: "win_bridge",
			ToolName:   "win_list_windows",
		},
	}

	for _, prompt := range []string{"hi", "Hello!", "thanks.", "Hey there", "hi vask"} {
		sel := SelectToolsForTurn(ToolSelectionOptions{
			ToolScope:       config.ToolScopeCoreToolsFirst,
			IsLocalProvider: true,
			Prompt:          prompt,
		}, mcpTools)
		if len(sel.Tools) != 0 {
			t.Fatalf("expected 0 tools on local greeting %q, got %d", prompt, len(sel.Tools))
		}
	}

	// Greetings with workspace/MCP intent or explicit flags must still attach tools.
	for _, tc := range []struct {
		name string
		opts ToolSelectionOptions
	}{
		{
			name: "greeting_plus_task",
			opts: ToolSelectionOptions{ToolScope: config.ToolScopeCoreToolsFirst, IsLocalProvider: true, Prompt: "hi, list the files in this workspace"},
		},
		{
			name: "with_mcp",
			opts: ToolSelectionOptions{ToolScope: config.ToolScopeCoreToolsFirst, IsLocalProvider: true, Prompt: "hi", WithMCP: true},
		},
		{
			name: "with_attachments",
			opts: ToolSelectionOptions{ToolScope: config.ToolScopeCoreToolsFirst, IsLocalProvider: true, Prompt: "hi", HasAttachments: true},
		},
		{
			name: "non_local_provider",
			opts: ToolSelectionOptions{ToolScope: config.ToolScopeCoreToolsFirst, IsLocalProvider: false, Prompt: "hi"},
		},
		{
			name: "scope_all",
			opts: ToolSelectionOptions{ToolScope: config.ToolScopeAll, IsLocalProvider: true, Prompt: "hi"},
		},
	} {
		sel := SelectToolsForTurn(tc.opts, mcpTools)
		if len(sel.Tools) == 0 {
			t.Fatalf("expected tools attached for %s, got 0", tc.name)
		}
	}
}

func TestMCPShortNameResolutionAndFallbackRecovery(t *testing.T) {
	wbList := mcpclient.DiscoveredTool{
		FullName:   "mcp__win_bridge__win_list_windows",
		ServerName: "win_bridge",
		ToolName:   "win_list_windows",
	}
	otherEcho := mcpclient.DiscoveredTool{
		FullName:   "mcp__alpha__echo",
		ServerName: "alpha",
		ToolName:   "echo",
	}
	dupEcho := mcpclient.DiscoveredTool{
		FullName:   "mcp__beta__echo",
		ServerName: "beta",
		ToolName:   "echo",
	}

	sel := SelectToolsForTurn(ToolSelectionOptions{
		ToolScope: config.ToolScopeCoreToolsFirst,
		WithMCP:   true,
		Prompt:    "List my open windows using win_list_windows",
	}, []mcpclient.DiscoveredTool{wbList, otherEcho, dupEcho})

	// 1. Unambiguous short name resolves to full MCP name.
	resolved, matched, ambig := ResolveTurnToolCall("win_list_windows", sel.Tools, sel.ActiveMCPTools, "")
	if ambig != "" || matched == nil || resolved != "mcp__win_bridge__win_list_windows" {
		t.Fatalf("expected unambiguous win_list_windows resolution, got resolved=%q matched=%+v ambig=%q", resolved, matched, ambig)
	}

	// 2. Ambiguous short name returns explicit ambiguity error.
	_, _, ambigErr := ResolveTurnToolCall("echo", sel.Tools, sel.ActiveMCPTools, "")
	if !strings.Contains(ambigErr, "ambiguous MCP tool short name") ||
		!strings.Contains(ambigErr, "mcp__alpha__echo") ||
		!strings.Contains(ambigErr, "mcp__beta__echo") {
		t.Fatalf("expected clear ambiguity error for echo, got %q", ambigErr)
	}

	// 3. Fallback JSON recovery converts valid short-name MCP call to canonical tool call.
	tc, ok := RecoverOpenAICompatFallbackToolCall(
		`{"name": "win_list_windows", "parameters": {"includeMinimized": "false"}}`,
		sel.Tools,
		sel.ActiveMCPTools,
		"",
	)
	if !ok || tc.Name != "mcp__win_bridge__win_list_windows" || tc.ID == "" {
		t.Fatalf("expected recovered MCP tool call, got ok=%v tc=%+v", ok, tc)
	}

	// 4. Malformed JSON and unknown tool names MUST NOT recover.
	for _, bad := range []string{
		`{"name":"fs_list","parameters":{}()}`,
		`{"name":"unknown_evil_tool","parameters":{}}`,
		`Sure! {"name":"fs_list","parameters":{"path":"."}}`,
	} {
		if got, ok := RecoverOpenAICompatFallbackToolCall(bad, sel.Tools, sel.ActiveMCPTools, ""); ok {
			t.Fatalf("expected fallback recovery to reject %q, got %+v", bad, got)
		}
	}
}
