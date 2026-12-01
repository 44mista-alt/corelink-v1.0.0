// Package server wires HTTP routes.
package server

import (
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"corelink/internal/config"
	"corelink/internal/upstream"
)

type Server struct {
	cfg *config.Config
	log *slog.Logger
	up  *upstream.Client
	sem chan struct{}

	modelsMu sync.Mutex
	models   *modelsCache

	inflight atomic.Int64
	started  time.Time
	draining atomic.Bool
}

func New(cfg *config.Config, log *slog.Logger, up *upstream.Client) *Server {
	s := &Server{cfg: cfg, log: log, up: up, started: time.Now()}
	if cfg.MaxConcurrency > 0 {
		s.sem = make(chan struct{}, cfg.MaxConcurrency)
	}
	return s
}

// SetDraining makes /healthz report 503 during shutdown so load balancers stop routing.
func (s *Server) SetDraining() { s.draining.Store(true) }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	chat := s.auth(s.limit(s.handleChat))
	models := s.auth(s.handleModels)
	health := s.auth(s.handleHealth)

	// Standard OpenAI-compatible routes: SDK base_url = https://host/v1
	mux.HandleFunc("POST /v1/chat/completions", chat)
	mux.HandleFunc("GET /v1/models", models)
	mux.HandleFunc("GET /status", health)

	// Unauthenticated liveness probe (returns only "ok").
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if s.draining.Load() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})

	return s.withCommon(mux)
}
