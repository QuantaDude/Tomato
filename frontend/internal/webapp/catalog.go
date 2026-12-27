package webapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// Basket bounds shared by every catalog read: the cart core clamps one
// item at 100 and the API prices at most 100 distinct lines.
const (
	catalogQtyMax   = 100
	catalogLinesMax = 100
)

// resolveCart's refusals are distinct so checkout can answer each with the
// plain-language message its own slice owes the customer.
var (
	errCartLines = errors.New("cart must carry 1 to 100 distinct items")
	errCartQty   = errors.New("cart quantities must be between 1 and 100")
	errCartItem  = errors.New("cart item is unknown or from another restaurant")
)

// CatalogRestaurant is one browse row: the restaurants row joined with the
// catalog metadata migration 000005 adds.
type CatalogRestaurant struct {
	ID        uuid.UUID
	Name      string
	Cuisine   string
	PriceBand string
	Rating    string
	ETAMin    int
	ETAMax    int
}

// tilePalette maps a cuisine onto a token colour so every browse tile is a
// flat, asset-free block of colour.
var tilePalette = map[string]string{
	"North Indian": "#E53935",
	"South Indian": "#B8791D",
	"Indo-Chinese": "#A91F27",
	"Italian":      "#55C5DF",
	"Healthy":      "#278A45",
	"Bakery":       "#1E7A38",
}

// TileHex feeds the row's inline --tile custom property; the muted grey
// answers for any cuisine outside the palette.
func (r CatalogRestaurant) TileHex() string {
	if color, ok := tilePalette[r.Cuisine]; ok {
		return color
	}
	return "#5C6B63"
}

// CatalogItem is one menu row: Price is the canonical two-decimal string
// the templates feed through inr, PriceCents the same value as an int.
type CatalogItem struct {
	ID          uuid.UUID
	Name        string
	Description string
	Price       string
	Category    string
	PriceCents  int64
}

// MenuData is a whole menu: the restaurant plus its items and categories
// in first-appearance order.
type MenuData struct {
	Restaurant CatalogRestaurant
	Categories []string
	Items      []CatalogItem
}

// cartLine is one basket line: which item and how many of it.
type cartLine struct {
	ItemID uuid.UUID
	Qty    int
}

// CartRow is one priced line for a basket summary.
type CartRow struct {
	ItemID    uuid.UUID
	Name      string
	Qty       int
	UnitPrice string
	LineTotal string
}

// listCatalog returns every catalog restaurant in seed order, so browse
// always lists the same kitchens the same way.
func listCatalog(ctx context.Context, db *pgxpool.Pool) ([]CatalogRestaurant, error) {
	rows, err := db.Query(ctx, `
                SELECT r.id, r.name, c.cuisine, c.rating::text,
                       c.eta_minutes_min, c.eta_minutes_max, c.price_band
                FROM web_catalog_restaurants c
                JOIN restaurants r ON r.id = c.restaurant_id
                ORDER BY c.sort, r.name`)
	if err != nil {
		return nil, fmt.Errorf("list catalog: %w", err)
	}
	defer rows.Close()
	var out []CatalogRestaurant
	for rows.Next() {
		var r CatalogRestaurant
		if err := rows.Scan(&r.ID, &r.Name, &r.Cuisine, &r.Rating,
			&r.ETAMin, &r.ETAMax, &r.PriceBand); err != nil {
			return nil, fmt.Errorf("scan catalog row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate catalog: %w", err)
	}
	return out, nil
}

// menuFor loads one catalog restaurant and its items in seed order; ok is
// false when the id is no catalog restaurant, without an error.
func menuFor(ctx context.Context, db *pgxpool.Pool, id uuid.UUID) (MenuData, bool, error) {
	var menu MenuData
	err := db.QueryRow(ctx, `
                SELECT r.id, r.name, c.cuisine, c.rating::text,
                       c.eta_minutes_min, c.eta_minutes_max, c.price_band
                FROM web_catalog_restaurants c
                JOIN restaurants r ON r.id = c.restaurant_id
                WHERE c.restaurant_id = $1`, id).
		Scan(&menu.Restaurant.ID, &menu.Restaurant.Name, &menu.Restaurant.Cuisine,
			&menu.Restaurant.Rating, &menu.Restaurant.ETAMin, &menu.Restaurant.ETAMax,
			&menu.Restaurant.PriceBand)
	if errors.Is(err, pgx.ErrNoRows) {
		return MenuData{}, false, nil
	}
	if err != nil {
		return MenuData{}, false, fmt.Errorf("load catalog restaurant: %w", err)
	}
	rows, err := db.Query(ctx, `
                SELECT id, name, description, price::text, category
                FROM web_catalog_items
                WHERE restaurant_id = $1
                ORDER BY sort`, id)
	if err != nil {
		return MenuData{}, false, fmt.Errorf("list menu items: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var item CatalogItem
		if err := rows.Scan(&item.ID, &item.Name, &item.Description,
			&item.Price, &item.Category); err != nil {
			return MenuData{}, false, fmt.Errorf("scan menu item: %w", err)
		}
		cents, err := orders.ParsePrice(item.Price)
		if err != nil {
			return MenuData{}, false, fmt.Errorf("price menu item %s: %w", item.Name, err)
		}
		item.PriceCents = cents
		if !seen[item.Category] {
			seen[item.Category] = true
			menu.Categories = append(menu.Categories, item.Category)
		}
		menu.Items = append(menu.Items, item)
	}
	if err := rows.Err(); err != nil {
		return MenuData{}, false, fmt.Errorf("iterate menu items: %w", err)
	}
	return menu, true, nil
}

// resolveCart prices a basket server-side: quantities are bounded, every
// item must sit on the restaurant's own menu, and prices come from the
// catalog, never from the client. The summary fragment and checkout share it.
func resolveCart(ctx context.Context, db *pgxpool.Pool, restaurant uuid.UUID, lines []cartLine) ([]orders.Item, []CartRow, error) {
	if len(lines) < 1 || len(lines) > catalogLinesMax {
		return nil, nil, errCartLines
	}
	seen := make(map[uuid.UUID]bool, len(lines))
	ids := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		if line.Qty < 1 || line.Qty > catalogQtyMax {
			return nil, nil, errCartQty
		}
		if seen[line.ItemID] {
			return nil, nil, errCartLines
		}
		seen[line.ItemID] = true
		ids = append(ids, line.ItemID)
	}
	rows, err := db.Query(ctx, `
                SELECT id, name, price::text
                FROM web_catalog_items
                WHERE restaurant_id = $1 AND id = ANY($2)`, restaurant, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("load cart items: %w", err)
	}
	defer rows.Close()
	found := make(map[uuid.UUID]CatalogItem, len(lines))
	for rows.Next() {
		var item CatalogItem
		if err := rows.Scan(&item.ID, &item.Name, &item.Price); err != nil {
			return nil, nil, fmt.Errorf("scan cart item: %w", err)
		}
		cents, err := orders.ParsePrice(item.Price)
		if err != nil {
			return nil, nil, fmt.Errorf("price cart item %s: %w", item.Name, err)
		}
		item.PriceCents = cents
		found[item.ID] = item
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate cart items: %w", err)
	}
	if len(found) != len(lines) {
		return nil, nil, errCartItem
	}
	items := make([]orders.Item, 0, len(lines))
	summary := make([]CartRow, 0, len(lines))
	for _, line := range lines {
		item := found[line.ItemID]
		cents := item.PriceCents
		items = append(items, orders.Item{
			Name:  item.Name,
			Qty:   line.Qty,
			Price: json.Number(orders.FormatCents(cents)),
		})
		summary = append(summary, CartRow{
			ItemID:    item.ID,
			Name:      item.Name,
			Qty:       line.Qty,
			UnitPrice: orders.FormatCents(cents),
			LineTotal: orders.FormatCents(cents * int64(line.Qty)),
		})
	}
	return items, summary, nil
}

// browsePageData feeds the browse screen: the shared page data plus the
// restaurant list. (The contract's "browsePage" name belongs to the
// handler, so the data type carries the menuPageData-style suffix.)
type browsePageData struct {
	Common
	Restaurants []CatalogRestaurant
}

// browsePage renders the catalog landing: the restaurant list, with a
// slim hero for signed-out visitors.
func (s *Server) browsePage(w http.ResponseWriter, r *http.Request) {
	restaurants, err := listCatalog(r.Context(), s.db)
	if err != nil {
		s.log.Error("list catalog", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load the restaurants. Please try again.")
		return
	}
	s.renderPage(w, "browse.gohtml", http.StatusOK, browsePageData{
		Common:      s.common(r, "Restaurants"),
		Restaurants: restaurants,
	})
}

// menuPageData feeds one menu screen.
type menuPageData struct {
	Common
	Restaurant CatalogRestaurant
	Categories []string
	Items      []CatalogItem
}

// menuPage renders one catalog restaurant's menu; an unparsable, unknown
// or non-catalog restaurant id answers the shared 404 page.
func (s *Server) menuPage(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, "We can't find that restaurant.")
		return
	}
	menu, ok, err := menuFor(r.Context(), s.db, id)
	if err != nil {
		s.log.Error("load menu", "error", err)
		s.renderError(w, r, http.StatusInternalServerError, "We could not load the menu. Please try again.")
		return
	}
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "We can't find that restaurant.")
		return
	}
	s.renderPage(w, "menu.gohtml", http.StatusOK, menuPageData{
		Common:     s.common(r, menu.Restaurant.Name),
		Restaurant: menu.Restaurant,
		Categories: menu.Categories,
		Items:      menu.Items,
	})
}

// SeedCatalog idempotently seeds the demo catalog for cmd/web's boot: six
// restaurants on a ring around (lat,lng), each with its menu. Re-running
// changes nothing, because every id is derived from the slug.
func SeedCatalog(ctx context.Context, db *pgxpool.Pool, lat, lng float64, count int) error {
	if count < 1 || len(catalogSeed) == 0 {
		return nil
	}
	if count > len(catalogSeed) {
		count = len(catalogSeed)
	}
	return postgres.WithTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
		for i, seed := range catalogSeed[:count] {
			rlat, rlng := seedLatLng(lat, lng, i, count)
			if err := seedOne(ctx, tx, seed, i+1, rlat, rlng); err != nil {
				return err
			}
		}
		return nil
	})
}

// seedOne inserts one restaurant's user, profile, catalog row and items,
// all with ON CONFLICT DO NOTHING so a restart touches nothing.
func seedOne(ctx context.Context, tx pgx.Tx, seed seedRestaurant, sort int, lat, lng float64) error {
	restaurantID := uuid.NewMD5(uuid.NameSpaceURL, []byte("tomato-catalog-"+seed.slug))
	email := "catalog+" + seed.slug + "@demo.tomato.local"
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, email).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// hashing only on first seed keeps every restart bcrypt-free
		password, err := seedPassword()
		if err != nil {
			return fmt.Errorf("mint seed password for %s: %w", seed.slug, err)
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return fmt.Errorf("hash seed password for %s: %w", seed.slug, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, password_hash, role)
                         VALUES ($1, $2, $3, 'restaurant')
                         ON CONFLICT (email) DO NOTHING`,
			restaurantID, email, string(hash)); err != nil {
			return fmt.Errorf("insert seed user %s: %w", seed.slug, err)
		}
		err = tx.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, email).Scan(&id)
		if err != nil {
			return fmt.Errorf("load seed user %s: %w", seed.slug, err)
		}
	} else if err != nil {
		return fmt.Errorf("find seed user %s: %w", seed.slug, err)
	}
	if id != restaurantID {
		return fmt.Errorf("seed user %s exists with a foreign id %s", email, id)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO restaurants (id, name, lat, lng)
                 VALUES ($1, $2, $3, $4)
                 ON CONFLICT (id) DO NOTHING`,
		restaurantID, seed.name, lat, lng); err != nil {
		return fmt.Errorf("insert seed restaurant %s: %w", seed.slug, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO web_catalog_restaurants
                       (restaurant_id, cuisine, rating, eta_minutes_min, eta_minutes_max, price_band, sort)
                 VALUES ($1, $2, $3, $4, $5, $6, $7)
                 ON CONFLICT (restaurant_id) DO NOTHING`,
		restaurantID, seed.cuisine, seed.rating, seed.etaMin, seed.etaMax, seed.band, sort); err != nil {
		return fmt.Errorf("insert catalog row %s: %w", seed.slug, err)
	}
	for j, item := range seed.items {
		itemID := uuid.NewMD5(uuid.NameSpaceURL,
			[]byte("tomato-catalog-"+seed.slug+"-item-"+item.slug))
		if _, err := tx.Exec(ctx,
			`INSERT INTO web_catalog_items
                               (id, restaurant_id, name, description, price, category, sort)
                         VALUES ($1, $2, $3, $4, $5, $6, $7)
                         ON CONFLICT (id) DO NOTHING`,
			itemID, restaurantID, item.name, item.description,
			item.price, item.category, j+1); err != nil {
			return fmt.Errorf("insert seed item %s/%s: %w", seed.slug, item.slug, err)
		}
	}
	return nil
}

// seedPassword mints a throwaway password for a seed restaurant owner;
// nobody signs in with it, it only fills the hash column.
func seedPassword() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return "tomato-seed-" + hex.EncodeToString(buf[:]), nil
}

// seedLatLng places the i-th restaurant on the ring: a fixed angle and a
// distance inside the 0.4-1.5 km band, so the layout is deterministic.
func seedLatLng(lat, lng float64, i, count int) (float64, float64) {
	angle := math.Pi/7 + 2*math.Pi*float64(i)/float64(count)
	dist := 0.9
	if count > 1 {
		dist = 0.4 + 1.1*float64(i)/float64(count-1)
	}
	east := dist * math.Cos(angle)
	north := dist * math.Sin(angle)
	const kmPerDegree = 111.32
	latOut := lat + north/kmPerDegree
	// longitude degrees shrink by the cosine of the latitude
	lngOut := lng + east/(kmPerDegree*math.Cos(lat*math.Pi/180))
	return latOut, lngOut
}

// seedRestaurant is one entry of the fixed demo catalog.
type seedRestaurant struct {
	slug    string
	name    string
	cuisine string
	band    string
	rating  string
	etaMin  int
	etaMax  int
	items   []seedItem
}

// seedItem is one menu row inside a seed restaurant.
type seedItem struct {
	slug        string
	name        string
	description string
	price       string
	category    string
}

// catalogSeed is the fixed demo catalog: six kitchens, each with an
// Indian-demo menu across four categories, prices ₹60-₹450.
var catalogSeed = []seedRestaurant{
	{
		slug: "tandoor-flame", name: "Tandoor Flame", cuisine: "North Indian",
		band: "₹₹", rating: "4.6", etaMin: 25, etaMax: 35,
		items: []seedItem{
			{slug: "paneer-tikka", name: "Paneer Tikka", category: "Starters", price: "260.00",
				description: "Charred paneer cubes marinated in hung curd and ajwain."},
			{slug: "seekh-kebab", name: "Chicken Seekh Kebab", category: "Starters", price: "320.00",
				description: "Minced chicken skewers off the clay oven, mint chutney alongside."},
			{slug: "butter-chicken", name: "Butter Chicken", category: "Mains", price: "340.00",
				description: "Tandoori chicken folded into a silky tomato and cashew gravy."},
			{slug: "dal-makhani", name: "Dal Makhani", category: "Mains", price: "240.00",
				description: "Black urad simmered overnight, finished with cream and butter."},
			{slug: "paneer-lababdar", name: "Paneer Lababdar", category: "Mains", price: "300.00",
				description: "Cottage cheese in a bright onion-tomato masala."},
			{slug: "butter-naan", name: "Butter Naan", category: "Breads", price: "60.00",
				description: "Pillowy tandoor bread brushed with white butter."},
			{slug: "garlic-naan", name: "Garlic Naan", category: "Breads", price: "90.00",
				description: "Naan studded with garlic and coriander."},
			{slug: "gulab-jamun", name: "Gulab Jamun (2 pc)", category: "Desserts", price: "110.00",
				description: "Warm khoya dumplings soaked in cardamom syrup."},
		},
	},
	{
		slug: "dosa-and-co", name: "Dosa & Co", cuisine: "South Indian",
		band: "₹", rating: "4.7", etaMin: 15, etaMax: 25,
		items: []seedItem{
			{slug: "masala-dosa", name: "Masala Dosa", category: "Dosas", price: "140.00",
				description: "Crisp dosa with a spiced potato filling, sambar and chutneys."},
			{slug: "ghee-roast", name: "Ghee Roast Dosa", category: "Dosas", price: "180.00",
				description: "Paper-thin dosa roasted in pure ghee."},
			{slug: "medu-vada", name: "Medu Vada (4 pc)", category: "Tiffin", price: "80.00",
				description: "Savoury urad doughnuts with coconut chutney."},
			{slug: "idli-sambar", name: "Idli Sambar", category: "Tiffin", price: "90.00",
				description: "Steamed rice cakes dunked in hot sambar."},
			{slug: "curd-rice", name: "Curd Rice", category: "Rice", price: "100.00",
				description: "Cooling rice folded with curd, mustard and ginger tempering."},
			{slug: "lemon-rice", name: "Lemon Rice", category: "Rice", price: "110.00",
				description: "Rice tossed with peanuts, curry leaf and lemon."},
			{slug: "mysore-pak", name: "Mysore Pak", category: "Sweets", price: "120.00",
				description: "Besan fudge cut into soft squares."},
			{slug: "filter-coffee", name: "Filter Coffee", category: "Sweets", price: "70.00",
				description: "Chicory blend frothed between tumbler and dabara."},
		},
	},
	{
		slug: "wok-this-way", name: "Wok This Way", cuisine: "Indo-Chinese",
		band: "₹₹", rating: "4.4", etaMin: 20, etaMax: 30,
		items: []seedItem{
			{slug: "veg-manchurian", name: "Veg Manchurian", category: "Starters", price: "220.00",
				description: "Crisp vegetable dumplings tossed in a garlic-soy sauce."},
			{slug: "chilli-chicken", name: "Crispy Chilli Chicken", category: "Starters", price: "280.00",
				description: "Fried chicken stir-fried with peppers and spring onion."},
			{slug: "hot-sour-soup", name: "Hot and Sour Soup", category: "Soups", price: "140.00",
				description: "Peppery broth with vegetables and a vinegar kick."},
			{slug: "manchow-soup", name: "Manchow Soup", category: "Soups", price: "150.00",
				description: "Dark garlic soup crowned with fried noodles."},
			{slug: "hakka-noodles", name: "Hakka Noodles", category: "Mains", price: "190.00",
				description: "Wok-tossed noodles with julienned vegetables."},
			{slug: "schezwan-rice", name: "Schezwan Fried Rice", category: "Mains", price: "210.00",
				description: "Fired-up rice with Schezwan paste and greens."},
			{slug: "chilli-paneer", name: "Chilli Paneer", category: "Mains", price: "260.00",
				description: "Paneer batons glazed in a sweet-hot chilli sauce."},
			{slug: "veg-momos", name: "Veg Momos (8 pc)", category: "Sides", price: "180.00",
				description: "Steamed dumplings with a fiery red chutney."},
		},
	},
	{
		slug: "napoli-nights", name: "Napoli Nights", cuisine: "Italian",
		band: "₹₹₹", rating: "4.3", etaMin: 30, etaMax: 40,
		items: []seedItem{
			{slug: "bruschetta", name: "Bruschetta Classica", category: "Antipasti", price: "240.00",
				description: "Grilled bread under marinated tomatoes and basil."},
			{slug: "garlic-bread", name: "Garlic Bread Sticks", category: "Antipasti", price: "180.00",
				description: "Oven-warm sticks with garlic butter and herbs."},
			{slug: "margherita", name: "Margherita", category: "Pizza", price: "320.00",
				description: "San Marzano tomato, fior di latte and basil."},
			{slug: "paneer-tikka-pizza", name: "Paneer Tikka Pizza", category: "Pizza", price: "420.00",
				description: "Tandoor-marinated paneer over mozzarella."},
			{slug: "funghi", name: "Funghi Pizza", category: "Pizza", price: "360.00",
				description: "Button mushrooms, olives and oregano."},
			{slug: "arrabbiata", name: "Penne Arrabbiata", category: "Pasta", price: "340.00",
				description: "Penne in a chilli-garlic tomato sauce."},
			{slug: "alfredo", name: "Fettuccine Alfredo", category: "Pasta", price: "380.00",
				description: "Fettuccine in a slow-cream parmesan sauce."},
			{slug: "tiramisu", name: "Tiramisu", category: "Dolci", price: "220.00",
				description: "Mascarpone, espresso-dipped savoiardi and cocoa."},
		},
	},
	{
		slug: "green-bowl", name: "Green Bowl", cuisine: "Healthy",
		band: "₹₹₹", rating: "4.8", etaMin: 15, etaMax: 25,
		items: []seedItem{
			{slug: "paneer-caesar", name: "Paneer Caesar", category: "Salads", price: "280.00",
				description: "Grilled paneer, romaine and a light yoghurt caesar."},
			{slug: "greek-salad", name: "Greek Salad", category: "Salads", price: "240.00",
				description: "Cucumber, tomato, olives and feta with oregano."},
			{slug: "quinoa-bowl", name: "Quinoa Power Bowl", category: "Bowls", price: "320.00",
				description: "Quinoa, roast vegetables and a lemon-tahini drizzle."},
			{slug: "sprout-bowl", name: "Sprout Chaat Bowl", category: "Bowls", price: "180.00",
				description: "Moong sprouts, pomegranate and chaat masala."},
			{slug: "mango-smoothie", name: "Mango Lassi Smoothie", category: "Smoothies", price: "160.00",
				description: "Alphonso mango churned with curd."},
			{slug: "green-detox", name: "Green Detox", category: "Smoothies", price: "190.00",
				description: "Spinach, apple and mint, nothing else."},
			{slug: "tofu-skewers", name: "Grilled Tofu Skewers", category: "Extras", price: "220.00",
				description: "Soya-marinated tofu with sesame."},
			{slug: "multigrain-cookie", name: "Multigrain Cookie", category: "Extras", price: "90.00",
				description: "Oats, jowar and dark chocolate chips."},
		},
	},
	{
		slug: "sugar-and-spice", name: "Sugar & Spice", cuisine: "Bakery",
		band: "₹", rating: "4.2", etaMin: 20, etaMax: 30,
		items: []seedItem{
			{slug: "brownie", name: "Choco Chunk Brownie", category: "Bakes", price: "120.00",
				description: "Fudgy brownie with 60 per cent chocolate chunks."},
			{slug: "blueberry-muffin", name: "Blueberry Muffin", category: "Bakes", price: "90.00",
				description: "Soft crumb studded with blueberries."},
			{slug: "red-velvet", name: "Red Velvet Slice", category: "Cakes", price: "180.00",
				description: "Cream cheese frosting on crimson sponge."},
			{slug: "banana-cake", name: "Banana Walnut Cake", category: "Cakes", price: "160.00",
				description: "Moist banana loaf with caramelised walnuts."},
			{slug: "masala-puff", name: "Masala Puff", category: "Savoury", price: "60.00",
				description: "Flaky pastry with a spiced potato filling."},
			{slug: "cheese-straw", name: "Cheese Straws", category: "Savoury", price: "100.00",
				description: "Cheddar-twisted puff pastry sticks."},
			{slug: "cappuccino", name: "Cappuccino", category: "Coffee", price: "110.00",
				description: "Double shot under velvet milk foam."},
			{slug: "cold-coffee", name: "Filter Cold Coffee", category: "Coffee", price: "140.00",
				description: "Slow-brewed filter coffee over ice and milk."},
		},
	},
}
