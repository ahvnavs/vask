package ipc

import "encoding/json"

// DaemonPingParams is the params payload for `daemon.ping`.
type DaemonPingParams struct{}

// DaemonPingResult is the result payload for `daemon.ping`.
type DaemonPingResult struct {
	OK       bool  `json:"ok"`
	UptimeMs int64 `json:"uptimeMs"`
}

// AuthStatusParams is the params payload for `auth.status`.
type AuthStatusParams struct{}

// AuthStatusResult is the result payload for `auth.status`.
type AuthStatusResult struct {
	Locked              bool     `json:"locked"`
	Mode                string   `json:"mode"`
	ConfiguredProviders []string `json:"configuredProviders"`
}

// MarshalJSON ensures nil ConfiguredProviders serializes as `[]`.
func (r AuthStatusResult) MarshalJSON() ([]byte, error) {
	type alias AuthStatusResult
	out := alias(r)
	if out.ConfiguredProviders == nil {
		out.ConfiguredProviders = []string{}
	}
	return json.Marshal(out)
}

// AuthLockParams is the params payload for `auth.lock`.
type AuthLockParams struct {
	Passphrase string `json:"passphrase,omitempty"`
}

// AuthLockResult is the result payload for `auth.lock`.
type AuthLockResult struct {
	Locked bool   `json:"locked"`
	Mode   string `json:"mode"`
}

// AuthUnlockParams is the params payload for `auth.unlock`.
type AuthUnlockParams struct {
	Passphrase string `json:"passphrase"`
}

// AuthUnlockResult is the result payload for `auth.unlock`.
type AuthUnlockResult struct {
	Unlocked bool `json:"unlocked"`
}

// SecretSetParams is the params payload for `secret.set` / `auth.set`.
type SecretSetParams struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// SecretSetResult is the result payload for `secret.set` / `auth.set`.
type SecretSetResult struct {
	Stored bool `json:"stored"`
}

// SessionCreateParams is the params payload for `session.create`.
type SessionCreateParams struct {
	WorkspaceRoot   string `json:"workspaceRoot"`
	ProviderProfile string `json:"providerProfile,omitempty"`
	Model           string `json:"model,omitempty"`
	Mode            string `json:"mode,omitempty"`
	ApprovalPolicy  string `json:"approvalPolicy,omitempty"`
	Title           string `json:"title,omitempty"`
}

// SessionCreateResult is the result payload for `session.create`.
type SessionCreateResult struct {
	SessionID       string `json:"sessionId"`
	Status          string `json:"status"`
	LastSeq         int64  `json:"lastSeq"`
	ProviderProfile string `json:"providerProfile,omitempty"`
	Model           string `json:"model,omitempty"`
	Mode            string `json:"mode,omitempty"`
	ApprovalPolicy  string `json:"approvalPolicy,omitempty"`
}

// SessionListParams is the params payload for `session.list`.
type SessionListParams struct {
	Limit  int    `json:"limit,omitempty"`
	Status string `json:"status,omitempty"`
}

// SessionSummary represents a session item returned by `session.list`.
type SessionSummary struct {
	SessionID     string `json:"sessionId"`
	Title         string `json:"title"`
	WorkspaceRoot string `json:"workspaceRoot"`
	Status        string `json:"status"`
	LastSeq       int64  `json:"lastSeq"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// SessionListResult is the result payload for `session.list`.
type SessionListResult struct {
	Sessions []SessionSummary `json:"sessions"`
}

// MarshalJSON ensures nil Sessions serializes as `[]`.
func (r SessionListResult) MarshalJSON() ([]byte, error) {
	type alias SessionListResult
	out := alias(r)
	if out.Sessions == nil {
		out.Sessions = []SessionSummary{}
	}
	return json.Marshal(out)
}

// SessionAttachParams is the params payload for `session.attach`.
type SessionAttachParams struct {
	SessionID string `json:"sessionId"`
	AfterSeq  int64  `json:"afterSeq"`
	Subscribe *bool  `json:"subscribe,omitempty"`
}

// PendingApprovalSummary represents an unresolved approval returned by `session.attach`.
type PendingApprovalSummary struct {
	ApprovalID   string   `json:"approvalId"`
	SessionID    string   `json:"sessionId,omitempty"`
	SubagentID   string   `json:"subagentId,omitempty"`
	SubagentRole string   `json:"subagentRole,omitempty"`
	TurnID       string   `json:"turnId"`
	CallID       string   `json:"callId"`
	Tool         string   `json:"tool"`
	Tier         int      `json:"tier"`
	Summary      string   `json:"summary"`
	Command      *string  `json:"command,omitempty"`
	Paths        []string `json:"paths,omitempty"`
}

// SessionAttachResult is the result payload for `session.attach`.
type SessionAttachResult struct {
	SessionID        string                   `json:"sessionId"`
	Status           string                   `json:"status"`
	LastSeq          int64                    `json:"lastSeq"`
	PendingApprovals []PendingApprovalSummary `json:"pendingApprovals"`
	ProviderProfile  string                   `json:"providerProfile,omitempty"`
	Model            string                   `json:"model,omitempty"`
	Mode             string                   `json:"mode,omitempty"`
	ApprovalPolicy   string                   `json:"approvalPolicy,omitempty"`
}

// MarshalJSON ensures nil PendingApprovals serializes as `[]`.
func (r SessionAttachResult) MarshalJSON() ([]byte, error) {
	type alias SessionAttachResult
	out := alias(r)
	if out.PendingApprovals == nil {
		out.PendingApprovals = []PendingApprovalSummary{}
	}
	return json.Marshal(out)
}

// SessionDetachParams is the params payload for `session.detach`.
type SessionDetachParams struct {
	SessionID string `json:"sessionId"`
}

// SessionDetachResult is the result payload for `session.detach`.
type SessionDetachResult struct {
	Detached  bool   `json:"detached"`
	SessionID string `json:"sessionId"`
}

// TurnAttachment represents an optional file/context reference attached to `turn.submit`.
type TurnAttachment struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

// TurnSubmitParams is the params payload for `turn.submit`.
type TurnSubmitParams struct {
	SessionID     string           `json:"sessionId"`
	OpID          string           `json:"opId,omitempty"`
	Prompt        string           `json:"prompt"`
	Attachments   []TurnAttachment `json:"attachments,omitempty"`
	ModelOverride *string          `json:"modelOverride,omitempty"`
	Mode          string           `json:"mode,omitempty"`
	WithMCP       bool             `json:"withMcp,omitempty"`
	ToolScope     string           `json:"toolScope,omitempty"`
	ReplyOnly     bool             `json:"replyOnly,omitempty"`
}

// TurnSubmitResult is the result payload for `turn.submit`.
type TurnSubmitResult struct {
	Accepted    bool   `json:"accepted"`
	OpID        string `json:"opId"`
	TurnID      string `json:"turnId"`
	QueuedDepth int    `json:"queuedDepth"`
}

// TurnCancelParams is the params payload for `turn.cancel` / `turn.interrupt`.
type TurnCancelParams struct {
	SessionID string `json:"sessionId"`
	TurnID    string `json:"turnId,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// TurnCancelResult is the result payload for `turn.cancel` / `turn.interrupt`.
type TurnCancelResult struct {
	Interrupting bool   `json:"interrupting"`
	TurnID       string `json:"turnId"`
}

// ApprovalDecideParams is the params payload for `approval.decide` / `approval.respond`.
type ApprovalDecideParams struct {
	SessionID  string `json:"sessionId,omitempty"`
	ApprovalID string `json:"approvalId"`
	Decision   string `json:"decision"`
	Note       string `json:"note,omitempty"`
}

// ApprovalDecideResult is the result payload for `approval.decide` / `approval.respond`.
type ApprovalDecideResult struct {
	Accepted   bool   `json:"accepted"`
	ApprovalID string `json:"approvalId"`
}

// EventEmittedParams is the notification payload for `event.emitted`.
type EventEmittedParams struct {
	SessionID string          `json:"sessionId"`
	Seq       int64           `json:"seq"`
	TurnID    string          `json:"turnId,omitempty"`
	OpID      string          `json:"opId,omitempty"`
	TsUnixMs  int64           `json:"tsUnixMs"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// DaemonHeartbeatParams is the notification payload for `daemon.heartbeat`.
type DaemonHeartbeatParams struct {
	TsUnixMs       int64 `json:"tsUnixMs"`
	ActiveSessions int   `json:"activeSessions"`
}

// ModelsListParams is the params payload for `models.list`.
type ModelsListParams struct {
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
}

// ProfileInfo describes a configured provider profile returned by `models.list`.
type ProfileInfo struct {
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	BaseURL   string `json:"baseUrl,omitempty"`
	LocalOnly bool   `json:"localOnly,omitempty"`
	Default   bool   `json:"default,omitempty"`
}

// OllamaModelInfo describes a locally discovered Ollama model returned by `models.list`.
type OllamaModelInfo struct {
	Name       string `json:"name"`
	Size       int64  `json:"size,omitempty"`
	ModifiedAt string `json:"modifiedAt,omitempty"`
}

// LocalEngineInfo describes a probed local inference engine returned by `models.list`.
type LocalEngineInfo struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"displayName"`
	BaseURL     string   `json:"baseUrl"`
	Reachable   bool     `json:"reachable"`
	Models      []string `json:"models,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// ModelsListResult is the result payload for `models.list`.
type ModelsListResult struct {
	DefaultProfile  string            `json:"defaultProfile"`
	DefaultModel    string            `json:"defaultModel"`
	OllamaBaseURL   string            `json:"ollamaBaseUrl"`
	OllamaReachable bool              `json:"ollamaReachable"`
	OllamaError     string            `json:"ollamaError,omitempty"`
	Profiles        []ProfileInfo     `json:"profiles"`
	OllamaModels    []OllamaModelInfo `json:"ollamaModels"`
	LocalEngines    []LocalEngineInfo `json:"localEngines,omitempty"`
}

// MarshalJSON ensures nil slices serialize as `[]`.
func (r ModelsListResult) MarshalJSON() ([]byte, error) {
	type alias ModelsListResult
	out := alias(r)
	if out.Profiles == nil {
		out.Profiles = []ProfileInfo{}
	}
	if out.OllamaModels == nil {
		out.OllamaModels = []OllamaModelInfo{}
	}
	return json.Marshal(out)
}

// SessionCompactParams is the params payload for `session.compact`.
type SessionCompactParams struct {
	SessionID    string `json:"sessionId"`
	Instructions string `json:"instructions,omitempty"`
}

// SessionCompactResult is the result payload for `session.compact`.
type SessionCompactResult struct {
	Compacted             bool   `json:"compacted"`
	SessionID             string `json:"sessionId"`
	CompactedThroughSeq   int64  `json:"compactedThroughSeq"`
	Summary               string `json:"summary,omitempty"`
	EstimatedTokensBefore int64  `json:"estimatedTokensBefore"`
	EstimatedTokensAfter  int64  `json:"estimatedTokensAfter"`
}

// SessionDiffParams is the params payload for `session.diff`.
type SessionDiffParams struct {
	SessionID string `json:"sessionId"`
	MaxBytes  int    `json:"maxBytes,omitempty"`
}

// DiffFileSummary summarizes a file changed in `session.diff`.
type DiffFileSummary struct {
	Path       string `json:"path"`
	Status     string `json:"status"`
	BytesDelta int64  `json:"bytesDelta,omitempty"`
}

// SessionDiffResult is the result payload for `session.diff`.
type SessionDiffResult struct {
	SessionID string            `json:"sessionId"`
	Source    string            `json:"source"`
	Diff      string            `json:"diff"`
	Truncated bool              `json:"truncated"`
	Files     []DiffFileSummary `json:"files"`
}

// MarshalJSON ensures nil Files serializes as `[]`.
func (r SessionDiffResult) MarshalJSON() ([]byte, error) {
	type alias SessionDiffResult
	out := alias(r)
	if out.Files == nil {
		out.Files = []DiffFileSummary{}
	}
	return json.Marshal(out)
}

// SessionRewindParams is the params payload for `session.rewind`.
type SessionRewindParams struct {
	File      string `json:"file,omitempty"`
	SessionID string `json:"sessionId"`
	Turns     int    `json:"turns,omitempty"`
	Force     bool   `json:"force,omitempty"`
}

// RewindConflict describes an external file modification blocking rewind without force.
type RewindConflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// SessionRewindResult is the result payload for `session.rewind`.
type SessionRewindResult struct {
	SessionID     string           `json:"sessionId"`
	RewoundTurns  int              `json:"rewoundTurns"`
	TargetTurnID  string           `json:"targetTurnId,omitempty"`
	RewoundToSeq  int64            `json:"rewoundToSeq"`
	RestoredFiles []string         `json:"restoredFiles"`
	DeletedFiles  []string         `json:"deletedFiles"`
	Conflicts     []RewindConflict `json:"conflicts,omitempty"`
}

// MarshalJSON ensures nil RestoredFiles/DeletedFiles serialize as `[]`.
func (r SessionRewindResult) MarshalJSON() ([]byte, error) {
	type alias SessionRewindResult
	out := alias(r)
	if out.RestoredFiles == nil {
		out.RestoredFiles = []string{}
	}
	if out.DeletedFiles == nil {
		out.DeletedFiles = []string{}
	}
	return json.Marshal(out)
}

// SessionExportParams is the params payload for `session.export`.
type SessionExportParams struct {
	SessionID string `json:"sessionId"`
}

// SessionExportEvent is one immutable event row returned by `session.export`.
// It mirrors the persisted event log: transcript input, assistant output,
// tool calls/results, approvals, and turn lifecycle events in seq order.
type SessionExportEvent struct {
	SessionID string          `json:"sessionId"`
	Seq       int64           `json:"seq"`
	TurnID    string          `json:"turnId,omitempty"`
	OpID      string          `json:"opId,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	TsUnixMs  int64           `json:"tsUnixMs"`
}

// SessionExportResult is the result payload for `session.export`.
type SessionExportResult struct {
	Session         SessionSummary       `json:"session"`
	ProviderProfile string               `json:"providerProfile,omitempty"`
	Model           string               `json:"model,omitempty"`
	Mode            string               `json:"mode,omitempty"`
	ApprovalPolicy  string               `json:"approvalPolicy,omitempty"`
	CreatedAt       int64                `json:"createdAt"`
	Events          []SessionExportEvent `json:"events"`
}

// MarshalJSON ensures nil Events serializes as `[]`.
func (r SessionExportResult) MarshalJSON() ([]byte, error) {
	type alias SessionExportResult
	out := alias(r)
	if out.Events == nil {
		out.Events = []SessionExportEvent{}
	}
	return json.Marshal(out)
}

// MCPListParams is the params payload for `mcp.list`.
type MCPListParams struct {
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
}

// MCPReloadParams is the params payload for `mcp.reload`.
type MCPReloadParams struct {
	WorkspaceRoot string `json:"workspaceRoot,omitempty"`
}

// MCPToolAnnotations describes optional MCP tool behavioral hints.
type MCPToolAnnotations struct {
	ReadOnlyHint    bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// MCPToolInfo describes a discovered MCP tool returned by `mcp.list` and `mcp.reload`.
type MCPToolInfo struct {
	Name         string              `json:"name"`
	OriginalName string              `json:"originalName"`
	Title        string              `json:"title,omitempty"`
	Description  string              `json:"description,omitempty"`
	InputSchema  json.RawMessage     `json:"inputSchema,omitempty"`
	Annotations  *MCPToolAnnotations `json:"annotations,omitempty"`
	Tier         int                 `json:"tier"`
}

// MCPServerCapabilitiesInfo summarizes negotiated MCP server capabilities.
type MCPServerCapabilitiesInfo struct {
	Tools     bool `json:"tools,omitempty"`
	Resources bool `json:"resources,omitempty"`
	Prompts   bool `json:"prompts,omitempty"`
	Logging   bool `json:"logging,omitempty"`
}

// MCPServerInfo describes a configured MCP server returned by `mcp.list` and `mcp.reload`.
type MCPServerInfo struct {
	Name            string                     `json:"name"`
	Transport       string                     `json:"transport"`
	Source          string                     `json:"source"`
	Enabled         bool                       `json:"enabled"`
	Trusted         bool                       `json:"trusted"`
	Status          string                     `json:"status"`
	ProtocolVersion string                     `json:"protocolVersion,omitempty"`
	ServerTitle     string                     `json:"serverTitle,omitempty"`
	ServerVersion   string                     `json:"serverVersion,omitempty"`
	Capabilities    *MCPServerCapabilitiesInfo `json:"capabilities,omitempty"`
	LastError       string                     `json:"lastError,omitempty"`
	UntrustedReason string                     `json:"untrustedReason,omitempty"`
	Tools           []MCPToolInfo              `json:"tools"`
}

// MCPCallParams is the params payload for `mcp.call` (inspector invocation).
type MCPCallParams struct {
	Server        string          `json:"server"`
	Tool          string          `json:"tool"`
	Args          json.RawMessage `json:"args,omitempty"`
	WorkspaceRoot string          `json:"workspaceRoot,omitempty"`
}

// MCPCallResult is the result payload for `mcp.call`.
type MCPCallResult struct {
	Server  string          `json:"server"`
	Tool    string          `json:"tool"`
	OK      bool            `json:"ok"`
	IsError bool            `json:"isError"`
	Summary string          `json:"summary"`
	Output  json.RawMessage `json:"output"`
}

// MarshalJSON ensures nil Tools serializes as `[]`.
func (s MCPServerInfo) MarshalJSON() ([]byte, error) {
	type alias MCPServerInfo
	out := alias(s)
	if out.Tools == nil {
		out.Tools = []MCPToolInfo{}
	}
	return json.Marshal(out)
}

// MCPListResult is the result payload for `mcp.list`.
type MCPListResult struct {
	Servers  []MCPServerInfo `json:"servers"`
	Warnings []string        `json:"warnings,omitempty"`
}

// MarshalJSON ensures nil Servers serializes as `[]`.
func (r MCPListResult) MarshalJSON() ([]byte, error) {
	type alias MCPListResult
	out := alias(r)
	if out.Servers == nil {
		out.Servers = []MCPServerInfo{}
	}
	return json.Marshal(out)
}

// MCPReloadResult is the result payload for `mcp.reload`.
type MCPReloadResult struct {
	Reloaded bool            `json:"reloaded"`
	Servers  []MCPServerInfo `json:"servers"`
	Warnings []string        `json:"warnings,omitempty"`
}

// MarshalJSON ensures nil Servers serializes as `[]`.
func (r MCPReloadResult) MarshalJSON() ([]byte, error) {
	type alias MCPReloadResult
	out := alias(r)
	if out.Servers == nil {
		out.Servers = []MCPServerInfo{}
	}
	return json.Marshal(out)
}

// WebStatusParams is the params payload for `web.status`.
type WebStatusParams struct{}

// WebStatusResult is the result payload for `web.status`.
type WebStatusResult struct {
	Enabled   bool   `json:"enabled"`
	Addr      string `json:"addr,omitempty"`
	URL       string `json:"url,omitempty"`
	TokenPath string `json:"tokenPath,omitempty"`
}

// WebEnsureParams is the params payload for `web.ensure`.
type WebEnsureParams struct {
	Addr           string `json:"addr,omitempty"`
	IssueLoginCode bool   `json:"issueLoginCode,omitempty"`
}

// WebEnsureResult is the result payload for `web.ensure`.
type WebEnsureResult struct {
	Enabled   bool   `json:"enabled"`
	Addr      string `json:"addr"`
	URL       string `json:"url"`
	TokenPath string `json:"tokenPath"`
	LoginCode string `json:"loginCode,omitempty"`
}

// SubagentListParams is the params payload for `subagent.list`.
type SubagentListParams struct {
	SessionID string `json:"sessionId,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// SubagentInfo describes a durable subagent run returned by `subagent.list`.
type SubagentInfo struct {
	ID              string `json:"id"`
	ParentSessionID string `json:"parentSessionId"`
	ParentTurnID    string `json:"parentTurnId"`
	ChildSessionID  string `json:"childSessionId"`
	Role            string `json:"role"`
	Goal            string `json:"goal"`
	Status          string `json:"status"`
	Summary         string `json:"summary,omitempty"`
	LastSeq         int64  `json:"lastSeq"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}

// SubagentListResult is the result payload for `subagent.list`.
type SubagentListResult struct {
	Subagents []SubagentInfo `json:"subagents"`
}

// MarshalJSON ensures nil Subagents serializes as `[]`.
func (r SubagentListResult) MarshalJSON() ([]byte, error) {
	type alias SubagentListResult
	out := alias(r)
	if out.Subagents == nil {
		out.Subagents = []SubagentInfo{}
	}
	return json.Marshal(out)
}

// SubagentCancelParams is the params payload for `subagent.cancel`.
type SubagentCancelParams struct {
	SubagentID string `json:"subagentId"`
	Reason     string `json:"reason,omitempty"`
}

// SubagentCancelResult is the result payload for `subagent.cancel`.
type SubagentCancelResult struct {
	Cancelled      bool   `json:"cancelled"`
	SubagentID     string `json:"subagentId"`
	ChildSessionID string `json:"childSessionId"`
	Status         string `json:"status"`
}

// ScheduleCreateParams is the params payload for `schedule.create`.
type ScheduleCreateParams struct {
	Name          string `json:"name"`
	WorkspaceRoot string `json:"workspaceRoot"`
	CronExpr      string `json:"cronExpr"`
	Prompt        string `json:"prompt"`
	Profile       string `json:"profile,omitempty"`
	Model         string `json:"model,omitempty"`
	ApprovalMode  string `json:"approvalMode,omitempty"`
}

// ScheduleInfo describes a persistent schedule returned by `schedule.*` RPCs.
type ScheduleInfo struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	WorkspaceRoot string  `json:"workspaceRoot"`
	CronExpr      string  `json:"cronExpr"`
	Prompt        string  `json:"prompt"`
	Profile       string  `json:"profile,omitempty"`
	Model         string  `json:"model,omitempty"`
	ApprovalMode  string  `json:"approvalMode"`
	Enabled       bool    `json:"enabled"`
	LastRunAt     *int64  `json:"lastRunAt,omitempty"`
	NextRunAt     int64   `json:"nextRunAt"`
	LastSessionID *string `json:"lastSessionId,omitempty"`
	LastStatus    *string `json:"lastStatus,omitempty"`
	CreatedAt     int64   `json:"createdAt"`
}

// ScheduleCreateResult is the result payload for `schedule.create`.
type ScheduleCreateResult struct {
	Schedule ScheduleInfo `json:"schedule"`
}

// ScheduleListParams is the params payload for `schedule.list`.
type ScheduleListParams struct{}

// ScheduleListResult is the result payload for `schedule.list`.
type ScheduleListResult struct {
	Schedules []ScheduleInfo `json:"schedules"`
}

// MarshalJSON ensures nil Schedules serializes as `[]`.
func (r ScheduleListResult) MarshalJSON() ([]byte, error) {
	type alias ScheduleListResult
	out := alias(r)
	if out.Schedules == nil {
		out.Schedules = []ScheduleInfo{}
	}
	return json.Marshal(out)
}

// ScheduleToggleParams is the params payload for `schedule.toggle`.
type ScheduleToggleParams struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// ScheduleToggleResult is the result payload for `schedule.toggle`.
type ScheduleToggleResult struct {
	Schedule ScheduleInfo `json:"schedule"`
}

// ScheduleDeleteParams is the params payload for `schedule.delete`.
type ScheduleDeleteParams struct {
	ID string `json:"id"`
}

// ScheduleDeleteResult is the result payload for `schedule.delete`.
type ScheduleDeleteResult struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"id"`
}

// ScheduleRunNowParams is the params payload for `schedule.run_now`.
type ScheduleRunNowParams struct {
	ID string `json:"id"`
}

// ScheduleRunNowResult is the result payload for `schedule.run_now`.
type ScheduleRunNowResult struct {
	Triggered  bool   `json:"triggered"`
	ScheduleID string `json:"scheduleId"`
	SessionID  string `json:"sessionId"`
	TurnID     string `json:"turnId"`
}

// WorkspaceIndexParams is the params payload for `workspace.index`.
type WorkspaceIndexParams struct {
	WorkspaceRoot string `json:"workspaceRoot"`
	Force         bool   `json:"force,omitempty"`
}

// WorkspaceIndexResult is the result payload for `workspace.index`.
type WorkspaceIndexResult struct {
	WorkspaceRoot   string `json:"workspaceRoot"`
	FilesIndexed    int    `json:"filesIndexed"`
	FilesUnchanged  int    `json:"filesUnchanged"`
	FilesRemoved    int    `json:"filesRemoved"`
	ChunksIndexed   int    `json:"chunksIndexed"`
	SkippedFiles    int    `json:"skippedFiles"`
	DurationMs      int64  `json:"durationMs"`
	IndexedAtUnixMs int64  `json:"indexedAtUnixMs"`
}

// WorkspaceRAGSearchParams is the params payload for `workspace.rag_search`.
type WorkspaceRAGSearchParams struct {
	WorkspaceRoot string `json:"workspaceRoot"`
	Query         string `json:"query"`
	PathPrefix    string `json:"pathPrefix,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// WorkspaceRAGHit describes a single FTS5 snippet match from the workspace index.
type WorkspaceRAGHit struct {
	Path      string  `json:"path"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Language  string  `json:"language"`
	Score     float64 `json:"score"`
	Snippet   string  `json:"snippet"`
	Content   string  `json:"content"`
}

// WorkspaceRAGSearchResult is the result payload for `workspace.rag_search`.
type WorkspaceRAGSearchResult struct {
	WorkspaceRoot string            `json:"workspaceRoot"`
	Query         string            `json:"query"`
	AutoIndexed   bool              `json:"autoIndexed,omitempty"`
	Hits          []WorkspaceRAGHit `json:"hits"`
}

// MarshalJSON ensures nil Hits serializes as `[]`.
func (r WorkspaceRAGSearchResult) MarshalJSON() ([]byte, error) {
	type alias WorkspaceRAGSearchResult
	out := alias(r)
	if out.Hits == nil {
		out.Hits = []WorkspaceRAGHit{}
	}
	return json.Marshal(out)
}
