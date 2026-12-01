package redis_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	goredis "github.com/redis/go-redis/v9"

	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/domain"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/observability"
	redisrepo "github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/repository/redis"
)

type stubStore struct {
	mu       sync.Mutex
	events   map[string]domain.Event
	orders   map[string]domain.Order
	idemIdx  map[string]string
	forceErr error
}

func newStubStore() *stubStore {
	return &stubStore{
		events:  make(map[string]domain.Event),
		orders:  make(map[string]domain.Order),
		idemIdx: make(map[string]string),
	}
}

func (s *stubStore) CreateEvent(_ context.Context, ev domain.Event) (domain.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forceErr != nil {
		return domain.Event{}, s.forceErr
	}
	now := time.Now().UTC()
	ev.CreatedAt = now
	ev.UpdatedAt = now
	s.events[ev.ID] = ev
	return ev, nil
}

func (s *stubStore) GetEventByID(_ context.Context, id string) (domain.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ev, ok := s.events[id]
	if !ok {
		return domain.Event{}, domain.ErrNotFound
	}
	return ev, nil
}

func (s *stubStore) ReserveOrder(_ context.Context, p domain.ReserveOrderParams) (domain.ReserveOrderResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forceErr != nil {
		return domain.ReserveOrderResult{}, s.forceErr
	}
	if oid, exists := s.idemIdx[p.IdempotencyKey]; exists {
		existing := s.orders[oid]
		if existing.EventID == p.EventID && existing.UserID == p.UserID && existing.Quantity == p.Quantity {
			return domain.ReserveOrderResult{Order: existing, Replayed: true}, nil
		}
		return domain.ReserveOrderResult{}, domain.ErrIdempotencyConflict
	}

	ev, ok := s.events[p.EventID]
	if !ok {
		return domain.ReserveOrderResult{}, domain.ErrNotFound
	}
	if ev.AvailableStock < p.Quantity {
		return domain.ReserveOrderResult{}, domain.ErrOutOfStock
	}
	ev.AvailableStock -= p.Quantity
	s.events[p.EventID] = ev

	now := time.Now().UTC()
	ord := domain.Order{
		ID:             p.OrderID,
		EventID:        p.EventID,
		UserID:         p.UserID,
		Quantity:       p.Quantity,
		Status:         domain.OrderStatusReserved,
		IdempotencyKey: p.IdempotencyKey,
		ExpiresAt:      p.ExpiresAt,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.orders[ord.ID] = ord
	s.idemIdx[p.IdempotencyKey] = ord.ID
	return domain.ReserveOrderResult{Order: ord, Replayed: false}, nil
}

func (s *stubStore) PayOrder(_ context.Context, orderID string) (domain.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[orderID]
	if !ok {
		return domain.Order{}, domain.ErrNotFound
	}
	ord.Status = domain.OrderStatusPaid
	s.orders[orderID] = ord
	return ord, nil
}

func (s *stubStore) CancelOrder(_ context.Context, orderID string) (domain.Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[orderID]
	if !ok {
		return domain.Order{}, domain.ErrNotFound
	}
	if ord.Status != domain.OrderStatusReserved {
		return domain.Order{}, domain.ErrInvalidStateTransition
	}
	ord.Status = domain.OrderStatusCancelled
	s.orders[orderID] = ord

	ev := s.events[ord.EventID]
	ev.AvailableStock += ord.Quantity
	s.events[ord.EventID] = ev
	return ord, nil
}

func (s *stubStore) ExpireReservations(ctx context.Context, batchSize int) (int64, error) {
	n, _, err := s.ExpireReservationsWithDetails(ctx, batchSize)
	return n, err
}

func (s *stubStore) ExpireReservationsWithDetails(_ context.Context, batchSize int) (int64, map[string]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	restored := make(map[string]int)
	var count int64
	for id, ord := range s.orders {
		if int(count) >= batchSize {
			break
		}
		if ord.Status == domain.OrderStatusReserved && !ord.ExpiresAt.After(now) {
			ord.Status = domain.OrderStatusExpired
			s.orders[id] = ord
			ev := s.events[ord.EventID]
			ev.AvailableStock += ord.Quantity
			s.events[ord.EventID] = ev
			restored[ord.EventID] += ord.Quantity
			count++
		}
	}
	return count, restored, nil
}

func newTestHarness(t *testing.T) (*miniredis.Miniredis, *goredis.Client, *stubStore, *observability.Metrics, *redisrepo.EventRepository, *redisrepo.OrderRepository) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetrics(reg)
	if err != nil {
		t.Fatalf("new metrics: %v", err)
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	store := newStubStore()
	evRepo := redisrepo.NewEventRepository(client, store, metrics, logger)
	ordRepo := redisrepo.NewOrderRepository(client, store, store, 5*time.Minute, metrics, logger)
	return mr, client, store, metrics, evRepo, ordRepo
}

func TestEventRepository_CreateEventInitializesRedisStock(t *testing.T) {
	mr, _, _, _, evRepo, _ := newTestHarness(t)
	ctx := context.Background()

	ev := domain.Event{
		ID:             "ev-1",
		Name:           "Flash Sale",
		TotalStock:     50,
		AvailableStock: 50,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	}
	created, err := evRepo.CreateEvent(ctx, ev)
	if err != nil {
		t.Fatalf("CreateEvent failed: %v", err)
	}
	if created.ID != "ev-1" {
		t.Fatalf("unexpected event ID: %s", created.ID)
	}

	got, err := mr.Get("event:ev-1:stock")
	if err != nil {
		t.Fatalf("expected stock key in redis: %v", err)
	}
	if got != "50" {
		t.Fatalf("expected redis stock 50, got %s", got)
	}
	if ttl := mr.TTL("event:ev-1:stock"); ttl < 23*time.Hour {
		t.Fatalf("expected stock TTL >= 23h, got %v", ttl)
	}
}

func TestOrderRepository_ReserveIdempotencyAndOutOfStock(t *testing.T) {
	mr, _, _, metrics, evRepo, ordRepo := newTestHarness(t)
	ctx := context.Background()

	_, err := evRepo.CreateEvent(ctx, domain.Event{
		ID:             "ev-2",
		Name:           "Concert",
		TotalStock:     3,
		AvailableStock: 3,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	res, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-1",
		EventID:        "ev-2",
		UserID:         "u-1",
		Quantity:       2,
		IdempotencyKey: "idem-1",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil || res.Replayed {
		t.Fatalf("expected fresh reservation, got res=%+v err=%v", res, err)
	}
	if stock, _ := mr.Get("event:ev-2:stock"); stock != "1" {
		t.Fatalf("expected redis stock 1, got %s", stock)
	}
	if idemTTL := mr.TTL("idem:ev-2:idem-1"); idemTTL < 9*time.Minute {
		t.Fatalf("expected idempotency TTL ~10m (2x 5m), got %v", idemTTL)
	}

	// Idempotent replay
	replay, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-1-dup",
		EventID:        "ev-2",
		UserID:         "u-1",
		Quantity:       2,
		IdempotencyKey: "idem-1",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil || !replay.Replayed || replay.Order.ID != "ord-1" {
		t.Fatalf("expected idempotent replay of ord-1, got res=%+v err=%v", replay, err)
	}

	// Out of stock (-1)
	_, err = ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-2",
		EventID:        "ev-2",
		UserID:         "u-2",
		Quantity:       2,
		IdempotencyKey: "idem-2",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if !errors.Is(err, domain.ErrOutOfStock) {
		t.Fatalf("expected ErrOutOfStock, got %v", err)
	}
	if got := testutil.ToFloat64(metrics.RedisOpsTotal.WithLabelValues("reserve", "hit")); got != 3 {
		t.Fatalf("expected 3 reserve hits, got %v", got)
	}
}

func TestOrderRepository_CacheMissHydration(t *testing.T) {
	mr, _, store, metrics, _, ordRepo := newTestHarness(t)
	ctx := context.Background()

	_, _ = store.CreateEvent(ctx, domain.Event{
		ID:             "ev-cold",
		Name:           "Cold Cache Event",
		TotalStock:     10,
		AvailableStock: 10,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	})
	if mr.Exists("event:ev-cold:stock") {
		t.Fatal("expected cold cache without stock key")
	}

	res, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-cold",
		EventID:        "ev-cold",
		UserID:         "u-1",
		Quantity:       3,
		IdempotencyKey: "idem-cold",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil || res.Replayed {
		t.Fatalf("expected hydrated reservation to succeed, got res=%+v err=%v", res, err)
	}
	if stock, _ := mr.Get("event:ev-cold:stock"); stock != "7" {
		t.Fatalf("expected hydrated redis stock 7, got %s", stock)
	}
	if miss := testutil.ToFloat64(metrics.RedisOpsTotal.WithLabelValues("reserve", "miss")); miss != 1 {
		t.Fatalf("expected 1 cache miss metric, got %v", miss)
	}
}

func TestOrderRepository_PostgresFailureRollback(t *testing.T) {
	mr, _, store, metrics, evRepo, ordRepo := newTestHarness(t)
	ctx := context.Background()

	_, _ = evRepo.CreateEvent(ctx, domain.Event{
		ID:             "ev-rb",
		Name:           "Rollback Event",
		TotalStock:     5,
		AvailableStock: 5,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	})

	store.forceErr = errors.New("db timeout")
	_, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-rb",
		EventID:        "ev-rb",
		UserID:         "u-1",
		Quantity:       2,
		IdempotencyKey: "idem-rb",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if err == nil {
		t.Fatal("expected postgres error")
	}

	if stock, _ := mr.Get("event:ev-rb:stock"); stock != "5" {
		t.Fatalf("expected redis stock rolled back to 5, got %s", stock)
	}
	if mr.Exists("idem:ev-rb:idem-rb") {
		t.Fatal("expected idempotency key deleted on rollback")
	}
	if rb := testutil.ToFloat64(metrics.RedisOpsTotal.WithLabelValues("rollback", "ok")); rb != 1 {
		t.Fatalf("expected 1 rollback ok metric, got %v", rb)
	}
}

func TestOrderRepository_CancelAndExpireReleaseStock(t *testing.T) {
	mr, _, _, _, evRepo, ordRepo := newTestHarness(t)
	ctx := context.Background()

	_, _ = evRepo.CreateEvent(ctx, domain.Event{
		ID:             "ev-rel",
		Name:           "Release Event",
		TotalStock:     10,
		AvailableStock: 10,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	})

	_, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-cancel",
		EventID:        "ev-rel",
		UserID:         "u-1",
		Quantity:       2,
		IdempotencyKey: "idem-c",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("reserve cancel order: %v", err)
	}

	_, err = ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-exp",
		EventID:        "ev-rel",
		UserID:         "u-2",
		Quantity:       3,
		IdempotencyKey: "idem-e",
		ExpiresAt:      time.Now().UTC().Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("reserve expired order: %v", err)
	}

	if stock, _ := mr.Get("event:ev-rel:stock"); stock != "5" {
		t.Fatalf("expected redis stock 5, got %s", stock)
	}

	if _, err := ordRepo.CancelOrder(ctx, "ord-cancel"); err != nil {
		t.Fatalf("CancelOrder failed: %v", err)
	}
	if stock, _ := mr.Get("event:ev-rel:stock"); stock != "7" {
		t.Fatalf("expected redis stock 7 after cancel, got %s", stock)
	}

	expired, err := ordRepo.ExpireReservations(ctx, 10)
	if err != nil || expired != 1 {
		t.Fatalf("expected 1 expired order, got %d err=%v", expired, err)
	}
	if stock, _ := mr.Get("event:ev-rel:stock"); stock != "10" {
		t.Fatalf("expected redis stock 10 after expire, got %s", stock)
	}
}

func TestOrderRepository_RedisUnreachableFailClosed(t *testing.T) {
	mr, _, _, metrics, _, ordRepo := newTestHarness(t)
	ctx := context.Background()

	mr.Close()

	_, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
		OrderID:        "ord-down",
		EventID:        "ev-down",
		UserID:         "u-1",
		Quantity:       1,
		IdempotencyKey: "idem-down",
		ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
	})
	if !errors.Is(err, domain.ErrServiceUnavailable) {
		t.Fatalf("expected ErrServiceUnavailable when Redis is down, got %v", err)
	}
	if got := testutil.ToFloat64(metrics.RedisErrorsTotal.WithLabelValues("reserve")); got != 1 {
		t.Fatalf("expected 1 redis error metric, got %v", got)
	}
}

func TestOrderRepository_ConcurrencyZeroOversell(t *testing.T) {
	mr, _, store, _, _, ordRepo := newTestHarness(t)
	ctx := context.Background()

	const totalStock = 10
	const workers = 30

	// Start with cold cache to stress-test concurrent hydration + Lua gating together.
	_, _ = store.CreateEvent(ctx, domain.Event{
		ID:             "ev-conc",
		Name:           "Concurrency Event",
		TotalStock:     totalStock,
		AvailableStock: totalStock,
		StartsAt:       time.Now().UTC().Add(-time.Minute),
		EndsAt:         time.Now().UTC().Add(time.Hour),
	})

	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var outOfStock atomic.Int32
	var unexpected atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := strconv.Itoa(idx)
			_, err := ordRepo.ReserveOrder(ctx, domain.ReserveOrderParams{
				OrderID:        "ord-" + id,
				EventID:        "ev-conc",
				UserID:         "user-" + id,
				Quantity:       1,
				IdempotencyKey: "idem-" + id,
				ExpiresAt:      time.Now().UTC().Add(5 * time.Minute),
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, domain.ErrOutOfStock):
				outOfStock.Add(1)
			default:
				unexpected.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if unexpected.Load() != 0 {
		t.Fatalf("unexpected errors during concurrency test: %d", unexpected.Load())
	}
	if succeeded.Load() != totalStock {
		t.Fatalf("expected %d succeeded reservations, got %d", totalStock, succeeded.Load())
	}
	if outOfStock.Load() != workers-totalStock {
		t.Fatalf("expected %d out-of-stock responses, got %d", workers-totalStock, outOfStock.Load())
	}

	ev, _ := store.GetEventByID(ctx, "ev-conc")
	if ev.AvailableStock != 0 {
		t.Fatalf("expected postgres available_stock 0, got %d", ev.AvailableStock)
	}
	if stock, _ := mr.Get("event:ev-conc:stock"); stock != "0" {
		t.Fatalf("expected redis stock 0, got %s", stock)
	}
}
