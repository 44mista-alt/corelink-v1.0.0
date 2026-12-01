// Package anthropic converts between the OpenAI chat format and the Anthropic Messages API.
package anthropic

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"

	"corelink/internal/openai"
)

type Block map[string]any

type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type Request struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	Messages      []Message       `json:"messages"`
	System        string          `json:"system,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Tools         []Tool          `json:"tools,omitempty"`
	ToolChoice    map[string]any  `json:"tool_choice,omitempty"`
	Metadata      json.RawMessage `json:"metadata,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
}

// NewID returns prefix_<32 hex chars>.
func NewID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

var emptySchema = json.RawMessage(`{"type":"object","properties":{}}`)

// ConvertRequest maps an OpenAI chat request to an Anthropic Messages request.
func ConvertRequest(r *openai.ChatRequest, model string, defaultMaxTokens int) *Request {
	out := &Request{
		Model:       model,
		MaxTokens:   defaultMaxTokens,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		Stream:      r.Stream,
	}
	if r.MaxTokens != nil {
		out.MaxTokens = *r.MaxTokens
	}
	if out.Temperature != nil && *out.Temperature > 1 { // Anthropic range is 0..1
		one := 1.0
		out.Temperature = &one
	}
	if len(r.Stop) > 0 {
		out.StopSequences = r.Stop
	}
	if md, ok := r.Raw["metadata"]; ok {
		var m struct {
			UserID string `json:"user_id"`
		}
		if json.Unmarshal(md, &m) == nil && m.UserID != "" {
			out.Metadata, _ = json.Marshal(m)
		}
	}

	out.System, out.Messages = convertMessages(r.Messages)
	out.Tools = convertTools(r.Tools)
	if len(out.Tools) > 0 {
		out.ToolChoice = convertToolChoice(r.ToolChoice, r.ParallelToolCalls)
	}
	return out
}

func convertTools(tools []openai.Tool) []Tool {
	var out []Tool
	for _, t := range tools {
		if (t.Type != "" && t.Type != "function") || t.Function == nil || t.Function.Name == "" {
			continue
		}
		schema := t.Function.Parameters
		if len(schema) == 0 || string(schema) == "null" {
			schema = emptySchema
		}
		out = append(out, Tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}
	return out
}

func convertToolChoice(raw json.RawMessage, parallel *bool) map[string]any {
	noParallel := parallel != nil && !*parallel
	with := func(m map[string]any) map[string]any {
		if noParallel && m["type"] != "none" {
			m["disable_parallel_tool_use"] = true
		}
		return m
	}
	if len(raw) == 0 {
		if noParallel {
			return with(map[string]any{"type": "auto"})
		}
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "none":
			return map[string]any{"type": "none"}
		case "required":
			return with(map[string]any{"type": "any"})
		default:
			return with(map[string]any{"type": "auto"})
		}
	}
	var o struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Function.Name != "" {
		return with(map[string]any{"type": "tool", "name": o.Function.Name})
	}
	return with(map[string]any{"type": "auto"})
}

// convertMessages: system/developer → system string; tool → tool_result; consecutive same-role
// turns merged (Anthropic requires alternation and all parallel tool results in one user turn).
func convertMessages(msgs []openai.Message) (string, []Message) {
	var system []string
	var out []Message
	push := func(role string, blocks []Block) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, Message{Role: role, Content: blocks})
	}

	for _, m := range msgs {
		switch m.Role {
		case "system", "developer":
			if t := openai.ContentText(m.Content); t != "" {
				system = append(system, t)
			}
		case "tool":
			push("user", []Block{{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": toolResultContent(m.Content)}})
		case "assistant":
			var blocks []Block
			if t := strings.TrimSpace(openai.ContentText(m.Content)); t != "" {
				blocks = append(blocks, Block{"type": "text", "text": t})
			}
			for _, tc := range m.ToolCalls {
				var input any = map[string]any{}
				if a := strings.TrimSpace(tc.Function.Arguments); a != "" {
					var v any
					if json.Unmarshal([]byte(a), &v) == nil {
						if _, isObj := v.(map[string]any); isObj {
							input = v
						}
					}
				}
				id := tc.ID
				if id == "" {
					id = NewID("toolu")
				}
				blocks = append(blocks, Block{"type": "tool_use", "id": id, "name": tc.Function.Name, "input": input})
			}
			push("assistant", blocks)
		default: // user
			push("user", userBlocks(m.Content))
		}
	}
	// Anthropic requires the first message to be from the user.
	if len(out) > 0 && out[0].Role != "user" {
		out = append([]Message{{Role: "user", Content: []Block{{"type": "text", "text": "(continue)"}}}}, out...)
	}
	return strings.Join(system, "\n\n"), out
}

// toolResultContent keeps text/image parts as blocks; otherwise uses a string.
func toolResultContent(c json.RawMessage) any {
	var parts []map[string]any
	if json.Unmarshal(c, &parts) == nil && len(parts) > 0 {
		blocks := partsToBlocks(parts)
		if len(blocks) > 0 {
			return blocks
		}
	}
	return openai.ContentText(c)
}

func userBlocks(c json.RawMessage) []Block {
	var s string
	if json.Unmarshal(c, &s) == nil {
		if s == "" {
			return nil
		}
		return []Block{{"type": "text", "text": s}}
	}
	var parts []map[string]any
	if json.Unmarshal(c, &parts) != nil {
		return nil
	}
	return partsToBlocks(parts)
}

var dataURL = regexp.MustCompile(`(?s)^data:([^;,]+);base64,(.*)$`)

func partsToBlocks(parts []map[string]any) []Block {
	var out []Block
	for _, p := range parts {
		typ, _ := p["type"].(string)
		switch typ {
		case "text":
			if t, _ := p["text"].(string); t != "" {
				out = append(out, Block{"type": "text", "text": t})
			}
		case "image_url":
			var url string
			switch iu := p["image_url"].(type) {
			case string:
				url = iu
			case map[string]any:
				url, _ = iu["url"].(string)
			}
			if url == "" {
				continue
			}
			if m := dataURL.FindStringSubmatch(url); m != nil {
				out = append(out, Block{"type": "image", "source": map[string]any{"type": "base64", "media_type": m[1], "data": m[2]}})
			} else {
				out = append(out, Block{"type": "image", "source": map[string]any{"type": "url", "url": url}})
			}
		case "":
		default:
			out = append(out, Block(p)) // already Anthropic-shaped (image/document/...)
		}
	}
	return out
}
