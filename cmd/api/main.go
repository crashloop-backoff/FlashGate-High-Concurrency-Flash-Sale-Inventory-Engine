package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	goredis "github.com/redis/go-redis/v9"

	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/config"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/domain"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/observability"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/repository/postgres"
	redisrepo "github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/repository/redis"
	"github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/service"
	httptransport "github.com/crashloop-backoff/FlashGate-High-Concurrency-Flash-Sale-Inventory-Engine/internal/transport/http"
)

type redisPinger struct {
	client *goredis.Client
}

func (p redisPinger) Ping(ctx context.Context) error {
	return p.client.Ping(ctx).Err()
}

func main() {
	if err := run(); err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("application exited with error", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	poolCfg, err := pgxpool.ParseConfig(cfg.DB.DatabaseURL())
	if err != nil {
		return err
	}
	poolCfg.MaxConns = cfg.DB.MaxConns
	poolCfg.MinConns = cfg.DB.MinConns

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	pingCtx, pingCancel := context.WithTimeout(ctx, 5*time.Second)
	defer pingCancel()
	if pingErr := pool.Ping(pingCtx); pingErr != nil {
		logger.Warn("initial postgres ping failed; /health will report degraded until DB recovers", slog.String("error", pingErr.Error()))
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(collectors.NewGoCollector()); err != nil {
		return err
	}
	if err := reg.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})); err != nil {
		return err
	}
	metrics, err := observability.NewMetrics(reg)
	if err != nil {
		return err
	}
	if err := reg.Register(observability.NewDBPoolCollector(pool)); err != nil {
		return err
	}

	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	})

	pgEventRepo := postgres.NewEventRepository(pool)
	pgOrderRepo := postgres.NewOrderRepository(pool)

	reservationTTL := time.Duration(cfg.ReservationTTLSeconds) * time.Second

	var (
		eventRepo   domain.EventRepository = pgEventRepo
		orderRepo   domain.OrderRepository = pgOrderRepo
		hcRedisPing httptransport.Pinger
	)

	switch cfg.StorageMode {
	case "postgres":
	case "redis":
		redisClient := goredis.NewClient(&goredis.Options{
			Addr:     cfg.Redis.Addr,
			Password: cfg.Redis.Password,
			DB:       cfg.Redis.DB,
		})
		defer func() {
			_ = redisClient.Close()
		}()

		redisPingCtx, redisPingCancel := context.WithTimeout(ctx, 5*time.Second)
		if redisErr := redisClient.Ping(redisPingCtx).Err(); redisErr != nil {
			logger.Warn("initial redis ping failed; /health will report degraded until Redis recovers", slog.String("error", redisErr.Error()))
		}
		redisPingCancel()

		hcRedisPing = redisPinger{client: redisClient}
		eventRepo = redisrepo.NewEventRepository(redisClient, pgEventRepo, metrics, logger)
		orderRepo = redisrepo.NewOrderRepository(redisClient, pgOrderRepo, pgEventRepo, reservationTTL, metrics, logger)
	default:
		return fmt.Errorf("unsupported STORAGE_MODE %q", cfg.StorageMode)
	}

	eventSvc := service.NewEventService(eventRepo)
	orderSvc := service.NewOrderService(
		orderRepo,
		reservationTTL,
		metrics,
	)
	sweeper := service.NewSweeper(
		orderRepo,
		time.Duration(cfg.SweeperIntervalSeconds)*time.Second,
		100,
		metrics,
		logger,
	)

	sweeperCtx, cancelSweeper := context.WithCancel(ctx)
	var sweeperWG sync.WaitGroup
	sweeperWG.Add(1)
	go func() {
		defer sweeperWG.Done()
		sweeper.Run(sweeperCtx)
	}()

	router := httptransport.NewRouterWithRedis(logger, pool, hcRedisPing, metrics, metricsHandler, eventSvc, orderSvc)

	srv := &http.Server{
		Addr:              ":" + cfg.AppPort,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting flashgate api server",
			slog.String("env", cfg.AppEnv),
			slog.String("port", cfg.AppPort),
			slog.String("storage_mode", cfg.StorageMode),
		)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case serveErr := <-errCh:
		cancelSweeper()
		sweeperWG.Wait()
		return serveErr
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
	}

	cancelSweeper()
	sweeperWG.Wait()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	logger.Info("flashgate api server stopped cleanly")
	return nil
}
