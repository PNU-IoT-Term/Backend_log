package api

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
)

const (
	minuteMs = int64(60_000)
	hourMs   = 60 * minuteMs
	dayMs    = 24 * hourMs

	// MaxRangeMs is the longest allowed [from, to) window: 7 days plus slack.
	MaxRangeMs   = 7*dayMs + minuteMs
	maxQueryLen  = 200
	defaultLimit = 100
	maxLimit     = 500
	// maxBuckets keeps range queries under Loki/Prometheus' 11000-point limit.
	maxBuckets = 11000
)

var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// StepFor mirrors the frontend's stepFor: about 30–60 buckets per range.
func StepFor(rangeMs int64) int64 {
	switch {
	case rangeMs <= hourMs:
		return minuteMs
	case rangeMs <= 6*hourMs:
		return 10 * minuteMs
	case rangeMs <= dayMs:
		return 30 * minuteMs
	default:
		return 3 * hourMs
	}
}

type window struct{ from, to int64 }

func parseWindow(q url.Values) (window, error) {
	from, errF := strconv.ParseInt(q.Get("from"), 10, 64)
	to, errT := strconv.ParseInt(q.Get("to"), 10, 64)
	if errF != nil || errT != nil || from < 0 || to < 0 {
		return window{}, badRequest("from과 to는 밀리초 단위 시각(숫자)으로 보내 주세요.")
	}
	if from >= to {
		return window{}, badRequest("시작 시각(from)은 끝 시각(to)보다 앞서야 해요.")
	}
	if to-from > MaxRangeMs {
		return window{}, badRequest("조회 구간은 최대 7일까지예요.")
	}
	return window{from: from, to: to}, nil
}

// parseServices returns the selected services in configured order; all when empty.
func parseServices(q url.Values, all []config.Service) ([]config.Service, error) {
	names := splitList(q.Get("services"))
	if len(names) == 0 {
		return all, nil
	}
	want := map[string]bool{}
	for _, n := range names {
		found := false
		for _, s := range all {
			if s.Name == n {
				found = true
				break
			}
		}
		if !found {
			return nil, badRequest("알 수 없는 서비스예요: " + clip(n, 40))
		}
		want[n] = true
	}
	out := make([]config.Service, 0, len(want))
	for _, s := range all {
		if want[s.Name] {
			out = append(out, s)
		}
	}
	return out, nil
}

func parseLevels(q url.Values) ([]string, error) {
	names := splitList(q.Get("levels"))
	if len(names) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, n := range names {
		ok := false
		for _, l := range normalize.Levels {
			if l == n {
				ok = true
			}
		}
		if !ok {
			return nil, badRequest("알 수 없는 레벨이에요: " + clip(n, 20) + " (error, warn, info, debug 중에서 골라 주세요)")
		}
		want[n] = true
	}
	var out []string
	for _, l := range normalize.Levels {
		if want[l] {
			out = append(out, l)
		}
	}
	return out, nil
}

func parseSearch(q url.Values) (string, error) {
	s := strings.TrimSpace(q.Get("q"))
	if !utf8.ValidString(s) {
		return "", badRequest("검색어에 올바르지 않은 문자가 있어요.")
	}
	if utf8.RuneCountInString(s) > maxQueryLen {
		return "", badRequest("검색어는 200자 이하로 입력해 주세요.")
	}
	return s, nil
}

func parseRequestID(q url.Values) (string, error) {
	s := strings.TrimSpace(q.Get("request_id"))
	if s != "" && !requestIDRe.MatchString(s) {
		return "", badRequest("요청 ID 형식이 올바르지 않아요.")
	}
	return s, nil
}

func parseLimit(q url.Values) (int, error) {
	v := q.Get("limit")
	if v == "" {
		return defaultLimit, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxLimit {
		return 0, badRequest("limit은 1부터 500 사이로 보내 주세요.")
	}
	return n, nil
}

// buckets describes aligned chart buckets.
type buckets struct {
	step, first int64
	n           int
}

// parseStep validates step (or derives it) and computes the bucket layout:
// first = floor(from/step)*step, n = ceil((to-first)/step).
func parseStep(q url.Values, w window) (buckets, error) {
	step := StepFor(w.to - w.from)
	if v := q.Get("step"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1000 || n%1000 != 0 || n > 7*dayMs {
			return buckets{}, badRequest("step은 1000의 배수인 밀리초 값으로 보내 주세요.")
		}
		step = n
	}
	first := (w.from / step) * step
	n := (w.to - first + step - 1) / step
	if n > maxBuckets {
		return buckets{}, badRequest("구간에 비해 step이 너무 작아요.")
	}
	return buckets{step: step, first: first, n: int(n)}, nil
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
