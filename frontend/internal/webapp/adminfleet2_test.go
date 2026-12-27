package webapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/riders"
)

// fleetAdminCookie seeds a throwaway admin and signs them in; the admin
// gate answers anything else with a redirect or a 403.
func fleetAdminCookie(t *testing.T, server *Server, pool *pgxpool.Pool) *http.Cookie {
	t.Helper()
	email := "fleet-admin-" + uuid.NewString()[:8] + "@admin.test"
	if err := auth.EnsureAdmin(context.Background(), pool, email, "admin-password-1234"); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	login := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {email}, "password": {"admin-password-1234"},
	})
	if login.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d, want 303", login.Code)
	}
	return login.Result().Cookies()[0]
}

// fleetRidersFixture seeds two riders: one fully loaded (1/1), one idle
// (0/2), the two load shapes the table must render.
func fleetRidersFixture(t *testing.T, pool *pgxpool.Pool, key string) (idA, idB, emailA, emailB string) {
	t.Helper()
	ctx := context.Background()
	emailA = "rider-a-" + key + "@t.local"
	emailB = "rider-b-" + key + "@t.local"
	if err := pool.QueryRow(ctx, `
                WITH u AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ($1, 'h', 'rider') RETURNING id)
                INSERT INTO riders (id, capacity, active_orders)
                SELECT id, 1, 1 FROM u RETURNING id::text`, emailA).Scan(&idA); err != nil {
		t.Fatalf("seed loaded rider: %v", err)
	}
	if err := pool.QueryRow(ctx, `
                WITH u AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ($1, 'h', 'rider') RETURNING id)
                INSERT INTO riders (id, capacity)
                SELECT id, 2 FROM u RETURNING id::text`, emailB).Scan(&idB); err != nil {
		t.Fatalf("seed idle rider: %v", err)
	}
	// the fixture erases itself so repeat runs keep the totals exact
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx,
			`DELETE FROM riders WHERE id IN ($1::uuid, $2::uuid)`, idA, idB); err != nil {
			t.Errorf("clean fixture riders: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`DELETE FROM users WHERE id IN ($1::uuid, $2::uuid)`, idA, idB); err != nil {
			t.Errorf("clean fixture users: %v", err)
		}
	})
	return idA, idB, emailA, emailB
}

// fleetMapFixture seeds one catalog restaurant and one undelivered order,
// so the bridge carries one of each marker kind.
func fleetMapFixture(t *testing.T, pool *pgxpool.Pool, key string) (restaurantName, orderID string) {
	t.Helper()
	ctx := context.Background()
	restaurantName = "Map Kitchen " + key
	var restID string
	if err := pool.QueryRow(ctx, `
                WITH u AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('map-r-' || $1 || '@t.local', 'h', 'restaurant') RETURNING id),
                r AS (
                        INSERT INTO restaurants (id, name, lat, lng)
                        SELECT id, $2, 28.61, 77.20 FROM u RETURNING id)
                INSERT INTO web_catalog_restaurants
                        (restaurant_id, cuisine, rating, eta_minutes_min, eta_minutes_max, price_band, sort)
                SELECT id, 'North Indian', 4.5, 15, 35, '₹', -999 FROM r
                RETURNING restaurant_id::text`, key, restaurantName).Scan(&restID); err != nil {
		t.Fatalf("seed catalog restaurant: %v", err)
	}
	var custID string
	if err := pool.QueryRow(ctx, `
                WITH c AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('map-c-' || $1 || '@t.local', 'h', 'customer') RETURNING id)
                INSERT INTO customers (id, name) SELECT id, 'map' FROM c RETURNING id`, key).
		Scan(&custID); err != nil {
		t.Fatalf("seed map customer: %v", err)
	}
	if err := pool.QueryRow(ctx, `
                INSERT INTO orders (customer_id, restaurant_id, idempotency_key, request_hash,
                        status, payment_status, items, total, delivery_lat, delivery_lng, promised_at)
                VALUES ($1, $2, $3, 'h', 'PLACED', 'SUCCEEDED', '[]'::jsonb, 100,
                        28.615, 77.205, now() + interval '30 minutes')
                RETURNING id::text`, custID, restID, "map-o-"+key).Scan(&orderID); err != nil {
		t.Fatalf("seed map order: %v", err)
	}
	// the fixture erases itself so repeat runs keep the bridge exact
	t.Cleanup(func() {
		steps := []struct {
			q    string
			args []any
		}{
			{`DELETE FROM orders WHERE idempotency_key = $1`, []any{"map-o-" + key}},
			{`DELETE FROM web_catalog_restaurants WHERE restaurant_id = $1::uuid`, []any{restID}},
			{`DELETE FROM customers WHERE id = $1::uuid`, []any{custID}},
			{`DELETE FROM restaurants WHERE id = $1::uuid`, []any{restID}},
			{`DELETE FROM users WHERE id IN ($1::uuid, $2::uuid)`, []any{custID, restID}},
		}
		for _, step := range steps {
			if _, err := pool.Exec(ctx, step.q, step.args...); err != nil {
				t.Errorf("clean map fixture: %v", err)
			}
		}
	})
	return restaurantName, orderID
}

// TestAdminRidersListing renders the fixture fleet with both load shapes,
// the summary strip's sums and the full email in the title attribute.
func TestAdminRidersListing(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := fleetAdminCookie(t, server, pool)
	_, _, emailA, emailB := fleetRidersFixture(t, pool, uuid.NewString()[:8])

	page := doGet(t, server, "/admin/riders", cookie)
	if page.Code != http.StatusOK {
		t.Fatalf("riders page status = %d, want 200", page.Code)
	}
	body := page.Body.String()
	// rows assert through windows so neighbours in a shared database
	// cannot blur the two fixture rows
	if row := rowAfter(body, `title="`+emailA+`"`); !strings.Contains(row, "1/1") {
		t.Fatalf("loaded rider row missing 1/1: %s", row)
	}
	if row := rowAfter(body, `title="`+emailB+`"`); !strings.Contains(row, "0/2") {
		t.Fatalf("idle rider row missing 0/2: %s", row)
	}
	for _, want := range fleetSummaryWant(t, pool, 0) {
		if !strings.Contains(body, want) {
			t.Fatalf("riders page missing %q", want)
		}
	}
	if strings.Contains(body, "SELECT") || strings.Contains(body, "riders rd") {
		t.Fatalf("riders page leaks SQL: %s", body)
	}
}

// fleetSummaryWant derives the summary strip's exact phrases from the
// database itself, so residue from other suites cannot skew them.
func fleetSummaryWant(t *testing.T, pool *pgxpool.Pool, online int) []string {
	t.Helper()
	var total, busy, loadSum, capSum int
	if err := pool.QueryRow(context.Background(), `
                SELECT count(*),
                       count(*) FILTER (WHERE active_orders > 0),
                       coalesce(sum(active_orders + reserved_orders), 0),
                       coalesce(sum(capacity), 0)
                  FROM riders`).Scan(&total, &busy, &loadSum, &capSum); err != nil {
		t.Fatalf("read rider totals: %v", err)
	}
	return []string{
		fmt.Sprintf("%d online of %d riders", online, total),
		fmt.Sprintf("%d busy", busy),
		fmt.Sprintf("load %d of capacity %d", loadSum, capSum),
	}
}

// TestAdminRidersOnlineFilterWithoutRedis proves the degraded answer: no
// Redis means everyone offline, so the online filter empties the table and
// the calm notice explains it.
func TestAdminRidersOnlineFilterWithoutRedis(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := fleetAdminCookie(t, server, pool)
	fleetRidersFixture(t, pool, uuid.NewString()[:8])

	page := doGet(t, server, "/admin/riders?online=1", cookie)
	if page.Code != http.StatusOK {
		t.Fatalf("filtered riders page status = %d, want 200", page.Code)
	}
	body := page.Body.String()
	if !strings.Contains(body, "Presence is unavailable (Redis is down).") {
		t.Fatalf("page missing the Redis-down notice")
	}
	if !strings.Contains(body, "No riders are online right now") {
		t.Fatalf("page missing the filtered empty state")
	}
	if strings.Contains(body, "1/1") || strings.Contains(body, "0/2") {
		t.Fatalf("online filter without Redis must render no rider rows")
	}
}

// TestAdminRidersPresenceRedis runs against a real Redis: a fresh ping
// reads Online with "just now", a five-minute-old one reads Offline.
func TestAdminRidersPresenceRedis(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	addr := firstSetEnv("TEST_WEBAPP_REDIS_ADDR", "REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_WEBAPP_REDIS_ADDR/REDIS_ADDR not set; skipping rider presence test")
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: rateLimitDB(t)})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("ping test redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	server, pool := newTestServer(t, client, nil)
	cookie := fleetAdminCookie(t, server, pool)
	idA, idB, emailA, emailB := fleetRidersFixture(t, pool, uuid.NewString()[:8])
	ctx := context.Background()
	now := time.Now()
	pipe := client.Pipeline()
	pipe.GeoAdd(ctx, riders.GeoKey, &goredis.GeoLocation{
		Name: idA, Latitude: 28.61, Longitude: 77.21})
	pipe.ZAdd(ctx, riders.SeenKey, goredis.Z{Member: idA, Score: float64(now.Unix())})
	pipe.GeoAdd(ctx, riders.GeoKey, &goredis.GeoLocation{
		Name: idB, Latitude: 28.60, Longitude: 77.20})
	pipe.ZAdd(ctx, riders.SeenKey, goredis.Z{
		Member: idB, Score: float64(now.Add(-300 * time.Second).Unix())})
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatalf("seed rider presence: %v", err)
	}
	t.Cleanup(func() {
		client.ZRem(context.Background(), riders.SeenKey, idA, idB)
		client.ZRem(context.Background(), riders.GeoKey, idA, idB)
	})

	page := doGet(t, server, "/admin/riders", cookie)
	if page.Code != http.StatusOK {
		t.Fatalf("riders page status = %d, want 200", page.Code)
	}
	body := page.Body.String()
	// the two fixture rows carry the assertions, so other rows in a
	// shared database cannot blur them
	if row := rowAfter(body, `title="`+emailA+`"`); !strings.Contains(row, ">Online<") || !strings.Contains(row, "just now") {
		t.Fatalf("freshly pinged rider row wrong: %s", row)
	}
	if row := rowAfter(body, `title="`+emailB+`"`); !strings.Contains(row, ">Offline<") || !strings.Contains(row, "5 min ago") {
		t.Fatalf("stale rider row wrong: %s", row)
	}
	if !strings.Contains(body, fleetSummaryWant(t, pool, 1)[0]) {
		t.Fatalf("presence page missing the online summary")
	}
}

// rowAfter returns a window of body after the needle, one table row wide.
func rowAfter(body, needle string) string {
	i := strings.Index(body, needle)
	if i < 0 {
		return ""
	}
	if i+700 > len(body) {
		return body[i:]
	}
	return body[i : i+700]
}

// TestAdminMapBridge checks the map page's server-rendered half: the
// includes, the JSON bridge's contents and the empty fleet without Redis.
func TestAdminMapBridge(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := fleetAdminCookie(t, server, pool)
	name, orderID := fleetMapFixture(t, pool, uuid.NewString()[:8])

	page := doGet(t, server, "/admin/map", cookie)
	if page.Code != http.StatusOK {
		t.Fatalf("map page status = %d, want 200", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		`id="map-data"`, `id="fmap"`, `role="application"`,
		`aria-label="Live fleet map"`,
		`<link rel="stylesheet" href="/static/lib/leaflet.css">`,
		`<script src="/static/lib/leaflet.js" defer></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("map page missing %q", want)
		}
	}

	open := `id="map-data">`
	i := strings.Index(body, open)
	if i < 0 {
		t.Fatalf("cannot locate the bridge script")
	}
	rest := body[i+len(open):]
	j := strings.Index(rest, "</script>")
	if j < 0 {
		t.Fatalf("cannot locate the bridge end")
	}
	var bridge struct {
		Zone        string  `json:"zone"`
		CityLat     float64 `json:"cityLat"`
		CityLng     float64 `json:"cityLng"`
		Restaurants []struct {
			Name string  `json:"name"`
			Lat  float64 `json:"lat"`
		} `json:"restaurants"`
		Drops []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"drops"`
		Riders []struct {
			ID string `json:"id"`
		} `json:"riders"`
	}
	if err := json.Unmarshal([]byte(rest[:j]), &bridge); err != nil {
		t.Fatalf("parse map-data bridge: %v", err)
	}
	if bridge.Zone != "UTC" {
		t.Fatalf("bridge zone = %q, want UTC", bridge.Zone)
	}
	sawName := false
	for _, r := range bridge.Restaurants {
		if r.Name == name {
			sawName = true
		}
	}
	if !sawName {
		t.Fatalf("fixture restaurant %q missing from the bridge", name)
	}
	sawDrop := false
	for _, d := range bridge.Drops {
		if d.ID == orderID {
			sawDrop = true
		}
	}
	if !sawDrop {
		t.Fatalf("fixture undelivered order missing from the bridge drops")
	}
	if len(bridge.Riders) != 0 {
		t.Fatalf("bridge riders = %d, want 0 without Redis", len(bridge.Riders))
	}
}

// TestFleetSeenWords covers the last-seen wording, including never.
func TestFleetSeenWords(t *testing.T) {
	now := time.Unix(1700000000, 0)
	if got := seenWords(0, now); got != "" {
		t.Fatalf("seenWords(0) = %q, want blank", got)
	}
	cases := []struct {
		secs int64
		want string
	}{
		{0, "just now"},
		{30, "just now"},
		{185, "3 min ago"},
		{3599, "59 min ago"},
		{3600, "1 h ago"},
		{3900, "1 h 5 min ago"},
	}
	for _, c := range cases {
		got := seenWords(now.Unix()-c.secs, now)
		if got != c.want {
			t.Fatalf("seenWords(%d) = %q, want %q", c.secs, got, c.want)
		}
	}
}

// TestFleetEmailLocal covers the short display of rider emails.
func TestFleetEmailLocal(t *testing.T) {
	cases := []struct {
		email, want string
	}{
		{"gopher@tomato.live", "gopher"},
		{"rider.a+b@t.local", "rider.a+b"},
		{"plain-address", "plain-address"},
	}
	for _, c := range cases {
		if got := emailLocal(c.email); got != c.want {
			t.Fatalf("emailLocal(%q) = %q, want %q", c.email, got, c.want)
		}
	}
}

// TestFleetLoadPercent covers the capacity bar's fill, capped at full.
func TestFleetLoadPercent(t *testing.T) {
	cases := []struct {
		load, capacity, want int
	}{
		{0, 2, 0},
		{1, 2, 50},
		{2, 2, 100},
		{5, 2, 100},
		{0, 0, 0},
	}
	for _, c := range cases {
		if got := loadPercent(c.load, c.capacity); got != c.want {
			t.Fatalf("loadPercent(%d, %d) = %d, want %d",
				c.load, c.capacity, got, c.want)
		}
	}
}
