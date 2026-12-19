package store

// T-31 T03 验收：**同码历史 + 资源活跃告警**的谓词与计数。
//
// 两条查询共用一组"不能漏"的谓词，这份测试逐条钉住它们：
//
//	scope='mechops'                    ← 别域的告警不参与机电的根因分析
//	COALESCE(scope_type,'') <> 'fa'    ← 症状行永远不是设备级证据（**最容易漏**）
//	deleted_at IS NULL                 ← 软删的行不是事实
//	dom IN (...)                       ← fail-closed（空集合的非超管看不见任何东西）
//
// 漏掉第二条的后果最隐蔽：症状行 rule='mechops_symptom' 天然命中任何"按规则"
// 的谓词，"同码历史 N 次"会把聚合体数进它自己，Top-5 里会出现一行"功能体症状"，
// 而且这个数字看起来完全合理。

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// newFaultHistoryDB 建一份"alert 表 + mechops 表"的隔离库。
//
// 不 seed 目录（Migrate(db,false)）：本用例量的是查询口径，不是种子内容，而
// 种子的 13 条模板会让 R1/R2 之外的设备莫名其妙地"有历史"。
func newFaultHistoryDB(t *testing.T) *gorm.DB {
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

// seedFaultHistory 造 3 台设备 + 9 条告警，覆盖全部谓词分支。
func seedFaultHistory(t *testing.T, db *gorm.DB) (repo *Repo, ids map[string]uint64) {
	t.Helper()
	repo = New(db)
	ctx := context.Background()
	ids = map[string]uint64{}
	for _, code := range []string{"R1", "R2", "R3"} {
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
		ids[code] = res.ID
		if err := repo.UpsertScope(ctx, []*mechops.AlertScope{{
			IncidentID: 0, Dom: "dom:1", SectionCode: "G3", PrimaryResourceID: res.ID,
			ResourceType: "switch", LevelCode: "P2", Status: "open",
		}}); err != nil {
			t.Fatalf("scope seed: %v", err)
		}
	}
	// 上面那批占位 scope（incident_id=0）只为证明"投影表自身不参与过滤"；
	// 清掉，避免和真实 incident 的 scope 混淆。
	if err := db.Where("incident_id = ?", 0).Delete(&mechops.AlertScope{}).Error; err != nil {
		t.Fatalf("cleanup placeholder scope: %v", err)
	}

	now := time.Now()
	deleted := now.Add(-48 * time.Hour)
	incidents := []*alertmodel.Incident{
		// R1 上同码 3 条：两条已恢复、一条仍 open（最近 2 小时）。
		incident(1, ids["R1"], "mechops_server_unreachable", alertmodel.StatusResolved, now.Add(-72*time.Hour), now.Add(-71*time.Hour)),
		incident(2, ids["R1"], "mechops_server_unreachable", alertmodel.StatusResolved, now.Add(-48*time.Hour), now.Add(-47*time.Hour)),
		incident(3, ids["R1"], "mechops_server_unreachable", alertmodel.StatusOpen, now.Add(-2*time.Hour), now.Add(-2*time.Hour)),
		// R2 上同码 1 条，仍活跃。
		incident(4, ids["R2"], "mechops_server_unreachable", alertmodel.StatusAcknowledged, now.Add(-30*time.Hour), now.Add(-30*time.Hour)),
		// R3 上是**另一个族/码**：同码查询不该数它，族查询该数它。
		{
			ID: 5, Scope: "mechops", ScopeType: "resource", Rule: "mechops_tunnel_fire_alarm",
			RuleName: "tunnel_fire_alarm", Severity: "critical", Status: alertmodel.StatusOpen,
			Title: "隧道消防报警", LabelsJSON: `{}`, AnnotationsJSON: "{}",
			DedupeKey: "k5", EventCount: 1, FaultFamily: biz.FaultFamilyAlarmInput,
			FirstFiredAt: now.Add(-time.Hour), LastFiredAt: now.Add(-time.Hour),
		},
		// 症状行：rule 天然以 mechops_ 开头，必须被 scope_type 谓词排除。
		{
			ID: 6, Scope: "mechops", ScopeType: "fa", Rule: "mechops_symptom",
			RuleName: "symptom", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "功能体症状", LabelsJSON: `{}`, AnnotationsJSON: "{}",
			DedupeKey: "k6", EventCount: 6, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-time.Hour), LastFiredAt: now.Add(-time.Minute),
		},
		// 软删行：deleted_at 非空，不是事实。
		{
			ID: 7, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "已删", LabelsJSON: `{}`, AnnotationsJSON: "{}",
			DedupeKey: "k7", EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-time.Hour), LastFiredAt: now.Add(-time.Hour),
			DeletedAt: gorm.DeletedAt{Time: deleted, Valid: true},
		},
		// 别域的告警（scope 不是 mechops）：不算。
		{
			ID: 8, Scope: "alert", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
			Title: "别域", LabelsJSON: `{}`, AnnotationsJSON: "{}",
			DedupeKey: "k8", EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-time.Hour), LastFiredAt: now.Add(-time.Hour),
		},
		// 窗口外（100 天前）：不在 90 天回望里。
		{
			ID: 9, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
			RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusResolved,
			Title: "很久以前", LabelsJSON: `{}`, AnnotationsJSON: "{}",
			DedupeKey: "k9", EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
			FirstFiredAt: now.Add(-100 * 24 * time.Hour), LastFiredAt: now.Add(-100 * 24 * time.Hour),
		},
	}
	for _, inc := range incidents {
		if err := db.Create(inc).Error; err != nil {
			t.Fatalf("create incident %d: %v", inc.ID, err)
		}
	}
	// 每条 incident 都要有投影行，否则 INNER JOIN 会把它藏起来（fail-closed）。
	scopes := make([]*mechops.AlertScope, 0, len(incidents))
	for _, inc := range incidents {
		resourceID := ids["R1"]
		switch inc.ID {
		case 4:
			resourceID = ids["R2"]
		case 5:
			resourceID = ids["R3"]
		}
		scopes = append(scopes, &mechops.AlertScope{
			IncidentID: inc.ID, Dom: "dom:1", SectionCode: "G3", PrimaryResourceID: resourceID,
			ResourceType: "switch", LevelCode: "P2", Status: inc.Status,
		})
	}
	if err := repo.UpsertScope(ctx, scopes); err != nil {
		t.Fatalf("scope upsert: %v", err)
	}
	return repo, ids
}

func incident(id, resourceID uint64, rule, status string, first, last time.Time) *alertmodel.Incident {
	return &alertmodel.Incident{
		ID: id, Scope: "mechops", ScopeType: "resource", Rule: rule, RuleName: "server_unreachable",
		Severity: "major", Status: status, Title: "失联", LabelsJSON: `{}`, AnnotationsJSON: "{}",
		DedupeKey: "k" + uitoa(id), EventCount: 1, FaultFamily: biz.FaultFamilyUnreachable,
		FirstFiredAt: first, LastFiredAt: last,
	}
}

func TestFaultHistoryByResourcesCountsAndPredicates(t *testing.T) {
	t.Parallel()
	db := newFaultHistoryDB(t)
	repo, ids := seedFaultHistory(t, db)
	ctx := context.Background()

	rows, err := repo.FaultHistoryByResources(ctx, biz.FaultHistoryQuery{
		ResourceIDs: []uint64{ids["R1"], ids["R2"], ids["R3"]},
		RuleKey:     "mechops_server_unreachable",
		Domains:     []string{"dom:1"},
		Window:      biz.RootCauseHistoryWindow,
	})
	if err != nil {
		t.Fatalf("FaultHistoryByResources: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("返回 %d 行, want 2（只有 R1/R2 有同码记录：%+v）", len(rows), rows)
	}
	byID := map[uint64]biz.FaultHistoryRow{}
	for _, row := range rows {
		byID[row.ResourceID] = row
	}
	r1, ok := byID[ids["R1"]]
	if !ok {
		t.Fatal("缺 R1 的聚合行")
	}
	if r1.Total != 3 || r1.Resolved != 2 || r1.Active != 1 {
		t.Fatalf("R1 = total %d / resolved %d / active %d, want 3/2/1（症状行、软删行、别域行、窗口外行都不算）",
			r1.Total, r1.Resolved, r1.Active)
	}
	if r1.RuleKey != "mechops_server_unreachable" || r1.FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("R1 的键 = (%q, %q)", r1.RuleKey, r1.FaultFamily)
	}
	// MAX(last_fired_at) 必须真的扫进 time.Time（SQLite 的聚合列没有声明类型，
	// 这里同时守住"scan 得到、且是最新那条"）。
	if !r1.LastFiredAt.Equal(fixedTime(t, db, 3)) {
		t.Fatalf("R1 last_fired_at = %v, want 第 3 条的时间", r1.LastFiredAt)
	}
	r2 := byID[ids["R2"]]
	if r2.Total != 1 || r2.Active != 1 {
		t.Fatalf("R2 = total %d / active %d, want 1/1（acknowledged 仍算活跃）", r2.Total, r2.Active)
	}
}

func fixedTime(t *testing.T, db *gorm.DB, incidentID uint64) time.Time {
	t.Helper()
	var row alertmodel.Incident
	if err := db.Where("id = ?", incidentID).First(&row).Error; err != nil {
		t.Fatalf("read incident %d: %v", incidentID, err)
	}
	return row.LastFiredAt
}

func TestFaultHistoryByResourcesFamilyAxisMergesPerDevice(t *testing.T) {
	t.Parallel()
	// 族轴：一个族覆盖多个码，**必须合成一行一台设备**（契约见 ports.go）。
	db := newFaultHistoryDB(t)
	repo, ids := seedFaultHistory(t, db)
	ctx := context.Background()

	rows, err := repo.FaultHistoryByResources(ctx, biz.FaultHistoryQuery{
		ResourceIDs: []uint64{ids["R1"], ids["R3"]},
		FaultFamily: biz.FaultFamilyUnreachable,
		Domains:     []string{"dom:1"},
	})
	if err != nil {
		t.Fatalf("FaultHistoryByResources: %v", err)
	}
	var r1 *biz.FaultHistoryRow
	for i := range rows {
		if rows[i].ResourceID == ids["R1"] {
			r1 = &rows[i]
		}
		if rows[i].ResourceID == ids["R3"] {
			t.Fatalf("R3 的告警属于 alarm_input 族，不该出现在 unreachable 的聚合里：%+v", rows[i])
		}
	}
	if r1 == nil {
		t.Fatal("缺 R1 的族聚合行")
	}
	if r1.Total != 3 {
		t.Fatalf("R1 族聚合 total = %d, want 3", r1.Total)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i].ResourceID == rows[i-1].ResourceID {
			t.Fatalf("同一台设备出现了两行（忘了按设备合并）：%+v", rows)
		}
	}
}

func TestFaultHistoryFailsClosedWithoutDomains(t *testing.T) {
	t.Parallel()
	// fail-closed：biz 层用 domFilter 给出 [""] 表达"什么都看不见"。
	db := newFaultHistoryDB(t)
	repo, ids := seedFaultHistory(t, db)
	rows, err := repo.FaultHistoryByResources(context.Background(), biz.FaultHistoryQuery{
		ResourceIDs: []uint64{ids["R1"]},
		RuleKey:     "mechops_server_unreachable",
		Domains:     []string{""},
	})
	if err != nil {
		t.Fatalf("FaultHistoryByResources: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("Domains=[\"\"] 时返回了 %d 行, want 0（fail-closed）", len(rows))
	}
	// nil = 不限（超级用户）。
	rows, err = repo.FaultHistoryByResources(context.Background(), biz.FaultHistoryQuery{
		ResourceIDs: []uint64{ids["R1"]},
		RuleKey:     "mechops_server_unreachable",
	})
	if err != nil {
		t.Fatalf("FaultHistoryByResources(nil domains): %v", err)
	}
	if len(rows) != 1 || rows[0].Total != 3 {
		t.Fatalf("nil domains 行数 = %d, want 1（total 3）", len(rows))
	}
}

func TestFaultHistoryEmptyResourceSetSkipsQuery(t *testing.T) {
	t.Parallel()
	// 空设备集合 → 空结果 + nil error（**不**打一条 `IN ()` 的坏 SQL）。
	db := newFaultHistoryDB(t)
	repo := New(db)
	rows, err := repo.FaultHistoryByResources(context.Background(), biz.FaultHistoryQuery{})
	if err != nil {
		t.Fatalf("空集合报错了：%v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("空集合返回了 %d 行", len(rows))
	}
	briefs, err := repo.ActiveIncidentsByResources(context.Background(), nil, nil, 10)
	if err != nil || len(briefs) != 0 {
		t.Fatalf("ActiveIncidentsByResources(nil) = %v, %v", briefs, err)
	}
}

func TestActiveIncidentsByResources(t *testing.T) {
	t.Parallel()
	db := newFaultHistoryDB(t)
	repo, ids := seedFaultHistory(t, db)
	ctx := context.Background()

	briefs, err := repo.ActiveIncidentsByResources(ctx,
		[]uint64{ids["R1"], ids["R2"], ids["R3"]}, []string{"dom:1"}, biz.RootCauseActiveIncidentLimit)
	if err != nil {
		t.Fatalf("ActiveIncidentsByResources: %v", err)
	}
	// 期望：incident 3（R1 open）、4（R2 ack）、5（R3 open）。排除：1/2（resolved）、
	// 6（症状行）、7（软删）、8（别域）、9（resolved）。
	want := map[uint64]bool{3: true, 4: true, 5: true}
	if len(briefs) != len(want) {
		t.Fatalf("返回 %d 条, want %d（%+v）", len(briefs), len(want), briefs)
	}
	for _, b := range briefs {
		if !want[b.ID] {
			t.Fatalf("多出/错算了一条活跃告警：id=%d rule=%q status=%q", b.ID, b.Rule, b.Status)
		}
		if b.ResourceID == 0 {
			t.Fatalf("resource_id 为 0：调用方拿它当分组键，0 会把不同设备的告警并成一堆")
		}
	}
	// 排序 (last_fired_at desc, id desc)：首条是最近触发的那条（incident 5，1 小时前；
	// incident 3 是 2 小时前）。
	if briefs[0].ID != 5 {
		t.Fatalf("首条 = %d, want 5（最近触发的是 R3 上的 open 告警）", briefs[0].ID)
	}
	// limit 生效。
	limited, err := repo.ActiveIncidentsByResources(ctx, []uint64{ids["R1"], ids["R2"], ids["R3"]}, nil, 1)
	if err != nil {
		t.Fatalf("limit: %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("limit=1 返回 %d 条", len(limited))
	}
	// 域过滤同样是 fail-closed。
	none, err := repo.ActiveIncidentsByResources(ctx, []uint64{ids["R1"]}, []string{""}, 10)
	if err != nil {
		t.Fatalf("fail-closed: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("Domains=[\"\"] 时返回了 %d 条, want 0", len(none))
	}
}

func TestListIncidentsFiltersByResourceID(t *testing.T) {
	t.Parallel()
	// T-31 补的 IncidentQuery.ResourceID 走投影表（idx_scope_res），
	// 0 = 不加谓词（列表默认行集合与改动前一致）。
	db := newFaultHistoryDB(t)
	repo, ids := seedFaultHistory(t, db)
	ctx := context.Background()

	rows, total, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom:1"}, ResourceID: ids["R1"],
	})
	if err != nil {
		t.Fatalf("ListIncidents: %v", err)
	}
	// R1 上被投影的行：1/2/3（同码三条）+ 6（症状行）+ 8（别域）
	// + 9（窗口外）—— ListIncidents 是**通用告警列表**，不做 mechops 的域/窗口
	// 过滤（那是 FaultHistoryByResources 的事）。这里只量"按资源过滤"这一条谓词。
	if total == 0 || len(rows) == 0 {
		t.Fatalf("R1 上 %d 条（total %d）, want 非空", len(rows), total)
	}
	for _, row := range rows {
		if row.ID == 4 || row.ID == 5 {
			t.Fatalf("按资源过滤失效：返回了别的设备的告警 %d", row.ID)
		}
	}
	// 反向：R2 只有 incident 4。
	r2Rows, r2Total, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom:1"}, ResourceID: ids["R2"],
	})
	if err != nil {
		t.Fatalf("ListIncidents(R2): %v", err)
	}
	if r2Total != 1 || len(r2Rows) != 1 || r2Rows[0].ID != 4 {
		t.Fatalf("R2 上 = %d 条（total %d）, want 只有 incident 4", len(r2Rows), r2Total)
	}
	all, allTotal, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom:1"},
	})
	if err != nil {
		t.Fatalf("ListIncidents(no resource): %v", err)
	}
	if allTotal <= total || len(all) <= len(rows) {
		t.Fatalf("不带 resource_id 时的行集合没有回到'全部'：%d/%d vs %d/%d",
			len(rows), total, len(all), allTotal)
	}
}
