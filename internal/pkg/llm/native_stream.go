package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Responses supplies the complete, replayable output (including encrypted
// reasoning items) in its terminal event. Use deltas only for live feedback.
func readResponsesStream(resp *http.Response, s *generationStream) error {
	defer resp.Body.Close()
	names := map[int]string{}
	var final json.RawMessage
	err := readProviderEvents(resp.Body, func(raw []byte) (bool, error) {
		var e struct {
			Type  string `json:"type"`
			Index int    `json:"output_index"`
			Delta string `json:"delta"`
			Item  struct {
				Name string `json:"name"`
			} `json:"item"`
			Response json.RawMessage `json:"response"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return false, err
		}
		switch e.Type {
		case "response.output_item.added":
			if e.Item.Name != "" {
				names[e.Index] = e.Item.Name
			}
		case "response.output_text.delta", "response.refusal.delta":
			s.output("text", "", e.Delta)
		case "response.function_call_arguments.delta":
			s.output("tool", names[e.Index], e.Delta)
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			s.output("reasoning", "", e.Delta)
		case "response.completed", "response.failed", "response.incomplete":
			final = e.Response
			return true, nil
		case "error":
			return false, fmt.Errorf("responses stream reported an error")
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("responses stream: %w", err)
	}
	s.flush()
	setResponseJSON(resp, final)
	return nil
}

// Native Messages sends signed thinking and tool JSON as separate deltas.
// Restore the original block shapes for the existing history/usage converter.
func readAnthropicStream(resp *http.Response, s *generationStream) error {
	defer resp.Body.Close()
	var msg map[string]json.RawMessage
	var usage map[string]json.RawMessage
	var blocks []map[string]json.RawMessage
	var value, signature strings.Builder
	var tool, kind string
	size := 0
	err := readProviderEvents(resp.Body, func(raw []byte) (bool, error) {
		var e struct {
			Type    string                     `json:"type"`
			Message map[string]json.RawMessage `json:"message"`
			Index   int                        `json:"index"`
			Block   map[string]json.RawMessage `json:"content_block"`
			Delta   struct {
				Type       string          `json:"type"`
				Text       string          `json:"text"`
				JSON       string          `json:"partial_json"`
				Thinking   string          `json:"thinking"`
				Signature  string          `json:"signature"`
				StopReason json.RawMessage `json:"stop_reason"`
			} `json:"delta"`
			Usage map[string]json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return false, err
		}
		switch e.Type {
		case "message_start":
			msg = e.Message
			if msg == nil {
				return false, fmt.Errorf("missing initial message")
			}
			if err := json.Unmarshal(msg["usage"], &usage); err != nil {
				return false, err
			}
			if usage == nil {
				usage = map[string]json.RawMessage{}
			}
		case "content_block_start":
			if e.Index != len(blocks) || kind != "" || e.Block == nil {
				return false, fmt.Errorf("invalid content block start")
			}
			if err := json.Unmarshal(e.Block["type"], &kind); err != nil {
				return false, err
			}
			blocks = append(blocks, e.Block)
			size += len(raw)
			if kind == "tool_use" {
				if err := json.Unmarshal(e.Block["name"], &tool); err != nil {
					return false, err
				}
			}
			value.Reset()
			signature.Reset()
		case "content_block_delta":
			if kind == "" || e.Index != len(blocks)-1 {
				return false, fmt.Errorf("unexpected content delta")
			}
			d := e.Delta
			size += len(d.JSON) + len(d.Text) + len(d.Signature) + len(d.Thinking)
			switch d.Type {
			case "text_delta":
				value.WriteString(d.Text)
				s.output("text", "", d.Text)
			case "input_json_delta":
				value.WriteString(d.JSON)
				s.output("tool", tool, d.JSON)
			case "thinking_delta":
				value.WriteString(d.Thinking)
				s.output("reasoning", "", d.Thinking)
			case "signature_delta":
				signature.WriteString(d.Signature)
				s.output("reasoning", "", d.Signature)
			default:
				return false, fmt.Errorf("unsupported content delta %q", d.Type)
			}
		case "content_block_stop":
			if kind == "" || e.Index != len(blocks)-1 {
				return false, fmt.Errorf("unexpected content block stop")
			}
			b := blocks[e.Index]
			if value.Len() > 0 {
				switch kind {
				case "tool_use":
					if !json.Valid([]byte(value.String())) {
						return false, fmt.Errorf("invalid streamed tool input")
					}
					b["input"] = json.RawMessage(value.String())
				case "text", "thinking":
					b[kind], _ = json.Marshal(value.String())
				}
			}
			if signature.Len() > 0 {
				b["signature"], _ = json.Marshal(signature.String())
			}
			kind = ""
			tool = ""
		case "message_delta":
			if msg == nil {
				return false, fmt.Errorf("missing initial message")
			}
			if len(e.Delta.StopReason) > 0 {
				msg["stop_reason"] = e.Delta.StopReason
			}
			for k, v := range e.Usage {
				usage[k] = v
			}
		case "message_stop":
			if msg == nil || kind != "" {
				return false, fmt.Errorf("unfinished message")
			}
			return true, nil
		case "error":
			return false, fmt.Errorf("anthropic stream reported an error")
		}
		if size > maxStreamPayload {
			return false, fmt.Errorf("anthropic response exceeds 16 MiB")
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("anthropic stream: %w", err)
	}
	s.flush()
	msg["content"], _ = json.Marshal(blocks)
	msg["usage"], _ = json.Marshal(usage)
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	setResponseJSON(resp, raw)
	return nil
}
