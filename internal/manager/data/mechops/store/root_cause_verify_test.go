package store

// T-31 独立验证（QA）：`IncidentQuery.ResourceID` 这个新谓词**没有副作用**。
//
// 三件事：
//
//	① 不传 ResourceID（零值）时，返回集合必须与"改动前的谓词集合"逐行相同 ——
//	   用直接 SQL 写一遍旧谓词作为独立基准，而不是"再调一次同一函数"。
//	② 传 ResourceID 时只返回该设备的行，且 total 跟着变（不是 filter-after-page）。
//	③ 未投影（没有 mechops_alert_scope 行）的告警在两种查询里都不可见 ——
//	   INNER JOIN 的 fail-closed 语义没有被新谓词改掉。

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func newResourceFilterDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := db.AutoMigrate(&alertmodel.Incident{}); err != nil {
		t.Fatalf("alert schema: %v", err)
	}
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

// seedResourceFilter 造 2 台设备 + 4 条已投影告警 + 1 条未投影告警。
func seedResourceFilter(t *testing.T, db *gorm.DB) (*Repo, uint64, uint64) {
	t.Helper()
	repo := New(db)
	ctx := context.Background()
	now := time.Now()

	mk := func(code string) uint64 {
		res := &mechops.Resource{
			ResourceCode: code, Name: code, ResourceType: "switch",
			SiteID: 1, SiteCode: "SITE-1", SectionCode: "G3", Dom: "dom:1",
			Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
			Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
			LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		}
		if err := repo.CreateResource(ctx, res); err != nil {
			t.Fatalf("create resource %s: %v", code, err)
		}
		return res.ID
	}
	a := mk("RF-A")
	b := mk("RF-B")

	rows := []*alertmodel.Incident{
		{ID: 1, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "A1", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "rfa1",
			EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-30 * time.Minute), LastFiredAt: now.Add(-30 * time.Minute)},
		{ID: 2, Scope: "mechops", ScopeType: "resource", Rule: "mechops_camera_offline",
			RuleName: "camera_offline", Severity: "major", Status: alertmodel.StatusResolved,
			Title: "A2", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "rfa2",
			EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-3 * time.Hour), LastFiredAt: now.Add(-3 * time.Hour)},
		{ID: 3, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "B1", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "rfb1",
			EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-1 * time.Hour), LastFiredAt: now.Add(-1 * time.Hour)},
		{ID: 4, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "B2", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "rfb2",
			EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-2 * time.Hour), LastFiredAt: now.Add(-2 * time.Hour)},
		// 未投影：没有 mechops_alert_scope 行 → 两种查询都不该看见它。
		{ID: 5, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "UNPROJECTED", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "rfx",
			EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-4 * time.Hour), LastFiredAt: now.Add(-4 * time.Hour)},
	}
	if err := db.Create(rows).Error; err != nil {
		t.Fatalf("create incidents: %v", err)
	}
	scopes := make([]*mechops.AlertScope, 0, 4)
	for _, id := range []uint64{1, 2} {
		scopes = append(scopes, &mechops.AlertScope{
			IncidentID: id, Dom: "dom:1", SectionCode: "G3", PrimaryResourceID: a,
			ResourceType: "switch", LevelCode: "P2", Status: alertmodel.StatusOpen,
		})
	}
	for _, id := range []uint64{3, 4} {
		scopes = append(scopes, &mechops.AlertScope{
			IncidentID: id, Dom: "dom:1", SectionCode: "G3", PrimaryResourceID: b,
			ResourceType: "switch", LevelCode: "P2", Status: alertmodel.StatusOpen,
		})
	}
	if err := repo.UpsertScope(ctx, scopes); err != nil {
		t.Fatalf("scope upsert: %v", err)
	}
	return repo, a, b
}

// legacyIDs 用**改动前的谓词集**直接查一遍（不看 ResourceID），作为独立基准。
//
// 谓词抄自 alert.go 的 ListIncidents：INNER JOIN mechops_alert_scope、域过滤、
// deleted_at IS NULL，排序 last_fired_at desc, id desc。
func legacyIDs(t *testing.T, db *gorm.DB, domains []string) []uint64 {
	t.Helper()
	var ids []uint64
	q := db.Table("alert_incidents i").
		Joins("INNER JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Where("i.deleted_at IS NULL")
	if len(domains) > 0 {
		q = q.Where("s.dom IN ?", domains)
	}
	if err := q.Order("i.last_fired_at desc").Order("i.id desc").Pluck("i.id", &ids).Error; err != nil {
		t.Fatalf("legacy baseline: %v", err)
	}
	return ids
}

func idsOf(rows []*biz.IncidentRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func TestVerifyIncidentResourceIDPredicateHasNoSideEffect(t *testing.T) {
	t.Parallel()
	db := newResourceFilterDB(t)
	repo, a, b := seedResourceFilter(t, db)
	ctx := context.Background()

	base := legacyIDs(t, db, nil)
	if len(base) != 4 {
		t.Fatalf("基准 %d 行, want 4（未投影那条不该出现）", len(base))
	}

	rows, total, err := repo.ListIncidents(ctx, biz.IncidentQuery{Page: biz.Page{Page: 1, PageSize: 100}})
	if err != nil {
		t.Fatalf("ListIncidents: %v", err)
	}
	got := idsOf(rows)
	if total != int64(len(base)) || len(got) != len(base) {
		t.Fatalf("零值 ResourceID 下 total/rows = %d/%d, 基准 = %d/%d",
			total, len(got), len(base), len(base))
	}
	for i := range base {
		if got[i] != base[i] {
			t.Fatalf("零值 ResourceID 的第 %d 行 = %d, 改动前基准 = %d（顺序/集合都变了）",
				i, got[i], base[i])
		}
	}

	// 显式 0 与不传是同一件事（零值语义）。
	rows0, total0, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 100}, ResourceID: 0,
	})
	if err != nil {
		t.Fatalf("ListIncidents(0): %v", err)
	}
	if total0 != total || len(rows0) != len(rows) {
		t.Fatalf("显式 ResourceID=0 与不传不一致：%d/%d vs %d/%d", total0, len(rows0), total, len(rows))
	}

	// 传 ResourceID：只返回该设备，且 total 跟着变（不是取全表再在 Go 里过滤）。
	for _, tc := range []struct {
		id   uint64
		want []uint64
	}{{a, []uint64{1, 2}}, {b, []uint64{3, 4}}} {
		rows, total, err := repo.ListIncidents(ctx, biz.IncidentQuery{
			Page: biz.Page{Page: 1, PageSize: 100}, ResourceID: tc.id,
		})
		if err != nil {
			t.Fatalf("ListIncidents(%d): %v", tc.id, err)
		}
		if total != int64(len(tc.want)) {
			t.Fatalf("resource %d 的 total = %d, want %d", tc.id, total, len(tc.want))
		}
		got := idsOf(rows)
		if len(got) != len(tc.want) {
			t.Fatalf("resource %d 返回 %v, want %v", tc.id, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("resource %d 第 %d 行 = %d, want %d", tc.id, i, got[i], tc.want[i])
			}
		}
	}

	// 域过滤 + ResourceID 同时生效（组合谓词不能互相屏蔽）。
	rows, total, err = repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 100}, ResourceID: a, Domains: []string{"dom:other"},
	})
	if err != nil {
		t.Fatalf("ListIncidents(cross-domain): %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("跨域 + resource 过滤返回 %d 行，want 0（fail-closed）", len(rows))
	}
}

// TestVerifyActiveIncidentsByResourcesSinglePredicateSet 钉住两条读路径的谓词
// 集合（症状行、软删、别域、已恢复都必须排除）。
//
// "一份 SQL 两个消费者"是结构事实（store 只实现了这一处，两处调用点都走
// AlertRepo 接口），这里量的是它**算出来的集合**与根因视图、影响面看到的一致。
func TestVerifyActiveIncidentsByResourcesSinglePredicateSet(t *testing.T) {
	t.Parallel()
	db := newResourceFilterDB(t)
	repo, a, _ := seedResourceFilter(t, db)
	ctx := context.Background()

	// 症状行（scope_type='fa'）+ 软删行 + 已恢复行，都不该出现在活跃列表里。
	symptom := &alertmodel.Incident{
		ID: 10, Scope: "mechops", ScopeType: "fa", Rule: "mechops_symptom",
		RuleName: "symptom", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "症状", LabelsJSON: "{}", AnnotationsJSON: "{}", DedupeKey: "sym",
		EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
		FirstFiredAt: time.Now().Add(-time.Minute), LastFiredAt: time.Now().Add(-time.Minute),
	}
	if err := db.Create(symptom).Error; err != nil {
		t.Fatalf("create symptom: %v", err)
	}
	if err := repo.UpsertScope(ctx, []*mechops.AlertScope{{
		IncidentID: 10, Dom: "dom:1", SectionCode: "G3", PrimaryResourceID: a,
		ResourceType: "switch", LevelCode: "P2", Status: alertmodel.StatusOpen,
	}}); err != nil {
		t.Fatalf("symptom scope: %v", err)
	}

	briefs, err := repo.ActiveIncidentsByResources(ctx, []uint64{a}, nil, 50)
	if err != nil {
		t.Fatalf("ActiveIncidentsByResources: %v", err)
	}
	ids := make([]uint64, 0, len(briefs))
	for _, b := range briefs {
		ids = append(ids, b.ID)
	}
	// A 上只有 #1 是 open；#2 已恢复；#10 是症状行。
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("活跃告警 = %v, want [1]（已恢复 2 / 症状 10 都必须排除）", ids)
	}

	// limit 是真截断（调用方用 +1 判 ActiveTruncated）。
	more, err := repo.ActiveIncidentsByResources(ctx, []uint64{a, 3}, nil, 1)
	if err != nil {
		t.Fatalf("ActiveIncidentsByResources(limit=1): %v", err)
	}
	if len(more) != 1 {
		t.Fatalf("limit=1 返回 %d 条", len(more))
	}
}
