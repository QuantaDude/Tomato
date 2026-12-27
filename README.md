<p align="center">
  <img src="frontend/static/assets/tomato-gopher.svg" alt="A blue gopher hugging a tomato" width="200">
</p>

<h1 align="center">Tomato Live</h1>

<p align="center">
  Order dispatch and live rider tracking in Go, with an HTMX web frontend.
</p>

## Live

| What | Where |
| --- | --- |
| Web app | <https://app.roop-dev.space> |
| Admin console | <https://app.roop-dev.space/admin> |
| API | <https://roop-dev.space> (`/healthz` liveness, `/readyz` readiness) |
| API docs | <https://roop-dev.space/docs> (Swagger UI), [raw spec](https://roop-dev.space/openapi.yaml) |

The API accepts browser requests from both origins (`CORS_ALLOWED_ORIGINS`).

## Features

- **Auth:** register and login with JWT, role and ownership guards, a seeded admin.
- **Orders:** idempotent creation, a status transition table with role and payment gates, and an event history.
- **Payments:** an HMAC-signed webhook over `<t>.<raw body>` with a 300 s window. An identical replay answers `{"duplicate":true}`, a reused event id with a different payload answers 409, and paying a cancelled order records `REFUND_REQUIRED`.
- **Riders:** location pings go to a Redis geo index. Riders silent for 60 s are left out of searches.
- **Dispatch:** an asynq worker offers each ready order to nearby riders, with offer expiry, an ignore cooldown and a reconciler as a safety net. A ready order older than `DISPATCH_MAX_WAIT` (1 h) is no longer dispatched and waits for an operator.
- **Live tracking:** Server-Sent Events with an ETA on every event.
- **AI support:** `POST /api/support/ask` answers "where is my order?" and "why is it late?".
- **Web frontend:** customer and admin pages.

### Bonus features

Each is on by default and has its own switch. None changes how assignment or capacity is enforced.

| Feature | Switch | What it does |
| --- | --- | --- |
| Rate limiting | `RATE_LIMIT_ENABLED` | Per user: 100 requests/s, and 20/min on `support/ask`. Per IP: `login` (with email) and `register` only. Eval actors, the webhook and docs are not limited. Refusals carry `Retry-After`. If Redis is down, requests are allowed. |
| Surge awareness | `SURGE_ENABLED` | When at least 5 orders are waiting within 8 km and they outnumber the free rider slots in the normal dispatch radius, the search widens, up to 10 km. Starts and stops are logged. Admins can read it at `GET /api/admin/surge?lat=&lng=`. |
| Batching | `BATCHING_ENABLED` | A rider with one accepted, not yet picked up order is offered a second one first if the kitchens are within 500 m, the drops within 2 km and neither ETA grows by more than 8 minutes. A rider holding any order is never offered one whose drop is farther than 2 km from theirs. |

With batching, riders and admins see the full stop sequence. Customers and restaurants see only their own stops and how many come first.

## Quick start

```sh
cp .env.example .env
make up                                             # postgres, redis, api, worker
curl localhost:8080/healthz
docker compose --profile web up -d --build web      # optional: web on 127.0.0.1:8081
```

Migrations run automatically when the API or worker starts.

**Without Docker:** run `make api` and `make worker`. Both read `.env`, and real environment variables win.

**One process:** set `RUN_WORKER=true` to run the dispatch worker inside the API.

## Live order tracking

```sh
curl -N -H "Authorization: Bearer <token>" \
  http://localhost:8080/api/orders/<order-id>/track
```

The stream sends a `snapshot` first, then `assigned`, `location` and `status` events. Each carries the order id, the status and the ETA (`eta`, `eta_seconds`, `eta_minutes`). It sends a heartbeat every 15 s and closes after `DELIVERED` or `CANCELLED`.

Browser `EventSource` cannot set headers, so it can pass `?access_token=` instead. Use that only in browsers: proxies and access logs often record full URLs.

## AI support

Customers only, with questions up to 2000 characters. Gemini reads real order data through tools bound to the caller's JWT, so it cannot see other customers' orders. Calls use `store: false`, an 8 s deadline and at most 4 tool rounds.

If the model fails, gives an unusable answer or `LLM_API_KEY` is empty, a fixed template answers with the real status, ETA and delay reason.

Delay reasons come from rules, not the model: `PAYMENT_PENDING`, `RESTAURANT_SLOW_TO_ACCEPT`, `KITCHEN_DELAY`, `NO_RIDER_AVAILABLE`, `RIDER_OFFLINE`, `TRAVEL_DELAY`, `NOT_LATE`, `UNKNOWN`. Admins can list late orders at `GET /api/admin/delays` (up to 100).

## Deployment

Outside `APP_ENV=development` or `test`, the API refuses to start with the example JWT secret or the default admin password.

Behind a reverse proxy, set these in `.env`:

```sh
TRUSTED_PROXIES=172.30.0.1   # for a proxy running on the Docker host
WEB_COOKIE_SECURE=true       # when the web app is served over HTTPS
```

Without `TRUSTED_PROXIES`, every visitor shares the proxy's address, so they also share the per-IP limits. The Compose network is pinned to `172.30.0.0/24`. Restart with:

```sh
docker compose --profile web down
docker compose --profile web up -d --build
```

Drop `--profile web` if you don't run the web app. For SSE buffering and proxy examples, see [`frontend/README.md`](frontend/README.md).

## Load and race simulation

`cmd/simulator` tests a running deployment over HTTP and injects failures on purpose. It exits 1 if any invariant breaks.

```sh
make simulate                                                                                         # 100 riders, 200 orders, 2 min
go run ./cmd/simulator --riders 100 --orders 300 --duration 2m --base-url https://roop-dev.space     # the graders' load
```

The target needs `EVAL_ENABLED=true` and a dispatch worker. Each run prints its seed, and `--seed` repeats it. Other flags set the base URL, timeout, rider capacity, webhook secret, ignore and late rates, and how many SSE streams to follow.

**What it injects:** ignored offers, accepts 35 s late, doubled accepts and creates, accepts of another rider's offer, replayed webhooks and bad signatures.

**What must hold:**

- No order is accepted by two riders, and no rider exceeds capacity.
- Every order is created, paid and delivered before `--timeout`.
- Every request gets a response, with no 5xx.
- Followed SSE streams reach `DELIVERED` and close.

Add `--database-url` to also check the database: one accepted offer per order, rider counters matching the orders and offers, and no rider over capacity. Without it these checks are reported as skipped. For a remote deployment, reach Postgres through an SSH tunnel.

## Development

### Checks

`make verify` runs gofmt, vet, build, the race tests (`go test -p 1 -race`) and `scripts/check-comments.sh`. Set `TEST_DATABASE_URL` and `REDIS_ADDR` to include the integration tests. Keep `-p 1`: test packages share Redis databases.

### Seed data

`make seed-dev` loads a repeatable local dataset: users, riders and six orders in different states.

| Role | Email | Password |
| --- | --- | --- |
| Admin | `dev-admin@tomato.local` | `dev-admin` |
| Customers | `dev-customer-1..3@tomato.local` | `dev-customer` |
| Restaurants | `dev-restaurant-1..3@tomato.local` | `dev-restaurant` |
| Riders | `dev-rider-1..8@tomato.local` | `dev-rider` |

These are throwaway accounts. The seed runs only with `SEED_DEVELOPMENT=true` (the make target sets it), a non-production `APP_ENV`, a local database and a matching `SEED_ALLOWED_DATABASE`.

| Command | Use |
| --- | --- |
| `make ping-riders` | Keeps seeded riders online while you test dispatch. Without it they go stale within a minute. |
| `make reset-seed-dev` | Restores the seeded orders after manual testing. Other records are untouched. |

The manual HTTP tests are in [`test/manual/`](test/manual/README.md).

To start over with an empty database:

```sh
docker compose down -v       # deletes the postgres and redis volumes
make up
sh scripts/migrate.sh up
make seed-dev
```

## Stack

- Go 1.26+ (the Docker build uses 1.27), Chi and `net/http`
- PostgreSQL with pgx (raw SQL, no ORM)
- Redis with go-redis, and Asynq for background jobs
- JWT auth with bcrypt password hashing
- Google Gen AI Go SDK (Interactions API)
- `html/template`, HTMX, Alpine.js and Leaflet, embedded with `go:embed`

## Repository layout

```text
cmd/
  api/            HTTP API
  worker/         dispatch worker
  simulator/      load and race test
  seed/           development dataset
  ping-riders/    keeps seeded riders online
frontend/         web app: cmd/web, internal/, templates/, static/
internal/
  auth/  orders/  payments/  riders/
  dispatch/  surge/  route/  geo/  tracking/
  support/  ratelimit/  httpapi/
  config/  queue/  worker/  platform/
  seed/  sim/
migrations/       database schema
test/manual/      HTTPyac suite
```

## More docs

- [`ARCHITECTURE.md`](ARCHITECTURE.md): design and configuration reference
- [`docs/DECISIONS.md`](docs/DECISIONS.md): assumptions and trade-offs
- [`frontend/README.md`](frontend/README.md): web app and reverse proxy setup

## Credits

The Go gopher was designed by Renée French and is used under the [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/) license. See [`frontend/README.md`](frontend/README.md).

Released under the [MIT License](LICENSE).
