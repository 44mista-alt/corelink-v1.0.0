// Package config loads service settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr string

	// Accepted access tokens (comma-separated, allows rotation). Sent as Authorization: Bearer,
	// or in TokenHeader if set.
	Tokens      []string
	TokenHeader string

	// Upstream (OpenAI-compatible endpoint).
	UpstreamBaseURL string
	UpstreamAPIKey  string

	// Anthropic Messages API upstream (used for anthropic/* models when AnthropicMode == "messages").
	AnthropicMode        string // "messages" | "openai"
	AnthropicBaseURL     string
	AnthropicAPIKey      string
	AnthropicVersion     string
	AnthropicStripPrefix bool

	DefaultModel     string
	DefaultMaxTokens int
	StaticModels     []string

	// Timeouts / keepalive.
	NonStreamTimeout   time.Duration // whole non-streaming request (default 300s)
	StreamIdleTimeout  time.Duration // max silence from upstream while streaming
	StreamMaxDuration  time.Duration // hard cap for one streaming request
	HeartbeatInterval  time.Duration // keepalive ping interval
	HeartbeatDelay     time.Duration // wait this long for upstream before starting pings
	NonStreamHeartbeat bool          // whitespace keepalive for non-stream responses
	WriteTimeout       time.Duration // per-write deadline towards the client
	BodyReadTimeout    time.Duration // reading the request body

	MaxRetries      int
	RetryBaseDelay  time.Duration
	MaxBodyBytes    int64
	MaxConcurrency  int
	ModelsCacheTTL  time.Duration
	ShutdownTimeout time.Duration

	LogLevel  string
	LogFormat string
}

func Load() (*Config, error) {
	var errs []string
	l := loader{errs: &errs}

	c := &Config{
		ListenAddr:           env("LISTEN_ADDR", ""),
		Tokens:               splitList(os.Getenv("SVC_TOKEN")),
		TokenHeader:          strings.TrimSpace(os.Getenv("TOKEN_HEADER")),
		UpstreamBaseURL:      trimURL(os.Getenv("UPSTREAM_URL")),
		UpstreamAPIKey:       strings.TrimSpace(os.Getenv("UPSTREAM_KEY")),
		AnthropicMode:        strings.ToLower(env("ANTHROPIC_MODE", "messages")),
		AnthropicVersion:     env("ANTHROPIC_VERSION", "2023-06-01"),
		AnthropicStripPrefix: l.bool("ANTHROPIC_STRIP_PREFIX", false),
		DefaultModel:         env("DEFAULT_MODEL", "openai/gpt-6-astra"),
		DefaultMaxTokens:     l.int("DEFAULT_MAX_TOKENS", 4096),
		StaticModels:         splitList(os.Getenv("MODELS")),

		NonStreamTimeout:   l.dur("NONSTREAM_TIMEOUT", 300*time.Second),
		StreamIdleTimeout:  l.dur("STREAM_IDLE_TIMEOUT", 300*time.Second),
		StreamMaxDuration:  l.dur("STREAM_MAX_DURATION", 30*time.Minute),
		HeartbeatInterval:  l.dur("HEARTBEAT_INTERVAL", 15*time.Second),
		HeartbeatDelay:     l.dur("HEARTBEAT_DELAY", 10*time.Second),
		NonStreamHeartbeat: l.bool("NONSTREAM_HEARTBEAT", true),
		WriteTimeout:       l.dur("CLIENT_WRITE_TIMEOUT", 30*time.Second),
		BodyReadTimeout:    l.dur("BODY_READ_TIMEOUT", 60*time.Second),

		MaxRetries:      l.int("UPSTREAM_MAX_RETRIES", 2),
		RetryBaseDelay:  l.dur("UPSTREAM_RETRY_BASE_DELAY", 500*time.Millisecond),
		MaxBodyBytes:    int64(l.int("MAX_BODY_BYTES", 20<<20)),
		MaxConcurrency:  l.int("MAX_CONCURRENCY", 0),
		ModelsCacheTTL:  l.dur("MODELS_CACHE_TTL", 5*time.Minute),
		ShutdownTimeout: l.dur("SHUTDOWN_TIMEOUT", 30*time.Second),

		LogLevel:  strings.ToLower(env("LOG_LEVEL", "info")),
		LogFormat: strings.ToLower(env("LOG_FORMAT", "json")),
	}

	if c.ListenAddr == "" {
		c.ListenAddr = ":" + env("PORT", "8080")
	}

	if len(c.Tokens) == 0 {
		errs = append(errs, "SVC_TOKEN is required")
	}
	for _, t := range c.Tokens {
		if len(t) < 24 {
			errs = append(errs, "SVC_TOKEN: each token must be at least 24 characters")
			break
		}
	}
	if c.UpstreamBaseURL == "" {
		errs = append(errs, "UPSTREAM_URL is required")
	}
	c.AnthropicBaseURL = trimURL(env("ANTHROPIC_BASE_URL", c.UpstreamBaseURL))
	c.AnthropicAPIKey = env("ANTHROPIC_API_KEY", c.UpstreamAPIKey)

	if c.AnthropicMode != "messages" && c.AnthropicMode != "openai" {
		errs = append(errs, "ANTHROPIC_MODE must be 'messages' or 'openai'")
	}
	for name, d := range map[string]time.Duration{
		"NONSTREAM_TIMEOUT": c.NonStreamTimeout, "STREAM_IDLE_TIMEOUT": c.StreamIdleTimeout,
		"STREAM_MAX_DURATION": c.StreamMaxDuration, "HEARTBEAT_INTERVAL": c.HeartbeatInterval,
	} {
		if d <= 0 {
			errs = append(errs, name+" must be > 0")
		}
	}
	if c.DefaultMaxTokens <= 0 {
		errs = append(errs, "DEFAULT_MAX_TOKENS must be > 0")
	}
	if c.MaxRetries < 0 || c.MaxRetries > 10 {
		errs = append(errs, "UPSTREAM_MAX_RETRIES must be between 0 and 10")
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	return c, nil
}

type loader struct{ errs *[]string }

func (l loader) dur(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil { // bare number = seconds
		return time.Duration(n) * time.Second
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		*l.errs = append(*l.errs, fmt.Sprintf("%s: invalid duration %q", name, v))
		return def
	}
	return d
}

func (l loader) int(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*l.errs = append(*l.errs, fmt.Sprintf("%s: invalid integer %q", name, v))
		return def
	}
	return n
}

func (l loader) bool(name string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		*l.errs = append(*l.errs, fmt.Sprintf("%s: invalid boolean %q", name, v))
		return def
	}
	return b
}

func env(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func trimURL(s string) string { return strings.TrimRight(s, "/") }

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
