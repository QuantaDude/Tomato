package riders

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// PingEvent is the pub/sub payload published on rider:<id> with every
// ping; the tracking gateway (Step 5) subscribes to it.
type PingEvent struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
	Ts  int64   `json:"ts"`
}

// Ping records one rider location ping in a single atomic Redis
// transaction: the geo position, the freshness score and the pub/sub
// event (section 6). MULTI keeps the sweeper from splitting a ping, so a
// rider who just pinged can never be wiped mid-flight.
func Ping(ctx context.Context, client *goredis.Client, riderID string, lat, lng float64) error {
	if client == nil {
		return fmt.Errorf("ping rider: no Redis client")
	}
	now := time.Now()
	event, err := json.Marshal(PingEvent{Lat: lat, Lng: lng, Ts: now.Unix()})
	if err != nil {
		return fmt.Errorf("encode ping event: %w", err)
	}
	pipe := client.TxPipeline()
	pipe.GeoAdd(ctx, GeoKey, &goredis.GeoLocation{
		Name: riderID, Longitude: lng, Latitude: lat})
	pipe.ZAdd(ctx, SeenKey, goredis.Z{Member: riderID, Score: float64(now.Unix())})
	pipe.Publish(ctx, ChannelPrefix+riderID, event)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("record rider location: %w", err)
	}
	return nil
}
