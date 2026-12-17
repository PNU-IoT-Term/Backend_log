package auth_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PNU-IoT-Term/Backend_log/internal/auth"
)

var secret = []byte(strings.Repeat("k", 32))

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func TestJWTMiddleware(t *testing.T) {
	now := time.Unix(1_765_200_000, 0)
	v := auth.HS256{Secret: secret, Now: func() time.Time { return now }}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := auth.JWT(v, writeErr)(ok)

	exp := now.Add(time.Hour).Unix()
	tests := []struct {
		name   string
		header string
		want   int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"not bearer", "Basic abc", http.StatusUnauthorized},
		{"garbage", "Bearer abc.def", http.StatusUnauthorized},
		{"wrong secret", "Bearer " + auth.SignHS256([]byte(strings.Repeat("x", 32)), auth.Claims{Role: "admin", Expiry: exp}), http.StatusUnauthorized},
		{"expired", "Bearer " + auth.SignHS256(secret, auth.Claims{Role: "admin", Expiry: now.Add(-time.Hour).Unix()}), http.StatusUnauthorized},
		{"no exp", "Bearer " + auth.SignHS256(secret, auth.Claims{Role: "admin"}), http.StatusUnauthorized},
		{"not yet valid", "Bearer " + auth.SignHS256(secret, auth.Claims{Role: "admin", Expiry: exp, NotBef: exp - 10}), http.StatusUnauthorized},
		{"user role", "Bearer " + auth.SignHS256(secret, auth.Claims{Role: "user", Expiry: exp}), http.StatusForbidden},
		{"admin", "Bearer " + auth.SignHS256(secret, auth.Claims{Subject: "u1", Role: "admin", Expiry: exp}), http.StatusNoContent},
		{"admin lowercase scheme", "bearer " + auth.SignHS256(secret, auth.Claims{Role: "admin", Expiry: exp}), http.StatusNoContent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/logs/v1/services", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want >= 400 {
				var body map[string]string
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["error"] == "" {
					t.Errorf("error body = %q", rec.Body.String())
				}
			}
		})
	}
}

func TestJWTMiddlewareCookie(t *testing.T) {
	now := time.Unix(1_765_200_000, 0)
	v := auth.HS256{Secret: secret, Now: func() time.Time { return now }}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := auth.JWT(v, writeErr)(ok)

	exp := now.Add(time.Hour).Unix()
	admin := auth.SignHS256(secret, auth.Claims{Subject: "1", Role: "admin", Expiry: exp})
	member := auth.SignHS256(secret, auth.Claims{Subject: "2", Role: "member", Expiry: exp})
	expired := auth.SignHS256(secret, auth.Claims{Subject: "1", Role: "admin", Expiry: now.Add(-time.Hour).Unix()})
	tests := []struct {
		name, cookie, header string
		want                 int
	}{
		{"admin cookie", admin, "", http.StatusNoContent},
		{"member cookie", member, "", http.StatusForbidden},
		{"expired cookie", expired, "", http.StatusUnauthorized},
		{"garbage cookie", "abc.def", "", http.StatusUnauthorized},
		{"empty cookie", "", "", http.StatusUnauthorized},
		{"bearer wins over cookie", admin, "Bearer " + member, http.StatusForbidden},
		{"bad bearer does not fall back to cookie", admin, "Bearer abc.def", http.StatusUnauthorized},
		{"other scheme uses cookie", admin, "Basic abc", http.StatusNoContent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/logs/v1/services", nil)
			req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: tc.cookie})
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestAlgNoneRejected(t *testing.T) {
	// {"alg":"none"} with an empty signature must not pass.
	tok := "eyJhbGciOiJub25lIn0.eyJyb2xlIjoiYWRtaW4iLCJleHAiOjk5OTk5OTk5OTl9."
	if _, err := (auth.HS256{Secret: secret}).Verify(tok); err == nil {
		t.Fatal("alg=none token accepted")
	}
}

func TestNonePassesThrough(t *testing.T) {
	called := false
	h := auth.None()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if !called {
		t.Fatal("None() blocked the request")
	}
}
