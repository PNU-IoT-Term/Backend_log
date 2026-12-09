package api

import (
	"context"
	"net/http"
	"time"
)

const readyzTimeout = 2 * time.Second

// Healthz reports that the process is alive.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Readyz reports 200 when ready() succeeds within readyzTimeout, 503 otherwise.
// It deliberately does not call Loki or Prometheus: an upstream outage should
// surface as 502 on the API, not take log-api out of the Service.
func Readyz(ready func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), readyzTimeout)
			defer cancel()
			if err := ready(ctx); err != nil {
				WriteError(w, http.StatusServiceUnavailable, "not ready")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	}
}
