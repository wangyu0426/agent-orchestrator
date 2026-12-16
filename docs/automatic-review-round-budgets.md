# Automatic review round budgets

Automatic review convergence is bounded per pull request. The default is three
completed, authoritative automatic review verdicts, including the initial
review. A failed or interrupted run does not consume a round. A completed
approval or changes-requested verdict against the current PR head consumes one
round exactly once.

After rounds one and two, a changes-requested verdict may be handed to the
worker and a later head may receive another automatic review. After round
three, an approval continues through the existing CI and human merge gates. A
changes-requested verdict pauses before worker feedback or another automatic
review is dispatched. The finding, head, and budget remain visible with a
`needsHuman` reason. Exhaustion does not stop in-flight work or approve/merge a
PR.

## Configuration and precedence

The effective positive integer is resolved in this order:

1. Per-PR owner override recorded in the durable review budget.
2. Project `autoReviewRoundLimit` in project config.
3. Daemon `AO_DEFAULT_AUTO_REVIEW_ROUND_LIMIT` environment variable.
4. Built-in default of `3`.

For example, set a project cap with:

```sh
ao project set-config <project-id> --auto-review-round-limit 5
```

Use `--inherit-auto-review-round-limit` to remove the project override. A
daemon-wide value must be a positive integer; an invalid value prevents daemon
configuration from loading rather than disabling the cap.

The review list and desktop inspector show rounds used, effective limit, and
the limit source. To explicitly authorize more automatic rounds for one PR,
raise its cap with an audit reason:

```sh
ao review budget <worker-session-id> --pr <pull-request-url> \
  --limit 5 --reason "Owner approved two more review rounds"
```

`ao review budget ... --inherit --reason "..."` records an owner decision to
remove the PR override and use the current project/global limit. Every such
decision is persisted with its reason, prior limit, requested limit, rounds
already used, actor (`local-owner`), and timestamp. A cap increase is explicit
authorization; changing global or project configuration alone does not clear a
known exhausted state. Existing manual review/rework commands remain available
and are recorded as manual runs.

This command is owner-only. Configure `AO_AUTO_REVIEW_ROUND_OWNER_TOKEN` with
the same random value of at least 32 printable characters in the daemon and
local operator shell environments. The daemon reads the capability at startup,
keeps only its digest, and removes the environment variable before launching
managed workers. The CLI refuses to run the authorization from a managed
session, and the loopback API requires the bearer capability; a caller-supplied
session ID or reason is not authorization. Changing the capability requires
restarting the daemon and updating the operator shell environment. Do not add
this capability to project or worker environment settings.

## Persistence and upgrade behavior

Round identities, counts, the effective PR cap, active reservation, exhaustion,
and owner authorizations are stored by PR URL. They survive new heads, worker
and reviewer session replacement, harness/model failover, and daemon restart.
Admission and run creation are one SQLite transaction, so concurrent automatic
dispatches cannot both reserve the same head or exceed the cap. Retry of a
failed execution releases its reservation; delivery retries do not create a
new verdict round.

## Trigger compatibility

Unattended review admission belongs to the daemon coordinator. It applies the
session's existing `autoReview` policy, head deduplication, retry/backoff,
evidence holds, and this durable budget before dispatch. Requests from managed
agent sessions no longer dispatch a review; they are rejected before provider
refresh or worker-feedback changes. A human operator can still request a
manual review or second opinion from a local operator shell. Manual runs remain
separate from automatic verdict rounds.

The legacy project `workersRequestReview` setting remains readable but no
longer authorizes worker-triggered reviews or retries. Owners who want
unattended dispatch should explicitly configure `autoReview` and retain existing
session opt-outs. Earlier agent-triggered runs are not reclassified or charged
retroactively: their historical request intent is ambiguous, and existing
budgets are not reset.

The migration backfills completed, valid verdicts whose stored trigger source
is `auto`. Legacy review rows written before trigger-source persistence default
to `manual`, so their origin cannot be proven and is not guessed. The baseline
assumption is therefore that only explicitly recorded automatic verdicts are
counted. Existing PRs with three or more such verdicts are migrated as
exhausted; migration does not clear that state.
