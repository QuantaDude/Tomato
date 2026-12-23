# Tomato

Order dispatch and live rider tracking backend made in Golang, with a React front-end which is planned.

## Status

Steps 1 and 2 of `docs/MILESTONES.md` are done: auth (register, login, JWT
middleware with role and ownership guards), seeded admin, eval actors, and
the order flow — idempotent creation whose request hash includes the
restaurant, the transition table with role and payment gates, order events.
Development tooling: a deterministic seed (`make seed-dev`) and an HTTPyac
manual suite (`test/manual/`). Steps 3 to 8 build locations, dispatch, payments,
tracking and support on top.

## Stack

- Go 1.26+ (the Docker build uses Go 1.27)
- Chi and `net/http`
- PostgreSQL via pgx (raw SQL, no ORM)
- Redis via go-redis (GEO index, ephemeral rider presence, and broker)
- Asynq for background jobs
- Server-Sent Events for order tracking (planned)
- JWT auth with bcrypt password hashing (role authorization middleware)

## Quick start

```sh
cp .env.example .env
make up            # postgres, redis, api, worker
sh scripts/migrate.sh up
curl localhost:8080/healthz
```

`make verify` runs gofmt, vet, build, `go test -race` and
`scripts/check-comments.sh`. Set `TEST_DATABASE_URL` to also run the
database-backed tests locally; CI does this for every push. Set
`TEST_REDIS_ADDR` (or `REDIS_ADDR`) for the seed integration test's Redis
stage. After `make seed-dev`, the manual API tests in `test/manual/` run
against the local API; see `test/manual/README.md`.

## Development seed

`make seed-dev` fills the local database and Redis with a deterministic,
rerunnable dataset: one admin, three customers, three restaurants, eight
riders with varied capacity, availability, idle time, ignored-offer streaks
and cooldowns, and six order scenarios (unpaid placed, paid placed, accepted,
ready, ready with an assigned rider, delivered). It is separate from
application startup, refuses to run unless `SEED_DEVELOPMENT=true` (the make
target sets it after sourcing `.env`), and is for development and test
databases only.

| Account | Email | Password |
| --- | --- | --- |
| admin | `dev-admin@tomato.local` | `dev-admin` |
| customers | `dev-customer-1..3@tomato.local` | `dev-customer` |
| restaurants | `dev-restaurant-1..3@tomato.local` | `dev-restaurant` |
| riders | `dev-rider-1..8@tomato.local` | `dev-rider` |

Passwords are stored as bcrypt hashes. The hashes use bcrypt's minimum cost
because these are throwaway local accounts with documented passwords (the
same trade-off as the eval actors); never reuse them anywhere real.

Reruns are safe: users and profiles are upserted under stable UUIDs, orders
are created through the real `orders.Service` with fixed idempotency keys
(`dev-seed-*`), transitions go through the real service paths, and
`active_orders` is reconciled from the live assignments, so a rerun — or
manual play in between runs — converges on the same state without
duplicates. Two limitations until their milestones land: order scenarios are
marked paid directly (the payment webhook is Step 3) and the assigned READY
order is assigned directly (dispatch is Step 5). Redis receives the
`riders:geo` GEO entries and `riders:seen` freshness scores for the six
online riders, following the ARCHITECTURE section 6 key scheme; nothing
reads them until rider ingestion and dispatch are implemented.

Reset the local environment when the seed data itself changes:

```sh
make down                  # stop the stack
docker compose down -v     # also drop the postgres volume
make up
sh scripts/migrate.sh up
make seed-dev
```

Without Docker: drop and recreate the `tomato` database, apply the
migrations, then run `make seed-dev` again.

## Repository layout

```text
cmd/
  api/                 HTTP API entry point, admin seeding
  worker/              Asynq worker entry point
  seed/                Development dataset entry point (make seed-dev)
internal/
  config/              Environment configuration
  auth/                JWT, middleware, register/login, admin seeding
  httpapi/             Routes, handlers, error envelope, OpenAPI, eval hooks
  orders/              Order domain (Step 2)
  payments/            Payment domain (Step 3)
  riders/              Rider domain (Step 4)
  dispatch/            Dispatch domain service boundary
  tracking/            Live tracking (Step 6)
  queue/               Queue task definitions
  worker/              Asynq handlers and lifecycle
  seed/                The development dataset itself
  platform/
    postgres/           PostgreSQL connection and withTx
    redis/              Redis connection
migrations/             Database schema
```

API documentation is served at `/docs` (Swagger UI) and `/openapi.yaml`.
