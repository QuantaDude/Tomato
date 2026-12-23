# Decisions and assumptions

Where the brief is silent. Add entries; do not delete them. Mark anything the organisers confirm.

1. **Request bodies (not specified in the brief).** Orders: `{"restaurant_id","items":[{"name","qty","price"}],"drop":{"lat","lng"}}`, with `drop` defaulting to the customer's stored location. Status: `{"status":"READY"}`. Location: `{"lat","lng"}`. The server computes `total` from the items. *Open: confirm if possible.*
2. **Payment gates acceptance.** Payment does not move an order to ACCEPTED. The restaurant does, and gets `payment_required` until the order is paid.
3. **Webhook replays.** A stale timestamp (more than 300 s off) gives 401. A repeat of a known event id inside the window gives 200 `{"duplicate":true}` and changes nothing. *Open: a test may expect a non-2xx for a replay.*
4. **Cancellation.** PLACED: customer, restaurant, admin. ACCEPTED: restaurant, admin. READY: admin. Nobody after PICKED_UP.
5. **Eval actors.** Riders are not online until their first ping. Restaurants are placed at `near`. Customers get a default location near `near`.
6. **Capacity is reserved when an offer is made**, not when it is accepted.
7. **Money** is `NUMERIC(12,2)`. A webhook `amount` must equal `total` as a decimal.
8. **A rider who goes offline after accepting** keeps the order. It is flagged for ops. There is no automatic reassignment.
9. **The ignore cooldown is core dispatch.** The idle tie-breaker (`IDLE_BAND_M`) is off by default.
10. **Registration body.** `{"email","password","role","name"}` with role ∈ customer, restaurant, rider (never admin). No location fields: every profile gets `DEFAULT_LAT`/`DEFAULT_LNG` (28.6139, 77.2090), and registered riders get `DEFAULT_RIDER_CAPACITY` (2). Register answers 201 `{"id","role"}`; login answers 200 `{"token","id","role"}`; tokens live 24 h.
11. **Error envelope details.** `details` is always present and always carries the request's `request_id`; validation failures add a `fields` array. Internal errors never leak SQL.
12. **Binary layout.** Two thin binaries, `cmd/api` and `cmd/worker`, sharing `internal/`. ARCHITECTURE section 2 was updated to match; merging them later needs no code changes.
13. **Eval actors defaults.** Every body field is optional: counts default to 0, `near` defaults to `DEFAULT_LAT`/`DEFAULT_LNG`, `rider_capacity` defaults to `DEFAULT_RIDER_CAPACITY`. Counts are capped at 5000 per role, capacity at 50. Eval emails are random `@tomato.test`; passwords are random and bcrypt-hashed at `MinCost` because actors authenticate by token only.
14. **Seeded admin.** `ADMIN_EMAIL`/`ADMIN_PASSWORD` upsert the admin at API startup (fail fast if the email belongs to a non-admin). Fallbacks `admin@tomato.local`/`admin-change-me-1234` with a startup warning. Reseeding updates the password.
15. **Non-UUID `:id` path parameters** give 400 `validation_failed`, before ownership is checked.
16. **Idempotent create responses.** The creator gets 201 with the order; a replay of the same key and the same canonical body gets 200 with the same order. The canonical hash covers the body as sent (drop omitted stays omitted, prices normalized to two decimals), not the defaults the server filled in, so `drop` defaulted from the profile and an explicit equal `drop` hash differently. Idempotency keys are scoped per customer: two customers may use the same key independently.
17. **promised_at = created_at + 15 minutes** (the default prep time from section 8), set by the database clock at creation. The ETA step can refine it later.
18. **Forward transitions follow the section 5 diagram strictly**: restaurant for ACCEPTED and READY (plus admin), the assigned rider for PICKED_UP and DELIVERED, nobody else — an admin cannot force a pickup. Cancellation rights are the separate matrix (customer PLACED, restaurant PLACED/ACCEPTED, admin everywhere until PICKED_UP). A legal edge with the wrong role or a foreign order is 403; an illegal edge is 409 even for admin.
19. **Unknown restaurant on create** is 400 `validation_failed` with field `restaurant_id` (FK violation mapped), not 404, because the reference is part of the request body. GET order visibility: owner customer, owning restaurant, assigned rider, admin; everyone else gets 403 (existence is not hidden).
20. **order_events**: one `created` row at creation (payload carries the idempotency key), one `status_changed` row per transition (payload `{"from","to"}`). Delivering or cancelling an order with an assigned rider decrements that rider's `active_orders` in the same transaction, guarded by `active_orders > 0`.
