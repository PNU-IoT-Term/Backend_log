package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
)

func lookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := env[k]; return v, ok }
}

func TestRunFailsFastOnBadConfig(t *testing.T) {
	err := run(context.Background(), lookup(map[string]string{}), slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "SERVICES is required") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestNewHandlerRequiresToken(t *testing.T) {
	env := map[string]string{
		"SERVICES": "data-api=^backend-", "LOKI_URL": "http://loki", "AUTH_MODE": "none",
		"TOKEN_FILE": filepath.Join(t.TempDir(), "missing"),
	}
	err := run(context.Background(), lookup(env), slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "TOKEN_FILE") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestHandlerWiring(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgEnv := map[string]string{
		"SERVICES": "data-api=^backend-,frontend=^frontend-", "LOKI_URL": "http://127.0.0.1:1",
		"AUTH_MODE": "jwt", "JWT_SECRET": strings.Repeat("k", 32), "TOKEN_FILE": tokenFile,
		"CA_FILE": "",
	}
	cfg, err := config.Load(lookup(cfgEnv))
	if err != nil {
		t.Fatal(err)
	}
	h, err := newHandler(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{
		"/healthz":              http.StatusOK,
		"/readyz":               http.StatusOK,
		"/metrics":              http.StatusOK,
		"/api/logs/v1/services": http.StatusUnauthorized,
		"/api/metrics/v1/pods":  http.StatusUnauthorized,
		"/api/logs/v1/unknown":  http.StatusNotFound,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s → %d, want %d", path, rec.Code, want)
		}
		if rec.Header().Get("X-Request-Id") == "" {
			t.Errorf("%s: missing X-Request-Id", path)
		}
	}
}
