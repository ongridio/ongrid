package mechops

// ---------------------------------------------------------------------------
// T-33 / FR-405 派生闭集的矩阵验证（纯函数层，零 IO）
//
// 五组断言：
//
//	① review_state 四态 + **done 排最前**（"补了复盘自动撤销逾期"的全部实现）
//	② review_timing 三档 + 空（含 `reviewed_at == closed_at` 的边界 → on_time）
//	③ review_late_minutes 与 timing 同源（Late>0 ⟺ timing==late）
//	④ parts_used 三值闭集 + used 必须有 items
//	⑤ knowledge_candidates 上限 5 + title 必填 + **无 incident 的单不因返修/根因
//	   被标不完整**（设计 §4.6.2 的存在证明）
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// reviewBase 是判定用的基准时刻（固定值，与"今天"无关）。
var reviewBase = time.Date(2026, 12, 15, 10, 0, 0, 0, time.Local)

// closedOrder 造一张"已关单"的单：closed_at = 10:00，due = 次日 10:00。
func closedOrder() *mechops.WorkOrder {
	closed := reviewBase
	due := closed.Add(ReviewWindow)
	return &mechops.WorkOrder{
		ID: 1, Status: mechops.OrderClosed,
		ClosedAt: &closed, ReviewDueAt: &due, ReviewJSON: "{}",
	}
}

// reviewedAt 给单打上"第一次复盘"的时刻（返回副本，避免矩阵用例互相污染）。
func reviewedAt(o *mechops.WorkOrder, at time.Time) *mechops.WorkOrder {
	clone := *o
	clone.ReviewedAt = &at
	return &clone
}

// ---------------------------------------------------------------------------
// ① review_state 四态
// ---------------------------------------------------------------------------

func TestReviewStateMatrix(t *testing.T) {
	closed := closedOrder()
	soon := reviewBase.Add(time.Hour)      // 关单后 1h，未到截止
	late := reviewBase.Add(30 * time.Hour) // 关单后 30h，已过截止
	pending := &mechops.WorkOrder{ID: 2, Status: mechops.OrderPending}

	cases := []struct {
		name string
		o    *mechops.WorkOrder
		now  time.Time
		want ReviewState
		why  string
	}{
		{
			name: "未关单 → not_closed", o: pending, now: reviewBase,
			want: ReviewStateNotClosed, why: "没有截止时刻，谈不上逾期",
		},
		{
			name: "已关单未复盘未到期 → pending", o: closed, now: soon,
			want: ReviewStatePending,
		},
		{
			name: "已关单未复盘已过期 → overdue", o: closed, now: late,
			want: ReviewStateOverdue, why: "验收说的「关闭后 24h 未复盘标逾期」",
		},
		{
			name: "已复盘 → done", o: reviewedAt(closed, late), now: late,
			want: ReviewStateDone,
		},
		{
			// **这一条是"可撤销"的全部实现**：同一行（due 早已过去），
			// 只要 reviewed_at 一写，状态立刻从 overdue 变 done，没有任何标记要清。
			name: "逾期后补了复盘 → done（自动撤销）", o: reviewedAt(closed, late), now: late,
			want: ReviewStateDone, why: "补了复盘就自动撤销逾期 —— done 必须排在最前",
		},
		{
			// 关单前就写了复盘（processing 边干边写）：due 还不存在，但 reviewed_at 有值
			// → done（不是 not_closed）。这条会挂在"先判 due"的实现上。
			name: "关单前已写复盘 → done", o: &mechops.WorkOrder{
				ID: 3, Status: mechops.OrderClosed,
				ClosedAt: &reviewBase, ReviewDueAt: ptrTime(reviewBase.Add(ReviewWindow)),
				ReviewedAt: ptrTime(reviewBase.Add(-time.Hour)),
			}, now: soon, want: ReviewStateDone,
			why: "done 排在 due 之前：写过了就是做过了",
		},
	}
	for _, c := range cases {
		if got := ReviewStateOf(c.o, c.now); got != c.want {
			t.Errorf("%s: ReviewStateOf = %q, want %q（%s）", c.name, got, c.want, c.why)
		}
	}
	// nil 安全：详情页在端口没装配时会拿到 nil 单。
	if got := ReviewStateOf(nil, reviewBase); got != "" {
		t.Fatalf("ReviewStateOf(nil) = %q, want 空", got)
	}
	// 闭集自洽：AllReviewStates 与常量一致，且 IsReviewState 认全部四值。
	for _, s := range AllReviewStates() {
		if !IsReviewState(s) {
			t.Fatalf("IsReviewState(%q) = false，但它来自 AllReviewStates()", s)
		}
	}
	if IsReviewState("overdu") || IsReviewState("") {
		t.Fatal("IsReviewState 接受了闭集外的值（拼错的 review_state 会变成「不过滤」）")
	}
}

// 边界：`now` 恰好等于 due 时仍是 pending（`now.After(due)` 为 false）。
// 这条钉住"到期时刻不算逾期"，否则关单后第 24:00:00 整会被判逾期。
func TestReviewStateDueBoundary(t *testing.T) {
	closed := closedOrder()
	if got := ReviewStateOf(closed, *closed.ReviewDueAt); got != ReviewStatePending {
		t.Fatalf("now == due_at 时 = %q, want pending（到期时刻本身不算逾期）", got)
	}
	if got := ReviewStateOf(closed, closed.ReviewDueAt.Add(time.Nanosecond)); got != ReviewStateOverdue {
		t.Fatalf("now == due_at + 1ns 时 = %q, want overdue", got)
	}
}

// ---------------------------------------------------------------------------
// ② review_timing 三档 + 空
// ---------------------------------------------------------------------------

func TestReviewTimingMatrix(t *testing.T) {
	closed := closedOrder()
	due := *closed.ReviewDueAt
	cases := []struct {
		name string
		o    *mechops.WorkOrder
		want ReviewTiming
		why  string
	}{
		{
			name: "未复盘 → 空", o: closed, want: "",
			why: "空串是「还没复盘」，不是第四种及时性",
		},
		{
			name: "processing 边写边干（关单前）", o: &mechops.WorkOrder{
				ID: 9, Status: mechops.OrderProcessing, ReviewedAt: ptrTime(reviewBase),
			}, want: ReviewTimingBeforeClose,
			why: "还没关单就写了 —— 草稿",
		},
		{
			name: "关单前写、之后才关单", o: &mechops.WorkOrder{
				ID: 10, Status: mechops.OrderClosed,
				ClosedAt: ptrTime(reviewBase), ReviewDueAt: &due,
				ReviewedAt: ptrTime(reviewBase.Add(-48 * time.Hour)),
			}, want: ReviewTimingBeforeClose,
			why: "reviewed_at < closed_at：关单那一刻复盘就已经存在了",
		},
		{
			// **边界**：同一秒关单并复盘 → 按时，不是提前。
			name: "reviewed_at == closed_at", o: reviewedAt(closed, reviewBase),
			want: ReviewTimingOnTime,
			why:  "边界归 on_time（`<` 才判 before_close）",
		},
		{
			name: "关单后 1h 复盘 → on_time", o: reviewedAt(closed, reviewBase.Add(time.Hour)),
			want: ReviewTimingOnTime,
		},
		{
			// 边界：恰好在截止时刻复盘仍是按时（`After` 才判 late）。
			name: "reviewed_at == due_at", o: reviewedAt(closed, due),
			want: ReviewTimingOnTime, why: "截止时刻本身不算迟到",
		},
		{
			name: "关单后 30h 复盘 → late", o: reviewedAt(closed, due.Add(6*time.Hour)),
			want: ReviewTimingLate,
		},
	}
	for _, c := range cases {
		if got := ReviewTimingOf(c.o); got != c.want {
			t.Errorf("%s: ReviewTimingOf = %q, want %q（%s）", c.name, got, c.want, c.why)
		}
	}
	// 四档（三值 + 空）自洽。
	for _, v := range AllReviewTimings() {
		if !IsReviewTiming(v) {
			t.Fatalf("IsReviewTiming(%q) = false，但它来自 AllReviewTimings()", v)
		}
	}
	if IsReviewTiming("") {
		t.Fatal("空串不是一种「及时性」，IsReviewTiming(\"\") 必须是 false")
	}
	if IsReviewTiming("ontime") {
		t.Fatal("IsReviewTiming 接受了闭集外的值")
	}
}

// ---------------------------------------------------------------------------
// ③ late_minutes 与 timing 同源
// ---------------------------------------------------------------------------

func TestReviewLateMinutesMirrorsTiming(t *testing.T) {
	closed := closedOrder()
	due := *closed.ReviewDueAt
	cases := []struct {
		at   time.Time
		want int
		why  string
	}{
		{reviewBase.Add(-time.Hour), 0, "关单前写的"},
		{reviewBase, 0, "关单同一刻"},
		{reviewBase.Add(time.Hour), 0, "按时"},
		{due, 0, "**恰好截止**：0 秒差 → on_time 且 0 分钟（向上取整不能把 0 变成 1）"},
		{due.Add(30 * time.Second), 1, "**迟到 30 秒 → 1 分钟**：截断会给 0，而 0 与 timing=late 矛盾"},
		{due.Add(90 * time.Minute), 90, "迟到 90 分钟"},
		{due.Add(30 * time.Hour), 30 * 60, "迟到 30 小时"},
		// 这一格专防"把向上取整写成加一"：25h 是整分钟，向上取整仍是 1500；
		// 写成 `int(d.Minutes())+1` 会得到 1501。
		{due.Add(25 * time.Hour), 1500, "**迟正好 25 小时 → 1500**（防「加一」冒充向上取整）"},
	}
	for _, c := range cases {
		o := reviewedAt(closed, c.at)
		if got := ReviewLateMinutes(o); got != c.want {
			t.Errorf("reviewed_at=%v: ReviewLateMinutes = %d, want %d（%s）", c.at, got, c.want, c.why)
		}
		// 同源断言：Late > 0 ⟺ timing == late。两条公式各写一遍时这一条会红。
		isLate := ReviewTimingOf(o) == ReviewTimingLate
		if isLate != (c.want > 0) {
			t.Errorf("reviewed_at=%v: timing==late = %v，但 late_minutes = %d（两者必须同源）",
				c.at, isLate, c.want)
		}
	}
	if got := ReviewLateMinutes(closed); got != 0 {
		t.Fatalf("未复盘时 late_minutes = %d, want 0（没有数据 ≠ 没有迟到，所以判迟到要看 timing）", got)
	}
}

// ---------------------------------------------------------------------------
// ④ parts_used 三值闭集
// ---------------------------------------------------------------------------

func TestValidatePartsUsed(t *testing.T) {
	cases := []struct {
		name    string
		in      *PartsUsed
		wantErr bool
	}{
		{"缺省（nil）允许", nil, false},
		{"none", &PartsUsed{Status: PartsStatusNone}, false},
		{"used + items", &PartsUsed{Status: PartsStatusUsed, Items: []PartItem{{Name: "电源模块", Qty: 1}}}, false},
		{"unknown", &PartsUsed{Status: PartsStatusUnknown}, false},
		{"used 但没 items → 400", &PartsUsed{Status: PartsStatusUsed}, true},
		{"闭集外的值 → 400", &PartsUsed{Status: "maybe"}, true},
		{"空 status → 400", &PartsUsed{}, true},
	}
	for _, c := range cases {
		err := ValidatePartsUsed(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s：被接受了", c.name)
				continue
			}
			if !errors.Is(err, errs.ErrInvalid) {
				t.Errorf("%s：err = %v，want errs.ErrInvalid（400）", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s：不该报错，got %v", c.name, err)
		}
	}
}

// ---------------------------------------------------------------------------
// ⑤ knowledge_candidates 上限与 title，以及 review_incomplete 的判据
// ---------------------------------------------------------------------------

func TestValidateReviewKnowledgeCandidates(t *testing.T) {
	ok := make([]ReviewKnowledgeCandidate, 0, ReviewMaxKnowledgeCandidates)
	for i := 0; i < ReviewMaxKnowledgeCandidates; i++ {
		ok = append(ok, ReviewKnowledgeCandidate{Title: "标题"})
	}
	if err := ValidateReviewKnowledgeCandidates(ok); err != nil {
		t.Fatalf("正好 %d 条应当允许：%v", ReviewMaxKnowledgeCandidates, err)
	}
	over := append(ok, ReviewKnowledgeCandidate{Title: "第六条"})
	if err := ValidateReviewKnowledgeCandidates(over); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("超过 %d 条 err = %v, want 400", ReviewMaxKnowledgeCandidates, err)
	}
	if err := ValidateReviewKnowledgeCandidates([]ReviewKnowledgeCandidate{{Title: "   "}}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空标题 err = %v, want 400（审核队列里不能出现一行看不见的空白）", err)
	}
}

// **本节是设计 §4.6.2 的存在证明**：现场报修单（无 incident）没有 label 行，
// 于是没有 rework / root_cause_confirmed。判"复盘不完整"时把它们算进去，会让
// 所有现场报修单的复盘永久显示"不完整"，而人根本没法把它填完整。
func TestReviewIncompleteIgnoresReworkAndRootCause(t *testing.T) {
	// 现场报修单的复盘：只有叙述，没有备件（服务端会补 unknown）、没有候选。
	reportOrderReview := map[string]any{
		"root_cause_class": "栏杆机限位开关磨损",
		"timeline":         []any{"到场", "更换限位开关", "试车"},
		"improvements":     []any{},
		"sla_met":          true,
		"mttr_minutes":     float64(35),
		"reviewed_by":      float64(1007),
		"reviewed_at":      "2026-12-15T10:30:00+08:00",
		// ⚠️ 没有 rework / root_cause_confirmed —— 它们不在复盘里，
		// 而在 alert_labels 上（无 incident 的单根本没有那一行）。
	}
	if !ReviewIncomplete(reportOrderReview) {
		t.Fatal("缺 parts_used 时必须是 incomplete=true（这是唯一允许置 true 的原因）")
	}
	// 补上备件答案之后必须变 false —— **不因为缺返修/根因而为 true**。
	reportOrderReview["parts_used"] = map[string]any{"status": PartsStatusNone}
	if ReviewIncomplete(reportOrderReview) {
		t.Fatal("填了备件之后仍被判不完整：判定里被塞进了「缺返修/缺根因」——" +
			"那会让现场报修单的复盘永久显示不完整（设计 §4.6.2）")
	}

	cases := []struct {
		name   string
		review map[string]any
		want   bool
	}{
		{"备件 none", map[string]any{"parts_used": map[string]any{"status": "none"}}, false},
		{"备件 used", map[string]any{"parts_used": map[string]any{"status": "used",
			"items": []any{map[string]any{"name": "电源模块", "qty": float64(1)}}}}, false},
		{"备件 unknown（= 没填）", map[string]any{"parts_used": map[string]any{"status": "unknown"}}, true},
		{"备件缺键", map[string]any{}, true},
		{"备件形状不对", map[string]any{"parts_used": "none"}, true},
		{"候选齐全", map[string]any{
			"parts_used":           map[string]any{"status": "none"},
			"knowledge_candidates": []any{map[string]any{"title": "光纤收发器优先"}},
		}, false},
		{"候选缺 title", map[string]any{
			"parts_used":           map[string]any{"status": "none"},
			"knowledge_candidates": []any{map[string]any{"body": "没有标题的一坨"}},
		}, true},
	}
	for _, c := range cases {
		if got := ReviewIncomplete(c.review); got != c.want {
			t.Errorf("%s: ReviewIncomplete = %v, want %v", c.name, got, c.want)
		}
	}
}

// BuildReviewView 是唯一构造点：七段齐全，且未复盘时 Timing 为空串。
func TestBuildReviewViewShape(t *testing.T) {
	closed := closedOrder()
	closed.ReviewJSON = `{"root_cause_class":"x","parts_used":{"status":"none"}}`
	view := BuildReviewView(closed, reviewBase.Add(time.Hour))
	if view.State != string(ReviewStatePending) || view.Timing != "" {
		t.Fatalf("未复盘：state=%q timing=%q，want pending / 空", view.State, view.Timing)
	}
	if view.DueAt == nil || view.ReviewedAt != nil {
		t.Fatalf("due_at / reviewed_at = %v / %v", view.DueAt, view.ReviewedAt)
	}
	if view.Incomplete {
		t.Fatal("parts_used=none 且无候选时不该 incomplete")
	}
	if view.Review["root_cause_class"] != "x" {
		t.Fatalf("review 段没透传 review_json：%v", view.Review)
	}
	// JSON 形状：review 段必须能序列化（前端与 T-44 直接读它）。
	if _, err := json.Marshal(view); err != nil {
		t.Fatalf("ReviewView 序列化失败：%v", err)
	}

	// 未复盘的单 review_json 可能是 ""（历史行 / 报修单）→ review 段是 {}，不是 null。
	empty := &mechops.WorkOrder{ID: 5, Status: mechops.OrderPending}
	if v := BuildReviewView(empty, reviewBase); v.Review == nil || len(v.Review) != 0 {
		t.Fatalf("空 review_json 时 review 段 = %v, want {}（null 会让前端多一个判空分支）", v.Review)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 变异体检补的真空：判定必须只认**列**，不认 review_json 里的时间戳
// ---------------------------------------------------------------------------

// TestReviewSourceOfTruthIsTheColumn 把"列（首次）"与"JSON（最后一次修订）"
// 故意设成**会得出相反结论**的两个值，再断言判定只认列。
//
// 这一条是 QA 的变异体检发现的真空：此前所有用例的 `ReviewJSON` 都是 `"{}"`，
// 里面没有旧时间戳，于是"读列"与"读 JSON"结果相同 —— **结构上杀不掉那个变异**。
// 而"用 JSON 判逾期"恰恰是本设计要防的那个 bug：
//
//	按时补了复盘、后来又改了一版（JSON 的时间是"改那版"的时刻，已过期）
//	→ 读 JSON 判成 late → **勤奋的人被扣分**。
//
// 所以这里让两者相差三天：列 = 关单后 1h（按时），JSON = 关单后 72h（迟 47h）。
// 期望 timing=on_time / late_minutes=0；若实现改读 JSON，会得到 late / 2820，
// 这条必红。
func TestReviewSourceOfTruthIsTheColumn(t *testing.T) {
	closed := closedOrder() // closed_at = 10:00，due = 次日 10:00
	due := *closed.ReviewDueAt
	columnAt := reviewBase.Add(time.Hour)    // 列：关单后 1h → 按时
	jsonAt := reviewBase.Add(72 * time.Hour) // JSON：三天后（"最后一次修订"）

	o := reviewedAt(closed, columnAt)
	o.ReviewJSON = `{"reviewed_at":"` + jsonAt.Format(time.RFC3339) + `","root_cause_class":"x"}`

	// 前置条件：两个来源确实会给出相反结论。否则这条用例是空转的
	// （比如有人把 jsonAt 调小了，它会静默失去杀伤力）。
	if !jsonAt.After(due) {
		t.Fatalf("前置条件不成立：JSON 里的时间 %v 必须晚于截止 %v，否则测不出「读错源」", jsonAt, due)
	}
	if !columnAt.Before(due) || columnAt.Equal(due) {
		t.Fatalf("前置条件不成立：列里的时间 %v 必须早于截止 %v（按时）", columnAt, due)
	}

	if got := ReviewTimingOf(o); got != ReviewTimingOnTime {
		t.Fatalf("timing = %q, want on_time —— 判定读的是 review_json.reviewed_at 而不是列。"+
			"后果：「按时补了复盘、后来改了一版」会被判成 late，勤奋的人被扣分", got)
	}
	if got := ReviewLateMinutes(o); got != 0 {
		t.Fatalf("late_minutes = %d, want 0（列显示按时）。若返回 ~2820，说明读的是 JSON 里三天后的那个时间", got)
	}
	if got := ReviewStateOf(o, reviewBase.Add(90*time.Hour)); got != ReviewStateDone {
		t.Fatalf("state = %q, want done", got)
	}
	// 反向确认：JSON 那个时间**确实**是迟到的 —— 若实现真去读它，
	// 上面两条一定会红（而不是因为 JSON 恰好也按时）。
	probe := *o
	probe.ReviewedAt = &jsonAt
	if ReviewTimingOf(&probe) != ReviewTimingLate {
		t.Fatal("前置条件不成立：把列换成 JSON 的时间后应当判 late")
	}
}

// 零秒差那一格在向上取整后的值必须是 0（不能因为"取整"把 0 变成 1）。
//
// 与 TestReviewLateMinutesMirrorsTiming 里的 due 那一格重复断言**时刻**，
// 这里额外钉住"timing 与 late_minutes 同时为「不迟到」"，因为这是 T-49 唯一
// 可以安全使用的组合。
func TestReviewLateMinutesZeroAtDue(t *testing.T) {
	closed := closedOrder()
	due := *closed.ReviewDueAt
	o := reviewedAt(closed, due)
	if got := ReviewTimingOf(o); got != ReviewTimingOnTime {
		t.Fatalf("reviewed_at == due_at 时 timing = %q, want on_time", got)
	}
	if got := ReviewLateMinutes(o); got != 0 {
		t.Fatalf("reviewed_at == due_at 时 late_minutes = %d, want 0（向上取整不能把零差变成 1）", got)
	}
	// 晚 1 纳秒就翻天：timing=late 且 late_minutes=1（向上取整的效果）。
	tiny := reviewedAt(closed, due.Add(time.Nanosecond))
	if got := ReviewTimingOf(tiny); got != ReviewTimingLate {
		t.Fatalf("due+1ns 时 timing = %q, want late", got)
	}
	if got := ReviewLateMinutes(tiny); got != 1 {
		t.Fatalf("due+1ns 时 late_minutes = %d, want 1（任何正延迟至少 1 分钟）", got)
	}
}
