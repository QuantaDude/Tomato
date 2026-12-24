package seed

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// PingRiders refreshes the Redis presence of every online seeded rider —
// GEO position at the seeded coordinates plus a fresh riders:seen score —
// so the fleet stays queryable for dispatch testing while it runs. Offline
// riders are left absent. make ping-riders calls it in a loop; the
// simulator can call it directly.
func PingRiders(ctx context.Context, client *goredis.Client) error {
	if client == nil {
		return fmt.Errorf("ping riders: no Redis client")
	}
	pipe := client.Pipeline()
	now := float64(time.Now().Unix())
	for _, r := range riders {
		if !r.online {
			continue
		}
		pipe.GeoAdd(ctx, ridersGeoKey, &goredis.GeoLocation{
			Name: r.id.String(), Longitude: r.lng, Latitude: r.lat})
		pipe.ZAdd(ctx, ridersSeenKey, goredis.Z{Member: r.id.String(), Score: now})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("ping rider presence: %w", err)
	}
	return nil
}
