package imbridge

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	model "github.com/ongridio/ongrid/internal/manager/model/imbridge"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/secretbox"
)

// The same allow_from column holds exact member IDs and chat:<group ID>.
// An empty list allows discovery only. No wildcard or implicit group access.
func (in *AppInput) prepareWeCom() error {
	if in.Mode != model.ModeStream {
		return fmt.Errorf("%w: WeCom requires stream mode", errs.ErrInvalid)
	}
	in.AppID = strings.TrimSpace(in.AppID)
	if !validWeComID(in.AppID) || in.VerifyToken != "" || in.EncryptKey != "" || in.ApprovalTemplateID != "" {
		return fmt.Errorf("%w: expected WeCom long connection Bot ID and Secret", errs.ErrInvalid)
	}
	entries := strings.FieldsFunc(in.AllowFrom, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' })
	for _, entry := range entries {
		if !validWeComID(strings.TrimPrefix(entry, "chat:")) {
			return fmt.Errorf("%w: expected WeCom member ID or chat:<group ID>", errs.ErrInvalid)
		}
	}
	in.AllowFrom = strings.Join(entries, ",")
	if secret := strings.TrimSpace(in.AppSecret); secret != "" {
		if secretbox.KeyIsWeak() {
			return fmt.Errorf("%w: configure ONGRID_SECRET_KEY or a strong ONGRID_JWT_SECRET before saving a WeCom bot", errs.ErrInvalid)
		}
		sealed, err := secretbox.Encrypt(secret)
		if err != nil {
			return fmt.Errorf("protect WeCom credentials: %w", err)
		}
		in.AppSecret = sealed
	}
	return nil
}

func validWeComID(id string) bool {
	return id != "" && len(id) <= 128 && !strings.ContainsAny(id, "*,:;") && strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// Recheck the current DB row on every message, even before the supervisor
// reconciles a disabled app, rotated secret or revoked membership.
func checkWeCom(ctx context.Context, app *model.ImApp, sender Sender, msg InboundMessage) (bool, error) {
	if app.Mode != model.ModeStream || msg.ConnectionIdentity != ConnectionIdentity(app) ||
		!validWeComID(msg.OpenID) || !validWeComID(msg.ChatID) {
		return false, nil
	}
	if strings.TrimSpace(msg.Text) == "/whoami" {
		info := "User ID: " + msg.OpenID
		if !msg.Private {
			info = "Chat ID: " + msg.ChatID
		}
		_, err := sender.SendText(ctx, msg.ChatID, msg.ReceiveIDType, info)
		return false, err
	}
	return weComAllowed(app, msg), nil
}

func weComAllowed(app *model.ImApp, msg InboundMessage) bool {
	userOK, groupOK := false, msg.Private
	for _, entry := range strings.Split(app.AllowFrom, ",") {
		userOK = userOK || entry == msg.OpenID
		groupOK = groupOK || entry == "chat:"+msg.ChatID
	}
	return userOK && groupOK
}

// CheckWeComDelivery revalidates a late reply against the original bot and
// sender. A reconnect can outlive an access change or credential rotation.
func (b *Bridge) CheckWeComDelivery(ctx context.Context, appID uint64, msg InboundMessage) error {
	app, err := b.repo.GetAppByAppID(ctx, model.ProviderWeCom, msg.AppID)
	if err != nil {
		return fmt.Errorf("reload WeCom bot: %w", err)
	}
	if app.ID != appID || !app.Enabled || app.Mode != model.ModeStream ||
		msg.ConnectionIdentity != ConnectionIdentity(app) || !weComAllowed(app, msg) {
		return fmt.Errorf("wecom: reply destination no longer allowed")
	}
	return nil
}
