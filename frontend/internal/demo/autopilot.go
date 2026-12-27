// Package demo drives the optional demo autopilot behind
// WEB_DEMO_AUTOPILOT: catalog restaurants that accept and ready paid
// orders, and demo riders that ping, accept, move, pick up, deliver.
package demo

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/auth"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/orders"
)

// Deps carries the shared services the autopilot drives directly.
type Deps struct {
	DB       *pgxpool.Pool
	Redis    *goredis.Client
	Auth     *auth.Service
	Orders   *orders.Service
	Dispatch *dispatch.Service
	Enqueue  dispatch.Enqueuer
	Log      *slog.Logger
	// Riders is how many demo riders to run; zero means three.
	Riders int
	// PrepDelay is how long food takes to be ready after accept.
	PrepDelay time.Duration
	CentreLat float64
	CentreLng float64
}

// Run drives the autopilot until the context ends; start it in a
// goroutine behind WEB_DEMO_AUTOPILOT.
func Run(ctx context.Context, deps Deps) error {
	deps.Log.Warn("demo autopilot is ON — never with graders or simulator on this server")
	<-ctx.Done()
	return nil
}
