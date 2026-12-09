// Package normalize turns one raw application log line into the entry shape
// the admin page renders.
package normalize

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Levels the frontend understands, most severe first.
const (
	LevelError = "error"
	LevelWarn  = "warn"
	LevelInfo  = "info"
	LevelDebug = "debug"
)

// Levels lists all normalized levels in display order.
var Levels = []string{LevelError, LevelWarn, LevelInfo, LevelDebug}

// MaxTextMessage is how many characters of a plain-text line become the message.
const MaxTextMessage = 500

// Raw level words per normalized level (lowercase). Anything else is info.
var (
	ErrorWords = []string{"error", "err", "fatal", "critical", "crit", "alert", "emerg", "panic"}
	WarnWords  = []string{"warn", "warning"}
	DebugWords = []string{"debug", "trace"}
)

var (
	levelOf = func() map[string]string {
		m := map[string]string{}
		for _, w := range ErrorWords {
			m[w] = LevelError
		}
		for _, w := range WarnWords {
			m[w] = LevelWarn
		}
		for _, w := range DebugWords {
			m[w] = LevelDebug
		}
		return m
	}()
	// slog custom levels look like "ERROR+2" / "DEBUG-4".
	levelOffsetRe = regexp.MustCompile(`[+-][0-9]+$`)
	// nginx "combined": ip - user [time] "METHOD path PROTO" status bytes "ref" "ua"
	nginxRe = regexp.MustCompile(`^(\S+) \S+ \S+ \[[^\]]+\] "(\S+) (\S+)(?: \S+)?" ([0-9]{3}) ([0-9]+|-)(?: "([^"]*)" "([^"]*)")?`)
)

var (
	timeKeys    = []string{"time", "ts", "@timestamp"}
	levelKeys   = []string{"level", "severity"}
	messageKeys = []string{"msg", "message"}
)

// Level maps any raw level string to error|warn|info|debug (case-insensitive).
func Level(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 {
		return numericLevel(n)
	}
	s = levelOffsetRe.ReplaceAllString(s, "")
	if l, ok := levelOf[s]; ok {
		return l
	}
	return LevelInfo
}

// LevelFromStatus maps an HTTP status code to a level.
func LevelFromStatus(status int) string {
	switch {
	case status >= 500:
		return LevelError
	case status >= 400:
		return LevelWarn
	default:
		return LevelInfo
	}
}

// Parsed is the normalized content of one line.
type Parsed struct {
	Level   string
	Message string
	Fields  map[string]any
}

// Line parses raw (the application's own line, not the logging envelope).
// fallbackLevel (a stream label or envelope value, may be "") is used when the
// line itself carries no level.
func Line(raw, fallbackLevel string) Parsed {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		if p, ok := parseJSON(trimmed, fallbackLevel); ok {
			return p
		}
	}
	if p, ok := parseNginx(trimmed); ok {
		return p
	}
	return Parsed{
		Level:   fallbackOrInfo(fallbackLevel),
		Message: truncate(strings.TrimRight(raw, " \t\r\n"), MaxTextMessage),
		Fields:  map[string]any{},
	}
}

func fallbackOrInfo(l string) string {
	if strings.TrimSpace(l) == "" {
		return LevelInfo
	}
	return Level(l)
}

func parseJSON(line, fallbackLevel string) (Parsed, bool) {
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || dec.More() {
		return Parsed{}, false
	}

	p := Parsed{Fields: make(map[string]any, len(obj))}
	levelSet := false
	for _, k := range levelKeys {
		v, ok := obj[k]
		if !ok {
			continue
		}
		delete(obj, k)
		if levelSet {
			continue
		}
		switch t := v.(type) {
		case string:
			p.Level, levelSet = Level(t), true
		case json.Number:
			if n, err := t.Int64(); err == nil {
				p.Level, levelSet = numericLevel(n), true
			}
		}
	}
	if !levelSet {
		p.Level = fallbackOrInfo(fallbackLevel)
	}

	msgSet := false
	for _, k := range messageKeys {
		v, ok := obj[k]
		if !ok {
			continue
		}
		delete(obj, k)
		if msgSet {
			continue
		}
		if s, ok := v.(string); ok {
			p.Message, msgSet = s, true
		} else {
			p.Message, msgSet = scalarString(v), true
		}
	}
	if !msgSet {
		p.Message = truncate(line, MaxTextMessage)
	}

	for _, k := range timeKeys {
		delete(obj, k)
	}
	for k, v := range obj {
		if fv, ok := fieldValue(v); ok {
			p.Fields[k] = fv
		}
	}
	return p, true
}

// numericLevel handles pino/bunyan style numeric levels.
func numericLevel(n int64) string {
	switch {
	case n >= 50:
		return LevelError
	case n >= 40:
		return LevelWarn
	case n >= 30:
		return LevelInfo
	default:
		return LevelDebug
	}
}

// fieldValue keeps strings, numbers and booleans; objects and arrays become
// JSON strings; null is dropped.
func fieldValue(v any) (any, bool) {
	switch t := v.(type) {
	case nil:
		return nil, false
	case string, bool:
		return t, true
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n, true
		}
		if f, err := t.Float64(); err == nil {
			return f, true
		}
		return t.String(), true
	default:
		return scalarString(t), true
	}
}

func scalarString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

func parseNginx(line string) (Parsed, bool) {
	m := nginxRe.FindStringSubmatch(line)
	if m == nil {
		return Parsed{}, false
	}
	status, _ := strconv.Atoi(m[4])
	var bytesSent int64
	if m[5] != "-" {
		bytesSent, _ = strconv.ParseInt(m[5], 10, 64)
	}
	fields := map[string]any{
		"method":    m[2],
		"path":      m[3],
		"status":    status,
		"bytes":     bytesSent,
		"client_ip": m[1],
	}
	if m[7] != "" {
		fields["user_agent"] = m[7]
	}
	if m[6] != "" && m[6] != "-" {
		fields["referer"] = m[6]
	}
	return Parsed{
		Level:   LevelFromStatus(status),
		Message: m[2] + " " + m[3] + " " + m[4],
		Fields:  fields,
	}, true
}

// truncate keeps the first n characters (runes) of s.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
