package seed

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
)

// The test secret only signs tokens for the login assertion.
const testSecret = "a-development-secret-that-is-long-enough-for-tests"

// TestSeedIsIdempotent proves the seed's contract in an isolated schema and
// the seed-test Redis database: run one creates the documented accounts,
// six scenarios and presence; a rerun duplicates nothing; stable ids stay.
func TestSeedIsIdempotent(t *testing.T) {
	// not parallel: the reserved seed-test Redis logical database is shared
	// with TestResetRestoresScenarios, so the package's two tests run
	// sequentially; every other resource is exclusive to this run
	h := newHarness(t)
	ctx := context.Background()

	if err := Run(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	assertSeededState(t, h.pool, h.redis)
	firstOrders := seededOrderIDs(t, h.pool)
	firstAccounts := seededAccountIDs(t, h.pool)

	if err := Run(ctx, Deps{DB: h.pool, Redis: h.redis}); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	assertSeededState(t, h.pool, h.redis)
	secondOrders := seededOrderIDs(t, h.pool)
	for key, id := range firstOrders {
		if secondOrders[key] != id {
			t.Fatalf("order %s: id = %s on rerun, want the original %s", key, secondOrders[key], id)
		}
	}
	secondAccounts := seededAccountIDs(t, h.pool)
	for email, id := range firstAccounts {
		if secondAccounts[email] != id {
			t.Fatalf("account %s: id = %s on rerun, want the original %s", email, secondAccounts[email], id)
		}
	}

	// the documented credentials log in with the documented roles
	authService := auth.NewService(h.pool, []byte(testSecret), auth.Defaults{})
	for _, account := range []struct {
		email    string
		password string
		role     auth.Role
	}{
		{"dev-admin@tomato.local", adminPassword, auth.RoleAdmin},
		{"dev-customer-1@tomato.local", customerPassword, auth.RoleCustomer},
		{"dev-restaurant-2@tomato.local", restaurantPassword, auth.RoleRestaurant},
		{"dev-rider-5@tomato.local", riderPassword, auth.RoleRider},
	} {
		result, err := authService.Login(ctx, account.email, account.password)
		if err != nil {
			t.Fatalf("login %s: %v", account.email, err)
		}
		if result.Role != account.role {
			t.Fatalf("login %s: role = %s, want %s", account.email, result.Role, account.role)
		}
	}
	// a wrong password is rejected, so the stored hash is a real hash
	if _, err := authService.Login(ctx, "dev-admin@tomato.local", "wrong"); err == nil {
		t.Fatal("login with a wrong password succeeded")
	}
}

// assertSeededState checks the seed's full documented contract: rows, the
// six scenarios, one created event per order, rider counters and capacity,
// an ACCEPTED offer per assigned order, no seed-owned payment events, and
// correct Redis presence.
func assertSeededState(t *testing.T, pool *pgxpool.Pool, client *goredis.Client) {
	t.Helper()
	ctx := context.Background()

	var users, customerRows, restaurantRows, riderRows int
	if err := pool.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM users WHERE email LIKE 'dev-%@tomato.local'),
		        (SELECT count(*) FROM customers WHERE id = ANY($1::uuid[])),
		        (SELECT count(*) FROM restaurants WHERE id = ANY($1::uuid[])),
		        (SELECT count(*) FROM riders WHERE id = ANY($1::uuid[]))`,
		seededIDs()).Scan(&users, &customerRows, &restaurantRows, &riderRows); err != nil {
		t.Fatalf("count seeded rows: %v", err)
	}
	if users != 15 || customerRows != 3 || restaurantRows != 3 || riderRows != 8 {
		t.Fatalf("seeded rows: users = %d, customers = %d, restaurants = %d, riders = %d; want 15/3/3/8",
			users, customerRows, restaurantRows, riderRows)
	}

	rider5 := ridersData(4).id
	rider6 := ridersData(5).id
	rider3 := ridersData(2).id
	rider4 := ridersData(3).id
	rider1 := ridersData(0).id
	for _, tc := range []struct {
		name  string
		query string
		args  any
	}{
		{"rider 1 has capacity 1", `SELECT capacity = 1 FROM riders WHERE id = $1`, rider1},
		{"rider 3 is unavailable", `SELECT is_available = false FROM riders WHERE id = $1`, rider3},
		{"rider 4 is cooling off after ignored offers",
			`SELECT ignored_streak = 3 AND cooldown_until IS NOT NULL FROM riders WHERE id = $1`, rider4},
		{"rider 5 carries the assigned order",
			`SELECT active_orders = 1 FROM riders WHERE id = $1`, rider5},
		{"rider 6 delivered and is free again",
			`SELECT active_orders = 0 FROM riders WHERE id = $1`, rider6},
	} {
		var got bool
		if err := pool.QueryRow(ctx, tc.query, tc.args).Scan(&got); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !got {
			t.Fatalf("%s: query returned false", tc.name)
		}
	}

	for _, tc := range []struct {
		name, key, status, payment string
		assigned                   *string
	}{
		{"unpaid placed", "dev-seed-unpaid-placed", "PLACED", "PENDING", nil},
		{"paid placed", "dev-seed-paid-placed", "PLACED", "SUCCEEDED", nil},
		{"accepted", "dev-seed-accepted", "ACCEPTED", "SUCCEEDED", nil},
		{"ready unassigned", "dev-seed-ready-unassigned", "READY", "SUCCEEDED", nil},
		{"ready assigned", "dev-seed-ready-assigned", "READY", "SUCCEEDED",
			strPtr(rider5.String())},
		{"delivered", "dev-seed-delivered", "DELIVERED", "SUCCEEDED",
			strPtr(rider6.String())},
	} {
		var status, payment string
		var assigned *string
		if err := pool.QueryRow(ctx,
			`SELECT status, payment_status, assigned_rider_id::text FROM orders WHERE idempotency_key = $1`,
			tc.key).Scan(&status, &payment, &assigned); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if status != tc.status || payment != tc.payment {
			t.Fatalf("%s: status/payment = %s/%s, want %s/%s", tc.name, status, payment, tc.status, tc.payment)
		}
		if (assigned == nil) != (tc.assigned == nil) ||
			(assigned != nil && *assigned != *tc.assigned) {
			t.Fatalf("%s: assigned_rider_id = %v, want %v", tc.name, assigned, tc.assigned)
		}
	}

	// exactly one created event per seeded order: replays must add none
	rows, err := pool.Query(ctx, `
		SELECT o.idempotency_key, count(e.id)
		FROM orders o
		LEFT JOIN order_events e ON e.order_id = o.id AND e.event_type = 'created'
		WHERE o.idempotency_key LIKE 'dev-seed-%'
		GROUP BY o.idempotency_key`)
	if err != nil {
		t.Fatalf("query created events: %v", err)
	}
	createdEvents := map[string]int{}
	for rows.Next() {
		var key string
		var events int
		if err := rows.Scan(&key, &events); err != nil {
			t.Fatalf("scan created events: %v", err)
		}
		createdEvents[key] = events
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate created events: %v", err)
	}
	rows.Close()
	if len(createdEvents) != len(scenarios) {
		t.Fatalf("seeded orders = %d, want %d (no duplicates)", len(createdEvents), len(scenarios))
	}
	for key, events := range createdEvents {
		if events != 1 {
			t.Fatalf("order %s has %d created events, want exactly 1", key, events)
		}
	}

	// the seed owns no payment event; a reset must leave none behind
	var payments int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_events WHERE order_id IN
	   (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`).Scan(&payments); err != nil {
		t.Fatalf("count payment events: %v", err)
	}
	if payments != 0 {
		t.Fatalf("payment events for seeded orders = %d, want 0", payments)
	}

	// every assigned seed order carries exactly its ACCEPTED offer row
	offerRows, err := pool.Query(ctx, `
		SELECT o.idempotency_key, f.rider_id::text, f.status, f.responded_at IS NOT NULL
		FROM offers f JOIN orders o ON o.id = f.order_id
		WHERE o.idempotency_key LIKE 'dev-seed-%'`)
	if err != nil {
		t.Fatalf("query seed offers: %v", err)
	}
	defer offerRows.Close()
	type offerRow struct {
		rider, status string
		responded     bool
	}
	offers := map[string]offerRow{}
	for offerRows.Next() {
		var key, rider, status string
		var responded bool
		if err := offerRows.Scan(&key, &rider, &status, &responded); err != nil {
			t.Fatalf("scan seed offer: %v", err)
		}
		offers[key] = offerRow{rider, status, responded}
	}
	if err := offerRows.Err(); err != nil {
		t.Fatalf("iterate seed offers: %v", err)
	}
	wantOffers := map[string]string{
		"dev-seed-ready-assigned": riders[4].id.String(),
		"dev-seed-delivered":      riders[5].id.String(),
	}
	if len(offers) != len(wantOffers) {
		t.Fatalf("seed offers = %d, want %d (%v)", len(offers), len(wantOffers), offers)
	}
	for key, rider := range wantOffers {
		offer, ok := offers[key]
		if !ok {
			t.Fatalf("order %s has no offer row", key)
		}
		if offer.rider != rider || offer.status != "ACCEPTED" || !offer.responded {
			t.Fatalf("offer for %s = %+v, want rider %s ACCEPTED and responded",
				key, offer, rider)
		}
	}

	assertRiderInvariants(t, pool)
	assertRedisPresence(t, client)
}

// assertRiderInvariants checks every seeded rider: active_orders equals the
// live assignments (READY or PICKED_UP), and the capacity constraint holds.
func assertRiderInvariants(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT r.id, r.active_orders, r.reserved_orders, r.capacity,
		       (SELECT count(*) FROM orders o
		        WHERE o.assigned_rider_id = r.id AND o.status IN ('READY', 'PICKED_UP')) AS live
		FROM riders r`)
	if err != nil {
		t.Fatalf("query rider invariants: %v", err)
	}
	defer rows.Close()
	checked := 0
	for rows.Next() {
		var id uuid.UUID
		var active, reserved, capacity, live int
		if err := rows.Scan(&id, &active, &reserved, &capacity, &live); err != nil {
			t.Fatalf("scan rider invariant: %v", err)
		}
		if active != live {
			t.Fatalf("rider %s: active_orders = %d, live assignments = %d", id, active, live)
		}
		if active+reserved > capacity {
			t.Fatalf("rider %s: active %d + reserved %d exceeds capacity %d", id, active, reserved, capacity)
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate rider invariants: %v", err)
	}
	if checked != len(riders) {
		t.Fatalf("rider rows = %d, want %d", checked, len(riders))
	}
}

// assertRedisPresence checks the Redis contract in the isolated test
// database: online riders in GEO at their seeded positions with fresh seen
// scores, offline riders absent from both keys, nothing duplicated.
func assertRedisPresence(t *testing.T, client *goredis.Client) {
	t.Helper()
	if client == nil {
		return // no Redis address configured; presence stays unasserted
	}
	ctx := context.Background()
	want := int64(onlineRiders())
	for _, key := range []string{ridersGeoKey, ridersSeenKey} {
		members, err := client.ZCard(ctx, key).Result()
		if err != nil {
			t.Fatalf("ZCard %s: %v", key, err)
		}
		if members != want {
			t.Fatalf("%s members = %d, want %d (no duplicates)", key, members, want)
		}
	}
	for _, r := range riders {
		if r.online {
			pos, err := client.GeoPos(ctx, ridersGeoKey, r.id.String()).Result()
			if err != nil || len(pos) == 0 || pos[0] == nil {
				t.Fatalf("riders:geo missing %s: %v", r.id, err)
			}
			// GEO hashes coordinates (52-bit geohash), so compare with a
			// tolerance well below the rider spacing but above that loss
			if math.Abs(pos[0].Longitude-r.lng) > 1e-4 || math.Abs(pos[0].Latitude-r.lat) > 1e-4 {
				t.Fatalf("riders:geo position for %s = (%v, %v), want (%v, %v)",
					r.id, pos[0].Longitude, pos[0].Latitude, r.lng, r.lat)
			}
			score, err := client.ZScore(ctx, ridersSeenKey, r.id.String()).Result()
			if err != nil {
				t.Fatalf("riders:seen missing %s: %v", r.id, err)
			}
			if age := time.Now().Unix() - int64(score); age < 0 || age > 120 {
				t.Fatalf("riders:seen entry for %s is %ds old, want a fresh score", r.id, age)
			}
			continue
		}
		// offline riders must be absent from the seeded online set
		if err := client.ZScore(ctx, ridersSeenKey, r.id.String()).Err(); err != goredis.Nil {
			t.Fatalf("riders:seen unexpectedly contains offline rider %s: %v", r.id, err)
		}
		pos, err := client.GeoPos(ctx, ridersGeoKey, r.id.String()).Result()
		if err != nil || len(pos) != 1 || pos[0] != nil {
			t.Fatalf("riders:geo unexpectedly contains offline rider %s: %v", r.id, err)
		}
	}
}

// seededIDs collects every stable id the seed owns, for counts and cleanup.
func seededIDs() []uuid.UUID {
	ids := make([]uuid.UUID, 0, 15)
	ids = append(ids, adminID)
	for _, c := range customers {
		ids = append(ids, c.id)
	}
	for _, r := range restaurants {
		ids = append(ids, r.id)
	}
	for _, r := range riders {
		ids = append(ids, r.id)
	}
	return ids
}

func ridersData(i int) riderSeed { return riders[i] }

func seededOrderIDs(t *testing.T, pool *pgxpool.Pool) map[string]uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT idempotency_key, id FROM orders WHERE idempotency_key LIKE 'dev-seed-%'`)
	if err != nil {
		t.Fatalf("load seeded orders: %v", err)
	}
	defer rows.Close()
	ids := map[string]uuid.UUID{}
	for rows.Next() {
		var key string
		var id uuid.UUID
		if err := rows.Scan(&key, &id); err != nil {
			t.Fatalf("scan seeded order: %v", err)
		}
		ids[key] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate seeded orders: %v", err)
	}
	if len(ids) != len(scenarios) {
		t.Fatalf("seeded orders = %d, want %d", len(ids), len(scenarios))
	}
	return ids
}

// seededAccountIDs maps dev account emails to their stable ids so the test
// can prove a rerun keeps the same account rows, not just the same count.
func seededAccountIDs(t *testing.T, pool *pgxpool.Pool) map[string]uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT email, id FROM users WHERE email LIKE 'dev-%@tomato.local'`)
	if err != nil {
		t.Fatalf("load seeded accounts: %v", err)
	}
	defer rows.Close()
	ids := map[string]uuid.UUID{}
	for rows.Next() {
		var email string
		var id uuid.UUID
		if err := rows.Scan(&email, &id); err != nil {
			t.Fatalf("scan seeded account: %v", err)
		}
		ids[email] = id
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate seeded accounts: %v", err)
	}
	if len(ids) != 15 {
		t.Fatalf("seeded accounts = %d, want 15", len(ids))
	}
	return ids
}

func strPtr(s string) *string { return &s }
