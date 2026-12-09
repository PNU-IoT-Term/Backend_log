package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PNU-IoT-Term/Backend_log/internal/api"
	"github.com/PNU-IoT-Term/Backend_log/internal/auth"
	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/loki"
	"github.com/PNU-IoT-Term/Backend_log/internal/prom"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const (
	from = int64(1765198800000) // aligned to 10 minutes
	to   = from + 2*60*60*1000
	step = int64(600_000)
)

type env struct {
	timeout time.Duration
	auth    auth.Middleware
	loki    http.Handler
	prom    http.Handler
}

func services(t *testing.T) []config.Service {
	t.Helper()
	svcs, err := config.ParseServices("data-api=^backend-,frontend=^frontend-,log-api=^log-api-")
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

func newAPI(t *testing.T, e env) *httptest.Server {
	t.Helper()
	if e.loki == nil {
		e.loki = fakeLoki(t)
	}
	if e.prom == nil {
		e.prom = fakeProm(t)
	}
	if e.auth == nil {
		e.auth = auth.None()
	}
	if e.timeout == 0 {
		e.timeout = 5 * time.Second
	}
	lokiSrv := httptest.NewServer(e.loki)
	promSrv := httptest.NewServer(e.prom)
	t.Cleanup(lokiSrv.Close)
	t.Cleanup(promSrv.Close)

	svcs := services(t)
	tok := upstream.StaticToken("sa-token")
	lokiUp := upstream.New(upstream.Options{Name: upstream.Loki, BaseURL: lokiSrv.URL, Token: tok, Timeout: e.timeout})
	promUp := upstream.New(upstream.Options{Name: upstream.Prometheus, BaseURL: promSrv.URL, Token: tok, Timeout: e.timeout,
		Query: url.Values{"namespace": {"devledger"}}})

	mux := http.NewServeMux()
	api.Register(mux, api.Deps{
		Services:  svcs,
		Namespace: "devledger",
		Logs:      loki.New(lokiUp, loki.ViaQ, "devledger", svcs, nil),
		Metrics:   prom.New(promUp, "devledger", svcs, nil),
		Auth:      e.auth,
		Logger:    discardLogger(),
		Budget:    2 * e.timeout,
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, srv *httptest.Server, path string, header ...string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type = %q", path, ct)
	}
	return resp.StatusCode, body
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

func window() string {
	return fmt.Sprintf("from=%d&to=%d", from, to)
}

// ── Loki fake ─────────────────────────────────────────────────

func requireToken(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer sa-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func writeQuery(w http.ResponseWriter, resultType string, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success",
		"data":   map[string]any{"resultType": resultType, "result": result},
	})
}

func fakeLoki(t *testing.T) http.Handler {
	t.Helper()
	podLabels := func(pod string) map[string]string {
		return map[string]string{"kubernetes_namespace_name": "devledger", "kubernetes_pod_name": pod}
	}
	ns := func(ms int64) string { return strconv.FormatInt(ms*1e6, 10) }
	streams := []map[string]any{
		{"stream": podLabels("backend-7c9d8f6b5-x2k9q"), "values": [][2]string{
			{ns(from + 3000), `{"time":"x","level":"ERROR","msg":"failed to query documents","request_id":"d3efcebd2216","method":"GET","path":"/api/v1/documents","status":500,"latency_ms":24}`},
			{ns(from + 2000), `{"level":"ERROR","msg":"failed to query documents","request_id":"aaa"}`},
			{ns(from + 1000), `{"level":"INFO","msg":"request completed","request_id":"bbb"}`},
		}},
		{"stream": podLabels("frontend-5f6c7d9b8-qwl2s"), "values": [][2]string{
			{ns(from + 2500), `10.0.0.1 - - [08/Dec/2026:10:00:00 +0000] "GET /missing HTTP/1.1" 404 10 "-" "curl/8"`},
		}},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireToken(w, r) {
			return
		}
		q := r.URL.Query()
		query := q.Get("query")
		if !strings.Contains(query, `kubernetes_namespace_name="devledger"`) {
			t.Errorf("LogQL without namespace: %s", query)
		}
		switch {
		case r.URL.Path == "/loki/api/v1/query":
			writeQuery(w, "vector", []map[string]any{
				{"metric": map[string]string{"app_level": "ERROR"}, "value": []any{float64(to) / 1000, "2"}},
				{"metric": map[string]string{"app_status": "404"}, "value": []any{float64(to) / 1000, "1"}},
				{"metric": map[string]string{"app_level": "INFO"}, "value": []any{float64(to) / 1000, "1"}},
			})
		case r.URL.Path == "/loki/api/v1/query_range" && q.Get("step") != "":
			// One point at the end of the first bucket.
			writeQuery(w, "matrix", []map[string]any{
				{"metric": map[string]string{"app_level": "error"}, "values": [][]any{{float64(from+step) / 1000, "2"}}},
				{"metric": map[string]string{"env_level": "warning"}, "values": [][]any{{float64(from+2*step) / 1000, "1"}}},
			})
		case r.URL.Path == "/loki/api/v1/query_range":
			writeQuery(w, "streams", streams)
		default:
			http.NotFound(w, r)
		}
	})
}

// ── Prometheus fake ───────────────────────────────────────────

func fakeProm(t *testing.T) http.Handler {
	t.Helper()
	vec := func(labels map[string]string, v string) map[string]any {
		return map[string]any{"metric": labels, "value": []any{1765200000.0, v}}
	}
	pod := map[string]string{"namespace": "devledger", "pod": "backend-7c9d8f6b5-x2k9q"}
	svc := func(name string) map[string]string { return map[string]string{prom.ServiceLabel: name} }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireToken(w, r) {
			return
		}
		q := r.URL.Query()
		if q.Get("namespace") != "devledger" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		query := q.Get("query")
		if !strings.Contains(query, `namespace="devledger"`) {
			t.Errorf("PromQL without namespace: %s", query)
		}
		if r.URL.Path == "/api/v1/query_range" {
			start, _ := strconv.ParseFloat(q.Get("start"), 64)
			end, _ := strconv.ParseFloat(q.Get("end"), 64)
			stepSec, _ := strconv.ParseFloat(q.Get("step"), 64)
			if strings.HasPrefix(query, "sum by (pod) (increase(kube_pod_container_status_restarts_total") {
				writeQuery(w, "matrix", []map[string]any{{"metric": map[string]string{"pod": "backend-7c9d8f6b5-x2k9q"},
					"values": [][]any{{start + stepSec, "1"}}}})
				return
			}
			val := "1.5"
			if strings.Contains(query, "histogram_quantile") {
				val = "NaN"
			}
			var values [][]any
			for ts := start; ts <= end; ts += stepSec {
				values = append(values, []any{ts, val})
			}
			writeQuery(w, "matrix", []map[string]any{{"metric": svc("data-api"), "values": values}})
			return
		}
		// Instant queries. The "previous" window (time=from) has no data.
		if q.Get("time") == strconv.FormatFloat(float64(from)/1000, 'f', 3, 64) {
			writeQuery(w, "vector", []any{})
			return
		}
		var res []map[string]any
		switch {
		case strings.Contains(query, "kube_pod_info"):
			res = append(res, vec(pod, "1"), vec(map[string]string{"pod": "unrelated-1"}, "1"))
		case strings.Contains(query, "kube_pod_status_phase"):
			res = append(res, vec(map[string]string{"pod": pod["pod"], "phase": "Running"}, "1"))
		case strings.Contains(query, "kube_pod_status_ready"):
			res = append(res, vec(pod, "1"))
		case strings.Contains(query, "kube_pod_start_time"):
			res = append(res, vec(pod, "1764400000"))
		case strings.Contains(query, "kube_pod_container_state_started"):
			res = append(res, vec(pod, "1765190540"))
		case strings.HasPrefix(query, "sum by (pod) (kube_pod_container_status_restarts_total"):
			res = append(res, vec(pod, "2"))
		case strings.HasPrefix(query, "sum by (pod) (rate(container_cpu"):
			res = append(res, vec(pod, "38.4"))
		case strings.HasPrefix(query, "sum by (pod) (container_memory"):
			res = append(res, vec(pod, "159.2"))
		case strings.HasPrefix(query, "sum(increase(kube_pod_container_status_restarts_total"):
			res = append(res, vec(map[string]string{}, "2"))
		case strings.HasPrefix(query, "histogram_quantile(0.95, sum by (le)"):
			res = append(res, vec(map[string]string{}, "66.04"))
		case strings.Contains(query, `status=~"5.."`):
			res = append(res, vec(svc("data-api"), "3"))
		case strings.Contains(query, "increase(http_server_request_duration_seconds_count"):
			res = append(res, vec(svc("data-api"), "120"), vec(svc("frontend"), "999"))
		}
		writeQuery(w, "vector", res)
	})
}

// ── tests ─────────────────────────────────────────────────────

func TestServices(t *testing.T) {
	srv := newAPI(t, env{})
	code, body := get(t, srv, "/api/logs/v1/services")
	if code != 200 || strings.TrimSpace(string(body)) != `["data-api","frontend","log-api"]` {
		t.Fatalf("%d %s", code, body)
	}
}

func TestEntries(t *testing.T) {
	srv := newAPI(t, env{})
	code, body := get(t, srv, "/api/logs/v1/entries?"+window()+"&limit=2")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	type entry struct {
		ID, Level, Service, Namespace, Pod, Message, Raw string
		TS                                               int64
		Fields                                           map[string]any
	}
	resp := decode[struct {
		Entries    []entry `json:"entries"`
		NextCursor *string `json:"nextCursor"`
		Total      int64   `json:"total"`
	}](t, body)
	if resp.Total != 4 || len(resp.Entries) != 2 || resp.NextCursor == nil {
		t.Fatalf("resp = %s", body)
	}
	e := resp.Entries[0]
	if e.TS != from+3000 || e.Level != "error" || e.Service != "data-api" || e.Namespace != "devledger" ||
		e.Pod != "backend-7c9d8f6b5-x2k9q" || e.Message != "failed to query documents" ||
		!strings.HasPrefix(e.ID, strconv.FormatInt((from+3000)*1e6, 10)+"-") ||
		e.Fields["request_id"] != "d3efcebd2216" || e.Fields["status"] != float64(500) || e.Fields["path"] != "/api/v1/documents" ||
		!strings.HasPrefix(e.Raw, `{"time":"x","level":"ERROR"`) {
		t.Errorf("entry 0 = %+v", e)
	}
	if _, ok := e.Fields["time"]; ok {
		t.Error("time key must not be copied into fields")
	}
	if f := resp.Entries[1]; f.Service != "frontend" || f.Level != "warn" || f.Message != "GET /missing 404" {
		t.Errorf("entry 1 = %+v", f)
	}
	if !strings.Contains(string(body), `"nextCursor":"`) {
		t.Error("nextCursor must be a string")
	}

	// Next page continues without repeating.
	code, body = get(t, srv, "/api/logs/v1/entries?"+window()+"&limit=10&cursor="+url.QueryEscape(*resp.NextCursor))
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	page := decode[map[string]any](t, body)
	entries := page["entries"].([]any)
	if len(entries) != 2 || page["nextCursor"] != nil {
		t.Fatalf("page 2 = %s", body)
	}
	if msg := entries[1].(map[string]any)["message"]; msg != "request completed" {
		t.Errorf("last entry = %v", msg)
	}

	// Level filter applies to entries and total.
	code, body = get(t, srv, "/api/logs/v1/entries?"+window()+"&levels=error")
	page = decode[map[string]any](t, body)
	if code != 200 || page["total"] != float64(2) || len(page["entries"].([]any)) != 2 {
		t.Errorf("levels=error → %d %s", code, body)
	}

	// Empty result is [] with fields {} never null.
	code, body = get(t, srv, "/api/logs/v1/entries?"+window()+"&levels=debug")
	if code != 200 || !strings.Contains(string(body), `"entries":[]`) || !strings.Contains(string(body), `"total":0`) {
		t.Errorf("levels=debug → %d %s", code, body)
	}
}

func TestStats(t *testing.T) {
	srv := newAPI(t, env{})
	code, body := get(t, srv, "/api/logs/v1/stats?"+window()+"&step="+strconv.FormatInt(step, 10))
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	type bucket struct{ Start, Error, Warn, Info, Debug int64 }
	resp := decode[struct {
		Step      int64
		Buckets   []bucket
		Totals    struct{ Total, Error, Warn, Info, Debug int64 }
		TopErrors []struct {
			Service, Message string
			Count, LastTs    int64
		}
	}](t, body)
	if resp.Step != step || len(resp.Buckets) != 12 {
		t.Fatalf("step=%d buckets=%d", resp.Step, len(resp.Buckets))
	}
	for i, b := range resp.Buckets {
		if b.Start != from+int64(i)*step {
			t.Errorf("bucket %d start = %d", i, b.Start)
		}
	}
	if b := resp.Buckets[0]; b.Error != 2 || b.Warn != 0 {
		t.Errorf("bucket 0 = %+v", b)
	}
	if b := resp.Buckets[1]; b.Warn != 1 || b.Error != 0 {
		t.Errorf("bucket 1 = %+v", b)
	}
	if tt := resp.Totals; tt.Total != 4 || tt.Error != 2 || tt.Warn != 1 || tt.Info != 1 || tt.Debug != 0 {
		t.Errorf("totals = %+v", tt)
	}
	if len(resp.TopErrors) != 1 || resp.TopErrors[0].Count != 2 || resp.TopErrors[0].LastTs != from+3000 ||
		resp.TopErrors[0].Service != "data-api" || resp.TopErrors[0].Message != "failed to query documents" {
		t.Errorf("topErrors = %+v", resp.TopErrors)
	}

	// Without step the frontend's rule applies (2h → 10 min); excluded levels are zero.
	code, body = get(t, srv, "/api/logs/v1/stats?"+window()+"&levels=warn")
	m := decode[map[string]any](t, body)
	if code != 200 || m["step"] != float64(step) || !strings.Contains(string(body), `"topErrors":[]`) ||
		m["totals"].(map[string]any)["error"] != float64(0) || m["totals"].(map[string]any)["total"] != float64(1) {
		t.Errorf("levels=warn → %d %s", code, body)
	}
}

func TestMetricsQuery(t *testing.T) {
	srv := newAPI(t, env{})
	code, body := get(t, srv, "/api/metrics/v1/query?"+window()+"&services=data-api&step=600000")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	resp := decode[struct {
		Step   int64
		Series map[string][]struct {
			Start  int64
			Values map[string]*float64
		}
		Summary *struct {
			RequestsPerMin, ErrorRate float64
			LatencyP95                *float64
			Restarts                  int64
		}
		Previous *struct{}
	}](t, body)
	if resp.Step != step || len(resp.Series) != 5 {
		t.Fatalf("resp = %s", body)
	}
	for _, k := range []string{"requests", "errorRate", "latencyP95", "cpu", "memory"} {
		pts := resp.Series[k]
		if len(pts) != 12 || pts[0].Start != from || pts[11].Start != from+11*step {
			t.Errorf("%s: %d points", k, len(pts))
			continue
		}
		if len(pts[0].Values) != 1 {
			t.Errorf("%s values must hold only the requested service: %v", k, pts[0].Values)
		}
		v := pts[3].Values["data-api"]
		if k == "latencyP95" {
			if v != nil {
				t.Errorf("NaN must become null, got %v", *v)
			}
		} else if v == nil || *v != 1.5 {
			t.Errorf("%s value = %v", k, v)
		}
	}
	s := resp.Summary
	if s == nil || s.RequestsPerMin != 1 || s.ErrorRate != 2.5 || s.LatencyP95 == nil || *s.LatencyP95 != 66 || s.Restarts != 2 {
		t.Errorf("summary = %s", body)
	}
	if resp.Previous != nil || !strings.Contains(string(body), `"previous":null`) {
		t.Errorf("previous must be null: %s", body)
	}
}

func TestMetricEventsAndPods(t *testing.T) {
	srv := newAPI(t, env{})
	code, body := get(t, srv, "/api/metrics/v1/events?"+window())
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	events := decode[[]prom.Event](t, body)
	if len(events) != 1 || events[0].Kind != "restart" || events[0].Service != "data-api" ||
		events[0].Detail != "backend-7c9d8f6b5-x2k9q" || events[0].End-events[0].Start != 60_000 || events[0].Title != "파드 재시작" {
		t.Errorf("events = %s", body)
	}

	code, body = get(t, srv, "/api/metrics/v1/pods")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	want := `[{"name":"backend-7c9d8f6b5-x2k9q","service":"data-api","phase":"Running","ready":true,"restarts":2,` +
		`"lastRestartTs":1765190540000,"startedAt":1764400000000,"cpuMillicores":38,"memoryMiB":159}]`
	if strings.TrimSpace(string(body)) != want {
		t.Errorf("pods =\n%s\nwant\n%s", body, want)
	}

	// No pods for a service → [] not null.
	code, body = get(t, srv, "/api/metrics/v1/pods?services=frontend")
	if code != 200 || strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("frontend pods = %d %s", code, body)
	}
}

func TestValidation(t *testing.T) {
	srv := newAPI(t, env{})
	long := strings.Repeat("가", 201)
	tests := []string{
		"/api/logs/v1/entries",
		"/api/logs/v1/entries?from=abc&to=1",
		fmt.Sprintf("/api/logs/v1/entries?from=%d&to=%d", to, from),
		fmt.Sprintf("/api/logs/v1/entries?from=%d&to=%d", from, from),
		fmt.Sprintf("/api/logs/v1/entries?from=%d&to=%d", from, from+api.MaxRangeMs+1),
		"/api/logs/v1/entries?" + window() + "&services=data-api,nope",
		"/api/logs/v1/entries?" + window() + "&levels=fatal",
		"/api/logs/v1/entries?" + window() + "&q=" + url.QueryEscape(long),
		"/api/logs/v1/entries?" + window() + "&request_id=" + url.QueryEscape(`a"b`),
		"/api/logs/v1/entries?" + window() + "&request_id=" + strings.Repeat("a", 65),
		"/api/logs/v1/entries?" + window() + "&limit=0",
		"/api/logs/v1/entries?" + window() + "&limit=501",
		"/api/logs/v1/entries?" + window() + "&cursor=garbage",
		"/api/logs/v1/entries?" + window() + "&cursor=" + loki.Cursor{TsNs: (to + 1) * 1e6, N: 1}.Encode(),
		"/api/logs/v1/stats?" + window() + "&step=1500",
		fmt.Sprintf("/api/logs/v1/stats?from=%d&to=%d&step=1000", from, from+7*24*60*60*1000),
		"/api/metrics/v1/query?" + window() + "&step=-1",
		"/api/metrics/v1/events?from=1",
		"/api/metrics/v1/pods?services=" + url.QueryEscape("<script>"),
	}
	for _, path := range tests {
		code, body := get(t, srv, path)
		msg := decode[map[string]string](t, body)["error"]
		if code != http.StatusBadRequest || msg == "" {
			t.Errorf("%s → %d %s", path, code, body)
		}
	}
	// Exactly 7 days + 1 minute is allowed; 200 characters of search are allowed.
	ok := []string{
		fmt.Sprintf("/api/logs/v1/entries?from=%d&to=%d", from, from+api.MaxRangeMs),
		"/api/logs/v1/entries?" + window() + "&q=" + url.QueryEscape(strings.Repeat("가", 200)),
	}
	for _, path := range ok {
		if code, body := get(t, srv, path); code != 200 {
			t.Errorf("%s → %d %s", path, code, body)
		}
	}
}

func TestUpstreamFailures(t *testing.T) {
	failing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal secret detail", http.StatusInternalServerError)
	})
	forbidden := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	})

	tests := []struct {
		name string
		e    env
		path string
		code int
		msg  string
	}{
		{"loki 500", env{loki: failing}, "/api/logs/v1/entries?" + window(), 502, "로그 저장소에서"},
		{"loki 403", env{loki: forbidden}, "/api/logs/v1/stats?" + window(), 502, "권한"},
		{"loki slow", env{loki: slow, timeout: 100 * time.Millisecond}, "/api/logs/v1/entries?" + window(), 504, "제때"},
		{"prom 500", env{prom: failing}, "/api/metrics/v1/pods", 502, "지표 저장소에서"},
		{"prom slow", env{prom: slow, timeout: 100 * time.Millisecond}, "/api/metrics/v1/query?" + window(), 504, "지표 저장소가"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAPI(t, tc.e)
			code, body := get(t, srv, tc.path)
			msg := decode[map[string]string](t, body)["error"]
			if code != tc.code || !strings.Contains(msg, tc.msg) || strings.Contains(string(body), "secret") {
				t.Errorf("%d %s", code, body)
			}
		})
	}
}

func TestAuthJWT(t *testing.T) {
	secret := []byte(strings.Repeat("k", 32))
	srv := newAPI(t, env{auth: auth.JWT(auth.HS256{Secret: secret}, api.WriteError)})
	exp := time.Now().Add(time.Hour).Unix()

	if code, _ := get(t, srv, "/api/logs/v1/services"); code != http.StatusUnauthorized {
		t.Errorf("no token → %d", code)
	}
	user := auth.SignHS256(secret, auth.Claims{Role: "user", Expiry: exp})
	if code, _ := get(t, srv, "/api/metrics/v1/pods", "Authorization", "Bearer "+user); code != http.StatusForbidden {
		t.Errorf("user → %d", code)
	}
	admin := auth.SignHS256(secret, auth.Claims{Role: "admin", Expiry: exp})
	if code, body := get(t, srv, "/api/logs/v1/services", "Authorization", "Bearer "+admin); code != http.StatusOK {
		t.Errorf("admin → %d %s", code, body)
	}
	// Probes stay open.
	for _, p := range []string{"/healthz", "/readyz"} {
		if code, _ := get(t, srv, p); code != http.StatusOK {
			t.Errorf("%s → %d", p, code)
		}
	}
}
