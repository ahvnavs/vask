package ipc

import (
	"encoding/json"
	"fmt"
)

// Client <-> Daemon handshake types.

type ClientCapabilities struct {
	StreamingDeltas      bool `json:"streamingDeltas"`
	InteractiveApprovals bool `json:"interactiveApprovals"`
}

type ClientInfo struct {
	Name         string             `json:"name"`
	Version      string             `json:"version"`
	Capabilities ClientCapabilities `json:"capabilities"`
}

type InitializeClientParams struct {
	ProtocolVersion string     `json:"protocolVersion"`
	Client          ClientInfo `json:"client"`
}

type DaemonCapabilities struct {
	Providers []string `json:"providers"`
	MCP       bool     `json:"mcp"`
	ACP       bool     `json:"acp"`
}

// MarshalJSON ensures nil Providers serializes as `[]` rather than `null`.
func (d DaemonCapabilities) MarshalJSON() ([]byte, error) {
	type alias DaemonCapabilities
	out := alias(d)
	if out.Providers == nil {
		out.Providers = []string{}
	}
	return json.Marshal(out)
}

type InitializeClientResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	DaemonVersion   string             `json:"daemonVersion"`
	DaemonCommit    string             `json:"daemonCommit,omitempty"`
	VaultUnlocked   bool               `json:"vaultUnlocked"`
	VaultMode       string             `json:"vaultMode"`
	RunnerReady     bool               `json:"runnerReady"`
	Capabilities    DaemonCapabilities `json:"capabilities"`
}

// Daemon <-> Runner handshake & health types.

type InitializeRunnerParams struct {
	ProtocolVersion      string `json:"protocolVersion"`
	WorkspaceRoot        string `json:"workspaceRoot"`
	AllowDegradedSandbox bool   `json:"allowDegradedSandbox"`
}

type RunnerCapabilities struct {
	LandlockABI          int  `json:"landlockAbi"`
	Seccomp              bool `json:"seccomp"`
	NetNamespace         bool `json:"netNamespace"`
	GitReadOnlyProtected bool `json:"gitReadOnlyProtected"`
}

type InitializeRunnerResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	RunnerVersion   string             `json:"runnerVersion"`
	Platform        string             `json:"platform"`
	DegradedSandbox bool               `json:"degradedSandbox"`
	DegradedReason  *string            `json:"degradedReason"`
	Capabilities    RunnerCapabilities `json:"capabilities"`
}

type RunnerPingParams struct{}

type RunnerPingResult struct {
	OK       bool   `json:"ok"`
	UptimeMs uint64 `json:"uptimeMs"`
}

// Filesystem, search, and patch types.

type FSReadParams struct {
	Path      string `json:"path"`
	StartLine *int   `json:"startLine,omitempty"`
	EndLine   *int   `json:"endLine,omitempty"`
	MaxBytes  *int   `json:"maxBytes,omitempty"`
}

type FSReadResult struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
	TotalLines int    `json:"totalLines"`
}

type FSListParams struct {
	RespectVaskignore bool   `json:"respectVaskignore,omitempty"`
	Path              string `json:"path"`
	Depth             *int   `json:"depth,omitempty"`
	MaxEntries        *int   `json:"maxEntries,omitempty"`
}

type FSListEntry struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Size *int64 `json:"size,omitempty"`
}

type FSListResult struct {
	IgnoreDigest string        `json:"ignoreDigest,omitempty"`
	Path         string        `json:"path"`
	Entries      []FSListEntry `json:"entries"`
	Truncated    bool          `json:"truncated"`
}

// MarshalJSON ensures nil Entries serializes as `[]` rather than `null`.
func (r FSListResult) MarshalJSON() ([]byte, error) {
	type alias FSListResult
	out := alias(r)
	if out.Entries == nil {
		out.Entries = []FSListEntry{}
	}
	return json.Marshal(out)
}

type FSSearchParams struct {
	Query         string  `json:"query"`
	Mode          string  `json:"mode"`
	Glob          *string `json:"glob,omitempty"`
	CaseSensitive bool    `json:"caseSensitive"`
	MaxResults    int     `json:"maxResults"`
	IncludeHidden bool    `json:"includeHidden"`
}

type FSSearchMatch struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	LineText string `json:"lineText"`
}

type FSSearchResult struct {
	Matches    []FSSearchMatch `json:"matches"`
	Truncated  bool            `json:"truncated"`
	DurationMs int64           `json:"durationMs"`
}

// MarshalJSON ensures nil Matches serializes as `[]` rather than `null`.
func (r FSSearchResult) MarshalJSON() ([]byte, error) {
	type alias FSSearchResult
	out := alias(r)
	if out.Matches == nil {
		out.Matches = []FSSearchMatch{}
	}
	return json.Marshal(out)
}

type FSPatchHunk struct {
	OldStart int    `json:"oldStart"`
	OldLines int    `json:"oldLines"`
	OldText  string `json:"oldText"`
	NewText  string `json:"newText"`
}

type FSPatchOperation struct {
	Op             string        `json:"op"`
	Path           string        `json:"path"`
	NewPath        *string       `json:"newPath,omitempty"`
	ExpectedSHA256 *string       `json:"expectedSha256,omitempty"`
	Content        *string       `json:"content,omitempty"`
	Hunks          []FSPatchHunk `json:"hunks,omitempty"`
}

// Validate checks discriminated fs.patch operation invariants.
func (o FSPatchOperation) Validate() error {
	if o.Path == "" {
		return fmt.Errorf("fs.patch operation missing path")
	}
	switch o.Op {
	case "create":
		if o.Content == nil {
			return fmt.Errorf("fs.patch create %q requires content", o.Path)
		}
		if o.NewPath != nil || len(o.Hunks) > 0 {
			return fmt.Errorf("fs.patch create %q cannot set newPath or hunks", o.Path)
		}
	case "replace":
		if len(o.Hunks) == 0 {
			return fmt.Errorf("fs.patch replace %q requires hunks", o.Path)
		}
		if o.NewPath != nil || o.Content != nil {
			return fmt.Errorf("fs.patch replace %q cannot set newPath or content", o.Path)
		}
	case "rename":
		if o.NewPath == nil || *o.NewPath == "" {
			return fmt.Errorf("fs.patch rename %q requires newPath", o.Path)
		}
		if o.Content != nil || len(o.Hunks) > 0 {
			return fmt.Errorf("fs.patch rename %q cannot set content or hunks", o.Path)
		}
	case "delete":
		if o.NewPath != nil || o.Content != nil || len(o.Hunks) > 0 {
			return fmt.Errorf("fs.patch delete %q cannot set newPath, content, or hunks", o.Path)
		}
	default:
		return fmt.Errorf("unsupported fs.patch op %q", o.Op)
	}
	return nil
}

type FSPatchParams struct {
	CallID     string             `json:"callId"`
	DryRun     bool               `json:"dryRun"`
	Operations []FSPatchOperation `json:"operations"`
}

type FSPatchFileResult struct {
	Path       string  `json:"path"`
	NewSHA256  *string `json:"newSha256"`
	BytesDelta int64   `json:"bytesDelta"`
}

type FSPatchResult struct {
	Applied bool                `json:"applied"`
	Files   []FSPatchFileResult `json:"files"`
}

// MarshalJSON ensures nil Files serializes as `[]` rather than `null`.
func (r FSPatchResult) MarshalJSON() ([]byte, error) {
	type alias FSPatchResult
	out := alias(r)
	if out.Files == nil {
		out.Files = []FSPatchFileResult{}
	}
	return json.Marshal(out)
}

// Sandboxed execution types.

type ExecRunParams struct {
	CallID         string            `json:"callId"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	SandboxProfile string            `json:"sandboxProfile"`
	NetworkMode    string            `json:"networkMode"`
	AllowGitWrite  bool              `json:"allowGitWrite"`
	Env            map[string]string `json:"env"`
	TimeoutMs      int64             `json:"timeoutMs"`
	MaxOutputBytes int64             `json:"maxOutputBytes"`
}

// MarshalJSON ensures nil Argv/Env serialize as `[]`/`{}` rather than `null`.
func (p ExecRunParams) MarshalJSON() ([]byte, error) {
	type alias ExecRunParams
	out := alias(p)
	if out.Argv == nil {
		out.Argv = []string{}
	}
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	return json.Marshal(out)
}

type ExecRunResult struct {
	CallID          string  `json:"callId"`
	ExitCode        *int    `json:"exitCode"`
	Signal          *string `json:"signal"`
	TimedOut        bool    `json:"timedOut"`
	Cancelled       bool    `json:"cancelled"`
	OutputTruncated bool    `json:"outputTruncated"`
	DurationMs      int64   `json:"durationMs"`
}

type ExecCancelParams struct {
	CallID  string `json:"callId"`
	GraceMs int64  `json:"graceMs"`
}

type ExecCancelResult struct {
	CallID     string `json:"callId"`
	Cancelling bool   `json:"cancelling"`
}

type ExecOutputParams struct {
	CallID   string `json:"callId"`
	Seq      int64  `json:"seq"`
	Stream   string `json:"stream"`
	Encoding string `json:"encoding"`
	Data     string `json:"data"`
}

type SandboxViolationParams struct {
	CallID    string `json:"callId"`
	Mechanism string `json:"mechanism"`
	Detail    string `json:"detail"`
	TsUnixMs  int64  `json:"tsUnixMs"`
}
