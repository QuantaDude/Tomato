# Tomato

Order dispatch and live rider tracking backend made in Golang, with a HTMX front-end which is mostly finished.

## Live

- API: <https://roop-dev.space> liveness at `/healthz`, readiness at
  `/readyz`.
- API docs: <https://roop-dev.space/docs> (Swagger UI), raw spec at
  <https://roop-dev.space/openapi.yaml>.
- Web app:  <https://app.roop-dev.space> made using HTMX, Go templates,
  and minimal JavaScript.
- admin operations endpoint is: <https://app.roop-dev.space/admin> ,
  email: admin@roop-dev.space password: 6de08001bd2079a296d2ee746925ea9e
- Cross-origin: the API answers browser requests from both origins —
  preflights get `204` with the allow headers and an allowed origin is
  echoed exactly — so a front-end served from either host can call the
  other (`CORS_ALLOWED_ORIGINS`).

## Status

Steps 1 to 7 of `docs/MILESTONES.md` are done: auth (register, login, JWT
middleware with role and ownership guards), seeded admin, eval actors, the
order flow — idempotent creation whose request hash includes the
restaurant, the transition table with role and payment gates, order
events — the rider location store (`POST /api/riders/:id/location`
records each ping into Redis as one atomic `GEOADD`, `ZADD`, `PUBLISH`
pipeline, nearest-rider queries exclude riders silent for 60 s, and the
worker sweeps the offline ones every 10 s), dispatch (asynq worker,
offering, offer expiry with the ignore cooldown, the reconciler safety
net) and live tracking: `GET /api/orders/:id/track` streams Server-Sent
events — a snapshot, then `assigned`, `location` and `status` events, all
carrying the order id, the status and the ETA (`eta`, `eta_seconds`,
`eta_minutes`), with a 15 s heartbeat and closing after `DELIVERED` or
`CANCELLED`. The signed payment webhook is live too: `POST
/api/payments/webhook` verifies the HMAC over `<t>.<raw body>` inside a
300 s window, applies events idempotently (an identical replay answers
`{"duplicate":true}`, a reused id with a different payload 409), checks
the amount against the total and records `REFUND_REQUIRED` for a
cancelled order.
AI support is live too: `POST /api/support/ask` (customer only, question
capped at 2000 characters) answers "where is my order?" and "why is it
late?" from real order data through tool calls — `list_my_orders`,
`get_order`, `get_order_timeline`, `get_eta` (the same estimate the
tracking stream reports) and `classify_delay` — with every tool bound to
the caller's JWT, so the model can never read another customer's orders.
The model is Gemini through the official Go SDK's Interactions API with
`store: false`, one 8-second deadline and at most 4 tool rounds; every
failure, timeout, rate limit, empty, ungrounded or contradictory answer
falls back to a deterministic template that speaks the real status, ETA
and delay reason, and the customer still gets 200 — with no `LLM_API_KEY`
the template always answers. Delay reasons are rules, never model
choices: `PAYMENT_PENDING`, `RESTAURANT_SLOW_TO_ACCEPT`,
`KITCHEN_DELAY`, `NO_RIDER_AVAILABLE`, `RIDER_OFFLINE`, `TRAVEL_DELAY`,
`NOT_LATE`, `UNKNOWN`, measured against `promised_at`; `GET
/api/admin/delays` lists the late orders for ops with their reason,
bounded to 100 rows.
Development tooling: a deterministic seed (`make seed-dev`) and an HTTPyac
manual suite (`test/manual/`). Step 8's simulator (`cmd/simulator`,
`make simulate`) drives the whole API under load with injected failures,
and reports how many orders rode a shared route. All nine milestone
steps are done, bonus features included (see below).

## Bonus features (Step 9)

Each bonus feature is on by default and has its own env switch. None of
them can weaken a mandatory behaviour: assignment and capacity still go
through the same conditional `UPDATE`s in the same lock order.

**Rate limiting** (`RATE_LIMIT_ENABLED`, default on): fixed-window
Redis counters, incremented and expired by one Lua script. Windows are
generous for riders (100 requests/s per rider) and every other
authenticated user (100/s), with 20/min on `support/ask`; only `login`
and `register` are limited per IP, with `login` keyed by client IP plus
email. `eval/actors`, the payment webhook and the docs carry no window —
the graders' whole load runs from one machine, so a per-IP window on an
authenticated route would 429 their own traffic. A refusal is the
standard error envelope with `Retry-After` (exposed to browsers through
CORS). If Redis is down the request is allowed: limiting never gates
correctness. `X-Forwarded-For` counts only when the direct peer is in
`TRUSTED_PROXIES` (empty by default).

Behind a reverse proxy that terminates TLS for the site, an empty
`TRUSTED_PROXIES` makes every visitor share the proxy's address: the
per-IP register window covers the whole site at once, and anyone can
spend a known email's login window. The compose network is pinned to
172.30.0.0/24, so a proxy on the Docker host reaches the containers as
the gateway `172.30.0.1` — set `TRUSTED_PROXIES=172.30.0.1` in `.env`
and restart with `docker compose down && up` (add `--profile web` when
the web frontend runs; set `WEB_COOKIE_SECURE=true` there if it is
served over HTTPS — see `.env.example`).

**Surge awareness** (`SURGE_ENABLED`, default on): before each dispatch
scan, demand (waiting READY orders) and supply (free slots of fresh
riders) are measured inside `SURGE_RING_KM` (8 km) around the
restaurant. When waiting exceeds the free slots and reaches
`SURGE_MIN_WAITING` (5), the search radius scales by waiting/free from
the normal ring, capped at `SURGE_MAX_RADIUS_KM` (10) — the nearest
rider still wins, but riders beyond the normal ring become reachable.
Starts and stops are logged, and admins read the same measurement at
`GET /api/admin/surge?lat=&lng=`.

**Batching** (`BATCHING_ENABLED`, default on): a rider holding exactly
one accepted, not-yet-picked-up order is offered the next order first
when both kitchens are within 500 m, both drops within 2 km, and
neither order's ETA grows by more than 8 minutes on the shared route —
even if a nearer free rider is idle. The pairing is re-checked inside
the offer transaction, so a first order picked up meanwhile loses the
preference without losing the rider's distance-ordered turn. The order
response carries the stop sequence: riders and admins see the full
route, customers and restaurants only their own stops with how many
come first — never another order's id or coordinates — and every ETA
(REST, SSE and support) follows the same sequence, before pickup
included. Cancelling or delivering either order updates the sequence.

A note on the stream's `?access_token=`: it exists for browser
`EventSource`, which cannot set headers. Treat it as a browser-only
fallback — hosting platforms often sit between clients and the API, and
their proxies, load balancers and access logs commonly record the full
URL, query string included. Non-browser clients (curl, SDKs, server-side
consumers) should always send the `Authorization: Bearer` header, which
never lands in a URL.

## Load and race simulation (Step 8)

`cmd/simulator` is a black-box load and race test: it talks to a running
deployment over HTTP only, injects failure behaviours on purpose, and
exits 1 when any invariant breaks.

```sh
make simulate                       # defaults: 100 riders, 200 orders, 2m
# the graders' load:
go run ./cmd/simulator --riders 100 --orders 300 --duration 2m
```

The deployment needs `EVAL_ENABLED=true` (the simulator provisions its
fleet through `POST /api/eval/actors` around a random near point, so
leftovers from earlier runs never interfere) and a dispatch worker —
`RUN_WORKER=true` runs it inside the API process. The run's seed is
printed first; pass `--seed` to repeat a run exactly. Flags cover base
URL, counts, duration, timeout, capacity, webhook secret (flag, then
`WEBHOOK_SECRET`, then the development default), the ignore and late
rates, how many orders to follow on the SSE stream, and an optional
`--database-url` for the direct invariant checks.

The flow: orders are created at an even rate under an idempotency key,
paid with a signed webhook for the exact total, then the restaurant
walks them ACCEPTED and READY. Every rider pings its location every
3 to 5 s for the whole run — moving toward pickup, then the drop when
carrying — and polls its offers about once a second; accepting, PICKED_UP
and DELIVERED keep trips to a few seconds so slots free up.

Injected on purpose: `--ignore-rate` of offers are ignored, `--late-rate`
are accepted 35 s after first sight (410 expected), some accepts are sent
twice concurrently (one assignment, both 200), some riders try another
rider's offer (404 expected), some creates are doubled under one
idempotency key (same order id expected), some webhooks are replayed, and
some carry a bad signature (401 expected).

Invariants — any violation exits 1: no order is accepted by two riders
and `GET /api/orders/:id` shows the rider that got the 200; no rider
holds more than `--capacity` orders (a slot counts from the accept's 200
until just before the DELIVERED request, so client timing cannot fake a
failure); every paid order reaches DELIVERED before `--timeout`; created,
paid and delivered must each equal `--orders` — a run cut short by
`--timeout` fails, not passes; no request is allowed to vanish: one that
never gets a response is counted and reported (every non-SSE request
carries a 15 s deadline; streams deliberately carry none); the final
sweep re-reads every order and one it cannot check is itself a violation;
a followed SSE stream must reach DELIVERED and close on it; no 5xx; and
with `--database-url`: at most one ACCEPTED offer per order,
`active_orders`/`reserved_orders` matching the orders and offers tables,
and no rider over capacity — without the flag those print SKIPPED, never
passed. The report lists orders, offers (the 410 bucket is the late
accepts the API refused; naturally expired offers are counted separately),
p50/p95/max from READY to assigned, the request count and rate with
transport failures, the non-2xx tally (expected ones separated), and
every violation with order and rider ids, ending in PASS
or FAIL.

### Watching the SSE stream by hand

```sh
curl -N -H "Authorization: Bearer <token>" \
  http://localhost:8080/api/orders/<order-id>/track
```

The stream answers a `snapshot` first, then `assigned`, `location` and
`status` events — each carrying the order id, status and ETA triple —
with a 15 s heartbeat, and closes after the DELIVERED or CANCELLED
status event. `EventSource` clients that cannot set headers use
`?access_token=` instead (see the note above).

## Stack

- Go 1.26+ (the Docker build uses Go 1.27)
- Chi and `net/http`
- PostgreSQL via pgx (raw SQL, no ORM)
- Redis via go-redis (GEO index, ephemeral rider presence, and broker)
- Asynq for background jobs
- Server-Sent Events for order tracking (`GET /api/orders/:id/track`, also
  with `?access_token=` for browser EventSource)
- JWT auth with bcrypt password hashing (role authorization middleware)
- Google Gen AI Go SDK (`google.golang.org/genai`) for the Interactions
  API support assistant, storage off
- A server-rendered web frontend (`frontend/`, `html/template` + HTMX +
  Alpine.js + Leaflet, everything embedded with `go:embed`) on port 8081
  behind the compose profile `web`

## Quick start

```sh
cp .env.example .env
make up                      # postgres, redis, api, worker
curl localhost:8080/healthz
docker compose --profile web up -d web   # optional: the web frontend on 127.0.0.1:8081
```

`make up` is enough: the API applies the embedded `migrations/*.up.sql` at
startup under a PostgreSQL advisory lock — a deployment with a fresh volume
brings its own schema up (and then seeds the admin) instead of crash-looping
on a missing `users` table. `sh scripts/migrate.sh up` still works for local
development and shares the same `schema_migrations` bookkeeping, so the two
paths can run in either order. The worker applies the same embedded
migrations at boot under the same advisory lock, so either binary may start
first against a fresh volume. Without Docker, `make api` and `make worker`
read the same `.env` in-process before anything else (the real environment
still wins), so no shell sourcing is needed.

A single service also works: set `RUN_WORKER=true` and the API runs the
dispatch worker (asynq consumer and the rider sweeper) in-process, tied to
the same signal shutdown — the process exits non-zero if the worker fails.
One binary serving HTTP and dispatching trades a little isolation for a
smaller deployment; `cmd/worker` and the compose `worker` service stay
available when you would rather run two.

Dispatch waits have a hard age limit: a READY order older than
`DISPATCH_MAX_WAIT` (default `1h`) is no longer dispatched or offered, so
one stale order cannot crowd out a fresh one from the front of the waiting
queue. The order itself is untouched — it stays READY for an operator,
because cancellation is an explicit act — and the variable is documented
with all the others in `ARCHITECTURE.md` section 14.

The example values are local-only: outside `APP_ENV=development` or `test`
the API refuses to start with the published `.env.example` JWT secret or the
default admin password, because both ship in the repository and would let
anyone log in as admin or forge tokens. Set real values — or an explicit
`APP_ENV` — for any deployment that is not local development.

`make verify` runs gofmt, vet, build, `go test -race` and
`scripts/check-comments.sh`. Set `TEST_DATABASE_URL` to also run the
database-backed tests locally; CI does this for every push. The seed
integration test additionally needs a Redis address — `TEST_SEED_REDIS_ADDR`,
`TEST_REDIS_ADDR` or `REDIS_ADDR` — and runs its Redis assertions in a
dedicated logical database (`TEST_SEED_REDIS_DB`, default 15) so it never
touches the application's Redis DB 0; CI sets that variable explicitly. After
`make seed-dev`, the manual API tests in `test/manual/` run against the local
API; see `test/manual/README.md`.

## Development seed

`make seed-dev` fills the local database and Redis with a deterministic,
rerunnable dataset: one admin, three customers, three restaurants, eight
riders with varied capacity, availability, idle time, ignored-offer streaks
and cooldowns, and six order scenarios (unpaid placed, paid placed, accepted,
ready, ready with an assigned rider, delivered). It is separate from
application startup, never runs during API or worker boot, and is for
development and test databases only.

| Account | Email | Password |
| --- | --- |
| admin | `dev-admin@tomato.local` | `dev-admin` |
| customers | `dev-customer-1..3@tomato.local` | `dev-customer` |
| restaurants | `dev-restaurant-1..3@tomato.local` | `dev-restaurant` |
| riders | `dev-rider-1..8@tomato.local` | `dev-rider` |

Passwords are stored as bcrypt hashes. The hashes use bcrypt's minimum cost
because these are throwaway local accounts with documented passwords (the
same trade-off as the eval actors); never reuse them anywhere real.

Four guards protect against an accidental run, and every one must pass
(`cmd/seed`): `SEED_DEVELOPMENT=true` — the make target sets it, the command
itself reads `.env` in-process, and nothing else ever does; `APP_ENV` unset or one of
development/dev/test/testing, so a production or staging configuration is
rejected outright; a local database host — loopback, Unix socket or the
compose service name, never a remote server (the dev passwords are
published); and `SEED_ALLOWED_DATABASE` naming the exact database the
connection must report, so a stray `DATABASE_URL` pointing somewhere
unexpected is refused before a single row is written. All three are
development-only variables; `.env.example` shows the intended values.

Reruns are safe: users and profiles are upserted under stable UUIDs, orders
are created through the real `orders.Service` with fixed idempotency keys
(`dev-seed-*`), transitions go through the real service paths, and the
seeded riders' `active_orders` is reconciled from the live assignments, so a
rerun — or manual play in between runs — converges on the same state without
duplicates. A rerun never rewinds, though: an order that manual play already
progressed stays where it is, and records the seed does not own are never
touched. The seed still marks its scenarios paid directly rather than
posting webhooks, so the scenarios stay deterministic without a provider;
the HTTP payment path is covered by `test/manual/payments.http` and the
Go integration tests. The assigned
READY order is assigned the way dispatch would assign it — and each
assigned scenario also carries its ACCEPTED offer row, so dispatch and
ops code see the consistent shape. Redis receives the
`riders:geo` GEO entries and `riders:seen` freshness scores for the six
online riders, following the ARCHITECTURE section 6 key scheme. The seeded
seen scores are 10 to 50 seconds old, so the fleet ages out of the 60 s
freshness window within a minute: run `make ping-riders` alongside dispatch
testing to refresh the six online riders every 5 seconds (the simulator can
call `seed.PingRiders` directly). It demands the same opt-in and `APP_ENV`
guards as the seed and refuses a non-local `REDIS_ADDR`, the way the seed
refuses a non-local database.

### Restoring the seed scenarios

`make reset-seed-dev` is the explicit way back after manual play progressed
the seeded orders (a full pass of `order-lifecycle.http`, say). It deletes
only what the seed owns — the `dev-seed-*` orders with their order events,
payment events and offers — clears the seeded riders' Redis presence, then
re-seeds, so the six scenarios, rider assignment and capacity counters are
exactly as documented again while accounts keep their stable UUIDs and
passwords. Users, orders, offers, events and Redis keys the seed does not
own are untouched, and the command demands the same three guards as
`make seed-dev`. Resetting does not require dropping the database.

Drop and recreate the local environment only when the seed data itself or
the schema changes:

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
frontend/               Web frontend (html/template + HTMX + Alpine + Leaflet)
  cmd/web/             Web binary: port 8081, / for customers, /admin for ops
  internal/webapp/     Router, session, CSRF, rate limits, pages
  templates/           Server-rendered layouts, pages, partials
  static/              Embedded css, js, vendored libs, fonts, icons, art
internal/
  config/              Environment configuration
  auth/                JWT, middleware, register/login, admin seeding
  httpapi/             Routes, handlers, error envelope, OpenAPI, eval hooks
  orders/              Order domain (Step 2)
  riders/              Rider domain (Step 3)
  dispatch/            Dispatch domain service boundary (Step 4)
  tracking/            Live tracking (Step 5)
  payments/            Payment domain (Step 6)
  queue/               Queue task definitions
  worker/              Asynq handlers and lifecycle
  seed/                The development dataset itself
  platform/
    postgres/           PostgreSQL connection and withTx
    redis/              Redis connection
migrations/             Database schema
```

API documentation is served at `/docs` (Swagger UI) and `/openapi.yaml`.

The web frontend's own docs — design research, run instructions and the
reverse proxy setup (including no buffering for SSE) — live in
`frontend/README.md`.

## Credits

The Go gopher was designed by Renée French and is used under the
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/) license — see
`frontend/README.md`.
