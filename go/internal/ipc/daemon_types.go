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
	ApprovalPolicy  string `json:"approvalPolicy,omitempty"`
	Title           string `json:"title,omitempty"`
}

// SessionCreateResult is the result payload for `session.create`.
type SessionCreateResult struct {
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
	LastSeq   int64  `json:"lastSeq"`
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
	ApprovalID string   `json:"approvalId"`
	TurnID     string   `json:"turnId"`
	CallID     string   `json:"callId"`
	Tool       string   `json:"tool"`
	Tier       int      `json:"tier"`
	Summary    string   `json:"summary"`
	Command    *string  `json:"command,omitempty"`
	Paths      []string `json:"paths,omitempty"`
}

// SessionAttachResult is the result payload for `session.attach`.
type SessionAttachResult struct {
	SessionID        string                   `json:"sessionId"`
	Status           string                   `json:"status"`
	LastSeq          int64                    `json:"lastSeq"`
	PendingApprovals []PendingApprovalSummary `json:"pendingApprovals"`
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
