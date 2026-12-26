package sim

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Sweep defaults: the final re-read runs concurrently so hundreds of
// orders fit inside the window, and the goroutine check settles first.
const (
	defaultSweepWindow    = 60 * time.Second
	defaultSettleDelay    = 1500 * time.Millisecond
	sweepWorkers          = 16
	defaultGoroutineSlack = 5
)

// finalChecks sweeps every order over the API, runs the database
// checks, and renders the report. The answer is the exit code.
func (e *engine) finalChecks() int {
	created, paid, assigned, delivered, stuck, latencies := e.tracker.Finalize(e.cfg.Orders)

	sweepCtx, sweepCancel := context.WithTimeout(context.Background(), e.sweepWindow)
	e.sweepOrders(sweepCtx)
	sweepCancel()

	summary := e.dbChecks()

	requests, transportFailures, byStatus, failureDetails := e.client.StatsSnapshot()
	for status, split := range byStatus {
		if status >= 500 {
			e.tracker.UnexpectedStatus("server_error",
				fmt.Sprintf("%d responses answered %d", split.expected+split.unexpected, status))
		}
	}
	if transportFailures > 0 {
		e.tracker.UnexpectedStatus("transport_failure",
			transportFailureDetail(transportFailures, failureDetails))
	}

	// idle transport conns hold goroutines until they are closed: drop
	// them so the count says leaks, not connection pooling
	e.client.CloseIdleConnections()
	time.Sleep(e.settleDelay)
	after := runtime.NumGoroutine()
	if after > e.goroutinesBefore+e.goroutineSlack {
		e.tracker.UnexpectedStatus("goroutine_leak",
			fmt.Sprintf("goroutines grew from %d to %d", e.goroutinesBefore, after))
	}

	violations := e.tracker.Violations()
	offersAccepted, offersIgnored, offersLate410, offersExpired := e.tracker.OfferCounts()
	followed, followedClosed := e.followerCounts()

	fmt.Fprintf(e.out, "orders: created %d, paid %d, assigned %d, delivered %d, stuck %d\n",
		created, paid, assigned, delivered, stuck)
	fmt.Fprintf(e.out, "offers: accepted %d, ignored %d, late→410 %d, expired %d\n",
		offersAccepted, offersIgnored, offersLate410, offersExpired)
	fmt.Fprintf(e.out, "batched: %d orders accepted while already carrying one\n", e.tracker.Batched())
	fmt.Fprintf(e.out, "ready→assigned: p50 %s, p95 %s, max %s\n",
		Percentile(latencies, 0.50), Percentile(latencies, 0.95), maxOf(latencies))
	elapsed := time.Since(e.startedAt)
	fmt.Fprintf(e.out, "requests: %d in %s (%.1f/s), transport failures %d\n",
		requests, elapsed.Truncate(time.Second), requestRate(requests, elapsed), transportFailures)
	fmt.Fprintf(e.out, "non-2xx: %s\n", non2xxLine(byStatus))
	fmt.Fprintf(e.out, "sse: followed %d, closed on DELIVERED %d\n", followed, followedClosed)
	fmt.Fprintf(e.out, "db checks: %s\n", summary)
	fmt.Fprintf(e.out, "goroutines: start %d, end %d\n", e.goroutinesBefore, after)

	if len(violations) > 0 {
		fmt.Fprintf(e.out, "violations: %d\n", len(violations))
		for _, violation := range violations {
			fmt.Fprintf(e.out, "  - %s\n", violation)
		}
		fmt.Fprintln(e.out, "FAIL")
		return 1
	}
	fmt.Fprintln(e.out, "PASS")
	return 0
}

// transportFailureDetail names the unanswered requests — method, path
// and error — so a hung endpoint is identifiable from the report alone.
func transportFailureDetail(count int64, details []string) string {
	noun := "requests"
	if count == 1 {
		noun = "request"
	}
	line := fmt.Sprintf("%d %s never got a response", count, noun)
	if len(details) > 0 {
		line += ": " + strings.Join(details, "; ")
	}
	return line
}

// sweepOrders re-reads every order as its customer, concurrently, and
// checks the rider that got the 200 accept is the rider the order
// shows. An order the sweep never checked is itself a violation.
func (e *engine) sweepOrders(ctx context.Context) {
	e.ordersMu.Lock()
	handles := make([]*orderHandle, 0, len(e.orders))
	for _, handle := range e.orders {
		handles = append(handles, handle)
	}
	e.ordersMu.Unlock()
	sort.Slice(handles, func(i, j int) bool { return handles[i].index < handles[j].index })

	jobs := make(chan *orderHandle)
	var wg sync.WaitGroup
	for range sweepWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for handle := range jobs {
				e.sweepOne(ctx, handle)
			}
		}()
	}
	for _, handle := range handles {
		select {
		case jobs <- handle:
		case <-ctx.Done():
			// the window closed early: the loop below flags every
			// order the sweep never reached
			// (fall through to close and wait)
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	for _, handle := range handles {
		if !handle.sweepDone.Load() {
			e.tracker.UnexpectedStatus("sweep_missed",
				fmt.Sprintf("final sweep never checked order %s", handle.id))
		}
	}
}

// sweepOne re-reads one order and validates the shown rider. Marking
// sweepDone happens whether or not the read worked, so only the orders
// the sweep never reached count as missed.
func (e *engine) sweepOne(ctx context.Context, handle *orderHandle) {
	defer handle.sweepDone.Store(true)
	order, code, err := e.client.GetOrder(ctx, handle.customerToken, handle.id)
	if err != nil || code != 200 {
		detail := fmt.Sprintf("final read of order %s failed: %v", handle.id, err)
		if err == nil || code != 0 {
			detail = fmt.Sprintf("final read of order %s answered %d, want 200", handle.id, code)
		}
		e.tracker.UnexpectedStatus("sweep_failed", detail)
		return
	}
	if order.AssignedRider == nil {
		return
	}
	acceptedRider, ok := e.tracker.AcceptingRider(handle.id)
	if !ok {
		e.tracker.UnexpectedStatus("untracked_assignment",
			fmt.Sprintf("order %s shows rider %s but no accept answered 200",
				handle.id, *order.AssignedRider))
		return
	}
	if *order.AssignedRider != acceptedRider {
		e.tracker.UnexpectedStatus("rider_mismatch",
			fmt.Sprintf("order %s shows rider %s but rider %s got the 200 accept",
				handle.id, *order.AssignedRider, acceptedRider))
	}
}

// followerCounts answers how many orders were followed on the stream
// and how many streams closed on a terminal status.
func (e *engine) followerCounts() (followed, closed int) {
	e.ordersMu.Lock()
	defer e.ordersMu.Unlock()
	for _, handle := range e.orders {
		if handle.index < e.cfg.SSE {
			followed++
		}
		if handle.terminalSeen.Load() {
			closed++
		}
	}
	return followed, closed
}

// non2xxLine renders the non-2xx tally, expected against unexpected.
func non2xxLine(byStatus map[int]statusSplit) string {
	if len(byStatus) == 0 {
		return "none"
	}
	codes := make([]int, 0, len(byStatus))
	for code := range byStatus {
		codes = append(codes, code)
	}
	sort.Ints(codes)
	line := ""
	for _, code := range codes {
		split := byStatus[code]
		if split.expected == 0 && split.unexpected == 0 {
			continue
		}
		if line != "" {
			line += ", "
		}
		line += fmt.Sprintf("%d x%d (expected %d, unexpected %d)",
			code, split.expected+split.unexpected, split.expected, split.unexpected)
	}
	if line == "" {
		return "none"
	}
	return line
}

func maxOf(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	return values[len(values)-1]
}

func requestRate(requests int64, elapsed time.Duration) float64 {
	if requests == 0 || elapsed == 0 {
		return 0
	}
	return float64(requests) / elapsed.Seconds()
}
