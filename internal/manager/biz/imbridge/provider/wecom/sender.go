package wecom

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	bridge "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
	"github.com/ongridio/ongrid/internal/manager/biz/imbridge/imformat"
	model "github.com/ongridio/ongrid/internal/manager/model/imbridge"
)

const maxStreamBytes = 20480

type sender struct {
	conn            *connection
	client          *client
	msg             bridge.InboundMessage
	reqID, streamID string
	mu              sync.Mutex
	started, closed bool
	last            time.Time
	phase           string
	partial         strings.Builder
	english         bool
	pending         *delivery
}

// A single reply can use both the callback stream and independent pushes.
// Keep the exact unsent suffix for the bridge's final Flush after EventDone.
type delivery struct {
	chatID, text, id string
	pages            []string
}

func (s *sender) respond(ctx context.Context, content string, final bool) error {
	return s.conn.request(ctx, "aibot_respond_msg", s.reqID, map[string]any{
		"msgtype": "stream", "stream": map[string]any{"id": s.streamID, "finish": final, "content": content},
	})
}

// Stream content is a cumulative snapshot. Tool arguments and model
// reasoning are never part of the snapshot. Bound updates per response.
func (s *sender) Progress(ctx context.Context, phase, text, locale string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.reqID == "" || s.conn.ctx.Err() != nil {
		return
	}
	s.english = locale == "en"
	changed := phase != s.phase
	if changed {
		s.partial.Reset()
		s.phase = phase
	}
	if phase == "text" && s.partial.Len()+len(text) <= maxStreamBytes {
		s.partial.WriteString(text)
	}
	if s.started && (time.Since(s.last) < time.Second || (!changed && phase != "text")) {
		return
	}
	content := s.partial.String()
	if content == "" {
		content = "正在分析…"
		if s.english {
			content = "Analyzing…"
		}
		if phase == "tool" {
			content = "正在准备工具调用…"
			if s.english {
				content = "Preparing a tool call…"
			}
		}
	}
	s.started = true
	s.last = time.Now()
	if err := s.respond(ctx, content, false); err != nil {
		// After an ambiguous acknowledgement, don't reuse this req_id.
		// Send the final response through the independent push command.
		s.closed = true
	}
}

func (s *sender) SendText(ctx context.Context, chatID, _, text string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("wecom: empty message")
	}
	if strings.HasPrefix(text, "⚠ 助手执行失败：") {
		text = "⚠ 助手执行失败，请稍后重试。"
	}
	if strings.HasPrefix(text, "⚠ Assistant failed:") {
		text = "⚠ Assistant failed. Please try again."
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	d := s.pending
	if d == nil || d.chatID != chatID || d.text != text {
		d = &delivery{chatID: chatID, text: text, pages: []string{text}}
		stream := s.reqID != "" && !s.closed && s.conn.ctx.Err() == nil
		if len(text) > maxStreamBytes || !stream {
			d.pages = imformat.MarkdownPages(text, func(v string) bool { return len(v) <= 4096 })
		}
		if len(d.pages) == 0 {
			return "", errors.New("wecom: no renderable message")
		}
		s.pending = nil
		s.closed = true
		if stream {
			if err := s.respond(ctx, d.pages[0], true); err != nil {
				return "", err
			}
			d.id = s.streamID
			d.pages = d.pages[1:]
		}
	}
	s.pending = d
	for len(d.pages) > 0 {
		conn := s.conn
		if s.client != nil {
			var err error
			conn, err = s.client.replyConnection(ctx, s.msg)
			if err != nil {
				return "", err
			}
		}
		rid := "aibot_send_msg_" + uuid.NewString()
		if err := conn.request(ctx, "aibot_send_msg", rid, map[string]any{
			"chatid": chatID, "msgtype": "markdown", "markdown": map[string]string{"content": d.pages[0]},
		}); err != nil {
			return "", err
		}
		if d.id == "" {
			d.id = rid
		}
		d.pages = d.pages[1:]
	}
	s.pending = nil
	return d.id, nil
}

// Expiring the callback must not expire the agent turn or its delivery.
// Only close streams we actually started, never answer a denied event.
func (s *sender) endStream(ctx context.Context, pending bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if !s.started || ctx.Err() != nil || s.conn.ctx.Err() != nil {
		return
	}
	text := "本次没有生成回复，请稍后重试。"
	if s.english {
		text = "No reply was generated. Please retry."
	}
	if pending {
		text = "仍在处理，完成后将另发结果。"
		if s.english {
			text = "Still working. The result will arrive in a separate message."
		}
	}
	if err := s.respond(ctx, text, true); err != nil && s.client != nil {
		s.client.provider.log.Warn("WeCom stream close failed", "app_id", s.client.app.ID, "err", err)
	}
}

// Durable approval notifications use the live socket and link to the web
// review page. No text reply is interpreted as a decision.
func (p *Provider) ApprovalSender(app *model.ImApp, target *model.ApprovalTarget, _ string) (bridge.Sender, error) {
	s, err := p.active(app)
	if err != nil {
		return nil, err
	}
	recipient := target.ChatID
	if target.ReceiveIDType == "group" {
		recipient = "chat:" + recipient
	}
	if recipient == "" || !slices.Contains(strings.Split(app.AllowFrom, ","), recipient) {
		return nil, errors.New("wecom: approval destination no longer allowed")
	}
	return &sender{conn: s}, nil
}

// SendGroup is the explicit send_im_message tool path. It must never
// permit arbitrary destinations or treat a DM allowlist entry as a group.
func (p *Provider) SendGroup(ctx context.Context, app *model.ImApp, groupID, text string) error {
	if groupID == "" || !slices.Contains(strings.Split(app.AllowFrom, ","), "chat:"+groupID) {
		return errors.New("wecom: group not allowed")
	}
	s, err := p.active(app)
	if err != nil {
		return err
	}
	_, err = (&sender{conn: s}).SendText(ctx, groupID, "group", text)
	return err
}
