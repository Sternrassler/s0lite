# Review Plugin (`s0lite/review`)

The Review plugin provides an isolated, multi-stage code review gate and delivery guard (`record.json`, `diff.patch`, `review-r<N>.md`).

> Diagram: [`docs/diagrams/review-gate.svg`](../diagrams/review-gate.svg) · Interactive: [`docs/diagrams/review-gate.html`](../diagrams/review-gate.html)

## Architecture

- **Package:** `internal/plugins/review`
- **Plugin ID:** `s0lite/review`
- **Isolation:** Executes reviews via `CompleteIsolated` without leaking the main chat transcript.
- **Tiered Re-Review Reasoning:** `ApplyTieredReasoning` automatically downgrades `high`/`xhigh` candidates to `medium` on small re-reviews (`round >= 2`, `stage < 3`, no `criticalGlobs` hits).
- **Stage-3 Second Reviewer:** When post-review signals require a second reviewer, runs a vendor-distinct cascade pass (`AllowSameVendorDifferentModel: false`, excluding writer and first-reviewer vendors), appends its `CandidatesTried` entries, and marks `coverageDeficit` (`offen`) if unavailable.
- **Plan Review (`review_plan`):** Advisory pre-implementation check. Reads and redacts plan, context, and objective once into a snapshot (`os.OpenRoot` + `Lstat`/`IsRegular`, `512 KiB` total budget), then runs read-only Goldfish lenses (`comprehension`, `facts_risk`, `readiness` by default) in parallel through `CompleteIsolated` (`tools: nil`, isolated per-lens error handling, `SanitizeAndScan` redaction). Partial lens HTTP 429 or `context.DeadlineExceeded` failures trigger cascade failover to the next candidate (retaining the best partial report if no fallback succeeds); cooldown tracking honors JSON reset fields, HTTP `Retry-After` headers, and multi-hour quota-window markers.
- **Fail-Closed Verification (`review_verify`):** Commit-mode only. Fails closed unless the overall verdict is `"erfuellt"`, there is no coverage deficit, Stage-3 second-reviewer requirements count distinct **known** normalized vendors (`distinctReviewerCount`), artifact digests match, and the resolved target ref (default: `HEAD`) matches `reviewedHead` — or, under `recordDir=repo`, a strictly verified artifact-only follow-up commit.
- **Internal Modularization:** Split into acyclic subpackages `internal/plugins/review/gitscope` (Git diff/snapshot/glob scope), `internal/plugins/review/cascade` (stage/vendor/tracker/config & cascade selection), and `internal/plugins/review/shellguard` (fail-closed shell delivery analyzer), with `review.Extension` composing `deliveryGuardState`, `pluginLifecycleState`, and `reviewSessionState` (`extension_state.go`; see [ADR 0005](../adr/0005-review-delivery-guard-modularization.md)).
- **Delivery Guard (`enforce`):** Target-bound, fail-closed `Before("tools.invoke")` guard for `terminal` commands such as `git push`, `git-push`, `gh pr create|merge|ready`, `gh release create|upload`, `input` to running processes, unknown `git` subcommands without alias, `git --exec-path`, and protected env vars (`HOME`, `XDG_CONFIG_HOME`, `GIT_*`). Opaque scripts or already-mutated PTY state are outside its guarantee.

## Usage

- **Agent Tools:**
  - `review_scope` — determines the mandatory stage (0–3), required signals (`selfCheck`, `commitSnapshot`, …), and missing evidence.
  - `review_run` — runs deterministic checks or the independent review cascade and atomically publishes `record.json`, `diff.patch`, and `review-r<N>.md`. Emits `review.usage` when reviewer usage is reported.
  - `review_verify` — verifies a published review run fail-closed against a commit ref (default `HEAD`).
  - `review_plan` — reviews a plan file in parallel through isolated Goldfish lenses.
- **Slash Commands (`/review`):**
  - `/review` / `status`
  - `/review mode assist|enforce|off`
  - `/review cascade <p1> ...`
  - `/review on|off|suspend|resume <provider>`
  - `/review run [<trigger>] [<base>..<head>]`
  - `/review approve <task-id> <runId>`
  - `/review verify [<task-id>]`

## Setup & Configuration

- **Default State:** Enabled (`review.mode: "assist"`).
- **`review.mode` / `S0LITE_REVIEW_MODE`:**
  - `assist` (default): Review tools active; no delivery block.
  - `enforce`: Enables the fail-closed `Before("tools.invoke")` delivery guard.
  - `off`: Disables review tools, system prompt section, and delivery guard.
- **`review.recordDir`:**
  - `home` (default): `<S0LITE_HOME>/reviews/<repo-id>/<task-id>/runs/<runId>/`
  - `repo`: `docs/reviews/<task-id>/runs/<runId>/`
- **Disabling:** Set `review.mode: "off"` or set `"plugins": { "s0lite/review": false }` in `<S0LITE_HOME>/config/.s0lite/config.json`.
