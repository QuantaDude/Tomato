<!-- Verbatim copy of the competition brief. Do not edit or paraphrase. -->

# Tomato Live: order dispatch and live tracking backend

## Overview

Tomato does 50,000 orders a day in one city. When food is ready, the nearest free rider must be assigned within seconds. No order may go to two riders, no rider may take more than they can carry, and customers must see the rider move live with an ETA. Build the backend. A frontend is optional; the API is what we test.

## Architecture expected

Order API, an async dispatch worker driven by a queue (never inside the HTTP request), rider location ingestion (pings every 5 seconds), and a realtime gateway (WebSocket or SSE) for tracking. One deployable with clear modules is fine.

## Required contract

POST /api/orders (with an Idempotency-Key header), POST /api/orders/:id/status, POST /api/riders/:id/location, POST /api/riders/:id/offers/:offerId/accept, GET /api/orders/:id, and GET /api/orders/:id/track (SSE) or a WebSocket channel documented in the README. OpenAPI docs at /docs.

Test hooks our automated tests use (keep them exactly):

POST /api/eval/actors with {"riders": n, "restaurants": n, "customers": n, "near": {"lat", "lng"}, "rider_capacity": 2} returns {"riders": [{"id", "token", "capacity"}], "restaurants": [{"id", "token"}], "customers": [{"id", "token"}]}. Enable it with an env flag on your deployment.

GET /api/riders/:id/offers returns {"offers": [{"offer_id", "order_id"}]} for that rider.

Payment webhook at POST /api/payments/webhook, body {"id", "type": "payment.succeeded", "data": {"order_id", "amount"}}, header X-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>. Set the webhook secret on your deployment to whsec_aiopen_r2_test so our tests can sign events.

Order JSON includes id, status and total.

Your GitHub repo must be public, created after the brief unlocks.

## Core requirements

### Mandatory

**M1 Auth and roles:** customer, restaurant, rider, admin (JWT), input validation, one consistent error format.

**M2 Order state machine:** only legal transitions (PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED, with cancellation rules). Idempotent order creation.

**M3 Rider locations:** high-frequency pings stored efficiently (Redis GEO, PostGIS or similar). Riders silent for 60 seconds go offline.

**M4 Dispatch:** when an order is READY, offer it to the nearest available rider in a radius. Accept within 30 seconds or it moves to the next rider. Safe under parallel dispatch: never two riders for one order, never more than capacity for one rider.

**M5 Live tracking:** customers subscribe to their order and get rider location and status in real time, with an ETA that updates.

**M6 Payments:** a mock provider sends a signed webhook. Verify the signature, process it idempotently, and only accept the order after payment succeeds.

**M7 AI support:** POST /api/support/ask answers "where is my order?" and "why is it late?" from real order data through tool calls, never inventing a status. Also classify delay reasons for ops.

### Good to have

**G1** Integration tests for dispatch races.

**G2** A simulator script that creates 200 orders and 100 moving riders.

### Bonus

Batching 2 orders on one route to one rider. Surge-aware assignment. Rate limiting.

## Evaluation checklist

| Area | What we look for | Points |
|---|---|---|
| API design and auth | Roles, validation, errors, docs | 10 |
| State machine and idempotency | Illegal transitions rejected, no duplicate orders | 15 |
| Location store | Efficient writes, nearest-rider queries, offline detection | 10 |
| Dispatch under concurrency | Our simulator: 100 riders, 300 orders in 2 minutes, zero double assignment | 20 |
| Realtime tracking and ETA | Events arrive, ETA sensible | 15 |
| Payment webhook | Forged and replayed webhooks rejected | 10 |
| AI support | Grounded answers, no invented status | 10 |
| Engineering | Tests, deployment, docs | 10 |
| Bonus | Any bonus feature, working live | +30 |

Walkthrough will ask about: how you prevent double assignment, what happens when a rider accepts after the timeout, and how location writes scale.
