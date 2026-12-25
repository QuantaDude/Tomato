# Manual API tests (HTTPyac)

HTTPyac files that exercise the real API over HTTP: the happy paths, the
validation and authorization failures, idempotency replay and conflict, the
order lifecycle, rider location pings, dispatch offers, the signed payment
webhook and SSE order tracking. Nothing here changes API behavior.

## Run them

```sh
# one-time setup: services up, schema applied, development seed loaded
make up
sh scripts/migrate.sh up
make seed-dev

# run one file (all requests, dev environment)
npx httpyac send test/manual/orders.http -e dev -a

# or everything at once
npx httpyac send 'test/manual/*.http' -e dev -a
```

`http-client.env.json` next to the files holds the `dev` environment: the
base URL, the seeded account emails and passwords, and the seed's stable
UUIDs (restaurant and rider ids). The [VS Code REST Client / HTTPyac
extension](https://httpyac.github.io/) runs the same files interactively:
open a file and use "Send Request" per request.

Every file logs in first and captures tokens in `client.global`, so files
are independent of each other. Requests that create orders draw unique
idempotency keys from the clock, so the suite is rerunnable as-is.

## Files

| File | Covers |
| --- | --- |
| `health.http` | liveness, readiness, docs, OpenAPI |
| `auth.http` | register (success and validation), duplicate email, login, `/api/me` |
| `orders.http` | create with and without a drop, validation failures (key, restaurant, items, price, half drop, trailing JSON, null price), order reads, 404/401 |
| `order-lifecycle.http` | the paid flow: paid gate, ACCEPTED, READY, pickup, delivery, terminal states, cancellation |
| `idempotency.http` | replay (200), conflicts on items/restaurant/drop (422), key scoping per customer, price normalization |
| `authorization.http` | role matrix on create/read/transition, unauthenticated calls |
| `rider-location.http` | ping guards (401/403), ingestion (204), validation failures |
| `dispatch.http` | offer guards (401/403), live offer list (200, required keys), accepting a nonexistent offer (404), malformed offer id (400) |
| `payments.http` | the signed webhook: stale and forged signatures (401), a real payment (200 SUCCEEDED), the identical replay (200 duplicate), a reused event id (409), and the accept gate the payment opens |
| `tracking.http` | SSE tracking: guards (401/403/400), a stream over `?access_token=` on an order the file drives to a terminal state (snapshot then close), and the `curl -N` example for a live order |

## Caveats

- `order-lifecycle.http` and `payments.http` continue from the seeded
  scenarios, so their transitions are one-shot. Before a second full pass
  run `make reset-seed-dev` — it restores only the records the seed owns to
  their documented scenarios and leaves everything else (including the
  orders the other files created) in place. Deleting the whole database
  for this is never necessary.
- Seeded fixtures each file consumes or modifies:
  `order-lifecycle.http` consumes `dev-seed-paid-placed` and
  `dev-seed-ready-assigned` and modifies them (paid → accepted → ready →
  picked up → delivered); `payments.http` consumes `dev-seed-unpaid-placed`
  and modifies it (unpaid → paid → accepted); every other file creates
  fresh orders with clock-drawn idempotency keys and only reads the seeded
  accounts (logins) and `http-client.env.json`'s stable UUIDs.
- Running the Go integration tests does not interfere with this suite:
  the seed test seeds inside its own throwaway PostgreSQL schema and its
  own Redis logical database (TEST_SEED_REDIS_DB), never the development
  database; `make seed-dev` may run before or after either.
- Concurrent same-key races are covered by the Go integration tests
  (`TestFiftyConcurrentCreatesWithOneKeyGiveOneOrder`,
  `TestConcurrentSameKeyDifferentRestaurants`), not by this suite.
- `payments.http` signs over exactly the bytes it sends: the signature
  helpers interpolate the same JSON string into `X-Signature` and the
  body, and the HMAC must cover both identically.
- SSE tracking is a streaming connection, not request/response; the
  automated requests in `tracking.http` stream an order the file itself
  drives to a terminal state (one snapshot, then the close), so they
  complete. A live order keeps the connection open — use the file's
  `curl -N` example for that.

## CI

GitHub Actions runs this whole suite on every push and pull request
(`scripts/ci-httpyac.sh` in the `httpyac` job): services, migrations,
the development seed, then every file here. The CI API runs without
`RUN_WORKER`, so no dispatch happens mid-suite and the files stay
order-independent; a separate `production` job boots the API with
`APP_ENV=production` and `RUN_WORKER=true` instead — the seed's guards
refuse outside development, which is why that job does not run this
suite.
