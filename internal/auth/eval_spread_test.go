package auth

import (
	"math"
	"testing"
)

// Eval customers must stay inside about 1 km of the anchor: the old
// 0.001 x 99 grid drifted ~11 km north and made every ETA nonsense.
func TestEvalCustomerOffsetStaysWithinOneKilometer(t *testing.T) {
	t.Parallel()
	// worst case over the full 100 x 100 grid, at the default latitude
	cosLat := math.Cos(28.6139 * math.Pi / 180)
	farthest := 0.0
	for i := 0; i < 10000; i++ {
		dLat, dLng := evalCustomerOffset(i)
		latMeters := math.Abs(dLat) * 111_320
		lngMeters := math.Abs(dLng) * 111_320 * cosLat
		distance := math.Hypot(latMeters, lngMeters)
		farthest = math.Max(farthest, distance)
		if distance > 1000 {
			t.Fatalf("i = %d offset = (%v, %v) lands %.0f m from the anchor",
				i, dLat, dLng, distance)
		}
	}
	if farther := 1000 - farthest; farther > 700 {
		t.Fatalf("grid too tight: farthest customer is only %.0f m away", farthest)
	}
}

// The grid must actually spread: distinct customers get distinct points.
func TestEvalCustomerOffsetSpreadsTheGrid(t *testing.T) {
	t.Parallel()
	seen := map[[2]float64]bool{}
	for i := 0; i < 10000; i++ {
		dLat, dLng := evalCustomerOffset(i)
		seen[[2]float64{dLat, dLng}] = true
	}
	if len(seen) != 10000 {
		t.Fatalf("distinct grid points = %d, want 10000", len(seen))
	}
}
