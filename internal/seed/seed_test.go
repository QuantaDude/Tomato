package seed

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

// The test secret only signs tokens for the login assertion.
const testSecret = "a-development-secret-that-is-long-enough-for-tests"

func TestSeedIsIdempotent(t *testing.T) {
	t.Parallel()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	// pre-clean: earlier runs (or a manual-suite session that consumed the
	// seeded scenarios) must not change what this test asserts, so the
	// scenarios always start from their seeded positions
	cleanup(t, pool)
	t.Cleanup(func() { cleanup(t, pool) })

	// CI exposes Redis as REDIS_ADDR; the sandbox uses TEST_REDIS_ADDR.
	redisAddr := os.Getenv("TEST_REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = os.Getenv("REDIS_ADDR")
	}
	var client *goredis.Client
	if redisAddr != "" {
		client, err = redisplatform.Open(context.Background(), redisAddr, "", 0)
		if err != nil {
			t.Fatalf("open test redis: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
	}

	ctx := context.Background()
	if err := Run(ctx, Deps{DB: pool, Redis: client, Log: nil}); err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	assertSeededState(t, pool, client)
	first := seededOrderIDs(t, pool)

	if err := Run(ctx, Deps{DB: pool, Redis: client, Log: nil}); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	assertSeededState(t, pool, client)
	second := seededOrderIDs(t, pool)
	for key, id := range first {
		if second[key] != id {
			t.Fatalf("order %s: id = %s on rerun, want the original %s", key, second[key], id)
		}
	}

	// the documented credentials log in with the documented roles
	authService := auth.NewService(pool, []byte(testSecret), auth.Defaults{})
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

	var events int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM order_events WHERE event_type = 'created'
		   AND order_id IN (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`).
		Scan(&events); err != nil {
		t.Fatalf("count created events: %v", err)
	}
	if events != len(scenarios) {
		t.Fatalf("created events = %d, want %d (replays add none)", events, len(scenarios))
	}

	if client != nil {
		seen, err := client.ZCard(ctx, ridersSeenKey).Result()
		if err != nil {
			t.Fatalf("ZCard riders:seen: %v", err)
		}
		if want := int64(onlineRiders()); seen != want {
			t.Fatalf("riders:seen members = %d, want %d", seen, want)
		}
		for _, r := range riders {
			if !r.online {
				continue
			}
			pos, err := client.GeoPos(ctx, ridersGeoKey, r.id.String()).Result()
			if err != nil || len(pos) == 0 || pos[0] == nil {
				t.Fatalf("riders:geo missing %s: %v", r.id, err)
			}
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

func strPtr(s string) *string { return &s }

// cleanup removes exactly the rows the seed owns, in FK-safe order, plus the
// Redis members it added. Foreign rows (e.g. manual-suite orders at a seeded
// restaurant) may pin the shared profiles; that is logged, not failed.
func cleanup(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`DELETE FROM order_events WHERE order_id IN
		   (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`); err != nil {
		t.Errorf("cleanup order_events: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM orders WHERE idempotency_key LIKE 'dev-seed-%'`); err != nil {
		t.Errorf("cleanup orders: %v", err)
	}
	for _, stmt := range []string{
		`DELETE FROM riders WHERE id = ANY($1::uuid[])`,
		`DELETE FROM restaurants WHERE id = ANY($1::uuid[])`,
		`DELETE FROM customers WHERE id = ANY($1::uuid[])`,
		`DELETE FROM users WHERE id = ANY($1::uuid[])`,
	} {
		if _, err := pool.Exec(ctx, stmt, seededIDs()); err != nil {
			t.Logf("cleanup %q left rows in place (foreign rows may pin them): %v", stmt, err)
		}
	}

	redisAddr := os.Getenv("TEST_REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = os.Getenv("REDIS_ADDR")
	}
	if redisAddr == "" {
		return
	}
	client, err := redisplatform.Open(ctx, redisAddr, "", 0)
	if err != nil {
		return
	}
	defer client.Close()
	members := make([]any, 0, len(riders))
	for _, r := range riders {
		members = append(members, r.id.String())
	}
	_ = client.ZRem(ctx, ridersSeenKey, members...).Err()
	_ = client.ZRem(ctx, ridersGeoKey, members...).Err()
}
