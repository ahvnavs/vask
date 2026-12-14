# Architecture Decision Records (`vask`)

This document records the locked foundational architecture decisions for **vask** as originally adopted. For current build requirements, see [go.mod](../go/go.mod) and [Cargo.toml](../runner/Cargo.toml).

---

## ADR-001: Naming & Two-Binary Go Split (`vask`, `vaskd`, `vask-runner`)

- **Decision:** Name the platform **vask** with three runtime executables: two separate Go binaries (`go/cmd/vask` for CLI/TUI and `go/cmd/vaskd` for the headless daemon) inside a single `go/go.mod`, and one Rust binary (`vask-runner`) under `runner/`.
- **Context:** Keeping a single Go module avoids multi-module versioning friction while compiling `cmd/vask` and `cmd/vaskd` separately ensures TUI libraries (`charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`) never bloat or couple into the headless daemon `vaskd`.
- **Consequences:** `go/internal/tui` is importable only by `go/cmd/vask`. CI enforces via `go -C go list -deps ./cmd/vaskd` that UI packages never enter `vaskd`.

---

## ADR-002: Pure-Go SQLite (`modernc.org/sqlite`) & Embedded SQL Migrations

- **Decision:** Use `modernc.org/sqlite` with `CGO_ENABLED=0`, WAL mode enabled, and sequential `.sql` migrations embedded via `//go:embed` and tracked in a `schema_migrations` table.
- **Context:** The `CGO_ENABLED=0` constraint forbids CGo SQLite wrappers (`mattn/go-sqlite3`). Embedded plain SQL migrations avoid external migration CLI dependencies and keep schema evolution deterministic and auditable inside `vaskd`.
- **Consequences:** Single-writer actor loops per session serialize writes cleanly under SQLite WAL mode. Future schema changes require additive sequential `NNNN_<name>.sql` files.

---

## ADR-003: Long-Lived Workspace Runner with Per-`exec.run` Child Isolation

- **Decision:** Run a long-lived `vask-runner` process per active workspace for `fs.read`, `fs.search`, and `fs.patch`, while spawning a fresh child process for every `exec.run` that applies Landlock + `seccomp-bpf` immediately before `execve`.
- **Context:** Keeping `vask-runner` warm avoids repeated Rust process startup overhead and preserves in-memory ignore/search caches for rapid file operations. However, Landlock rulesets and `seccomp-bpf` filters cannot be loosened once applied to a thread/process, and each `exec.run` may have a different `sandboxProfile` or `networkMode`.
- **Consequences:** `fs.*` calls execute in milliseconds in the long-lived runner; `exec.run` invokes `fork`/spawn per command, guaranteeing clean environment clearing (`env_clear`), fresh temp dirs, and per-call kernel enforcement without tainting the runner.

---

## ADR-004: Portable `seccomp-bpf` Egress Blocking & Fail-Closed Landlock Probe

- **Decision:** Use `seccomp-bpf` socket/syscall filtering as the portable default egress blocker (with optional `CLONE_NEWUSER | CLONE_NEWNET` namespace mode when permitted by the host). Probe Landlock at runtime via `landlock_create_ruleset(..., LANDLOCK_CREATE_RULESET_VERSION)` and fail closed if unavailable unless `--allow-degraded-sandbox` is explicitly set (emitting a `security.warning` event).
- **Context:** Inspection of this WSL2 host (`6.18.33.2-microsoft-standard-WSL2`) showed `/sys/kernel/security/lsm` is absent (`securityfs` unmounted in the container), even though `/proc/config.gz` confirms `CONFIG_SECURITY_LANDLOCK=y`, `CONFIG_LSM="landlock,..."`, and `CONFIG_SECCOMP_FILTER=y`. Moreover, unprivileged `CLONE_NEWUSER` / `CLONE_NEWNET` can be restricted in nested containers or newer Ubuntu AppArmor defaults.
- **Consequences:** Syscall probing avoids false negatives when `securityfs` is unmounted, `seccomp-bpf` blocks IPv4/IPv6 egress portably without namespace privileges, and degraded operation is impossible without explicit opt-in and an audit-logged `security.warning`.

---

## ADR-005: Dual-Mode Keyring-Free Encrypted Vault

- **Decision:** Implement a keyring-free vault (`secrets.vault`, mode `0600`) encrypted with AEAD (`XChaCha20-Poly1305`) supporting two modes: (1) default auto-generated `0600` local keyfile (`vault.key`) for zero-prompt headless startup, and (2) optional Argon2id passphrase mode (`vask auth lock` / `VASK_VAULT_PASSPHRASE` / `vask auth unlock`).
- **Context:** Headless Linux containers, SSH sessions, and WSL2 environments lack D-Bus and `gnome-keyring`. Pure passphrase-only vaults create friction in automated or background daemon launches, while plaintext `.env` files risk accidental leakage.
- **Consequences:** Out-of-the-box usage requires no interactive unlock while protecting secrets from casual leakage and keeping them strictly inside `vaskd`; security-sensitive users can upgrade to passphrase sealing at any time without changing client workflows.

---

## ADR-006: Hand-Written IPC Types Validated by Shared Golden Fixtures

- **Decision:** Maintain hand-written, idiomatic Go (`go/internal/ipc`) and Rust (`runner/crates/vask-runner`) JSON-RPC 2.0 structs verified by both `go test` and `cargo test` against shared golden fixtures under `testdata/ipc/`.
- **Context:** Cross-language code generators add build-pipeline fragility and often produce unidiomatic Go or Rust types. Golden NDJSON fixtures test exact wire compatibility, optional fields, `null` handling, and error codes directly in both languages' native test suites.
- **Consequences:** Any IPC protocol change requires updating `docs/SPEC-IPC.md` and `testdata/ipc/` alongside both Go and Rust structs, enforced automatically by both test suites.

---

## ADR-007: Bubble Tea v2 (`charm.land`) & Pinned Toolchain Minimums

- **Decision:** Standardize TUI development on `charm.land/bubbletea/v2` and `charm.land/lipgloss/v2`. Pin minimum toolchains to **Go 1.25+** (`go 1.25` in `go/go.mod`) and **Rust 1.85+ with `edition = "2024"`** (`runner/Cargo.toml`).
- **Context:** Pinning Go 1.25+ and Rust 2024 edition avoids legacy workarounds from day one. The WSL2 development environment has **`go version go1.27.4 linux/amd64`** and **`rustc 1.100.1 (20ddd0171 2026-11-25)`** installed.
- **Consequences:** All builds and CI enforce minimum Go `1.25` (`CGO_ENABLED=0`) and Rust `1.85+` (`edition = "2024"`), verified on Go `1.27.4` and Rust `1.100.1`.

---

## ADR-008: v0.1 Provider Launch Set (OpenAI-Compatible & Native Gemini)

- **Decision:** Implement two provider adapters in v0.1: (a) OpenAI-compatible `/v1/chat/completions` (covering Ollama, vLLM, LM Studio, and OpenAI-compatible gateways) and (b) native Google Gemini API (`generateContent` / `streamGenerateContent`). Defer native Anthropic Messages and OpenAI Responses APIs to v0.2.
- **Context:** Covering local/self-hosted inference (`Ollama`/`vLLM`) plus one native cloud API (`Gemini`) exercises all core normalization surfaces (streaming deltas, tool calls, usage accounting, and `local-only` vs cloud routing) with minimal v0.1 scope.
- **Consequences:** The normalized `providers` interface in `vaskd` is proven against two genuinely different wire formats in v0.1, making v0.2 adapter additions straightforward.

## ADR-009: Shared ignore rules and scoped checkpoint restores

- **Decision:** Apply workspace ignore rules in the Rust runner and store the rule digest in SQLite. Use a separate `session.rewind_file` method for a single-file restore.
- **Rationale:** A single matcher keeps search and indexing consistent. An older daemon must reject an unknown scoped request instead of interpreting it as a full rewind.
- **Consequences:** Indexing requires a runner supporting filtered listings. Scoped restores keep all other active snapshots and conversation events.
