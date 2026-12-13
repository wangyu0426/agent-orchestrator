# Who can send a review back to the worker?

Owner decision paper for [#216](https://github.com/wangyu0426/agent-orchestrator/issues/216) · 13 December 2026 · design only. [#177](https://github.com/wangyu0426/agent-orchestrator/issues/177) remains the delivery root. No release, registration, live configuration or acceptance is implied.

**Recommendation. Separate blocking approval, authorizing worker effort and interrupting the owner.** Keep the first full review. Test one bounded automatic repair packet for late, clearly evidenced violations of pre-authorized requirements. Group unresolved decisions and reserve immediate owner attention for credible, uncontained harm. Severity labels grant no authority.

**Do not enable this on the strength of #721.** Under the trial assumptions the extra repair packet moves the first owner decision from R2 to R3. It does not remove it. Start in shadow, qualify full-review admission before reducing context and prefer batching alone where extra work fails to improve safe completion.

[Policy](#decide-materiality-before-spending-a-round) · [Case decisions](#case-decisions-under-a-hypothetical-owner-profile) · [Paired replay](#paired-disposition-replay) · [Rollout gates](#shadow-evaluation-and-release-gates)

## Evidence from the fork

Audited [main at 81220d4](https://github.com/wangyu0426/agent-orchestrator/tree/81220d43025cf263b9188d2121a4a3f2d1b91df3) and GitHub records, without inspecting running hosts. This describes code paths, not which settings, binary or harness ran for PoR.

| Boundary | Shipped behavior and remaining gap |
| --- | --- |
| Admission and next head | [Coordinator](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/autoreview/coordinator.go#L244-L330) considers plan state, exhaustion, failure backoff and quota-managed cross-harness dedup. [Engine](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/review/review.go#L471-L584) filters PRs and reserves automatic runs. A changes request on the same SHA is not a fresh automatic assignment. A later observed head re-enters eligibility through this path. [Manual second opinions](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/review/review.go#L1526-L1552) are distinct. |
| Evidence | [Launch and queue](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/review/review.go#L1481-L1524) pass worker workspace, run, URL and target SHA, with nil previous runs here. [Prompt](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/review/prompt.go#L27-L85) asks for the checkout against the base branch, static review and inline changes. A busy worker could alter evidence without moving the remote target. No reproduced race claimed. Neither conversation reuse nor a SHA in a prompt establishes coverage. |
| Submission | [CLI](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/cli/review.go#L374-L402) → [single/batched controller](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/httpd/controllers/reviews.go#L453-L501) → [service](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/service/review/review.go#L961-L1078). Per-run lock, worker/run membership, verdict enum, nonempty changes body and native inline shape/event consistency. COMMENT can carry either verdict. No checked task rule, prior disposition or causal proof. Legacy can supply an unverified provider ID after posting separately. Checking only the new CLI would leave alternate paths. |
| Native authority | [Configuration](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/daemon/github_auth_wiring.go#L104-L135) wires the daemon submitter. [Native submit](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/service/review/native.go#L52-L157) checks fingerprint/replay, session and PR, validates remote target and freezes request and actors. [Store](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/storage/sqlite/store/review_store.go#L703-L741) commits verdict and pending effects with [round accounting](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/storage/sqlite/store/auto_review_round_budget.go#L306-L378). This authenticates identity and request consistency, not semantic authority for the chosen verdict. |
| Effects | **Handoff is attempted first.** [Reconciliation](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/service/review/native.go#L185-L362) rechecks target, budget and injection. It sends sanitized body **plus all comments** for changes requested. Optional summary text can therefore become work. [Quota guard](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/daemon/lifecycle_wiring.go#L484-L511) and [delivery](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/session_manager/review_handoff.go#L14-L71) check worker state, controller and input. Chat uses a run ID, terminal reserves before writing. [GitHub publication](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/service/githubreview/submitter.go#L283-L438) verifies target, reconciles marker and actor, posts and checks receipt. Publication can degrade or block independently. [Recovery](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/daemon/native_review_recovery.go#L12-L44) resumes effects without another review. |
| Observation | [SCM reactions](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/lifecycle/reactions.go#L214-L317) can separately nudge on unresolved inline, formal changes and structured decisions. [Native suppression](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/lifecycle/reactions.go#L1471-L1519) already correlates REST IDs, GraphQL summaries, URLs and actor/head/run markers. Test the partial observation window when a comment arrives before either receipt or matching summary. This is a risk to test, not an observed duplicate. External human decisions, CI and conflict reactions have independent authority. |

[#57](https://github.com/wangyu0426/agent-orchestrator/issues/57) is closed and [implemented](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/docs/automatic-review-round-budgets.md). [Reservation](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/storage/sqlite/store/auto_review_round_budget.go#L67-L161) and unique per-PR verdict accounting survive head/session changes. Default three including first, overridden by daemon then project then audited owner PR setting. Failed/interrupted, stale before acceptance, manual and delivery retries do not add automatic verdicts. A final changes request pauses **before** rework, a final approval retains CI and human gates. No inference about PoR's effective cap from review count.

## PoR replay evidence

[Task #698](https://github.com/wangyu0426/path-of-reasoning/issues/698) requires editable deterministic assembly, attribution, semantic checks where possible and malformed-input coverage. Those requirements make the later reports plausible correctness concerns. Separate art improvements were out of scope.

Snapshot through [H5](https://github.com/wangyu0426/path-of-reasoning/commit/fef1a56d98632544d23313b6a64e2fc83a112c76), base and H0 parent [a3067ed3](https://github.com/wangyu0426/path-of-reasoning/commit/a3067ed36da1a94640d8b594e06033e7e0708cb7). Read the PR, formal submissions, inline parent review IDs and original thread anchors. Inspected the six Git objects, their parent edges, source branches and added test assertions. Reproduce with `git log --reverse --format='%H %P %ct' a3067ed3..fef1a56`, `git show <sha>:web/survivor-assets/src/monster-factory/<path>` and `git diff <head> <repair> -- web/survivor-assets` in PoR. No PoR code executed. Times below are Sydney AEDT on 13 December. Commit times are committer clocks, not push or delivery timestamps.

| Submitted | Candidate reviewed commit | Formal changes request | Next commit and evidence |
| --- | --- | --- | --- |
| 19:39:55 | [b45c2fe0](https://github.com/wangyu0426/path-of-reasoning/commit/b45c2fe0d588c6642a1bec4194c56f9fd7c90b3b) 19:30:14 | [R1](https://github.com/wangyu0426/path-of-reasoning/pull/721#pullrequestreview-6318850971) | [a618c325](https://github.com/wangyu0426/path-of-reasoning/commit/a618c325ebeabf1d7d1459b6964c99bb93b2e9cf) 19:41:27 adds boundary colors, invalid passes and bounds assertions |
| 19:58:17 | [a618c325](https://github.com/wangyu0426/path-of-reasoning/commit/a618c325ebeabf1d7d1459b6964c99bb93b2e9cf) | [R2](https://github.com/wangyu0426/path-of-reasoning/pull/721#pullrequestreview-6318922118) | [396d8e45](https://github.com/wangyu0426/path-of-reasoning/commit/396d8e4537c7fb4668db77250284035007a0d088) 19:59:57 adds rotated fan and attribution checks |
| 20:11:14 | [396d8e45](https://github.com/wangyu0426/path-of-reasoning/commit/396d8e4537c7fb4668db77250284035007a0d088) | [R3](https://github.com/wangyu0426/path-of-reasoning/pull/721#pullrequestreview-6318970220) | [1b2bb522](https://github.com/wangyu0426/path-of-reasoning/commit/1b2bb5225dc90859d89cc89df5fafa6b3eaa32f7) 20:13:13 checks part lists, sources and invalid tile |
| 20:23:25 | [1b2bb522](https://github.com/wangyu0426/path-of-reasoning/commit/1b2bb5225dc90859d89cc89df5fafa6b3eaa32f7) | [R4](https://github.com/wangyu0426/path-of-reasoning/pull/721#pullrequestreview-6319014839) | [45ed581e](https://github.com/wangyu0426/path-of-reasoning/commit/45ed581ea6af69523bf43d966089b742ed32d5d0) 20:24:35 removes explicit Sentinel layout in fixture and checks tile location and ambiguity |
| 20:36:54 | [45ed581e](https://github.com/wangyu0426/path-of-reasoning/commit/45ed581ea6af69523bf43d966089b742ed32d5d0) | [R5](https://github.com/wangyu0426/path-of-reasoning/pull/721#pullrequestreview-6319064504) | [fef1a56d](https://github.com/wangyu0426/path-of-reasoning/commit/fef1a56d98632544d23313b6a64e2fc83a112c76) 20:37:59 tests absent, recipe-only and empty parents. No approval inferred. |

Five distinct bot submissions with run markers, all static changes requests, eleven root comments, all eleven threads marked resolved at capture. The connector's thread head was H5 throughout. It did not expose original REST review commit IDs in the normalized reviews. R3–5 explicitly name the SHA. R1–2 associations are high-confidence reconstruction from chronology, original lines and matching child patches, not independently certified submission SHAs. Each original line matched the indicated object. The owner's ten AO iterations remain unjoined. Need run ID to review ID, attempts, trigger, target/base, budget decisions, harness/model, delivery and usage records to reconcile. No attribution to AGY or proof of review mode.

### Finding by finding

Links open original comments. Line numbers in the evidence column refer to [H0 source](https://github.com/wangyu0426/path-of-reasoning/tree/b45c2fe0d588c6642a1bec4194c56f9fd7c90b3b/web/survivor-assets/src/monster-factory). Compare the same witness on the immediately preceding reviewed tree and the reporting tree. **Late** means the failure path was already present before the latest repair, not that it predates the PR. Confidence concerns static attribution, not severity, exploitability or a passing repair.

| Round and original line | Classification | Witness before repair → next patch |
| --- | --- | --- |
| R1 [relief-fit:159](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903181314) | Initial, high | Boundary vertex x=n wraps row, y=n leaves buffer → clamp to last texel |
| R1 [relief-fit:33](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903181318) | Initial, high | Zero iterations or infinite smoothing at 33–70 → validate bounded integer counts |
| R1 [assemble:476](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903181322) | Initial, high | Cached bounds precede shared vertex trim at 457–476 → recompute after trim |
| R2 [assemble:372](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903246237) | Late, high | Valid quaternion at 115, profile mounts at 330–381 ignore it in H0 and H1 → rotate about anchor |
| R2 [foundry:497](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903246243) | Late, high | Replacement paint at 451–477, only original attribution at 497 → include replacement parent/digest |
| R2 [relief:519](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903246244) | Late, high | Both raw and normalized apply edits before original-only derivation at 515–525 and 560–570 → track override parents |
| R3 [assemble:504](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903288987) | Late, medium | Profile edits change mesh but 312, 458–464 and 506 omit effective IDs → include source edits. H2 adds attribution, so check new metadata interactions separately |
| R3 [assemble:441](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903288992) | Late, high | Report at 288 precedes direct pixel choice at 397. [H2 patch](https://github.com/wangyu0426/path-of-reasoning/compare/a618c325ebeabf1d7d1459b6964c99bb93b2e9cf...396d8e4537c7fb4668db77250284035007a0d088) touches that choice to add attribution but retains the bypass → check effective tile |
| R4 [assemble:267](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903328902) | Late, high | Raw Sentinel without options gets Hound fallback at 214–220 → infer by identity |
| R4 [foundry:467](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903328903) | Late, high | Accepted Late-Spring row split at first dash at 464–466 → match known pairs and reject collisions |
| R5 [provenance:146](https://github.com/wangyu0426/path-of-reasoning/pull/721#discussion_r4903373650) | Late, high | Foundry 396 filters absent parents. Provenance 111–113 maps empty to not-applicable → unknown plus sheet digest. Different witness from verified source plus replacement in R2 |

Working classification is 3 initial and 8 late, including one medium-confidence case. No demonstrated new regression, repeat or mere suggestion. Treating metadata as uncertain gives 7 high-confidence late out of 11. Common topic does not establish an unresolved ID. A changed-line gate admits the R3 bypass as if newly caused and can exclude the unchanged R5 defect. Neither result is defensible from overlap alone.

**Other traces.** Counted REST pulls/{number}/reviews, comments (root inline only) and commits with per_page=100, all below one page. [#92](https://github.com/wangyu0426/agent-orchestrator/pull/92) ends with 17 changes requests on 17 heads, 20 comments and 24 commits. [Stale upsert](https://github.com/wangyu0426/agent-orchestrator/pull/92#discussion_r4737652638) and [ancestor cycle](https://github.com/wangyu0426/agent-orchestrator/pull/92#discussion_r4737978682) are different invariants. [#105](https://github.com/wangyu0426/agent-orchestrator/issues/105) describes the earlier 16/19/23 snapshot and owner narrowing. [#98](https://github.com/wangyu0426/agent-orchestrator/issues/98)'s six observed rounds are not a final count. [#117](https://github.com/wangyu0426/agent-orchestrator/pull/117) has 21 commits, 10 reviews on 10 heads (7 changes, 3 approvals), 9 comments. [Approval](https://github.com/wangyu0426/agent-orchestrator/pull/117#pullrequestreview-6129650454) on 99c9968 precedes [launch ambiguity](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4753032658) on febc6801 and [routing](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4753268842) on b9fea99. Never carry an approval across heads. Neither sequence proves a false approval or automatic debit count. Both predate #57's December 7 clarification.

## Protocol choice

| Candidate | What it controls | Reason to adopt or reject |
| --- | --- | --- |
| Full diff every time plus “stay focused” and cap | Cost ceiling on verdicts, broad chance of discovery | Useful control arm. Under-discovery in R1 remains possible, prose still chooses work, cap alone cannot distinguish progress from churn. |
| Freeze the first set or admit only touched lines | Cheap deterministic membership | Misses changed behavior in an unchanged caller and late material defects. Reject even with a final clean summary. |
| Mandatory independent judge or full second pass | Another semantic opinion, potentially better recall | Correlated misses remain possible. Adds latency and usage and would require explicit authority for extra passes. Reserve independent review for operator decisions. |
| Full first pass, durable obligations, bounded impact follow-up and separate effect gate | Deterministic continuity and restricted delivery, explicit uncertainty | Recommended for shadow testing. Potential for more owner interruptions, imperfect impact selection, more protocol state. Evaluate the admission gate separately from context reduction. |

### What the daemon can know

* **Verify mechanically** canonical provider/repository identity, PR and ownership revision, object existence and ancestry, hashes and source span contents, evidence provenance, plan membership, completeness of required fields and referenced IDs, allowed transitions, receipts, idempotency, remaining authority. A recorded artifact can establish that a trusted job reported two outcomes for specified objects.
* **Assess semantically** rule applicability, materiality, aliasing of symptoms, test relevance, adequacy of impact closure, whether a repair works and why behavior changed. No hash, check box, line link or model vote proves these. A reviewer can miss a bug or disguise a request as text. Restrict effects and expose evidence for challenge. Never promise perfect recall or prevent independent human action.
* **Reserve for owners** effective rules, exception decisions and scope, budget overrides under existing authorization, rollout and merge. No new permission to create issues, change route, retry indefinitely, suppress external feedback or waive acceptance.

### Input and result on the existing review task and submit route

Proposed logical fields below. Version via negotiated server capability. Persist the required mode **before** launch, bound to the actual run. Never select strictness from submitted JSON. Missing capability on a strict run holds it. Default existing projects stay unchanged.

1. Freeze one plan per canonical repo/PR/run, including child repo and fork identities, task/attempt and controller generation where available, trigger, base ref and base OID, merge-base, target tree and OID, previous accepted coverage run and OID, ledger revision, policy/schema/planner versions, acceptance snapshot and their digests. Resolve policy from the trusted owner revision outside proposed changes. Retain content-addressed inputs, redacted and bounded. Revalidate trust if issue or rules change. PR edits cannot supply policy.
2. Provide immutable object reads or a separately mounted read-only tree per task with no worker workspace access, hooks, builds, write credentials or ambient fallback to live HEAD. Bind diff, blob handles and allowed evidence paths to the plan. Check child-repo mapping, symlinks and missing objects. A harness that cannot enforce isolation is unverified. A broker-issued run-scoped submission capability must bind the selected reviewer, worker, expiry and payload context. Verify at the service even for direct single/batch API calls. Keep loopback binding and existing role boundaries. A public run ID alone is insufficient. No App key or provider write to reviewer.
3. Full first review covers merge-base through target. Create required units for each acceptance clause, changed component, relevant public invariant and identified caller/test boundary. For #698 include both image paths, absent/verified/overridden parents, identity defaults and validation of emitted pixels. Capture unit → evidence refs, outcome (checked, gap, unknown), explanations and unresolved risks. AO checks enumeration and references. Reviewer judges adequacy. Don't use a touched-files percentage as clearance.
4. Incremental only after complete trusted coverage, identical repo/PR, base, merge-base and policy, ancestor baseline and intact history. Diff **last covered target** to current. Union all open/held IDs, relevant resolved IDs, changed symbols, direct callers and callees, contract consumers, related fixtures and cross-file invariants. Bound by pinned path/byte/unit limits. Record discovered edges and omissions. Reviewer can add impact evidence or demand widening. Ambiguous dispatch, generated/shared contracts, overflow, stale mapping, incomplete history, base drift, force push, policy change, operator rerun or second opinion require a full plan. Missing current objects block even full. Carry unresolved obligations across invalidation. Model switch with equivalent capability reloads durable state, otherwise full or hold.
5. Require explicit current-head consistency across required units and obligations before approval. Widen inside the same authorized run before terminal submission where possible, invalidating the narrower plan digest. Keep original baseline and exception history. A fallback does not turn late defects into first-pass findings. Without a trustworthy comparison after history loss, treat new material findings as uncertain. If unable to finish, use existing bounded recovery or hold. No hidden second verdict or automatic same-head bypass.

Example assessment fragment, with symbolic handles for server-recorded data. Wire validation requires exact typed references and bounded strings, arrays and nesting.

```json
{
  "version": 1, "run": "r2", "planDigest": "p2", "ledgerRevision": 1,
  "completion": "complete", "consistency": "checked",
  "units": [{"id":"caller","status":"checked","evidence":["target:caller"]}],
  "prior": [{"id":"F1","transition":"resolved","evidence":["target:guard"]}],
  "new": [{
    "key":"local1","rule":"acceptance","class":"material","unit":"caller",
    "expected":"missing parent yields unknown","actual":"caller emits verified",
    "impact":"unsupported rights claim","repair":"propagate unknown",
    "location":"target:caller","relation":"impacted",
    "witness":"empty-parent","baseline":"baseline:caller","target":"target:caller",
    "edge":"changed-helper-to-caller","comparison":"job-pair-7",
    "clause":"attribution-1","trigger":"no parent","reach":"supported",
    "path":["target:entry","target:caller"],"affected":"derived asset",
    "consequence":"S1","confidence":"high","impactEvidence":["job-pair-7"],
    "mitigation":"no downstream check","urgency":"before-acceptance",
    "cannotDefer":"protected attribution","repairBoundary":"local-fallback",
    "verify":"empty parent returns unknown"
  }]
}
```

Use closed enums and known policy rule IDs (acceptance, correctness, regression, security/integrity, API/architecture, essential tests, mandatory project rules). No reviewer verdict, provider event or arbitrary action text as authority. AO resolves each handle to pinned object/path/span or trusted receipt. Require prior ID and repair evidence for resolution, changed behavior and old resolution reference for reopening. Explicit incomplete/uncertain outcomes allowed. Reject unknown fields, rules, IDs, conflicting aliases or dispositions, missing evidence, omitted open IDs, stale revisions and mismatched plan **before effects**. Preserve questionable reports for triage. Never drop a malformed blocker and approve the rest.

### One finding history and admission decision

Extend review storage once under #179. Daemon issues opaque stable IDs in a canonical PR namespace, with immutable origin run/head, policy revision, rule, unit, evidence digest and local-key mapping. Append versioned events with actor, run, base/target, old/new state, reason, witness, resolution and recurrence count. Unique (run, local key) and (finding, revision), compare-and-swap the PR revision. Replay returns the same IDs. Keep policy lineage, never reset IDs on model switch, line moves or policy change. Require explicit mapping for obsoleted rules. No fuzzy auto-merge. Compaction preserves open/held records, prior resolutions, evidence pointers and dedupe tombstones. If they cannot be recovered, hold.

```text
new → open → retained open | resolved → reopened → retained open | resolved
new → advisory (visible only) | deferred with exception → recheck at expiry or scope change
new or disputed transition → held → existing evidence check or owner disposition
held → confirmed open | rejected with reason | verified resolved
```

Reopened counts as open. A reviewer proposes transitions. AO accepts a resolution only with a prior ID, current witness and linked target evidence meeting the pinned rule. If a required check is missing or evidence conflicts, retain the obligation and hold. A prior open finding cannot become advisory by omission, closed thread, worker assertion or policy edit. Rejection needs recorded authorized adjudication of invalidity or a pinned policy permitting a conclusive machine refutation. Never close a prior blocker on reviewer reclassification alone. No automatic risk acceptance. Bind owner action to finding revision, head, policy, scope and reason, invalidate stale actions, audit via existing owner controls or keep paused if unavailable. Disposition alone neither grants dispatch nor manufactures approval.

### Decide materiality before spending a round

**Proposed policy v1, shadow only.** A late discovery is a distinct witness first reported after a complete review that already had the failure path. Retained IDs and demonstrated recurrences have their own transitions. If history cannot establish when a defect appeared, classify origin as unknown. A defect is material to *this delivery* if it defeats a mandatory acceptance or safety invariant on a supported path, or its credible consequence exceeds the project's explicit tolerance before the next safe correction point. A material possibility with incomplete evidence is an unresolved risk. Separate the obligation to block from the ability to prescribe a safe fix.

Pin an owner-approved profile by project, task class, effective revision and digest at T1. Include acceptance IDs and exact text hashes, supported inputs and exclusions, protected invariants, consequence examples, permitted evidence producers and repair boundaries, deferral predicates and expiry events, and per-PR limits. An owner-approved mapping from task text to obligations is essential. Do not infer mandatory rules from reviewer wording. Snapshot decisions with the profile, reject untrusted PR edits and invalidate plans on changes. Missing or incompatible policy cannot grant deferral or automatic repair. Use existing authorization for changes. No retroactive reset of spent authority.

| Axis | Record separately | Decision use |
| --- | --- | --- |
| Consequence | S0 catastrophic widespread or irreversible loss, S1 serious integrity/authority breach or major outage, S2 supported operation fails or silently returns wrong results, S3 bounded reversible degradation, S4 improvement without demonstrated defect | Describe actual or credible conditional outcome and exposure separately. No numeric weighting or automatic priority threshold. |
| Obligation | Mandatory acceptance ID, protected invariant, ordinary contract, optional goal, or disputed | Mandatory beats small impact. An unfulfilled hard deadline by a fraction of a millisecond still blocks. |
| Reach | Supported entry and valid input, permitted malformed input at a validation boundary, excluded path with proof, or unknown | Distinguish a reachable failure from an imaginable one. A disabled-by-default supported path still counts. |
| Evidence | Unsupported assertion, anchored but incomplete path, concrete static witness, or reproducible trusted observation | Strength attaches to a specific claim. A failing test may show output but say nothing about customer harm. |
| Urgency | Harm already escaping containment, must fix before acceptance, or safe until a named event | Only the first needs immediate protective attention. A blocked PR often contains the harm. |
| Deferral | Forbidden, allowed by an exact standing exception, or unresolved | Require a safe workaround or containment, bounded residual harm, responsible role and review point. Unknown is never permission. |

Use S0–S4 as reporting vocabulary only. P0–P4 would conflate priority with consequence. S1 does not grant spend. S3 can block. A concrete defect outside a protected contract may remain visible as a follow-up if the owner already permits that exact risk. Independent branch, CI and human gates remain intact.

**Evidence required to admit work.** For each candidate attach the policy rule and clause or invariant, input and preconditions, supported entry → branch → output with pinned spans, expected behavior and oracle, actual behavior, affected population or fixture, observable harm and supporting artifact, proposed consequence and confidence, counterexample or mitigating guard considered, why deferral fails, and a repair boundary with verification condition. Include a comparison only when claiming change. The reviewer proposes. AO records the matched policy row, evidence handles, computed disposition and rejected alternatives. A self-assigned severity, duplicated reports, insistence or count adds no authority.

| AO can check | Still a judgment |
| --- | --- |
| Rule exists, task binding, allowed path and operation, span contents at SHA, fixture identity, required handles, producer identity, attested result and replay key | Rule applies to this case, conditions can coexist, no intervening guard, inputs representative, consequence, confidence and urgency |
| Authorized repair class, remaining allowance, deferral predicate over recorded facts, unchanged evidence, expiry and approval fences | Root cause, completeness of evidence, repair sufficiency, whether an exception is prudent |

**Static evidence can suffice.** A deterministic pass/fail pair is valuable for a regression claim. Use identical input, oracle, fixture and environment digests, pinned prior and current objects and trusted producer receipts. Reject flaky or incomparable pairs. Even a valid pair cannot prove why behavior changed. For a changed branch, a policy can instead allow a two-tree static trace with the same input and an explicit changed expression and impact edge. For a current mandatory violation, a prior pass is irrelevant. A single-tree witness such as accepted fractional time → truncating conversion → earlier stored instant can be sufficient. Require pinned entry, transformation, observation and a small worked example. Allow static-only automatic action solely for owner-enumerated local patterns with checkable anchors and bounded corrections. This accepts residual semantic error, which shadow evaluation must quantify. Cross-service races, uncertain authorization, undocumented behavior or disputed reach need existing trusted tests, analyzer receipts or adjudication. Never run untrusted code in the reviewer or buy another judge by default.

### Ordered admission and attention policy

Evaluate each finding against the table in order, then reduce the entire assessment. Keep evidence even on rejection. “Immediate” means in the next eligible existing handoff. No independent launch.

| Condition | Disposition | Owner attention |
| --- | --- | --- |
| Invalid, incomplete, stale, omitted prior ID or conflicting evidence | Reject or hold, no approval. Re-read available evidence within current bounds. Preserve prior obligations. | Use normal recovery. Batch persistent unresolved gaps, never issue a new request per retry. |
| Credible active exposure, irreversible harm in progress or containment uncertain for a serious protected risk | Hold, surface for immediate protective decision, no autonomous change to permissions or live systems | Urgent via existing authorized surface. A critical label alone cannot page. |
| Retained blocker or supported recurrence/regression, or first-pass material finding | Open or reopen only with policy-qualified evidence and permitted bounded repair. Require explicit verified resolution before clearance. | None when eligible. Otherwise batch and hold. |
| Newly found mandatory or protected violation, late or origin unknown, with qualified current witness and safe authorized repair | Keep approval blocked. Admit once in the limited late batch below. No claim the worker caused it. | None if eligible. Exhaustion or unsafe repair goes to batch. |
| Other material or plausibly protected unresolved risk, uncertain scope, disputed remedy | Hold for evidence or one grouped decision. No blanket downgrade. | Batch after bounded local resolution fails. |
| Demonstrably nonmaterial defect within an enumerated deferral | Record follow-up with reason, containment, accountable role and expiry. Visible in decision, no worker injection, no new issue. | None now. Recheck at expiry or scope/impact change. |
| Suggestion without a defect, or positively refuted claim | Advisory or rejected with evidence. No required inline or action. | None |

**Proposed conservative limits to test.** At most one automatic handoff containing newly discovered older or unknown-origin mandatory violations per canonical PR, at most three distinct such IDs in it. Also cap each automatic packet at three independent repair obligations in this trial, including initial work. On overflow hold the whole set rather than splitting it into more rounds. A standing rule can be stricter or disable late automation. Require a local reversible repair within authorized components, no scope, public contract, permission, migration or routing decision, and capacity under #57 for subsequent verification. A send is never a waiver. The defect stays blocking until checked. The policy cannot authorize extra rounds and does not bound actual tokens inside a worker turn. Existing quota, time and tool limits still apply.

Record late use as a unique admission event in the same #179 history at T2 with the run and packet digest, only if eligible for handoff. A pending intent reserves that use even after restart or failed delivery. Reconcile the same ID, never mint another. Final changes requests still debit #57 and pause without sending. When both limits apply, expose both reasons. No reset by relabeling, full fallback, head, model, policy or controller change. A claimed regression without qualifying two-tree evidence cannot bypass the late limit. Require a stable prior witness for recurrence. New aliases, conflicting mappings or an apparent collection of minor defects that jointly breaks a required outcome force reassessment of the combined witness. Do not elevate by vote or raw count.

**Attention is a separate effect.** First join existing trusted results and reopen the exact pinned spans inside the current run. A refuting guard or recorded fix may resolve the question under policy. Missing evidence is not refutation. No new model turn or polling loop. For a nonurgent residual hold, group by PR and shared decision, with IDs, affected invariant, strongest witness, options, recommended safe action and consequence of waiting. Persist one pending decision reference with revision and payload digest. Present it via existing status/report delivery at the normal checkpoint, without repeated nudges. Add later evidence to the same request. Only new independently supported imminent harm warrants an urgent escalation. Distinguish an owner decision request, actual interruption, time spent reading and time waiting. A decision must identify each covered ID and bind the current revision. Silence, timeout or stale acknowledgment leaves the fence in place.

A reviewer may report arbitrarily many concerns over time. Bounded transport must mark overflow incomplete and retain references, never truncate to a clean approval. Unsupported alarm text with no concrete defect is non-actionable when assessment is otherwise complete. A malformed blocker or plausible protected symptom lacking proof cannot be discarded this way. A reviewer can still cause a hold by withholding a valid assessment. Rate-limit duplicate notifications and stop on existing recovery exhaustion. No algorithm can simultaneously guarantee unattended completion and safety under arbitrary missing evidence.

| Alternative | Advantage | Cost or failure |
| --- | --- | --- |
| Original strict hold on each late material assessment | Simple authority boundary | R2 needs a decision even for clear, repairable attribution defects |
| Automatically return every reported S0–S2 | Low immediate adjudication | Rewards inflation, misses hard S3 violations, spends #57 on weak claims |
| Require trusted paired proof for every change, including old violations | Reproducible comparison where available | A genuinely old violation should fail on both trees. Missing instrumentation creates avoidable holds |
| Batch all exceptions, never allow late automation | Fewer notifications within one head | Still stops on the first ambiguous head. Future discoveries cannot be batched in advance |
| Recommended limited exception plus batching | Can close a clear obligation without owner work. Same scheduler and verdict cap | Static misjudgments can consume the single batch. Overflow and residual uncertainty can still stop delivery |

### Transaction and recovery

Follow the [V2 authority matrix and delivery rules](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/docs/execution-os-v2/design.md#target-authority-and-transaction-matrix). Use one local writer. The following are logical transitions, not a second queue.

```text
scheduler → reserve run + frozen plan + launch intent (T1)
          → isolated review → validate identity, evidence, coverage and prior IDs
          → stale/invalid/interrupted → no verdict, preserve obligations, bounded retry/hold
          → unresolved material ambiguity → persist hold, fence admission, grouped decision
          → valid → T2 compare current PR, policy, generation, reservation and ledger
                    append transitions + coverage + terminal verdict + one #57 debit
                    + existing publication/handoff intents atomically
          → ordered reconciliation → receipts or explicit pause
          → later observed head → original scheduler and budget
```

* **Hold dominates.** For a mixed assessment preserve supported blockers and exceptions together. No approval or automatic handoff while held. Commit nonterminal evidence and an admission fence atomically, settle reservation through existing non-verdict recovery. Never roll coverage forward on a hold. A hold is not a third authoritative verdict or free rerun. Do not silently clear it on restart or push. Only existing authorized actions can resume.
* **T2** derives changes requested iff any admitted open IDs remain, otherwise approval only with complete current consistency, valid unexpired deferrals and no unresolved risk. Persist deferral evidence and expiry in the same transaction. Revalidate on existing lifecycle events and before eligibility reads, without a timer service. A missing containment record or expired deferral blocks clearance. Persist canonical input fingerprint including plan, evidence and dispositions. Same run/digest returns receipt even after recovery, different digest conflicts. Concurrent winner invalidates stale ledger writers. Before commit re-fetch current facts and compare stored observation revision in transaction. Remote races remain possible. Supersede before commit without debit, after commit invalidate currency and cancel stale effects without refund. Never treat a prior approval as current after a change.
* **V2 integration.** [#198](https://github.com/wangyu0426/agent-orchestrator/issues/198) owns ordered effect machinery, [#204](https://github.com/wangyu0426/agent-orchestrator/issues/204) the existing review effects. Use native recovery rows as intents/receipts with one dispatcher. Stable key (PR, run, kind) plus immutable payload digest, sequence per PR/revision, current attempt and epoch fence outside key. No independent publisher, additional debit or use of CDC as acknowledgement. Reject old generation, buffer gaps and refresh authoritative state. Reconcile pending work on boot and periodically even without notifications. Preserve existing retry deadlines, quota, controller and broker checks. Quiesce in-flight writers before takeover.
* Preserve handoff-first behavior where eligible. Record delivery or explicit deferral before progressing publication, so a blocked worker cannot hide the review. Sequence a deferred delivery under the same logical key after revalidation. Block conflicting effects on ambiguous receipts. Exhaustion, disabled injection or a hold cannot be bypassed by publication. Final permitted changes verdict still records findings and publication intent but no automatic rework. No additional review for publication failure.
* **Render from decisions.** Generate provider event consistent with verdict and existing actor permissions. Keep any authorized COMMENT mapping explicit. Required inlines only for valid diff anchors. Show unchanged callers in the required summary with exact references. Separate advisory display. Worker receives only admitted IDs, rule, head, bounded quoted evidence and repair fields, never raw summary, arbitrary commands or advisory text. Text remains untrusted. Check admission again on dequeue, including pending interactions, reports, input guards, controller, quota, budget and current ownership.
* **Ambiguous effects.** Reconcile publication by full pagination, expected actor, PR, SHA, marker, payload and provider ID. Crash after POST binds matching receipt once. Timeout, partial list, authorization failure or ambiguous duplicate cannot justify blind repost. Retry only proven unsent eligible effects. Keep degraded/blocked state visible. A local verdict is no provider receipt. Preserve stable Chat ID, require durable acknowledgement and never resend uncertain PTY bytes. No stale delivery on later head.
* **Other entrances.** Correlate native origin before automatic reactions, including queued replay, replies, structured COMMENT and inline-only observations. Defer ambiguous native candidates pending reconciliation, preserve verified independent human feedback even on the same thread. Never trust a copied marker alone. Manual and independent reviews keep their permissions and history but cannot clear strict obligations or relabel automatic runs. No implicit legacy downgrade through single, batch, retry, provider switch or old client. Preserve CI, branch protection, manual merge, pending input and report delivery. No new review authority in the UI.

### Case decisions under a hypothetical owner profile

These are worked judgments for shadow scoring, **not historical permissions**. Use the original links and before/after witnesses above. Assume an offline asset project protects attribution, semantic checks, malformed-input behavior and accepted editable overrides under #698. Allow anchored static examples for local validation, geometry and attribution corrections with existing output contracts. Permit reversible cosmetic, diagnostic and optional-default defects only with documented workarounds, assigned to the asset maintainer for recheck before downstream use. If the workaround, boundary or exception cannot be established, hold. No defect here is merely style.

Each row gives a local recommendation conditional on the historical head being presented. Under a default three-verdict simulation, only R1 and R2 can send. R3 faces both the spent late allowance and #57. R4–5 are **off-policy observations**, shown with no replenishment. “Batch” means a blocking owner decision grouped with related findings, never a new round. No evidence here establishes ongoing external harm requiring an immediate owner alert.

| ID | Consequence and materiality | Evidence and residual uncertainty | Action and owner |
| --- | --- | --- | --- |
| a R1 edge color | S3, deferrable under cosmetic exception | Boundary sample wraps or reads black. Deterministic output can still have bad colors. No required pixel oracle shown. Exclude affected previews from final use. | Follow-up, no owner. Exact color fidelity requirement would block. |
| b R1 passes | S2, material validation | Exported numeric input permits zero or infinite iteration behavior. Static loop and divisor witness. Frequency unknown. | Immediate validation fix, no owner. Verify rejection and valid bounds. |
| c R1 bounds | S3, conditional diagnostic exception | Trim mutates shared vertices after caching. Assume no required per-part consumer and recompute from vertices before use. Consumer dependency would invalidate deferral. | Follow-up under that containment, no owner. Otherwise batch. |
| d R2 rotation | S2, material editable override | Accepted quaternion on a fan ignored by profile branch. A nonidentity rotation of an off-axis vertex distinguishes outcomes. Exact pivot needs confirmation against existing mount semantics. | One late packet with e/f, no owner if pivot fixed by contract. Disputed pivot holds packet. |
| e R2 Foundry | S1, protected attribution | Verified original plus unknown replacement can retain verified status. No evidence of external release. | Same packet, preserve unknown and digest, no owner. External exposure changes urgency. |
| f R2 Relief | S1, protected attribution | Raw and normalized inputs omit override parents. Both paths need checks. Repair boundary assumes existing attribution format suffices. | Same packet, no owner. Contract redesign would hold. |
| g R3 edit flags | S2, potentially material | Existing profile fixture changes vertices while flags omit edits. Whether flags are authoritative for source attribution is unclear. | Batch with h, owner decides scope if unresolved. Do not assume cosmetic. |
| h R3 validation | S2, material semantic check | Default report uses original tile, replacement with residual key color can bypass it. Same selection on prior head. No paired pass expected. | Batch, owner needed at limit. Otherwise eligible for bounded local repair. |
| i R4 Sentinel | S2, deferrable optional default | Raw fallback picks Hound. [Initial fixture](https://github.com/wangyu0426/path-of-reasoning/blob/b45c2fe0d588c6642a1bec4194c56f9fd7c90b3b/web/survivor-assets/test/monster-factory-sources-assembly.test.ts#L381-L480) supplies layout explicitly. Require that workaround. Default support is disputed if API promises inference. | Follow-up, no owner under stated profile. |
| j R4 tile key | S2, material editable input | Valid hyphenated row maps incorrectly. Unknown collision semantics make rejection versus reinterpretation a contract decision. | Batch, owner if still ambiguous. Do not silently restrict accepted names. |
| k R5 parents | S1, protected attribution | Empty parents map missing evidence to not-applicable. Distinct from e/f. No downstream use established. | Batch, owner at limit. Otherwise eligible for local unknown fallback. |

The [H0 assembly exports](https://github.com/wangyu0426/path-of-reasoning/blob/b45c2fe0d588c6642a1bec4194c56f9fd7c90b3b/web/survivor-assets/src/monster-factory/assembly/index.ts) and [fixture assertions](https://github.com/wangyu0426/path-of-reasoning/blob/b45c2fe0d588c6642a1bec4194c56f9fd7c90b3b/web/survivor-assets/test/monster-factory-sources-assembly.test.ts#L275-L346) support reach, not severity. Nothing demonstrates that a maintainer actually accepted the proposed containment. Without it, a/c may stop even the first round. The safest first experiment retains the full review and measures disagreement on these exact cases.

### Orchestrator cross-checks

Use the contemporaneous [#85](https://github.com/wangyu0426/agent-orchestrator/issues/85) and [#115](https://github.com/wangyu0426/agent-orchestrator/issues/115) requirements, not today's graph semantics. Selected contrasting reports, not full adjudication of 29 comments. Checked original GitHub comment SHAs and source lines. Assume local hard-boundary fixes allowed, no authority to redefine graph, route or permissions. Recommendations are independent of historical budget availability.

| Witness | Decision and remaining uncertainty |
| --- | --- |
| #92 [stale upsert](https://github.com/wangyu0426/agent-orchestrator/pull/92#discussion_r4737652638) at 76ff4716:277 | S1 potential loss of published configuration. Stale full-record write after root append violates preservation. Require trusted interleaving evidence or batch with owner before clearance. Append line alone cannot show the race. |
| #92 [ancestor cycle](https://github.com/wangyu0426/agent-orchestrator/pull/92#discussion_r4737978682) at 6bb04b2e:558 | S2 mandatory preview rejection. A→B→C with B omitted and C→A proposed challenges immediate-parent checking. Batch if remedy changes supported graph. Owner narrowing in #105 cannot be inferred from this review. |
| #117 [typed list query](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4751639612) at a53bd5f4:3317 | S3 client limitation. If schema parity is mandatory and omitted parameters confirmed, local contract regeneration is actionable without owner. Otherwise follow-up only with explicit optional-client exception. CLI scope alone cannot decide. |
| #117 [remote mutations](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4752187400) at 8dc534f8:50 | S1 potential authority violation. Shared registration plus claimed remote reach requires checking middleware and operator credentials. Hold and batch if unproven, urgent only for credible live exposure. |
| #117 [fractional deadline](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4752711567) at 50a35ece:32 | S3 timing magnitude, mandatory no-early-release invariant. Accepted .000999999 becoming .000 permits early admission. Eligible static local fix without owner if allowed to preserve or round up. No assumption of actual early launch. |
| #117 [partial override](https://github.com/wangyu0426/agent-orchestrator/pull/117#discussion_r4753268842) at b9fea992:114 | S2 material route risk when configured primaries differ. Verify precedence with existing policy and fixture. Batch unresolved authority with owner, no automatic rerouting. |

The earlier proposal would hold every confirmed late material case here, while a severity cutoff could miss the deadline and a typed contract. No reliable owner notification, repair cost, false approval or completion-time comparison follows from these samples. Do not extrapolate selected witnesses to whole-PR counts.

## Replay lab

### Historical control and original proposal

Here strict means the original hold-first proposal. Three distinct questions matter. What did GitHub record? What would an admission rule do with the same reported evidence? What would a different reviewer actually discover? Only the first two can be examined here. This executable specification models **decision inputs after evidence classification**, not a daemon, provider or test of model recall. Run the Python block with Python 3.11+ in an empty temporary directory. No project imports or network. Each row starts a fresh PR, cap three, auto-inject on, eligible idle worker. Each tuple gives reviewer verdict, independent oracle of material IDs still present, reports and optionally a repeated run ID. New submissions use successive heads. A replay of the previous submission uses the same run and payload. JSON round-trip models durable state only, without exercising SQLite. The baseline trusts the supplied valid verdict and sends the whole changes body, subject to current-target, duplicate and cap checks. Strict ignores that verdict. The simulated evidence oracle supplies categories so an implementation cannot claim to have solved classification from prose.

```python
# + initial, = retained, - verified fix, ! paired regression/reopen,
# ? uncertain, ~ pre-existing material, . advisory, x invalid rule.
# A approval, C changes, H hold, E final changes with no send,
# S stale before commit, D duplicate receipt (output only), F interrupted, P policy drift.
import json
fixtures = {
    "clean": [("C","a","+a"), ("A","","-a")],
    "repeat": [("C","a","+a"), ("C","a","=a"), ("A","","-a")],
    "omission": [("C","a","+a"), ("A","a","")],
    "caller": [("C","a","+a"), ("C","b","-a !b"), ("A","","-b")],
    "late": [("C","a","+a"), ("C","b","-a ~b")],
    "advice": [("C","a","+a .z"), ("C","","-a .y")],
    "uncertain": [("C","a","+a"), ("C","b","-a ?b")],
    "stale": [("S","a",""), ("C","a","+a")],
    "policy": [("P","a","")],
    "restart": [("F","a",""), ("C","a","+a","r1"), ("C","a","+a","r1"), ("A","","-a")],
    "cap": [("C","a","+a"), ("C","b","-a !b"), ("C","a","-b !a")],
    "unknown": [("C","a","xa")],
    "silent": [("A","a","")],
    "721": [("C","abc","+a +b +c"), ("C","def","-a -b -c ~d ~e ~f"),
            ("C","gh","-d -e -f ~g ~h"), ("C","ij","-g -h ~i ~j"),
            ("C","k","-i -j ~k")]
}
def replay(rows, strict):
    opened, trace = set(), ""
    debit = sends = false = missed = 0
    receipts = {}
    for index, (verdict, truth, reports, *identity) in enumerate(rows):
        run = identity[0] if identity else str(index)
        if verdict in {"S", "F"}:
            trace += verdict
            continue
        payload = [verdict, reports]
        if run in receipts:
            # Reload committed state across a simulated process boundary.
            snapshot = json.dumps([sorted(opened), debit, sends, receipts])
            ids, debit, sends, receipts = json.loads(snapshot)
            opened = set(ids)
            if receipts[run] != payload:
                raise ValueError("conflicting replay")
            trace += "D"
            continue
        items = reports.split()
        prior = {i for op,i in items if op in "=-"}
        blocked = {i for op,i in items if op in "+=!"}
        if strict and (verdict == "P" or prior != opened or
                       any(op in "~?x" for op,i in items)):
            trace += "H"
            break
        opened = blocked
        decision = ("C" if opened else "A") if strict else ("A" if verdict == "P" else verdict)
        receipts[run] = payload
        debit += 1
        false += int(decision == "A" and bool(truth))
        reported = {i for op,i in items if op not in "-."}
        covered = opened if strict else reported
        missed += len(set(truth) - (covered if decision == "C" else set()))
        sends += int(decision == "C" and debit < 3)
        trace += "E" if decision == "C" and debit == 3 else decision
        if debit == 3:
            break
    return trace, debit, sends, false, missed
for name, rows in fixtures.items():
    print(name, replay(rows, False), replay(rows, True))
for strict in (False, True):
    assert replay(fixtures["restart"], strict) == ("FCDA", 2, 1, 0, 0)
    try:
        replay([("C","a","+a","r1"), ("A","","-a","r1")], strict)
    except ValueError as conflict:
        assert str(conflict) == "conflicting replay"
    else:
        raise AssertionError("changed payload accepted")
```

P is an intentionally adverse current-SHA approval with unchanged object but changed owner policy, unseen by the baseline. D is a no-effect replay after restart, F an interruption before acceptance. The silent case injects an undetected initial defect even though all required fields look complete. #721 letters follow table order. Assume earlier repairs effective and explicit, reports material and late as classified, automatic execution and default cap **only for this simulation**. The oracle for #721 includes only then-reported problems, not a complete inventory. Raw historical reviews lack strict envelopes. Literal ingestion cannot establish strict coverage.

### Results on fixed inputs

Columns show trace and automatic handoffs. Debit equals count of A/C/E. False approvals count accepted A heads with a live oracle defect. Missed blockers count live oracle IDs absent from blocking decisions **on terminal assessed heads only**. A hold is abstention, reported separately, never proof of recall. Repeated IDs count per assessed head. E has no worker send. These are fixture outcomes, not population rates.

| Case | Baseline | Strict | Interpretation |
| --- | --- | --- | --- |
| Clean / repeat | CA 1 / CCA 2 | CA 1 / CCA 2 | No gain for genuine rework |
| Omission | CA 1 | CH 1 | Prior obligation survives even a resolved thread |
| Changed helper, unchanged caller | CCA 2 | CCA 2 | Both retain witnessed regression |
| Late material / uncertain | CC 2 each | CH 1 each | Owner dependency replaces second send |
| Mixed then advisory only | CC 2 | CA 1 | Only a reaches worker under strict |
| Stale / policy | SC 1 / A 0 | SC 1 / H 0 | Current SHA alone misses policy change |
| Interrupted and duplicate | FCDA 1 | FCDA 1 | Two debits each |
| A/B recurrence at limit | CCE 2 | CCE 2 | Third verdict reopens a, pauses before delivery |
| Unknown rule | C 1 | H 0 | Invalid evidence preserved |
| Silent first miss | A 0 | A 0 | Both falsely approve |
| #721 default-cap prefix | CCE 2 | CH 1 | Baseline stops at R3, strict stops at R2. R3–5 cannot be assumed to occur after hold |

On synthetic rows excluding #721, baseline false approvals/missed IDs are 3/3 (omission, policy, silent), strict 1/1 (silent) **with five holds**. Strict does not discover the silent bug. No false approvals observed in the five #721 submissions, no measured missed-blocker rate. In the fixed five-round record, late discovery is 8/11 distinct reported witnesses (7/11 high confidence alone), 8/8 after R1. Replaying the same reports offline cannot change discovery. Prefix-only late rates 5/8 baseline and 3/6 strict include the stopping report and differ solely through censoring. Do not count unobserved later rounds as avoided work.

Observed #721 first to last submission spans 56m59s. First commit to H5 spans 67m45s with five intervening fix commits. Neither is active compute time or time to accepted merge. No linked token, cost, retries, queue delay, owner time or complete ground truth. No measured savings.

### Paired disposition replay

Run this second Python block independently. The first block above preserves the **original** proposal as a control. This one compares that proposal with the refinement after common validation, including explicit resolution of prior blockers. Each head supplies fixed post-classification witnesses. Omitted prior IDs are tested separately above. The exercise cannot measure discovery or prove that a producer would qualify. Assume a permitted repair and current plan unless a row says otherwise. The three-ID bounds are trial parameters, not deployed limits.

```python
# I initial material, L late mandatory with qualified static evidence,
# U unresolved material question, F previously requested but now
# explicitly deferrable, R retained, N non-defect, X silent oracle miss.
# The final digit is an untrusted reviewer severity suggestion.
cases = {
    "721": ["aF3 bI2 cF3", "dL2 eL1 fL1", "gU2 hL2", "iF2 jU2", "kL1"],
    "late then clean": ["aI2", "bL3", ""],
    "repeated": ["aI2", "aR2", "aR2"],
    "inflation": ["aN0 bN1"],
    "ambiguous": ["aI2", "bU1 cU2"],
    "overflow": ["aI2", "bL2 cL2 dL2 eL2"],
    "silent": ["aX2"],
    "fallback": ["aI2", "bL2", "cL2"],
    "simple": ["aI2", ""],
    "contained": ["aF3", ""],
}
def compare(heads, refined, cap=3):
    spent = False
    trace = ""
    sends = requests = false = 0
    for round_no, head in enumerate(heads, 1):
        items = head.split()
        def ids(kinds):
            return {key for key, kind, severity in items if kind in kinds}
        risk = ids("ILURX")
        work = ids("ILR" if refined else "ILRF")
        late = ids("L")
        if ids("U") or (late and (not refined or spent)) or (refined and len(work) > 3):
            trace += "H"
            requests += 1
            break
        if not work:
            trace += "A"
            false += int(bool(risk))
            break
        if round_no == cap:
            trace += "E"
            requests += 1
            break
        sends += 1
        spent |= bool(late)
        trace += "C"
    return trace, sends, requests, "".join(sorted(risk)), false
for name, heads in cases.items():
    print(name, compare(heads, False), compare(heads, True))
assert compare(cases["721"], True) == ("CCH", 2, 1, "gh", 0)
assert compare(cases["fallback"], True, 5)[0] == "CCH"
assert compare(["aN0"], True) == compare(["aN4"], True)
assert compare(["aI4"], True) == compare(["aI0"], True)
```

| Fixed scenario | Original → proposed trace | Automatic packets | Owner decision requests | Unresolved material or uncertain IDs at stop |
| --- | --- | --- | --- | --- |
| #721 | CH → CCH | 1 → 2 | 1 → 1 | def → gh |
| Repairable late S3, then verified clean | CH → CCA | 1 → 2 | 1 → 0 | b → none |
| Retained through cap | CCE → CCE | 2 → 2 | 1 → 1 | a → a |
| Inflated suggestions | A → A | 0 → 0 | 0 → 0 | none |
| Two uncertain findings | CH → CH | 1 → 1 | 1 → 1 | bc → bc |
| Four late obligations | CH → CH | 1 → 1 | 1 → 1 | bcde → bcde |
| Silent miss | A → A | 0 → 0 | 0 → 0 | a → a, one false approval each |
| Another late discovery after fallback | CH → CCH | 1 → 2 | 1 → 1 | b → c |
| Ordinary repair | CA → CA | 1 → 1 | 0 → 0 | none |
| Contained defect only | CA → A | 1 → 0 | 0 → 0 | none material, a deferred under refinement |

Each H or E is one modeled request, **not a measured interruption**. H stops before a debit. In #721 g is unresolved, so H precedes a third verdict. Even if g were settled, the late allowance is spent and an ordinary third changes verdict could not send under #57. The second send moves the decision point without eliminating it. A policy admitting all late material findings would reach E at R3 under the same cap, still requiring a decision. The original first packet includes a/c, the proposed packet excludes them. Historical H1 did fix them. The replay assumes fixed external heads and cannot credit the new policy with those fixes. Later unreported defects are outside the prefix oracle. No inference about safe acceptance from fewer residual IDs.

Autonomous clean outcomes are the A traces excluding the silent miss. The trial gains one such outcome on the synthetic late-then-clean case, and spends more work on #721 and fallback without gaining completion. Actual interruption counts, attention minutes and elapsed time to safe acceptance are unknown in both arms. A plausible break-even test compares the probability that the extra packet avoids a decision times its avoided attention and delay against the extra worker, verification and residual risk costs. Under high hold persistence, keep batching without late automation.

### Effect and evaluation oracles for #181

For each row below initialize T1 with run r, revision 1, open PR at h and fresh evidence. Apply events left to right, crash by discarding nonpersistent state, reload pending records and drain twice. Assert persisted counts, current eligibility and externally visible receipts after each step. Use fake provider and clock. A harness must fail on any extra call.

| Inject | Assert |
| --- | --- |
| Commit C, crash before send, restart, Chat ACK, POST succeeds but response lost, restart, complete matching provider read, duplicate observation | One debit, one logical Chat delivery, one POST and one receipt, no observer nudge. Missing page leaves publication pending, no repeat POST |
| Commit C, reserve PTY write, lose ACK, restart | One debit, at most one write, unconfirmed visible. Busy composer or operator input before reservation yields zero writes |
| Newer head before T2 / after T2 before effects / conflicting payload for same run | Respectively zero debit / one historical debit and zero stale sends / conflict without mutation. Old generation and out-of-order sequence cannot apply |
| Same head changed base or policy, nonancestor rewrite, missing object, model swap | Invalidate stale plan, require full when eligible, hold on missing current evidence. Compatible switch restores all IDs. Never clear open a or reset debit |
| Inline before summary, copied marker by independent human, later native receipt | Quarantine ambiguous native event, retain independent feedback under its existing policy, zero native duplicates |
| Final C, duplicate approval attempt, restart, head moves | Three total debits, zero final automatic sends or launches, explicit exhaustion. Final A instead retains provider/CI/human gates |

For prospective evaluation freeze identical tasks, objects, owner policies, model/effort and caps. Randomize matched offline runs of full baseline, full with admission only, then admission plus bounded impact. Blind adjudicators to arm, label defects by witness and earliest reproducible head, retain disagreements as unknown. Measure material recall against independently seeded and adjudicated cases, false approvals per approval, late first reports per distinct defect, repeated IDs, advisory sends, holds, completion fraction, authorized rounds and elapsed time to safe acceptance including owner waits. Join worker and reviewer usage by task/run/attempt, report missing denominators, retries and censored cases separately. Never optimize approvals alone.

## Reconcile delivery under #177

Issue snapshot on 13 December. [#97](https://github.com/wangyu0426/agent-orchestrator/issues/97), [#178](https://github.com/wangyu0426/agent-orchestrator/issues/178), [#179](https://github.com/wangyu0426/agent-orchestrator/issues/179), [#98](https://github.com/wangyu0426/agent-orchestrator/issues/98), [#180](https://github.com/wangyu0426/agent-orchestrator/issues/180) and [#181](https://github.com/wangyu0426/agent-orchestrator/issues/181) are open proposals. No equivalent strict end-to-end path in the audited tree. **Reverse the #98 → #180 dependency.** Restrict effects and test continuity with full inputs first. Otherwise a narrower review can hide defects before the system can account for them. Keep #97 and #178 independent. No new card needed. Each change below is proposed wording for owner review, not an edit.

| Existing card | Direct prerequisites now → proposed | Scope change and independently testable exit |
| --- | --- | --- |
| [#97](https://github.com/wangyu0426/agent-orchestrator/issues/97) | none → none | Own immutable full input and capability boundary only. Race worker edits, commits and pushes, wrong child repo, base movement, unavailable object and restored queue on native/legacy paths. Prove snapshot isolation or explicitly unverified status. No policy dependency. |
| [#178](https://github.com/wangyu0426/agent-orchestrator/issues/178) | none → none | Define versioned rule, acceptance, evidence handle and assessment schemas including hold, optional paired or static evidence and full-plan units. Pin severity axes, protected clauses, bounded repair classes, exception predicates and producer trust. Test forged severity, small mandatory breaches and conflicting reach. Use synthetic identities. Round-trip single/batch contracts, reject unknown fields, malicious PR rules, missing evidence, forged run and old-client downgrade. No live verdict changes. |
| [#179](https://github.com/wangyu0426/agent-orchestrator/issues/179) | 178 → 178 | Extend existing run store with finding transitions, coverage, revision CAS and non-verdict hold fence using synthetic plans. Test concurrent replay, alias conflict, omitted ID, reopened after move, policy migration, interrupted migration and restart. Persist decision basis, grouped request revision, deferral expiry and unique late-use reservation atomically. Race duplicate and out-of-order claims across policy changes. Old rows remain unknown. No dispatcher. |
| [#180](https://github.com/wangyu0426/agent-orchestrator/issues/180) | 98,178,179 → 97,178,179 | Integrate full-mode plan and admission first, including prior comparison and exception policy even on full follow-ups. Implement pure reducer plus existing atomic verdict/debit/effect integration disabled by default. Exercise mixed/advisory, unsupported regression, manual isolation, final cap, crash, observer race and human feedback. Shadow first. Test label permutations, packet overflow, alias splitting, combined minor harms, spent allowance on fallback, immediate versus grouped attention and expired exceptions. No incremental planner required. |
| [#98](https://github.com/wangyu0426/agent-orchestrator/issues/98) | 97,178,179 → 97,178,179,180 | Replace any verdict logic with impact plan selection feeding the same reducer. Compare full versus bounded plans on unchanged callers, cross-cutting edits, rewritten base, missing objects, model switch, overflow and final consistency. Prove fallback never erases a hold or buys another verdict. Disabled by default. |
| [#181](https://github.com/wangyu0426/agent-orchestrator/issues/181) | 98,180 → 98,180 | Extend existing inspection and evaluation with the policy and impact comparisons above, sanitized #721/#92/#117, seeded truth, restart oracles, usage gaps and rollback rehearsal. Verify shadow emits zero writes to live decisions, provider or worker. Measure active owner minutes separately from waiting, inflation and missed risks. Verify shadow isolation, cohort gates and rollback before expansion. |

### Inert numeric draft

```yaml
schema: ao-dag/v1
nodes:
  97: []
  98: [97, 178, 179, 180]
  178: []
  179: [178]
  180: [97, 178, 179]
  181: [98, 180]
external: []
```

Six members, ten edges, layers {97,178} → 179 → 180 → 98 → 181. Retain explicit direct contract dependencies even when transitively satisfied. No live markers. [Parser](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/backend/internal/dagmanifest/manifest.go#L76-L129) and [cutover rules](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/docs/dependency-manifest-cutover.md) govern. Only a configured root's delimited YAML with matching owner-approved revision can release work. Prose, checklists, GitHub sub-issues and blocked-by links cannot. Before any separate activation re-read all roots, verify unique ownership (especially #97/#98), closure, cycles, release assignee, current prerequisite merge evidence, #97's deployment-health gate and owner approval of exact revision. Unknown holds. No live membership or hash checked here.

### Boundaries and rollout

* [#186](https://github.com/wangyu0426/agent-orchestrator/issues/186) is architecture acceptance, [#188](https://github.com/wangyu0426/agent-orchestrator/issues/188) the separate proposed V2 delivery DAG. Respect [its reconciliation](https://github.com/wangyu0426/agent-orchestrator/blob/81220d43025cf263b9188d2121a4a3f2d1b91df3/docs/execution-os-v2/roadmap.md). #204 depends on #198 only. It preserves delivery, without interpreting findings. [#203](https://github.com/wangyu0426/agent-orchestrator/issues/203) carries reactions and [#201](https://github.com/wangyu0426/agent-orchestrator/issues/201) protects broker continuity. Keep #177 independent. If V2 lands first, use its receipts. If #177 lands first, use existing native rows for shadow tests and require #204-equivalent ordered recovery evidence before live opt-in. Future migration must adopt those same records once. No back edge, competing mailbox or temporary dual writer.
* [#121](https://github.com/wangyu0426/agent-orchestrator/issues/121) remains a separate deferred supervisor. [#122](https://github.com/wangyu0426/agent-orchestrator/issues/122) consumes canonical facts, [#123](https://github.com/wangyu0426/agent-orchestrator/issues/123) assesses progress, [#124](https://github.com/wangyu0426/agent-orchestrator/issues/124) evaluates in shadow, [#125](https://github.com/wangyu0426/agent-orchestrator/issues/125) needs separate owner acceptance before interventions. [#126](https://github.com/wangyu0426/agent-orchestrator/issues/126) model/handoff and [#127](https://github.com/wangyu0426/agent-orchestrator/issues/127) scope escalation follow #125 independently. [#105](https://github.com/wangyu0426/agent-orchestrator/issues/105) informs #127. None can clear a finding, raise a cap or schedule this root. Supersede older native-edge activation language with the current YAML authority when revisiting those plans.
* Ship additive readers first, regenerated contracts and migration/previous-reader tests with each affected slice. Keep legacy and external human behavior outside opt-in. Start offline, then owner-approved shadow on recorded inputs only. No second live reviewer. Require zero stale/incomplete approvals, duplicate sends/debits, advisory leakage or lost open IDs in contract tests. Require no loss of adjudicated material recall against matched full review and owner acceptance of uncertainty, hold volume and latency. The silent fixture is an explicit limit on any universal guarantee.
* Separate owner decision for a small native-only cohort, full mode first, then impact selection only if separately qualified. Stop new strict launches on invariant breach, recall loss or owner threshold breach. Fence writers, reconcile receipts, preserve budget, obligations and holds. Roll back impact mode to strict full. Disable enrollment for new PRs if necessary. Never downgrade pending strict PRs to permissive legacy or an unreadable binary. Drain or obtain explicit adjudication, retain evidence and refuse unsafe rollback. No deployment authorization here.

### Shadow evaluation and release gates

Proposed thresholds for owner calibration, not measured results. First run the fixed cases and adversarial label permutations. Then replay matched complete traces on frozen policies. In authorized shadow mode evaluate the same recorded inputs without changing verdicts, scheduling work, sending notifications or acquiring extra model turns. Compare deployed behavior, original hold-first, batching-only and the limited exception on full inputs before testing impact selection. Separate project risk classes and show static-only cases separately. A shadow cannot observe hypothetical owner effort or worker repairs. Use blinded timed owner exercises on sampled packets, then a separately authorized small native-only full-review pilot for real effects. No expansion on proxies alone.

Pre-register a matched cohort, independent adjudication rubric and follow-up window (trial 14 days per PR after eligibility, plus 14 days of defect follow-up after acceptance). Compare with the incumbent on the same project/task strata. Use at least 100 eligible PRs and 50 adjudicated material witnesses per rollout class as initial sample floors. Report paired differences with PR-clustered 95% intervals and all denominators. Require the adverse interval bound to meet each comparative margin. If too sparse, disputed, missing attention data or inconclusive, stay in shadow or the last qualified profile. These sample floors cannot certify rare-event safety.

| Gate | Measurement and proposed pass condition |
| --- | --- |
| Safety and material recall | Zero known mandatory, security or integrity bypasses, false approvals on known blockers, stale verdicts, duplicate effects or approval on incomplete evidence in contract tests. A silent miss is an explicit detection negative control. In adjudicated live samples any protected escape stops expansion. Report discovery recall and effective blocking recall separately over all seeded or independently found material witnesses. Require 100% protected capture in qualification fixtures with reports, overall blocking recall ≥98% and decline ≤1 percentage point versus incumbent. Count holds separately from repaired cases. |
| Inflation and unnecessary work | Change only the label across S0–S4 and require identical decisions and effects. Track unsupported S0/S1 claims per high claim and per 100 reports. Zero automatic sends or urgent notices on unsupported labels. Track adjudicated unnecessary IDs per sent ID and unnecessary packets per sent packet, each ≤5% and no increase. Audit deferred samples for understated severity too. |
| Owner burden | Count distinct decision requests, actual attention episodes and urgent interruptions per 100 eligible PRs separately. Group related interactions in one decision session, record reopens. No increase in urgent interruptions or episodes, target ≥20% fewer episodes versus hold-first where baseline is positive. Record active reading, investigation and response minutes per eligible PR including zeroes, plus p90 per decision. Neither may increase versus incumbent. Separate queue wait. |
| Autonomous completion | Fraction of all eligible PRs reaching independently verified safe acceptance without exception decisions or manual rescue by horizon, no decrease. Standard human merge approval remains mandatory and does not count as rescue. Include holds, abandonment and exhausted runs in denominator. Report owner-assisted completion separately. |
| Time and total cost | Start at review eligibility, end at verified resolution of all material obligations with applicable CI and approval gates met. Report completion by horizon, restricted mean elapsed time including holds through horizon, and p90 when estimable. Neither time metric may increase. Divide all cohort worker/reviewer usage cost, validation compute and owner minutes at a pre-agreed rate by safe completions, including failed attempts in numerator. Show raw units and sensitivity to owner rate. Require no cost increase and improvement in cost or owner minutes. No zero imputation for missing telemetry or zero completions. |

Stop new enrollment immediately on invariant breach. Revert to the last qualified full-review policy on repeated over-escalation or a failed cohort gate. Preserve existing holds, follow-up expiry, packet reservations and unresolved IDs. No silent release through rollback. If a profile only defers a decision like #721, do not enable it merely because its hold occurs later.

### Owner decisions still open

- [ ] Confirm mandatory clauses, protected consequences, supported inputs and narrow deferral exceptions with expiry and accountable roles.
- [ ] Choose admissible static patterns, trusted producers, repair boundaries and urgent escalation criteria. Accept or reject the one-late-packet trial and three-obligation limit.
- [ ] Approve shadow scoring, attention measurement, comparison margins and pilot stop rules. Choose batching-only where extra work does not improve safe completion.
- [ ] Confirm #180 before #98 and V2 compatibility. Review acceptance separately from any card edits, manifest approval, pilot, deployment or merge.
