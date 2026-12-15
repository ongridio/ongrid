package main

import (
	"context"
	"log/slog"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/service/frontierbound"
	"github.com/ongridio/ongrid/internal/pkg/tunnel"
)

// mechopsEventIngester adapts the frontierbound event-priority port
// (FR-205) onto the mechops domain use case.
//
// It exists for the same reason as mechopsTargetHealthSink: frontierbound must
// not import biz/mechops, and the tunnel wire type (tunnel.MechopsEventItem)
// must not leak into the domain. The adapter is also the one place that decides
// "not wired" — it returns a true nil (not a typed nil) so frontierbound skips
// registering push_mechops_events entirely instead of accepting events that go
// nowhere.
type mechopsEventIngester struct {
	svc *bizmechops.Service
	log *slog.Logger
}

// newMechopsEventIngester returns nil when the mechops domain is not wired.
func newMechopsEventIngester(mod *mechopsModule, log *slog.Logger) frontierbound.MechopsEventIngester {
	if mod == nil || mod.domainSvc == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return &mechopsEventIngester{svc: mod.domainSvc, log: log.With(slog.String("comp", "mechops-events"))}
}

// IngestMechopsEvents maps the wire items onto the domain type and applies
// them. The Edge sends event times in milliseconds; a missing/zero ts_ms is
// handed over as now (timeFromMs), which is the same fallback the sample tap
// uses.
func (i *mechopsEventIngester) IngestMechopsEvents(ctx context.Context, edgeID uint64, events []tunnel.MechopsEventItem) (int, error) {
	if i == nil || i.svc == nil {
		return 0, nil
	}
	items := make([]bizmechops.EventItem, 0, len(events))
	for _, ev := range events {
		items = append(items, bizmechops.EventItem{
			ResourceID: ev.ResourceID,
			Source:     ev.Source,
			State:      ev.State,
			Reason:     ev.Reason,
			Ts:         timeFromMs(ev.TsMs),
		})
	}
	return i.svc.IngestMechopsEvents(ctx, edgeID, items)
}
