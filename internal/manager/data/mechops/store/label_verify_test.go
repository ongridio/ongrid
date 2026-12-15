package store

// ---------------------------------------------------------------------------
// T-21 独立验证（QA）：真 SQLite + 真 store.Repo + 真 biz.Service，三层贯通。
//
// 与工程师自测（alert_label_e2e_test.go / label_rate_test.go）的区别：本文件
// **逐条按验收原文造数据**，并且专门针对三处最容易写错的量化口径设了"反例"：
//
//	① 未标注关单 → 409 哨兵（ErrLabelRequired + errs.ErrConflict 同时在链上）
//	② 一 incident 一条：第二次是 UPDATE，表里行数恒为 1，created_at 不被覆写
//	③ 标注率 = M/N，分母按 resolved_at 切窗（按 labeled_at 切会得到 >100%）
//	④ 导出 26 列 / dataset_version 首列 / 空 fa_id 与空 fault_family 空单元格
//
// 五个边界：无 incident 豁免、cancelled 不拦、unknown 不进误报率分母、
// LEFT JOIN 不丢未投影 incident、T-19 闸门在样本够了之后真的能开。
//
// 所有 helper 都带 vfy 前缀，避免与同包既有测试辅助函数撞名。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// vfyEnv 是一条三层贯通的验证回路。
//
// csv 是 mechops 的 service 层（CSV 渲染在那一层）：验收 ④ 要断言的是"最终
// 写进 CSV 的单元格"，不是 biz 的中间结构，所以这里必须经过它。
type vfyEnv struct {
	t    *testing.T
	db   *gorm.DB
	repo *Repo
	svc  *biz.Service
	csv  *svc.Service
	base time.Time
}

// newVfyEnv 建一个隔离库，并把生产形状的端口全部接上。
//
// RuleStages 也接同一个 *Repo：T-19 的准入闸门要用真实阶段存储才走得到
// SetRuleStage（canary 的落库）。
func newVfyEnv(t *testing.T) *vfyEnv {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	domain := biz.New(biz.Options{
		Labels: repo, Alerts: repo, Resources: repo, Orders: repo, RuleStages: repo,
	})
	return &vfyEnv{
		t: t, db: db, repo: repo, base: time.Now().Truncate(time.Second),
		svc: domain,
		// iam 传 nil 是安全的：本文件的调用都显式传 Scope，不走 tenantctx 解析。
		csv: svc.New(domain, nil),
	}
}

// admin 是全域视角：domFilter 拿到 nil（不过滤），未投影 incident 才会被计入
// unprojected 而不是被 dom IN (...) 掉。
func (e *vfyEnv) admin() biz.Scope {
	return biz.Scope{UserID: 4242, UserName: "qa", IsSuperuser: true}
}

func (e *vfyEnv) window() biz.LabelRateQuery {
	return biz.LabelRateQuery{From: e.base.Add(-time.Hour), To: e.base.Add(time.Hour)}
}

func (e *vfyEnv) exportWindow() biz.LabelExportQuery {
	return biz.LabelExportQuery{From: e.base.Add(-time.Hour), To: e.base.Add(time.Hour)}
}

// vfyResource 建一台设备（域校验与导出维度列都要它）。
func (e *vfyEnv) vfyResource(code, dom string) *mechops.Resource {
	e.t.Helper()
	res := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", Dom: dom, Enabled: true,
	}
	if err := e.db.Create(res).Error; err != nil {
		e.t.Fatalf("create resource %s: %v", code, err)
	}
	return res
}

// vfyIncident 建一条告警。resolvedAt 为 nil → resolved_at IS NULL（数据缺口）。
func (e *vfyEnv) vfyIncident(id uint64, rule, scope, status, scopeType string,
	resolvedAt *time.Time, faID *uint64, family string, resourceID uint64) *alertmodel.Incident {
	e.t.Helper()
	inc := &alertmodel.Incident{
		ID: id, Rule: rule, RuleName: rule, Scope: scope, ScopeType: scopeType,
		Severity: "critical", Status: status, Title: "验证用告警 " + rule,
		DedupeKey:  biz.DedupeKey(rule, id),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, resourceID),
		EventCount: 2, FirstFiredAt: e.base.Add(-2 * time.Hour), LastFiredAt: e.base.Add(-time.Hour),
		ResolvedAt: resolvedAt, FaID: faID, FaultFamily: family,
	}
	if err := e.db.Create(inc).Error; err != nil {
		e.t.Fatalf("create incident %d: %v", id, err)
	}
	return inc
}

// vfyProject 建投影行（mechops_alert_scope）。不建 = 未投影。
func (e *vfyEnv) vfyProject(incidentID, resourceID uint64, dom, section, level string) {
	e.t.Helper()
	insertShadowScope(e.t, e.db, incidentID, resourceID, section, dom, level)
}

// vfyLabel 直接写一条标注（绕开 biz 的时间基准，用来构造跨窗标注）。
func (e *vfyEnv) vfyLabel(incidentID uint64, answer biz.LabelAnswer, labeledAt time.Time) {
	e.t.Helper()
	if err := e.repo.UpsertLabel(context.Background(), &biz.AlertLabelRow{
		IncidentID:         incidentID,
		IsTrue:             answer.IsTrue,
		RootCauseConfirmed: answer.RootCauseConfirmed,
		Rework:             answer.Rework,
		Note:               answer.Note,
		LabeledBy:          4242,
		LabeledAt:          labeledAt,
	}); err != nil {
		e.t.Fatalf("upsert label on incident %d: %v", incidentID, err)
	}
}

// vfyAnswer 是一条合法的三问作答。
func vfyAnswer(isTrue string) biz.LabelAnswer {
	return biz.LabelAnswer{
		IsTrue:             isTrue,
		RootCauseConfirmed: mechops.RootCauseConfirmed,
		Rework:             mechops.ReworkNo,
		Note:               "qa",
	}
}

// vfyOrder 建一张工单。incidentID = nil 表示无告警的单（现场报修/台账整改）。
func (e *vfyEnv) vfyOrder(no string, incidentID *uint64, resourceID uint64,
	level, status, dom, props string) *mechops.WorkOrder {
	e.t.Helper()
	order := &mechops.WorkOrder{
		OrderNo: no, Title: "验证工单 " + no, PrimaryResourceID: resourceID,
		ResourceIDsJSON: fmt.Sprintf("[%d]", resourceID), IncidentID: incidentID,
		LevelCode: level, Status: status, Dom: dom, SectionCode: "S01", SiteCode: "SITE-1",
		// T-29 起 `resolved→closed` 上的**第一道**门禁是"处置措施未填"
		// （resolution_missing，零依赖，排在标注之前）。本文件量的是标注门禁，
		// 所以 fixture 先让单据满足"活干完了"，否则每条用例都会停在第一道门上。
		Resolution:      "已处置（QA fixture）",
		ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: props, ReviewJSON: "{}",
	}
	if err := e.db.Create(order).Error; err != nil {
		e.t.Fatalf("create order %s: %v", no, err)
	}
	return order
}

// labelRowCount 直接数表里的行数（不看任何一层投影）。
func (e *vfyEnv) labelRowCount() int64 {
	e.t.Helper()
	var n int64
	if err := e.db.Table("mechops_alert_labels").Count(&n).Error; err != nil {
		e.t.Fatalf("count labels: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// 验收 ①：未标注不能关单（409 + mechops.label_required），标完再关 → 成功
// ---------------------------------------------------------------------------

func TestVerifyAcceptance1GateBlocksCloseUntilLabeled(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8001", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)
	inc := e.vfyIncident(8001, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	e.vfyProject(inc.ID, res.ID, "dom:1", "S01", "P3")
	order := e.vfyOrder("MO-V1", &inc.ID, res.ID, mechops.LevelP3, mechops.OrderResolved, "dom:1", "{}")

	// 未标注 → 必须被拦，且错误链上两个哨兵都在（一个给状态码、一个给错误码）。
	_, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderClosed, "关单")
	if err == nil {
		t.Fatal("未标注的工单被关掉了：关单三问门禁没有生效")
	}
	if !errors.Is(err, biz.ErrLabelRequired) {
		t.Fatalf("err = %v, want biz.ErrLabelRequired（不是 mechops.conflict）", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v，必须同时 wrap errs.ErrConflict 才拿得到 409", err)
	}
	if errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v，端口装上了却报 not_wired", err)
	}
	// 文案要指明是哪张单的哪条 incident（前端弹窗与运维排障都靠它）。
	if !strings.Contains(err.Error(), "8001") {
		t.Fatalf("错误文案没提 incident id：%q", err.Error())
	}

	// 工单必须停在 resolved（拦下时不能有半写）。
	after, getErr := e.repo.GetOrder(ctx, order.ID)
	if getErr != nil {
		t.Fatalf("GetOrder: %v", getErr)
	}
	if after.Status != mechops.OrderResolved {
		t.Fatalf("拦下后工单状态 = %s, want resolved（不该有半写）", after.Status)
	}

	// 标注（走真实 biz 用例：封闭集合校验 + 域校验 + ON CONFLICT 写入）
	row, err := e.svc.PutAlertLabel(ctx, e.admin(), inc.ID, vfyAnswer(mechops.IsTrueFalse))
	if err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	if row.ID == 0 || row.IncidentID != inc.ID {
		t.Fatalf("标注回执异常：%+v", row)
	}

	// 标完再关 → 成功
	detail, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderClosed, "关单")
	if err != nil {
		t.Fatalf("已标注后关单仍失败：%v", err)
	}
	if detail.Order.Status != mechops.OrderClosed || detail.Order.ClosedAt == nil {
		t.Fatalf("关单后 status=%s closed_at=%v, want closed 且有 closed_at",
			detail.Order.Status, detail.Order.ClosedAt)
	}
}

// 标注门禁先报，标完即放行：P1 且没标注、没复盘时先报 label_required；标注之后
// 两道门禁都满足 → 直接关单成功（**P1 没复盘也放行**）。
//
// 原来这里证明的是"标注排在复盘之前，两条门禁都还在"。说明书 FR-405 把复盘挪到
// 了「关闭后 24h 内」，复盘不再是关单前置，于是这条用例的另一半变成反向证据：
// 标注补齐后不再有第三道 409（把 review_missing 加回来，第二个 TransitionOrder
// 立刻重新报 conflict，本用例变红）。
func TestVerifyGateOrderLabelFirstThenCloseWithoutReview(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8002", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)
	inc := e.vfyIncident(8002, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	e.vfyProject(inc.ID, res.ID, "dom:1", "S01", "P1")
	// P1 + ReviewJSON="{}"（没复盘）+ 没标注
	order := e.vfyOrder("MO-V2", &inc.ID, res.ID, mechops.LevelP1, mechops.OrderResolved, "dom:1", "{}")

	_, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderClosed, "关单")
	if !errors.Is(err, biz.ErrLabelRequired) {
		t.Fatalf("err = %v, want ErrLabelRequired（标注是全量条件，且排在最前）", err)
	}

	// 标注后 → 关单成功。P1 未复盘不再是 blocker（FR-405：复盘在关单之后 24h 内）。
	if _, err := e.svc.PutAlertLabel(ctx, e.admin(), inc.ID, vfyAnswer(mechops.IsTrueTrue)); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	detail, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderClosed, "关单")
	if err != nil {
		t.Fatalf("标注补齐后关单仍失败：%v（FR-405：复盘不是关单前置）", err)
	}
	if detail.Order.Status != mechops.OrderClosed {
		t.Fatalf("关单后 status = %s, want closed", detail.Order.Status)
	}
	// 关单那一刻必须冻结复盘截止时刻 —— 门禁摘掉之后，"24h 内复盘"全靠这一列。
	if detail.Order.ReviewDueAt == nil {
		t.Fatal("关单时没冻结 review_due_at：这张单会永远显示 not_closed，FR-405 失去计时起点")
	}
}

// ---------------------------------------------------------------------------
// 分组与过滤同口径：scope_type 空串（存量行）按显示值 'unknown' 归组，且
// 用 scope_type=unknown 过滤时必须能命中它们（否则过滤一条也查不到）。
// ---------------------------------------------------------------------------

func TestVerifyLegacyEmptyScopeTypeIsGroupedAsUnknown(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()
	res := e.vfyResource("CAM-8012", "dom:1")
	resolvedAt := e.base.Add(-25 * time.Minute)

	legacy := e.vfyIncident(8801, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "", &resolvedAt, nil, "", res.ID) // scope_type 空串
	e.vfyProject(legacy.ID, res.ID, "dom:1", "S01", "P3")
	e.vfyLabel(legacy.ID, vfyAnswer(mechops.IsTrueTrue), e.base.Add(-20*time.Minute))

	fresh := e.vfyIncident(8802, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	e.vfyProject(fresh.ID, res.ID, "dom:1", "S01", "P3")

	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if len(report.ByScopeType) != 2 {
		t.Fatalf("by_scope_type 行数 = %d, want 2（resource + unknown）：%+v",
			len(report.ByScopeType), report.ByScopeType)
	}
	byType := map[string]biz.LabelScopeRow{}
	for _, row := range report.ByScopeType {
		byType[row.ScopeType] = row
	}
	unknownRow, ok := byType[biz.LabelScopeUnknown]
	if !ok {
		t.Fatalf("存量行（scope_type=''）没有归到 unknown：%+v", report.ByScopeType)
	}
	if unknownRow.Resolved != 1 || unknownRow.Labeled != 1 {
		t.Fatalf("unknown 行 = %+v, want 1/1", unknownRow)
	}
	if r, ok := byType[biz.LabelScopeResource]; !ok || r.Resolved != 1 || r.Labeled != 0 {
		t.Fatalf("resource 行 = %+v, want 1/0", byType[biz.LabelScopeResource])
	}

	// 过滤必须按显示值：scope_type=unknown 要命中存量行。
	q := e.window()
	q.ScopeType = biz.LabelScopeUnknown
	filtered, err := e.svc.LabelRateReport(ctx, e.admin(), q)
	if err != nil {
		t.Fatalf("LabelRateReport(filter=unknown): %v", err)
	}
	if filtered.Overall.ResolvedIncidents != 1 || filtered.Overall.Labeled != 1 {
		t.Fatalf("filter=unknown 的分母/分子 = %d/%d, want 1/1"+
			"（过滤与分组必须同口径，否则过滤一条也查不到）",
			filtered.Overall.ResolvedIncidents, filtered.Overall.Labeled)
	}
}

// ---------------------------------------------------------------------------
// 验收 ②：一 incident 一条 —— 第二次是覆盖，行数恒为 1
// ---------------------------------------------------------------------------

func TestVerifyAcceptance2SecondLabelOverwritesInPlace(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8003", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)
	inc := e.vfyIncident(8003, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	e.vfyProject(inc.ID, res.ID, "dom:1", "S01", "P3")

	first, err := e.svc.PutAlertLabel(ctx, e.admin(), inc.ID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseConfirmed,
		Rework: mechops.ReworkNo, Note: "第一次：真故障",
	})
	if err != nil {
		t.Fatalf("PutAlertLabel(1): %v", err)
	}
	if n := e.labelRowCount(); n != 1 {
		t.Fatalf("第一次写入后行数 = %d, want 1", n)
	}
	firstCreated := first.CreatedAt

	second, err := e.svc.PutAlertLabel(ctx, e.admin(), inc.ID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueFalse, RootCauseConfirmed: mechops.RootCauseUnknown,
		Rework: mechops.ReworkYes, Note: "复核改判：误报",
	})
	if err != nil {
		t.Fatalf("PutAlertLabel(2): %v", err)
	}
	if n := e.labelRowCount(); n != 1 {
		t.Fatalf("第二次写入后行数 = %d, want 1（必须是 UPDATE，不是新增）", n)
	}
	if second.ID != first.ID {
		t.Fatalf("第二次换了 id：%d → %d", first.ID, second.ID)
	}
	if !second.CreatedAt.Equal(firstCreated) {
		t.Fatalf("created_at 被覆写了：%v → %v（首次写入的时刻是事实）",
			firstCreated, second.CreatedAt)
	}
	// 回读确认三问都被覆写成新值（不是"新行写对了、旧行还在"）。
	got, err := e.svc.GetAlertLabel(ctx, e.admin(), inc.ID)
	if err != nil {
		t.Fatalf("GetAlertLabel: %v", err)
	}
	if got == nil || got.IsTrue != mechops.IsTrueFalse ||
		got.RootCauseConfirmed != mechops.RootCauseUnknown || got.Rework != mechops.ReworkYes ||
		got.Note != "复核改判：误报" {
		t.Fatalf("覆写后的行 = %+v, want false/unknown/yes", got)
	}

	// 报表里分子只算 1（幂等 upsert 不该重复计数），且读到的是覆写后的值。
	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Overall.Labeled != 1 {
		t.Fatalf("labeled = %d, want 1", report.Overall.Labeled)
	}
	if report.Answers.IsTrue.False != 1 || report.Answers.IsTrue.True != 0 {
		t.Fatalf("is_true 分布 = %+v, want 只有 false=1", report.Answers.IsTrue)
	}
}

// ---------------------------------------------------------------------------
// 验收 ③：标注率 = M/N，分母按 resolved_at 切窗
// ---------------------------------------------------------------------------

func TestVerifyAcceptance3RateUsesResolvedAtWindow(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8004", "dom:1")
	inWindow := func(offset time.Duration) *time.Time {
		v := e.base.Add(offset)
		return &v
	}

	// A：窗口内关闭，但**标注发生在一年前** → 仍要算进分子。
	//    这一行就是"按 labeled_at 切窗"的探针：切错维度它就会掉出分子。
	incA := e.vfyIncident(8101, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", inWindow(-30*time.Minute), nil, "", res.ID)
	e.vfyProject(incA.ID, res.ID, "dom:1", "S01", "P3")
	e.vfyLabel(incA.ID, vfyAnswer(mechops.IsTrueTrue), e.base.Add(-365*24*time.Hour))

	// B：窗口内关闭，没标注 → 只进分母。给它一张已关闭工单，才能验 gated 口径。
	incB := e.vfyIncident(8102, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", inWindow(-20*time.Minute), nil, "", res.ID)
	e.vfyProject(incB.ID, res.ID, "dom:1", "S01", "P3")
	e.vfyOrder("MO-V3", &incB.ID, res.ID, mechops.LevelP3, mechops.OrderClosed, "dom:1", "{}")

	// C：**窗口外**关闭，但标注就在窗口内 → 既不能进分子也不能进分母。
	//    切错维度（按 labeled_at）会让它被算进来，比率虚高。
	incC := e.vfyIncident(8103, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", inWindow(-72*time.Hour), nil, "", res.ID)
	e.vfyProject(incC.ID, res.ID, "dom:1", "S01", "P3")
	e.vfyLabel(incC.ID, vfyAnswer(mechops.IsTrueFalse), e.base.Add(-10*time.Minute))

	// D：窗口内关闭、**没有投影行**、已标注 → LEFT JOIN 下必须进分母与分子。
	incD := e.vfyIncident(8104, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", inWindow(-10*time.Minute), nil, "", res.ID)
	e.vfyLabel(incD.ID, vfyAnswer(mechops.IsTrueTrue), e.base.Add(-9*time.Minute))

	// E：别的域（scope='alert'）→ 与 T-18 同口径，不进 mechops 的分母。
	incE := e.vfyIncident(8105, "alert_cpu_high", "alert",
		alertmodel.StatusResolved, "resource", inWindow(-15*time.Minute), nil, "", res.ID)
	e.vfyLabel(incE.ID, vfyAnswer(mechops.IsTrueFalse), e.base.Add(-14*time.Minute))

	// F：处理中（acknowledged）→ 不是"已关闭"，不进分母（约束 2）。
	incF := e.vfyIncident(8106, "mechops_server_unreachable", "mechops",
		"acknowledged", "resource", inWindow(-12*time.Minute), nil, "", res.ID)
	e.vfyLabel(incF.ID, vfyAnswer(mechops.IsTrueFalse), e.base.Add(-11*time.Minute))

	// G：status='resolved' 但 resolved_at IS NULL → 数据缺口，只进 data_gap。
	//    给它投影行，让 unprojected 这条断言只对 D 计数（数据缺口行在
	//    unprojected 里也会被数一遍，两条口径都是"字面定义"的后果，不该在这条
	//    用例里混在一起断言）。
	incG := e.vfyIncident(8107, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", nil, nil, "", res.ID)
	e.vfyProject(incG.ID, res.ID, "dom:1", "S01", "P3")
	e.vfyLabel(incG.ID, vfyAnswer(mechops.IsTrueTrue), e.base.Add(-8*time.Minute))

	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}

	// 分母 = {A, B, D} = 3；分子 = {A, D} = 2。
	if report.Overall.ResolvedIncidents != 3 {
		t.Fatalf("分母 = %d, want 3（A/B/D；C 在窗口外、E 别的域、F 未关闭、G 没有 resolved_at）",
			report.Overall.ResolvedIncidents)
	}
	if report.Overall.Labeled != 2 {
		t.Fatalf("分子 = %d, want 2（A 的标注虽在一年前，但切窗维度是 resolved_at）",
			report.Overall.Labeled)
	}
	if report.Overall.LabelRate == nil {
		t.Fatal("label_rate = null，有分母时不该为空")
	}
	if got := *report.Overall.LabelRate; got < 0.666 || got > 0.667 {
		t.Fatalf("label_rate = %v, want 2/3≈0.667", got)
	}
	if report.Overall.LabelRate != nil && *report.Overall.LabelRate > 1 {
		t.Fatal("标注率 >100%：分子分母的切窗维度不一致")
	}

	// 门禁覆盖口径：只有 B 有已关闭工单，且它没被标注。
	if report.Overall.GatedIncidents != 1 || report.Overall.GatedLabeled != 0 {
		t.Fatalf("gated/gated_labeled = %d/%d, want 1/0",
			report.Overall.GatedIncidents, report.Overall.GatedLabeled)
	}
	if report.Overall.UngatedIncidents != 2 || report.Overall.UngatedLabeled != 2 {
		t.Fatalf("ungated/ungated_labeled = %d/%d, want 2/2",
			report.Overall.UngatedIncidents, report.Overall.UngatedLabeled)
	}

	// 两个诚实披露项：未投影 1（D）、数据缺口 1（G）。
	if report.Overall.UnprojectedIncidents != 1 {
		t.Fatalf("unprojected = %d, want 1（D 没有 mechops_alert_scope 行）",
			report.Overall.UnprojectedIncidents)
	}
	if report.Overall.DataGapResolvedNoTime != 1 {
		t.Fatalf("data_gap_resolved_no_time = %d, want 1（G 恢复了但没写时间）",
			report.Overall.DataGapResolvedNoTime)
	}

	// 窗口切窗维度必须自证：basis 写出来，别让读报表的人猜。
	if report.Window.Basis != "resolved_at" {
		t.Fatalf("window.basis = %q, want resolved_at", report.Window.Basis)
	}
}

// LEFT JOIN 的独立探针（比上面那条更容易读懂，也是变异验证的靶子）：
// 一条未投影且已标注的已关闭 incident 必须在分母里；INNER JOIN 会把它丢掉，
// 分母变小、标注率虚高。
func TestVerifyLeftJoinKeepsUnprojectedIncident(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8005", "dom:1")
	inWindow := e.base.Add(-20 * time.Minute)

	// 已投影、未标注
	projected := e.vfyIncident(8201, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &inWindow, nil, "", res.ID)
	e.vfyProject(projected.ID, res.ID, "dom:1", "S01", "P3")

	// 未投影、已标注
	unprojected := e.vfyIncident(8202, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &inWindow, nil, "", res.ID)
	e.vfyLabel(unprojected.ID, vfyAnswer(mechops.IsTrueTrue), e.base.Add(-19*time.Minute))

	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Overall.ResolvedIncidents != 2 {
		t.Fatalf("分母 = %d, want 2（未投影的 incident 也必须进分母，否则标注率虚高）",
			report.Overall.ResolvedIncidents)
	}
	if report.Overall.Labeled != 1 {
		t.Fatalf("分子 = %d, want 1", report.Overall.Labeled)
	}
	if report.Overall.LabelRate == nil || *report.Overall.LabelRate != 0.5 {
		t.Fatalf("label_rate = %v, want 0.5（INNER JOIN 会算成 1/1=100%%）",
			report.Overall.LabelRate)
	}
	if report.Overall.UnprojectedIncidents != 1 {
		t.Fatalf("unprojected = %d, want 1", report.Overall.UnprojectedIncidents)
	}
}

// ---------------------------------------------------------------------------
// 验收 ④：评测集导出（26 列 / dataset_version 首列 / 空格保留）
// ---------------------------------------------------------------------------

func TestVerifyAcceptance4ExportShape(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8006", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)
	now := e.base.Add(-5 * time.Minute)

	// ① 无 fa_id、fault_family 为空串（存量行）→ 两格都要**留空**但样本保留。
	noFa := e.vfyIncident(8301, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	// ② 已标注但**未恢复**（resolved_at IS NULL）：指针类型这条必须能导出。
	unresolved := e.vfyIncident(8302, "mechops_server_unreachable", "mechops",
		"open", "resource", nil, nil, "", res.ID)
	// ③ 没有标注的 incident：不该出现在导出里。
	unlabeled := e.vfyIncident(8303, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "unreachable", res.ID)

	e.vfyLabel(noFa.ID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueFalse, RootCauseConfirmed: mechops.RootCauseSuspected,
		Rework: mechops.ReworkNo, Note: "",
	}, now)
	e.vfyLabel(unresolved.ID, vfyAnswer(mechops.IsTrueUnknown), now.Add(time.Minute))

	rows, err := e.csv.LabelExportCSV(ctx, e.admin(), e.exportWindow())
	if err != nil {
		t.Fatalf("LabelExportCSV: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("导出行数 = %d, want 2（两条有标注的；未标注的 %d 不该出现）",
			len(rows), unlabeled.ID)
	}

	header := svc.LabelExportHeader
	if len(header) != 26 {
		t.Fatalf("表头 %d 列, want 26", len(header))
	}
	if header[0] != "dataset_version" {
		t.Fatalf("首列 = %q, want dataset_version", header[0])
	}
	// 逐行宽度必须与表头一致：csv.Writer 不校验列数，多一列会让 T-46 整行错位。
	for i, row := range rows {
		if len(row) != len(header) {
			t.Fatalf("第 %d 行 %d 列, want %d：%v", i+1, len(row), len(header), row)
		}
	}

	// 列序（据设计 §1.4）：fa_id=14, fault_family=16, resolved_at=22。
	const colDataset, colFaID, colFaultFamily, colResolvedAt = 0, 14, 16, 22
	idx := map[string]int{}
	for i, h := range header {
		idx[h] = i
	}
	if idx["fa_id"] != colFaID || idx["fault_family"] != colFaultFamily ||
		idx["resolved_at"] != colResolvedAt {
		t.Fatalf("列序与设计 §1.4 不一致：fa_id=%d fault_family=%d resolved_at=%d",
			idx["fa_id"], idx["fault_family"], idx["resolved_at"])
	}

	byIncident := map[string][]string{}
	for _, row := range rows {
		if row[colDataset] != svc.LabelDatasetVersion {
			t.Fatalf("dataset_version = %q, want %q", row[colDataset], svc.LabelDatasetVersion)
		}
		byIncident[row[2]] = row // incident_id 是第 3 列
	}

	noFaRow, ok := byIncident["8301"]
	if !ok {
		t.Fatalf("空 fa_id 的样本被剔除：导出里只剩 %v（评测集会系统性偏向已建模设备）",
			keysOf(byIncident))
	}
	if noFaRow[colFaID] != "" {
		t.Fatalf("空 fa_id 的单元格 = %q, want 空（不是 0、不是 NULL）", noFaRow[colFaID])
	}
	if noFaRow[colFaultFamily] != "" {
		t.Fatalf("空 fault_family 的单元格 = %q, want 空（不与 other 合并）", noFaRow[colFaultFamily])
	}
	if noFaRow[22] == "" {
		t.Fatal("resolved_at 丢了：已恢复的告警必须带恢复时间")
	}

	unresolvedRow, ok := byIncident["8302"]
	if !ok {
		t.Fatal("未恢复就被标注的 incident 没有导出（*time.Time 的存在理由就是这一行）")
	}
	if unresolvedRow[colResolvedAt] != "" {
		t.Fatalf("未恢复的 resolved_at 单元格 = %q, want 空", unresolvedRow[colResolvedAt])
	}

	// 任何单元格都不许出现 NULL 字面量（pandas 会读成字符串、isna() 失效）。
	for _, row := range rows {
		for i, cell := range row {
			if cell == "NULL" || cell == "null" {
				t.Fatalf("第 %d 列出现 %q 字面量：空值必须留空单元格", i, cell)
			}
		}
	}
}

func keysOf(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// "一 incident 一条"不能只靠应用层的 upsert 顺序：uk_al_incident 是唯一的
// 并发防线（先查后写在并发下会撞键）。这里绕开 biz / store，直接往表里插两行
// 同一 incident，验证约束在**库**上真的存在。
func TestVerifyUniqueIndexEnforcesOneLabelPerIncident(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)

	// ① 索引存在且唯一
	type indexRow struct {
		Name   string `gorm:"column:name"`
		Unique int    `gorm:"column:unique"`
	}
	var indexes []indexRow
	if err := e.db.Raw(`PRAGMA index_list('mechops_alert_labels')`).Scan(&indexes).Error; err != nil {
		t.Fatalf("pragma index_list: %v", err)
	}
	var uniqueOnIncident bool
	for _, idx := range indexes {
		if idx.Unique != 1 {
			continue
		}
		var cols []struct {
			Name string `gorm:"column:name"`
		}
		if err := e.db.Raw(fmt.Sprintf(`PRAGMA index_info('%s')`, idx.Name)).Scan(&cols).Error; err != nil {
			t.Fatalf("pragma index_info(%s): %v", idx.Name, err)
		}
		if len(cols) == 1 && cols[0].Name == "incident_id" {
			uniqueOnIncident = true
		}
	}
	if !uniqueOnIncident {
		t.Fatalf("mechops_alert_labels 上没有 incident_id 的唯一索引（索引清单 %+v）："+
			"并发下「一 incident 一条」只能靠运气", indexes)
	}

	// ② 直接插两行同一 incident → 必须被库拒绝
	now := e.base
	row := func() *mechops.AlertLabel {
		return &mechops.AlertLabel{
			IncidentID: 8901, IsTrue: mechops.IsTrueTrue,
			RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkNo,
			LabeledBy: 4242, LabeledAt: now,
		}
	}
	if err := e.db.Create(row()).Error; err != nil {
		t.Fatalf("第一次插入失败：%v", err)
	}
	if err := e.db.Create(row()).Error; err == nil {
		t.Fatal("同一 incident 插入了两行：uk_al_incident 没生效，幂等只活在应用层")
	}
}

// ---------------------------------------------------------------------------
// 边界 ①：无 incident 的工单豁免（现场报修 / 台账整改）
// ---------------------------------------------------------------------------

func TestVerifyOrderWithoutIncidentClosesWithoutLabel(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()
	res := e.vfyResource("CAM-8007", "dom:1")

	cases := []struct {
		name  string
		props string
	}{
		// report_uc.go 建的现场报修单
		{"field_report", `{"source":"field_report","has_incident":false}`},
		// ledger_uc.go 建的台账整改单
		{"ledger_check", `{"source":"ledger_check"}`},
	}
	for i, tc := range cases {
		order := e.vfyOrder(fmt.Sprintf("MO-VN-%d", i), nil, res.ID,
			mechops.LevelP3, mechops.OrderResolved, "dom:1", tc.props)
		detail, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderClosed, "无告警")
		if err != nil {
			t.Fatalf("%s：无 incident 的工单必须能关（要求它标注等于让漏报无法上报）：%v",
				tc.name, err)
		}
		if detail.Order.Status != mechops.OrderClosed {
			t.Fatalf("%s：status = %s, want closed", tc.name, detail.Order.Status)
		}
	}

	// 它们不该在标注口径里凭空造出一个分母。
	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Overall.ResolvedIncidents != 0 {
		t.Fatalf("分母 = %d, want 0（无 incident 的工单不是标注的主体）",
			report.Overall.ResolvedIncidents)
	}
}

// ---------------------------------------------------------------------------
// 边界 ②：cancelled 不拦（取消的常见原因就是误报本身）
// ---------------------------------------------------------------------------

func TestVerifyCancelIsNotGated(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()

	res := e.vfyResource("CAM-8008", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)
	inc := e.vfyIncident(8401, "mechops_server_unreachable", "mechops",
		alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
	e.vfyProject(inc.ID, res.ID, "dom:1", "S01", "P3")

	// pending → cancelled：有任何 incident 关联、没有任何标注。
	order := e.vfyOrder("MO-VC-1", &inc.ID, res.ID, mechops.LevelP3, mechops.OrderPending, "dom:1", "{}")
	detail, err := e.svc.TransitionOrder(ctx, e.admin(), order.ID, mechops.OrderCancelled, "误报，作废")
	if err != nil {
		t.Fatalf("取消被要求标注了（取消是先于排查的动作）：%v", err)
	}
	if detail.Order.Status != mechops.OrderCancelled {
		t.Fatalf("status = %s, want cancelled", detail.Order.Status)
	}

	// assigned → cancelled 同理
	order2 := e.vfyOrder("MO-VC-2", &inc.ID, res.ID, mechops.LevelP3, mechops.OrderAssigned, "dom:1", "{}")
	if _, err := e.svc.TransitionOrder(ctx, e.admin(), order2.ID, mechops.OrderCancelled, "误报"); err != nil {
		t.Fatalf("assigned→cancelled 被拦：%v", err)
	}

	// 而 resolved→closed 仍然拦（证明不是门禁整体失效）。
	order3 := e.vfyOrder("MO-VC-3", &inc.ID, res.ID, mechops.LevelP3, mechops.OrderResolved, "dom:1", "{}")
	if _, err := e.svc.TransitionOrder(ctx, e.admin(), order3.ID, mechops.OrderClosed, "关单"); !errors.Is(err, biz.ErrLabelRequired) {
		t.Fatalf("resolved→closed err = %v, want ErrLabelRequired", err)
	}
}

// ---------------------------------------------------------------------------
// 边界 ③：unknown 不进误报率分母（三态设计最硬的量化理由）
// ---------------------------------------------------------------------------

func TestVerifyUnknownExcludedFromFalsePositiveRate(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()
	res := e.vfyResource("CAM-8009", "dom:1")
	resolvedAt := e.base.Add(-30 * time.Minute)

	// 3 条 true、1 条 false、6 条 unknown → 误报率必须是 1/4=25%，不是 1/10=10%。
	// 全部建投影行：这条用例只验证"unknown 不进分母"，不该同时依赖 JOIN 类型
	// （JOIN 类型由 TestVerifyLeftJoinKeepsUnprojectedIncident 单独盯）。
	answerAt := e.base.Add(-25 * time.Minute)
	mk := func(id uint64, isTrue string) {
		inc := e.vfyIncident(id, "mechops_server_unreachable", "mechops",
			alertmodel.StatusResolved, "resource", &resolvedAt, nil, "", res.ID)
		e.vfyProject(inc.ID, res.ID, "dom:1", "S01", "P3")
		e.vfyLabel(inc.ID, vfyAnswer(isTrue), answerAt)
	}
	for i := 0; i < 3; i++ {
		mk(uint64(8500+i), mechops.IsTrueTrue)
	}
	mk(8510, mechops.IsTrueFalse)
	for i := 0; i < 6; i++ {
		mk(uint64(8520+i), mechops.IsTrueUnknown)
	}

	report, err := e.svc.LabelRateReport(ctx, e.admin(), e.window())
	if err != nil {
		t.Fatalf("LabelRateReport: %v", err)
	}
	if report.Answers.IsTrue.True != 3 || report.Answers.IsTrue.False != 1 ||
		report.Answers.IsTrue.Unknown != 6 {
		t.Fatalf("三态分布 = %+v, want true=3 false=1 unknown=6", report.Answers.IsTrue)
	}
	if report.Answers.FalsePositiveRate == nil {
		t.Fatal("false_positive_rate = null，有 4 个可用样本时不该为空")
	}
	if got := *report.Answers.FalsePositiveRate; got != 0.25 {
		t.Fatalf("false_positive_rate = %v, want 0.25（1/4；把 unknown 算进分母会得到 1/10=0.1）", got)
	}
	// unknown_ratio 高 = 证据不足，是规则侧的待办信号（6/10）。
	if report.Answers.UnknownRatio == nil || *report.Answers.UnknownRatio != 0.6 {
		t.Fatalf("unknown_ratio = %v, want 0.6", report.Answers.UnknownRatio)
	}
}

// ---------------------------------------------------------------------------
// 边界 ④：T-19 准入闸门在样本够了之后真的能开（本次改动之前恒 no_false_positive_data）
// ---------------------------------------------------------------------------

// vfyRule 建一条处于 shadow、已跑满 2 周的规则模板（T-19 的判定输入）。
func (e *vfyEnv) vfyRule(code string) {
	e.t.Helper()
	entered := e.base.Add(-20 * 24 * time.Hour)
	row := &mechops.RuleTemplate{
		TemplateCode: code, NameZh: code, NameEn: code,
		ResourceType: "camera", LevelCode: "P3",
		ExprTemplate: "x > 1", ConditionJSON: "{}",
		NotifyChannelIDsJSON: "[]", AnnotationsJSON: "{}", DefaultActionsJSON: "[]",
		LifecycleStage: biz.StageShadow, StageEnteredAt: &entered,
		Enabled: true, Version: 1,
	}
	if err := e.db.Create(row).Error; err != nil {
		e.t.Fatalf("create rule template %s: %v", code, err)
	}
}

func TestVerifyT19GateOpensWithEnoughLabels(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()
	res := e.vfyResource("CAM-8010", "dom:1")
	const rule = "mechops_gate_probe"
	e.vfyRule(rule)
	resolvedAt := e.base.Add(-40 * time.Minute)
	answerAt := e.base.Add(-35 * time.Minute)

	addLabeled := func(id uint64, isTrue string) {
		inc := e.vfyIncident(id, rule, "mechops", alertmodel.StatusResolved,
			"resource", &resolvedAt, nil, "", res.ID)
		e.vfyLabel(inc.ID, vfyAnswer(isTrue), answerAt)
	}

	// 9 条（8 true + 1 false）：分母 9 < MinFPRSample(10) → hasData=false，必须拦住。
	for i := 0; i < 8; i++ {
		addLabeled(uint64(8600+i), mechops.IsTrueTrue)
	}
	addLabeled(8610, mechops.IsTrueFalse)

	verdict, err := e.svc.EvaluateRuleStage(ctx, rule, e.base)
	if err != nil {
		t.Fatalf("EvaluateRuleStage(9 样本): %v", err)
	}
	if verdict.Reason != biz.StageReasonNoFalsePositive || verdict.To != biz.StageShadow {
		t.Fatalf("9 个样本时 reason=%q to=%q, want %q / shadow（1 条标注不能决定规则生死）",
			verdict.Reason, verdict.To, biz.StageReasonNoFalsePositive)
	}

	// 补到 10 条（9 true + 1 false）→ hasData=true、rate=10% ≤ 20% → 进 canary。
	addLabeled(8611, mechops.IsTrueTrue)
	verdict, err = e.svc.EvaluateRuleStage(ctx, rule, e.base)
	if err != nil {
		t.Fatalf("EvaluateRuleStage(10 样本): %v", err)
	}
	if verdict.To != biz.StageCanary {
		t.Fatalf("10 个样本时 to=%q (reason=%q), want canary（闸门必须真的能开）",
			verdict.To, verdict.Reason)
	}
	if !strings.Contains(verdict.Detail, "10.0%") {
		t.Fatalf("detail = %q, want 含 10.0%% 的误报率", verdict.Detail)
	}

	// 阶段真的要落库（不是只活在返回值里）。
	stage, err := e.repo.GetRuleStage(ctx, rule)
	if err != nil {
		t.Fatalf("GetRuleStage: %v", err)
	}
	if stage.Stage != biz.StageCanary {
		t.Fatalf("落库阶段 = %q, want canary", stage.Stage)
	}
}

// unknown 既不进误报率分母，也不计入"有数据"的样本量。
// 3 true + 1 false + 6 unknown = 10 条标注，但可用样本只有 4 → 仍然拦住。
// 把 unknown 的排除去掉（分母变 10、rate=10%）这条就会红。
func TestVerifyT19GateStaysShutWhenOnlyUnknownFillsTheSample(t *testing.T) {
	t.Parallel()
	e := newVfyEnv(t)
	ctx := context.Background()
	res := e.vfyResource("CAM-8011", "dom:1")
	const rule = "mechops_gate_unknown_probe"
	e.vfyRule(rule)
	resolvedAt := e.base.Add(-40 * time.Minute)
	answerAt := e.base.Add(-35 * time.Minute)

	addLabeled := func(id uint64, isTrue string) {
		inc := e.vfyIncident(id, rule, "mechops", alertmodel.StatusResolved,
			"resource", &resolvedAt, nil, "", res.ID)
		e.vfyLabel(inc.ID, vfyAnswer(isTrue), answerAt)
	}
	for i := 0; i < 3; i++ {
		addLabeled(uint64(8700+i), mechops.IsTrueTrue)
	}
	addLabeled(8710, mechops.IsTrueFalse)
	for i := 0; i < 6; i++ {
		addLabeled(uint64(8720+i), mechops.IsTrueUnknown)
	}

	verdict, err := e.svc.EvaluateRuleStage(ctx, rule, e.base)
	if err != nil {
		t.Fatalf("EvaluateRuleStage: %v", err)
	}
	if verdict.To == biz.StageCanary {
		t.Fatalf("6 条 unknown 被当成了误报率样本（to=canary, detail=%q）："+
			"unknown 是答案不是证据，不能把样本量凑够", verdict.Detail)
	}
	if verdict.Reason != biz.StageReasonNoFalsePositive {
		t.Fatalf("reason = %q, want %q（可用样本 4 < 10）",
			verdict.Reason, biz.StageReasonNoFalsePositive)
	}
}

// ---------------------------------------------------------------------------
// 偏差裁定支撑：导出审计复用 ActionMechopsAlertExport + payload.dataset
// ---------------------------------------------------------------------------

func TestVerifyExportDatasetVersionIsStable(t *testing.T) {
	t.Parallel()
	// 26 列 + 首列 dataset_version 是 T-46 消费脚本的唯一格式契约；
	// 列集合变更必须改版本号（这一条是"两个常量不许各改各的"的守卫）。
	if len(svc.LabelExportHeader) != 26 {
		t.Fatalf("LabelExportHeader 有 %d 列, want 26", len(svc.LabelExportHeader))
	}
	if svc.LabelExportHeader[0] != "dataset_version" {
		t.Fatalf("首列 = %q, want dataset_version", svc.LabelExportHeader[0])
	}
	if svc.LabelDatasetVersion != "mechops-eval-v1" {
		t.Fatalf("dataset version = %q, want mechops-eval-v1", svc.LabelDatasetVersion)
	}
	seen := map[string]struct{}{}
	for _, h := range svc.LabelExportHeader {
		if _, dup := seen[h]; dup {
			t.Fatalf("表头有重复列 %q：CSV 读进来会静默覆盖", h)
		}
		seen[h] = struct{}{}
	}
}
