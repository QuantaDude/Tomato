package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/hibiken/asynq"
	"github.com/quantadude/tomato/internal/dispatch"
	"github.com/quantadude/tomato/internal/queue"
)

func Run(ctx context.Context, redisAddr, redisPassword string, redisDB int, logger *slog.Logger) error {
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
