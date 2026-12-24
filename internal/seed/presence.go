package seed

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// PingRiders refreshes every online seeded rider's Redis presence — geo
// position plus a fresh riders:seen score — so dispatch testing sees a
// live fleet; offline riders stay absent. The simulator can reuse it.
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
