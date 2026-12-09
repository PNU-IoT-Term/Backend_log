// Package api serves the admin log and metric endpoints the frontend uses.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/PNU-IoT-Term/Backend_log/internal/auth"
	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/loki"
	"github.com/PNU-IoT-Term/Backend_log/internal/prom"
)

// LogStore is what the log handlers need from LokiStack.
type LogStore interface {
	Entries(ctx context.Context, f loki.Filter, limit int, cur *loki.Cursor) ([]loki.Entry, *loki.Cursor, error)
	ErrorEntries(ctx context.Context, f loki.Filter, maxLines int) ([]loki.Entry, error)
	Counts(ctx context.Context, f loki.Filter) (loki.LevelCounts, error)
	Buckets(ctx context.Context, f loki.Filter, firstMs, stepMs int64, n int) ([]loki.LevelCounts, error)
}

// MetricStore is what the metric handlers need from Thanos Querier.
type MetricStore interface {
	Series(ctx context.Context, svcs []config.Service, firstMs, stepMs int64, n int) (prom.SeriesSet, error)
	Summary(ctx context.Context, svcs []config.Service, fromMs, toMs int64) (*prom.Summary, error)
	Events(ctx context.Context, svcs []config.Service, fromMs, toMs int64) ([]prom.Event, error)
	Pods(ctx context.Context, svcs []config.Service) ([]prom.Pod, error)
}

// Deps are the handlers' explicit dependencies.
type Deps struct {
	Services  []config.Service
	Namespace string
	Logs      LogStore
	Metrics   MetricStore
	Auth      auth.Middleware
	// Ready reports whether the server can call upstreams (token readable).
	Ready  func(ctx context.Context) error
	Logger *slog.Logger
	// Budget bounds the total time one API request may spend upstream.
	Budget time.Duration
}

// Register mounts the probes and all API routes on mux.
func Register(mux *http.ServeMux, d Deps) {
	mux.HandleFunc("GET /healthz", Healthz)
	mux.HandleFunc("GET /readyz", Readyz(d.Ready))

	h := &handlers{d: d}
	protect := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth(h.withBudget(fn)))
	}
	protect("GET /api/logs/v1/services", h.listServices)
	protect("GET /api/logs/v1/entries", h.listEntries)
	protect("GET /api/logs/v1/stats", h.logStats)
	protect("GET /api/metrics/v1/query", h.metricQuery)
	protect("GET /api/metrics/v1/events", h.metricEvents)
	protect("GET /api/metrics/v1/pods", h.pods)
}

type handlers struct{ d Deps }

func (h *handlers) withBudget(fn http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.d.Budget > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), h.d.Budget)
			defer cancel()
			r = r.WithContext(ctx)
		}
		fn(w, r)
	})
}

func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	writeError(w, r, h.d.Logger, err)
}
