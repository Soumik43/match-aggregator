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
