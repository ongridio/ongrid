package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStreamIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := withGenerationStream(t.Context(), 120*time.Second, func(GenerationProgress) {})
		defer stop()
		s := ctx.Value(generationStreamKey{}).(*generationStream)
		for range 4 {
			time.Sleep(90 * time.Second)
			s.output("tool", "serve_page", "html")
			require.NoError(t, ctx.Err())
		}
		time.Sleep(121 * time.Second)
		synctest.Wait()
		var idle *StreamIdleError
		require.ErrorAs(t, context.Cause(ctx), &idle)
		require.Equal(t, 120*time.Second, idle.Timeout)
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	})
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		ctx, stop := withGenerationStream(parent, time.Minute, func(GenerationProgress) {})
		defer stop()
		time.Sleep(2 * time.Second)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	})
}

func TestChatStreamForwardsBeforeCompletionAndAssemblesTools(t *testing.T) {
	observed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["stream"] != true {
			t.Error("missing stream request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frame := func(body string) { fmt.Fprintf(w, "data: %s\n\n", body); w.(http.Flusher).Flush() }
		frame(`{"choices":[{"delta":{"content":"hello"}}]}`)
		select {
		case <-observed:
		case <-r.Context().Done():
			return
		}
		frame(`{"choices":[{"delta":{"reasoning_content":"private"}}]}`)
		frame(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"serve_page","arguments":"{\"html\":"}},{"index":1,"id":"b","function":{"name":"other","arguments":"{"}}]}}]}`)
		frame(`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"}"}},{"index":0,"function":{"arguments":"\"secret html\"}"}}]},"finish_reason":"tool_calls"}]}`)
		frame(`{"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":13,"total_tokens":30}}`)
		frame("[DONE]")
	}))
	defer server.Close()
	client := New(Config{APIKey: "test", BaseURL: server.URL, Model: "test", Timeout: 3 * time.Second}, nil, nil)
	var events []GenerationProgress
	req := ChatReq{Messages: []Message{{Role: "user", Content: "test"}}, onProgress: func(p GenerationProgress) {
		if len(events) == 0 {
			close(observed)
		}
		events = append(events, p)
	}}
	reply, err := client.Chat(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "hello", reply.Assistant.Content)
	require.Equal(t, "private", reply.Assistant.ReasoningContent)
	require.Equal(t, "tool_calls", reply.FinishReason)
	require.Len(t, reply.Assistant.ToolCalls, 2)
	require.JSONEq(t, `{"html":"secret html"}`, string(reply.Assistant.ToolCalls[0].Args))
	require.Equal(t, 30, reply.Usage.TotalTokens)
	require.Equal(t, "hello", events[0].Text)
	for _, e := range events {
		if e.Phase != "text" {
			require.Empty(t, e.Text)
		}
	}
}

func TestChatStreamKeepsRefusalInFinalMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deltas []string
		want   string
	}{
		{"refusal only", []string{`{"refusal":"I cannot "}`, `{"refusal":"do that."}`}, "I cannot do that."},
		{"mixed text and refusal", []string{`{"content":"Sorry. "}`, `{"refusal":"I cannot do that."}`, `{"content":" Try a different request."}`}, "Sorry. I cannot do that. Try a different request."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, delta := range tc.deltas {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\n", delta)
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			client := newTestClient(t, Config{APIKey: "test", BaseURL: server.URL, Model: "custom"}, nil)
			var visible strings.Builder
			reply, err := client.Chat(t.Context(), ChatReq{
				Messages: []Message{{Role: "user", Content: "test"}},
				onProgress: func(p GenerationProgress) {
					visible.WriteString(p.Text)
				},
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, visible.String())
			require.Equal(t, tc.want, einoMessageFromChatResp(reply).Content)
		})
	}
}

func TestChatStreamOptionsFallbackKeepsStreaming(t *testing.T) {
	for _, tc := range []struct {
		name, rejection string
	}{
		{"structured parameter", `{"error":{"param":"stream_options.include_usage","code":"unsupported_parameter","message":"Unsupported argument"}}`},
		{"message only", `{"error":{"message":"Unknown parameter: 'stream_options'."}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]json.RawMessage, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				requests <- body
				if body["stream_options"] != nil && string(body["model"]) == `"mimo-v2.6-flash"` {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, tc.rejection)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1,\"total_tokens\":8}}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			client := newTestClient(t, Config{APIKey: "test", BaseURL: server.URL, Model: "mimo-v2.6-flash"}, nil)
			for _, model := range []string{"mimo-v2.6-flash", "mimo-v2.6-flash", "deepseek-v4-flash"} {
				var visible strings.Builder
				reply, err := client.Chat(t.Context(), ChatReq{
					Model:           model,
					ReasoningEffort: "none",
					Messages:        []Message{{Role: "user", Content: "test"}},
					Tools:           []ToolSchema{{Name: "probe", Parameters: json.RawMessage(`{"type":"object"}`)}},
					onProgress:      func(p GenerationProgress) { visible.WriteString(p.Text) },
				})
				require.NoError(t, err)
				require.Equal(t, "OK", visible.String())
				require.Equal(t, "OK", reply.Assistant.Content)
				require.Equal(t, 8, reply.Usage.TotalTokens)
			}
			require.Len(t, requests, 4)
			first, retry, cached, other := <-requests, <-requests, <-requests, <-requests
			require.JSONEq(t, `{"include_usage":true}`, string(first["stream_options"]))
			require.Equal(t, "true", string(retry["stream"]))
			require.JSONEq(t, `{"type":"disabled"}`, string(retry["thinking"]))
			require.NotEmpty(t, retry["tools"])
			require.NotContains(t, retry, "stream_options")
			delete(first, "stream_options")
			require.Equal(t, first, retry, "retry preserves the rest of the wire request")
			require.Equal(t, retry, cached)
			require.Contains(t, other, "stream_options")
		})
	}
}

func TestChatStreamOptionsFallbackIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name, rejection string
		status, calls   int
	}{
		{"unrelated parameter", `{"error":{"param":"tools","message":"Unsupported parameter. stream_options is allowed."}}`, http.StatusBadRequest, 1},
		{"incidental mention", `{"error":{"message":"Unsupported parameter: tools. stream_options is allowed."}}`, http.StatusBadRequest, 1},
		{"invalid value", `{"error":{"param":"stream_options","message":"Value must be an object"}}`, http.StatusBadRequest, 1},
		{"server failure", `{"error":{"message":"Unsupported field: stream_options"}}`, http.StatusInternalServerError, 1},
		{"persistent rejection", `{"error":{"message":"Unsupported field: stream_options"}}`, http.StatusBadRequest, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan struct{}, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests <- struct{}{}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.rejection)
			}))
			defer server.Close()
			client := newTestClient(t, Config{APIKey: "test", BaseURL: server.URL, Model: "custom"}, nil)
			_, err := client.Chat(t.Context(), ChatReq{
				Messages:   []Message{{Role: "user", Content: "test"}},
				onProgress: func(GenerationProgress) { t.Error("no output expected") },
			})
			require.Error(t, err)
			require.Len(t, requests, tc.calls)
		})
	}
}

func TestStreamRejectsUnfinishedTool(t *testing.T) {
	for _, end := range []string{"", "data: [DONE]\n\n"} {
		resp := &http.Response{Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t","function":{"name":"serve_page","arguments":"{"}}]}}]}` + "\n\n" + end))}
		err := readChatStream(resp, &generationStream{touch: func() {}, emit: func(GenerationProgress) {}})
		require.True(t, errors.Is(err, io.ErrUnexpectedEOF))
	}
}

func TestNativeStreamKeepsReplayAndUsage(t *testing.T) {
	progress := &generationStream{touch: func() {}, emit: func(GenerationProgress) {}}
	body := func(frames ...string) *http.Response {
		var b strings.Builder
		for _, f := range frames {
			fmt.Fprintf(&b, "data: %s\n\n", f)
		}
		return &http.Response{Header: make(http.Header), Body: io.NopCloser(strings.NewReader(b.String()))}
	}
	r := body(`{"type":"response.output_item.added","output_index":1,"item":{"name":"serve_page"}}`, `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`, `{"type":"response.completed","response":{"status":"completed","output":[{"encrypted_content":"sealed"}]}}`)
	require.NoError(t, readResponsesStream(r, progress))
	got, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Contains(t, string(got), "sealed")
	require.Equal(t, "serve_page", progress.progress.Tool)
	r = body(`{"type":"message_start","message":{"usage":{"input_tokens":42}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"private"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c","name":"serve_page","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"html\":\"report\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`, `{"type":"message_stop"}`)
	require.NoError(t, readAnthropicStream(r, progress))
	got, err = io.ReadAll(r.Body)
	require.NoError(t, err)
	require.JSONEq(t, `{"usage":{"input_tokens":42,"output_tokens":6},"content":[{"type":"thinking","thinking":"private","signature":"signed"},{"type":"tool_use","id":"c","name":"serve_page","input":{"html":"report"}}],"stop_reason":"tool_use"}`, string(got))
}

func TestZhipuFunctionCallsRequestParameterDeltas(t *testing.T) {
	for _, tc := range []struct {
		host, model         string
		stream, tools, want bool
	}{
		{"open.bigmodel.cn", "glm-5.3-flash", true, true, true},
		{"api.z.ai", "glm-4.6", true, true, true},
		{"open.bigmodel.cn", "glm-5.3-flash", false, true, false},
		{"open.bigmodel.cn", "glm-5.3-flash", true, false, false},
		{"open.bigmodel.cn", "glm-4-plus", true, true, false},
		{"gateway.example", "glm-5.3-flash", true, true, false},
	} {
		t.Run(fmt.Sprintf("%s/%s/stream=%v/tools=%v", tc.host, tc.model, tc.stream, tc.tools), func(t *testing.T) {
			body := map[string]any{"model": tc.model, "messages": []any{}, "reasoning_effort": "low"}
			if tc.tools {
				body["tools"] = []any{map[string]any{"type": "function", "function": map[string]string{"name": "serve_page"}}}
			}
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			ctx := t.Context()
			if tc.stream {
				var stop func()
				ctx, stop = withGenerationStream(ctx, time.Minute, func(GenerationProgress) {})
				defer stop()
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+tc.host+"/v1/chat/completions", strings.NewReader(string(raw)))
			require.NoError(t, err)
			transport := responsesTransport{base: reasoningRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				var wire map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&wire))
				if tc.want {
					require.Equal(t, true, wire["tool_stream"])
				} else {
					require.NotContains(t, wire, "tool_stream")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[]}`))}, nil
			})}
			resp, err := transport.RoundTrip(req)
			require.NoError(t, err)
			resp.Body.Close()
		})
	}
}
