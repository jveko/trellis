package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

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
		fmt.Fprintln(os.Stderr, "trellisctl:", err)
		os.Exit(1)
	}
}

func run(args []string) (retErr error) {
	if len(args) == 0 {
		usage(os.Stdout)
		return nil
	}
	command := args[0]
	args = args[1:]

	switch command {
	case "help", "-h", "--help":
		usage(os.Stdout)
		return nil
	case "version":
		fmt.Println(versionInfo())
		return nil
	case "keys", "tokens", "stats", "errors", "providers":
	default:
		return fmt.Errorf("unknown command %q (run `trellisctl help`)", command)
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

	for _, p := range application.Health(context.Background()) {
		_, _ = fmt.Fprintf(os.Stdout, "%-10s configured=%-5t status=%-16s keys=%d circuit=%s search=%-5t extract=%t\n",
			p.Name, p.Configured, p.Status, p.AvailableKeys, p.CircuitState, p.Search, p.Extract)
	}
	return nil
}

func newLogger(cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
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
	return fmt.Sprintf("trellisctl %s (commit %s, built %s)", version, c, b)
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `trellisctl administers a Trellis server's SQLite state offline.

It is an offline/admin CLI and is not shipped in the server container image.
Changes apply on the next server start, except newly added tokens which are
usable on first presentation without a restart.

Usage:
  trellisctl providers               list provider health (no secrets)
  trellisctl keys list [provider]    list SQLite-stored keys (masked)
  trellisctl keys add <provider> <key|-> [label]
  trellisctl keys enable <id>        enable a key (resets strikes/cooldown)
  trellisctl keys disable <id>       disable a key
  trellisctl keys remove <id>        delete a key
  trellisctl tokens list             list API tokens (masked) with limits
  trellisctl tokens add [--admin] [-rpm N] [-daily N] <name>
  trellisctl tokens enable|disable|remove <id>
  trellisctl stats [-since 24h] [-json]  request/latency/cost stats from SQLite
  trellisctl errors [-since 24h] [-limit 20] [-status 5xx] [-code CODE] [-path PATH]
                   [-tool TOOL] [-provider NAME] [-json]  recent failed requests
  trellisctl version                 print the build version
  trellisctl help                    show this help

Environment:
  TRELLIS_DB_PATH                         SQLite database path (default trellis.db)
  TRELLIS_TOKEN_RPM, TRELLIS_TOKEN_DAILY_LIMIT  default token limits
  TRELLIS_<NAME>_API_KEY, TRELLIS_<NAME>_API_KEYS, TRELLIS_<NAME>_BASE_URL
  TRELLIS_<NAME>_WEIGHT, TRELLIS_<NAME>_COST, TRELLIS_PROVIDER_PRIORITY
  TRELLIS_JINA_KEYLESS, TRELLIS_ARXIV_ENABLED, TRELLIS_KEY_REENABLE_AFTER
`)
}
