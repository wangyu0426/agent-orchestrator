# Typed review assessments

The existing review submission route accepts a version 1 typed assessment for
server-selected strict runs. The daemon can mechanically qualify a persisted
candidate for the full-review reducer. This does not add a scheduler, select
strict mode, write a verdict, or authorize a provider or worker effect.

## Transport

`POST /api/v1/sessions/{sessionId}/reviews/submit` accepts `assessment` on a
single result, or on each item in `reviews`. The generated OpenAPI and frontend
TypeScript contract include the versioned assessment, coverage units, evidence
references, prior finding IDs/transitions, findings, completion, and consistency.
An accepted strict result responds with `assessmentAccepted: true` and the run
still `running` with an empty verdict. The packet is persisted separately by
run ID and an identical retry is idempotent; a different packet cannot replace
the accepted candidate.

The CLI accepts `--assessment <path|->` for a single result. Batch submissions
put `assessment` inside each item passed through `--reviews <path|->`. The
single-run `--assessment` flag cannot be combined with batch mode. The reviewer
prompt uses the same typed packet and tells the harness to copy the run ID, head,
policy pin, immutable policy definition, acceptance snapshot and digest, and plan
digest from server-issued context. Those values are never accepted as authority
from submitted JSON.

The shared reviewer launch and prompt contract covers the existing reviewer
harness registry: Claude Code, Codex, Copilot, Cursor, Kilo Code, Kimchi,
OpenCode, OpenCode 2, Kiro, Pi, Agy, Devin, Droid, Kimi, Muse, Amp, Aider,
Grok, Crush, Auggie, Cline, and Autohand. When daemon-owned GitHub submission
is configured, reviewers use the common native provider transport. A strict
task uses AO assessment submission even when that setting is off; in a mixed
queue, sibling tasks without strict context keep the existing legacy provider
flow. Runs without strict server authority otherwise keep legacy behavior.

## Pending candidate boundary

The server determines strict mode from the persisted run and its authority. It
checks the assessment's closed schema, run ID, exact target SHA, immutable plan
digest, owner policy pin, acceptance snapshot and digest, required coverage,
evidence reference shape, and prior finding IDs. Submitted semantic claims and
declared evidence references remain reviewer-authored assertions and
coordinates until the separate qualification step verifies evidence for them.

For strict submissions, the submitted verdict, body, provider event, review ID,
and comments do not update the authoritative run result. The run remains pending;
the daemon does not post a provider review, notify the worker, or authorize
approval or merge. Verdict-only legacy clients cannot downgrade a strict run.
Legacy runs without server-selected strict authority preserve their existing
behavior.

`service/review.Service.LoadValidatedAssessmentIngress(ctx, workerID, runID)`
loads the stored candidate and revalidates it against the run's persisted
authority. `QualifyFullAssessment(ctx, workerID, runID)` then revalidates the
current owner policy pin, current provider PR identity, authoritative prior
ledger obligations, retained evidence and producer receipts before constructing
a bounded `reviewledger.FullRecord`. `ValidateAssessmentIngress` provides the
ingress checks for a newly received packet without persisting it. These methods
do not write a verdict, schedule another review, post to a provider, notify a
worker or authorize repair.

The qualifier checks source-span bytes, Git blob IDs, repository paths and line
ranges against the immutable target snapshot. This proves the referenced bytes
and coordinates only. Files larger than 8 MiB remain unqualified. Assessment
packets are capped at 1 MiB, with bounded reference, finding, coverage and
witness-evidence counts. Reviewer claims about semantics, reachability, impact or
coverage stay explicit; a valid span or reviewer assertion cannot qualify those
claims. Coverage requires a daemon-resolved trusted receipt bound to the run,
PR, head, plan, policy, producer, subject digest and exact coverage unit. A
missing receipt provider, unresolved receipt, unverifiable comparison or other
uncertainty produces a sealed hold record. No production trusted-receipt source
is wired yet, so receipt-backed coverage remains unqualified until a separate
producer integration supplies that authenticated source. Historical source
spans outside the retained target tree also remain unqualified unless a trusted
comparison receipt supports the relevant witness. The record seal supports
deterministic replay; it is not evidence of correctness by itself.

## Contract source

The typed schema lives in `backend/internal/reviewcontract`; request and response
shapes live in `backend/internal/httpd/controllers/reviews.go`, and named schema
registration lives in `backend/internal/httpd/apispec/specgen/build.go`. Run
`npm run api` after changing these sources to regenerate
`backend/internal/httpd/apispec/openapi.yaml` and `frontend/src/api/schema.ts`.
The CLI keeps a manual transport mirror in `backend/internal/cli/review.go`.
