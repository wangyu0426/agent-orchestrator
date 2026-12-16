# Agent Orchestrator (AO)

**Let agents reason. Let software orchestrate.**

A self-hosted, model-independent execution control plane for coding agents.

Run Claude Code, Codex, AGY, OpenCode and other supported harnesses as independent engineering workers. Define work in GitHub, approve its dependencies, and let a deterministic daemon admit tasks, supervise sessions, observe CI and reviews, and release eligible downstream work.

[![GitHub stars](https://img.shields.io/github/stars/wangyu0426/agent-orchestrator?style=flat)](https://github.com/wangyu0426/agent-orchestrator/stargazers) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

[Configuration handbook](docs/configuration.md) · [Quickstart](#quickstart) · [CLI](docs/cli/README.md) · [Issues](https://github.com/wangyu0426/agent-orchestrator/issues)

> An independent fork of [OrchestratorInc/agent-orchestrator](https://github.com/OrchestratorInc/agent-orchestrator). We retain portions of the upstream desktop/mobile UI and runtime architecture, with a different focus: deterministic execution, unattended scheduling, resource management and explicit human authority. Compatibility is partial, not a guarantee of drop-in interchangeability with upstream clients or releases.

## Task-centric orchestration

**Humans define goals and govern risk. Tasks drive execution. Agents are replaceable execution resources.**

AO is task-centric rather than human-centric or agent-centric. A human-centric workflow organizes execution around an operator's interactions with agent sessions. AO organizes execution around durable tasks, approved dependencies and verifiable deliverables. The operator retains authority without having to coordinate every execution step.

| | Human-centric orchestration | Task-centric orchestration (AO) |
| --- | --- | --- |
| Primary abstraction | Human / agent session | Task / dependency DAG |
| Execution trigger | Operator directs the next step | Task becomes eligible under approved policy |
| Agent selection | Operator chooses a session or model | Role-specific resource and quota routing |
| Progress | Session activity | Task state and delivery evidence |
| Human attention | Ongoing coordination | Direction, approvals and exceptions |

A task's identity, dependencies and acceptance criteria are independent of any particular agent session. Agents can stop or be replaced through supported recovery paths without redefining the engineering goal. Once a pipeline is approved, deterministic software advances eligible work; LLMs handle work that requires reasoning, and humans retain the required approval and risk gates.

The aim is not zero human involvement. It is to keep routine coordination from growing linearly with the number of tasks. A roadmap is a view of execution state, not a checklist that an operator must manually schedule.

## What's different in this fork

| Capability | What AO does |
| --- | --- |
| **Deterministic orchestration** | Runs the admitted task lifecycle in a Go daemon. An LLM orchestrator can plan work, but need not stay online to drive the dependency scheduler. |
| **GitHub issue intake** | Automatically admits eligible assigned issues into isolated worker sessions; retains durable task ownership and reconciles pending work. |
| **Dependency pipelines as YAML** | Uses an owner-approved `ao-dag/v1` manifest in a GitHub root issue to determine exactly which tasks can be released. |
| **Quota-aware routing** | Independently routes Worker, Reviewer and Orchestrator roles across ordered provider/model/account choices where supported, with optional Quotum integration, reset-aware deferral and bounded recovery. |
| **Bounded review loops** | Caps completed automatic review verdict rounds per PR; escalates exhausted budgets to a human rather than cycling indefinitely. |
| **Repository-scoped credentials** | Optional short-lived GitHub App credentials for the registered repository, separate Worker and Reviewer identities, and explicit workflow-write authorization. |
| **Evidence-based roadmap** | Read-only graph and roadmap APIs expose issues, blockers, attempts, checks, review/rework and merge evidence, including stale or unknown state. |
| **Headless and agent-operable** | Run the daemon under a service manager, operate with `ao` CLI/JSON, and integrate through a documented API. Desktop UI is optional for headless scheduling. |

These are fork capabilities present in the source, not claims that every provider, operating system or deployment has been validated. Several are opt-in. See the linked contracts for limits and setup.

## The execution model

Most multi-agent workflows put an LLM in charge of another LLM. That can be useful for ambiguous decisions, but dependency ordering, ownership, polling and retries should not require repeated reasoning calls.

AO separates the responsibilities:

- **Human:** product direction, acceptance criteria, approvals, permissions and risk.
- **LLM:** planning, decomposition, implementation, testing, diagnosis and independent judgment where needed.
- **Program:** task admission, dependency resolution, session ownership, state transitions, feedback delivery and reconciliation.

```mermaid
flowchart TD
    H[Human owner] --> P[Plan and acceptance criteria]
    L[Optional planning agent] --> P
    P --> G[Approved GitHub issues and DAG manifest]
    G --> A[AO deterministic daemon]
    A --> Q[Quota-aware admission]
    Q --> W1[Worker A: isolated worktree]
    Q --> W2[Worker B: isolated worktree]
    W1 --> E[PR, CI and review evidence]
    W2 --> E
    E --> A
    A --> R[Reviewer or worker rework]
    R --> E
    E --> M[Human merge gate]
    M --> A
    A --> D[Eligible downstream tasks]
```

Each worker owns an independently reviewable task end to end. Workers can run in parallel when their dependencies allow it. No mandatory AI meeting, simulated department hierarchy or single always-running planner is required by the scheduler. Not every task needs multiple agents; reviewer and planner models are selected independently of worker models.

### 1. Define pipelines instead of prompting a dispatcher

A root GitHub issue defines the pipeline. Child issues define deliverables; pull requests and merge evidence establish completion. For example, the following block in root issue `#100` defines two initially independent tasks and a third that depends on both:

````markdown
<!-- ao-dag:begin -->
```yaml
schema: ao-dag/v1
nodes:
  101: []
  102: []
  103: [101, 102]
external: []
```
<!-- ao-dag:end -->
````

AO only releases work from a configured root with a valid, owner-approved manifest revision. An unapproved edit or invalid graph fails closed. Native GitHub sub-issues, blocked-by relationships and issue prose are not scheduling inputs.

Once the pipeline is approved, AO can reconcile eligible tasks and dispatch work without an orchestrator LLM deciding what to do every polling cycle. Completion must satisfy configured evidence policy; a PR opening or an agent claiming success is not proof of completion.

[Manifest format and scheduling contract](docs/dependency-graph-api.md) · [Operator approval and cutover](docs/dependency-manifest-cutover.md)

### 2. Scale across models, not around one model

Use different providers for different tasks and roles. Configure each role's ordered quota routes independently. A worker can use the most capable model when implementation warrants it; an orchestrator or reviewer does not inherently need a stronger model than a worker.

```sh
export AO_WORKER_QUOTA_FAILOVER=on
export AO_WORKER_QUOTA_PRIMARY='{"harness":"codex","model":"YOUR_MODEL","effort":"high"}'
export AO_WORKER_QUOTA_FALLBACKS='[{"harness":"agy","model":"YOUR_AGY_MODEL","mode":"tui"}]'
```

Model IDs are placeholders. Use those accepted by your installed harnesses. AO can consume shared quota observations from [Quotum](https://github.com/padurets/Quotum), defer new work when confirmed limits are exhausted, and recover or park supported sessions according to provider-specific capabilities. Unknown quota is not treated as confirmed exhaustion. Automatic in-flight provider switching is not universal.

[Worker, reviewer and orchestrator quota routing](docs/worker-quota-failover.md)

### 3. Make feedback and permissions explicit

AO observes PRs and routes actionable CI failures, review feedback and conflicts to the owning session. Automatic reviews have a durable per-PR verdict budget (default: three); the owner can explicitly authorize additional rounds. A review budget running out never counts as approval.

Worktrees provide branch/workspace separation, not a general OS sandbox. For GitHub operations, opt into the daemon-side credential broker to scope installation tokens to registered repositories and separate Worker and Reviewer identities. Workflow-write permissions require an explicit daemon-side allowlist. Keep human approval and branch protection independent of the automated reviewer.

[Review budgets](docs/automatic-review-round-budgets.md) · [GitHub App credential broker](docs/github-app-credential-broker.md) · [Worker and Reviewer identities](docs/github-review-identities.md)

### 4. Observe delivered work, not just running terminals

AO's graph and roadmap read models show task prerequisites, dispatch attempts, PR state, build/test checks, reviews, rework and merge evidence. They distinguish current-head evidence from old or unknown results and report snapshot freshness. They are intended for dashboards and other agent clients, not just the desktop board.

```sh
ao status --json
ao project dependency-graph <project-id> --json
ao project get <project-id> --json
```

[Dependency graph API](docs/dependency-graph-api.md) · [Roadmap API and schema](docs/roadmap-api.md) · [Read-only operator gateway](operator-gateway/README.md) · [Cloudflare ingress readiness](operator-gateway/cloudflare-ingress/README.md)

## Quickstart

Build this fork from source to obtain its additional capabilities. The upstream Orchestrator.inc downloads are upstream builds, not releases of this fork.

Prerequisites: Go 1.27.4+, Git, and at least one installed and authenticated supported coding-agent CLI. See the [development guide](docs/development.md) for platform dependencies (including Node.js 24 for the desktop).

### Headless / CLI

```sh
git clone https://github.com/wangyu0426/agent-orchestrator.git
cd agent-orchestrator/backend
go build -o ./bin/ao ./cmd/ao
./bin/ao daemon
```

In a second shell in the same `backend` directory:

```sh
./bin/ao status
./bin/ao doctor
./bin/ao agent ls --refresh
./bin/ao project add --path /absolute/path/to/your/repo --name my-project
./bin/ao project ls
./bin/ao spawn --help
```

Start with a disposable repository and one explicitly scoped task. For a persistent host, configure a user service, then opt into issue intake, GitHub App authentication, quota routing or dependency pipelines as needed. Intake and root approval are separate configuration decisions; they can start real work.

**[Read the configuration handbook before enabling automatic scheduling.](docs/configuration.md)** It covers environment variables, saved project config, precedence, agent-safe edits and rollback. Do not expose the unauthenticated loopback daemon to the network.

### Desktop UI and upstream compatibility

From the fork checkout:

```sh
npm ci
cd frontend
npm run dev
```

The inherited Electron/React interface provides familiar project/session boards, Chat and terminal workflows, PR inspection and related controls. The desktop supervises its own daemon; do not start a second daemon against the same live data. See [development](docs/development.md) for packaging and [upstream integration notes](docs/upstream-sync-v0.15.5.md) for the recorded v0.15.5 sync. Fork-specific features may be CLI/API-first and may not have a corresponding upstream UI control.

<details>
<summary>Inherited upstream desktop UI (illustrative)</summary>

![Upstream Orchestrator.inc session board](docs/assets/readme/hero.png)

This image shows the upstream UI, not a screenshot of the fork's DAG or roadmap features.

</details>

Upstream desktop/mobile documentation is useful for shared functionality, but its downloads, cloud services, compatibility and release cadence are not claims about this fork. Use the fork source and current CLI/API contracts to verify behavior.

## Documentation

| Start here | Purpose |
| --- | --- |
| [Configuration handbook](docs/configuration.md) | Setup for humans and agents, configuration precedence and safe changes |
| [CLI reference](docs/cli/README.md) | Operating sessions, projects, agents and daemon |
| [Agent instructions and installed skill](backend/internal/skillassets/using-ao/SKILL.md) | Agent-facing command catalog and operational boundaries |
| [Documentation map](docs/documentation-map.md) | Human documentation vs implementation contracts |
| [Architecture](docs/architecture.md) | Durable state, service boundaries, lifecycle and event infrastructure |
| [Current status](docs/STATUS.md) | Implemented capabilities and known limits |
| [Agent execution OS vision](docs/agent-os-vision.md) | Long-term direction, distinct from shipped behavior |
| [Development guide](docs/development.md) | Build, tests and source layout |
| [All docs](docs/README.md) | Detailed runbooks and reference material |

## Project status and limitations

This is an independently maintained self-hosted fork, not an official Orchestrator.inc release or a promise of full compatibility. It is being developed toward an agent execution operating system; not all recovery paths or provider capabilities are equivalent. Inspect the current build and configuration rather than assuming a feature is enabled.

AO does not guarantee correct generated code, perfect convergence, secure execution of hostile local processes, or zero human involvement. Worktree and credential isolation address specific boundaries; stronger host isolation, runner security and provider permissions remain operator responsibilities. Review and test the outputs before merging.

## Contributing

Report fork-specific issues and propose improvements in [this repository](https://github.com/wangyu0426/agent-orchestrator/issues). Start with [AGENTS.md](AGENTS.md), [CONTRIBUTING.md](CONTRIBUTING.md) and [development](docs/development.md). Keep changes scoped, independently reviewable and backed by evidence. For upstream-only bugs and features, use the [upstream repository](https://github.com/OrchestratorInc/agent-orchestrator).

## Upstream credit, privacy and license

AO builds on the work of [Orchestrator.inc and its contributors](https://github.com/OrchestratorInc/agent-orchestrator), including the original desktop UI, agent integrations and runtime foundations. The upstream product, [documentation](https://docs.orchestrator.inc), [releases](https://github.com/OrchestratorInc/agent-orchestrator/releases) and [original translations](translations/README.zh-CN.md) are separate resources; the inherited translations may still describe the upstream product.

The inherited telemetry documentation explains what is collected and how to opt out in Settings → General → Privacy → Share usage analytics. See [telemetry](docs/telemetry.md); verify the current build and settings for your deployment.

Licensed under the [Apache License 2.0](LICENSE).
