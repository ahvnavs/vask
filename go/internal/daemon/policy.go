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

// MergeTools combines built-in runner tools with active MCP tools.
func MergeTools(mcpTools []mcpclient.DiscoveredTool) []llm.ToolDefinition {
	base := BuiltinTools()
	if len(mcpTools) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(mcpTools))
	for _, t := range base {
		seen[t.Name] = true
	}
	out := make([]llm.ToolDefinition, len(base), len(base)+len(mcpTools))
	copy(out, base)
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

// ClassifyMCPToolTier maps an MCP tool to Tier 0, 1, or 2.
// Default is Tier 1 unless DestructiveHint==true or server require_approval=="always" (Tier 2),
// or a user-configured server explicitly sets trust_readonly_annotations=true with ReadOnlyHint==true
// and OpenWorldHint==false (Tier 0).
func ClassifyMCPToolTier(tool mcpclient.DiscoveredTool) int {
	if strings.EqualFold(tool.RequireApproval, "always") {
		return TierElevated
	}
	if tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint {
		return TierElevated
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
		}
		return ToolClassification{
			Tier:           tier,
			SandboxProfile: profile,
			Summary:        "Run command: " + cmdStr,
			Command:        &cmdStr,
		}
	default:
		return ToolClassification{
			Tier:          TierElevated,
			Summary:       "Unknown tool: " + toolName,
			InvalidReason: "unknown tool " + toolName,
		}
	}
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
