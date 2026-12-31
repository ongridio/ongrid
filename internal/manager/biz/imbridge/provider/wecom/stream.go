// Package wecom connects to the WeCom intelligent bot API over an outbound
// WebSocket. A bot has one live subscription. Even probes reuse that socket.
package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	bridge "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
	model "github.com/ongridio/ongrid/internal/manager/model/imbridge"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

const (
	endpoint   = "wss://openws.work.weixin.qq.com"
	ackTimeout = 5 * time.Second
	heartbeat  = 30 * time.Second
	// Leave time to finish the callback stream. Longer turns use a push.
	streamWindow = 4 * time.Minute
	// Covers a full supervisor backoff plus a fresh handshake.
	reconnectWait = 80 * time.Second
)

type Provider struct {
	log  *slog.Logger
	url  string
	mu   sync.Mutex
	live map[uint64]*connection
}

func New(log *slog.Logger) *Provider {
	if log == nil {
		log = slog.Default()
	}
	return &Provider{log: log, url: endpoint, live: make(map[uint64]*connection)}
}

type client struct {
	provider  *Provider
	app       *model.ImApp
	bridge    *bridge.Bridge
	turns     turnQueue // one ordered queue per bot, across socket attempts
	window    time.Duration
	changed   chan struct{} // guarded by provider.mu, as is displaced
	displaced bool
}

func (p *Provider) NewStream(app *model.ImApp, b *bridge.Bridge) (bridge.StreamClient, error) {
	if app == nil || app.AppID == "" || app.AppSecret == "" || b == nil {
		return nil, errors.New("wecom: incomplete bot configuration")
	}
	return &client{provider: p, app: app, bridge: b, window: streamWindow, changed: make(chan struct{})}, nil
}

func (c *client) ProviderName() string { return model.ProviderWeCom }

func (p *Provider) active(app *model.ImApp) (*connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.live[app.ID]
	if !app.Enabled || s == nil || s.identity != bridge.ConnectionIdentity(app) || s.ctx.Err() != nil {
		return nil, errors.New("WeCom: enable the bot and wait for an authenticated connection (up to 30s)")
	}
	return s, nil
}

func (p *Provider) Probe(ctx context.Context, app *model.ImApp) error {
	s, err := p.active(app)
	if err != nil {
		return err
	}
	return s.ping(ctx)
}

type headers struct {
	RequestID string `json:"req_id"`
}
type frame struct {
	Command string          `json:"cmd"`
	Headers headers         `json:"headers"`
	Code    *int            `json:"errcode"`
	Body    json.RawMessage `json:"body"`
}

type connection struct {
	ctx      context.Context
	ws       *websocket.Conn
	identity string
	writeMu  sync.Mutex
	mu       sync.Mutex
	waiting  map[string]chan int
}

// There is one reader. Progress frames reuse the callback request ID, so do
// not pipeline replies for that ID or accept callbacks as acknowledgements.
func (s *connection) request(ctx context.Context, cmd, id string, body any) error {
	ack := make(chan int, 1)
	s.mu.Lock()
	if s.waiting[id] != nil {
		s.mu.Unlock()
		return errors.New("wecom: request already pending")
	}
	s.waiting[id] = ack
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.waiting, id); s.mu.Unlock() }()
	payload := struct {
		Command string  `json:"cmd"`
		Headers headers `json:"headers"`
		Body    any     `json:"body,omitempty"`
	}{cmd, headers{id}, body}
	s.writeMu.Lock()
	err := ctx.Err()
	if err == nil {
		err = s.ctx.Err()
	}
	if err == nil {
		err = s.ws.SetWriteDeadline(time.Now().Add(ackTimeout))
		if err == nil {
			err = s.ws.WriteJSON(payload)
		}
	}
	s.writeMu.Unlock()
	if err != nil {
		return fmt.Errorf("wecom: write %s: %w", cmd, err)
	}
	select {
	case code := <-ack:
		if code != 0 {
			return fmt.Errorf("wecom: %s rejected (errcode %d)", cmd, code)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-time.After(ackTimeout):
		return fmt.Errorf("wecom: %s acknowledgement timed out", cmd)
	}
}

func (s *connection) ping(ctx context.Context) error {
	return s.request(ctx, "ping", "ping_"+uuid.NewString(), nil)
}

var errDisplaced = errors.New("wecom: another connection took over this bot, disable and re-enable after stopping it")

// Wait for the same supervised bot, never a replacement. Only a final
// delivery waits for the network. Reconnection never waits for a turn.
func (c *client) replyConnection(ctx context.Context, msg bridge.InboundMessage) (*connection, error) {
	ctx, cancel := context.WithTimeout(ctx, reconnectWait)
	defer cancel()
	p := c.provider
	for {
		p.mu.Lock()
		s, changed, displaced := p.live[c.app.ID], c.changed, c.displaced
		p.mu.Unlock()
		if displaced {
			return nil, errDisplaced
		}
		if s != nil && s.ctx.Err() == nil {
			if s.identity != msg.ConnectionIdentity {
				return nil, errors.New("wecom: bot identity changed")
			}
			if err := c.bridge.CheckWeComDelivery(ctx, c.app.ID, msg); err != nil {
				return nil, err
			}
			return s, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (c *client) Run(parent context.Context) error {
	// Reconnecting after a deliberate takeover would kick the other client
	// offline in a loop. The supervisor replaces this client on re-enable.
	c.provider.mu.Lock()
	displaced := c.displaced
	c.provider.mu.Unlock()
	if displaced {
		return errDisplaced
	}
	secret, err := secretbox.Decrypt(c.app.AppSecret)
	if err != nil {
		return errors.New("wecom: cannot decrypt bot secret")
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 10 * time.Second}
	ws, resp, err := dialer.DialContext(parent, c.provider.url, nil)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return fmt.Errorf("wecom: dial: %w", err)
	}
	ws.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(parent)
	s := &connection{ctx: ctx, ws: ws, identity: bridge.ConnectionIdentity(c.app), waiting: make(map[string]chan int)}
	// Close unblocks a reader even when the peer disappears during auth.
	stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
	var reader sync.WaitGroup
	defer func() {
		cancel()
		stop()
		_ = ws.Close()
		reader.Wait()
	}()
	frames := make(chan frame, 32)
	readErr := make(chan error, 1)
	reader.Go(func() {
		err := s.read(frames)
		readErr <- err
		cancel()
	})
	err = s.request(ctx, "aibot_subscribe", "aibot_subscribe_"+uuid.NewString(), map[string]string{"bot_id": c.app.AppID, "secret": secret})
	if err != nil {
		return err
	}
	p := c.provider
	p.mu.Lock()
	p.live[c.app.ID] = s
	close(c.changed)
	c.changed = make(chan struct{})
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if p.live[c.app.ID] == s {
			delete(p.live, c.app.ID)
		}
		close(c.changed)
		c.changed = make(chan struct{})
		p.mu.Unlock()
	}()
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return parent.Err()
			}
			err := <-readErr
			if errors.Is(err, errDisplaced) {
				p.mu.Lock()
				c.displaced = true
				p.mu.Unlock()
			}
			return err
		case <-tick.C:
			if err := s.ping(ctx); err != nil {
				if ctx.Err() != nil {
					continue
				}
				return err
			}
		case f := <-frames:
			msg, ok := s.inbound(c.app.AppID, f)
			if !ok {
				continue
			}
			until := time.Now().Add(c.window)
			if !c.turns.start(msg.ThreadID+":"+msg.ChatID, func() {
				if parent.Err() != nil {
					return
				}
				// The supervisor context survives transport errors, but ends
				// when this bot is stopped or its credentials are replaced.
				turnCtx, done := context.WithCancel(parent)
				defer done()
				reply := &sender{conn: s, reqID: f.Headers.RequestID, streamID: uuid.NewString(), client: c, msg: msg}
				if remaining := time.Until(until); remaining > 0 {
					timer := time.AfterFunc(remaining, func() { reply.endStream(turnCtx, true) })
					defer timer.Stop()
				} else {
					reply.closed = true // the callback expired while queued
				}
				err := c.bridge.HandleInbound(turnCtx, reply, msg)
				if err != nil {
					p.log.Warn("WeCom turn failed", "app_id", c.app.ID, "canceled", turnCtx.Err() != nil)
				}
				reply.endStream(turnCtx, false)
			}) {
				p.log.Warn("WeCom incoming queue full", "app_id", c.app.ID)
			}
		}
	}
}

func (s *connection) read(out chan<- frame) error {
	for {
		var f frame
		if err := s.ws.ReadJSON(&f); err != nil {
			// Never include peer-controlled close text in logs or the UI.
			return errors.New("wecom: WebSocket disconnected")
		}
		switch f.Command {
		case "":
			if f.Code == nil {
				continue
			}
			s.mu.Lock()
			ack := s.waiting[f.Headers.RequestID]
			s.mu.Unlock()
			select {
			case ack <- *f.Code:
			default:
			}
		case "aibot_msg_callback":
			select {
			case out <- f:
			default:
				return errors.New("wecom: callback backlog exceeded")
			}
		case "aibot_event_callback":
			var v struct {
				Event struct {
					Type string `json:"eventtype"`
				} `json:"event"`
			}
			if json.Unmarshal(f.Body, &v) == nil && v.Event.Type == "disconnected_event" {
				return errDisplaced
			}
		}
	}
}

func (s *connection) inbound(bot string, f frame) (bridge.InboundMessage, bool) {
	var b struct {
		ID       string `json:"msgid"`
		BotID    string `json:"aibotid"`
		ChatID   string `json:"chatid"`
		ChatType string `json:"chattype"`
		Type     string `json:"msgtype"`
		From     struct {
			User string `json:"userid"`
		} `json:"from"`
		Text struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if f.Headers.RequestID == "" || json.Unmarshal(f.Body, &b) != nil || b.Type != "text" || b.ID == "" || b.BotID != bot || b.From.User == "" {
		return bridge.InboundMessage{}, false
	}
	var text string
	switch b.ChatType {
	case "single":
		b.ChatID = b.From.User
		text = strings.TrimSpace(b.Text.Content)
	case "group":
		if b.ChatID == "" {
			return bridge.InboundMessage{}, false
		}
		text = groupPrompt(b.Text.Content)
	default:
		return bridge.InboundMessage{}, false
	}
	if text == "" {
		return bridge.InboundMessage{}, false
	}
	return bridge.InboundMessage{ConnectionIdentity: s.identity, Provider: model.ProviderWeCom, AppID: bot, ChatID: b.ChatID, ThreadID: b.ChatType + "-" + s.identity,
		Private: b.ChatType == "single", OpenID: b.From.User, EventID: b.ID, ReceiveIDType: b.ChatType, Text: text}, true
}

var emailAddress = regexp.MustCompile(`[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}`)

// WeCom sends the display name in plain text, without a mention ID.
// Only consume a single leading address. Stop at the first space (including
// U+2005) so later whitespace in the prompt cannot turn prose into a command.
func groupPrompt(raw string) string {
	text := strings.TrimLeftFunc(raw, unicode.IsSpace)
	tail, ok := strings.CutPrefix(text, "@")
	if !ok {
		return strings.TrimSpace(text)
	}
	i := strings.IndexFunc(tail, unicode.IsSpace)
	if i <= 0 || strings.ContainsAny(tail[:i], "@/:：") {
		return strings.TrimSpace(text)
	}
	body := strings.TrimSpace(tail[i:])
	if strings.Contains(body, "@") && strings.Contains(emailAddress.ReplaceAllString(body, ""), "@") {
		// More than one possible addressee. We cannot identify the bot.
		return strings.TrimSpace(text)
	}
	return body
}

// Serialise turns for the same session, including /new. Each waiter has
// only one predecessor and the total number of waiters is capped.
type turnQueue struct {
	mu    sync.Mutex
	tails map[string]chan struct{}
	count int
}

func (q *turnQueue) start(chat string, run func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.count >= 16 {
		return false
	}
	if q.tails == nil {
		q.tails = make(map[string]chan struct{})
	}
	q.count++
	prev := q.tails[chat]
	done := make(chan struct{})
	q.tails[chat] = done
	go func() {
		defer func() {
			q.mu.Lock()
			if q.tails[chat] == done {
				delete(q.tails, chat)
			}
			q.count--
			close(done)
			q.mu.Unlock()
		}()
		if prev != nil {
			<-prev
		}
		run()
	}()
	return true
}
