package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jveko/trellis/internal/app"
	"github.com/jveko/trellis/internal/config"
)

var (
	version   = "dev"
	commit    = ""
	buildDate = ""
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "trellis:", err)
		os.Exit(1)
	}
}

func run(args []string) (retErr error) {
	command := "serve"
	if len(args) > 0 {
		switch args[0] {
		case "serve", "mcp-stdio", "providers", "keys", "tokens", "stats", "errors", "version", "healthcheck", "help", "-h", "--help":
			command = args[0]
			args = args[1:]
		default:
			return fmt.Errorf("unknown command %q (run `trellis help`)", args[0])
		}
	}

	switch command {
	case "help", "-h", "--help":
		usage(os.Stdout)
		return nil
	case "version":
		fmt.Println(versionInfo())
		return nil
	case "healthcheck":
		return runHealthcheck(args)
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	switch command {
	case "keys":
		return runKeys(cfg.DBPath, args)
	case "tokens":
		return runTokens(cfg.DBPath, cfg.TokenRPMLimit, cfg.TokenDailyLimit, args)
	case "stats":
		return runStats(cfg.DBPath, args)
	case "errors":
		return runErrors(cfg.DBPath, args)
	}
	logger := newLogger(cfg)
	application, err := app.New(cfg, version, logger)
	if err != nil {
		return err
	}
	defer func() {
		if err := application.Close(); err != nil {
			logger.Error("close application failed", "error", err)
			if retErr == nil {
				retErr = fmt.Errorf("close application: %w", err)
			}
		}
	}()

	switch command {
	case "providers":
		for _, p := range application.Health(context.Background()) {
			_, _ = fmt.Fprintf(os.Stdout, "%-10s configured=%-5t status=%-16s keys=%d circuit=%s search=%-5t extract=%t\n",
				p.Name, p.Configured, p.Status, p.AvailableKeys, p.CircuitState, p.Search, p.Extract)
		}
		return nil
	case "mcp-stdio":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return application.RunMCPStdio(ctx)
	case "serve":
		return serve(cfg, application, logger, args)
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func serve(cfg config.Config, application *app.App, logger *slog.Logger, args []string) error {
	addr := cfg.Addr
	flags := flag.NewFlagSet("trellis serve", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.StringVar(&addr, "addr", addr, "listen address")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	// Agent calls can legitimately run long; provider timeouts bound work, so
	// WriteTimeout is left unset while header and idle reads stay tight.
	server := &http.Server{
		Handler:           securityHeaders(application.Handler()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(listener)
	}()
	logger.Info("trellis listening",
		"addr", listener.Addr().String(),
		"version", version,
		"search_providers", application.SearchProviderNames(),
		"extract_providers", application.ExtractProviderNames(),
	)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		logger.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			if closeErr := server.Close(); closeErr != nil {
				logger.Error("server close failed", "error", closeErr)
			}
			return err
		}
		logger.Info("shutdown complete")
		return nil
	}
}

func newLogger(cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if strings.HasPrefix(r.URL.Path, "/v1/") ||
			r.URL.Path == "/mcp" || strings.HasPrefix(r.URL.Path, "/mcp/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func versionInfo() string {
	c := commit
	if c == "" {
		c = "unknown"
	}
	b := buildDate
	if b == "" {
		b = "unknown"
	}
	return fmt.Sprintf("trellis %s (commit %s, built %s)", version, c, b)
}

func runHealthcheck(args []string) error {
	defaultURL := "http://127.0.0.1:8080/healthz"
	if v := strings.TrimSpace(os.Getenv("TRELLIS_HEALTHCHECK_URL")); v != "" {
		defaultURL = v
	}
	target := defaultURL
	timeout := 3 * time.Second
	flags := flag.NewFlagSet("trellis healthcheck", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.StringVar(&target, "url", defaultURL, "health endpoint URL")
	flags.DurationVar(&timeout, "timeout", timeout, "request timeout")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(target) == "" {
		return errors.New("healthcheck: url must not be empty")
	}
	if timeout <= 0 {
		return errors.New("healthcheck: timeout must be greater than zero")
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: GET %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("healthcheck: read response from %s: %w", target, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: GET %s returned status %d, want 200", target, resp.StatusCode)
	}
	return nil
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Trellis aggregates web search and URL extraction providers for agents.

Usage:
  trellis serve [-addr :8080]     run the HTTP API, MCP endpoint, and web console
  trellis mcp-stdio               run MCP over stdin/stdout
  trellis providers               list provider health (no secrets)
  trellis keys list [provider]    list SQLite-stored keys (masked)
  trellis keys add <provider> <key|-> [label]
  trellis keys enable <id>        enable a key (resets strikes/cooldown)
  trellis keys disable <id>       disable a key
  trellis keys remove <id>        delete a key
  trellis tokens list             list API tokens (masked) with limits
  trellis tokens add [--admin] [-rpm N] [-daily N] <name>
  trellis tokens enable|disable|remove <id>
  trellis stats [-since 24h] [-json]  request/latency/cost stats from SQLite
  trellis errors [-since 24h] [-limit 20] [-status 5xx] [-code CODE] [-path PATH]
                [-tool TOOL] [-provider NAME] [-json]  recent failed requests
  trellis healthcheck [-url URL] [-timeout 3s]  probe the HTTP health endpoint
  trellis version                 print the build version
  trellis help                    show this help

Environment:
  TRELLIS_DB_PATH                         SQLite database path (default trellis.db)
  TRELLIS_ADDR, TRELLIS_LOG_LEVEL, TRELLIS_LOG_FORMAT, TRELLIS_ALLOW_PRIVATE_IPS
  TRELLIS_SHUTDOWN_TIMEOUT                graceful shutdown timeout (default 5s)
  TRELLIS_HEALTHCHECK_URL                 default URL for trellis healthcheck
  TRELLIS_<NAME>_API_KEY    single key (default; NAME=EPOCHAL, EXA, FIRECRAWL, PARALLEL,
                            TAVILY, YOU, JINA)
  TRELLIS_<NAME>_API_KEYS   optional comma-separated key pool
  TRELLIS_<NAME>_BASE_URL   provider base URL override
  TRELLIS_<NAME>_WEIGHT     quality blend weight multiplier
  TRELLIS_<NAME>_COST       informational cost per call (USD)
  TRELLIS_KEY_REENABLE_AFTER
  TRELLIS_JINA_KEYLESS, TRELLIS_ARXIV_ENABLED
  TRELLIS_REQUIRE_AUTH, TRELLIS_TOKEN_RPM, TRELLIS_TOKEN_DAILY_LIMIT
  TRELLIS_RATE_LIMIT_RETRY_BUDGET
  TRELLIS_NATIVE_ALLOWED_DOMAINS, TRELLIS_EXTRACT_MAX_TOTAL_CHARS
  TRELLIS_PROVIDER_PRIORITY, TRELLIS_EXTRACT_PRIORITY
  TRELLIS_RESEARCH_PAGE_SIZE, TRELLIS_CURSOR_SECRET
  TRELLIS_STATE_FLUSH_INTERVAL, TRELLIS_REQUEST_LOG_RETENTION, TRELLIS_REQUEST_LOG_MAX_ROWS
  TRELLIS_SEARCH_TIMEOUT, TRELLIS_EXTRACT_TIMEOUT
  TRELLIS_SEARCH_CACHE_TTL, TRELLIS_EXTRACT_CACHE_TTL, TRELLIS_CACHE_CAPACITY
  TRELLIS_MAX_BODY_BYTES
`)
}
