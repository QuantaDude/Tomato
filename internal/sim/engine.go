package sim

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Geo constants of the simulated world: riders start inside 2 km of
// the near point, idle drift is metres-level, trips close fast.
const (
	startRadiusM = 2000.0
	walkStepM    = 250.0
	arriveM      = 50.0
	jumpM        = 400.0
	metresPerDeg = 111_320.0
)

// Engine timing defaults; they are fields so tests can shrink the
// slow ones without changing the production defaults.
const (
	defaultFollowGrace  = 10 * time.Second
	defaultPingFloor    = 3 * time.Second
	defaultPingSpread   = 2 * time.Second
	defaultOfferPoll    = 1 * time.Second
	defaultLateDelay    = 35 * time.Second
	defaultForeignEvery = 8 * time.Second
)

// Injected shares: creates doubled, accepts doubled, webhooks
// replayed, signatures broken. The prompt says "some"; one in ten
// keeps the noise cheap.
const defaultInjectionShare = 0.1

type point struct {
	Lat float64
	Lng float64
}

// RNG is a mutex-guarded source: the engine's decisions stay
// reproducible under one seed even though goroutines interleave.
type RNG struct {
	mu sync.Mutex
	r  *rand.Rand
}

func newRNG(seed int64) *RNG { return &RNG{r: rand.New(rand.NewSource(seed))} }

func (g *RNG) Float64() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.r.Float64()
}

func (g *RNG) Intn(n int) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.r.Intn(n)
}

func (g *RNG) int63n(n int64) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.r.Int63n(n)
}

// pingDelay draws the next ping interval.
func (e *engine) pingDelay() time.Duration {
	return time.Duration(e.rng.int63n(int64(e.pingSpread)) + int64(e.pingFloor))
}

// simRider is one moving rider: token, position and the FIFO stage
// queue its trips drive.
type simRider struct {
	id    string
	token string

	mu     sync.Mutex
	pos    point
	stages []stage
}

type stage struct {
	target point
	done   chan struct{}
}

// pushStage appends one movement stage and waits for its arrival.
func (r *simRider) pushStage(ctx context.Context, target point) error {
	st := stage{target: target, done: make(chan struct{})}
	r.mu.Lock()
	r.stages = append(r.stages, st)
	r.mu.Unlock()
	select {
	case <-st.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// position snapshots the rider's current coordinates.
func (r *simRider) position() point {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pos
}

// advance moves one step toward the head stage, or drifts while idle;
// arrival pops and closes the head stage.
func (r *simRider) advance(g *RNG, near point) {
	r.mu.Lock()
	if len(r.stages) > 0 {
		target := r.stages[0].target
		remaining := distanceM(r.pos, target)
		// the last few hundred metres close in one hop so a trip is
		// seconds, not dozens of seconds
		if remaining < arriveM || (remaining < jumpM && g.Float64() < 0.5) {
			r.pos = target
		} else {
			r.pos = stepToward(r.pos, target, 0.75)
		}
		if distanceM(r.pos, target) < arriveM {
			st := r.stages[0]
			r.stages = r.stages[1:]
			close(st.done)
		}
	} else {
		r.pos = drift(r.pos, near, g)
	}
	r.mu.Unlock()
}

func distanceM(a, b point) float64 {
	dLat := (a.Lat - b.Lat) * metresPerDeg
	dLng := (a.Lng - b.Lng) * metresPerDeg
	return math.Hypot(dLat, dLng)
}

// stepToward closes frac of the remaining distance.
func stepToward(from, to point, frac float64) point {
	return point{
		Lat: from.Lat + (to.Lat-from.Lat)*frac,
		Lng: from.Lng + (to.Lng-from.Lng)*frac,
	}
}

// drift keeps an idle rider inside the start disc around near.
func drift(pos, near point, g *RNG) point {
	bearing := g.Float64() * 2 * math.Pi
	steps := walkStepM / metresPerDeg
	next := point{
		Lat: pos.Lat + math.Cos(bearing)*steps,
		Lng: pos.Lng + math.Sin(bearing)*steps,
	}
	if distanceM(next, near) > startRadiusM {
		return stepToward(pos, near, 0.3)
	}
	return next
}

// offerDecision is what a rider does with a freshly seen offer.
type offerDecision int

const (
	decideAccept offerDecision = iota
	decideIgnore
	decideLate
)

// decide rolls the injected behaviours for one offer: ignore-rate skips
// it, late-rate waits 35 s, the rest accept normally.
func (g *RNG) decide(ignoreRate, lateRate float64) offerDecision {
	roll := g.Float64()
	switch {
	case roll < ignoreRate:
		return decideIgnore
	case roll < ignoreRate+lateRate:
		return decideLate
	default:
		return decideAccept
	}
}

// orderHandle is one order the spawner owns: its ids and tokens, and
// the delivery signal the trip closes.
type orderHandle struct {
	index           int
	id              string
	restaurantID    string
	customerToken   string
	restaurantToken string
	pickup          point
	drop            point
	terminalSeen    atomic.Bool
	sweepDone       atomic.Bool
	deliveredCh     chan struct{}
	deliveredOnce   sync.Once
}

// signalDelivered wakes the order goroutine exactly once.
func (o *orderHandle) signalDelivered() {
	o.deliveredOnce.Do(func() { close(o.deliveredCh) })
}

// seenOffer carries the first-sight facts and the rider's decision,
// which gates the late accept to the offers actually marked late.
type seenOffer struct {
	offerID   string
	orderID   string
	riderID   string
	pickup    point
	firstSeen time.Time
	decision  offerDecision
	lateFired bool
}

// engine wires the run together around the shared client and tracker.
// The timing knobs and injection shares are fields with production
// defaults; tests override them for fast, deterministic runs.
type engine struct {
	cfg     Config
	client  *Client
	rng     *RNG
	tracker *Tracker
	out     io.Writer
	seed    int64

	// final-phase knobs: sweep window, goroutine settle and slack;
	// fields so the fake-server tests shrink the slow ones
	sweepWindow    time.Duration
	settleDelay    time.Duration
	goroutineSlack int

	followGrace  time.Duration
	pingFloor    time.Duration
	pingSpread   time.Duration
	offerPoll    time.Duration
	lateDelay    time.Duration
	foreignEvery time.Duration

	doubleCreateShare  float64
	doubleAcceptShare  float64
	replayWebhookShare float64
	badSignatureShare  float64

	riders      []simRider
	restaurants []Actor
	customers   []Actor
	near        point

	ordersMu sync.Mutex
	orders   map[string]*orderHandle

	boardMu sync.Mutex
	board   map[string]*seenOffer

	ridersWG sync.WaitGroup
	tripsWG  sync.WaitGroup
	lateWG   sync.WaitGroup
	ordersWG sync.WaitGroup
	followWG sync.WaitGroup

	followCtx    context.Context
	followCancel context.CancelFunc

	startedAt        time.Time
	goroutinesBefore int
}

func newEngine(cfg Config, out io.Writer, seed int64) *engine {
	return &engine{
		cfg:     cfg,
		client:  NewClient(cfg.BaseURL),
		rng:     newRNG(seed),
		tracker: NewTracker(cfg.Capacity),
		out:     out,
		seed:    seed,
		orders:  map[string]*orderHandle{},
		board:   map[string]*seenOffer{},

		followGrace:  defaultFollowGrace,
		pingFloor:    defaultPingFloor,
		pingSpread:   defaultPingSpread,
		offerPoll:    defaultOfferPoll,
		lateDelay:    defaultLateDelay,
		foreignEvery: defaultForeignEvery,

		sweepWindow:    defaultSweepWindow,
		settleDelay:    defaultSettleDelay,
		goroutineSlack: defaultGoroutineSlack,

		doubleCreateShare:  defaultInjectionShare,
		doubleAcceptShare:  defaultInjectionShare,
		replayWebhookShare: defaultInjectionShare,
		badSignatureShare:  defaultInjectionShare,
	}
}

// Run drives the whole simulation and answers the exit code: 0 when
// every invariant held, 1 otherwise. The seed is printed up front so
// the run can be repeated; --timeout is every order's deadline.
func Run(ctx context.Context, cfg Config, out io.Writer) int {
	seed := resolveSeed(cfg.Seed)
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	e := newEngine(cfg, out, seed)
	return e.run(ctx)
}

// run is Run's body, split only so the seed print sits with setup.
func (e *engine) run(ctx context.Context) int {
	// the random near point isolates this run from earlier leftovers
	e.near = point{
		Lat: e.rng.Float64()*120 - 60,
		Lng: e.rng.Float64()*340 - 170,
	}
	fmt.Fprintf(e.out, "seed: %d, near: %.4f,%.4f\n", e.seed, e.near.Lat, e.near.Lng)

	actors, status, err := e.client.CreateActors(ctx,
		e.cfg.Riders, e.cfg.Restaurants, e.cfg.Customers, e.cfg.Capacity,
		pointArg{Lat: e.near.Lat, Lng: e.near.Lng})
	if status == 404 {
		fmt.Fprintln(e.out, "EVAL_ENABLED must be true: /api/eval/actors answered 404")
		return 1
	}
	if err != nil || status != 200 {
		fmt.Fprintf(e.out, "provisioning actors failed (status %d): %v\n", status, err)
		return 1
	}
	if len(actors.Riders) != e.cfg.Riders || len(actors.Restaurants) != e.cfg.Restaurants ||
		len(actors.Customers) != e.cfg.Customers {
		fmt.Fprintf(e.out, "provisioning actors returned %d/%d/%d of %d/%d/%d\n",
			len(actors.Riders), len(actors.Restaurants), len(actors.Customers),
			e.cfg.Riders, e.cfg.Restaurants, e.cfg.Customers)
		return 1
	}
	e.restaurants = actors.Restaurants
	e.customers = actors.Customers
	e.startedAt = time.Now()
	e.goroutinesBefore = runtime.NumGoroutine()

	// followers outlive the work phase by a grace window, so their
	// cancellation does not inherit workCtx's
	e.followCtx, e.followCancel = context.WithCancel(context.WithoutCancel(ctx))

	workCtx, workCancel := context.WithCancel(ctx)
	defer workCancel()

	// riders first: presence exists before any order can be offered
	e.riders = make([]simRider, e.cfg.Riders)
	for i := range actors.Riders {
		e.riders[i] = simRider{
			id:    actors.Riders[i].ID,
			token: actors.Riders[i].Token,
			pos:   offsetWithin(e.near, startRadiusM, e.rng),
		}
		e.ridersWG.Add(1)
		go e.runRider(workCtx, &e.riders[i])
	}

	e.ordersWG.Add(1)
	go e.spawnOrders(workCtx)

	e.tripsWG.Add(1)
	go e.injectForeignAccepts(workCtx)

	e.ordersWG.Wait()
	// all order goroutines ended (delivered or timed out): riders and
	// the injector have no work left
	workCancel()
	e.ridersWG.Wait()
	e.tripsWG.Wait()
	e.lateWG.Wait()

	// SSE followers get a grace window, then a hard cancel
	grace := make(chan struct{})
	go func() {
		e.followWG.Wait()
		close(grace)
	}()
	select {
	case <-grace:
	case <-time.After(e.followGrace):
		e.followCancel()
		e.followWG.Wait()
	}

	return e.finalChecks()
}

// offsetWithin draws a random point inside the radius circle.
func offsetWithin(center point, radiusM float64, g *RNG) point {
	dist := math.Sqrt(g.Float64()) * radiusM
	bearing := g.Float64() * 2 * math.Pi
	latScale := metresPerDeg
	lngScale := metresPerDeg * math.Cos(center.Lat*math.Pi/180)
	return point{
		Lat: center.Lat + math.Cos(bearing)*dist/latScale,
		Lng: center.Lng + math.Sin(bearing)*dist/lngScale,
	}
}
