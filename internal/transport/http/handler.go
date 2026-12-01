package httptransport

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// Pinger checks database connectivity.
type Pinger interface {
	Ping(ctx context.Context) error
}

type healthResponse struct {
	Status   string `json:"status"`
	Postgres string `json:"postgres"`
	Redis    string `json:"redis"`
}

// HealthHandler handles GET /health requests by pinging PostgreSQL and optionally Redis.
type HealthHandler struct {
	pinger      Pinger
	redisPinger Pinger
	logger      *slog.Logger
}

// NewHealthHandler constructs a HealthHandler for PostgreSQL-only mode.
func NewHealthHandler(pinger Pinger, logger *slog.Logger) *HealthHandler {
	return &HealthHandler{
		pinger: pinger,
		logger: logger,
	}
}

// NewHealthHandlerWithRedis constructs a HealthHandler that checks both PostgreSQL and Redis.
func NewHealthHandlerWithRedis(pinger, redisPinger Pinger, logger *slog.Logger) *HealthHandler {
	return &HealthHandler{
		pinger:      pinger,
		redisPinger: redisPinger,
		logger:      logger,
	}
}

// ServeHTTP responds with 200 OK when required dependencies are reachable, or 503 Service Unavailable otherwise.
func (h *HealthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	w.Header().Set("Content-Type", "application/json")

	pgStatus := "up"
	healthy := true
	if h.pinger == nil {
		pgStatus = "down"
		healthy = false
	} else if err := h.pinger.Ping(ctx); err != nil {
		pgStatus = "down"
		healthy = false
		if h.logger != nil {
			h.logger.WarnContext(r.Context(), "postgres health check failed",
				slog.String("request_id", RequestIDFromContext(r.Context())),
				slog.String("error", err.Error()),
			)
		}
	}

	redisStatus := "disabled"
	if h.redisPinger != nil {
		if err := h.redisPinger.Ping(ctx); err != nil {
			redisStatus = "down"
			healthy = false
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "redis health check failed",
					slog.String("request_id", RequestIDFromContext(r.Context())),
					slog.String("error", err.Error()),
				)
			}
		} else {
			redisStatus = "up"
		}
	}

	status := "ok"
	httpStatus := http.StatusOK
	if !healthy {
		status = "degraded"
		httpStatus = http.StatusServiceUnavailable
	}

	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(healthResponse{
		Status:   status,
		Postgres: pgStatus,
		Redis:    redisStatus,
	})
}
