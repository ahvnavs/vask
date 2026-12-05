# AGENTS.md — Contributor & Coding-Agent Rules (`vask`)

This repository contains **vask**, a clean-room, local-first AI coding agent platform written in **Go 1.25+** (verified on `go1.27.4 linux/amd64`; control plane `vaskd`, CLI/TUI `vask`, provider router, SQLite store) and **Rust 2024 edition (1.85+)** (verified on `rustc 1.100.1`; isolated OS sandbox runner `vask-runner`, fast search/indexing, structured diff engine).

---

## 1. Core Architectural Laws (Non-Negotiable)

1. **Two-Binary Process Boundary (`CGO_ENABLED=0`)**
   - **Never enable `cgo`** in Go packages (`CGO_ENABLED=0` must pass on all builds and tests).
   - **Never link** Rust libraries into Go via FFI, shared libraries, or `cgo`.
   - Keep `vask` (`go/cmd/vask`) and `vaskd` (`go/cmd/vaskd`) as **two separate Go binaries** under `go/go.mod` so TUI dependencies (`charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`) never enter `vaskd`.
   - All Go <-> Rust interaction occurs strictly across a process boundary using **versioned JSON-RPC 2.0** over stdio pipes or Unix domain sockets (see [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md)).
2. **Credential Isolation**
   - API keys, OAuth tokens, keyfiles, and encrypted vault passphrases live exclusively inside `vaskd`.
   - **Never** pass credentials, secret store paths, or unredacted environment variables into `vask-runner` or child sandboxed processes.
   - **Never** depend on `D-Bus`, `gnome-keyring`, or macOS/Windows interactive GUI keychains for headless operation.
3. **Client-Daemon Parity**
   - `vaskd` owns all agent loops, event persistence, scheduler jobs, and tool execution orchestration.
   - The Bubble Tea v2 TUI (`vask`), future Web/Desktop UIs, and ACP/MCP clients are pure clients attached to the `vaskd` event stream. Terminal close or SSH disconnect must never terminate running turns.
4. **Clean-Room Engineering**
   - Design all protocols, schemas, state machines, and implementations from first principles. Do not copy or port code from third-party agent harnesses.
5. **Documentation & Spec Sync**
   - Any change to IPC methods, event types, sandbox rules, or error codes must update [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md), [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md), [`docs/SECURITY.md`](docs/SECURITY.md), and the golden fixtures in [`testdata/ipc/`](testdata/ipc/) in the same change.
   - Architectural choices are recorded in [`docs/ADR.md`](docs/ADR.md); preserve existing comments and documentation unless directly invalidated by your change.

---

## 2. Repository Layout

> **Note:** Phase 1 scaffolding (`go/go.mod` and `runner/Cargo.toml`) is initialized; `go/internal/agent`, `store`, `secrets`, `providers`, `policy`, `mcp`, `acp`, `scheduler`, `tui`, and `runner/crates/vask-search`, `vask-patch` will be populated in subsequent phases.

```text
vask/
├── AGENTS.md                        # Contributor & agent rules (this file)
├── README.md                        # Project overview
├── .gitignore                       # Go, Rust, SQLite, and secret ignores
├── .agents/
│   └── agents/                      # Workspace custom reviewer agents
│       ├── go-daemon-reviewer.md
│       └── rust-sandbox-reviewer.md
├── docs/
│   ├── ARCHITECTURE.md              # System components, event loop, routing, MCP/ACP
│   ├── SPEC-IPC.md                  # Versioned JSON-RPC 2.0 contracts & error codes
│   ├── SECURITY.md                  # Threat model, sandbox rules, tiered approvals
│   ├── ROADMAP.md                   # Phased v0.1 -> v0.5 delivery plan
│   └── ADR.md                       # Locked Architecture Decision Records
├── testdata/
│   └── ipc/                         # Golden JSON-RPC 2.0 fixtures (Go & Rust source of truth)
├── go/                              # Go module (Go 1.25+, CGO_ENABLED=0)
│   ├── go.mod
│   ├── cmd/
│   │   ├── vask/                    # CLI + Bubble Tea v2 TUI client binary
│   │   └── vaskd/                   # Headless control-plane daemon binary
│   └── internal/
│       ├── agent/                   # Turn loop, Op queue, tool dispatch, subagent trees
│       ├── store/                   # modernc.org/sqlite store + //go:embed migrations
│       ├── secrets/                 # Keyring-free AEAD vault (keyfile + Argon2id passphrase)
│       ├── providers/               # Model-neutral LLM router (OpenAI-compat, Gemini, etc.)
│       ├── policy/                  # Tiered approval evaluator & prompt-injection guards
│       ├── ipc/                     # Client<->Daemon & Daemon<->Runner JSON-RPC transport
│       ├── mcp/                     # MCP client & server bridges
│       ├── acp/                     # Agent Client Protocol server
│       ├── scheduler/               # Durable cron & one-shot task runner
│       └── tui/                     # Bubble Tea v2 + Lip Gloss v2 UI (only imported by cmd/vask)
└── runner/                          # Rust workspace (Rust 2024 edition, 1.85+)
    ├── Cargo.toml
    └── crates/
        ├── vask-runner/             # Long-lived JSON-RPC server & per-exec child spawner
        ├── vask-sandbox/            # Linux Landlock + seccomp-bpf + optional netns isolation
        ├── vask-search/             # Fast parallel code search & indexing
        └── vask-patch/              # Precondition-checked structured diff applicator
```

---

## 3. Coding Conventions

### Go (`go/cmd/vask`, `go/cmd/vaskd`, `go/internal/...`)
- **Minimum toolchain**: Go `1.25` (active environment: `go1.27.4 linux/amd64`; `CGO_ENABLED=0` enforced everywhere).
- **Pure-Go SQLite**: Use `modernc.org/sqlite` with WAL mode enabled and sequential embedded SQL migrations (`//go:embed`) tracked in `schema_migrations`.
- **UI dependency firewall**: Only `go/cmd/vask` and `go/internal/tui` may import `charm.land/bubbletea/v2` or `charm.land/lipgloss/v2`. `go/cmd/vaskd` must stay headless and free of TUI dependencies.
- **Explicit context propagation**: Every daemon turn, RPC call, SQL query, and provider stream accepts `context.Context` for cooperative cancellation.
- **Immutable event log**: Never mutate historical rows in the SQLite `events` table; derive session state from append-only events and periodic snapshots.
- **Structured errors**: Map internal failures to the JSON-RPC error codes defined in `docs/SPEC-IPC.md`; never leak secret values in error strings or logs.

### Rust (`runner/`)
- **Minimum toolchain**: Rust `1.85+` using `edition = "2024"` (active environment: `rustc 1.100.1 (20ddd0171 2026-11-25)`).
- **Per-exec child isolation**: `vask-runner` stays alive per workspace for `fs.read`/`fs.search`/`fs.patch`, and spawns a fresh child process for every `exec.run` applying Landlock + `seccomp-bpf` immediately before `execve`.
- **Fail-closed sandboxing**: Probe Landlock via `landlock_create_ruleset(..., LANDLOCK_CREATE_RULESET_VERSION)` at runtime. If Landlock or `seccomp` cannot be applied, reject execution unless `--allow-degraded-sandbox` was explicitly enabled (and emit a security warning event).
- **Minimal ambient authority**: Clear child environment (`env_clear`), enforce read-only `.git` (unless Tier 2 explicitly permits), and canonicalize paths to prevent symlink escapes outside workspace roots.
- **Zero panic across IPC**: Handle malformed JSON-RPC requests, invalid UTF-8 in subprocess output, and broken pipes gracefully without panicking.

---

## 4. Required Verification Commands

Once `go/go.mod` and `runner/Cargo.toml` are initialized, every PR or agent task modifying code must pass:

### Go Verification (No CGo)
```bash
CGO_ENABLED=0 go -C go build ./...
CGO_ENABLED=0 go -C go vet ./...
CGO_ENABLED=0 go -C go test ./...
```
*(Verify `vaskd` does not transitively import `charm.land/bubbletea/v2` via `go -C go list -deps ./cmd/vaskd`. Run `go -C go test -race ./...` only in CI lanes where cgo race-detector runtime is permitted, without introducing cgo imports in project code.)*

### Rust Verification
```bash
cargo fmt --check --manifest-path runner/Cargo.toml
cargo clippy --manifest-path runner/Cargo.toml --all-targets -- -D warnings
cargo test --manifest-path runner/Cargo.toml
```

### Cross-Boundary Contract & Security Verification
- Both `go test` and `cargo test` validate serialization/deserialization against all fixtures in `testdata/ipc/`.
- Linux sandbox integration tests verify Landlock filesystem rules, `.git` read-only protection, `seccomp-bpf` egress blocking, and `--allow-degraded-sandbox` warning behavior.

---

## 5. Agent Workflow Rules

1. Read [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md), [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md), [`docs/SECURITY.md`](docs/SECURITY.md), and [`docs/ADR.md`](docs/ADR.md) before designing or editing cross-process interfaces.
2. Never relax sandbox rules, skip approval checks, import UI packages into `vaskd`, or add `cgo` dependencies.
3. Keep functions small, avoid duplicating logic across providers or RPC handlers, and write tests covering failure, timeout, and cancellation paths.
4. Before reporting work complete, run the relevant verification commands and report exact pass/fail output.
