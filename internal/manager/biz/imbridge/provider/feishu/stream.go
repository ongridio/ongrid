package feishu

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	bizbridge "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
	"github.com/ongridio/ongrid/internal/manager/biz/imbridge/imformat"
	model "github.com/ongridio/ongrid/internal/manager/model/imbridge"
)

// StreamClient is the long-connection variant of the Feishu provider
// manager dials out to Feishu's WebSocket-based event
// service via the official larksuite/oapi-sdk-go ws.Client; events
// land via the dispatcher and are bridged into the agent runtime.
// No public webhook URL is required.
type StreamClient struct {
	bots   BotIDs
	app    *model.ImApp
	bridge *bizbridge.Bridge
	log    *slog.Logger
}

// NewStreamClient builds a Feishu stream client for one ImApp row.
func NewStreamClient(app *model.ImApp, bridge *bizbridge.Bridge, log *slog.Logger) *StreamClient {
	if log == nil {
		log = slog.Default()
	}
	return &StreamClient{app: app, bridge: bridge, log: log.With(slog.String("provider", "feishu"), slog.Uint64("im_app_id", app.ID))}
}

// ProviderName satisfies bizbridge.StreamClient.
func (c *StreamClient) ProviderName() string { return "feishu" }

// Run dials the long-connection and blocks until ctx is cancelled or
// the SDK gives up after exhausting its own reconnect budget. The
// imbridge.StreamSupervisor adds an outer reconnect-with-backoff loop
// so we don't have to handle terminal connection failures here.
func (c *StreamClient) Run(ctx context.Context) error {
	disp := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(_ context.Context, ev *larkim.P2MessageReceiveV1) error {
			return c.onMessage(ev)
		})
	disp.OnP2CardActionTrigger(c.onCard)
	wsClient := larkws.NewClient(c.app.AppID, c.app.AppSecret,
		larkws.WithEventHandler(disp),
		larkws.WithAutoReconnect(true),
	)
	c.log.Info("starting feishu long-connection")
	return wsClient.Start(ctx)
}

// ParseMessage extracts the common text and routing fields from stream
// and webhook deliveries. Approval identity stays with the stream adapter.
func ParseMessage(event *larkim.P2MessageReceiveV1Data) (bizbridge.InboundMessage, bool) {
	var in bizbridge.InboundMessage
	if event == nil || event.Message == nil {
		return in, false
	}
	msg := event.Message
	if msg.MessageType == nil || *msg.MessageType != "text" || msg.ChatId == nil || *msg.ChatId == "" || msg.Content == nil {
		return in, false
	}
	var content struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(*msg.Content), &content) != nil || content.Text == "" {
		return in, false
	}
	in.Provider = model.ProviderFeishu
	in.ChatID = *msg.ChatId
	in.ReceiveIDType = "chat_id"
	in.Text = content.Text
	in.Private = msg.ChatType != nil && *msg.ChatType == "p2p"
	if msg.RootId != nil {
		in.ThreadID = *msg.RootId
	}
	if event.Sender != nil && event.Sender.SenderId != nil && event.Sender.SenderId.OpenId != nil {
		in.OpenID = *event.Sender.SenderId.OpenId
	}
	return in, true
}

func (c *StreamClient) onMessage(ev *larkim.P2MessageReceiveV1) error {
	if ev == nil {
		return nil
	}
	in, ok := ParseMessage(ev.Event)
	if !ok {
		return nil
	}
	in.AppID = c.app.AppID
	in.ConnectionIdentity = bizbridge.ConnectionIdentity(c.app)
	in.Subject.User = in.OpenID
	if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
		in.EventID = ev.EventV2Base.Header.EventID
		in.Subject.Scope = ev.EventV2Base.Header.TenantKey
	}
	sender := senderAdapter{client: NewClient(c.app.AppID, c.app.AppSecret)}

	// Detach context: the SDK passes a ctx that cancels when the
	// callback returns. Agent runs need to outlive that — copy
	// values that matter (none today; logger is bound on c) and use
	// Background. Supervisor cancellation comes through c via
	// wsClient.Start ctx instead.
	go func() {
		ctx := context.Background()
		in.Text = c.bots.MessageText(ctx, sender.client, ev.Event.Message, in.Text)
		if err := c.bridge.HandleInbound(ctx, sender, in); err != nil {
			c.log.Warn("feishu bridge handle_inbound failed", slog.Any("err", err))
		}
	}()
	return nil
}

// senderAdapter wraps Client to satisfy bizbridge.Sender.
type senderAdapter struct {
	threadID string
	chatID   string
	client   *Client
}

func (s senderAdapter) SendText(ctx context.Context, receiveID, receiveIDType, text string) (string, error) {
	return s.client.SendText(ctx, receiveID, receiveIDType, text)
}

func (s senderAdapter) EditText(ctx context.Context, messageID, text string) error {
	return s.client.EditText(ctx, messageID, text)
}

// NewStreamFactory returns a bizbridge.StreamClientFactory that the
// supervisor can register for the "feishu" provider. main.go calls
// this once at boot.
func NewStreamFactory(log *slog.Logger) bizbridge.StreamClientFactory {
	return func(app *model.ImApp, bridge *bizbridge.Bridge) (bizbridge.StreamClient, error) {
		return NewStreamClient(app, bridge, log), nil
	}
}

func (s senderAdapter) SplitText(text string) []string {
	return imformat.MarkdownPages(text, func(page string) bool { return len(page) <= 3000 })
}

// NewApprovalSender restores outbound access using the current app credentials.
func NewApprovalSender(app *model.ImApp, target *model.ApprovalTarget, _ string) (bizbridge.Sender, error) {
	return senderAdapter{client: NewClient(app.AppID, app.AppSecret), chatID: target.ChatID, threadID: target.PlatformThreadID}, nil
}
