package mechops

// ---------------------------------------------------------------------------
// T-03 验收：关单门禁 + 标注用例 + T-19 误报率端口
//
//	① 未标注关单 → ErrLabelRequired **且** errors.Is(err, errs.ErrConflict)
//	   （两条都要：前者给前端走弹窗分支，后者保证忘记 mapError 时退化成 409
//	    而不是 500）
//	② 已标注 → 放行且 UpdateOrder 被调用一次
//	③ 无 incident 的工单（现场报修 / 台账整改）→ 放行
//	④ cancelled 无门禁
//	⑤ Labels==nil → ErrNotWiredYet（fail-closed，不是 409、不是放行）
//	⑥ note 512 个中文字符通过，513 个 → 400
//	⑦ 三问缺一 → 400
//	⑧ falsePositiveAdapter：分母 <10 → hasData=false；unknown 不进分母
//	⑨ 查询失败（不是"查不到"）→ 原样上抛，不变 409
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

type labelService struct {
	svc       *Service
	labels    *fakeLabelRepo
	alerts    *fakeAlertRepo
	resources *fakeResourceRepo
	orders    *fakeOrderRepo
}

func newLabelService(t *testing.T) *labelService {
	t.Helper()
	labels := newLabelsForTests()
	alerts := newFakeAlertRepo()
	resources := newFakeResourceRepo()
	orders := newFakeOrderRepo()
	svc := New(Options{Labels: labels, Alerts: alerts, Resources: resources, Orders: orders})
	return &labelService{svc: svc, labels: labels, alerts: alerts, resources: resources, orders: orders}
}

// addIncident 建一条告警和它指向的设备（同一 dom）。
func (h *labelService) addIncident(id uint64, dom string) *IncidentRow {
	res := h.resources.add(&mechops.Resource{
		ResourceCode: fmt.Sprintf("CAM-%d", id), Name: "camera",
		ResourceType: "camera", SiteID: 1, SectionCode: "SEC-1", Dom: dom,
	}, "")
	return h.alerts.add(id, res.ID)
}

// addOrder 直接放一张工单进仓储（绕开 CreateOrder，这样 ID 可控）。
//
// Resolution 必须非空：T-29 起 `resolved→closed` 上的**第一道**门禁是"处置
// 措施未填"（resolution_missing，零依赖，排在标注之前）。本文件量的是标注
// 门禁，所以先让单据满足"活干完了"，否则每条用例都会停在第一道门上。
func (h *labelService) addOrder(id uint64, incidentID *uint64, status, level string) *mechops.WorkOrder {
	o := &mechops.WorkOrder{
		ID: id, OrderNo: fmt.Sprintf("MO-%d", id), IncidentID: incidentID,
		Status: status, LevelCode: level, Dom: "dom-a", SectionCode: "SEC-1",
		Title: "摄像机离线", Resolution: "已更换摄像机电源", ReviewJSON: "{}",
	}
	h.orders.orders[id] = o
	return o
}

func validAnswer() LabelAnswer {
	return LabelAnswer{
		IsTrue:             mechops.IsTrueFalse,
		RootCauseConfirmed: mechops.RootCauseSuspected,
		Rework:             mechops.ReworkNo,
		Note:               "现场确认为摄像机未上电，非采集误判",
	}
}

// ---------------------------------------------------------------------------
// ① 未标注不能关单
// ---------------------------------------------------------------------------

func TestCloseOrderRequiresAlertLabel(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9001, "dom-a")
	order := h.addOrder(88, &inc.ID, mechops.OrderResolved, mechops.LevelP3)

	_, err := h.svc.TransitionOrder(context.Background(), superScope(), order.ID, mechops.OrderClosed, "")
	if err == nil {
		t.Fatal("未标注的工单被关掉了")
	}
	if !errors.Is(err, ErrLabelRequired) {
		t.Fatalf("err = %v, want ErrLabelRequired（前端据此弹出关单三问）", err)
	}
	// 这条是"忘记在 mapError 里单列"的兜底：必须仍然能被识别成 409。
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, 必须同时 wrap errs.ErrConflict（否则前端看到的是 500）", err)
	}
	if len(h.orders.updates) != 0 {
		t.Fatalf("门禁拦下后不该写工单，却写了 %d 次", len(h.orders.updates))
	}
	// 错误文本要能定位到具体是哪张单、哪条告警。
	if !strings.Contains(err.Error(), "9001") || !strings.Contains(err.Error(), "88") {
		t.Fatalf("错误文本缺少定位信息：%q", err.Error())
	}
}

// ② 已标注 → 放行
func TestCloseOrderPassesWhenLabeled(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9002, "dom-a")
	order := h.addOrder(89, &inc.ID, mechops.OrderResolved, mechops.LevelP3)

	if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, validAnswer()); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	detail, err := h.svc.TransitionOrder(context.Background(), superScope(), order.ID, mechops.OrderClosed, "关单")
	if err != nil {
		t.Fatalf("已标注却关不掉：%v", err)
	}
	if detail.Order.Status != mechops.OrderClosed {
		t.Fatalf("status = %s, want closed", detail.Order.Status)
	}
	if len(h.orders.updates) != 1 {
		t.Fatalf("UpdateOrder 调用 %d 次, want 1", len(h.orders.updates))
	}
	// 门禁是**读**操作：判定过程不该写标注。
	if h.labels.upserts != 1 {
		t.Fatalf("标注 upsert 次数 = %d, want 1（门禁不许写标注）", h.labels.upserts)
	}
}

// ②b 多对一：同一 incident 的第二张工单关闭时，标注已存在 → 直接放行。
func TestSecondOrderOnSameIncidentReusesLabel(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9003, "dom-a")
	first := h.addOrder(90, &inc.ID, mechops.OrderResolved, mechops.LevelP3)
	second := h.addOrder(91, &inc.ID, mechops.OrderResolved, mechops.LevelP3)

	if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, validAnswer()); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	for _, id := range []uint64{first.ID, second.ID} {
		if _, err := h.svc.TransitionOrder(context.Background(), superScope(), id, mechops.OrderClosed, ""); err != nil {
			t.Fatalf("工单 %d 关闭失败：%v（标注的粒度是 incident，不是工单）", id, err)
		}
	}
	if h.labels.upserts != 1 {
		t.Fatalf("标注行数被写了 %d 次, want 1（多对一不该撞 uk_al_incident）", h.labels.upserts)
	}
}

// ③ 无 incident 的工单豁免（现场报修 / 台账整改）
func TestCloseOrderWithoutIncidentIsExempt(t *testing.T) {
	h := newLabelService(t)
	// 现场报修与台账整改都不设 IncidentID —— 要求它们标注等于让它们永远关不掉。
	order := h.addOrder(92, nil, mechops.OrderResolved, mechops.LevelP3)

	if _, err := h.svc.TransitionOrder(context.Background(), superScope(), order.ID, mechops.OrderClosed, ""); err != nil {
		t.Fatalf("无告警的工单必须能关：%v（漏报不该变成无法上报）", err)
	}
	if len(h.orders.updates) != 1 {
		t.Fatalf("UpdateOrder 调用 %d 次, want 1", len(h.orders.updates))
	}
	// IncidentID 指向 0 也算"没有 incident"（指针非 nil 但值为 0 的脏数据）。
	zero := uint64(0)
	h.addOrder(93, &zero, mechops.OrderResolved, mechops.LevelP3)
	if _, err := h.svc.TransitionOrder(context.Background(), superScope(), 93, mechops.OrderClosed, ""); err != nil {
		t.Fatalf("incident_id=0 也必须豁免：%v", err)
	}
}

// ④ cancelled 不设门禁
func TestCancelOrderHasNoLabelGate(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9004, "dom-a")
	// pending → cancelled 是合法边；此时用户还没排查，逼他标注只会得到 unknown。
	order := h.addOrder(94, &inc.ID, mechops.OrderPending, mechops.LevelP3)

	if _, err := h.svc.TransitionOrder(context.Background(), superScope(), order.ID, mechops.OrderCancelled, "误报，作废"); err != nil {
		t.Fatalf("取消不该被标注门禁拦住：%v（取消的常见原因就是误报本身）", err)
	}
}

// ⑤ 端口没装配 → 501
func TestCloseOrderWithoutLabelPortIsNotWired(t *testing.T) {
	orders := newFakeOrderRepo()
	svc := New(Options{Orders: orders}) // 故意不装配 Labels
	incID := uint64(9005)
	orders.orders[95] = &mechops.WorkOrder{
		ID: 95, OrderNo: "MO-95", IncidentID: &incID, Status: mechops.OrderResolved,
		LevelCode: mechops.LevelP3, Dom: "dom-a", ReviewJSON: "{}",
		// 处置措施先满足：本用例量的是"标注端口没装配 → 501"，不是第一道门禁。
		Resolution: "已复位",
	}

	_, err := svc.TransitionOrder(context.Background(), superScope(), 95, mechops.OrderClosed, "")
	if err == nil {
		t.Fatal("端口没装配却放行了关单")
	}
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet（501 fail-closed，不是 409）", err)
	}
	if errors.Is(err, ErrLabelRequired) {
		t.Fatal("装配缺陷不能报成业务拒绝：运维会去催用户标注而不是查 bootstrap")
	}
}

// ⑨ "查不了"不是"查不到"
func TestCloseOrderSurfacesLookupFailure(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9006, "dom-a")
	order := h.addOrder(96, &inc.ID, mechops.OrderResolved, mechops.LevelP3)
	h.labels.rateErr = errors.New("connection reset by peer")

	_, err := h.svc.TransitionOrder(context.Background(), superScope(), order.ID, mechops.OrderClosed, "")
	if err == nil {
		t.Fatal("查询失败却放行了关单")
	}
	if errors.Is(err, ErrLabelRequired) {
		t.Fatalf("err = %v, 数据库故障必须报 500，不能报 409", err)
	}
	if !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("原始错误被吞掉了：%v", err)
	}
}

// ---------------------------------------------------------------------------
// ⑥ ⑦ 作答校验
// ---------------------------------------------------------------------------

func TestPutAlertLabelValidatesAnswers(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9007, "dom-a")

	// ⑥ note 按 rune 校验：512 个中文字符必须通过（len() 会是 1536 字节）。
	ok := validAnswer()
	ok.Note = strings.Repeat("测", LabelNoteMaxRunes)
	if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, ok); err != nil {
		t.Fatalf("512 个中文字符的 note 被拒了：%v（必须按 rune 校验）", err)
	}
	// 513 → 400
	tooLong := validAnswer()
	tooLong.Note = strings.Repeat("测", LabelNoteMaxRunes+1)
	if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, tooLong); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（note 超长）", err)
	}

	// ⑦ 三问缺一
	for _, tc := range []struct {
		name string
		in   LabelAnswer
	}{
		{"缺 is_true", LabelAnswer{RootCauseConfirmed: mechops.RootCauseUnknown, Rework: mechops.ReworkNo}},
		{"缺 root_cause", LabelAnswer{IsTrue: mechops.IsTrueTrue, Rework: mechops.ReworkNo}},
		{"缺 rework", LabelAnswer{IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseUnknown}},
		{"is_true 是布尔字面量", LabelAnswer{IsTrue: "1", RootCauseConfirmed: mechops.RootCauseUnknown, Rework: mechops.ReworkNo}},
		{"rework 是 unknown", LabelAnswer{IsTrue: mechops.IsTrueUnknown, RootCauseConfirmed: mechops.RootCauseUnknown, Rework: "unknown"}},
	} {
		if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, tc.in); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("%s：err = %v, want ErrInvalid（部分作答不能落库）", tc.name, err)
		}
	}
	// 校验失败不该写库
	if h.labels.upserts != 1 {
		t.Fatalf("upsert 次数 = %d, want 1（校验失败的行不该落库）", h.labels.upserts)
	}
}

// 域校验：别的 dom 的告警不能标。
func TestPutAlertLabelRequiresDomain(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9008, "dom-b")
	sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom-a"}}

	if _, err := h.svc.PutAlertLabel(context.Background(), sc, inc.ID, validAnswer()); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden（跨域标注）", err)
	}
}

// GetAlertLabel：未标注返回 nil 而不是错误。
func TestGetAlertLabelReturnsNilBeforeAnnotating(t *testing.T) {
	h := newLabelService(t)
	inc := h.addIncident(9009, "dom-a")

	got, err := h.svc.GetAlertLabel(context.Background(), superScope(), inc.ID)
	if err != nil {
		t.Fatalf("未标注不该是错误：%v", err)
	}
	if got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
	if _, err := h.svc.PutAlertLabel(context.Background(), superScope(), inc.ID, validAnswer()); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	got, err = h.svc.GetAlertLabel(context.Background(), superScope(), inc.ID)
	if err != nil || got == nil {
		t.Fatalf("GetAlertLabel: (%v, %v)", got, err)
	}
	if got.LabeledBy != superScope().UserID {
		t.Fatalf("labeled_by = %d, want %d", got.LabeledBy, superScope().UserID)
	}
	if got.IsTrue != mechops.IsTrueFalse {
		t.Fatalf("is_true = %q, want false", got.IsTrue)
	}
}

// ---------------------------------------------------------------------------
// ⑧ T-19 误报率端口
// ---------------------------------------------------------------------------

func TestFalsePositiveAdapterNeedsMinimumSample(t *testing.T) {
	h := newLabelService(t)
	ctx := context.Background()

	// 端口由 newService 自愈装配（零 bootstrap 改动）——没装就是这条链断了。
	if h.svc.dep.FalsePositive == nil {
		t.Fatal("Labels 已装配时 FalsePositive 必须被自愈接上（否则 T-19 的闸门永远打不开）")
	}

	// 样本 9（4 真 + 5 假）→ 还不到下限
	h.labels.fp["mechops_camera_offline"] = FPCounts{TrueCount: 4, FalseCount: 5}
	rate, has, err := h.svc.dep.FalsePositive.FalsePositiveRate(ctx, "mechops_camera_offline")
	if err != nil {
		t.Fatalf("FalsePositiveRate: %v", err)
	}
	if has {
		t.Fatalf("hasData = true（样本 9 < %d）：一条标注不该决定规则生死", MinFPRSample)
	}
	if rate != 0 {
		t.Fatalf("rate = %v, want 0（hasData=false 时不该给出一个能被当成结论的数字）", rate)
	}

	// 样本 10（5 真 + 5 假）→ 0.5
	h.labels.fp["mechops_camera_offline"] = FPCounts{TrueCount: 5, FalseCount: 5}
	rate, has, err = h.svc.dep.FalsePositive.FalsePositiveRate(ctx, "mechops_camera_offline")
	if err != nil {
		t.Fatalf("FalsePositiveRate: %v", err)
	}
	if !has {
		t.Fatal("样本 10 >= MinFPRSample，hasData 必须为 true")
	}
	if rate != 0.5 {
		t.Fatalf("rate = %v, want 0.5", rate)
	}

	// unknown **不进分母**：再加 100 条 unknown，比率必须一个字不变。
	h.labels.fp["mechops_camera_offline"] = FPCounts{TrueCount: 5, FalseCount: 5, UnknownCount: 100}
	rate, has, err = h.svc.dep.FalsePositive.FalsePositiveRate(ctx, "mechops_camera_offline")
	if err != nil || !has {
		t.Fatalf("FalsePositiveRate: (%v, %v)", has, err)
	}
	if rate != 0.5 {
		t.Fatalf("rate = %v, want 0.5（unknown 进分母会让「无法判断」被算成误报或真故障）", rate)
	}
}

func TestFalsePositiveAdapterSurfacesQueryFailure(t *testing.T) {
	h := newLabelService(t)
	h.labels.fpErr = errors.New("db is down")
	if _, has, err := h.svc.dep.FalsePositive.FalsePositiveRate(context.Background(), "r"); err == nil {
		t.Fatalf("查询失败必须上抛（hasData=%v），不能报成「还没有数据」", has)
	}
}

func TestFalsePositiveAdapterWindowIsBounded(t *testing.T) {
	h := newLabelService(t)
	if _, _, err := h.svc.dep.FalsePositive.FalsePositiveRate(context.Background(), "r"); err != nil {
		t.Fatalf("FalsePositiveRate: %v", err)
	}
	span := h.labels.fpWindow.to.Sub(h.labels.fpWindow.from)
	if span != labelFPWindow {
		t.Fatalf("回看窗口 = %s, want %s（端口签名没有窗口参数，由适配器定死）", span, labelFPWindow)
	}
}

// TestGovernanceGateOpensWithAnnotations 是"顺带闭环"的端到端断言：
//
// T-19 的 NextStage 在 shadow 满两周后要看误报率，没有数据一律拦住。T-21 接上
// 端口之后，样本够了、误报率达标 → 必须允许进 canary。这条用例钉的是"闸门
// 真的能开"，而不只是"端口非 nil"。
func TestGovernanceGateOpensWithAnnotations(t *testing.T) {
	h := newLabelService(t)
	shadowEntered := labelTestNow.Add(-15 * 24 * time.Hour)

	// 还没有标注数据 → 卡住（这是既有行为，不能被 T-21 改坏）
	verdict := NextStage(
		RuleStageState{RuleKey: "r", Stage: StageShadow, EnteredAt: shadowEntered},
		labelTestNow, StageStats{FalsePositiveHasData: false, CanarySites: CanaryMinSites})
	if verdict.Reason != StageReasonNoFalsePositive {
		t.Fatalf("reason = %q, want %q（没有数据时宁可卡住）", verdict.Reason, StageReasonNoFalsePositive)
	}

	// 接上端口后：10 条标注里 1 条误报 = 10% ≤ 20% → 放行。
	// 标注按平台侧规则键（"mechops_" + template_code）聚合，stageStats 会把
	// template_code 翻译成这个键再查端口（47 r21 复验 N1）。
	h.labels.fp["mechops_r"] = FPCounts{TrueCount: 9, FalseCount: 1}
	stats, err := h.svc.stageStats(context.Background(), "r", labelTestNow)
	if err != nil {
		t.Fatalf("stageStats: %v", err)
	}
	if !stats.FalsePositiveHasData {
		t.Fatal("stageStats 没从标注端口取到数据：T-19 的闸门仍然打不开")
	}
	// 这条用例只验"标注数据能不能把误报率那道闸门打开"。中心覆盖是另一道
	// 闸门（PRD §5.2 的 2 个中心），本 fake 没有装配 Sites/Alerts 端口，
	// 所以在这里显式给到门槛值 —— 覆盖不足的情形由
	// governance_uc_test.go 的 TestNextStageBlocksCanaryWithoutTwoCentres 覆盖。
	stats.CanarySites = CanaryMinSites
	verdict = NextStage(
		RuleStageState{RuleKey: "r", Stage: StageShadow, EnteredAt: shadowEntered},
		labelTestNow, stats)
	if verdict.Next != StageCanary {
		t.Fatalf("verdict = %+v, want 进入 canary（误报率 10%% <= 20%%）", verdict)
	}
}

// labelTestNow 是固定的"现在"，避免 NextStage 的 2 周/4 周断言随机器时间漂移。
var labelTestNow = time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
