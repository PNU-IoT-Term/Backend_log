package loki

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
)

// Filter is a validated log query from the API layer. Only these values ever
// reach LogQL; the browser never sends query text.
type Filter struct {
	FromMs, ToMs int64            // [from, to)
	Services     []config.Service // selected services, never empty
	Levels       []string         // normalized levels; empty = all
	Q            string           // free-text search, matched case-insensitively
	RequestID    string           // exact request_id
}

// Builder turns a Filter into LogQL.
type Builder struct {
	Schema    Schema
	Namespace string
}

// numeric (pino-style) levels, so the coarse filter matches what
// normalize.Level decides for numbers.
const (
	numericError = `[5-9][0-9]|[1-9][0-9]{2,}`
	numericWarn  = `4[0-9]`
	numericDebug = `[0-9]|[12][0-9]`
)

// Selector restricts streams to the namespace and the selected services' pods.
func (b Builder) Selector(svcs []config.Service) string {
	alts := make([]string, len(svcs))
	for i, s := range svcs {
		alts[i] = s.UpstreamRegex()
	}
	return "{" + b.Schema.NamespaceLabel + "=" + strconv.Quote(b.Namespace) +
		", " + b.Schema.PodLabel + "=~" + strconv.Quote(strings.Join(alts, "|")) + "}"
}

// pipeline builds selector + filters + level extraction.
// coarseLevels, when non-empty, adds a label filter that keeps every line
// whose level could normalize into one of those levels (a superset; exact
// filtering happens in Go).
func (b Builder) pipeline(f Filter, coarseLevels []string) string {
	var sb strings.Builder
	sb.WriteString(b.Selector(f.Services))

	search := ""
	if f.Q != "" {
		search = " |~ " + strconv.Quote("(?i)"+regexp.QuoteMeta(f.Q))
	}
	rid := ""
	if f.RequestID != "" {
		rid = " |= " + strconv.Quote(f.RequestID)
	}

	if b.Schema.Envelope {
		// Cheap prefilter on the stored envelope. Only safe when the text is
		// stored unchanged inside the JSON string (no characters JSON escapes).
		if f.Q != "" && jsonSafe(f.Q) {
			sb.WriteString(search)
		}
		sb.WriteString(rid)
		sb.WriteString(" | json " + labelAppLine + `="message", ` + labelEnvLevel + `="level"`)
		sb.WriteString(` | line_format "{{.` + labelAppLine + `}}"`)
		sb.WriteString(" | drop " + labelAppLine)
	}
	// Filters on the application's own line.
	sb.WriteString(search)
	sb.WriteString(rid)

	sb.WriteString(" | json " + labelAppLevel + `="level", ` + labelAppSeverity + `="severity"`)
	if f.RequestID != "" {
		sb.WriteString(", " + labelAppRID + `="request_id"`)
	}
	sb.WriteString(` | regexp "\" (?P<` + labelAppStatus + `>[1-5][0-9]{2}) "`)
	if f.RequestID != "" {
		sb.WriteString(" | " + labelAppRID + "=" + strconv.Quote(f.RequestID))
	}
	if c := b.coarseLevelFilter(coarseLevels); c != "" {
		sb.WriteString(" | " + c)
	}
	return sb.String()
}

// LogQuery selects log lines for the entries list. Level filtering uses the
// coarse filter only when "info" (the catch-all level) is not requested.
func (b Builder) LogQuery(f Filter) string {
	return b.pipeline(f, coarseFor(f.Levels))
}

// ErrorLogQuery selects lines that may be errors (for topErrors).
func (b Builder) ErrorLogQuery(f Filter) string {
	return b.pipeline(f, []string{normalize.LevelError})
}

// CountQuery counts lines grouped by the raw level labels over rangeSec
// (instant query) or over each step (range query with rangeSec = step).
// Results are normalized and summed in Go with LevelFromLabels.
func (b Builder) CountQuery(f Filter, rangeSec int64) string {
	return "sum by (" + strings.Join(b.levelLabels(), ", ") + ") (count_over_time(" +
		b.pipeline(f, nil) + " | drop __error__, __error_details__ [" +
		strconv.FormatInt(rangeSec, 10) + "s]))"
}

func (b Builder) levelLabels() []string {
	out := []string{labelAppLevel, labelAppSeverity, labelAppStatus}
	for _, l := range b.Schema.FallbackLevelLabels {
		if !contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

// LevelFromLabels decides a line's normalized level from pipeline labels,
// in the same order normalize.Line uses: the line's own level/severity,
// then HTTP status (access logs), then fallback labels, then info.
func (b Builder) LevelFromLabels(labels map[string]string) string {
	if v := labels[labelAppLevel]; v != "" {
		return normalize.Level(v)
	}
	if v := labels[labelAppSeverity]; v != "" {
		return normalize.Level(v)
	}
	if v := labels[labelAppStatus]; v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return normalize.LevelFromStatus(n)
		}
	}
	return normalize.Level(b.FallbackLevel(labels))
}

// FallbackLevel is the first non-empty fallback level label, or "".
func (b Builder) FallbackLevel(labels map[string]string) string {
	for _, l := range b.Schema.FallbackLevelLabels {
		if v := labels[l]; v != "" {
			return v
		}
	}
	return ""
}

func (b Builder) coarseLevelFilter(levels []string) string {
	if len(levels) == 0 {
		return ""
	}
	var words []string
	var statuses []string
	for _, l := range levels {
		switch l {
		case normalize.LevelError:
			words = append(words, normalize.ErrorWords...)
			words = append(words, numericError)
			statuses = append(statuses, "5[0-9]{2}")
		case normalize.LevelWarn:
			words = append(words, normalize.WarnWords...)
			words = append(words, numericWarn)
			statuses = append(statuses, "4[0-9]{2}")
		case normalize.LevelDebug:
			words = append(words, normalize.DebugWords...)
			words = append(words, numericDebug)
		default:
			return "" // info is the catch-all: cannot be expressed as a superset cheaply
		}
	}
	re := strconv.Quote("(?i)(" + strings.Join(words, "|") + ")([+-][0-9]+)?")
	var parts []string
	for _, l := range append([]string{labelAppLevel, labelAppSeverity}, b.Schema.FallbackLevelLabels...) {
		parts = append(parts, l+"=~"+re)
	}
	if len(statuses) > 0 {
		parts = append(parts, labelAppStatus+"=~"+strconv.Quote(strings.Join(statuses, "|")))
	}
	return strings.Join(parts, " or ")
}

// coarseFor returns levels for the coarse filter, or nil when info is wanted.
func coarseFor(levels []string) []string {
	if len(levels) == 0 || contains(levels, normalize.LevelInfo) {
		return nil
	}
	return levels
}

// jsonSafe reports whether s appears byte-for-byte inside a JSON string.
func jsonSafe(s string) bool {
	for _, r := range s {
		if r == '"' || r == '\\' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
