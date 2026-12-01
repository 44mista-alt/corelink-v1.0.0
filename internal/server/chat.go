package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"corelink/internal/anthropic"
	"corelink/internal/apierr"
	"corelink/internal/openai"
	"corelink/internal/respond"
	"corelink/internal/sse"
	"corelink/internal/upstream"
)

type chatResult struct {
	in, out   int
	finish    string
	toolCalls int
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rid := RequestID(ctx)
	s.inflight.Add(1)
	defer s.inflight.Add(-1)

	body, aerr := s.readBody(w, r)
	if aerr != nil {
		apierr.Write(w, aerr)
		return
	}
	req, err := openai.Parse(body, s.cfg.DefaultModel)
	if err != nil {
		e := apierr.New(400, "invalid_body", "invalid request")
		var ve *openai.ValidationError
		if errors.As(err, &ve) {
			e.Details = ve.Issues
		} else {
			e.Code, e.Message = "invalid_json", err.Error()
		}
		apierr.Write(w, e)
		return
	}

	isAnthropic := strings.HasPrefix(req.Model, "anthropic/") && s.cfg.AnthropicMode == "messages"
	mode := respond.JSON
	if req.Stream {
		mode = respond.Stream
	}
	rw := respond.New(w, mode, s.cfg.WriteTimeout)

	// Timeouts: non-stream gets one overall deadline (default 300s);
	// stream gets an idle timeout per read plus a hard max duration.
	var cancel context.CancelFunc
	if req.Stream {
		ctx, cancel = context.WithTimeout(ctx, s.cfg.StreamMaxDuration)
	} else {
		ctx, cancel = context.WithTimeout(ctx, s.cfg.NonStreamTimeout)
	}
	defer cancel()

	if req.Stream || s.cfg.NonStreamHeartbeat {
		rw.StartHeartbeat(s.cfg.HeartbeatDelay, s.cfg.HeartbeatInterval)
	}
	defer rw.StopHeartbeat()

	start := time.Now()
	var res chatResult
	switch {
	case isAnthropic && req.Stream:
		res, err = s.anthropicStream(ctx, cancel, rw, req)
	case isAnthropic:
		res, err = s.anthropicOnce(ctx, rw, req)
	case req.Stream:
		res, err = s.openaiStream(ctx, cancel, rw, req)
	default:
		res, err = s.openaiOnce(ctx, rw, req)
	}

	attrs := []any{"rid", rid, "model", req.Model, "stream", req.Stream, "ms", time.Since(start).Milliseconds(),
		"prompt_tokens", res.in, "completion_tokens", res.out, "finish", res.finish, "tool_calls", res.toolCalls,
		"tools", len(req.Tools), "messages", len(req.Messages), "heartbeats", rw.Heartbeats()}
	if err != nil {
		e := s.toAPIError(ctx, r.Context(), err, req.Stream)
		if errors.Is(err, respond.ErrClientGone) || r.Context().Err() != nil {
			s.log.Info("chat client disconnected", append(attrs, "err", err.Error())...)
			return
		}
		s.log.Warn("chat failed", append(attrs, "status", e.Status, "code", e.Code, "err", err.Error())...)
		rw.Error(e)
		return
	}
	s.log.Info("chat", attrs...)
}

func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *apierr.Error) {
	if r.ContentLength > s.cfg.MaxBodyBytes {
		return nil, apierr.New(413, "body_too_large", "request body too large")
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(s.cfg.BodyReadTimeout))
	defer rc.SetReadDeadline(time.Time{})
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, apierr.New(413, "body_too_large", "request body too large")
		}
		return nil, apierr.New(400, "body_read_failed", "could not read request body")
	}
	return body, nil
}

func (s *Server) toAPIError(ctx, parent context.Context, err error, stream bool) *apierr.Error {
	var ae *apierr.Error
	switch {
	case errors.As(err, &ae):
		return ae
	case errors.Is(err, upstream.ErrIdleTimeout):
		return apierr.New(504, "upstream_idle_timeout", fmt.Sprintf("upstream sent no data for %s", s.cfg.StreamIdleTimeout))
	case errors.Is(err, context.DeadlineExceeded) || (ctx.Err() == context.DeadlineExceeded && parent.Err() == nil):
		limit := s.cfg.NonStreamTimeout
		if stream {
			limit = s.cfg.StreamMaxDuration
		}
		return apierr.New(504, "upstream_timeout", fmt.Sprintf("upstream did not finish within %s", limit))
	default:
		var ue *anthropic.UpstreamError
		if errors.As(err, &ue) {
			return &apierr.Error{Status: 502, Type: "upstream_error", Code: ue.Type, Message: ue.Message}
		}
		return apierr.New(502, "upstream_error", "upstream request failed")
	}
}

// ---------------------------------------------------------------------------
// OpenAI-compatible upstream (passthrough)
// ---------------------------------------------------------------------------

func (s *Server) openaiRequest(req *openai.ChatRequest) (upstream.Request, error) {
	body, err := req.UpstreamBody(req.Model)
	if err != nil {
		return upstream.Request{}, err
	}
	h := map[string]string{"Authorization": "Bearer " + s.cfg.UpstreamAPIKey}
	if req.Stream {
		h["Accept"] = "text/event-stream"
	}
	return upstream.Request{URL: s.cfg.UpstreamBaseURL + "/chat/completions", Headers: h, Body: body}, nil
}

func (s *Server) openaiOnce(ctx context.Context, rw *respond.Writer, req *openai.ChatRequest) (chatResult, error) {
	ur, err := s.openaiRequest(req)
	if err != nil {
		return chatResult{}, err
	}
	resp, err := s.up.Do(ctx, ur)
	if err != nil {
		return chatResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return chatResult{}, err
	}
	var meta struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *openai.Usage `json:"usage"`
	}
	var res chatResult
	if json.Unmarshal(body, &meta) == nil {
		if meta.Usage != nil {
			res.in, res.out = meta.Usage.PromptTokens, meta.Usage.CompletionTokens
		}
		if len(meta.Choices) > 0 {
			res.finish, res.toolCalls = meta.Choices[0].FinishReason, len(meta.Choices[0].Message.ToolCalls)
		}
	}
	return res, rw.Final(http.StatusOK, body)
}

func (s *Server) openaiStream(ctx context.Context, cancel context.CancelFunc, rw *respond.Writer, req *openai.ChatRequest) (chatResult, error) {
	var res chatResult
	ur, err := s.openaiRequest(req)
	if err != nil {
		return res, err
	}
	resp, err := s.up.Do(ctx, ur)
	if err != nil {
		return res, err
	}
	body := upstream.NewIdleReader(resp.Body, s.cfg.StreamIdleTimeout, cancel)
	defer body.Close()

	rd := sse.NewReader(body)
	for {
		ev, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, err
		}
		data := bytes.TrimSpace(ev.Data)
		if string(data) == "[DONE]" {
			break
		}
		inspectChunk(data, &res)
		if err := rw.Write(append(append([]byte("data: "), data...), "\n\n"...)); err != nil {
			return res, err
		}
	}
	return res, rw.Write([]byte("data: [DONE]\n\n"))
}

func inspectChunk(data []byte, res *chatResult) {
	if !bytes.Contains(data, []byte(`"finish_reason":"`)) && !bytes.Contains(data, []byte(`"usage":{`)) && !bytes.Contains(data, []byte(`"tool_calls"`)) {
		return
	}
	var c struct {
		Choices []struct {
			Delta struct {
				ToolCalls []struct {
					ID string `json:"id"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *openai.Usage `json:"usage"`
	}
	if json.Unmarshal(data, &c) != nil {
		return
	}
	for _, ch := range c.Choices {
		for _, tc := range ch.Delta.ToolCalls {
			if tc.ID != "" {
				res.toolCalls++
			}
		}
		if ch.FinishReason != nil {
			res.finish = *ch.FinishReason
		}
	}
	if c.Usage != nil {
		res.in, res.out = c.Usage.PromptTokens, c.Usage.CompletionTokens
	}
}

// ---------------------------------------------------------------------------
// Anthropic Messages upstream (converted)
// ---------------------------------------------------------------------------

func (s *Server) anthropicRequest(req *openai.ChatRequest) (upstream.Request, error) {
	model := req.Model
	if s.cfg.AnthropicStripPrefix {
		model = strings.TrimPrefix(model, "anthropic/")
	}
	ar := anthropic.ConvertRequest(req, model, s.cfg.DefaultMaxTokens)
	body, err := json.Marshal(ar)
	if err != nil {
		return upstream.Request{}, err
	}
	h := map[string]string{
		"Authorization":     "Bearer " + s.cfg.AnthropicAPIKey,
		"x-api-key":         s.cfg.AnthropicAPIKey,
		"anthropic-version": s.cfg.AnthropicVersion,
	}
	if req.Stream {
		h["Accept"] = "text/event-stream"
	}
	return upstream.Request{URL: s.cfg.AnthropicBaseURL + "/messages", Headers: h, Body: body}, nil
}

func (s *Server) anthropicOnce(ctx context.Context, rw *respond.Writer, req *openai.ChatRequest) (chatResult, error) {
	ur, err := s.anthropicRequest(req)
	if err != nil {
		return chatResult{}, err
	}
	resp, err := s.up.Do(ctx, ur)
	if err != nil {
		return chatResult{}, err
	}
	defer resp.Body.Close()
	var ar anthropic.Response
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		if ctx.Err() != nil {
			return chatResult{}, ctx.Err()
		}
		return chatResult{}, apierr.New(502, "upstream_bad_response", "could not decode upstream response")
	}
	out := anthropic.ConvertResponse(req.Model, &ar)
	b, _ := json.Marshal(out)
	res := chatResult{in: out.Usage.PromptTokens, out: out.Usage.CompletionTokens, finish: out.Choices[0].FinishReason, toolCalls: len(out.Choices[0].Message.ToolCalls)}
	return res, rw.Final(http.StatusOK, b)
}

func (s *Server) anthropicStream(ctx context.Context, cancel context.CancelFunc, rw *respond.Writer, req *openai.ChatRequest) (chatResult, error) {
	var res chatResult
	ur, err := s.anthropicRequest(req)
	if err != nil {
		return res, err
	}
	resp, err := s.up.Do(ctx, ur)
	if err != nil {
		return res, err
	}
	body := upstream.NewIdleReader(resp.Body, s.cfg.StreamIdleTimeout, cancel)
	defer body.Close()

	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	conv := anthropic.NewStreamConverter(req.Model, includeUsage)
	emit := func(chunks []*openai.Chunk) error {
		for _, c := range chunks {
			b, _ := json.Marshal(c)
			if err := rw.Write(append(append([]byte("data: "), b...), "\n\n"...)); err != nil {
				return err
			}
			if len(c.Choices) > 0 {
				if c.Choices[0].FinishReason != nil {
					res.finish = *c.Choices[0].FinishReason
				}
				res.toolCalls += len(c.Choices[0].Delta.ToolCalls)
			}
		}
		return nil
	}

	rd := sse.NewReader(body)
	for {
		ev, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, err
		}
		var se anthropic.StreamEvent
		if json.Unmarshal(ev.Data, &se) != nil {
			continue
		}
		if se.Type == "" {
			se.Type = ev.Name
		}
		chunks, herr := conv.Handle(&se)
		if err := emit(chunks); err != nil {
			return res, err
		}
		if herr != nil {
			return res, herr
		}
		if se.Type == "message_stop" {
			break
		}
	}
	if err := emit(conv.Finish()); err != nil {
		return res, err
	}
	res.in, res.out = conv.Usage()
	return res, rw.Write([]byte("data: [DONE]\n\n"))
}
