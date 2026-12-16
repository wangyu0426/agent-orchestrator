# ao review

Manage Orchestrator's native code reviewer for a worker's PR.

Orchestrator's reviewer is an isolated reviewer agent for implementation PRs owned by a
worker. A human operator can request a review with `ao review trigger` from a
local operator shell. Agent-originated trigger attempts are rejected; unattended
reviews are dispatched by the daemon under the existing automatic-review policy.
Outside an agent session, the command defaults to the calling session when
`AO_SESSION_ID` is present. An operator can pass a worker session id explicitly.

For a requested review of someone else's PR, spawn a normal worker for that
review alone with `ao spawn --claim-pr <pr-ref> --no-takeover --review`.
A review claim is a normal claim made with the session's automatic CI and
review-comment fixing and native auto-review turned off first, so Orchestrator
never sends it the PR's CI failures, merge conflicts, or review comments, and
never starts its native reviewer on it. The PR is not the user's: the worker
submits the requested provider review and comments directly and changes nothing
else unless the user asks. To take the PR over later, the worker runs
`ao session claim-pr <pr-ref> --review=false`. Do not run `ao review trigger`,
create an ownership-only placeholder, or require an implementation owner just
to review the PR.

Orchestrator's review is internal. An Orchestrator approval is not a GitHub approval: it does not
satisfy required or independent-account reviews or branch protection, and it
does not authorize merging.

## Syntax

```
ao review <subcommand> [args] [flags]
```

The review loop can be inspected, submitted, cancelled, or explicitly retriggered
by a human operator.

## Subcommands

---

### ao review ls

List review runs for a worker session (default: the calling session). Alias: `list`.

**Syntax:**
```
ao review ls [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output reviews as JSON | - |

**Example:**

```bash
ao review ls mer-3
```

---

### ao review budget

Set or inherit one PR's automatic review round limit and record an owner reason.
Raising an exhausted limit explicitly resumes automatic review for that PR.
This command must run from a local operator shell with
`AO_AUTO_REVIEW_ROUND_OWNER_TOKEN` set; managed worker sessions cannot
authorize a cap change.

**Syntax:**
```
ao review budget <worker-session-id> --pr <pull-request-url> (--limit <n> | --inherit) --reason <text> [--json]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--pr string` | Tracked pull request URL | Required |
| `--limit int` | Positive per-PR automatic verdict-round limit | Required unless `--inherit` |
| `--inherit` | Remove the PR override and use project/global configuration | Required unless `--limit` |
| `--reason string` | Owner reason stored with the authorization | Required |
| `--json` | Output the resulting budget as JSON | - |

The review list shows used/effective rounds and an actionable exhaustion reason.
See [automatic review round budgets](../../../../../docs/automatic-review-round-budgets.md)
for precedence, manual recovery, and migration behavior.

**Example:**

```bash
ao review budget mer-3 --pr https://github.com/acme/app/pull/4 --limit 5 \
  --reason "Owner approved two additional review rounds"
```

---

### ao review submit

Record a reviewer's result for a worker's PR.

**Syntax:**
```
ao review submit [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--body string` | Review body: a path to a Markdown file, or `-` to read from stdin | - |
| `--assessment string` | Typed v1 assessment JSON path, or `-` to read from stdin; for a single run only | - |
| `--review-id string` | Id of the GitHub PR review just posted (the `.id` from the `gh api` POST that created the review) | - |
| `--reviews string` | JSON review results array or object: a path, or `-` to read from stdin; each item may include `assessment` | - |
| `--run string` | Review run id | Required |
| `--session string` | Worker session id (or pass it as the positional argument) | - |
| `--verdict string` | Review verdict: `approved` or `changes_requested` | Required |

If the local daemon is restarting when a result is submitted, Orchestrator retains the
parsed result in memory and retries the same idempotent request for up to 30
seconds. Validation errors return immediately. If the daemon remains unavailable,
the command reports failure and can be repeated safely; daemon idempotency
handles the case where an earlier connection dropped after committing the result.

Strict assessment mode is selected by the daemon and cannot be requested in the
submission JSON. A strict run requires its typed assessment; an older verdict-only
client is rejected. The daemon validates and stores the assessment, qualifies it
against the pinned plan, owner policy, current PR head, prior obligations, and
trusted evidence, then uses the existing full-review reducer and atomic verdict
writer. It may return a committed verdict, a no-verdict hold, or a pending
assessment when native reviewer credentials are unavailable. The submitted
verdict, summary, provider event, review id, and comments do not decide a strict
result. `ao review submit` reports the outcome from the returned run. For
`--reviews`, include an `assessment` object on each strict run item; do not pass
the single-run `--assessment` flag with `--reviews`.

**Examples:**

```bash
# Submit an approved review for session mer-3
ao review submit mer-3 --run review-run-1 --verdict approved
```

```bash
# Submit a changes-requested review with a body from stdin
echo "Please fix the null check on line 42." | ao review submit --session mer-3 --run review-run-1 --verdict changes_requested --body -
```

```bash
# Submit one typed assessment from a file. The daemon qualifies and commits it
# when the required authority and evidence are available.
ao review submit mer-3 --run review-run-2 --verdict changes_requested \
  --body review-summary.md --assessment assessment.json
```

---

### ao review cancel

Cancel every running review for a worker's PR (default: the calling session). Alias: `stop`.

**Syntax:**
```
ao review cancel [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | - |

**Example:**

```bash
ao review cancel mer-3
```

---

### ao review trigger

Start Orchestrator's reviewer on a worker's open PR heads (default: the calling session).
Aliases: `execute`, `restart`. Reviewer panes cannot run it.

**Syntax:**
```
ao review trigger [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | The calling Orchestrator-managed session |
| `--pr string` | Review only this session's implementation PR URL, attaching it to the session first if Orchestrator does not track it yet (never from another active session). Do not pass an external review target | Every eligible PR on the session |
| `--agent string` | Reviewer agent for this pass only (alias `--harness`) | Session reviewer, then project reviewer, then the project's default worker agent |
| `--model string` | Reviewer model for this pass only | As above |
| `--effort string` | Reviewer reasoning effort for this pass only | As above |
| `--rerun` | Review a head that already has a review again, or add a reviewer with a different agent alongside one that is still running | - |
| `--no-inject` | Leave the session's review auto-inject setting unchanged | Auto-inject is turned on |

Orchestrator fetches the session's PRs fresh from the provider before deciding what is
due, so the pass covers the commit really on the PR. Right after opening a PR,
pass `--pr <url>`.

A head that is already being reviewed, or already has a review, is not reviewed
again: the command exits 1 with `REVIEW_ALREADY_RUNNING` or
`REVIEW_HEAD_ALREADY_REVIEWED` and says what to do. Push new commits, or pass
`--rerun` for a deliberate human second opinion. The trigger re-reads the PR
from the provider first. The same reviewer agent never runs twice on one head
at the same time.

By default a successful human request turns on the worker session's review auto-inject. The
reviewer posts an inline GitHub comment for each change it requires, and Orchestrator
forwards those comments to the worker like any other review comments. An
approval adds no comments, so check the verdict with `ao review ls`. Failed or
cancelled automatic runs are retried by the daemon under the existing policy;
workers do not trigger retries.

**Examples:**

```bash
# Human operator shell: request a review for a worker's PR
ao review trigger mer-3
```

```bash
# Orchestrator: review a worker's PR with a specific reviewer
ao review trigger mer-3 --agent codex --model gpt-5.5
```

```bash
# Add a second opinion on the same commit while the first reviewer runs
ao review trigger --agent claude-code --rerun
```
