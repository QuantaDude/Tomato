package webapp

import (
	"strings"
	"time"
)

// inrMoney renders a canonical two-decimal string as rupees with Indian
// digit grouping, so every amount the pages show is shaped server-side.
func inrMoney(s string) string {
	whole, frac := s, "00"
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		whole, frac = s[:dot], s[dot+1:]
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	grouped := indianGroup(whole)
	if len(frac) == 1 {
		frac += "0"
	}
	if frac == "00" {
		return "₹" + grouped
	}
	return "₹" + grouped + "." + frac[:2]
}

// indianGroup inserts the 3-2-2-2 lakh separators the Indian numbering
// uses, right to left, leaving the last three digits ungrouped.
func indianGroup(digits string) string {
	n := len(digits)
	if n <= 3 {
		return digits
	}
	var out []string
	// the tail of three keeps the standard right-to-left rhythm
	out = append(out, digits[n-3:])
	rest := digits[:n-3]
	for len(rest) > 2 {
		out = append([]string{rest[len(rest)-2:]}, out...)
		rest = rest[:len(rest)-2]
	}
	if rest != "" {
		out = append([]string{rest}, out...)
	}
	return strings.Join(out, ",")
}

// formatWhen renders a moment for customers: day, month and clock time
// in the display zone, no ordinal suffixes (GDS style).
func formatWhen(ts time.Time, zone *time.Location) string {
	local := ts.In(zone)
	return local.Format("2 Jan, 15:04")
}
