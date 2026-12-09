// Package upstream is the shared HTTP client used to query LokiStack and
// Thanos Querier with the ServiceAccount token.
package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// MaxBodyBytes caps how much of an upstream response is read.
	MaxBodyBytes = 32 << 20
	// CacheTTL is how long identical queries are answered from memory.
	CacheTTL       = 10 * time.Second
	maxCacheItems  = 512
	errBodyLogSize = 512
)

// Upstream names, used in metrics labels and user-facing messages.
const (
	Loki       = "loki"
	Prometheus = "prometheus"
)

// Kind classifies upstream failures so handlers can choose the status code.
type Kind int

const (
	KindUnavailable  Kind = iota // network error, 5xx, bad body → 502
	KindTimeout                  // deadline exceeded → 504
	KindUnauthorized             // 401/403 from upstream → 502 with a permission message
	KindCanceled                 // the caller went away
)

// Error is returned for every failed upstream call. Its message never
// contains the token or the Authorization header.
type Error struct {
	Upstream string
	Kind     Kind
	Status   int
	Err      error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s upstream: status %d: %v", e.Upstream, e.Status, e.Err)
	}
	return fmt.Sprintf("%s upstream: %v", e.Upstream, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Observer records upstream request durations (implemented by internal/observe).
type Observer interface {
	ObserveUpstream(upstream string, d time.Duration)
}

// Options configures a Client.
type Options struct {
	Name     string // Loki or Prometheus
	BaseURL  string
	Token    TokenSource
	HTTP     *http.Client
	Timeout  time.Duration
	Query    url.Values // added to every request (e.g. namespace= for Thanos tenancy)
	Logger   *slog.Logger
	Observer Observer
	Now      func() time.Time
}

// Client performs authenticated GET requests that return JSON.
type Client struct {
	opts  Options
	mu    sync.Mutex
	cache map[string]cacheItem
}

type cacheItem struct {
	body    []byte
	expires time.Time
}

// New returns a Client. HTTP defaults to a client without its own timeout:
// the per-call context carries the deadline.
func New(o Options) *Client {
	if o.HTTP == nil {
		o.HTTP = &http.Client{}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	return &Client{opts: o, cache: map[string]cacheItem{}}
}

// Name is the upstream name given in Options.
func (c *Client) Name() string { return c.opts.Name }

// GetJSON requests BaseURL+path with query q and decodes the JSON body into out.
func (c *Client) GetJSON(ctx context.Context, path string, q url.Values, out any) error {
	body, err := c.Get(ctx, path, q)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return c.fail(ctx, KindUnavailable, 0, fmt.Errorf("decode %s: %w", path, err))
	}
	return nil
}

// Get returns the raw body of a successful (2xx) response.
func (c *Client) Get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	params := url.Values{}
	for k, vs := range c.opts.Query {
		params[k] = append([]string(nil), vs...)
	}
	for k, vs := range q {
		params[k] = append(params[k], vs...)
	}
	target := c.opts.BaseURL + path
	if enc := params.Encode(); enc != "" {
		target += "?" + enc
	}

	if body, ok := c.cached(target); ok {
		return body, nil
	}

	token, err := c.opts.Token.Token()
	if err != nil {
		return nil, c.fail(ctx, KindUnavailable, 0, fmt.Errorf("read token: %w", err))
	}

	callCtx := ctx
	if c.opts.Timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, c.opts.Timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, c.fail(ctx, KindUnavailable, 0, fmt.Errorf("build request: %w", err))
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	start := time.Now()
	resp, err := c.opts.HTTP.Do(req)
	if c.opts.Observer != nil {
		defer func() { c.opts.Observer.ObserveUpstream(c.opts.Name, time.Since(start)) }()
	}
	if err != nil {
		return nil, c.fail(ctx, classify(callCtx, err), 0, scrubURLError(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, c.fail(ctx, classify(callCtx, err), resp.StatusCode, fmt.Errorf("read body: %w", scrubURLError(err)))
	}
	if len(body) > MaxBodyBytes {
		return nil, c.fail(ctx, KindUnavailable, resp.StatusCode, fmt.Errorf("response larger than %d bytes", MaxBodyBytes))
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, c.fail(ctx, KindUnauthorized, resp.StatusCode, fmt.Errorf("permission denied: %s", snippet(body)))
	case resp.StatusCode == http.StatusGatewayTimeout:
		return nil, c.fail(ctx, KindTimeout, resp.StatusCode, fmt.Errorf("upstream timeout: %s", snippet(body)))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, c.fail(ctx, KindUnavailable, resp.StatusCode, fmt.Errorf("unexpected status: %s", snippet(body)))
	}

	c.store(target, body)
	return body, nil
}

// fail wraps err and logs it once. Canceled requests (client went away) are not errors.
func (c *Client) fail(ctx context.Context, kind Kind, status int, err error) error {
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		kind = KindCanceled
	}
	e := &Error{Upstream: c.opts.Name, Kind: kind, Status: status, Err: err}
	if kind != KindCanceled {
		c.opts.Logger.ErrorContext(ctx, "upstream request failed",
			slog.String("upstream", c.opts.Name),
			slog.Int("status", status),
			slog.String("error", err.Error()))
	}
	return e
}

func classify(callCtx context.Context, err error) Kind {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return KindTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return KindTimeout
	}
	return KindUnavailable
}

// scrubURLError drops the request URL (which may carry long queries) from *url.Error.
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

func snippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > errBodyLogSize {
		s = s[:errBodyLogSize] + "…"
	}
	return s
}

func (c *Client) cached(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.cache[key]
	if !ok || c.opts.Now().After(it.expires) {
		return nil, false
	}
	return it.body, true
}

func (c *Client) store(key string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opts.Now()
	if len(c.cache) >= maxCacheItems {
		for k, it := range c.cache {
			if now.After(it.expires) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= maxCacheItems {
			clear(c.cache)
		}
	}
	c.cache[key] = cacheItem{body: body, expires: now.Add(CacheTTL)}
}

// NewHTTPClient builds a transport trusting the system pool plus caFile (if readable).
func NewHTTPClient(caFile string, caRequired, insecure bool) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		switch {
		case err != nil && caRequired:
			return nil, fmt.Errorf("read CA_FILE: %w", err)
		case err == nil:
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("CA_FILE %s contains no PEM certificates", caFile)
			}
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{
		RootCAs:            pool,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecure, //nolint:gosec // local port-forward only, warned at startup
	}
	tr.MaxIdleConnsPerHost = 8
	return &http.Client{Transport: tr}, nil
}
