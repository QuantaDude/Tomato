package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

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

// TypeOfferExpire expires one offer once its TTL has passed.
const TypeOfferExpire = "offers:expire"

type OfferExpirePayload struct {
	OfferID string `json:"offer_id"`
}

func NewOfferExpireTask(offerID string) (*asynq.Task, error) {
	if offerID == "" {
		return nil, errors.New("offer ID must not be empty")
	}
	payload, err := json.Marshal(OfferExpirePayload{OfferID: offerID})
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeOfferExpire, payload), nil
}

// QueueDispatch is where every dispatch-path task runs: offering, expiry
// and the reconciler's redispatches. Weighted above default so riderless
// orders move before anything incidental.
const QueueDispatch = "dispatch"

// Enqueuer is the API-side and test-side way to enqueue dispatch tasks:
// the actual work always happens in the worker (section 1: dispatch never
// runs inside an HTTP request).
type Enqueuer struct {
	Client *asynq.Client
}

// NewEnqueuer connects to the same Redis the worker consumes from.
func NewEnqueuer(redisAddr, redisPassword string, redisDB int) *Enqueuer {
	return &Enqueuer{Client: asynq.NewClient(asynq.RedisClientOpt{
		Addr:     redisAddr,
		Password: redisPassword,
		DB:       redisDB,
	})}
}

func (e *Enqueuer) Close() error {
	if e.Client == nil {
		return nil
	}
	return e.Client.Close()
}

// EnqueueDispatch asks the worker to offer a READY order. Unique(5s)
// limits reconciler duplicates; correctness never depends on it.
func (e *Enqueuer) EnqueueDispatch(ctx context.Context, orderID string) error {
	if e.Client == nil {
		return errors.New("dispatch enqueuer has no client")
	}
	task, err := NewDispatchReadyTask(orderID)
	if err != nil {
		return err
	}
	_, err = e.Client.EnqueueContext(ctx, task,
		asynq.Queue(QueueDispatch), asynq.Unique(5*time.Second))
	if err != nil && !errors.Is(err, asynq.ErrDuplicateTask) {
		return fmt.Errorf("enqueue dispatch task: %w", err)
	}
	return nil
}

// EnqueueOfferExpiry schedules the expiry job for one offer at in.
func (e *Enqueuer) EnqueueOfferExpiry(ctx context.Context, offerID string, in time.Duration) error {
	if e.Client == nil {
		return errors.New("dispatch enqueuer has no client")
	}
	task, err := NewOfferExpireTask(offerID)
	if err != nil {
		return err
	}
	_, err = e.Client.EnqueueContext(ctx, task,
		asynq.Queue(QueueDispatch), asynq.ProcessIn(in))
	if err != nil {
		return fmt.Errorf("enqueue offer expiry task: %w", err)
	}
	return nil
}
