# Security Policy

## Supported Versions

Security fixes are provided for the latest release on `main`:

| Version | Supported |
|---|---|
| `0.1.x` / `main` | Yes |

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Instead, report them privately via [GitHub Security Advisories](https://github.com/Sternrassler/s0lite/security/advisories/new) for `Sternrassler/s0lite`.

Please include:
- A description of the vulnerability and its potential impact.
- Minimal reproduction steps or proof of concept.
- Affected version / commit hash and platform.

We will acknowledge receipt as soon as possible and coordinate a fix and disclosure timeline.

## Security Design Notes

- **Project Trust (`/trust`):** Project-local configuration, skills, prompts, and MCP bridges under `.s0lite/` are only loaded after explicit trust approval.
- **Symlink Containment:** File and workspace boundaries use Go's `os.Root` to prevent symlink traversal outside trusted directories.
- **Secret Redaction:** API keys and bearer tokens are scrubbed before writing chat logs (`internal/redact`).
- **Release Integrity:** Prebuilt release archives ship with `SHA256SUMS` verified by `scripts/install.sh`.
