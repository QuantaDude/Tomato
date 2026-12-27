package webapp

import (
	"context"
	"testing"
	"time"
)

// fleetCountersFixture inserts one order per interesting state so the
// counters query has something real to count; the fixture erases itself
// (the schema is shared, and leaked late orders break the API's listing).
func fleetCountersFixture(t *testing.T, s *Server, key string) {
	t.Helper()
	ctx := context.Background()
	var cust, rest string
	if err := s.db.QueryRow(ctx, `
                WITH c AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('fleet-' || $1 || '@t.local', 'h', 'customer')
                        RETURNING id)
                INSERT INTO customers (id, name) SELECT id, 'fleet' FROM c
                RETURNING id`, key).Scan(&cust); err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	if err := s.db.QueryRow(ctx, `
                WITH u AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('fleet-r-' || $1 || '@t.local', 'h', 'restaurant')
                        RETURNING id)
                INSERT INTO restaurants (id, name, lat, lng)
                SELECT id, 'fleet-kitchen', 28.61, 77.20 FROM u
                RETURNING id`, key).Scan(&rest); err != nil {
		t.Fatalf("seed restaurant: %v", err)
	}
	now := time.Now()
	for i, row := range []struct {
		status   string
		promised time.Time
	}{
		{"PLACED", now.Add(30 * time.Minute)},
		{"ACCEPTED", now.Add(20 * time.Minute)},
		{"READY", now.Add(10 * time.Minute)},
		{"PICKED_UP", now.Add(5 * time.Minute)},
		{"DELIVERED", now.Add(5 * time.Minute)},
		{"PLACED", now.Add(-25 * time.Minute)},
	} {
		if _, err := s.db.Exec(ctx, `
                        INSERT INTO orders (customer_id, restaurant_id, idempotency_key,
                                request_hash, status, payment_status, items, total,
                                delivery_lat, delivery_lng, promised_at, ready_at, created_at)
                        VALUES ($1, $2, $3, 'h', $4,
                                CASE WHEN $4 = 'DELIVERED' THEN 'REFUNDED' ELSE 'SUCCEEDED' END,
                                '[]'::jsonb, 100, 28.61, 77.20, $5,
                                CASE WHEN $4 IN ('READY','PICKED_UP','DELIVERED')
                                        THEN now() - interval '30 minutes' ELSE NULL END,
                                now() - interval '1 hour')`,
			cust, rest, key+"-"+row.status+string(rune('a'+i)),
			row.status, row.promised); err != nil {
			t.Fatalf("seed order %s: %v", row.status, err)
		}
	}
	t.Cleanup(func() {
		steps := []struct {
			q    string
			args []any
		}{
			{`DELETE FROM orders WHERE idempotency_key LIKE $1 || '-%'`, []any{key}},
			{`DELETE FROM customers WHERE id = $1::uuid`, []any{cust}},
			{`DELETE FROM restaurants WHERE id = $1::uuid`, []any{rest}},
			{`DELETE FROM users WHERE id IN ($1::uuid, $2::uuid)`, []any{cust, rest}},
		}
		for _, step := range steps {
			if _, err := s.db.Exec(context.Background(), step.q, step.args...); err != nil {
				t.Errorf("clean counters fixture: %v", err)
			}
		}
	})
}

// TestAdminCountersCountsStates runs the KPI query against real rows:
// five undelivered plus one delivered, one of them past its promise.
func TestAdminCountersCountsStates(t *testing.T) {
	server, _ := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	fleetCountersFixture(t, server, key)

	got, err := server.adminCountersNow(context.Background())
	if err != nil {
		t.Fatalf("adminCountersNow: %v", err)
	}
	if got.Active < 5 || got.Late < 1 || got.Placed24h < 6 {
		t.Fatalf("counters low: %+v", got)
	}
	// the rig database carries earlier rows, so the assertion is a floor
	late, err := server.lateStubs(context.Background(), 8)
	if err != nil {
		t.Fatalf("lateStubs: %v", err)
	}
	if len(late) < 1 || (len(late) > 1 && late[0].Minutes < late[1].Minutes) {
		t.Fatalf("late stubs wrong: %+v", late)
	}
}

// TestSurgeStateWithoutService answers off when dispatch never booted.
func TestSurgeStateWithoutService(t *testing.T) {
	server, _ := newTestServer(t, nil, nil)
	if got := server.surgeStateNow(context.Background()); got.Surge {
		t.Fatalf("surge without service: %+v", got)
	}
}
