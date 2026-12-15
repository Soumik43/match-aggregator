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
