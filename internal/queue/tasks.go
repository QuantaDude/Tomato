package queue

import (
	"encoding/json"
	"errors"

	"github.com/hibiken/asynq"
)

const TypeDispatchReady = "orders:dispatch_ready"

type DispatchReadyPayload struct {
	OrderID string `json:"order_id"`
}

func NewDispatchReadyTask(orderID string) (*asynq.Task, error) {
	if orderID == "" {
		return nil, errors.New("order ID must not be empty")
	}
	payload, err := json.Marshal(DispatchReadyPayload{OrderID: orderID})
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeDispatchReady, payload), nil
}
