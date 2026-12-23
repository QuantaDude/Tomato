package seed

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/quantadude/tomato/internal/platform/postgres"
)

// Reset restores only the records the seed owns to their documented
// scenario states, then re-seeds; unrelated rows and Redis keys are never
// touched. Runs behind `make reset-seed-dev` with the same guards.
func Reset(ctx context.Context, deps Deps) error {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	deleted, err := deleteSeedOrders(ctx, deps.DB)
	if err != nil {
		return err
	}
	if deps.Redis != nil {
		if err := clearRiderPresence(ctx, deps.Redis); err != nil {
			return err
		}
	}
	log.Info("reset seed-owned orders", "orders", deleted)
	return Run(ctx, deps)
}

// resetStmt pairs a deletion with a label so a failure names the exact step.
type resetStmt struct {
	label string
	stmt  string
}

// deleteSeedOrders removes the six dev-seed-* orders and everything that pins
// them, in FK-safe order. Accounts and profiles stay; Run upserts them again.
func deleteSeedOrders(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var deleted int64
	err := postgres.WithTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		for _, step := range []resetStmt{
			{"payment events", `DELETE FROM payment_events WHERE order_id IN
			   (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`},
			{"offers", `DELETE FROM offers WHERE order_id IN
			   (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`},
			{"order events", `DELETE FROM order_events WHERE order_id IN
			   (SELECT id FROM orders WHERE idempotency_key LIKE 'dev-seed-%')`},
		} {
			if _, err := tx.Exec(ctx, step.stmt); err != nil {
				return fmt.Errorf("reset %s: %w", step.label, err)
			}
		}
		tag, err := tx.Exec(ctx, `DELETE FROM orders WHERE idempotency_key LIKE 'dev-seed-%'`)
		if err != nil {
			return fmt.Errorf("reset orders: %w", err)
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}

// clearRiderPresence removes every seeded rider from the Redis presence keys
// so stale entries for offline riders cannot survive; Run re-adds the online
// set with fresh scores.
func clearRiderPresence(ctx context.Context, client *goredis.Client) error {
	members := make([]any, 0, len(riders))
	for _, r := range riders {
		members = append(members, r.id.String())
	}
	pipe := client.Pipeline()
	pipe.ZRem(ctx, ridersSeenKey, members...)
	pipe.ZRem(ctx, ridersGeoKey, members...)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("clear rider presence: %w", err)
	}
	return nil
}
