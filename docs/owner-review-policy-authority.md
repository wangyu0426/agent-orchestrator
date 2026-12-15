# Owner review policy authority

This document describes the daemon-owned persistence and retrieval surface for
the version 1 review policy contract. The contract itself is documented in
[`native-review-policy-v1.md`](native-review-policy-v1.md). This authority
surface stores explicit owner choices and their provenance; it does not enable
strict reviews, enroll a project or PR, change verdict handling, or alter the
automatic review scheduler.

## Owner configuration boundary

The daemon exposes three loopback-only project routes:

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{projectId}/review-authority/{sourceId}` | Read the current revision and authorization lineage. |
| `PUT` | `/api/v1/projects/{projectId}/review-authority/{sourceId}` | Register a complete owner-authored policy and acceptance snapshot. |
| `POST` | `/api/v1/projects/{projectId}/review-authority/{sourceId}/revoke` | Revoke the current source while retaining its history. |

Every call requires the separate `AO_REVIEW_POLICY_OWNER_TOKEN` capability in
`Authorization: Bearer …`. Configure a random printable ASCII value of at least
32 characters in the daemon's launch environment. At startup the daemon keeps
only its SHA-256 digest and removes the token from the environment inherited by
managed agents. The routes reject managed-session callers and the LAN listener,
even when either presents the capability. Keep the capability in the owner's
local secret store; do not place it in a project, task, PR, or agent prompt.

The first `PUT` omits `expectedPreviousDigest`. Later revisions must include the
current policy digest returned by `GET`; this compare-and-set guard prevents a
stale editor from silently replacing a newer owner revision. The JSON body
contains a complete `reviewcontract.Policy` and a non-empty
`authorizationReason`. The path's `sourceId` must match the policy's source ID,
and the source kind must be `owner_config`. The daemon validates the policy,
including exact acceptance text hashes and duplicate IDs, before committing the
policy, ordered acceptance snapshot, authorization record, and lineage event in
one transaction.

For example, a local owner client can send the policy document it has prepared:

```sh
curl --fail-with-body \
  -H "Authorization: Bearer $AO_REVIEW_POLICY_OWNER_TOKEN" \
  -H 'Content-Type: application/json' \
  --data @owner-policy.json \
  http://127.0.0.1:3001/api/v1/projects/my-project/review-authority/task-42
```

`owner-policy.json` uses this envelope:

```json
{
  "policy": { "version": 1, "ownerId": "…", "revision": "…", "sourceKind": "owner_config", "sourceId": "task-42" },
  "authorizationReason": "Owner-approved policy registration"
}
```

The abbreviated policy above is illustrative only and is rejected until all
required v1 fields and exact text digests are supplied. The repository does not
ship an owner policy template with defaults: owners must choose the task class,
rules, acceptance clauses, supported and excluded inputs, protected invariants,
mandatory project rules, trusted evidence producers, repair boundaries,
deferral terms, attention rules, and any per-PR allowances. Unset allowances
remain unset; they do not inherit protocol defaults.

## Revision and run pins

Each accepted registration appends an immutable policy revision and an
authorization event. The mutable current pointer contains only the active or
revoked status and the revision identity. A policy digest pins the complete
typed policy. A separate acceptance digest pins the ordered mandatory clause
IDs and exact text. A lineage digest binds those digests to the owner
authorization reason, timestamp, and preceding revision.

`reviewauthority.Provider` is the daemon-side interface for resolving,
inspecting, revalidating, and pinning these records. A run pin stores the exact
policy and acceptance snapshot together with the PR URL, target SHA, source,
revision, and lineage digests. `RetrieveRunSnapshot` verifies the stored bytes
after restart; `RevalidateRun` also confirms that the source remains active and
unchanged. A new revision or revocation makes the old pin fail current
revalidation while leaving the historical snapshot readable for audit.

Pinning marks the run in its existing evidence envelope. Legacy verdict write
paths then refuse a verdict for that run, and older strict-aware readers see a
strict marker without an accepted full-evidence plan and hold it. The pin API is
called by the current lifecycle only after a server-controlled selector has
prepared a full plan. Production daemon wiring leaves that selector unset, so
no automatic run is currently pinned and no project is enrolled by registering
a policy. Missing, invalid, revoked, or drifted authority therefore cannot
silently fall back to an invented policy or a legacy verdict.

## Owner decisions still required

Before using this store as the authority for any strict full-input review, the
owner must decide and register:

- How AO's project/organization owner identity maps to `ownerId`, and how
  stable `sourceId` values map to task classes or approved configuration files.
- The exact acceptance IDs and text and the supported/excluded input scope for
  each task class.
- Which protected invariants and project rules apply, and the exact trusted
  evidence producer IDs, kinds, and receipt expectations.
- The allowed repair paths, file/line bounds, required verification, deferral
  predicates, containment, expiry events, accountable roles, attention rules,
  and per-PR allowances.
- How an owner approves policy changes, rotates the capability, revokes a
  source, and chooses any future strict-review enrollment or rollout.

These choices are deliberately left to the owner. Registering a policy is not
approval to deploy, enroll live reviews, change defaults, or alter the current
review scheduler.
