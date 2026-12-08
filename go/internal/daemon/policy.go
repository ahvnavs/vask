package daemon

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/mcpclient"
)

const (
	TierReadOnly       = 0
	TierWorkspaceWrite = 1
	TierElevated       = 2
)

// BuiltinTools returns the JSON Schema definitions for the built-in runner tools.
func BuiltinTools() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        "fs_list",
			Description: "List files and directories inside a workspace directory (workspace-relative path, defaults to '.').",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": { "type": "string", "description": "Workspace-relative directory path (defaults to '.')" },
					"depth": { "type": "integer", "description": "Maximum traversal depth (default 2, max 4)" },
					"maxEntries": { "type": "integer", "description": "Maximum number of entries to return (default 200)" }
				}
			}`),
		},
		{
			Name:        "fs_read",
			Description: "Read a file inside the workspace (workspace-relative path).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": { "type": "string", "description": "Workspace-relative file path" },
					"startLine": { "type": "integer", "description": "1-based inclusive start line" },
					"endLine": { "type": "integer", "description": "1-based inclusive end line" },
					"maxBytes": { "type": "integer", "description": "Maximum bytes to return" }
				},
				"required": ["path"]
			}`),
		},
		{
			Name:        "fs_search",
			Description: "Search files in the workspace using regex or literal matching.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"query": { "type": "string", "description": "Search pattern" },
					"mode": { "type": "string", "enum": ["regex", "literal"] },
					"glob": { "type": "string", "description": "Optional glob filter" },
					"caseSensitive": { "type": "boolean" },
					"maxResults": { "type": "integer" },
					"includeHidden": { "type": "boolean" }
				},
				"required": ["query"]
			}`),
		},
		{
			Name:        "fs_patch",
			Description: "Create, replace hunks in, rename, or delete files inside the workspace atomically.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"dryRun": { "type": "boolean" },
					"operations": {
						"type": "array",
						"items": {
							"type": "object",
							"properties": {
								"op": { "type": "string", "enum": ["create", "replace", "delete", "rename"] },
								"path": { "type": "string" },
								"newPath": { "type": "string" },
								"expectedSha256": { "type": "string" },
								"content": { "type": "string" },
								"hunks": {
									"type": "array",
									"items": {
										"type": "object",
										"properties": {
											"oldStart": { "type": "integer" },
											"oldLines": { "type": "integer" },
											"oldText": { "type": "string" },
											"newText": { "type": "string" }
										},
										"required": ["oldStart", "oldLines", "oldText", "newText"]
									}
								}
							},
							"required": ["op", "path"]
						}
					}
				},
				"required": ["operations"]
			}`),
		},
		{
			Name:        "exec_run",
			Description: "Run a command inside the isolated workspace sandbox.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"argv": { "type": "array", "items": { "type": "string" } },
					"cwd": { "type": "string", "description": "Workspace-relative working directory (defaults to '.')" },
					"sandboxProfile": { "type": "string", "enum": ["read_only", "workspace_write", "unrestricted_host"] },
					"networkMode": { "type": "string", "enum": ["deny", "localhost_only", "allow"] },
					"allowGitWrite": { "type": "boolean" },
					"timeoutMs": { "type": "integer" },
					"maxOutputBytes": { "type": "integer" }
				},
				"required": ["argv"]
			}`),
		},
	}
}

// SubagentTools returns the JSON Schema definitions for built-in subagent orchestration tools.
func SubagentTools() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        "agent_spawn",
			Description: "Spawn a durable child subagent in the same workspace (explorer=read-only, coder=workspace-write, verifier=read-only+tests). Max depth is 1.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"role": { "type": "string", "enum": ["explorer", "coder", "verifier"], "description": "Subagent role profile" },
					"goal": { "type": "string", "description": "Focused task or question for the subagent" },
					"wait": { "type": "boolean", "description": "Wait for completion before returning (default true)" }
				},
				"required": ["role", "goal"]
			}`),
		},
		{
			Name:        "agent_status",
			Description: "Check status, latest seq, and summary of one or all subagents spawned by the current session.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"subagentId": { "type": "string", "description": "Optional subagent ID; omit to list all subagents for this session" }
				}
			}`),
		},
		{
			Name:        "agent_cancel",
			Description: "Cancel a running background subagent cleanly.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"subagentId": { "type": "string", "description": "Subagent ID to cancel" },
					"reason": { "type": "string", "description": "Optional cancellation reason" }
				},
				"required": ["subagentId"]
			}`),
		},
	}
}

// MergeTools combines built-in runner tools, subagent tools, and active MCP tools for a parent session.
func MergeTools(mcpTools []mcpclient.DiscoveredTool) []llm.ToolDefinition {
	return MergeToolsForRole("", mcpTools)
}

// MergeToolsForRole returns the permitted tool definitions for either a parent session (role == "")
// or a child subagent role ("explorer", "coder", "verifier").
func MergeToolsForRole(role string, mcpTools []mcpclient.DiscoveredTool) []llm.ToolDefinition {
	builtins := BuiltinTools()
	if role != "" {
		var filtered []llm.ToolDefinition
		for _, t := range builtins {
			switch role {
			case "explorer", "verifier":
				if t.Name == "fs_patch" {
					continue
				}
			}
			filtered = append(filtered, t)
		}
		return filtered
	}

	subTools := SubagentTools()
	seen := make(map[string]bool, len(builtins)+len(subTools)+len(mcpTools))
	out := make([]llm.ToolDefinition, 0, len(builtins)+len(subTools)+len(mcpTools))
	for _, t := range builtins {
		seen[t.Name] = true
		out = append(out, t)
	}
	for _, t := range subTools {
		seen[t.Name] = true
		out = append(out, t)
	}
	for _, mt := range mcpTools {
		if seen[mt.FullName] {
			continue
		}
		seen[mt.FullName] = true
		desc := strings.TrimSpace(mt.Description)
		if desc == "" {
			desc = strings.TrimSpace(mt.Title)
		}
		if desc == "" {
			desc = mt.ToolName
		}
		out = append(out, llm.ToolDefinition{
			Name:        mt.FullName,
			Description: fmt.Sprintf("[MCP:%s] %s", mt.ServerName, desc),
			Parameters:  mt.InputSchema,
		})
	}
	return out
}

var winBridgeMutatingTools = map[string]bool{
	"win_focus_window": true,
	"win_click":        true,
	"win_type":         true,
}

var winBridgeReadOnlyTools = map[string]bool{
	"win_list_windows": true,
	"win_inspect_tree": true,
	"win_screenshot":   true,
}

func isWinBridgeTool(tool mcpclient.DiscoveredTool) bool {
	if strings.EqualFold(strings.TrimSpace(tool.ServerName), "win_bridge") {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(tool.ToolName))
	return winBridgeMutatingTools[name] || winBridgeReadOnlyTools[name]
}

// ClassifyMCPToolTier maps an MCP tool to Tier 0, 1, or 2.
// Default is Tier 1 unless DestructiveHint==true or server require_approval=="always" (Tier 2),
// or a user-configured server explicitly sets trust_readonly_annotations=true with ReadOnlyHint==true
// and OpenWorldHint==false (Tier 0).
// Desktop bridge tools (win_bridge) are never auto-bypassed to Tier 0, and mutating bridge tools
// (win_focus_window, win_click, win_type) always map to Tier 2.
func ClassifyMCPToolTier(tool mcpclient.DiscoveredTool) int {
	if strings.EqualFold(tool.RequireApproval, "always") {
		return TierElevated
	}
	if winBridgeMutatingTools[strings.ToLower(strings.TrimSpace(tool.ToolName))] {
		return TierElevated
	}
	if tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint {
		return TierElevated
	}
	if isWinBridgeTool(tool) {
		return TierWorkspaceWrite
	}
	if tool.TrustReadOnly &&
		tool.Source == config.MCPSourceUser &&
		tool.Annotations != nil &&
		tool.Annotations.ReadOnlyHint &&
		tool.Annotations.OpenWorldHint != nil &&
		!*tool.Annotations.OpenWorldHint {
		return TierReadOnly
	}
	return TierWorkspaceWrite
}

// ClassifyMCPToolCall produces a deterministic ToolClassification for an MCP tool call.
func ClassifyMCPToolCall(tool mcpclient.DiscoveredTool, rawArgs json.RawMessage) ToolClassification {
	tier := ClassifyMCPToolTier(tool)
	summary := fmt.Sprintf("MCP %s/%s", tool.ServerName, tool.ToolName)
	trimmed := strings.TrimSpace(string(rawArgs))
	if trimmed != "" && trimmed != "null" {
		var obj map[string]any
		if err := json.Unmarshal(rawArgs, &obj); err != nil {
			return ToolClassification{
				Tier:           TierElevated,
				SandboxProfile: "mcp:" + tool.ServerName,
				Summary:        summary + " (invalid arguments)",
				InvalidReason:  "invalid MCP arguments JSON: " + err.Error(),
			}
		}
	}
	return ToolClassification{
		Tier:           tier,
		SandboxProfile: "mcp:" + tool.ServerName,
		Summary:        summary,
	}
}

type execRunArgs struct {
	Argv           []string `json:"argv"`
	Cwd            string   `json:"cwd"`
	SandboxProfile string   `json:"sandboxProfile"`
	NetworkMode    string   `json:"networkMode"`
	AllowGitWrite  bool     `json:"allowGitWrite"`
	TimeoutMs      int64    `json:"timeoutMs"`
	MaxOutputBytes int64    `json:"maxOutputBytes"`
}

type fsPatchArgs struct {
	DryRun     bool                   `json:"dryRun"`
	Operations []ipc.FSPatchOperation `json:"operations"`
}

// ToolClassification holds the deterministic policy assessment for a proposed tool call.
type ToolClassification struct {
	Tier           int
	SandboxProfile string
	Summary        string
	Command        *string
	Paths          []string
	InvalidReason  string
}

// ClassifyToolCall deterministically maps a proposed tool call to Tier 0, 1, or 2.
func ClassifyToolCall(toolName string, rawArgs json.RawMessage, allowDegradedSandbox bool) ToolClassification {
	switch toolName {
	case "fs_list":
		var p ipc.FSListParams
		if trimmed := strings.TrimSpace(string(rawArgs)); trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return ToolClassification{
					Tier:          TierReadOnly,
					Summary:       "List workspace directory (invalid arguments)",
					InvalidReason: err.Error(),
				}
			}
		}
		target := strings.TrimSpace(p.Path)
		if target == "" {
			target = "."
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "read_only",
			Summary:        "List " + target,
			Paths:          []string{target},
		}
	case "fs_read":
		var p ipc.FSReadParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Read workspace file (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		if strings.TrimSpace(p.Path) == "" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Read workspace file (missing path)",
				InvalidReason: "fs_read requires non-empty path",
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "read_only",
			Summary:        "Read " + p.Path,
			Paths:          []string{p.Path},
		}
	case "fs_search":
		var p ipc.FSSearchParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Search workspace (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		if p.Query == "" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Search workspace (missing query)",
				InvalidReason: "fs_search requires non-empty query",
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "read_only",
			Summary:        "Search workspace for " + p.Query,
		}
	case "fs_patch":
		var p fsPatchArgs
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierElevated,
				Summary:       "Patch workspace files (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		if len(p.Operations) == 0 {
			return ToolClassification{
				Tier:          TierWorkspaceWrite,
				Summary:       "Patch workspace files (no operations)",
				InvalidReason: "fs_patch requires at least one operation",
			}
		}
		var paths []string
		tier := TierWorkspaceWrite
		for _, op := range p.Operations {
			if err := op.Validate(); err != nil {
				return ToolClassification{
					Tier:          TierElevated,
					Summary:       "Patch workspace files (invalid operation)",
					InvalidReason: err.Error(),
				}
			}
			if op.Path != "" {
				paths = append(paths, op.Path)
			}
			if op.NewPath != nil && *op.NewPath != "" {
				paths = append(paths, *op.NewPath)
			}
			if touchesGitDir(op.Path) || (op.NewPath != nil && touchesGitDir(*op.NewPath)) {
				tier = TierElevated
			}
		}
		summary := "Modify workspace files"
		if len(paths) > 0 {
			summary = "Patch " + strings.Join(paths, ", ")
		}
		return ToolClassification{
			Tier:           tier,
			SandboxProfile: "workspace_write",
			Summary:        summary,
			Paths:          paths,
		}
	case "exec_run":
		var p execRunArgs
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierElevated,
				Summary:       "Execute command (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		profile := p.SandboxProfile
		if profile == "" {
			profile = "workspace_write"
		}
		netMode := p.NetworkMode
		if netMode == "" {
			netMode = "deny"
		}
		cmdStr := strings.Join(p.Argv, " ")
		tier := TierWorkspaceWrite
		if allowDegradedSandbox ||
			profile == "unrestricted_host" ||
			netMode != "deny" ||
			p.AllowGitWrite ||
			isElevatedArgv(p.Argv) {
			tier = TierElevated
		} else if profile == "read_only" {
			tier = TierReadOnly
		}
		return ToolClassification{
			Tier:           tier,
			SandboxProfile: profile,
			Summary:        "Run command: " + cmdStr,
			Command:        &cmdStr,
		}
	case "agent_spawn":
		var p agentSpawnArgs
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Spawn subagent (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		role := strings.ToLower(strings.TrimSpace(p.Role))
		if role != "explorer" && role != "coder" && role != "verifier" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Spawn subagent (invalid role)",
				InvalidReason: fmt.Sprintf("invalid subagent role %q (expected explorer, coder, or verifier)", p.Role),
			}
		}
		if strings.TrimSpace(p.Goal) == "" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Spawn subagent (missing goal)",
				InvalidReason: "agent_spawn requires non-empty goal",
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "subagent",
			Summary:        fmt.Sprintf("Spawn %s subagent", role),
		}
	case "agent_status":
		var p agentStatusArgs
		if trimmed := strings.TrimSpace(string(rawArgs)); trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(rawArgs, &p); err != nil {
				return ToolClassification{
					Tier:          TierReadOnly,
					Summary:       "Check subagent status (invalid arguments)",
					InvalidReason: err.Error(),
				}
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "subagent",
			Summary:        "Check subagent status",
		}
	case "agent_cancel":
		var p agentCancelArgs
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Cancel subagent (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		if strings.TrimSpace(p.SubagentID) == "" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Cancel subagent (missing subagentId)",
				InvalidReason: "agent_cancel requires non-empty subagentId",
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "subagent",
			Summary:        "Cancel subagent " + p.SubagentID,
		}
	default:
		return ToolClassification{
			Tier:          TierElevated,
			Summary:       "Unknown tool: " + toolName,
			InvalidReason: "unknown tool " + toolName,
		}
	}
}

// ClassifyToolCallForRole applies role-specific restrictions on top of ClassifyToolCall
// so child subagents cannot exceed max_depth=1 or their assigned tool profile.
func ClassifyToolCallForRole(role, toolName string, rawArgs json.RawMessage, allowDegradedSandbox bool) ToolClassification {
	cls := ClassifyToolCall(toolName, rawArgs, allowDegradedSandbox)
	if role == "" {
		return cls
	}
	if toolName == "agent_spawn" || toolName == "agent_status" || toolName == "agent_cancel" {
		cls.Tier = TierElevated
		cls.InvalidReason = "subagent recursion depth limit reached (max_depth = 1)"
		return cls
	}
	if strings.HasPrefix(toolName, "mcp__") {
		cls.Tier = TierElevated
		cls.InvalidReason = fmt.Sprintf("%s subagent cannot invoke external MCP tools", role)
		return cls
	}
	if role == "explorer" {
		switch toolName {
		case "fs_patch":
			cls.Tier = TierElevated
			cls.InvalidReason = "explorer subagent is read-only and cannot call fs_patch"
		case "exec_run":
			var p execRunArgs
			if err := json.Unmarshal(rawArgs, &p); err == nil {
				if p.SandboxProfile != "" && p.SandboxProfile != "read_only" {
					cls.InvalidReason = "explorer subagent exec_run requires sandboxProfile=read_only"
				} else if p.NetworkMode != "" && p.NetworkMode != "deny" {
					cls.InvalidReason = "explorer subagent exec_run requires networkMode=deny"
				} else if p.AllowGitWrite {
					cls.InvalidReason = "explorer subagent exec_run cannot set allowGitWrite"
				} else if isElevatedArgv(p.Argv) {
					cls.InvalidReason = "explorer subagent cannot run elevated commands"
				} else if !allowDegradedSandbox {
					cls.Tier = TierReadOnly
					cls.SandboxProfile = "read_only"
				}
			}
		}
	} else if role == "verifier" && toolName == "fs_patch" {
		cls.Tier = TierElevated
		cls.InvalidReason = "verifier subagent is read-only and cannot call fs_patch"
	}
	return cls
}

// NeedsApproval determines whether the tool call must pause for human approval.
func NeedsApproval(tier int, approvalPolicy string, hasSessionGrant bool) bool {
	if tier <= TierReadOnly {
		return false
	}
	if tier >= TierElevated {
		return true
	}
	// Tier 1 (workspace-write)
	switch strings.ToLower(strings.TrimSpace(approvalPolicy)) {
	case "auto", "workspace-write":
		return false
	default:
		// "ask" or "tiered-default"
		return !hasSessionGrant
	}
}

// NormalizeApprovalDecision validates and canonicalizes approval decision strings.
func NormalizeApprovalDecision(decision string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(decision)) {
	case "allow_once", "approve", "approved", "allow":
		return "allow_once", true
	case "allow_session":
		return "allow_session", true
	case "deny", "denied", "reject", "rejected":
		return "deny", true
	default:
		return "", false
	}
}

func touchesGitDir(rel string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(rel)))
	return clean == ".git" ||
		strings.HasPrefix(clean, ".git/") ||
		strings.HasSuffix(clean, "/.git") ||
		strings.Contains(clean, "/.git/")
}

var elevatedBinaries = map[string]bool{
	"sudo": true, "su": true, "doas": true, "pkexec": true,
	"chmod": true, "chown": true, "mount": true, "umount": true, "chroot": true,
	"curl": true, "wget": true, "nc": true, "ncat": true, "netcat": true,
	"socat": true, "ssh": true, "scp": true, "sftp": true, "rsync": true,
	"ftp": true, "telnet": true, "nmap": true,
}

func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a == "--" {
			if i+1 < len(args) {
				return strings.ToLower(args[i+1])
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			// Skip value-bearing flags like -C <path>, -c <k=v>, --git-dir <dir>, --work-tree <dir>.
			switch a {
			case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path":
				i++
			}
			continue
		}
		return strings.ToLower(a)
	}
	return ""
}

func isShellCFlag(flag string) bool {
	if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "--") || len(flag) < 2 {
		return false
	}
	return strings.ContainsRune(flag[1:], 'c')
}

func isElevatedArgv(argv []string) bool {
	if len(argv) == 0 {
		return true
	}
	bin := strings.ToLower(filepath.Base(argv[0]))
	if elevatedBinaries[bin] {
		return true
	}
	if bin == "git" {
		switch gitSubcommand(argv[1:]) {
		case "push", "commit", "remote", "config", "fetch", "pull", "clone":
			return true
		}
	}
	if (bin == "npm" || bin == "pnpm" || bin == "yarn") && len(argv) > 1 {
		switch strings.ToLower(argv[1]) {
		case "install", "i", "add", "publish":
			return true
		}
	}
	if (bin == "pip" || bin == "pip3") && len(argv) > 1 && strings.ToLower(argv[1]) == "install" {
		return true
	}
	if bin == "cargo" && len(argv) > 1 {
		switch strings.ToLower(argv[1]) {
		case "fetch", "install", "publish":
			return true
		}
	}
	if bin == "go" && len(argv) > 1 {
		switch strings.ToLower(argv[1]) {
		case "get", "install":
			return true
		}
	}
	if bin == "rm" {
		joined := strings.Join(argv[1:], " ")
		if strings.Contains(joined, " /") || (strings.HasSuffix(joined, "/") && strings.Contains(joined, "-rf")) {
			return true
		}
	}
	// Inspect inline shell commands (`sh -c "..."`, `bash -ec "..."`, etc.).
	if (bin == "sh" || bin == "bash" || bin == "zsh" || bin == "dash") && len(argv) >= 3 {
		for i := 1; i < len(argv)-1; i++ {
			if isShellCFlag(argv[i]) {
				normalized := strings.Join(strings.Fields(strings.ToLower(argv[i+1])), " ")
				for _, pat := range []string{
					"sudo ", "curl ", "wget ", "git push", "git commit",
					"git config", "git remote", "npm install", "pip install",
					"cargo fetch", "go get", "rm -rf /",
				} {
					if strings.Contains(normalized, pat) {
						return true
					}
				}
			}
		}
	}
	return false
}
