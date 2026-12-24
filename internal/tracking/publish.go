package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/orders"
)

// The order-channel message kinds.
const (
	messageTypeStatus   = "status"
	messageTypeAssigned = "assigned"
)

// OrderMessage is the payload published on order:<id> after a committed
// change. It stays minimal — the gateway holds the view and re-reads
// the order — so nothing but the change itself travels.
type OrderMessage struct {
	Type    string `json:"type"`
	OrderID string `json:"order_id"`
	Status  string `json:"status,omitempty"`
	RiderID string `json:"rider_id,omitempty"`
}

// PublishStatus announces a committed status transition to open
// streams. The HTTP layer calls it after the transition commits; a lost
// publish is covered by each stream's periodic re-read (DECISIONS 49).
func PublishStatus(ctx context.Context, client *goredis.Client,
	orderID uuid.UUID, status orders.Status) error {
	return publish(ctx, client, orderChannel(orderID), OrderMessage{
		Type:    messageTypeStatus,
		OrderID: orderID.String(),
		Status:  string(status),
	})
}

// PublishAssigned announces a committed rider assignment the same way.
func PublishAssigned(ctx context.Context, client *goredis.Client,
	orderID, riderID uuid.UUID) error {
	return publish(ctx, client, orderChannel(orderID), OrderMessage{
		Type:    messageTypeAssigned,
		OrderID: orderID.String(),
		RiderID: riderID.String(),
	})
}

func publish(ctx context.Context, client *goredis.Client,
	channel string, msg OrderMessage) error {
	if client == nil {
		return errors.New("publish order event: no Redis client")
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("encode order event: %w", err)
	}
	if err := client.Publish(ctx, channel, payload).Err(); err != nil {
		return fmt.Errorf("publish order event: %w", err)
	}
	return nil
}
