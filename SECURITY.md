# Security Policy

Security is a foundational invariant of **vask**. Please review [`docs/SECURITY.md`](docs/SECURITY.md) for our threat model, trust zones, kernel sandbox enforcement (`Landlock` + `seccomp-bpf`), and Tier 0 / Tier 1 / Tier 2 approval architecture.

## Supported Versions

| Version | Supported |
| :--- | :--- |
| `0.6.x` / `main` | Yes |
| `< 0.6.0` | Upgrade to latest release |

## Reporting a Vulnerability

**Please do not open public GitHub issues for security vulnerabilities.**

If you discover a sandbox escape (`vask-runner` / `vask-sandbox` / `vask-win-bridge`), credential exposure (`vaskd` vault / log redaction), privilege escalation, or approval-tier bypass:

1. Report privately via **GitHub Security Advisories** (`Security` tab -> `Report a vulnerability` on [`ahvnavs/vask`](https://github.com/ahvnavs/vask/security/advisories)).
2. Include steps to reproduce, kernel/OS version (`uname -a`), `vask doctor` output (with any personal identifiers removed), and affected component (`vaskd`, `vask-runner`, `vask-win-bridge`, or `vask` client).

We aim to acknowledge reports within **72 hours** and coordinate remediation before public disclosure.
