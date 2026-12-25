package orders

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func num(s string) json.Number { return json.Number(s) }

func TestParseCentsAcceptsPlainDecimals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"250.00", 25000},
		{"250", 25000},
		{"0.99", 99},
		{"0.50", 50},
		{"9", 900},
		{"10.5", 1050},
		{"999999.99", 99999999},
	} {
		got, err := parseCents(tc.raw)
		if err != nil {
			t.Fatalf("parseCents(%q) error = %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("parseCents(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestParseCentsRejectsJunk(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"", " ", "abc", "1,000", "-5.00", "1.234", ".50", "1.", "+5",
		"1e3", "0x10", "5.0.0", "١٢٣", "99999999999", "99999999.99",
	} {
		if _, err := parseCents(raw); err == nil {
			t.Fatalf("parseCents(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestFormatCentsRoundTrip(t *testing.T) {
	t.Parallel()
	for _, cents := range []int64{0, 1, 5, 99, 100, 1050, 25000} {
		formatted := formatCents(cents)
		back, err := parseCents(formatted)
		if err != nil {
			t.Fatalf("parseCents(%q) error = %v", formatted, err)
		}
		if back != cents {
			t.Fatalf("round trip of %d gave %d via %q", cents, back, formatted)
		}
	}
	if got := formatCents(25000); got != "250.00" {
		t.Fatalf("formatCents(25000) = %q, want 250.00", got)
	}
	if got := formatCents(5); got != "0.05" {
		t.Fatalf("formatCents(5) = %q, want 0.05", got)
	}
	// the NUMERIC(12,2) maximum formats without a round trip (parseCents
	// enforces the tighter per-item bound)
	if got := formatCents(999999999999); got != "9999999999.99" {
		t.Fatalf("formatCents(max) = %q, want 9999999999.99", got)
	}
}

func TestTotalCents(t *testing.T) {
	t.Parallel()
	items := []Item{
		{Name: "Biryani", Qty: 2, Price: num("250.00")},
		{Name: "Naan", Qty: 3, Price: num("40.50")},
	}
	// 2*250.00 + 3*40.50 = 500.00 + 121.50 = 621.50
	got, err := totalCents(items)
	if err != nil {
		t.Fatalf("totalCents() error = %v", err)
	}
	if got != 62150 {
		t.Fatalf("totalCents() = %d, want 62150", got)
	}

	if _, err := totalCents([]Item{{Name: "x", Qty: 1, Price: num("1.234")}}); err == nil {
		t.Fatal("totalCents() accepted a 3-decimal price")
	}
}

func TestTotalCentsRejectsOverflow(t *testing.T) {
	t.Parallel()
	// per-item bounds keep the legal 100x100 range under NUMERIC(12,2),
	// so exceeding the cap needs more items than validation allows
	items := make([]Item, 1000)
	for i := range items {
		items[i] = Item{Name: "x", Qty: 100, Price: num("999999.99")}
	}
	if _, err := totalCents(items); err == nil {
		t.Fatal("totalCents() accepted an order above NUMERIC(12,2)")
	}
}

func TestParseCentsBoundaries(t *testing.T) {
	t.Parallel()
	// the per-item maximum and the first value past it
	max, err := parseCents("9999999.99")
	if err != nil || max != maxPriceCents {
		t.Fatalf(`parseCents("9999999.99") = %d, %v; want %d`, max, err, maxPriceCents)
	}
	if _, err := parseCents("10000000.00"); err == nil {
		t.Fatal("a price above the per-item maximum was accepted")
	}
	// leading zeros are still a plain decimal
	if got, err := parseCents("007.50"); err != nil || got != 750 {
		t.Fatalf(`parseCents("007.50") = %d, %v; want 750`, got, err)
	}
	// a very long literal is rejected by the bound, not by int overflow
	if _, err := parseCents(strings.Repeat("9", 100)); err == nil {
		t.Fatal("a 100-digit literal was accepted")
	}
}

// TestParseTotalBoundaries pins the webhook-side bound: an order total
// is limited by NUMERIC(12,2) itself, not by the per-item price cap.
func TestParseTotalBoundaries(t *testing.T) {
	t.Parallel()
	// a legal total can sit far above the per-item maximum
	got, err := ParseTotal("19999999.98")
	if err != nil || got != 1999999998 {
		t.Fatalf(`ParseTotal("19999999.98") = %d, %v; want 1999999998`, got, err)
	}
	// the exact NUMERIC(12,2) maximum, and the first cent past it
	max, err := ParseTotal("9999999999.99")
	if err != nil || max != maxCents {
		t.Fatalf(`ParseTotal("9999999999.99") = %d, %v; want %d`, max, err, maxCents)
	}
	if _, err := ParseTotal("10000000000.00"); err == nil {
		t.Fatal("a total above NUMERIC(12,2) was accepted")
	}
	// the grammar stays the money grammar: two fractional digits at most
	if _, err := ParseTotal("1.234"); err == nil {
		t.Fatal("three fractional digits were accepted")
	}
	if _, err := ParseTotal(strings.Repeat("9", 100)); err == nil {
		t.Fatal("a 100-digit literal was accepted")
	}
}

func TestTotalCentsBoundaries(t *testing.T) {
	t.Parallel()
	// 10 x (qty 100 x $9,999,999.99) = $9,999,999,990.00, and one final
	// $9.99 line reaches the exact NUMERIC(12,2) maximum
	items := make([]Item, 10)
	for i := range items {
		items[i] = Item{Name: "x", Qty: 100, Price: num("9999999.99")}
	}
	got, err := totalCents(items)
	if err != nil {
		t.Fatalf("totalCents() error = %v", err)
	}
	if got != 999999999000 {
		t.Fatalf("totalCents() = %d, want 999999999000", got)
	}
	exact := append(append(make([]Item, 0, 11), items...),
		Item{Name: "cap", Qty: 1, Price: num("9.99")})
	if got, err := totalCents(exact); err != nil || got != maxCents {
		t.Fatalf("totalCents() = %d, %v; want %d", got, err, maxCents)
	}

	// one cent-sized line more crosses the cap
	over := append(append(make([]Item, 0, 11), items...),
		Item{Name: "cap", Qty: 1, Price: num("10.00")})
	if _, err := totalCents(over); err == nil {
		t.Fatal("a total above NUMERIC(12,2) was accepted")
	}

	// zero-price items keep the total valid at zero
	if got, err := totalCents([]Item{{Name: "gift", Qty: 3, Price: num("0.00")}}); err != nil || got != 0 {
		t.Fatalf("zero-price total = %d, %v; want 0", got, err)
	}
}

// totalCents cannot trust the handler's qty bound: a bad qty must error,
// never wrap the multiplication into a wrong total.
func TestTotalCentsGuardsQty(t *testing.T) {
	t.Parallel()
	for _, qty := range []int{0, -5, math.MaxInt} {
		if _, err := totalCents([]Item{{Name: "x", Qty: qty, Price: num("1.00")}}); err == nil {
			t.Fatalf("qty %d was accepted", qty)
		}
	}
}

func TestMoneyJSONMarshalsAsNumber(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(struct {
		Total MoneyJSON `json:"total"`
	}{Total: "621.50"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(body) != `{"total":621.50}` {
		t.Fatalf("body = %s, want total as a JSON number", body)
	}
}

func TestNormalizeMoney(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ raw, want MoneyJSON }{
		{"0", "0.00"},
		{"0.0", "0.00"},
		{"621.5", "621.50"},
		{"100.00", "100.00"},
		{"9999999999.99", "9999999999.99"},
		{"", "0.00"},
	} {
		if got := normalizeMoney(tc.raw); got != tc.want {
			t.Fatalf("normalizeMoney(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
