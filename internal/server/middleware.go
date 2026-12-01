package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"corelink/internal/apierr"
)

type ctxKey int

const ridKey ctxKey = 0

func RequestID(ctx context.Context) string {
	s, _ := ctx.Value(ridKey).(string)
	return s
}

var ridRe = regexp.MustCompile(`^[\w.-]{1,128}$`)

func newRID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// statusRecorder captures status/bytes for access logs while keeping Flush/deadline support.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusRecorder) WriteHeader(c int) {
	if s.status == 0 {
		s.status = c
	}
	s.ResponseWriter.WriteHeader(c)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// withCommon adds request id, panic recovery and access logging.
func (s *Server) withCommon(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := r.Header.Get("X-Request-Id")
		if !ridRe.MatchString(rid) {
			rid = newRID()
		}
		w.Header().Set("X-Request-Id", rid)
		ctx := context.WithValue(r.Context(), ridKey, rid)
		rec := &statusRecorder{ResponseWriter: w}
		start := time.Now()

		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				s.log.Error("panic", "rid", rid, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				if rec.status == 0 {
					apierr.Write(rec, apierr.New(500, "internal_error", "Internal error"))
				}
			}
			lvl := slog.LevelInfo
			if r.URL.Path == "/healthz" {
				lvl = slog.LevelDebug
			}
			s.log.Log(ctx, lvl, "http", "rid", rid, "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "bytes", rec.bytes, "ms", time.Since(start).Milliseconds(), "remote", clientIP(r))
		}()
		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}

func clientIP(r *http.Request) string {
	if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
		return strings.TrimSpace(strings.Split(xf, ",")[0])
	}
	return r.RemoteAddr
}

// auth checks the bearer token (or TOKEN_HEADER) against configured tokens in constant time.
// Failures return an OpenAI-style 401.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := ""
		if s.cfg.TokenHeader != "" {
			got = strings.TrimSpace(r.Header.Get(s.cfg.TokenHeader))
		}
		if got == "" {
			if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
				got = strings.TrimSpace(a[7:])
			}
		}
		if got == "" || !s.tokenOK(got) {
			s.log.Debug("auth rejected", "rid", RequestID(r.Context()), "remote", clientIP(r), "path", r.URL.Path)
			apierr.Write(w, apierr.New(401, "invalid_api_key", "Incorrect API key provided"))
			return
		}
		next(w, r)
	}
}

func (s *Server) tokenOK(got string) bool {
	g := sha256.Sum256([]byte(got))
	ok := 0
	for _, t := range s.cfg.Tokens { // compare against all tokens, no early exit
		e := sha256.Sum256([]byte(t))
		ok |= subtle.ConstantTimeCompare(g[:], e[:])
	}
	return ok == 1
}

// limit caps concurrent in-flight requests (0 = unlimited).
func (s *Server) limit(next http.HandlerFunc) http.HandlerFunc {
	if s.sem == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
			next(w, r)
		default:
			w.Header().Set("Retry-After", "1")
			apierr.Write(w, apierr.New(429, "too_many_requests", "server busy, retry shortly"))
		}
	}
}
