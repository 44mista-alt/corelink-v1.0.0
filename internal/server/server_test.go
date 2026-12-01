package server

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"corelink/internal/config"
	"corelink/internal/upstream"
)

const tok = "secret-token-0123456789abcdef"

type fakeUpstream struct {
	mu      sync.Mutex
	lastReq map[string]any
	lastURL string
	handler func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.lastReq = nil
	_ = json.Unmarshal(b, &f.lastReq)
	f.lastURL = r.URL.Path
	f.mu.Unlock()
	f.handler(w, r)
}

func setup(t *testing.T, h func(w http.ResponseWriter, r *http.Request), mod func(*config.Config)) (*httptest.Server, *fakeUpstream) {
	t.Helper()
	fu := &fakeUpstream{handler: h}
	up := httptest.NewServer(fu)
	t.Cleanup(up.Close)
	cfg := &config.Config{
		Tokens: []string{"secret-token-0123456789abcdef"}, UpstreamBaseURL: up.URL, UpstreamAPIKey: "k",
		AnthropicMode: "messages", AnthropicBaseURL: up.URL, AnthropicAPIKey: "k", AnthropicVersion: "2023-06-01",
		DefaultModel: "openai/gpt-6-astra", DefaultMaxTokens: 4096,
		NonStreamTimeout: 5 * time.Second, StreamIdleTimeout: 5 * time.Second, StreamMaxDuration: 10 * time.Second,
		HeartbeatInterval: 15 * time.Second, HeartbeatDelay: 10 * time.Second, NonStreamHeartbeat: true,
		WriteTimeout: 5 * time.Second, BodyReadTimeout: 5 * time.Second, MaxBodyBytes: 1 << 20,
		RetryBaseDelay: 10 * time.Millisecond, ModelsCacheTTL: time.Minute,
	}
	if mod != nil {
		mod(cfg)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(cfg, log, &upstream.Client{HTTP: upstream.NewHTTPClient(), MaxRetries: cfg.MaxRetries, RetryBaseDelay: cfg.RetryBaseDelay})
	gw := httptest.NewServer(s.Handler())
	t.Cleanup(gw.Close)
	return gw, fu
}

func post(t *testing.T, url, token, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/v1/chat/completions", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestAuth(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	for _, k := range []string{"wrong-token-0123456789abcdef", ""} {
		r := post(t, gw.URL, k, `{}`)
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != 401 || !strings.Contains(string(b), "invalid_api_key") {
			t.Fatalf("token %q: want 401 got %d %s", k, r.StatusCode, b)
		}
	}
	if r := post(t, gw.URL, tok, `{"messages":[]}`); r.StatusCode != 400 {
		t.Fatalf("valid token + empty messages: want 400 got %d", r.StatusCode)
	}
}

func TestValidation(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	cases := []string{
		`not json`,
		`{"messages":[{"role":"tool","content":"x"}]}`,
		`{"messages":[{"role":"user","content":"x"}],"temperature":3}`,
		`{"messages":[{"role":"user","content":"x"}],"tool_choice":"bogus"}`,
		`{"messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{}}]}`,
	}
	for _, c := range cases {
		if r := post(t, gw.URL, tok, c); r.StatusCode != 400 {
			t.Errorf("%s: want 400 got %d", c, r.StatusCode)
		}
	}
}

// Passthrough: unknown params, tools, response_format reach upstream; alias folded.
func TestOpenAIPassthrough(t *testing.T) {
	gw, fu := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`))
	}, nil)
	body := `{"messages":[{"role":"user","content":"hi"}],"max_completion_tokens":10,"seed":7,
	  "response_format":{"type":"json_object"},"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":"required"}`
	r := post(t, gw.URL, tok, body)
	if r.StatusCode != 200 {
		t.Fatalf("status %d", r.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(r.Body).Decode(&out)
	if out["choices"].([]any)[0].(map[string]any)["finish_reason"] != "tool_calls" {
		t.Fatal("finish_reason not forwarded")
	}
	q := fu.lastReq
	if fu.lastURL != "/chat/completions" || q["model"] != "openai/gpt-6-astra" || q["max_tokens"].(float64) != 10 ||
		q["seed"].(float64) != 7 || q["tool_choice"] != "required" || q["response_format"] == nil || q["tools"] == nil {
		t.Fatalf("bad upstream body: %v", q)
	}
	if _, ok := q["max_completion_tokens"]; ok {
		t.Fatal("alias not folded")
	}
	if r.Header.Get("X-Request-Id") == "" {
		t.Fatal("missing request id")
	}
}

// Anthropic non-stream: message conversion and tool call mapping.
func TestAnthropicToolCalls(t *testing.T) {
	gw, fu := setup(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"msg_1","content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"toolu_9","name":"get_weather","input":{"city":"HK"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":6}}`))
	}, nil)
	body := `{"model":"anthropic/claude-x","messages":[
	  {"role":"system","content":"S"},{"role":"user","content":"hi"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}},{"id":"b","type":"function","function":{"name":"g","arguments":""}}]},
	  {"role":"tool","tool_call_id":"a","content":"1"},{"role":"tool","tool_call_id":"b","content":"2"},
	  {"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}],
	  "tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"none","stop":"END","parallel_tool_calls":false,"temperature":1.5}`
	r := post(t, gw.URL, tok, body)
	if r.StatusCode != 200 {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("status %d %s", r.StatusCode, b)
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.NewDecoder(r.Body).Decode(&out)
	c := out.Choices[0]
	if c.FinishReason != "tool_calls" || c.Message.ToolCalls[0].ID != "toolu_9" || c.Message.ToolCalls[0].Function.Arguments != `{"city":"HK"}` || out.Usage.TotalTokens != 11 {
		t.Fatalf("bad response: %+v", out)
	}
	q := fu.lastReq
	if fu.lastURL != "/messages" || q["system"] != "S" {
		t.Fatalf("bad upstream: %v", q)
	}
	msgs := q["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("want 3 merged turns, got %d", len(msgs))
	}
	last := msgs[2].(map[string]any)["content"].([]any)
	if len(last) != 3 || last[0].(map[string]any)["type"] != "tool_result" || last[2].(map[string]any)["type"] != "image" {
		t.Fatalf("tool results/image not merged: %v", last)
	}
	tc := q["tool_choice"].(map[string]any)
	if tc["type"] != "none" || q["stop_sequences"].([]any)[0] != "END" || q["temperature"].(float64) != 1 || q["max_tokens"].(float64) != 4096 {
		t.Fatalf("params not mapped: %v", q)
	}
}

func readSSE(t *testing.T, r io.Reader) (data []string, comments int) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "data: "):
			data = append(data, l[6:])
		case strings.HasPrefix(l, ":"):
			comments++
		}
	}
	return
}

// Anthropic stream: text live, tool_calls chunk, finish chunk, usage, [DONE]; heartbeats while upstream is silent.
func TestAnthropicStreamWithHeartbeat(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		send := func(ev, data string) { _, _ = io.WriteString(w, "event: "+ev+"\ndata: "+data+"\n\n"); f.Flush() }
		send("message_start", `{"type":"message_start","message":{"id":"msg_s","usage":{"input_tokens":5}}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"He"}}`)
		time.Sleep(700 * time.Millisecond) // silence → heartbeats
		send("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu1","name":"f"}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`)
		send("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`)
		send("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`)
		send("message_stop", `{"type":"message_stop"}`)
	}, func(c *config.Config) {
		c.HeartbeatDelay = 50 * time.Millisecond
		c.HeartbeatInterval = 150 * time.Millisecond
	})

	r := post(t, gw.URL, tok, `{"model":"anthropic/x","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"q"}]}`)
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type %s", ct)
	}
	data, comments := readSSE(t, r.Body)
	if comments < 2 {
		t.Fatalf("expected heartbeats, got %d", comments)
	}
	if data[len(data)-1] != "[DONE]" {
		t.Fatal("missing [DONE]")
	}
	var chunks []map[string]any
	for _, d := range data[:len(data)-1] {
		var m map[string]any
		_ = json.Unmarshal([]byte(d), &m)
		chunks = append(chunks, m)
	}
	// role, "He", tool_calls, finish, usage
	if len(chunks) != 5 {
		t.Fatalf("want 5 chunks got %d: %v", len(chunks), data)
	}
	delta := func(i int) map[string]any {
		return chunks[i]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	}
	if delta(1)["content"] != "He" {
		t.Fatal("text not streamed")
	}
	tc := delta(2)["tool_calls"].([]any)[0].(map[string]any)
	if tc["id"] != "tu1" || tc["function"].(map[string]any)["arguments"] != `{"a":1}` {
		t.Fatalf("bad tool call %v", tc)
	}
	if chunks[2]["choices"].([]any)[0].(map[string]any)["finish_reason"] != nil {
		t.Fatal("tool_calls chunk must have null finish_reason")
	}
	if chunks[3]["choices"].([]any)[0].(map[string]any)["finish_reason"] != "tool_calls" {
		t.Fatal("bad finish")
	}
	if chunks[4]["usage"].(map[string]any)["total_tokens"].(float64) != 14 {
		t.Fatal("bad usage")
	}
}

// OpenAI stream passthrough including upstream heartbeat comments being dropped.
func TestOpenAIStreamPassthrough(t *testing.T) {
	gw, fu := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": ping\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}, nil)
	r := post(t, gw.URL, tok, `{"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"q"}]}`)
	data, _ := readSSE(t, r.Body)
	if len(data) != 3 || data[2] != "[DONE]" {
		t.Fatalf("bad stream %v", data)
	}
	if fu.lastReq["stream"] != true || fu.lastReq["stream_options"] == nil {
		t.Fatalf("stream flags not forwarded: %v", fu.lastReq)
	}
}

// Non-stream: slow upstream → whitespace keepalive then valid JSON body with 200.
func TestNonStreamHeartbeat(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
	}, func(c *config.Config) {
		c.HeartbeatDelay = 50 * time.Millisecond
		c.HeartbeatInterval = 150 * time.Millisecond
	})
	r := post(t, gw.URL, tok, `{"messages":[{"role":"user","content":"q"}]}`)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || r.Header.Get("X-Keepalive") != "1" {
		t.Fatalf("status %d hdr %v", r.StatusCode, r.Header)
	}
	if !strings.HasPrefix(string(b), "\n") {
		t.Fatal("expected leading keepalive whitespace")
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("body must still be valid JSON: %v", err)
	}
}

// Non-stream timeout before commit → 504 with proper status.
func TestNonStreamTimeout(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
	}, func(c *config.Config) { c.NonStreamTimeout = 300 * time.Millisecond; c.NonStreamHeartbeat = false })
	r := post(t, gw.URL, tok, `{"messages":[{"role":"user","content":"q"}]}`)
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 504 || !strings.Contains(string(b), "upstream_timeout") {
		t.Fatalf("want 504 got %d %s", r.StatusCode, b)
	}
}

// Stream idle timeout → in-band error + [DONE].
func TestStreamIdleTimeout(t *testing.T) {
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}, func(c *config.Config) { c.StreamIdleTimeout = 300 * time.Millisecond })
	r := post(t, gw.URL, tok, `{"stream":true,"messages":[{"role":"user","content":"q"}]}`)
	data, _ := readSSE(t, r.Body)
	if len(data) < 3 || !strings.Contains(data[len(data)-2], "upstream_idle_timeout") || data[len(data)-1] != "[DONE]" {
		t.Fatalf("bad stream %v", data)
	}
}

// Retries on 503 then succeeds; upstream 401 is mapped to 502.
func TestRetryAndUpstreamAuth(t *testing.T) {
	var n int
	var mu sync.Mutex
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		if k == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}, func(c *config.Config) { c.MaxRetries = 2 })
	if r := post(t, gw.URL, tok, `{"messages":[{"role":"user","content":"q"}]}`); r.StatusCode != 200 || n != 2 {
		t.Fatalf("retry failed: %d n=%d", r.StatusCode, n)
	}

	gw2, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}, nil)
	if r := post(t, gw2.URL, tok, `{"messages":[{"role":"user","content":"q"}]}`); r.StatusCode != 502 {
		t.Fatalf("want 502 got %d", r.StatusCode)
	}
}

func TestHealthAndModels(t *testing.T) {
	calls := 0
	gw, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
	}, nil)
	get := func(p string) *http.Response {
		req, _ := http.NewRequest("GET", gw.URL+p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		r, _ := http.DefaultClient.Do(req)
		return r
	}
	r := get("/status")
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || strings.Contains(string(b), `"length"`) {
		t.Fatalf("health: %d %s", r.StatusCode, b)
	}
	get("/v1/models")
	if r := get("/v1/models"); r.StatusCode != 200 || calls != 1 {
		t.Fatalf("models cache: calls=%d", calls)
	}
}
