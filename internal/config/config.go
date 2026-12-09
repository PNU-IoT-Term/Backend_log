// Package config loads and validates log-api settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPort            = 8080
	DefaultNamespace       = "team5"
	DefaultPromURL         = "https://thanos-querier.openshift-monitoring.svc:9092"
	DefaultTokenFile       = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultCAFile          = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"
	DefaultUpstreamTimeout = 15 * time.Second
	DefaultLokiSchema      = SchemaViaQ

	maxUpstreamTimeout = 2 * time.Minute
	minJWTSecretLen    = 32
)

// Loki data models (see internal/loki/schema.go).
const (
	SchemaViaQ = "viaq"
	SchemaOTel = "otel"
)

// Auth modes (see internal/auth).
const (
	AuthNone = "none"
	AuthJWT  = "jwt"
)

var (
	serviceNameRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	namespaceRe   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Service maps a display name to the pod-name pattern that identifies it.
type Service struct {
	Name    string
	Pattern string         // as configured, e.g. "^backend-"
	Re      *regexp.Regexp // compiled Pattern, unanchored search
}

// UpstreamRegex is the pattern for Loki/Prometheus regex matchers. Those
// matchers are fully anchored, so the pattern is wrapped to keep the same
// "search anywhere" meaning as Re.MatchString. Use it only through a quoted
// string literal (strconv.Quote).
func (s Service) UpstreamRegex() string {
	return ".*(?:" + s.Pattern + ").*"
}

// Config holds validated settings.
type Config struct {
	Port               int
	Namespace          string
	Services           []Service
	LokiURL            string
	LokiSchema         string
	PromURL            string
	TokenFile          string
	Token              string
	CAFile             string
	CAFileExplicit     bool
	InsecureSkipVerify bool
	UpstreamTimeout    time.Duration
	AuthMode           string
	JWTSecret          []byte
}

// Load reads settings through lookupEnv and validates them.
// Any invalid value fails the whole load so the process exits at startup.
func Load(lookupEnv func(string) (string, bool)) (Config, error) {
	cfg := Config{
		Port:            DefaultPort,
		Namespace:       DefaultNamespace,
		LokiSchema:      DefaultLokiSchema,
		PromURL:         DefaultPromURL,
		TokenFile:       DefaultTokenFile,
		CAFile:          DefaultCAFile,
		UpstreamTimeout: DefaultUpstreamTimeout,
	}
	var errs []error

	if v, ok := lookupEnv("PORT"); ok {
		p, err := strconv.Atoi(v)
		switch {
		case err != nil && !isRangeErr(err) && v != "":
			errs = append(errs, fmt.Errorf("PORT must be an integer, got %q", v))
		case err != nil || p < 1 || p > 65535 || strings.HasPrefix(v, "+"):
			errs = append(errs, fmt.Errorf("PORT must be between 1 and 65535, got %q", v))
		default:
			cfg.Port = p
		}
	}

	if v, ok := lookupEnv("TARGET_NAMESPACE"); ok {
		if !namespaceRe.MatchString(v) {
			errs = append(errs, fmt.Errorf("TARGET_NAMESPACE must be a valid namespace name, got %q", v))
		} else {
			cfg.Namespace = v
		}
	}

	if v, ok := lookupEnv("SERVICES"); !ok || strings.TrimSpace(v) == "" {
		errs = append(errs, errors.New("SERVICES is required (name=podRegex,...)"))
	} else if svcs, err := ParseServices(v); err != nil {
		errs = append(errs, err)
	} else {
		cfg.Services = svcs
	}

	if v, ok := lookupEnv("LOKI_URL"); !ok || v == "" {
		errs = append(errs, errors.New("LOKI_URL is required"))
	} else if u, err := parseBaseURL("LOKI_URL", v); err != nil {
		errs = append(errs, err)
	} else {
		cfg.LokiURL = u
	}

	if v, ok := lookupEnv("LOKI_SCHEMA"); ok {
		if v != SchemaViaQ && v != SchemaOTel {
			errs = append(errs, fmt.Errorf("LOKI_SCHEMA must be %q or %q, got %q", SchemaViaQ, SchemaOTel, v))
		} else {
			cfg.LokiSchema = v
		}
	}

	if v, ok := lookupEnv("PROM_URL"); ok {
		if u, err := parseBaseURL("PROM_URL", v); err != nil {
			errs = append(errs, err)
		} else {
			cfg.PromURL = u
		}
	}

	if v, ok := lookupEnv("TOKEN"); ok {
		cfg.Token = strings.TrimSpace(v)
	}
	if v, ok := lookupEnv("TOKEN_FILE"); ok {
		if v == "" {
			errs = append(errs, errors.New("TOKEN_FILE must not be empty"))
		} else {
			cfg.TokenFile = v
		}
	}
	if v, ok := lookupEnv("CA_FILE"); ok {
		cfg.CAFile = v
		cfg.CAFileExplicit = v != ""
	}

	if v, ok := lookupEnv("INSECURE_SKIP_VERIFY"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("INSECURE_SKIP_VERIFY must be true or false, got %q", v))
		} else {
			cfg.InsecureSkipVerify = b
		}
	}

	if v, ok := lookupEnv("UPSTREAM_TIMEOUT"); ok {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > maxUpstreamTimeout {
			errs = append(errs, fmt.Errorf("UPSTREAM_TIMEOUT must be a duration in (0, %s], got %q", maxUpstreamTimeout, v))
		} else {
			cfg.UpstreamTimeout = d
		}
	}

	switch v, _ := lookupEnv("AUTH_MODE"); v {
	case AuthNone:
		cfg.AuthMode = v
	case AuthJWT:
		cfg.AuthMode = v
		secret, _ := lookupEnv("JWT_SECRET")
		if len(secret) < minJWTSecretLen {
			errs = append(errs, fmt.Errorf("JWT_SECRET must be at least %d bytes when AUTH_MODE=jwt", minJWTSecretLen))
		} else {
			cfg.JWTSecret = []byte(secret)
		}
	case "":
		errs = append(errs, errors.New("AUTH_MODE is required (none or jwt)"))
	default:
		errs = append(errs, fmt.Errorf("AUTH_MODE must be %q or %q, got %q", AuthNone, AuthJWT, v))
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ParseServices parses "name=regex,name=regex". Order is preserved.
func ParseServices(v string) ([]Service, error) {
	var out []Service
	seen := map[string]bool{}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("SERVICES has an empty entry")
		}
		name, pattern, ok := strings.Cut(part, "=")
		name = strings.TrimSpace(name)
		pattern = strings.TrimSpace(pattern)
		if !ok || pattern == "" {
			return nil, fmt.Errorf("SERVICES entry %q must be name=podRegex", part)
		}
		if !serviceNameRe.MatchString(name) {
			return nil, fmt.Errorf("SERVICES name %q must match %s", name, serviceNameRe)
		}
		if seen[name] {
			return nil, fmt.Errorf("SERVICES name %q is duplicated", name)
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("SERVICES regex for %q is invalid: %w", name, err)
		}
		seen[name] = true
		out = append(out, Service{Name: name, Pattern: pattern, Re: re})
	}
	return out, nil
}

func parseBaseURL(key, v string) (string, error) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s must be an http(s) URL without query, got %q", key, v)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func isRangeErr(err error) bool {
	var ne *strconv.NumError
	return errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange)
}

// FileExists reports whether path names an existing regular file.
func FileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}
