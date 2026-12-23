# Tomato

Order dispatch and live rider tracking backend made in Golang, with a React front-end which is planned.

## Status

Step 1 of `docs/MILESTONES.md` is done: auth (register, login, JWT middleware
with role and ownership guards), seeded admin, eval actors, `make verify`,
and CI with Postgres and Redis. Steps 2 to 8 build the order flow on top.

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
database-backed tests locally; CI does this for every push.

## Repository layout

```text
cmd/
  api/                 HTTP API entry point, admin seeding
  worker/              Asynq worker entry point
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
  platform/
    postgres/           PostgreSQL connection and withTx
    redis/              Redis connection
migrations/             Database schema
```

API documentation is served at `/docs` (Swagger UI) and `/openapi.yaml`.
