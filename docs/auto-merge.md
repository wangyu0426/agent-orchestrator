# Auto-merge

A per-project, owner-only opt-in that squash-merges AO's own PRs once every gate
is green (issue #385). It is off by default. It does not change review criteria
or the reviewer.

## Turning it on and off

```bash
export AO_OPERATOR_TOKEN=...   # trusted owner shell only
ao project auto-merge <id> --enable --require-check "go test" --require-check frontend
ao project auto-merge <id> --pause     # kill switch; dispatch and review continue
ao project auto-merge <id> --resume
ao project auto-merge <id> --disable
ao project auto-merge <id>             # policy, blocking gates, audit records
```

The policy is stored in project config (`autoMerge`), but only the owner route
`POST /api/v1/owner/projects/{id}/auto-merge` writes it. Generic config writes
keep the stored value. Through the operator gateway (1.7.0+) the route has its
own switch; see [the gateway README](../operator-gateway/README.md).

## Gates

All are read fresh from GitHub for the merge, and reported by name.

| Gate | Holds when |
| --- | --- |
| `eligible` | open, not a draft, same repository, on a branch of the tracking worker session, targeting the default branch |
| `head` | the head is the one AO observed and reviewed |
| `ci` | every required check ran and passed; no other check is failed or unfinished |
| `review` | the AO reviewer approved this head, none is running or requesting changes on it, and no human requests changes |
| `threads` | no unresolved review thread, bot threads included |
| `closes_issue` | the body says `Closes #n` (or another closing keyword) for the session's issue, and GitHub lists it as closing |
| `mergeable` | GitHub reports `MERGEABLE` and `CLEAN` |
| `owner_hold` | no `hold` / `ao:hold` label on the PR or its issue, and no standing `/ao hold` comment |

`/ao hold` and `/ao unhold` count on the first line of a PR conversation comment
from a repository owner, member or collaborator.

The merge itself goes through the same guarded `ActionService.Merge` as the
gateway merge route, so its preconditions apply too.

## Behaviour

- The daemon checks stored PR facts every 30 seconds and re-evaluates a PR only
  when something that can change a gate has changed. Results GitHub is still
  computing, and failed reads, are retried with backoff. A held PR is re-read
  every five minutes, because a label on its issue is not otherwise observed.
- A refused merge is recorded and not repeated for the same facts.
- One goroutine merges, at most one PR per project per pass.
- Every attempt writes an audit record before the merge call. An `unknown` or
  `attempting` record becomes `merged` once AO observes the PR merged.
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
