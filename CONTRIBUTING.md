# Contributing to vask

Thank you for helping improve **vask**! Please read [`AGENTS.md`](AGENTS.md) and [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) before making architectural changes.

## Prerequisites

- **Linux** (with Landlock + `seccomp-bpf`, or WSL2)
- **Go 1.25+** (`CGO_ENABLED=0` enforced everywhere)
- **Rust 1.85+** (`edition = "2024"`, with `rustfmt` and `clippy`)
- Optional for Windows UI Bridge cross-compilation: `gcc-mingw-w64-x86-64` + `rustup target add x86_64-pc-windows-gnu`

## Non-Negotiable Architecture Rules

1. **Zero CGo (`CGO_ENABLED=0`)**: Never add `cgo` dependencies or FFI links between Go and Rust. All cross-language communication crosses the process boundary via versioned NDJSON JSON-RPC 2.0 ([`docs/SPEC-IPC.md`](docs/SPEC-IPC.md)).
2. **Zero-TUI Firewall on `vaskd`**: Only `go/cmd/vask` and `go/internal/tui` may import `charm.land/bubbletea/v2`, `charm.land/bubbles/v2`, or `charm.land/lipgloss/v2`.
3. **Fail-Closed Sandboxing**: Never bypass or silently weaken Landlock, `seccomp-bpf`, `.git` read-only protections, `env_clear()`, or Tier 0 / Tier 1 / Tier 2 approval invariants.
4. **Spec & Fixture Sync**: Any IPC or sandbox protocol change must update `docs/SPEC-IPC.md`, `docs/SECURITY.md`, `docs/ARCHITECTURE.md`, and `testdata/ipc/` golden fixtures in the same PR.

## Mandatory Verification Before Submitting

Run the full verification suite cleanly before pushing:

```bash
make verify
make build-win-bridge   # when x86_64-w64-mingw32-gcc is installed
```

## Pull Request Process

1. Create a focused feature or fix branch off `main`.
2. Add unit and/or integration tests covering success, failure, timeout, and cancellation paths.
3. Ensure `make verify` passes with zero warnings (`clippy -- -D warnings`, `go vet`, uncached `go test -count=1 ./...`).
4. Complete the pull request template checklist clearly describing architectural or security impact.
