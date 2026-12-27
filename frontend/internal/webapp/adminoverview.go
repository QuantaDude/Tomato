package webapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/riders"
)

// The stream's two rhythms: the counters tick the whole console paints
// from, and the SSE heartbeat that keeps proxies from buffering it away.
const (
	adminCountersEvery = 5 * time.Second
	adminStripLimit    = 8
	adminStreamMax     = 32
)

// adminStreamSlots caps the open admin streams: thirty-two consoles can
// watch live before the next is asked to come back later.
var adminStreamSlots = make(chan struct{}, adminStreamMax)

// adminTick is the five-second counters frame the live pages repaint
// from: the KPIs, the surge measurement and the bounded late list.
type adminTick struct {
	Ts       int64           `json:"ts"`
	Counters adminCounters   `json:"counters"`
	Surge    adminSurge      `json:"surge"`
	Late     []adminLateStub `json:"late"`
}

// adminTickNow reads one tick's numbers; surge is best-effort inside it
// so a dispatch service that never booted still ticks.
func (s *Server) adminTickNow(ctx context.Context) (adminTick, error) {
	var tick adminTick
	tick.Ts = time.Now().Unix()
	counters, err := s.adminCountersNow(ctx)
	if err != nil {
		return tick, err
	}
	tick.Counters = counters
	tick.Surge = s.surgeStateNow(ctx)
	tick.Late, err = s.lateStubs(ctx, adminStripLimit)
	return tick, err
}

// adminSnapshotNow gathers the console's opening frame from the shared
// helpers; a failing fleet read degrades to an empty rider list rather
// than taking the whole console down with it.
func (s *Server) adminSnapshotNow(ctx context.Context) (adminSnapshot, error) {
	var snap adminSnapshot
	counters, err := s.adminCountersNow(ctx)
	if err != nil {
		return snap, err
	}
	snap.Ts = time.Now().Unix()
	snap.Zone = s.zone().String()
	snap.Counters = counters
	snap.Surge = s.surgeStateNow(ctx)
	if snap.Late, err = s.lateStubs(ctx, adminStripLimit); err != nil {
		return snap, err
	}
	ridersNow, err := s.fleetPositions(ctx)
	if err != nil {
		s.log.Error("load fleet positions for snapshot", "error", err)
		ridersNow = nil
	}
	snap.Riders = ridersNow
	if snap.Restaurants, err = s.restaurantsForMap(ctx); err != nil {
		return snap, err
	}
	snap.Drops, err = s.activeDrops(ctx)
	return snap, err
}

// ovKPI is one KPI card: the live id keys, the first-paint number and
// whether that number runs red.
type ovKPI struct {
	Key   string
	Label string
	Value int
	Red   bool
}

// ovKPICards builds the band in the page's fixed order: active, late,
// ready waiting, riders online, riders busy, delivered.
func ovKPICards(c adminCounters) []ovKPI {
	return []ovKPI{
		{Key: "active", Label: "Active orders", Value: c.Active},
		{Key: "late", Label: "Late orders", Value: c.Late, Red: c.Late > 0},
		{Key: "ready", Label: "Ready waiting", Value: c.ReadyWaiting},
		{Key: "online", Label: "Riders online", Value: c.RidersOnline},
		{Key: "busy", Label: "Riders busy", Value: c.RidersBusy},
		{Key: "delivered", Label: "Delivered (24 h)", Value: c.Delivered24h},
	}
}

// ovLateRow is one alert-strip row: the short id labels the link and the
// minutes run right-aligned and tabular.
type ovLateRow struct {
	ID      string
	IDShort string
	Minutes int
}

// ovWaitingRow is one READY order nobody has picked up yet; the pulse
// panel shows the oldest first, the queue's true front.
type ovWaitingRow struct {
	ID         string
	IDShort    string
	Restaurant string
	ReadyWhen  string
}

// adminOverviewData feeds the overview page: the server-rendered KPI
// cards, the late strip, the waiting queue and the bridge the live
// layer starts from.
type adminOverviewData struct {
	Common
	KPIs       []ovKPI
	Bridge     adminSnapshot
	AlertWords string
	Late       []ovLateRow
	Waiting    []ovWaitingRow
	AsOf       string
}

// adminOverview renders the console's first page fully server-side: the
// six KPI numbers, the late strip and the dispatch pulse all paint from
// the same reads that fill the bridge.
func (s *Server) adminOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.adminSnapshotNow(ctx)
	if err != nil {
		s.log.Error("build the overview snapshot", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the operations overview. Please try again.")
		return
	}
	waiting, err := s.ovWaitingList(ctx)
	if err != nil {
		s.log.Error("load the waiting queue", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the operations overview. Please try again.")
		return
	}
	s.renderPage(w, "admin-home.gohtml", http.StatusOK, adminOverviewData{
		Common:     s.adminCommon(r, "Operations", "overview"),
		KPIs:       ovKPICards(snap.Counters),
		Bridge:     snap,
		AlertWords: ovAlertWords(snap.Counters.Late),
		Late:       ovLateRows(snap.Late),
		Waiting:    waiting,
		AsOf:       time.Unix(snap.Ts, 0).In(s.zone()).Format("15:04"),
	})
}

// adminStream feeds every admin live page: the opening snapshot, rider
// pings off the pubsub pattern, the five-second counters ticks and the
// heartbeat, ending silently the moment the browser goes away.
func (s *Server) adminStream(w http.ResponseWriter, r *http.Request) {
	select {
	case adminStreamSlots <- struct{}{}:
		defer func() { <-adminStreamSlots }()
	default:
		s.renderError(w, r, http.StatusServiceUnavailable,
			"The live console is busy right now. Please try again in a moment.")
		return
	}
	ctx := r.Context()
	snap, err := s.adminSnapshotNow(ctx)
	if err != nil {
		s.log.Error("build the console snapshot", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"The live console is unavailable right now. Please try again.")
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		s.renderError(w, r, http.StatusInternalServerError, "Streaming is unavailable right now.")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if writeAdminFrame(w, flusher, "snapshot", snap) {
		return
	}

	// nil Redis degrades the stream to counters plus heartbeats: the
	// nil channel simply never fires in the select below.
	var riderEvents <-chan *goredis.Message
	if s.redis != nil {
		sub := s.redis.PSubscribe(ctx, riders.ChannelPrefix+"*")
		defer sub.Close()
		riderEvents = sub.Channel()
	}

	ticker := time.NewTicker(adminCountersEvery)
	defer ticker.Stop()
	beat := time.NewTicker(streamHeartbeat)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.sseShutdown:
			return
		case <-beat.C:
			if writeAdminHeartbeat(w, flusher) {
				return
			}
		case <-ticker.C:
			tick, err := s.adminTickNow(ctx)
			if err != nil {
				// a failing read does not end the stream: the connection
				// stays honest through the heartbeat and may recover
				if ctx.Err() == nil {
					s.log.Error("read the console counters", "error", err)
				}
				if writeAdminHeartbeat(w, flusher) {
					return
				}
				continue
			}
			if writeAdminFrame(w, flusher, "counters", tick) {
				return
			}
		case msg := <-riderEvents:
			if writeAdminRider(w, flusher, msg) {
				return
			}
		}
	}
}

// writeAdminFrame writes one named SSE event and reports whether the
// stream must end: a failed write means the browser is gone.
func writeAdminFrame(w io.Writer, flusher http.Flusher, name string, payload any) bool {
	data, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return true
	}
	flusher.Flush()
	return false
}

// writeAdminRider forwards one rider ping with its id folded in from
// the channel name; a ping that does not parse is skipped, never fatal.
func writeAdminRider(w io.Writer, flusher http.Flusher, msg *goredis.Message) bool {
	var pos adminRiderPos
	if err := json.Unmarshal([]byte(msg.Payload), &pos); err != nil {
		return false
	}
	pos.ID = strings.TrimPrefix(msg.Channel, riders.ChannelPrefix)
	return writeAdminFrame(w, flusher, "rider", pos)
}

// writeAdminHeartbeat writes the SSE comment that keeps intermediaries
// from buffering the stream away.
func writeAdminHeartbeat(w io.Writer, flusher http.Flusher) bool {
	if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
		return true
	}
	flusher.Flush()
	return false
}

// ovWaitingList reads the dispatch pulse: READY and unassigned orders,
// the oldest ready first, bounded to the ten that matter.
func (s *Server) ovWaitingList(ctx context.Context) ([]ovWaitingRow, error) {
	rows, err := s.db.Query(ctx, `
                SELECT o.id::text, r.name, o.ready_at
                  FROM orders o
                  JOIN restaurants r ON r.id = o.restaurant_id
                 WHERE o.status = 'READY' AND o.assigned_rider_id IS NULL
                   AND o.ready_at IS NOT NULL
                 ORDER BY o.ready_at
                 LIMIT 10`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ovWaitingRow
	for rows.Next() {
		var row ovWaitingRow
		var ready time.Time
		if err := rows.Scan(&row.ID, &row.Restaurant, &ready); err != nil {
			return nil, err
		}
		row.IDShort = ovShortID(row.ID)
		row.ReadyWhen = formatWhen(ready, s.zone())
		out = append(out, row)
	}
	return out, rows.Err()
}

// ovAlertWords phrases the strip's headline so the count's grammar is
// settled server-side; the live layer re-runs the same words.
func ovAlertWords(late int) string {
	switch late {
	case 0:
		return "No orders are late"
	case 1:
		return "1 order is running late"
	default:
		return strconv.Itoa(late) + " orders are running late"
	}
}

// ovLateRows shapes the snapshot's late stubs for the strip's rows.
func ovLateRows(stubs []adminLateStub) []ovLateRow {
	if len(stubs) == 0 {
		return nil
	}
	rows := make([]ovLateRow, 0, len(stubs))
	for _, stub := range stubs {
		rows = append(rows, ovLateRow{
			ID:      stub.ID,
			IDShort: ovShortID(stub.ID),
			Minutes: stub.Minutes,
		})
	}
	return rows
}

// ovShortID labels an order link with its first eight hex digits.
func ovShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
