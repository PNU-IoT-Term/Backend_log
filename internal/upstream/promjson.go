package upstream

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Response is the {"status","data"} envelope shared by Prometheus and Loki.
type Response struct {
	Status    string          `json:"status"`
	ErrorType string          `json:"errorType"`
	Error     string          `json:"error"`
	Data      json.RawMessage `json:"data"`
}

// QueryData is the "data" object of a query or query_range response.
type QueryData struct {
	ResultType string          `json:"resultType"`
	Result     json.RawMessage `json:"result"`
}

// Point is one sample. Value is nil for NaN/±Inf.
type Point struct {
	TimeMs int64
	Value  *float64
}

// Series is a labelled list of points (a vector has exactly one point).
type Series struct {
	Labels map[string]string
	Points []Point
}

type rawSeries struct {
	Metric map[string]string   `json:"metric"`
	Value  []json.RawMessage   `json:"value"`
	Values [][]json.RawMessage `json:"values"`
}

// DecodeQuery parses a Prometheus-format query/query_range body into series.
// It accepts resultType vector, matrix and scalar.
func DecodeQuery(body []byte) ([]Series, error) {
	var resp Response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode envelope: %w", err)
	}
	if resp.Status != "success" {
		return nil, fmt.Errorf("query failed: %s %s", resp.ErrorType, resp.Error)
	}
	var data QueryData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return nil, fmt.Errorf("decode data: %w", err)
	}
	switch data.ResultType {
	case "scalar":
		var v []json.RawMessage
		if err := json.Unmarshal(data.Result, &v); err != nil {
			return nil, fmt.Errorf("decode scalar: %w", err)
		}
		p, err := decodePoint(v)
		if err != nil {
			return nil, err
		}
		return []Series{{Labels: map[string]string{}, Points: []Point{p}}}, nil
	case "vector", "matrix":
	default:
		return nil, fmt.Errorf("unexpected resultType %q", data.ResultType)
	}
	var raw []rawSeries
	if err := json.Unmarshal(data.Result, &raw); err != nil {
		return nil, fmt.Errorf("decode result: %w", err)
	}
	out := make([]Series, 0, len(raw))
	for _, r := range raw {
		s := Series{Labels: r.Metric}
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		if r.Value != nil {
			p, err := decodePoint(r.Value)
			if err != nil {
				return nil, err
			}
			s.Points = append(s.Points, p)
		}
		for _, v := range r.Values {
			p, err := decodePoint(v)
			if err != nil {
				return nil, err
			}
			s.Points = append(s.Points, p)
		}
		out = append(out, s)
	}
	return out, nil
}

func decodePoint(v []json.RawMessage) (Point, error) {
	if len(v) < 2 {
		return Point{}, fmt.Errorf("sample has %d elements", len(v))
	}
	var ts float64
	if err := json.Unmarshal(v[0], &ts); err != nil {
		return Point{}, fmt.Errorf("decode sample time: %w", err)
	}
	var s string
	if err := json.Unmarshal(v[1], &s); err != nil {
		return Point{}, fmt.Errorf("decode sample value: %w", err)
	}
	p := Point{TimeMs: int64(math.Round(ts * 1000))}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return Point{}, fmt.Errorf("parse sample value %q: %w", s, err)
	}
	if !math.IsNaN(f) && !math.IsInf(f, 0) {
		p.Value = &f
	}
	return p, nil
}
