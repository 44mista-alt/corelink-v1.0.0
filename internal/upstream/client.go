// Package upstream is the HTTP client for the OpenAI-compatible and Anthropic upstreams,
// with retries (before any response bytes are consumed) and an idle-timeout body reader.
package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"corelink/internal/apierr"
)

type Client struct {
	HTTP           *http.Client
	MaxRetries     int
	RetryBaseDelay time.Duration
	Log            *slog.Logger
}

func NewHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		// No ResponseHeaderTimeout: long non-stream generations may take minutes before headers;
		// the per-request context deadline governs that instead.
	}
	return &http.Client{Transport: tr} // no global timeout; controlled via context
}

type Request struct {
	URL     string
	Headers map[string]string
	Body    []byte
}

// Do sends a POST and returns a 2xx response. Non-2xx → *apierr.Error.
// Retries on network errors, 408/409/429/5xx/529, honouring Retry-After.
func (c *Client) Do(ctx context.Context, r Request) (*http.Response, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, err := c.once(ctx, r)
		if err == nil && resp.StatusCode < 300 {
			return resp, nil
		}

		retryAfter := time.Duration(0)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			ae := apierr.New(http.StatusBadGateway, "upstream_unreachable", "upstream unreachable")
			ae.Cause = err
			lastErr = ae
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			lastErr = apierr.FromUpstream(resp.StatusCode, body)
			if !retryable(resp.StatusCode) {
				return nil, lastErr
			}
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		}

		if attempt >= c.MaxRetries {
			return nil, lastErr
		}
		delay := c.RetryBaseDelay * time.Duration(1<<attempt)
		delay += time.Duration(rand.Int64N(int64(delay)/2 + 1))
		if retryAfter > delay {
			delay = retryAfter
		}
		if delay > 20*time.Second {
			delay = 20 * time.Second
		}
		if c.Log != nil {
			c.Log.WarnContext(ctx, "upstream retry", "attempt", attempt+1, "delay_ms", delay.Milliseconds(), "err", lastErr.Error())
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Client) once(ctx context.Context, r Request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	return c.HTTP.Do(req)
}

// Get performs a GET (used for model listing).
func (c *Client) Get(ctx context.Context, url string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, apierr.FromUpstream(resp.StatusCode, body)
	}
	return body, nil
}

func retryable(s int) bool {
	return s == 408 || s == 409 || s == 429 || s == 500 || s == 502 || s == 503 || s == 504 || s == 529
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// ErrIdleTimeout is returned when the upstream sends nothing for the idle timeout.
var ErrIdleTimeout = errors.New("upstream idle timeout")

// IdleReader wraps a body and cancels the request if no bytes arrive within timeout.
type IdleReader struct {
	r       io.ReadCloser
	timeout time.Duration
	cancel  context.CancelFunc
	timer   *time.Timer
	mu      sync.Mutex
	fired   bool
}

func NewIdleReader(r io.ReadCloser, timeout time.Duration, cancel context.CancelFunc) *IdleReader {
	ir := &IdleReader{r: r, timeout: timeout, cancel: cancel}
	ir.timer = time.AfterFunc(timeout, func() {
		ir.mu.Lock()
		ir.fired = true
		ir.mu.Unlock()
		cancel()
	})
	return ir
}

func (ir *IdleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.timer.Reset(ir.timeout)
	}
	if err != nil && err != io.EOF {
		ir.mu.Lock()
		fired := ir.fired
		ir.mu.Unlock()
		if fired {
			return n, fmt.Errorf("%w (%s)", ErrIdleTimeout, ir.timeout)
		}
	}
	return n, err
}

func (ir *IdleReader) Close() error {
	ir.timer.Stop()
	return ir.r.Close()
}
