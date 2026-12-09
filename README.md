# vask

[![CI](https://github.com/ahvnavs/vask/actions/workflows/ci.yml/badge.svg)](https://github.com/ahvnavs/vask/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ahvnavs/vask?include_prereleases&display_name=tag)](https://github.com/ahvnavs/vask/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-cyan.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B%20(CGO__ENABLED%3D0)-00ADD8?logo=go&logoColor=white)](go/go.mod)
[![Rust 1.85+](https://img.shields.io/badge/Rust-1.85%2B%20(2024)-DEA584?logo=rust&logoColor=white)](runner/Cargo.toml)
[![Docs](https://img.shields.io/badge/Docs-GitHub%20Pages-10b981)](https://ahvnavs.github.io/vask/)

**vask** is a clean-room, local-first, sandboxed AI coding agent built with a two-binary **Go** control plane + TUI (`vaskd`, `vask`) and a **Rust** OS-isolated execution runner (`vask-runner`) communicating over versioned NDJSON JSON-RPC 2.0.

- **Website & Full Documentation:** [https://ahvnavs.github.io/vask/](https://ahvnavs.github.io/vask/) ([Reference Docs](https://ahvnavs.github.io/vask/docs.html))

---

## Components

- **`vaskd`** — Headless control-plane daemon owning session actors, SQLite WAL event persistence, keyring-free XChaCha20-Poly1305 encrypted secret vault, HTTP/2 LLM router (`groq`, `gemini`, `openrouter`, `openai`, `deepseek`, `ollama`, `lmstudio`, `vllm`, `llamacpp`), parallel Tier 0 tool dispatch, MCP client, and SQLite cron scheduler.
- **`vask`** — Bubble Tea v2 interactive TUI, interactive onboarding (`vask init`), latency benchmark (`vask bench`), headless `-p` scripting CLI, stdio ACP bridge (`vask acp`), local Web UI launcher (`vask web`), WSL2 Windows bridge setup (`vask win-bridge`), and diagnostics (`vask doctor`).
- **`vask-runner`** — Long-lived per-workspace Rust worker for bounded `fs.list`, `fs.read`, `fs.search`, and atomic `fs.patch` (`openat2(RESOLVE_BENEATH)` + `O_NOFOLLOW`), spawning a fresh Landlock + `seccomp-bpf` sandboxed child process for every `exec.run`.
- **`vask-win-bridge`** — Pure-Rust Windows UI Automation & GDI stdio MCP server (`vask-win-bridge.exe`) launched across the WSL2 boundary with zero open Windows TCP ports and a hardcoded host-escape process blocklist.

---

## Quickstart

### 1. One-Line Public Install (Linux / WSL2)

```bash
curl -fsSL https://ahvnavs.github.io/vask/install.sh | sh
```

*(Downloads the latest SHA-256 verified archive from GitHub Releases and installs `vask`, `vaskd`, and `vask-runner` to `~/.local/bin`. Supports `VASK_VERSION`, `VASK_INSTALL_DIR`, and `VASK_REPO` overrides.)*

### 2. Guided Setup & Latency Benchmark

```bash
# Interactive setup wizard (or non-interactive: vask init --provider groq --model llama-3.3-70b-versatile)
vask init

# Verify Landlock ABI, seccomp-bpf, vask-runner, and discovered local inference servers
vask doctor

# Measure TTFT, tool round-trip latency, and tok/s
vask bench
```

---

## Build, Verify & Install from Source

**Prerequisites:**
- **Linux** (Landlock ABI + `seccomp-bpf` required by default; `--allow-degraded-sandbox` optional)
- **Go 1.25+** (`CGO_ENABLED=0` enforced)
- **Rust 1.85+** (2024 edition)

```bash
# Run full lint, uncached unit/integration tests, and debug build
make verify

# Build stripped release binaries (bin/vask, bin/vaskd, runner/target/release/vask-runner)
make build-release

# Cross-compile vask-win-bridge.exe when x86_64-pc-windows-gnu or cargo-xwin is installed
make build-win-bridge

# Install into ${PREFIX:-$HOME/.local}/bin (ensure ~/.local/bin is in PATH)
make install
```

---

## Usage & Configuration

### 1. Encrypted Vault Credentials & Presets

Store cloud API keys in `vaskd`'s encrypted vault (reads interactively with hidden TTY input or from piped stdin—never via CLI flags):

```bash
vask auth set groq
vask auth set gemini
vask auth status
```

Auto-probe local OpenAI-compatible engines (**Ollama**, **LM Studio**, **llama.cpp**, **vLLM**) with zero API keys:

```bash
vask models
vask
```

### 2. Configuration (`vask.toml`) & `AGENTS.md`

Configuration loads with precedence: **CLI flags > environment overrides > workspace `.vask.toml` > `~/.config/vask/vask.toml` > built-in defaults**.

```toml
provider = "groq"
model = "llama-3.3-70b-versatile"
approval_mode = "ask"               # "ask" | "auto" (Tier 2 always prompts)
tool_scope = "core_tools_first"     # "core_tools_first" | "core" | "all"
expose_mcp_tools = "auto"           # "auto" | "always" | "never"
ollama_base_url = "http://127.0.0.1:11434"
auto_compact_tokens = 24000         # 0 disables auto-compaction
agents_md_max_bytes = 32768         # total byte cap for user + workspace AGENTS.md

[profiles.local-fast]
provider = "openai_compat"
model = "qwen2.5-coder:32b"
local_only = true
```

Optional `~/.config/vask/AGENTS.md` and workspace `AGENTS.md` (read strictly via `vask-runner` `fs.read` for path containment) are auto-loaded up to `agents_md_max_bytes`.

### 3. Interactive TUI & Slash Commands

`vask` automatically starts `vaskd` in the background (logged to `$XDG_STATE_HOME/vask/vaskd.log` or `~/.local/state/vask/vaskd.log`) unless `--no-autostart` is passed:

```bash
vask
vask --provider gemini --model gemini-2.5-flash --approval ask
```

**TUI Keybindings & Slash Commands:**
- `Enter` — Submit prompt or slash command (`Shift+Enter` / `Ctrl+J` for newline)
- `Tab` — Complete `@file` / `@dir/` workspace path mentions directly from the sandboxed workspace index
- `Esc` — Cancel active turn (`turn.cancel`) or close overlay (`/help`)
- `Ctrl+R` — Expand/collapse muted reasoning output
- `Ctrl+D` — Detach cleanly (`session.detach`) without stopping an active daemon turn
- Approval prompt: `a` (Allow once), `s` (Allow for session — disabled on Tier 2), `d` (Deny)
- Slash commands: `/help`, `/mode [code|plan|architect|ask]`, `/commands`, `/<custom_cmd> [args]`, `/sessions`, `/models`, `/mcp [reload|on|off]`, `/agents [list|all|cancel <id>]`, `/schedule [list|run|enable|disable|delete <id>]`, `/model <provider/model>`, `/compact [focus]`, `/diff`, `/rewind [N] [--force]`, `/approval <ask|auto>`, `/reasoning`, `/cancel`, `/detach`, `/quit`

### 4. Headless Mode, Unix Pipes, RAG Index, Custom Commands, Packs & Daemon

```bash
# Composable Unix pipe mode (clean stdout-only with --output-format text)
git diff | vask -p "Write a concise conventional commit message" --output-format text --quiet
kubectl logs deploy/api | vask -p "Diagnose the root cause" --mode plan --output-format text

# Inline @file and @dir/ mentions (resolved safely through vask-runner)
vask -p "Review @go/internal/daemon/policy.go and summarize @go/internal/store/" --mode architect

# Single-turn headless execution (text, json, or ndjson)
vask -p "Summarize the repository layout" --output-format text
vask -p "Run tests and fix failures" --approval auto --output-format ndjson

# Local SQLite FTS5 workspace index (pure-Go, zero external vector DB)
vask index [--force]
vask index --search "Landlock seccomp"

# Custom Fabric-style markdown patterns (~/.config/vask/commands/*.md or .vask/commands/*.md)
vask run review "Focus on security invariants"
vask run commit

# Trusted user-level post_patch hooks (~/.config/vask/vask.toml; workspace .vask.toml hooks blocked)
# [[hooks.post_patch]]
# match = "*.go"
# command = ["gofmt", "-w"]

# Sessions, diffs, rewind, and lossless reattach
vask sessions
vask diff <session-id>
vask rewind <session-id> --turns 1
vask attach <session-id> --after-seq 0

# Daemon, Web UI, ACP bridge, and vault lock state
vask daemon status
vask daemon stop
vask web                             # Bind 127.0.0.1 Web UI & print one-time login link
vask acp                             # Stdio Agent Client Protocol bridge for editors
vask auth lock --passphrase
vask auth unlock

# Built-in MCP Inspector, Ecosystem Packs, Subagents, and Schedules
vask mcp list
vask mcp inspect chrome-devtools
vask mcp inspect github --call get_issue --args '{"owner":"ahvnavs","repo":"vask","issue_number":1}'
vask mcp test chrome-devtools
vask mcp reload
vask mcp trust <workspace-server>
vask pack list                       # Curated packs: browser, k8s, mlops, rag, media, inference, git-dev
vask pack install k8s
vask agents [--session <id>]
vask schedule add --name nightly-tests --cron "@daily" --workspace . --prompt "Run go test ./..." --approval ask
vask schedule list
```

### 5. MCP Servers (`~/.config/vask/vask.toml`)

```toml
[[mcp_servers]]
name = "chrome-devtools"
transport = "stdio"
command = "npx"
args = ["-y", "chrome-devtools-mcp@latest"]
timeout_ms = 30000

[mcp.servers.remote_docs]
transport = "streamable_http"
url = "https://mcp.example.com/mcp"
headers = { Authorization = "vault:REMOTE_DOCS_TOKEN" }
```

Discovered tools are exposed to the LLM as `mcp__<server>__<tool>` and default to **Tier 1** approval (or **Tier 2** when `DestructiveHint == true` or `require_approval = "always"`). Workspace `.vask.toml` MCP entries are **never** auto-executed and cannot resolve `vault:` secrets unless explicitly pinned via `vask mcp trust <server>`.

### 6. WSL2-to-Windows Desktop GUI Bridge (`vask win-bridge`)

```bash
make build-win-bridge
vask win-bridge status
vask win-bridge install --allow-processes notepad.exe,Code.exe
```

- **Exposed Tools**: `win_list_windows`, `win_inspect_tree`, `win_screenshot` (**Tier 1** — `ask` required); `win_focus_window`, `win_click`, `win_type` (**Tier 2** — `allow_once` only).
- **Hardcoded Host-Escape Blocklist**: Blocks shells, terminals, elevation prompts, admin tools, remote desktop, Explorer shell, password managers, `IsPassword` fields, and shell-escape key chords with zero open Windows TCP ports.

---

## Documentation & Governance

- **Website & Reference Docs:** [`site/`](site/) -> [https://ahvnavs.github.io/vask/](https://ahvnavs.github.io/vask/)
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — System architecture & event loop
- [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md) — Versioned JSON-RPC 2.0 contracts
- [`docs/SECURITY.md`](docs/SECURITY.md) — Threat model, Landlock/`seccomp`, and tiered approvals
- [`docs/ADR.md`](docs/ADR.md) — Architecture Decision Records
- [`CONTRIBUTING.md`](CONTRIBUTING.md) · [`SECURITY.md`](SECURITY.md) · [`CHANGELOG.md`](CHANGELOG.md) · [`LICENSE`](LICENSE)
