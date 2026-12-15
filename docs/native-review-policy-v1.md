# Native review policy and finding contract v1

This is the contract for typed native-review assessments.
The Go types and structural validator live in
[`backend/internal/reviewcontract/v1.go`](../backend/internal/reviewcontract/v1.go).
Daemon-owned policy registration and immutable policy/run snapshots are now
provided separately by [owner review policy authority](owner-review-policy-authority.md).
Issue #227 wires full-only admission into the automatic launcher and assessment
qualification into the existing submit and ledger commit paths. Production
daemon wiring leaves the server-controlled selector unset, so this integration
does not enroll work or change default automatic reviews.

The contract preserves the current single and batched review-submit shape. It
adds a versioned `assessment` alongside a single result or on each batch item;
the live endpoint validates and stores it against server-issued run authority.
The field is present in OpenAPI and the generated frontend client. The daemon
qualifies strict packets and sends them through the existing atomic full-review
reducer and verdict commit.

The reference envelope preserves the current optional `event`, `body`,
`githubReviewId`, and `comments` fields on single submissions and batch items.
Each inline comment retains its `path`, `line`, `side`, and `body` fields, so
strict decoding accepts the existing envelope while still rejecting unknown
keys. In a batch, these single-result fields belong on each `reviews` item;
nonempty top-level single-result values are rejected so data cannot be silently
ignored.

## Policy ownership and identity

An effective policy is resolved from owner-controlled configuration or a
protected owner ref outside the proposed PR. A policy copied into the PR cannot
select or replace the policy for that PR. The run record must retain the
effective owner, revision, source identity, policy digest, exact acceptance
snapshot and digest, target head, plan digest, selected mode, and required
coverage units.

The version 1 `Policy` schema in Go records:

- The owner identity, owner revision, trusted source kind and source ID, and
  task class.
- A selection from the closed rule registry below.
- Mandatory acceptance clause IDs, exact text, and a SHA-256 digest of each
  clause's exact UTF-8 text.
- Supported inputs, explicit exclusions, protected invariants, and
  owner-enumerated mandatory project rules.
- Allowed evidence producers, bounded local repair boundaries, deferral
  predicates with containment and expiry, and owner-attention rules with an
  accountable role.
- Optional per-PR allowances. An unset allowance has no protocol default.

The policy digest is `sha256:` plus the SHA-256 of the compact JSON encoding of
the typed `Policy` value. Struct field order is fixed, slice order is
significant, and map fields are not part of the schema. Acceptance snapshot
digests use the compact JSON encoding of the ordered clause list. Clients echo
these server-issued digests; they do not select or recalculate trusted policy.

`RunAuthority` is server-owned state prepared before launch. It carries the
strict or legacy mode, exact run ID and target commit, effective policy,
acceptance clauses, plan digest, coverage units, and prior finding IDs. Mode
is intentionally absent from submitted JSON. The validator compares an
assessment with that authority; it never lets a reviewer choose strictness.

## Stable rule IDs

| Rule ID | Intended scope |
| --- | --- |
| `acceptance_violation` | An owner-pinned mandatory acceptance clause is not met. |
| `correctness` | Supported behavior violates its expected contract. |
| `regression` | A comparable prior and current witness show a behavioral regression. |
| `security_data_integrity` | Security, authorization, or durable data integrity invariants. |
| `api_architecture_contract` | Public API, package-boundary, or architecture contracts. |
| `essential_test_coverage` | A required behavior lacks essential verification coverage. |
| `mandatory_project_rule` | An owner-enumerated mandatory project rule. |

Reviewers cannot add rule IDs. `mandatory_project_rule` findings must use the
mandatory project rule obligation and name a matching owner policy entry.
Every `mandatoryRules` entry must include `mandatory_project_rule` in its
`ruleIds` mapping.
Acceptance findings must name a clause from the pinned acceptance snapshot.
This makes the IDs stable categories, while the effective owner policy defines
which entries apply to a task.

## Assessment and evidence shape

An `Assessment` carries version, run ID, exact target SHA, policy pin,
acceptance clause snapshot and digest, plan digest, completion, consistency,
coverage units, prior findings, evidence references, findings, and explicit
uncertainty. The expected contract is:

```json
{
  "version": 1,
  "runId": "run-42",
  "targetSha": "<full target commit object id>",
  "policy": {
    "ownerId": "project-owner",
    "revision": "review-v1.2",
    "sourceKind": "owner_config",
    "sourceId": "project-settings/review-policy",
    "digest": "sha256:<64 lowercase hex digits>"
  },
  "acceptance": [
    {
      "id": "AC-1",
      "text": "The invalid state is rejected.",
      "textSha256": "sha256:<hash of this exact UTF-8 text>"
    }
  ],
  "acceptanceDigest": "sha256:<hash of the ordered clause list>",
  "planDigest": "sha256:<server-issued plan digest>",
  "completion": "complete",
  "consistency": "checked",
  "coverage": [
    {"id": "acceptance:AC-1", "status": "checked", "evidenceIds": ["entry"]}
  ],
  "evidence": [
    {
      "id": "entry",
      "kind": "pinned_source_span",
      "role": "entry",
      "headSha": "<full target commit object id>",
      "path": "backend/internal/example.go",
      "blobSha": "<full blob object id>",
      "startLine": 12,
      "endLine": 14,
      "contentSha256": "sha256:<hash of the exact span bytes>"
    }
  ],
  "prior": [],
  "findings": [],
  "uncertainty": []
}
```

Placeholders above are explanatory. A submitted blocker needs a complete finding
and evidence set. The validator checks full Git object IDs, SHA-256 formats,
repository-relative paths, line ranges, declared references, policy-approved
producer IDs, and equality to the pinned run context. Resolving or reopening a
prior blocker or hold requires current target evidence. Reclassifying either a
prior blocker or hold as advisory is rejected; an unresolved hold must remain
represented until evidence supports a current-target transition.

Semantic claims and mechanical references are separate types. The reviewer
judges applicability, reach, impact, expected behavior, actual behavior,
considered guards, why deferral fails, and whether the proposed repair is
sufficient. Evidence references identify pinned entry, branch, output, fixture,
guard, impact, repair spans or a trusted producer receipt. A blocker must cite
target-head source spans for its entry, branch, and output; a receipt cannot
substitute for those locations. A valid hash or source span establishes the
referenced bytes, not the truth of the semantic claim.

For a current-tree static witness, blocker spans are pinned to the exact target
head and cover entry, branch, and output. Automatic bounded-local repair must
name a repair boundary enumerated by owner policy and include concrete files
and an estimated changed-line count. Every proposed file must match an owner
allow pattern, avoid forbidden patterns, fit the configured file and line
limits, and have a target-head repair span. Patterns use repository-relative
`path.Match` syntax. A blocking regression claim must include baseline and
target spans and a paired comparison with the same input, oracle, fixture, and
environment digests. A `paired_static` comparison uses those pinned spans and
digests without a producer receipt. A `trusted_observation_pair` also binds to
a policy-approved producer receipt over that exact comparison. `bounded_local`
repair applies to first-pass findings in ordinary submissions. Only full
evaluation can extend it to verified prior obligations or paired regressions
against a covered ledger baseline. `late_bounded_local` requires a
late-discovery, demonstrated-repeat, or unknown origin and the configured
finding-ID allowance. Origin truth remains server-owned and is not inferred by
this validator. A regression may omit the
comparison only when it is held with `incomparable` evidence strength and an
uncertainty reason. Advisory or other held regression claims without paired
comparison evidence are invalid. Missing or
incomparable evidence cannot be promoted to a blocker with repair authority by
a severity label.

## Independent finding decisions

Each finding records these decisions separately:

| Field | Values | Meaning |
| --- | --- | --- |
| `disposition` | `blocking`, `advisory`, `hold` | Whether approval is blocked, no rework is requested, or evidence/authority remains unresolved. |
| `repairAuthorization` | `none`, `bounded_local`, `late_bounded_local` | A proposed repair class that must match an owner-enumerated boundary and configured allowance. |
| `ownerAttention` | `none`, `grouped`, `urgent` | A proposed attention level that must match an owner policy attention rule. |
| `consequence` | `S0`–`S4` | Descriptive consequence only. It does not grant repair, escalation, or approval authority. |
| `obligation` | acceptance, protected invariant, mandatory project rule, ordinary contract, optional goal, disputed | The kind of requirement the claim concerns. |
| `reachability` | supported, validation boundary, proven excluded, unknown | Whether the input and path are supported and reachable. |
| `evidenceStrength` | unsupported, anchored incomplete, current static witness, paired static/trusted, trusted observation, incomparable | Strength of a particular claim, not a global score. |
| `urgency` | none, before acceptance, before named event, active exposure | When the claim requires attention. |
| `deferrability` | forbidden, allowed by policy, unresolved | Whether an exact owner exception can defer the obligation. |

S0–S4 never maps to P0–P4, repair budget, or owner paging. A small mandatory
acceptance breach can be `blocking` with `consequence: "S4"`. An advisory must
have `repairAuthorization: "none"`; advisory findings never ask the worker to
rework code. Findings for a mandatory acceptance clause, protected invariant,
or mandatory project rule cannot be advisory. Use `blocking` when evidence
establishes the violation, or `hold` while evidence or authority remains
uncertain. A hold records uncertainty and cannot be silently treated as a
completed clean review.

For a blocker, `claim` requires a concrete trigger and preconditions, expected
behavior and oracle, actual behavior, impact and affected scope, considered
guards, why deferral fails, an actionable repair boundary, and a verification
condition. These are semantic judgments supplied by the reviewer. The
structural validator checks presence and references only.

An allowed new-finding deferral must provide `deferralPolicyId`,
`deferralPredicate`, `containment`, `deferralExpiry`, and `accountableRole`,
matching the owner policy terms exactly. It also requires
`claim.deferralApplicability`, a reviewer judgment explaining why the finding
meets that predicate. The validator compares the policy terms exactly but does
not decide whether the applicability claim is true. Owner-attention proposals
must cite an owner-attention policy entry with required evidence and
accountable role. A consequence label alone cannot create an attention rule.

The v1 reference validator counts `late_bounded_local` finding IDs within one
assessment against `LateRepairFindingIDs`; it rejects an assessment over that
limit. This is an assessment-level check and does not claim to enforce a
cumulative PR-wide ID budget across multiple assessments.

The full-review reducer also checks cumulative per-PR usage. A late exception
requires positive `LateRepairPackets` and `LateRepairFindingIDs`. The optional
`PacketObligations` caps all independent repairs in a packet. Overflow holds the
whole assessment. `InitialPackets` and `InitialFindings` limit first-pass work
when set. `PacketSize` bounds compact assessment bytes in recorded replay.
Any future transport must also bound the original request before decoding.

The allowance values `one late packet`, `three finding IDs`, and `three packet
obligations` are candidate shadow settings from the design basis only. They
are not approved defaults or protocol invariants. Unset late limits grant no late repair authority.

## Completion and compatibility

Completion is separate from findings and provider verdicts:

- `complete` means every required coverage unit was checked against the pinned
  plan. A completed assessment can still contain blockers, advisories, or a
  hold.
- `incomplete` means required review work remains.
- `failed` means the assessment process failed.
- `unverifiable` means identity, evidence, or comparison could not be trusted.

An `approved` submission requires a `complete` assessment and cannot contain a
current `blocking` or `hold` finding. A server-issued prior blocker or hold in
`retained` or `reopened` state, or any prior in `held` state, also prevents
approval. Owner-authorized deferral continues to use the pinned deferral policy.
In server-selected legacy mode, the existing result without an assessment
remains valid. `changes_requested` may accompany incomplete assessments and
blocking findings.

Coverage units explicitly record `checked`, `gap`, or `unknown`; gaps and
unknowns carry a reason. Prior finding IDs are server-issued and every open or
held prior ID must remain represented. Absence is not resolution. A deferred
prior finding must carry the server-known rule ID and match an owner-approved
deferral policy's ID, predicate, containment, expiry, and accountable role; it
also requires an applicability reason and evidence pinned to the current target
head, regardless of the prior finding's disposition.

Legacy mode permits a legacy result without an assessment. Strict mode is
selected by the server before launch and requires the versioned assessment; a
missing assessment, unknown schema, mismatched run/head/policy/plan, or
unsupported client must remain incomplete or unverifiable. Submitted JSON
cannot switch strict to legacy. Before a strict rollout, the server must
negotiate the assessment capability and persist the mode with the run. Existing
external human review feedback continues through its own provider identity and
human authority; it is not rewritten as a native automated assessment.

## Validation boundary and activation gap

`backend/internal/reviewcontract` is a reference validator. It checks typed
enums, supported rule membership, required fields, policy/hash identity,
server-issued prior IDs, exact-head references, receipt identity, and owner
policy membership. It does not decide whether a rule semantically applies,
whether a guard is sufficient, whether harm is material, whether a repair is
correct, or what the AO verdict should be. Those remain reviewer judgments.

### Full-input admission and shadow replay (#180)

`reviewledger.FullPlanDigest` binds the immutable evidence, strict run authority,
coverage and expected ledger revision. Only an internal automatic run carrying
that digest can use this path. The stored envelope intentionally lacks the
top-level fields a legacy evidence reader requires. Automatic admission refuses
a return to legacy after strict enrollment and pauses for an active hold.

`reviewledger.EvaluateFull` takes the pre-decision ledger, recorded input and
remaining round and allowance counts. It has no runtime, notification, model,
storage or provider dependencies. Replay requires the **original** assessment
before ID assignment. The decision basis retains that assessment, its authority,
the trusted witness qualifications and usage. The assessment digest checks
identity only. The server supplying the record must independently establish
span contents, comparison provenance, common witnesses, combined harms,
scope, materiality, containment and expiry. Reviewer JSON cannot supply these
qualifications. Replay does not establish the accuracy of semantic judgments.

`CommitReviewFindingAssessment` reloads the persisted run and ledger, checks
ownership, head and the active #57 reservation, and runs that same reducer.
An unresolved decision persists a non-verdict hold and preserves trusted
coverage. Where there are outstanding IDs it records one grouped request
with the attention level. No owner notification is dispatched by this slice.
An accepted verdict, debit, pending native request and eligible allowance
reservations commit together. A final changes request has no handoff.
Recovery checks the ledger revision and packet fingerprint. Only the admitted
projection goes through the existing Chat or terminal guard. GitHub receives
a summary with advisories and no inline threads, since a pinned source span
alone does not establish a valid diff anchor.

The launcher has a server-controlled full-only selector and the daemon wires
the trusted owner policy provider, but production leaves the selector unset.
There is no live enrollment setting or rollout. The trusted receipt provider
is not yet wired; selected assessments without verifiable receipts hold
without a verdict or debit. Before enabling a cohort, provide authenticated
receipt resolution, explicit hold adjudication, and the authorized attention
surface. #181 owner rollout approval remains required. Preserve the ledger and
pending receipts during rollback. An older binary cannot safely take over
strict work. Human approval and merge remain independent.

Issue #227 qualifies the existing ordered-effect recovery boundary against
#180 and #204 safety requirements without pulling the full V2 DAG in. The
existing SQLite transaction atomically records the finding ledger, verdict,
automatic round debit, and pending effect authority. Existing durable
publication and handoff reconciliation rechecks target head and ownership;
restart/retry tests cover failed publication, a crash with pending effects,
duplicate delivery, target changes, manual takeover, and final-round handoff
suppression. This is scoped qualification of the current recovery path, not a
claim that the full #204 DAG or every future recovery permutation is complete.

Legacy automatic verdicts record typed shadow missingness in the same
transaction as existing verdict/round accounting when no full plan was
server-selected. This is diagnostic only and adds no provider writes, worker
sends, notification, dispatch, model call, verdict, or allowance debit. Strict
submissions go through the existing verdict writer; there is no parallel
verdict path. Existing dispatch, routing, human feedback, #57 cap, and manual
merge behavior are preserved. Strict mode must not fall back to legacy when
capability, owner authority, evidence, or receipts are missing.

Conformance tests cover unknown and missing rule IDs, missing blocker evidence,
invalid classification, stale policy/acceptance/plan/run identities,
malicious PR policy source, advisory-only and mixed findings, incomplete and
unverifiable assessments, independent consequence/attention labels, small
mandatory breaches, reachability and deferral uncertainty, unsupported and
incomparable and paired static/trusted regression evidence, repair-origin and
repair-class combinations, exact owner deferral terms and reviewer applicability,
prior blocker/hold transitions with target-head evidence, owner-authorized prior
deferrals, late-repair finding-ID limits, strict-mode downgrade attempts, and
single/batch JSON round trips.
