package webapp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
)

// ovAdminCookie signs a throwaway admin in and returns the session
// cookie, the same path the admin gate tests take.
func ovAdminCookie(t *testing.T, server *Server, pool *pgxpool.Pool) *http.Cookie {
	t.Helper()
	email := "ov-admin-" + uuid.NewString()[:8] + "@admin.test"
	if err := auth.EnsureAdmin(context.Background(), pool, email, "admin-password-1234"); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	login := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {email}, "password": {"admin-password-1234"},
	})
	if login.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d, want 303", login.Code)
	}
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("admin login must set one cookie, got %v", cookies)
	}
	return cookies[0]
}

// ovFixtureOrderID loads a fixture order's id by its idempotency key.
func ovFixtureOrderID(t *testing.T, pool *pgxpool.Pool, idem string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`SELECT id::text FROM orders WHERE idempotency_key = $1`, idem).Scan(&id); err != nil {
		t.Fatalf("load fixture order %q: %v", idem, err)
	}
	return id
}

// ovBridgeJSON extracts the #ov-data bridge from the page and parses it
// back into the snapshot shape the stream also sends.
func ovBridgeJSON(body string) (adminSnapshot, error) {
	var snap adminSnapshot
	open := `<script type="application/json" id="ov-data">`
	start := strings.Index(body, open)
	if start < 0 {
		return snap, fmt.Errorf("page carries no ov-data bridge")
	}
	rest := body[start+len(open):]
	end := strings.Index(rest, "</script>")
	if end < 0 {
		return snap, fmt.Errorf("ov-data bridge is unterminated")
	}
	if err := json.Unmarshal([]byte(rest[:end]), &snap); err != nil {
		return snap, fmt.Errorf("parse ov-data: %w", err)
	}
	return snap, nil
}

// ovSSELines pumps an SSE body into a line channel so tests can wait on
// frames without a second reader racing the first.
func ovSSELines(t *testing.T, body io.Reader) <-chan string {
	t.Helper()
	lines := make(chan string, 64)
	go func() {
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	return lines
}

// ovReadFrame reads the next complete event frame off the pumped lines,
// skipping heartbeat comments, and fails the test past the budget.
func ovReadFrame(t *testing.T, lines <-chan string) (string, string) {
	t.Helper()
	deadline := time.After(9 * time.Second)
	var name, data string
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("stream ended before a full frame (last event %q)", name)
			}
			if strings.HasPrefix(line, "event: ") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			}
			if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
				return name, data
			}
		case <-deadline:
			t.Fatalf("no frame within the budget (last event %q)", name)
		}
	}
}

// TestAdminStreamWireJSON pins both live frames' JSON names, the wire
// contract the overview and the fleet map both parse.
func TestAdminStreamWireJSON(t *testing.T) {
	snap := adminSnapshot{
		Ts:   1750000000,
		Zone: "Asia/Kolkata",
		Counters: adminCounters{Placed24h: 6, Delivered24h: 1, Active: 4,
			Late: 2, ReadyWaiting: 1, RidersOnline: 3, RidersBusy: 1},
		Surge: adminSurge{Surge: true, Waiting: 7, FreeSlots: 2, RadiusKm: 10},
		Late:  []adminLateStub{{ID: "0b6f8b1e-0000-0000-0000-000000000001", Minutes: 24}},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	for _, want := range []string{
		`"ts":1750000000`, `"zone":"Asia/Kolkata"`,
		`"placed24h":6`, `"delivered24h":1`, `"active":4`, `"late":2`,
		`"readyWaiting":1`, `"ridersOnline":3`, `"ridersBusy":1`,
		`"surge":true`, `"waiting":7`, `"freeSlots":2`, `"radiusKm":10`,
		`"minutes":24`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("snapshot JSON missing %q: %s", want, raw)
		}
	}
	tick := adminTick{Ts: 1750000005, Counters: snap.Counters,
		Surge: snap.Surge, Late: snap.Late}
	rawTick, err := json.Marshal(tick)
	if err != nil {
		t.Fatalf("marshal tick: %v", err)
	}
	for _, want := range []string{
		`"ts":1750000005`, `"counters":{`, `"surge":{`, `"late":[`,
	} {
		if !strings.Contains(string(rawTick), want) {
			t.Errorf("counters JSON missing %q: %s", want, rawTick)
		}
	}
}

// TestAdminOverviewRenders proves the overview's first paint: all six
// KPI labels, a parsing bridge with the real numbers, late strip links
// and the waiting queue, and no leaked SQL anywhere.
func TestAdminOverviewRenders(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	fleetCountersFixture(t, server, key)
	cookie := ovAdminCookie(t, server, pool)

	page := doGet(t, server, "/admin", cookie)
	if page.Code != http.StatusOK {
		t.Fatalf("overview status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		"Active orders", "Late orders", "Ready waiting",
		"Riders online", "Riders busy", "Delivered (24 h)",
		`id="ov-data"`, "no change", "as of ", "Surge is off",
		`href="/admin/delays"`, "alert-strip--late", "kpi-num--late",
		"Ready and waiting for a rider",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("overview missing %q", want)
		}
	}
	for _, banned := range []string{"SELECT", "FROM orders", "pq:", "ERROR"} {
		if strings.Contains(body, banned) {
			t.Fatalf("overview leaks %q onto the page", banned)
		}
	}

	snap, err := ovBridgeJSON(body)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if snap.Zone != "UTC" || snap.Ts <= 0 {
		t.Fatalf("bridge frame wrong: %+v", snap)
	}
	if snap.Counters.Active < 5 || snap.Counters.Late < 1 ||
		snap.Counters.ReadyWaiting < 1 || snap.Counters.Delivered24h < 1 {
		t.Fatalf("bridge counters low: %+v", snap.Counters)
	}

	lateID := ovFixtureOrderID(t, pool, key+"-PLACEDf")
	if !strings.Contains(body, `href="/admin/orders/`+lateID+`"`) {
		t.Fatal("late strip must link the late order's detail page")
	}
	readyID := ovFixtureOrderID(t, pool, key+"-READYc")
	if !strings.Contains(body, `href="/admin/orders/`+readyID+`"`) {
		t.Fatal("waiting queue must link the ready order's detail page")
	}
	if !strings.Contains(body, "fleet-kitchen") {
		t.Fatal("waiting row must carry the restaurant name")
	}
}

// TestAdminStreamSnapshotWithoutRedis opens the console stream on a
// server with no Redis: the snapshot lands first and the five-second
// counters tick keeps arriving, which is the degraded contract.
func TestAdminStreamSnapshotWithoutRedis(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := ovAdminCookie(t, server, pool)

	handlerDone := make(chan struct{})
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		server.Handler().ServeHTTP(w, r)
	})
	ts := httptest.NewServer(wrapped)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+"/admin/stream", nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	request.AddCookie(cookie)
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("stream content type = %q", got)
	}
	if got := response.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("stream cache control = %q", got)
	}
	if got := response.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("stream accel buffering = %q", got)
	}

	lines := ovSSELines(t, response.Body)
	event, data := ovReadFrame(t, lines)
	if event != "snapshot" {
		t.Fatalf("first stream event = %q, want snapshot", event)
	}
	for _, want := range []string{`"ts"`, `"counters"`, `"surge"`, `"late"`} {
		if !strings.Contains(data, want) {
			t.Fatalf("snapshot data missing %q: %s", want, data)
		}
	}

	event, data = ovReadFrame(t, lines)
	if event != "counters" {
		t.Fatalf("second stream event = %q, want counters", event)
	}
	for _, want := range []string{`"ts"`, `"counters"`, `"surge"`, `"late"`} {
		if !strings.Contains(data, want) {
			t.Fatalf("counters data missing %q: %s", want, data)
		}
	}

	cancel()
	select {
	case <-handlerDone:
	case <-time.After(4 * time.Second):
		t.Fatal("stream did not end after the client cancelled")
	}
}

// TestAdminStreamCapIsThirtyTwo holds all thirty-two stream slots open
// and proves the thirty-third is refused with the plain error page.
func TestAdminStreamCapIsThirtyTwo(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	cookie := ovAdminCookie(t, server, pool)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)

	client := &http.Client{}
	var cancels []context.CancelFunc
	var bodies []io.ReadCloser
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
		for _, body := range bodies {
			_ = body.Close()
		}
	})
	for i := 0; i < adminStreamMax; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet,
			ts.URL+"/admin/stream", nil)
		if err != nil {
			t.Fatalf("build stream request: %v", err)
		}
		request.AddCookie(cookie)
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("open stream %d: %v", i+1, err)
		}
		bodies = append(bodies, response.Body)
		event, _ := ovReadFrame(t, ovSSELines(t, response.Body))
		if event != "snapshot" {
			t.Fatalf("stream %d first event = %q, want snapshot", i+1, event)
		}
	}

	extraRequest, err := http.NewRequest(http.MethodGet, ts.URL+"/admin/stream", nil)
	if err != nil {
		t.Fatalf("build capped request: %v", err)
	}
	extraRequest.AddCookie(cookie)
	extra, err := client.Do(extraRequest)
	if err != nil {
		t.Fatalf("open the capped stream: %v", err)
	}
	defer func() { _ = extra.Body.Close() }()
	if extra.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("33rd stream status = %d, want 503", extra.StatusCode)
	}
	capped, err := io.ReadAll(extra.Body)
	if err != nil {
		t.Fatalf("read the capped page: %v", err)
	}
	if !strings.Contains(string(capped), "busy") {
		t.Fatalf("the capped page must be plain language: %s", capped)
	}
}
