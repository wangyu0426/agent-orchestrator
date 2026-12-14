# Typed review assessments

The existing review submission route accepts a version 1 typed assessment for
server-selected strict runs. This adds a schema and run-binding boundary to the
current reviewer path; it does not add a scheduler, select strict mode, qualify
evidence, or authorize a verdict or external effect.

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
declared evidence references remain reviewer assertions and coordinates; they
are not verified source observations or a qualified decision.

For strict submissions, the submitted verdict, body, provider event, review ID,
and comments do not update the authoritative run result. The run remains pending;
the daemon does not post a provider review, notify the worker, or authorize
approval or merge. Verdict-only legacy clients cannot downgrade a strict run.
Legacy runs without server-selected strict authority preserve their existing
behavior.

The production-callable downstream interface is
`service/review.Service.LoadValidatedAssessmentIngress(ctx, workerID, runID)`.
It loads the stored candidate and revalidates it against the run's persisted
authority before returning the run, authority, and typed assessment to a later
qualifier. `ValidateAssessmentIngress` provides the same checks for a newly
received packet without persisting it. Neither method qualifies reviewer claims
or commits a verdict. A separately scoped integration must add those steps
before a strict candidate can authorize any effect.

## Contract source

The typed schema lives in `backend/internal/reviewcontract`; request and response
shapes live in `backend/internal/httpd/controllers/reviews.go`, and named schema
registration lives in `backend/internal/httpd/apispec/specgen/build.go`. Run
`npm run api` after changing these sources to regenerate
`backend/internal/httpd/apispec/openapi.yaml` and `frontend/src/api/schema.ts`.
The CLI keeps a manual transport mirror in `backend/internal/cli/review.go`.
