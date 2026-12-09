package loki

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const baseNs = int64(1765200000000) * 1e6

type fakeLine struct {
	ts     int64
	labels map[string]string
	text   string
}

// fakeLoki answers log queries like Loki: start <= ts < end, newest first, limit.
func fakeLoki(t *testing.T, lines []fakeLine) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		var sel []fakeLine
		for _, l := range lines {
			if l.ts >= start && l.ts < end {
				sel = append(sel, l)
			}
		}
		slices.SortStableFunc(sel, func(a, b fakeLine) int {
			if c := cmp.Compare(b.ts, a.ts); c != 0 {
				return c
			}
			if c := cmp.Compare(labelKey(a.labels), labelKey(b.labels)); c != 0 {
				return c
			}
			return cmp.Compare(a.text, b.text)
		})
		if len(sel) > limit {
			sel = sel[:limit]
		}
		type stream struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"`
		}
		var result []stream
		for _, l := range sel {
			result = append(result, stream{Stream: l.labels, Values: [][2]string{{strconv.FormatInt(l.ts, 10), l.text}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "streams", "result": result},
		})
	}))
}

func newTestClient(t *testing.T, url string) *Client {
	up := upstream.New(upstream.Options{Name: upstream.Loki, BaseURL: url, Token: upstream.StaticToken("test-token")})
	return New(up, ViaQ, "devledger", testServices(t), nil)
}

func pod(name string) map[string]string {
	return map[string]string{"kubernetes_namespace_name": "devledger", "kubernetes_pod_name": name}
}

func TestEntriesPaginationSameTimestamp(t *testing.T) {
	a, b := pod("backend-1"), pod("frontend-1")
	lines := []fakeLine{
		{baseNs + 10, a, `{"level":"INFO","msg":"A"}`},
		{baseNs + 9, a, `{"level":"INFO","msg":"B1"}`},
		{baseNs + 9, a, `{"level":"INFO","msg":"B2"}`},
		{baseNs + 9, b, `{"level":"INFO","msg":"B3"}`},
		{baseNs + 9, b, `{"level":"INFO","msg":"B4"}`},
		{baseNs + 8, a, `{"level":"INFO","msg":"C"}`},
		{baseNs + 7, b, `{"level":"INFO","msg":"D"}`},
		{baseNs - 1, b, `{"level":"INFO","msg":"before range"}`},
	}
	srv := fakeLoki(t, lines)
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	f := Filter{FromMs: baseNs / 1e6, ToMs: baseNs/1e6 + 1000, Services: testServices(t)}
	for _, limit := range []int{1, 2, 3, 4, 100} {
		var got []string
		ids := map[string]bool{}
		var cur *Cursor
		for page := 0; page < 20; page++ {
			if cur != nil {
				// Exercise the opaque string form like the frontend does.
				dec, err := DecodeCursor(cur.Encode())
				if err != nil {
					t.Fatal(err)
				}
				cur = &dec
			}
			entries, next, err := c.Entries(context.Background(), f, limit, cur)
			if err != nil {
				t.Fatalf("limit %d page %d: %v", limit, page, err)
			}
			if len(entries) > limit {
				t.Fatalf("limit %d: page has %d entries", limit, len(entries))
			}
			for _, e := range entries {
				if ids[e.ID] {
					t.Fatalf("limit %d: duplicate id %s", limit, e.ID)
				}
				ids[e.ID] = true
				got = append(got, e.Message)
			}
			if next == nil {
				break
			}
			cur = next
		}
		// Within one timestamp the order is by stream labels then text.
		want := []string{"A", "B1", "B2", "B3", "B4", "C", "D"}
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: got %v, want %v", limit, got, want)
		}
	}
}

func TestEntriesGoFilterFillsPage(t *testing.T) {
	a := pod("backend-1")
	var lines []fakeLine
	for i := range 1200 {
		lvl := "INFO"
		if i%300 == 0 {
			lvl = "ERROR"
		}
		lines = append(lines, fakeLine{baseNs + int64(i)*1000, a, `{"level":"` + lvl + `","msg":"m` + strconv.Itoa(i) + `"}`})
	}
	srv := fakeLoki(t, lines)
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	f := Filter{FromMs: baseNs / 1e6, ToMs: baseNs/1e6 + 10_000, Services: testServices(t), Levels: []string{"error"}}
	entries, next, err := c.Entries(context.Background(), f, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, e := range entries {
		msgs = append(msgs, e.Message)
		if e.Level != "error" || e.Service != "data-api" || e.Namespace != "devledger" || e.Pod != "backend-1" {
			t.Errorf("entry = %+v", e)
		}
	}
	if !slices.Equal(msgs, []string{"m900", "m600", "m300"}) {
		t.Errorf("messages = %v", msgs)
	}
	if next == nil {
		t.Fatal("expected a next cursor (m0 is still left)")
	}
	entries, next, err = c.Entries(context.Background(), f, 3, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Message != "m0" || next != nil {
		t.Errorf("second page = %+v next=%v", entries, next)
	}
}

func TestEntriesRequestIDExactMatch(t *testing.T) {
	a := pod("backend-1")
	lines := []fakeLine{
		{baseNs + 3, a, `{"level":"INFO","msg":"hit","request_id":"abc"}`},
		{baseNs + 2, a, `{"level":"INFO","msg":"mentions abc only"}`},
		{baseNs + 1, a, `{"level":"INFO","msg":"other","request_id":"abcd"}`},
	}
	srv := fakeLoki(t, lines)
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	f := Filter{FromMs: baseNs / 1e6, ToMs: baseNs/1e6 + 1, Services: testServices(t), RequestID: "abc"}
	entries, _, err := c.Entries(context.Background(), f, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Message != "hit" {
		t.Errorf("entries = %+v", entries)
	}
}

func TestEntriesUnauthorized(t *testing.T) {
	srv := fakeLoki(t, nil)
	defer srv.Close()
	up := upstream.New(upstream.Options{Name: upstream.Loki, BaseURL: srv.URL, Token: upstream.StaticToken("wrong")})
	c := New(up, ViaQ, "devledger", testServices(t), nil)
	_, _, err := c.Entries(context.Background(), Filter{FromMs: 1, ToMs: 2, Services: testServices(t)}, 1, nil)
	var ue *upstream.Error
	if !asUpstream(err, &ue) || ue.Kind != upstream.KindUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

func asUpstream(err error, out **upstream.Error) bool {
	ue, ok := err.(*upstream.Error)
	if ok {
		*out = ue
	}
	return ok
}
