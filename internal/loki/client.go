// Package loki queries the LokiStack gateway and turns the results into
// normalized log entries and level counts.
package loki

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const (
	// MaxEntries is LokiStack's default max_entries_limit_per_query.
	MaxEntries = 5000
	// maxRounds bounds how many times one page request goes back to Loki
	// when Go-side filtering leaves the page short.
	maxRounds = 5
	// filteredBatch is how many raw lines to fetch per round when lines are
	// also filtered in Go.
	filteredBatch = 500

	pathQueryRange = "/loki/api/v1/query_range"
	pathQuery      = "/loki/api/v1/query"
)

// Entry is one log item in the shape of the API contract.
type Entry struct {
	ID        string         `json:"id"`
	TS        int64          `json:"ts"`
	Level     string         `json:"level"`
	Service   string         `json:"service"`
	Namespace string         `json:"namespace"`
	Pod       string         `json:"pod"`
	Message   string         `json:"message"`
	Fields    map[string]any `json:"fields"`
	Raw       string         `json:"raw"`
}

// LevelCounts is a count per normalized level.
type LevelCounts map[string]int64

// Cursor marks where the previous page stopped: the timestamp (ns) of the last
// consumed line and how many lines at exactly that timestamp were consumed.
type Cursor struct {
	TsNs int64
	N    int
}

// Encode returns the opaque cursor string.
func (c Cursor) Encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.TsNs, 10) + "." + strconv.Itoa(c.N)))
}

// ErrBadCursor is returned by DecodeCursor for malformed input.
var ErrBadCursor = errors.New("bad cursor")

// DecodeCursor parses a cursor produced by Encode.
func DecodeCursor(s string) (Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, ErrBadCursor
	}
	ts, n, ok := strings.Cut(string(b), ".")
	if !ok {
		return Cursor{}, ErrBadCursor
	}
	c := Cursor{}
	if c.TsNs, err = strconv.ParseInt(ts, 10, 64); err != nil || c.TsNs <= 0 {
		return Cursor{}, ErrBadCursor
	}
	if c.N, err = strconv.Atoi(n); err != nil || c.N < 1 || c.N > MaxEntries {
		return Cursor{}, ErrBadCursor
	}
	return c, nil
}

// Client queries LokiStack.
type Client struct {
	up        *upstream.Client
	b         Builder
	namespace string
	services  []config.Service // all configured services, for pod → service
	logger    *slog.Logger
}

// New returns a Client. services is the full configured list in order.
func New(up *upstream.Client, schema Schema, namespace string, services []config.Service, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Client{
		up:        up,
		b:         Builder{Schema: schema, Namespace: namespace},
		namespace: namespace,
		services:  services,
		logger:    logger,
	}
}

// Builder exposes the query builder (for tests and diagnostics).
func (c *Client) Builder() Builder { return c.b }

type line struct {
	tsNs   int64
	text   string
	labels map[string]string
	key    string // sorted labels, for ordering and ids
}

// Entries returns up to limit entries, newest first, and the cursor for the
// next page (nil when there is none).
func (c *Client) Entries(ctx context.Context, f Filter, limit int, cur *Cursor) ([]Entry, *Cursor, error) {
	query := c.b.LogQuery(f)
	goFiltered := len(f.Levels) > 0 || f.RequestID != ""
	batch := limit
	if goFiltered {
		batch = max(limit*4, filteredBatch)
	}

	fromNs, endNs := f.FromMs*1e6, f.ToMs*1e6
	out := make([]Entry, 0, limit)
	var state Cursor
	has := false
	if cur != nil {
		state, has = *cur, true
		endNs = min(endNs, cur.TsNs+1)
	}

	for range maxRounds {
		skip := 0
		if has {
			skip = state.N
		}
		fetch := min(skip+batch, MaxEntries)
		if fetch <= skip {
			c.logger.WarnContext(ctx, "too many log lines share one timestamp; stopping pagination",
				slog.Int64("ts_ns", state.TsNs), slog.Int("count", state.N))
			return out, nil, nil
		}
		lines, err := c.queryLines(ctx, query, fromNs, endNs, fetch)
		if err != nil {
			return nil, nil, err
		}

		posAtT := 0
		for i, ln := range lines {
			switch {
			case has && ln.tsNs > state.TsNs:
				continue // already returned on an earlier page
			case has && ln.tsNs == state.TsNs:
				posAtT++
				if posAtT <= state.N {
					continue
				}
				state.N = posAtT
			default:
				state, has, posAtT = Cursor{TsNs: ln.tsNs, N: 1}, true, 1
			}
			if e, ok := c.entry(ln, f); ok {
				out = append(out, e)
				if len(out) == limit {
					if i == len(lines)-1 && len(lines) < fetch {
						return out, nil, nil
					}
					next := state
					return out, &next, nil
				}
			}
		}
		if len(lines) < fetch {
			return out, nil, nil // range exhausted
		}
		endNs = state.TsNs + 1
	}
	next := state
	return out, &next, nil
}

// ErrorEntries returns up to max lines that normalize to level error.
func (c *Client) ErrorEntries(ctx context.Context, f Filter, maxLines int) ([]Entry, error) {
	lines, err := c.queryLines(ctx, c.b.ErrorLogQuery(f), f.FromMs*1e6, f.ToMs*1e6, maxLines)
	if err != nil {
		return nil, err
	}
	f.Levels = []string{normalize.LevelError}
	out := make([]Entry, 0, len(lines))
	for _, ln := range lines {
		if e, ok := c.entry(ln, f); ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// Counts returns line counts per level over [from, to).
func (c *Client) Counts(ctx context.Context, f Filter) (LevelCounts, error) {
	rangeSec := ceilDiv(f.ToMs-f.FromMs, 1000)
	q := url.Values{
		"query": {c.b.CountQuery(f, rangeSec)},
		"time":  {strconv.FormatInt(f.ToMs*1e6, 10)},
	}
	series, err := c.metricQuery(ctx, pathQuery, q)
	if err != nil {
		return nil, err
	}
	counts := LevelCounts{}
	for _, s := range series {
		lvl := c.b.LevelFromLabels(s.Labels)
		for _, p := range s.Points {
			if p.Value != nil {
				counts[lvl] += int64(*p.Value + 0.5)
			}
		}
	}
	return counts, nil
}

// Buckets returns n level counts for buckets [first+i*step, first+(i+1)*step).
func (c *Client) Buckets(ctx context.Context, f Filter, firstMs, stepMs int64, n int) ([]LevelCounts, error) {
	stepSec := stepMs / 1000
	// count_over_time at t counts (t-step, t], so bucket i is evaluated at its end.
	q := url.Values{
		"query": {c.b.CountQuery(f, stepSec)},
		"start": {strconv.FormatInt((firstMs+stepMs)*1e6, 10)},
		"end":   {strconv.FormatInt((firstMs+int64(n)*stepMs)*1e6, 10)},
		"step":  {strconv.FormatInt(stepSec, 10)},
	}
	series, err := c.metricQuery(ctx, pathQueryRange, q)
	if err != nil {
		return nil, err
	}
	out := make([]LevelCounts, n)
	for i := range out {
		out[i] = LevelCounts{}
	}
	for _, s := range series {
		lvl := c.b.LevelFromLabels(s.Labels)
		for _, p := range s.Points {
			if p.Value == nil {
				continue
			}
			idx := (p.TimeMs - stepMs - firstMs) / stepMs
			if idx < 0 || idx >= int64(n) {
				continue
			}
			out[idx][lvl] += int64(*p.Value + 0.5)
		}
	}
	return out, nil
}

func (c *Client) metricQuery(ctx context.Context, path string, q url.Values) ([]upstream.Series, error) {
	body, err := c.up.Get(ctx, path, q)
	if err != nil {
		return nil, err
	}
	series, err := upstream.DecodeQuery(body)
	if err != nil {
		return nil, c.badResponse(ctx, err)
	}
	return series, nil
}

type streamsResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string   `json:"stream"`
			Values [][]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// queryLines runs a log query (direction=backward) and returns lines newest
// first with a deterministic order for equal timestamps.
func (c *Client) queryLines(ctx context.Context, query string, startNs, endNs int64, limit int) ([]line, error) {
	q := url.Values{
		"query":     {query},
		"start":     {strconv.FormatInt(startNs, 10)},
		"end":       {strconv.FormatInt(endNs, 10)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"backward"},
	}
	body, err := c.up.Get(ctx, pathQueryRange, q)
	if err != nil {
		return nil, err
	}
	var resp streamsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, c.badResponse(ctx, fmt.Errorf("decode streams: %w", err))
	}
	if resp.Status != "success" || resp.Data.ResultType != "streams" {
		return nil, c.badResponse(ctx, fmt.Errorf("unexpected response status=%q resultType=%q", resp.Status, resp.Data.ResultType))
	}

	var lines []line
	for _, st := range resp.Data.Result {
		key := labelKey(st.Stream)
		for _, v := range st.Values {
			if len(v) < 2 {
				return nil, c.badResponse(ctx, errors.New("stream value has fewer than 2 elements"))
			}
			var tsStr, text string
			if err := json.Unmarshal(v[0], &tsStr); err != nil {
				return nil, c.badResponse(ctx, fmt.Errorf("decode timestamp: %w", err))
			}
			if err := json.Unmarshal(v[1], &text); err != nil {
				return nil, c.badResponse(ctx, fmt.Errorf("decode line: %w", err))
			}
			ts, err := strconv.ParseInt(tsStr, 10, 64)
			if err != nil {
				return nil, c.badResponse(ctx, fmt.Errorf("parse timestamp %q: %w", tsStr, err))
			}
			lines = append(lines, line{tsNs: ts, text: text, labels: st.Stream, key: key})
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int {
		if a.tsNs != b.tsNs {
			if a.tsNs > b.tsNs {
				return -1
			}
			return 1
		}
		if a.key != b.key {
			return strings.Compare(a.key, b.key)
		}
		return strings.Compare(a.text, b.text)
	})
	if len(lines) > limit {
		lines = lines[:limit]
	}
	return lines, nil
}

// entry normalizes a line and applies the Go-side filters.
func (c *Client) entry(ln line, f Filter) (Entry, bool) {
	pod := ln.labels[c.b.Schema.PodLabel]
	svc := c.serviceOf(pod)
	if svc == "" || !selected(f.Services, svc) {
		return Entry{}, false
	}
	p := normalize.Line(ln.text, c.b.FallbackLevel(ln.labels))
	if len(f.Levels) > 0 && !contains(f.Levels, p.Level) {
		return Entry{}, false
	}
	if f.RequestID != "" {
		if rid, _ := p.Fields["request_id"].(string); rid != f.RequestID {
			return Entry{}, false
		}
	}
	h := fnv.New64a()
	h.Write([]byte(ln.key))
	h.Write([]byte{0})
	h.Write([]byte(ln.text))
	return Entry{
		ID:        fmt.Sprintf("%d-%08x", ln.tsNs, uint32(h.Sum64())),
		TS:        ln.tsNs / 1e6,
		Level:     p.Level,
		Service:   svc,
		Namespace: c.namespace,
		Pod:       pod,
		Message:   p.Message,
		Fields:    p.Fields,
		Raw:       ln.text,
	}, true
}

// serviceOf returns the first configured service whose regex matches pod.
func (c *Client) serviceOf(pod string) string {
	for _, s := range c.services {
		if s.Re.MatchString(pod) {
			return s.Name
		}
	}
	return ""
}

func (c *Client) badResponse(ctx context.Context, err error) error {
	c.logger.ErrorContext(ctx, "upstream response invalid", slog.String("upstream", upstream.Loki), slog.String("error", err.Error()))
	return &upstream.Error{Upstream: upstream.Loki, Kind: upstream.KindUnavailable, Err: err}
}

func selected(svcs []config.Service, name string) bool {
	for _, s := range svcs {
		if s.Name == name {
			return true
		}
	}
	return false
}

func labelKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(labels[k])
		sb.WriteByte(',')
	}
	return sb.String()
}

func ceilDiv(a, b int64) int64 {
	return (a + b - 1) / b
}
