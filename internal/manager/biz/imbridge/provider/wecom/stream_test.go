package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/manager/biz/aiops/chatprotocol"
	bridge "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
	model "github.com/ongridio/ongrid/internal/manager/model/imbridge"
	"github.com/ongridio/ongrid/internal/pkg/llm"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

type fixture struct {
	mu              sync.Mutex
	app             model.ImApp
	threads         map[string]model.ImThread
	sessions, turns int
}

func (f *fixture) GetAppByAppID(_ context.Context, provider, id string) (*model.ImApp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.app
	if a.Provider != provider || a.AppID != id {
		return nil, errors.New("not found")
	}
	return &a, nil
}
func (f *fixture) FindThread(_ context.Context, _ uint64, chat, thread string) (*model.ImThread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.threads[thread+chat]
	if !ok {
		return nil, errors.New("not found")
	}
	return &t, nil
}
func (f *fixture) CreateThread(_ context.Context, t *model.ImThread) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.ID = uint64(len(f.threads) + 1)
	f.threads[t.ImThreadID+t.ImChatID] = *t
	return nil
}
func (f *fixture) TouchThread(context.Context, uint64) error { return nil }
func (f *fixture) RotateThreadSession(_ context.Context, id uint64, sid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, t := range f.threads {
		if t.ID == id {
			t.OngridSessionID = sid
			f.threads[k] = t
			return nil
		}
	}
	return errors.New("missing thread")
}
func (f *fixture) EnsureSession(context.Context, uint64, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions++
	return fmt.Sprint(f.sessions), nil
}
func (f *fixture) StreamMessage(_ context.Context, sid, content string, emit chatprotocol.Emit) error {
	f.mu.Lock()
	f.turns++
	f.mu.Unlock()
	emit(chatprotocol.Event{Type: chatprotocol.EventGenerationProgress, Progress: &llm.GenerationProgress{Phase: "reasoning", Text: "private reasoning"}})
	emit(chatprotocol.Event{Type: chatprotocol.EventAssistant, Assistant: &chatprotocol.AssistantEvent{Content: sid + " " + content}})
	emit(chatprotocol.Event{Type: chatprotocol.EventDone})
	return nil
}

type harness struct {
	*fixture
	p           *Provider
	client      bridge.StreamClient
	connections chan *websocket.Conn
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	secret, err := secretbox.Encrypt("fixture-secret")
	require.NoError(t, err)
	f := &fixture{app: model.ImApp{ID: 1, Provider: "wecom", AppID: "bot", AppSecret: secret, Enabled: true, Mode: "stream", AllowFrom: "alice,chat:ops"}, threads: make(map[string]model.ImThread)}
	h := &harness{fixture: f, p: New(nil), connections: make(chan *websocket.Conn, 2)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		h.connections <- ws
	}))
	t.Cleanup(server.Close)
	h.p.url = "ws" + strings.TrimPrefix(server.URL, "http")
	// The supervisor and the repository hold independent snapshots.
	app := f.app
	h.client, err = h.p.NewStream(&app, bridge.NewBridge(f, f, 1, nil))
	require.NoError(t, err)
	return h
}

func read(t *testing.T, ws *websocket.Conn) frame {
	t.Helper()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
	var v frame
	require.NoError(t, ws.ReadJSON(&v))
	return v
}
func ack(t *testing.T, ws *websocket.Conn, id string, code int) {
	t.Helper()
	require.NoError(t, ws.WriteJSON(map[string]any{"headers": headers{id}, "errcode": code, "errmsg": "do-not-log"}))
}
func (h *harness) connect(t *testing.T, code int) (*websocket.Conn, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.client.Run(ctx) }()
	var ws *websocket.Conn
	select {
	case ws = <-h.connections:
	case <-time.After(3 * time.Second):
		t.Fatal("missing connection")
	}
	t.Cleanup(func() { cancel(); ws.Close() })
	f := read(t, ws)
	require.Equal(t, "aibot_subscribe", f.Command)
	require.JSONEq(t, `{"bot_id":"bot","secret":"fixture-secret"}`, string(f.Body))
	ack(t, ws, f.Headers.RequestID, code)
	return ws, done
}

func send(t *testing.T, ws *websocket.Conn, id, user, group, content string) {
	t.Helper()
	typ := "single"
	if group != "" {
		typ = "group"
	}
	require.NoError(t, ws.WriteJSON(map[string]any{
		"cmd": "aibot_msg_callback", "headers": headers{"req-" + id},
		"body": map[string]any{"aibotid": "bot", "msgid": id, "msgtype": "text", "chattype": typ, "chatid": group, "from": map[string]string{"userid": user}, "text": map[string]string{"content": content}},
	}))
}
func reply(t *testing.T, ws *websocket.Conn, id string, progress bool) string {
	t.Helper()
	var streamID string
	for i := 0; i < 4; i++ {
		f := read(t, ws)
		require.Equal(t, "aibot_respond_msg", f.Command)
		require.Equal(t, "req-"+id, f.Headers.RequestID)
		var v struct {
			MsgType string
			Stream  struct {
				ID, Content string
				Finish      bool
			}
		}
		require.NoError(t, json.Unmarshal(f.Body, &v))
		require.Equal(t, "stream", v.MsgType)
		require.NotEmpty(t, v.Stream.ID)
		require.NotContains(t, v.Stream.Content, "private reasoning")
		if streamID == "" {
			streamID = v.Stream.ID
		}
		require.Equal(t, streamID, v.Stream.ID)
		ack(t, ws, f.Headers.RequestID, 0)
		if v.Stream.Finish {
			require.Equal(t, progress, i > 0)
			return v.Stream.Content
		}
	}
	t.Fatal("stream unfinished")
	return ""
}
func stopped(t *testing.T, ch chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("did not stop")
	}
	return nil
}

func TestGroupPrompt(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"  @小助手 查下 CPU  ", "查下 CPU"},
		{"@Ops-Bot\u2005/whoami", "/whoami"},
		{"@改名后\u00a0/new", "/new"},
		{"@助手\t第一行\n  第二行", "第一行\n  第二行"},
		{"@助手 发给 ops+ai@example.com", "发给 ops+ai@example.com"},
		{"@助手 请不要执行\u2005/new", "请不要执行\u2005/new"},
		{"@助手\u2005", ""},
		{"@助手 ", ""},
		{"@张三 @机器人 /new", "@张三 @机器人 /new"},
		{"@张三\u2005查下 @机器人 的状态", "@张三\u2005查下 @机器人 的状态"},
		{"@机器人查下CPU", "@机器人查下CPU"},
		{"@未知名", "@未知名"},
		{"@中文名\u3000查负载", "查负载"},
		{"@助手 问下 @小李", "@助手 问下 @小李"},
		{"@ /whoami", "@ /whoami"},
		{"@@ops /new", "@@ops /new"},
		{"@ops@example.com /new", "@ops@example.com /new"},
		{"发给 @助手", "发给 @助手"},
		{" plain text ", "plain text"},
	} {
		require.Equal(t, tc.want, groupPrompt(tc.raw), "input %q", tc.raw)
	}
}

func TestWeComGroupAddressing(t *testing.T) {
	h := newHarness(t)
	ws, _ := h.connect(t, 0)
	send(t, ws, "guest", "guest", "ops", "@值班助手 查下 CPU")
	send(t, ws, "unlisted", "alice", "unknown", "@值班助手 /new")
	send(t, ws, "only", "alice", "ops", "@值班助手\u2005")
	send(t, ws, "first", "alice", "ops", "@值班助手 查下 CPU")
	require.Equal(t, "1 查下 CPU", reply(t, ws, "first", true))

	send(t, ws, "who", "guest", "unknown", "@新名称\u2005/whoami")
	require.Equal(t, "Chat ID: unknown", reply(t, ws, "who", false))
	send(t, ws, "reset", "alice", "ops", "@新名称\n/new")
	require.NotEmpty(t, reply(t, ws, "reset", false))
	send(t, ws, "again", "alice", "ops", "@新名称 查询内存")
	require.Equal(t, "2 查询内存", reply(t, ws, "again", true))
	send(t, ws, "direct", "alice", "", "@新名称 /new")
	require.Equal(t, "3 @新名称 /new", reply(t, ws, "direct", true))
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, 3, h.turns)
	require.Equal(t, 3, h.sessions)
}

func TestWeComConversation(t *testing.T) {
	h := newHarness(t)
	ws, done := h.connect(t, 0)
	send(t, ws, "bad-sender", "guest", "", "denied")
	send(t, ws, "bad-group", "alice", "unknown", "denied")
	send(t, ws, "bad-member", "guest", "ops", "denied")
	send(t, ws, "who", "guest", "", "/whoami")
	require.Equal(t, "User ID: guest", reply(t, ws, "who", false))
	send(t, ws, "group-id", "guest", "unknown", "/whoami")
	require.Equal(t, "Chat ID: unknown", reply(t, ws, "group-id", false))
	send(t, ws, "1", "alice", "", "hello")
	require.Equal(t, "1 hello", reply(t, ws, "1", true))
	send(t, ws, "1", "alice", "", "duplicate")
	send(t, ws, "2", "alice", "", "again")
	require.Equal(t, "1 again", reply(t, ws, "2", true))
	send(t, ws, "3", "alice", "ops", "group")
	require.Equal(t, "2 group", reply(t, ws, "3", true))
	send(t, ws, "4", "alice", "", "/new")
	require.NotEmpty(t, reply(t, ws, "4", false))
	send(t, ws, "5", "alice", "", "fresh")
	require.Equal(t, "3 fresh", reply(t, ws, "5", true))
	ping := make(chan error, 1)
	go func() { ping <- h.p.Probe(t.Context(), &h.app) }()
	f := read(t, ws)
	require.Equal(t, "ping", f.Command)
	ack(t, ws, f.Headers.RequestID, 0)
	require.NoError(t, stopped(t, ping))
	require.Empty(t, h.connections)
	require.Error(t, h.p.SendGroup(t.Context(), &h.app, "alice", "not a group"))
	require.Error(t, h.p.SendGroup(t.Context(), &h.app, "unknown", "blocked"))
	sent := make(chan error, 1)
	go func() { sent <- h.p.SendGroup(t.Context(), &h.app, "ops", "allowed") }()
	push := read(t, ws)
	require.Equal(t, "aibot_send_msg", push.Command)
	require.JSONEq(t, `{"chatid":"ops","msgtype":"markdown","markdown":{"content":"allowed"}}`, string(push.Body))
	ack(t, ws, push.Headers.RequestID, 0)
	require.NoError(t, stopped(t, sent))
	require.NoError(t, ws.Close())
	require.Error(t, stopped(t, done))
	require.Error(t, h.p.Probe(t.Context(), &h.app))

	// The supervisor reuses the client across reconnects.
	ws, done = h.connect(t, 0)
	send(t, ws, "5", "alice", "", "replay")
	send(t, ws, "6", "alice", "", "resumed")
	require.Equal(t, "3 resumed", reply(t, ws, "6", true))
	require.NoError(t, ws.WriteJSON(map[string]any{"cmd": "aibot_event_callback", "body": map[string]any{"event": map[string]string{"eventtype": "disconnected_event"}}}))
	require.ErrorIs(t, stopped(t, done), errDisplaced)
	require.ErrorIs(t, h.client.Run(t.Context()), errDisplaced)
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, 5, h.turns)
	require.Len(t, h.threads, 2)
}

func TestWeComRejectsBadSecretAndInvalidEvents(t *testing.T) {
	h := newHarness(t)
	_, done := h.connect(t, 40014)
	err := stopped(t, done)
	require.ErrorContains(t, err, "40014")
	require.NotContains(t, err.Error(), "do-not-log")
	require.NotContains(t, err.Error(), "fixture-secret")
	require.Empty(t, h.p.live)
	s := &connection{}
	const data = `{"msgid":"m","aibotid":"bot","from":{"userid":"a"},"chattype":"single","msgtype":"text","text":{"content":"hello"}}`
	for _, raw := range []string{strings.Replace(data, "bot\"", "other\"", 1), strings.Replace(data, "single", "group", 1), strings.Replace(data, "text", "file", 1), strings.Replace(data, "single", "unknown", 1), "{}"} {
		_, ok := s.inbound("bot", frame{Headers: headers{"req"}, Body: json.RawMessage(raw)})
		require.False(t, ok)
	}
}

func TestWeComLongReply(t *testing.T) {
	h := newHarness(t)
	ws, done := h.connect(t, 0)
	content := strings.Repeat("文", 9000)
	send(t, ws, "long", "alice", "", content)
	full := reply(t, ws, "long", true)
	require.LessOrEqual(t, len(full), maxStreamBytes)
	for len(full) < len(content)+2 {
		f := read(t, ws)
		require.Equal(t, "aibot_send_msg", f.Command)
		var v struct {
			ChatID   string
			Markdown struct{ Content string }
		}
		require.NoError(t, json.Unmarshal(f.Body, &v))
		require.Equal(t, "alice", v.ChatID)
		require.LessOrEqual(t, len(v.Markdown.Content), 4096)
		full += v.Markdown.Content
		ack(t, ws, f.Headers.RequestID, 0)
	}
	require.Equal(t, "1 "+content, full)
	ws.Close()
	require.Error(t, stopped(t, done))
}
