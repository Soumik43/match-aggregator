# Design decisions: full record

This file keeps every decision in full: the reasoning, the numbers and the alternatives considered. [DESIGN.md](DESIGN.md) is the short version.

A backend that ingests one live cricket match from a push provider (A) and a polling provider (B), stores what both send in one database, and serves one read API to clients.

## Summary

| Topic | Decision |
|---|---|
| Database | SQLite with a pure-Go driver, WAL and `synchronous=FULL`: one process, one file, no server, and a `200` means the data is on disk. Postgres is the path to several machines. [Details](#database) |
| Data model | Each provider's latest snapshot and per-ball commentary, stored side by side and keyed through a seeded `match_map` from provider ids to `match-1001`. Processed push deliveries are recorded. [Details](#data-model) |
| Concurrency | Every rule is one conditional upsert (`WHERE (seq, rev) > stored`), so it holds for any number of writers. One writer connection with `BEGIN IMMEDIATE`, and a `query_only` reader pool. [Details](#concurrency) |
| Idempotency | A repeated `deliveryId` changes nothing. Older or equal tuples and revisions match 0 rows. A late ball is a plain insert, ordered by `seq` at read time. [Details](#idempotency-case-by-case) |
| Push vs poll | Push commits, then answers `200`; anything else means the provider resends. Poll runs every 2 s, score and commentary independently, and any error writes nothing. [Push](#push-path), [poll](#poll-path), [compared](#push-and-poll-compared) |
| Precedence | The configured primary (A) serves score and commentary whenever it has any data, otherwise B does. Never mixed; every response names its `source`. [Details](#provider-precedence-and-conflicts) |
| Failure recovery | A crash before the commit means the provider resends; after it, the resend is a duplicate. Provider errors leave the last good state in place. [Details](#failure-recovery) |
| Caching | None: reads are index lookups that take microseconds. For heavy reads: ETags, a 1 s CDN, a write-through shared cache guarded by a version, then push to clients. [Details](#caching) |
| First bottleneck | One WAL fsync per commit, under SQLite's single write lock. [Details](#first-bottleneck) |
| Hundreds of matches | Group commit, then one SQLite file per match, then Postgres; reads through the caching steps. [Details](#scaling-to-hundreds-of-live-matches) |
| Single process | Runs as one process, as the spec allows. Correctness does not depend on it, because the rules live in SQL, but the SQLite file must not be shared across machines. [Assumptions](#assumptions) |

## System shape

Three programs in one Go module, `github.com/soumik43/match-aggregator`:

| Program | Role |
|---|---|
| `cmd/aggregator` | Receives Provider A webhooks, polls Provider B, stores both, serves the client API. |
| `cmd/mockpush` | Mock Provider A. Replays a scripted timeline of webhook events to a configured URL. |
| `cmd/mockpoll` | Mock Provider B. Serves `/provider/matches/{id}/score` and `/provider/matches/{id}/commentary` from a scripted timeline. |

The mocks reach the aggregator only over HTTP, as real providers would. A slow, repeating or failing provider is then a real network condition, not a function call. All three binaries build into one Docker image, and Compose picks which one each service runs.

Considered and rejected:

- **One binary with subcommands.** One artifact, but no real gain: one Dockerfile already builds all three.
- **Mocks as goroutines inside the aggregator.** Simpler to start, but a provider outage becomes a fake, and the boundary this assignment is about disappears.

The Provider B poller is a goroutine inside the aggregator. A separate process would add one more thing to run and nothing else. Webhook handlers and the poller therefore write to the database concurrently. The store handles that with conditional writes; correctness does not depend on keeping them apart.

### Package layout

```
cmd/aggregator    wiring: config, database, HTTP server, poller
cmd/mockpush      thin main: runs the push scenario
cmd/mockpoll      thin main: serves the poll scenario
internal/store    schema, and the only code that applies sequence, revision and duplicate rules
internal/server   HTTP handlers: webhook and client read API
internal/poller   polls Provider B and hands results to the store
internal/mock     embedded scenario fixtures, push sender, poll handler; shared with the tests
```

Every ordering and duplicate rule lives in `internal/store`, so there is one place to read and test them. There are no repository interfaces or domain layers, since each would have a single implementation. HTTP uses the standard library router (`net/http` method and path patterns, Go 1.22+), with no framework.

## Database

SQLite, in WAL mode, with `synchronous=FULL`.

Why SQLite:

- The spec allows one process and one database. SQLite runs inside that process, with no server to start.
- Tests need nothing running. Each test opens its own temporary file, and the restart test closes the file and opens it again.
- It has the one statement the rules depend on, an atomic conditional upsert (`INSERT ... ON CONFLICT DO UPDATE ... WHERE`), plus indexes to read commentary in sequence order.

Postgres was considered first, for scale and distributed correctness:

- several aggregator instances on different machines writing to one database
- many concurrent writers using row locks, instead of SQLite's single write lock
- room for hundreds of live matches and heavy read traffic

A SQLite file is safe across processes on one machine, but not across machines. The current requirement is one match, one process and one machine, and the spec favours the smaller system, so SQLite is the choice for now. The conditional upserts are written the same way in both, so moving to Postgres later means changing the driver and connection, not rewriting the rules.

Driver: `modernc.org/sqlite`, written purely in Go. The Docker build then needs no C compiler, unlike `mattn/go-sqlite3`, which needs CGO. It is somewhat slower, which does not matter at about 500 balls per match.

Set through the connection string. `synchronous` and `busy_timeout` apply per connection, so every connection sets them; `journal_mode=WAL` is stored in the file, so the writer sets it once:

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = FULL;
PRAGMA busy_timeout = 5000;
```

`busy_timeout` makes a second writer wait up to 5 s for the write lock instead of failing at once.

### Durability: what a commit promises

`write()` only puts data in the OS page cache, in RAM. `fsync` forces it to the physical disk and returns once it is there. If the app crashes, the OS still flushes the page cache and nothing is lost. If the power goes or the kernel crashes, the page cache is gone.

WAL and `synchronous` are separate guarantees:

- **WAL gives consistency.** Commits append to a separate log, and an incomplete tail is ignored on restart, so the database is never half-written (with `synchronous` at `NORMAL` or `FULL`).
- **`synchronous` decides durability:** whether a commit that has already returned survives a power cut.

| Mode | fsyncs per commit | After a power cut |
|---|---|---|
| WAL + `NORMAL` | 0, deferred to checkpoint | Consistent, but the last commits can be gone |
| WAL + `FULL` | 1, the WAL append | Every returned commit is there |
| Rollback journal + `FULL` | 2 to 3 (journal, database file, journal reset), with scattered writes | Every returned commit is there |

WAL + `NORMAL` is the common default, and it is not acceptable here. We return `200` after the commit, so a commit lost in a power cut is a delivery the provider will never resend. WAL is what makes `FULL` cheap: each commit is one sequential append and one fsync, with no undo copy, and checkpoints later batch the copy into the main file. WAL also lets readers keep reading during a write, which suits a read-heavy API.

Caveats:

- `fsync` is only as honest as the disk. Some drive write caches acknowledge early.
- On macOS, plain `fsync` does not flush the drive's own cache. SQLite has `PRAGMA fullfsync` for that; we leave it off. Docker on a Mac adds a VM layer on top.
- The reviewer's restart test is a process restart, which this survives in every setup above. Power-loss durability is a production property.

Cost: one fsync per commit, which is the first bottleneck (see below). If it ever matters, the answer is group commit, not dropping to `NORMAL`.

## Data model

### `match_map`: provider match id to client match id

Each provider names the match its own way, and nothing in the payloads links the two names. `match_map` records that link:

| provider | provider_match_id | match_id |
|---|---|---|
| `provider-a` | `a-match-1001` | `match-1001` |
| `provider-b` | `b-match-1001` | `match-1001` |

- The key is `(provider, provider_match_id)`, so two providers that happen to reuse the same id string for different matches stay distinct.
- Every incoming message is looked up by `(provider, providerMatchId)` before anything is written. With no row, the message is rejected with a `4xx` instead of creating a match nobody configured.
- The rows are seed data inserted at startup, which the spec allows. There is no API to add matches.
- `match_map` doubles as the list of known matches. `GET /matches` and the unknown-match check both read it, so there is no separate `matches` table.

### Tables

| Table | One row per | Key | Holds |
|---|---|---|---|
| `match_map` | provider match | `(provider, provider_match_id)` | client `match_id` |
| `snapshots` | match and provider | `(match_id, provider)` | latest applied `seq`, `rev`, `status`, `innings`, `runs`, `wickets`, `overs` |
| `commentary` | match, provider and ball | `(match_id, provider, ball_id)`, plus an index on `(match_id, provider, seq)` | newest applied `rev`, `seq`, `innings`, `over_no`, `ball_no`, `text` |
| `deliveries` | processed push delivery | `(provider, delivery_id)` | arrival time |

- **Providers are stored side by side.** Every row carries `provider`, so A and B never overwrite each other. Which one clients see is decided at read time, so changing the precedence rule touches no stored data.
- **Times.** `source_time` holds `occurredAt` or `asOf` exactly as sent; it is returned to clients and never compared. `received_at` is our own clock, for reasoning about lag.
- **`overs` is text,** stored and returned unchanged.
- **Schema and seed** live in one embedded `schema.sql`, run at startup with `CREATE TABLE IF NOT EXISTS` and `INSERT OR IGNORE`. There is no migration tool.

### Snapshots: latest only

One row per provider per match, replaced only by a strictly newer `(seq, rev)`. History is not kept, because the read API only needs the current scoreboard. An append-only snapshot history would allow auditing and replaying long chains of corrections; that is left as a described extension.

### Storing and finding commentary

Commentary needs two lookups: find a ball by `ballId` to apply a correction, and list balls in `sequence` order.

- **Option A:** an in-memory slice sorted by sequence, with binary search. Finding is O(log n), but inserting a late ball mid-list is O(n), and there is no lookup by `ballId`.
- **Option B:** add a map keyed by `ballId`. Corrections are O(1) to find, but a map has no order, so two structures must be kept in sync.
- **Chosen: the database.** A primary key on `(match_id, provider, ball_id)` and an index on `(match_id, provider, seq)` give both lookups out of the box (B-tree, O(log n), n around 500 per match). `match_id` is part of the key because a `ballId` like `inn1-12.4` is only unique within one match. Unlike either in-memory option, it also survives a restart.

The database index is the built-in answer to the map-versus-binary-search question. The first real bottleneck is the durable write, not the lookup.

A higher revision replaces every field of the row (`text`, `seq`, `innings`, `over_no`, `ball_no`), since the newest revision is the provider's latest statement about that ball. An equal or lower revision changes nothing.

### Deliveries

The snapshot and revision rules already make a replayed message harmless. They miss one case: the same `deliveryId` arriving with a different body, for example a provider bug that resends `d2` carrying snapshot `(5, 1)`. The tuple rules would apply it, but the spec says a repeated `deliveryId` must leave state unchanged. Recording each `(provider, deliveryId)` guarantees that.

The delivery row and the data it carries are written in one transaction. Otherwise a crash between the two would record the delivery without its data, and the provider's retry would then be dropped as a duplicate.

The raw payload is not stored. Nothing would read it, and the spec asks for a common model.

## Concurrency

Correctness comes from the database, not from Go. Each rule is one atomic statement:

```sql
INSERT INTO snapshots (...) VALUES (...)
ON CONFLICT (match_id, provider) DO UPDATE SET seq = excluded.seq, rev = excluded.rev, ...
WHERE (excluded.seq, excluded.rev) > (snapshots.seq, snapshots.rev);
```

Commentary uses the same shape with `WHERE excluded.rev > commentary.rev`.

A Go mutex was the alternative. It is correct inside one process, but every process has its own mutex, so two aggregator instances, an overlapping deploy or a separate poller process would race again. The conditional upsert is no more code and stays correct across processes. The service runs as one process, as the spec allows, but its correctness does not depend on that.

### Serialized is not ordered

Two webhooks carrying `(5,1)` and `(6,1)` arrive together, and either can commit first.

| Commit order | Without the `WHERE` | With the `WHERE` |
|---|---|---|
| `(6,1)`, then `(5,1)` | ends on `(5,1)`, wrong | `(5,1)` changes 0 rows, ends on `(6,1)` |
| `(5,1)`, then `(6,1)` | ends on `(6,1)` | ends on `(6,1)` |

### SQLite's single writer

SQLite allows one writer at a time per database file, in WAL mode too. WAL lets readers run during a write (they see the last committed state), but two writes never run in parallel. Postgres differs: a server manages row-level locks, so writes to different rows run in parallel.

Webhook handlers and the poller can write at the same moment. The aggregator opens two connection pools on the same file:

- **Writer pool, one connection.** Writers queue for it in Go, so no writer in this process ever sees `SQLITE_BUSY` ("database is locked"). Its transactions start with `BEGIN IMMEDIATE`, taking the write lock up front: a plain `BEGIN` that reads and then writes can get `SQLITE_BUSY` immediately, without honouring `busy_timeout`.
- **Reader pool, several connections, `query_only`.** With WAL, reads never wait for the writer. Read transactions stay deferred, so they never take the write lock, and `query_only` stops a bug from writing through them.
- **`busy_timeout = 5000` on every connection,** as a safety net for another process on the same machine, such as a second aggregator during an overlapping deploy.

The single writer connection is there for liveness, so that no request fails with "database is locked". It is not what makes the result correct; the conditional upsert is.

Rejected:

- **`SetMaxOpenConns(1)` for everything.** Reads would wait behind every write and its fsync, which wastes WAL.
- **One shared pool relying on `busy_timeout`.** It works, but a blocked writer sleeps and retries on a backoff with no queue order. And making `BEGIN IMMEDIATE` the default for one pool would make read transactions take the write lock too.

Why one writer is fine here: each write holds the lock for about 1 to 5 ms, mostly the one WAL fsync, which allows roughly hundreds to over a thousand commits per second depending on the disk. The load is one match: a few push messages per second plus one poll every second or two. The headroom is orders of magnitude.

Serialized writes are also easier to reason about. The conditional upsert is still what enforces the rules, so it carries over unchanged to a database with parallel writes.

### Transaction boundaries

| Path | One transaction covers | Why |
|---|---|---|
| Push webhook | delivery row, snapshot upsert, commentary upsert | All or nothing, so a crash never records a delivery without its data |
| Poll score | the single snapshot upsert | One statement is already atomic |
| Poll commentary | every item in one response | One fsync instead of one per ball, and the response is applied fully or not at all |

### Idempotency, case by case

| Case | What stops it changing state |
|---|---|
| Same `deliveryId` again, any body | The `deliveries` insert conflicts, so the whole message is skipped |
| Older or equal snapshot (late, retried, stale poll) | The snapshot `WHERE` matches 0 rows |
| Equal or lower commentary revision (retry, unchanged poll) | `WHERE excluded.rev > rev` matches 0 rows |
| A ball arriving late | A plain insert. Order comes from the `seq` index at read time, so nothing is reshuffled. |

## Push path

`POST /webhooks/provider-a`. The provider is named in the path, and the body's `provider` field must match it. A generic `/webhooks/{provider}` was not worth it for a single push provider.

```
1. read body (capped at 1 MB), decode JSON           → 400 if malformed
2. validate fields                                   → 400 if invalid
3. look up match_map (provider-a, providerMatchId)   → 422 if unknown
4. BEGIN IMMEDIATE on the writer connection
     insert delivery, ON CONFLICT DO NOTHING         → 0 rows: COMMIT, 200 duplicate
     upsert snapshot   (if present)
     upsert commentary (if present)
   COMMIT, fsync included                            → 500 if it fails
5. 200, reporting what was applied
```

Nothing is written before step 4, so a rejected message never touches the database.

### What the response means

| Response | Meaning | Provider should |
|---|---|---|
| `200` | Durably stored, now or on an earlier delivery | Move on |
| `400` | Malformed or invalid: bad JSON, missing `deliveryId` or `providerMatchId`, wrong `provider`, neither `snapshot` nor `commentary`, bad field values. Nothing stored. | Not retry; the payload needs fixing |
| `422` | Valid, but this `providerMatchId` is not configured. Nothing stored. | Not retry |
| `5xx` or timeout | Not stored, or unknown | Retry with the same `deliveryId` |

`422` is kept apart from `400` because "the payload is broken" and "this match is not configured" are different problems for whoever reads the logs.

The `200` body says what happened to each part, which also makes the worked example visible in the mock's output:

```json
{"deliveryId":"d5","duplicate":false,"snapshotApplied":false,"commentaryApplied":true}
{"deliveryId":"d2","duplicate":true,"snapshotApplied":false,"commentaryApplied":false}
```

### Crashing around the acknowledgement

The aggregator commits first, fsync included, and only then responds `200`.

| Crash point | Provider sees | What happens on retry |
|---|---|---|
| Before the commit | No `200` | The same `deliveryId` arrives again and is processed as new |
| After the commit, before the `200` | No `200` | The `deliveryId` is already stored, so nothing changes and the retry gets `200` |

`200` means "durably stored, now or earlier". No `200` means "retry with the same `deliveryId`", and a retry is always safe.

Rejected: `202 Accepted` with a background queue. A crash before processing would lose a message already acknowledged, unless the queue were durable, and a durable queue on this machine would be the same database again.

### Validation

Reject what would corrupt state; do not validate cricket.

- **Checked:** `deliveryId` non-empty, `status` one of the five values, `revision` at least 1, counts not negative, `overs` and `ballId` non-empty, and required numbers present (a missing JSON number would otherwise decode as `0`).
- **Not checked:** wickets ≤ 10, `over` and `ball` against `overs`, and the format of `occurredAt`, which is stored as sent and never compared.
- **Unknown extra fields are ignored,** so a provider adding a field does not break ingestion.

Not built: webhook signatures, an HMAC header proving the sender. The spec needs no auth; in production this would come first.

## Poll path

Every 2 s (`-poll-interval`), and once at startup, the poller runs `PollOnce` for each `provider-b` match in `match_map`. `-provider-b-url` points it at the provider; an empty value turns polling off.

```
GET {B}/provider/matches/{id}/score        ok → validate → upsert snapshot (one statement)
GET {B}/provider/matches/{id}/commentary   ok → validate → upsert all items (one transaction)
any error                                  → log, write nothing
```

- **Interval.** A ball is bowled roughly every 30 to 40 s, so 2 s feels live without hammering the provider. `time.Ticker` drops ticks when a poll runs long, so slow polls never pile up.
- **Score and commentary are independent.** Each is fetched and applied on its own, so a commentary failure never holds back a newer score, and a failed score call never holds back new balls.
- **Errors** (`503`, timeout, refused connection, malformed JSON) are logged and nothing is written. The database still holds the last good state, which the read API keeps serving. The next cycle is the retry.
- **The HTTP client has a 2 s timeout.** Go's default client never times out, so one hung provider would otherwise stall the poller for good.
- **Invalid responses are rejected whole,** using the push validation plus a check that `provider` and `providerMatchId` match the request. Skipping only the bad items would keep commentary flowing, but it would hide provider bugs.
- **Unchanged and stale responses need no special code.** The tuple rules turn them into no-op upserts, so an identical poll never adds a second copy of a ball, and a stale snapshot with a fresh `asOf` still loses.
- **Shutdown** cancels the poller's context. An in-flight request is abandoned and an open transaction rolls back.

Tests call `PollOnce` directly against a fake Provider B, so they never wait on the ticker.

Not built: exponential backoff for a provider that stays down, and per-provider health (last success, last error). Health tracking would be the first step towards automatic failover.

## Push and poll compared

| | Push (A) | Poll (B) |
|---|---|---|
| Who starts it | Provider | Us, every 2 s |
| Duplicate detection | `deliveryId`, then the tuple rules | Tuple rules only; there is no message id |
| On failure | Provider retries when it gets no `200` | We skip the cycle; the next cycle retries |
| Who sees the failure | Provider, through the status code | Us, through logs |
| Latency | As soon as it is sent | Up to one interval |
| Commentary shape | One ball per message | The full list in every response |
| Atomic unit | One message | One response; score and commentary separately |

## Failure recovery

| Failure | What happens |
|---|---|
| Process crash or kill | Every acknowledged message was committed and fsynced first, and WAL discards an unfinished transaction on restart. A message caught mid-flight got no `200`, so the provider resends it and it is processed once. |
| Restart | The schema uses `CREATE TABLE IF NOT EXISTS` and the seed `INSERT OR IGNORE`, so reopening the same file keeps every score, status, ball and processed delivery. Tested. |
| Clean shutdown (SIGTERM, Ctrl-C) | The HTTP server finishes in-flight webhooks, the poller stops and any open transaction rolls back, then the database closes. |
| Provider A stops sending | The last good A state keeps being served. There is no failover (see precedence). |
| Provider B errors or times out | Nothing is written, the last good B state stays, and the next cycle retries. Score and commentary fail independently. |
| Invalid message or response | Push: `400` or `422`, nothing stored and the delivery not recorded, so a corrected resend is still accepted. Poll: the whole response is rejected and logged. |
| Database error | Push gets `500`, so the provider resends. Reads get `500`. |

## Provider precedence and conflicts

**Rule:** the configured primary provider (`-primary`, default `provider-a`) serves both the score and the commentary whenever it has any data stored for the match. Otherwise the other provider serves both. Every response names the provider in a `source` field.

- **Never mixed.** Providers number sequences and `ballId`s independently (the same ball is sequence 42 at A and 76 at B), so a mixed view can contradict itself, for example A's 4/0 next to B's over-13 commentary. A whole snapshot comes from one provider, so status, innings, runs, wickets and overs always belong together.
- **A is primary** because a push arrives as soon as something happens, while polling lags by up to one interval.
- **Deterministic.** The choice depends only on what is stored, never on arrival timing.
- **Consequence:** if A has sent snapshots but no commentary yet, clients see A's score and an empty commentary list, even when B has balls stored. Mixing would be worse.
- **Both providers are always stored,** so changing the primary is a config change and a restart, with no data migration.
- **During a primary outage** the last good primary state keeps being served, which the spec allows.

Considered and rejected:

- **Latest arrival wins.** It flips between providers, the score goes backwards whenever B lags, and the result depends on timing.
- **Most progress wins** (compare innings, overs, runs):
  - It needs a cricket ordering. Runs stay flat on wickets and dot balls, the second innings restarts at 0, and `overs` is an opaque string.
  - It prefers uncorrected data. If A corrects 102/2 to 98/2 and B still says 102/2, the wrong score wins. An upward typo from either provider wins until the other passes it.
  - It flaps whenever one provider is briefly ahead, and commentary swaps wholesale with it: different text, numbering and gaps. A client fetching "balls after sequence 42" breaks, because 42 means nothing in B's numbering.
  - It still needs a tie-break, which is a primary anyway.

  Its one real benefit, B taking over when A dies, is better delivered by explicit failover.
- **Mixing fields or merging commentary across providers.** It can produce a scoreboard neither provider published, and sequences from two providers cannot be interleaved.

Not built: automatic failover. Switch to the secondary only when the primary has not updated for, say, 30 s while the secondary has, and switch back only after the primary has been healthy for a while, so it does not flap. It depends on whether a provider is alive, not on its values, so corrections and typos cannot trigger it. Switching to a lagging secondary can make the score step backwards once.

## Read API

The spec's suggested routes, unchanged:

| Route | Returns |
|---|---|
| `GET /matches` | Every known match as a summary: id, status, source, score or `null` |
| `GET /matches/{id}` | One match summary |
| `GET /matches/{id}/score` | Status, innings, runs, wickets, overs as flat fields |
| `GET /matches/{id}/commentary` | One entry per ball, ascending by `sequence`, newest applied revision |

- **Precedence** is applied to every response, and `source` names the provider. On the per-match routes, `?provider=provider-a` or `?provider=provider-b` overrides it. This is an inspection aid: in the full demo A always has data, so B's stored state would otherwise never be visible. Overriding to a provider with no data yet returns that provider with a `null` score and empty commentary.
- **Times.** `asOf` is the provider's timestamp, shown and never compared. `receivedAt` is our clock. The gap between them is the ingestion lag.
- **Commentary** returns the full list with each ball's `revision`, so a client can see a correction. There is no pagination at about 500 balls per match. A cursor by sequence would also break if the source ever switched, since sequences are per provider.
- **One read transaction per request** on the reader pool, so the source choice and the data come from the same moment, even if A's first message lands mid-request.

| Situation | Response |
|---|---|
| Unknown match id | `404 {"error":"match not found"}` |
| Known match, no snapshot yet | `200` with `"status":"scheduled"` and a `null` score |
| Known match, no balls yet | `200` with `"items": []` |
| Database error | `500 {"error":"..."}` |

`404` only ever means "wrong id", never "not yet", so a client polling before the match starts gets `200 scheduled`. Reporting a match with no snapshot as `scheduled` is an assumption.

## Caching

Nothing is cached. A read is an indexed lookup on a local file that takes microseconds, and WAL lets reads run alongside writes. For one match, a cache would only add ways to serve stale data.

For heavy read traffic, in order of effort:

1. **HTTP validators.** An `ETag` from `(source, seq, rev)` lets polling clients get `304 Not Modified` instead of the full body.
2. **A CDN with a 1 s TTL.** Every client wants the same few bytes, and the CDN merges simultaneous misses into one origin request. The origin sees about one request per second per edge location, whatever the client count, at the cost of at most 1 s of staleness.
3. **A write-through read model.** After each commit, recompute the match's served view (precedence applied) and write it to a shared cache such as Redis. Stateless read servers serve only from the cache. The database stays the source of truth and rebuilds the cache if it is lost.
4. **Push instead of polling.** The same after-commit event feeds Server-Sent Events or WebSockets, so clients stop polling altogether.

Rules for the write-through cache:

- **Database first, cache second.** Updating the cache first would show clients a score that a failed commit or a crash never stored.
- **Guard the cache with a per-match version,** bumped in every write transaction, and set the cache only when the version is newer. Writers can finish out of order: writer 1 commits `(5,1)`, writer 2 commits `(6,1)` and sets the cache, then writer 1's late cache write would put `(5,1)` back. This is the same race as in Concurrency.
- **A TTL is only a safety net.** A TTL bounds staleness, not ball frequency. A 60 s TTL alone would show a score up to a minute old, and corrections and status changes arrive at any time. Write-through keeps the cache current, so the TTL matters only if an update is lost.
- **The cache must be shared, not in-process.** On one machine the database is not the limit; the HTTP serving capacity of one process is. Scaling reads means many read servers, and per-process caches would each need every write broadcast to them.

## Mock providers

Both mocks replay embedded JSON fixtures holding the exact wire bodies, so the fixture is the timeline and nothing is random. The fixtures and the mock logic live in `internal/mock`, so tests replay the same files and run the poll mock in-process with `httptest`.

### Provider A (push)

Steps 1 to 6 are the spec's worked example word for word. Steps 7 and 8 add cases the spec describes but does not put in its table.

| Step | Delivery | Exercises | Score after | Commentary after |
|---|---|---|---|---|
| 1 | `d1` (1,1) 4/0, b1 | ordered delivery | 4/0 | b1 |
| 2 | `d2` (2,1) 4/1, b2 | ordered delivery | 4/1 | b1 b2 |
| 3 | `d2` again | repeated `deliveryId` | 4/1 | unchanged |
| 4 | `d4` (4,1) 10/1, b4 | out of order: b4 before b3 | 10/1 | b1 b2 b4 |
| 5 | `d3` (3,1) 8/1, b3 | delayed older snapshot | 10/1 | b1 b2 b3 b4 |
| 6 | `d5` (4,1) again, b2 rev 2 | commentary correction | 10/1 | b2 text replaced |
| 7 | `d6` (4,2) 11/1, snapshot only | genuine score correction | 11/1 | unchanged |
| 8 | `d7` (5,1) `innings_break`, snapshot only | status change | `innings_break` | unchanged |

The mock sends one step per `-interval` (default 1 s) to `-url` and prints the aggregator's per-part response. Like a real provider, it resends the same body after a `5xx`, a timeout or a refused connection, and logs and moves on after a `4xx`. That also covers Docker startup order: if the aggregator is not up yet, the mock keeps retrying. It exits when the script ends.

### Provider B (poll)

The mock serves the current step until told to move on: `SetStep(n)` in tests, `POST /provider/control/next` by hand, or `-auto=5s` in the Docker demo. `GET /provider/control` shows the current step. After the last step it stays there.

Rejected: advancing one step per GET (a read with side effects, so a reviewer's `curl` would shift the timeline) and advancing on a clock (which step the poller sees would depend on timing, so tests would be flaky).

| Step | Score endpoint | Commentary endpoint | Exercises |
|---|---|---|---|
| 0 | (15,1) 98/2 | balls 76, 77 | first good state |
| 1 | same body | same body | unchanged response |
| 2 | (16,1) 102/2 | adds ball 78 | newer score, new commentary item |
| 3 | (14,1) 95/2, `asOf` later than step 2 | same as step 2 | stale response that must lose despite its fresh timestamp |
| 4 | `503` | `503` | temporary error; the last good state stays |
| 5 | (17,1) 106/2 | adds ball 79, ball 77 rev 2 | recovery, and a poll-side correction |

## Testing

- **Through the outermost layer.** Tests drive the real HTTP handlers against a real SQLite file in a temporary directory, and assert only through the read API.
- **Same fixtures as the mocks.** Push tests POST the push scenario's bodies in order and check the state after every step. Poll tests run the poll mock in-process with `httptest` and call `PollOnce`, so nothing waits on a timer.
- **Restart** is tested by closing the store and opening the same file again with a fresh handler.
- **Concurrency** is tested by posting 50 shuffled snapshots and ball revisions at the same moment, plus one delivery id 20 times, and checking that the newest snapshot and revision win and exactly one copy is processed. Tests run with `-race`.
- Standard library `testing` only.

Every binary is configured with command-line flags (`-h` lists them), which Compose passes in `command:`.

## First bottleneck

The durable write. Every commit waits for one WAL fsync while holding SQLite's single write lock, so commits per second are bounded by the disk's fsync rate. Lookups are O(log n) index reads and are not the limit.

## Scaling to hundreds of live matches

All matches share one write lock. In order of effort:

1. **Group commit:** batch several messages into one transaction, so one fsync covers many, and acknowledge them after it commits.
2. **One SQLite file per match,** so matches never share a lock.
3. **Postgres,** for row-level locking and several aggregator instances, with the same SQL.

Reads scale separately, through the steps in Caching: validators, a short-TTL CDN, a write-through shared cache, and push to clients.

## Assumptions

- One match, configured as seed data: `a-match-1001` and `b-match-1001` both map to `match-1001`. There is no API to add matches.
- A known match with no snapshot yet is reported as `scheduled`.
- `occurredAt` and `asOf` are stored as given and are never parsed or compared.
- A `ballId` is unique per provider within one match, and Provider A sends at most one ball per message, as in the spec's payload.
- Provider B returns its full commentary list every time; there is no cursor.
- Sequence numbers are non-negative integers and revisions start at 1. Anything else is rejected.
- Commentary `text` is stored as given, including an empty string.
- If the primary has only a score or only commentary, the other part is empty rather than borrowed from the other provider.
- One process on one machine. Correctness does not depend on the single process, but the SQLite file must not be shared across machines, since network file systems do not give SQLite safe locking.
- No authentication, as the spec allows.
