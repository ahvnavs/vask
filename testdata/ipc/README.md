# Golden JSON-RPC 2.0 IPC Fixtures (`testdata/ipc/`)

This directory is the **cross-language contract test suite** shared by Go (`go/internal/ipc`) and Rust (`runner/crates/vask-runner`). Every `.json` file is a single valid JSON-RPC 2.0 message; `.ndjson` files contain one valid JSON-RPC 2.0 message per line.

## Fixtures

| File | Link | Covers |
| :--- | :--- | :--- |
| `client/lifecycle.ndjson` | Daemon -> Client | Subagent approvals and terminal states, schedule triggers and status, file restoration |
| `initialize_client.request.json` | Client -> Daemon | `initialize` handshake request (`1.0`) |
| `initialize_client.response.json` | Daemon -> Client | `initialize` result (`vaultMode`, v0.1 `providers`) |
| `initialize_runner.request.json` | Daemon -> Runner | `initialize` handshake with `allowDegradedSandbox` |
| `initialize_runner.response.json` | Runner -> Daemon | `initialize` result with `landlockAbi`, `seccomp`, `netNamespace` |
| `initialize_runner_degraded.response.json` | Runner -> Daemon | Degraded sandbox initialization result (`degradedSandbox: true`) |
| `fs_list.request.json` / `fs_list.response.json` | Daemon <-> Runner | Depth-bounded `fs.list` directory listing (skipping `.git/`) |
| `fs_read.request.json` / `fs_read.response.json` | Daemon <-> Runner | Line-bounded `fs.read` + SHA-256 digest |
| `fs_search.request.json` / `fs_search.response.json` | Daemon <-> Runner | Parallel `fs.search` regex query + matches |
| `fs_patch.request.json` / `fs_patch.response.json` | Daemon <-> Runner | Multi-op atomic `fs.patch` (`replace`, `create`, `delete`, `rename`) |
| `exec_run.request.json` / `exec_run.response.json` | Daemon <-> Runner | Sandboxed `exec.run` (`workspace_write`, `networkMode: deny`) |
| `exec_run_signaled.response.json` | Runner -> Daemon | Signaled/cancelled `exec.run` result (`exitCode: null`, `signal: "SIGKILL"`) |
| `exec_output_utf8.notification.json` | Runner -> Daemon | UTF-8 `exec.output` stream chunk (no `id`) |
| `exec_output_base64.notification.json` | Runner -> Daemon | Binary/non-UTF-8 `exec.output` chunk (`encoding: "base64"`) |
| `exec_cancel.request.json` / `exec_cancel.response.json` | Daemon <-> Runner | Cooperative `exec.cancel` with `graceMs` |
| `errors.ndjson` | Shared | Standard JSON-RPC errors (`-32700..-32603`) and all domain errors (`-32001..-32025`) |
| `client/frames.ndjson` | Client <-> Daemon | Phase 3 Client <-> Daemon requests, responses, and notifications (`auth.*`, `session.*`, `turn.*`, `approval.*`, `event.emitted`, `daemon.heartbeat`) |

## Verification Rules for Go & Rust Tests
1. **Round-trip fidelity**: Unmarshal each fixture into the language's native typed struct, re-marshal to JSON, and assert semantic JSON equality.
2. **Discriminated frame classification**: Assert requests have `id` + `method`, responses have `id` + (`result` XOR `error`), and notifications have `method` with **no `id`**.
3. **Null vs absent fields**: Verify nullable fields (`exitCode`, `signal`, `newSha256`, `degradedReason`, `id` on `-32700`) preserve explicit `null` semantics where specified.
