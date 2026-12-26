package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Injected shares: creates doubled, webhooks replayed, signatures
// broken. The prompt says "some"; one in ten keeps the noise cheap.
const (
	doubleCreateShare  = 0.1
	replayWebhookShare = 0.1
	badSignatureShare  = 0.1
)

// spawnOrders creates the orders at an even rate over the duration and
// hands each to its own lifecycle goroutine.
func (e *engine) spawnOrders(ctx context.Context) {
	defer e.ordersWG.Done()
	interval := e.cfg.Duration / time.Duration(e.cfg.Orders)
	for i := range e.cfg.Orders {
		if i > 0 {
			select {
			case <-time.After(interval):
			case <-ctx.Done():
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		handle := e.newOrderHandle(i)
		e.ordersWG.Add(1)
		go e.runOrder(ctx, handle)
	}
}

// newOrderHandle binds one order to a customer, a restaurant and their
// tokens before any request exists.
func (e *engine) newOrderHandle(index int) *orderHandle {
	customer := e.customers[e.rng.Intn(len(e.customers))]
	restaurant := e.restaurants[e.rng.Intn(len(e.restaurants))]
	return &orderHandle{
		index:           index,
		restaurantID:    restaurant.ID,
		customerToken:   customer.Token,
		restaurantToken: restaurant.Token,
		pickup:          e.near,
		drop:            e.near,
		deliveredCh:     make(chan struct{}),
	}
}

// runOrder drives one order end to end: create (sometimes twice at
// once), pay (sometimes after a bad signature, sometimes replayed),
// ACCEPTED, READY, then wait for the rider to deliver it.
func (e *engine) runOrder(ctx context.Context, handle *orderHandle) {
	defer e.ordersWG.Done()
	body, err := json.Marshal(struct {
		RestaurantID string      `json:"restaurant_id"`
		Items        []orderItem `json:"items"`
	}{RestaurantID: handle.restaurantID, Items: e.buildItems()})
	if err != nil {
		return
	}
	key := fmt.Sprintf("sim-%d-order-%d", e.seed, handle.index)

	order, code, err := e.createOrder(ctx, handle, key, body)
	if err != nil || code != http.StatusCreated {
		if ctx.Err() == nil && code != 0 {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("create for order #%d answered %d, want 201", handle.index, code))
		}
		return
	}
	handle.id = order.ID
	handle.drop = point{Lat: order.DeliveryLat, Lng: order.DeliveryLng}
	e.tracker.OrderCreated(order.ID)
	e.ordersMu.Lock()
	e.orders[order.ID] = handle
	e.ordersMu.Unlock()

	if handle.index < e.cfg.SSE {
		e.followWG.Add(1)
		go e.followStream(e.followCtx, handle)
	}

	if !e.payOrder(ctx, handle, order.Total.String()) {
		return
	}
	if code, err := e.client.SetStatus(ctx, handle.restaurantToken, handle.id, "ACCEPTED"); err != nil ||
		code != http.StatusOK {
		if ctx.Err() == nil && code != 0 {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("ACCEPTED for order %s answered %d, want 200", handle.id, code))
		}
		return
	}
	if code, err := e.client.SetStatus(ctx, handle.restaurantToken, handle.id, "READY"); err != nil ||
		code != http.StatusOK {
		if ctx.Err() == nil && code != 0 {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("READY for order %s answered %d, want 200", handle.id, code))
		}
		return
	}
	e.tracker.OrderReady(handle.id, time.Now())

	// the rider side delivers; this goroutine only waits out the run
	select {
	case <-handle.deliveredCh:
	case <-ctx.Done():
	}
}

// createOrder posts the order, sometimes twice concurrently with one
// idempotency key: both must answer 201 with the same order id.
func (e *engine) createOrder(ctx context.Context, handle *orderHandle, key string, body []byte) (*OrderView, int, error) {
	if e.rng.Float64() >= doubleCreateShare {
		order, _, code, err := e.client.CreateOrder(ctx, handle.customerToken, key, body)
		return order, code, err
	}
	type createResult struct {
		order *OrderView
		code  int
		err   error
	}
	results := make(chan createResult, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			order, _, code, err := e.client.CreateOrder(ctx, handle.customerToken, key, body)
			results <- createResult{order: order, code: code, err: err}
		}()
	}
	wg.Wait()
	close(results)
	var first *OrderView
	for result := range results {
		if result.err != nil {
			continue
		}
		if result.code != http.StatusCreated {
			if ctx.Err() == nil {
				e.tracker.UnexpectedStatus("unexpected_status",
					fmt.Sprintf("double create for order #%d answered %d, want 201",
						handle.index, result.code))
			}
			continue
		}
		if first == nil {
			first = result.order
			continue
		}
		if result.order.ID != first.ID {
			e.tracker.UnexpectedStatus("idempotency_broken",
				fmt.Sprintf("order #%d: concurrent creates with key %s returned %s and %s",
					handle.index, key, first.ID, result.order.ID))
		}
	}
	if first == nil {
		return nil, 0, fmt.Errorf("both concurrent creates failed")
	}
	return first, http.StatusCreated, nil
}

// payOrder signs the webhook over the exact total. One in ten pays
// with a broken signature first (401), one in ten replays the exact
// event afterwards (200 duplicate); both are expected answers.
func (e *engine) payOrder(ctx context.Context, handle *orderHandle, total string) bool {
	payload, err := json.Marshal(struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			OrderID string      `json:"order_id"`
			Amount  json.Number `json:"amount"`
		} `json:"data"`
	}{ID: uuid.NewString(), Type: "payment.succeeded",
		Data: struct {
			OrderID string      `json:"order_id"`
			Amount  json.Number `json:"amount"`
		}{OrderID: handle.id, Amount: json.Number(total)}})
	if err != nil {
		return false
	}

	if e.rng.Float64() < badSignatureShare {
		// a wrong secret produces a well-formed but invalid signature
		code, _, err := e.client.Webhook(ctx, SignWebhook("whsec_not_the_secret", payload), payload, true)
		if err == nil && code != http.StatusUnauthorized {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("bad-signature webhook for order %s answered %d, want 401",
					handle.id, code))
		}
	}

	signature := SignWebhook(e.cfg.WebhookSecret, payload)
	code, _, err := e.client.Webhook(ctx, signature, payload, false)
	if err != nil || code != http.StatusOK {
		if ctx.Err() == nil && code != 0 {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("payment webhook for order %s answered %d, want 200",
					handle.id, code))
		}
		return false
	}
	e.tracker.OrderPaid(handle.id)

	if e.rng.Float64() < replayWebhookShare {
		// byte-for-byte resend: the same event id and payload must be
		// recognised as the duplicate it is
		code, _, err := e.client.Webhook(ctx, signature, payload, false)
		if err == nil && code != http.StatusOK {
			e.tracker.UnexpectedStatus("unexpected_status",
				fmt.Sprintf("replayed webhook for order %s answered %d, want 200",
					handle.id, code))
		}
	}
	return true
}

// orderItem is one create line, price as a JSON number.
type orderItem struct {
	Name  string      `json:"name"`
	Qty   int         `json:"qty"`
	Price json.Number `json:"price"`
}

// buildItems draws a small order: one to three lines, prices far
// below the item cap, so the total always parses.
func (e *engine) buildItems() []orderItem {
	count := 1 + e.rng.Intn(3)
	items := make([]orderItem, 0, count)
	for i := range count {
		cents := int64(1000 + e.rng.Intn(49000))
		items = append(items, orderItem{
			Name:  fmt.Sprintf("sim dish %d", i+1),
			Qty:   1 + e.rng.Intn(3),
			Price: json.Number(fmt.Sprintf("%d.%02d", cents/100, cents%100)),
		})
	}
	return items
}
