package httpapi

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/google/uuid"
)

// promised_at = created_at + prep + road travel + buffer (decision 17).
// Both timestamps come from the same transaction clock, so the interval
// is exact and can be asserted to the second.
func TestPromisedAtCountsPrepTravelAndBuffer(t *testing.T) {
	env := newOrderTestEnv(t)
	ctx := context.Background()

	var restLat, restLng float64
	if err := env.pool.QueryRow(ctx,
		`SELECT lat, lng FROM restaurants WHERE id = $1`, env.restaurant.ID).
		Scan(&restLat, &restLng); err != nil {
		t.Fatalf("load restaurant location: %v", err)
	}

	// exactly 5000 m north on the same meridian, so the travel term is
	// 19 min 30 s of road-adjusted riding at 20 km/h
	fiveKM := 5000 / 6371000.0 * 180 / math.Pi
	if d := haversineM(restLat, restLng, restLat+fiveKM, restLng); math.Abs(d-5000) > 0.001 {
		t.Fatalf("sanity: the 5 km meridian offset is %v m", d)
	}

	cases := []struct {
		name string
		lat  float64
		want int64
	}{
		{"drop at the restaurant: 15 min prep + 0 travel + 5 min buffer", restLat, 1200},
		{"drop 5 km north: 15 min prep + 19 min 30 s travel + 5 min buffer", restLat + fiveKM, 2370},
	}
	for _, tc := range cases {
		body := fmt.Sprintf(`{"restaurant_id":%q,
		  "items":[{"name":"Biryani","qty":2,"price":250.00}],
		  "drop": {"lat": %v, "lng": %v}}`, env.restaurant.ID, tc.lat, restLng)
		order := env.createOrder(t, env.customer.Token,
			"promise-"+uuid.NewString(), body)

		var seconds int64
		if err := env.pool.QueryRow(ctx,
			`SELECT EXTRACT(EPOCH FROM (promised_at - created_at))::bigint
			 FROM orders WHERE id = $1`, order.ID).Scan(&seconds); err != nil {
			t.Fatalf("%s: read promised_at - created_at: %v", tc.name, err)
		}
		if seconds != tc.want {
			t.Fatalf("%s: promised_at - created_at = %d s, want %d s",
				tc.name, seconds, tc.want)
		}
	}
}

// haversineM mirrors internal/geo for the sanity check without making
// the test depend on the code under test.
func haversineM(lat1, lng1, lat2, lng2 float64) float64 {
	degrees := math.Pi / 180
	phi1, phi2 := lat1*degrees, lat2*degrees
	dPhi := (lat2 - lat1) * degrees
	dLambda := (lng2 - lng1) * degrees
	sinPhi, sinLambda := math.Sin(dPhi/2), math.Sin(dLambda/2)
	a := sinPhi*sinPhi + math.Cos(phi1)*math.Cos(phi2)*sinLambda*sinLambda
	return 2 * 6371000.0 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}
