package sim

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// sseEventNames is the closed set the stream may send (section 8).
var sseEventNames = map[string]bool{
	"snapshot": true, "status": true, "assigned": true, "location": true,
}

// statusRanks mirrors orders.StatusRank for the event order checks.
func statusRank(status string) int {
	switch status {
	case "PLACED":
		return 1
	case "ACCEPTED":
		return 2
	case "READY":
		return 3
	case "PICKED_UP":
		return 4
	case "DELIVERED", "CANCELLED":
		return 5
	}
	return 0
}

// streamCore is the envelope every SSE event carries.
type streamCore struct {
	Status string `json:"status"`
}

// followStream reads one order's track stream and checks the section 8
// contract: snapshot first, statuses never regress, the stream closes
// on DELIVERED.
func (e *engine) followStream(ctx context.Context, handle *orderHandle) {
	defer e.followWG.Done()
	response, err := e.client.Track(ctx, handle.customerToken, handle.id)
	if err != nil {
		if ctx.Err() == nil {
			e.tracker.UnexpectedStatus("sse_failed",
				fmt.Sprintf("order %s: opening the track stream failed: %v", handle.id, err))
		}
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		e.tracker.UnexpectedStatus("unexpected_status",
			fmt.Sprintf("track stream for order %s answered %d, want 200",
				handle.id, response.StatusCode))
		return
	}

	first := true
	terminal := false
	lastRank := 0
	var event string
	var data []byte
	dispatch := func() {
		if event == "" && data == nil {
			return
		}
		var core streamCore
		if err := json.Unmarshal(data, &core); err != nil {
			e.tracker.UnexpectedStatus("sse_malformed",
				fmt.Sprintf("order %s: event %s data is not JSON: %v", handle.id, event, err))
		} else {
			if first {
				if event != "snapshot" {
					e.tracker.UnexpectedStatus("sse_order",
						fmt.Sprintf("order %s: first event is %s, want snapshot", handle.id, event))
				}
				first = false
			}
			if !sseEventNames[event] {
				e.tracker.UnexpectedStatus("sse_order",
					fmt.Sprintf("order %s: unknown stream event %s", handle.id, event))
			}
			rank := statusRank(core.Status)
			if rank < lastRank {
				e.tracker.UnexpectedStatus("sse_order",
					fmt.Sprintf("order %s: status regressed from rank %d to %s",
						handle.id, lastRank, core.Status))
			}
			if rank > lastRank {
				lastRank = rank
			}
			if (event == "status" || event == "snapshot") &&
				(core.Status == "DELIVERED" || core.Status == "CANCELLED") {
				terminal = true
				handle.terminalSeen = true
			}
		}
		event = ""
		data = nil
	}

	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		line := scanner.Text()
		switch {
		case line == "":
			dispatch()
		case strings.HasPrefix(line, ":"):
			// heartbeat comment; the following blank line dispatches
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:"))...)
		}
	}
	dispatch()
	readErr := scanner.Err()
	switch {
	case readErr != nil && ctx.Err() == nil:
		e.tracker.UnexpectedStatus("sse_failed",
			fmt.Sprintf("order %s: track stream read failed: %v", handle.id, readErr))
	case readErr == nil && !terminal:
		// a clean EOF without a terminal status means the stream broke
		e.tracker.UnexpectedStatus("sse_ended_early",
			fmt.Sprintf("order %s: track stream closed before DELIVERED", handle.id))
	case terminal && ctx.Err() != nil:
		// delivered, yet the stream only stopped because of the cancel
		e.tracker.UnexpectedStatus("sse_not_closed",
			fmt.Sprintf("order %s: stream stayed open after DELIVERED", handle.id))
	}
}
