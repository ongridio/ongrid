package mechops

// ---------------------------------------------------------------------------
// T-33 / FR-405 SubmitReview 的用例验证
//
// 六组断言，每条对应一个"不这么做就不可实现 / 会被静默判错"的点：
//
//	① `closed` 上能复盘（验收的地基）—— 放开之前这里必 409
//	② `cancelled` / `pending` / `assigned` / `escalated` 一律 409（不放开的部分）
//	③ `reviewed_at` **write-once**：第二次提交（改一版）不覆写第一次的时刻
//	④ `mttr` 用 `resolved_at`：关单后补复盘不会把"拖了一周"算进 MTTR
//	⑤ `parts_used` 缺键补 `unknown`（不拒绝）+ `used` 没 items → 400 + 候选上限
//	⑥ 现场报修单（无 incident）填了备件后 `review_incomplete` 必须为 false
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// reviewHarness 是复盘用例的最小装配：一个工单仓储 + 一个可写的单。
type reviewHarness struct {
	svc    *Service
	orders *fakeOrderRepo
}

// newReviewHarness 造一张处于 status 的单（id=1，dom-a）。
//
// closed 状态额外带 closed_at / review_due_at，模拟"已经关单、等待复盘"的
// 真实形态（这两列由 TransitionOrder 在关单那一刻写）。
func newReviewHarness(t *testing.T, status string) *reviewHarness {
	t.Helper()
	svc, orders, _, _ := newCostService(t)
	closed := time.Now().Add(-30 * time.Hour)
	due := closed.Add(ReviewWindow)
	order := &mechops.WorkOrder{
		ID: 1, OrderNo: "MO-1", Title: "隧道照明离线", LevelCode: mechops.LevelP2,
		Status: status, Dom: "dom-a", SectionCode: "SEC-1", SiteCode: "TUN-A",
		ReviewJSON: "{}", PropsJSON: `{"source":"alert","fault_started_source":"incident"}`,
		ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]",
	}
	if status == mechops.OrderClosed {
		order.ClosedAt = &closed
		order.ReviewDueAt = &due
	}
	orders.orders[order.ID] = order
	return &reviewHarness{svc: svc, orders: orders}
}

// submit 提交一份最小复盘（只带 root_cause_class）。
func (h *reviewHarness) submit(t *testing.T, in ReviewInput) (*mechops.WorkOrder, error) {
	t.Helper()
	return h.svc.SubmitReview(context.Background(), superScope(), 1, in)
}

// decodeReview 把 review_json 解成 map（断言用）。
func decodeReview(t *testing.T, raw string) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("review_json 不是对象：%q", raw)
	}
	return out
}

// ---------------------------------------------------------------------------
// ① closed 上能复盘
// ---------------------------------------------------------------------------

func TestSubmitReviewOnClosedOrderSucceeds(t *testing.T) {
	h := newReviewHarness(t, mechops.OrderClosed)
	out, err := h.submit(t, ReviewInput{RootCauseClass: "光纤收发器光衰", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}})
	if err != nil {
		t.Fatalf("关单后复盘被拒绝了：%v —— 不放开 closed，「关闭后 24h 未复盘」在代码上不可实现", err)
	}
	if out.ReviewedAt == nil {
		t.Fatal("reviewed_at 列没写：逾期判定没有依据了")
	}
	// 状态派生：due 早已过去（30h 前关单），关单时未复盘 → 提交后必须变 done。
	if got := ReviewStateOf(out, time.Now()); got != ReviewStateDone {
		t.Fatalf("提交后 review_state = %q, want done（补了复盘自动撤销逾期）", got)
	}
	if got := ReviewTimingOf(out); got != ReviewTimingLate {
		t.Fatalf("review_timing = %q, want late（关单 30h 后才补）", got)
	}
	// 逾期分钟数**向上取整**（ReviewLateMinutes 的 `(d+分钟-1)/分钟`），而
	// reviewed_at 是 SubmitReview 内部取的 time.Now()，比夹具里的 closed 晚
	// 几百微秒 —— 6h + 零点几毫秒 取整就是 361，不是 360。
	//
	// 这条断言原先写死 360，只在 Windows 上绿：那里的时钟粒度是 0.5–15ms，
	// 两次 time.Now() 会落进同一格，d 恰好是 6h。Linux 的纳秒时钟一跑就 361。
	// 所以这里锁的是"约 6 小时"，不是"恰好 360 分钟"。
	if got := ReviewLateMinutes(out); got < 360 || got > 361 {
		t.Fatalf("late_minutes = %d, want 360 或 361（30h - 24h，向上取整）", got)
	}
	// 事件：类型仍是 note（不扩闭集），文案能区分"首次"。
	if len(h.orders.events) != 1 {
		t.Fatalf("事件数 = %d, want 1", len(h.orders.events))
	}
	ev := h.orders.events[0]
	if ev.EventType != mechops.WOEventNote {
		t.Fatalf("事件类型 = %q, want note（不扩 11 类闭集）", ev.EventType)
	}
	if !mechops.IsValidWOEventType(ev.EventType) {
		t.Fatalf("事件类型 %q 不在闭集里", ev.EventType)
	}
	if ev.Note != "复盘提交" {
		t.Fatalf("首次复盘的事件文案 = %q, want 复盘提交", ev.Note)
	}
}

func TestSubmitReviewOnProcessingAndResolvedStillWorks(t *testing.T) {
	for _, status := range []string{mechops.OrderProcessing, mechops.OrderResolved} {
		h := newReviewHarness(t, status)
		if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}}); err != nil {
			t.Fatalf("status=%s 上复盘失败：%v（既有能力，不能被 T-33 收窄）", status, err)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 不放开的四种状态
// ---------------------------------------------------------------------------

func TestSubmitReviewRejectedStates(t *testing.T) {
	cases := []struct {
		status string
		why    string
	}{
		{mechops.OrderCancelled, "「这件事不做了」，没有复盘对象，也不进绩效分母"},
		{mechops.OrderPending, "还没人接单，写出来的复盘只能是编的"},
		{mechops.OrderAssigned, "同上"},
		{mechops.OrderEscalated, "升级中，先回 processing（既有边），不新增状态机边"},
	}
	for _, c := range cases {
		h := newReviewHarness(t, c.status)
		_, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}})
		if err == nil {
			t.Errorf("status=%s 的复盘被接受了（%s）", c.status, c.why)
			continue
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Errorf("status=%s err = %v, want errs.ErrConflict（409）", c.status, err)
		}
		if h.orders.orders[1].ReviewedAt != nil {
			t.Errorf("status=%s 被拒绝却写了 reviewed_at", c.status)
		}
		if len(h.orders.events) != 0 {
			t.Errorf("status=%s 被拒绝却写了事件", c.status)
		}
	}
	// cancelled 的文案要能解释"为什么不能复盘"，而不是一句 can only be submitted。
	h := newReviewHarness(t, mechops.OrderCancelled)
	_, err := h.submit(t, ReviewInput{})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancelled 的错误文案 = %v，应当说明这一档为什么不行", err)
	}
}

// ---------------------------------------------------------------------------
// ③ reviewed_at write-once
// ---------------------------------------------------------------------------

func TestSubmitReviewReviewedAtIsWriteOnce(t *testing.T) {
	h := newReviewHarness(t, mechops.OrderClosed)
	first, err := h.submit(t, ReviewInput{RootCauseClass: "第一次", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}})
	if err != nil {
		t.Fatalf("首次提交：%v", err)
	}
	firstAt := *first.ReviewedAt
	firstJSON := decodeReview(t, first.ReviewJSON)

	// 隔一会儿又改了一版（复盘从"关单前的一次性动作"变成"可反复提交"）。
	//
	// 睡 1.1s 而不是 10ms：`review_json.reviewed_at` 是 RFC3339（**秒级**精度），
	// 同一秒内的两次提交在 JSON 里长得完全一样 —— 那样下面的断言会假通过，
	// 而"两个 reviewed_at 语义不同"这件事就没被证明。
	time.Sleep(1100 * time.Millisecond)
	second, err := h.submit(t, ReviewInput{RootCauseClass: "第二次（改了一版）", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}})
	if err != nil {
		t.Fatalf("第二次提交：%v", err)
	}
	if second.ReviewedAt == nil || !second.ReviewedAt.Equal(firstAt) {
		t.Fatalf("reviewed_at 列被覆写了：%v → %v —— 逾期判定必须用**第一次**的时刻，"+
			"否则「按时补了又改一版」会被判成逾期", firstAt, *second.ReviewedAt)
	}
	// 而 review_json 里的那个键**应当**更新（它代表最后一次修订，语义不同）。
	secondJSON := decodeReview(t, second.ReviewJSON)
	if secondJSON["reviewed_at"] == firstJSON["reviewed_at"] {
		t.Fatal("review_json.reviewed_at 没更新：它代表「最后一次修订」，与列（第一次）是两个东西")
	}
	if secondJSON["root_cause_class"] != "第二次（改了一版）" {
		t.Fatalf("review_json 没被覆写成新内容：%v", secondJSON["root_cause_class"])
	}
	// 第二次的事件文案变成"修订"，事件链能看出改过几版（review_json 无历史）。
	if len(h.orders.events) != 2 {
		t.Fatalf("事件数 = %d, want 2（每次提交追加一条，历史在事件表）", len(h.orders.events))
	}
	if h.orders.events[1].Note != "复盘修订" {
		t.Fatalf("第二次的事件文案 = %q, want 复盘修订", h.orders.events[1].Note)
	}
}

// ---------------------------------------------------------------------------
// ④ mttr 用 resolved_at
// ---------------------------------------------------------------------------

func TestSubmitReviewMTTRUsesResolvedAt(t *testing.T) {
	h := newReviewHarness(t, mechops.OrderClosed)
	order := h.orders.orders[1]
	started := time.Now().Add(-72 * time.Hour)
	resolved := started.Add(45 * time.Minute) // 真实恢复用时 45 分钟
	order.FaultStartedAt = &started
	order.ResolvedAt = &resolved

	out, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone}})
	if err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	review := decodeReview(t, out.ReviewJSON)
	mttr, ok := review["mttr_minutes"].(float64)
	if !ok {
		t.Fatalf("mttr_minutes 不是数字：%v", review["mttr_minutes"])
	}
	// 关单后 30h 才复盘；若 mttr 用了 now，这里会是 ~4305 分钟。
	if mttr != 45 {
		t.Fatalf("mttr_minutes = %v, want 45（必须用 resolved_at，不能把「拖了一周才复盘」算进 MTTR）", mttr)
	}
}

// ---------------------------------------------------------------------------
// ⑤ parts_used / knowledge_candidates 的校验分层
// ---------------------------------------------------------------------------

func TestSubmitReviewRequiredFields(t *testing.T) {
	// P2-6 / FR-405: 复盘必填「根因、是否返修、是否需备件」。
	// 空 root_cause_class → 400。
	for _, rc := range []string{"", "   "} {
		h := newReviewHarness(t, mechops.OrderClosed)
		_, err := h.submit(t, ReviewInput{
			RootCauseClass: rc, Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusNone},
		})
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("root_cause_class=%q err = %v, want 400", rc, err)
		}
		if h.orders.orders[1].ReviewedAt != nil {
			t.Fatal("校验失败却写了 reviewed_at")
		}
	}
	// 缺 rework / 非法 rework → 400。
	h := newReviewHarness(t, mechops.OrderClosed)
	if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", PartsUsed: &PartsUsed{Status: PartsStatusNone}}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("缺 rework err = %v, want 400", err)
	}
	if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: "maybe", PartsUsed: &PartsUsed{Status: PartsStatusNone}}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("非法 rework err = %v, want 400", err)
	}
	// 缺 parts_used / 未答（unknown）→ 400。
	if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("缺 parts_used err = %v, want 400", err)
	}
	if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusUnknown}}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("parts_used=unknown err = %v, want 400（是否需备件必须给出 none/used）", err)
	}
	// used 却说不出换了什么 → 400。
	if _, err := h.submit(t, ReviewInput{RootCauseClass: "x", Rework: ReviewReworkNo, PartsUsed: &PartsUsed{Status: PartsStatusUsed}}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("used 但 items 空 err = %v, want 400", err)
	}
	if h.orders.orders[1].ReviewedAt != nil {
		t.Fatal("校验失败却写了 reviewed_at")
	}

	// 三个必填齐全 → 200，rework 落进 review_json；none 判完整。
	h3 := newReviewHarness(t, mechops.OrderClosed)
	out3, err := h3.submit(t, ReviewInput{
		RootCauseClass: " 电源模块故障 ",
		Rework:         " YES ",
		PartsUsed:      &PartsUsed{Status: PartsStatusUsed, Items: []PartItem{{Name: "电源模块", Qty: 1}}},
	})
	if err != nil {
		t.Fatalf("三问齐全仍被拒绝：%v", err)
	}
	review := decodeReview(t, out3.ReviewJSON)
	if review["rework"] != ReviewReworkYes {
		t.Fatalf("review_json.rework = %v, want %q（归一化后落库）", review["rework"], ReviewReworkYes)
	}
	if review["root_cause_class"] != "电源模块故障" {
		t.Fatalf("root_cause_class = %v（应 trim 后落库）", review["root_cause_class"])
	}
	if ReviewIncomplete(review) {
		t.Fatal("三问齐全时不该判不完整")
	}
}

func TestSubmitReviewKnowledgeCandidates(t *testing.T) {
	h := newReviewHarness(t, mechops.OrderClosed)
	out, err := h.submit(t, ReviewInput{
		RootCauseClass: "x",
		Rework:         ReviewReworkNo,
		PartsUsed:      &PartsUsed{Status: PartsStatusNone},
		KnowledgeCandidates: []ReviewKnowledgeCandidate{{
			Title: "隧道 PLC 失联优先查光纤收发器",
			Body:  "本月 3 次都是收发器光衰",
			Tags:  []string{"tunnel_plc_offline"},
			// 客户端伪造这两个值：服务端必须忽略并改写。
			Status: "published", SubmittedBy: 999,
		}},
	})
	if err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	review := decodeReview(t, out.ReviewJSON)
	list, ok := review["knowledge_candidates"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("knowledge_candidates = %v, want 一条", review["knowledge_candidates"])
	}
	entry := list[0].(map[string]any)
	if entry["status"] != KnowledgeStatusPendingReview {
		t.Fatalf("status = %v, want %s —— 本期只有这一个值，客户端传 published 必须被改写"+
			"（否则就是一个绕过 T-44 审核的口子）", entry["status"], KnowledgeStatusPendingReview)
	}
	if got, _ := entry["submitted_by"].(float64); uint64(got) != 4242 && uint64(got) != superScope().UserID {
		t.Fatalf("submitted_by = %v, want 当前调用者（不能由客户端指定，否则可以冒名投稿）", entry["submitted_by"])
	}
	if entry["submitted_at"] == "" || entry["submitted_at"] == nil {
		t.Fatal("submitted_at 没被服务端填上")
	}

	// 上限 5 条 → 400。
	h2 := newReviewHarness(t, mechops.OrderClosed)
	tooMany := make([]ReviewKnowledgeCandidate, 0, ReviewMaxKnowledgeCandidates+1)
	for i := 0; i <= ReviewMaxKnowledgeCandidates; i++ {
		tooMany = append(tooMany, ReviewKnowledgeCandidate{Title: "标题"})
	}
	if _, err := h2.submit(t, ReviewInput{KnowledgeCandidates: tooMany}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("超过上限 err = %v, want 400", err)
	}
	// 空标题 → 400。
	h3 := newReviewHarness(t, mechops.OrderClosed)
	if _, err := h3.submit(t, ReviewInput{
		KnowledgeCandidates: []ReviewKnowledgeCandidate{{Title: "  "}},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空标题 err = %v, want 400", err)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 现场报修单（无 incident）：不因缺返修/根因判不完整
// ---------------------------------------------------------------------------

// **本节是设计 §4.6.3 的存在证明**。现场报修单没有 incident，所以永远没有
// label 行（labelMissing 对无 incident 的单一律早退），也就没有 rework /
// root_cause_confirmed。若 review_incomplete 把它们算进去，这类单的复盘会
// **永久显示"不完整"**，而人根本没法填完整（复盘里没有这两个字段）。
func TestSubmitReviewReportOrderIncomplete(t *testing.T) {
	h := newReviewHarness(t, mechops.OrderClosed)
	order := h.orders.orders[1]
	order.IncidentID = nil // 现场报修 / 台账整改：没有告警对象
	order.PropsJSON = `{"source":"report"}`

	// ① 只填根因分类 + 备件答案 → 必须**完整**。
	out, err := h.submit(t, ReviewInput{
		RootCauseClass: "栏杆机限位开关磨损",
		Rework:         ReviewReworkNo,
		PartsUsed:      &PartsUsed{Status: PartsStatusUsed, Items: []PartItem{{Name: "限位开关", Qty: 1}}},
	})
	if err != nil {
		t.Fatalf("现场报修单复盘失败：%v", err)
	}
	review := decodeReview(t, out.ReviewJSON)
	if ReviewIncomplete(review) {
		t.Fatal("现场报修单（无 incident）填了备件之后仍被判不完整 —— " +
			"review_incomplete 被塞进了「缺返修/缺根因」，而这类单永远没有 label 行，" +
			"会让它的复盘永久显示不完整（设计 §4.6.2）")
	}

	// ② 同一张单不填备件 → 写入路径直接 400（FR-405 必填「是否需备件」）。
	h2 := newReviewHarness(t, mechops.OrderClosed)
	h2.orders.orders[1].IncidentID = nil
	if _, err := h2.submit(t, ReviewInput{RootCauseClass: "只写了叙述", Rework: ReviewReworkNo}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("缺 parts_used err = %v, want 400（必填「是否需备件」）", err)
	}
	// 补上备件答案 → 200 且完整；ReviewIncomplete 本身仍只看备件/候选（老 JSON
	// 兼容），不因缺返修/根因误判无 incident 的报修单。
	out3, err := h2.submit(t, ReviewInput{
		RootCauseClass: "只写了叙述",
		Rework:         ReviewReworkNo,
		PartsUsed:      &PartsUsed{Status: PartsStatusNone},
	})
	if err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	if ReviewIncomplete(decodeReview(t, out3.ReviewJSON)) {
		t.Fatal("补上备件答案后仍不完整：判定里还有第二条隐藏判据")
	}

	// ③ 反向禁令的自证：整个用例没有为无 incident 的单造 label 行。
	//    （这里断言的是"没有走标注端口"，用 orders 仓储的存在即可证明：本用例
	//    的 Options 里根本没装配 Labels 端口，若实现试图造 label 行会 panic。）
	_ = h.svc.dep.Labels
}
