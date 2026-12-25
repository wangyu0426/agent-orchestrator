# Local wire protocol

[Decision brief](README.md) · [Design, ADR V2-4](design.md#adr-v2-4--record-intent-before-acting-and-reconcile-uncertainty) · [Delivery graph](delivery.md)

**Status: defined and tested, not in use.** `backend/internal/lab/compatwire` implements this contract, and no running component imports it. Nothing sends these frames. The Chat host's JSON-line control protocol and the PTY host's framed protocol are unchanged and remain the only protocols in use. There is no listener, method routing, storage or public API here.

This is a private protocol between AO processes on one machine. The transport must authenticate the peer before the first frame. The protocol then checks that the peer is who the transport said it was. It does not authenticate anyone itself.

## Frames

A frame is `[type: 1 byte][length: 4 bytes, big-endian][payload]`. Every payload is one JSON object.

| Type | Message | Payload limit |
| --- | --- | --- |
| `0xA1` | Hello | 64 KiB |
| `0xA2` | Hello rejection | 4 KiB |
| `0xA3` | Request | 512 KiB (inline body at most 256 KiB, canonical) |
| `0xA4` | Reply | 16 KiB |

A receiver checks the type and length before it allocates. After any framing error it closes the connection, because the stream position is lost.

The header matches the legacy PTY host's, so that host skips these unknown types and keeps working. The type bytes cannot begin JSON text, so a legacy Chat host drops the connection without touching its provider. One byte is enough to tell the protocols apart, and `IsFrame` peeks at it without consuming it. A sender should still choose the protocol from the host's descriptor, not by probing.

## Canonical JSON and digests

Senders emit canonical JSON. Receivers accept any formatting but compute digests over the canonical form:

* no insignificant whitespace, and object keys sorted by their UTF-8 bytes;
* integers only, within ±(2^53−1), with no `-0`, fraction or exponent;
* strings escape only `"`, `\` and control characters, using `\b \t \n \f \r` where they exist and lowercase `\u00xx` otherwise;
* no Unicode normalization;
* duplicate keys, invalid UTF-8, unpaired surrogate escapes, trailing data and nesting beyond 32 levels are errors.

Sorting is by bytes, not UTF-16 units, so this is not RFC 8785.

A digest is `sha256:` plus lowercase hex of SHA-256 over a domain line and the canonical bytes. The domains are `ao-local-wire/v1/body\n`, `ao-local-wire/v1/reference\n` and `ao-local-wire/v1/operation\n`.

## Hello and negotiation

Each side sends one hello: the initiator first, then the responder. It carries `hello_version` (1), `role`, `peer_role`, `instance_nonce` (32 lowercase hex digits, new for each process instance), `build_digest`, and:

* `protocols`: minor ranges, one per major;
* `capabilities` and `schemas`: named level ranges, with levels starting at 1;
* `mandatory`: capabilities the peer must understand and the selection must include;
* `tested`: the exact combinations of protocol, capabilities and schemas this build has been tested with.

The roles are `controller`, `chat_host`, `pty_host`, `scm_poller` and `deploy_executor`. Every channel joins `controller` to one of the others.

Overlapping ranges are necessary but not sufficient. The selection is the highest tuple that appears **exactly** in both `tested` lists and includes every mandatory capability of both sides. Tuples are ordered by protocol version. Ties go to more capabilities, then to the higher level at the first differing name, then to the same rule for schemas. Both sides compute the same result, so there is no separate selection message.

If a schema is declared by both sides with disjoint ranges, negotiation fails. If only one side declares it, it is absent from any shared tuple, and a consumer that needs it must check the selected tuple or use a mandatory capability.

Unknown hello fields are ignored so that a newer build can add optional ones. A new **requirement** must be a mandatory capability, because that is what older readers reject. Field names are lowercase ASCII, and `null` is not allowed.

A handshake has a deadline of at most 5 seconds, or sooner if the caller's context ends.

## Requests

| Field | Rule |
| --- | --- |
| `protocol` | Must equal the selected version. |
| `method`, `method_version` | Required. This protocol does not route or interpret them. |
| `sender` | Role and nonce. Must match the peer bound by the handshake. |
| `request_id` | Required. Identifies one transmission. |
| `trace_id`, `causation_id` | Optional. |
| `effect_id` or `observation_id` | Exactly one. Stays the same across retries. |
| `subject`, `expected_revision` | The target, and the revision it was decided against. The revision is optional here; a method may require it. |
| `authority` | Store incarnation and boot epoch. Must equal the receiver's own values. |
| `attempt`, `controller_generation` | Optional. A consumer checks these against its own state. |
| `stream`, `sequence` | Both or neither. A consumer enforces the order. |
| `deadline_unix_ms` | Required. Judged by the receiver's clock and expired once reached. |
| `requires` | Capabilities this request depends on. Each must be in the selected tuple. |
| `payload_digest` | Digest of `body` or `reference`. |
| `body` or `reference` | Exactly one. A reference has `id`, `digest` and `size`. |

Unknown request and reply fields are errors, because the exact version has already been agreed.

The **operation digest** covers method, method version, effect or observation ID, subject, expected revision, attempt and payload digest. It leaves out what a retry may change: request, trace and causation IDs, authority, generation, stream position, deadline and sender.

`Admit` checks a request in this order: message shape, protocol, sender, required capabilities, payload digest, authority, recorded status, deadline. It changes nothing. Recorded status comes before the deadline so that a late retry of finished work gets its real status.

* Same ID and same operation digest: return the recorded status and do not act again.
* Same ID and a different operation digest: reject.
* Recorded status cannot be read: `unknown`, which means hold.

`Admit` is not a fence. A consumer that mutates must repeat the authority, deadline and recorded-status checks in the transaction that claims the operation.

## Outcomes

| Outcome | Meaning |
| --- | --- |
| `accepted` | Durably recorded, not yet proven applied. Carries the operation digest. |
| `applied` | Done. Carries the operation digest and a receipt. |
| `stale` | Expired, or sent under another authority. |
| `incompatible` | Malformed, oversized, truncated, or not negotiable. |
| `busy` | Try later. May carry `retry_after_ms`. |
| `denied` | Wrong role or peer, or a digest mismatch or conflict. |
| `unknown` | The receiver cannot tell. Hold and reconcile. |

Every outcome except `accepted` and `applied` carries a `code`. A code this build does not recognize is allowed and the outcome governs. An unrecognized outcome is an error with class `unknown`. A rejection says only that this request changed nothing, not that an earlier request for the same operation did not. These outcomes are internal and do not change any HTTP response.

## Conformance vectors

`backend/internal/lab/compatwire/testdata/conformance/` holds JSON vectors for canonical JSON, frames, negotiation, requests and replies. Each vector has a name, inputs, and either the expected result or the error code. The request and reply vectors run in the session negotiated by the first negotiation vector.

The generations `N-1`, `N` and `N+1` in the vectors are synthetic. They test the negotiation rules. They do not certify any AO release pair, host or provider.

## Adopting it

A component that adopts this protocol should ship the reader first and enable a sender only after the oldest supported peer can read it. It must keep the legacy protocol for hosts that are already running. Removing the package today affects nothing, since nothing uses it and it stores no data.
