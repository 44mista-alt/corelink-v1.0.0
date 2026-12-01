// Package openai defines the OpenAI-compatible request shape accepted by the service,
// with passthrough of unknown fields and validation of known ones.
package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	MaxMessageChars = 1_000_000
	MaxMessages     = 500
	MaxTools        = 128
	MaxStop         = 4
)

type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"` // string | []part | null
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
}

type ToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Tool struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
		Strict      *bool           `json:"strict,omitempty"`
	} `json:"function,omitempty"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatRequest holds the typed view of known fields plus the raw object for passthrough.
type ChatRequest struct {
	Model             string
	Messages          []Message
	Stream            bool
	StreamOptions     *StreamOptions
	MaxTokens         *int
	Temperature       *float64
	TopP              *float64
	Stop              []string
	Tools             []Tool
	ToolChoice        json.RawMessage
	ParallelToolCalls *bool

	Raw map[string]json.RawMessage
}

// ValidationError lists field problems (returned as 400 details).
type ValidationError struct{ Issues []string }

func (e *ValidationError) Error() string { return strings.Join(e.Issues, "; ") }

// Parse decodes and validates a chat request. defaultModel is used when model is omitted.
func Parse(body []byte, defaultModel string) (*ChatRequest, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, fmt.Errorf("body must be a JSON object")
	}

	v := &ValidationError{}
	r := &ChatRequest{Raw: raw}

	field := func(name string, dst any) {
		b, ok := raw[name]
		if !ok || isNull(b) {
			return
		}
		if err := json.Unmarshal(b, dst); err != nil {
			v.Issues = append(v.Issues, fmt.Sprintf("%s: invalid type", name))
		}
	}

	field("model", &r.Model)
	field("messages", &r.Messages)
	field("stream", &r.Stream)
	field("stream_options", &r.StreamOptions)
	field("temperature", &r.Temperature)
	field("top_p", &r.TopP)
	field("tools", &r.Tools)
	field("parallel_tool_calls", &r.ParallelToolCalls)
	if tc, ok := raw["tool_choice"]; ok && !isNull(tc) {
		r.ToolChoice = tc
	}

	// max_tokens / max_completion_tokens (alias)
	var mt, mct *int
	field("max_tokens", &mt)
	field("max_completion_tokens", &mct)
	if mt != nil {
		r.MaxTokens = mt
	} else {
		r.MaxTokens = mct
	}

	// stop: string | []string
	if s, ok := raw["stop"]; ok && !isNull(s) {
		var one string
		var many []string
		if json.Unmarshal(s, &one) == nil {
			r.Stop = []string{one}
		} else if json.Unmarshal(s, &many) == nil {
			r.Stop = many
		} else {
			v.Issues = append(v.Issues, "stop: must be a string or array of strings")
		}
	}

	r.Model = strings.TrimSpace(r.Model)
	if r.Model == "" {
		r.Model = defaultModel
	}
	if len(r.Model) > 100 {
		v.Issues = append(v.Issues, "model: too long (max 100)")
	}
	if len(r.Messages) == 0 {
		v.Issues = append(v.Issues, "messages: at least one message is required")
	}
	if len(r.Messages) > MaxMessages {
		v.Issues = append(v.Issues, fmt.Sprintf("messages: too many (max %d)", MaxMessages))
	}
	for i, m := range r.Messages {
		validateMessage(i, m, v)
	}
	if r.MaxTokens != nil && *r.MaxTokens <= 0 {
		v.Issues = append(v.Issues, "max_tokens: must be a positive integer")
	}
	if r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2) {
		v.Issues = append(v.Issues, "temperature: must be between 0 and 2")
	}
	if r.TopP != nil && (*r.TopP < 0 || *r.TopP > 1) {
		v.Issues = append(v.Issues, "top_p: must be between 0 and 1")
	}
	if len(r.Stop) > MaxStop {
		v.Issues = append(v.Issues, fmt.Sprintf("stop: at most %d sequences", MaxStop))
	}
	if len(r.Tools) > MaxTools {
		v.Issues = append(v.Issues, fmt.Sprintf("tools: at most %d", MaxTools))
	}
	for i, t := range r.Tools {
		if t.Type != "" && t.Type != "function" {
			continue // non-function tools are passed through for OpenAI providers
		}
		if t.Function == nil || strings.TrimSpace(t.Function.Name) == "" {
			v.Issues = append(v.Issues, fmt.Sprintf("tools[%d].function.name: required", i))
		}
	}
	if r.ToolChoice != nil {
		if err := validateToolChoice(r.ToolChoice); err != nil {
			v.Issues = append(v.Issues, "tool_choice: "+err.Error())
		}
	}

	if len(v.Issues) > 0 {
		return nil, v
	}
	return r, nil
}

func validateMessage(i int, m Message, v *ValidationError) {
	p := fmt.Sprintf("messages[%d]", i)
	switch m.Role {
	case "system", "developer", "user", "assistant", "tool":
	default:
		v.Issues = append(v.Issues, fmt.Sprintf("%s.role: invalid %q", p, m.Role))
	}
	if m.Role == "tool" && m.ToolCallID == "" {
		v.Issues = append(v.Issues, p+".tool_call_id: required for tool messages")
	}
	if len(m.Name) > 256 || len(m.ToolCallID) > 256 {
		v.Issues = append(v.Issues, p+": name/tool_call_id too long")
	}
	if len(m.Content) > 0 && !isNull(m.Content) {
		switch m.Content[0] {
		case '"':
			var s string
			if json.Unmarshal(m.Content, &s) != nil {
				v.Issues = append(v.Issues, p+".content: invalid string")
			} else if len([]rune(s)) > MaxMessageChars {
				v.Issues = append(v.Issues, fmt.Sprintf("%s.content: too long (max %d chars)", p, MaxMessageChars))
			}
		case '[':
			var parts []map[string]json.RawMessage
			if json.Unmarshal(m.Content, &parts) != nil {
				v.Issues = append(v.Issues, p+".content: must be a string or array of objects")
			} else if len(m.Content) > MaxMessageChars*4 {
				v.Issues = append(v.Issues, p+".content: too large")
			}
		default:
			v.Issues = append(v.Issues, p+".content: must be a string, array or null")
		}
	}
	for j, tc := range m.ToolCalls {
		if tc.Function.Name == "" {
			v.Issues = append(v.Issues, fmt.Sprintf("%s.tool_calls[%d].function.name: required", p, j))
		}
	}
}

func validateToolChoice(b json.RawMessage) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		switch s {
		case "auto", "none", "required":
			return nil
		}
		return fmt.Errorf("invalid value %q", s)
	}
	var o struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(b, &o) != nil {
		return fmt.Errorf("must be a string or object")
	}
	if o.Type == "function" && (o.Function == nil || o.Function.Name == "") {
		return fmt.Errorf("function.name required")
	}
	return nil
}

func isNull(b json.RawMessage) bool {
	return len(bytes.TrimSpace(b)) == 0 || string(bytes.TrimSpace(b)) == "null"
}

// ContentText flattens message content (string or parts) to text.
func ContentText(c json.RawMessage) string {
	if isNull(c) {
		return ""
	}
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(c, &parts) != nil {
		return string(c)
	}
	var b strings.Builder
	for _, p := range parts {
		var t string
		if json.Unmarshal(p["text"], &t) == nil {
			b.WriteString(t)
			continue
		}
		var typ string
		_ = json.Unmarshal(p["type"], &typ)
		if typ != "text" {
			raw, _ := json.Marshal(p)
			b.Write(raw)
		}
	}
	return b.String()
}

// UpstreamBody builds the passthrough body for OpenAI-compatible upstreams:
// all original fields, with model resolved, max_completion_tokens folded into max_tokens,
// and stream flags set explicitly.
func (r *ChatRequest) UpstreamBody(upstreamModel string) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(r.Raw)+2)
	for k, v := range r.Raw {
		out[k] = v
	}
	set := func(k string, v any) {
		b, _ := json.Marshal(v)
		out[k] = b
	}
	set("model", upstreamModel)
	if r.MaxTokens != nil {
		set("max_tokens", *r.MaxTokens)
		delete(out, "max_completion_tokens")
	}
	if r.Stream {
		set("stream", true)
	} else {
		delete(out, "stream")
		delete(out, "stream_options")
	}
	return json.Marshal(out)
}
