// Package riders owns the rider location store of ARCHITECTURE section 6:
// ingesting location pings, the offline sweeper and the nearest-rider
// query. All state lives in Redis; Postgres is never written.
package riders

import "time"

// Redis keys of the location store, per ARCHITECTURE section 6. The
// development seed writes the same keys through these constants.
const (
	// GeoKey holds each online rider's last known position.
	GeoKey = "riders:geo"
	// SeenKey holds each online rider's last ping as a unix-seconds score.
	SeenKey = "riders:seen"
	// ChannelPrefix is prepended to the rider id for the pub/sub channel
	// that carries each ping as {"lat","lng","ts"} for live tracking.
	ChannelPrefix = "rider:"
)

// OnlineWindow is how long one ping keeps a rider online. The brief (M3)
// sends riders offline after 60 seconds of silence.
const OnlineWindow = 60 * time.Second

// defaultNearestLimit caps a nearest query the way section 7 describes
// for dispatch's candidate scan.
const defaultNearestLimit = 200
