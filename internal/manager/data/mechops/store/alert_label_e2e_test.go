package store

// ---------------------------------------------------------------------------
// T-05 验收 ①：**三层贯通**的标注闭环（真实 SQLite → 真实 store.Repo →
// 真实 biz.Service）
//
// 一轮走完 FR-305 的四条验收：
//
//	① 未标注关单 → 409 mechops.label_required（错误链里两个哨兵都在）
//	② 标注 → 关单成功
//	③ LabelRateReport 的分子/分母各 +1，比率与答案分布对得上
//	④ ExportLabels 出 1 行，三列金标原文一致、空单元格不写 "NULL"
//
// 为什么不用 fake：T-55 的教训是"工程师各层各用一份 fake，缝从来没被同时穿过"。
// 这条用例把标注的写入（ON CONFLICT 幂等）、门禁的点查、报表的 LEFT JOIN、
// 导出的 25 列投影放在同一条链上跑一次。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// labelE2EFixture 是一轮闭环要用到的三张域外表 + 一张工单。
type labelE2EFixture struct {
	repo       *Repo
	svc        *biz.Service
	incidentID uint64
	orderID    uint64
	resourceID uint64
	base       time.Time
}

// newLabelE2EFixture 建好 incident / scope / resource / order 四行。
//
// incident 已经是 resolved（真实现场：故障恢复了才关单），工单停在 resolved
// 等关单。
//
// ⚠️ base 用 time.Now() 而不是固定常量：`labeled_at` 由 biz 用 time.Now()
// 写入（本地基准），而导出的窗口切在 labeled_at 上 —— 固定一个 2026-12-12
// 的常量会让标注落在窗口外，导出 0 行（这条用例第一版就是这样红的）。而
// resolved_at 用 base-1min，两个窗口都能覆盖它。
func newLabelE2EFixture(t *testing.T) *labelE2EFixture {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Now().Truncate(time.Second)

	res := &mechops.Resource{
		ResourceCode: "CAM-3101", Name: "3号车道摄像机", ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", Dom: "dom:1", Enabled: true,
	}
	if err := db.Create(res).Error; err != nil {
		t.Fatalf("create resource: %v", err)
	}

	resolvedAt := base.Add(-time.Minute)
	inc := &alertmodel.Incident{
		ID: 9001, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Scope: "mechops", ScopeType: "resource", Severity: "critical",
		Status: alertmodel.StatusResolved, Title: "摄像机离线",
		DedupeKey:  biz.DedupeKey("mechops_server_unreachable", res.ID),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, res.ID),
		EventCount: 3, FirstFiredAt: base, LastFiredAt: base, ResolvedAt: &resolvedAt,
	}
	if err := db.Create(inc).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	insertShadowScope(t, db, inc.ID, res.ID, "S01", "dom:1", "P2")

	order := &mechops.WorkOrder{
		OrderNo: "MO-88", Title: "摄像机离线", PrimaryResourceID: res.ID,
		ResourceIDsJSON: fmt.Sprintf("[%d]", res.ID), IncidentID: ptrU64(inc.ID),
		LevelCode: mechops.LevelP3, Status: mechops.OrderResolved,
		Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		// T-29 起关单的第一道门禁是"处置措施未填"（零依赖，排在标注之前）。
		// 这个 fixture 量的是标注门禁，所以先让单据满足"活干完了"。
		Resolution:      "已更换摄像机电源",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}",
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}

	// 生产装配的形状：同一个 *store.Repo 同时充当 Labels / Alerts / Resources / Orders。
	svc := biz.New(biz.Options{Labels: repo, Alerts: repo, Resources: repo, Orders: repo})
	return &labelE2EFixture{
		repo: repo, svc: svc, incidentID: inc.ID,
		orderID: order.ID, resourceID: res.ID, base: base,
	}
}

func (f *labelE2EFixture) scope() biz.Scope {
	return biz.Scope{UserID: 4242, UserName: "field-op", Role: biz.RoleField, IsSuperuser: true}
}

func (f *labelE2EFixture) window() biz.LabelRateQuery {
	return biz.LabelRateQuery{From: f.base.Add(-time.Hour), To: f.base.Add(time.Hour)}
}

// TestE2ELabelGateClosesTheLoop 是 FR-305 四条验收的一条链。
func TestE2ELabelGateClosesTheLoop(t *testing.T) {
	t.Parallel()
	f := newLabelE2EFixture(t)
	ctx := context.Background()

	// ① 未标注关单 → 409 mechops.label_required
	_, err := f.svc.TransitionOrder(ctx, f.scope(), f.orderID, mechops.OrderClosed, "关单")
	if err == nil {
		t.Fatal("未标注的工单被关掉了")
	}
	if !errors.Is(err, biz.ErrLabelRequired) {
		t.Fatalf("err = %v, want ErrLabelRequired", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, 必须同时 wrap errs.ErrConflict（mapError 才会给 409）", err)
	}

	// 报表在标注之前：分母 1、分子 0
	before, err := f.svc.LabelRateReport(ctx, f.scope(), f.window())
	if err != nil {
		t.Fatalf("LabelRateReport(before): %v", err)
	}
	if before.Overall.ResolvedIncidents != 1 || before.Overall.Labeled != 0 {
		t.Fatalf("标注前 分母/分子 = %d/%d, want 1/0",
			before.Overall.ResolvedIncidents, before.Overall.Labeled)
	}
	if before.Overall.LabelRate == nil || *before.Overall.LabelRate != 0 {
		t.Fatalf("label_rate = %v, want 0（有分母、分子为 0）", before.Overall.LabelRate)
	}

	// 标注（真实 ON CONFLICT 写入 + 回读）
	answer := biz.LabelAnswer{
		IsTrue:             mechops.IsTrueFalse,
		RootCauseConfirmed: mechops.RootCauseSuspected,
		Rework:             mechops.ReworkNo,
		Note:               "现场确认为摄像机未上电，非采集误判",
	}
	row, err := f.svc.PutAlertLabel(ctx, f.scope(), f.incidentID, answer)
	if err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	if row.ID == 0 || row.IncidentID != f.incidentID || row.LabeledBy != 4242 {
		t.Fatalf("写入回执异常：%+v", row)
	}

	// ② 关单成功
	detail, err := f.svc.TransitionOrder(ctx, f.scope(), f.orderID, mechops.OrderClosed, "关单")
	if err != nil {
		t.Fatalf("已标注后关单失败：%v", err)
	}
	if detail.Order.Status != mechops.OrderClosed {
		t.Fatalf("status = %s, want closed", detail.Order.Status)
	}

	// ③ 报表分子 +1，答案分布对得上
	after, err := f.svc.LabelRateReport(ctx, f.scope(), f.window())
	if err != nil {
		t.Fatalf("LabelRateReport(after): %v", err)
	}
	if after.Overall.ResolvedIncidents != 1 || after.Overall.Labeled != 1 {
		t.Fatalf("标注后 分母/分子 = %d/%d, want 1/1",
			after.Overall.ResolvedIncidents, after.Overall.Labeled)
	}
	if after.Overall.LabelRate == nil || *after.Overall.LabelRate != 1 {
		t.Fatalf("label_rate = %v, want 1", after.Overall.LabelRate)
	}
	if after.Answers.IsTrue.False != 1 || after.Answers.IsTrue.True != 0 {
		t.Fatalf("is_true 分布 = %+v, want false=1", after.Answers.IsTrue)
	}
	if after.Answers.FalsePositiveRate == nil || *after.Answers.FalsePositiveRate != 1 {
		t.Fatalf("false_positive_rate = %v, want 1（1 条标注且是误报）", after.Answers.FalsePositiveRate)
	}
	// 门禁覆盖：这张单有 closed 工单，所以 gated 分子分母都是 1。
	if after.Overall.GatedIncidents != 1 || after.Overall.GatedLabeled != 1 {
		t.Fatalf("gated/gated_labeled = %d/%d, want 1/1",
			after.Overall.GatedIncidents, after.Overall.GatedLabeled)
	}
	if after.Overall.DataGapResolvedNoTime != 0 {
		t.Fatalf("data_gap = %d, want 0（分母可信的前提）", after.Overall.DataGapResolvedNoTime)
	}
	if after.Overall.UnprojectedIncidents != 0 {
		t.Fatalf("unprojected = %d, want 0（这条 incident 已投影）", after.Overall.UnprojectedIncidents)
	}
	if !after.Overall.MeetsTarget {
		t.Fatalf("100%% 标注率应达标（目标 %v）", biz.LabelRateTarget)
	}

	// ④ 评测集：1 行、三列金标原文一致
	rows, err := f.svc.ExportLabels(ctx, f.scope(), biz.LabelExportQuery{
		From: f.base.Add(-time.Hour), To: f.base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ExportLabels: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("导出行数 = %d, want 1", len(rows))
	}
	got := rows[0]
	if got.LabelID != row.ID || got.IncidentID != f.incidentID {
		t.Fatalf("导出的 id 对不上：label=%d incident=%d", got.LabelID, got.IncidentID)
	}
	// 三列金标必须原样（导出是**数据集**，任何"美化"都会让 T-46 的指标失真）。
	if got.IsTrue != mechops.IsTrueFalse || got.RootCauseConfirmed != mechops.RootCauseSuspected ||
		got.Rework != mechops.ReworkNo {
		t.Fatalf("金标三列被改写：%+v", got)
	}
	if got.Note != answer.Note {
		t.Fatalf("note = %q, want %q", got.Note, answer.Note)
	}
	// 维度列来自 incident / scope / resource 三张表。
	if got.RuleKey != "mechops_server_unreachable" || got.LevelCode != "P2" ||
		got.SectionCode != "S01" || got.Dom != "dom:1" ||
		got.PrimaryResourceID != f.resourceID || got.ResourceCode != "CAM-3101" {
		t.Fatalf("导出维度列不对：%+v", got)
	}
	// 这条告警没有 fa_id（设备没建模进功能体）→ 留空，而不是被剔除。
	if got.FaID != 0 || got.FaCode != "" {
		t.Fatalf("fa_id/fa_code = %d/%q, want 0/空（空 fa_id 的样本必须保留）", got.FaID, got.FaCode)
	}
	if got.ResolvedAt == nil {
		t.Fatal("resolved_at 丢了：关单后的告警必须带上恢复时间")
	}
}

// TestE2ELabelIsRewritableOnce ②"一 incident 一条"：改标注是覆写，不是新增。
func TestE2ELabelIsRewritableOnce(t *testing.T) {
	t.Parallel()
	f := newLabelE2EFixture(t)
	ctx := context.Background()

	first, err := f.svc.PutAlertLabel(ctx, f.scope(), f.incidentID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkNo,
	})
	if err != nil {
		t.Fatalf("PutAlertLabel(1): %v", err)
	}
	second, err := f.svc.PutAlertLabel(ctx, f.scope(), f.incidentID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueFalse, RootCauseConfirmed: mechops.RootCauseUnknown, Rework: mechops.ReworkYes,
	})
	if err != nil {
		t.Fatalf("PutAlertLabel(2): %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("第二次写入了新行：%d → %d", first.ID, second.ID)
	}

	// 报表里只有 1 条标注（`labeled` 不会变成 2）
	report, err := f.svc.LabelRateReport(ctx, f.scope(), f.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Overall.Labeled != 1 {
		t.Fatalf("labeled = %d, want 1（幂等 upsert 不该重复计数）", report.Overall.Labeled)
	}
	if report.Answers.IsTrue.False != 1 || report.Answers.IsTrue.True != 0 {
		t.Fatalf("is_true 分布 = %+v, want only false=1（读到的是覆写后的值）", report.Answers.IsTrue)
	}
	if report.Answers.Rework.Yes != 1 {
		t.Fatalf("rework = %+v, want yes=1", report.Answers.Rework)
	}
}

// TestE2ELabelGateExemptsOrderWithoutIncident 是门禁定义域边界那条：
// 造一条**现场报修**形状的单（不设 IncidentID），确认它能关掉。
func TestE2ELabelGateExemptsOrderWithoutIncident(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	res := &mechops.Resource{
		ResourceCode: "CAM-2", Name: "现场发现的坏设备", ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", Dom: "dom:1", Enabled: true,
	}
	if err := db.Create(res).Error; err != nil {
		t.Fatalf("create resource: %v", err)
	}
	// report_uc.go 建的现场报修单：props.source=field_report，**没有 IncidentID**。
	order := &mechops.WorkOrder{
		OrderNo: "MO-FR-1", Title: "现场报修：摄像机不亮", PrimaryResourceID: res.ID,
		ResourceIDsJSON: fmt.Sprintf("[%d]", res.ID), IncidentID: nil,
		LevelCode: mechops.LevelP3, Status: mechops.OrderResolved,
		Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		// 同上：处置措施是关单的第一道门禁，先满足它才能量到标注豁免。
		Resolution:      "现场紧固接线端子",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
		PropsJSON: `{"source":"field_report","has_incident":false}`, ReviewJSON: "{}",
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order: %v", err)
	}

	svc := biz.New(biz.Options{Labels: repo, Alerts: repo, Resources: repo, Orders: repo})
	sc := biz.Scope{UserID: 4242, Role: biz.RoleField, IsSuperuser: true}
	detail, err := svc.TransitionOrder(ctx, sc, order.ID, mechops.OrderClosed, "现场修好")
	if err != nil {
		t.Fatalf("无告警的现场报修单必须能关：%v（要求它标注等于让漏报无法上报）", err)
	}
	if detail.Order.Status != mechops.OrderClosed {
		t.Fatalf("status = %s, want closed", detail.Order.Status)
	}
	// 它不该在标注报表里凭空造出一个分母（只有 incident 才是标注的主体）。
	report, err := svc.LabelRateReport(ctx, sc, biz.LabelRateQuery{
		From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Overall.ResolvedIncidents != 0 {
		t.Fatalf("分母 = %d, want 0（无 incident 的工单不进标注口径）", report.Overall.ResolvedIncidents)
	}
}
