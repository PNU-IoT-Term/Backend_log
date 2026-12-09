// Package prom queries Thanos Querier (tenancy port) and shapes metrics,
// summaries, alert-like events and pod states for the admin page.
package prom

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"slices"
	"strconv"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const (
	pathQuery      = "/api/v1/query"
	pathQueryRange = "/api/v1/query_range"

	minWindowSec = 300 // rate windows are at least 5m
	dayMs        = 24 * 60 * 60 * 1000
	maxEvents    = 50

	errorRateThreshold = 5.0    // percent
	minRequestsPerMin  = 1.0    // ignore error spikes on near-idle services
	latencyThresholdMs = 1000.0 // p95
	minRunPoints       = 3
)

// Point is one bucket of a metric chart.
type Point struct {
	Start  int64               `json:"start"`
	Values map[string]*float64 `json:"values"`
}

// SeriesSet holds the chart series; every slice shares the same starts.
type SeriesSet struct {
	Requests   []Point `json:"requests"`
	ErrorRate  []Point `json:"errorRate"`
	LatencyP95 []Point `json:"latencyP95"`
	CPU        []Point `json:"cpu"`
	Memory     []Point `json:"memory"`
}

// Summary is the whole-range figure set.
type Summary struct {
	RequestsPerMin float64  `json:"requestsPerMin"`
	ErrorRate      float64  `json:"errorRate"`
	LatencyP95     *float64 `json:"latencyP95"`
	Restarts       int64    `json:"restarts"`
}

// Event is a range in which an alert-like rule fired.
type Event struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Kind     string `json:"kind"`
	Service  string `json:"service"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Start    int64  `json:"start"`
	End      int64  `json:"end"`
}

// Pod is the current state of one pod.
type Pod struct {
	Name          string   `json:"name"`
	Service       string   `json:"service"`
	Phase         string   `json:"phase"`
	Ready         bool     `json:"ready"`
	Restarts      int64    `json:"restarts"`
	LastRestartTs *int64   `json:"lastRestartTs"`
	StartedAt     *int64   `json:"startedAt"`
	CPUMillicores *float64 `json:"cpuMillicores"`
	MemoryMiB     *float64 `json:"memoryMiB"`
}

// Client queries Thanos Querier.
type Client struct {
	up       *upstream.Client
	b        Builder
	services []config.Service
	logger   *slog.Logger
}

// New returns a Client. The upstream client must already add namespace= to
// every request (Thanos tenancy port).
func New(up *upstream.Client, namespace string, services []config.Service, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Client{up: up, b: Builder{Namespace: namespace, All: services}, services: services, logger: logger}
}

// Builder exposes the query builder (for tests).
func (c *Client) Builder() Builder { return c.b }

// Series returns n chart points per metric starting at firstMs.
func (c *Client) Series(ctx context.Context, svcs []config.Service, firstMs, stepMs int64, n int) (SeriesSet, error) {
	w := max(int64(minWindowSec), stepMs/1000)
	queries := []string{
		c.b.Requests(svcs, w),
		c.b.ErrorRate(svcs, w),
		c.b.LatencyP95(svcs, w),
		c.b.CPU(svcs, w),
		c.b.Memory(svcs),
	}
	results := make([][]upstream.Series, len(queries))
	fns := make([]func() error, len(queries))
	endMs := firstMs + int64(n-1)*stepMs
	for i, q := range queries {
		fns[i] = func() (err error) {
			results[i], err = c.rangeQuery(ctx, q, firstMs, endMs, stepMs)
			return err
		}
	}
	if err := upstream.RunAll(upstream.MaxParallel, fns...); err != nil {
		return SeriesSet{}, err
	}
	toPoints := func(series []upstream.Series) []Point {
		pts := make([]Point, n)
		for i := range pts {
			vals := make(map[string]*float64, len(svcs))
			for _, s := range svcs {
				vals[s.Name] = nil
			}
			pts[i] = Point{Start: firstMs + int64(i)*stepMs, Values: vals}
		}
		for _, s := range series {
			name := s.Labels[ServiceLabel]
			if !hasService(svcs, name) {
				continue
			}
			for _, p := range s.Points {
				off := p.TimeMs - firstMs
				if off < 0 || off%stepMs != 0 || off/stepMs >= int64(n) {
					continue
				}
				pts[off/stepMs].Values[name] = round(p.Value, 3)
			}
		}
		return pts
	}
	return SeriesSet{
		Requests:   toPoints(results[0]),
		ErrorRate:  toPoints(results[1]),
		LatencyP95: toPoints(results[2]),
		CPU:        toPoints(results[3]),
		Memory:     toPoints(results[4]),
	}, nil
}

// Summary returns figures for [fromMs, toMs), or nil when there is no data.
func (c *Client) Summary(ctx context.Context, svcs []config.Service, fromMs, toMs int64) (*Summary, error) {
	rangeSec := (toMs - fromMs + 999) / 1000
	var all, errs, p95, restarts []upstream.Series
	err := upstream.RunAll(upstream.MaxParallel,
		func() (err error) {
			all, err = c.instant(ctx, c.b.RequestsIncrease(svcs, rangeSec, false), toMs)
			return
		},
		func() (err error) {
			errs, err = c.instant(ctx, c.b.RequestsIncrease(svcs, rangeSec, true), toMs)
			return
		},
		func() (err error) { p95, err = c.instant(ctx, c.b.LatencyP95Overall(svcs, rangeSec), toMs); return },
		func() (err error) { restarts, err = c.instant(ctx, c.b.RestartsTotal(svcs, rangeSec), toMs); return },
	)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 && len(errs) == 0 && len(p95) == 0 && len(restarts) == 0 {
		return nil, nil
	}
	total := sumSelected(all, svcs)
	failed := sumSelected(errs, svcs)
	s := &Summary{}
	if minutes := float64(rangeSec) / 60; minutes > 0 {
		s.RequestsPerMin = roundF(total/minutes, 3)
	}
	if total > 0 {
		s.ErrorRate = roundF(failed/total*100, 3)
	}
	if v := first(p95); v != nil {
		s.LatencyP95 = round(v, 1)
	}
	if v := first(restarts); v != nil {
		s.Restarts = int64(math.Round(*v))
	}
	return s, nil
}

// Events finds error-rate spikes, slow periods and pod restarts, newest first.
func (c *Client) Events(ctx context.Context, svcs []config.Service, fromMs, toMs int64) ([]Event, error) {
	stepMs := int64(60_000)
	if toMs-fromMs > dayMs {
		stepMs = 300_000
	}
	startMs := (fromMs / stepMs) * stepMs
	endMs := toMs
	var reqs, rates, lat, restarts []upstream.Series
	err := upstream.RunAll(upstream.MaxParallel,
		func() (err error) {
			reqs, err = c.rangeQuery(ctx, c.b.Requests(svcs, minWindowSec), startMs, endMs, stepMs)
			return
		},
		func() (err error) {
			rates, err = c.rangeQuery(ctx, c.b.ErrorRate(svcs, minWindowSec), startMs, endMs, stepMs)
			return
		},
		func() (err error) {
			lat, err = c.rangeQuery(ctx, c.b.LatencyP95(svcs, minWindowSec), startMs, endMs, stepMs)
			return
		},
		func() (err error) {
			restarts, err = c.rangeQuery(ctx, c.b.RestartsByPod(svcs, stepMs/1000), startMs, endMs, stepMs)
			return
		},
	)
	if err != nil {
		return nil, err
	}
	return detectEvents(svcs, c.serviceOf, stepMs, reqs, rates, lat, restarts), nil
}

// detectEvents applies the rules to already-fetched range results.
func detectEvents(svcs []config.Service, serviceOf func(string) string, stepMs int64,
	reqs, rates, lat, restarts []upstream.Series,
) []Event {
	var out []Event
	reqBySvc := map[string]map[int64]float64{}
	for name, pts := range pointsBy(reqs, ServiceLabel) {
		m := make(map[int64]float64, len(pts))
		for _, p := range pts {
			if p.Value != nil {
				m[p.TimeMs] = *p.Value
			}
		}
		reqBySvc[name] = m
	}
	for name, pts := range pointsBy(rates, ServiceLabel) {
		if !hasService(svcs, name) {
			continue
		}
		reqAt := reqBySvc[name]
		for _, run := range runs(pts, stepMs, func(p upstream.Point) bool {
			r, ok := reqAt[p.TimeMs]
			return *p.Value > errorRateThreshold && ok && r >= minRequestsPerMin
		}) {
			peak := 0.0
			for _, p := range run {
				peak = math.Max(peak, *p.Value)
			}
			start := run[0].TimeMs
			out = append(out, Event{
				ID: fmt.Sprintf("err-%s-%d", name, start), Severity: "critical", Kind: "error_rate", Service: name,
				Title: "에러율 급증", Detail: fmt.Sprintf("5xx 비율 최고 %.0f%% (기준 %.0f%%)", peak, errorRateThreshold),
				Start: start, End: run[len(run)-1].TimeMs + stepMs,
			})
		}
	}
	for name, pts := range pointsBy(lat, ServiceLabel) {
		if !hasService(svcs, name) {
			continue
		}
		for _, run := range runs(pts, stepMs, func(p upstream.Point) bool { return *p.Value > latencyThresholdMs }) {
			start := run[0].TimeMs
			out = append(out, Event{
				ID: fmt.Sprintf("lat-%s-%d", name, start), Severity: "warning", Kind: "latency", Service: name,
				Title: "응답 지연", Detail: "응답 시간 p95가 1초를 넘음",
				Start: start, End: run[len(run)-1].TimeMs + stepMs,
			})
		}
	}
	for _, s := range restarts {
		pod := s.Labels["pod"]
		name := serviceOf(pod)
		if !hasService(svcs, name) {
			continue
		}
		for _, p := range s.Points {
			if p.Value == nil || *p.Value <= 0 {
				continue
			}
			start := p.TimeMs - stepMs
			out = append(out, Event{
				ID: fmt.Sprintf("restart-%s-%d", pod, start), Severity: "warning", Kind: "restart", Service: name,
				Title: "파드 재시작", Detail: pod, Start: start, End: p.TimeMs,
			})
		}
	}
	slices.SortFunc(out, func(a, b Event) int {
		if c := cmp.Compare(b.Start, a.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(out) > maxEvents {
		out = out[:maxEvents]
	}
	if out == nil {
		out = []Event{}
	}
	return out
}

// runs returns maximal runs of at least minRunPoints consecutive points (no
// gaps) that satisfy ok. Points with nil values break a run.
func runs(pts []upstream.Point, stepMs int64, ok func(upstream.Point) bool) [][]upstream.Point {
	var out [][]upstream.Point
	var cur []upstream.Point
	flush := func() {
		if len(cur) >= minRunPoints {
			out = append(out, cur)
		}
		cur = nil
	}
	for _, p := range pts {
		if p.Value == nil || !ok(p) {
			flush()
			continue
		}
		if len(cur) > 0 && p.TimeMs != cur[len(cur)-1].TimeMs+stepMs {
			flush()
		}
		cur = append(cur, p)
	}
	flush()
	return out
}

// Pods returns current pod states for the selected services.
func (c *Client) Pods(ctx context.Context, svcs []config.Service) ([]Pod, error) {
	queries := []string{
		c.b.PodInfo(svcs),
		c.b.PodPhase(svcs),
		c.b.PodReady(svcs),
		c.b.PodStartTime(svcs),
		c.b.PodRestarts(svcs),
		c.b.PodLastStarted(svcs),
		c.b.PodCPU(svcs),
		c.b.PodMemory(svcs),
	}
	res := make([][]upstream.Series, len(queries))
	fns := make([]func() error, len(queries))
	for i, q := range queries {
		fns[i] = func() (err error) { res[i], err = c.instant(ctx, q, 0); return }
	}
	if err := upstream.RunAll(upstream.MaxParallel, fns...); err != nil {
		return nil, err
	}

	byPod := map[string]*Pod{}
	var order []string
	for _, s := range res[0] {
		name := s.Labels["pod"]
		svc := c.serviceOf(name)
		if name == "" || !hasService(svcs, svc) || byPod[name] != nil {
			continue
		}
		byPod[name] = &Pod{Name: name, Service: svc, Phase: "Unknown"}
		order = append(order, name)
	}
	each := func(series []upstream.Series, fn func(p *Pod, s upstream.Series, v float64)) {
		for _, s := range series {
			p := byPod[s.Labels["pod"]]
			if p == nil {
				continue
			}
			if v := first([]upstream.Series{s}); v != nil {
				fn(p, s, *v)
			}
		}
	}
	each(res[1], func(p *Pod, s upstream.Series, _ float64) {
		if ph := s.Labels["phase"]; ph != "" {
			p.Phase = ph
		}
	})
	each(res[2], func(p *Pod, _ upstream.Series, v float64) { p.Ready = v == 1 })
	each(res[3], func(p *Pod, _ upstream.Series, v float64) { ms := int64(v * 1000); p.StartedAt = &ms })
	each(res[4], func(p *Pod, _ upstream.Series, v float64) { p.Restarts = int64(math.Round(v)) })
	lastStarted := map[string]int64{}
	each(res[5], func(p *Pod, _ upstream.Series, v float64) { lastStarted[p.Name] = int64(v * 1000) })
	each(res[6], func(p *Pod, _ upstream.Series, v float64) { p.CPUMillicores = round(&v, 0) })
	each(res[7], func(p *Pod, _ upstream.Series, v float64) { p.MemoryMiB = round(&v, 0) })

	out := make([]Pod, 0, len(order))
	for _, name := range order {
		p := byPod[name]
		if ts, ok := lastStarted[name]; ok && p.Restarts > 0 && ts > 0 {
			p.LastRestartTs = &ts
		}
		out = append(out, *p)
	}
	rank := map[string]int{}
	for i, s := range c.services {
		rank[s.Name] = i
	}
	slices.SortFunc(out, func(a, b Pod) int {
		if c := cmp.Compare(rank[a.Service], rank[b.Service]); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (c *Client) serviceOf(pod string) string {
	for _, s := range c.services {
		if s.Re.MatchString(pod) {
			return s.Name
		}
	}
	return ""
}

// instant runs an instant query at atMs (0 = server time).
func (c *Client) instant(ctx context.Context, query string, atMs int64) ([]upstream.Series, error) {
	q := url.Values{"query": {query}}
	if atMs > 0 {
		q.Set("time", secs(atMs))
	}
	return c.do(ctx, pathQuery, q)
}

func (c *Client) rangeQuery(ctx context.Context, query string, startMs, endMs, stepMs int64) ([]upstream.Series, error) {
	q := url.Values{
		"query": {query},
		"start": {secs(startMs)},
		"end":   {secs(endMs)},
		"step":  {strconv.FormatInt(stepMs/1000, 10)},
	}
	return c.do(ctx, pathQueryRange, q)
}

func (c *Client) do(ctx context.Context, path string, q url.Values) ([]upstream.Series, error) {
	body, err := c.up.Get(ctx, path, q)
	if err != nil {
		return nil, err
	}
	series, err := upstream.DecodeQuery(body)
	if err != nil {
		c.logger.ErrorContext(ctx, "upstream response invalid", slog.String("upstream", upstream.Prometheus), slog.String("error", err.Error()))
		return nil, &upstream.Error{Upstream: upstream.Prometheus, Kind: upstream.KindUnavailable, Err: err}
	}
	return series, nil
}

func secs(ms int64) string {
	return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64)
}

func hasService(svcs []config.Service, name string) bool {
	for _, s := range svcs {
		if s.Name == name {
			return true
		}
	}
	return false
}

// pointsBy groups non-nil points by a label value, sorted by time.
func pointsBy(series []upstream.Series, label string) map[string][]upstream.Point {
	out := map[string][]upstream.Point{}
	for _, s := range series {
		k := s.Labels[label]
		out[k] = append(out[k], s.Points...)
	}
	for k := range out {
		slices.SortFunc(out[k], func(a, b upstream.Point) int { return cmp.Compare(a.TimeMs, b.TimeMs) })
	}
	return out
}

// sumSelected adds the first value of each series whose service is selected.
func sumSelected(series []upstream.Series, svcs []config.Service) float64 {
	total := 0.0
	for _, s := range series {
		if !hasService(svcs, s.Labels[ServiceLabel]) {
			continue
		}
		if v := first([]upstream.Series{s}); v != nil {
			total += *v
		}
	}
	return total
}

// first returns the first non-nil value in series.
func first(series []upstream.Series) *float64 {
	for _, s := range series {
		for _, p := range s.Points {
			if p.Value != nil {
				return p.Value
			}
		}
	}
	return nil
}

func round(v *float64, digits int) *float64 {
	if v == nil {
		return nil
	}
	r := roundF(*v, digits)
	return &r
}

func roundF(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}
