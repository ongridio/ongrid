package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	openai "github.com/sashabaranov/go-openai"
)

// GenerationProgress is ephemeral. Only visible text is forwarded verbatim.
// Bytes counts UTF-8 output in the current phase, including partial tool arguments.
type GenerationProgress struct {
	Phase string `json:"phase"`
	Tool  string `json:"tool,omitempty"`
	Bytes int    `json:"bytes"`
	Text  string `json:"text,omitempty"`
}

// StreamIdleError carries the period without observable model output.
type StreamIdleError struct{ Timeout time.Duration }

func (e *StreamIdleError) Error() string {
	return fmt.Sprintf("model stream idle for %s: %v", e.Timeout, context.DeadlineExceeded)
}
func (e *StreamIdleError) Unwrap() error { return context.DeadlineExceeded }

type generationStreamKey struct{}

type generationStream struct {
	emit     func(GenerationProgress)
	touch    func()
	progress GenerationProgress
	text     strings.Builder
	last     time.Time
	dirty    bool
}

func withGenerationStream(parent context.Context, idle time.Duration, emit func(GenerationProgress)) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	// Check the most recent activity under the same lock as timer renewal. An
	// expired AfterFunc can already be queued when the next fragment arrives.
	var mu sync.Mutex
	expires := time.Now().Add(idle)
	timer := time.AfterFunc(idle, func() {
		mu.Lock()
		defer mu.Unlock()
		if !time.Now().Before(expires) {
			cancel(&StreamIdleError{Timeout: idle})
		}
	})
	s := &generationStream{emit: emit, touch: func() {
		mu.Lock()
		defer mu.Unlock()
		expires = time.Now().Add(idle)
		timer.Reset(idle)
	}}
	return context.WithValue(ctx, generationStreamKey{}, s), func() {
		timer.Stop()
		cancel(nil)
	}
}

func streamFrom(req *http.Request) *generationStream {
	s, _ := req.Context().Value(generationStreamKey{}).(*generationStream)
	return s
}

func (s *generationStream) output(phase, tool, fragment string) {
	if fragment == "" {
		return
	}
	s.touch()
	changed := s.progress.Phase != phase || s.progress.Tool != tool
	if changed {
		s.flush()
		s.progress = GenerationProgress{Phase: phase, Tool: tool}
	}
	s.progress.Bytes += len(fragment)
	s.dirty = true
	if phase == "text" {
		s.text.WriteString(fragment)
	}
	if changed || time.Since(s.last) >= 200*time.Millisecond {
		s.send()
	}
}

func (s *generationStream) send() {
	p := s.progress
	p.Text = s.text.String()
	s.text.Reset()
	s.last = time.Now()
	s.dirty = false
	s.emit(p)
}
func (s *generationStream) flush() {
	if s.dirty {
		s.send()
	}
}

const maxStreamPayload = 16 << 20 // same decoded response limit as preserveChatExtras

// readProviderEvents reads complete SSE data frames. Comments and ping events
// never renew the generation timeout. A terminal provider event is required.
func readProviderEvents(r io.Reader, visit func([]byte) (bool, error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxStreamPayload+1)
	var data bytes.Buffer
	dispatch := func() (bool, error) {
		if data.Len() == 0 {
			return false, nil
		}
		done, err := visit(bytes.TrimSuffix(data.Bytes(), []byte{'\n'}))
		data.Reset()
		return done, err
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if done, err := dispatch(); done || err != nil {
				return err
			}
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			value = bytes.TrimPrefix(value, []byte(" "))
			if data.Len()+len(value) > maxStreamPayload {
				return fmt.Errorf("model stream event too large")
			}
			data.Write(value)
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if done, err := dispatch(); done || err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func isEventStream(resp *http.Response) bool {
	return strings.EqualFold(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]), "text/event-stream")
}

func setResponseJSON(resp *http.Response, raw []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Del("Content-Length")
}

type streamedTool struct {
	ID       string              `json:"id"`
	Type     string              `json:"type"`
	Function openai.FunctionCall `json:"function"`
	Extra    json.RawMessage     `json:"extra_content,omitempty"`
	args     strings.Builder
}

// Assemble one model message for the existing graph and accounting callbacks.
// Partial tool calls are only progress and are never sent to the dispatcher.
func readChatStream(resp *http.Response, s *generationStream) error {
	defer resp.Body.Close()
	var content, reasoning, refusal strings.Builder
	var calls []*streamedTool
	var extra json.RawMessage
	var id, model, finish string
	var usage openai.Usage
	size := 0
	err := readProviderEvents(resp.Body, func(raw []byte) (bool, error) {
		if string(raw) == "[DONE]" {
			if finish == "" {
				return false, io.ErrUnexpectedEOF
			}
			return true, nil
		}
		var chunk struct {
			ID      string           `json:"id"`
			Model   string           `json:"model"`
			Error   *openai.APIError `json:"error"`
			Usage   *openai.Usage    `json:"usage"`
			Choices []struct {
				Index  int    `json:"index"`
				Finish string `json:"finish_reason"`
				Delta  struct {
					Content   string          `json:"content"`
					Refusal   string          `json:"refusal"`
					Reasoning string          `json:"reasoning_content"`
					Extra     json.RawMessage `json:"extra_content"`
					Tools     []struct {
						Index    int                 `json:"index"`
						ID       string              `json:"id"`
						Function openai.FunctionCall `json:"function"`
						Extra    json.RawMessage     `json:"extra_content"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return false, err
		}
		if chunk.Error != nil {
			return false, chunk.Error
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		for _, c := range chunk.Choices {
			if c.Index != 0 {
				continue
			}
			if c.Finish != "" {
				finish = c.Finish
			}
			d := c.Delta
			size += len(d.Content) + len(d.Refusal) + len(d.Reasoning) + len(d.Extra)
			if d.Extra != nil {
				extra = d.Extra
			}
			content.WriteString(d.Content)
			reasoning.WriteString(d.Reasoning)
			refusal.WriteString(d.Refusal)
			s.output("reasoning", "", d.Reasoning)
			s.output("text", "", d.Content)
			s.output("text", "", d.Refusal)
			for _, tc := range d.Tools {
				if tc.Index < 0 || tc.Index > len(calls) {
					return false, fmt.Errorf("invalid streamed tool call index %d", tc.Index)
				}
				if tc.Index == len(calls) {
					calls = append(calls, &streamedTool{Type: "function"})
				}
				t := calls[tc.Index]
				if tc.ID != "" {
					t.ID = tc.ID
				}
				if tc.Extra != nil {
					t.Extra = tc.Extra
				}
				t.Function.Name += tc.Function.Name
				t.args.WriteString(tc.Function.Arguments)
				size += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments) + len(tc.Extra)
				s.output("tool", t.Function.Name, tc.Function.Arguments)
			}
		}
		if size > maxStreamPayload {
			return false, fmt.Errorf("chat response exceeds 16 MiB")
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("chat stream: %w", err)
	}
	for _, t := range calls {
		t.Function.Arguments = t.args.String()
		if finish == "length" || t.ID == "" || t.Function.Name == "" || !json.Valid([]byte(t.Function.Arguments)) {
			return fmt.Errorf("incomplete streamed tool call: %w", ErrIncompleteResponse)
		}
	}
	s.flush()
	msg := map[string]any{"role": "assistant", "content": content.String(), "reasoning_content": reasoning.String(), "refusal": refusal.String(), "tool_calls": calls}
	if extra != nil {
		msg["extra_content"] = extra
	}
	raw, err := json.Marshal(map[string]any{"id": id, "model": model, "choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage})
	if err != nil {
		return err
	}
	setResponseJSON(resp, raw)
	return nil
}
