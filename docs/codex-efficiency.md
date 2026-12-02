# Codex session efficiency

The local Codex efficiency API compares native token usage and execution time by
AO project, role, model, and reasoning effort. It uses the Codex rollouts on the
daemon host and AO's saved native IDs.

## Enable collection

Set `AO_CODEX_USAGE_ANALYTICS=1` in the daemon's environment and restart it. The
daemon scans the device's Codex home (`CODEX_HOME`, or `~/.codex` by default)
and the homes of saved Codex accounts. For separately managed profiles, set
`AO_CODEX_USAGE_HOMES` to a list of absolute Codex home directories separated
by the OS path-list separator (`:` on Unix, `;` on Windows). The daemon opens
only regular rollout JSONL files under each home's `sessions` and
`archived_sessions` directories. A rollout's filename and native
`session_meta.id` must agree.

Collection starts with existing rollouts and polls every 15 seconds. Large
files are read in bounded chunks, so initial results can grow over several
polls. Disabling the flag stops polling and disables the API. Collected usage
is retained in AO's SQLite database. The collector never opens credentials
and persists only numeric counters, timestamps, bounded identifiers, and
cursor state. Its data has no telemetry export. Read failures are logged
without blocking sessions.

## Read the report

Use the daemon's loopback URL as `AO_URL`. Both endpoints take optional
`since` and `until` RFC3339 timestamps. The default is the previous seven
days. The range is half-open and can span up to 31 days.

```sh
curl -fsS "$AO_URL/api/v1/usage/codex-efficiency?projectId=my-project" |
  jq '.groups[] | {projectId, role, model, effort, attempts, completedTasks,
    completedTurns, totalTokens, cachedInputTokens, reasoningOutputTokens,
    timedAttempts, durationMs, attemptsMissingUsage, partialAttempts}'

curl -fsS "$AO_URL/api/v1/usage/codex-efficiency/quota-snapshots" |
  jq '{source, scope, accountAttribution, snapshots: [.snapshots[] |
    select(.windowMinutes == 300 or .windowMinutes == 10080)]}'
```

The report's [OpenAPI schema](../backend/internal/httpd/apispec/openapi.yaml)
describes the report collections.

- `attempts` groups observations by native session ID and native turn ID, with a
  breakdown for each configuration used during the turn. Observations without a
  turn ID appear at thread level. Native `task_complete` and `duration_ms`
  report turn completion and active execution time. A turn completing is
  independent of whether the underlying ticket shipped.
- `groups` sums each configuration by project and role. Mixed-configuration turns
  contribute their tokens to each configuration and are counted in
  `mixedConfigurationAttempts`. Their completion and duration remain on
  the turn. Token totals, turn counts and durations use events in the
  requested window. `completedTasks` credits verified deliveries selected
  by that window. These counts are unsuitable for summing across reports
  because the same issue can have usage in multiple windows.
- `taskDeliveries` lists issues that have worker usage evidence in the window
  and a merged PR in AO's current records. Merge and delivery attribution are
  evaluated as of the report, independent of the merge date. Configuration
  ownership uses all retained worker sessions and native turns associated with
  that project and issue, including retries before `since` and after `until`.
  A verified delivery requires a single known model and effort, unambiguous
  native ownership, and complete turn and token evidence. Deliveries with
  conflicting ownership, unsupported harnesses, mixed settings, missing or
  incomplete telemetry, or unknown settings show their attribution status
  without contributing to a model group's `completedTasks`.
- `sessionOutcomes` lists tracked PRs and recorded AO review passes for the
  session. Each review shows its reviewed SHA, AO verdict, provider state,
  and whether it belongs to the first recorded pass. Retries remain separate.
  CI is the latest observed PR head's state. Compare its SHA with the review
  target SHA before making a head-specific comparison.

Worker and reviewer ownership comes from AO's native session bindings.
Chat reviewer turns with a durable batch link also expose `reviewRunIds`.
A reused TUI reviewer pane can identify the reviewer conversation without
identifying an individual review pass. Missing ownership is `unattributed`.
Conflicting bindings are `ambiguous`. Both remain visible in an unfiltered
report. Missing model or effort is `unknown`. Ownership can resolve later
when a verified AO binding arrives.

Input includes cached input. Output includes reasoning output. Total is input
plus output. The parser counts cumulative increases or a usable last-event
increment once. It carries the baseline and its confidence across a resume.
Last-only readings before the first cumulative snapshot prove increments but
leave the cumulative origin provisional. The next cumulative snapshot sets the
baseline without charging the earlier history and marks a coverage gap. Saved
watermarks from older versions without baseline confidence are treated as
provisional on the next cumulative reading. Incomplete trailing lines wait for a later poll. Malformed records
and uncertain counter changes can leave gaps. Missing counters remain absent
when no value was observed. Partial subset totals cover the events with known
values, and the corresponding missing-event counts show coverage. A workbook
comparison should keep the coverage columns alongside the totals.

The quota endpoint returns timestamped account-level rollout readings. Login
attribution is unknown because a thread can span multiple logins. Use AO's
existing account limit history for confirmed login windows. The efficiency
API provides no before/after quota deltas or credit estimates. The collector
has no role in Quotum, quota failover, or model selection.

## Manual comparison on PoR tickets

1. Pick comparable tickets from one project and define the time window, ticket
   scope, model/effort assignments, and concurrency before starting. Run the
   three worker configurations GPT-6 Luna Max, GPT-6.1 Terra Medium, and GPT-6.2
   Sol Low with the same normal review process.
2. After the worker and reviewer finish and the next poll runs, export the
   report with that project and window. Group by the native model and effort
   IDs returned by Codex. Keep worker and reviewer rows separate. Record
   missing data, mixed runs, rework and sample counts.
3. For a reconciliation, look up each verified native session ID in its local
   rollout filename. For an uninterrupted cumulative sequence, compare the
   final native input, cached input, output and reasoning values with the sum of
   the report's attempts for that ID covering the entire rollout. Use the
   native turn ID to compare the duration in `task_complete`. Keep the rollout
   local since it also contains conversation and tool data.
4. Compare the first recorded review pass and its target SHA with subsequent
   passes, current-head CI and eventual merge. Compare usage and elapsed time
   for comparable completed issues. Concurrent account activity can move quota
   percentages independently of any sampled ticket.

The collector supports uncompressed Codex rollout JSONL. Very old files, or
segments with missing earlier context or timestamp sequences, can produce
partial coverage. The report includes sessions with observed rollout data.
A missing AO session in the report can mean its home, rollout or native
binding was unavailable. AGY remains outside this comparison.
