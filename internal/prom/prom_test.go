package prom

import (
	"strings"
	"testing"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

func testServices(t *testing.T) []config.Service {
	t.Helper()
	svcs, err := config.ParseServices("data-api=^backend-,frontend=^frontend-")
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

func TestBuilderQueries(t *testing.T) {
	svcs := testServices(t)
	b := Builder{Namespace: "devledger", All: svcs}

	lr := func(inner string) string {
		return `label_replace(label_replace(` + inner + `, "logapi_service", "frontend", "pod", ".*(?:^frontend-).*"), "logapi_service", "data-api", "pod", ".*(?:^backend-).*")`
	}
	m := `namespace="devledger",pod=~".*(?:^backend-).*"`

	if got, want := b.Requests(svcs[:1], 300),
		`sum by (logapi_service) (`+lr(`rate(http_server_request_duration_seconds_count{`+m+`}[300s])`)+`) * 60`; got != want {
		t.Errorf("Requests =\n%s\nwant\n%s", got, want)
	}
	if got, want := b.Memory(svcs[:1]),
		`sum by (logapi_service) (`+lr(`container_memory_working_set_bytes{`+m+`,container!="",container!="POD"}`)+`) / 1048576`; got != want {
		t.Errorf("Memory =\n%s\nwant\n%s", got, want)
	}
	if got := b.LatencyP95(svcs, 600); !strings.HasPrefix(got, "histogram_quantile(0.95, sum by (logapi_service, le) (") ||
		!strings.Contains(got, "[600s]") {
		t.Errorf("LatencyP95 = %s", got)
	}
	er := b.ErrorRate(svcs[:1], 300)
	if !strings.Contains(er, `,status=~"5.."}`) || !strings.Contains(er, "> 0)) * 100 or ") {
		t.Errorf("ErrorRate = %s", er)
	}
	if got := b.RestartsTotal(svcs[:1], 3600); got != `sum(increase(kube_pod_container_status_restarts_total{`+m+`}[3600s]))` {
		t.Errorf("RestartsTotal = %s", got)
	}
	if got := b.PodReady(svcs[:1]); got != `kube_pod_status_ready{`+m+`,condition="true"}` {
		t.Errorf("PodReady = %s", got)
	}
	// Every selector is pinned to the namespace.
	for _, q := range []string{b.CPU(svcs, 300), b.PodInfo(svcs), b.PodPhase(svcs), b.PodStartTime(svcs),
		b.PodRestarts(svcs), b.PodLastStarted(svcs), b.PodCPU(svcs), b.PodMemory(svcs),
		b.RequestsIncrease(svcs, 60, true), b.LatencyP95Overall(svcs, 60), b.RestartsByPod(svcs, 60)} {
		if !strings.Contains(q, `{namespace="devledger",pod=~`) {
			t.Errorf("query without namespace matcher: %s", q)
		}
	}
}

func TestBuilderEscapesConfigRegex(t *testing.T) {
	svcs, _ := config.ParseServices(`odd=^a\d"b`)
	got := Builder{Namespace: "devledger", All: svcs}.PodInfo(svcs)
	if got != `kube_pod_info{namespace="devledger",pod=~".*(?:^a\\d\"b).*"}` {
		t.Errorf("PodInfo = %s", got)
	}
}

func f(v float64) *float64 { return &v }

func series(label, value string, start, stepMs int64, vals ...*float64) upstream.Series {
	s := upstream.Series{Labels: map[string]string{label: value}}
	for i, v := range vals {
		s.Points = append(s.Points, upstream.Point{TimeMs: start + int64(i)*stepMs, Value: v})
	}
	return s
}

func TestDetectEvents(t *testing.T) {
	svcs := testServices(t)
	const step = int64(60_000)
	const t0 = int64(1765190000000)
	serviceOf := func(pod string) string {
		for _, s := range svcs {
			if s.Re.MatchString(pod) {
				return s.Name
			}
		}
		return ""
	}

	reqs := []upstream.Series{
		series(ServiceLabel, "data-api", t0, step, f(10), f(10), f(10), f(10), f(10), f(0.5), f(0.5), f(0.5)),
	}
	rates := []upstream.Series{
		// 4 high points → one event; then 3 high points with too few requests → none.
		series(ServiceLabel, "data-api", t0, step, f(20), f(88), f(30), f(6), f(1), f(50), f(50), f(50)),
		// Two high points only → none.
		series(ServiceLabel, "frontend", t0, step, f(90), f(90), f(0)),
	}
	lat := []upstream.Series{
		// nil breaks the run: 2 + 3 → one event of 3 points.
		series(ServiceLabel, "data-api", t0, step, f(1500), f(1500), nil, f(1200), f(1100), f(1001), f(900)),
	}
	restarts := []upstream.Series{
		series("pod", "backend-7c9d8f6b5-x2k9q", t0, step, f(0), f(0), f(1), f(0)),
		series("pod", "unrelated-pod", t0, step, f(3)),
	}

	got := detectEvents(svcs, serviceOf, step, reqs, rates, lat, restarts)
	want := []Event{
		{ID: "lat-data-api-1765190180000", Severity: "warning", Kind: "latency", Service: "data-api",
			Title: "응답 지연", Detail: "응답 시간 p95가 1초를 넘음", Start: t0 + 3*step, End: t0 + 6*step},
		{ID: "restart-backend-7c9d8f6b5-x2k9q-1765190060000", Severity: "warning", Kind: "restart", Service: "data-api",
			Title: "파드 재시작", Detail: "backend-7c9d8f6b5-x2k9q", Start: t0 + step, End: t0 + 2*step},
		{ID: "err-data-api-1765190000000", Severity: "critical", Kind: "error_rate", Service: "data-api",
			Title: "에러율 급증", Detail: "5xx 비율 최고 88% (기준 5%)", Start: t0, End: t0 + 4*step},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d events: %+v", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d =\n%+v\nwant\n%+v", i, got[i], want[i])
		}
	}

	// Unselected services are dropped.
	if got := detectEvents(svcs[1:], serviceOf, step, reqs, rates, lat, restarts); len(got) != 0 {
		t.Errorf("frontend-only events = %+v", got)
	}
}

func TestRunsRequireContiguousPoints(t *testing.T) {
	pts := []upstream.Point{{TimeMs: 0, Value: f(1)}, {TimeMs: 60, Value: f(1)}, {TimeMs: 180, Value: f(1)}, {TimeMs: 240, Value: f(1)}, {TimeMs: 300, Value: f(1)}}
	got := runs(pts, 60, func(upstream.Point) bool { return true })
	if len(got) != 1 || got[0][0].TimeMs != 180 || len(got[0]) != 3 {
		t.Errorf("runs = %+v", got)
	}
}
