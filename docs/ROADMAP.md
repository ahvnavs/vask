# Delivery Roadmap (`vask`)

This roadmap takes **vask** from an initial thin vertical slice (**v0.1**) to a durable multi-agent platform with browser MCP, WSL-to-Windows desktop integration, and a local Web UI (**v0.5**). Every milestone has strict, testable exit criteria.

---

## v0.1 — Thin End-to-End Vertical Slice

**Goal:** Prove the two-binary `CGO_ENABLED=0` Go (`vask` + `vaskd`) and Rust (`vask-runner`) architecture end-to-end with one session, OpenAI-compatible + native Gemini providers, SQLite event persistence, kernel sandboxing, keyring-free auth, and TUI detach/reattach.

### Scope
- **Build & IPC Foundation**:
  - `go/go.mod` (Go `1.25+`, `CGO_ENABLED=0`, separate `go/cmd/vask` and `go/cmd/vaskd`) + `runner/Cargo.toml` (Rust 2024 edition, `1.85+`).
  - Hand-written NDJSON JSON-RPC 2.0 transport verified against golden fixtures in `testdata/ipc/`.
  - `vaskd` UDS listener (`0600` + `SO_PEERCRED`) and `vask` auto-spawn/attach.
- **Persistence & Auth**:
  - Pure-Go SQLite (`modernc.org/sqlite`) WAL event log with `//go:embed` sequential `.sql` migrations (`schema_migrations`, `sessions`, `events`).
  - Keyring-free encrypted vault (`secrets.vault` with default `0600` keyfile + AEAD, plus optional Argon2id passphrase lock via `VASK_VAULT_PASSPHRASE` / `vask auth lock`).
- **v0.1 Provider Adapters**:
  - Normalized provider router with **(1) OpenAI-compatible `/v1/chat/completions`** (Ollama, vLLM, OpenAI-compatible endpoints) and **(2) Native Google Gemini API**.
- **Long-Lived Rust Runner (`vask-runner`)**:
  - Persistent per-workspace runner for `fs.read`, `fs.search` (parallel regex/glob), and `fs.patch` (SHA-256 optimistic lock + atomic rollback).
  - Per-`exec.run` forked child applying Landlock (probed via `landlock_create_ruleset`) + `seccomp-bpf` portable egress blocking immediately before `execve`, read-only `.git`, `env_clear()`, and explicit `--allow-degraded-sandbox` warning path.
- **Bubble Tea v2 TUI (`vask`)**:
  - Built with `charm.land/bubbletea/v2` and `charm.land/lipgloss/v2` (strictly excluded from `vaskd`).
  - Submit prompt (`turn.submit`), view streaming assistant/tool deltas, approve/deny Tier 1/2 prompts, detach cleanly (`Ctrl+C`/close terminal) and reattach via `session.attach(afterSeq)`.

### v0.1 Exit Criteria
- [x] `CGO_ENABLED=0 go -C go build ./...` and `CGO_ENABLED=0 go -C go test ./...` pass with zero cgo dependencies.
- [x] `go -C go list -deps ./cmd/vaskd` confirms zero imports of `charm.land/bubbletea/v2` or `charm.land/lipgloss/v2`.
- [x] `cargo test` and `cargo clippy -- -D warnings` pass for `runner/Cargo.toml`, and both Go and Rust pass all `testdata/ipc/` golden fixture tests.
- [x] Integration test proves closing/killing `vask` TUI mid-turn leaves `vaskd` running, and reattaching with `afterSeq` replays missed events with zero gaps.
- [x] Sandbox integration test confirms `exec.run` child fails to write outside `workspaceRoot`, fails to modify `.git/hooks`, fails outbound TCP/UDP via `seccomp-bpf` when `networkMode: deny`, and receives zero daemon API keys in `env`.
- [x] Headless test confirms `vask auth` + `vaskd` run in a minimal Linux container with no D-Bus / `gnome-keyring` installed.

---

## v0.2 — Full Provider Router, Tiered Policy & Hardening

**Goal:** Production-grade daily coding driver with additional cloud adapters, context compaction, robust cancellation, and polished TUI ergonomics.

### Scope
- **Expanded Model-Neutral Provider Router**:
  - Add native Anthropic Messages API and OpenAI Responses API alongside OpenAI-compat and Gemini.
  - Profile routing (`fast`, `coding`, `reasoning`, `local-only`) and rate-limit backoff/failover.
- **Context Compaction & Snapshots**:
  - SQLite `snapshots` table + automatic context summarization/compaction when approaching model window limits.
- **Policy & Diff Hardening**:
  - Full Tier 0 / Tier 1 / Tier 2 classifier with `allow_once` / `allow_session` / `deny` grants persisted in `approvals`.
  - Pre-commit output redactor scrubbing vault secrets from events and logs.
  - Backpressure handling (bounded client outbound queues + slow-consumer reconnect via `afterSeq`).
  - Optional `CLONE_NEWUSER | CLONE_NEWNET` network namespace isolation when permitted by host kernel/AppArmor.

### v0.2 Exit Criteria
- [x] Contract test suite verifies identical normalized turn behavior across OpenAI-compat, Gemini, and Anthropic streams.
- [x] Compaction test demonstrates a long multi-turn session resuming from a snapshot + tail events without exceeding context limits.
- [x] Fault-injection tests verify `turn.interrupt` / `exec.cancel` terminates process trees (`SIGTERM` -> `SIGKILL`) within `graceMs` and leaves zero orphan subprocesses.
- [x] Redaction test verifies injected dummy secrets in `vaskd` never appear in SQLite `events` or `tool.output_delta`.

---

## v0.3 — MCP, ACP, Scheduler & Egress Proxy

**Goal:** Open the platform to IDE editors (ACP), external tools (MCP), background scheduled jobs, and controlled network access.

### Scope
- **MCP Integration**:
  - MCP client in `vaskd` (stdio + Streamable HTTP) with untrusted-data tagging and Tier 2 default policy gating.
  - Policy-gated MCP server endpoint.
- **ACP Server (`vask acp`)**:
  - Agent Client Protocol adapter bridging editor requests to `vaskd` sessions over UDS/stdio.
- **Durable Scheduler**:
  - SQLite-backed `jobs` runner supporting one-shot timers and 5-field cron schedules, parking on `awaiting_approval` if Tier 2 is hit while detached.
- **Controlled Egress (`proxy_allowlist`)**:
  - Daemon-mediated HTTP/HTTPS allowlist proxy inside `vaskd` for approved `exec.run` tasks without exposing raw host networking.

### v0.3 Exit Criteria
- [x] ACP smoke test attaches a mock IDE client and TUI simultaneously to the same `vaskd` session with synchronized event streams.
- [x] Cron/one-shot scheduler test triggers a background turn after daemon restart and persists results to SQLite.
- [x] Untrusted MCP test confirms prompt injection in an MCP tool response cannot trigger a Tier 1/2 tool call without human approval.
- [x] Egress proxy test allows allowlisted domain fetches while blocking non-allowlisted destinations and stripping daemon auth headers.

---

## v0.4 — Multi-Agent Durability & Workspace Isolation

**Goal:** Support coordinated parent/child subagent trees that survive daemon restarts and execute safely in parallel.

### Scope
- **Subagent Event Trees**:
  - Parent-child session/turn linkage (`parentSessionId`, `spawnedByTurnId`) in SQLite.
  - Message passing between coordinator and worker agents recorded as durable events.
- **Parallel Isolated Workspaces**:
  - Per-worker runner instances + git worktree or copy-on-write workspace isolation so parallel subagents never corrupt each other's files.
- **Crash Recovery**:
  - On `vaskd` restart, interrupted in-flight turns transition cleanly to `failed` (recoverable) or resume idempotent steps from the last committed `seq`.

### v0.4 Exit Criteria
- [x] Multi-agent test fans out 3 concurrent worker subagents across isolated worktrees, aggregates results, and merges cleanly.
- [x] Daemon crash test (`SIGKILL` `vaskd` mid-orchestration, then restart) recovers parent/child state from SQLite without corrupted projections or leaked `vask-runner` orphans.

---

## v0.5 — Browser MCP, WSL-to-Windows Desktop Bridge & Local Web UI

**Goal:** Deliver multi-surface client parity (TUI + Web UI + Windows desktop host integration from WSL2) and browser automation.

### Scope
- **Local Web UI Client**:
  - Serves static SPA from `127.0.0.1` (random bearer token + Origin/CSRF check) subscribing to `vaskd` over UDS-to-WebSocket/SSE JSON-RPC 2.0 bridge using the exact `session.attach(afterSeq)` protocol.
- **Browser MCP**:
  - Pre-wired Playwright/Chrome DevTools MCP integration gated behind Tier 2 / domain-scoped policies and untrusted-DOM prompt-injection defenses.
- **WSL-to-Windows Desktop Bridge (`vask-win-bridge`)**:
  - Rust stdio MCP server (`vask-win-bridge.exe`) launched natively across the WSL2 boundary via `vaskd`'s `mcpclient` `CommandTransport` (zero open Windows TCP ports), exposing UI Automation inspection (`win_list_windows`, `win_inspect_tree`, `win_screenshot`) and gated interaction (`win_focus_window`, `win_click`, `win_type`).
  - Hardcoded host-escape process blocklist, `IsPassword` redaction, shell-escape key blocking, Tier 1/Tier 2 daemon gating, and `vask win-bridge status|install` setup subcommands.

### v0.5 Exit Criteria
- [x] TUI and Local Web UI attach concurrently to the same running session; submitting an `Op` or approving a tool call in either client updates both in real time.
- [x] Closing browser + terminal leaves a multi-agent task running in `vaskd`; reopening Web UI replays the full timeline via `afterSeq`.
- [x] WSL2 <-> Windows desktop bridge (`vask-win-bridge`) enforces the hardcoded host-escape blocklist, `IsPassword` redaction, Tier 1 read gating, and Tier 2 (`allow_once` only) mutation gating while `vask-runner` remains isolated inside Linux Landlock + `seccomp`.
- [x] Browser MCP / MCP integration executes a read/inspect workflow while blocking unauthorized escalation without human approval.
