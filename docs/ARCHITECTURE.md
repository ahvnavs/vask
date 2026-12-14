# System Architecture (`vask`)

**vask** is a clean-room, local-first AI coding agent platform split across a **Go 1.26+ control plane** (`CGO_ENABLED=0`, two binaries: `vask` and `vaskd`) and a **Rust 2024 edition (1.85+) execution sandbox** (`vask-runner`). `vaskd` owns durable state, credentials, LLM routing, and policy enforcement; clients (`vask` TUI, local Web UI, ACP editors) are stateless views over a replayable event stream.

---

## 1. Two-Language / Three-Binary Process Boundary

`vask` enforces a hard process boundary with **zero `cgo`**, **zero shared memory**, and **strict separation between UI and daemon dependencies**:

```mermaid
flowchart LR
    TUI["vask (Go CLI + Bubble Tea v2)"] -->|UDS JSON-RPC 2.0| Daemon["vaskd (Go Headless Daemon)"]
    GUI["Local Web UI"] -->|HTTP / WebSocket| Web["vask web"] -->|UDS JSON-RPC 2.0| Daemon
    IDE["Editor"] -->|stdio| ACP["vask acp"] -->|UDS JSON-RPC 2.0| Daemon
    Daemon -->|modernc.org/sqlite| SQLite["SQLite Event Store"]
    Daemon -->|AEAD| Vault["Encrypted Secret Vault"]
    Daemon -->|HTTP / HTTPS| LLM["LLM Router (OpenAI-compat, Gemini, etc.)"]
    Daemon -->|MCP| MCP["External MCP Servers"]
    Daemon -->|stdio / UDS JSON-RPC 2.0| Runner["vask-runner (Long-lived Workspace Daemon)"]
    Runner -->|fork + Landlock + seccomp + execve| Child["Isolated Child Process (per exec.run)"]
```

### Component Inventory

| Component | Binary / Module | Core Responsibilities | Forbidden Responsibilities |
| :--- | :--- | :--- | :--- |
| **`vask` CLI / TUI** | `go/cmd/vask` (Go 1.26+, `charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`) | User input (`Op` submission), live event rendering, approval prompts, auto-starting/attaching to `vaskd`, clean detach on SIGTERM/SIGHUP/SSH drop | Running LLM requests directly, opening SQLite directly, storing keys, touching sandboxed execution directly |
| **`vaskd` Control Plane** | `go/cmd/vaskd` (Go 1.26+, `CGO_ENABLED=0`, headless) | Session lifecycle, `Op` queue, agent turn loop, SQLite event log, secret vault, LLM provider router, policy engine, scheduler, MCP/ACP servers | Importing TUI packages (`bubbletea`/`lipgloss`), linking Rust via `cgo`, executing untrusted shell commands directly without `vask-runner` |
| **SQLite Event Store** | `go/internal/store` (`modernc.org/sqlite` + `//go:embed` SQL migrations) | Append-only `events` table, monotonic per-session `seq`, `schema_migrations`, session projections, periodic snapshots, scheduler jobs | Storing unredacted API keys, mutating historical event rows |
| **Encrypted Secret Vault** | `go/internal/secrets` (inside `vaskd`) | Keyring-free file encryption: default `0600` local keyfile + AEAD `secrets.vault`, plus optional Argon2id passphrase lock mode | Requiring D-Bus or `gnome-keyring`; passing secrets to `vask-runner` env |
| **`vask-runner`** | `runner/crates/vask-runner` (Rust 2024 edition) | Long-lived per-workspace server for `fs.read`, `fs.search`, `fs.patch`; spawns fresh child per `exec.run` applying Landlock + `seccomp-bpf` before `execve` | Holding LLM credentials, making autonomous LLM calls, bypassing daemon approval tokens |

---

## 2. Client-Daemon Parity & Detach/Reattach Semantics

Every interactive session is hosted inside `vaskd`, not inside the terminal process:

1. **Daemon Lifecycle**: `vask` checks for an active Unix domain socket (default `$XDG_RUNTIME_DIR/vask/vaskd.sock`, fallback `~/.local/state/vask/vaskd.sock`). If absent, `vask` spawns `vaskd` detached in its own session (`setsid`) before connecting.
2. **Disconnect Independence**: If the user closes the terminal, loses an SSH connection, or kills `vask`, `vaskd` logs client detachment and **continues executing active turns, tool runs, and scheduled jobs**.
3. **Replay + Live Tail (`afterSeq`)**:
   - Every session event is assigned a strictly increasing integer `seq` (`1, 2, 3...`) committed to SQLite before broadcast.
   - `session.export` assembles a read-only, redacted transcript from the session projection and stored events.
   - Any client (TUI, Web UI, Desktop bridge) attaches with `session.attach(sessionId, afterSeq)`.
   - `vaskd` streams persisted events with `seq > afterSeq` from SQLite and seamlessly transitions into live in-memory fan-out without gaps or duplicates.
4. **Pending Approval Durability**: If a turn requests Tier 1/Tier 2 approval while zero clients are attached, the turn transitions to `awaiting_approval` and parks safely in SQLite until any authorized client reattaches and submits `approval.respond`.

---

When a terminal client cannot keep up with its bounded event buffer, its event stream closes explicitly. The client can reconnect from its last processed sequence, and the connection can still carry ordinary RPC replies.

## 3. Event-Loop Lifecycle (`Op` Queue -> `Event` Stream -> SQLite)

Each session runs an isolated single-writer actor loop inside `vaskd` to eliminate lock contention and race conditions across concurrent clients.

| Stage | Mechanism | Behavior & Guarantees |
| :--- | :--- | :--- |
| **1. `Op` Ingestion** | Bounded per-session `Op` queue (`turn.submit`, `approval.respond`, `turn.interrupt`, `session.compact`) | Operations are validated against session state and peer credentials, assigned an `opId`, and persisted as input events (`op.accepted`). |
| **2. Context Assembly** | Projection reader + token budgeter | Builds provider messages from the latest snapshot + subsequent events, system prompt, active workspace metadata, and available tool schemas. |
| **3. Provider Turn** | Model-neutral router stream | Streams assistant text deltas, reasoning summaries (when exposed), and proposed tool calls. Every delta or completion is mapped to typed events. |
| **4. Policy Gate** | Deterministic policy evaluator | Classifies each proposed tool call into **Tier 0** (read-only), **Tier 1** (workspace-write), or **Tier 2** (external/destructive). Checks session grants or emits `approval.requested`. |
| **5. Runner Execution** | `vaskd` <-> long-lived `vask-runner` JSON-RPC 2.0 | Dispatches `fs.search`, `fs.read`, `fs.patch` directly in the warm workspace runner, or `exec.run` to a freshly forked/sandboxed child process. Streams `exec.output` chunks as `tool.output_delta` events. |
| **6. Commit & Fan-Out** | SQLite WAL transaction -> broadcaster | Events are written sequentially to SQLite (`events` table) before fanning out to all attached clients subscribed to `sessionId`. |

### Core SQLite Tables & Embedded Migrations

Migrations live as sequential `NNNN_<name>.sql` files embedded via `//go:embed` in `go/internal/store/migrations/` and tracked in `schema_migrations`:

| Table | Purpose | Key Columns |
| :--- | :--- | :--- |
| `schema_migrations` | Applied migration tracking | `version` (PK), `applied_at_unix_ms` |
| `sessions` | Session metadata & current projection state | `session_id`, `workspace_root`, `status`, `active_turn_id`, `last_seq`, `created_at`, `updated_at` |
| `events` | Immutable append-only audit & replay log | `session_id`, `seq` (PK), `turn_id`, `op_id`, `type`, `payload_json`, `ts_unix_ms` |
| `snapshots` | Periodic compacted state to bound replay cost | `session_id`, `at_seq`, `context_blob`, `policy_grants_json`, `created_at` |
| `approvals` | Durable pending & resolved approval decisions | `approval_id`, `session_id`, `turn_id`, `tier`, `decision`, `scope`, `resolved_at` |
| `jobs` | Scheduler definitions & run history | `job_id`, `cron_expr`, `next_run_at`, `session_template_json`, `enabled` |

---

## 4. Runner Lifecycle & IPC Source of Truth

1. **Long-Lived Workspace Runner (`vask-runner`)**:
   - `vaskd` spawns one `vask-runner` process per active `workspaceRoot` (over private `stdin`/`stdout` NDJSON pipes) and reuses it across turns for low-latency `fs.read`, `fs.search` (warm ignore/index cache), and `fs.patch`.
   - For every `exec.run`, `vask-runner` forks a **fresh child process** that clears its environment, opens pipes, applies Landlock + `seccomp-bpf` (and optional `CLONE_NEWUSER | CLONE_NEWNET` when requested and supported), and calls `execve`. If sandbox setup fails, the child aborts immediately without executing the command.
   - If `vask-runner` crashes or hits an unexpected error, `vaskd` logs a `runner.restarted` diagnostic event, respawns the workspace runner, and completes `initialize`.
2. **IPC Contract Verification (`testdata/ipc/`)**:
   - Go (`go/internal/ipc`) and Rust (`runner/crates/vask-runner`) maintain hand-written, idiomatic strongly typed structs validated in CI and local tests against shared golden JSON-RPC 2.0 fixtures under [`testdata/ipc/`](../testdata/ipc/).

---

## 5. Model-Neutral LLM Provider Router

`vaskd` abstracts provider wire formats behind an internal **Normalized Turn Stream**:

| Layer | Design Details |
| :--- | :--- |
| **Normalized Request** | Canonical message list (`system`, `user`, `assistant`, `tool_result`), normalized JSON Schema tool definitions, temperature/max_tokens, and optional reasoning effort hint. |
| **Normalized Stream Events** | `stream.text_delta`, `stream.reasoning_delta`, `stream.tool_call_delta`, `stream.tool_call_ready`, `stream.usage`, `stream.done`, `stream.error`. |
| **Provider adapters** | Native Anthropic Messages (`/v1/messages`) with streamed tool calls and grouped tool results,  **(1) OpenAI-compatible `/v1/chat/completions`** (covering Ollama, vLLM, LM Studio, and OpenAI-compatible gateways) and **(2) Native Google Gemini API** (`generateContent` / `streamGenerateContent`). |
| **Provider presets** | 9 cloud presets and 4 local engines, plus a custom OpenAI-compatible endpoint. Gemini defaults to `gemini-3.5-flash-lite`. |
| **Routing & Failover** | Profile-based selection (`fast`, `coding`, `reasoning`, `local-only`). Supports per-provider rate-limit backoff, context-window validation, and optional fallback chain (disabled in strict `local-only` privacy mode). |
| **Token & Cost Accounting** | Extracts provider-reported input/output/cached tokens into `turn.usage` events stored in SQLite. |

---

The `vask bench` `simple_reply` check uses a reply-only turn. The daemon resolves the configured provider and model and streams the single submitted prompt through the usual event lifecycle. The provider receives no conversation history, workspace context, or tool schemas.

The runner evaluates `.vaskignore` for both search and filtered directory listings. The daemon serializes indexing per workspace, checks the digest before and after scanning, and commits it with the file and FTS5 updates in migration 0005. A digest mismatch triggers a refresh before a RAG query.

`session.rewind_file` uses the session maintenance lock and runner patch preconditions. It marks only the selected snapshots as rewound and emits `session.file_rewound`. The active timeline still includes the turn. Scheduled sessions record `schedule.triggered` before submission and `schedule.status` when the latest run changes state.

## 6. MCP & ACP Boundaries

### Model Context Protocol (MCP)
- **MCP Client (`vaskd` -> External Tools)**:
  - `vaskd` acts as the MCP host/client over stdio or Streamable HTTP.
  - External MCP tools are **untrusted by default**: tool descriptors are namespaced (`mcp.<server>.<tool>`), results are tagged as untrusted external data, and every invocation passes through the `vaskd` Policy Gate (default Tier 2 unless explicitly allowlisted as Tier 0 read-only).
  - Local stdio MCP servers that do not require daemon secrets run through `vask-runner` when sandbox-compatible, or as explicitly approved host-side processes with filtered environments.
- **MCP Server (`vaskd` exposing tools)**:
  - Policy-gated MCP server endpoint allowing external tools to query workspace search or submit bounded jobs without exposing raw daemon secrets.

### Agent Client Protocol (ACP)
- **ACP Server (`vaskd` / `vask acp`)**:
  - Exposes `vaskd` sessions over stdio or UDS using ACP semantics so editors/IDEs can open sessions, stream diffs/messages, and relay approval prompts.
  - ACP is strictly a **client adapter** inside Go—translating ACP requests into `vaskd` `Op` submissions and `vaskd` events back into ACP notifications—preserving full parity with the TUI and SQLite log.

---

## 7. Scheduler & Durable Background Tasks

- `vaskd` includes an embedded **Scheduler** backed by the SQLite `jobs` table.
- Supports one-shot timers and standard 5-field cron expressions.
- When a job fires, the scheduler enqueues a `turn.submit` Op into a dedicated or target session with an explicit **headless execution policy** (pre-authorized Tier 0/1 bounds, pausing at `awaiting_approval` if a Tier 2 action is proposed).

---

## 8. Keyring-Free Headless Auth & Secret Store

Designed for headless Linux servers, containers, SSH sessions, and WSL2 without D-Bus or `gnome-keyring`:

1. **Storage Location**: `$XDG_CONFIG_HOME/vask/secrets.vault` (mode `0600`) paired with `$XDG_CONFIG_HOME/vask/vault.key` (mode `0600`) in default keyfile mode.
2. **Dual Unlock Modes**:
   - **Default Keyfile Mode**: On first initialization, `vaskd` generates a cryptographically random 256-bit keyfile (`0600`) so headless CLI/daemon usage works with zero interactive prompts while encrypting secrets at rest with AEAD (**XChaCha20-Poly1305**).
   - **Argon2id Passphrase Mode**: Users requiring passphrase protection run `vask auth lock` (converting or sealing the vault under an **Argon2id**-derived key). Unlock via `VASK_VAULT_PASSPHRASE` env var (read once by `vaskd` at startup and scrubbed from env) or `vask auth unlock` (`Client -> Daemon` over UDS).
   - **Explicit Env Provider Fallback**: When configured, `OPENAI_API_KEY` / `GEMINI_API_KEY` are read exclusively by `vaskd` provider adapters.
3. **Zero Leakage**: Secrets never enter SQLite, never enter `vask-runner` IPC payloads, and are masked by a deterministic output redactor before events are persisted or streamed.
