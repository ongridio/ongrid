package store

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：§2.2.5 的三个新读面行级谓词 + review_state 下推过滤
//
// 与工程师的 isolation_read_surfaces_test.go 的差别（两条，都是"实现写坏一半
// 时他那条仍然绿"的差别）：
//
//	① **并集语义的第二半**：工程师的夹具里"我能看的"那台设备是通过**工单**可见的，
//	   另一台只被别人扫过。于是把 `OR last_scanned_by = ?` 整段删掉，他那条照样
//	   绿。这里补一台「我没有它的工单、但我扫过它」的设备，必须可见 —— 这才证明
//	   谓词是并集而不是只剩工单那一半。
//	② 独立的一套 id / 用户名（qa1…）：不共用他那批 9001/9002 的种子，避免
//	   "两条用例都红在同一个常量上"时互相掩盖。
//	③ 另加 `?review_state=` 的真库过滤断言（HTTP 层的 fake 不做下推，只有这里能验）。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaDevice 造一台设备 + 它的一条状态快照 / 一条状态变迁 / 一个采集目标。
func qaDevice(t *testing.T, db *gorm.DB, id uint64, code, scannedBy string) {
	t.Helper()
	if err := db.Create(&mechops.Resource{
		ID: id, ResourceCode: code, Name: code, ResourceType: "tunnel", Subtype: "plc",
		SiteID: 1, SiteCode: "SITE-QA", SectionCode: "SEC-QA", Dom: "dom-qa",
		Status: "online", Reachability: "reachable", Health: "ok", Availability: "available",
		LastScannedBy: scannedBy, LifecycleState: "in_service",
	}).Error; err != nil {
		t.Fatalf("qa seed resource %s: %v", code, err)
	}
	now := time.Now()
	if err := db.Create(&mechops.StatusCurrent{
		ResourceID: id, Status: "online", ObservedAt: now, LastChangeAt: now, Source: "edge_sample",
	}).Error; err != nil {
		t.Fatalf("qa seed status_current: %v", err)
	}
	if err := db.Create(&mechops.StatusHistory{
		ResourceID: id, FromStatus: "online", ToStatus: "degraded",
		SampleJSON: "{}", ObservedAt: now, Source: "edge_sample",
	}).Error; err != nil {
		t.Fatalf("qa seed history: %v", err)
	}
	if err := db.Create(&mechops.CollectTarget{
		ProfileID: 1, ResourceID: &id, EdgeID: 1, TargetKey: "qa-" + code,
		SpecOverrideJSON: "{}", State: "running",
	}).Error; err != nil {
		t.Fatalf("qa seed target: %v", err)
	}
}

func qaIncident(t *testing.T, db *gorm.DB, repo *Repo, id, resourceID uint64) {
	t.Helper()
	now := time.Now()
	labels := biz.SymptomLabels(0, "P2", 0, "qa_fault", 1)
	_ = labels
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_tunnel_offline", RuleName: "tunnel offline",
		Scope: "mechops", ScopeType: "resource", Severity: "critical", Status: "open",
		Title: "qa incident", DedupeKey: "qa-dk-" + uitoa64(id),
		LabelsJSON: `{"resource_id":"` + uitoa64(resourceID) + `"}`,
		EventCount: 1, FirstFiredAt: now, LastFiredAt: now, SourceType: "custom",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("qa seed incident: %v", err)
	}
	if err := repo.UpsertScope(context.Background(), []*mechops.AlertScope{{
		IncidentID: id, Dom: "dom-qa", SectionCode: "SEC-QA", SiteCode: "SITE-QA",
		PrimaryResourceID: resourceID, ResourceType: "tunnel", LevelCode: "P2",
		Priority: 2, Status: "open", FirstFiredAt: &now,
	}}); err != nil {
		t.Fatalf("qa seed alert scope: %v", err)
	}
}

// TestQAPRD001FieldIsolationUnionSemantics 是并集的两半 + 反向对照。
func TestQAPRD001FieldIsolationUnionSemantics(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	const (
		viaOrder  = uint64(9401) // 我有它的工单
		viaScan   = uint64(9402) // 我没它的工单，但我扫过它
		foreign   = uint64(9403) // 别人的：不在我工单里、也没被我扫过
		me        = "7701"
		someoneId = "7702"
	)
	// 我名下的工单只指向 viaOrder。
	seedOrderFor(t, repo, "QA-WO-1", 7701, viaOrder)
	qaDevice(t, db, viaOrder, "TUN-VIA-ORDER", "")
	qaDevice(t, db, viaScan, "TUN-VIA-SCAN", me)
	qaDevice(t, db, foreign, "TUN-FOREIGN", someoneId)
	qaIncident(t, db, repo, 8801, viaOrder)
	qaIncident(t, db, repo, 8802, viaScan)
	qaIncident(t, db, repo, 8803, foreign)

	// ① 状态快照：F 看到两台（工单那台 + 我扫过的那台），别人的那台不可见。
	cur, curTotal, err := repo.ListCurrent(ctx, biz.Page{Page: 1, PageSize: 50}, []string{"dom-qa"},
		"", "", "", "", me)
	if err != nil {
		t.Fatalf("ListCurrent(field): %v", err)
	}
	seen := map[uint64]bool{}
	for _, row := range cur {
		seen[row.ResourceID] = true
	}
	if curTotal != 2 || len(cur) != 2 {
		t.Fatalf("F 的快照 = %d 行 (total %d)，want 2（工单那台 + 我扫过那台）", len(cur), curTotal)
	}
	if !seen[viaOrder] {
		t.Error("工单关联的设备不可见 —— 并集的第一半坏了")
	}
	if !seen[viaScan] {
		t.Error("我扫过的设备不可见 —— 谓词只剩工单那一半（`OR last_scanned_by` 被删？）")
	}
	if seen[foreign] {
		t.Error("别人的设备可见 —— 行级谓词没生效")
	}
	// 对照：不带谓词时三台都在（否则上面的"2"可能只是库里只有 2 台）。
	if all, allTotal, err := repo.ListCurrent(ctx, biz.Page{Page: 1, PageSize: 50}, []string{"dom-qa"},
		"", "", "", "", ""); err != nil || allTotal != 3 || len(all) != 3 {
		t.Fatalf("对照（非 F）= %d/%d err=%v，want 3/3", len(all), allTotal, err)
	}

	// ② 状态变迁
	hist, hTotal, err := repo.ListHistory(ctx, biz.Page{Page: 1, PageSize: 50}, 0, nil, nil, me)
	if err != nil {
		t.Fatalf("ListHistory(field): %v", err)
	}
	hs := map[uint64]bool{}
	for _, h := range hist {
		hs[h.ResourceID] = true
	}
	if hTotal != 2 || len(hist) != 2 || !hs[viaScan] || hs[foreign] {
		t.Fatalf("F 的状态历史 = %d 行 (total %d) %v，want 2 行且含我扫过那台、不含别人的",
			len(hist), hTotal, hs)
	}
	if _, allTotal, err := repo.ListHistory(ctx, biz.Page{Page: 1, PageSize: 50}, 0, nil, nil, ""); err != nil || allTotal != 3 {
		t.Fatalf("对照（非 F 历史）total = %d err=%v，want 3", allTotal, err)
	}

	// ③ 采集目标
	tg, tTotal, err := repo.ListTargets(ctx, biz.Page{Page: 1, PageSize: 50}, nil, "", nil, me)
	if err != nil {
		t.Fatalf("ListTargets(field): %v", err)
	}
	ts := map[uint64]bool{}
	for _, row := range tg {
		if row.ResourceID != nil {
			ts[*row.ResourceID] = true
		}
	}
	if tTotal != 2 || !ts[viaScan] || ts[foreign] {
		t.Fatalf("F 的采集目标 = %d 行 (total %d) %v，want 2 行且含我扫过那台", len(tg), tTotal, ts)
	}
	if _, allTotal, err := repo.ListTargets(ctx, biz.Page{Page: 1, PageSize: 50}, nil, "", nil, ""); err != nil || allTotal != 3 {
		t.Fatalf("对照（非 F 采集目标）total = %d err=%v，want 3", allTotal, err)
	}

	// ④ 告警
	incs, iTotal, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-qa"}, FieldUserID: me,
	})
	if err != nil {
		t.Fatalf("ListIncidents(field): %v", err)
	}
	is := map[uint64]bool{}
	for _, row := range incs {
		is[row.ID] = true
	}
	if iTotal != 2 || is[8803] {
		t.Fatalf("F 的告警 = %d 行 (total %d) %v，want 2 行且不含 8803", len(incs), iTotal, is)
	}
	if !is[8802] {
		t.Error("我扫过的那台设备的告警不可见 —— 谓词的 last_scanned_by 那一半坏了")
	}
}

// TestQAPRD001FieldIsolationSymptomUsesFaMembers：症状的判据是 FA 成员。
//
// 断言方式与上面不同（症状没有自己的 resource 列）：两个 FA 各挂一台设备，
// 一台我可以看、一台是别人的 —— F 只能看到自己那台所属 FA 的症状。
func TestQAPRD001FieldIsolationSymptomUsesFaMembers(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	const (
		mineRes  = uint64(9501)
		otherRes = uint64(9502)
		me       = "7801"
	)
	seedOrderFor(t, repo, "QA-WO-2", 7801, mineRes)
	qaDevice(t, db, mineRes, "TUN-MINE", "")
	qaDevice(t, db, otherRes, "TUN-OTHER", "7802")

	for _, fa := range []struct {
		id  uint64
		res uint64
	}{{9501 * 10, mineRes}, {9502 * 10, otherRes}} {
		if err := db.Create(&mechops.FunctionalAsset{
			ID: fa.id, FaCode: "QA-FA-" + uitoa64(fa.id), FaType: "tunnel", Pattern: "group",
			RedundancyRulesJSON: "{}", SiteID: 1, SiteCode: "SITE-QA", SectionCode: "SEC-QA",
			Dom: "dom-qa", State: "normal",
		}).Error; err != nil {
			t.Fatalf("qa seed fa: %v", err)
		}
		if err := db.Create(&mechops.FaMember{
			FaID: fa.id, ResourceID: fa.res, MemberRole: "required",
		}).Error; err != nil {
			t.Fatalf("qa seed fa member: %v", err)
		}
	}
	now := time.Now()
	for i, faID := range []uint64{95010, 95020} {
		row := &alertmodel.Incident{
			ID: uint64(8901 + i), Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
			Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA, Severity: "critical",
			Status: "open", Title: "qa symptom", DedupeKey: biz.SymptomDedupeKey(faID, "qa_f"),
			LabelsJSON: biz.SymptomLabels(3300+uint64(i), "P2", faID, "qa_f", 2),
			EventCount: 2, FirstFiredAt: now, LastFiredAt: now,
			FaID: &faID, FaultFamily: "qa_f", SourceType: "custom",
		}
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("qa seed symptom: %v", err)
		}
	}

	sy, sTotal, err := repo.ListSymptoms(ctx, biz.SymptomQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Status: biz.SymptomStatusOpen, FieldUserID: me,
	})
	if err != nil {
		t.Fatalf("ListSymptoms(field): %v", err)
	}
	if sTotal != 1 || len(sy) != 1 || sy[0].FaID != 95010 {
		t.Fatalf("F 的症状 = %d 行 (total %d)", len(sy), sTotal)
	}
	// 对照：非 F 看到两条。
	if _, allTotal, err := repo.ListSymptoms(ctx, biz.SymptomQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Status: biz.SymptomStatusOpen,
	}); err != nil || allTotal != 2 {
		t.Fatalf("对照（非 F 症状）total = %d err=%v，want 2", allTotal, err)
	}
	// 且 COUNT 与分页 SELECT 必须用同一份谓词（否则 total=1 而 rows=2 之类的错位）。
	if int64(len(sy)) != sTotal {
		t.Fatalf("rows %d != total %d —— COUNT 与 SELECT 的谓词不是同一份", len(sy), sTotal)
	}
}

// TestQAPRD001ReviewStateFilterPushesDown：`?review_state=` 的四种取值在**真库**
// 上各自命中且互斥（路由层的 fake 不做下推，只有这里能验）。
func TestQAPRD001ReviewStateFilterPushesDown(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	now := time.Now().UTC()
	closed48 := now.Add(-48 * time.Hour)
	duePast := closed48.Add(24 * time.Hour)
	closed1 := now.Add(-1 * time.Hour)
	dueFuture := closed1.Add(24 * time.Hour)

	mk := func(no, status string, closedAt, dueAt *time.Time) {
		o := &mechops.WorkOrder{
			OrderNo: no, Title: no, LevelCode: "P1", Status: status,
			SectionCode: "SEC-QA", SiteCode: "SITE-QA", Dom: "dom-qa",
			ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
			PropsJSON: "{}", ReviewJSON: "{}",
			ClosedAt: closedAt, ReviewDueAt: dueAt, ResolvedAt: closedAt, Resolution: "done",
		}
		if err := repo.CreateOrder(ctx, o, &mechops.WorkOrderEvent{
			EventType: "created", ToStatus: status,
		}); err != nil {
			t.Fatalf("seed order %s: %v", no, err)
		}
	}
	mk("QA-OVERDUE", mechops.OrderClosed, &closed48, &duePast)
	mk("QA-PENDING", mechops.OrderClosed, &closed1, &dueFuture)
	mk("QA-OPEN", mechops.OrderResolved, nil, nil)

	count := func(state string) int64 {
		t.Helper()
		_, total, err := repo.ListOrders(ctx, biz.ListOrdersQuery{
			Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-qa"}, ReviewState: state,
		})
		if err != nil {
			t.Fatalf("ListOrders(review_state=%q): %v", state, err)
		}
		return total
	}
	if got := count("overdue"); got != 1 {
		t.Errorf("review_state=overdue total = %d，want 1", got)
	}
	if got := count("pending"); got != 1 {
		t.Errorf("review_state=pending total = %d，want 1", got)
	}
	if got := count("not_closed"); got != 1 {
		t.Errorf("review_state=not_closed total = %d，want 1", got)
	}
	if got := count("done"); got != 0 {
		t.Errorf("review_state=done total = %d，want 0（还没有单复盘过）", got)
	}
	// 空串 = 不过滤：三条都在（"默认行集合与改动前一致"）。
	if got := count(""); got != 3 {
		t.Errorf("review_state=\"\" total = %d，want 3（空串必须不过滤）", got)
	}
}
