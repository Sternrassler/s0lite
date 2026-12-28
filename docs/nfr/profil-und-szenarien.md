# NFR Risk Profile, Quality Scenarios & Escape Register — `s0lite`

This document specifies the non-functional requirements anchored in [`AGENTS.md`](../../AGENTS.md#nichtfunktionale-anforderungen) for `s0lite`.

## 1. Project Risk Profile & Scope

- **Core CLI / Kernel / UI / Extensions:** **Medium** (local developer tool, single-user, local persistence).
- **Security-Critical Components (`core/config`, `terminal/pty`, `extensions/session`, `extensions/github`, `plugins/update`, `plugins/review`, OAuth plugins):** **High** (secret handling, shell execution, IPC socket, binary self-update, review gate).
- **Target Platform (mandatory):** Linux (`go1.26+`, single binary, Go standard library only).
- **Ownership:** Project maintainer (architecture, NFR acceptance, escape approval); writing agent provides verification evidence for every change.

## 2. Mandatory Quality Scenarios (6-Field Format)

### QS-1 (NFR-B4 — Secret Isolation from PTY Shells)
- **Stimulus:** An agent or user spawns a PTY shell via `terminal` while API keys or OAuth tokens are configured in `~/.s0lite/.env`.
- **Source:** Local agent / tool call (including indirect prompt injection).
- **Environment:** Normal operation (`s0lite` interactive or `pipe`/`acp`).
- **Artifact:** `internal/core/config.go`, `internal/terminal/pty_linux.go`.
- **Response:** `.env` secrets and provider auth tokens managed by `core.Config` are never inherited unfiltered by child PTY processes.
- **Measure:** `env` inside a spawned PTY shell contains no secret variables set by `Config.ApplyEnv` (automated integration test).

### QS-2 (NFR-B3 — Bounded LLM Retries & HTTP Timeouts)
- **Stimulus:** An LLM provider persistently responds with `503`/`429` or accepts TCP/TLS without sending HTTP response headers.
- **Source:** External LLM endpoint / network outage.
- **Environment:** Active agent turn or isolated review run.
- **Artifact:** `internal/llm/client.go`, `internal/plugins/voice/voice.go`.
- **Response:** `defaultHTTPClient` aborts after `ResponseHeaderTimeout`; `Patient()` terminates deterministically with an error once `MaxRetryAttempts` or `MaxRetryDuration` is reached.
- **Measure:** `ResponseHeaderTimeout <= 90s`, finite defaults `MaxRetryAttempts <= 32` and `MaxRetryDuration <= 6h`; covered by unit tests.

### QS-3 (NFR-B3 — Bounded Agent Loop & Tool Concurrency)
- **Stimulus:** A misbehaving model emits endless tool calls or a large number of concurrent tool calls in one turn.
- **Source:** LLM response.
- **Environment:** Regular agent turn (`internal/agent/loop.go`).
- **Artifact:** `internal/agent/loop.go`.
- **Response:** The loop terminates at `MaxSteps` with `ErrMaxStepsExceeded`; concurrent tool goroutines are capped at `MaxParallelTools`.
- **Measure:** Defaults `MaxSteps = 200`, `MaxParallelTools = 16`; verified via unit test.

### QS-4 (NFR-B4 — Secure Self-Update)
- **Stimulus:** `/update` downloads a release binary.
- **Source:** External release server / potential MITM.
- **Environment:** Installed binary (`Kind() == "binary"`).
- **Artifact:** `internal/plugins/update/update.go`.
- **Response:** Non-loopback `http://` asset URLs and HTTPS downgrade redirects are rejected; SHA-256 is verified in constant time; the target binary is atomically replaced via `os.Rename` only after `fsync`.
- **Measure:** 100% rejection of insecure non-loopback HTTP URLs and mismatched checksums in `update_test.go`.

### QS-5 (NFR-B4 — Secure Socket IPC & Tarball Extraction)
- **Stimulus:** A local client connects via `--session=<id>` or `/plugins install` extracts a GitHub archive.
- **Source:** Local process / external GitHub tarball.
- **Environment:** Running session with Unix socket / plugin installation.
- **Artifact:** `internal/extensions/session/session.go`, `internal/extensions/github.go`.
- **Response:** Socket runs with `0o600`, symlink check, read deadline, and `MaxIPCMessageBytes`; tarball extraction blocks symlinks, hardlinks, path traversal, and size/file count limits.
- **Measure:** All negative security tests in `session_test.go` and `github_test.go` pass under `-race`.

### QS-6 (NFR-B5 — Secret Redaction & Data Minimization)
- **Stimulus:** Diffs, review prompts, or chat messages contain API keys, PEM keys, JWTs, or auth headers.
- **Source:** Working tree / tool output / user input.
- **Environment:** Review run or chat persistence.
- **Artifact:** `internal/redact/redact.go`, `internal/plugins/review/sanitize.go`, `internal/chat/store.go`.
- **Response:** Recognized secret patterns are replaced with `[REDACTED]` before external review dispatch and before chat persistence (`messages.jsonl`, `scrollback.jsonl`, `inputs.json`, `meta.json`; configurable via `chat.redact_secrets`, default `true`); files use `0o600`/`0o700`. Optional automatic cleanup of old chats via `chat.retention_days`.
- **Measure:** Verified by unit tests in `internal/redact/redact_test.go`, `internal/plugins/review/sanitize_test.go`, and `internal/chat/store_test.go`.

### QS-7 (NFR-B1 / NFR-B2 — Static Code Quality & Test Isolation)
- **Stimulus:** Every code change before merge/commit.
- **Source:** Developer / agent.
- **Environment:** Local `s0lite` session or CI runner.
- **Artifact:** Entire repository (`scripts/quality-gate.sh`, `.github/workflows/ci.yml`).
- **Response:** `gofmt -l .` is empty, `go vet ./...` reports zero issues, and tests run cleanly even from inside an active `s0lite` session without manual environment workarounds.
- **Measure:** 0 `gofmt` violations, 0 `go vet` warnings, reproducible gate script exiting with code 0.

### QS-8 (NFR-M5 — Zero-Dependency Supply Chain)
- **Stimulus:** Adding or modifying packages.
- **Source:** Developer / agent.
- **Environment:** Build & release.
- **Artifact:** `go.mod`.
- **Response:** No external Go modules without an explicit architecture decision; Go stdlib is scanned in the release/CI gate via `govulncheck`.
- **Measure:** `go.mod` contains zero external `require` blocks.

## 3. Escape Register (Known, Documented Deviations)

| ID | Area | Deviation / Risk | Rationale & Mitigation | Target / Follow-up |
|---|---|---|---|---|
| ESC-01 | `NFR-M4` | Linux-only PTY (`internal/terminal/pty_linux.go`), while `input_termios_darwin.go` exists | Primary target platform is Linux; cross-platform support not yet prioritized. | Decision: add `pty_darwin.go` or remove `darwin` fragment. |
| ESC-02 | `NFR-B2` | **Resolved (2026-12-18):** 10s timeout in `internal/plugins/kimi/TestKimiDeviceCodeLoginKeepNewEscSanitizeAndAPIKey` | Cause was `targetAuthBaseURL` taking precedence over `Adapter.AuthBaseURL` in `handleDeviceLogin` (triggered live calls to `auth.kimi.com`). | Closed (`internal/plugins/kimi/oauth.go` prioritizes `a.AuthBaseURL`). |
| ESC-03 | `NFR-B4` | Self-update checks SHA-256 without asymmetric signature (e.g. Ed25519) | Relies on HTTPS release channel; documented in `update.go`. | Add signature verification when expanding release pipeline. |
| ESC-04 | `NFR-B1` | Legacy large files (`delivery_guard.go` 9,054 LOC, `extensions/input.go` 4,173 LOC) | Pre-existing code prior to NFR alignment; incremental refactoring without big-bang rewrite. | Gradual decomposition into subpackages. |
