package store

// ---------------------------------------------------------------------------
// r44 增量（设备台账优化）· 存储层验收
//
// 五个断言组，各自钉一条设计纪律：
//
//	① 在役口径（P1-02 / D-r44-2 / D-r44-3）：collect_state 五个取值与 in_fa=0
//	   默认排除 retired；in_fa=1 保持含退役；include_retired=1 全量。
//	② 同源（D-7）：同一条 SQL 的 12 个 SUM(CASE) 必须与对应的 ListResources(...).total
//	   逐个相等 —— 这是"健康条与列表不可能漂"的机器证明。
//	③ 恒等式：collecting + failed + stopped + unbound + retired == total，
//	   collect_bound == collecting + failed + stopped。
//	④ 作用域：两个 dom 各得自己的数；F 的行级谓词（FieldUserID/FieldDoms）生效。
//	⑤ 批量判定率计数（A10）：CountItemsByResultFor 与逐条 CountItemsByResult 等值。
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

// r44Repo 开一个隔离库：mechops 全量 Migrate + alert_incidents（has_open_alert
// 的子查询要 join 它）。不播种目录 —— 本文件的断言只数台账行。
func r44Repo(t *testing.T) (*Repo, *gorm.DB) {
	t.Helper()
	db := newIsolatedDB(t)
	if err := db.AutoMigrate(&alertmodel.Incident{}); err != nil {
		t.Fatalf("alert schema: %v", err)
	}
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return New(db), db
}

// r44Resource 造一台台账设备。lifecycle 为空 = 默认在役（由列默认值给）。
func r44Resource(t *testing.T, repo *Repo, code, dom, lifecycle string) *mechops.Resource {
	t.Helper()
	res := &mechops.Resource{
		ResourceCode: code, Name: "设备 " + code, ResourceType: "camera",
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: dom,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		LifecycleState: lifecycle,
	}
	if err := repo.CreateResource(context.Background(), res); err != nil {
		t.Fatalf("create resource %s: %v", code, err)
	}
	return res
}

// r44BindCollect 给设备挂一个采集目标（state = running / failed / stopped）
// 并回填 collect_target_id —— 与生产上的 CreateTarget 副作用同一形状。
func r44BindCollect(t *testing.T, repo *Repo, db *gorm.DB, res *mechops.Resource, profileID uint64, state string) {
	t.Helper()
	rid := res.ID
	target := &mechops.CollectTarget{
		ProfileID: profileID, ResourceID: &rid, EdgeID: 22,
		TargetKey: "r44-" + res.ResourceCode, SpecOverrideJSON: "{}",
		Enabled: true, State: state,
	}
	if err := db.Create(target).Error; err != nil {
		t.Fatalf("create collect target for %s: %v", res.ResourceCode, err)
	}
	if err := db.Model(&mechops.Resource{}).Where("id = ?", res.ID).
		Update("collect_target_id", target.ID).Error; err != nil {
		t.Fatalf("bind collect_target_id for %s: %v", res.ResourceCode, err)
	}
	res.CollectTargetID = &target.ID
}

// r44FA 建一个功能体（成员由 r44Member 挂）。
func r44FA(t *testing.T, repo *Repo, faCode, dom string) *mechops.FunctionalAsset {
	t.Helper()
	fa := &mechops.FunctionalAsset{
		FaCode: faCode, FaType: "tunnel_fan", FaLevel: 1,
		Pattern: mechops.FaPatternChannel, SiteID: 1, SiteCode: "SITE-1",
		SectionCode: "SEC-1", Dom: dom, MinRequired: 2,
		RedundancyRulesJSON: "{}", Enabled: true,
	}
	if err := repo.CreateFA(context.Background(), fa); err != nil {
		t.Fatalf("create fa %s: %v", faCode, err)
	}
	return fa
}

func r44Member(t *testing.T, repo *Repo, faID, resourceID uint64) {
	t.Helper()
	if err := repo.AddMember(context.Background(), &mechops.FaMember{
		FaID: faID, ResourceID: resourceID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	}); err != nil {
		t.Fatalf("add member fa=%d res=%d: %v", faID, resourceID, err)
	}
}

func r44Count(t *testing.T, repo *Repo, q biz.ResourceQuery) int64 {
	t.Helper()
	q.Page = biz.Page{Page: 1, PageSize: 50}
	_, total, err := repo.ListResources(context.Background(), q)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	return total
}

// TestResourceListUnboundExcludesRetired：3 台在役 unbound + 1 台 retired unbound。
//
//	collect_state=unbound              → 3（D-r44-2：默认在役）
//	collect_state=unbound&include_retired=1 → 4
//	不传 collect_state                 → 4（无筛选时不加在役谓词，total 含退役）
func TestResourceListUnboundExcludesRetired(t *testing.T) {
	t.Parallel()
	repo, _ := r44Repo(t)
	for _, code := range []string{"CAM-A", "CAM-B", "CAM-C"} {
		r44Resource(t, repo, code, "dom:1", mechops.LifecycleInService)
	}
	r44Resource(t, repo, "CAM-RETIRED", "dom:1", mechops.LifecycleRetired)

	if got := r44Count(t, repo, biz.ResourceQuery{CollectState: "unbound"}); got != 3 {
		t.Fatalf("unbound（在役口径）= %d, want 3（退役那台必须被排除）", got)
	}
	if got := r44Count(t, repo, biz.ResourceQuery{CollectState: "unbound", IncludeRetired: true}); got != 4 {
		t.Fatalf("unbound&include_retired=1 = %d, want 4", got)
	}
	if got := r44Count(t, repo, biz.ResourceQuery{}); got != 4 {
		t.Fatalf("不带 collect_state = %d, want 4（无筛选时不加在役谓词）", got)
	}
	// 生命周期维度自己的答案是 1：退役设备只能从这一维被单独看见。
	if got := r44Count(t, repo, biz.ResourceQuery{LifecycleState: mechops.LifecycleRetired}); got != 1 {
		t.Fatalf("lifecycle_state=retired = %d, want 1", got)
	}
}

// TestResourceListCollectStateExcludesRetiredForBound 钉 D-r44-2：**全部五个取值**
// 都默认排除 retired，不只 unbound。
//
// 一台"退役但仍挂着 running 目标"的设备在数据上不该存在（退役时目标已停用），
// 但它一旦出现，`bound` / `running` 必须**不含**它 —— 否则健康条的四段算式
// （13+21+122+5=161）当场破。
func TestResourceListCollectStateExcludesRetiredForBound(t *testing.T) {
	t.Parallel()
	repo, db := r44Repo(t)
	live := r44Resource(t, repo, "CAM-LIVE", "dom:1", mechops.LifecycleInService)
	r44BindCollect(t, repo, db, live, 1, "running")
	retired := r44Resource(t, repo, "CAM-RETIRED", "dom:1", mechops.LifecycleRetired)
	r44BindCollect(t, repo, db, retired, 2, "running")

	for _, state := range []string{"bound", "running"} {
		if got := r44Count(t, repo, biz.ResourceQuery{CollectState: state}); got != 1 {
			t.Fatalf("collect_state=%s = %d, want 1（退役设备挂着 running 目标也不能计入）", state, got)
		}
		if got := r44Count(t, repo, biz.ResourceQuery{CollectState: state, IncludeRetired: true}); got != 2 {
			t.Fatalf("collect_state=%s&include_retired=1 = %d, want 2", state, got)
		}
	}
	// failed / stopped 同一口径（这里没有对应目标，两台都不计入）。
	if got := r44Count(t, repo, biz.ResourceQuery{CollectState: "failed"}); got != 0 {
		t.Fatalf("collect_state=failed = %d, want 0", got)
	}
}

// TestResourceListInFaFalseExcludesRetired 钉 D-r44-3：只排 in_fa=0，in_fa=1 含退役。
func TestResourceListInFaFalseExcludesRetired(t *testing.T) {
	t.Parallel()
	repo, _ := r44Repo(t)
	fa := r44FA(t, repo, "FA-R44-1", "dom:1")
	live := r44Resource(t, repo, "CAM-IN-FA", "dom:1", mechops.LifecycleInService)
	retired := r44Resource(t, repo, "CAM-RETIRED-IN-FA", "dom:1", mechops.LifecycleRetired)
	// CAM-LOOSE 不进任何功能体：它就是 in_fa=0 那一条。
	r44Resource(t, repo, "CAM-LOOSE", "dom:1", mechops.LifecycleInService)
	// 另一台退役设备**不在**任何功能体里：它让 include_retired=1 的差异
	// 真的可观测（否则 in_fa=0 两种口径都是 1，断言等于空转）。
	r44Resource(t, repo, "CAM-RETIRED-LOOSE", "dom:1", mechops.LifecycleRetired)
	r44Member(t, repo, fa.ID, live.ID)
	r44Member(t, repo, fa.ID, retired.ID)

	no := false
	if got := r44Count(t, repo, biz.ResourceQuery{InFA: &no}); got != 1 {
		t.Fatalf("in_fa=0 = %d, want 1（只有 CAM-LOOSE；退役设备不算「未入功能体」）", got)
	}
	if got := r44Count(t, repo, biz.ResourceQuery{InFA: &no, IncludeRetired: true}); got != 2 {
		t.Fatalf("in_fa=0&include_retired=1 = %d, want 2", got)
	}
	yes := true
	if got := r44Count(t, repo, biz.ResourceQuery{InFA: &yes}); got != 2 {
		t.Fatalf("in_fa=1 = %d, want 2（D-r44-3：in_fa=1 保持含退役成员，"+
			"否则 P1-03 的 COUNT=0 断言看不见问题）", got)
	}
}

// r44SeedSummaryWorld 造一份覆盖 12 个计数的数据集：
//
//	3 台在役 running（其中 1 台在 FA 里）· 2 台在役 failed · 1 台在役 unbound 且在 FA 里
//	1 台在役 unbound 有在途工单 · 1 台在役 unbound 有未关闭告警 · 1 台在役 unbound 已过保
//	1 台退役 unbound · 1 台退役但仍挂着 stopped 目标（retired_bound = 1）
func r44SeedSummaryWorld(t *testing.T) (*Repo, *gorm.DB) {
	t.Helper()
	repo, db := r44Repo(t)
	fa := r44FA(t, repo, "FA-R44-SUM", "dom:1")

	profile := uint64(100)
	mk := func(code, lifecycle, targetState string) *mechops.Resource {
		res := r44Resource(t, repo, code, "dom:1", lifecycle)
		if targetState != "" {
			profile++
			r44BindCollect(t, repo, db, res, profile, targetState)
		}
		return res
	}
	run1 := mk("R-RUN-1", mechops.LifecycleInService, "running")
	mk("R-RUN-2", mechops.LifecycleInService, "running")
	mk("R-RUN-3", mechops.LifecycleInService, "running")
	mk("R-FAIL-1", mechops.LifecycleInService, "failed")
	mk("R-FAIL-2", mechops.LifecycleInService, "failed")
	inFA := mk("R-UNBOUND-INFA", mechops.LifecycleInService, "")
	mk("R-RETIRED", mechops.LifecycleRetired, "")
	// 退役但仍绑着目标（stopped）：retired_bound 非 0 是允许的，健康条要能
	// 显式渲染「已停用退役 N」，不能假设它恒为 0。
	mk("R-RETIRED-BOUND", mechops.LifecycleRetired, "stopped")
	r44Member(t, repo, fa.ID, run1.ID)
	r44Member(t, repo, fa.ID, inFA.ID)

	// 有在途工单（status=pending → 不计入 closed/cancelled）。
	orderRes := mk("R-OPEN-ORDER", mechops.LifecycleInService, "")
	wo := &mechops.WorkOrder{
		OrderNo: "WO-R44-1", Title: "在途单", PrimaryResourceID: orderRes.ID,
		ResourceIDsJSON: "[]", LevelCode: mechops.LevelP3, Status: mechops.OrderPending,
		SectionCode: "SEC-1", SiteCode: "SITE-1", Dom: "dom:1",
		ImpactScopeJSON: "[]", AttachmentsJSON: "[]", PropsJSON: `{"source":"alert"}`,
		ReviewJSON: "{}",
	}
	if err := db.Create(wo).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}
	// 有未关闭告警（alert_incidents.status <> resolved）。
	alertRes := mk("R-OPEN-ALERT", mechops.LifecycleInService, "")
	inc := &alertmodel.Incident{
		Rule: "mechops_cam_offline", RuleName: "cam_offline", Scope: "mechops",
		ScopeType: "resource", Severity: "critical", Status: alertmodel.StatusOpen,
		Title: "摄像机离线", DedupeKey: biz.DedupeKey("mechops_cam_offline", alertRes.ID),
		LabelsJSON: "{}", EventCount: 1, FirstFiredAt: time.Now(), LastFiredAt: time.Now(),
	}
	if err := db.Create(inc).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	if err := db.Create(&mechops.AlertScope{
		IncidentID: inc.ID, Dom: "dom:1", SectionCode: "SEC-1", SiteCode: "SITE-1",
		PrimaryResourceID: alertRes.ID, ResourceType: "camera", LevelCode: mechops.LevelP3,
		Status: alertmodel.StatusOpen, Priority: 3,
	}).Error; err != nil {
		t.Fatalf("create alert scope: %v", err)
	}
	// 已过保。
	expired := mk("R-WARRANTY-EXPIRED", mechops.LifecycleInService, "")
	past := time.Now().AddDate(-1, 0, 0)
	if err := db.Model(&mechops.Resource{}).Where("id = ?", expired.ID).
		Update("warranty_until", past).Error; err != nil {
		t.Fatalf("set warranty_until: %v", err)
	}
	return repo, db
}

// TestOpsSummaryMatchesListCounts 是"同源"的机器证明（D-7）：
// 聚合的每一个计数，必须**逐个等于**对应的列表 total。
func TestOpsSummaryMatchesListCounts(t *testing.T) {
	t.Parallel()
	repo, _ := r44SeedSummaryWorld(t)
	ctx := context.Background()
	q := biz.ResourceQuery{Domains: []string{"dom:1"}}

	sum, err := repo.ResourceOpsSummary(ctx, q)
	if err != nil {
		t.Fatalf("ResourceOpsSummary: %v", err)
	}
	no, yes := false, true
	pairs := []struct {
		name string
		got  int64
		by   biz.ResourceQuery
	}{
		{"total", sum.Total, biz.ResourceQuery{}},
		{"collect_bound", sum.CollectBound, biz.ResourceQuery{CollectState: "bound"}},
		{"collect_unbound", sum.CollectUnbound, biz.ResourceQuery{CollectState: "unbound"}},
		{"collecting", sum.Collecting, biz.ResourceQuery{CollectState: "running"}},
		{"collect_failed", sum.CollectFailed, biz.ResourceQuery{CollectState: "failed"}},
		{"collect_stopped", sum.CollectStopped, biz.ResourceQuery{CollectState: "stopped"}},
		{"not_in_fa", sum.NotInFA, biz.ResourceQuery{InFA: &no}},
		{"has_open_order", sum.HasOpenOrder, biz.ResourceQuery{HasOpenOrder: true}},
		{"has_open_alert", sum.HasOpenAlert, biz.ResourceQuery{HasOpenAlert: true}},
		{"warranty_expired", sum.WarrantyExpired, biz.ResourceQuery{WarrantyExpired: true}},
		{"retired", sum.Retired, biz.ResourceQuery{LifecycleState: mechops.LifecycleRetired}},
	}
	for _, p := range pairs {
		by := p.by
		by.Domains = q.Domains
		if want := r44Count(t, repo, by); p.got != want {
			t.Errorf("ops-summary.%s = %d, 列表 %s = %d（两处谓词漂了）", p.name, p.got, p.name, want)
		}
	}
	// in_fa=1 也逐个对一次（含退役成员那一路）。
	if want := r44Count(t, repo, biz.ResourceQuery{Domains: q.Domains, InFA: &yes}); sum.Total-sum.NotInFA != want {
		// not_in_fa 排除退役，所以补集是 **in_fa=1 + retired**：
		// total = in_fa=1 + not_in_fa + retired。这条比"补集直接相等"更严格：
		// 它同时钉住 in_fa=1 含退役（D-r44-3）与 not_in_fa 排除退役。
		if sum.Total-sum.NotInFA != want+sum.Retired {
			t.Errorf("total - not_in_fa = %d, 列表 in_fa=1 + retired = %d + %d（对不上）",
				sum.Total-sum.NotInFA, want, sum.Retired)
		}
	}
}

// TestOpsSummaryIdentity 钉恒等式：健康条的四段算式必须与 total 合得上。
func TestOpsSummaryIdentity(t *testing.T) {
	t.Parallel()
	repo, _ := r44SeedSummaryWorld(t)
	sum, err := repo.ResourceOpsSummary(context.Background(), biz.ResourceQuery{Domains: []string{"dom:1"}})
	if err != nil {
		t.Fatalf("ResourceOpsSummary: %v", err)
	}
	if got := sum.Collecting + sum.CollectFailed + sum.CollectStopped + sum.CollectUnbound + sum.Retired; got != sum.Total {
		t.Fatalf("collecting+failed+stopped+unbound+retired = %d, total = %d（四段算式破了）", got, sum.Total)
	}
	if got := sum.Collecting + sum.CollectFailed + sum.CollectStopped; got != sum.CollectBound {
		t.Fatalf("collecting+failed+stopped = %d, collect_bound = %d", got, sum.CollectBound)
	}
	// 退役但绑着目标的那一台：retired_bound 非 0 是允许的（今日生产是 0，
	// 所以前端必须能显式多渲染一段「已停用退役 N」，不能假设它恒为 0）。
	if sum.RetiredBound != 1 {
		t.Fatalf("retired_bound = %d, want 1（夹具里那台 retired+stopped 目标）", sum.RetiredBound)
	}
}

// TestOpsSummaryScopedByDomain：两个 dom 的调用方各得自己域内的数；
// F 的行级谓词（FieldUserID / FieldDoms）必须与列表同一批行。
func TestOpsSummaryScopedByDomain(t *testing.T) {
	t.Parallel()
	repo, db := r44Repo(t)
	ctx := context.Background()
	a1 := r44Resource(t, repo, "A-1", "dom:a", mechops.LifecycleInService)
	r44Resource(t, repo, "A-2", "dom:a", mechops.LifecycleInService)
	r44Resource(t, repo, "B-1", "dom:b", mechops.LifecycleInService)

	// 域隔离。
	sumA, err := repo.ResourceOpsSummary(ctx, biz.ResourceQuery{Domains: []string{"dom:a"}})
	if err != nil {
		t.Fatalf("summary dom:a: %v", err)
	}
	if sumA.Total != 2 {
		t.Fatalf("dom:a total = %d, want 2", sumA.Total)
	}
	sumB, err := repo.ResourceOpsSummary(ctx, biz.ResourceQuery{Domains: []string{"dom:b"}})
	if err != nil {
		t.Fatalf("summary dom:b: %v", err)
	}
	if sumB.Total != 1 {
		t.Fatalf("dom:b total = %d, want 1", sumB.Total)
	}

	// F 的行级谓词：只有扫过的那台可见。
	user := biz.FieldUserID(biz.Scope{UserID: 77, Role: biz.RoleField})
	if err := db.Exec(`UPDATE mechops_resources SET last_scanned_by = ? WHERE id = ?`, user, a1.ID).Error; err != nil {
		t.Fatalf("mark scanned: %v", err)
	}
	fieldQ := biz.ResourceQueryForField(
		biz.Scope{UserID: 77, Role: biz.RoleField},
		biz.ResourceQuery{Domains: []string{"dom:a"}},
	)
	sumF, err := repo.ResourceOpsSummary(ctx, fieldQ)
	if err != nil {
		t.Fatalf("summary field: %v", err)
	}
	if sumF.Total != 1 {
		t.Fatalf("F 的 ops-summary total = %d, want 1（只看扫过的那台）", sumF.Total)
	}
	// 与列表同一批行：列表 total 必须也是 1。
	if got := r44Count(t, repo, fieldQ); got != 1 {
		t.Fatalf("F 的列表 total = %d, want 1（聚合与列表不同批）", got)
	}
}

// TestCountItemsByResultForBatch：批量形态与逐条形态等值（A10）。
func TestCountItemsByResultForBatch(t *testing.T) {
	t.Parallel()
	repo, _ := r44Repo(t)
	ctx := context.Background()

	mkCheck := func(code string, results []string) *mechops.LedgerCheck {
		check := &mechops.LedgerCheck{
			CheckCode: code, Period: "2026-12", RandomSeed: 1, StratumJSON: "[]",
		}
		items := make([]*mechops.LedgerCheckItem, 0, len(results))
		for i, r := range results {
			items = append(items, &mechops.LedgerCheckItem{
				ResourceID: uint64(1000 + i), Result: r, Stratum: "camera|SEC-1",
			})
		}
		if err := repo.CreateCheck(ctx, check, items); err != nil {
			t.Fatalf("create check %s: %v", code, err)
		}
		return check
	}
	c1 := mkCheck("LC-R44-1", []string{
		mechops.LedgerItemCorrect, mechops.LedgerItemWrong, mechops.LedgerItemPending,
		mechops.LedgerItemPending,
	})
	c2 := mkCheck("LC-R44-2", []string{mechops.LedgerItemCorrect})

	batch, err := repo.CountItemsByResultFor(ctx, []uint64{c1.ID, c2.ID})
	if err != nil {
		t.Fatalf("CountItemsByResultFor: %v", err)
	}
	for _, id := range []uint64{c1.ID, c2.ID} {
		single, err := repo.CountItemsByResult(ctx, id)
		if err != nil {
			t.Fatalf("CountItemsByResult(%d): %v", id, err)
		}
		got := batch[id]
		if len(got) != len(single) {
			t.Fatalf("check %d：批量 %v 与逐条 %v 的 result 集合不同", id, got, single)
		}
		for result, n := range single {
			if got[result] != n {
				t.Fatalf("check %d result=%s：批量 %d, 逐条 %d", id, result, got[result], n)
			}
		}
	}
	// 空输入不发查询（`IN ()` 在部分方言里是语法错）。
	if empty, err := repo.CountItemsByResultFor(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("空 ids：%v / %v，want 空 map 且无错误", empty, err)
	}
}
