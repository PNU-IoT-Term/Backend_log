package loki

import (
	"strings"
	"testing"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
)

func testServices(t *testing.T) []config.Service {
	t.Helper()
	svcs, err := config.ParseServices("data-api=^backend-,frontend=^frontend-,log-api=^log-api-")
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

func TestSelector(t *testing.T) {
	b := Builder{Schema: ViaQ, Namespace: "devledger"}
	svcs := testServices(t)
	got := b.Selector(svcs[:2])
	want := `{kubernetes_namespace_name="devledger", kubernetes_pod_name=~".*(?:^backend-).*|.*(?:^frontend-).*"}`
	if got != want {
		t.Errorf("Selector =\n%s\nwant\n%s", got, want)
	}
	o := Builder{Schema: OTel, Namespace: "devledger"}
	if got := o.Selector(svcs[:1]); got != `{k8s_namespace_name="devledger", k8s_pod_name=~".*(?:^backend-).*"}` {
		t.Errorf("OTel Selector = %s", got)
	}
}

func TestSelectorEscapesConfigRegex(t *testing.T) {
	svcs, _ := config.ParseServices(`odd=^a\d"b`)
	got := Builder{Schema: ViaQ, Namespace: "devledger"}.Selector(svcs)
	if !strings.Contains(got, `kubernetes_pod_name=~".*(?:^a\\d\"b).*"`) {
		t.Errorf("regex not escaped as a string literal: %s", got)
	}
}

func TestLogQueryViaQ(t *testing.T) {
	b := Builder{Schema: ViaQ, Namespace: "devledger"}
	f := Filter{Services: testServices(t)[:1]}
	got := b.LogQuery(f)
	want := `{kubernetes_namespace_name="devledger", kubernetes_pod_name=~".*(?:^backend-).*"}` +
		` | json app_line="message", env_level="level" | line_format "{{.app_line}}" | drop app_line` +
		` | json app_level="level", app_severity="severity" | regexp "\" (?P<app_status>[1-5][0-9]{2}) "`
	if got != want {
		t.Errorf("LogQuery =\n%s\nwant\n%s", got, want)
	}
}

func TestLogQuerySearchEscaping(t *testing.T) {
	b := Builder{Schema: ViaQ, Namespace: "devledger"}
	svcs := testServices(t)[:1]

	// Regex metacharacters are quoted, then the whole thing is a string literal.
	got := b.LogQuery(Filter{Services: svcs, Q: `a.b*(c)`})
	if strings.Count(got, `|~ "(?i)a\\.b\\*\\(c\\)"`) != 2 {
		t.Errorf("plain search should appear as envelope prefilter and app-line filter:\n%s", got)
	}

	// Quotes and backslashes are escaped and skip the envelope prefilter,
	// because JSON stores them escaped.
	got = b.LogQuery(Filter{Services: svcs, Q: `say "hi" \ bye`})
	wantFilter := `|~ "(?i)say \"hi\" \\\\ bye"`
	if strings.Count(got, wantFilter) != 1 {
		t.Errorf("want exactly one app-line filter %s in:\n%s", wantFilter, got)
	}
	if strings.Index(got, wantFilter) < strings.Index(got, "line_format") {
		t.Errorf("unsafe search must come after line_format:\n%s", got)
	}

	// Injection attempt stays inside the literal.
	got = b.LogQuery(Filter{Services: svcs, Q: `"} |= "x`})
	if !strings.Contains(got, `|~ "(?i)\"\\} \\|= \"x"`) {
		t.Errorf("injection not neutralized:\n%s", got)
	}
}

func TestLogQueryRequestID(t *testing.T) {
	b := Builder{Schema: ViaQ, Namespace: "devledger"}
	got := b.LogQuery(Filter{Services: testServices(t)[:1], RequestID: "d3ef.cebd-22_16"})
	for _, want := range []string{
		`|= "d3ef.cebd-22_16" | json app_line=`, // envelope prefilter
		`, app_rid="request_id"`,
		`| app_rid="d3ef.cebd-22_16"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestLogQueryLevels(t *testing.T) {
	b := Builder{Schema: ViaQ, Namespace: "devledger"}
	svcs := testServices(t)[:1]

	got := b.LogQuery(Filter{Services: svcs, Levels: []string{"error"}})
	for _, want := range []string{
		`app_level=~"(?i)(error|err|fatal|critical|crit|alert|emerg|panic|[5-9][0-9]|[1-9][0-9]{2,})([+-][0-9]+)?"`,
		` or env_level=~`, ` or level=~`, ` or app_status=~"5[0-9]{2}"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// info is the catch-all: no coarse filter, filtering happens in Go.
	got = b.LogQuery(Filter{Services: svcs, Levels: []string{"error", "info"}})
	if strings.Contains(got, "app_level=~") {
		t.Errorf("info must not add a coarse filter:\n%s", got)
	}
}

func TestCountQuery(t *testing.T) {
	b := Builder{Schema: OTel, Namespace: "devledger"}
	got := b.CountQuery(Filter{Services: testServices(t)[:1], Q: "x"}, 1800)
	want := `sum by (app_level, app_severity, app_status, severity_text, detected_level, level) (count_over_time(` +
		`{k8s_namespace_name="devledger", k8s_pod_name=~".*(?:^backend-).*"} |~ "(?i)x"` +
		` | json app_level="level", app_severity="severity" | regexp "\" (?P<app_status>[1-5][0-9]{2}) "` +
		` | drop __error__, __error_details__ [1800s]))`
	if got != want {
		t.Errorf("CountQuery =\n%s\nwant\n%s", got, want)
	}
}

func TestLevelFromLabels(t *testing.T) {
	b := Builder{Schema: ViaQ}
	tests := []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"app_level": "ERROR", "env_level": "info"}, "error"},
		{map[string]string{"app_severity": "warning"}, "warn"},
		{map[string]string{"app_status": "502"}, "error"},
		{map[string]string{"app_status": "404"}, "warn"},
		{map[string]string{"env_level": "debug"}, "debug"},
		{map[string]string{"level": "crit"}, "error"},
		{map[string]string{}, "info"},
	}
	for _, tc := range tests {
		if got := b.LevelFromLabels(tc.labels); got != tc.want {
			t.Errorf("LevelFromLabels(%v) = %q, want %q", tc.labels, got, tc.want)
		}
	}
}

func TestCursorRoundTrip(t *testing.T) {
	c := Cursor{TsNs: 1765200000123000000, N: 3}
	got, err := DecodeCursor(c.Encode())
	if err != nil || got != c {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "!!", "MTIz", "YS4x", "MTIzLjA", "MTIzLjk5OTk5"} {
		if _, err := DecodeCursor(bad); err == nil {
			t.Errorf("DecodeCursor(%q) accepted", bad)
		}
	}
}
