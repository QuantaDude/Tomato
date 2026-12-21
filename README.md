# Tomato

Order dispatch and live rider tracking backend made in Golang, with a React front-end which is planned.


## Stack

- Go 1.26+ (the Docker build uses Go 1.27)
- Chi and `net/http`
- PostgreSQL via pgx
- Redis via go-redis (GEO index, ephemeral rider presence, and broker)
- Asynq for background jobs
- Server-Sent Events for order tracking (planned)
- JWT token issue/verification helpers (role authorization 


## Repository layout

```text
cmd/
  api/                 HTTP API entry point
  worker/              Asynq worker entry point
internal/
  config/              Environment configuration
  auth/                JWT claims, signing and verification helpers
  httpapi/             Routes, response format, OpenAPI spec
  dispatch/            Dispatch domain service boundary
  queue/               Queue task definitions
  worker/              Asynq handlers and lifecycle
  platform/
    postgres/           PostgreSQL connection
    redis/              Redis connection
migrations/             Database schema
```
