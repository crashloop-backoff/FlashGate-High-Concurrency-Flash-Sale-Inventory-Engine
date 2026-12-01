package redis

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/domain"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/observability"
)

const (
	maxHydrateAttempts = 3
	hydrateLockTTL     = 5 * time.Second
	hydrateWaitTimeout = 500 * time.Millisecond
	hydratePollStep    = 15 * time.Millisecond
)

type pgOrderRepository interface {
	domain.OrderRepository
	ExpireReservationsWithDetails(ctx context.Context, batchSize int) (int64, map[string]int, error)
}

// OrderRepository implements domain.OrderRepository using atomic Redis Lua gatekeeping
// backed by PostgreSQL as the durable source of truth.
type OrderRepository struct {
	client         *goredis.Client
	pgOrders       pgOrderRepository
	pgEvents       domain.EventRepository
	reservationTTL time.Duration
	metrics        *observability.Metrics
	logger         *slog.Logger
}

// NewOrderRepository creates a hybrid Redis + PostgreSQL OrderRepository.
func NewOrderRepository(
	client *goredis.Client,
	pgOrders pgOrderRepository,
	pgEvents domain.EventRepository,
	reservationTTL time.Duration,
	metrics *observability.Metrics,
	logger *slog.Logger,
) *OrderRepository {
	return &OrderRepository{
		client:         client,
		pgOrders:       pgOrders,
		pgEvents:       pgEvents,
		reservationTTL: reservationTTL,
		metrics:        metrics,
		logger:         logger,
	}
}

// ReserveOrder executes atomic Redis Lua stock gating, hydrates cache on miss,
// commits durably to PostgreSQL, and rolls back Redis on PostgreSQL failure.
func (r *OrderRepository) ReserveOrder(ctx context.Context, params domain.ReserveOrderParams) (domain.ReserveOrderResult, error) {
	idemTTLSeconds := max(int(2*r.reservationTTL.Seconds()), 1)
	keys := []string{
		idempotencyKey(params.EventID, params.IdempotencyKey),
		stockKey(params.EventID),
	}

	for attempt := 0; attempt < maxHydrateAttempts; attempt++ {
		start := time.Now()
		code, err := reserveScript.Run(ctx, r.client, keys, params.Quantity, idemTTLSeconds, params.UserID).Int64()
		r.metrics.ObserveRedisLua("reserve", time.Since(start))
		if err != nil {
			r.metrics.RecordRedisError("reserve")
			r.metrics.RecordRedisOp("reserve", "error")
			return domain.ReserveOrderResult{}, fmt.Errorf("%w: %v", domain.ErrServiceUnavailable, err)
		}

		switch code {
		case 1:
			r.metrics.RecordRedisOp("reserve", "hit")
			res, pgErr := r.pgOrders.ReserveOrder(ctx, params)
			if pgErr != nil {
				r.rollbackReservation(ctx, params)
				return domain.ReserveOrderResult{}, pgErr
			}
			if res.Replayed {
				r.rollbackReservation(ctx, params)
			}
			return res, nil
		case 0:
			r.metrics.RecordRedisOp("reserve", "hit")
			return r.pgOrders.ReserveOrder(ctx, params)
		case -1:
			r.metrics.RecordRedisOp("reserve", "hit")
			return domain.ReserveOrderResult{}, domain.ErrOutOfStock
		case -2:
			r.metrics.RecordRedisOp("reserve", "miss")
			if hydrateErr := r.hydrateStock(ctx, params.EventID); hydrateErr != nil {
				return domain.ReserveOrderResult{}, hydrateErr
			}
		default:
			r.metrics.RecordRedisError("reserve")
			return domain.ReserveOrderResult{}, fmt.Errorf("%w: unexpected reserve lua code %d", domain.ErrServiceUnavailable, code)
		}
	}

	return domain.ReserveOrderResult{}, fmt.Errorf("%w: stock cache hydration exhausted", domain.ErrServiceUnavailable)
}

func (r *OrderRepository) hydrateStock(ctx context.Context, eventID string) error {
	lockKey := hydrateLockKey(eventID)
	acquired, err := r.client.SetNX(ctx, lockKey, "1", hydrateLockTTL).Result()
	if err != nil {
		r.metrics.RecordRedisError("hydrate_lock")
		return fmt.Errorf("%w: %v", domain.ErrServiceUnavailable, err)
	}

	if acquired {
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = r.client.Del(unlockCtx, lockKey).Err()
		}()

		ev, pgErr := r.pgEvents.GetEventByID(ctx, eventID)
		if pgErr != nil {
			return pgErr
		}

		if setErr := r.client.SetNX(ctx, stockKey(eventID), ev.AvailableStock, stockTTL(ev.EndsAt)).Err(); setErr != nil {
			r.metrics.RecordRedisError("hydrate_set")
			return fmt.Errorf("%w: %v", domain.ErrServiceUnavailable, setErr)
		}
		return nil
	}

	deadline := time.Now().Add(hydrateWaitTimeout)
	for time.Now().Before(deadline) {
		exists, existsErr := r.client.Exists(ctx, stockKey(eventID)).Result()
		if existsErr == nil && exists == 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(hydratePollStep):
		}
	}
	return nil
}

func (r *OrderRepository) rollbackReservation(ctx context.Context, params domain.ReserveOrderParams) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()

	keys := []string{
		idempotencyKey(params.EventID, params.IdempotencyKey),
		stockKey(params.EventID),
	}
	start := time.Now()
	err := rollbackScript.Run(rbCtx, r.client, keys, params.Quantity).Err()
	r.metrics.ObserveRedisLua("rollback", time.Since(start))
	if err != nil {
		r.metrics.RecordRedisError("rollback")
		r.metrics.RecordRedisOp("rollback", "error")
		if r.logger != nil {
			r.logger.ErrorContext(ctx, "failed to rollback redis reservation",
				slog.String("event_id", params.EventID),
				slog.String("idempotency_key", params.IdempotencyKey),
				slog.String("error", err.Error()),
			)
		}
		return
	}
	r.metrics.RecordRedisOp("rollback", "ok")
}

// PayOrder transitions a RESERVED order to PAID in PostgreSQL.
func (r *OrderRepository) PayOrder(ctx context.Context, orderID string) (domain.Order, error) {
	return r.pgOrders.PayOrder(ctx, orderID)
}

// CancelOrder commits cancellation in PostgreSQL first, then releases stock in Redis.
func (r *OrderRepository) CancelOrder(ctx context.Context, orderID string) (domain.Order, error) {
	order, err := r.pgOrders.CancelOrder(ctx, orderID)
	if err != nil {
		return domain.Order{}, err
	}
	r.releaseStock(ctx, order.EventID, order.Quantity)
	return order, nil
}

// ExpireReservations expires orders in PostgreSQL first, then releases restored stock in Redis.
func (r *OrderRepository) ExpireReservations(ctx context.Context, batchSize int) (int64, error) {
	count, stockByEvent, err := r.pgOrders.ExpireReservationsWithDetails(ctx, batchSize)
	if err != nil || count == 0 {
		return count, err
	}
	for eventID, qty := range stockByEvent {
		r.releaseStock(ctx, eventID, qty)
	}
	return count, nil
}

func (r *OrderRepository) releaseStock(ctx context.Context, eventID string, qty int) {
	if qty <= 0 {
		return
	}
	start := time.Now()
	err := releaseScript.Run(ctx, r.client, []string{stockKey(eventID)}, qty).Err()
	r.metrics.ObserveRedisLua("release", time.Since(start))
	if err != nil {
		r.metrics.RecordRedisError("release")
		r.metrics.RecordRedisOp("release", "error")
		if r.logger != nil {
			r.logger.WarnContext(ctx, "failed to release stock in redis",
				slog.String("event_id", eventID),
				slog.Int("quantity", qty),
				slog.String("error", err.Error()),
			)
		}
		return
	}
	r.metrics.RecordRedisOp("release", "ok")
}
