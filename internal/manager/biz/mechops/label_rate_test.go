package mechops

// ---------------------------------------------------------------------------
// T-05 验收 ②：标注率的**口径矩阵**（8 条）
//
// 分工先说清楚，免得两层互相"证明"对方的错：
//
//   - **SQL 侧的口径**（窗口切 resolved_at 而不是 labeled_at、LEFT JOIN 不丢
//     未投影行、多对一工单不放大分母、数据缺口行不进分母）由
//     data/mechops/store/alert_label_test.go 用真实 SQLite 断言；
//   - **biz 侧的汇总与命名**（分母 = 已关闭 incident、unknown 不进误报率分母、
//     gated + ungated == 分母、空样本 → null 而不是 0、meets_target 阈值、
//     by_scope_type 含症状行、unknown_ratio 的分母是 labeled）由本文件断言。
//
// 用 fake 而不是真实库是有意的：这一层的错误（比率命名错、null 与 0 混淆、
// 分组被合并）与 SQL 无关，用 fake 才能单独把它们钉住。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// rateBase 是固定的窗口基准。
var rateBase = labelTestNow

func rateWindow() LabelRateQuery {
	return LabelRateQuery{From: rateBase.Add(-24 * 3600e9), To: rateBase}
}

func newRateService(t *testing.T, rows ...LabelRateRow) (*Service, *fakeLabelRepo) {
	t.Helper()
	h := newLabelService(t)
	h.labels.rateRows = rows
	return h.svc, h.labels
}

func reportOf(t *testing.T, svc *Service) *LabelRateReport {
	t.Helper()
	report, err := svc.LabelRateReport(context.Background(), superScope(), rateWindow())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	return report
}

// ① 分母 = 已关闭 incident 总数；② 分子 = 已标注
func TestLabelRateDenominatorIsResolvedIncidents(t *testing.T) {
	svc, _ := newRateService(t,
		LabelRateRow{ScopeType: LabelScopeResource, Resolved: 900, Labeled: 880, Gated: 900, GatedLabeled: 880},
		LabelRateRow{ScopeType: LabelScopeFa, Resolved: 100, Labeled: 60, Gated: 40, GatedLabeled: 40},
	)
	report := reportOf(t, svc)
	if report.Overall.ResolvedIncidents != 1000 || report.Overall.Labeled != 940 {
		t.Fatalf("分母/分子 = %d/%d, want 1000/940（各 scope_type 相加）",
			report.Overall.ResolvedIncidents, report.Overall.Labeled)
	}
	if report.Overall.LabelRate == nil {
		t.Fatal("label_rate 是 null，但有样本")
	}
	if got := *report.Overall.LabelRate; got < 0.939 || got > 0.941 {
		t.Fatalf("label_rate = %v, want 0.94", got)
	}
	if report.Overall.MeetsTarget {
		t.Fatalf("94%% 不该达标（目标 %v）", LabelRateTarget)
	}
	if report.Overall.Target != LabelRateTarget {
		t.Fatalf("target = %v, want %v（阈值是 PRD 验收线，不做配置项）", report.Overall.Target, LabelRateTarget)
	}
	// 窗口声明必须带上切窗维度 —— "按 labeled_at 切窗"会得到一个能 >100% 的比率。
	if report.Window.Basis != "resolved_at" {
		t.Fatalf("window.basis = %q, want resolved_at", report.Window.Basis)
	}
	if report.Window.MaxWindowDays != 366 {
		t.Fatalf("max_window_days = %d, want 366（与 T-53 的 1 年保留期对齐）", report.Window.MaxWindowDays)
	}
}

// ⑦ gated + ungated == 分母，且 gated + ungated 的分子之和 == 分子。
func TestLabelRateGatedAndUngatedSumToDenominator(t *testing.T) {
	svc, _ := newRateService(t,
		// 门禁覆盖 900 条关掉了 880；另有 280 条从没走过工单（被直接恢复）
		LabelRateRow{ScopeType: LabelScopeResource, Resolved: 1180, Labeled: 1050, Gated: 900, GatedLabeled: 880},
	)
	report := reportOf(t, svc)
	o := report.Overall
	if o.GatedIncidents+o.UngatedIncidents != o.ResolvedIncidents {
		t.Fatalf("gated(%d) + ungated(%d) != 分母(%d)", o.GatedIncidents, o.UngatedIncidents, o.ResolvedIncidents)
	}
	if o.GatedLabeled+o.UngatedLabeled != o.Labeled {
		t.Fatalf("gated_labeled(%d) + ungated_labeled(%d) != 分子(%d)",
			o.GatedLabeled, o.UngatedLabeled, o.Labeled)
	}
	if o.UngatedIncidents != 280 {
		t.Fatalf("ungated_incidents = %d, want 280（告警被直接恢复、从未走工单的那部分）", o.UngatedIncidents)
	}
	if o.GatedRate == nil || o.LabelRate == nil {
		t.Fatal("两个比率都要给：只给一个必被误读")
	}
	// label_rate < gated_rate 是正常的，差额的来源必须是可见的数字。
	if !(*o.LabelRate < *o.GatedRate) {
		t.Fatalf("label_rate(%v) 应低于 gated_rate(%v)：门禁只覆盖有工单的关闭动作",
			*o.LabelRate, *o.GatedRate)
	}
}

// ⑤ unknown 不进误报率分母；⑧ unknown_ratio 的分母是 labeled。
func TestLabelRateExcludesUnknownFromFalsePositiveRate(t *testing.T) {
	svc, _ := newRateService(t,
		LabelRateRow{
			ScopeType: LabelScopeResource, Resolved: 100, Labeled: 100, Gated: 100, GatedLabeled: 100,
			IsTrueTrue: 70, IsTrueFalse: 20, IsTrueUnknown: 10,
			RootConfirmed: 60, RootSuspected: 30, RootUnknown: 10,
			ReworkYes: 25, ReworkNo: 75,
		},
	)
	report := reportOf(t, svc)
	a := report.Answers
	if a.IsTrue.True != 70 || a.IsTrue.False != 20 || a.IsTrue.Unknown != 10 {
		t.Fatalf("is_true 分布 = %+v, want 70/20/10", a.IsTrue)
	}
	if a.FalsePositiveRate == nil {
		t.Fatal("false_positive_rate 是 null，但有样本")
	}
	// 20 / (70+20) = 0.2222…，**不是** 20/100 = 0.20。
	// 若把 unknown 塞进分母，误报率会被稀释成 20% —— 正好卡在 PRD 的 20% 线上，
	// 一条本该被判"误报超标"的规则会被放行。
	if got := *a.FalsePositiveRate; got < 0.222 || got > 0.223 {
		t.Fatalf("false_positive_rate = %v, want 0.2222（分母 = true+false）", got)
	}
	if a.UnknownRatio == nil {
		t.Fatal("unknown_ratio 是 null，但有样本")
	}
	if got := *a.UnknownRatio; got < 0.099 || got > 0.101 {
		t.Fatalf("unknown_ratio = %v, want 0.10（分母 = labeled）", got)
	}
	if a.Rework.Yes != 25 || a.Rework.No != 75 {
		t.Fatalf("rework 分布 = %+v, want 25/75", a.Rework)
	}
	if a.RootCause.Confirmed != 60 || a.RootCause.Suspected != 30 || a.RootCause.Unknown != 10 {
		t.Fatalf("root_cause 分布 = %+v, want 60/30/10", a.RootCause)
	}
}

// ⑧ 空窗口 → 比率 null 而不是 0
func TestLabelRateIsNullOnEmptyWindow(t *testing.T) {
	svc, _ := newRateService(t)
	report := reportOf(t, svc)
	if report.Overall.LabelRate != nil {
		t.Fatalf("label_rate = %v, want null（没有样本 ≠ 一条都没标）", *report.Overall.LabelRate)
	}
	if report.Overall.GatedRate != nil {
		t.Fatalf("gated_rate = %v, want null", *report.Overall.GatedRate)
	}
	if report.Answers.FalsePositiveRate != nil {
		t.Fatalf("false_positive_rate = %v, want null", *report.Answers.FalsePositiveRate)
	}
	if report.Answers.UnknownRatio != nil {
		t.Fatalf("unknown_ratio = %v, want null", *report.Answers.UnknownRatio)
	}
	if report.Overall.MeetsTarget {
		t.Fatal("没有样本时不该 self-report 达标")
	}
	if report.Overall.ResolvedIncidents != 0 || report.Overall.Labeled != 0 {
		t.Fatalf("计数必须全 0，got %+v", report.Overall)
	}
	// by_scope_type 与 notes 必须是 []（前端拿 null 会崩）。
	if report.ByScopeType == nil {
		t.Fatal("by_scope_type 是 null，必须 []")
	}
	if len(report.Notes) != 3 {
		t.Fatalf("notes = %d 条, want 3（三条口径声明是常驻的）", len(report.Notes))
	}
}

// ⑤（口径侧）症状行计入主分母，但单独成行。
func TestLabelRateKeepsSymptomRowSeparate(t *testing.T) {
	svc, _ := newRateService(t,
		LabelRateRow{ScopeType: LabelScopeResource, Resolved: 1180, Labeled: 1050, Gated: 900, GatedLabeled: 880},
		LabelRateRow{ScopeType: LabelScopeFa, Resolved: 120, Labeled: 100, Gated: 40, GatedLabeled: 40},
	)
	report := reportOf(t, svc)
	if len(report.ByScopeType) != 2 {
		t.Fatalf("by_scope_type = %d 行, want 2（症状必须单列，否则上线当周跳变无法解释）",
			len(report.ByScopeType))
	}
	if report.ByScopeType[1].ScopeType != LabelScopeFa {
		t.Fatalf("第二行 = %q, want %q（fa 已裁定计入主分母）", report.ByScopeType[1].ScopeType, LabelScopeFa)
	}
	if report.Overall.ResolvedIncidents != 1300 {
		t.Fatalf("主分母 = %d, want 1300（症状计入主口径，与 PRD 5.5 的误报率分母同源）",
			report.Overall.ResolvedIncidents)
	}
	if report.ByScopeType[1].Rate == nil || *report.ByScopeType[1].Rate < 0.83 || *report.ByScopeType[1].Rate > 0.84 {
		t.Fatalf("fa 行 rate = %v, want 0.833", report.ByScopeType[1].Rate)
	}
}

// ⑨ meets_target 的边界：正好 95% 达标，94.9% 不达标。
func TestLabelRateMeetsTargetAtExactThreshold(t *testing.T) {
	cases := []struct {
		labeled, resolved int
		want              bool
	}{
		{950, 1000, true},
		{949, 1000, false},
		{1, 1, true},
		{0, 1, false},
	}
	for _, tc := range cases {
		svc, _ := newRateService(t,
			LabelRateRow{ScopeType: LabelScopeResource, Resolved: tc.resolved, Labeled: tc.labeled},
		)
		report := reportOf(t, svc)
		if report.Overall.MeetsTarget != tc.want {
			t.Errorf("%d/%d：meets_target = %v, want %v（阈值 %v）",
				tc.labeled, tc.resolved, report.Overall.MeetsTarget, tc.want, LabelRateTarget)
		}
	}
}

// 窗口与闭集校验
func TestLabelRateWindowValidation(t *testing.T) {
	svc, _ := newRateService(t)
	cases := []struct {
		name string
		q    LabelRateQuery
	}{
		{"to == from", LabelRateQuery{From: rateBase, To: rateBase}},
		{"to < from", LabelRateQuery{From: rateBase, To: rateBase.Add(-3600e9)}},
		{"400 天窗口", LabelRateQuery{From: rateBase.Add(-400 * 24 * 3600e9), To: rateBase}},
		{"scope_type 非法", LabelRateQuery{From: rateBase.Add(-3600e9), To: rateBase, ScopeType: "xx"}},
	}
	for _, tc := range cases {
		if _, err := svc.LabelRateReport(context.Background(), superScope(), tc.q); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("%s：err = %v, want ErrInvalid", tc.name, err)
		}
	}
	// 正好 366 天必须通过（保留期上限就是用它挡的）。
	ok := LabelRateQuery{From: rateBase.Add(-365 * 24 * 3600e9), To: rateBase}
	if _, err := svc.LabelRateReport(context.Background(), superScope(), ok); err != nil {
		t.Fatalf("365 天窗口被拒了：%v", err)
	}
}

// 端口没装配 → 501（三个用例同一个立场）
func TestLabelUseCasesAreNotWiredWithoutRepo(t *testing.T) {
	svc := New(Options{})
	ctx := context.Background()
	if _, err := svc.LabelRateReport(ctx, superScope(), rateWindow()); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("LabelRateReport: err = %v, want ErrNotWiredYet", err)
	}
	if _, err := svc.ExportLabels(ctx, superScope(), LabelExportQuery{
		From: rateBase.Add(-3600e9), To: rateBase,
	}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("ExportLabels: err = %v, want ErrNotWiredYet", err)
	}
	if _, err := svc.GetAlertLabel(ctx, superScope(), 1); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("GetAlertLabel: err = %v, want ErrNotWiredYet", err)
	}
}

// 导出：超上限 → 400，不截断
func TestExportLabelsRefusesPartialDataset(t *testing.T) {
	h := newLabelService(t)
	h.labels.exportRows = []LabelExportRow{{LabelID: 1, IncidentID: 9001}}
	h.labels.exportTotal = LabelExportMaxRows + 1

	_, err := h.svc.ExportLabels(context.Background(), superScope(), LabelExportQuery{
		From: rateBase.Add(-3600e9), To: rateBase,
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（数据集宁可不给，不可给一半）", err)
	}

	// 未超限：Limit 被夹到上限，行数正常返回
	h.labels.exportTotal = 0
	h.labels.exportRows = []LabelExportRow{{LabelID: 1, IncidentID: 9001}, {LabelID: 2, IncidentID: 9002}}
	rows, err := h.svc.ExportLabels(context.Background(), superScope(), LabelExportQuery{
		From: rateBase.Add(-3600e9), To: rateBase,
	})
	if err != nil {
		t.Fatalf("ExportLabels: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if h.labels.lastExport.Limit != LabelExportMaxRows {
		t.Fatalf("limit = %d, want %d", h.labels.lastExport.Limit, LabelExportMaxRows)
	}
}

// 导出的窗口按 labeled_at（与报表的 resolved_at 故意不同）。
func TestExportWindowUsesLabeledAt(t *testing.T) {
	h := newLabelService(t)
	h.labels.exportRows = []LabelExportRow{{LabelID: 1}}
	q := LabelExportQuery{From: rateBase.Add(-3600e9), To: rateBase}
	if _, err := h.svc.ExportLabels(context.Background(), superScope(), q); err != nil {
		t.Fatalf("ExportLabels: %v", err)
	}
	// biz 只负责把窗口原样下推（切窗列由 store 的 WHERE l.labeled_at 决定），
	// 这里钉的是"没有偷偷把窗口换算成别的维度"。
	if !h.labels.lastExport.From.Equal(q.From) || !h.labels.lastExport.To.Equal(q.To) {
		t.Fatalf("下推的窗口 = [%s, %s), want [%s, %s)",
			h.labels.lastExport.From, h.labels.lastExport.To, q.From, q.To)
	}
	// 导出也有 366 天上限（挡住"部分数据已被清理"的窗口）。
	tooWide := LabelExportQuery{From: rateBase.Add(-400 * 24 * 3600e9), To: rateBase}
	if _, err := h.svc.ExportLabels(context.Background(), superScope(), tooWide); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（超过保留期的窗口必须拒绝）", err)
	}
}
