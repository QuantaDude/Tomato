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
