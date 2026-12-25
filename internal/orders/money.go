package orders

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// Money is an integer number of cents; NUMERIC(12,2) never becomes float64
// (repo rule). The JSON literal is parsed and kept as a decimal string.
const (
	// maxCents is NUMERIC(12,2)'s maximum: 9,999,999,999.99.
	maxCents int64 = 999999999999
	// maxPriceCents keeps qty*price and the 100-item sum far below maxCents.
	maxPriceCents int64 = 999999999
)

var ErrMoney = errors.New("invalid money value")

// ParsePrice converts a request price literal into cents; handlers use it
// to validate and normalize before the service sees the body.
func ParsePrice(raw string) (int64, error) { return parseCents(raw) }

// ParseTotal converts an order-total literal into cents, bounded by
// NUMERIC(12,2) itself (maxCents), not the per-item price cap: a payable
// total can legally sit far above the item maximum.
func ParseTotal(raw string) (int64, error) { return parseCentsBounded(raw, maxCents) }

// FormatCents renders cents as the canonical two-decimal string.
func FormatCents(cents int64) string { return formatCents(cents) }

// parseCents converts a decimal string like "250.00" into cents. It accepts
// only plain non-negative decimals with at most two fractional digits,
// within the per-item maximum.
func parseCents(raw string) (int64, error) { return parseCentsBounded(raw, maxPriceCents) }

// parseCentsBounded is parseCents with the caller's ceiling: item prices
// stop at maxPriceCents, order totals at maxCents.
func parseCentsBounded(raw string, limit int64) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("%w: empty", ErrMoney)
	}
	whole, frac, hasFrac := strings.Cut(s, ".")
	if whole == "" {
		return 0, fmt.Errorf("%w: missing integer part in %q", ErrMoney, raw)
	}
	for _, ch := range whole {
		if ch < '0' || ch > '9' {
			return 0, fmt.Errorf("%w: %q is not a plain decimal", ErrMoney, raw)
		}
	}
	if hasFrac && (frac == "" || len(frac) > 2) {
		return 0, fmt.Errorf("%w: %q needs 1 or 2 fractional digits", ErrMoney, raw)
	}
	if len(frac) > 0 {
		for _, ch := range frac {
			if ch < '0' || ch > '9' {
				return 0, fmt.Errorf("%w: %q is not a plain decimal", ErrMoney, raw)
			}
		}
	}
	cents := int64(0)
	for _, ch := range whole {
		digit := int64(ch - '0')
		if cents > (limit-digit)/10 {
			return 0, fmt.Errorf("%w: %q exceeds the allowed maximum", ErrMoney, raw)
		}
		cents = cents*10 + digit
	}
	cents *= 100
	if len(frac) == 1 {
		cents += int64(frac[0]-'0') * 10
	} else if len(frac) == 2 {
		cents += int64(frac[0]-'0')*10 + int64(frac[1]-'0')
	}
	if cents > limit {
		return 0, fmt.Errorf("%w: %q exceeds the allowed maximum", ErrMoney, raw)
	}
	return cents, nil
}

// formatCents renders cents as a two-decimal string, e.g. 25000 -> "250.00".
func formatCents(cents int64) string {
	negative := cents < 0
	if negative {
		cents = -cents
	}
	var buf [24]byte
	pos := len(buf)
	for i := 0; i < 2; i++ {
		pos--
		buf[pos] = byte('0' + cents%10)
		cents /= 10
	}
	pos--
	buf[pos] = '.'
	if cents == 0 {
		pos--
		buf[pos] = '0'
	}
	for cents > 0 {
		pos--
		buf[pos] = byte('0' + cents%10)
		cents /= 10
	}
	if negative {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// totalCents multiplies and sums without float64, and does not trust its
// callers to bound qty: every multiplication is checked against int64 and
// every sum against NUMERIC(12,2), so misuse errors instead of wrapping.
func totalCents(items []Item) (int64, error) {
	total := int64(0)
	for _, item := range items {
		price, err := parseCents(item.Price.String())
		if err != nil {
			return 0, err
		}
		qty := int64(item.Qty)
		if qty < 1 {
			return 0, fmt.Errorf("%w: qty %d is not positive", ErrMoney, item.Qty)
		}
		if price != 0 && qty > math.MaxInt64/price {
			return 0, fmt.Errorf("%w: qty %d overflows the line total", ErrMoney, item.Qty)
		}
		line := price * qty
		if total > maxCents-line {
			return 0, fmt.Errorf("%w: order total exceeds NUMERIC(12,2)", ErrMoney)
		}
		total += line
	}
	return total, nil
}
