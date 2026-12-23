package orders

import (
	"encoding/json"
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
