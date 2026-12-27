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

Two thin binaries, `cmd/api` and `cmd/worker`, share the same internal packages. Deploy both (see `compose.yaml`); merging or splitting them later needs no code changes. With `RUN_WORKER=true` the API process also runs the worker — the asynq consumer and the rider sweeper — tied to the same signal shutdown, so a single service is a valid deployment; both shapes run the same code.

```
cmd/api/             HTTP API entry point: wiring, admin seeding, graceful shutdown
cmd/worker/          asynq worker entry point
cmd/simulator/       load and race simulator (Step 8, not built yet)
internal/
  auth/              JWT, auth/role/self middleware, register, login, admin seeding
  httpapi/           router, handlers, error envelope, validation, OpenAPI, eval hooks (EVAL_ENABLED)
  orders/            state machine, idempotency (Step 2)
  geo/               haversine distance and travel time (section 8)
  riders/            location ingestion, offline sweeper, nearest query (Step 3)
  dispatch/          asynq handlers, offers, reconciler (Step 4)
  tracking/          SSE hub, ETA (Step 5)
  payments/          webhook verification (Step 6)
  support/           Gemini support answers, LLM tools, delay classifier
  config/            environment configuration
  queue/             asynq task definitions
  worker/            asynq server and handlers
  platform/          pgx pool + withTx, Redis client
migrations/
internal/httpapi/openapi.yaml   embedded and served at /docs
```

## 3. Data model

| Table | Key columns | Guarantees |
|---|---|---|
| `users` | id, email, password_hash, role | role is customer, restaurant, rider or admin; emails are stored lowercase (`CHECK (email = lower(email))`) |
| `customers`, `restaurants` | id (= `users.id`), name, lat, lng | restaurant location is required for dispatch |
| `riders` | id (= `users.id`), capacity, active_orders, reserved_orders, is_available, idle_since, ignored_streak, cooldown_until | `CHECK (active_orders + reserved_orders <= capacity)`; the last three are fairness columns, written only by accept, expiry and slot release (section 7) |
| `orders` | id, customer_id, restaurant_id, assigned_rider_id, idempotency_key, request_hash, status, payment_status, items, total, delivery_lat/lng, promised_at, ready_at | `UNIQUE (customer_id, idempotency_key)`, one `assigned_rider_id`, and `CHECK`s that block a rider before READY and acceptance before payment |
| `offers` | id, order_id, rider_id, status, expires_at | partial unique index, below |
| `order_events` | id, order_id, event_type, actor_id, payload, created_at | audit trail for support and delay reasons |
| `payment_events` | id, provider_event_id, order_id, amount, payload_hash | `provider_event_id` is `UNIQUE` |

The profile tables share their primary key with `users`, so the JWT `sub` is the id used in every route. The schema lives in `migrations/`: `000001` users and profiles, `000002` orders, offers and events, `000003` rider fairness columns, `000004` lowercased emails.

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
| `POST /api/auth/register` | anyone | body `{"email","password","role","name"}`; never admin; profiles get the default location |
| `POST /api/auth/login` | anyone | returns a JWT |
| `GET /api/me` | any authenticated actor | echoes the token's `id` and `role` |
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
| `GET /api/admin/surge?lat=&lng=` | admin | the surge state measured around the point |
| `POST /api/eval/actors` | only if `EVAL_ENABLED=true` | |

Order request body:

```json
{"restaurant_id":"...","items":[{"name":"Biryani","qty":1,"price":250.00}],
 "drop":{"lat":28.67,"lng":77.45}}
```

`drop` defaults to the customer's stored location. The server computes `total`. Item prices come from the request because a menu service is out of scope.

One error format everywhere:

```json
{"error":{"code":"invalid_transition","message":"PLACED cannot move to READY","details":{"request_id":"..."}}}
```

`details` is always present: it carries the request id, and validation failures add a `fields` array. The router middleware also accepts `?access_token=` on the SSE route only (section 8). A CORS middleware in the same shared stack answers browser cross-origin requests for the exact origins in `CORS_ALLOWED_ORIGINS` (default the two roop-dev.space hosts): preflights end at the middleware with `204` and the allow headers, and an allowed origin is echoed exactly on every response, `Vary: Origin` included, so a front-end on either host can call the API. `Retry-After` is exposed through `Access-Control-Expose-Headers` so a browser can read a 429's wait window (section 12).

| Status | Codes |
|---|---|
| 400 | `validation_failed`, `missing_idempotency_key` |
| 401 / 403 | `unauthenticated`, `invalid_signature`, `forbidden` |
| 404 | `not_found` |
| 409 | `invalid_transition`, `payment_required`, `order_unavailable`, `event_id_reused`, `email_taken` |
| 410 | `offer_expired` |
| 422 | `idempotency_key_reused`, `amount_mismatch` |
| 429 | `rate_limited` |
| 500 | `internal_error` (no internals leaked) |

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

Assignment is not a status. It is `assigned_rider_id` on a READY order. Transitions live in one Go table and are applied under `SELECT ... FOR UPDATE`. Cancelling or delivering releases the rider's slot in the same transaction (SQL in section 7).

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

**Scaling.** 100 riders pinging every 5 s is 20 writes/s, and 10,000 riders is 2,000/s, well within one Redis node. Beyond that: key by city (`riders:geo:{city}`), shard with Redis Cluster, and batch location history to Postgres asynchronously if it is ever needed. The location store assumes a single Redis node; on Redis Cluster the keys need hash tags (`{riders}:geo`, `{riders}:seen`) so the sweep script's two keys share a slot.

## 7. Dispatch

### Triggers

- **Fast path:** after the READY transaction commits, enqueue `dispatch:order`.
- **Freed slot:** after a DELIVERED transition commits, the handler also enqueues a dispatch task for the oldest waiting READY order, so a freed rider slot reaches the queue immediately instead of at the next reconciler tick.
- **Safety net:** a reconciler runs every 2 s. It finds READY orders with no rider and no pending offer (oldest first), and expires overdue offers. This covers a crash between commit and enqueue, a Redis restart, and "no rider was free".
- **Max wait:** a READY order only stays eligible for dispatch while it is younger than `DISPATCH_MAX_WAIT` (default `1h`). The reconciler's redispatch list and the freed-slot query both carry the cutoff (`ready_at > now() - DISPATCH_MAX_WAIT`), so a stale order never sits at the front of the waiting queue and crowds out fresh ones. Orders past the cutoff stay READY — dispatch stops, the order is never auto-cancelled — and are left for an operator.

Use `asynq.Unique(5*time.Second)` to limit duplicate jobs. Correctness does not depend on it.

Set `DelayedTaskCheckInterval: time.Second`. The asynq default is 5 s, which would make offer timeouts noticeably late.

### Offering

**Surge awareness** (`SURGE_ENABLED`, DECISIONS 81, 88) measures demand inside `SURGE_RING_KM` (default 8 km) around the restaurant before the scan: `waiting` is READY orders with no rider inside the max-wait cutoff, and `free_slots` is the spare capacity of fresh, eligible riders inside the normal dispatch radius whose held drops the batching hard rule could still serve — riders beyond it are unreachable supply, and so are spare slots behind drops the rule would reject (DECISIONS 88, 89). When `waiting > free_slots` and `waiting >= SURGE_MIN_WAITING` (5), the scan appends one widened ring — the normal outermost ring scaled by `waiting / max(free_slots, 1)`, capped at `SURGE_MAX_RADIUS_KM` (10) — so supply beyond the normal ring becomes reachable. The nearest-first order never changes: a wider ring only reaches riders the normal rings cannot. One measurement is cached per restaurant for the reconciler cadence, every start and stop is logged with the counters, a failed measurement warns and falls back to the normal rings, and `GET /api/admin/surge?lat=&lng=` reads the same state freshly for ops.

1. **Find candidates by ring.** For each radius in `DISPATCH_RINGS_KM` (default `5`), run `GEOSEARCH` around the restaurant, nearest first, `COUNT 200`, and stop at the first ring that yields an eligible rider the batching hard rule also lets through — with batching on, a ring whose riders all fail that rule counts as empty and the scan continues outward, so gated riders never hide the wider rings' supply (DECISIONS 89). If stale riders crowd live ones out of that count, `riders.Nearest` doubles it — up to 1000 — until enough live riders are found or the geo set is exhausted.
2. **Filter.** Keep riders seen in the last 60 s (`riders:seen`), then check eligibility in SQL and keep the geo order in Go:

```sql
SELECT id FROM riders
 WHERE id = ANY($1) AND is_available
   AND active_orders + reserved_orders < capacity
   AND (cooldown_until IS NULL OR cooldown_until <= now())
   AND id NOT IN (SELECT rider_id FROM offers
                   WHERE order_id = $2 AND created_at > now() - interval '2 minutes');
```

3. **Order.** Strictly by distance, unless the idle tie-breaker is on (below).
4. In a transaction, lock the order and re-check that it still needs a rider.
5. **Reserve a slot** on the first candidate. The update repeats the eligibility conditions, so a rider who filled up or went on cooldown since step 2 is skipped. If no row changes, try the next candidate.

```sql
UPDATE riders SET reserved_orders = reserved_orders + 1
 WHERE id = $1 AND is_available
   AND active_orders + reserved_orders < capacity
   AND (cooldown_until IS NULL OR cooldown_until <= now());
```

6. Insert the offer with `expires_at = now() + interval '30 seconds'` and commit.
7. Enqueue `offer:expire` with `ProcessIn(30*time.Second)`.

#### Idle tie-breaker (bonus, `IDLE_BAND_M`, default `0` = off)

Idle time never beats distance by much, because M4 says "nearest". Take the nearest eligible rider's distance `d`. The **band** is every eligible rider within `d + IDLE_BAND_M` (suggested 300 m). Inside the band, fully idle riders (`active_orders + reserved_orders = 0`) come first, longest idle first, using `LEAST(now() - idle_since, IDLE_CAP)` with `IDLE_CAP` default 10 min. Everyone else, and everyone outside the band, stays in distance order after them.

The cap matters because `idle_since` is not reset when a rider comes online, so someone who reopened the app after hours is not treated as infinitely deserving. Leave the band off until the core dispatch tests pass, then enable it for the demo.

**Batching** (`BATCHING_ENABLED`, DECISIONS 82-84) reorders the candidates before the reservation: a rider holding exactly one accepted, not-yet-picked-up order — same kitchen within 500 m (`BATCHING_RESTAURANT_M`), drops within 2 km (`BATCHING_DROP_M`), neither order's drop ETA growing past 8 minutes (`BATCHING_ETA_MAX`) on the shared route — is offered first, ahead of nearer free riders. The rider still sits inside the dispatch radius and passes the same eligibility filter; the offer still reserves through the same conditional `UPDATE` under the order lock, with the first order's row re-read inside that transaction without locking it so a pickup that happened meanwhile demotes the rider back to their distance-ordered slot. The hard rule gates every candidate who already holds an order — assigned and undelivered, or behind a pending offer — only when the new order's drop sits within `BATCHING_DROP_M` of every drop they hold; idle riders are never gated, if nobody qualifies the order waits for the reconciler, and the whole rule rides the `BATCHING_ENABLED` switch. The shared route is FIFO: pickups of the pending orders in accept order, then drops in pickup order. The order responses carry the stop sequence — the rider and admin see it in full; the customer and restaurant see only their own stops with `stops_before` and the arrival estimate — and every ETA (REST, SSE and support) follows that same sequence, before pickup included, which replaces decision 61's single-order limitation. Cancelling or delivering either order updates the sequence and the ETA on the next read.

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
                  active_orders = active_orders + 1,
                  ignored_streak = 0, cooldown_until = NULL
 WHERE id = $rider;
```

Any failed step rolls back everything. Repeating a successful accept returns 200.

### Expiry and slot release

Lock the order and set the offer to `EXPIRED` only if it is still `PENDING` and past `expires_at`. **Only if that changed a row**, release the reservation and record the miss in one statement, then enqueue dispatch again:

```sql
UPDATE riders SET reserved_orders = reserved_orders - 1,
       ignored_streak = ignored_streak + 1,
       cooldown_until = now() + LEAST($base::interval * (ignored_streak + 1), $max::interval)
 WHERE id = $rider;
```

With the defaults (`IGNORE_COOLDOWN_BASE=30s`, `IGNORE_COOLDOWN_MAX=10m`) a rider who keeps ignoring offers is skipped for 30 s, 1, 1.5, 2 minutes, and so on up to 10 minutes. Accepting an offer resets the streak. This stops a rider who forgot to go unavailable from collecting every offer and delaying every customer by 30 s, while one missed offer benches a rider for about one offer cycle — the brief only promises that the offer moves to the next rider, so the nearest free rider stays close to available (DECISIONS 9). A duplicate expiry job changes no row, so it adds no penalty, and neither does cancelling an order that had a pending offer. Expiry never touches `idle_since`.

On delivery or cancellation of an accepted order, free the slot and start the idle clock only if that was the rider's last live slot (in `UPDATE`, the right-hand side sees the old row, so this is correct):

A cancellation also closes the order's accepted offer in the same transaction (status only, keeping `responded_at`), so no live `ACCEPTED` offer ever outlives its order and a repeat accept answers 410 like any other offer the cancellation closed (decision 39). Delivery keeps the accepted offer as the completed job's record.

```sql
UPDATE riders SET active_orders = active_orders - 1,
       idle_since = CASE WHEN active_orders - 1 + reserved_orders = 0
                         THEN now() ELSE idle_since END
 WHERE id = $rider;
```

**Lock order is always order, then offer, then rider.** Keeping one order everywhere avoids deadlocks between accept, expire and cancel. Batched operations lock orders by ascending id first. A batched offer locks the candidate rider rows in ascending id order between the order row and the offer insert, and never locks a second order row.

If an assigned rider goes offline, the order stays assigned; the delay classifier (section 10) reports `RIDER_OFFLINE` for ops, derived from the rider's freshness — no flag is stored on the order. Automatic reassignment is deliberately left out.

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
- Subscribe **before** reading the snapshot, so no change falls in the gap. The hub's `Subscribe` also waits for the server's subscription confirmation before returning: a written SUBSCRIBE is only processed when Redis reaches it, and pub/sub does not replay, so a publish the server handled first would be lost forever.
- Pub/sub does not replay. A reconnecting client gets a fresh snapshot, and the gateway also re-reads each open order every 15 s.
- Each client has a buffered channel. Old locations may be dropped, but status changes are never dropped.
- Disable the server write timeout and chi's `Timeout` and compression middleware on this route.
- Browser `EventSource` cannot set headers, so also accept `?access_token=` here and keep it out of logs.
- The stream ends promptly on server shutdown: the `http.Server`'s `RegisterOnShutdown` closes a channel the stream loop selects on, so `Shutdown` never waits out a delivery-long stream.

**ETA** uses straight-line (haversine) distance × 1.3 road factor ÷ 20 km/h.

| Stage | ETA |
|---|---|
| No rider yet | remaining prep + default pickup time + restaurant to drop |
| Rider assigned | max(remaining prep, rider to restaurant) + restaurant to drop |
| Picked up | rider to drop, including any earlier batched stop: the drops of the rider's other still-carried orders picked up earlier (DECISIONS 61) |

`promised_at` is set at creation and defines "late": creation + 15 min prep + road-adjusted travel from the restaurant to the drop (haversine × 1.3 at 20 km/h, `internal/geo`) + 5 min buffer.

## 9. Payment webhook

The request the tests send, exactly as the brief specifies it:

```text
POST /api/payments/webhook
X-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>

{"id":"<event id>","type":"payment.succeeded","data":{"order_id":"<order uuid>","amount":250.00}}
```

The secret is `WEBHOOK_SECRET` (`whsec_aiopen_r2_test` in the sandbox). The signature component is `v1`, not `v`. The event `id` is the provider's own non-empty string of at most 255 bytes — a UUID is fine but never required; `payment_events.provider_event_id` is TEXT, and the cap keeps the id short of the unique index's btree tuple limit, which a longer legal body would otherwise hit as a 500 — because the brief only says `id` (DECISIONS 60, 63).

1. Read the raw body (64 KB limit) before any JSON parsing.
2. Parse `X-Signature`. Reject a timestamp more than 300 s from server time.
3. Compare HMAC-SHA256 of `"<t>.<raw body>"` using `hmac.Equal`. Failures return 401.
4. Validate the parsed body: `type` must be `payment.succeeded`, the `id` non-empty and at most 255 bytes, `order_id` a UUID, and `amount` a plain decimal bounded by the order total's column NUMERIC(12,2) (max 9,999,999,999.99) — not the per-item price limit — normalized to two decimals. Failures return 400 `validation_failed` with the failing fields and touch nothing.
5. In one transaction, decide the event id first: a known `provider_event_id` with the identical `payload_hash` returns 200 `{"duplicate":true}` and changes nothing, and one with a different payload returns 409 — whatever the new payload's amount says. Then lock the order, check it exists and `amount` equals `total` as decimals, insert `payment_events` with `ON CONFLICT DO NOTHING` (the row has an FK to `orders`, so recording follows the lookup; the conflict arm still catches a concurrent twin), and set `payment_status = 'SUCCEEDED'`. A mismatch or an unknown order rolls back — nothing is recorded, so the same event id may retry with the corrected amount.
6. Payment for a cancelled order is recorded and sets `payment_status = 'REFUND_REQUIRED'`.

Payment does not move the order to ACCEPTED. The restaurant does that, and gets `payment_required` until the order is paid.

## 10. AI support

`POST /api/support/ask` takes `{"question":"...","order_id":"..."}`, with `order_id` optional. The question is capped at 2000 characters (DECISIONS 72). With no `order_id` the target is the customer's newest active order, else their newest order; a named order that is missing answers 404 and another customer's answers 403, exactly like `GET /api/orders/:id`. A customer with no order gets the template's no-orders sentence and null fields, still 200.

**The model.** The model is Google Gemini through the official Go SDK (`google.golang.org/genai` v1.85.0), via the **Interactions API** (`client.Interactions.Create`) — the SDK recommends it as the primary interface and its Go support is stable; `generateContent` stays the documented fallback. `LLM_MODEL` picks the model (default `gemini-3.5-flash-lite`); `LLM_API_KEY` is optional, and no key means template answers only while the app still boots. The key is never logged. `store: false` on every interaction turns server-side storage off, and the loop is stateless: the full step history travels with each round, so nothing needs to persist. Every time the tools return — and every time a sentence quotes — is in `APP_TIMEZONE` (default `Asia/Kolkata`, embedded `time/tzdata`, DECISIONS 75); the API's timestamp fields stay UTC instants.

**The tool loop.** One 8-second deadline (`support.ModelDeadline`) covers every model call of one request, and at most 4 tool rounds (`support.MaxToolRounds`) run before the loop gives up and the template answers. Each round replays every model-generated step of the previous turn verbatim — signed `thought` steps, `model_output` and `function_call` alike (DECISIONS 71: the stateless API rejects a function call whose thought signature was dropped) — before appending the `function_result` steps; a `default_api:` prefix on a call name is stripped for dispatch only. The tools: `list_my_orders`, `get_order`, `get_order_timeline`, `get_eta`, `classify_delay`. Every tool is bound to the JWT's customer id — the server injects it, never the model's arguments, and every load re-checks ownership — so the model cannot read another customer's orders. `get_eta` reuses the tracking calculation (`tracking.Service.ETA`, the same pickup, position and carried-stops reads the stream's snapshot uses).

**The response** returns `{"answer", "order_id", "status", "eta", "delay_reason", "source"}`: the server fills every field except `answer`, and `source` is `"model"` or `"template"`.

**Fallback.** The template answers whenever the model errors, times out, is rate limited, returns nothing, calls no tool, states a status the order is not in (a future or negated phrase — "will be delivered", "hasn't been picked up" — is a mention, not a claim, DECISIONS 73), or states a clock time that matches neither the ETA nor the promised time within `support.AnswerTimeTolerance` (2 minutes; am/pm markers are read as 12-hour, DECISIONS 74). The customer still gets 200; the template speaks the real status, ETA and delay reason in plain sentences, one phrasing per status, and its "where is my order?" and "why is it late?" phrasings differ.

**Delay classification** is deterministic — rules only, never a model choice — over the order row, its `order_events` trail and the rider's presence in the location store. "Late" is measured against `promised_at`, never the ETA. The reasons and their precedence (a constant ladder in `internal/support/delays.go`, thresholds recorded in DECISIONS 65):

1. `PAYMENT_PENDING` — PLACED and payment unsettled.
2. `RESTAURANT_SLOW_TO_ACCEPT` — PLACED, paid, unaccepted past the accept limit.
3. `KITCHEN_DELAY` — ACCEPTED past the prep window (the window runs from the ACCEPTED event).
4. `NO_RIDER_AVAILABLE` — READY with no assigned rider.
5. `RIDER_OFFLINE` — assigned rider silent past the location store's own freshness rule (decision 8).
6. `TRAVEL_DELAY` — en route with a rider confirmed online.
7. `NOT_LATE` — inside the late grace, or delivered or cancelled (nothing left to be late for, DECISIONS 66).
8. `UNKNOWN` — late with none of the above matching.

`GET /api/admin/delays` (admin only) lists the currently late orders with status, promised time, minutes late and reason, most overdue first, bounded to 100 rows with a `truncated` flag. The model explains a reason; it never chooses one.

## 12. Bonus

Build in this order, after all mandatory items pass. The ignored-offer cooldown is part of core dispatch, not a bonus.

Each feature has its own env switch, on by default, and every one composes with the mandatory paths unchanged: assignment and capacity still go through the same conditional UPDATEs in the same lock order, and no feature can weaken a mandatory behaviour. The Step 9 instruction skipped the idle tie-breaker, so `IDLE_BAND_M` (section 7) stays unbuilt.

1. **Rate limiting** (`RATE_LIMIT_ENABLED`, DECISIONS 80): fixed-window Redis counters, incremented and expired by one Lua script. Redis down means the request is allowed. The scopes: per-user windows on the authenticated routes — rider routes at `RATE_LIMIT_RIDER_PER_SEC` (default 100), other authenticated routes at `RATE_LIMIT_USER_PER_SEC` (100), `support/ask` at `RATE_LIMIT_SUPPORT_PER_MIN` (20) — and per-IP windows only on login (keyed by IP plus email, checked in the handler after the body parses) and register. Nothing else is limited: the webhook, `eval/actors`, health and docs carry no window, and no per-IP limit exists anywhere on an authenticated route, because the graders' whole simulator load arrives from one machine. A refusal is the standard error envelope with `Retry-After`, cross-origin readable (`Access-Control-Expose-Headers`). `X-Forwarded-For` is honored only when the direct peer is in `TRUSTED_PROXIES` (IPs or CIDRs, empty by default): the rightmost non-trusted hop is the client, and `RemoteAddr` is never rewritten.
2. **Surge awareness** (`SURGE_ENABLED`, DECISIONS 81): see the surge paragraphs in section 7.
3. **Batching** (`BATCHING_ENABLED`, DECISIONS 82): see the batching paragraphs in section 7.

## 13. Testing

Integration tests run against real Postgres and Redis with `go test -race`.

- 100 concurrent accepts of one offer give one assignment.
- Many parallel dispatchers never exceed any rider's capacity.
- Accept racing expiry and cancel leaves `active_orders` and `reserved_orders` correct.
- Concurrent creates with one idempotency key give one order.
- Forged, stale and duplicate webhooks change nothing.
- Every delay reason classifies from its seeded order state; the fallback triggers (error, rate limit, empty answer, no tool, wrong status, wrong time, exhausted rounds) and the no-key path answer from the template, all against a fake Gemini over the real SDK wire.
- Prompt injection in the question cannot fake a status or read another customer's order: the tools stay bound to the caller, and contradictory answers fall back.
- Every illegal state transition returns 409.
- An expired offer raises `ignored_streak` and sets `cooldown_until`. The rider is skipped during the cooldown and eligible after it, and accepting resets both.
- A duplicate expiry job or a cancellation adds no penalty, and neither changes `idle_since`.
- Delivery sets `idle_since` only when the last slot is freed.
- With `IDLE_BAND_M` set, an idle rider inside the band beats a nearer busy one, and a rider outside the band never does.

`cmd/simulator` is Step 8's black-box load and race test: it provisions riders, restaurants and customers through `/api/eval/actors` around a seeded random near point, drives the full order lifecycle over HTTP with the failure behaviours injected on purpose (ignored and 35 s-late offers, doubled accepts, foreign accepts, doubled creates, replayed and bad-signature webhooks, SSE-followed orders), and exits 1 on any broken invariant — double assignment, over-capacity rider, paid order undelivered by the timeout, any 5xx, an unexpected non-2xx, a goroutine leak, or (with `--database-url`) a rider-counters or accepted-offers mismatch in the schema. `make simulate` runs it.

## 14. Deployment

Docker Compose for local use; in production, the two app containers (api and worker) with managed Postgres and Redis. Use a host that does not sleep when idle. Set Redis `maxmemory-policy noeviction` for asynq. Apply migrations with `scripts/migrate.sh up` as a deploy step. `make verify` runs gofmt, vet, build, `go test -race` and `scripts/check-comments.sh`; database-backed tests run only when `TEST_DATABASE_URL` is set (CI sets it).

| Variable | Example or default |
|---|---|
| `DATABASE_URL`, `REDIS_ADDR` | from host |
| `JWT_SECRET` | random, 32+ bytes |
| `WEBHOOK_SECRET` | `whsec_aiopen_r2_test` |
| `EVAL_ENABLED` | `true` only for testing, as it hands out tokens without auth |
| `ADMIN_EMAIL`, `ADMIN_PASSWORD` | seeds the admin (login at `POST /api/auth/login`); fallbacks `admin@tomato.local` / `admin-change-me-1234` |
| `DEFAULT_LAT`, `DEFAULT_LNG` | `28.6139`, `77.2090` — location given to every registered profile |
| `DEFAULT_RIDER_CAPACITY` | `2` — capacity for registered riders and eval actors |
| `DISPATCH_RINGS_KM` | `5` (use `1,3,5` for expanding rings) |
| `SURGE_RING_KM` | `8` |
| `OFFER_TTL` | `30s` |
| `IGNORE_COOLDOWN_BASE`, `IGNORE_COOLDOWN_MAX` | `30s`, `10m` |
| `DISPATCH_MAX_WAIT` | `1h` — a READY order older than this is no longer dispatched or offered; it stays READY |
| `IDLE_BAND_M`, `IDLE_CAP` | `0` (off), `10m` |
| `LLM_API_KEY`, `LLM_MODEL` | optional; no key = template answers only; model default `gemini-3.5-flash-lite` |
| `APP_TIMEZONE` | `Asia/Kolkata` — the zone support quotes times in; tzdata is embedded |
| `CORS_ALLOWED_ORIGINS` | `https://roop-dev.space,https://app.roop-dev.space` — browser origins the API answers cross-origin (DECISIONS 77) |

