// Package apierr produces OpenAI-shaped error responses.
package apierr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type Error struct {
	Status  int    `json:"-"`
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
	Details any    `json:"details,omitempty"`
	Cause   error  `json:"-"` // logged, never sent to clients
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%d %s: %s: %v", e.Status, e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
}

func New(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg, Type: typeFor(status)}
}

func typeFor(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// Body returns {"error": {...}}.
func (e *Error) Body() []byte {
	b, _ := json.Marshal(map[string]any{"error": e})
	return b
}

// Write sends the error as a complete JSON response (headers not yet written).
func Write(w http.ResponseWriter, e *Error) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	if e.Status == http.StatusUnauthorized {
		h.Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body())
}

// FromUpstream converts an upstream non-2xx response into an API error.
// Upstream auth failures become 502 so callers don't confuse them with their own token being wrong.
func FromUpstream(status int, body []byte) *Error {
	msg, code := "", ""
	var env struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &env) == nil {
		var inner struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    string `json:"type"`
		}
		var s string
		switch {
		case len(env.Error) > 0 && json.Unmarshal(env.Error, &inner) == nil && inner.Message != "":
			msg = inner.Message
			switch c := inner.Code.(type) {
			case string:
				code = c
			case float64:
				code = fmt.Sprint(int(c))
			}
			if code == "" {
				code = inner.Type
			}
		case len(env.Error) > 0 && json.Unmarshal(env.Error, &s) == nil:
			msg = s
		}
		if msg == "" {
			msg = env.Message
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
	}
	if code == "" {
		code = fmt.Sprintf("upstream_%d", status)
	}

	out := status
	switch {
	case status == 401 || status == 403:
		out, code = http.StatusBadGateway, "upstream_auth_failed"
	case status == 529:
		out = http.StatusServiceUnavailable
	case status < 400 || status > 599:
		out = http.StatusBadGateway
	}
	return &Error{Status: out, Message: msg, Type: "upstream_error", Code: code}
}
