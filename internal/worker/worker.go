package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/hibiken/asynq"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/queue"
	"github.com/quantadude/tomato/internal/riders"

	redisplatform "github.com/quantadude/tomato/internal/platform/redis"
)

// SweepInterval follows ARCHITECTURE section 6: the sweeper runs every
// 10 seconds, reclaiming riders silent past the online window.
const SweepInterval = 10 * time.Second

func Run(ctx context.Context, redisAddr, redisPassword string, redisDB int, logger *slog.Logger) error {
	// the location store sweeper needs its own client beside asynq's
	sweeper, err := redisplatform.Open(ctx, redisAddr, redisPassword, redisDB)
	if err != nil {
		return fmt.Errorf("connect sweeper Redis: %w", err)
	}
	defer sweeper.Close()
	go sweepLoop(ctx, sweeper, SweepInterval, logger)

	server := asynq.NewServer(asynq.RedisClientOpt{
		Addr:     redisAddr,
		Password: redisPassword,
		DB:       redisDB,
	}, asynq.Config{
		Concurrency: 10,
		Queues: map[string]int{
			"dispatch": 6,
			"default":  3,
		},
	})

	dispatchService := &dispatch.Service{}
	mux := asynq.NewServeMux()
	mux.HandleFunc(queue.TypeDispatchReady, func(ctx context.Context, task *asynq.Task) error {
		var payload queue.DispatchReadyPayload
		if err := json.Unmarshal(task.Payload(), &payload); err != nil {
			return fmt.Errorf("decode dispatch task: %w", err)
		}
		if payload.OrderID == "" {
			return fmt.Errorf("dispatch task has an empty order_id")
		}
		if err := dispatchService.DispatchReady(ctx, payload.OrderID); err != nil {
			logger.Error("dispatch task failed", "order_id", payload.OrderID, "error", err)
			return err
		}
		return nil
	})

	if err := server.Start(mux); err != nil {
		return fmt.Errorf("start Asynq worker: %w", err)
	}
	logger.Info("worker started", "redis_addr", redisAddr)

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
