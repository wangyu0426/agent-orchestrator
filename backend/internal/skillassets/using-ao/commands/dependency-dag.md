# Dependency DAG manifests (`ao-dag/v1`)

Read this before planning, authoring or editing issues for a project that has
dependency roots, and before touching any dependency-root configuration. You do
not need AO's source code or its PR history: this page is the contract.

## The rule

A configured **root issue** carries one YAML manifest in its body. That
manifest is AO's **only** scheduling graph: the root is the pipeline
definition, child issues are task definitions, GitHub issue/PR evidence supplies
completion facts, and AO releases work deterministically from it.

After cutover to manifests, **GitHub native sub-issues, native "blocked by"
links and issue prose (`Depends on #N`, task lists, "after X") are NOT
scheduling inputs.** They may stay in GitHub for humans, but they have no effect
on what AO releases. Do not rely on them to express or change an order. There is
no fallback: a root without a valid manifest releases nothing.

## Canonical example (copy exactly)

The delimiter lines and the single fenced `yaml` block are required verbatim.
The block goes anywhere in the root body; the rest of the body is free-form
prose that AO ignores.

````markdown
Free-form pipeline description for humans (ignored by AO).

<!-- ao-dag:begin -->
```yaml
schema: ao-dag/v1
nodes:
  101: []
  102: [101]
  103: [101, 102]
external: [90]
```
<!-- ao-dag:end -->
````

Meaning, for root issue `#100` in this example:

- `nodes` maps each **member** (a task issue AO may release for this root) to the
  issues that must be complete first. `101` has no prerequisites; `102` needs
  `101`; `103` needs `101` and `102`.
- `external` lists same-repository issues that are **prerequisites only**, such
  as `90`. A node may list an external as a prerequisite (e.g. `103: [101, 90]`)
  only if the external is declared. Externals are completion evidence: AO never
  assigns, releases or schedules them.
- Issue numbers are bare same-repository numbers (`101`, not `#101` or
  `owner/repo#101`). Each list is sorted and unique.

## Rules and bounds (the parser rejects anything else)

- Exactly one manifest block; marker lines inside other code fences are prose.
  `schema` must be `ao-dag/v1`. No unknown fields, anchors, tags or nesting.
- Member ids unique; a dependency must be a member or a declared external; no
  self-dependency; no cycles (also across roots); the root itself is neither a
  member nor a dependency.
- Limits: 500 nodes, 5,000 edges, 100 externals, 48 KiB for the block; a root's
  observed closure (its members plus everything reachable through other roots'
  manifests) is at most 500 issues, and a project at most 1,000 observed issues
  and 20 roots.
- Membership is **flat** and a member belongs to **exactly one** root. A
  prerequisite listed by more than one root is `ERROR` for it and every
  dependent. A prerequisite owned by exactly one other root uses that root's
  edges; one owned by no root is evidence-only with no edges.
- The root body is untrusted text; only the delimited block is read.

## Who may change what (authorization)

- Only roots the **owner** has configured on the project (`dependencyRoots`,
  each with a release assignee) are scheduled. A manifest in any other issue does
  nothing. Do not add or change dependency roots or project config yourself.
- Five writes are **owner-only**: registering a root, removing a root, approving
  a manifest revision, applying a plan and recovering an operation. They need
  the owner's operator token and go through the operator gateway. The CLI
  refuses them in an agent session and the daemon's ordinary routes answer
  `403 OWNER_ROUTE_REQUIRED`. Do not look for a way around this or ask for the
  token. You can read the graph, read an operation, and run `preview` and the
  read-only form of `approve-manifest`; hand the result to the owner.
- Ordinary project config writes cannot remove a registered root or change its
  approved revision, whatever `dependencyRoots` they send.
- Do not edit a configured root's body or manifest, create or assign tasks that
  change what AO will release, without the owner's explicit approval. Propose the
  exact manifest diff to the owner instead.
- **A valid manifest is not authority.** Anyone with write access can edit a
  root body, so AO runs a root only while the manifest in its body hashes to the
  **owner-approved revision** (`approvedManifestHash`). An edit that adds a
  member, removes a prerequisite or changes anything else makes the root
  *unapproved*: it releases nothing until the owner reviews the exact manifest
  and approves the new hash with `ao project dependency-graph approve-manifest`.
  Never run that approval yourself; it is the owner's decision, and it records
  AO configuration only (it never writes GitHub).
- AO itself never writes a root issue body.

## Initial publication workflow (new pipelines)

1. Write a plan file (root plus new child issues, `parentKey` = the root for
   every task, `prerequisiteKeys` for edges) and run
   `ao project dependency-graph preview <project> --plan-file plan.json`. It
   validates and writes nothing; it returns a plan hash, approval token,
   idempotency key and a manifest summary (members, edges, root body hash).
2. Hand the plan file and the preview output to the owner, who reviews that
   exact preview.
3. The owner runs `ao project dependency-graph apply <project> --plan-file plan.json
   --approved-identity <login> --approved-plan-hash <hash> --approval-token
   <token> --idempotency-key <key>` with the values preview returned. AO creates the child issues **unassigned** and
   returns `state: "applying"` with a `manifestBlock`.
4. The owner adds that exact block to the root issue body (prose
   preserved) and retries apply with the same idempotency key. AO verifies the
   body carries exactly the approved manifest, then registers the root. A
   different manifest in the body is `needs_repair`.

Preview/Apply supports only a root that has **no manifest yet**. It rejects a
root that already has one, nested plans, a root used as its own prerequisite,
and external prerequisites.

## Appending or changing a published manifest

Appending nodes to, or otherwise revising, a published manifest has **no
Preview/Apply workflow yet** (tracked in #173). Do not hand-edit a configured
root's manifest to add or reorder work on your own, and do not recreate the root
to get around it. Ask the owner. If they approve a manual edit, it is a normal
root-body edit that must satisfy every rule above, followed by the owner's
revision approval; **until the new revision is approved the root schedules
nothing**:

```
ao project dependency-graph approve-manifest <project> --root <N>          # read-only preview: hash, approved hash, token, the manifest
ao project dependency-graph approve-manifest <project> --root <N> \
  --manifest-hash <hash> --previous-hash <approved hash, empty the first time> \
  --approved-identity <login> --approval-token <token>                     # owner only
```

The approval fails if the body changed since the preview, if the approved
revision changed since the preview, or if the token is for a different
transition (stale approvals are rejected). Submitting it needs
`AO_OPERATOR_TOKEN` in the owner's shell. A plan published through
preview/apply pins its own approved revision.

## Check state and validate

- `ao project dependency-graph <project>` shows each root's manifest revision
  (`manifestHash`) and the scheduler's per-root `manifests` (nodes, edges, safe
  parse error); `--json` for machine output.
- `ao status` and `ao doctor` report scheduler health; `manifest_invalid` names
  the root and the error (an unapproved revision shows the observed hash next
  to the approved one), and healthy roots keep working.
- `ao project dependency-graph preview ...` validates a plan; it is the only
  agent-side validation command. Do not copy a manifest from anywhere else
  without running it through preview or asking the owner to confirm it.
- Migrating existing native sub-issue/blocked-by graphs to manifests is an
  **owner-run** cutover using AO's read-only `ao-dag-migrate` audit and the
  cutover runbook in the AO repository; agents do not run or approve it. The
  audit judges release eligibility with the scheduler's own classifier and
  distinguishes a pre-publication preview from a verified cutover.

## Fail-closed behavior

- A root with a missing, duplicate, malformed, cyclic or foreign-reference
  manifest, **or one that is not the owner-approved revision**, releases nothing
  and is reported `manifest_invalid`; only that root is affected. Unauthorized
  edits (an added member, a removed prerequisite) therefore never expand what
  AO dispatches, during observation, release or ordinary intake.
- While any configured root is invalid, no new graph snapshot is published and
  ordinary intake refuses that root's members (listed in its body or in the last
  complete snapshot of its approved revision). Other issues are admitted. If no
  snapshot records the approved revision, every issue no valid root owns is
  refused, because membership cannot be proven.
- While a root is unapproved or invalid, another root's prerequisite that no
  approved manifest owns is held (`ERROR`, "prerequisite ownership cannot be
  verified") rather than treated as a free external, so an unauthorized edit
  cannot unblock a dependent root. Roots without such prerequisites keep going.
- A member under two roots, or a prerequisite owned by two roots, is `ERROR`.
- Every release re-reads all root bodies fresh and revalidates the candidate;
  a root edited mid-release is not released against the stale graph.
- AO never assigns an external prerequisite, never merges PRs, and never deletes
  native GitHub relationships.
