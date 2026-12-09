package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vask-ai/vask/internal/config"
	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/llm"
	"github.com/vask-ai/vask/internal/mcpclient"
	"github.com/vask-ai/vask/internal/store"
)

const (
	TierReadOnly       = 0
	TierWorkspaceWrite = 1
	TierElevated       = 2
)

// BuiltinTools returns compact JSON Schema definitions for the built-in runner tools.
func BuiltinTools() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        "fs_list",
			Description: "List workspace files and directories.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Relative dir (default '.')"},"depth":{"type":"integer","description":"Max depth (default 2, max 4)"},"maxEntries":{"type":"integer"}}}`),
		},
		{
			Name:        "fs_read",
			Description: "Read a workspace file.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Relative file path"},"startLine":{"type":"integer"},"endLine":{"type":"integer"},"maxBytes":{"type":"integer"}},"required":["path"]}`),
		},
		{
			Name:        "fs_search",
			Description: "Search workspace files by regex or literal.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"mode":{"type":"string","enum":["regex","literal"]},"glob":{"type":"string"},"caseSensitive":{"type":"boolean"},"maxResults":{"type":"integer"},"includeHidden":{"type":"boolean"}},"required":["query"]}`),
		},
		{
			Name:        "fs_rag_search",
			Description: "Search indexed workspace code and docs using SQLite FTS5 BM25 ranking.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"pathPrefix":{"type":"string","description":"Optional relative directory/file prefix"},"limit":{"type":"integer","description":"Max snippets (default 8, max 20)"}},"required":["query"]}`),
		},
		{
			Name:        "fs_patch",
			Description: "Create, replace hunks in, rename, or delete workspace files atomically.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"dryRun":{"type":"boolean"},"operations":{"type":"array","items":{"type":"object","properties":{"op":{"type":"string","enum":["create","replace","delete","rename"]},"path":{"type":"string"},"newPath":{"type":"string"},"expectedSha256":{"type":"string"},"content":{"type":"string"},"hunks":{"type":"array","items":{"type":"object","properties":{"oldStart":{"type":"integer"},"oldLines":{"type":"integer"},"oldText":{"type":"string"},"newText":{"type":"string"}},"required":["oldStart","oldLines","oldText","newText"]}}},"required":["op","path"]}}},"required":["operations"]}`),
		},
		{
			Name:        "exec_run",
			Description: "Run a command in the workspace sandbox.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"argv":{"type":"array","items":{"type":"string"}},"cwd":{"type":"string","description":"Relative dir (default '.')"},"sandboxProfile":{"type":"string","enum":["read_only","workspace_write","unrestricted_host"]},"networkMode":{"type":"string","enum":["deny","localhost_only","allow"]},"allowGitWrite":{"type":"boolean"},"timeoutMs":{"type":"integer"},"maxOutputBytes":{"type":"integer"}},"required":["argv"]}`),
		},
	}
}

// SubagentTools returns compact JSON Schema definitions for built-in subagent orchestration tools.
func SubagentTools() []llm.ToolDefinition {
	return []llm.ToolDefinition{
		{
			Name:        "agent_spawn",
			Description: "Spawn a child subagent (explorer=read-only, coder=write, verifier=read-only+tests; max depth 1).",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"role":{"type":"string","enum":["explorer","coder","verifier"]},"goal":{"type":"string"},"wait":{"type":"boolean"}},"required":["role","goal"]}`),
		},
		{
			Name:        "agent_status",
			Description: "Check status and summary of spawned subagents.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"subagentId":{"type":"string"}}}`),
		},
		{
			Name:        "agent_cancel",
			Description: "Cancel a running subagent.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"subagentId":{"type":"string"},"reason":{"type":"string"}},"required":["subagentId"]}`),
		},
	}
}

// ToolSelectionOptions controls which optional tool groups (subagents, MCP servers)
// are attached to an LLM request alongside the 5 core workspace tools.
type ToolSelectionOptions struct {
	Mode            string // "code" (default), "plan", "architect", or "ask"
	Role            string
	ToolScope       string // "core_tools_first" (default), "core", or "all"
	ExposeMCPTools  string // "auto" (default), "always", or "never"
	IsLocalProvider bool
	HasPriorHistory bool
	Prompt          string
	HasAttachments  bool
	Step            int
	WithMCP         bool
	WithSubagents   bool
	MCPUsed         bool
	SubagentUsed    bool
}

// ToolSelectionResult returns the selected tool definitions and which optional groups were attached.
type ToolSelectionResult struct {
	Tools             []llm.ToolDefinition
	ActiveMCPTools    []mcpclient.DiscoveredTool
	IncludedMCP       bool
	IncludedSubagents bool
}

// MergeTools combines built-in runner tools, subagent tools, and active MCP tools for a parent session.
func MergeTools(mcpTools []mcpclient.DiscoveredTool) []llm.ToolDefinition {
	return MergeToolsForRole("", mcpTools)
}

// MergeToolsForRole returns the permitted tool definitions for either a parent session (role == "")
// or a child subagent role ("explorer", "coder", "verifier").
func MergeToolsForRole(role string, mcpTools []mcpclient.DiscoveredTool) []llm.ToolDefinition {
	return SelectToolsForTurn(ToolSelectionOptions{
		Role:      role,
		ToolScope: config.ToolScopeAll,
	}, mcpTools).Tools
}

// SelectToolsForTurn builds the active tool schema list for a turn according to role and tool_scope.
// The 5 core workspace tools (fs_list, fs_read, fs_search, fs_patch, exec_run) are always active for
// parent sessions, while subagent and MCP schemas are attached lazily when tool_scope is
// "core_tools_first" (or omitted when tool_scope is "core") unless explicitly requested or used.
func SelectToolsForTurn(opts ToolSelectionOptions, mcpTools []mcpclient.DiscoveredTool) ToolSelectionResult {
	builtins := BuiltinTools()
	if config.IsReadOnlyMode(opts.Mode) {
		filtered := make([]llm.ToolDefinition, 0, 4)
		for _, t := range builtins {
			if isReadOnlyModeTool(t.Name) {
				filtered = append(filtered, t)
			}
		}
		sort.Slice(filtered, func(i, j int) bool {
			return filtered[i].Name < filtered[j].Name
		})
		return ToolSelectionResult{Tools: filtered}
	}
	if opts.Role != "" {
		var filtered []llm.ToolDefinition
		for _, t := range builtins {
			switch opts.Role {
			case "explorer", "verifier":
				if t.Name == "fs_patch" {
					continue
				}
			}
			filtered = append(filtered, t)
		}
		return ToolSelectionResult{Tools: filtered}
	}

	scope, ok := config.NormalizeToolScope(opts.ToolScope)
	if !ok {
		scope = config.DefaultToolScope
	}
	exposeMCP, ok := config.NormalizeExposeMCPTools(opts.ExposeMCPTools)
	if !ok {
		exposeMCP = config.DefaultExposeMCPTools
	}

	// On local providers using core_tools_first, skip attaching tool schemas on initial pure
	// conversational turns (e.g. "hi", "thanks") when no prior turns, tools, or attachments exist.
	if opts.IsLocalProvider &&
		scope == config.ToolScopeCoreToolsFirst &&
		opts.Step == 0 &&
		!opts.HasPriorHistory &&
		!opts.HasAttachments &&
		!opts.WithMCP &&
		!opts.WithSubagents &&
		!opts.MCPUsed &&
		!opts.SubagentUsed &&
		IsConversationalGreeting(opts.Prompt) {
		return ToolSelectionResult{}
	}

	var includeSubagents, includeMCP bool
	switch scope {
	case config.ToolScopeAll:
		includeSubagents = true
	case config.ToolScopeCore:
		includeSubagents = opts.WithSubagents || opts.SubagentUsed
	default: // config.ToolScopeCoreToolsFirst
		includeSubagents = opts.WithSubagents || opts.SubagentUsed || PromptMentionsSubagents(opts.Prompt)
	}

	switch {
	case opts.WithMCP:
		includeMCP = len(mcpTools) > 0
	case exposeMCP == config.ExposeMCPNever:
		includeMCP = false
	case exposeMCP == config.ExposeMCPAlways && scope != config.ToolScopeCore:
		includeMCP = len(mcpTools) > 0
	case scope == config.ToolScopeAll:
		includeMCP = len(mcpTools) > 0
	case scope == config.ToolScopeCore:
		includeMCP = len(mcpTools) > 0 && opts.MCPUsed
	default: // config.ToolScopeCoreToolsFirst + ExposeMCPAuto
		includeMCP = len(mcpTools) > 0 && (opts.MCPUsed || PromptMentionsMCP(opts.Prompt, mcpTools))
	}

	capHint := len(builtins)
	if includeSubagents {
		capHint += 3
	}
	if includeMCP {
		capHint += len(mcpTools)
	}
	seen := make(map[string]bool, capHint)
	out := make([]llm.ToolDefinition, 0, capHint)
	for _, t := range builtins {
		seen[t.Name] = true
		out = append(out, t)
	}
	if includeSubagents {
		for _, t := range SubagentTools() {
			if seen[t.Name] {
				continue
			}
			seen[t.Name] = true
			out = append(out, t)
		}
	}
	var activeMCP []mcpclient.DiscoveredTool
	attachedMCP := false
	if includeMCP {
		activeMCP = make([]mcpclient.DiscoveredTool, 0, len(mcpTools))
		for _, mt := range mcpTools {
			if seen[mt.FullName] {
				continue
			}
			seen[mt.FullName] = true
			attachedMCP = true
			activeMCP = append(activeMCP, mt)
			desc := strings.Join(strings.Fields(mt.Description), " ")
			if desc == "" {
				desc = strings.Join(strings.Fields(mt.Title), " ")
			}
			if desc == "" {
				desc = mt.ToolName
			}
			const maxMCPDescBytes = 200
			if len(desc) > maxMCPDescBytes {
				desc = truncateUTF8(desc, maxMCPDescBytes-3) + "..."
			}
			out = append(out, llm.ToolDefinition{
				Name:        mt.FullName,
				Description: fmt.Sprintf("[MCP:%s] %s", mt.ServerName, desc),
				Parameters:  mt.InputSchema,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	sort.Slice(activeMCP, func(i, j int) bool {
		return activeMCP[i].FullName < activeMCP[j].FullName
	})
	return ToolSelectionResult{
		Tools:             out,
		ActiveMCPTools:    activeMCP,
		IncludedMCP:       attachedMCP,
		IncludedSubagents: includeSubagents,
	}
}

var conversationalGreetings = map[string]bool{
	"hi":                  true,
	"hi there":            true,
	"hello":               true,
	"hello there":         true,
	"hey":                 true,
	"hey there":           true,
	"hiya":                true,
	"howdy":               true,
	"yo":                  true,
	"greetings":           true,
	"sup":                 true,
	"good morning":        true,
	"good afternoon":      true,
	"good evening":        true,
	"good night":          true,
	"thanks":              true,
	"thank you":           true,
	"thx":                 true,
	"ty":                  true,
	"thanks a lot":        true,
	"thank you very much": true,
	"ok":                  true,
	"okay":                true,
	"cool":                true,
	"great":               true,
	"sounds good":         true,
	"got it":              true,
	"bye":                 true,
	"goodbye":             true,
	"see you":             true,
	"later":               true,
	"how are you":         true,
	"who are you":         true,
	"what are you":        true,
	"what can you do":     true,
}

// IsConversationalGreeting reports whether prompt is a short pure greeting or
// conversational pleasantry with no workspace, file, code, or tool intent.
func IsConversationalGreeting(prompt string) bool {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" || len(trimmed) > 64 {
		return false
	}
	if strings.ContainsAny(trimmed, `/\`+"`"+`_`) {
		return false
	}
	lower := strings.ToLower(trimmed)
	normalized := strings.Join(strings.Fields(lower), " ")
	normalized = strings.TrimRight(normalized, "!.?,;:")
	normalized = strings.TrimSpace(normalized)
	if normalized == "" || strings.Contains(normalized, ".") {
		return false
	}
	if conversationalGreetings[normalized] {
		return true
	}
	if strings.HasSuffix(normalized, " vask") {
		base := strings.TrimSpace(strings.TrimSuffix(normalized, " vask"))
		base = strings.TrimRight(base, ",")
		base = strings.TrimSpace(base)
		return conversationalGreetings[base]
	}
	return false
}

// ResolveTurnToolCall resolves a model-proposed tool name against the current turn's active
// built-in, subagent, and MCP tools. Unprefixed MCP short names (e.g. "win_list_windows")
// resolve cleanly when exactly one active MCP tool matches; ambiguous short names return
// an explicit error reason.
func ResolveTurnToolCall(
	rawName string,
	activeTools []llm.ToolDefinition,
	activeMCPTools []mcpclient.DiscoveredTool,
	subagentRole string,
) (resolvedName string, matchedMCP *mcpclient.DiscoveredTool, ambiguousReason string) {
	name := strings.TrimSpace(rawName)
	if name == "" {
		return "", nil, ""
	}
	if subagentRole == "" && strings.HasPrefix(name, "mcp__") {
		for i := range activeMCPTools {
			if activeMCPTools[i].FullName == name {
				mt := activeMCPTools[i]
				return mt.FullName, &mt, ""
			}
		}
		return name, nil, ""
	}
	for _, t := range activeTools {
		if t.Name == name {
			return name, nil, ""
		}
	}
	if _, isBuiltin := builtinSchemaByTool[name]; isBuiltin {
		return name, nil, ""
	}
	if subagentRole != "" || len(activeMCPTools) == 0 {
		return name, nil, ""
	}

	var matches []mcpclient.DiscoveredTool
	for _, mt := range activeMCPTools {
		if mt.ToolName == name {
			matches = append(matches, mt)
		}
	}
	if len(matches) == 1 {
		mt := matches[0]
		return mt.FullName, &mt, ""
	}
	if len(matches) > 1 {
		names := make([]string, len(matches))
		for i, mt := range matches {
			names[i] = mt.FullName
		}
		sort.Strings(names)
		return name, nil, fmt.Sprintf(
			"ambiguous MCP tool short name %q matches multiple active tools (%s); use the full mcp__<server>__<tool> name",
			name,
			strings.Join(names, ", "),
		)
	}
	return name, nil, ""
}

// RecoverOpenAICompatFallbackToolCall attempts safe fallback tool-call recovery when an
// openai_compat step returns zero structured tool_calls and plain assistant text is a single
// clean JSON object matching an active tool in the current turn.
func RecoverOpenAICompatFallbackToolCall(
	assistantText string,
	activeTools []llm.ToolDefinition,
	activeMCPTools []mcpclient.DiscoveredTool,
	subagentRole string,
) (llm.ToolCall, bool) {
	if len(activeTools) == 0 {
		return llm.ToolCall{}, false
	}
	tc, ok := llm.ParseFallbackToolCall(assistantText)
	if !ok {
		return llm.ToolCall{}, false
	}

	activeSet := make(map[string]bool, len(activeTools))
	for _, t := range activeTools {
		activeSet[t.Name] = true
	}

	resolved, _, ambigErr := ResolveTurnToolCall(tc.Name, activeTools, activeMCPTools, subagentRole)
	if ambigErr != "" {
		// Convert ambiguous short name into a ToolCall so handleToolCall rejects it clearly
		// without executing anything.
		if tc.ID == "" {
			tc.ID = store.NewID("call")
		}
		return tc, true
	}
	if !activeSet[resolved] {
		return llm.ToolCall{}, false
	}
	tc.Name = resolved
	if tc.ID == "" {
		tc.ID = store.NewID("call")
	}
	return tc, true
}

var mcpPromptTokens = map[string]bool{
	"mcp":         true,
	"desktop":     true,
	"window":      true,
	"windows":     true,
	"gui":         true,
	"uia":         true,
	"screenshot":  true,
	"screenshots": true,
	"hwnd":        true,
	"notepad":     true,
	"calculator":  true,
	"click":       true,
	"win_bridge":  true,
	"win-bridge":  true,
}

var mcpPromptPhrases = []string{
	"mcp__",
	"/mcp",
	"ui automation",
	"screen shot",
	"inspect tree",
	"list windows",
	"focus window",
	"win_bridge",
	"win-bridge",
}

var subagentPromptTokens = map[string]bool{
	"subagent":     true,
	"subagents":    true,
	"sub-agent":    true,
	"sub-agents":   true,
	"agent_spawn":  true,
	"agent_status": true,
	"agent_cancel": true,
	"delegate":     true,
	"delegation":   true,
	"agents":       true,
}

var subagentPromptPhrases = []string{
	"subagent",
	"sub-agent",
	"spawn agent",
	"spawn an agent",
	"child agent",
	"explorer agent",
	"coder agent",
	"verifier agent",
	"parallel agent",
	"background agent",
	"multi-agent",
}

func tokenizePromptWords(lowerPrompt string) map[string]bool {
	tokens := make(map[string]bool)
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens[cur.String()] = true
			cur.Reset()
		}
	}
	for i := 0; i < len(lowerPrompt); i++ {
		c := lowerPrompt[i]
		isWord := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if isWord {
			cur.WriteByte(c)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// PromptMentionsMCP reports whether prompt explicitly asks for MCP, desktop/Windows GUI automation,
// or references a configured MCP server/tool name.
func PromptMentionsMCP(prompt string, mcpTools []mcpclient.DiscoveredTool) bool {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	normalized := strings.Join(strings.Fields(lower), " ")
	for _, phrase := range mcpPromptPhrases {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	tokens := tokenizePromptWords(lower)
	for tok := range tokens {
		if mcpPromptTokens[tok] {
			return true
		}
	}
	for _, mt := range mcpTools {
		if mt.FullName != "" && strings.Contains(lower, strings.ToLower(mt.FullName)) {
			return true
		}
		if len(mt.ToolName) >= 4 && tokens[strings.ToLower(mt.ToolName)] {
			return true
		}
		if srv := strings.ToLower(strings.TrimSpace(mt.ServerName)); len(srv) >= 3 && tokens[srv] {
			return true
		}
	}
	return false
}

// PromptMentionsSubagents reports whether prompt references subagent orchestration or delegation.
func PromptMentionsSubagents(prompt string) bool {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	normalized := strings.Join(strings.Fields(lower), " ")
	for _, phrase := range subagentPromptPhrases {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	tokens := tokenizePromptWords(lower)
	for tok := range tokens {
		if subagentPromptTokens[tok] {
			return true
		}
	}
	return false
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
	rawArgs = normalizeToolCallArgsWithSchema(rawArgs, tool.InputSchema)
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
	rawArgs = normalizeToolCallArgsForTool(toolName, rawArgs)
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
	case "fs_rag_search":
		var p struct {
			Query      string `json:"query"`
			PathPrefix string `json:"pathPrefix"`
			Limit      int    `json:"limit"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Search workspace RAG index (invalid arguments)",
				InvalidReason: err.Error(),
			}
		}
		if strings.TrimSpace(p.Query) == "" {
			return ToolClassification{
				Tier:          TierReadOnly,
				Summary:       "Search workspace RAG index (missing query)",
				InvalidReason: "fs_rag_search requires non-empty query",
			}
		}
		return ToolClassification{
			Tier:           TierReadOnly,
			SandboxProfile: "read_only",
			Summary:        "RAG search for " + p.Query,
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

// isReadOnlyModeTool reports whether toolName is permitted in strictly read-only agent modes
// (plan, architect, ask).
func isReadOnlyModeTool(toolName string) bool {
	switch toolName {
	case "fs_list", "fs_read", "fs_search", "fs_rag_search":
		return true
	default:
		return false
	}
}

// ClassifyToolCallForMode enforces both subagent role boundaries and session mode restrictions.
// In read-only modes (plan, architect, ask), only fs_list, fs_read, fs_search, and fs_rag_search
// are allowed; any write, exec, subagent, or external MCP tool is deterministically rejected.
func ClassifyToolCallForMode(mode, role, toolName string, rawArgs json.RawMessage, allowDegradedSandbox bool) ToolClassification {
	cls := ClassifyToolCallForRole(role, toolName, rawArgs, allowDegradedSandbox)
	if config.IsReadOnlyMode(mode) && !isReadOnlyModeTool(toolName) {
		cls.Tier = TierElevated
		cls.InvalidReason = fmt.Sprintf("mode %q is strictly read-only and cannot invoke %s", mode, toolName)
	}
	return cls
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

var builtinSchemaByTool = func() map[string]json.RawMessage {
	m := make(map[string]json.RawMessage)
	for _, t := range BuiltinTools() {
		m[t.Name] = t.Parameters
	}
	for _, t := range SubagentTools() {
		m[t.Name] = t.Parameters
	}
	return m
}()

var preservedStringArgFields = map[string]bool{
	"path":           true,
	"newpath":        true,
	"expectedsha256": true,
	"content":        true,
	"oldtext":        true,
	"newtext":        true,
	"op":             true,
	"query":          true,
	"pathprefix":     true,
	"pattern":        true,
	"mode":           true,
	"glob":           true,
	"argv":           true,
	"cwd":            true,
	"command":        true,
	"sandboxprofile": true,
	"networkmode":    true,
	"role":           true,
	"goal":           true,
	"subagentid":     true,
	"reason":         true,
	"hwnd":           true,
	"elementid":      true,
	"button":         true,
	"text":           true,
	"keys":           true,
	"name":           true,
	"title":          true,
	"description":    true,
	"url":            true,
}

// normalizeToolCallArgs recursively coerces stringified base-10 integers and booleans
// (e.g. "2" -> 2, "true" -> true) while preserving string fields like path, pattern,
// command, and text as strings.
func normalizeToolCallArgs(raw json.RawMessage) json.RawMessage {
	return normalizeToolCallArgsWithSchema(raw, nil)
}

func normalizeToolCallArgsForTool(toolName string, raw json.RawMessage, mcpSchema ...json.RawMessage) json.RawMessage {
	if len(mcpSchema) > 0 && len(bytes.TrimSpace(mcpSchema[0])) > 0 {
		return normalizeToolCallArgsWithSchema(raw, mcpSchema[0])
	}
	if schema, ok := builtinSchemaByTool[toolName]; ok {
		return normalizeToolCallArgsWithSchema(raw, schema)
	}
	return normalizeToolCallArgsWithSchema(raw, nil)
}

func normalizeToolCallArgsWithSchema(raw json.RawMessage, schema json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return raw
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return raw
	}

	var schemaNode map[string]any
	if len(bytes.TrimSpace(schema)) > 0 {
		_ = json.Unmarshal(schema, &schemaNode)
	}

	normalized := normalizeArgValue(parsed, schemaNode, "")
	out, err := json.Marshal(normalized)
	if err != nil {
		return raw
	}
	return json.RawMessage(out)
}

func normalizeArgValue(val any, schemaNode map[string]any, fieldKey string) any {
	switch v := val.(type) {
	case map[string]any:
		var props map[string]any
		var addlSchema map[string]any
		if schemaNode != nil {
			props, _ = schemaNode["properties"].(map[string]any)
			addlSchema, _ = schemaNode["additionalProperties"].(map[string]any)
		}
		out := make(map[string]any, len(v))
		for k, elem := range v {
			var childSchema map[string]any
			if props != nil {
				childSchema, _ = props[k].(map[string]any)
			}
			if childSchema == nil && addlSchema != nil {
				childSchema = addlSchema
			}
			out[k] = normalizeArgValue(elem, childSchema, k)
		}
		return out

	case []any:
		var itemsSchema map[string]any
		if schemaNode != nil {
			itemsSchema, _ = schemaNode["items"].(map[string]any)
		}
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = normalizeArgValue(elem, itemsSchema, fieldKey)
		}
		return out

	case string:
		return coerceStringArg(v, schemaNode, fieldKey)

	default:
		return val
	}
}

func coerceStringArg(s string, schemaNode map[string]any, fieldKey string) any {
	if schemaNode != nil {
		allowsInt, allowsNum, allowsBool, allowsStr := schemaAllowedTypes(schemaNode)
		if allowsStr && !allowsInt && !allowsNum && !allowsBool {
			return s
		}
		if allowsInt {
			if num, ok := parseBase10IntNumber(s); ok {
				return num
			}
		}
		if allowsNum {
			if num, ok := parseJSONNumber(s); ok {
				return num
			}
		}
		if allowsBool {
			if b, ok := parseBoolString(s); ok {
				return b
			}
		}
		return s
	}

	// Fallback heuristic when no schema is supplied: preserve known string fields and array items.
	if fieldKey == "" || preservedStringArgFields[strings.ToLower(strings.TrimSpace(fieldKey))] {
		return s
	}
	if num, ok := parseBase10IntNumber(s); ok {
		return num
	}
	if b, ok := parseBoolString(s); ok {
		return b
	}
	return s
}

func schemaAllowedTypes(node map[string]any) (allowsInt, allowsNum, allowsBool, allowsStr bool) {
	markType := func(t string) {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "integer":
			allowsInt = true
		case "number":
			allowsNum = true
		case "boolean":
			allowsBool = true
		case "string":
			allowsStr = true
		}
	}
	switch tv := node["type"].(type) {
	case string:
		markType(tv)
	case []any:
		for _, item := range tv {
			if s, ok := item.(string); ok {
				markType(s)
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches, ok := node[key].([]any); ok {
			for _, br := range branches {
				if bm, ok := br.(map[string]any); ok {
					bi, bn, bb, bs := schemaAllowedTypes(bm)
					allowsInt = allowsInt || bi
					allowsNum = allowsNum || bn
					allowsBool = allowsBool || bb
					allowsStr = allowsStr || bs
				}
			}
		}
	}
	return allowsInt, allowsNum, allowsBool, allowsStr
}

func parseBase10IntNumber(s string) (json.Number, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	digits := trimmed
	if digits[0] == '-' {
		digits = digits[1:]
	}
	if digits == "" {
		return "", false
	}
	if len(digits) > 1 && digits[0] == '0' {
		return "", false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", false
		}
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return "", false
	}
	return json.Number(strconv.FormatInt(n, 10)), true
}

func parseJSONNumber(s string) (json.Number, bool) {
	if num, ok := parseBase10IntNumber(s); ok {
		return num, true
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return "", false
	}
	return json.Number(trimmed), true
}

func parseBoolString(s string) (bool, bool) {
	trimmed := strings.TrimSpace(s)
	if strings.EqualFold(trimmed, "true") {
		return true, true
	}
	if strings.EqualFold(trimmed, "false") {
		return false, true
	}
	return false, false
}
