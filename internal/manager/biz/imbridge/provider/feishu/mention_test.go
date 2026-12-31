package feishu

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/require"
)

func TestGroupMessageText(t *testing.T) {
	var event larkim.P2MessageReceiveV1Data
	require.NoError(t, json.Unmarshal([]byte(`{
		"sender":{"sender_id":{"open_id":"ou_sender"}},
		"message":{
			"chat_id":"oc_room","chat_type":"group","root_id":"om_root",
			"message_type":"text","content":"{\"text\":\"@_user_1 /new\"}",
			"mentions":[
				{"key":"@_user_2","id":{"open_id":"ou_member"},"mentioned_type":"user"},
				{"key":"@_user_1","id":{"open_id":"ou_bot"}},
				{"key":"@_user_3","id":{"open_id":"ou_other"},"mentioned_type":"bot"}
			]
		}
	}`), &event))
	in, ok := ParseMessage(&event)
	require.True(t, ok)
	require.Equal(t, "oc_room", in.ChatID)
	require.Equal(t, "om_root", in.ThreadID)
	require.Equal(t, "ou_sender", in.OpenID)
	require.False(t, in.Private)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"token","expire":7200}`)
		case "/open-apis/bot/v3/info":
			if r.Header.Get("Authorization") != "Bearer token" || r.Method != http.MethodGet {
				t.Errorf("unexpected bot info request")
			}
			if calls.Add(1) > 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"code":0,"bot":{"open_id":"ou_bot"}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	var bots BotIDs
	client := NewClient("app", "secret", WithBaseURL(srv.URL))
	msg := event.Message
	p2p := *msg
	private := "p2p"
	p2p.ChatType = &private
	require.Equal(t, in.Text, bots.MessageText(t.Context(), client, &p2p, in.Text))
	for _, raw := range []string{"@_user_2 /new", "@_user_10 /new", "check @_user_1", "@ops hello"} {
		require.Equal(t, raw, bots.MessageText(t.Context(), client, msg, raw))
	}
	require.Zero(t, calls.Load())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got := bots.MessageText(t.Context(), client, msg, in.Text); got != "/new" {
				t.Errorf("addressed command = %q", got)
			}
		})
	}
	wg.Wait()
	require.Equal(t, "ask @_user_2", bots.MessageText(t.Context(), client, msg, " @_user_1\nask @_user_2"))
	require.Equal(t, "@_user_3 /new", bots.MessageText(t.Context(), client, msg, "@_user_3 /new"))
	require.Empty(t, bots.MessageText(t.Context(), client, msg, "@_user_1"))
	require.EqualValues(t, 1, calls.Load())

	// A second app must verify its own identity. Keep the text on failure
	// without making another call for each message during the cooldown.
	other := NewClient("other", "secret", WithBaseURL(srv.URL))
	for range 2 {
		require.Equal(t, in.Text, bots.MessageText(t.Context(), other, msg, in.Text))
	}
	require.EqualValues(t, 2, calls.Load())
}
