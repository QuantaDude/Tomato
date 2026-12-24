// Package tracking serves the live order stream of ARCHITECTURE section 8:
// a hub that fans Redis pub/sub out to open SSE streams, the
// snapshot-then-events protocol with a heartbeat, and the ETA model.
package tracking

import (
	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/riders"
)

// OrderChannelPrefix is prepended to the order id for the pub/sub channel
// carrying committed status changes and assignments to open streams. The
// rider channel (riders.ChannelPrefix) carries the pings.
const OrderChannelPrefix = "order:"

// orderChannel names the channel a stream follows for one order.
func orderChannel(orderID uuid.UUID) string {
	return OrderChannelPrefix + orderID.String()
}

// riderChannel names the ping channel of one rider.
func riderChannel(riderID uuid.UUID) string {
	return riders.ChannelPrefix + riderID.String()
}
