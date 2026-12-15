# Design

A backend that ingests one live cricket match from a push provider (A) and a polling provider (B), stores what both send in one database, and serves one read API to clients.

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
cmd/mockpush      scripted webhook sender
cmd/mockpoll      scripted Provider B server
internal/store    schema, and the only code that applies sequence, revision and duplicate rules
internal/server   HTTP handlers: webhook and client read API
internal/poller   polls Provider B and hands results to the store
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

Set when the database is opened:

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

### The webhook acknowledgement

The aggregator commits first, fsync included, and only then responds `200`.

| Crash point | Provider sees | What happens on retry |
|---|---|---|
| Before the commit | No `200` | Same `deliveryId` arrives again and is processed as new |
| After the commit, before the `200` | No `200` | The `deliveryId` is already stored, so nothing changes and the retry gets `200` |

`200` means "durably stored, now or earlier". No `200` (timeout, dropped connection, `5xx`) means "retry with the same `deliveryId`". A retry is always safe.

Caveats:

- `fsync` is only as honest as the disk. Some drive write caches acknowledge early.
- On macOS, plain `fsync` does not flush the drive's own cache. SQLite has `PRAGMA fullfsync` for that; we leave it off. Docker on a Mac adds a VM layer on top.
- The reviewer's restart test is a process restart, which this survives in every setup above. Power-loss durability is a production property.

Cost: one fsync per commit is the first throughput limit. If it ever matters, the next step is group commit (several webhooks in one transaction, one fsync, acks after it), not dropping to `NORMAL`.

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
