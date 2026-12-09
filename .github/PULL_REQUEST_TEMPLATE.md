## Summary

<!-- Describe what this PR changes and why. -->

## Architectural & Security Checklist

- [ ] `CGO_ENABLED=0` preserved across all Go packages (`vask` & `vaskd`)
- [ ] Zero TUI imports in `vaskd` (`go -C go list -deps ./cmd/vaskd` clean)
- [ ] Tier 0 / Tier 1 / Tier 2 approval and Landlock / `seccomp-bpf` sandbox invariants preserved
- [ ] Updated `docs/SPEC-IPC.md`, `docs/SECURITY.md`, `docs/ARCHITECTURE.md`, and `testdata/ipc/` if IPC or sandbox contracts changed
- [ ] Ran `make verify` (plus `make build-win-bridge` if Rust Windows target is touched) with all checks passing

## Verification Output

```text
# Paste exact summary or pass status of `make verify`
```
