# Design

A Go service that ingests one live cricket match from a push provider (A) and a polling provider (B), stores both in SQLite, and serves one read API.

**PS. This is the short version. [DECISIONS.md](DECISIONS.md) records every decision that I've taken (with the triage of LLM) and the actual thought process behind it breaking it down step by step, and the approaches weighed for each, why each was chosen, and why the others were rejected.**

## System shape

Three binaries in one module: `aggregator` (webhook, poller, read API), `mockpush` (Provider A) and `mockpoll` (Provider B). The mocks reach the aggregator only over HTTP, so a failing provider is a real network condition. The poller is a goroutine inside the aggregator. Every ordering and duplicate rule lives in one package, `internal/store`.

## Database

SQLite in WAL mode with `synchronous=FULL`, through the pure-Go `modernc.org/sqlite` driver.

- The spec needs one process and one database, and SQLite needs no server. Tests open a temporary file, and a restart is reopening it.
- It has the one feature the rules depend on: an atomic conditional upsert (`INSERT ... ON CONFLICT DO UPDATE ... WHERE`).
- `synchronous=FULL` fsyncs the WAL on every commit, so a webhook `200` means the data is on disk, even through a power cut. `NORMAL` could lose commits that were already acknowledged, and the provider would never resend them.
- Postgres was the alternative, for several instances on several machines. The upserts are written the same way in both, so moving is a driver change, not a rewrite.

## Data model

| Table | One row per | Key |
|---|---|---|
| `match_map` | provider match | `(provider, provider_match_id)`, mapping to the client `match_id` |
| `snapshots` | match and provider | `(match_id, provider)`: the latest applied snapshot |
| `commentary` | match, provider and ball | `(match_id, provider, ball_id)`, indexed on `(match_id, provider, seq)` |
| `deliveries` | processed push delivery | `(provider, delivery_id)` |

- `match_map` is seed data mapping `a-match-1001` and `b-match-1001` to `match-1001`. A message for an unmapped match is rejected.
- Both providers are stored side by side and never overwrite each other. Which one clients see is decided at read time.
- Only the latest snapshot per provider is kept. Commentary keeps one row per ball at its newest revision. The primary key finds a ball for a correction and the index lists balls in order, both in O(log n), and unlike an in-memory map or sorted slice the data survives a restart.
- `deliveries` catches the one case the tuple rules miss: the same `deliveryId` resent with a different body. It is written in the same transaction as the data it carries.

## Concurrency

Each rule is one atomic statement, so it holds however many writers there are:

```sql
INSERT INTO snapshots (...) VALUES (...)
ON CONFLICT (match_id, provider) DO UPDATE SET ...
WHERE (excluded.seq, excluded.rev) > (snapshots.seq, snapshots.rev);
```

Commentary uses `WHERE excluded.rev > commentary.rev`. A Go mutex would only protect one process; this stays correct across processes. The service runs as one process, as the spec allows, but its correctness does not depend on that.

SQLite allows one writer at a time. The aggregator uses one writer connection, whose transactions start with `BEGIN IMMEDIATE`, and a separate `query_only` reader pool that WAL never blocks. The single writer only prevents "database is locked" errors; the `WHERE` is what keeps results correct. One transaction covers a whole webhook, or a whole polled commentary list.

## Idempotency

| Case | Why state does not change |
|---|---|
| Same `deliveryId`, any body | The `deliveries` insert conflicts, so the message is skipped |
| Older or equal snapshot: late, retried, or a stale poll | The snapshot `WHERE` matches 0 rows |
| Equal or lower commentary revision | The commentary `WHERE` matches 0 rows |
| A late ball | A plain insert; reads order by `seq` |

## Push path

`POST /webhooks/provider-a` validates the payload, looks up the match, then records the delivery and applies the snapshot and ball in one transaction. It commits, fsync included, before responding.

| Response | Meaning | Provider should |
|---|---|---|
| `200` | Stored durably, now or on an earlier delivery; the body says what was applied | Move on |
| `400` | Invalid payload; nothing stored | Fix it rather than resend it |
| `422` | Unknown `providerMatchId`; nothing stored | Not resend |
| `5xx` or timeout | Not stored, or unknown | Resend the same `deliveryId` |

A crash before the commit means no `200`, so the provider resends and the message is processed once. A crash after the commit but before the `200` means the resend is recognised as a duplicate and gets `200`. A resend is always safe.

## Poll path

Every 2 s, and once at startup, the poller fetches score and commentary for each Provider B match.

- Score and commentary are fetched and applied independently, so a failure in one never holds back the other.
- A `503`, timeout or bad JSON writes nothing. The last good state keeps being served, and the next cycle retries. The HTTP client has a 2 s timeout, so a hung provider cannot stall polling.
- An invalid response is rejected whole, including a response for a different match.
- Unchanged and stale responses need no special code: the tuple rules make them no-ops, so a stale snapshot with a later `asOf` still loses.

| | Push (A) | Poll (B) |
|---|---|---|
| Duplicate detection | `deliveryId`, then the tuple rules | Tuple rules only |
| On failure | Provider resends after no `200` | We skip the cycle; the next one retries |
| Latency | Immediate | Up to one interval |
| Commentary | One ball per message | The full list every time |

## Provider precedence and conflicts

The configured primary (`-primary`, default `provider-a`) serves both score and commentary whenever it has any data for the match; otherwise the other provider serves both. Every response names its `source`, and `?provider=` reads one provider directly.

- A is primary because a push arrives immediately, while polling lags.
- The two are never mixed. Providers number sequences and ball ids independently, so a mixed view could contradict itself.
- The choice depends only on stored data, never on timing.
- Rejected: "latest arrival wins" flips between providers and can step the score backwards. "Most progress wins" needs cricket logic, prefers uncorrected data, and swaps whole commentary lists back and forth.

Not built: automatic failover, switching to B when A has been silent for, say, 30 s, with hysteresis so it does not flap.

## Failure recovery

| Failure | Result |
|---|---|
| Crash or kill | Acknowledged messages were committed first, and WAL drops unfinished transactions. Unacknowledged ones are resent by the provider. |
| Restart | Same file, same state; the schema and seed are idempotent. Tested. |
| Shutdown | In-flight webhooks finish, the poller stops, the database closes. |
| Provider A silent | The last good A state is served. |
| Provider B error | Nothing written; the last good state is served and the next cycle retries. |
| Invalid input | Push: `400` or `422`, and the delivery is not recorded. Poll: the response is rejected and logged. |
| Database error | Push gets `500`, so the provider resends. |

## Caching

None. A read is an indexed lookup on a local file that takes microseconds, and a cache would only add ways to serve stale data. For heavy reads, in order:

1. `ETag`s, so polling clients get `304 Not Modified`.
2. A CDN with a 1 s TTL, which merges simultaneous misses into one origin request.
3. A write-through shared cache, updated after the commit and guarded by a per-match version, so writers that finish out of order cannot regress it.
4. Pushing updates to clients over Server-Sent Events or WebSockets instead of client polling.

## First bottleneck

The durable write: each commit waits for one fsync while holding SQLite's single write lock. Lookups are not the limit.

## Hundreds of live matches and heavy reads

- **Writes:** group commit (several messages, one fsync), then one SQLite file per match, then Postgres for row-level locks and several instances.
- **Reads:** the caching steps above, with many stateless read servers behind a shared cache.

## Assumptions

- One match, configured as seed data; no API adds matches.
- A known match with no snapshot reads as `scheduled`.
- `occurredAt` and `asOf` are shown but never compared.
- A `ballId` is unique per provider within one match.
- If the primary has only a score or only commentary, the other part is empty rather than borrowed from the other provider.
- One process on one machine. The SQLite file must not be shared across machines.

The mock scenarios and the test-to-requirement mapping are in the [README](README.md).
