package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-02 验收（store 侧）：
//
//	① 两次 upsert 同 incident → 1 行、值被覆盖、created_at 不变
//	② 三态值原样存取
//	③ GetLabel 未标注 → (nil, nil)（不是错误）
//	④ 分母坑：status='resolved' 但 resolved_at IS NULL 的行不进分母，进 data_gap
//	⑤ LEFT JOIN 不丢未投影行：admin 分母含它，非 admin 不含
//	⑥ 空表返回空切片、不报错
//	⑦ 导出 total > len(rows) 时 total == Limit+1（截断要能被识别）
//	⑧ unknown 不计入 is_true_true / is_true_false（三态设计最硬的量化理由）

// labelBase 是固定窗口基准（UTC），避免用例随机器时间漂移。
var labelBase = time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

// insertLabelIncident 直接建一行 alert_incidents。
//
// resolvedAt 为 nil 用来造"恢复路径漏写时间"的数据缺口行（设计 §1.3 约束 5）。
func insertLabelIncident(t *testing.T, db *gorm.DB, id uint64, rule, scopeType, status string,
	firedAt time.Time, resolvedAt *time.Time) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_" + rule, RuleName: rule, Scope: "mechops",
		ScopeType: scopeType, Severity: "critical", Status: status, Title: rule,
		DedupeKey:  biz.DedupeKey("mechops_"+rule, id),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, id),
		EventCount: 1, FirstFiredAt: firedAt, LastFiredAt: firedAt, ResolvedAt: resolvedAt,
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert incident %d: %v", id, err)
	}
}

// insertClosedOrder 建一张已关闭工单，把 incident 拉进"门禁覆盖"集合。
func insertClosedOrder(t *testing.T, db *gorm.DB, orderNo string, incidentID uint64) {
	t.Helper()
	row := &mechops.WorkOrder{
		OrderNo: orderNo, Title: orderNo, PrimaryResourceID: 3101,
		ResourceIDsJSON: "[3101]", IncidentID: ptrU64(incidentID),
		LevelCode: mechops.LevelP3, Status: mechops.OrderClosed,
		Dom: "dom:1", SectionCode: "S01",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert order %s: %v", orderNo, err)
	}
}

// insertOpenOrder 建一张非 closed 的工单：它不该让 incident 进 gated。
func insertOpenOrder(t *testing.T, db *gorm.DB, orderNo string, incidentID uint64) {
	t.Helper()
	row := &mechops.WorkOrder{
		OrderNo: orderNo, Title: orderNo, PrimaryResourceID: 3101,
		ResourceIDsJSON: "[3101]", IncidentID: ptrU64(incidentID),
		LevelCode: mechops.LevelP3, Status: mechops.OrderResolved,
		Dom: "dom:1", SectionCode: "S01",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert order %s: %v", orderNo, err)
	}
}

func newLabelTestRepo(t *testing.T) (*Repo, *gorm.DB) {
	t.Helper()
	db := newLedgerDB(t)
	return New(db), db
}

func mustUpsert(t *testing.T, repo *Repo, incidentID uint64, isTrue, rootCause, rework, note string, at time.Time) *biz.AlertLabelRow {
	t.Helper()
	row := &biz.AlertLabelRow{
		IncidentID: incidentID, IsTrue: isTrue, RootCauseConfirmed: rootCause,
		Rework: rework, Note: note, LabeledBy: 4242, LabeledAt: at,
	}
	if err := repo.UpsertLabel(context.Background(), row); err != nil {
		t.Fatalf("UpsertLabel(%d): %v", incidentID, err)
	}
	return row
}

// ---------------------------------------------------------------------------
// ① 幂等 upsert
// ---------------------------------------------------------------------------

func TestUpsertLabelIsIdempotentPerIncident(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	first := mustUpsert(t, repo, 9001, mechops.IsTrueFalse, mechops.RootCauseSuspected,
		mechops.ReworkNo, "初次判断：摄像机未上电", labelBase)
	if first.ID == 0 {
		t.Fatal("UpsertLabel 没有回读 id")
	}
	firstCreated := first.CreatedAt

	second := mustUpsert(t, repo, 9001, mechops.IsTrueTrue, mechops.RootCauseConfirmed,
		mechops.ReworkYes, "复核后改为真故障", labelBase.Add(time.Hour))

	if second.ID != first.ID {
		t.Fatalf("第二次 upsert 换了 id：%d → %d（应该原地 UPDATE）", first.ID, second.ID)
	}
	var n int64
	if err := db.Table("mechops_alert_labels").Count(&n).Error; err != nil {
		t.Fatalf("count labels: %v", err)
	}
	if n != 1 {
		t.Fatalf("标注行数 = %d, want 1（uk_al_incident 保证一 incident 一条）", n)
	}
	got, err := repo.GetLabel(ctx, 9001)
	if err != nil || got == nil {
		t.Fatalf("GetLabel: (%v, %v)", got, err)
	}
	if got.IsTrue != mechops.IsTrueTrue || got.RootCauseConfirmed != mechops.RootCauseConfirmed ||
		got.Rework != mechops.ReworkYes || got.Note != "复核后改为真故障" {
		t.Fatalf("覆写不完整：%+v", got)
	}
	if got.LabeledBy != 4242 {
		t.Fatalf("labeled_by = %d, want 4242", got.LabeledBy)
	}
	if !got.LabeledAt.Equal(labelBase.Add(time.Hour)) {
		t.Fatalf("labeled_at = %s, want 每次覆写（%s）", got.LabeledAt, labelBase.Add(time.Hour))
	}
	// created_at 必须保持第一次的时间：它是"这条标注第一次被写下来"的事实，
	// 覆写它会让审计时间线自相矛盾。
	if !got.CreatedAt.Equal(firstCreated) {
		t.Fatalf("created_at 被覆写：%s → %s", firstCreated, got.CreatedAt)
	}
}

// ---------------------------------------------------------------------------
// ② 三态原样存取
// ---------------------------------------------------------------------------

func TestLabelThreeStateRoundTrip(t *testing.T) {
	t.Parallel()
	repo, _ := newLabelTestRepo(t)
	ctx := context.Background()

	cases := []struct{ isTrue, rootCause, rework string }{
		{mechops.IsTrueTrue, mechops.RootCauseConfirmed, mechops.ReworkYes},
		{mechops.IsTrueFalse, mechops.RootCauseSuspected, mechops.ReworkNo},
		{mechops.IsTrueUnknown, mechops.RootCauseUnknown, mechops.ReworkNo},
	}
	for i, tc := range cases {
		id := uint64(9100 + i)
		mustUpsert(t, repo, id, tc.isTrue, tc.rootCause, tc.rework, "", labelBase)
		got, err := repo.GetLabel(ctx, id)
		if err != nil || got == nil {
			t.Fatalf("GetLabel(%d): (%v, %v)", id, got, err)
		}
		if got.IsTrue != tc.isTrue || got.RootCauseConfirmed != tc.rootCause || got.Rework != tc.rework {
			t.Fatalf("incident %d 三态被改写：got %+v, want %+v", id, got, tc)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 未标注 → (nil, nil)
// ---------------------------------------------------------------------------

func TestGetLabelReturnsNilForUnlabeledIncident(t *testing.T) {
	t.Parallel()
	repo, _ := newLabelTestRepo(t)
	got, err := repo.GetLabel(context.Background(), 999999)
	if err != nil {
		t.Fatalf("未标注不该是错误，got %v", err)
	}
	if got != nil {
		t.Fatalf("未标注应返回 nil，got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// ④ 分母坑：resolved 但 resolved_at 为 NULL
// ---------------------------------------------------------------------------

func TestLabelRateExcludesResolvedWithoutTime(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	// 正常：窗口内已关闭
	insertLabelIncident(t, db, 1, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	mustUpsert(t, repo, 1, mechops.IsTrueTrue, mechops.RootCauseConfirmed, mechops.ReworkNo, "", labelBase)

	// 数据缺口：status='resolved' 但 resolved_at 为 NULL（恢复路径漏写时间）
	insertLabelIncident(t, db, 2, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, nil)
	insertShadowScope(t, db, 2, 3102, "S01", "dom:1", "P2")

	rows, err := repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanLabelRate: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（同一 scope_type 只有一行）", len(rows))
	}
	got := rows[0]
	if got.Resolved != 1 {
		t.Fatalf("分母 = %d, want 1（resolved_at 为 NULL 的行不进分母）", got.Resolved)
	}
	if got.Labeled != 1 {
		t.Fatalf("分子 = %d, want 1", got.Labeled)
	}
	if got.DataGap != 1 {
		t.Fatalf("data_gap = %d, want 1（分母可信的前提是这个数是 0）", got.DataGap)
	}
}

// ---------------------------------------------------------------------------
// ⑤ LEFT JOIN 不丢未投影行
// ---------------------------------------------------------------------------

func TestLabelRateKeepsUnprojectedRowsForAdmin(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	// 已投影的一行
	insertLabelIncident(t, db, 1, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	// 未投影的一行（没有 mechops_alert_scope 记录）
	insertLabelIncident(t, db, 2, "camera_offline", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))

	window := biz.LabelRateQuery{From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour)}

	admin, err := repo.ScanLabelRate(ctx, window)
	if err != nil {
		t.Fatalf("ScanLabelRate(admin): %v", err)
	}
	if len(admin) != 1 || admin[0].Resolved != 2 {
		t.Fatalf("admin 分母 = %+v, want resolved=2（INNER JOIN 会静默丢掉未投影行，标注率虚高）", admin)
	}
	if admin[0].Unprojected != 1 {
		t.Fatalf("unprojected = %d, want 1（投影管道积压要能被看见）", admin[0].Unprojected)
	}

	// 非 admin：dom 过滤让未投影行自然落选（fail-closed 不变）
	scoped, err := repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: window.From, To: window.To, Domains: []string{"dom:1"},
	})
	if err != nil {
		t.Fatalf("ScanLabelRate(scoped): %v", err)
	}
	if len(scoped) != 1 || scoped[0].Resolved != 1 {
		t.Fatalf("非 admin 分母 = %+v, want resolved=1（只看得到自己域内的行）", scoped)
	}
	if scoped[0].Unprojected != 0 {
		t.Fatalf("非 admin 的 unprojected = %d, want 0（未投影行没有 dom，落选）", scoped[0].Unprojected)
	}
}

// TestLabelRateGatedSplit 确认 gated / gated_labeled 只数"有 closed 工单"的。
//
// ⚠️ 这条是 `SUM(CASE WHEN l.id IS NULL ...)` 那类写法最容易错的地方的对偶：
// gated 的判据是**派生表里有没有这一行**，不是工单表的任意状态。
func TestLabelRateGatedSplit(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	// 1：有 closed 工单 + 已标注 → 分子分母都在 gated 里
	insertLabelIncident(t, db, 1, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	insertClosedOrder(t, db, "MO-1", 1)
	mustUpsert(t, repo, 1, mechops.IsTrueFalse, mechops.RootCauseSuspected, mechops.ReworkNo, "", labelBase)

	// 2：有 closed 工单 + 未标注 → 只进 gated 分母
	insertLabelIncident(t, db, 2, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 2, 3102, "S01", "dom:1", "P2")
	insertClosedOrder(t, db, "MO-2", 2)

	// 3：工单还没关闭 → 永远进不了门禁（ungated）
	insertLabelIncident(t, db, 3, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 3, 3103, "S01", "dom:1", "P2")
	insertOpenOrder(t, db, "MO-3", 3)

	rows, err := repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanLabelRate: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	got := rows[0]
	if got.Resolved != 3 || got.Labeled != 1 {
		t.Fatalf("resolved/labeled = %d/%d, want 3/1", got.Resolved, got.Labeled)
	}
	if got.Gated != 2 || got.GatedLabeled != 1 {
		t.Fatalf("gated/gated_labeled = %d/%d, want 2/1（未关闭的工单不算门禁覆盖）",
			got.Gated, got.GatedLabeled)
	}
	// 多对一：同一条 incident 两张 closed 工单不该把它数成两行（派生表 DISTINCT）。
	insertClosedOrder(t, db, "MO-1b", 1)
	rows, err = repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanLabelRate(again): %v", err)
	}
	if rows[0].Gated != 2 {
		t.Fatalf("gated = %d, want 2（同一 incident 的两张工单不能重复计数）", rows[0].Gated)
	}
	if rows[0].Resolved != 3 {
		t.Fatalf("resolved = %d, want 3（join 放大让分母虚高）", rows[0].Resolved)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 空表
// ---------------------------------------------------------------------------

func TestScanLabelRateOnEmptyTable(t *testing.T) {
	t.Parallel()
	repo, _ := newLabelTestRepo(t)
	rows, err := repo.ScanLabelRate(context.Background(), biz.LabelRateQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("空表不该报错：%v", err)
	}
	if rows == nil {
		t.Fatal("空表应返回空切片而不是 nil（JSON 里必须是 []）")
	}
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0", len(rows))
	}
}

// ---------------------------------------------------------------------------
// ⑦ 导出的截断识别
// ---------------------------------------------------------------------------

func TestListLabelsForExportDetectsTruncation(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	for i := uint64(1); i <= 3; i++ {
		insertLabelIncident(t, db, i, "server_unreachable", "resource",
			alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
		mustUpsert(t, repo, i, mechops.IsTrueTrue, mechops.RootCauseConfirmed,
			mechops.ReworkNo, fmt.Sprintf("note-%d", i), labelBase.Add(time.Duration(i)*time.Minute))
	}
	window := biz.LabelExportQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour), Limit: 2,
	}
	rows, total, err := repo.ListLabelsForExport(ctx, window)
	if err != nil {
		t.Fatalf("ListLabelsForExport: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2（Limit 生效）", len(rows))
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3 或 Limit+1=3（调用方据此拒绝整份导出）", total)
	}
	if total <= int64(len(rows)) {
		t.Fatal("被截断时 total 必须 > len(rows)，否则调用方会把半份数据集当成完整的")
	}

	// 不截断时 total == len(rows)
	window.Limit = 10
	rows, total, err = repo.ListLabelsForExport(ctx, window)
	if err != nil {
		t.Fatalf("ListLabelsForExport(no trunc): %v", err)
	}
	if len(rows) != 3 || total != 3 {
		t.Fatalf("rows/total = %d/%d, want 3/3", len(rows), total)
	}
	// 导出按 labeled_at 升序（可复现），且 26 列里最关键的三列原文一致。
	if rows[0].Note != "note-1" || rows[2].Note != "note-3" {
		t.Fatalf("导出行序不对：%q ... %q", rows[0].Note, rows[2].Note)
	}
	if rows[0].IsTrue != mechops.IsTrueTrue || rows[0].RootCauseConfirmed != mechops.RootCauseConfirmed {
		t.Fatalf("导出把金标改写了：%+v", rows[0])
	}
	if rows[0].RuleKey != "mechops_server_unreachable" || rows[0].LevelCode != "P2" {
		t.Fatalf("导出缺规则/分级维度：%+v", rows[0])
	}
}

// TestListLabelsForExportKeepsNullCells 确认空 fa_id / 空 resolved_at 不炸。
//
// 两个真实场景：① 设备没建模进 FA（fa_id 为 NULL）；② 告警还没恢复就被标注
// （resolved_at 为 NULL）——后者用 time.Time 接 NULL 会让整份导出报
// "converting NULL to time.Time is unsupported"。
func TestListLabelsForExportKeepsNullCells(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	insertLabelIncident(t, db, 1, "custom_rule", "resource",
		alertmodel.StatusAcknowledged, labelBase, nil)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P3")
	mustUpsert(t, repo, 1, mechops.IsTrueUnknown, mechops.RootCauseUnknown, mechops.ReworkNo, "", labelBase)

	rows, _, err := repo.ListLabelsForExport(ctx, biz.LabelExportQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ListLabelsForExport: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].FaID != 0 {
		t.Fatalf("fa_id = %d, want 0（NULL 用零值表达，导出留空单元格）", rows[0].FaID)
	}
	if rows[0].ResolvedAt != nil {
		t.Fatalf("resolved_at = %v, want nil", rows[0].ResolvedAt)
	}
	if rows[0].FaCode != "" {
		t.Fatalf("fa_code = %q, want 空串", rows[0].FaCode)
	}
}

// ---------------------------------------------------------------------------
// ⑧ unknown 不进误报率分母
// ---------------------------------------------------------------------------

func TestRuleFalsePositiveExcludesUnknownFromDenominator(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	// 4 条真故障 + 1 条误报 + 5 条无法判断
	for i := uint64(1); i <= 10; i++ {
		insertLabelIncident(t, db, i, "server_unreachable", "resource",
			alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
		isTrue := mechops.IsTrueTrue
		switch {
		case i == 5:
			isTrue = mechops.IsTrueFalse
		case i >= 6:
			isTrue = mechops.IsTrueUnknown
		}
		mustUpsert(t, repo, i, isTrue, mechops.RootCauseSuspected, mechops.ReworkNo, "", labelBase)
	}
	counts, err := repo.RuleFalsePositive(ctx, "mechops_server_unreachable",
		labelBase.Add(-time.Hour), labelBase.Add(time.Hour))
	if err != nil {
		t.Fatalf("RuleFalsePositive: %v", err)
	}
	if counts.TrueCount != 4 || counts.FalseCount != 1 || counts.UnknownCount != 5 {
		t.Fatalf("三态计数 = %+v, want 4/1/5", counts)
	}
	// 分母 = true+false = 5（不是 10）。若把 unknown 塞进某一侧，PRD 5.3 的
	// 20%/15%/10% 阈值就无法解释。
	if got := counts.TrueCount + counts.FalseCount; got != 5 {
		t.Fatalf("误报率分母 = %d, want 5（unknown 不进分母）", got)
	}
	// 规则过滤生效：另一个规则查不到数据。
	other, err := repo.RuleFalsePositive(ctx, "mechops_camera_offline",
		labelBase.Add(-time.Hour), labelBase.Add(time.Hour))
	if err != nil {
		t.Fatalf("RuleFalsePositive(other): %v", err)
	}
	if other != (biz.FPCounts{}) {
		t.Fatalf("别的规则应该全 0，got %+v", other)
	}
}

// timePtrOf 是本文件的时间指针助手（不叫 timePtr：biz 包已有同名函数）。
func timePtrOf(v time.Time) *time.Time { return &v }

// TestScanLabelRateScopeTypeFilter 确认 scope_type 过滤按**显示值**生效。
//
// 存量行的 scope_type 是空串（DDL 默认），显示成 unknown。过滤 'unknown'
// 必须命中它们 —— 直接写 `i.scope_type = 'unknown'` 会一条也查不到。
func TestScanLabelRateScopeTypeFilter(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	insertLabelIncident(t, db, 1, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	insertLabelIncident(t, db, 2, "tunnel_symptom", "", // 存量行：scope_type 空串
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 2, 3102, "S01", "dom:1", "P2")

	window := biz.LabelRateQuery{From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour)}
	all, err := repo.ScanLabelRate(ctx, window)
	if err != nil {
		t.Fatalf("ScanLabelRate: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("rows = %d, want 2（resource 与 unknown 各一行）", len(all))
	}
	if all[0].ScopeType != "resource" || all[1].ScopeType != "unknown" {
		t.Fatalf("分组键 = %q/%q, want resource/unknown（按显示值分组）",
			all[0].ScopeType, all[1].ScopeType)
	}

	only, err := repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: window.From, To: window.To, ScopeType: "unknown",
	})
	if err != nil {
		t.Fatalf("ScanLabelRate(unknown): %v", err)
	}
	if len(only) != 1 || only[0].Resolved != 1 {
		t.Fatalf("unknown 过滤 = %+v, want 1 行 / resolved=1", only)
	}
}

// TestScanLabelRateSymptomRowsGoIntoMainDenominator 是 Q-1 裁决的落点：
// 症状行（scope_type='fa'）计入主分母，并单独成行（不再被排除）。
func TestScanLabelRateSymptomRowsGoIntoMainDenominator(t *testing.T) {
	t.Parallel()
	repo, db := newLabelTestRepo(t)
	ctx := context.Background()

	insertLabelIncident(t, db, 1, "server_unreachable", "resource",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	// 症状行（本期还不产生，但口径现在就要写对）
	insertLabelIncident(t, db, 2, "tunnel_symptom", "fa",
		alertmodel.StatusResolved, labelBase, timePtrOf(labelBase.Add(time.Minute)))
	insertShadowScope(t, db, 2, 3102, "S01", "dom:1", "P2")

	rows, err := repo.ScanLabelRate(ctx, biz.LabelRateQuery{
		From: labelBase.Add(-time.Hour), To: labelBase.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanLabelRate: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2（resource 与 fa 各一行）", len(rows))
	}
	byType := map[string]biz.LabelRateRow{}
	for _, r := range rows {
		byType[r.ScopeType] = r
	}
	if byType["fa"].Resolved != 1 {
		t.Fatalf("fa 行 resolved = %d, want 1（症状计入主分母且单列成行）", byType["fa"].Resolved)
	}
}
