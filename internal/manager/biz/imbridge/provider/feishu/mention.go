package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// BotIDs caches only the bot's open ID. Stream and webhook handlers each
// own a cache and may handle concurrent callbacks for the same app.
type BotIDs struct {
	mu   sync.Mutex
	apps map[string]*botID
}

type botID struct {
	mu         sync.Mutex
	openID     string
	retryAfter time.Time
}

var mentionKey = regexp.MustCompile("^@_user_[0-9]+")

// MessageText strips the leading placeholder only when its open ID matches
// this app. A group event can mention a human or another bot instead.
func (ids *BotIDs) MessageText(ctx context.Context, client *Client, msg *larkim.EventMessage, raw string) string {
	if msg == nil || msg.ChatType == nil || *msg.ChatType != "group" || len(msg.Mentions) == 0 {
		return raw
	}
	text := strings.TrimSpace(raw)
	key := mentionKey.FindString(text)
	if key == "" {
		return raw
	}
	for _, m := range msg.Mentions {
		if m == nil || m.Key == nil || *m.Key != key || m.Id == nil || m.Id.OpenId == nil || *m.Id.OpenId == "" {
			continue
		}
		if m.MentionedType != nil && *m.MentionedType == "user" {
			return raw
		}
		if *m.Id.OpenId == ids.lookup(ctx, client) {
			return strings.TrimSpace(text[len(key):])
		}
		return raw
	}
	return raw
}

func (ids *BotIDs) lookup(ctx context.Context, client *Client) string {
	ids.mu.Lock()
	entry := ids.apps[client.appID]
	if entry == nil {
		// Bound historical entries when webhook apps are removed.
		if ids.apps == nil {
			ids.apps = make(map[string]*botID)
		}
		if len(ids.apps) >= 128 {
			for appID := range ids.apps {
				delete(ids.apps, appID)
				break
			}
		}
		entry = &botID{}
		ids.apps[client.appID] = entry
	}
	ids.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.openID != "" || time.Now().Before(entry.retryAfter) {
		return entry.openID
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	id, err := client.botOpenID(ctx)
	if err != nil {
		// Token endpoint errors can contain response bodies.
		slog.WarnContext(ctx, "feishu bot identity unavailable, keeping original message")
		entry.retryAfter = time.Now().Add(time.Minute)
		return ""
	}
	entry.openID = id
	return id
}

func (c *Client) botOpenID(ctx context.Context) (string, error) {
	token, err := c.tenantAccessToken(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/open-apis/bot/v3/info", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		Code int `json:"code"`
		Bot  struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&result) != nil || result.Code != 0 || result.Bot.OpenID == "" {
		return "", errors.New("feishu: invalid bot info response")
	}
	return result.Bot.OpenID, nil
}
