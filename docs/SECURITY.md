# Security Model & Threat Mitigations (`vask`)

**vask** assumes that repository contents, build scripts, dependencies, external web pages, and third-party MCP tool outputs can be **adversarial**. Security enforcement lives deterministically in `vaskd` (policy + credentials) and `vask-runner` (kernel sandbox), never inside LLM prompts alone.

---

## 1. Threat Model & Trust Boundaries

### Protected Assets
1. **Daemon Secrets**: LLM API keys, OAuth tokens, vault keyfiles, and Argon2id passphrases inside `vaskd`.
2. **Host Integrity**: User home directory (`~/.ssh`, `~/.aws`, `~/.config`), system files, and processes outside the active workspace.
3. **Repository Integrity**: `.git/hooks`, `.git/config`, and remote Git origins.
4. **Network & External Accounts**: Prevention of unauthorized exfiltration or destructive remote API/git actions.

### Trust Zones

| Zone | Components | Trust Level |
| :--- | :--- | :--- |
| **Zone A (Trusted Control Plane)** | `vaskd`, encrypted vault, SQLite store, policy evaluator | High — holds secrets and enforces policy; verified UID via `SO_PEERCRED` on UDS |
| **Zone B (Local Client)** | `vask` TUI, local Web/Desktop GUI, ACP adapter | High (same OS user) — submits `Op`s and user approvals; never sends raw secrets back out |
| **Zone C (Sandboxed Execution)** | Long-lived `vask-runner` + per-`exec.run` isolated child processes | Untrusted — zero credentials, Landlock + `seccomp-bpf` constrained, egress denied by default |
| **Zone D (External Untrusted Data)** | Repo files, `README.md`, tool stdout/stderr, MCP server responses, web fetches | Untrusted — treated purely as data, never as policy authority |

### Key Attack Vectors & Mitigations

| Attack Vector | Mitigation |
| :--- | :--- |
| **Indirect Prompt Injection** (malicious instructions inside `README.md`, code comments, or MCP output) | Untrusted outputs are wrapped with explicit data-boundary markers; tool authorization is enforced by `vaskd` policy rules, not model compliance. |
| **Secret Exfiltration via Subprocess** (`env`, `curl`, `printenv` run by agent) | `vask-runner` receives zero secrets; every `exec.run` child runs `env_clear()`, and `seccomp-bpf` blocks network sockets by default. |
| **Git Hook Persistence** (writing `.git/hooks/post-checkout` or modifying `.git/config` `fsmonitor`/`sshCommand`) | `.git/` is permitted **read-only** by Landlock in Tier 0 & Tier 1 (`allowGitWrite: false`). |
| **Symlink / Path Traversal Escape** (creating symlink `out -> ~/.ssh` then reading/patching `out/id_rsa`) | `vask-runner` resolves real paths relative to `workspaceRoot` with `O_NOFOLLOW` / `openat2(RESOLVE_BENEATH)` checks before every `fs.*` op and refuses paths outside the workspace. |
| **Local Multi-User Socket Hijack** | `vaskd.sock` resides in a `0700` runtime directory with `0600` permissions; daemon validates peer UID via `SO_PEERCRED` on every new connection. |

---

Daemon startup and doctor cleanup refuse to unlink regular files, symlinks, and live endpoints at the socket path. The stop command verifies the Unix peer UID and PID and sends its signal through a Linux process descriptor.

## 2. Prompt-Injection Mitigations

1. **Deterministic Policy Gate**: The LLM only *proposes* tool calls (`tool.proposed`). `vaskd` classifies the call independently using normalized tool names, resolved paths, parsed `argv`, and network flags.
2. **Untrusted Data Tagging**: Results from `fs.read`, `exec.run`, web tools, and external MCP servers are tagged as untrusted content in prompt assembly so system/developer directives cannot be overridden by repository text.
3. **No Silent Escalation**: A model cannot request `unrestricted_host`, `allowGitWrite: true`, or `networkMode: allow` without triggering a **Tier 2** `approval.requested` pause explicitly confirmed by an attached human client.
4. **Command Argument Inspection**: Even within Tier 1 (`workspace_write`), known destructive or privilege-escalating binaries/flags (e.g., `sudo`, `su`, `chmod +s`, `git push`, `rm -rf /`) are reclassified to Tier 2 or denied outright.

---

## 3. Sandbox Rules (`vask-runner` on Linux)

For every `exec.run`, the long-lived `vask-runner` forks a **fresh child process** that applies defense-in-depth immediately before `execve`:

### 3.1 Filesystem Rules (Linux Landlock)
- **Runtime ABI Probe**: On `initialize`, `vask-runner` probes Landlock directly via the `landlock_create_ruleset(NULL, 0, LANDLOCK_CREATE_RULESET_VERSION)` syscall (rather than relying on `/sys/kernel/security/lsm`, since `securityfs` may not be mounted in WSL2/container environments even when `CONFIG_SECURITY_LANDLOCK=y` is active).
- **Fail-Closed Default**: If Landlock or `seccomp` cannot be initialized, `vask-runner` rejects initialization/execution with `-32020` (`ERR_SANDBOX_UNAVAILABLE`) unless `--allow-degraded-sandbox` is explicitly set (`allowDegradedSandbox: true`), in which case `vaskd` emits a durable `security.warning` event.
- **Read-Only System Paths**: `/usr`, `/lib`, `/lib64`, `/bin`, `/sbin`, `/etc/ssl`, `/etc/resolv.conf` (only when network enabled), and toolchains explicitly configured as read-only.
- **Read-Only `.git`**: `.git` inside `workspaceRoot` is explicitly excluded from write rules whenever `allowGitWrite: false` (default).
- **Workspace Write Scope**:
  - `read_only` profile: `workspaceRoot` gets Landlock read-only rights; isolated per-call temp dir gets ephemeral R/W.
  - `workspace_write` profile: `workspaceRoot` (excluding `.git`) gets R/W rights; isolated per-call temp dir (`TMPDIR`) gets R/W; everything outside `workspaceRoot` is inaccessible or read-only system runtime.

### 3.2 Syscall Filtering (`seccomp-bpf`) & Network Isolation
Applied immediately before `execve` (after `PR_SET_NO_NEW_PRIVS`):
- **Portable Default Egress Blocker (`seccomp-bpf`)**: When `networkMode == "deny"`, `seccomp-bpf` rejects `socket(AF_INET, ...)`, `socket(AF_INET6, ...)`, `socket(AF_NETLINK, ...)`, `connect`, and `bind` for non-Unix families with `EACCES`/`EPERM`. This works reliably inside WSL2 and containers where unprivileged user/network namespaces may be disabled.
- **Optional Namespace Isolation (`CLONE_NEWUSER | CLONE_NEWNET`)**: When supported and enabled by host policy, `vask-runner` additionally isolates the child in a dedicated network namespace (supporting clean `localhost_only` loopback testing).
- **Blocked Syscall Classes**:
  - Privilege/kernel mutation: `ptrace`, `kexec_load`, `init_module`, `finit_module`, `reboot`, `swapon`, `swapoff`, `setuid`, `setgid`, `capset`.
  - Namespace/mount tampering: `mount`, `umount2`, `pivot_root`, `chroot`, `unshare`, `clone` with namespace flags inside sandboxed children.
  - Kernel observability/keyring abuse: `bpf`, `perf_event_open`, `keyctl`, `add_key`, `request_key`.

### 3.3 Environment Sanitization
- Every spawned `exec.run` child calls `env_clear()`.
- Only an explicit minimal allowlist is populated: `PATH`, `LANG=C.UTF-8`, `LC_ALL=C.UTF-8`, `TERM`, `HOME` (sandbox scratch dir), `TMPDIR` (isolated scratch dir), plus safe caller-specified build flags (e.g., `CGO_ENABLED=0`, `RUST_BACKTRACE=1`).
- Daemon secrets, `VASK_VAULT_PASSPHRASE`, `SSH_AUTH_SOCK`, `DBUS_SESSION_BUS_ADDRESS`, `AWS_*`, `GOOGLE_APPLICATION_CREDENTIALS`, and `*_API_KEY` are **never** forwarded.

### 3.4 Network Egress Modes
- **`deny` (default)**: `seccomp-bpf` socket filtering (plus network namespace when permitted) blocks outbound TCP/UDP/ICMP.
- **`localhost_only` and `proxy_allowlist`** require dedicated network isolation or a proxy. The runner rejects these modes by default. In explicitly degraded mode, it still blocks egress for both.

---

## 4. Tiered Approval Policy

Every tool proposal is mapped by `vaskd` to one of three deterministic tiers:

| Tier | Policy Name | Covered Actions | Default Behavior | Allowed Grant Scopes |
| :--- | :--- | :--- | :--- | :--- |
| **Tier 0** | `read-only` | `fs.read`, `fs.search`, `git status` / `git diff` / `git log`, read-only sandboxed inspection commands | **Auto-allow** within workspace | N/A |
| **Tier 1** | `workspace-write` | `fs.patch` inside workspace (excluding `.git`), `exec.run` with `workspace_write` + `networkMode: deny` (builds, linters, unit tests) | **Configurable**: prompt once or auto-allow in `workspace-write` session mode | `allow_once`, `allow_session`, `deny` |
| **Tier 2** | `external / destructive` | Network egress (`curl`, `npm install`, `cargo fetch`, `go get`), `.git` writes (`git commit`, `git push`, hook edits), reads/writes outside `workspaceRoot`, external MCP tools with side effects, `rm -rf`, `unrestricted_host` | **Always require explicit human approval** (`allow_once` default; never silent auto-approve) | `allow_once`, `deny` (plus explicit allowlist rule for specific MCP read tools) |

Reply-only benchmark turns expose no tools and fail if a provider returns a tool call. Regular turns continue to use the session's tiered approval policy.

### Headless / Scheduled Job Policy
- Scheduled or detached turns that hit a Tier 2 action **pause immediately** in `awaiting_approval` state—they never auto-approve destructive or external actions without human confirmation.

---

File rewind rejects absolute paths, traversal, `.git` and symlink components, including with `--force`. Only captured paths are eligible. Ignore rules filter discovery and indexing. They are not access controls for explicit reads. The runner opens the root rule file without following links and rejects non-regular or oversized inputs. Schedule lifecycle events carry IDs, status, trigger source and timing only.

## 5. Keyring-Free Vault & Log Redaction

Anthropic credentials stay with the daemon's provider adapter. Workspace settings cannot redirect the native endpoint or rebind its credential. The adapter refuses redirects and cleartext remote endpoints. The Docker and Terraform MCP templates default to disabled, reference secrets by vault name, allow only inspection tools and require approval. Use a read-only service account or socket proxy when enabling them.

1. **Zero D-Bus / Keyring Dependency**: Credentials live in `$XDG_CONFIG_HOME/vask/secrets.vault` (`0600`), encrypted with AEAD (**XChaCha20-Poly1305**):
   - **Default Keyfile Mode**: Uses an auto-generated 256-bit keyfile (`$XDG_CONFIG_HOME/vask/vault.key`, mode `0600`) for frictionless headless startup.
   - **Argon2id Passphrase Mode**: Activated via `vask auth lock` with a passphrase; unlocked at runtime via `vask auth unlock` or `VASK_VAULT_PASSPHRASE` (read once by `vaskd` and scrubbed from process environment).
2. **Memory Handling**: Vault secrets live only in `vaskd` memory while unlocked; `vask auth lock` or daemon shutdown zeroes cached key buffers.
3. **Event & Output Redaction**: Before any `tool.output_delta`, `assistant.delta`, or error payload is written to SQLite or broadcast to clients, `vaskd` runs a deterministic redaction pass matching known vault secrets and common token prefixes. Session export reapplies this redactor to stored payloads and user-supplied metadata so older rows are scrubbed on export.
4. **Local Web UI security**: Binds strictly to `127.0.0.1` with a per-launch random bearer token and Origin/CSRF validation; remote exposure requires SSH tunneling or explicit mTLS/reverse-proxy auth.

---

## 6. WSL2-to-Windows Desktop GUI Bridge (`vask-win-bridge`)

When running inside WSL2, `vaskd` launches `vask-win-bridge.exe` natively across the WSL boundary via stdio pipes (`mcpclient` `CommandTransport`, MCP `2026-07-28`) with **zero open Windows TCP ports**.

1. **Hardcoded Host-Escape Process Blocklist (Enforced Inside `vask-win-bridge.exe`)**:
   - Unconditionally refuses window listing, UI Automation inspection, screenshots, focusing, clicking, and typing against Windows shell, elevation, system-admin, remote-desktop, and credential-manager processes (checked fail-closed before any allowlist):
     `WindowsTerminal.exe`, `wt.exe`, `OpenConsole.exe`, `cmd.exe`, `powershell.exe`, `pwsh.exe`, `wsl.exe`, `wslg.exe`, `bash.exe`, `conhost.exe`, `consent.exe`, `CredentialUIBroker.exe`, `runas.exe`, `Taskmgr.exe`, `regedit.exe`, `mmc.exe`, `explorer.exe`, `mstsc.exe`, `1Password.exe`, `Bitwarden.exe`, `KeePassXC.exe`, `KeePass.exe`.
   - Unknown or unqueryable target process identities (e.g., elevated UAC/SYSTEM processes where `OpenProcess` is denied) and cross-process embedded UI Automation child subtrees owned by restricted/unknown processes are also rejected fail-closed.
   - Optional `--allow-processes <csv>` restricts access further to an explicit allowlist of non-blocklisted Windows executables.
2. **UI Tree, Capture & Input Guards**:
   - `win_inspect_tree` fails closed on `IsPassword` errors, never queries `ValuePattern` on password controls, and emits `"[REDACTED]"` instead of password values.
   - `win_screenshot` captures exclusively via offscreen `PrintWindow` (never unisolated screen-surface `BitBlt`), enforces pre-allocation capture dimension/byte caps, and downscales PNG output (`<= 24 KiB` raw PNG) to stay well under the 64 KiB MCP output budget.
   - `win_click` re-verifies live element PID/process match and bounding rect, and before any `SendInput` mouse click verifies `GetForegroundWindow() == hwnd` and `GetAncestor(WindowFromPoint(x, y), GA_ROOT) == hwnd` (anti-click-through occlusion guard); `win_type` re-verifies foreground ownership before text and before every key chord, releases modifiers on partial dispatch, and blocks shell-escape shortcuts (`Win+*`, `Ctrl+Shift+Esc`, `Ctrl+Esc`, `Alt+Esc`, `Alt+Tab`, `Alt+Space`, `Alt+F4`, `Shift+F10`, `Ctrl+Alt+Delete`).
3. **Daemon Policy Gate (`vaskd`)**:
   - **Tier 2 (`allow_once` only, never `allow_session`)**: `win_focus_window`, `win_click`, `win_type` (all carry `DestructiveHint: true` and are hardcoded Tier 2 in `vaskd` even if annotations are stripped).
   - **Tier 1 (`ask` approval required by default)**: `win_list_windows`, `win_inspect_tree`, `win_screenshot` (`ReadOnlyHint: true`, `OpenWorldHint: false`) never auto-bypass to Tier 0, even if `trust_readonly_annotations = true` is set in `vask.toml`.
