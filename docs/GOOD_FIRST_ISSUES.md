# Good First Issues (`vask`)

Every starter task below is scoped to a single package or documentation surface, preserves `CGO_ENABLED=0`, keeps `vaskd` free of TUI dependencies, and can be verified locally with `make verify`.

---

## 1. Shell Completions (`vask completion bash|zsh|fish`)
- **Area:** [`go/cmd/vask/`](../go/cmd/vask/main.go)
- **Scope:** Add a `vask completion <bash|zsh|fish>` subcommand generating static completion scripts for all top-level subcommands (`init`, `bench`, `sessions`, `attach`, `daemon`, `auth`, `models`, `mcp`, `pack`, `run`, `index`, `diff`, `rewind`, `web`, `acp`, `agents`, `schedule`, `win-bridge`, `doctor`) and common flags (`--provider`, `--mode`, `--approval`, `--tool-scope`, `--output-format`).
- **Acceptance Criteria:**
  - `vask completion bash|zsh|fish` outputs valid shell completion syntax with exit code `0`.
  - Unknown shell arguments return exit code `2` with clear usage output.
  - Covered by an E2E test in `go/cmd/vask/cli_e2e_test.go`.

## 2. Add New Cloud & Self-Hosted Provider Presets (Mistral, Together AI, Fireworks)
- **Area:** [`go/internal/llm/presets.go`](../go/internal/llm/presets.go), [`go/internal/config/bootstrap.go`](../go/internal/config/bootstrap.go)
- **Scope:** Register OpenAI-compatible presets for `mistral` (`MISTRAL_API_KEY`), `together` (`TOGETHER_API_KEY`), and `fireworks` (`FIREWORKS_API_KEY`) in `BuiltinPresets()`, wire their environment variable auto-detection in `BootstrapFirstRun`, and update `canonicalSecretKey` in `go/cmd/vask/subcommands.go`.
- **Acceptance Criteria:**
  - `vask init --provider <name>` and `vask auth set <name>` work without custom `--base-url`.
  - Unit tests in `go/internal/llm/llm_test.go` and `go/internal/config/config_test.go` verify preset resolution and env detection.

## 3. Add a Database / SQL Offline Pack (`vask pack install db`)
- **Area:** [`go/internal/packs/packs.go`](../go/internal/packs/packs.go), [`go/internal/packs/packs_test.go`](../go/internal/packs/packs_test.go)
- **Scope:** Add a curated `db` pack (alongside `browser`, `k8s`, `mlops`, `rag`, `media`, `inference`, `git-dev`) bundling read-only/inspection MCP server templates (e.g., PostgreSQL / SQLite MCP) and starter slash commands (`/sql-explain`, `/migration-review`) using `vault:` secret placeholders.
- **Acceptance Criteria:**
  - `vask pack list`, `vask pack info db`, and `vask pack install db` pass all prerequisite checks and TOML validation tests without overwriting existing user commands.

## 4. Editor ACP Integration Guides (Neovim, Zed, JetBrains)
- **Area:** [`docs/`](../docs/), [`site/docs.html`](../site/docs.html)
- **Scope:** Document concrete, copy-pasteable editor configuration snippets for launching `vask acp` over stdio in Neovim, Zed, and JetBrains IDEs, including `--provider`, `--mode`, and `--approval` flags.
- **Acceptance Criteria:**
  - Verified against the actual `vask acp` flag surface in `go/cmd/vask/subcommands.go` and `go/internal/acp/`.
  - Written in third-person product style with copy buttons on code blocks in `site/docs.html`.

## 5. Interactive TUI Session Switcher Overlay (`/sessions` Picker)
- **Area:** [`go/internal/tui/model.go`](../go/internal/tui/model.go), [`go/internal/tui/model_test.go`](../go/internal/tui/model_test.go)
- **Scope:** Enhance `/sessions` (or add a keyboard-navigable picker modal) so users can browse persisted sessions, inspect workspace roots/status, and copy a `vask attach <id>` command or switch cleanly via daemon RPCs without leaving the TUI.
- **Acceptance Criteria:**
  - All socket I/O runs inside `tea.Cmd` workers (never synchronously inside `Update()`).
  - Unit tests in `model_test.go` cover navigation, filtering, and `Esc` dismissal.

## 6. `vask doctor --fix` Safe Remediation Suggestions
- **Area:** [`go/cmd/vask/doctor.go`](../go/cmd/vask/doctor.go), [`go/cmd/vask/cli_e2e_test.go`](../go/cmd/vask/cli_e2e_test.go)
- **Scope:** Add a non-destructive diagnostic summary / `--fix` flow to `vask doctor` that seeds missing starter commands (`config.SeedStarterCommands`), detects stale socket files when no `vaskd` PID is alive, and prints exact copy-pasteable remediation commands for missing providers or Landlock kernels.
- **Acceptance Criteria:**
  - Never silently weakens sandbox defaults or enables `--allow-degraded-sandbox` automatically.
  - Covered by tests in `go/cmd/vask/cli_e2e_test.go`.

## 7. Expand Golden JSON-RPC Fixture Coverage in `testdata/ipc/`
- **Area:** [`testdata/ipc/`](../testdata/ipc/), [`go/internal/ipc/`](../go/internal/ipc/), [`runner/crates/vask-runner/tests/ipc_fixtures.rs`](../runner/crates/vask-runner/tests/ipc_fixtures.rs)
- **Scope:** Add golden round-trip fixtures for additional edge-case error payloads and optional fields (e.g., `fs.patch` rename/delete conflict errors, `exec.run` timeout notifications) and assert parity in both Go and Rust fixture test suites.
- **Acceptance Criteria:**
  - Both `CGO_ENABLED=0 go -C go test ./internal/ipc/...` and `cargo test --manifest-path runner/Cargo.toml --test ipc_fixtures` pass with identical schema handling.

## 8. `vask-runner` Tree-Sitter / Language-Aware Chunking Enhancements for `fs_rag_search`
- **Area:** [`go/internal/daemon/rag_index.go`](../go/internal/daemon/rag_index.go)
- **Scope:** Improve pure-Go symbol-boundary chunking in `rag_index.go` for Rust (`fn `, `impl `, `struct `), TypeScript/JavaScript (`export function`, `class `), and Python (`def `, `class `) so FTS5 search hits align cleanly with function/type definitions without adding CGo dependencies.
- **Acceptance Criteria:**
  - Strictly pure Go (`CGO_ENABLED=0`), deterministic chunk boundaries, and unit tests in `go/internal/daemon/v07_features_test.go`.
