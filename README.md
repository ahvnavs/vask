<div align="center">

# &gt;_ vask

**Local-First, Kernel-Sandboxed AI Coding Agent**

[![CI](https://github.com/ahvnavs/vask/actions/workflows/ci.yml/badge.svg)](https://github.com/ahvnavs/vask/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ahvnavs/vask?include_prereleases&display_name=tag)](https://github.com/ahvnavs/vask/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-D4AF7A.svg)](LICENSE)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B%20(CGO__ENABLED%3D0)-16151C?logo=go&logoColor=5EEAD4)](go/go.mod)
[![Rust 1.85+](https://img.shields.io/badge/Rust-1.85%2B%20(2024)-16151C?logo=rust&logoColor=D4AF7A)](runner/Cargo.toml)
[![Live Docs](https://img.shields.io/badge/Docs-GitHub%20Pages-13382E)](https://ahvnavs.github.io/vask/)

Vask separates a zero-CGo Go control daemon (`vaskd`) from a kernel-enforced Rust sandbox runner (`vask-runner`) so every file edit and command stays contained, auditable, and resilient across disconnects.

[Product Site](https://ahvnavs.github.io/vask/) · [Documentation](https://ahvnavs.github.io/vask/docs.html) · [ACP Editor Guide](docs/ACP_EDITORS.md) · [Good First Issues](docs/GOOD_FIRST_ISSUES.md) · [Security Model](docs/SECURITY.md)

```bash
curl -fsSL https://ahvnavs.github.io/vask/install.sh | sh
```

<br>

<a href="https://ahvnavs.github.io/vask/">
  <img src="site/assets/og-card.png" alt="vask — Local-First, Kernel-Sandboxed AI Coding Agent" width="100%">
</a>

<!-- Demo GIF embed slot (render `docs/assets/demo.gif` via `make demo` and swap the image tag below):
<img src="docs/assets/demo.gif" alt="vask blocking an escape attempt, applying a live diff, and running a fast turn" width="100%">
-->

> **Reproducible Terminal Demo (`docs/assets/demo.gif`):** Record or refresh the terminal walkthrough with `make demo` using [`docs/assets/demo.tape`](docs/assets/demo.tape) (requires [Charm VHS](https://github.com/charmbracelet/vhs)).

</div>

---

## Why Vask? (Verifiable Comparison)

| Capability | **vask** | Claude Code | Codex CLI | Gemini CLI | Aider |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **OS Sandboxing** | Linux Landlock + `seccomp-bpf` + `openat2(RESOLVE_BENEATH)` + RO `.git` (fail-closed) | macOS Seatbelt / Linux `bwrap` | macOS Seatbelt / Linux Landlock + `seccomp` | macOS Seatbelt / Docker/Podman | None (runs directly on host) |
| **Runtime Footprint** | Compiled Go (`CGO_ENABLED=0`) + Rust binaries; zero Node/Python | Node.js / npm package | Rust + npm wrapper | Node.js / npm package | Python / pip package |
| **Multi-Frontend Sync** | Headless `vaskd` + SQLite WAL + `afterSeq` replay across TUI, Web UI & ACP | Terminal CLI / IDE extension | Terminal CLI / IDE extension | Terminal CLI | Terminal CLI / browser UI |
| **Provider Freedom** | Groq, Gemini, OpenRouter, OpenAI, DeepSeek, Ollama, LM Studio, `llama.cpp`, vLLM | Anthropic / Bedrock / Vertex | OpenAI / ChatGPT / OpenAI-compat | Google Gemini / Vertex | Cloud & local models (LiteLLM) |
| **WSL2 Windows GUI Bridge** | `vask-win-bridge.exe` (stdio MCP, 0 TCP ports, host-escape blocklist) | Not built in | Not built in | Not built in | Not built in |

---

## Install in 30 Seconds

### Public Installer (Linux / WSL2)

```bash
curl -fsSL https://ahvnavs.github.io/vask/install.sh | sh
```

The installer verifies SHA-256 checksums from GitHub Releases and installs `vask`, `vaskd`, and `vask-runner` into `~/.local/bin` (configurable via `VASK_VERSION`, `VASK_INSTALL_DIR`, and `VASK_REPO`).

### Zero-Config First Launch

On first launch, Vask seeds starter slash commands (`/review`, `/fix`, `/test`, `/commit`, `/explain`) and automatically detects active API keys (`GEMINI_API_KEY`, `GROQ_API_KEY`, `OPENAI_API_KEY`, `OPENROUTER_API_KEY`, `DEEPSEEK_API_KEY`) or local inference engines (**Ollama**, **LM Studio**, **llama.cpp**, **vLLM**). When none are present, Vask guides the user through a 10-second `vask init` setup:

```bash
vask          # Launches the interactive workspace (or 10-second onboarding on first run)
vask init     # Explicitly pick a cloud preset or local engine and verify latency
vask doctor   # Verify Landlock ABI, seccomp-bpf, vask-runner, and discovered models
vask bench    # Measure time-to-first-token, tool round-trip latency, and tok/s
```

The interactive client uses the terminal's native scrollback and selection. Use your terminal's usual copy and paste shortcuts, or press **Ctrl+V** in the composer to read from the system clipboard. Use **Alt+C** or `/copy` to copy the latest assistant response, and `/copy code` to copy its last fenced code block. On Linux, the in-app shortcuts use Wayland, X11, or Windows clipboard helpers under WSL.


---

## How Vask Works

| Component | Role | Security Boundary |
| :--- | :--- | :--- |
| **`vask`** | Interactive terminal workspace (Bubble Tea v2), headless `-p` CLI, Web UI launcher, and ACP editor bridge | Never holds raw secrets or runs untrusted tools directly |
| **`vaskd`** | Headless Go daemon (`CGO_ENABLED=0`) managing sessions, SQLite WAL event logs, AEAD secret vault, LLM routing, MCP, and cron jobs | Never imports UI dependencies or executes repository code directly |
| **`vask-runner`** | Long-lived Rust sandbox runner for bounded filesystem tools and per-command Landlock + `seccomp-bpf` isolation | Receives zero credentials (`env_clear()`), blocks network egress by default, keeps `.git` read-only |
| **`vask-win-bridge`** | Optional pure-Rust Windows UI Automation bridge (`vask-win-bridge.exe`) for WSL2 | Uses stdio pipes with zero open Windows TCP ports and a hardcoded shell/credential blocklist |

---

## Safety Tiers at a Glance

Vask evaluates every proposed action deterministically inside `vaskd` before execution:

- **Read-Only (Tier 0):** Listing directories, reading files, regex search, SQLite FTS5 code search, and `@file` mentions. Auto-allowed inside the workspace and executed concurrently (up to 4 workers).
- **Workspace Edit (Tier 1):** Atomic file patches (`fs_patch`, excluding `.git`), sandboxed builds/tests with network egress denied, and read-only Windows UI inspection. Prompts once or per-session (configurable via `--approval auto`).
- **Elevated Action (Tier 2):** Outbound network access, `.git` writes (`git commit`, `git push`), host paths outside the workspace, destructive actions, and GUI clicks/typing (`win_click`, `win_type`). Always requires explicit one-time confirmation; scheduled background runs pause cleanly until approved.

---

## Paste & Build Workflows

### Interactive Terminal Workspace

Vask supports multi-line bracketed paste without accidental premature submission, collapsing large pasted specifications cleanly and expanding them on submit:

- `Enter` — Submit prompt or slash command
- `Shift+Enter` / `Alt+Enter` / `Ctrl+J` — Insert a newline
- `Tab` — Autocomplete `@file` and `@dir/` workspace mentions
- `Ctrl+R` — Expand or collapse reasoning blocks
- `Esc` — Cancel the active turn or close overlays
- `Ctrl+D` — Detach cleanly while `vaskd` keeps running active turns in the background
- **Approvals:** `a` (Allow once), `s` (Allow for session — disabled on Elevated actions), `d` (Deny)

**Built-in Slash Commands:**
`/help`, `/mode [code|plan|architect|ask]`, `/commands`, `/<custom_cmd> [args]`, `/sessions`, `/models`, `/mcp [reload|on|off]`, `/agents [list|all|cancel <id>]`, `/schedule [list|run|enable|disable|delete <id>]`, `/model <provider/model>`, `/compact [focus]`, `/diff`, `/rewind [N] [--force]`, `/approval <ask|auto>`, `/reasoning`, `/cancel`, `/detach`, `/quit`

### Unix Pipes, `@file` Mentions, Checkpoints & Starter Commands

```bash
# Pipe diffs or logs directly into Vask
git diff | vask -p "Write a concise conventional commit message" --output-format text --quiet
kubectl logs deploy/api | vask -p "Diagnose the root cause" --mode plan --output-format text

# Reference files or directories safely through vask-runner
vask -p "Review @go/internal/daemon/policy.go and summarize @go/internal/store/" --mode architect

# Run reusable starter commands (or add custom *.md files in ~/.config/vask/commands/)
vask run review "Focus on error handling"
vask run fix "TestRouter fails with nil config"
vask run test "go/internal/config"

# Inspect session diffs, rewind edits, or reattach without losing state
vask diff
vask rewind --turns 1
vask attach
```

### Local Code Search, Web UI, ACP, Packs, MCP & Schedules

### What's New in v0.7.0

- **Terminal-Native TUI & Live Autocomplete:** Transparent terminal-blending canvas, unobtrusive `sandbox:landlock` status pill, interactive `/sessions` switcher overlay (`Up/Down`/`j/k`, filter, `Enter` switch, `c` copy), and live `/` command, subcommand, `--flag`, and `@file` autocomplete (`Tab`/`Right` to accept).
- **Shell Completions & Safe Remediation:** `vask completion <bash|zsh|fish>` for all subcommands and flags, plus `vask doctor --fix` to safely seed missing starter commands and clean up stale `vaskd.sock` files.
- **New Presets & Offline DB Pack:** Built-in `mistral`, `together`, and `fireworks` OpenAI-compatible presets with env auto-detection, plus `vask pack install db` for read-only PostgreSQL & SQLite MCP templates and `/sql-explain` / `/migration-review`.
- **Editor ACP Guides & Symbol-Boundary RAG:** Copy-pasteable Neovim, Zed, and JetBrains stdio ACP guides ([`docs/ACP_EDITORS.md`](docs/ACP_EDITORS.md)) and pure-Go symbol-boundary chunking for `fs_rag_search`.

```bash
# Build and search the zero-dependency SQLite FTS5 workspace index
vask index
vask index --search "Landlock seccomp"

# Launch the localhost Web UI or editor ACP bridge
vask web
vask acp

# Inspect, test, and trust MCP servers; install curated ecosystem packs
vask mcp list
vask mcp inspect chrome-devtools
vask mcp trust <workspace-server>
vask pack list                       # browser, k8s, mlops, rag, media, inference, git-dev
vask pack install k8s

# Manage encrypted credentials, subagents, and persistent cron schedules
vask auth set groq
vask auth lock --passphrase
vask agents
vask schedule add --name nightly-tests --cron "@daily" --workspace . --prompt "Run tests" --approval ask
```

---

## Configuration (`vask.toml` & `AGENTS.md`)

Configuration merges in strict precedence: **CLI flags > environment overrides > workspace `.vask.toml` > `~/.config/vask/vask.toml` > built-in defaults**.

```toml
provider = "groq"
model = "llama-3.3-70b-versatile"
approval_mode = "ask"               # "ask" | "auto" (Elevated actions always prompt)
tool_scope = "core_tools_first"     # "core_tools_first" | "core" | "all"
expose_mcp_tools = "auto"           # "auto" | "always" | "never"
ollama_base_url = "http://127.0.0.1:11434"
auto_compact_tokens = 24000         # 0 disables automatic compaction
agents_md_max_bytes = 32768

[[hooks.post_patch]]                # User vask.toml only (blocked in workspace .vask.toml)
match = "*.go"
command = ["gofmt", "-w"]
```

Workspace `.vask.toml` files cannot set non-loopback provider URLs, bind the Web UI, resolve `vault:` secrets, run `hooks.post_patch`, or auto-execute untrusted MCP servers.

---

## Build & Verify from Source

**Prerequisites:** Linux (Landlock + `seccomp-bpf`), **Go 1.25+** (`CGO_ENABLED=0`), and **Rust 1.85+** (2024 edition).

```bash
make verify            # Run Go vet, zero-TUI dependency check, Rust fmt/clippy, and all tests
make build-release     # Build stripped release binaries into bin/
make build-win-bridge  # Cross-compile vask-win-bridge.exe (requires mingw-w64 or cargo-xwin)
make install           # Install vask, vaskd, and vask-runner into ~/.local/bin
make demo              # Record docs/assets/demo.gif via Charm VHS (requires vhs)
```

---

## Project Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — System architecture & event loop
- [`docs/SPEC-IPC.md`](docs/SPEC-IPC.md) — Versioned JSON-RPC 2.0 contracts
- [`docs/SECURITY.md`](docs/SECURITY.md) — Threat model, Landlock/`seccomp-bpf`, and safety tiers
- [`docs/ADR.md`](docs/ADR.md) — Architecture Decision Records
- [`docs/GOOD_FIRST_ISSUES.md`](docs/GOOD_FIRST_ISSUES.md) — Scoped starter tasks for contributors
- [`CONTRIBUTING.md`](CONTRIBUTING.md) · [`SECURITY.md`](SECURITY.md) · [`CHANGELOG.md`](CHANGELOG.md) · [`LICENSE`](LICENSE)
