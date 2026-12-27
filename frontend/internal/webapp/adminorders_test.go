package webapp

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/orders"
)

// adminSignIn seeds a throwaway admin account and signs it in through
// the admin login, returning the session cookie.
func adminSignIn(t *testing.T, server *Server, pool *pgxpool.Pool) *http.Cookie {
	t.Helper()
	email := "a2-admin-" + uuid.NewString()[:8] + "@admin.test"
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
		t.Fatalf("admin login cookies = %v, want one session cookie", cookies)
	}
	return cookies[0]
}

// adminOrdersFixture seeds one customer, two restaurants and four orders
// with distinct creation times; ids come back oldest first.
func adminOrdersFixture(t *testing.T, s *Server, key string) (ids, names []string) {
	t.Helper()
	ctx := context.Background()
	var cust string
	if err := s.db.QueryRow(ctx, `
                WITH c AS (
                        INSERT INTO users (email, password_hash, role)
                        VALUES ('a2-' || $1 || '@t.local', 'h', 'customer')
                        RETURNING id)
                INSERT INTO customers (id, name) SELECT id, 'a2' FROM c
                RETURNING id`, key).Scan(&cust); err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	names = []string{"A2-Kitchen-" + key, "A2-Spice-" + key}
	restIDs := make([]string, len(names))
	for i, name := range names {
		if err := s.db.QueryRow(ctx, `
                        WITH u AS (
                                INSERT INTO users (email, password_hash, role)
                                VALUES ('a2-r-' || $1 || '-' || $2 || '@t.local', 'h', 'restaurant')
                                RETURNING id)
                        INSERT INTO restaurants (id, name, lat, lng)
                        SELECT id, $3, 28.61, 77.20 FROM u
                        RETURNING id`, key, strconv.Itoa(i), name).Scan(&restIDs[i]); err != nil {
			t.Fatalf("seed restaurant: %v", err)
		}
	}
	now := time.Now()
	specs := []struct {
		rest    int
		status  string
		created time.Time
		ready   bool
	}{
		{0, "PLACED", now.Add(-50 * time.Minute), false},
		{0, "PLACED", now.Add(-40 * time.Minute), false},
		{0, "DELIVERED", now.Add(-30 * time.Minute), true},
		{1, "PLACED", now.Add(-20 * time.Minute), false},
	}
	for i, spec := range specs {
		payment := "SUCCEEDED"
		if spec.status == "DELIVERED" {
			payment = "REFUNDED"
		}
		var ready interface{}
		if spec.ready {
			ready = now.Add(-30 * time.Minute)
		}
		id := uuid.NewString()
		if _, err := s.db.Exec(ctx, `
                        INSERT INTO orders (id, customer_id, restaurant_id, idempotency_key,
                                request_hash, status, payment_status, items, total,
                                delivery_lat, delivery_lng, promised_at, ready_at, created_at)
                        VALUES ($1, $2, $3, $4, 'h', $5, $6, '[]'::jsonb, 100,
                                28.61, 77.20, $7, $8, $9)`,
			id, cust, restIDs[spec.rest], key+"-"+strconv.Itoa(i),
			spec.status, payment, now.Add(30*time.Minute), ready, spec.created); err != nil {
			t.Fatalf("seed order %s: %v", spec.status, err)
		}
		ids = append(ids, id)
	}
	// the fixture erases itself: the rows live in the shared integration
	// schema and must not leak into later runs or other packages' counts
	t.Cleanup(func() {
		steps := []struct {
			q    string
			args []any
		}{
			{`DELETE FROM orders WHERE idempotency_key LIKE $1 || '-%'`, []any{key}},
			{`DELETE FROM customers WHERE id = $1::uuid`, []any{cust}},
			{`DELETE FROM restaurants WHERE id = ANY($1::uuid[])`, []any{restIDs}},
			{`DELETE FROM users WHERE id = $1::uuid OR id = ANY($2::uuid[])`, []any{cust, restIDs}},
		}
		for _, step := range steps {
			if _, err := s.db.Exec(context.Background(), step.q, step.args...); err != nil {
				t.Errorf("clean orders fixture: %v", err)
			}
		}
	})
	return ids, names
}

// TestAdminOrdersListingRendersRows covers the default listing: rows
// newest first, one real link per row, shared tag vocabulary, the live
// count line and no leaked SQL.
func TestAdminOrdersListingRendersRows(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	ids, names := adminOrdersFixture(t, server, key)
	cookie := adminSignIn(t, server, pool)

	recorder := doGet(t, server, "/admin/orders?q="+url.QueryEscape(names[0]), cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	// the unique restaurant name scopes the view to exactly three rows
	newest := strings.Index(body, ids[2][:8])
	oldest := strings.Index(body, ids[0][:8])
	if newest < 0 || oldest < 0 || newest > oldest {
		t.Fatalf("rows are not newest first: newest=%d oldest=%d", newest, oldest)
	}
	ctx := context.Background()
	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM orders`).Scan(&total); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	for _, want := range []string{
		"3 orders",
		`aria-live="polite"`,
		`href="/admin/orders/` + ids[2] + `"`,
		`title="Order ` + ids[2] + `"`,
		`aria-label="Order ` + ids[2] + `"`,
		"tag--placed",
		"tag--delivered",
		"All statuses (" + indianGroup(strconv.Itoa(total)) + ")",
		"@t.local",
		"Per page",
		`id="tbl-q"`,
		`id="tbl-status"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("listing missing %q", want)
		}
	}
	if strings.Contains(body, ids[3][:8]) {
		t.Fatalf("scoped listing shows the other restaurant's order")
	}
	if strings.Contains(body, "SELECT ") {
		t.Fatalf("listing leaked SQL text")
	}
}

// TestAdminOrdersStatusFilterChangesRows proves the filter narrows rows
// and the option labels carry the live per-status counts.
func TestAdminOrdersStatusFilterChangesRows(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	ids, names := adminOrdersFixture(t, server, key)
	cookie := adminSignIn(t, server, pool)

	path := "/admin/orders?status=DELIVERED&q=" + url.QueryEscape(names[0])
	body := doGet(t, server, path, cookie).Body.String()
	if !strings.Contains(body, ids[2][:8]) {
		t.Fatalf("filtered listing missing the delivered order")
	}
	for _, absent := range []string{ids[0][:8], ids[1][:8], ids[3][:8]} {
		if strings.Contains(body, absent) {
			t.Fatalf("filtered listing shows %q, want only the delivered row", absent)
		}
	}
	if !strings.Contains(body, `value="DELIVERED" selected`) {
		t.Fatalf("status select does not mark DELIVERED selected")
	}

	var placed, delivered, total int
	ctx := context.Background()
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM orders WHERE status = $1`, "PLACED").Scan(&placed); err != nil {
		t.Fatalf("count placed: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM orders WHERE status = $1`, "DELIVERED").Scan(&delivered); err != nil {
		t.Fatalf("count delivered: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM orders`).Scan(&total); err != nil {
		t.Fatalf("count all: %v", err)
	}
	for _, want := range []string{
		"All statuses (" + indianGroup(strconv.Itoa(total)) + ")",
		"Placed (" + indianGroup(strconv.Itoa(placed)) + ")",
		"Delivered (" + indianGroup(strconv.Itoa(delivered)) + ")",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("filter labels missing %q", want)
		}
	}
	// the applied status surfaces as a removable chip with Clear all
	for _, want := range []string{
		"Status: Delivered",
		`href="/admin/orders?q=` + url.QueryEscape(names[0]) + `"`,
		"Clear all",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("status chip missing %q", want)
		}
	}
}

// TestAdminOrdersSearchNarrows covers the three search legs: restaurant
// name, customer email and an exact order uuid, plus the empty state.
func TestAdminOrdersSearchNarrows(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	ids, names := adminOrdersFixture(t, server, key)
	cookie := adminSignIn(t, server, pool)

	byName := doGet(t, server, "/admin/orders?q="+url.QueryEscape(names[0]), cookie).Body.String()
	if !strings.Contains(byName, ids[0][:8]) || !strings.Contains(byName, ids[2][:8]) {
		t.Fatalf("name search missing restaurant one's orders")
	}
	if strings.Contains(byName, ids[3][:8]) {
		t.Fatalf("name search shows the other restaurant's order")
	}

	byEmail := doGet(t, server, "/admin/orders?q="+url.QueryEscape("a2-"+key+"@t.local"), cookie).Body.String()
	for _, id := range ids {
		if !strings.Contains(byEmail, id[:8]) {
			t.Fatalf("email search missing order %s", id[:8])
		}
	}

	byUUID := doGet(t, server, "/admin/orders?q="+ids[1], cookie).Body.String()
	if !strings.Contains(byUUID, ids[1][:8]) || !strings.Contains(byUUID, `aria-label="Order `+ids[1]+`"`) {
		t.Fatalf("uuid search missing its own row")
	}
	for _, absent := range []string{ids[0][:8], ids[2][:8], ids[3][:8]} {
		if strings.Contains(byUUID, absent) {
			t.Fatalf("uuid search shows more than the one order")
		}
	}

	nothing := doGet(t, server, "/admin/orders?q=a2-no-such-"+key, cookie).Body.String()
	for _, want := range []string{
		"0 orders",
		"No orders match a2-no-such-" + key + ".",
		"Clear search",
		"/static/assets/gopher-empty.webp",
	} {
		if !strings.Contains(nothing, want) {
			t.Fatalf("empty search state missing %q", want)
		}
	}
}

// TestAdminOrdersPaginationAndClamp covers the page window, per-page
// links, the viewing line and the past-the-end clamp with its notice.
func TestAdminOrdersPaginationAndClamp(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newTestServer(t, nil, nil)
	key := time.Now().UTC().Format("150405.000000000")
	ids, names := adminOrdersFixture(t, server, key)
	cookie := adminSignIn(t, server, pool)

	path := "/admin/orders?q=" + url.QueryEscape(names[0]) + "&page=2&per=1"
	body := doGet(t, server, path, cookie).Body.String()
	if !strings.Contains(body, ids[1][:8]) {
		t.Fatalf("page 2 missing the second row")
	}
	for _, absent := range []string{ids[0][:8], ids[2][:8]} {
		if strings.Contains(body, absent) {
			t.Fatalf("page 2 shows rows from another page: %q", absent)
		}
	}
	for _, want := range []string{
		"Viewing 2–2 of 3",
		`aria-current="page"`,
		">1</a>",
		"page=3",
		`">Previous</a>`,
		`">Next</a>`,
		">25</a>",
		"per=50",
		"per=100",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("pagination missing %q", want)
		}
	}

	past := doGet(t, server, "/admin/orders?q="+url.QueryEscape(names[0])+"&page=99", cookie)
	if past.Code != http.StatusOK {
		t.Fatalf("page 99 status = %d, want 200 with the last page", past.Code)
	}
	pastBody := past.Body.String()
	for _, want := range []string{
		"You were past the last page",
		ids[2][:8],
		"Viewing 1–3 of 3",
		"tbl-per__link--current",
	} {
		if !strings.Contains(pastBody, want) {
			t.Fatalf("clamped page missing %q", want)
		}
	}
}

// TestAdminOrderDetailShowsEventsAndOffers renders one real order: the
// worded status, the meta grid, the actor-joined event log newest first,
// the offer table and the collapsed receipt.
func TestAdminOrderDetailShowsEventsAndOffers(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	actors := provisionActors(t, pool, 1)
	customer, restaurant, rider := actors.Customers[0].ID, actors.Restaurants[0].ID, actors.Riders[0].ID
	order := placeOrder(t, pool, customer, restaurant, "Paneer Tikka", "250.00", 2)

	// a system-side status event with no actor words the NULL actor path
	if _, err := pool.Exec(context.Background(), `
                INSERT INTO order_events (order_id, event_type, actor_id, payload)
                VALUES ($1, 'status_changed', NULL, '{"to":"ACCEPTED"}'::jsonb)`,
		order.ID); err != nil {
		t.Fatalf("seed status event: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
                INSERT INTO offers (order_id, rider_id, status, expires_at, created_at, responded_at)
                VALUES ($1, $2, 'REJECTED', now() + interval '5 minutes',
                        now() - interval '10 minutes', now() - interval '9 minutes')`,
		order.ID, rider); err != nil {
		t.Fatalf("seed offer: %v", err)
	}
	var custEmail, riderEmail, restName string
	if err := pool.QueryRow(context.Background(),
		`SELECT email FROM users WHERE id = $1`, customer).Scan(&custEmail); err != nil {
		t.Fatalf("load customer email: %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT email FROM users WHERE id = $1`, rider).Scan(&riderEmail); err != nil {
		t.Fatalf("load rider email: %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT name FROM restaurants WHERE id = $1`, restaurant).Scan(&restName); err != nil {
		t.Fatalf("load restaurant name: %v", err)
	}
	cookie := adminSignIn(t, server, pool)

	recorder := doGet(t, server, "/admin/orders/"+order.ID.String(), cookie)
	if recorder.Code != http.StatusOK {
		t.Fatalf("detail status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"tag--placed",
		"Placed",
		"Order " + order.ID.String()[:8],
		"Order placed",
		"Accepted",
		"Tomato system",
		custEmail,
		riderEmail,
		restName,
		"Paneer Tikka",
		"₹500",
		"Payment pending",
		"Not assigned",
		"Rejected",
		"tbl-offer--rejected",
		"Receipt",
		"Live ETA",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("order detail missing %q", want)
		}
	}
	if strings.Contains(body, "No offers were made yet.") {
		t.Fatalf("order detail hides the seeded offer")
	}
	// the log reads newest first: the status change precedes the creation
	if at := strings.Index(body, "Accepted"); at < 0 || at > strings.Index(body, "Order placed") {
		t.Fatalf("event log is not newest first")
	}
	if strings.Contains(body, "minutes late") {
		t.Fatalf("an order inside its promise must not read as late")
	}
	if strings.Contains(body, "/cancel") {
		t.Fatalf("the read-only console page must offer no order actions")
	}
	if strings.Contains(body, "SELECT ") {
		t.Fatalf("order detail leaked SQL text")
	}
}

// TestAdminOrderNotFound covers both a missing uuid and a malformed id.
func TestAdminOrderNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, pool := newOrdersTestServer(t, nil, nil)
	cookie := adminSignIn(t, server, pool)

	missing := doGet(t, server, "/admin/orders/"+uuid.NewString(), cookie)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing order status = %d, want 404", missing.Code)
	}
	if !strings.Contains(missing.Body.String(), "We can&#39;t find that order.") {
		t.Fatalf("missing order page lacks the plain 404 wording")
	}
	broken := doGet(t, server, "/admin/orders/not-a-uuid", cookie)
	if broken.Code != http.StatusNotFound {
		t.Fatalf("malformed id status = %d, want 404", broken.Code)
	}
}

// TestAdminOrdersGateBlocksNonAdmins signs in a customer and proves the
// orders surface answers 403 to anyone but an administrator.
func TestAdminOrdersGateBlocksNonAdmins(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	server, _ := newTestServer(t, nil, nil)
	email := "a2-cust-" + uuid.NewString()[:8] + "@cust.test"
	signup := doForm(t, server, http.MethodPost, "/signup", "http://example.test", url.Values{
		"name": {"A2 Cust"}, "email": {email}, "password": {"password123"},
	})
	cookie := signup.Result().Cookies()[0]
	if got := doGet(t, server, "/admin/orders", cookie); got.Code != http.StatusForbidden {
		t.Fatalf("customer on /admin/orders status = %d, want 403", got.Code)
	}
	if got := doGet(t, server, "/admin/orders/"+uuid.NewString(), cookie); got.Code != http.StatusForbidden {
		t.Fatalf("customer on the detail page status = %d, want 403", got.Code)
	}
}

// TestAdminCanViewAnyOrder pins the console's read rule: the admin role
// passes CanView for any order, whoever owns it.
func TestAdminCanViewAnyOrder(t *testing.T) {
	order := orders.Order{CustomerID: uuid.New()}
	if !orders.CanView(&order, auth.RoleAdmin, uuid.New()) {
		t.Fatalf("admin must be able to view any order")
	}
}

// TestAdminOrdersTemplatesRender executes both pages with synthetic
// data: without a database this is the proof they parse and that the
// data structs and templates agree on every field.
func TestAdminOrdersTemplatesRender(t *testing.T) {
	fullID := "9f2c31a4-0000-0000-0000-000000000001"
	var data adminOrdersData
	data.Common = Common{Title: "Orders", Nav: "orders", SignedIn: true,
		Viewer: &Viewer{Email: "ops@tomato.test"}}
	data.CountText = "3,482 orders"
	data.ViewingText = "Viewing 1–25 of 3,482"
	data.Rows = []adminOrderRow{{
		IDShort: fullID[:8], ID: fullID, Href: "/admin/orders/" + fullID,
		Restaurant: "Tandoor Flame", Customer: "sneha@t.local",
		StatusTag: "tag--placed", StatusWord: "Placed",
		Total: "₹500", CreatedWhen: "2 Jun, 19:05", PromisedWhen: "2 Jun, 19:45",
	}}
	data.Options = []adminStatusOption{
		{Value: "", Word: "All statuses", Count: "3,482"},
		{Value: "PLACED", Word: "Placed", Count: "1,209", Selected: true},
		{Value: "DELIVERED", Word: "Delivered", Count: "1,100"},
	}
	data.ChipStatus = true
	data.ChipStatusLabel = "Status: Placed"
	data.ChipStatusHref = "/admin/orders?q="
	data.Pages = []adminLink{
		{Label: "1", Href: "/admin/orders?page=1"},
		{Label: "2", Href: "/admin/orders?page=2", Current: true},
	}
	data.HasPrev = true
	data.Prev = adminLink{Href: "/admin/orders?page=1"}
	data.HasNext = true
	data.Next = adminLink{Href: "/admin/orders?page=3"}
	data.PerLinks = []adminLink{
		{Label: "25", Href: "/admin/orders?per=25", Current: true},
		{Label: "50", Href: "/admin/orders?per=50"},
		{Label: "100", Href: "/admin/orders?per=100"},
	}

	list := renderPageTemplate(t, "admin-orders.gohtml", data)
	for _, want := range []string{
		"All statuses (3,482)", "Placed (1,209)", "Delivered (1,100)",
		`id="tbl-q"`, `id="tbl-filter"`, `id="tbl-status"`, `<noscript>`,
		"Status: Placed", "Clear all",
		`href="/admin/orders/` + fullID + `"`,
		`aria-label="Order ` + fullID + `"`,
		`title="Order ` + fullID + `"`,
		"tag--placed", "₹500", "2 Jun, 19:05",
		`aria-live="polite"`,
		"Viewing 1–25 of 3,482",
		"Per page", "Previous", "Next",
		`aria-current="page"`,
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("orders page markup missing %q", want)
		}
	}

	data.Rows = nil
	data.Q = "zzz"
	data.ChipSearch = true
	data.ChipSearchLabel = "zzz"
	data.ChipSearchHref = "/admin/orders?status=PLACED"
	data.ClearSearchHref = "/admin/orders?status=PLACED"
	empty := renderPageTemplate(t, "admin-orders.gohtml", data)
	for _, want := range []string{
		"No orders match zzz.", "Clear search", "/static/assets/gopher-empty.webp",
	} {
		if !strings.Contains(empty, want) {
			t.Fatalf("empty orders state missing %q", want)
		}
	}

	data.Q = ""
	data.ChipSearch = false
	bare := renderPageTemplate(t, "admin-orders.gohtml", data)
	if !strings.Contains(bare, "No orders yet.") {
		t.Fatalf("bare empty state missing its sentence")
	}

	var detail adminOrderDetailData
	detail.Common = Common{Title: "Order", Nav: "orders", SignedIn: true,
		Viewer: &Viewer{Email: "ops@tomato.test"}}
	detail.ID = fullID
	detail.IDShort = fullID[:8]
	detail.StatusWord = statusAdjective(orders.StatusPickedUp)
	detail.StatusTag = statusTag(orders.StatusPickedUp)
	detail.PromisedWhen = "2 Jun, 19:45"
	detail.LateLine = "3 minutes late"
	detail.Customer = "sneha@t.local"
	detail.Restaurant = "Tandoor Flame"
	detail.Total = "₹500"
	detail.PaymentWord = adminPaymentWord(orders.PaymentPending)
	detail.ETAWhen = "Arriving ~7:45 pm"
	detail.RiderEmail = "rider@t.local"
	detail.Events = []adminEventRow{
		{Words: "On the way", Actor: "rider@t.local", When: "2 Jun, 19:30"},
		{Words: "Order placed", Actor: "Tomato system", When: "2 Jun, 19:05"},
	}
	detail.Offers = []adminOfferRow{{
		Rider: "rider@t.local", StatusWord: "Pending", StatusTag: offerTag("PENDING"),
		CreatedWhen: "2 Jun, 19:10", RespondedWhen: "—", ExpiresWhen: "2 Jun, 19:20",
	}}
	detail.Items = receiptRows([]orders.Item{
		{Name: "Paneer Tikka", Qty: 2, Price: "250.00"},
	})

	page := renderPageTemplate(t, "admin-order.gohtml", detail)
	for _, want := range []string{
		"On the way", "tag--picked_up",
		"3 minutes late",
		"sneha@t.local", "Tandoor Flame", "₹500", "Payment pending",
		"Arriving ~7:45 pm", "rider@t.local", fullID,
		"Order placed", "Tomato system",
		"Pending", "tbl-offer--pending", "—",
		"Receipt", "Paneer Tikka", "2 ×",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("order detail markup missing %q", want)
		}
	}

	detail.Offers = nil
	noOffers := renderPageTemplate(t, "admin-order.gohtml", detail)
	if !strings.Contains(noOffers, "No offers were made yet.") {
		t.Fatalf("offer history keeps its empty sentence")
	}
}
