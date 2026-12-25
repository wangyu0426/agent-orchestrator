# POLL result: optional local GitHub poller (#197)

Status: implemented disabled. Nothing in the daemon constructs the poller; the
embedded path is the default, the shadow baseline and the fallback. This is an
isolation experiment, and the evidence below does not argue for enabling it.

## What exists

`backend/internal/lab/observe/scmpoller` on top of the OBSERVE job contract
(`scmjobs`):

- **Transport**: one job per connection over a Unix socket (directory `0700`,
  socket `0600`), 4-byte length prefix, 8 MiB cap, strict JSON (unknown fields
  and trailing data rejected). Kernel peer uid (`SO_PEERCRED`) is checked by the
  server before it reads and by the client before it sends. Off Linux every peer
  is rejected, so those platforms stay embedded. No TCP port, no generic proxy,
  no database or credential path: the poller only receives a `scmjobs.Job`.
- **Source generation**: a client speaks for one generation. `Listen` refuses a
  socket a live source answers on; `Controller.Attach` refuses a second active
  generation. Results are validated by `scmjobs.CheckResult` (echo, operation
  shape, cross-repo, stale pinned head, page-size bound, stalled or forged
  continuation); the adapter also stops a listing that repeats a token.
- **Back-pressure**: bounded in-flight and queued jobs (`ErrQueueFull`); a
  provider rate limit starts a cooldown from its retry hint during which the
  poller is not called.
- **Controller**: per-scope `embedded` (default) -> `shadow` (embedded answers,
  poller compared and discarded) -> `isolated` (opt-in). Only `github/*` scopes
  can leave embedded, and isolation needs clean shadow evidence and a healthy
  source. Health counts transport/validation failures only, never provider
  outcomes.
- **Rollback**: `Fallback`/`Upgrade` revoke the generation first (in-flight
  answers are discarded), then the scope reads embedded, then every subject the
  poller answered is passed to `Refresh` (the whole scope if tracking
  overflowed). Automatic fallback is off unless `AutoFallback` is set. A reverted
  scope must earn shadow evidence again.

## Measurement

Same fake provider for both, `go test -bench . -benchtime=3000x` on an i7-11700
(Linux), one `fetch_pull_requests` job:

| Path | ns/op | allocs/op |
| --- | --- | --- |
| Embedded (baseline) | ~1,400 | 2 |
| Isolated, serial | ~204,000 | 74 |
| Isolated, 8 in flight | ~100,000 | 79 |

The transport adds ~0.2 ms per job (new connection, peer check, JSON both ways),
~150x the in-process cost but small next to a GitHub round trip (tens to
hundreds of ms), which is not modelled. Isolation therefore buys process-level
fault containment at a latency cost that is negligible for polling, and costs
operational surface: a second process, a socket, generation lifecycle and a
re-shadow after every upgrade.

## Decision

Keep embedded as default. The experiment is a tested option; shipping it
enabled needs an owner decision, real-provider shadow data, and a daemon wiring
card (credential delivery to the poller is deliberately not part of this one).

## Not done

- Daemon wiring, a poller entry point, and a systemd/launchd unit (the
  `operator-gateway` unit is the packaging precedent).
- Real-provider shadow comparison and rate-limit behaviour under load.
