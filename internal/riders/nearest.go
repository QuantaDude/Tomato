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

// Nearest returns the riders within radiusKm of the point, nearest first,
// capped after max geo candidates. Riders whose last ping is not inside
// OnlineWindow are excluded even before the sweeper runs, so offline
// detection is exact at any moment; the cap applies to the geo scan,
// before that filter, exactly as section 7 composes the two steps.
func Nearest(ctx context.Context, client *goredis.Client, lat, lng, radiusKm float64, max int) ([]RiderAt, error) {
	if client == nil {
		return nil, fmt.Errorf("nearest riders: no Redis client")
	}
	if max <= 0 {
		max = defaultNearestLimit
	}
	found, err := client.GeoSearchLocation(ctx, GeoKey, &goredis.GeoSearchLocationQuery{
		GeoSearchQuery: goredis.GeoSearchQuery{
			Longitude: lng, Latitude: lat,
			Radius: radiusKm * 1000, RadiusUnit: "m",
			Sort: "ASC", Count: max,
		},
		WithDist: true,
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("search nearby riders: %w", err)
	}
	if len(found) == 0 {
		return nil, nil
	}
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
