package normalize_test

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/PNU-IoT-Term/Backend_log/internal/normalize"
)

func TestLevel(t *testing.T) {
	tests := map[string]string{
		"ERROR": "error", "err": "error", "Fatal": "error", "critical": "error", "crit": "error",
		"alert": "error", "emerg": "error", "PANIC": "error", "ERROR+2": "error",
		"warn": "warn", "WARNING": "warn",
		"debug": "debug", "TRACE": "debug", "DEBUG-4": "debug",
		"info": "info", "notice": "info", "default": "info", "unknown": "info", "": "info", " Info ": "info",
		"50": "error", "60": "error", "40": "warn", "30": "info", "20": "debug", "10": "debug",
	}
	for in, want := range tests {
		if got := normalize.Level(in); got != want {
			t.Errorf("Level(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLineSlogJSON(t *testing.T) {
	raw := `{"time":"2026-12-08T10:00:00.123Z","level":"ERROR","msg":"failed to query documents","request_id":"d3efcebd2216","method":"GET","path":"/api/v1/documents","status":500,"latency_ms":24,"ratio":0.5,"ok":false,"nil":null,"err":{"code":"E1"},"tags":["a","b"]}`
	p := normalize.Line(raw, "")
	if p.Level != "error" || p.Message != "failed to query documents" {
		t.Fatalf("got level=%q message=%q", p.Level, p.Message)
	}
	want := map[string]any{
		"request_id": "d3efcebd2216", "method": "GET", "path": "/api/v1/documents",
		"status": int64(500), "latency_ms": int64(24), "ratio": 0.5, "ok": false,
		"err": `{"code":"E1"}`, "tags": `["a","b"]`,
	}
	if !reflect.DeepEqual(p.Fields, want) {
		t.Errorf("fields =\n%#v\nwant\n%#v", p.Fields, want)
	}
}

func TestLineJSONAlternateKeys(t *testing.T) {
	p := normalize.Line(`{"@timestamp":"x","severity":"warning","message":"disk almost full","ts":1}`, "error")
	if p.Level != "warn" || p.Message != "disk almost full" || len(p.Fields) != 0 {
		t.Errorf("got %+v", p)
	}
	// No level in the line: the fallback label decides.
	p = normalize.Line(`{"msg":"hello"}`, "ERROR")
	if p.Level != "error" {
		t.Errorf("fallback level = %q", p.Level)
	}
	p = normalize.Line(`{"msg":"hello"}`, "")
	if p.Level != "info" {
		t.Errorf("default level = %q", p.Level)
	}
	// pino numeric level
	p = normalize.Line(`{"level":50,"msg":"boom"}`, "")
	if p.Level != "error" {
		t.Errorf("numeric level = %q", p.Level)
	}
	// JSON without msg keeps the line as message.
	p = normalize.Line(`{"level":"info","foo":"bar"}`, "")
	if p.Message != `{"level":"info","foo":"bar"}` || p.Fields["foo"] != "bar" {
		t.Errorf("no-msg JSON = %+v", p)
	}
}

func TestLineNginx(t *testing.T) {
	tests := []struct {
		raw, level, msg string
		status          int
	}{
		{`10.128.2.1 - - [08/Dec/2026:10:00:00 +0000] "GET /mypage HTTP/1.1" 200 612 "-" "Mozilla/5.0 Chrome/131"`, "info", "GET /mypage 200", 200},
		{`10.128.2.1 - - [08/Dec/2026:10:00:00 +0000] "GET /missing HTTP/1.1" 404 153 "https://x/" "curl/8"`, "warn", "GET /missing 404", 404},
		{`10.128.2.1 - - [08/Dec/2026:10:00:00 +0000] "POST /api/v1/documents HTTP/1.1" 502 157 "-" "Safari/18"`, "error", "POST /api/v1/documents 502", 502},
	}
	for _, tc := range tests {
		p := normalize.Line(tc.raw, "")
		if p.Level != tc.level || p.Message != tc.msg {
			t.Errorf("Line(%q) = level %q msg %q", tc.raw, p.Level, p.Message)
		}
		if p.Fields["status"] != tc.status || p.Fields["client_ip"] != "10.128.2.1" || p.Fields["user_agent"] == "" {
			t.Errorf("fields = %#v", p.Fields)
		}
	}
	p := normalize.Line(tests[1].raw, "")
	if p.Fields["method"] != "GET" || p.Fields["path"] != "/missing" || p.Fields["bytes"] != int64(153) || p.Fields["referer"] != "https://x/" {
		t.Errorf("nginx fields = %#v", p.Fields)
	}
	// "-" for bytes
	p = normalize.Line(`1.2.3.4 - - [08/Dec/2026:10:00:00 +0000] "GET / HTTP/1.1" 304 - "-" "ua"`, "")
	if p.Fields["bytes"] != int64(0) || p.Level != "info" {
		t.Errorf("dash bytes = %#v", p.Fields)
	}
}

func TestLineText(t *testing.T) {
	stack := "panic: runtime error: index out of range\n\ngoroutine 1 [running]:\nmain.main()\n\t/app/main.go:10 +0x1d\n"
	p := normalize.Line(stack, "error")
	if p.Level != "error" || !strings.HasPrefix(p.Message, "panic: runtime error") || strings.HasSuffix(p.Message, "\n") {
		t.Errorf("stack trace = %+v", p)
	}
	if len(p.Fields) != 0 || p.Fields == nil {
		t.Errorf("text fields must be empty non-nil map, got %#v", p.Fields)
	}

	p = normalize.Line("", "")
	if p.Level != "info" || p.Message != "" || p.Fields == nil {
		t.Errorf("empty line = %+v", p)
	}

	p = normalize.Line(`{"level":"error","msg":"cut`, "")
	if p.Level != "info" || p.Message != `{"level":"error","msg":"cut` {
		t.Errorf("broken JSON = %+v", p)
	}

	p = normalize.Line(`{"a":1} trailing`, "warn")
	if p.Level != "warn" || len(p.Fields) != 0 {
		t.Errorf("JSON with trailing text = %+v", p)
	}

	long := strings.Repeat("가", 2000)
	p = normalize.Line(long, "")
	if utf8.RuneCountInString(p.Message) != normalize.MaxTextMessage || !utf8.ValidString(p.Message) {
		t.Errorf("long line message has %d runes", utf8.RuneCountInString(p.Message))
	}
}
