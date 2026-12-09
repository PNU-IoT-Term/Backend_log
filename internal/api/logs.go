package api

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/PNU-IoT-Term/Backend_log/internal/loki"
	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const (
	topErrorsMax   = 5
	topErrorsLines = 5000
)

type entriesResponse struct {
	Entries    []loki.Entry `json:"entries"`
	NextCursor *string      `json:"nextCursor"`
	Total      int64        `json:"total"`
}

type bucketJSON struct {
	Start int64 `json:"start"`
	Error int64 `json:"error"`
	Warn  int64 `json:"warn"`
	Info  int64 `json:"info"`
	Debug int64 `json:"debug"`
}

type totalsJSON struct {
	Total int64 `json:"total"`
	Error int64 `json:"error"`
	Warn  int64 `json:"warn"`
	Info  int64 `json:"info"`
	Debug int64 `json:"debug"`
}

type topErrorJSON struct {
	Service string `json:"service"`
	Message string `json:"message"`
	Count   int64  `json:"count"`
	LastTs  int64  `json:"lastTs"`
}

type statsResponse struct {
	Step      int64          `json:"step"`
	Buckets   []bucketJSON   `json:"buckets"`
	Totals    totalsJSON     `json:"totals"`
	TopErrors []topErrorJSON `json:"topErrors"`
}

// listServices returns configured display names in order.
func (h *handlers) listServices(w http.ResponseWriter, _ *http.Request) {
	names := make([]string, len(h.d.Services))
	for i, s := range h.d.Services {
		names[i] = s.Name
	}
	writeJSON(w, http.StatusOK, names)
}

// parseLogFilter validates the shared filter parameters.
func (h *handlers) parseLogFilter(r *http.Request) (loki.Filter, window, error) {
	q := r.URL.Query()
	win, err := parseWindow(q)
	if err != nil {
		return loki.Filter{}, window{}, err
	}
	svcs, err := parseServices(q, h.d.Services)
	if err != nil {
		return loki.Filter{}, window{}, err
	}
	levels, err := parseLevels(q)
	if err != nil {
		return loki.Filter{}, window{}, err
	}
	search, err := parseSearch(q)
	if err != nil {
		return loki.Filter{}, window{}, err
	}
	rid, err := parseRequestID(q)
	if err != nil {
		return loki.Filter{}, window{}, err
	}
	return loki.Filter{
		FromMs: win.from, ToMs: win.to,
		Services: svcs, Levels: levels, Q: search, RequestID: rid,
	}, win, nil
}

func (h *handlers) listEntries(w http.ResponseWriter, r *http.Request) {
	f, win, err := h.parseLogFilter(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	limit, err := parseLimit(q)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var cur *loki.Cursor
	if v := q.Get("cursor"); v != "" {
		c, err := loki.DecodeCursor(v)
		if err != nil || c.TsNs < win.from*1e6 || c.TsNs >= win.to*1e6 {
			h.fail(w, r, badRequest("다음 페이지 정보(cursor)가 올바르지 않아요. 처음부터 다시 조회해 주세요."))
			return
		}
		cur = &c
	}

	var (
		entries []loki.Entry
		next    *loki.Cursor
		counts  loki.LevelCounts
	)
	err = upstream.RunAll(2,
		func() (err error) { entries, next, err = h.d.Logs.Entries(r.Context(), f, limit, cur); return },
		func() (err error) { counts, err = h.d.Logs.Counts(r.Context(), f); return },
	)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	resp := entriesResponse{Entries: entries, Total: selectedTotals(counts, f.Levels).Total}
	if resp.Entries == nil {
		resp.Entries = []loki.Entry{}
	}
	if next != nil {
		s := next.Encode()
		resp.NextCursor = &s
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handlers) logStats(w http.ResponseWriter, r *http.Request) {
	f, win, err := h.parseLogFilter(r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	bk, err := parseStep(r.URL.Query(), win)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	wantErrors := len(f.Levels) == 0 || slices.Contains(f.Levels, normalize.LevelError)
	var (
		perBucket []loki.LevelCounts
		counts    loki.LevelCounts
		errLines  []loki.Entry
	)
	fns := []func() error{
		func() (err error) { perBucket, err = h.d.Logs.Buckets(r.Context(), f, bk.first, bk.step, bk.n); return },
		func() (err error) { counts, err = h.d.Logs.Counts(r.Context(), f); return },
	}
	if wantErrors {
		fns = append(fns, func() (err error) { errLines, err = h.d.Logs.ErrorEntries(r.Context(), f, topErrorsLines); return })
	}
	if err := upstream.RunAll(upstream.MaxParallel, fns...); err != nil {
		h.fail(w, r, err)
		return
	}

	resp := statsResponse{
		Step:      bk.step,
		Buckets:   make([]bucketJSON, bk.n),
		Totals:    selectedTotals(counts, f.Levels),
		TopErrors: topErrors(errLines),
	}
	for i := range resp.Buckets {
		b := bucketJSON{Start: bk.first + int64(i)*bk.step}
		if i < len(perBucket) {
			t := selectedTotals(perBucket[i], f.Levels)
			b.Error, b.Warn, b.Info, b.Debug = t.Error, t.Warn, t.Info, t.Debug
		}
		resp.Buckets[i] = b
	}
	writeJSON(w, http.StatusOK, resp)
}

// selectedTotals keeps only the requested levels (all when none) and sums them.
func selectedTotals(c loki.LevelCounts, levels []string) totalsJSON {
	keep := func(l string) int64 {
		if len(levels) > 0 && !slices.Contains(levels, l) {
			return 0
		}
		return c[l]
	}
	t := totalsJSON{
		Error: keep(normalize.LevelError),
		Warn:  keep(normalize.LevelWarn),
		Info:  keep(normalize.LevelInfo),
		Debug: keep(normalize.LevelDebug),
	}
	t.Total = t.Error + t.Warn + t.Info + t.Debug
	return t
}

// topErrors groups error lines by (service, message), most frequent first.
func topErrors(lines []loki.Entry) []topErrorJSON {
	type key struct{ service, message string }
	groups := map[key]*topErrorJSON{}
	for _, e := range lines {
		if e.Level != normalize.LevelError {
			continue
		}
		k := key{e.Service, e.Message}
		g := groups[k]
		if g == nil {
			g = &topErrorJSON{Service: e.Service, Message: e.Message}
			groups[k] = g
		}
		g.Count++
		g.LastTs = max(g.LastTs, e.TS)
	}
	out := make([]topErrorJSON, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b topErrorJSON) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LastTs, a.LastTs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Service, b.Service); c != 0 {
			return c
		}
		return cmp.Compare(a.Message, b.Message)
	})
	if len(out) > topErrorsMax {
		out = out[:topErrorsMax]
	}
	return out
}
