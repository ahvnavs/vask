# Changelog

All notable changes to **vask** are documented in this file.

## [0.8.3]

- Refined typography, spacing, and rounded controls across the website, documentation, local Web UI, and inline terminal.
- Updated the configuration generator and provider reference to include Mistral, Together AI, and Fireworks.
- Updated the OpenRouter default to `google/gemini-3.5-flash-lite`.

## [0.6.0]

### Added
- **Release Version Wiring**: Added `go/internal/version`, `-ldflags` injection (`Version`, `Commit`, `BuildDate`), Rust `0.6.0` workspace version, and unified `vask --version`, `vaskd --version`, `vask-runner --health`, and `vask doctor` reporting.
- **Interactive Onboarding & Benchmarking**: Added `vask init` (interactive wizard + CI non-interactive flags `--provider`, `--model`, `--base-url`, `--approval`) and `vask bench` (simple reply + `fs.list` round-trip TTFT and tok/s telemetry).
- **Provider Presets & Local Engine Auto-Probe**: Built-in presets for `groq`, `openrouter`, `openai`, `gemini`, `deepseek`, `ollama`, `lmstudio`, `llamacpp`, `vllm`, and `openai_compat`, plus local endpoint probing in `vask models` / `vask doctor`.
- **Open-Source Infrastructure**: Added GitHub Actions CI, security checks (`govulncheck`, `cargo audit`, CodeQL), multi-platform `release.yml`, GitHub Pages deployment, `install.sh` with SHA-256 verification, static website/docs hub in `site/`, and OSS governance documentation.

### Changed
- **Multi-Tool Latency Optimization**: Shared HTTP/2 keep-alive transports across steps, preserved byte-identical KV-cache static system + sorted tool prefixes, and added bounded parallel execution (max 4) for Tier 0 read-only calls (`fs.read`, `fs.list`, `fs.search`) while keeping Tier 1/Tier 2 mutations sequential.

## [0.5.0] — WSL2 Windows Bridge, Browser MCP & Local Web UI

### Added
- **`vask-win-bridge.exe` (`vask win-bridge status|install`)**: Pure-Rust Windows UI Automation stdio MCP server across WSL2 with zero open TCP ports, hardcoded host-escape process/keystroke blocklist, `IsPassword` redaction, Tier 1 inspection gating, and Tier 2 (`allow_once` only) interaction gating.
- **Context & Recovery Ergonomics**: Added `tool_scope` (`core_tools_first`), `expose_mcp_tools` / `lazy_mcp`, immediate `step.started` UI feedback, local tool-call argument coercion/recovery, and `vask doctor`.

## [0.4.0] — Durable Subagents & Persistent SQLite Cron Scheduler

### Added
- **Multi-Agent Orchestration (`vask agents`, `/agents`)**: Coordinator/worker subagent trees with isolated git worktrees, approval bubbling to parent turns, and crash recovery persisted in SQLite WAL.
- **Persistent Scheduler (`vask schedule`, `/schedule`)**: Durable SQLite-backed cron (`@daily`, 5-field expressions) and one-shot timer execution that pauses safely in `awaiting_approval` on Tier 2 actions.

## [0.3.0] — Web UI Gateway & ACP Bridge

### Added
- **Embedded Local Web UI (`vask web`)**: Loopback SPA (`127.0.0.1`) with one-time bearer authentication and CSRF protection attached over UDS using `session.attach(afterSeq)`.
- **ACP Bridge (`vask acp`)**: Stdio Agent Client Protocol bridge synchronizing editor clients concurrently with the TUI.
- **Workspace Listing (`fs.list`)**: Bounded workspace directory listing inside `vask-runner`.

## [0.2.0] — Official MCP Client, Trust Boundaries & Hardening

### Added
- **MCP Integration (`vask mcp`)**: Stdio & Streamable HTTP MCP client in `vaskd`, `vault:` secret interpolation, SSRF protections, and `vask mcp trust|untrust` gating for workspace `.vask.toml`.
- **Session Diff & Rewind (`vask diff`, `vask rewind`)**: Workspace checkpoints, turn diffs, and rewind support.

## [0.1.0] — Thin End-to-End Vertical Slice

### Added
- **Two-Binary Control Plane + Kernel Sandbox**: Zero-CGo `vask` (Bubble Tea v2 TUI + CLI) and headless `vaskd` paired with Rust `vask-runner` (`Landlock` + `seccomp-bpf` + `openat2` + RO `.git` + `env_clear()`).
- **Persistence & Vault**: Pure-Go `modernc.org/sqlite` WAL event store (`//go:embed` migrations) and keyring-free XChaCha20-Poly1305 / Argon2id encrypted `secrets.vault`.
- **Provider Adapters**: OpenAI-compatible (`/v1/chat/completions`) and native Google Gemini streaming adapters.
