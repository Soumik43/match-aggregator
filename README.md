# Live match aggregator

A Go backend that ingests one live cricket match from two providers and serves one read API. Provider A pushes webhooks that may be repeated, delayed, out of order or corrected. Provider B is polled every 2 seconds and sometimes returns stale data or `503`. The aggregator stores both in SQLite, enforces the sequence, revision and duplicate rules atomically in the database, and serves one score and commentary list from a configured primary provider.

Both providers are mocked with deterministic scripts, so every scenario in the spec replays exactly. [DESIGN.md](DESIGN.md) is the three-page design; [DECISIONS.md](DECISIONS.md) records every decision and the thought process behind it.

**Requirements:** Docker with Compose. Go 1.27+ only to run the tests or binaries outside Docker.

**Fastest way to try it:** run `docker compose up --build -d aggregator mockpoll`, import [the Postman collection](#postman), and run it with the Collection Runner. Every request checks its own result.

## Quick start

```bash
docker compose up --build
```

| Service | Port | What it does |
|---|---|---|
| `aggregator` | 8080 | The service. Receives A's webhooks, polls B, stores both on a Docker volume, serves the client API. |
| `mockpoll` | 8081 | Mock Provider B. Moves through its 6-step timeline, one step every 5 s. |
| `mockpush` | | Mock Provider A. Sends its 8 events one per second, printing what each applied, then exits. |

After about 30 seconds, in another terminal:

```bash
curl -s localhost:8080/matches                                        # innings_break, 11/1, source provider-a
curl -s localhost:8080/matches/match-1001/commentary                  # b1 b2 b3 b4, b2 corrected
curl -s 'localhost:8080/matches/match-1001/score?provider=provider-b' # what B sent: 106/2
```

Stop with Ctrl-C, then `docker compose down -v` to delete the stored data.

## Tests

```bash
go test -race ./...
```

Without Go installed:

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.27 go test -race ./...
```

Tests drive the real HTTP handlers against a real SQLite file and check results through the client API. The mocks' scripts are the fixtures.

| Required case | Test |
|---|---|
| Ordered ingestion | `TestPushWorkedExample`, steps 1–2 |
| Duplicate push delivery | `TestPushWorkedExample` step 3; `TestRepeatedDeliveryIDWithDifferentBodyChangesNothing` |
| Older snapshot after a newer one, late ball still in order | `TestPushWorkedExample`, steps 4–5 |
| Commentary correction | `TestPushWorkedExample` step 6; `TestCommentaryEqualOrLowerRevisionKeepsText` |
| Repeated identical polls | `TestPollScenario` (every step polled twice) |
| Stale poll | `TestPollScenario`, step 3 |
| Provider error keeps the last good state | `TestPollScenario` step 4; `TestPollFailuresWriteNothingAndStayIndependent` |
| Restart against the same database | `TestRestartAgainstTheSameDatabaseKeepsEverything` |

Also covered: concurrent writes, provider precedence, rejected payloads, and the push mock's resends.

## Checking each scenario by hand

1. Start the aggregator and Provider B with B's timer off, and read the score. A has sent nothing, so B serves 98/2:

   ```bash
   POLL_AUTO=0 docker compose up --build -d aggregator mockpoll
   curl -s localhost:8080/matches/match-1001/score
   ```

2. Advance B one step at a time, waiting about 2 s for the next poll, then read the score and commentary again:

   ```bash
   curl -s -X POST localhost:8081/provider/control/next
   ```

   | After step | Expected |
   |---|---|
   | 1, unchanged | Still 98/2, still two balls |
   | 2, newer | 102/2, ball 78 added |
   | 3, stale with a later `asOf` | Still 102/2 |
   | 4, `503` | Still 102/2; `docker compose logs aggregator` shows the error |
   | 5, recovery | 106/2, ball 79 added, ball 77 at revision 2 |

3. Let A push. Step 3 reports `"duplicate":true`; step 5 reports `"snapshotApplied":false,"commentaryApplied":true`. A then serves 11/1 with `b2` reading "out, review stays out":

   ```bash
   docker compose run --rm mockpush
   curl -s localhost:8080/matches/match-1001/commentary
   ```

4. Restart against the same database; nothing changes. Replay A; all 8 events report `"duplicate":true`:

   ```bash
   docker compose restart aggregator
   curl -s localhost:8080/matches
   docker compose run --rm mockpush
   ```

5. Clean up with `docker compose down -v`.

## API

The aggregator listens on port 8080; the client match id is `match-1001`.

| Route | Returns |
|---|---|
| `GET /matches` | Every match: id, status, source, score or `null` |
| `GET /matches/{id}` | One match, same shape |
| `GET /matches/{id}/score` | Status, innings, runs, wickets, overs, `asOf` (provider time), `receivedAt` (ours) |
| `GET /matches/{id}/commentary` | One entry per ball, by sequence, at its newest revision |
| `POST /webhooks/provider-a` | Provider A's webhook |

An unknown id returns `404`. A match with no data yet reads as `scheduled` with a `null` score and empty commentary. The per-match routes accept `?provider=provider-a` or `?provider=provider-b` to read one provider regardless of precedence.

```bash
curl -s localhost:8080/matches/match-1001
curl -s localhost:8080/matches/match-1001/score
curl -s 'localhost:8080/matches/match-1001/commentary?provider=provider-b'
curl -s -X POST localhost:8080/webhooks/provider-a -H 'Content-Type: application/json' -d '{"provider":"provider-a","deliveryId":"manual-1","occurredAt":"2026-10-22T14:05:00.000Z","providerMatchId":"a-match-1001","snapshot":{"sequence":100,"revision":1,"status":"live","innings":1,"runs":120,"wickets":3,"overs":"15.2"},"commentary":{"ballId":"inn1-15.2","sequence":100,"revision":1,"innings":1,"over":15,"ball":2,"text":"Edged and taken at slip."}}'
```

The webhook answers `200` once the data is durably stored, now or earlier; `400` or `422` for a payload it rejects; and a `5xx` or timeout means resend the same `deliveryId`, which is always safe. Full contract: [DESIGN.md](DESIGN.md#push-path).

Provider B's mock on port 8081 serves `/provider/matches/b-match-1001/score` and `/commentary`, shows its step at `GET /provider/control`, and advances with `POST /provider/control/next`.

## Postman

Import [postman/match-aggregator.postman_collection.json](postman/match-aggregator.postman_collection.json). It covers every route, Provider A's webhook and the Provider B mock, and each request carries assertions. Folder 2 replays the spec's worked example and checks what each delivery applies, so run it with the Collection Runner against a database with no Provider A data:

```bash
docker compose down -v && docker compose up --build -d aggregator mockpoll
```

## Running without Docker

In three terminals, from the repository root. The defaults point the three at each other, and the database is written to `./aggregator.db`.

```bash
go run ./cmd/mockpoll -auto 5s
go run ./cmd/aggregator
go run ./cmd/mockpush
```

Any binary lists its flags with `-h`. The aggregator's are `-addr`, `-db`, `-primary` (default `provider-a`), `-provider-b-url` (empty turns polling off) and `-poll-interval` (default `2s`).

## Key decisions

- [SQLite](DESIGN.md#database) with WAL and `synchronous=FULL`: no server, and a webhook `200` means the data is on disk.
- [Rules enforced in SQL](DESIGN.md#concurrency): each is one conditional upsert, correct with any number of concurrent writers.
- [Push deliveries are recorded](DESIGN.md#data-model) with their data, so a repeated `deliveryId` changes nothing.
- [Polling](DESIGN.md#poll-path) handles score and commentary independently; any error writes nothing.
- [Precedence](DESIGN.md#provider-precedence-and-conflicts): the primary (A) serves whenever it has data, otherwise B; never mixed.
- [No cache](DESIGN.md#caching): reads take microseconds. DESIGN.md covers heavy read traffic.

## Assumptions

One seeded match and no API to add more; a match with no snapshot reads as `scheduled`; `occurredAt` and `asOf` are shown but never decide what wins; one process on one machine. The full list is in [DESIGN.md](DESIGN.md#assumptions).

## Project layout

```
cmd/aggregator    the service: flags, database, HTTP server, poller
cmd/mockpush      mock Provider A
cmd/mockpoll      mock Provider B
internal/store    schema, and every sequence, revision and duplicate rule
internal/server   webhook and client API handlers
internal/poller   polls Provider B
internal/mock     scenario fixtures and mock logic, shared with the tests
postman/          Postman collection with assertions
```
