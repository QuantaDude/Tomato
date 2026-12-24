package riders

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// RiderAt is one nearby rider: the id and the straight-line distance in
// meters from the search point.
type RiderAt struct {
	ID        string
	DistanceM float64
}

// maxGeoCount caps the geo scan even while doubling past stale riders:
// 1000 candidates in one query is plenty of reach at a bounded cost.
const maxGeoCount = 1000

// Nearest returns the riders within radiusKm, nearest first, at most
// max. Riders silent past OnlineWindow are excluded even before the
// sweeper runs. Stale riders must not crowd live ones out of the count:
// when the geo scan hit its cap and filtering removed entries, the count
// is doubled - up to maxGeoCount - until enough live riders are found or
// the geo set is exhausted (section 7).
func Nearest(ctx context.Context, client *goredis.Client, lat, lng, radiusKm float64, max int) ([]RiderAt, error) {
	if client == nil {
		return nil, fmt.Errorf("nearest riders: no Redis client")
	}
	if max <= 0 {
		max = defaultNearestLimit
	}
	count := max
	if count > maxGeoCount {
		count = maxGeoCount
	}
	for {
		found, err := geoCandidates(ctx, client, lat, lng, radiusKm, count)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, nil
		}
		live, err := freshRiders(ctx, client, found)
		if err != nil {
			return nil, err
		}
		if len(live) >= max || len(found) < count || count >= maxGeoCount {
			if len(live) > max {
				live = live[:max]
			}
			return live, nil
		}
		count *= 2
		if count > maxGeoCount {
			count = maxGeoCount
		}
	}
}

// geoCandidates runs the section 7 geo scan: nearest first within the
// radius, capped after count candidates, distances in metres.
func geoCandidates(ctx context.Context, client *goredis.Client, lat, lng, radiusKm float64, count int) ([]goredis.GeoLocation, error) {
	found, err := client.GeoSearchLocation(ctx, GeoKey, &goredis.GeoSearchLocationQuery{
		GeoSearchQuery: goredis.GeoSearchQuery{
			Longitude: lng, Latitude: lat,
			Radius: radiusKm * 1000, RadiusUnit: "m",
			Sort: "ASC", Count: count,
		},
		WithDist: true,
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("search nearby riders: %w", err)
	}
	return found, nil
}

// freshRiders keeps the candidates whose riders:seen score is inside the
// online window, preserving the geo order.
func freshRiders(ctx context.Context, client *goredis.Client, found []goredis.GeoLocation) ([]RiderAt, error) {
	members := make([]string, len(found))
	for i, loc := range found {
		members[i] = loc.Name
	}
	scores, err := client.ZMScore(ctx, SeenKey, members...).Result()
	if err != nil {
		return nil, fmt.Errorf("read rider freshness: %w", err)
	}
	cutoff := onlineCutoff()
	nearby := make([]RiderAt, 0, len(found))
	for i, score := range scores {
		// ZMScore answers 0 for a member that is absent, and a unix
		// timestamp is never 0, so both spellings mean offline here
		if score > cutoff {
			nearby = append(nearby, RiderAt{ID: found[i].Name, DistanceM: found[i].Dist})
		}
	}
	return nearby, nil
}

// onlineCutoff is the freshness a ping must carry to still count as
// online. The sweeper removes the complement, so the boundary is shared.
func onlineCutoff() float64 {
	return float64(time.Now().Add(-OnlineWindow).Unix())
}
