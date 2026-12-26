package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/config"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/platform/postgres"
	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
	"github.com/quantadude/tomato/internal/queue"
	"github.com/quantadude/tomato/internal/riders"
	"github.com/quantadude/tomato/internal/surge"
)

// SweepInterval follows ARCHITECTURE section 6: the sweeper runs every
// 10 seconds, reclaiming riders silent past the online window.
const SweepInterval = 10 * time.Second

// ReconcileInterval follows section 7: the safety net that expires
// overdue offers and redispatches riderless READY orders runs every
// 2 seconds.
const ReconcileInterval = 2 * time.Second

// Run consumes the dispatch queues and keeps the location store clean.
// The dispatch service is a first-class writer against the schema, so
// the worker opens its own pool (decision 29).
func Run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	// the location store sweeper needs its own client beside asynq's
	sweeper, err := redisplatform.Open(ctx, cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	if err != nil {
		return fmt.Errorf("connect sweeper Redis: %w", err)
	}
	defer sweeper.Close()
	go sweepLoop(ctx, sweeper, SweepInterval, logger)

	db, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect dispatch database: %w", err)
	}
	defer db.Close()

	// the reconciler enqueues; the same asynq client carries the fast
	// path's redispatch after an offer expires
	enqueuer := queue.NewEnqueuer(cfg.RedisAddr, cfg.RedisPassword, cfg.RedisDB)
	defer func() { _ = enqueuer.Close() }()
	dispatchService := dispatch.NewService(db, sweeper, dispatch.Settings{
		Rings:        cfg.DispatchRingsKm,
		OfferTTL:     cfg.OfferTTL,
		CooldownBase: cfg.IgnoreCooldownBase,
		CooldownMax:  cfg.IgnoreCooldownMax,
		MaxWait:      cfg.DispatchMaxWait,
		Surge: surge.Settings{
			Enabled:     cfg.SurgeEnabled,
			RingKm:      cfg.SurgeRingKm,
			MinWaiting:  cfg.SurgeMinWaiting,
			MaxRadiusKm: cfg.SurgeMaxRadiusKm,
		},
		Batching: dispatch.Batching{
			Enabled:     cfg.BatchingEnabled,
			RestaurantM: cfg.BatchRestaurantM,
			DropM:       cfg.BatchDropM,
			ETAMax:      cfg.BatchETAMax,
		},
	}, enqueuer, logger)

	go reconcileLoop(ctx, dispatchService, ReconcileInterval, logger)

	server := asynq.NewServer(asynq.RedisClientOpt{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	}, asynq.Config{
		Concurrency: 10,
		Queues: map[string]int{
			queue.QueueDispatch: 6,
			"default":           3,
		},
		// the asynq default of 5 s would fire offer timeouts visibly
		// late; 1 s is the documented Step 4 setting (section 7)
		DelayedTaskCheckInterval: time.Second,
	})

	mux := asynq.NewServeMux()
	mux.HandleFunc(queue.TypeDispatchReady, func(ctx context.Context, task *asynq.Task) error {
		var payload queue.DispatchReadyPayload
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			// a malformed payload can never succeed; log and drop it
			logger.Error("decode dispatch task", "error", err)
			return nil
		}
		if payload.OrderID == "" {
			logger.Error("dispatch task has an empty order_id")
			return nil
		}
		if err := dispatchService.DispatchReady(ctx, payload.OrderID); err != nil {
			logger.Error("dispatch task failed", "order_id", payload.OrderID, "error", err)
			return err
		}
		return nil
	})
	mux.HandleFunc(queue.TypeOfferExpire, func(ctx context.Context, task *asynq.Task) error {
		var payload queue.OfferExpirePayload
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			logger.Error("decode offer expiry task", "error", err)
			return nil
		}
		offerID, err := uuid.Parse(payload.OfferID)
		if err != nil {
			// a malformed id can never succeed; log and drop it
			logger.Error("offer expiry task carries a malformed id", "offer_id", payload.OfferID)
			return nil
		}
		if _, err := dispatchService.Expire(ctx, offerID); err != nil {
			logger.Error("offer expiry failed", "offer_id", payload.OfferID, "error", err)
			return err
		}
		return nil
	})

	if err := server.Start(mux); err != nil {
		return fmt.Errorf("start Asynq worker: %w", err)
	}
	logger.Info("worker started", "redis_addr", cfg.RedisAddr)

	<-ctx.Done()
	logger.Info("shutting down worker")
	server.Shutdown()
	return nil
}

// sweepLoop reclaims offline riders' geo entries and freshness scores
// on every tick. A failed sweep is logged and retried on the next tick:
// dispatch filters on riders:seen, so a missed sweep delays nothing.
func sweepLoop(ctx context.Context, client *goredis.Client, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := riders.Sweep(ctx, client); err != nil {
				logger.Error("rider presence sweep failed", "error", err)
			}
		}
	}
}

// reconcileLoop is the section 7 safety net: expired offers release
// their reservations and riderless READY orders get a fresh dispatch
// task, covering a crash between commit and enqueue.
func reconcileLoop(ctx context.Context, service *dispatch.Service, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := service.Reconcile(ctx); err != nil {
				logger.Error("dispatch reconcile failed", "error", err)
			}
		}
	}
}
