package support

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/orders"
)

// The template is the deterministic half of M7: real status, ETA and
// delay reason in plain sentences, one phrasing per status, different
// for the two intents.

var testNow = time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

func testOrder(mutators ...func(*orders.Order)) *orders.Order {
	order := &orders.Order{
		ID:            uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		CustomerID:    uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		RestaurantID:  uuid.MustParse("33333333-3333-3333-3333-333333333333"),
		Status:        orders.StatusPlaced,
		PaymentStatus: orders.PaymentSucceeded,
		Items:         []orders.Item{{Name: "Biryani", Qty: 1, Price: json.Number("250.00")}},
		Total:         orders.MoneyJSON("250.00"),
		PromisedAt:    testNow.Add(20 * time.Minute),
		CreatedAt:     testNow.Add(-5 * time.Minute),
		UpdatedAt:     testNow.Add(-5 * time.Minute),
	}
	for _, m := range mutators {
		m(order)
	}
	return order
}

func testETA() *time.Time {
	at := testNow.Add(12 * time.Minute)
	return &at
}

func TestTemplateNoOrder(t *testing.T) {
	t.Parallel()
	got := templateAnswer("where is my order?", answerView{})
	if !strings.Contains(got, "no order") {
		t.Fatalf("no-order answer = %q, want it to say there is no order", got)
	}
}

func TestTemplateWhereIsMyOrderPerStatus(t *testing.T) {
	t.Parallel()
	rider := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	cases := []struct {
		name   string
		mutate func(*orders.Order)
		wants  []string
		banned []string
	}{
		{
			name:   "placed unpaid",
			mutate: func(o *orders.Order) { o.PaymentStatus = orders.PaymentPending },
			wants:  []string{"placed", "payment"},
		},
		{
			name:   "placed paid",
			mutate: func(o *orders.Order) {},
			wants:  []string{"placed and paid", "waiting for the restaurant"},
		},
		{
			name:   "accepted",
			mutate: func(o *orders.Order) { o.Status = orders.StatusAccepted },
			wants:  []string{"accepted", "preparing"},
		},
		{
			name: "ready without rider",
			mutate: func(o *orders.Order) {
				o.Status = orders.StatusReady
				o.AssignedRiderID = nil
			},
			wants: []string{"ready", "waiting for a rider"},
		},
		{
			name: "ready with rider",
			mutate: func(o *orders.Order) {
				o.Status = orders.StatusReady
				o.AssignedRiderID = &rider
			},
			wants: []string{"ready", "rider is assigned"},
		},
		{
			name: "picked up",
			mutate: func(o *orders.Order) {
				o.Status = orders.StatusPickedUp
				o.AssignedRiderID = &rider
			},
			wants: []string{"picked up", "on the way to you"},
		},
		{
			name:   "delivered",
			mutate: func(o *orders.Order) { o.Status = orders.StatusDelivered },
			wants:  []string{"delivered"},
			banned: []string{"Estimated delivery"},
		},
		{
			name: "cancelled with refund due",
			mutate: func(o *orders.Order) {
				o.Status = orders.StatusCancelled
				o.PaymentStatus = orders.PaymentRefundReq
			},
			wants: []string{"cancelled", "refund"},
		},
	}
	for _, tc := range cases {
		order := testOrder(tc.mutate)
		got := whereTemplate(*order, testETA(), nil)
		for _, want := range tc.wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: answer %q misses %q", tc.name, got, want)
			}
		}
		for _, ban := range tc.banned {
			if strings.Contains(got, ban) {
				t.Errorf("%s: answer %q should not contain %q", tc.name, got, ban)
			}
		}
		if !strings.HasSuffix(got, ".") && !strings.HasSuffix(got, "!") {
			t.Errorf("%s: answer %q should end as a sentence", tc.name, got)
		}
	}
}

func TestTemplateWhereMentionsETA(t *testing.T) {
	t.Parallel()
	order := testOrder(func(o *orders.Order) { o.Status = orders.StatusPickedUp })
	got := whereTemplate(*order, testETA(), nil)
	if !strings.Contains(got, "Estimated delivery: 18:12") {
		t.Fatalf("answer %q misses the 18:12 ETA clock time", got)
	}
	orderNoETA := testOrder(func(o *orders.Order) { o.Status = orders.StatusPickedUp })
	got = whereTemplate(*orderNoETA, nil, nil)
	if !strings.Contains(got, "isn't available") {
		t.Fatalf("answer %q should say no estimate is available", got)
	}
}

func TestTemplateWhyLateVariants(t *testing.T) {
	t.Parallel()
	onTime := DelayReport{Reason: ReasonNotLate, Promised: testNow.Add(20 * time.Minute)}
	got := lateTemplate(*testOrder(), answerView{Report: onTime, ETA: testETA(), Now: testNow})
	if !strings.Contains(got, "isn't late") {
		t.Fatalf("on-time answer = %q, want it to say the order isn't late", got)
	}

	// on time now, but the estimate already sits past the promise
	got = lateTemplate(*testOrder(), answerView{
		Report: onTime, ETA: ptrTime(testNow.Add(45 * time.Minute)), Now: testNow,
	})
	if !strings.Contains(got, "past the promise") {
		t.Fatalf("estimate-late answer = %q, want the past-the-promise note", got)
	}

	late := DelayReport{
		Reason: ReasonNoRiderAvailable, Late: true,
		Lateness: 14 * time.Minute, Promised: testNow.Add(-14 * time.Minute),
		ClassifiedAt: testNow,
	}
	order := testOrder(func(o *orders.Order) { o.Status = orders.StatusReady })
	got = lateTemplate(*order, answerView{Report: late, ETA: testETA(), Now: testNow})
	for _, want := range []string{"14 minutes", "18:12", "NO_RIDER_AVAILABLE", "no rider has taken"} {
		if !strings.Contains(got, want) {
			t.Errorf("late answer %q misses %q", got, want)
		}
	}

	deliveredLate := testOrder(func(o *orders.Order) {
		o.Status = orders.StatusDelivered
		// delivered 5 minutes past the 20-minute promise
		o.UpdatedAt = testNow.Add(25 * time.Minute)
	})
	got = lateTemplate(*deliveredLate, answerView{Report: DelayReport{Reason: ReasonNotLate}, Now: testNow})
	if !strings.Contains(got, "later than the promised time") {
		t.Fatalf("delivered-late answer = %q, want the late acknowledgement", got)
	}
}

func TestTemplateIntentRouting(t *testing.T) {
	t.Parallel()
	report := DelayReport{Reason: ReasonNotLate, Promised: testNow.Add(20 * time.Minute)}
	view := answerView{Order: testOrder(), Report: report, ETA: testETA(), Now: testNow}
	for _, question := range []string{
		"Why is my order late?",
		"what's taking so long?",
		"it's delayed isn't it",
		"any delay on my food?",
	} {
		got := templateAnswer(question, view)
		if !strings.Contains(got, "promised") {
			t.Errorf("late-intent %q: answer %q should be lateness-led", question, got)
		}
	}
	for _, question := range []string{
		"where is my order?",
		"what's the status of my food?",
	} {
		got := templateAnswer(question, view)
		if strings.Contains(got, "promised delivery time") {
			t.Errorf("where-intent %q: answer %q should be status-led", question, got)
		}
	}
}

// Times in the sentences follow the display zone (DECISIONS 75): the
// same instant renders 18:45 in Kolkata and 13:15 with no zone set.
func TestTemplateTimesInDisplayZone(t *testing.T) {
	t.Parallel()
	kolkata := time.FixedZone("IST", 5*3600+30*60)
	order := testOrder(func(o *orders.Order) {
		o.Status = orders.StatusReady
		o.PromisedAt = time.Date(2026, 12, 25, 13, 15, 0, 0, time.UTC)
	})
	report := DelayReport{Reason: ReasonNoRiderAvailable, Late: true,
		Lateness: 30 * time.Minute, Promised: order.PromisedAt, ClassifiedAt: testNow}
	got := lateTemplate(*order, answerView{Report: report, Now: testNow, Loc: kolkata})
	if !strings.Contains(got, "18:45") {
		t.Fatalf("late answer %q should quote the 18:45 display-zone clock", got)
	}
	got = lateTemplate(*order, answerView{Report: report, Now: testNow})
	if !strings.Contains(got, "13:15") {
		t.Fatalf("answer %q should quote the 13:15 UTC clock with no zone set", got)
	}
}

func ptrTime(at time.Time) *time.Time { return &at }
