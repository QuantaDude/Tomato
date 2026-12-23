# Tomato Live: Architecture

Order dispatch and live tracking backend. **Go, chi, PostgreSQL, Redis, asynq.**

## 1. Principles

1. **Postgres decides.** Orders, offers, assignments and capacity are correct because of row locks, conditional updates and constraints.
2. **Redis is fast and disposable.** It holds locations, pub/sub and the job queue. Losing it may delay dispatch but cannot corrupt an assignment.
3. **Jobs are safe to run twice.** Every handler re-checks state inside a transaction.
4. **Dispatch never runs inside an HTTP request.**

## 2. System overview

```mermaid
flowchart LR
  Client["Customer, restaurant,<br/>rider, admin"] --> API["HTTP API (chi)"]
  Pay["Mock payment provider"] --> API
  API --> PG[("PostgreSQL")]
  API -->|"GEOADD, PUBLISH"| R[("Redis")]
  API -->|"enqueue"| R
  R -->|"asynq tasks"| W["Dispatch worker"]
  W --> PG
  W -->|"GEOSEARCH, PUBLISH"| R
  R -->|"pub/sub"| SSE["SSE gateway"]
  SSE --> Client
```

One binary, selected by `MODE=all|api|worker`. Deploy `all`; split later without code changes.

```
cmd/server/          main, wiring, graceful shutdown
cmd/simulator/       load and race simulator
internal/
  auth/              JWT, role and ownership middleware
  httpx/             router, error format, validation
  orders/            state machine, idempotency
  riders/            location ingestion, offline sweeper
  dispatch/          asynq handlers, offers, reconciler
  tracking/          SSE hub, ETA
  payments/          webhook verification
  support/           LLM tools, delay classifier
  eval/              test hooks (EVAL_ENABLED)
  store/             pgx and Redis access
migrations/
api/openapi.yaml     embedded and served at /docs
```

## 3. Data model

| Table | Key columns | Guarantees |
|---|---|---|
| `users` | id, email, password_hash, role | role is customer, restaurant, rider or admin |
| `customers`, `restaurants` | id (= `users.id`), name, lat, lng | restaurant location is required for dispatch |
| `riders` | id (= `users.id`), capacity, active_orders, reserved_orders, is_available | `CHECK (active_orders + reserved_orders <= capacity)` |
| `orders` | id, customer_id, restaurant_id, assigned_rider_id, idempotency_key, request_hash, status, payment_status, items, total, delivery_lat/lng, promised_at, ready_at | `UNIQUE (customer_id, idempotency_key)`, one `assigned_rider_id`, and `CHECK`s that block a rider before READY and acceptance before payment |
| `offers` | id, order_id, rider_id, status, expires_at | partial unique index, below |
| `order_events` | id, order_id, event_type, actor_id, payload, created_at | audit trail for support and delay reasons |
| `payment_events` | id, provider_event_id, order_id, amount, payload_hash | `provider_event_id` is `UNIQUE` |

The profile tables share their primary key with `users`, so the JWT `sub` is the id used in every route. The full schema is in `migrations/0001_init.sql`.

```sql
CREATE UNIQUE INDEX offers_one_live_per_order_idx
  ON offers (order_id) WHERE status IN ('PENDING','ACCEPTED');
CREATE INDEX offers_rider_status_idx
  ON offers (rider_id, status, created_at DESC);
```

`reserved_orders` counts pending offers and `active_orders` counts accepted, undelivered orders. Money is `NUMERIC(12,2)`. The app handles it as a decimal string, never a float64, and `total` is returned as a JSON number.

## 4. API

| Method and path | Who | Notes |
|---|---|---|
| `POST /api/auth/register` | anyone | customer, restaurant or rider; never admin |
| `POST /api/auth/login` | anyone | returns a JWT |
| `POST /api/orders` | customer | requires `Idempotency-Key` |
| `GET /api/orders/:id` | owner, restaurant, assigned rider, admin | |
| `POST /api/orders/:id/status` | by transition | body `{"status":"READY"}` |
| `GET /api/orders/:id/track` | owner, admin | SSE |
| `POST /api/riders/:id/location` | that rider | body `{"lat":..,"lng":..}`, returns 204 |
| `GET /api/riders/:id/offers` | that rider | pending, unexpired offers only |
| `POST /api/riders/:id/offers/:offerId/accept` | that rider | |
| `POST /api/payments/webhook` | HMAC signature | |
| `POST /api/support/ask` | customer | |
| `GET /api/admin/delays` | admin | delay reasons for ops |
| `POST /api/eval/actors` | only if `EVAL_ENABLED=true` | |

Order request body:

```json
{"restaurant_id":"...","items":[{"name":"Biryani","qty":1,"price":250.00}],
 "drop":{"lat":28.67,"lng":77.45}}
```

`drop` defaults to the customer's stored location. The server computes `total`. Item prices come from the request because a menu service is out of scope.

One error format everywhere:

```json
{"error":{"code":"invalid_transition","message":"PLACED cannot move to READY","details":{}}}
```

| Status | Codes |
|---|---|
| 400 | `validation_failed`, `missing_idempotency_key` |
| 401 / 403 | `unauthenticated`, `invalid_signature`, `forbidden` |
| 404 | `not_found` |
| 409 | `invalid_transition`, `payment_required`, `order_unavailable` |
| 410 | `offer_expired` |
| 422 | `idempotency_key_reused`, `amount_mismatch` |
| 429 | `rate_limited` |

JWTs carry `sub` and `role`. Every `:id` route checks ownership as well as role. The admin account is seeded from env.

## 5. Order state machine

```mermaid
stateDiagram-v2
  [*] --> PLACED
  PLACED --> ACCEPTED: restaurant, only if paid
  ACCEPTED --> READY: restaurant
  READY --> PICKED_UP: assigned rider
  PICKED_UP --> DELIVERED: assigned rider
  PLACED --> CANCELLED
  ACCEPTED --> CANCELLED
  READY --> CANCELLED
```

| Cancel from | Allowed roles |
|---|---|
| PLACED | customer, restaurant, admin |
| ACCEPTED | restaurant, admin |
| READY | admin |
| PICKED_UP, DELIVERED | nobody |

Assignment is not a status. It is `assigned_rider_id` on a READY order. Transitions live in one Go table and are applied under `SELECT ... FOR UPDATE`. Cancelling or delivering releases the rider's slot in the same transaction.

### Idempotent creation

Insert the order with `ON CONFLICT (customer_id, idempotency_key) DO NOTHING RETURNING id`. If a row comes back, this request created the order. Otherwise read the existing order and compare `request_hash` (SHA-256 of the canonical body). A concurrent duplicate waits on the unique index until the first request commits. Same hash returns the original order, a different hash returns 422.

## 6. Rider locations

Each ping is one Redis pipeline with no Postgres write:

```
GEOADD  riders:geo  <lng> <lat> <riderID>
ZADD    riders:seen <server_unix> <riderID>
PUBLISH rider:<riderID> {lat,lng,ts}
```

- A rider is online only after the first ping.
- A sweeper runs every 10 s and uses a Lua script to remove riders silent for over 60 s from both keys. The script is atomic, so a fresh ping cannot be wiped mid-sweep.
- Dispatch also filters on `riders:seen`, so offline detection is exact even between sweeps.

**Scaling.** 100 riders pinging every 5 s is 20 writes/s, and 10,000 riders is 2,000/s, well within one Redis node. Beyond that: key by city (`riders:geo:{city}`), shard with Redis Cluster, and batch location history to Postgres asynchronously if it is ever needed.

## 7. Dispatch

### Triggers

- **Fast path:** after the READY transaction commits, enqueue `dispatch:order`.
- **Safety net:** a reconciler runs every 2 s. It finds READY orders with no rider and no pending offer (oldest first), and expires overdue offers. This covers a crash between commit and enqueue, a Redis restart, and "no rider was free".

Use `asynq.Unique(5*time.Second)` to limit duplicate jobs. Correctness does not depend on it.

Set `DelayedTaskCheckInterval: time.Second`. The asynq default is 5 s, which would make offer timeouts noticeably late.

### Offering

1. `GEOSEARCH` around the restaurant, radius 5 km (configurable), nearest first.
2. Drop offline, unavailable and full riders, and riders offered this order in the last 2 minutes.
3. In a transaction, lock the order and re-check that it still needs a rider.
4. Reserve a slot on the nearest candidate. If no row changes, try the next one.

```sql
UPDATE riders SET reserved_orders = reserved_orders + 1
 WHERE id = $1 AND is_available
   AND active_orders + reserved_orders < capacity;
```

5. Insert the offer with `expires_at = now() + interval '30 seconds'` and commit.
6. Enqueue `offer:expire` with `ProcessIn(30*time.Second)`.

### Accepting

Read the offer's `order_id`, then run one transaction:

```sql
SELECT status, assigned_rider_id FROM orders WHERE id = $order FOR UPDATE;

UPDATE offers SET status = 'ACCEPTED'
 WHERE id = $offer AND rider_id = $rider
   AND status = 'PENDING' AND expires_at > now();      -- 0 rows: 410

UPDATE orders SET assigned_rider_id = $rider
 WHERE id = $order AND assigned_rider_id IS NULL
   AND status = 'READY';                               -- 0 rows: 409

UPDATE riders SET reserved_orders = reserved_orders - 1,
                  active_orders = active_orders + 1
 WHERE id = $rider;
```

Any failed step rolls back everything. Repeating a successful accept returns 200.

### Expiry

Lock the order, set the offer to `EXPIRED` only if it is still `PENDING` and past `expires_at`, decrement `reserved_orders`, commit, then enqueue dispatch again.

**Lock order is always order, then offer, then rider.** Keeping one order everywhere avoids deadlocks between accept, expire and cancel. Batched operations lock orders by ascending id first.

If an assigned rider goes offline, the order stays assigned and is flagged `RIDER_OFFLINE` for ops. Automatic reassignment is deliberately left out.

## 8. Live tracking and ETA

```mermaid
sequenceDiagram
  participant C as Customer
  participant G as SSE gateway
  participant R as Redis
  participant P as Postgres
  C->>G: GET /api/orders/{id}/track
  G->>R: subscribe to order channel
  G->>P: read order
  G-->>C: snapshot
  R-->>G: assigned event
  G->>R: subscribe to rider channel
  R-->>G: rider ping
  G-->>C: location and ETA
  R-->>G: status DELIVERED
  G-->>C: status, then close
```

- Events are `snapshot`, `status`, `assigned` and `location`, with a heartbeat every 15 s.
- Subscribe **before** reading the snapshot, so no change falls in the gap.
- Pub/sub does not replay. A reconnecting client gets a fresh snapshot, and the gateway also re-reads each open order every 15 s.
- Each client has a buffered channel. Old locations may be dropped, but status changes are never dropped.
- Disable the server write timeout and chi's `Timeout` and compression middleware on this route.
- Browser `EventSource` cannot set headers, so also accept `?access_token=` here and keep it out of logs.

**ETA** uses straight-line (haversine) distance × 1.3 road factor ÷ 20 km/h.

| Stage | ETA |
|---|---|
| No rider yet | remaining prep + default pickup time + restaurant to drop |
| Rider assigned | max(remaining prep, rider to restaurant) + restaurant to drop |
| Picked up | rider to drop, including any earlier batched stop |

Default prep time is 15 minutes. `promised_at` is set at creation and defines "late".

## 9. Payment webhook

1. Read the raw body (64 KB limit) before any JSON parsing.
2. Parse `X-Signature`. Reject a timestamp more than 300 s from server time.
3. Compare HMAC-SHA256 of `"<t>.<raw body>"` using `hmac.Equal`. Failures return 401.
4. In one transaction, insert `payment_events` with `ON CONFLICT DO NOTHING`. A known event id returns 200 `{"duplicate":true}` and changes nothing.
5. Check the order exists and `amount` equals `total` as decimals, then set `payment_status = 'SUCCEEDED'`. A mismatch rolls back.

Payment does not move the order to ACCEPTED. The restaurant does that, and gets `payment_required` until the order is paid. Payment for a cancelled order is recorded as `REFUND_REQUIRED`.

## 10. AI support

`POST /api/support/ask` takes `{"question":"...","order_id":"..."}`, with `order_id` optional.

- Tools: `list_my_orders`, `get_order`, `get_order_timeline`, `get_eta`, `classify_delay`.
- The server binds every tool to the JWT's customer id. The model cannot read other customers' orders.
- The response returns `status`, `eta` and `delay_reason` as structured fields filled by the server, never by the model.
- If the model calls no tool, names a contradicting status, errors or times out, return a template answer built from the same data. This also works with no API key.

Delay reasons come from deterministic rules over `order_events`: `PAYMENT_PENDING`, `RESTAURANT_SLOW_TO_ACCEPT`, `KITCHEN_DELAY`, `NO_RIDER_AVAILABLE`, `RIDER_OFFLINE`, `TRAVEL_DELAY`, `NOT_LATE`, `UNKNOWN`. The model explains the reason; it does not choose it.

## 12. Bonus

1. **Rate limiting:** Redis counters per user and per IP. Keep limits generous for pings and the test simulator.
2. **Batching:** prefer a rider holding one not-yet-picked-up order when both restaurants are within 500 m, both drops are within 2 km, and neither ETA grows by more than 8 minutes. Return the stop sequence on the order.
3. **Surge awareness:** when waiting orders exceed free slots, widen the radius and favour batching.

## 13. Testing

Integration tests run against real Postgres and Redis with `go test -race`.

- 100 concurrent accepts of one offer give one assignment.
- Many parallel dispatchers never exceed any rider's capacity.
- Accept racing expiry and cancel leaves `active_orders` and `reserved_orders` correct.
- Concurrent creates with one idempotency key give one order.
- Forged, stale and duplicate webhooks change nothing.
- Every illegal state transition returns 409.

`cmd/simulator` creates 200 orders and 100 moving riders, accepts or ignores offers at random, then asserts that no order had two accepted offers, no rider exceeded capacity, and the counters match the orders table.

## 14. Deployment

Docker Compose for local use; in production, one app container with managed Postgres and Redis. Use a host that does not sleep when idle. Set Redis `maxmemory-policy noeviction` for asynq. Run migrations at startup.

| Variable | Example or default |
|---|---|
| `DATABASE_URL`, `REDIS_URL` | from host |
| `JWT_SECRET` | random, 32+ bytes |
| `PAYMENT_WEBHOOK_SECRET` | `whsec_aiopen_r2_test` |
| `EVAL_ENABLED` | `true` only for testing, as it hands out tokens without auth |
| `ADMIN_EMAIL`, `ADMIN_PASSWORD` | seeds the admin (login at `POST /api/auth/login`) |
| `DISPATCH_RADIUS_KM` | `5` |
| `OFFER_TTL` | `30s` |
| `LLM_API_KEY`, `LLM_MODEL` | optional |

