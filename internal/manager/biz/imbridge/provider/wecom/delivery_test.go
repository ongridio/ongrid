package wecom

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/manager/biz/aiops/chatprotocol"
	bridge "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
)

// runChat detaches the agent from caller cancellation while e.g. waiting
// for approval. Release the turn explicitly to control the delivery order.
type delayedAgent struct {
	*fixture
	release  chan struct{}
	approval bool
}

func (a *delayedAgent) StreamMessage(ctx context.Context, sid, content string, emit chatprotocol.Emit) error {
	if content == "held" {
		if a.approval {
			emit(chatprotocol.Event{Type: chatprotocol.EventApprovalPending, Approval: &chatprotocol.ApprovalPendingEvent{ApprovalID: "approval", Kind: "agent_tool", ToolName: "example"}})
		}
		<-a.release
	}
	return a.fixture.StreamMessage(context.WithoutCancel(ctx), sid, content, emit)
}

func holdTurn(t *testing.T, h *harness, approval bool) func() {
	t.Helper()
	a := &delayedAgent{fixture: h.fixture, release: make(chan struct{}), approval: approval}
	release := sync.OnceFunc(func() { close(a.release) })
	t.Cleanup(release)
	h.client.(*client).bridge = bridge.NewBridge(h.fixture, a, 1, nil)
	return release
}

func streamPart(t *testing.T, ws *websocket.Conn, id string, finish bool) string {
	t.Helper()
	f := read(t, ws)
	require.Equal(t, "aibot_respond_msg", f.Command)
	require.Equal(t, "req-"+id, f.Headers.RequestID)
	var b struct {
		Stream struct {
			Content string
			Finish  bool
		}
	}
	require.NoError(t, json.Unmarshal(f.Body, &b))
	require.Equal(t, finish, b.Stream.Finish)
	ack(t, ws, f.Headers.RequestID, 0)
	return b.Stream.Content
}

func pushedPage(t *testing.T, ws *websocket.Conn, chat string, code int) string {
	t.Helper()
	f := read(t, ws)
	require.Equal(t, "aibot_send_msg", f.Command)
	var b struct {
		ChatID   string
		Markdown struct{ Content string }
	}
	require.NoError(t, json.Unmarshal(f.Body, &b))
	require.Equal(t, chat, b.ChatID)
	require.NotEmpty(t, b.Markdown.Content)
	require.LessOrEqual(t, len(b.Markdown.Content), 4096)
	ack(t, ws, f.Headers.RequestID, code)
	return b.Markdown.Content
}

func TestLateResultWaitsForAuthenticatedSocket(t *testing.T) {
	h := newHarness(t)
	release := holdTurn(t, h, false)
	ws, done := h.connect(t, 0)
	send(t, ws, "slow", "alice", "", "held")
	streamPart(t, ws, "slow", false)
	require.NoError(t, ws.Close())
	require.Error(t, stopped(t, done))
	release()
	// The answer is ready before the next subscription.
	require.Eventually(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.turns == 1
	}, time.Second, time.Millisecond)
	ws, done = h.connect(t, 0)
	require.Equal(t, "1 held", pushedPage(t, ws, "alice", 0))
	ws.Close()
	require.Error(t, stopped(t, done))
}

func TestLateResultChecksCurrentGroupAndMember(t *testing.T) {
	for _, remaining := range []string{"alice", "chat:ops"} {
		t.Run(remaining, func(t *testing.T) {
			h := newHarness(t)
			release := holdTurn(t, h, true)
			ws, done := h.connect(t, 0)
			send(t, ws, "slow", "alice", "ops", "held")
			streamPart(t, ws, "slow", false)
			require.Contains(t, streamPart(t, ws, "slow", true), "ID: approval")
			h.mu.Lock()
			h.app.AllowFrom = remaining
			h.mu.Unlock()
			release()
			// Same-chat ordering makes the next callback a delivery barrier.
			send(t, ws, "barrier", "alice", "ops", "/whoami")
			require.Equal(t, "Chat ID: ops", reply(t, ws, "barrier", false))
			ws.Close()
			require.Error(t, stopped(t, done))
		})
	}
}

func TestReconnectDuringDetachedTurn(t *testing.T) {
	h := newHarness(t)
	release := holdTurn(t, h, false)
	ws, done := h.connect(t, 0)
	send(t, ws, "slow", "alice", "", "held")
	streamPart(t, ws, "slow", false)
	require.NoError(t, ws.Close())
	require.Error(t, stopped(t, done))
	ws, done = h.connect(t, 0)
	// Another chat must work before the stalled turn is released. The next
	// DM must stay behind it even though it arrived on a different socket.
	send(t, ws, "next", "alice", "", "next")
	send(t, ws, "other", "alice", "ops", "other")
	require.Equal(t, "2 other", reply(t, ws, "other", true))
	release()
	require.Equal(t, "1 held", pushedPage(t, ws, "alice", 0))
	require.Equal(t, "1 next", reply(t, ws, "next", true))
	ws.Close()
	require.Error(t, stopped(t, done))
}

func TestResumeAfterRejectedPage(t *testing.T) {
	h := newHarness(t)
	ws, done := h.connect(t, 0)
	var text strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&text, "%05dX", i)
	}
	send(t, ws, "long", "alice", "", text.String())
	full := reply(t, ws, "long", true)
	full += pushedPage(t, ws, "alice", 0)
	rejected := pushedPage(t, ws, "alice", 9999)
	retry := pushedPage(t, ws, "alice", 0)
	require.True(t, retry == rejected, "must resume at first unacknowledged page")
	full += retry
	for len(full) < text.Len()+2 {
		full += pushedPage(t, ws, "alice", 0)
	}
	require.Equal(t, "1 "+text.String(), full)
	send(t, ws, "after", "alice", "", "after")
	require.Equal(t, "1 after", reply(t, ws, "after", true))
	ws.Close()
	require.Error(t, stopped(t, done))
}

func TestLateResultDeliveredAfterStreamWindow(t *testing.T) {
	for _, approval := range []bool{false, true} {
		t.Run(fmt.Sprintf("approval_%t", approval), func(t *testing.T) {
			h := newHarness(t)
			release := holdTurn(t, h, approval)
			h.client.(*client).window = 300 * time.Millisecond
			ws, done := h.connect(t, 0)
			send(t, ws, "late", "alice", "", "held")
			streamPart(t, ws, "late", false)
			if approval {
				require.Contains(t, streamPart(t, ws, "late", true), "ID: approval")
				time.Sleep(350 * time.Millisecond)
			} else {
				require.Contains(t, streamPart(t, ws, "late", true), "另发")
			}
			release()
			require.Equal(t, "1 held", pushedPage(t, ws, "alice", 0))
			send(t, ws, "after", "alice", "", "after")
			require.Equal(t, "1 after", reply(t, ws, "after", true))
			ws.Close()
			require.Error(t, stopped(t, done))
		})
	}
}
