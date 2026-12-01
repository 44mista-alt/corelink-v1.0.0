package anthropic

import (
	"encoding/json"
	"sort"
	"time"

	"corelink/internal/openai"
)

type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type Response struct {
	ID      string `json:"id"`
	Content []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      Usage  `json:"usage"`
}

// FinishReason maps an Anthropic stop_reason to an OpenAI finish_reason.
func FinishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func ConvertResponse(model string, r *Response) *openai.ChatCompletion {
	var text string
	var calls []openai.OutToolCall
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			text += c.Text
		case "tool_use":
			args := string(c.Input)
			if args == "" || args == "null" {
				args = "{}"
			}
			id := c.ID
			if id == "" {
				id = NewID("call")
			}
			calls = append(calls, openai.OutToolCall{ID: id, Type: "function", Function: openai.FunctionCall{Name: c.Name, Arguments: args}})
		}
	}
	msg := openai.OutMessage{Role: "assistant", ToolCalls: calls}
	if text != "" {
		msg.Content = &text
	}
	id := r.ID
	if id == "" {
		id = NewID("chatcmpl")
	}
	return &openai.ChatCompletion{
		ID: id, Object: "chat.completion", Created: time.Now().Unix(), Model: model,
		Choices: []openai.Choice{{Index: 0, Message: msg, FinishReason: FinishReason(r.StopReason)}},
		Usage:   openai.NewUsage(r.Usage.InputTokens, r.Usage.OutputTokens),
	}
}

// StreamEvent is one Anthropic SSE event payload.
type StreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string `json:"id"`
		Usage Usage  `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *Usage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// StreamConverter turns Anthropic stream events into OpenAI chunks.
// Text is forwarded live; tool calls are buffered and emitted at the end as one chunk with
// tool_calls (finish_reason null), followed by one empty chunk carrying finish_reason.
type StreamConverter struct {
	model        string
	id           string
	created      int64
	includeUsage bool

	sentRole   bool
	tools      map[int]*toolBuf
	stopReason string
	in, out    int
}

type toolBuf struct {
	id, name string
	args     []byte
}

func NewStreamConverter(model string, includeUsage bool) *StreamConverter {
	return &StreamConverter{model: model, id: NewID("chatcmpl"), created: time.Now().Unix(), includeUsage: includeUsage, tools: map[int]*toolBuf{}}
}

func (s *StreamConverter) chunk(d openai.Delta, finish *string) *openai.Chunk {
	return &openai.Chunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
		Choices: []openai.ChunkChoice{{Index: 0, Delta: d, FinishReason: finish}}}
}

func (s *StreamConverter) role(out []*openai.Chunk) []*openai.Chunk {
	if s.sentRole {
		return out
	}
	s.sentRole = true
	empty := ""
	return append(out, s.chunk(openai.Delta{Role: "assistant", Content: &empty}, nil))
}

// UpstreamError is returned when the upstream emits an `error` event.
type UpstreamError struct{ Type, Message string }

func (e *UpstreamError) Error() string { return e.Type + ": " + e.Message }

// Handle consumes one event and returns chunks to emit.
func (s *StreamConverter) Handle(ev *StreamEvent) ([]*openai.Chunk, error) {
	var out []*openai.Chunk
	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			if ev.Message.ID != "" {
				s.id = ev.Message.ID
			}
			s.in, s.out = ev.Message.Usage.InputTokens, ev.Message.Usage.OutputTokens
		}
		out = s.role(out)
	case "content_block_start":
		if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
			id := ev.ContentBlock.ID
			if id == "" {
				id = NewID("call")
			}
			s.tools[ev.Index] = &toolBuf{id: id, name: ev.ContentBlock.Name}
		}
	case "content_block_delta":
		if ev.Delta == nil {
			break
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				out = s.role(out)
				t := ev.Delta.Text
				out = append(out, s.chunk(openai.Delta{Content: &t}, nil))
			}
		case "input_json_delta":
			if b := s.tools[ev.Index]; b != nil {
				b.args = append(b.args, ev.Delta.PartialJSON...)
			}
		}
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			s.stopReason = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			if ev.Usage.InputTokens > 0 {
				s.in = ev.Usage.InputTokens
			}
			s.out = ev.Usage.OutputTokens
		}
	case "error":
		e := &UpstreamError{Type: "upstream_error", Message: "upstream stream error"}
		if ev.Error != nil {
			e.Type, e.Message = ev.Error.Type, ev.Error.Message
		}
		return out, e
	}
	return out, nil
}

// Finish returns the trailing chunks (tool calls, finish_reason, optional usage).
func (s *StreamConverter) Finish() []*openai.Chunk {
	out := s.role(nil)
	if len(s.tools) > 0 {
		idx := make([]int, 0, len(s.tools))
		for i := range s.tools {
			idx = append(idx, i)
		}
		sort.Ints(idx)
		calls := make([]openai.OutToolCall, 0, len(idx))
		for n, i := range idx {
			b := s.tools[i]
			args := string(b.args)
			if args == "" {
				args = "{}"
			}
			k := n
			calls = append(calls, openai.OutToolCall{Index: &k, ID: b.id, Type: "function", Function: openai.FunctionCall{Name: b.name, Arguments: args}})
		}
		out = append(out, s.chunk(openai.Delta{ToolCalls: calls}, nil))
		f := "tool_calls"
		if s.stopReason == "max_tokens" {
			f = "length"
		}
		out = append(out, s.chunk(openai.Delta{}, &f))
	} else {
		f := FinishReason(s.stopReason)
		out = append(out, s.chunk(openai.Delta{}, &f))
	}
	if s.includeUsage {
		out = append(out, &openai.Chunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
			Choices: []openai.ChunkChoice{}, Usage: openai.NewUsage(s.in, s.out)})
	}
	return out
}

func (s *StreamConverter) Usage() (int, int) { return s.in, s.out }
