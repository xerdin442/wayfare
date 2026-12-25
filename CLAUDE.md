# CLAUDE.md

Guidance for Claude Code when working in this repo. See [`README.md`](README.md) for features, endpoints and local setup.

## Git and PR workflow

- Never add Claude as a contributor in a commit message or PR. No `Co-Authored-By`, session link or "Generated with" line, and never commit under a Claude name or email.
- Write commit messages as `type: lowercase summary`, with no full stop. Types: `feat`, `fix`, `update`, `chore`, `refactor`, `test`, `docs`. Backend commits take a scope: `feat(backend): ...`. PR titles use the same style.
- Name the branch after the work: `feat/`, `update/`, `fix/` or `chore/`. Never `claude/...`.
- Commit in small chunks before opening the PR.
- Open one PR per slice of work, then stop for review. The owner merges, and the next slice starts when they ask for it.
- The owner re-signs commits and force-pushes before merging. Fetch before every push. If the branch was rewritten, sync to the remote version first and never overwrite it.

## Commands

```bash
go build ./...
go vet ./...
go test ./...
go test -race ./services/api-gateway/...   # after touching WebSocket code
gofmt -l .                                 # should print nothing
make compile-proto                         # after editing proto/
docker compose up -d --build               # full stack, needs .env
```

Build, vet and test must pass before a commit. Unit tests need no running infrastructure.

## Architecture

Single Go module (`github.com/xerdin442/wayfare`) with five services:

| Service | Owns |
| --- | --- |
| `services/api-gateway` | REST API, WebSockets, JWT auth, payment webhook ingress, `gateway_queue` and `analytics_queue` consumers |
| `services/trip` | Fare preview, trip lifecycle, `trip_update_queue`; collections `regions`, `pricing`, `ride_fares`, `trips` |
| `services/driver` | Driver auth and profile, matching, balances and payouts, `assign_driver_queue` and `driver_update_queue`; collection `drivers` |
| `services/rider` | Rider auth and profile; collection `riders` |
| `services/payment` | Checkout, webhook settlement, transfers, `payment_queue`; collection `transactions` |

- The gateway calls services over gRPC. Services talk to each other through RabbitMQ.
- Code used by more than one service lives in `shared/`.
- Service layout: `cmd/main.go` does the wiring, `internal/service` holds gRPC methods, `internal/infra/repository` holds Mongo access, `internal/infra/events` holds queue handlers, `internal/infra/tasks` holds cron jobs, and `internal/secrets` loads env vars. The rider service has no `infra/`; its repository is `internal/repository`.

## Go conventions

- Keep Mongo queries in repositories. Services and handlers never touch a collection directly.
- New consumers of a repository should depend on a small interface declared where it is used, so tests can stub it.
- Wrap errors with context: `fmt.Errorf("failed to publish driver update: %w", err)`. Lowercase, and `%w` rather than `%v`.
- Put errors shared across packages in `shared/util/errors.go` and match them with `errors.Is`.
- Log with zerolog and structured fields (`.Err(err).Str("trip_id", id)`). Use `log.Ctx(ctx)` in gateway HTTP handlers. Reserve `log.Fatal` for startup.
- Run long-lived work in the `errgroup` in `cmd/main.go` and stop it when the root context is cancelled. Use a fresh timeout context for cleanup.
- Create cron schedulers with `scheduler.New`, which uses Lagos time, and register every job with `scheduler.SingleRun` so each run executes on one replica.
- Comments explain why, not what.

## API and gRPC

- gRPC methods return `status.Error` with a specific code. Database and other internal errors become `codes.Internal` with `"internal server error"`.
- Gateway handlers start a span with `h.cfg.Tracer.Start`, record failures with `tracing.HandleError`, and map gRPC codes to HTTP statuses.
- Validate request bodies with struct tags and return `util.FormatValidationErrors` on failure.
- On authenticated routes, take user identity and role from the token, never from the request body, query string or a WebSocket message.
- Edit `proto/*.proto`, never `shared/pkg/`, and commit the regenerated code with it. Say in the PR which services must be redeployed together.

## Messaging

- Declare queues, routing keys and payload types in `shared/messaging/helper.go`.
- Publish through `MessageBus` with the JSON payload inside `AmqpMessage{Data: ...}`, and decode with `messaging.DecodePayload`.
- Handlers must be idempotent, because messages can be delivered more than once.
- Return an error to retry. Wrap it in `messaging.Permanent` when a retry can't help, which sends it straight to the dead-letter queue.
- Notify a connected user by publishing to `GatewayExchange` with the routing key `user.<id>`.

## Data and money

- Store money as `int64` kobo. Convert to naira only for analytics, with `decimal.New(kobo, -2)`, and for provider APIs that expect naira, such as Flutterwave.
- Write int64 fields with `int64(0)`, not a bare `0`, which Mongo encodes as int32.
- Validators and indexes live in `shared/models/init_mongo.go`. Update them with the model. Only the service that owns a collection calls its `Create...Collection` function; other services use `db.Collection(...)`.
- Change trip status only through `UpdateTrip`, which checks the allowed previous statuses. Apply side effects such as crediting a driver only when it reports the update as applied.
- Use a single atomic Redis command for locks and one-time claims (`SET NX`, `GETDEL`), and give locks a TTL.

## Testing

- Add a regression test with each bug fix where feasible.
- Use the standard `testing` package with hand-written stubs next to the code under test. Use `miniredis` for Redis.
- Name tests after the behaviour: `TestHandleDriverUpdateCashRecordsOnlyCommission`.
- Unit tests don't cover live Mongo, RabbitMQ, ClickHouse or the payment providers. Say so in the PR when a change depends on them.

## Configuration and secrets

- Load env vars in each service's `internal/secrets`, and add new ones to `.env.example` with a placeholder.
- Never commit `.env` or real keys, and never log passwords, tokens or full payment payloads.
- `AGENTS.md` is a local, gitignored work queue. When it is available, tick finished items with a one-line note, but don't commit it.
