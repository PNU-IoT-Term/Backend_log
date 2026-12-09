package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/PNU-IoT-Term/Backend_log/internal/api"
	"github.com/PNU-IoT-Term/Backend_log/internal/auth"
	"github.com/PNU-IoT-Term/Backend_log/internal/config"
	"github.com/PNU-IoT-Term/Backend_log/internal/loki"
	"github.com/PNU-IoT-Term/Backend_log/internal/observe"
	"github.com/PNU-IoT-Term/Backend_log/internal/prom"
	"github.com/PNU-IoT-Term/Backend_log/internal/upstream"
)

const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 10 * time.Second
	writeSlack        = 5 * time.Second
	jwtLeeway         = 30 * time.Second
)

func main() {
	logger := slog.New(observe.ContextHandler{Handler: slog.NewJSONHandler(os.Stdout, nil)})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.LookupEnv, logger); err != nil {
		logger.Error("server exited with error", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run(ctx context.Context, lookupEnv func(string) (string, bool), logger *slog.Logger) error {
	cfg, err := config.Load(lookupEnv)
	if err != nil {
		return err
	}
	handler, err := newHandler(cfg, logger)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf(":%d", cfg.Port)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      budget(cfg) + writeSlack,
		IdleTimeout:       idleTimeout,
	}
	return serve(ctx, srv, ln, shutdownTimeout, logger)
}

// budget is the total upstream time one API request may use.
func budget(cfg config.Config) time.Duration { return 2 * cfg.UpstreamTimeout }

// newHandler wires config into clients, auth and routes.
func newHandler(cfg config.Config, logger *slog.Logger) (http.Handler, error) {
	var tokens upstream.TokenSource
	if cfg.Token != "" {
		tokens = upstream.StaticToken(cfg.Token)
	} else {
		ft := &upstream.FileToken{Path: cfg.TokenFile}
		if _, err := ft.Token(); err != nil {
			return nil, fmt.Errorf("TOKEN is empty and TOKEN_FILE is unusable: %w", err)
		}
		tokens = ft
	}

	if cfg.InsecureSkipVerify {
		logger.Warn("TLS verification disabled for upstreams (INSECURE_SKIP_VERIFY=true); use only with local port-forward")
	}
	if !cfg.CAFileExplicit && !config.FileExists(cfg.CAFile) {
		logger.Warn("service CA file not found; trusting system CAs only", slog.String("ca_file", cfg.CAFile))
	}
	httpClient, err := upstream.NewHTTPClient(cfg.CAFile, cfg.CAFileExplicit, cfg.InsecureSkipVerify)
	if err != nil {
		return nil, err
	}

	metrics := observe.NewMetrics()
	lokiUp := upstream.New(upstream.Options{
		Name: upstream.Loki, BaseURL: cfg.LokiURL, Token: tokens, HTTP: httpClient,
		Timeout: cfg.UpstreamTimeout, Logger: logger, Observer: metrics,
	})
	promUp := upstream.New(upstream.Options{
		Name: upstream.Prometheus, BaseURL: cfg.PromURL, Token: tokens, HTTP: httpClient,
		Timeout: cfg.UpstreamTimeout, Logger: logger, Observer: metrics,
		Query: url.Values{"namespace": {cfg.Namespace}},
	})

	var mw auth.Middleware
	switch cfg.AuthMode {
	case config.AuthJWT:
		mw = auth.JWT(auth.HS256{Secret: cfg.JWTSecret, Leeway: jwtLeeway}, api.WriteError)
	default:
		logger.Warn("auth disabled", slog.String("auth_mode", cfg.AuthMode))
		mw = auth.None()
	}

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	api.Register(mux, api.Deps{
		Services:  cfg.Services,
		Namespace: cfg.Namespace,
		Logs:      loki.New(lokiUp, loki.SchemaByName(cfg.LokiSchema), cfg.Namespace, cfg.Services, logger),
		Metrics:   prom.New(promUp, cfg.Namespace, cfg.Services, logger),
		Auth:      mw,
		Ready: func(context.Context) error {
			_, err := tokens.Token()
			return err
		},
		Logger: logger,
		Budget: budget(cfg),
	})

	names := make([]string, len(cfg.Services))
	for i, s := range cfg.Services {
		names[i] = s.Name
	}
	logger.Info("log-api configured",
		slog.String("namespace", cfg.Namespace),
		slog.Any("services", names),
		slog.String("loki_schema", cfg.LokiSchema),
		slog.String("auth_mode", cfg.AuthMode))
	return observe.Middleware(logger, metrics, mux), nil
}

func serve(ctx context.Context, srv *http.Server, ln net.Listener, drainTimeout time.Duration, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	logger.Info("server listening", slog.String("addr", ln.Addr().String()))

	select {
	case err := <-errCh:
		return errors.Join(err, shutdownServer(srv, drainTimeout))
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}
	if err := shutdownServer(srv, drainTimeout); err != nil {
		return err
	}
	if err := <-errCh; err != nil {
		return err
	}
	logger.Info("server stopped")
	return nil
}

func shutdownServer(srv *http.Server, timeout time.Duration) error {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("graceful shutdown failed: %w", err), srv.Close())
	}
	return nil
}
