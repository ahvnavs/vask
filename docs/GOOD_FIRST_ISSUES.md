# Good First Issues (`vask`)

Welcome! Each issue below is self-contained, well-scoped for a first contribution, and respects `vask`'s core invariants:

- **Go (`go/`)**: `CGO_ENABLED=0` everywhere, pure-Go dependencies only, and **zero TUI dependencies** in `vaskd` (`go list -deps ./cmd/vaskd`).
- **Rust (`runner/`)**: Fail-closed Landlock + `seccomp-bpf` sandboxing, zero panics across IPC.
- **Verification**: All PRs must pass `make verify`.

---

## Issue #9 — Fish & Zsh Dynamic Argument Completion Helpers
- **Area:** `go/cmd/vask/completion.go`, `go/cmd/vask/cli_e2e_test.go`
- **Scope:** Extend `vask completion <zsh|fish>` with dynamic argument completers for active session IDs (`vask attach`), installed pack names (`vask pack info|install`), and configured model/provider names (`--provider`, `--model`).
- **Acceptance Criteria:**
  - Dynamic helpers query `vask` subcommands cleanly with short timeouts and fail silently on daemon-down states.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - E2E tests in `cli_e2e_test.go` and `make verify` pass.

## Issue #10 — Anthropic Native Messages API Provider Preset
- **Area:** `go/internal/llm/`, `go/internal/config/bootstrap.go`, `go/cmd/vask/subcommands.go`
- **Scope:** Add native Anthropic Messages API support (`anthropic` / `claude` preset, `https://api.anthropic.com/v1/messages`, `ANTHROPIC_API_KEY`) with streaming tool calls and env var auto-detection in `BootstrapFirstRun`.
- **Acceptance Criteria:**
  - `vask init --provider anthropic` and `vask auth set anthropic` work without `--base-url`.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `llm_test.go` and `config_test.go` + `make verify` pass.

## Issue #11 — Interactive `/models` Picker Overlay in Bubble Tea v2 TUI
- **Area:** `go/internal/tui/overlays.go`, `go/internal/tui/model.go`, `go/internal/tui/model_test.go`
- **Scope:** Turn `/models` into a keyboard-navigable modal overlay (`Up/Down` or `j/k` to navigate, type to filter, `Enter` to switch active model/provider via async `tea.Cmd`, `Esc` to close).
- **Acceptance Criteria:**
  - All daemon RPCs run inside `tea.Cmd` workers, never synchronously in `Update()`.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `model_test.go` and `make verify` pass.

## Issue #12 — Docker & Terraform Offline Packs
- **Area:** `go/internal/packs/packs.go`, `go/internal/packs/packs_test.go`
- **Scope:** Add curated `docker` and `terraform` offline packs bundling read-only/inspection MCP server templates (using `vault:` placeholders), prerequisite checks (`docker`, `terraform`), and starter slash commands (`/dockerfile-review`, `/tf-plan-review`).
- **Acceptance Criteria:**
  - `vask pack list`, `vask pack info docker|terraform`, and `vask pack install` pass TOML validation without overwriting existing user commands.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `packs_test.go` and `make verify` pass.

## Issue #13 — Session Export to Markdown & JSON
- **Area:** `go/cmd/vask/subcommands.go`, `go/cmd/vask/cli_e2e_test.go`
- **Scope:** Add `vask sessions export <id> --format md|json` to export a session's transcript, tool calls, and metadata to stdout or `--output <path>`.
- **Acceptance Criteria:**
  - Cleanly formats Markdown (headings, code blocks) and structured JSON; exits `2` on invalid format.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - E2E tests in `cli_e2e_test.go` and `make verify` pass.

## Issue #14 — Custom Keybindings & Theme Accent Presets in `vask.toml`
- **Area:** `go/internal/config/`, `go/internal/tui/styles.go`
- **Scope:** Support `[tui]` configuration in `vask.toml` for accent color presets (`default`, `nord`, `catppuccin`, `mono`) and custom keybinding overrides while preserving transparent terminal-native backgrounds.
- **Acceptance Criteria:**
  - Invalid/unknown presets fall back safely to `default` with a non-fatal warning.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests and `make verify` pass.

## Issue #15 — `vask diff --stat` & Per-File Rewind
- **Area:** `go/cmd/vask/subcommands.go`, `go/internal/daemon/`, `go/cmd/vask/cli_e2e_test.go`
- **Scope:** Add `--stat` summary output to `vask diff` and `--file <path>` filtering to `vask rewind <id>` so users can restore a single file from a turn snapshot.
- **Acceptance Criteria:**
  - Preserves immutable event log and snapshot integrity.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - E2E tests and `make verify` pass.

## Issue #16 — Workspace `.vaskignore` Support for `fs_search` and `vask index`
- **Area:** `go/internal/daemon/rag_index.go`, `go/internal/daemon/v07_features_test.go`
- **Scope:** Parse workspace `.vaskignore` glob patterns in `collectIndexableFiles` and `fs_rag_search` so large generated/vendor directories are skipped cleanly.
- **Acceptance Criteria:**
  - Pure-Go glob matching with zero CGo dependencies.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `v07_features_test.go` and `make verify` pass.

## Issue #17 — VS Code & Cursor ACP / Task Integration Guide
- **Area:** `docs/ACP_EDITORS.md`, `site/docs.html`
- **Scope:** Add copy-pasteable VS Code and Cursor `tasks.json` and stdio ACP extension configuration examples (showing `--provider`, `--model`, `--approval`) to `docs/ACP_EDITORS.md` and `site/docs.html` with copy buttons.
- **Acceptance Criteria:**
  - Matches exact `vask acp` CLI flags; zero broken links/anchors.
  - `make verify` passes.

## Issue #18 — Multi-Line Prompt History Search (`Ctrl+R` in TUI Composer)
- **Area:** `go/internal/tui/model.go`, `go/internal/tui/model_test.go`
- **Scope:** Add reverse-incremental prompt history search (`Ctrl+R` or `Up` on empty composer) across previous prompts in the current session, with `Enter` to insert and `Esc` to cancel.
- **Acceptance Criteria:**
  - Does not block `Update()` or conflict with existing `Ctrl+C`/`Ctrl+D` detach bindings.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `model_test.go` and `make verify` pass.

## Issue #19 — OpenTelemetry / JSON Metrics Export for `vask bench`
- **Area:** `go/cmd/vask/subcommands.go`, `go/cmd/vask/cli_e2e_test.go`
- **Scope:** Add `--json` structured metrics output (TTFT, tokens/sec, total duration, provider/model metadata) to `vask bench`.
- **Acceptance Criteria:**
  - Valid, deterministic JSON schema on stdout; exits `0` on success.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - E2E tests and `make verify` pass.

## Issue #20 — Additional IPC Golden Fixtures for Subagent & Schedule Events
- **Area:** `testdata/ipc/`, `go/internal/ipc/ipc_test.go`, `runner/crates/vask-runner/tests/ipc_fixtures.rs`
- **Scope:** Add golden JSON-RPC 2.0 round-trip fixtures for subagent lifecycle notifications and scheduled task triggers, asserting parity in both Go and Rust test suites.
- **Acceptance Criteria:**
  - Both `go test ./internal/ipc` and `cargo test --test ipc_fixtures` validate all fixtures.
  - `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - `make verify` passes.

## Issue #21 — Windows Bridge Multi-Monitor DPI & Window Bounds Tests
- **Area:** `runner/crates/vask-win-bridge/`
- **Scope:** Add unit tests covering multi-monitor DPI scaling, negative virtual-screen coordinates, and window bounds clamping in `vask-win-bridge` without weakening process blocklists.
- **Acceptance Criteria:**
  - `cargo clippy` and `cargo test` pass cleanly.
  - `make verify` passes.

## Issue #22 — Symbol-Boundary Chunking for Go, C/C++, and Java/Kotlin
- **Area:** `go/internal/daemon/rag_index.go`, `go/internal/daemon/v07_features_test.go`
- **Scope:** Extend `isSymbolBoundaryLine` in `rag_index.go` to recognize Go (`func `, `type `), C/C++ (`struct `, `class `, `namespace `), and Java/Kotlin (`public class `, `fun `, `class `) symbol boundaries.
- **Acceptance Criteria:**
  - Pure-Go implementation with `CGO_ENABLED=0` preserved; `vaskd` remains TUI-free.
  - Unit tests in `v07_features_test.go` and `make verify` pass.
