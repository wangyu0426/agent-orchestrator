# Backend package inventory

Generated from the Go import graph for linux, darwin and windows. Do not edit:
run `npm run inventory` and commit the result.

Status:

- **live**: the daemon or the `ao` CLI depends on it on at least one platform.
- **dormant**: labelled `//ao:lifecycle dormant`. It stays in place but nothing activates it.
- **lab**: under `internal/lab/`. Frozen; production code must not depend on it.
- **unreached**: none of the above. Developer tools, test support and code that
  neither shipped binary depends on.

"Depends on" lists the areas a package's non-test code imports: the first path
element under `internal/`, or `pkg`.

| Package | Status | Depends on |
| --- | --- | --- |
| `.` | live | daemon |
| `cmd/ao` | live | cli |
| `cmd/ao-dag-migrate` | unreached | adapters, dagmigrate, domain |
| `cmd/gencodexproto` | unreached | - |
| `cmd/genspec` | unreached | httpd |
| `e2e` | unreached | - |
| `internal/adapters` | live | - |
| `internal/adapters/agent/activitydispatch` | live | adapters, domain |
| `internal/adapters/agent/activitystate` | live | domain |
| `internal/adapters/agent/agentbase` | live | ports, process |
| `internal/adapters/agent/agy` | live | adapters, domain, ports, process |
| `internal/adapters/agent/aider` | live | adapters, domain, ports |
| `internal/adapters/agent/amp` | live | adapters, domain, ports |
| `internal/adapters/agent/auggie` | live | adapters, agentlaunch, domain, ports |
| `internal/adapters/agent/authprobe` | live | agentlaunch, domain, ports, process |
| `internal/adapters/agent/autohand` | live | adapters, domain, ports |
| `internal/adapters/agent/binaryutil` | live | adapters, ports |
| `internal/adapters/agent/claudecode` | live | adapters, domain, pkg, ports, process |
| `internal/adapters/agent/cline` | live | adapters, domain, ports, process |
| `internal/adapters/agent/codewhale` | live | adapters, domain, ports, process, runfile |
| `internal/adapters/agent/codex` | live | adapters, agentlaunch, domain, pkg, ports, process |
| `internal/adapters/agent/commandcode` | live | adapters, domain, ports |
| `internal/adapters/agent/continueagent` | live | adapters, domain, ports |
| `internal/adapters/agent/copilot` | live | adapters, domain, ports |
| `internal/adapters/agent/crush` | live | adapters, domain, ports |
| `internal/adapters/agent/cursor` | live | adapters, domain, pkg, ports, termtheme |
| `internal/adapters/agent/cursorstore` | live | - |
| `internal/adapters/agent/deepseekharness` | live | adapters, domain, ports |
| `internal/adapters/agent/devin` | live | adapters, domain, ports |
| `internal/adapters/agent/dockeragent` | live | adapters, ports, process |
| `internal/adapters/agent/droid` | live | adapters, domain, ports |
| `internal/adapters/agent/fake` | live | adapters, domain, ports |
| `internal/adapters/agent/fx` | live | adapters, domain, ports, process |
| `internal/adapters/agent/fx/herdr` | live | domain, ports |
| `internal/adapters/agent/gemini` | live | adapters, agentlaunch, domain, ports, process |
| `internal/adapters/agent/goose` | live | adapters, domain, ports, process |
| `internal/adapters/agent/grok` | live | adapters, domain, ports |
| `internal/adapters/agent/hermes` | live | adapters, domain, ports, process |
| `internal/adapters/agent/hooksjson` | live | adapters |
| `internal/adapters/agent/hookutil` | live | skillassets |
| `internal/adapters/agent/importcopy` | live | - |
| `internal/adapters/agent/kilocode` | live | adapters, domain, ports |
| `internal/adapters/agent/kimchi` | live | adapters, domain, ports |
| `internal/adapters/agent/kimi` | live | adapters, domain, ports, process |
| `internal/adapters/agent/kiro` | live | adapters, domain, ports |
| `internal/adapters/agent/memcode` | live | adapters, domain, ports, process |
| `internal/adapters/agent/mimocode` | live | adapters, domain, ports, process, skillassets |
| `internal/adapters/agent/minimaxcode` | live | adapters, domain, ports, process |
| `internal/adapters/agent/modelcatalog` | live | adapters, pkg, ports, process |
| `internal/adapters/agent/muse` | live | adapters, domain, ports, process |
| `internal/adapters/agent/nativeconfig` | live | ports |
| `internal/adapters/agent/omp` | live | adapters, domain, ports, process |
| `internal/adapters/agent/opencode` | live | adapters, domain, ports, process, skillassets |
| `internal/adapters/agent/opencodev2` | live | adapters, domain, ports, process |
| `internal/adapters/agent/openhands` | live | adapters, ports, process |
| `internal/adapters/agent/pi` | live | adapters, domain, ports, process |
| `internal/adapters/agent/primeagent` | live | adapters, domain, ports, process |
| `internal/adapters/agent/qwen` | live | adapters, domain, ports |
| `internal/adapters/agent/registry` | live | adapters, domain, ports |
| `internal/adapters/agent/stakpak` | live | adapters, domain, ports, process |
| `internal/adapters/agent/terminalui` | live | - |
| `internal/adapters/agent/unrealagent` | live | adapters, domain, ports |
| `internal/adapters/agent/vibe` | live | adapters, domain, ports |
| `internal/adapters/agentaccount` | live | domain, ports, process |
| `internal/adapters/chatdriver/acp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/agyacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/citation` | live | - |
| `internal/adapters/chatdriver/claudeacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/codexappserver` | live | adapters, agentlaunch, domain, ports, process |
| `internal/adapters/chatdriver/codexappserver/codexproto` | live | - |
| `internal/adapters/chatdriver/commandcodeacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/commanddetail` | live | - |
| `internal/adapters/chatdriver/copilotacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/cursoracp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/deepseekharnessacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/dockeragentacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/droidacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/geminiacp` | unreached | - |
| `internal/adapters/chatdriver/grokacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/hermesacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/kimchiacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/kimiacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/nativeacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/ompacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/opencodeacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/opencodeidentity` | live | domain, ports |
| `internal/adapters/chatdriver/opencodev2acp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/persistenthost` | live | datadirlock, process, processalive, processidentity |
| `internal/adapters/chatdriver/piacp` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/processenv` | live | - |
| `internal/adapters/chatdriver/qwenacp` | live | adapters, domain, ports, process |
| `internal/adapters/chatdriver/registry` | live | adapters, domain, ports |
| `internal/adapters/chatdriver/unrealagent` | live | adapters, domain, ports |
| `internal/adapters/container/dockerreap` | live | domain, process |
| `internal/adapters/cuadriver` | live | adapters, ports, process |
| `internal/adapters/reviewer` | live | adapters, domain, ports |
| `internal/adapters/reviewer/agentrestore` | live | domain, ports |
| `internal/adapters/reviewer/agy` | live | adapters, domain, ports, process, reviewgateway |
| `internal/adapters/reviewer/aider` | live | adapters, domain, ports |
| `internal/adapters/reviewer/amp` | live | adapters, domain, ports |
| `internal/adapters/reviewer/auggie` | live | adapters, domain, ports |
| `internal/adapters/reviewer/autohand` | live | adapters, domain, ports |
| `internal/adapters/reviewer/claudecode` | live | adapters, domain, ports |
| `internal/adapters/reviewer/cline` | live | adapters, domain, ports |
| `internal/adapters/reviewer/codex` | live | adapters, domain, ports |
| `internal/adapters/reviewer/copilot` | live | adapters, domain, ports |
| `internal/adapters/reviewer/crush` | live | adapters, domain, ports |
| `internal/adapters/reviewer/cursor` | live | adapters, domain, ports, process |
| `internal/adapters/reviewer/devin` | live | adapters, domain, ports |
| `internal/adapters/reviewer/droid` | live | adapters, domain, ports |
| `internal/adapters/reviewer/grok` | live | adapters, domain, ports |
| `internal/adapters/reviewer/kilocode` | live | adapters, domain, ports |
| `internal/adapters/reviewer/kimchi` | live | adapters, domain, ports |
| `internal/adapters/reviewer/kimi` | live | adapters, domain, ports |
| `internal/adapters/reviewer/kiro` | live | adapters, domain, ports |
| `internal/adapters/reviewer/muse` | live | adapters, domain, ports |
| `internal/adapters/reviewer/opencode` | live | adapters, domain, ports |
| `internal/adapters/reviewer/opencodev2` | live | adapters, domain, ports |
| `internal/adapters/reviewer/pi` | live | adapters, domain, ports, process, reviewgateway |
| `internal/adapters/runtime/conpty` | live | adapters, domain, ports, processalive, processidentity, procmem |
| `internal/adapters/runtime/conpty/ptyregistry` | live | processidentity |
| `internal/adapters/runtime/inputdelay` | live | - |
| `internal/adapters/runtime/ptyexec` | live | ports |
| `internal/adapters/runtime/runtimeselect` | live | adapters, domain, ports |
| `internal/adapters/runtime/tmux` | live | adapters, domain, ports, process, tmuxbin |
| `internal/adapters/scm/github` | live | cifailure, domain, ports, process |
| `internal/adapters/scm/gitlab` | live | domain, ports, process |
| `internal/adapters/scm/multi` | live | cifailure, observe, ports |
| `internal/adapters/systemexec` | live | ports, process |
| `internal/adapters/telemetry` | live | domain, ports, storage, telemetrymeta |
| `internal/adapters/telemetry/policyauthority` | live | - |
| `internal/adapters/tracker/github` | live | adapters, domain, ports |
| `internal/adapters/tracker/gitlab` | live | adapters, domain, ports |
| `internal/adapters/tracker/httpkit` | live | domain |
| `internal/adapters/tracker/multi` | live | domain, ports |
| `internal/adapters/workspace/forkseed` | live | process |
| `internal/adapters/workspace/gitworktree` | live | domain, filesnapshot, gitdefault, ports, process |
| `internal/adapters/workspace/router` | live | domain, ports |
| `internal/adapters/workspace/scratch` | live | domain, ports |
| `internal/agentlaunch` | live | - |
| `internal/artifactversions` | live | attachmentstore, domain, preview, sessionartifacts |
| `internal/attachmentstore` | live | domain |
| `internal/autoreview` | live | domain, drainbarrier, review, workerquota |
| `internal/bootepoch` | dormant | - |
| `internal/browserchrome` | live | browserruntime |
| `internal/browserruntime` | live | domain |
| `internal/browserstream` | live | - |
| `internal/caller` | live | - |
| `internal/cdc` | live | - |
| `internal/cifailure` | live | - |
| `internal/cli` | live | adapters, agentlaunch, browserchrome, caller, config, daemon, daemonmeta, datadirlock, devimport, domain, legacyimport, lifecyclelog, ports, pricing, process, processalive, reviewcontract, runfile, service, skillassets, storage, telemetrymeta, tmuxbin |
| `internal/clienttz` | live | - |
| `internal/cmdoutbox` | dormant | - |
| `internal/codexops` | live | ports |
| `internal/config` | live | domain, reviewauthority, reviewcontract, structuredreview, workerquota |
| `internal/daemon` | live | adapters, agentlaunch, artifactversions, attachmentstore, autoreview, browserchrome, browserruntime, browserstream, caller, cdc, clienttz, codexops, config, daemon, daemonmeta, datadirlock, deliverytelemetry, domain, drainbarrier, httpd, lifecycle, lifecyclelog, mobilebridge, notify, observe, ports, presence, preview, previewserver, pricing, process, providerkeys, push, review, reviewauthority, reviewcontract, reviewreceipt, runfile, service, session_manager, sessionartifacts, skillassets, storage, structuredreview, telemetrymeta, terminal, workerquota |
| `internal/daemon/supervisor` | live | observe |
| `internal/daemonmeta` | live | - |
| `internal/dagmanifest` | live | - |
| `internal/dagmigrate` | unreached | dagmanifest, domain, observe, ports |
| `internal/datadirlock` | live | - |
| `internal/deliverytelemetry` | live | domain, ports, reqid, telemetrymeta |
| `internal/devimport` | live | domain |
| `internal/domain` | live | pkg, reviewcontract |
| `internal/drainbarrier` | dormant | - |
| `internal/filesnapshot` | live | domain, process |
| `internal/gitdefault` | live | process |
| `internal/httpd` | live | attachmentstore, browserstream, caller, cdc, clienttz, config, daemonmeta, domain, httpd, mobilebridge, observe, ports, presence, preview, reviewauthority, runfile, service, telemetrymeta, terminal |
| `internal/httpd/apierr` | live | - |
| `internal/httpd/apispec` | live | - |
| `internal/httpd/apispec/specgen` | unreached | domain, httpd, service |
| `internal/httpd/controllers` | live | artifactversions, attachmentstore, browserruntime, caller, dagmanifest, devimport, domain, httpd, legacyimport, mobilebridge, pkg, ports, preview, previewserver, procmem, renderpage, review, reviewauthority, reviewcontract, reviewledger, reviewreceipt, service, session_manager, sessionartifacts, storage, workspacewatch |
| `internal/httpd/envelope` | live | httpd, observe, ports, telemetrymeta |
| `internal/httpd/requestscope` | live | - |
| `internal/integration` | unreached | - |
| `internal/lab/backupplan` | lab | - |
| `internal/lab/buildplan` | lab | lab, process |
| `internal/lab/chatadopt` | lab | bootepoch |
| `internal/lab/compatwire` | lab | - |
| `internal/lab/crashcampaign` | lab | - |
| `internal/lab/execevents` | lab | - |
| `internal/lab/execlab` | lab | process, processidentity |
| `internal/lab/observe/scmjobs` | lab | ports |
| `internal/lab/observe/scmpoller` | lab | lab, ports |
| `internal/lab/ptyowner` | lab | bootepoch, processidentity |
| `internal/lab/rehearse` | lab | dagmanifest |
| `internal/lab/releasedossier` | lab | lab |
| `internal/lab/releaseguard` | lab | domain, observe, workerquota |
| `internal/lab/reviewfeedback` | lab | cmdoutbox, domain |
| `internal/lab/skewmatrix` | lab | - |
| `internal/lab/soakqual` | lab | - |
| `internal/lab/switchexec` | lab | drainbarrier |
| `internal/lab/verifyexec` | lab | drainbarrier, lab |
| `internal/launchclaim` | dormant | workerquota |
| `internal/launchsettle` | dormant | - |
| `internal/legacyimport` | live | domain, process |
| `internal/lifecycle` | live | deliverytelemetry, domain, ports, reqid, service, sessionartifacts, sessionguard, sessionwrite, structuredreview |
| `internal/lifecyclelog` | live | - |
| `internal/mobilebridge` | live | process |
| `internal/notify` | live | domain, ports |
| `internal/observe` | live | - |
| `internal/observe/activity` | live | domain, observe, ports |
| `internal/observe/artifacts` | live | domain, observe |
| `internal/observe/automations` | live | observe |
| `internal/observe/dependencyresolver` | live | dagmanifest, domain, observe, ports |
| `internal/observe/ownership` | live | - |
| `internal/observe/reaper` | live | domain, observe, ports |
| `internal/observe/scm` | live | cifailure, domain, observe, ports, process |
| `internal/observe/sentryobs` | live | telemetrymeta |
| `internal/observe/trackerintake` | live | domain, httpd, observe, ports, telemetrymeta, workerquota |
| `internal/observe/usage` | live | domain, pricing, service |
| `internal/pkggraph` | unreached | - |
| `internal/ports` | live | cifailure, domain, reviewcontract |
| `internal/presence` | live | - |
| `internal/preview` | live | domain |
| `internal/previewserver` | live | agentlaunch, domain, process |
| `internal/pricing` | live | domain |
| `internal/pricing/catalogsync` | live | pricing |
| `internal/process` | live | - |
| `internal/processalive` | live | process |
| `internal/processidentity` | live | - |
| `internal/procmem` | live | process |
| `internal/providerkeys` | live | process |
| `internal/push` | live | domain, mobilebridge |
| `internal/reactpending` | dormant | - |
| `internal/renderpage` | live | - |
| `internal/reqid` | live | - |
| `internal/review` | live | agentlaunch, domain, pkg, ports, process, providerkeys, reviewadmission, reviewauthority, reviewcontract, reviewledger, session_manager |
| `internal/reviewadmission` | live | domain, reviewcontract, reviewledger |
| `internal/reviewauthority` | live | domain, reviewadmission, reviewcontract, reviewledger |
| `internal/reviewcontract` | live | - |
| `internal/reviewgateway` | live | domain |
| `internal/reviewledger` | live | domain, reviewcontract |
| `internal/reviewreceipt` | live | config, domain, ports, review, reviewcontract, reviewledger |
| `internal/runfile` | live | processalive |
| `internal/service/agent` | live | adapters, domain, httpd, ports, providerkeys, service |
| `internal/service/agentaccounts` | live | adapters, domain, ports, service |
| `internal/service/agentauth` | live | adapters, domain, httpd, process, processalive, providerkeys, service |
| `internal/service/automation` | live | domain, httpd, ports |
| `internal/service/awake` | live | domain, mobilebridge, process |
| `internal/service/browser` | live | browserruntime, domain, httpd |
| `internal/service/chat` | live | attachmentstore, domain, filesnapshot, observe, ports, preview, process, renderpage, service, sessionartifacts, sessionwrite, storage |
| `internal/service/computeruse` | live | httpd, ports |
| `internal/service/cue` | live | domain, httpd, ports, service |
| `internal/service/dependencygraph` | live | dagmanifest, domain, httpd, ports |
| `internal/service/devimport` | live | devimport, httpd |
| `internal/service/drainops` | dormant | bootepoch, drainbarrier |
| `internal/service/fsbrowser` | live | httpd |
| `internal/service/githubapp` | live | ports |
| `internal/service/githubbroker` | live | domain, process, service |
| `internal/service/githubpat` | live | httpd |
| `internal/service/githubreview` | live | service |
| `internal/service/hookprocess` | live | domain, ports, procmem |
| `internal/service/importer` | live | domain, gitdefault, httpd, legacyimport, process |
| `internal/service/linkpreview` | live | httpd, observe, telemetrymeta |
| `internal/service/notification` | live | domain, httpd |
| `internal/service/orderbook` | live | domain, httpd, observe, ports |
| `internal/service/panes` | live | - |
| `internal/service/pr` | live | deliverytelemetry, domain, ports, telemetrymeta |
| `internal/service/project` | live | config, domain, gitdefault, httpd, ports, process, reqid, workerquota |
| `internal/service/report` | live | domain, httpd |
| `internal/service/review` | live | domain, drainbarrier, ports, process, reqid, review, reviewauthority, reviewcontract, reviewledger, reviewreceipt, service, telemetrymeta |
| `internal/service/roadmap` | live | domain, httpd |
| `internal/service/scheduledintake` | live | domain, drainbarrier, httpd, observe, ports, storage |
| `internal/service/session` | live | adapters, caller, cifailure, deliverytelemetry, domain, drainbarrier, gitdefault, httpd, observe, pkg, ports, preview, process, reqid, service, session_manager, sessionartifacts, structuredreview, telemetrymeta, workerquota |
| `internal/service/sessionfork` | live | domain, drainbarrier, ports |
| `internal/service/sessionimport` | live | adapters, domain, httpd |
| `internal/service/sessionsearch` | live | domain, httpd |
| `internal/service/settings` | live | config, domain, httpd, ports |
| `internal/service/shellagent` | live | domain, ports |
| `internal/service/shellterm` | live | adapters, agentlaunch, caller, domain, httpd, ports, service |
| `internal/service/systemcheck` | live | httpd, ports, service, tmuxbin |
| `internal/service/systeminstall` | live | adapters, domain, mobilebridge, observe, ports |
| `internal/service/terminaltitle` | live | cdc, domain, ports |
| `internal/service/usage` | live | domain, httpd, ports, pricing, procmem |
| `internal/session_manager` | live | adapters, agentlaunch, attachmentstore, clienttz, codexops, config, domain, drainbarrier, observe, pkg, ports, process, processalive, providerkeys, service, sessionartifacts, sessionguard, sessiontemp, sessionwrite, skillassets, termtheme, tmuxbin, workerquota |
| `internal/sessionartifacts` | live | domain |
| `internal/sessionguard` | live | domain, ports |
| `internal/sessiontemp` | live | datadirlock |
| `internal/sessionwrite` | live | domain, ports |
| `internal/skillassets` | live | - |
| `internal/storage/sqlite` | live | storage |
| `internal/storage/sqlite/gen` | live | cdc, domain |
| `internal/storage/sqlite/searchtext` | live | - |
| `internal/storage/sqlite/sqlitetest` | unreached | domain, storage |
| `internal/storage/sqlite/store` | live (dormant files: boot_epoch_store.go, command_intent_store.go, drain_admission.go, drain_barrier_store.go, launch_claim_store.go, launch_settlement_store.go, pr_pending_reaction_store.go, task_ledger_store.go) | bootepoch, cdc, cifailure, cmdoutbox, domain, drainbarrier, launchclaim, launchsettle, ports, reactpending, reviewauthority, reviewcontract, reviewledger, service, storage, structuredreview, telemetrymeta, workerquota |
| `internal/structuredreview` | live | domain |
| `internal/telemetrymeta` | live | domain, httpd |
| `internal/terminal` | live | cdc, domain, ports, sessionguard |
| `internal/termtheme` | live | - |
| `internal/testenv` | unreached | - |
| `internal/tmuxbin` | live | - |
| `internal/workerquota` | live | domain |
| `internal/workspacewatch` | live | process |
| `pkg/agentcreds` | live | process |
| `pkg/agentruntime` | live | process |
| `pkg/contract` | live | - |
| `pkg/handoffnote` | live | - |
