# IPC Protocol Specification (`vask`) — JSON-RPC 2.0

All cross-process communication in **vask** uses **JSON-RPC 2.0** encoded as **UTF-8 Newline-Delimited JSON (NDJSON)**: one compact JSON object per line terminated by `\n` (`0x0A`), with no embedded unescaped newlines.

Hand-written Go (`go/internal/ipc`) and Rust (`runner/crates/vask-runner`) types are the implementation layer, verified continuously against the shared golden fixtures in [`testdata/ipc/`](../testdata/ipc/).

---

## 1. Transport, Framing, and Versioning

| Link | Transport | Directionality | Max Frame Size | Auth / Trust Check |
| :--- | :--- | :--- | :--- | :--- |
| **Client <-> Daemon** (`vask` / Web / Desktop <-> `vaskd`) | Unix Domain Socket (`$XDG_RUNTIME_DIR/vask/vaskd.sock`, mode `0600`) | Bidirectional (requests from Client, event notifications from Daemon) | 16 MiB | `SO_PEERCRED` UID == daemon UID |
| **Daemon <-> Runner** (`vaskd` <-> `vask-runner`) | `stdin` / `stdout` pipes (primary, long-lived per workspace) | Bidirectional (requests from Daemon, output/telemetry notifications from Runner) | 16 MiB (`exec.output` chunks <= 64 KiB) | Parent-child pipe / sanitized `env_clear` |

### Protocol Versioning Rules
- Every connection **must** begin with `initialize` before invoking domain methods (except `daemon.ping` / `runner.ping`).
- Protocol versions follow `MAJOR.MINOR` (current: `"1.0"`).
- **Major version mismatch** rejects `initialize` with `-32001` (`ERR_PROTOCOL_MISMATCH`).
- **Additive minor fields** must be ignored by older peers (`ignoreUnknown` semantics).
- `vask-runner` reserves `stderr` exclusively for fatal pre-IPC bootstrap errors; all runtime diagnostics use JSON-RPC notifications or responses.

---

## 2. Client <-> Daemon Protocol (`vask` <-> `vaskd`)

### 2.1 Handshake & Daemon Management

#### `initialize` (Request: Client -> Daemon)
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": "1.0",
    "client": {
      "name": "vask-tui",
      "version": "0.1.0",
      "capabilities": {
        "streamingDeltas": true,
        "interactiveApprovals": true
      }
    }
  }
}
```
**Result:**
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "protocolVersion": "1.0",
    "daemonVersion": "0.1.0",
    "daemonCommit": "dev",
    "vaultUnlocked": true,
    "vaultMode": "keyfile",
    "runnerReady": true,
    "capabilities": {
      "providers": ["openai_compat", "gemini", "anthropic"],
      "mcp": true,
      "acp": false
    }
  }
}
```

#### `daemon.ping` (Request: Client -> Daemon)
- `daemon.ping`: Params `{}`. Returns `{ "ok": true, "uptimeMs": number }`. Allowed prior to `initialize`.

#### `auth.status` / `auth.lock` / `auth.unlock` / `auth.set` (`secret.set`) (Requests: Client -> Daemon)
- `auth.status`: Params `{}`. Returns `{ "locked": boolean, "mode": "keyfile" | "passphrase", "configuredProviders": string[] }`.
- `auth.lock`: Params `{ "passphrase"?: string }`. Converts keyfile vault to Argon2id passphrase mode (when `passphrase` is provided) and/or clears in-memory decrypted key material. Returns `{ "locked": true, "mode": "passphrase" | "keyfile" }`.
- `auth.unlock`: Params `{ "passphrase": string }`. Returns `{ "unlocked": true }`.
- `auth.set` (alias `secret.set`): Params `{ "key": string, "value": string }`. Returns `{ "stored": true }`. **Secret values are never returned in any RPC response or event.**

#### `models.list` (Request: Client -> Daemon)
Returns configured provider profiles (merged from `vask.toml` / `.vask.toml`) plus live local inference engine discovery (`ollama` `/api/tags`, `lmstudio` `127.0.0.1:1234`, `llamacpp` `127.0.0.1:8080`, `vllm` `127.0.0.1:8000`).
- Params: `{ "workspaceRoot"?: string }`
- Result: `{ "defaultProfile": string, "defaultModel": string, "ollamaBaseUrl": string, "ollamaReachable": boolean, "ollamaError"?: string, "profiles": [{ "name", "provider", "model", "baseUrl"?, "localOnly"?, "default"? }], "ollamaModels": [{ "name", "size"?, "modifiedAt"? }], "localEngines"?: [{ "name", "displayName", "baseUrl", "reachable", "models"?: string[], "error"?: string }] }`

#### `mcp.list` / `mcp.reload` / `mcp.call` (Requests: Client -> Daemon)
- `mcp.list`: Returns configured MCP servers, transport, trust state, connection status (`"connected" | "disconnected" | "error" | "untrusted" | "disabled"`), negotiated capabilities, last error, and discovered tools (namespaced as `mcp__<server>__<tool>` with description, `inputSchema`, `annotations`, and approval tier).
  - Params: `{ "workspaceRoot"?: string }`
  - Result: `{ "servers": [{ "name", "transport", "source": "user" | "workspace", "enabled": boolean, "trusted": boolean, "status", "protocolVersion"?, "serverTitle"?, "serverVersion"?, "capabilities"?: { "tools"?, "resources"?, "prompts"?, "logging"? }, "lastError"?, "untrustedReason"?, "tools": [{ "name", "originalName", "title"?, "description"?, "inputSchema"?, "annotations"?: { "readOnlyHint"?, "destructiveHint"?, "idempotentHint"?, "openWorldHint"? }, "tier": 0 | 1 | 2 }] }], "warnings"?: string[] }`
- `mcp.reload`: Reloads MCP server configuration (`~/.config/vask/vask.toml`, workspace `.vask.toml`, and `trusted_mcp.json`) and reconnects cleanly without restarting `vaskd`.
  - Params: `{ "workspaceRoot"?: string }`
  - Result: `{ "reloaded": true, "servers": [...], "warnings"?: string[] }`
- `mcp.call`: Executes a single tool directly on a connected, enabled, and trusted MCP server for inspector testing (`vask mcp inspect --call`).
  - Params: `{ "server": string, "tool": string, "args"?: object, "workspaceRoot"?: string }`
  - Result: `{ "server": string, "tool": string, "ok": boolean, "isError": boolean, "summary": string, "output": any }`

#### `workspace.index` / `workspace.rag_search` (Requests: Client -> Daemon)
- `workspace.index`: Scans workspace files safely through `vask-runner` (`fs.list` / `fs.read`, obeying path/symlink containment) and incrementally indexes chunks into the per-workspace SQLite FTS5 index.
  - Params: `{ "workspaceRoot": string, "force"?: boolean }`
  - Result: `{ "workspaceRoot": string, "filesIndexed": number, "filesUnchanged": number, "filesRemoved": number, "chunksIndexed": number, "skippedFiles": number, "durationMs": number, "indexedAtUnixMs": number }`
- `workspace.rag_search`: Queries the local SQLite FTS5 workspace index (auto-indexing incrementally if empty) and returns ranked file snippets.
  - Params: `{ "workspaceRoot": string, "query": string, "pathPrefix"?: string, "limit"?: number }`
  - Result: `{ "workspaceRoot": string, "query": string, "autoIndexed"?: boolean, "hits": [{ "path": string, "startLine": number, "endLine": number, "language": string, "score": number, "snippet": string, "content": string }] }`

#### `web.status` / `web.ensure` (Requests: Client -> Daemon)
- `web.status`: Reports whether the embedded local Web UI HTTP/WebSocket gateway is active.
  - Params: `{}`
  - Result: `{ "enabled": bool, "addr"?: string, "url"?: string, "tokenPath"?: string }`
- `web.ensure`: Starts the localhost-only Web UI gateway inside `vaskd` if not already running (strictly rejecting non-loopback addresses over RPC) and optionally issues a single-use short-lived login code. Never returns vault secrets.
  - Params: `{ "addr"?: string, "issueLoginCode"?: bool }`
  - Result: `{ "enabled": true, "addr": string, "url": string, "tokenPath": string, "loginCode"?: string }`

#### `subagent.list` / `subagent.cancel` (Requests: Client -> Daemon)
- `subagent.list`: Lists durable child subagent runs (optionally filtered by parent `sessionId`).
  - Params: `{ "sessionId"?: string, "limit"?: number }`
  - Result: `{ "subagents": [{ "id", "parentSessionId", "parentTurnId", "childSessionId", "role": "explorer" | "coder" | "verifier", "goal", "status": "queued" | "running" | "awaiting_approval" | "completed" | "failed" | "cancelled", "summary"?, "lastSeq", "createdAt", "updatedAt" }] }`
- `subagent.cancel`: Cancels an active subagent's child turn cleanly and marks the subagent `cancelled`.
  - Params: `{ "subagentId": string, "reason"?: string }`
  - Result: `{ "cancelled": bool, "subagentId": string, "childSessionId": string, "status": string }`

#### `schedule.create` / `schedule.list` / `schedule.toggle` / `schedule.delete` / `schedule.run_now` (Requests: Client -> Daemon)
- `schedule.create`: Persists a cron (`min hour dom mon dow`) or interval (`@every <duration>`, `@hourly`, `@daily`, `@weekly`, `@monthly`) schedule in SQLite. `approvalMode` defaults to `"ask"`; `"auto"` applies only to Tier 0/1 sandboxed actions (Tier 2 always pauses in `awaiting_approval`).
  - Params: `{ "name": string, "workspaceRoot": string, "cronExpr": string, "prompt": string, "profile"?: string, "model"?: string, "approvalMode"?: "ask" | "auto" }`
  - Result: `{ "schedule": { "id", "name", "workspaceRoot", "cronExpr", "prompt", "profile"?, "model"?, "approvalMode", "enabled", "lastRunAt"?, "nextRunAt", "lastSessionId"?, "lastStatus"?, "createdAt" } }`
- `schedule.list`: Lists all persisted schedules.
  - Params: `{}`
  - Result: `{ "schedules": [...] }`
- `schedule.toggle`: Enables or disables a schedule (recomputing `nextRunAt` when re-enabled).
  - Params: `{ "id": string, "enabled": bool }`
  - Result: `{ "schedule": {...} }`
- `schedule.delete`: Removes a persisted schedule by ID.
  - Params: `{ "id": string }`
  - Result: `{ "deleted": bool, "id": string }`
- `schedule.run_now`: Immediately triggers a schedule into a dedicated sandboxed session (validating workspace containment and loading only user-level config).
  - Params: `{ "id": string }`
  - Result: `{ "triggered": bool, "scheduleId": string, "sessionId": string, "turnId": string }`

---

### 2.2 Session & Op Lifecycle

#### `session.create` (Request: Client -> Daemon)
```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "session.create",
  "params": {
    "workspaceRoot": "/home/user/repo",
    "providerProfile": "coding",
    "model": "qwen2.5-coder:32b",
    "mode": "code",
    "approvalPolicy": "tiered-default",
    "title": "Implement IPC tests"
  }
}
```
**Result:** `{ "sessionId": "ses_01J...", "status": "idle", "lastSeq": 1, "providerProfile"?: "coding", "model"?: "qwen2.5-coder:32b", "mode"?: "code", "approvalPolicy"?: "ask" }`

#### `session.attach` (Request: Client -> Daemon)
Attaches the client to a session for replay + live streaming.
```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "method": "session.attach",
  "params": {
    "sessionId": "ses_01J...",
    "afterSeq": 0,
    "subscribe": true
  }
}
```
**Result:**
```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "result": {
    "sessionId": "ses_01J...",
    "status": "running",
    "lastSeq": 42,
    "pendingApprovals": []
  }
}
```
Following `session.attach` with `subscribe: true`, `vaskd` emits `event.emitted` notifications for all stored events with `seq > afterSeq`, then streams live events seamlessly. Each item in `pendingApprovals` includes `{ "approvalId", "turnId", "callId", "tool", "tier", "summary", "command"?, "paths"? }`, plus optional `{ "sessionId"?, "subagentId"?, "subagentRole"? }` when the pending approval belongs to an active child subagent.

#### `session.detach` / `session.list` / `session.compact` / `session.diff` / `session.rewind` / `session.export` (Requests: Client -> Daemon)
- `session.detach`: Params `{ "sessionId": string }`. Unsubscribes this client connection **without interrupting the running turn**.
- `session.list`: Params `{ "limit"?: number, "status"?: string }`. Returns `{ "sessions": [{ "sessionId", "title", "workspaceRoot", "status", "lastSeq", "updatedAt" }] }`.
- `session.compact`: Params `{ "sessionId": string, "instructions"?: string }`. Summarizes older completed turns using the active LLM provider into a durable `session.compacted` event without splitting tool-call/result pairs or dropping recent `thoughtSignature` metadata. Returns `{ "compacted": boolean, "sessionId": string, "compactedThroughSeq": number, "summary"?: string, "estimatedTokensBefore": number, "estimatedTokensAfter": number }`.
- `session.diff`: Params `{ "sessionId": string, "maxBytes"?: number }`. Returns a bounded unified diff comparing pre-patch turn snapshots against current workspace files (or read-only `git diff` fallback): `{ "sessionId": string, "source": "snapshots" | "git" | "none", "diff": string, "truncated": boolean, "files": [{ "path", "status", "bytesDelta"? }] }`.
- `session.rewind_file` takes `{ "sessionId": string, "file": string, "turns"?: number, "force"?: boolean }`. The file must be a clean relative path with an active snapshot in the last N turns (default 1). It uses the same conflict checks as `session.rewind` and returns the same result shape with `rewoundTurns: 0` and `rewoundToSeq` set to the file restoration event sequence. Other snapshots and conversation history remain active. Clients must never fall back to a full rewind if this method is unavailable.
- `session.rewind`: Params `{ "sessionId": string, "turns"?: number, "force"?: boolean }`. Reverts workspace edits patched after the target turn via `vask-runner` `fs.patch` (failing with `-32022` `ERR_PATCH_CONFLICT` if externally modified unless `force: true`) and appends a durable `session.rewound` event. Returns `{ "sessionId": string, "rewoundTurns": number, "targetTurnId"?: string, "rewoundToSeq": number, "restoredFiles": string[], "deletedFiles": string[], "conflicts"?: [{ "path", "reason" }] }`.
- `session.export`: Params `{ "sessionId": string }`. Read-only: returns session metadata (`session`, `providerProfile`?, `model`?, `mode`?, `approvalPolicy`?, `createdAt`) plus a redacted copy of the immutable event log (`events`: `[{ "sessionId", "seq", "turnId"?, "opId"?, "type", "payload", "tsUnixMs" }]`, ascending `seq`) so clients can export the transcript, tool calls, and metadata without mutating session state. Fails with `-32004` `ERR_SESSION_NOT_FOUND` for an unknown session.

#### `turn.submit` (Request: Client -> Daemon)
Enqueues a user `Op` onto the session's actor queue.
```json
{
  "jsonrpc": "2.0",
  "id": 4,
  "method": "turn.submit",
  "params": {
    "sessionId": "ses_01J...",
    "opId": "op_01J...",
    "prompt": "Add unit tests for the config parser",
    "attachments": [
      { "type": "file_ref", "path": "go/internal/config/parser.go" }
    ],
    "modelOverride": null,
    "mode": "code",
    "withMcp": false,
    "toolScope": "core_tools_first"
  }
}
```
Optional fields: `"mode"` (`"code" | "plan" | "architect" | "ask"`; read-only modes strictly restrict tools to `fs_list`, `fs_read`, `fs_search`, and `fs_rag_search`), `"withMcp"` (force-attach configured MCP tool schemas for this turn), and `"toolScope"` (`"core_tools_first" | "core" | "all"`).
Optional `"replyOnly": true` sends only the submitted user text to the resolved provider. It excludes session history, instruction files, repository maps, context mentions, and tool schemas. Attachments, `withMcp: true`, and `toolScope` are incompatible with this option. The daemon rejects any tool call returned by the model.

**Result:** `{ "accepted": true, "opId": "op_01J...", "turnId": "trn_01J...", "queuedDepth": 1 }`

#### `turn.cancel` (`turn.interrupt`) (Request: Client -> Daemon)
Requests cooperative cancellation of the active turn (and any active `vask-runner` child process via `exec.cancel`). Both `turn.cancel` and `turn.interrupt` are accepted.
- Params: `{ "sessionId": string, "turnId"?: string, "reason"?: string }`
- Result: `{ "interrupting": true, "turnId": string }`

#### `approval.decide` (`approval.respond`) (Request: Client -> Daemon)
Both `approval.decide` and `approval.respond` are accepted. `sessionId` is optional when `approvalId` uniquely identifies the pending approval.
```json
{
  "jsonrpc": "2.0",
  "id": 5,
  "method": "approval.decide",
  "params": {
    "sessionId": "ses_01J...",
    "approvalId": "apr_01J...",
    "decision": "allow_once",
    "note": "Approved running unit tests"
  }
}
```
Valid `decision` values: `"allow_once"` (aliases: `"approve"`, `"allow"`), `"allow_session"`, `"deny"` (alias: `"reject"`). Note: Tier 2 approvals never escalate to `"allow_session"` and are capped at single-use `"allow_once"`.
**Result:** `{ "accepted": true, "approvalId": "apr_01J..." }`

---

### 2.3 Event Stream Notifications (Daemon -> Client)

#### `event.emitted` (Notification)
Every session state transition uses one canonical envelope:
```json
{
  "jsonrpc": "2.0",
  "method": "event.emitted",
  "params": {
    "sessionId": "ses_01J...",
    "seq": 43,
    "turnId": "trn_01J...",
    "opId": "op_01J...",
    "tsUnixMs": 1796502702123,
    "type": "tool.output_delta",
    "payload": {
      "callId": "call_01J...",
      "stream": "stdout",
      "chunk": "ok  \tvask/internal/config\t0.012s\n"
    }
  }
}
```

#### Canonical Event `type` Catalog

| Event `type` | `payload` Fields | Meaning |
| :--- | :--- | :--- |
| `op.accepted` | `{ "prompt", "attachments"?, "modelOverride"? }` | Accepted user turn input persisted for deterministic history replay |
| `session.state_changed` | `{ "from", "to", "reason"? }` | Session transitioned (`idle`, `running`, `awaiting_approval`, `failed`) |
| `turn.started` | `{ "provider", "model", "promptPreview" }` | Turn execution began |
| `step.started` | `{ "step", "provider", "model", "status", "toolCount"?, "withMcp"?, "withSubagents"? }` | Step execution began and daemon is about to dial the LLM provider |
| `assistant.delta` | `{ "channel": "text" \| "reasoning", "delta": string }` | Streaming LLM output token chunk |
| `assistant.message` | `{ "text": string, "stopReason": string, "parts"?: array }` | Completed assistant message for this step (preserving opaque provider metadata such as `thoughtSignature`) |
| `tool.proposed` | `{ "callId", "tool", "tier": 0 \| 1 \| 2, "args" }` | Model requested a tool execution |
| `approval.requested` | `{ "approvalId", "callId", "tier": 1 \| 2, "summary", "command"?, "paths"? }` | Turn paused pending client approval |
| `approval.resolved` | `{ "approvalId", "decision", "resolvedBy" }` | Approval granted or denied |
| `tool.started` | `{ "callId", "tool", "sandboxProfile" }` | Dispatching tool to `vask-runner` or MCP |
| `tool.output_delta` | `{ "callId", "stream": "stdout" \| "stderr", "chunk": string }` | Live output chunk from runner |
| `tool.completed` | `{ "callId", "tool"?, "ok": bool, "exitCode"?: int, "durationMs": int, "summary", "output"?: object }` | Tool finished |
| `runner.restarted` | `{ "workspaceRoot" }` | Long-lived workspace `vask-runner` respawned after unexpected exit |
| `turn.usage` | `{ "inputTokens", "outputTokens", "cachedTokens", "provider", "model" }` | Token usage accounting |
| `turn.completed` | `{ "durationMs", "finalText" }` | Turn completed cleanly. The session snapshot is idle when this event is published. |
| `turn.failed` | `{ "code", "message", "retryable": bool }` | Turn failed or was interrupted. The session snapshot is idle when this event is published for the active turn. |
| `session.compacted` | `{ "compactedThroughSeq", "summary", "estimatedTokensBefore", "estimatedTokensAfter" }` | Older turns compacted into summary while preserving immutable event log |
| `session.file_rewound` | `{ "file", "turns", "deleted" }` | Restored a scoped checkpoint without truncating the conversation |
| `schedule.triggered` | `{ "scheduleId", "manual", "triggeredAt" }` | Scheduled session created before submission, time in Unix milliseconds |
| `schedule.status` | `{ "scheduleId", "status" }` | Status transition of the schedule's latest session |
| `session.rewound` | `{ "rewoundTurns", "targetTurnId"?, "rewoundToSeq", "restoredFiles"?, "deletedFiles"? }` | Active LLM context and workspace edits rewound to checkpoint |
| `subagent.started` | `{ "subagentId", "parentTurnId", "childSessionId", "role", "goal" }` | Child subagent session started for parent turn |
| `subagent.approval_needed` | `{ "subagentId", "childSessionId", "subagentRole"?, "approvalId", "childTurnId"?, "callId", "tool"?, "tier": 1 \| 2, "summary", "command"?, "paths"? }` | Child subagent paused at a Tier 1/2 approval gate; surfaced on parent session stream |
| `subagent.approval_resolved` | `{ "subagentId", "childSessionId", "approvalId", "decision", "resolvedBy" }` | Bubbled subagent approval resolved |
| `subagent.completed` | `{ "subagentId", "childSessionId", "role", "summary" }` | Child subagent completed with summary |
| `subagent.failed` | `{ "subagentId", "childSessionId", "role", "goal"?, "error" }` | Child subagent failed (including unclean daemon restart recovery) |
| `subagent.cancelled` | `{ "subagentId", "childSessionId", "role", "reason"? }` | Child subagent cancelled cleanly |
| `security.warning` | `{ "code", "message", "degradedCapabilities": string[] }` | Emitted when `--allow-degraded-sandbox` is active or a sandbox feature degrades |

#### `daemon.heartbeat` (Notification: Daemon -> Client)
Sent every `15s` on idle streams: `{ "tsUnixMs": number, "activeSessions": number }`.

---

## 3. Daemon <-> Runner Protocol (`vaskd` <-> `vask-runner`)

`vask-runner` runs as a **long-lived per-workspace process** for low-latency `fs.list`, `fs.read`, `fs.search`, and `fs.patch`, while spawning a **fresh sandboxed child process per `exec.run`**. It holds **zero LLM credentials**.

### 3.1 Handshake & Health

#### `initialize` (Request: Daemon -> Runner)
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": "1.0",
    "workspaceRoot": "/home/user/repo",
    "allowDegradedSandbox": false
  }
}
```
**Result:**
```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "protocolVersion": "1.0",
    "runnerVersion": "0.1.0",
    "platform": "linux-x86_64",
    "degradedSandbox": false,
    "degradedReason": null,
    "capabilities": {
      "landlockAbi": 5,
      "seccomp": true,
      "netNamespace": false,
      "gitReadOnlyProtected": true
    }
  }
}
```
When `allowDegradedSandbox: false` (default) and Landlock or `seccomp` cannot be enforced (probed via `landlock_create_ruleset(..., LANDLOCK_CREATE_RULESET_VERSION)`), `vask-runner` returns `-32020` (`ERR_SANDBOX_UNAVAILABLE`). When `allowDegradedSandbox: true` and Landlock is missing, `vask-runner` returns `degradedSandbox: true` with `degradedReason`, and `vaskd` emits a `security.warning` event.

#### `runner.ping` (Request: Daemon -> Runner)
Params `{}`. Result `{ "ok": true, "uptimeMs": number }`.

---

### 3.2 Filesystem, Search, and Patch Operations

All path parameters are **workspace-relative** (verified against `workspaceRoot` after symlink canonicalization). Any traversal outside `workspaceRoot` or attempt to write `.git/**` without explicit Tier 2 override fails with `-32021` (`ERR_SANDBOX_PATH_DENIED`).

#### `fs.list` (Request: Daemon -> Runner)

With optional `respectVaskignore: true`, listings exclude symlinks, the rule file, and ignored paths. The result includes `ignoreDigest`, the lowercase SHA-256 of the rules (empty input if absent). Indexing requires this field. Ordinary listings are unchanged.
Depth- and count-bounded workspace directory listing (skips `.git/` by default; never follows symlinks outside `workspaceRoot`).
- **Params**: `{ "path": string, "depth"?: number, "maxEntries"?: number }` (`path` defaults to `"."`, `depth` default `2` max `4`, `maxEntries` default `200`)
- **Result**: `{ "path": string, "entries": [{ "path": string, "name": string, "kind": "file" | "dir", "size"?: number }], "truncated": bool }`

#### `fs.read` (Request: Daemon -> Runner)
- **Params**: `{ "path": string, "startLine"?: number, "endLine"?: number, "maxBytes"?: number }`
- **Result**: `{ "path": string, "sha256": string, "content": string, "truncated": bool, "totalLines": number }`

#### `fs.search` (Request: Daemon -> Runner)

Search always applies workspace-root `.vaskignore` before opening candidates. The runner rejects unsafe or invalid rules with invalid params. Limits are 64 KiB, 2,048 lines and 4,096 bytes per line.
Fast parallel code search (ripgrep-class matcher + `.gitignore` awareness).
- **Params**: `{ "query": string, "mode": "regex" | "literal", "glob"?: string, "caseSensitive": bool, "maxResults": number, "includeHidden": bool }`
- **Result**: `{ "matches": [{ "path": string, "line": number, "column": number, "lineText": string }], "truncated": bool, "durationMs": number }`

#### `fs.patch` (Request: Daemon -> Runner)
Applies structured hunks atomically with optimistic concurrency (`expectedSha256`) to prevent silent drift.
- **Params**:
  - `callId`: string
  - `dryRun`: bool
  - `operations`: array of `{ "op": "create" | "replace" | "delete" | "rename", "path": string, "newPath"?: string, "expectedSha256"?: string, "content"?: string, "hunks"?: [{ "oldStart": number, "oldLines": number, "oldText": string, "newText": string }] }`
- **Result**: `{ "applied": bool, "files": [{ "path": string, "newSha256": string | null, "bytesDelta": int }] }`
- On hash or context mismatch, returns `-32022` (`ERR_PATCH_CONFLICT`) with zero files modified (all-or-nothing rollback).

---

### 3.3 Sandboxed Command Execution

#### `exec.run` (Request: Daemon -> Runner)
- **Params**:
  - `callId`: string
  - `argv`: string[]
  - `cwd`: string (workspace-relative)
  - `sandboxProfile`: `"read_only" | "workspace_write" | "unrestricted_host"`
  - `networkMode`: `"deny" | "localhost_only" | "proxy_allowlist" | "allow"`
  - `allowGitWrite`: bool
  - `env`: object (strictly allowlisted non-secret variables)
  - `timeoutMs`: number
  - `maxOutputBytes`: number
- **Result**: `{ "callId": string, "exitCode": int | null, "signal": string | null, "timedOut": bool, "cancelled": bool, "outputTruncated": bool, "durationMs": number }`

#### `exec.cancel` (Request: Daemon -> Runner)
Cancels an in-flight `exec.run` child process group cleanly.
- **Params**: `{ "callId": string, "graceMs": number }`
- **Result**: `{ "callId": string, "cancelling": bool }`

#### `exec.output` (Notification: Runner -> Daemon)
Streams incremental stdout/stderr during `exec.run`:
- **Params**: `{ "callId": string, "seq": number, "stream": "stdout" | "stderr", "encoding": "utf8" | "base64", "data": string }`

#### `sandbox.violation` (Notification: Runner -> Daemon)
Emitted if Landlock, `seccomp`, or egress rules block an attempted syscall or path access:
- **Params**: `{ "callId": string, "mechanism": "landlock" | "seccomp" | "egress", "detail": string, "tsUnixMs": number }`

---

## 4. Cancellation, Timeouts, and Backpressure

### Cancellation
- **Standard RPC cancellation**: Either peer may send `$/cancelRequest` notification `{ "id": string | number }`.
- **Runner command cancellation**: `vaskd` sends `exec.cancel` `{ "callId": string, "graceMs": 2000 }`:
  1. `vask-runner` delivers `SIGTERM` to the entire child process group (`-pgid`).
  2. Waits up to `graceMs` (default `2000ms`).
  3. Sends `SIGKILL` to `-pgid` if any process remains alive, then resolves `exec.run` with `"cancelled": true`.

### Timeouts & Defaults

| Operation | Default Timeout | Hard Ceiling | Behavior on Expiry |
| :--- | :--- | :--- | :--- |
| `initialize` / `ping` | `5s` | `15s` | Close transport & surface startup error |
| `fs.list` / `fs.read` / `fs.search` / `fs.patch` | `10s` | `60s` | Cancel request & return `-32024` (`ERR_TIMEOUT`) |
| `exec.run` | `120s` | `1800s` | Process-group `SIGTERM` -> `SIGKILL`, return `timedOut: true` |
| LLM provider stream idle | `60s` between chunks | `300s` | Retry per backoff policy or emit `turn.failed` |

### Backpressure

A synchronous runner response that would exceed the frame limit returns `ERR_FRAME_TOO_LARGE` for the request. The runner can accept the next frame on the same connection.
- `vask-runner` enforces `maxOutputBytes` per `exec.run` and drops excess output after setting `outputTruncated: true` rather than exhausting daemon RAM.
- `vaskd` uses bounded per-client outbound queues (`256` events). If a slow GUI/TUI client falls behind, `vaskd` disconnects it cleanly; the client reconnects with `session.attach(afterSeq)` to catch up from SQLite.

---

## 5. JSON-RPC 2.0 Error Code Registry

| Code | Name | Scope | Meaning |
| :--- | :--- | :--- | :--- |
| `-32700` | Parse error | Standard | Malformed JSON frame |
| `-32600` | Invalid request | Standard | Missing `jsonrpc: "2.0"` or `method` |
| `-32601` | Method not found | Standard | Unknown RPC method |
| `-32602` | Invalid params | Standard | Schema validation failure |
| `-32603` | Internal error | Standard | Unexpected peer failure |
| `-32001` | `ERR_PROTOCOL_MISMATCH` | Shared | Incompatible major `protocolVersion` |
| `-32002` | `ERR_UNAUTHORIZED_PEER` | Client<->Daemon | Peer UID mismatch or invalid auth |
| `-32003` | `ERR_VAULT_LOCKED` | Client<->Daemon | Secret vault must be unlocked first |
| `-32004` | `ERR_SESSION_NOT_FOUND` | Client<->Daemon | Unknown `sessionId` |
| `-32005` | `ERR_INVALID_CURSOR` | Client<->Daemon | `afterSeq` out of bounds (`< 0` or `> lastSeq`) |
| `-32006` | `ERR_QUEUE_FULL` | Client<->Daemon | Session `Op` queue saturated |
| `-32010` | `ERR_PROVIDER_FAILED` | Daemon | Upstream LLM auth, quota, or network error |
| `-32011` | `ERR_POLICY_DENIED` | Daemon | Tool execution rejected by policy or user |
| `-32020` | `ERR_SANDBOX_UNAVAILABLE` | Daemon<->Runner | Kernel lacks Landlock/seccomp and `allowDegradedSandbox` is `false` |
| `-32021` | `ERR_SANDBOX_PATH_DENIED` | Daemon<->Runner | Path escape, symlink breakout, or `.git` write blocked |
| `-32022` | `ERR_PATCH_CONFLICT` | Daemon<->Runner | `expectedSha256` or hunk context mismatch |
| `-32023` | `ERR_EXEC_CANCELLED` | Daemon<->Runner | Process cancelled via `exec.cancel` |
| `-32024` | `ERR_TIMEOUT` | Shared | Request or subprocess exceeded timeout |
| `-32025` | `ERR_FRAME_TOO_LARGE` | Shared | Message exceeded 16 MiB limit |

## Client workflows in v0.9.0

The picker reads `models.list` and submits `profile/<name>/<model>` in `turn.submit.modelOverride`. The daemon resolves the configured profile and preserves local-only restrictions. History search reads persisted `op.accepted` prompts through `session.list` and `session.export` for the current workspace. Keybindings and accents stay in the client. ACP editors use [stdio](ACP_EDITORS.md). Diff statistics derive from session diffs. Single-file restore uses `session.rewind_file`. The runner supplies the ignore digest for index invalidation. Benchmark JSON, pack installation and shell completion require no extra IPC methods.
