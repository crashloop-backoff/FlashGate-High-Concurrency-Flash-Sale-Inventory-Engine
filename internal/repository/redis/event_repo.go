package redis

import (
	"context"
	"log/slog"

	goredis "github.com/redis/go-redis/v9"

	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/domain"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/observability"
)

// EventRepository implements domain.EventRepository with PostgreSQL write-through
// and Redis stock cache initialization.
type EventRepository struct {
	client  *goredis.Client
	pgRepo  domain.EventRepository
	metrics *observability.Metrics
	logger  *slog.Logger
}

// NewEventRepository creates a hybrid Redis + PostgreSQL EventRepository.
func NewEventRepository(
	client *goredis.Client,
	pgRepo domain.EventRepository,
	metrics *observability.Metrics,
	logger *slog.Logger,
) *EventRepository {
	return &EventRepository{
		client:  client,
		pgRepo:  pgRepo,
		metrics: metrics,
		logger:  logger,
	}
}

// CreateEvent persists the event to PostgreSQL and initializes its stock counter in Redis.
func (r *EventRepository) CreateEvent(ctx context.Context, event domain.Event) (domain.Event, error) {
	created, err := r.pgRepo.CreateEvent(ctx, event)
	if err != nil {
		return domain.Event{}, err
	}

	if err := r.client.Set(ctx, stockKey(created.ID), created.AvailableStock, stockTTL(created.EndsAt)).Err(); err != nil {
		r.metrics.RecordRedisError("set_stock")
		r.metrics.RecordRedisOp("set_stock", "error")
		if r.logger != nil {
			r.logger.WarnContext(ctx, "failed to initialize event stock in redis",
				slog.String("event_id", created.ID),
				slog.String("error", err.Error()),
			)
		}
	} else {
		r.metrics.RecordRedisOp("set_stock", "ok")
	}

	return created, nil
}

// GetEventByID reads the durable event record from PostgreSQL.
func (r *EventRepository) GetEventByID(ctx context.Context, id string) (domain.Event, error) {
	return r.pgRepo.GetEventByID(ctx, id)
}
