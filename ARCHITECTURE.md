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

```sql
CREATE UNIQUE INDEX offers_one_live_per_order_idx
  ON offers (order_id) WHERE status IN ('PENDING','ACCEPTED');
CREATE INDEX offers_rider_status_idx
  ON offers (rider_id, status, created_at DESC);
```

`reserved` counts pending offers and `active` counts accepted, undelivered orders. Money is an integer in the smallest unit.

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
{"restaurant_id":"...","items":[{"name":"Biryani","qty":1,"price":25000}],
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

Assignment is not a status. It is `rider_id` on a READY order. Transitions live in one Go table and are applied under `SELECT ... FOR UPDATE`. Cancelling or delivering releases the rider's slot in the same transaction.

### Idempotent creation

In one transaction, insert the key with `ON CONFLICT DO NOTHING`, then create the order. A concurrent duplicate waits on the unique index, then reads the winner's row. Same key and body returns the original order. Same key with a different body returns 422.

## 6. Rider Locations
