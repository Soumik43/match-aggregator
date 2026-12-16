# Live match aggregator

A Go backend that ingests one live cricket match from two providers and serves one read API:

- **Provider A pushes** webhook events, which may be repeated, delayed, out of order or corrected.
- **Provider B is polled** every 2 seconds, and sometimes returns stale data or `503`.

The aggregator stores what both send in SQLite, applies the spec's sequence, revision and duplicate rules atomically in the database, and serves a single score and commentary list using a configured primary provider.

Both providers are mocked with deterministic scripts, so every scenario in the spec can be replayed exactly. [DESIGN.md](DESIGN.md) summarises the design in three pages, and [DECISIONS.md](DECISIONS.md) records every decision with the thought process behind it.

## Requirements

- Docker with Compose, for the demo and for running the tests without Go.
- Go 1.27 or newer, only to run the tests or the binaries outside Docker.

## Quick start

```bash
docker compose up --build
```

This starts three containers:

| Service | Port | What it does |
|---|---|---|
| `aggregator` | 8080 | The service. Receives A's webhooks, polls B, stores both in `/data/aggregator.db` on a Docker volume, and serves the client API. |
| `mockpoll` | 8081 | Mock Provider B. Moves through its 6-step timeline, one step every 5 s. |
| `mockpush` | | Mock Provider A. Sends its 8 webhook events one per second, prints what the aggregator applied for each, then exits. |

After about 30 seconds both scripts have finished. In another terminal:

```bash
curl -s localhost:8080/matches
```

```bash
curl -s localhost:8080/matches/match-1001/commentary
```

Provider A is the primary, so these show A's data: `innings_break` at 11/1, and balls `b1 b2 b3 b4` with `b2` corrected. To see what B sent:

```bash
curl -s 'localhost:8080/matches/match-1001/score?provider=provider-b'
```

To stop, and to delete the stored data:

```bash
docker compose down -v
```

## Running the tests

With Go installed:

```bash
go test -race ./...
```

Without Go, inside the official Go image:

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.27 go test -race ./...
```

Every test drives the real HTTP handlers against a real SQLite file in a temporary directory, and checks results through the client API. The mocks' own scripts are the test fixtures.

| Required case | Test |
|---|---|
| Ordered ingestion | `TestPushWorkedExample`, steps 1 and 2 |
| Duplicate push delivery | `TestPushWorkedExample` step 3, and `TestRepeatedDeliveryIDWithDifferentBodyChangesNothing` |
| Older snapshot after a newer one, with the late ball still in sequence order | `TestPushWorkedExample`, steps 4 and 5 |
| Commentary correction | `TestPushWorkedExample` step 6, and `TestCommentaryEqualOrLowerRevisionKeepsText` |
| Repeated identical polls | `TestPollScenario`: every step is polled twice, and step 1 repeats step 0 |
| Stale poll | `TestPollScenario`, step 3 |
| Provider error leaves the last good state | `TestPollScenario` step 4, and `TestPollFailuresWriteNothingAndStayIndependent` |
| Restart against the same database | `TestRestartAgainstTheSameDatabaseKeepsEverything` |

Also covered:

- concurrent writes (`TestConcurrentWritesStillFollowTheRules`)
- provider precedence (`TestPrimaryServesWheneverItHasData`, `TestPrecedenceFallsBackAndOverrideIsHonoured`)
- rejected payloads (`TestWebhookRejectsWithoutStoring`)
- the push mock's resend behaviour (`internal/mock/mock_test.go`)

## Checking each scenario by hand

This walkthrough steps Provider B manually, then lets Provider A push, then restarts the aggregator.

1. Start the aggregator and Provider B, with B's timer off and without A:

   ```bash
   POLL_AUTO=0 docker compose up --build -d aggregator mockpoll
   ```

2. A has sent nothing, so B serves. Expect `"source":"provider-b"`, 98/2 in 12.4, and balls 76 and 77:

   ```bash
   curl -s localhost:8080/matches/match-1001/score
   ```

   ```bash
   curl -s localhost:8080/matches/match-1001/commentary
   ```

3. Advance B one step at a time. Wait 2 seconds after each step for the next poll, then repeat the two reads above.

   ```bash
   curl -s -X POST localhost:8081/provider/control/next
   ```

   | After step | Expected |
   |---|---|
   | 1, unchanged response | Same as before, still two balls |
   | 2, newer score and new ball | 102/2 in 12.5, ball 78 added |
   | 3, stale score with a later `asOf` | Still 102/2; the stale 95/2 is ignored |
   | 4, `503` | Still 102/2; `docker compose logs aggregator` shows the `503`s |
   | 5, recovery | 106/2 in 12.6, ball 79 added, ball 77 at revision 2 |

4. Let A push its 8 events and watch what each one applied:

   ```bash
   docker compose run --rm mockpush
   ```

   Step 3 reports `"duplicate":true`. Step 5 reports `"snapshotApplied":false,"commentaryApplied":true`: the delayed snapshot is ignored but its ball is kept. A now has data, so it serves:

   ```bash
   curl -s localhost:8080/matches/match-1001
   ```

   ```bash
   curl -s localhost:8080/matches/match-1001/commentary
   ```

   Expect `innings_break` at 11/1, and balls `b1 b2 b3 b4` with `b2` at revision 2 reading "out, review stays out". B's data is still there behind `?provider=provider-b`.

5. Restart the aggregator against the same database, and read again. Everything is unchanged:

   ```bash
   docker compose restart aggregator
   ```

   ```bash
   curl -s localhost:8080/matches
   ```

6. Replay A's whole script. Every event now reports `"duplicate":true`, and nothing changes:

   ```bash
   docker compose run --rm mockpush
   ```

7. Clean up:

   ```bash
   docker compose down -v
   ```

## API

The aggregator runs on port 8080. The match id clients see is `match-1001`.

| Route | Returns |
|---|---|
| `GET /matches` | Every known match: id, status, source, and score (or `null`) |
| `GET /matches/{id}` | One match in the same shape |
| `GET /matches/{id}/score` | Status, innings, runs, wickets, overs, `asOf` (provider time) and `receivedAt` (ours) |
| `GET /matches/{id}/commentary` | One entry per ball, ascending by sequence, at its newest revision |
| `POST /webhooks/provider-a` | Provider A's webhook |

- **Unknown id:** returns `404`.
- **Before any data:** a known match reads as `"status":"scheduled"` with a `null` score and an empty commentary list.
- **Inspecting one provider:** the per-match routes accept `?provider=provider-a` or `?provider=provider-b` to read that provider's data regardless of precedence.

```bash
curl -s localhost:8080/matches
```

```bash
curl -s localhost:8080/matches/match-1001
```

```bash
curl -s localhost:8080/matches/match-1001/score
```

```bash
curl -s localhost:8080/matches/match-1001/commentary
```

```bash
curl -s 'localhost:8080/matches/match-1001/commentary?provider=provider-b'
```

Sending a webhook yourself:

```bash
curl -s -X POST localhost:8080/webhooks/provider-a -H 'Content-Type: application/json' -d '{"provider":"provider-a","deliveryId":"manual-1","occurredAt":"2026-10-22T14:05:00.000Z","providerMatchId":"a-match-1001","snapshot":{"sequence":100,"revision":1,"status":"live","innings":1,"runs":120,"wickets":3,"overs":"15.2"},"commentary":{"ballId":"inn1-15.2","sequence":100,"revision":1,"innings":1,"over":15,"ball":2,"text":"Edged and taken at slip."}}'
```

What the webhook's response codes mean:

| Response | Meaning |
|---|---|
| `200` | Durably stored, now or on an earlier delivery. The body says whether it was a duplicate and which parts were applied. |
| `400` | Invalid payload. Nothing stored; don't resend unchanged. |
| `422` | Unknown `providerMatchId`. Nothing stored. |
| `5xx` or timeout | Resend the same `deliveryId`. Resending is always safe. |

Full contract: [DESIGN.md, Push path](DESIGN.md#push-path).

Provider B mock, on port 8081:

```bash
curl -s localhost:8081/provider/matches/b-match-1001/score
```

```bash
curl -s localhost:8081/provider/matches/b-match-1001/commentary
```

```bash
curl -s localhost:8081/provider/control
```

```bash
curl -s -X POST localhost:8081/provider/control/next
```

## Running without Docker

Each in its own terminal, from the repository root. The defaults line up, and the database is written to `./aggregator.db`.

```bash
go run ./cmd/mockpoll -auto 5s
```

```bash
go run ./cmd/aggregator
```

```bash
go run ./cmd/mockpush
```

### Flags

Run any binary with `-h` to list its flags.

| Binary | Flag | Default | Meaning |
|---|---|---|---|
| `aggregator` | `-addr` | `:8080` | HTTP listen address |
| | `-db` | `aggregator.db` | SQLite database file |
| | `-primary` | `provider-a` | Provider that serves the match whenever it has data |
| | `-provider-b-url` | `http://localhost:8081` | Provider B base URL; empty turns polling off |
| | `-poll-interval` | `2s` | How often to poll Provider B |
| `mockpush` | `-url` | `http://localhost:8080/webhooks/provider-a` | Webhook to send to |
| | `-interval` | `1s` | Pause between events, and between resends |
| `mockpoll` | `-addr` | `:8081` | HTTP listen address |
| | `-auto` | `0` | Advance one step this often; `0` means only `POST /provider/control/next` advances |

## Key decisions

- **[SQLite](DESIGN.md#database)** in WAL mode with `synchronous=FULL`: one file, no server, and a webhook `200` means the data is on disk.
- **[Rules enforced in SQL](DESIGN.md#concurrency):** each rule is one conditional upsert that applies only a strictly newer `(sequence, revision)` or a higher revision. This stays correct with any number of concurrent writers, not just one process.
- **[Push deliveries are recorded](DESIGN.md#data-model)** in the same transaction as their data, so a repeated `deliveryId` changes nothing, even with a different body.
- **[Polling](DESIGN.md#poll-path)** fetches score and commentary independently. Any error writes nothing, and an invalid response is rejected whole.
- **[Precedence](DESIGN.md#provider-precedence-and-conflicts):** the configured primary (A) serves both score and commentary whenever it has data, otherwise B does. The two providers are never mixed.
- **[No cache](DESIGN.md#caching):** reads are microsecond index lookups. DESIGN.md describes the path to heavy read traffic.

## Assumptions

The full list is in [DESIGN.md](DESIGN.md#assumptions). The main ones:

- One match is configured, as seed data; there is no API to add matches.
- A known match with no snapshot yet reads as `scheduled`.
- `occurredAt` and `asOf` are shown but never used to decide which data wins.
- It runs as one process on one machine. Correctness doesn't depend on the single process, but the SQLite file must not be shared across machines.

## Project layout

```
cmd/aggregator    the service: flags, database, HTTP server, poller
cmd/mockpush      mock Provider A
cmd/mockpoll      mock Provider B
internal/store    schema, and every sequence, revision and duplicate rule
internal/server   webhook and client API handlers
internal/poller   polls Provider B
internal/mock     scenario fixtures and mock logic, shared with the tests
```
