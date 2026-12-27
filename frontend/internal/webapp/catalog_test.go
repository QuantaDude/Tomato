package webapp

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/frontend"
	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
	"github.com/quantadude/tomato/migrations"
)

// parsePageForTest parses one page against the real base layouts with
// the full template funcs, so template errors surface without a database.
func parsePageForTest(t *testing.T, page string) *template.Template {
	t.Helper()
	icons, err := loadIcons(frontend.Files(), "static/assets/icons")
	if err != nil {
		t.Fatalf("load icons: %v", err)
	}
	set := template.New(path.Base(page)).Funcs(template.FuncMap{
		"icon": func(name string) template.HTML { return icons[name] },
		"dict": dict,
		"inr":  inrMoney,
		"when": func(ts time.Time) string { return formatWhen(ts, time.UTC) },
	})
	files := append(append([]string{}, baseFiles...), page)
	if _, err := set.ParseFS(frontend.Files(), files...); err != nil {
		t.Fatalf("parse %s: %v", page, err)
	}
	return set
}

// TestCatalogTemplatesRender renders browse and menu with seeded-shaped
// data and checks the contract's hooks land in the markup.
func TestCatalogTemplatesRender(t *testing.T) {
	restaurant := CatalogRestaurant{
		ID: seedRestaurantID("tandoor-flame"), Name: "Tandoor Flame",
		Cuisine: "North Indian", PriceBand: "₹₹", Rating: "4.6",
		ETAMin: 25, ETAMax: 35,
	}
	items := []CatalogItem{
		{ID: seedItemID("tandoor-flame", "paneer-tikka"), Name: "Paneer Tikka",
			Description: "Charred paneer cubes.", Price: "260.00", Category: "Starters", PriceCents: 26000},
		{ID: seedItemID("tandoor-flame", "butter-naan"), Name: "Butter Naan",
			Description: "Pillowy bread.", Price: "60.00", Category: "Breads", PriceCents: 6000},
	}

	var out bytes.Buffer
	if err := parsePageForTest(t, "templates/pages/browse.gohtml").
		ExecuteTemplate(&out, "browse.gohtml", browsePageData{
			Common:      Common{Title: "Restaurants"},
			Restaurants: []CatalogRestaurant{restaurant},
		}); err != nil {
		t.Fatalf("render browse: %v", err)
	}
	browse := out.String()
	for _, want := range []string{
		"Sign in to order",
		`href="/restaurants/` + restaurant.ID.String() + `"`,
		`--tile:` + restaurant.TileHex(),
		"4.6 ★ · 25–35 min · ₹₹",
		"Tandoor Flame",
	} {
		if !strings.Contains(browse, want) {
			t.Fatalf("browse markup missing %q", want)
		}
	}

	out.Reset()
	if err := parsePageForTest(t, "templates/pages/menu.gohtml").
		ExecuteTemplate(&out, "menu.gohtml", menuPageData{
			Common:     Common{Title: restaurant.Name},
			Restaurant: restaurant,
			Categories: []string{"Starters", "Breads"},
			Items:      items,
		}); err != nil {
		t.Fatalf("render menu: %v", err)
	}
	menu := out.String()
	for _, want := range []string{
		`data-restaurant="` + restaurant.ID.String() + `"`,
		`data-restaurant-name="Tandoor Flame"`,
		`id="cat-Starters"`,
		`href="#cat-Breads"`,
		`data-item="` + items[0].ID.String() + `"`,
		`data-add="` + items[0].ID.String() + `"`,
		`data-sub="` + items[0].ID.String() + `"`,
		`data-qty="` + items[0].ID.String() + `"`,
		"aria-label=\"Add one Paneer Tikka\"",
		"₹260",
	} {
		if !strings.Contains(menu, want) {
			t.Fatalf("menu markup missing %q", want)
		}
	}

	out.Reset()
	if err := parsePageForTest(t, "templates/pages/browse.gohtml").
		ExecuteTemplate(&out, "browse.gohtml", browsePageData{
			Common:      Common{Title: "Restaurants", SignedIn: true, Viewer: &Viewer{Email: "customer@demo.tomato"}},
			Restaurants: nil,
		}); err != nil {
		t.Fatalf("render empty browse: %v", err)
	}
	empty := out.String()
	if !strings.Contains(empty, "No restaurants are open yet.") {
		t.Fatalf("empty browse missing the empty state")
	}
	if strings.Contains(empty, "Sign in to order") {
		t.Fatalf("empty browse shows the signed-out hero to a signed-in viewer")
	}
}

// seedRestaurantID derives a seed restaurant's fixed id from its slug.
func seedRestaurantID(slug string) uuid.UUID {
	return uuid.NewMD5(uuid.NameSpaceURL, []byte("tomato-catalog-"+slug))
}

// seedItemID derives a seed item's fixed id from its slugs.
func seedItemID(restaurantSlug, itemSlug string) uuid.UUID {
	return uuid.NewMD5(uuid.NameSpaceURL,
		[]byte("tomato-catalog-"+restaurantSlug+"-item-"+itemSlug))
}

// TestSeedCatalogDataShape pins the contract bounds on the seed literal:
// six kitchens, 8-10 items over 3-4 categories, prices and windows.
func TestSeedCatalogDataShape(t *testing.T) {
	if len(catalogSeed) != 6 {
		t.Fatalf("seed restaurants = %d, want 6", len(catalogSeed))
	}
	for _, seed := range catalogSeed {
		categories := map[string]bool{}
		slugs := map[string]bool{}
		for _, item := range seed.items {
			categories[item.category] = true
			if slugs[item.slug] {
				t.Fatalf("%s: duplicate item slug %q", seed.slug, item.slug)
			}
			slugs[item.slug] = true
			cents, err := orders.ParsePrice(item.price)
			if err != nil {
				t.Fatalf("%s/%s: bad price %q: %v", seed.slug, item.slug, item.price, err)
			}
			// the contract's ₹60-₹450 band, in cents
			if cents < 6000 || cents > 45000 {
				t.Fatalf("%s/%s: price %s outside 60-450 rupees", seed.slug, item.slug, item.price)
			}
			// category labels double as anchor slugs, so they must stay
			// single tokens free of spaces and separators
			if item.category == "" || strings.ContainsAny(item.category, " &/") {
				t.Fatalf("%s: category %q is not anchor-safe", seed.slug, item.category)
			}
		}
		if len(seed.items) < 8 || len(seed.items) > 10 {
			t.Fatalf("%s: %d items, want 8 to 10", seed.slug, len(seed.items))
		}
		if len(categories) < 3 || len(categories) > 4 {
			t.Fatalf("%s: %d categories, want 3 to 4", seed.slug, len(categories))
		}
		rating, err := strconv.ParseFloat(seed.rating, 64)
		if err != nil || rating < 4.2 || rating > 4.8 {
			t.Fatalf("%s: rating %q outside 4.2-4.8", seed.slug, seed.rating)
		}
		if seed.etaMin < 15 || seed.etaMax > 40 || seed.etaMin > seed.etaMax {
			t.Fatalf("%s: eta %d-%d outside 15-40 minutes", seed.slug, seed.etaMin, seed.etaMax)
		}
	}
}

// TestSeedCatalogUniqueIDs proves the derived ids never collide, the
// property re-seeding relies on.
func TestSeedCatalogUniqueIDs(t *testing.T) {
	seen := map[uuid.UUID]string{}
	for _, seed := range catalogSeed {
		id := seedRestaurantID(seed.slug)
		if owner, ok := seen[id]; ok {
			t.Fatalf("restaurant id collision between %s and %s", seed.slug, owner)
		}
		seen[id] = seed.slug
		for _, item := range seed.items {
			itemID := seedItemID(seed.slug, item.slug)
			if owner, ok := seen[itemID]; ok {
				t.Fatalf("item id collision between %s and %s", item.slug, owner)
			}
			seen[itemID] = seed.slug + "/" + item.slug
		}
	}
}

// TestCatalogTileHex covers the browse tile palette and its fallback.
func TestCatalogTileHex(t *testing.T) {
	if got := (CatalogRestaurant{Cuisine: "North Indian"}).TileHex(); got != "#E53935" {
		t.Fatalf("North Indian tile = %q, want #E53935", got)
	}
	if got := (CatalogRestaurant{Cuisine: "Fusion"}).TileHex(); got != "#5C6B63" {
		t.Fatalf("unknown cuisine tile = %q, want the muted fallback", got)
	}
}

// catalogDB opens the integration database with migrations applied, the
// catalog tables included, and skips without TEST_DATABASE_URL.
func catalogDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	dsn := testDatabaseURL(t)
	pool, err := postgres.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrations.Apply(context.Background(), dsn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return pool
}

// seedCatalogDB returns a database with the full demo catalog seeded.
func seedCatalogDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := catalogDB(t)
	if err := SeedCatalog(context.Background(), pool, 28.6139, 77.209, 6); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	return pool
}

// catalogSnapshot reads the whole catalog as one comparable string.
func catalogSnapshot(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var out strings.Builder
	rows, err := pool.Query(context.Background(), `
                SELECT restaurant_id, cuisine, rating::text, eta_minutes_min,
                       eta_minutes_max, price_band, sort
                FROM web_catalog_restaurants ORDER BY restaurant_id`)
	if err != nil {
		t.Fatalf("read catalog restaurants: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var cuisine, rating, band string
		var etaMin, etaMax, sort int
		if err := rows.Scan(&id, &cuisine, &rating, &etaMin, &etaMax, &band, &sort); err != nil {
			t.Fatalf("scan catalog restaurant: %v", err)
		}
		out.WriteString("R " + id.String() + " " + cuisine + " " + rating + " " + band +
			" " + strconv.Itoa(etaMin) + "-" + strconv.Itoa(etaMax) + " " + strconv.Itoa(sort) + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate catalog restaurants: %v", err)
	}
	items, err := pool.Query(context.Background(), `
                SELECT id, restaurant_id, name, description, price::text, category, sort
                FROM web_catalog_items ORDER BY id`)
	if err != nil {
		t.Fatalf("read catalog items: %v", err)
	}
	defer items.Close()
	for items.Next() {
		var id, restaurantID uuid.UUID
		var name, description, price, category string
		var sort int
		if err := items.Scan(&id, &restaurantID, &name, &description, &price, &category, &sort); err != nil {
			t.Fatalf("scan catalog item: %v", err)
		}
		out.WriteString("I " + id.String() + " " + restaurantID.String() + " " + name + " " +
			description + " " + price + " " + category + " " + strconv.Itoa(sort) + "\n")
	}
	if err := items.Err(); err != nil {
		t.Fatalf("iterate catalog items: %v", err)
	}
	return out.String()
}

// TestSeedCatalogIdempotent seeds twice and proves the second run changed
// nothing: same rows, same ids, same owner accounts.
func TestSeedCatalogIdempotent(t *testing.T) {
	pool := catalogDB(t)
	ctx := context.Background()
	if err := SeedCatalog(ctx, pool, 28.6139, 77.209, 6); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	first := catalogSnapshot(t, pool)
	if err := SeedCatalog(ctx, pool, 28.6139, 77.209, 6); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if second := catalogSnapshot(t, pool); first != second {
		t.Fatalf("re-seeding changed the catalog:\n%s\n---\n%s", first, second)
	}
	var owners int
	if err := pool.QueryRow(ctx, `
                SELECT count(*) FROM users u JOIN restaurants r ON r.id = u.id
                WHERE u.role = 'restaurant' AND u.email LIKE 'catalog+%'`).Scan(&owners); err != nil {
		t.Fatalf("count seed owners: %v", err)
	}
	if owners != 6 {
		t.Fatalf("seed owner accounts = %d, want 6", owners)
	}
}

// TestCatalogListOrder proves listCatalog returns the seeded rows in the
// seed's own order with its metadata.
func TestCatalogListOrder(t *testing.T) {
	pool := seedCatalogDB(t)
	rows, err := listCatalog(context.Background(), pool)
	if err != nil {
		t.Fatalf("list catalog: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("catalog rows = %d, want 6", len(rows))
	}
	want := []string{"Tandoor Flame", "Dosa & Co", "Wok This Way", "Napoli Nights", "Green Bowl", "Sugar & Spice"}
	for i, row := range rows {
		if row.Name != want[i] {
			t.Fatalf("row %d = %q, want %q", i, row.Name, want[i])
		}
		if row.ID != seedRestaurantID(catalogSeed[i].slug) {
			t.Fatalf("row %d id = %s, want the derived id of %s", i, row.ID, want[i])
		}
	}
	first := rows[0]
	if first.Cuisine != "North Indian" || first.Rating != "4.6" ||
		first.ETAMin != 25 || first.ETAMax != 35 || first.PriceBand != "₹₹" {
		t.Fatalf("first row metadata = %+v", first)
	}
}

// TestCatalogMenuFor covers the grouped menu load and both not-found paths.
func TestCatalogMenuFor(t *testing.T) {
	pool := seedCatalogDB(t)
	ctx := context.Background()

	menu, ok, err := menuFor(ctx, pool, seedRestaurantID("tandoor-flame"))
	if err != nil || !ok {
		t.Fatalf("menuFor tandoor-flame = ok %v, err %v", ok, err)
	}
	if len(menu.Items) != 8 {
		t.Fatalf("tandoor-flame items = %d, want 8", len(menu.Items))
	}
	wantCategories := []string{"Starters", "Mains", "Breads", "Desserts"}
	if strings.Join(menu.Categories, ",") != strings.Join(wantCategories, ",") {
		t.Fatalf("categories = %v, want %v", menu.Categories, wantCategories)
	}
	if menu.Items[0].Name != "Paneer Tikka" || menu.Items[0].Price != "260.00" ||
		menu.Items[0].PriceCents != 26000 {
		t.Fatalf("first item = %+v", menu.Items[0])
	}
	seen := map[string]bool{}
	previous := ""
	for _, item := range menu.Items {
		if seen[item.Category] && item.Category != previous {
			t.Fatalf("category %q interleaved in the menu order", item.Category)
		}
		seen[item.Category] = true
		previous = item.Category
	}

	if _, ok, err := menuFor(ctx, pool, uuid.New()); err != nil || ok {
		t.Fatalf("random uuid = ok %v, err %v, want not-found", ok, err)
	}

	// a real restaurant with no catalog row answers not-found too
	orphan := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash, role)
                 VALUES ($1, $2, 'orphan-hash', 'restaurant')`,
		orphan, "orphan-"+orphan.String()[:8]+"@test.tomato"); err != nil {
		t.Fatalf("insert orphan user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, 'No Catalog', 28.6, 77.2)`,
		orphan); err != nil {
		t.Fatalf("insert orphan restaurant: %v", err)
	}
	if _, ok, err := menuFor(ctx, pool, orphan); err != nil || ok {
		t.Fatalf("orphan restaurant = ok %v, err %v, want not-found", ok, err)
	}
}

// TestResolveCartValidations covers every refusal: unknown items, foreign
// items, out-of-range quantities, duplicates and the empty basket.
func TestResolveCartValidations(t *testing.T) {
	pool := seedCatalogDB(t)
	ctx := context.Background()
	tandoor := seedRestaurantID("tandoor-flame")
	paneer := seedItemID("tandoor-flame", "paneer-tikka")
	masalaDosa := seedItemID("dosa-and-co", "masala-dosa")

	cases := []struct {
		name       string
		lines      []cartLine
		restaurant uuid.UUID
		want       error
	}{
		{name: "empty basket", lines: nil, restaurant: tandoor, want: errCartLines},
		{name: "unknown item", lines: []cartLine{{ItemID: uuid.New(), Qty: 1}},
			restaurant: tandoor, want: errCartItem},
		{name: "qty zero", lines: []cartLine{{ItemID: paneer, Qty: 0}},
			restaurant: tandoor, want: errCartQty},
		{name: "qty 101", lines: []cartLine{{ItemID: paneer, Qty: 101}},
			restaurant: tandoor, want: errCartQty},
		{name: "foreign item", lines: []cartLine{{ItemID: masalaDosa, Qty: 1}},
			restaurant: tandoor, want: errCartItem},
		{name: "duplicate lines", lines: []cartLine{{ItemID: paneer, Qty: 1}, {ItemID: paneer, Qty: 2}},
			restaurant: tandoor, want: errCartLines},
	}
	for _, testCase := range cases {
		_, _, err := resolveCart(ctx, pool, testCase.restaurant, testCase.lines)
		if !errors.Is(err, testCase.want) {
			t.Fatalf("%s: error %v, want %v", testCase.name, err, testCase.want)
		}
	}
}

// TestResolveCartPricesFromDB proves the prices come from the catalog
// tables alone: a changed price flows through on the next resolve.
func TestResolveCartPricesFromDB(t *testing.T) {
	pool := seedCatalogDB(t)
	ctx := context.Background()
	tandoor := seedRestaurantID("tandoor-flame")
	paneer := seedItemID("tandoor-flame", "paneer-tikka")
	naan := seedItemID("tandoor-flame", "butter-naan")

	items, summary, err := resolveCart(ctx, pool, tandoor, []cartLine{
		{ItemID: paneer, Qty: 2},
		{ItemID: naan, Qty: 1},
	})
	if err != nil {
		t.Fatalf("resolveCart: %v", err)
	}
	if len(items) != 2 || len(summary) != 2 {
		t.Fatalf("resolved %d items, %d rows, want 2 and 2", len(items), len(summary))
	}
	if items[0].Name != "Paneer Tikka" || items[0].Qty != 2 || items[0].Price.String() != "260.00" {
		t.Fatalf("first item = %+v", items[0])
	}
	if summary[0].UnitPrice != "260.00" || summary[0].LineTotal != "520.00" {
		t.Fatalf("first row = %+v", summary[0])
	}
	if summary[1].UnitPrice != "60.00" || summary[1].LineTotal != "60.00" {
		t.Fatalf("second row = %+v", summary[1])
	}

	if _, err := pool.Exec(ctx,
		`UPDATE web_catalog_items SET price = '275.50' WHERE id = $1`, paneer); err != nil {
		t.Fatalf("retag paneer price: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`UPDATE web_catalog_items SET price = '260.00' WHERE id = $1`, paneer)
	})
	items, summary, err = resolveCart(ctx, pool, tandoor, []cartLine{{ItemID: paneer, Qty: 2}})
	if err != nil {
		t.Fatalf("resolveCart after retag: %v", err)
	}
	if items[0].Price.String() != "275.50" || summary[0].UnitPrice != "275.50" ||
		summary[0].LineTotal != "551.00" {
		t.Fatalf("retagged price missing: %+v / %+v", items[0], summary[0])
	}
}

// catalogTestServer returns a server on the migrated integration database.
func catalogTestServer(t *testing.T) (*Server, *pgxpool.Pool) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode: skipping database test")
	}
	dsn := testDatabaseURL(t)
	if _, err := migrations.Apply(context.Background(), dsn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return newTestServer(t, nil, nil)
}

// TestBrowsePageRendersCatalog drives the browse handler directly (the
// root route still answers home until the orchestrator rewires it) and
// checks the list, the slim hero and a row's link.
func TestBrowsePageRendersCatalog(t *testing.T) {
	server, pool := catalogTestServer(t)
	if err := SeedCatalog(context.Background(), pool, 28.6139, 77.209, 6); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	recorder := httptest.NewRecorder()
	server.browsePage(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("browse status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"Tandoor Flame",
		"Sign in to order",
		`href="/restaurants/` + seedRestaurantID("tandoor-flame").String() + `"`,
		"4.6 ★ · 25–35 min · ₹₹",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("browse body missing %q", want)
		}
	}
}

// TestMenuPageRoutes covers the menu page through the router: the seeded
// menu renders, and unknown or malformed ids answer 404.
func TestMenuPageRoutes(t *testing.T) {
	server, pool := catalogTestServer(t)
	if err := SeedCatalog(context.Background(), pool, 28.6139, 77.209, 6); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	menu := doGet(t, server, "/restaurants/"+seedRestaurantID("dosa-and-co").String(), nil)
	if menu.Code != http.StatusOK {
		t.Fatalf("menu status = %d, want 200", menu.Code)
	}
	body := menu.Body.String()
	for _, want := range []string{
		"Dosa &amp; Co",
		"Masala Dosa",
		`data-restaurant="` + seedRestaurantID("dosa-and-co").String() + `"`,
		`id="cat-Dosas"`,
		`href="#cat-Dosas"`,
		"₹140",
		`data-add="` + seedItemID("dosa-and-co", "masala-dosa").String() + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("menu body missing %q", want)
		}
	}

	unknown := doGet(t, server, "/restaurants/"+uuid.NewString(), nil)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown restaurant status = %d, want 404", unknown.Code)
	}
	if !strings.Contains(unknown.Body.String(), "We can't find that restaurant.") {
		t.Fatalf("unknown restaurant body missing the 404 message")
	}
	malformed := doGet(t, server, "/restaurants/not-a-uuid", nil)
	if malformed.Code != http.StatusNotFound {
		t.Fatalf("malformed id status = %d, want 404", malformed.Code)
	}
}
