package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/PNU-IoT-Term/Backend_log/internal/config"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
}

func baseEnv() map[string]string {
	return map[string]string{
		"SERVICES":  "data-api=^backend-,frontend=^frontend-,log-api=^log-api-",
		"LOKI_URL":  "https://logging-loki-gateway-http.openshift-logging.svc:8080/api/logs/v1/application/",
		"AUTH_MODE": "none",
	}
}

func with(kv ...string) map[string]string {
	env := baseEnv()
	for i := 0; i+1 < len(kv); i += 2 {
		env[kv[i]] = kv[i+1]
	}
	return env
}

func without(key string) map[string]string {
	env := baseEnv()
	delete(env, key)
	return env
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load(mapLookup(baseEnv()))
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Port != config.DefaultPort || cfg.Namespace != "team5" || cfg.PromURL != config.DefaultPromURL ||
		cfg.TokenFile != config.DefaultTokenFile || cfg.CAFile != config.DefaultCAFile ||
		cfg.UpstreamTimeout != 15*time.Second || cfg.InsecureSkipVerify || cfg.LokiSchema != config.SchemaViaQ {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.LokiURL != "https://logging-loki-gateway-http.openshift-logging.svc:8080/api/logs/v1/application" {
		t.Errorf("LokiURL trailing slash not trimmed: %q", cfg.LokiURL)
	}
	var names []string
	for _, s := range cfg.Services {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "data-api,frontend,log-api" {
		t.Errorf("service order = %v", names)
	}
	if !cfg.Services[0].Re.MatchString("backend-7c9d8f6b5-x2k9q") || cfg.Services[0].Re.MatchString("frontend-1") {
		t.Errorf("service regex not compiled as expected")
	}
}

func TestLoadValid(t *testing.T) {
	cfg, err := config.Load(mapLookup(with(
		"PORT", "8081", "TARGET_NAMESPACE", "other-ns", "PROM_URL", "http://localhost:9092",
		"TOKEN", " abc \n", "INSECURE_SKIP_VERIFY", "true", "UPSTREAM_TIMEOUT", "3s",
		"LOKI_SCHEMA", "otel", "CA_FILE", "/tmp/ca.crt",
	)))
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Port != 8081 || cfg.Namespace != "other-ns" || cfg.PromURL != "http://localhost:9092" ||
		cfg.Token != "abc" || !cfg.InsecureSkipVerify || cfg.UpstreamTimeout != 3*time.Second ||
		cfg.LokiSchema != config.SchemaOTel || !cfg.CAFileExplicit {
		t.Errorf("unexpected config: %+v", cfg)
	}
}

func TestLoadJWT(t *testing.T) {
	secret := strings.Repeat("s", 32)
	cfg, err := config.Load(mapLookup(with("AUTH_MODE", "jwt", "JWT_SECRET", secret)))
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.AuthMode != config.AuthJWT || string(cfg.JWTSecret) != secret {
		t.Errorf("jwt config = %+v", cfg)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"missing SERVICES", without("SERVICES"), "SERVICES is required"},
		{"missing LOKI_URL", without("LOKI_URL"), "LOKI_URL is required"},
		{"missing AUTH_MODE", without("AUTH_MODE"), "AUTH_MODE is required"},
		{"bad AUTH_MODE", with("AUTH_MODE", "off"), "AUTH_MODE must be"},
		{"jwt without secret", with("AUTH_MODE", "jwt"), "JWT_SECRET"},
		{"jwt short secret", with("AUTH_MODE", "jwt", "JWT_SECRET", "short"), "JWT_SECRET"},
		{"port text", with("PORT", "abc"), "must be an integer"},
		{"port zero", with("PORT", "0"), "between 1 and 65535"},
		{"port big", with("PORT", "70000"), "between 1 and 65535"},
		{"port empty", with("PORT", ""), "between 1 and 65535"},
		{"namespace", with("TARGET_NAMESPACE", "Bad_NS"), "TARGET_NAMESPACE"},
		{"loki url scheme", with("LOKI_URL", "ftp://x"), "LOKI_URL must be"},
		{"loki url query", with("LOKI_URL", "https://x/?a=1"), "LOKI_URL must be"},
		{"prom url", with("PROM_URL", "not a url"), "PROM_URL must be"},
		{"schema", with("LOKI_SCHEMA", "json"), "LOKI_SCHEMA"},
		{"insecure", with("INSECURE_SKIP_VERIFY", "yes please"), "INSECURE_SKIP_VERIFY"},
		{"timeout text", with("UPSTREAM_TIMEOUT", "soon"), "UPSTREAM_TIMEOUT"},
		{"timeout zero", with("UPSTREAM_TIMEOUT", "0s"), "UPSTREAM_TIMEOUT"},
		{"timeout huge", with("UPSTREAM_TIMEOUT", "1h"), "UPSTREAM_TIMEOUT"},
		{"token file empty", with("TOKEN_FILE", ""), "TOKEN_FILE"},
		{"empty services", with("SERVICES", "  "), "SERVICES is required"},
		{"service no regex", with("SERVICES", "data-api"), "name=podRegex"},
		{"service empty regex", with("SERVICES", "data-api="), "name=podRegex"},
		{"service bad name", with("SERVICES", "Data_API=^b-"), "must match"},
		{"service long name", with("SERVICES", strings.Repeat("a", 33)+"=^b-"), "must match"},
		{"service dup", with("SERVICES", "a=^a-,a=^b-"), "duplicated"},
		{"service bad regex", with("SERVICES", "a=^(a-"), "invalid"},
		{"service empty entry", with("SERVICES", "a=^a-,,b=^b-"), "empty entry"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load(mapLookup(tc.env))
			if err == nil {
				t.Fatalf("Load() expected error containing %q, got %+v", tc.want, cfg)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() error = %q, want substring %q", err.Error(), tc.want)
			}
			if cfg.Services != nil || cfg.LokiURL != "" {
				t.Errorf("Load() returned partial config on error: %+v", cfg)
			}
		})
	}
}

func TestParseServicesTrimsAndKeepsRegexWithEquals(t *testing.T) {
	svcs, err := config.ParseServices(" a = ^a-(x=y)? , b=^b-")
	if err != nil {
		t.Fatal(err)
	}
	if len(svcs) != 2 || svcs[0].Name != "a" || svcs[0].Pattern != "^a-(x=y)?" || svcs[1].Name != "b" {
		t.Errorf("ParseServices = %+v", svcs)
	}
}

func TestUpstreamRegex(t *testing.T) {
	svcs, _ := config.ParseServices("a=^backend-")
	if got := svcs[0].UpstreamRegex(); got != ".*(?:^backend-).*" {
		t.Errorf("UpstreamRegex = %q", got)
	}
}
