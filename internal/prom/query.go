package prom

import (
	"strconv"
	"strings"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
)

// ServiceLabel is the label label_replace writes the service display name to.
// A dedicated name avoids clashing with the "service" label ServiceMonitors add.
const ServiceLabel = "logapi_service"

const (
	metricHTTPCount   = "http_server_request_duration_seconds_count"
	metricHTTPBucket  = "http_server_request_duration_seconds_bucket"
	metricCPU         = "container_cpu_usage_seconds_total"
	metricMemory      = "container_memory_working_set_bytes"
	metricRestarts    = "kube_pod_container_status_restarts_total"
	containerMatchers = `,container!="",container!="POD"`
	status5xxMatcher  = `,status=~"5.."`
)

// Builder writes PromQL. Every selector carries the namespace matcher and a
// pod regex built only from configured service patterns.
type Builder struct {
	Namespace string
	All       []config.Service // every configured service, in priority order
}

// matcher returns `namespace="ns",pod=~"..."` for svcs.
func (b Builder) matcher(svcs []config.Service) string {
	alts := make([]string, len(svcs))
	for i, s := range svcs {
		alts[i] = s.UpstreamRegex()
	}
	return `namespace=` + strconv.Quote(b.Namespace) + `,pod=~` + strconv.Quote(strings.Join(alts, "|"))
}

func (b Builder) sel(metric string, svcs []config.Service, extra string) string {
	return metric + "{" + b.matcher(svcs) + extra + "}"
}

// withService wraps expr so every series gets ServiceLabel from its pod.
// The first configured service whose pattern matches wins, so the wrappers are
// applied last-to-first (the outermost replace runs last and overrides).
func (b Builder) withService(expr string) string {
	for i := len(b.All) - 1; i >= 0; i-- {
		s := b.All[i]
		expr = "label_replace(" + expr + ", " + strconv.Quote(ServiceLabel) + ", " +
			strconv.Quote(s.Name) + ", \"pod\", " + strconv.Quote(s.UpstreamRegex()) + ")"
	}
	return expr
}

func (b Builder) bySvc(expr string) string {
	return "sum by (" + ServiceLabel + ") (" + b.withService(expr) + ")"
}

func dur(sec int64) string { return strconv.FormatInt(sec, 10) + "s" }

// Requests is requests per minute per service.
func (b Builder) Requests(svcs []config.Service, windowSec int64) string {
	return b.bySvc("rate("+b.sel(metricHTTPCount, svcs, "")+"["+dur(windowSec)+"])") + " * 60"
}

// ErrorRate is the 5xx percentage per service; 0 when there were no requests,
// absent when the service exports no HTTP metrics.
func (b Builder) ErrorRate(svcs []config.Service, windowSec int64) string {
	all := b.bySvc("rate(" + b.sel(metricHTTPCount, svcs, "") + "[" + dur(windowSec) + "])")
	errs := b.bySvc("rate(" + b.sel(metricHTTPCount, svcs, status5xxMatcher) + "[" + dur(windowSec) + "])")
	return "((" + errs + " or " + all + " * 0) / (" + all + " > 0)) * 100 or " + all + " * 0"
}

// LatencyP95 is p95 latency in ms per service.
func (b Builder) LatencyP95(svcs []config.Service, windowSec int64) string {
	inner := b.withService("rate(" + b.sel(metricHTTPBucket, svcs, "") + "[" + dur(windowSec) + "])")
	return "histogram_quantile(0.95, sum by (" + ServiceLabel + ", le) (" + inner + ")) * 1000"
}

// CPU is millicores per service (sum of pods).
func (b Builder) CPU(svcs []config.Service, windowSec int64) string {
	return b.bySvc("rate("+b.sel(metricCPU, svcs, containerMatchers)+"["+dur(windowSec)+"])") + " * 1000"
}

// Memory is working-set MiB per service (sum of pods).
func (b Builder) Memory(svcs []config.Service) string {
	return b.bySvc(b.sel(metricMemory, svcs, containerMatchers)) + " / 1048576"
}

// RequestsIncrease is the request count per service over rangeSec.
func (b Builder) RequestsIncrease(svcs []config.Service, rangeSec int64, only5xx bool) string {
	extra := ""
	if only5xx {
		extra = status5xxMatcher
	}
	return b.bySvc("increase(" + b.sel(metricHTTPCount, svcs, extra) + "[" + dur(rangeSec) + "])")
}

// LatencyP95Overall is p95 latency in ms across all selected services.
func (b Builder) LatencyP95Overall(svcs []config.Service, rangeSec int64) string {
	return "histogram_quantile(0.95, sum by (le) (increase(" + b.sel(metricHTTPBucket, svcs, "") + "[" + dur(rangeSec) + "]))) * 1000"
}

// RestartsTotal is the number of container restarts across selected services over rangeSec.
func (b Builder) RestartsTotal(svcs []config.Service, rangeSec int64) string {
	return "sum(increase(" + b.sel(metricRestarts, svcs, "") + "[" + dur(rangeSec) + "]))"
}

// RestartsByPod is restarts per pod within each window (for events).
func (b Builder) RestartsByPod(svcs []config.Service, windowSec int64) string {
	return "sum by (pod) (increase(" + b.sel(metricRestarts, svcs, "") + "[" + dur(windowSec) + "]))"
}

// Pod state queries (instant, now).
func (b Builder) PodInfo(svcs []config.Service) string {
	return b.sel("kube_pod_info", svcs, "")
}

func (b Builder) PodPhase(svcs []config.Service) string {
	return b.sel("kube_pod_status_phase", svcs, "") + " == 1"
}

func (b Builder) PodReady(svcs []config.Service) string {
	return b.sel("kube_pod_status_ready", svcs, `,condition="true"`)
}

func (b Builder) PodStartTime(svcs []config.Service) string {
	return b.sel("kube_pod_start_time", svcs, "")
}

func (b Builder) PodRestarts(svcs []config.Service) string {
	return "sum by (pod) (" + b.sel(metricRestarts, svcs, "") + ")"
}

func (b Builder) PodLastStarted(svcs []config.Service) string {
	return "max by (pod) (" + b.sel("kube_pod_container_state_started", svcs, "") + ")"
}

func (b Builder) PodCPU(svcs []config.Service) string {
	return "sum by (pod) (rate(" + b.sel(metricCPU, svcs, containerMatchers) + "[5m])) * 1000"
}

func (b Builder) PodMemory(svcs []config.Service) string {
	return "sum by (pod) (" + b.sel(metricMemory, svcs, containerMatchers) + ") / 1048576"
}
