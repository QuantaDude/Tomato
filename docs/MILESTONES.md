
# Milestones

The brief's own requirement IDs are M1 to M7, so the work here is numbered in **steps** to avoid confusion.

Do one step per session, in order. Each step builds on the previous one being merged into `main`.
"Done when" lists what the patch must demonstrate.

## Step 1: Foundations
Config, pgx pool and `withTx`, Redis client, error format and validation, register and login, JWT middleware (role guard and UUID ownership guard), seeded admin, `/healthz`, OpenAPI skeleton at `/docs`, `POST /api/eval/actors` behind `EVAL_ENABLED`, a `make verify` target that runs fmt, vet, build, test and `scripts/check-comments.sh`, and CI with Postgres and Redis services.
**Done when:** eval actors return tokens that authenticate on a guarded route; wrong role gives 403; another user's `:id` gives 403; a bad body gives the standard error.

## Step 2: Orders and state machine
`POST /api/orders` (idempotent), `GET /api/orders/:id`, `POST /api/orders/:id/status`, the transition table with roles and cancellation rules, `order_events`.
**Done when:** every illegal transition returns 409; 50 concurrent creates with one key give one order; same key with a different body gives 422.

## Step 3: Rider locations
`POST /api/riders/:id/location`, Redis pipeline (GEOADD, ZADD, PUBLISH), offline sweeper, nearest-rider query helper.
**Done when:** a rider silent for 60 s is excluded from nearest queries even before the sweeper runs; the sweeper cannot remove a rider who just pinged.

## Step 4: Dispatch (the largest step, and what the walkthrough asks about)
Asynq worker, reconciler, offering, `GET /api/riders/:id/offers`, accept, expiry, ignore cooldown, slot release, cancellation (releases the assigned rider and any pending offer in the same transaction, adds no ignore penalty), the `idle_since` clock (moves only when the last live slot is freed; expiry never touches it), `REFUND_REQUIRED` for payments that arrive after cancellation, and `DelayedTaskCheckInterval` of one second.

Further requirements for this step:

- The offers response keeps the required keys `offer_id` and `order_id` and adds `expires_at`, `pickup {lat,lng}`, `drop {lat,lng}` and `distance_m`. Only pending, unexpired offers are listed.
- Enqueue the dispatch task only after the READY transaction commits. Until the real handler exists, nothing may enqueue (the stub returns `ErrNotImplemented`, which asynq would retry 25 times).
- Set `DelayedTaskCheckInterval: time.Second` in the worker's asynq config.
- The 410 test sets `expires_at` in SQL. It does not sleep.
- The expiry penalty is applied only if the offer update changed a row. A duplicate expiry job and a cancellation add none.
- Lock order is always order, then offer, then rider.
- Race tests (`-race`, real Postgres): 100 concurrent accepts of one offer; 300 orders against 100 riders of capacity 2. Assert that no order has two `ACCEPTED` offers and that each rider's `active_orders` equals their assigned undelivered orders.
**Done when:** the race tests in `ARCHITECTURE.md` section 13 pass under `-race`; a late accept returns 410; no order ever has two accepted offers and no rider exceeds capacity; cancelling an order frees the rider and adds no penalty; `idle_since` moves only when the last live slot is freed; a payment for a cancelled order records `REFUND_REQUIRED`.

## Step 5: Tracking and ETA
SSE gateway, hub, snapshot then events, heartbeat, ETA, auth on the stream, no timeout middleware on that route. The stream also accepts `?access_token=` (decision 37), and a test asserts the token never appears in logs.
**Done when:** a client sees snapshot, assignment, location and delivered events in order and the stream closes at the end; ETA changes as the rider moves.

## Step 6: Payments
`POST /api/payments/webhook`, signature check, replay window, event-id idempotency, amount check, restaurant accept gated on payment. A known event id replayed with a different payload or amount returns 409 (compare `payload_hash`, decision 33).
**Done when:** forged, stale and duplicate webhooks leave state unchanged as specified in `DECISIONS.md`; accepting an unpaid order returns `payment_required`.

**Deploy checkpoint (me, not the agent):** deploy and smoke-test with curl, so hosting problems show up early.

## Step 7: AI support and delay classification
`POST /api/support/ask`, tool-calling loop bound to the caller, template fallback with no API key, `GET /api/admin/delays`.
**Done when:** answers match database status exactly; another customer's order is unreachable; no LLM key still gives a correct answer.

## Step 8: Simulator, docs, deploy
`cmd/simulator` (200 orders, 100 moving riders, asserts invariants), README with the SSE documentation, complete OpenAPI, deployment config.
**Done when:** the simulator passes against a fresh deployment.

## Step 9: Bonus (only once Steps 1 to 8 are solid)
Rate limiting, idle tie-breaker, surge ring, batching, in that order.
