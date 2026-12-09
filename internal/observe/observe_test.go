package observe_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
	"github.com/PNU-IoT-Term/Backend_log/internal/observe"
)

func TestMiddlewareLogsAndMeasures(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(observe.ContextHandler{Handler: slog.NewJSONHandler(&buf, nil)})
	m := observe.NewMetrics()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/logs/v1/entries", func(w http.ResponseWriter, r *http.Request) {
		logger.ErrorContext(r.Context(), "upstream request failed")
		w.WriteHeader(http.StatusBadGateway)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {})
	mux.Handle("GET /metrics", m.Handler())
	h := observe.Middleware(logger, m, mux)

	req := httptest.NewRequest(http.MethodGet, "/api/logs/v1/entries?q=secret", nil)
	req.Header.Set(observe.HeaderRequestID, "rid-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get(observe.HeaderRequestID) != "rid-123" {
		t.Errorf("request id header = %q", rec.Header().Get(observe.HeaderRequestID))
	}

	// Probes are not logged.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("log lines = %q", lines)
	}
	var errLine, reqLine map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &errLine)
	_ = json.Unmarshal([]byte(lines[1]), &reqLine)
	if errLine["request_id"] != "rid-123" {
		t.Errorf("handler log missing request_id: %s", lines[0])
	}
	if reqLine["msg"] != "request completed" || reqLine["level"] != "ERROR" || reqLine["request_id"] != "rid-123" ||
		reqLine["method"] != "GET" || reqLine["path"] != "/api/logs/v1/entries" || reqLine["status"] != float64(502) {
		t.Errorf("request log = %s", lines[1])
	}
	if _, ok := reqLine["latency_ms"]; !ok || strings.Contains(lines[1], "secret") {
		t.Errorf("request log must have latency_ms and no query string: %s", lines[1])
	}

	// The line we print is exactly what the normalizer reads back.
	p := normalize.Line(lines[1], "")
	if p.Level != "error" || p.Message != "request completed" || p.Fields["request_id"] != "rid-123" || p.Fields["status"] != int64(502) {
		t.Errorf("normalized = %+v", p)
	}

	// Invalid incoming ids are replaced.
	bad := httptest.NewRequest(http.MethodGet, "/api/logs/v1/entries", nil)
	bad.Header.Set(observe.HeaderRequestID, "bad id with spaces")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, bad)
	if id := rec.Header().Get(observe.HeaderRequestID); id == "" || strings.Contains(id, " ") {
		t.Errorf("generated id = %q", id)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `http_server_request_duration_seconds_count{method="GET",route="GET /api/logs/v1/entries",status="502"} 2`) {
		t.Errorf("metrics missing route-labelled histogram:\n%s", grep(body, "http_server_request"))
	}
	if !strings.Contains(body, "go_goroutines") {
		t.Error("Go runtime metrics missing")
	}
}

func grep(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
