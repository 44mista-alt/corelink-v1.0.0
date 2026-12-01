package server

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"time"

	"corelink/internal/apierr"
)

type modelsCache struct {
	at   time.Time
	body []byte
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")

	if len(s.cfg.StaticModels) > 0 {
		type m struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		}
		list := make([]m, 0, len(s.cfg.StaticModels))
		for _, id := range s.cfg.StaticModels {
			list = append(list, m{id, "model", "system"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": list})
		return
	}

	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	if s.models != nil && time.Since(s.models.at) < s.cfg.ModelsCacheTTL {
		w.Header().Set("Cache-Control", "private, max-age=60")
		_, _ = w.Write(s.models.body)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	body, err := s.up.Get(ctx, s.cfg.UpstreamBaseURL+"/models", map[string]string{"Authorization": "Bearer " + s.cfg.UpstreamAPIKey})
	if err != nil {
		s.log.Warn("models upstream failed", "rid", RequestID(r.Context()), "err", err.Error())
		if s.models != nil {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Cache", "stale")
			_, _ = w.Write(s.models.body)
			return
		}
		apierr.Write(w, apierr.New(502, "upstream_error", "could not load models"))
		return
	}
	s.models = &modelsCache{at: time.Now(), body: body}
	w.Header().Set("Cache-Control", "private, max-age=60")
	_, _ = w.Write(body)
}

// handleHealth reports configuration presence only (never values, prefixes or lengths).
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	env := map[string]bool{"upstream_key": s.cfg.UpstreamAPIKey != ""}
	ok := s.cfg.UpstreamAPIKey != "" && !s.draining.Load()
	status, code := "ok", http.StatusOK
	if !ok {
		status, code = "degraded", http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":     status,
		"env":        env,
		"time":       time.Now().UTC().Format(time.RFC3339),
		"uptime_s":   int(time.Since(s.started).Seconds()),
		"inflight":   s.inflight.Load(),
		"goroutines": runtime.NumGoroutine(),
		"timeouts": map[string]string{
			"non_stream":         s.cfg.NonStreamTimeout.String(),
			"stream_idle":        s.cfg.StreamIdleTimeout.String(),
			"stream_max":         s.cfg.StreamMaxDuration.String(),
			"heartbeat_interval": s.cfg.HeartbeatInterval.String(),
		},
	})
}
