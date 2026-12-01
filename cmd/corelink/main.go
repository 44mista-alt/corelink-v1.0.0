// Command corelink runs the HTTP service.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"corelink/internal/config"
	"corelink/internal/server"
	"corelink/internal/upstream"
)

var version = "dev"

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(2)
	}
	log := newLogger(cfg)
	if cfg.UpstreamAPIKey == "" {
		log.Warn("UPSTREAM_KEY is not set: upstream calls will fail")
	}

	up := &upstream.Client{HTTP: upstream.NewHTTPClient(), MaxRetries: cfg.MaxRetries, RetryBaseDelay: cfg.RetryBaseDelay, Log: log}
	srv := server.New(cfg, log, up)

	hs := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No server-wide Read/WriteTimeout: long non-stream (300s) and streaming responses are
		// governed per request (body read deadline, per-write deadline, context timeouts).
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Info("listening", "addr", cfg.ListenAddr, "version", version,
			"anthropic_mode", cfg.AnthropicMode,
			"non_stream_timeout", cfg.NonStreamTimeout.String(), "heartbeat", cfg.HeartbeatInterval.String())
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	log.Info("shutting down", "grace", cfg.ShutdownTimeout.String())
	srv.SetDraining()
	sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		log.Warn("forced shutdown", "err", err)
		_ = hs.Close()
	}
	log.Info("stopped")
}

func newLogger(cfg *config.Config) *slog.Logger {
	lvl := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: lvl}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}
