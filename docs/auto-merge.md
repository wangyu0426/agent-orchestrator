# Auto-merge

A per-project, owner-only opt-in that squash-merges AO's own PRs once every gate
is green (issue #385). It is off by default. It does not change review criteria
or the reviewer.

## Policy state and API

| Route | Who | Does |
| --- | --- | --- |
| `GET /api/v1/projects/{id}/auto-merge` | any local client | policy in force, `enabledSource` / `pausedSource` (`default`, `config`, `api`), blocking gates, both audit trails. Same as `ao project auto-merge <id>` |
| `POST /api/v1/owner/projects/{id}/auto-merge` | owner | the switch: `enabled` and `paused` (kill switch) only |
| `POST /api/v1/owner/projects/{id}/auto-merge/config` | owner | the config boot default: `enabled`, `paused`, `requiredChecks` |

The boot default is the project config's `autoMerge`. A value set through the
switch route is stored in the database, wins over config, and survives daemon
restarts; a field the switch never set follows config. Changes apply to the next
evaluation without a restart, and the kill switch is read again immediately
before each merge. Removing a project and adding it again drops both.

Generic config writes (`ao project set-config`) keep the stored `autoMerge`,
because agents can write project config.

Owner routes need the operator token. They also have their own kill switch,
read on every write. Enabling, unpausing and changing `requiredChecks` are
refused unless the file holds `{"enabled": true}`. A write that only disables
or pauses (`enabled: false`, `paused: true`) is always accepted:

```bash
umask 077
echo '{"enabled": true}' > "${AO_DATA_DIR:-$HOME/.ao/data}/auto-merge-policy-write.json"

api=http://127.0.0.1:3301/api/v1/owner/projects/<id>/auto-merge
auth="Authorization: Bearer $AO_OPERATOR_TOKEN"
curl -H "$auth" -d '{"requiredChecks":["go test"]}' "$api/config"
curl -H "$auth" -d '{"enabled":true}' "$api"
curl -H "$auth" -d '{"paused":true}' "$api"    # kill switch; dispatch and review continue
```

Every change records who (a fingerprint of the token), when, and the
state before and after. The change and its record commit together.

The operator gateway exposes all three, with its own kill switch for the writes;
see [Auto-merge policy](../operator-gateway/README.md#auto-merge-policy-issue-387).

## Gates

All are read fresh from GitHub for the merge, and reported by name.

| Gate | Holds when |
| --- | --- |
| `eligible` | open, not a draft, same repository, on a branch of the tracking worker session, targeting the default branch |
| `head` | the head is the one AO observed and reviewed |
| `ci` | at least one check passed; every reported required check passed; every other reported check passed or was skipped |
| `review` | the AO reviewer approved this head, none is running or requesting changes on it, and no human requests changes, both as observed and as GitHub reports it now |
| `threads` | no unresolved review thread, bot threads included |
| `closes_issue` | the body says `Closes #n` (or another closing keyword) for the session's issue, and GitHub lists it as closing |
| `mergeable` | GitHub reports `MERGEABLE` and `CLEAN` |
| `owner_hold` | no `hold` / `ao:hold` label on the PR or its issue, and no standing `/ao hold` comment |

`requiredChecks` names checks that may not be skipped. One that never reports on
the head, such as a path-filtered workflow that was not triggered, does not block
(issue #389). Where a check must always run, require it in branch protection; its
absence then fails `mergeable`.

`/ao hold` and `/ao unhold` count on the first line of a PR conversation comment
from a repository owner, member or collaborator.

The merge itself goes through the same guarded `ActionService.Merge` as the
gateway merge route, so its preconditions apply too.

## Behaviour

- The daemon checks stored PR facts every 30 seconds and re-evaluates a PR only
  when something that can change a gate has changed. Results GitHub is still
  computing, and failed reads, are retried with backoff. An unchanged PR is also
  re-read every five minutes, because some changes, like a label on its issue,
  are not otherwise observed.
- A refused merge is recorded and not repeated for the same facts.
- A merge whose result was lost (`unknown`) is retried with the same backoff, up
  to ten minutes apart, after reading the PR again. If it is still open, the
  earlier record becomes `failed`.
- One goroutine merges, at most one PR per project per pass.
- Every attempt writes an audit record before the merge call. An `unknown` or
  `attempting` record becomes `merged` once AO observes the PR merged, even if
  auto-merge has since been disabled or paused.
- The issue is closed by GitHub's closing keyword, so dependency scheduling
  advances as for a manual merge.

## Limits

- GitHub only.
- Green CI is relative to the base it ran on. To require CI against the current
  base, turn on "require branches to be up to date" in branch protection; a
  behind PR then fails `mergeable`.
- A hold is a GitHub label or comment, so anything holding the owner's GitHub
  credential can lift it.
- Sessions that have been terminated are not auto-merged.
