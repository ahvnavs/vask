# vask

**vask** is a clean-room, local-first, sandboxed AI coding agent built with a two-binary **Go** control plane + TUI (`vaskd`, `vask`) and a **Rust** OS-isolated execution runner (`vask-runner`) communicating over versioned NDJSON JSON-RPC 2.0.

- **`vaskd`** — Headless control-plane daemon owning session actors, SQLite WAL event persistence, keyring-free XChaCha20-Poly1305 encrypted secret vault, LLM provider routing (`openai_compat`, `gemini`), and tiered tool policy.
- **`vask`** — Bubble Tea v2 interactive TUI, headless `-p` scripting CLI, stdio ACP bridge (`vask acp`), WSL2 Windows bridge setup (`vask win-bridge`), and daemon/vault/web management client.
- **`vask-runner`** — Long-lived per-workspace Rust worker for bounded `fs.list`, `fs.read`, `fs.search`, and atomic `fs.patch`, spawning a fresh Landlock + `seccomp-bpf` sandboxed child process for every `exec.run`.
- **`vask-win-bridge`** — Pure-Rust Windows UI Automation & GDI stdio MCP server (`vask-win-bridge.exe`) launched across the WSL2 boundary with zero open Windows TCP ports and a hardcoded host-escape process blocklist.

---

## Prerequisites

- **Linux** (Landlock ABI + `seccomp-bpf` required by default; `--allow-degraded-sandbox` optional)
- **Go 1.25+** (`CGO_ENABLED=0` enforced)
- **Rust 1.85+** (2024 edition)

---

## Build, Verify & Install

```bash
# Run full lint, unit/integration tests, and debug build
make verify

# Build stripped release binaries (bin/vask, bin/vaskd, runner/target/release/vask-runner)
make build-release

# Cross-compile vask-win-bridge.exe when x86_64-pc-windows-gnu or cargo-xwin is installed (skips otherwise)
make build-win-bridge

# Install into ${PREFIX:-$HOME/.local}/bin (ensure ~/.local/bin is in PATH)
make install
```

---

## Quickstart

### 1. Configure Credentials or Local Endpoint

Store cloud API keys in `vaskd`'s encrypted vault (reads interactively with hidden TTY input or from piped stdin—never via CLI flags):

```bash
vask auth set gemini
vask auth set openai
vask auth status
```

To use a local OpenAI-compatible server such as **Ollama** or **vLLM** (no API key required):

```bash
# Discover local Ollama models and configured profiles
vask models

# Start TUI (auto-selects installed Ollama model if default qwen2.5-coder:32b is absent)
vask

# Or target a specific endpoint/model explicitly
export VASK_OPENAI_BASE_URL="http://127.0.0.1:11434/v1"
vask --provider coding --model llama3.2
```

### 2. Configuration (`vask.toml`) & `AGENTS.md`

Configuration loads with precedence: **CLI flags > workspace `.vask.toml` > `~/.config/vask/vask.toml` > built-in defaults**.

```toml
provider = "coding"
model = ""
approval_mode = "ask"               # "ask" | "auto"
ollama_base_url = "http://127.0.0.1:11434"
auto_compact_tokens = 24000         # 0 disables auto-compaction
agents_md_max_bytes = 32768         # total byte cap for user + workspace AGENTS.md

[profiles.local-fast]
provider = "openai_compat"
model = "llama3.2"
local_only = true
```

Optional `~/.config/vask/AGENTS.md` and workspace `AGENTS.md` (read strictly via `vask-runner` `fs.read` for path containment) are auto-loaded up to `agents_md_max_bytes`.

### 3. Run Interactive TUI

`vask` automatically starts `vaskd` in the background (logged to `$XDG_STATE_HOME/vask/vaskd.log` or `~/.local/state/vask/vaskd.log`) unless `--no-autostart` is passed:

```bash
# Start a new interactive session in the current directory
vask

# Specify provider/model and approval mode
vask --provider fast --model gemini-3.8-flash --approval ask
```

**TUI Keybindings & Slash Commands:**
- `Enter` — Submit prompt or slash command
- `Shift+Enter` / `Ctrl+J` — Insert newline
- `Esc` — Cancel active turn (`turn.cancel`)
- `Ctrl+R` — Expand/collapse muted reasoning output
- `Ctrl+D` — Detach cleanly (`session.detach`) without stopping an active daemon turn
- Approval prompt: `a` (Allow once), `s` (Allow for session — disabled on Tier 2), `d` (Deny)
- Slash commands: `/help`, `/sessions`, `/models`, `/mcp [reload]`, `/agents [cancel <id>]`, `/schedule [subcmd]`, `/model <provider>/<model>`, `/compact [focus]`, `/diff`, `/rewind [N] [--force]`, `/approval <ask|auto>`, `/reasoning`, `/cancel`, `/detach`, `/quit`

### 4. Headless Mode, Sessions & Daemon Management

```bash
# Single-turn headless execution (text, json, or ndjson)
vask -p "Summarize the repository layout" --output-format text
vask -p "Run tests and fix failures" --approval auto --output-format ndjson

# List persisted sessions, inspect diffs, rewind checkpoints, and reattach
vask sessions
vask diff <session-id>
vask rewind <session-id> --turns 1
vask attach <session-id> --after-seq 0
vask models

# Manage the background daemon, Web UI, ACP bridge, and vault lock state
vask daemon status
vask daemon stop
vask web                             # Start/attach localhost Web UI & print one-time login link
vask acp                             # Run stdio Agent Client Protocol bridge for editors
vask auth lock --passphrase
vask auth unlock

# Manage MCP servers and workspace trust
vask mcp list
vask mcp test chrome-devtools
vask mcp reload
vask mcp trust <workspace-server>

# Inspect durable background subagents & manage persistent schedules
vask agents [--session <id>]
vask schedule add --name nightly-tests --cron "@daily" --workspace . --prompt "Run go test ./..." --approval ask
vask schedule list
vask schedule run <schedule-id>
vask schedule disable <schedule-id>
vask schedule enable <schedule-id>
vask schedule delete <schedule-id>
```

### 5. MCP Servers (`~/.config/vask/vask.toml`)

Configure trusted stdio or Streamable HTTP MCP servers in `~/.config/vask/vask.toml` (with optional `"vault:<KEY_NAME>"` references inside `env` or `headers`). Example plugging in Chrome DevTools MCP:

```toml
[[mcp_servers]]
name = "chrome-devtools"
transport = "stdio"
command = "npx"
args = ["-y", "chrome-devtools-mcp@latest"]
timeout_ms = 30000
# Optional tool filtering and approval overrides:
# tool_allowlist = ["list_pages", "take_snapshot"]
# tool_denylist = ["evaluate_script"]
# require_approval = "always"

[mcp.servers.remote_docs]
transport = "streamable_http"
url = "https://mcp.example.com/mcp"
headers = { Authorization = "vault:REMOTE_DOCS_TOKEN" }
```

Discovered tools are exposed to the LLM as `mcp__<server>__<tool>` and default to **Tier 1** approval (or **Tier 2** when `DestructiveHint == true` or `require_approval = "always"`). Workspace `.vask.toml` MCP entries are **never** auto-executed and cannot resolve `vault:` secrets unless explicitly pinned via `vask mcp trust <server>`.

### 6. WSL2-to-Windows Desktop GUI Bridge (`vask win-bridge`)

On WSL2, `vaskd` remains inside Linux (preserving Landlock + `seccomp-bpf` isolation for `vask-runner`) and launches `vask-win-bridge.exe` over native WSL2 stdio pipes—requiring **zero open TCP ports** on Windows.

```bash
# Build vask-win-bridge.exe (cross-compiled from WSL2 or built natively on Windows)
make build-win-bridge

# Inspect WSL2 detection, Windows %LOCALAPPDATA% target path, and MCP registration
vask win-bridge status

# Stage vask-win-bridge.exe into %LOCALAPPDATA%\vask\ and register [mcp.servers.win_bridge] in ~/.config/vask/vask.toml
vask win-bridge install --allow-processes notepad.exe,Code.exe
```

- **Exposed Tools**: `win_list_windows`, `win_inspect_tree`, `win_screenshot` (**Tier 1** — `ask` approval required by default, never auto-bypassed to Tier 0); `win_focus_window`, `win_click`, `win_type` (**Tier 2** — `allow_once` only, never `allow_session`).
- **Hardcoded Host-Escape Blocklist**: `vask-win-bridge.exe` unconditionally blocks terminals, elevation prompts, admin tools, remote desktop, Explorer shell, and password managers (`WindowsTerminal.exe`, `wt.exe`, `OpenConsole.exe`, `cmd.exe`, `powershell.exe`, `pwsh.exe`, `wsl.exe`, `wslg.exe`, `bash.exe`, `conhost.exe`, `consent.exe`, `CredentialUIBroker.exe`, `runas.exe`, `Taskmgr.exe`, `regedit.exe`, `mmc.exe`, `explorer.exe`, `mstsc.exe`, `1Password.exe`, `Bitwarden.exe`, `KeePassXC.exe`, `KeePass.exe`), redacts `IsPassword` UI fields, prevents click-through/capture occlusion, and blocks shell-escape key chords (`Win+*`, `Ctrl+Shift+Esc`, `Ctrl+Esc`, `Alt+Esc`, `Alt+Tab`, `Alt+Space`, `Alt+F4`, `Shift+F10`, `Ctrl+Alt+Delete`).

---

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — System architecture & event loop
- [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md) — Versioned JSON-RPC 2.0 contracts
- [`docs/SECURITY.md`](docs/SECURITY.md) — Threat model, Landlock/`seccomp`, and tiered approvals
- [`docs/ADR.md`](docs/ADR.md) — Architecture Decision Records
