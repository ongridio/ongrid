package store

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type spareDiscontinuedFixture struct {
	db   *gorm.DB
	repo *Repo
	ctx  context.Context
}

func newSpareDiscontinuedFixture(t *testing.T) *spareDiscontinuedFixture {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &spareDiscontinuedFixture{db: db, repo: New(db), ctx: context.Background()}
}

func (f *spareDiscontinuedFixture) newPart(t *testing.T, code string, enabled bool) *mechops.SparePart {
	t.Helper()
	p := &mechops.SparePart{PartCode: code, Name: code, Unit: "个", Enabled: enabled}
	if err := f.repo.CreatePart(f.ctx, p); err != nil {
		t.Fatalf("create part %s: %v", code, err)
	}
	return p
}

func (f *spareDiscontinuedFixture) discontinue(t *testing.T, part *mechops.SparePart) {
	t.Helper()
	if _, err := f.repo.DiscontinuePart(f.ctx, part.ID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("discontinue %s: %v", part.PartCode, err)
	}
}

func (f *spareDiscontinuedFixture) newResource(t *testing.T, code, rtype, subtype, site, section, dom, lifecycle string) *mechops.Resource {
	t.Helper()
	if lifecycle == "" {
		lifecycle = mechops.LifecycleInService
	}
	r := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: rtype, Subtype: subtype,
		SiteID: 1, SiteCode: site, SectionCode: section, Dom: dom,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LifecycleState: lifecycle, LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := f.repo.CreateResource(f.ctx, r); err != nil {
		t.Fatalf("create resource %s: %v", code, err)
	}
	return r
}

func (f *spareDiscontinuedFixture) newBinding(t *testing.T, partID uint64, rtype, subtype, fault string) {
	t.Helper()
	if err := f.repo.CreateBinding(f.ctx, &mechops.SpareFaultBinding{
		SparePartID: partID, ResourceType: rtype, Subtype: subtype,
		FaultCode: fault, QtyPerRepair: 1,
	}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
}

// 停产备件 + 绑定 + 在役资源 → 一条，且每个标签字段都来自正确的行。
func TestSpareDiscontinuedSeriesIncludesAffectedInServiceResource(t *testing.T) {
	t.Parallel()
	f := newSpareDiscontinuedFixture(t)
	part := f.newPart(t, "SD-001", true)
	f.discontinue(t, part)
	f.newBinding(t, part.ID, "camera", "dome", "camera_offline")
	res := f.newResource(t, "CAM-1", "camera", "dome", "SITE-9", "SEC-9", "dom:1", mechops.LifecycleInService)

	rows, err := f.repo.SpareDiscontinuedSeries(f.ctx)
	if err != nil {
		t.Fatalf("SpareDiscontinuedSeries: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1: %+v", len(rows), rows)
	}
	want := bizmechops.SpareDiscontinuedSeries{
		ResourceID: res.ID, ResourceType: "camera", SiteCode: "SITE-9", SectionCode: "SEC-9",
		PartID: part.ID, PartCode: "SD-001",
	}
	if rows[0] != want {
		t.Fatalf("row = %+v, want %+v", rows[0], want)
	}
}

// 未停产 / 已禁用 / 已软删的备件都不该出序列；软删绑定也不算绑定。
func TestSpareDiscontinuedSeriesExcludesIneligibleParts(t *testing.T) {
	t.Parallel()
	f := newSpareDiscontinuedFixture(t)
	f.newResource(t, "CAM-1", "camera", "dome", "SITE-9", "SEC-9", "dom:1", mechops.LifecycleInService)

	// 未停产（启用、未删，但 discontinued_at IS NULL）。
	active := f.newPart(t, "SD-ACTIVE", true)
	f.newBinding(t, active.ID, "camera", "dome", "camera_offline")

	// 已停产但 enabled=false。
	disabled := f.newPart(t, "SD-DISABLED", false)
	f.discontinue(t, disabled)
	f.newBinding(t, disabled.ID, "camera", "dome", "camera_offline")

	// 已停产但被软删。
	deleted := f.newPart(t, "SD-DELETED", true)
	f.discontinue(t, deleted)
	f.newBinding(t, deleted.ID, "camera", "dome", "camera_offline")
	if err := f.db.Delete(&mechops.SparePart{}, deleted.ID).Error; err != nil {
		t.Fatalf("soft delete part: %v", err)
	}

	// 已停产，但唯一的绑定被软删。
	unbound := f.newPart(t, "SD-UNBOUND", true)
	f.discontinue(t, unbound)
	f.newBinding(t, unbound.ID, "camera", "dome", "camera_offline")
	var binding mechops.SpareFaultBinding
	if err := f.db.Where("spare_part_id = ? AND delete_marker = 0", unbound.ID).First(&binding).Error; err != nil {
		t.Fatalf("load binding: %v", err)
	}
	if err := f.repo.DeleteBinding(f.ctx, unbound.ID, binding.ID); err != nil {
		t.Fatalf("delete binding: %v", err)
	}

	rows, err := f.repo.SpareDiscontinuedSeries(f.ctx)
	if err != nil {
		t.Fatalf("SpareDiscontinuedSeries: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %+v, want empty (only discontinued+enabled+live parts with live bindings)", rows)
	}
}

// retired 资源与软删资源都不算在役。
func TestSpareDiscontinuedSeriesExcludesRetiredAndDeletedResources(t *testing.T) {
	t.Parallel()
	f := newSpareDiscontinuedFixture(t)
	part := f.newPart(t, "SD-002", true)
	f.discontinue(t, part)
	f.newBinding(t, part.ID, "camera", "dome", "camera_offline")

	f.newResource(t, "CAM-RETIRED", "camera", "dome", "S1", "SEC1", "dom:1", mechops.LifecycleRetired)
	gone := f.newResource(t, "CAM-GONE", "camera", "dome", "S1", "SEC1", "dom:1", mechops.LifecycleInService)
	if err := f.repo.DeleteResource(f.ctx, gone.ID); err != nil {
		t.Fatalf("delete resource: %v", err)
	}
	// 一台正常在役资源作为阳性对照，否则上面的空集可能只是"整条 SQL 没匹配上"。
	live := f.newResource(t, "CAM-LIVE", "camera", "dome", "S1", "SEC1", "dom:1", mechops.LifecycleInService)

	rows, err := f.repo.SpareDiscontinuedSeries(f.ctx)
	if err != nil {
		t.Fatalf("SpareDiscontinuedSeries: %v", err)
	}
	if len(rows) != 1 || rows[0].ResourceID != live.ID {
		t.Fatalf("rows = %+v, want only live resource %d", rows, live.ID)
	}
}

// subtype 规则、通用绑定（空 subtype）、多绑定去重与稳定排序。
func TestSpareDiscontinuedSeriesSubtypeDedupeAndOrder(t *testing.T) {
	t.Parallel()
	f := newSpareDiscontinuedFixture(t)
	domeRes := f.newResource(t, "CAM-DOME", "camera", "dome", "S1", "SEC1", "dom:1", mechops.LifecycleInService)
	bulletRes := f.newResource(t, "CAM-BULLET", "camera", "bullet", "S1", "SEC1", "dom:1", mechops.LifecycleInService)
	// 不同类型、同 subtype 不匹配。
	f.newResource(t, "SRV-1", "server", "dome", "S1", "SEC1", "dom:1", mechops.LifecycleInService)

	// p1：只绑 dome，且对同一资源登记两个故障码 → 仍只出一条。
	p1 := f.newPart(t, "SD-DOME", true)
	f.discontinue(t, p1)
	f.newBinding(t, p1.ID, "camera", "dome", "camera_offline")
	f.newBinding(t, p1.ID, "camera", "dome", "camera_power")

	// p2：通用绑定（subtype 空）→ 匹配该类型全部子类型。
	p2 := f.newPart(t, "SD-GENERIC", true)
	f.discontinue(t, p2)
	f.newBinding(t, p2.ID, "camera", "", "camera_offline")

	rows, err := f.repo.SpareDiscontinuedSeries(f.ctx)
	if err != nil {
		t.Fatalf("SpareDiscontinuedSeries: %v", err)
	}
	want := []bizmechops.SpareDiscontinuedSeries{
		{ResourceID: domeRes.ID, ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC1", PartID: p1.ID, PartCode: "SD-DOME"},
		{ResourceID: domeRes.ID, ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC1", PartID: p2.ID, PartCode: "SD-GENERIC"},
		{ResourceID: bulletRes.ID, ResourceType: "camera", SiteCode: "S1", SectionCode: "SEC1", PartID: p2.ID, PartCode: "SD-GENERIC"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %+v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("row[%d] = %+v, want %+v", i, rows[i], want[i])
		}
	}
}
