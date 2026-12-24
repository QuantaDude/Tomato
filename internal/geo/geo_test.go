package geo

import (
	"math"
	"testing"
	"time"
)

func TestDistanceMSamePointIsZero(t *testing.T) {
	t.Parallel()
	if got := DistanceM(28.6139, 77.2090, 28.6139, 77.2090); got != 0 {
		t.Fatalf("DistanceM(same point) = %v, want 0", got)
	}
}

// One degree of latitude on a meridian is ~111.2 km at the haversine
// radius; ±5 m tolerates the float rounding without hiding a wrong unit.
func TestDistanceMOneDegreeOfLatitude(t *testing.T) {
	t.Parallel()
	got := DistanceM(28.6139, 77.2090, 29.6139, 77.2090)
	if math.Abs(got-111195) > 5 {
		t.Fatalf("DistanceM(1 degree) = %v m, want ~111195 m", got)
	}
}

// The hardening test uses a meridian offset of exactly 5000 m; the
// distance must come back the same, not a road-adjusted value.
func TestDistanceMMeridianIsStraightLine(t *testing.T) {
	t.Parallel()
	delta := 5000 / earthRadiusM * 180 / math.Pi
	got := DistanceM(28.6139, 77.2090, 28.6139+delta, 77.2090)
	if math.Abs(got-5000) > 0.001 {
		t.Fatalf("DistanceM(5000 m north) = %v m, want 5000 m", got)
	}
}

func TestTravelTime(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		m    float64
		want time.Duration
	}{
		{"zero distance", 0, 0},
		{"one metre rounds away", 1, 0},
		{"5 km road-adjusted", 5000, 19*time.Minute + 30*time.Second},
		{"10 km road-adjusted", 10000, 39 * time.Minute},
	}
	for _, tc := range cases {
		if got := TravelTime(tc.m); got != tc.want {
			t.Fatalf("%s: TravelTime(%v) = %v, want %v", tc.name, tc.m, got, tc.want)
		}
	}
}
