package webapp

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/frontend"
	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/payments"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// ---- unit tests: basket parsing, mock pay body, template rendering ----

// TestParseCartJSONValidAndSorted accepts a well-formed basket and returns
// its lines sorted by item id, the property that makes one basket hash to
// one idempotent order request.
func TestParseCartJSONValidAndSorted(t *testing.T) {
	restaurant := uuid.NewString()
	// fixed ids so "sorted by item id" is an assertion, not a coin flip
	late := "22222222-2222-2222-2222-222222222222"
	early := "11111111-1111-1111-1111-111111111111"
	raw := fmt.Sprintf(`{"restaurant":%q,"items":{%q:2,%q:5}}`, restaurant, late, early)
	parsedRestaurant, lines, err := parseCartJSON(raw)
	if err != nil {
		t.Fatalf("parseCartJSON() error = %v", err)
	}
	if parsedRestaurant.String() != restaurant {
		t.Fatalf("restaurant = %q, want %q", parsedRestaurant, restaurant)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	if lines[0].ItemID.String() != early || lines[0].Qty != 5 {
		t.Fatalf("first line = %+v, want the lower item id with qty 5", lines[0])
	}
	if lines[1].ItemID.String() != late || lines[1].Qty != 2 {
		t.Fatalf("second line = %+v, want the higher item id with qty 2", lines[1])
	}
}

// TestParseCartJSONRejectsBadBaskets covers every shape a tampered or
// stale basket can take: the handler answers them all with one message.
func TestParseCartJSONRejectsBadBaskets(t *testing.T) {
	restaurant := uuid.NewString()
	item := uuid.NewString()
	oversized := make(map[string]int, maxCartLines+1)
	for i := 0; i <= maxCartLines; i++ {
		oversized[uuid.NewString()] = 1
	}
	oversizedJSON := fmt.Sprintf(`{"restaurant":%q,"items":{`, restaurant)
	for id, qty := range oversized {
		oversizedJSON += fmt.Sprintf("%q:%d,", id, qty)
	}
	oversizedJSON = strings.TrimSuffix(oversizedJSON, ",") + "}}"

	cases := map[string]string{
		"empty":                  "",
		"not json":               "not json",
		"array":                  "[]",
		"null":                   "null",
		"trailing junk":          fmt.Sprintf(`{"restaurant":%q,"items":{%q:1}} extra`, restaurant, item),
		"trailing comma":         fmt.Sprintf(`{"restaurant":%q,"items":{%q:1},}`, restaurant, item),
		"no restaurant":          fmt.Sprintf(`{"items":{%q:1}}`, item),
		"restaurant not a uuid":  `{"restaurant":"tandoor","items":{"` + item + `":1}}`,
		"no items":               fmt.Sprintf(`{"restaurant":%q}`, restaurant),
		"empty items":            fmt.Sprintf(`{"restaurant":%q,"items":{}}`, restaurant),
		"item id not a uuid":     fmt.Sprintf(`{"restaurant":%q,"items":{"paneer":1}}`, restaurant),
		"qty zero":               fmt.Sprintf(`{"restaurant":%q,"items":{%q:0}}`, restaurant, item),
		"qty negative":           fmt.Sprintf(`{"restaurant":%q,"items":{%q:-1}}`, restaurant, item),
		"qty over 100":           fmt.Sprintf(`{"restaurant":%q,"items":{%q:101}}`, restaurant, item),
		"qty is a decimal":       fmt.Sprintf(`{"restaurant":%q,"items":{%q:2.5}}`, restaurant, item),
		"qty is an exponent":     fmt.Sprintf(`{"restaurant":%q,"items":{%q:2e2}}`, restaurant, item),
		"qty is a string":        fmt.Sprintf(`{"restaurant":%q,"items":{%q:"2"}}`, restaurant, item),
		"qty is null":            fmt.Sprintf(`{"restaurant":%q,"items":{%q:null}}`, restaurant, item),
		"qty is a boolean":       fmt.Sprintf(`{"restaurant":%q,"items":{%q:true}}`, restaurant, item),
		"more than 100 distinct": oversizedJSON,
	}
	for name, raw := range cases {
		if _, _, err := parseCartJSON(raw); err == nil {
			t.Errorf("parseCartJSON(%s) succeeded, want rejection", name)
		}
	}
}

// TestParseCoordRangeChecks rejects the NaN and infinities that ParseFloat
// would otherwise wave through, plus plain out-of-range numbers.
func TestParseCoordRangeChecks(t *testing.T) {
	valid := []struct {
		raw   string
		limit float64
		want  float64
	}{
		{"28.6139", 90, 28.6139},
		{"-90", 90, -90},
		{"180", 180, 180},
	}
	for _, tc := range valid {
		got, err := parseCoord(tc.raw, tc.limit)
		if err != nil || got != tc.want {
			t.Errorf("parseCoord(%q, %v) = (%v, %v), want %v", tc.raw, tc.limit, got, err, tc.want)
		}
	}
	invalid := []struct {
		raw   string
		limit float64
	}{
		{"", 90}, {"abc", 90}, {"91", 90}, {"-91", 90}, {"181", 180},
		{"NaN", 90}, {"Inf", 90}, {"-Inf", 180},
	}
	for _, tc := range invalid {
		if got, err := parseCoord(tc.raw, tc.limit); err == nil {
			t.Errorf("parseCoord(%q, %v) = %v, want rejection", tc.raw, tc.limit, got)
		}
	}
}

// TestMockPayBodyLiteral pins the exact webhook bytes: the same literal on
// a retry is what makes the repeat a duplicate instead of a second charge.
func TestMockPayBodyLiteral(t *testing.T) {
	id := uuid.NewString()
	body, err := mockPayBody(orders.Order{
		ID:    uuid.MustParse(id),
		Total: orders.MoneyJSON("425.00"),
	})
	if err != nil {
		t.Fatalf("mockPayBody() error = %v", err)
	}
	want := `{"id":"web-` + id + `","type":"payment.succeeded","data":{"order_id":"` + id + `","amount":"425.00"}}`
	if string(body) != want {
		t.Fatalf("mockPayBody() = %s, want %s", body, want)
	}
}

// renderTemplateOutput executes one page or fragment set from the embedded
// tree so template tests need no database.
func renderTemplateOutput(t *testing.T, kind, name string, data any) string {
	t.Helper()
	templates, err := loadTemplates(frontend.Files(), nil)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	set := templates.pages[name]
	if kind == "fragment" {
		set = templates.fragments[name]
	}
	if set == nil {
		t.Fatalf("template %q (%s) not found", name, kind)
	}
	var buf bytes.Buffer
	if err := set.ExecuteTemplate(&buf, name, data); err != nil {
		t.Fatalf("execute %q: %v", name, err)
	}
	return buf.String()
}

// TestCheckoutTemplateRender pins the shell: the JSON config bridge, the
// Leaflet assets in content only, the hidden form fields, the per-render
// idempotency key and the pay label per mock-pay mode.
func TestCheckoutTemplateRender(t *testing.T) {
	data := checkoutPageData{
		Common:    Common{Title: "Checkout"},
		Key:       "key-123",
		CentreLat: 28.6139,
		CentreLng: 77.209,
		MockPay:   true,
	}
	body := renderTemplateOutput(t, "page", "checkout.gohtml", data)
	for _, want := range []string{
		`<script type="application/json" id="checkout-data">`,
		`"centreLat": 28.6139`,
		`"centreLng": 77.209`,
		`"mockPay": true`,
		`<link rel="stylesheet" href="/static/lib/leaflet.css">`,
		`<script src="/static/lib/leaflet.js" defer></script>`,
		`id="co-map"`,
		`co-map__pin`,
		`id="co-lock"`,
		`id="co-coords-toggle"`,
		`id="co-coords"`,
		`id="drop_lat"`,
		`id="drop_lng"`,
		`id="co-summary"`,
		`name="idempotency_key" value="key-123"`,
		`id="co-cart-field"`,
		`id="co-lat"`,
		`id="co-lng"`,
		`id="co-pay"`,
		`Pay ₹—`,
		`Deliver to 28.61, 77.21`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("checkout template missing %q", want)
		}
	}
	if strings.Contains(body, `name="price"`) {
		t.Fatalf("checkout form must not carry any price field")
	}

	data.MockPay = false
	plain := renderTemplateOutput(t, "page", "checkout.gohtml", data)
	if !strings.Contains(plain, "Place order") {
		t.Fatalf("pay label without mock pay = %q, want \"Place order\"", plain)
	}
	if strings.Contains(plain, `"mockPay": true`) {
		t.Fatalf("mockPay=false must render false in the config bridge")
	}
}

// TestCheckoutTemplateEchoesFailedSubmit re-renders with the GDS summary
// and the basket echoed into the hidden field so a retry carries the same
// context.
func TestCheckoutTemplateEchoesFailedSubmit(t *testing.T) {
	data := checkoutPageData{
		Common:    Common{Title: "Checkout"},
		Key:       "key-retry",
		CentreLat: 28.6139,
		CentreLng: 77.209,
		MockPay:   true,
		Form: FormData{
			Values: map[string]string{
				"cart":     `{"restaurant":"abc","items":{"def":2}}`,
				"drop_lat": "28.61",
				"drop_lng": "77.21",
			},
			Errors: map[string]string{
				"drop_lat": "Enter a latitude between -90 and 90.",
			},
			General: "This payment attempt has no valid reference — reload the page and try again.",
		},
	}
	body := renderTemplateOutput(t, "page", "checkout.gohtml", data)
	for _, want := range []string{
		"There is a problem",
		"Enter a latitude between -90 and 90.",
		`href="#drop_lat"`,
		`name="idempotency_key" value="key-retry"`,
		// the echoed basket is attribute-escaped; the browser reads the
		// decoded JSON back out of the value
		`id="co-cart-field" value="{&#34;restaurant&#34;:&#34;abc&#34;`,
		`id="co-lat" value="28.61"`,
		`id="co-lng" value="77.21"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("failed-submit re-render missing %q", want)
		}
	}
}

// TestCartSummaryFragmentRender pins the fragment markup: priced rows with
// item ids for the cart screen, the total line the pay label reads, and
// the single error message for unpriceable baskets.
func TestCartSummaryFragmentRender(t *testing.T) {
	item := uuid.NewString()
	data := cartSummaryData{
		RestaurantName: "Tandoor Flame",
		Rows: []CartRow{
			{ItemID: uuid.MustParse(item), Name: "Paneer Tikka", Qty: 2, UnitPrice: "250.00", LineTotal: "500.00"},
		},
		ItemsTotal: "500.00",
		Total:      "500.00",
		Count:      2,
	}
	body := renderTemplateOutput(t, "fragment", "cart-summary.gohtml", data)
	for _, want := range []string{
		`class="sumrows"`,
		`From Tandoor Flame`,
		`data-item="` + item + `"`,
		`data-qty="2"`,
		`× 2`,
		`₹250`,
		`₹500`,
		`data-total="₹500"`,
		`2 items`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("cart-summary fragment missing %q", want)
		}
	}

	failure := renderTemplateOutput(t, "fragment", "cart-summary.gohtml", cartSummaryData{Error: basketUnreadable})
	if !strings.Contains(failure, basketUnreadable) {
		t.Fatalf("error fragment missing the unreadable-basket message")
	}
}

// TestCartPageTemplateRender pins the basket screen's static shell.
func TestCartPageTemplateRender(t *testing.T) {
	body := renderTemplateOutput(t, "page", "cart.gohtml", cartPageData{Common: Common{Title: "Your basket"}})
	for _, want := range []string{
		`id="cart-rows"`,
		`id="cart-total"`,
		`id="cart-checkout" href="/checkout"`,
		`id="cart-empty"`,
		`Your basket is empty.`,
		`Browse restaurants`,
		`gopher-empty.webp`,
		`The basket needs JavaScript; the menu prices are on each restaurant page.`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("cart page template missing %q", want)
		}
	}
}

// ---- database tests: seeded catalog, real orders, mock pay ------------

// newCartTestServer builds a server with the services checkout needs; it
// mirrors newTestServer plus orders, payments and the mock-pay flag.
func newCartTestServer(t *testing.T, mockPay bool) (*Server, *pgxpool.Pool) {
	t.Helper()
	pool, err := postgres.Open(context.Background(), testDatabaseURL(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	server, err := New(Dependencies{
		DB:           pool,
		Redis:        nil,
		JWTSecret:    []byte("webtest-secret-0123456789abcdef0123456789"),
		AuthDefaults: auth.Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2},
		Orders:       orders.NewService(pool),
		Payments:     payments.NewService(pool, []byte("webhook-test-secret-0123456789abcdef")),
		CityLat:      28.6139,
		CityLng:      77.209,
		MockPay:      mockPay,
	}, Config{CookieSecure: false})
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	return server, pool
}

// seedCatalogForTest seeds the demo catalog; ids are deterministic so
// repeated runs change nothing.
func seedCatalogForTest(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if err := SeedCatalog(context.Background(), pool, 28.6139, 77.209, 2); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
}

// firstCatalogItem returns one seeded menu row for building baskets.
func firstCatalogItem(t *testing.T, pool *pgxpool.Pool) (restaurant, item uuid.UUID, price, name string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
                SELECT i.restaurant_id, i.id, i.price::text, i.name
                  FROM web_catalog_items i
                  JOIN web_catalog_restaurants r ON r.restaurant_id = i.restaurant_id
                 ORDER BY i.restaurant_id, i.sort
                 LIMIT 1`).Scan(&restaurant, &item, &price, &name)
	if err != nil {
		t.Fatalf("load a catalog item: %v", err)
	}
	return restaurant, item, price, name
}

// signupCustomer registers a customer and returns the session cookie.
func signupCustomer(t *testing.T, server *Server) *http.Cookie {
	t.Helper()
	email := "cart-" + uuid.NewString()[:8] + "@basket.test"
	recorder := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"Basket Customer"}, "email": {email}, "password": {"password123"},
	})
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("signup status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("signup must set one session cookie, got %v", cookies)
	}
	return cookies[0]
}

// postWithCookie posts a form with a session cookie, same-origin like
// doForm keeps it.
func postWithCookie(t *testing.T, server *Server, path string, cookie *http.Cookie, fields url.Values) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Host = "example.test"
	request.Header.Set("Origin", "http://example.test")
	if cookie != nil {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// TestCartSummaryRejectsTamperedBaskets answers tampered JSON and unknown
// item ids with the one unreadable-basket message.
func TestCartSummaryRejectsTamperedBaskets(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	seedCatalogForTest(t, pool)
	restaurant, _, _, _ := firstCatalogItem(t, pool)

	tampered := doForm(t, server, http.MethodPost, "/cart/summary", "http://example.test",
		url.Values{"cart": {`{"restaurant":"` + restaurant.String() + `","items":{"` + uuid.NewString() + `":1`}})
	if tampered.Code != http.StatusBadRequest {
		t.Fatalf("tampered cart status = %d, want 400", tampered.Code)
	}
	if !strings.Contains(tampered.Body.String(), basketUnreadable) {
		t.Fatalf("tampered cart body missing the unreadable-basket message")
	}

	unknown := doForm(t, server, http.MethodPost, "/cart/summary", "http://example.test",
		url.Values{"cart": {fmt.Sprintf(`{"restaurant":%q,"items":{%q:1}}`, restaurant, uuid.NewString())}})
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown item status = %d, want 400", unknown.Code)
	}
	if !strings.Contains(unknown.Body.String(), basketUnreadable) {
		t.Fatalf("unknown item body missing the unreadable-basket message")
	}
}

// TestCartSummaryPricesComeFromCatalog proves the server-side pricing: the
// fragment follows a price change in the database, not anything posted.
func TestCartSummaryPricesComeFromCatalog(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	seedCatalogForTest(t, pool)
	restaurant, item, _, _ := firstCatalogItem(t, pool)

	// restore the item's price afterwards: the catalog tests read the
	// seeded value, so a price left behind here fails their next run
	var was string
	if err := pool.QueryRow(context.Background(),
		`SELECT price::text FROM web_catalog_items WHERE id = $1`, item).Scan(&was); err != nil {
		t.Fatalf("read baseline price: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`UPDATE web_catalog_items SET price = $1 WHERE id = $2`, was, item)
	})

	// pin a baseline first: a shared test database may carry this item's
	// price from an earlier run, and the proof needs both prices distinct
	if _, err := pool.Exec(context.Background(),
		`UPDATE web_catalog_items SET price = '50.00' WHERE id = $1`, item); err != nil {
		t.Fatalf("set baseline price: %v", err)
	}
	cart := fmt.Sprintf(`{"restaurant":%q,"items":{%q:2}}`, restaurant, item)
	first := doForm(t, server, http.MethodPost, "/cart/summary", "http://example.test",
		url.Values{"cart": {cart}})
	if first.Code != http.StatusOK {
		t.Fatalf("summary status = %d, want 200 (%s)", first.Code, first.Body.String())
	}
	if !strings.Contains(first.Body.String(), inrMoney("100.00")) {
		t.Fatalf("summary missing the baseline line total")
	}

	if _, err := pool.Exec(context.Background(),
		`UPDATE web_catalog_items SET price = '111.11' WHERE id = $1`, item); err != nil {
		t.Fatalf("change catalog price: %v", err)
	}
	second := doForm(t, server, http.MethodPost, "/cart/summary", "http://example.test",
		url.Values{"cart": {cart}})
	if second.Code != http.StatusOK {
		t.Fatalf("re-priced summary status = %d, want 200", second.Code)
	}
	if !strings.Contains(second.Body.String(), inrMoney("222.22")) {
		t.Fatalf("re-priced summary missing the new line total")
	}
	if strings.Contains(second.Body.String(), inrMoney("100.00")) {
		t.Fatalf("re-priced summary still shows the old line total")
	}
}

// TestCheckoutPlacesOrderWithCatalogPrices places an order and proves the
// stored items and total carry catalog prices: the form posts no price
// fields at all.
func TestCheckoutPlacesOrderWithCatalogPrices(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	seedCatalogForTest(t, pool)
	restaurant, item, price, itemName := firstCatalogItem(t, pool)
	cookie := signupCustomer(t, server)
	cart := fmt.Sprintf(`{"restaurant":%q,"items":{%q:3}}`, restaurant, item)

	recorder := postWithCookie(t, server, "/checkout", cookie, url.Values{
		"idempotency_key": {uuid.NewString()},
		"cart":            {cart},
		"drop_lat":        {"28.61"},
		"drop_lng":        {"77.21"},
	})
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("checkout status = %d, want 303 (%s)", recorder.Code, recorder.Body.String())
	}
	orderID := strings.TrimPrefix(recorder.Header().Get("Location"), "/orders/")
	if _, err := uuid.Parse(orderID); err != nil {
		t.Fatalf("redirect location = %q, want an order id", orderID)
	}

	var qty int
	var itemPrice string
	var name string
	var total string
	err := pool.QueryRow(context.Background(),
		`SELECT (items->0->>'qty')::int, items->0->>'price', items->0->>'name', total::text
                   FROM orders WHERE id = $1`, orderID).Scan(&qty, &itemPrice, &name, &total)
	if err != nil {
		t.Fatalf("load the placed order: %v", err)
	}
	if itemPrice != price || qty != 3 || name != itemName {
		t.Fatalf("stored items = (%s, %d, %s), want catalog (%s, 3, %s)", itemPrice, qty, name, price, itemName)
	}
	want, perr := orders.ParsePrice(price)
	if perr != nil {
		t.Fatalf("parse catalog price: %v", perr)
	}
	if total != orders.FormatCents(want*3) {
		t.Fatalf("stored total = %q, want %q", total, orders.FormatCents(want*3))
	}
}

// TestCheckoutIdempotencyReplay keeps one order per key: the same basket
// replays, a different basket under the same key is refused.
func TestCheckoutIdempotencyReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	seedCatalogForTest(t, pool)
	restaurant, item, _, _ := firstCatalogItem(t, pool)
	cookie := signupCustomer(t, server)
	key := uuid.NewString()
	cart := fmt.Sprintf(`{"restaurant":%q,"items":{%q:2}}`, restaurant, item)
	fields := url.Values{
		"idempotency_key": {key},
		"cart":            {cart},
		"drop_lat":        {"28.61"},
		"drop_lng":        {"77.21"},
	}

	first := postWithCookie(t, server, "/checkout", cookie, fields)
	if first.Code != http.StatusSeeOther {
		t.Fatalf("first checkout status = %d, want 303", first.Code)
	}
	replay := postWithCookie(t, server, "/checkout", cookie, fields)
	if replay.Code != http.StatusSeeOther {
		t.Fatalf("replay status = %d, want 303", replay.Code)
	}
	if replay.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("replay location = %q, want %q", replay.Header().Get("Location"), first.Header().Get("Location"))
	}

	var count int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM orders WHERE idempotency_key = $1`, key).Scan(&count); err != nil {
		t.Fatalf("count orders by key: %v", err)
	}
	if count != 1 {
		t.Fatalf("orders under one key = %d, want 1", count)
	}

	// the same key with a different basket is a reuse, answered with a
	// re-render the user can act on
	fields.Set("cart", fmt.Sprintf(`{"restaurant":%q,"items":{%q:1}}`, restaurant, item))
	reused := postWithCookie(t, server, "/checkout", cookie, fields)
	if reused.Code != http.StatusUnprocessableEntity {
		t.Fatalf("key reuse status = %d, want 422", reused.Code)
	}
	if !strings.Contains(reused.Body.String(), "There is a problem") {
		t.Fatalf("key reuse re-render missing the error summary")
	}
}

// TestCheckoutMockPayMarksSucceeded proves the mock payment step flips
// payment_status after the redirect, and that it is skipped when off.
func TestCheckoutMockPayMarksSucceeded(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	for _, tc := range []struct {
		mockPay bool
		want    string
	}{{true, "SUCCEEDED"}, {false, "PENDING"}} {
		server, pool := newCartTestServer(t, tc.mockPay)
		seedCatalogForTest(t, pool)
		restaurant, item, _, _ := firstCatalogItem(t, pool)
		cookie := signupCustomer(t, server)

		recorder := postWithCookie(t, server, "/checkout", cookie, url.Values{
			"idempotency_key": {uuid.NewString()},
			"cart":            {fmt.Sprintf(`{"restaurant":%q,"items":{%q:1}}`, restaurant, item)},
			"drop_lat":        {"28.61"},
			"drop_lng":        {"77.21"},
		})
		if recorder.Code != http.StatusSeeOther {
			t.Fatalf("mockPay=%v checkout status = %d, want 303 (%s)", tc.mockPay, recorder.Code, recorder.Body.String())
		}
		orderID := strings.TrimPrefix(recorder.Header().Get("Location"), "/orders/")
		var status string
		if err := pool.QueryRow(context.Background(),
			`SELECT payment_status FROM orders WHERE id = $1`, orderID).Scan(&status); err != nil {
			t.Fatalf("load payment status: %v", err)
		}
		if status != tc.want {
			t.Fatalf("mockPay=%v payment_status = %q, want %q", tc.mockPay, status, tc.want)
		}
		if tc.mockPay {
			var events int
			if err := pool.QueryRow(context.Background(),
				`SELECT count(*) FROM payment_events WHERE order_id = $1`, orderID).Scan(&events); err != nil {
				t.Fatalf("count payment events: %v", err)
			}
			if events != 1 {
				t.Fatalf("payment events = %d, want 1", events)
			}
		}
	}
}

// TestCheckoutAnonymousRedirectsToSignIn keeps the flow out of the
// handlers for anonymous GET and POST alike.
func TestCheckoutAnonymousRedirectsToSignIn(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newCartTestServer(t, true)

	page := doGet(t, server, "/checkout", nil)
	if page.Code != http.StatusSeeOther {
		t.Fatalf("anonymous GET status = %d, want 303", page.Code)
	}
	if location := page.Header().Get("Location"); location != "/signin?next=%2Fcheckout" {
		t.Fatalf("anonymous GET location = %q, want /signin?next=%%2Fcheckout", location)
	}

	post := doForm(t, server, http.MethodPost, "/checkout", "", url.Values{
		"idempotency_key": {uuid.NewString()},
		"cart":            {`{"restaurant":"` + uuid.NewString() + `","items":{}}`},
		"drop_lat":        {"28.61"},
		"drop_lng":        {"77.21"},
	})
	if post.Code != http.StatusSeeOther {
		t.Fatalf("anonymous POST status = %d, want 303", post.Code)
	}
	if !strings.HasPrefix(post.Header().Get("Location"), "/signin?next=") {
		t.Fatalf("anonymous POST location = %q, want the sign-in redirect", post.Header().Get("Location"))
	}
}

// TestCheckoutRefusesNonCustomers answers admins with the plain error.
func TestCheckoutRefusesNonCustomers(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	adminEmail := "cart-admin-" + uuid.NewString()[:8] + "@admin.test"
	if err := auth.EnsureAdmin(context.Background(), pool, adminEmail, "admin-password-1234"); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	login := doForm(t, server, http.MethodPost, "/admin/login", "http://example.test", url.Values{
		"email": {adminEmail}, "password": {"admin-password-1234"},
	})
	if login.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d, want 303", login.Code)
	}
	adminCookie := login.Result().Cookies()[0]

	page := doGet(t, server, "/checkout", adminCookie)
	if page.Code != http.StatusForbidden {
		t.Fatalf("admin GET status = %d, want 403", page.Code)
	}
	if !strings.Contains(page.Body.String(), "Checkout is for customer accounts.") {
		t.Fatalf("admin GET missing the customer-only message")
	}

	post := postWithCookie(t, server, "/checkout", adminCookie, url.Values{
		"idempotency_key": {uuid.NewString()},
		"cart":            {`{"restaurant":"` + uuid.NewString() + `","items":{}}`},
		"drop_lat":        {"28.61"},
		"drop_lng":        {"77.21"},
	})
	if post.Code != http.StatusForbidden {
		t.Fatalf("admin POST status = %d, want 403", post.Code)
	}
}

// TestCheckoutCrossOriginBlocked proves the CSRF guard covers checkout.
func TestCheckoutCrossOriginBlocked(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newCartTestServer(t, true)
	cookie := signupCustomer(t, server)

	request := httptest.NewRequest(http.MethodPost, "/checkout",
		strings.NewReader(url.Values{
			"idempotency_key": {uuid.NewString()},
			"cart":            {`{"restaurant":"` + uuid.NewString() + `","items":{}}`},
			"drop_lat":        {"28.61"},
			"drop_lng":        {"77.21"},
		}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Host = "example.test"
	request.Header.Set("Origin", "https://evil.example")
	request.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin checkout status = %d, want 403", recorder.Code)
	}
}

// TestCheckoutInvalidDropReRendersWithFieldErrors covers the coordinate
// validation: the re-render keeps the key and basket for a retry.
func TestCheckoutInvalidDropReRendersWithFieldErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newCartTestServer(t, true)
	seedCatalogForTest(t, pool)
	restaurant, item, _, _ := firstCatalogItem(t, pool)
	cookie := signupCustomer(t, server)
	key := uuid.NewString()
	cart := fmt.Sprintf(`{"restaurant":%q,"items":{%q:1}}`, restaurant, item)

	recorder := postWithCookie(t, server, "/checkout", cookie, url.Values{
		"idempotency_key": {key},
		"cart":            {cart},
		"drop_lat":        {"999"},
		"drop_lng":        {"77.21"},
	})
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid drop status = %d, want 400", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "There is a problem") {
		t.Fatalf("invalid drop re-render missing the error summary")
	}
	if !strings.Contains(body, "Enter a latitude between -90 and 90.") {
		t.Fatalf("invalid drop re-render missing the latitude field error")
	}
	if !strings.Contains(body, `name="idempotency_key" value="`+key+`"`) {
		t.Fatalf("invalid drop re-render lost the idempotency key")
	}
	if !strings.Contains(body, "&#34;restaurant&#34;") {
		t.Fatalf("invalid drop re-render lost the echoed basket")
	}
}
