# Native token usage: data contract and limitations

This note is the harness-neutral definition of AO's native token telemetry
(tracker issue #62). It describes what the existing usage pipeline records,
what it does not, and how to compare task usage before and after a change such
as adopting a retrieval (RAG) MCP service. It adds no new collection. For the
Codex enablement flag, endpoints and PoR comparison steps, see
[codex-efficiency.md](codex-efficiency.md).

Observed totals are native counters reported by the harness. They are not
benchmarks, billing figures or subscription quota measurements. AO has no
token-to-quota conversion, and token data never feeds scheduling, Quotum
routing or model selection.

## Sources and precedence

1. **Structured native records** (preferred): Codex rollout JSONL
   (`token_count` events), Claude/Kimi/Pi-family transcripts, and AGY
   conversation rows. Parsers live in `backend/internal/observe/usage/`.
2. **Terminal output** (for example Codex's final `tokens used` line) is not
   parsed. A person may use it only as a manual cross-check, and it is never
   stored.

Collection runs beside the agent. Read, parse or storage failures are logged
and leave a coverage gap; they never block or fail a session.

## Normalized fields

| Field | Meaning |
| --- | --- |
| `input` | All input tokens, **including** cached input. |
| `cachedInput` | Input served from cache; a subset of `input`. |
| `output` | All output tokens, **including** reasoning output. |
| `reasoningOutput` | Subset of `output`. Never added to `output` or `total` again. |
| `total` | `input + output`. |

Each field is nullable: absent means **unknown**, never zero. A known zero is
stored as zero. Aggregates sum only events that have the value, and the
coverage counters (`eventsMissingCachedInput`, `eventsMissingReasoningOutput`,
`attemptsMissingUsage`, `partialAttempts`, `collectionGaps`) say how much was
missing. Report them next to every total.

Identity and provenance attached to a reading: harness, model, reasoning
effort (when the harness records it), AO session, native session/thread ID,
native turn ID, role (`worker`, `reviewer`, `orchestrator`, `unknown`),
project, issue/PR association, and attribution
(`verified`, `unattributed`, `ambiguous`). Events carry a measurement kind
(`native_reported`, `ao_estimated`, `mixed`, `unknown`); Codex and AGY events
are `native_reported`.

## Counter semantics and double-counting rules

- **Cumulative vs delta.** Codex reports `total_token_usage` (running total for
  the thread) and `last_token_usage` (the latest request). The parser counts a
  cumulative increase, or a usable last-event increment, once. A repeated
  cumulative snapshot adds nothing.
- **Duplicates.** Each event has a stable source event key; replaying a file,
  re-reading after a restart or a replaced physical file does not insert it
  again.
- **Resume.** The generic usage parser (`/api/v1/usage/*`) saves a cumulative
  baseline with the source cursor, so a resumed thread continues from the
  previous total. It does not track baseline confidence: a last-only reading
  before the first cumulative snapshot is emitted while the baseline stays at
  zero, so the first later cumulative snapshot can be charged from zero and
  count that earlier increment again. Treat generic-report Codex totals for
  such threads as possibly overstated. The Codex efficiency API handles this
  separately: it carries baseline confidence across resumes, treats the origin
  as provisional, sets the baseline at the next cumulative snapshot without
  charging earlier history, and records a coverage gap.
- **Counter resets / non-monotonic input.** Never emit negative usage; a reset
  starts a new epoch or records an anomaly.
- **Retries and review rounds.** Each native turn is a separate attempt.
  Retries and review passes are never merged; task views sum them by issue.
- **Failed or interrupted runs.** Usage observed before the failure is kept
  and the attempt shows `interruptionObserved` / no `completionObserved`.
  A run with no usage record is `attemptsMissingUsage`, not zero.

## Harness support matrix

| Harness | Native source | Input | Cached | Output | Reasoning | Turn ID / task ties | Notes |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Codex | rollout JSONL | yes | yes | yes | yes | yes (efficiency API) | Effort recorded per turn. |
| AGY | conversation rows (SQLite) | yes | yes (cache read) | yes | stored only in provider JSON (`thinkingOutput`, subset of output) | per-call response ID only | Not in the efficiency API, so no per-task/role aggregate. |
| Other certified sources | see `UsageSourceKind` | per parser | per parser | per parser | per parser | no | Appear in `/api/v1/usage/report` and `/usage/sessions` only. |
| Any harness not listed | none | unsupported | unsupported | unsupported | unsupported | no | Reported as no usage, not zero. |

AGY: AO reads the local conversation store and treats `input + cacheRead +
cacheWrite` as input. The cache-write split and thinking tokens are retained
in bounded provider JSON, not as first-class fields. No live AGY
reconciliation against a vendor-reported total has been recorded; do not
treat AGY totals as reconciled until one is.

## Where to read it

| View | Endpoint |
| --- | --- |
| Per session (tokens, estimated cost) | `GET /api/v1/usage/sessions`, `GET /api/v1/usage/report` |
| Per attempt, per task delivery, worker vs reviewer groups (Codex) | `GET /api/v1/usage/codex-efficiency` |

Estimated cost in the generic report comes from AO's price catalog and is
separate from the efficiency report, which has no cost or quota fields.

## Privacy

Persisted: numeric counters, timestamps, bounded identifiers (model, effort,
native session/turn IDs), cursor/parser state, and a bounded provider-specific
usage JSON object per event (for example Claude's raw usage object with fields
such as `speed`, including provider-added fields; AGY's per-call counters).
That payload is the provider's usage record, not conversation content, but it
is more than normalized counters. Prompts, tool arguments and
results, and credentials are never stored for this feature. **MCP call counts
and per-tool token attribution are not captured.** Native counters are per
model request, so tokens cannot be attributed to a tool without extra
evidence; do not claim it.

## Reproducible before/after comparison (for example RAG adoption)

1. Fix the experiment in writing: project, ticket set (comparable scope), model
   and effort, concurrency, review policy, and the two time windows. Only the
   RAG setting should differ.
2. Enable collection (`AO_CODEX_USAGE_ANALYTICS=1`) before either window starts.
   Let a poll cycle (15 s) pass after the last turn of each window.
3. Export each window:

   ```sh
   curl -fsS "$AO_URL/api/v1/usage/codex-efficiency?projectId=P&since=T0&until=T1" > before.json
   curl -fsS "$AO_URL/api/v1/usage/codex-efficiency?projectId=P&since=T2&until=T3" > after.json
   ```

4. Per window, compare `groups` (same `model`, `effort`, `role`) on
   `totalTokens`, `cachedInputTokens`, `reasoningOutputTokens`, `durationMs`
   and `attempts`; keep worker and reviewer rows separate so review loops are
   visible. Use `taskDeliveries` and `sessionOutcomes` to restrict to issues
   whose attribution is `verified` and to count review passes per PR.
5. Discard or flag rows with `partialAttempts`, `attemptsMissingUsage`,
   `mixedConfigurationAttempts` or non-`verified` attribution. State the
   sample size; a handful of tickets is an observation, not a benchmark.
6. Per-task tokens = sum over the task's verified attempts (all retries and
   review rounds) in both windows. The same issue spanning a window boundary
   must be excluded from both.

## Reconciliation with native totals

For a single uninterrupted cumulative Codex sequence, the report's attempt sums
for that native session ID should equal the last `total_token_usage` in its
rollout (input, cached, output, reasoning). Codex's final CLI `tokens used`
line is unstructured output whose basis AO has not verified, so treat it as a
coarse check and record any difference rather than adjusting AO's numbers. A live Codex smoke
reconciliation has not been recorded in this document; add the session ID,
CLI version, native total, AO total and discrepancy when one is run.

## Automated coverage

Fixture tests in `backend/internal/observe/usage/` cover cumulative and delta
counters, repeats, oversized/invalid vectors, counter resets, resume and
baseline-confidence persistence (efficiency API only), replaced physical files, null info
(`parser_test.go`, `codex_efficiency_test.go`,
`codex_efficiency_accounting_test.go`), AGY rows
(`parser_agy_test.go`), and whole-issue aggregation across retries
(`TestCodexEfficiencyDeliveryUsesWholeIssueLifecycle`).
