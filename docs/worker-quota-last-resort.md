# OpenCode free-model last-resort worker pool

Opt-in emergency pool for automatic worker admission. Default routing is unchanged when unset.

Enable (requires `AO_WORKER_QUOTA_FAILOVER=1` with AGY and Codex routes in the primary/fallbacks):

```
AO_WORKER_QUOTA_LAST_RESORT='{"routes":[{"harness":"opencode","model":"opencode/<model>-free"}],"projects":["<project-id>"]}'
```

- Selected only when AGY **and** Codex routes are both configured and every configured route has fresh, confirmed quota exhaustion. Unknown/stale evidence, reserve floors, unready routes, busy workers or one exhausted model never open the gate.
- Routes must be OpenCode models with an explicit `-free` suffix (fail closed); the allowlist is operator-configured because free availability changes. Verify current IDs with `opencode models` before configuring.
- Only projects listed in `projects` (approved for third-party processing) are eligible; `*` is rejected.
- A rate-limited free route cools down (reported reset, default 15m, max 24h). If none is available the spawn defers normally. A free-route session that hits quota is parked, never re-switched.
- Recovery of either pool returns new dispatches to normal routing; running sessions are not killed.
- Review and merge gates are unchanged.

Smoke test (manual, not run in CI): `opencode run --format json --model opencode/<model>-free "say ok"` from a scratch directory and confirm no billing prompt.
Benchmark success rate, latency, rework and reviewer cost before any production activation; that needs operator approval.
