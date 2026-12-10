# AO system architecture

**Let agents reason. Let software orchestrate.**

AO is a self-hosted execution control plane for coding agents. The Go daemon
owns scheduling, state, delivery and recovery. LLMs provide planning,
implementation and independent judgment where needed; they are not required to
drive the scheduler or relay messages between agents.

This is a logical overview of the fork's implemented capabilities, not a claim
that every feature is enabled in every deployment. For package boundaries and
runtime internals, see [architecture.md](architecture.md).

## System overview

```mermaid
flowchart TB
    CLI["CLI / Desktop / Mobile"]
    UI["Roadmap UI / External clients"]
    P["Optional Planner (LLM)"]
    GW["Operator gateway (read-only allowlist)"]
    GH["GitHub: Issues / YAML DAG / PRs / CI / Reviews"]
    QT["Quotum (optional)"]

    subgraph AO["AO — Deterministic Control Plane (Go)"]
        direction TB
        API["REST API / SSE / WebSocket"]
        DAG["DAG Resolver<br/>Approved manifest / Completion evidence"]
        S["Release Scheduler / Tracker Intake<br/>Revalidate / Assign / Admit"]
        Q["Role-specific Quota Router"]
        SM["Session / Worktree Manager<br/>Launch / Resume / Recover"]
        OBS["SCM Observer<br/>PR / CI / Comments / Merge"]
        REV["Review Controller<br/>Head SHA / Verdict / Budget"]
        FB["Feedback Processor<br/>Policy / Dedup / Formatting"]
        MQ["Mode-aware Messenger<br/>Chat queue or TUI runtime"]
        DB[("SQLite: Sessions / Graph snapshots<br/>PR facts / Reviews / Messages")]
        RM["Read Models / CDC"]

        API -->|"Authorized commands"| SM
        API -->|"Manifest approval / Config"| DAG
        API -->|"Review commands"| REV
        DAG -->|"Eligible candidates"| S
        S --> Q
        OBS --> REV
        REV --> Q
        Q --> SM
        OBS --> FB
        REV -->|"Run-bound feedback"| FB
        FB --> MQ
        DAG --> DB
        OBS --> DB
        SM <--> DB
        REV --> DB
        MQ <--> DB
        DB --> RM
        RM --> API
    end

    W["Worker (LLM)<br/>Implement / Test / Fix"]
    R["Reviewer (LLM)<br/>Inspect / Judge / Report"]

    CLI <-->|"Local or authorized API"| API
    UI <-->|"Allowlisted GETs"| GW
    GW <--> API
    P -->|"Plan / Decompose"| GH
    P <-->|"Authorized CLI / API"| API
    QT --> Q
    GH -->|"Manifest / Issue / Merge evidence"| DAG
    S -->|"Assign eligible issues"| GH
    GH -->|"Observe PR / CI / Reviews"| OBS
    REV -->|"Publish verified review"| GH
    SM -->|"Dispatch / Resume"| W
    SM -->|"Review run + Head SHA"| R
    MQ -->|"Feedback into owning session"| W
    W -->|"Commit / Push / PR"| GH
    R -->|"Structured verdict + findings"| REV

    classDef program fill:#e0f2fe,stroke:#0284c7,color:#075985
    classDef agent fill:#ede9fe,stroke:#8b5cf6,color:#5b21b6
    class API,DAG,S,Q,SM,OBS,REV,FB,MQ,DB,RM program
    class W,R,P agent
    style AO fill:#f0f9ff,stroke:#0284c7,stroke-width:2px
```

Blue denotes deterministic software; purple denotes LLM reasoning. The planner
is optional and is not part of the automatic work–review loop. GitHub is an
external source of task definitions and auditable execution evidence.
The operator remains responsible for manifest approval, permissions, acceptance
criteria and final merge authorization; AO does not automatically merge PRs.

## 1. Dependency scheduling

```mermaid
flowchart LR
    G["GitHub root manifest + issue / merge facts"]
    subgraph AO["AO"]
        D["DAG Resolver"] --> S["Release scheduler"]
        S --> I["Tracker intake"]
        I --> Q["Quota router / Session manager"]
    end
    W["Worker (LLM)"]
    G --> D
    S -->|"Fresh revalidation and assignment"| G
    G -->|"Assigned issue"| I
    Q --> W
    W -->|"PR / eventual merge evidence"| G
```

- The root issue's owner-approved `ao-dag/v1` YAML manifest is the sole
  scheduling graph. GitHub native sub-issues, blocked-by relations and prose
  do not provide scheduling edges.
- The resolver validates membership, edges, manifest approval and completion
  evidence, classifying issues as READY, BLOCKED, RUNNING, DONE or ERROR.
  READY alone is not a guarantee of release eligibility.
- Observation and release are separately budgeted. Before assigning a
  candidate, AO re-reads the live manifests and prerequisite closure.
  Cached DONE evidence cannot authorize a release.
- Tracker intake admits eligible assigned issues into isolated sessions.
  The quota router chooses the first eligible configured route for the role
  when routing is enabled; it defers when applicable quota is exhausted.
- Completion requires the configured evidence policy, not a worker's claim
  of success or merely opening a PR. Invalid or unapproved manifests fail
  closed. Independent eligible roots can continue.

See [Dependency graph API](dependency-graph-api.md),
[Manifest approval and cutover](dependency-manifest-cutover.md) and
[Quota routing](worker-quota-failover.md).

## 2. Work–review convergence

```mermaid
sequenceDiagram
    participant W as Worker (LLM)
    participant A as AO (Go)
    participant G as GitHub
    participant R as Reviewer (LLM)

    W->>G: Push commits / open PR
    A->>G: Observe PR, checks, reviews
    G-->>A: Current facts
    A->>R: Dispatch eligible review for exact head
    R-->>A: Structured verdict and findings
    A->>A: Validate run / head / budget
    A->>G: Publish review (configured native path)
    alt Actionable feedback and policy permits rework
        A->>A: Filter, deduplicate, format, queue
        A-->>W: Deliver feedback to owning session
        W->>G: Push fixes / resolve threads
        Note over A,G: Observe new head and repeat when eligible
    else Approval or budget exhaustion
        A->>A: Record verdict / surface human gate
    end
```

The worker and reviewer do not need a third LLM to coordinate them or
summarize feedback. Their model routes are independent. AO validates automated
review results against the captured PR head, applies the configured review
policy and records provider delivery separately from the local verdict.

### How comments enter the worker

For SCM-observed review feedback, the observer reads GitHub, persists the
observation, and calls the lifecycle manager. AO applies the relevant
authorization and auto-injection policy, filters already resolved comments
and worker replies where applicable, deduplicates deliveries, and formats the
actionable content. The native automated review path also has run-bound
feedback delivery; its published reviews must not cause a duplicate turn via
the observer.

The formatted message contains the comment body and available author, file,
line, URL and thread ID. For example, the inline-comment path uses a prompt
like:

```text
The following 1 unresolved review comment(s) are on your PR as of just now.
You should not need to re-fetch this data unless you need additional context.

1. combat.ts:128 (@reviewer):
Missing null check before accessing player state.
   Thread ID: PRRT_example

Address each comment and push fixes. Use the thread ID to resolve each
thread directly after pushing when available.
```

This is an illustrative excerpt, not a real review record. AO performs the
feedback fetch and formatting in software; the worker need not make an LLM
tool call to fetch the comment itself unless it needs further context.

The mode-aware messenger delivers to the existing owning session:

- **Chat:** messages arriving during an active turn are persisted in SQLite
  and delivered in queue order after the current turn. Adjacent automated
  messages can be grouped into the next provider input. Normal automated
  feedback is not a steer operation.
- **TUI:** feedback is sent through the runtime handle, subject to the
  session's delivery and safety guards. The native Chat queue semantics do
  not automatically apply to terminal harnesses.

A session can retain its native conversation across turns; that does not
guarantee that the provider never compacts context. A replacement session or
harness may have different recovery semantics. Neither an approved review nor
passing CI proves semantic correctness.

The automatic review budget defaults to three completed authoritative verdicts
per PR. If the budget is exhausted by changes requested, automatic feedback
and another automatic review are paused for human intervention. Failed runs
and feedback delivery retries do not consume another completed verdict round.
A budget limit is not an approval.

See [SCM observer](scm-observer.md), [Review identities](github-review-identities.md),
[Review round budgets](automatic-review-round-budgets.md), and the
[feedback routing flow](architecture.md#feedback-routing-flow).

## 3. Observation and API

```mermaid
flowchart LR
    G["GitHub / Runtime facts"]
    subgraph AO["AO"]
        O["Observers / Resolver"] --> D[("Durable facts / Snapshots")]
        D --> M["Derived Read Models"]
        D --> C["CDC / Events"]
        M --> A["REST API"]
        C --> E["SSE"]
    end
    G --> O
    A --> U["CLI / UI / API clients"]
    E --> U
```

Read models expose evidence rather than inventing workflow progress. The
dependency graph endpoint returns the last complete resolver snapshot and its
freshness; the roadmap joins it with session, PR, check and review evidence.
Neither GET queries GitHub, triggers a scan, assigns an issue, or launches an
agent. Status is derived from persisted facts rather than stored as a second
independent truth.

| Daemon API surface | Responsibility |
| --- | --- |
| Projects and sessions | Project configuration and execution lifecycle |
| `GET /api/v1/projects/{id}/dependency-graph` | Resolver snapshot, blockers, edges, freshness and scheduler status |
| Manifest approval preview / apply | Explicit authorization of an exact manifest revision |
| `GET /api/v1/projects/{id}/roadmap` | Graph with per-issue delivery stage evidence |
| `GET /api/v1/projects/{id}/roadmap/issues/{number}` | Issue attempts, PRs and reviews |
| PR and review services | Observed SCM facts, review runs and authorized review commands |
| SSE / WebSocket | Change events / terminal transport |

The primary daemon listener is unauthenticated loopback only. The optional
operator gateway exposes an explicit read-only route allowlist; availability
in the local daemon does not imply external exposure. In particular, roadmap
routes require separate gateway route approval. Authenticated mobile access
has its own boundary. Do not expose the primary listener to the network.

See [Roadmap API](roadmap-api.md),
[Operator gateway](../operator-gateway/README.md) and
[the generated OpenAPI contract](../backend/internal/httpd/apispec/openapi.yaml).

## Design boundary

**Control plane is deterministic software. Intelligence plane is replaceable
LLM reasoning.** Deterministic here means explicit program rules for
observations, authorization and state transitions, not deterministic LLM
outputs, network timing, or guaranteed convergence. The scheduler can keep
running without an online planner or dashboard; failures, stale evidence,
quota limits and exhausted review budgets remain explicit.
