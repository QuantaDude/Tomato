package support

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"

	"github.com/quantadude/tomato/internal/orders"
)

// Tool names the model may call (section 10). None of them accepts a
// customer id: the caller's JWT binds every read, so a model argument
// can never redirect the query at another customer's orders.
const (
	toolListMyOrders     = "list_my_orders"
	toolGetOrder         = "get_order"
	toolGetOrderTimeline = "get_order_timeline"
	toolGetETA           = "get_eta"
	toolClassifyDelay    = "classify_delay"
)

// toolDeclarations are the tool schemas handed to the model each round.
// Only order_id is ever a parameter, and it selects one of this
// customer's orders.
func toolDeclarations() []interactions.Tool {
	orderArg := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"order_id": map[string]any{
					"type":        "string",
					"description": "the order to read, an order_id from list_my_orders or the question",
				},
			},
			"required": []string{"order_id"},
		}
	}
	return []interactions.Tool{
		interactions.NewTool(interactions.Function{
			Name:        genai.Ptr(toolListMyOrders),
			Description: genai.Ptr("List the customer's most recent orders with current status, payment status, total and promised delivery time."),
		}),
		interactions.NewTool(interactions.Function{
			Name:        genai.Ptr(toolGetOrder),
			Description: genai.Ptr("Read one of the customer's orders: status, payment status, items, total, timestamps and the assigned rider."),
			Parameters:  orderArg(),
		}),
		interactions.NewTool(interactions.Function{
			Name:        genai.Ptr(toolGetOrderTimeline),
			Description: genai.Ptr("Read the order's event timeline: creation and every status change with its time."),
			Parameters:  orderArg(),
		}),
		interactions.NewTool(interactions.Function{
			Name:        genai.Ptr(toolGetETA),
			Description: genai.Ptr("Read the order's current estimated delivery time, exactly what live tracking reports: an RFC3339 timestamp and minutes remaining; null when the order can no longer be delivered."),
			Parameters:  orderArg(),
		}),
		interactions.NewTool(interactions.Function{
			Name:        genai.Ptr(toolClassifyDelay),
			Description: genai.Ptr("Read the deterministic delay classification for the order: whether it is late against its promised time, by how much, and the server's reason code. The reason is decided by rules, never by the model."),
			Parameters:  orderArg(),
		}),
	}
}

// toolCall is one function call the model made, as the loop extracted it.
type toolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// toolResult is what one tool returns to the model: a JSON-able value,
// or an error the model sees as a failed call.
type toolResult struct {
	Value any
	Err   string
}

// runTools executes one round of function calls for the customer. Every
// loader re-checks the customer binding, so model arguments cannot
// widen the read.
func (s *Service) runTools(ctx context.Context, customerID uuid.UUID, calls []toolCall) []interactions.Step {
	steps := make([]interactions.Step, 0, len(calls))
	for _, call := range calls {
		res := s.runTool(ctx, customerID, call)
		step := interactions.FunctionResultStep{
			CallID: call.ID,
			Name:   genai.Ptr(call.Name),
		}
		if res.Err != "" {
			step.IsError = genai.Ptr(true)
			step.Result = interactions.NewFunctionResultStepResultUnion(res.Err)
		} else {
			step.Result = interactions.NewFunctionResultStepResultUnion(
				renderToolJSON(res.Value))
		}
		steps = append(steps, interactions.NewStep(step))
	}
	return steps
}

// toolName strips the default_api: namespace some Gemini models put
// on function call names; the echoed steps keep the model's own form
// and results correlate by call_id, so only dispatch normalizes.
func toolName(name string) string {
	return strings.TrimPrefix(name, "default_api:")
}

// runTool dispatches one call. Unknown tools answer an error the model
// can see, so the conversation stays useful instead of wedged.
func (s *Service) runTool(ctx context.Context, customerID uuid.UUID, call toolCall) toolResult {
	name := toolName(call.Name)
	switch name {
	case toolListMyOrders:
		return s.toolListMyOrders(ctx, customerID)
	case toolGetOrder, toolGetOrderTimeline, toolGetETA, toolClassifyDelay:
		orderID, ok := callOrderID(call)
		if !ok {
			return toolResult{Err: fmt.Sprintf("%s needs an order_id argument", name)}
		}
		order, err := s.loadCustomerOrder(ctx, customerID, orderID)
		if err != nil {
			return toolResult{Err: toolErrorText(err)}
		}
		switch name {
		case toolGetOrder:
			return toolResult{Value: s.modelOrder(order)}
		case toolGetOrderTimeline:
			events, err := s.timeline(ctx, order.ID)
			if err != nil {
				return toolResult{Err: toolErrorText(err)}
			}
			return toolResult{Value: map[string]any{
				"order_id": order.ID.String(), "events": events,
			}}
		case toolGetETA:
			return toolResult{Value: s.toolETA(ctx, order)}
		default:
			report := s.classifier.classifyDelay(ctx, order)
			return toolResult{Value: s.delayView(order, report)}
		}
	default:
		return toolResult{Err: fmt.Sprintf("unknown tool %q", call.Name)}
	}
}

// toolListMyOrders returns the customer's latest orders, bounded so the
// model's context cannot be flooded.
func (s *Service) toolListMyOrders(ctx context.Context, customerID uuid.UUID) toolResult {
	rows, err := s.db.Query(ctx, `
                SELECT id, status, payment_status, total, created_at, promised_at
                  FROM orders WHERE customer_id = $1
                 ORDER BY created_at DESC, id DESC LIMIT 10`, customerID)
	if err != nil {
		return toolResult{Err: toolErrorText(err)}
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (map[string]any, error) {
		var (
			id       uuid.UUID
			status   orders.Status
			payment  orders.PaymentStatus
			total    orders.MoneyJSON
			created  time.Time
			promised time.Time
		)
		err := row.Scan(&id, &status, &payment, &total, &created, &promised)
		return map[string]any{
			"order_id":       id.String(),
			"status":         string(status),
			"payment_status": string(payment),
			"total":          string(total),
			"created_at":     created.In(s.loc),
			"promised_at":    promised.In(s.loc),
		}, err
	})
	if err != nil {
		return toolResult{Err: toolErrorText(err)}
	}
	return toolResult{Value: map[string]any{"orders": list, "count": len(list)}}
}

// modelOrder copies the order with every timestamp in the display
// zone, so the model reads the same clock the sentences quote
// (DECISIONS 75).
func (s *Service) modelOrder(order orders.Order) orders.Order {
	order.PromisedAt = order.PromisedAt.In(s.loc)
	order.CreatedAt = order.CreatedAt.In(s.loc)
	order.UpdatedAt = order.UpdatedAt.In(s.loc)
	if order.ReadyAt != nil {
		ready := order.ReadyAt.In(s.loc)
		order.ReadyAt = &ready
	}
	return order
}

// loadCustomerOrder loads one order and re-checks ownership: the only
// ids accepted are the customer's own.
func (s *Service) loadCustomerOrder(ctx context.Context, customerID, orderID uuid.UUID) (orders.Order, error) {
	order, err := s.orders.Get(ctx, orderID)
	if err != nil {
		return orders.Order{}, err
	}
	if order.CustomerID != customerID {
		return orders.Order{}, orders.ErrForbidden
	}
	return order, nil
}

// toolETA is the get_eta tool's answer: the same calculation the
// tracking stream reports (DECISIONS 64).
func (s *Service) toolETA(ctx context.Context, order orders.Order) map[string]any {
	view := map[string]any{"order_id": order.ID.String()}
	if s.eta == nil {
		view["eta"] = nil
		return view
	}
	at, ok := s.eta(ctx, order)
	if !ok {
		view["eta"] = nil
		return view
	}
	minutes := int(at.Sub(s.now()).Minutes() + 0.5)
	if minutes < 0 {
		minutes = 0
	}
	view["eta"] = at.In(s.loc)
	view["eta_minutes"] = minutes
	return view
}

// delayView is the classify_delay tool's answer.
func (s *Service) delayView(order orders.Order, report DelayReport) map[string]any {
	minutes := int(report.Lateness.Minutes())
	if report.Lateness > 0 && minutes < 1 {
		minutes = 1
	}
	return map[string]any{
		"order_id":     order.ID.String(),
		"reason":       string(report.Reason),
		"late":         report.Late,
		"minutes_late": minutes,
		"promised_at":  order.PromisedAt.In(s.loc),
		"status":       string(order.Status),
	}
}

// timelineEvent is one row of the get_order_timeline answer.
type timelineEvent struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
	From string    `json:"from,omitempty"`
	To   string    `json:"to,omitempty"`
}

// timeline reads the order's audit trail, oldest first, bounded so the
// model's context stays small.
func (s *Service) timeline(ctx context.Context, orderID uuid.UUID) ([]timelineEvent, error) {
	rows, err := s.db.Query(ctx, `
                SELECT event_type, payload->>'from', payload->>'to', created_at
                  FROM order_events WHERE order_id = $1
                 ORDER BY created_at ASC, id ASC LIMIT 20`, orderID)
	if err != nil {
		return nil, fmt.Errorf("query order timeline: %w", err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (timelineEvent, error) {
		var e timelineEvent
		return e, row.Scan(&e.Type, &e.From, &e.To, &e.At)
	})
	if err != nil {
		return nil, fmt.Errorf("collect order timeline: %w", err)
	}
	for i := range events {
		events[i].At = events[i].At.In(s.loc)
	}
	return events, nil
}

// callOrderID pulls the order_id argument the model sent, if any.
func callOrderID(call toolCall) (uuid.UUID, bool) {
	raw, ok := call.Args["order_id"].(string)
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// toolErrorText renders a tool failure for the model without leaking
// SQL or internals: not-found and forbidden are distinguishable (they
// guide the model toward list_my_orders), the rest are generic.
func toolErrorText(err error) string {
	switch {
	case errors.Is(err, orders.ErrNotFound):
		return "order not found"
	case errors.Is(err, orders.ErrForbidden):
		return "this order does not belong to the customer asking"
	default:
		return "the tool call failed"
	}
}

// renderToolJSON marshals a tool value deterministically.
func renderToolJSON(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		return `"the tool result could not be rendered"`
	}
	return string(body)
}
