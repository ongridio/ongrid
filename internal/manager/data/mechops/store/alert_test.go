package store

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestIncidentUpsertAndFailClosedDomainList(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	// The mechops domain never owns the alert_* tables: they are created by
	// the alert module's own migrator. The test schema mirrors that split.
	if err := db.AutoMigrate(
		&alertmodel.Incident{}, &alertmodel.Event{}, &alertmodel.Silence{},
		&alertmodel.Rule{}, &alertmodel.Channel{}, &alertmodel.Delivery{},
	); err != nil {
		t.Fatalf("alert schema: %v", err)
	}
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	res := &mechops.Resource{
		ResourceCode: "CAM-G3-0001", Name: "服务区枪机", ResourceType: "camera",
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "G3", Dom: "dom:1",
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(ctx, res); err != nil {
		t.Fatalf("create resource: %v", err)
	}

	fired := time.Now()
	batch := []*biz.IncidentUpsert{{
		DedupeKey:   biz.DedupeKey("mechops_cam_offline", res.ID),
		RuleKey:     "mechops_cam_offline",
		RuleName:    "摄像机离线",
		Severity:    "critical",
		LevelCode:   "P2",
		ResourceID:  res.ID,
		Title:       "摄像机离线",
		Summary:     "取流失败",
		LabelsJSON:  `{"resource_id":"` + uitoa(res.ID) + `","mechops_level":"P2"}`,
		Annotations: "{}",
		FiredAt:     fired,
	}}
	writes, err := repo.UpsertIncidents(ctx, batch)
	if err != nil {
		t.Fatalf("upsert incidents: %v", err)
	}
	if len(writes) != 1 || !writes[0].Created {
		t.Fatalf("first upsert must create: %+v", writes)
	}
	incidentID := writes[0].Row.ID

	// Second round on an open incident: no new incident, event_count bumps.
	writes, err = repo.UpsertIncidents(ctx, batch)
	if err != nil {
		t.Fatalf("upsert again: %v", err)
	}
	if writes[0].Created {
		t.Fatal("steady-state hit must not create a new incident")
	}
	if writes[0].Row.EventCount != 2 {
		t.Fatalf("event_count = %d, want 2", writes[0].Row.EventCount)
	}

	// fail-closed: no scope row yet → invisible for every domain.
	rows, total, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Domains: []string{"dom:1"},
	})
	if err != nil {
		t.Fatalf("list incidents: %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("unprojected incident leaked: total=%d rows=%d", total, len(rows))
	}

	if err := repo.UpsertScope(ctx, []*mechops.AlertScope{{
		IncidentID: incidentID, Dom: "dom:1", SectionCode: "G3", SiteCode: "SITE-1",
		PrimaryResourceID: res.ID, ResourceType: "camera", LevelCode: "P2",
		Priority: 2, Status: "open", FirstFiredAt: &fired,
	}}); err != nil {
		t.Fatalf("upsert scope: %v", err)
	}

	rows, total, err = repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Domains: []string{"dom:1"},
	})
	if err != nil {
		t.Fatalf("list incidents after projection: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("projected incident missing: total=%d rows=%d", total, len(rows))
	}

	// Another domain must still see nothing.
	_, totalOther, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, Domains: []string{"dom:2"},
	})
	if err != nil {
		t.Fatalf("list other domain: %v", err)
	}
	if totalOther != 0 {
		t.Fatalf("cross-domain leak: total=%d", totalOther)
	}

	// Resolving from the evaluator diff must flip the status exactly once.
	resolved, err := repo.ResolveByDedupeKey(ctx, batch[0].DedupeKey, time.Now())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved == nil || resolved.Status != "resolved" {
		t.Fatalf("resolve result = %+v", resolved)
	}
	again, err := repo.ResolveByDedupeKey(ctx, batch[0].DedupeKey, time.Now())
	if err != nil {
		t.Fatalf("resolve twice: %v", err)
	}
	if again != nil {
		t.Fatal("an already-resolved incident must not resolve twice")
	}
}
