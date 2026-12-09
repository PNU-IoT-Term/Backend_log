package api

import (
	"net/http"

	"github.com/PNU-IoT-Term/Backend_log/internal/prom"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

type metricsResponse struct {
	Step     int64          `json:"step"`
	Series   prom.SeriesSet `json:"series"`
	Summary  *prom.Summary  `json:"summary"`
	Previous *prom.Summary  `json:"previous"`
}

func (h *handlers) metricQuery(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	win, err := parseWindow(q)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	svcs, err := parseServices(q, h.d.Services)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	bk, err := parseStep(q, win)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	length := win.to - win.from
	var resp metricsResponse
	resp.Step = bk.step
	err = upstream.RunAll(3,
		func() (err error) {
			resp.Series, err = h.d.Metrics.Series(r.Context(), svcs, bk.first, bk.step, bk.n)
			return
		},
		func() (err error) {
			resp.Summary, err = h.d.Metrics.Summary(r.Context(), svcs, win.from, win.to)
			return
		},
		func() (err error) {
			resp.Previous, err = h.d.Metrics.Summary(r.Context(), svcs, win.from-length, win.from)
			return
		},
	)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handlers) metricEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	win, err := parseWindow(q)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	svcs, err := parseServices(q, h.d.Services)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	events, err := h.d.Metrics.Events(r.Context(), svcs, win.from, win.to)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if events == nil {
		events = []prom.Event{}
	}
	writeJSON(w, http.StatusOK, events)
}

func (h *handlers) pods(w http.ResponseWriter, r *http.Request) {
	svcs, err := parseServices(r.URL.Query(), h.d.Services)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	pods, err := h.d.Metrics.Pods(r.Context(), svcs)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if pods == nil {
		pods = []prom.Pod{}
	}
	writeJSON(w, http.StatusOK, pods)
}
