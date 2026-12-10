// Package mechops — notification delivery chain (v0.9 S-4 / FR-503).
//
// The mechops domain mirrors its incidents into the shared alert_* tables, so
// notification must reuse the alert domain's channel resolution, inhibition,
// delivery persistence and senders instead of re-implementing them. This file
// owns only the *orchestration* (the order of those steps) behind
// consumer-defined ports; cmd/ongrid/bootstrap_mechops.go binds the ports to
// the real biz/alert symbols (AGENTS.md: cross-domain coupling enters through
// the assembly point, never through a direct biz→biz import).
package mechops

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/pkg/notify"
)

// IncidentReader loads the mirrored alert_incidents row for one incident id.
// Implemented by data/alert/store.Repo (GetIncidentByID).
type IncidentReader interface {
	GetIncidentByID(ctx context.Context, id uint64) (*alertmodel.Incident, error)
}

// ChannelResolver picks the channels an incident's notification must reach.
// Implemented by biz/alert.DBChannelResolver (severity floor + scope filter +
// per-rule notify_channel_ids pinning).
type ChannelResolver interface {
	ChannelsFor(ctx context.Context, incident *alertmodel.Incident) []*alertmodel.Channel
}

// Inhibitor suppresses an incident's notification when a higher-priority
// incident already covers the same scope. Implemented by
// biz/alert.BuiltinInhibitor.
type Inhibitor interface {
	Suppress(ctx context.Context, incident *alertmodel.Incident) (string, bool)
}

// DeliveryRecorder persists one notification_deliveries row per channel
// attempt and writes the matching notification_sent / notification_failed
// incident event. Implemented by biz/alert.Usecase.
type DeliveryRecorder interface {
	RecordDelivery(ctx context.Context, incidentID, channelID uint64) (uint64, error)
	FinishDelivery(ctx context.Context, deliveryID, incidentID uint64, channelName string, sendErr error, occurredAt time.Time) error
}

// Sender fans one rendered message out through an explicitly-built sender.
// Implemented by notify.Router.
type Sender interface {
	SendVia(ctx context.Context, msg notify.Message, sender notify.Sender) error
}

// SenderBuilder builds the per-channel sender from its stored config.
// Implemented by biz/alert.BuildSenderFromChannel.
type SenderBuilder func(ch *alertmodel.Channel) (notify.Sender, error)

// NotifyChainOptions are the collaborators of the delivery chain. Every field
// is an interface the assembly point satisfies with an existing symbol; nil
// values degrade to "skip that step" so a partially wired binary still pages
// nobody rather than panicking.
type NotifyChainOptions struct {
	Incidents   IncidentReader
	Channels    ChannelResolver
	Inhibitor   Inhibitor
	Deliveries  DeliveryRecorder
	Sender      Sender
	BuildSender SenderBuilder
	Log         *slog.Logger
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
}

// NotifyChain is the mechops NotifyPort implementation (S-4). It deliberately
// does NOT call Usecase.MaybeNotify (whose cooldown / send-policy dampening
// belongs to the alert domain) and does NOT build a label-set dedupe key
// (S-2 — the incident's own dedupe_key is authoritative).
type NotifyChain struct {
	opts NotifyChainOptions
}

// NewNotifyChain builds the chain.
func NewNotifyChain(opts NotifyChainOptions) *NotifyChain {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &NotifyChain{opts: opts}
}

// Notify delivers one incident through the existing notification stack:
//
//	incident row → inhibitor → channels → per-channel (delivery row →
//	sender → finish delivery) → counters
//
// A suppressed incident returns Inhibited=true and sends nothing. A send
// failure is recorded on its delivery row (status=failed) and in a
// notification_failed event, and is never fatal for the other channels.
func (c *NotifyChain) Notify(ctx context.Context, req biz.NotifyRequest) (biz.NotifyResult, error) {
	if c == nil || c.opts.Incidents == nil || req.IncidentID == 0 {
		return biz.NotifyResult{}, nil
	}
	incident, err := c.opts.Incidents.GetIncidentByID(ctx, req.IncidentID)
	if err != nil {
		return biz.NotifyResult{}, fmt.Errorf("mechops: load incident %d for notify: %w", req.IncidentID, err)
	}
	if incident == nil {
		return biz.NotifyResult{}, nil
	}

	// Inhibition first: a suppressed incident must not create delivery rows.
	if c.opts.Inhibitor != nil {
		if reason, suppress := c.opts.Inhibitor.Suppress(ctx, incident); suppress {
			c.opts.Log.Info("mechops: notify inhibited",
				slog.Uint64("incident_id", incident.ID), slog.String("reason", reason))
			return biz.NotifyResult{Inhibited: true, InhibitReason: reason}, nil
		}
	}

	channels := c.channelsFor(ctx, incident)
	if len(channels) == 0 {
		return biz.NotifyResult{}, nil
	}

	msg := renderMechopsMessage(incident, req, c.opts.Now())
	result := biz.NotifyResult{}
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		if len(req.ChannelIDs) > 0 && !channelPinned(ch.ID, req.ChannelIDs) {
			continue
		}
		if err := c.deliver(ctx, incident, ch, msg); err != nil {
			result.Failed++
			continue
		}
		result.Sent++
	}
	return result, nil
}

// channelsFor resolves the channel set, applying the mechops template's
// explicit channel pinning (req.ChannelIDs is applied by the caller since it
// travels with the request, not the incident).
func (c *NotifyChain) channelsFor(ctx context.Context, incident *alertmodel.Incident) []*alertmodel.Channel {
	if c.opts.Channels == nil {
		return nil
	}
	return c.opts.Channels.ChannelsFor(ctx, incident)
}

// deliver performs one channel attempt: record the delivery row, send, then
// finish the row (success or failure). Channels without a persisted row
// (resolver fallbacks carry ID==0) are still sent — there is simply nothing to
// persist a delivery against.
func (c *NotifyChain) deliver(ctx context.Context, incident *alertmodel.Incident, ch *alertmodel.Channel, msg notify.Message) error {
	if c.opts.BuildSender == nil || c.opts.Sender == nil {
		return nil
	}
	sender, buildErr := c.opts.BuildSender(ch)
	if buildErr != nil {
		// The channel row exists but its config is unusable: still record the
		// attempt so the operator sees why nothing arrived.
		c.finishDelivery(ctx, incident, ch, buildErr)
		c.opts.Log.Warn("mechops: build sender failed",
			slog.String("channel", ch.Name), slog.Any("err", buildErr))
		return buildErr
	}
	sendErr := c.opts.Sender.SendVia(ctx, msg, sender)
	c.finishDelivery(ctx, incident, ch, sendErr)
	if sendErr != nil {
		c.opts.Log.Warn("mechops: channel send failed",
			slog.String("channel", ch.Name), slog.Any("err", sendErr))
	}
	return sendErr
}

// finishDelivery records the pending row (when the channel is persisted) and
// transitions it, which also writes the notification_sent / notification_failed
// event into the incident timeline.
func (c *NotifyChain) finishDelivery(ctx context.Context, incident *alertmodel.Incident, ch *alertmodel.Channel, sendErr error) {
	if c.opts.Deliveries == nil || ch.ID == 0 {
		return
	}
	deliveryID, err := c.opts.Deliveries.RecordDelivery(ctx, incident.ID, ch.ID)
	if err != nil {
		c.opts.Log.Warn("mechops: record delivery failed",
			slog.Uint64("incident_id", incident.ID), slog.String("channel", ch.Name), slog.Any("err", err))
		return
	}
	if err := c.opts.Deliveries.FinishDelivery(ctx, deliveryID, incident.ID, ch.Name, sendErr, c.opts.Now()); err != nil {
		c.opts.Log.Warn("mechops: finish delivery failed",
			slog.Uint64("delivery_id", deliveryID), slog.Any("err", err))
	}
}

// renderMechopsMessage renders the outbound message from the *incident*, not
// from the raw request body: subject/对象/等级/详情 all come from persisted
// state so a notification always describes what the incident actually is.
// The rule's own summary is used as the detail line when the incident has none.
func renderMechopsMessage(incident *alertmodel.Incident, req biz.NotifyRequest, now time.Time) notify.Message {
	title := firstNonEmpty(incident.RuleName, incident.Title, incident.Rule, req.RuleName, req.RuleKey)
	level := firstNonEmpty(req.LevelCode, incidentLabel(incident, "mechops_level"))
	resourceName := strings.TrimSpace(req.ResourceName)
	resourceLabel := incidentLabel(incident, "resource_id")
	if resourceName == "" && resourceLabel != "" {
		resourceName = "资源 #" + resourceLabel
	}
	detail := firstNonEmpty(incident.Summary, incident.Description, req.Summary, req.Body)

	var body strings.Builder
	writeLine := func(label, value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		body.WriteString(label)
		body.WriteString(": ")
		body.WriteString(strings.TrimSpace(value))
		body.WriteString("\n")
	}
	writeLine("对象", resourceName)
	if level != "" {
		writeLine("等级", level+" ("+firstNonEmpty(incident.Severity, req.Severity)+")")
	} else {
		writeLine("等级", firstNonEmpty(incident.Severity, req.Severity))
	}
	writeLine("规则", firstNonEmpty(incident.RuleName, req.RuleName, incident.Rule))
	writeLine("详情", detail)
	if !incident.FirstFiredAt.IsZero() {
		writeLine("首报", incident.FirstFiredAt.Local().Format("2006-01-02 15:04:05"))
	}
	writeLine("处置", fmt.Sprintf("/v1/mechops/alerts/%d", incident.ID))

	subject := "【机电运维】" + title
	if level != "" {
		subject = fmt.Sprintf("【机电运维·%s】%s", level, title)
	}

	labels := map[string]string{
		"rule":        incident.Rule,
		"incident_id": strconv.FormatUint(incident.ID, 10),
	}
	if resourceLabel != "" {
		labels["resource_id"] = resourceLabel
	}
	if level != "" {
		labels["mechops_level"] = level
	}
	// Copy only the bounded, rule-provided hint labels onto the message; the
	// incident's own identity labels above always win.
	for key, value := range req.Labels {
		if _, exists := labels[key]; exists {
			continue
		}
		labels[key] = value
	}

	severity := notify.Severity(incident.Severity)
	if severity == "" {
		severity = notify.Severity(req.Severity)
	}
	if severity == "" {
		severity = notify.SeverityWarning
	}

	return notify.Message{
		Subject:    subject,
		Body:       strings.TrimRight(body.String(), "\n"),
		Severity:   severity,
		Source:     "mechops",
		DedupeKey:  incident.DedupeKey,
		Labels:     labels,
		OccurredAt: pickOccurredAt(incident, now),
	}
}

// pickOccurredAt prefers the incident's first firing time so a retry renders
// the same timestamp as the original message.
func pickOccurredAt(incident *alertmodel.Incident, now time.Time) time.Time {
	if incident != nil && !incident.FirstFiredAt.IsZero() {
		return incident.FirstFiredAt
	}
	return now
}

// incidentLabel decodes one label out of the incident's labels blob.
func incidentLabel(incident *alertmodel.Incident, key string) string {
	if incident == nil || strings.TrimSpace(incident.LabelsJSON) == "" {
		return ""
	}
	labels, err := incident.Labels()
	if err != nil || labels == nil {
		return ""
	}
	return strings.TrimSpace(labels[key])
}

// channelPinned reports whether a channel id is in the template's pinned set.
func channelPinned(id uint64, ids []uint64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// firstNonEmpty returns the first non-blank candidate.
func firstNonEmpty(candidates ...string) string {
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) != "" {
			return strings.TrimSpace(candidate)
		}
	}
	return ""
}
