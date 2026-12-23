# Manual API tests (HTTPyac)

HTTPyac files that exercise the real API over HTTP: the happy paths, the
validation and authorization failures, idempotency replay and conflict, the
order lifecycle, and — clearly marked `PENDING` — the endpoints of the
milestones that are not implemented yet (payments, rider location, dispatch
offers, SSE tracking). Nothing here changes API behavior; pending requests
assert the documented 501.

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
| `rider-location.http` | PENDING (Step 4): guards work, the ping itself answers 501 |
| `dispatch.http` | PENDING (Step 5): guards work, offers answer 501 |
| `payments.http` | PENDING (Step 3): the webhook answers 501 |
| `tracking.http` | PENDING (Step 6): SSE, with a curl example for later |

## Caveats

- `order-lifecycle.http` continues from the seeded scenarios (there is no
  way to pay over HTTP before Step 3): the seeded transitions are one-shot.
  Reset and reseed — `make down && docker compose down -v && make up`,
  `sh scripts/migrate.sh up`, `make seed-dev` — before a second full pass.
- Concurrent same-key races are covered by the Go integration tests
  (`TestFiftyConcurrentCreatesWithOneKeyGiveOneOrder`,
  `TestConcurrentSameKeyDifferentRestaurants`), not by this suite.
- `payments.http` cannot demonstrate the signature check yet; the placeholder
  request only proves the route exists and answers 501.
- SSE tracking is a streaming connection, not request/response; the file
  contains a `curl -N` example to use once Step 6 lands.
