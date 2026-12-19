package acceptance

// ---------------------------------------------------------------------------
// T-33 独立证伪（QA / 严过关）—— 三层贯通（chi 路由 → biz → 真实 store → 真实 SQLite）
//
// 工程师已经自证了一遍。本文件**不采信**它，从 HTTP 入口重走一遍，并且每条
// 断言都尽量落在"只有真库才能证"的地方（列值、事件行数、review_json 原文）：
//
//	① 状态准入：processing / resolved / closed → 200，cancelled / pending /
//	   assigned / escalated → 409，且被拒时**不写 reviewed_at、不写事件**
//	② reviewed_at 列 write-once：改一版之后列不变、review_json 里那个必须变
//	③ review_timing 四档边界（含 reviewed_at == closed_at 与 == due_at）
//	④ review_incomplete 不含返修/根因：现场报修单（无 incident、无 label 行）
//	   填了备件之后必须为 false
//	⑤ 关单门禁只有两道（处置措施 → 三问标注）：P3 单成本全空照样能关；**P1 单
//	   未复盘也能关**（说明书 FR-405 是「关闭后 24h 内复盘」）→ 关单后提交复盘
//	   200 且 review_state 从 pending 变 done；超 24h 未复盘 → overdue
//	⑥ mttr 用 resolved_at，不是 time.Now()
//	⑦ 知识候选：status 只有 pending_review 一个值；超过 5 条拒绝
//	⑧ review_state 四桶在 HTTP 侧互斥且穷尽（pending 与 overdue 互补）
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// 夹具助手（全部走 HTTP / raw SQL，不碰 biz 的内部方法）
// ---------------------------------------------------------------------------

// vfyCreateOrder 建一张单并返回 id —— **本文件 14 处建单的唯一出处**。
//
// 为什么要带 `force`：夹具 incident 的 fa_id / fault_family 都是零值，于是 r44
// 的**设备级门禁** `checkResourceOrderDedupe` 接管（`fa_id == 0 || fault_family
// == ""` 时走它），它按「同设备 + 同来源类型」判还有没有在途单。本文件的复盘
// 准入 / 知识候选 / 状态分桶用例要的是**同一台设备上连开 2~5 张单**（DomA 只有
// 2 条 incident，换 incident 不够用；改 props_json 造不同 fault_type 又会往这些
// 用例里塞无关语义），所以走 r44 为"这台还有别的单"设计的**正式出口**
// `force + dedupe_bypass_reason` —— 门禁没有被绕过，只是显式声明"这是有意多单"。
//
// ⚠️ 门禁本身没有被削弱：见本文件末尾的反向哨兵
// `TestVerifyDeviceDedupeStillBlocksWithoutForce`（同 incident 连开两张都不带
// force → 第二张必须 409 mechops.order_duplicate）。
func vfyCreateOrder(t *testing.T, h *harness, incidentID uint64, level string) uint64 {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
		"incident_id": incidentID, "level_code": level, "title": "T-33 证伪工单",
		"force":                true,
		"dedupe_bypass_reason": "验收夹具：同设备多单（T-33 复盘准入 / 知识候选 / 状态分桶）",
	}, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("建单 status = %d（body %.300s）", resp.Status, resp.Body)
	}
	var o mechops.WorkOrder
	resp.JSON(t, &o)
	if o.ID == 0 {
		t.Fatalf("建单返回 id = 0（body %.300s）", resp.Body)
	}
	return o.ID
}

// vfyTransition 走一次状态流转。
func vfyTransition(t *testing.T, h *harness, id uint64, to string, extra map[string]any) response {
	t.Helper()
	body := map[string]any{"to_status": to, "note": "qa " + to}
	for k, v := range extra {
		body[k] = v
	}
	return h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(id)+"/events", body, super)
}

// vfyAdvanceTo 把单推到 assigned / processing / resolved 三者之一。
func vfyAdvanceTo(t *testing.T, h *harness, id uint64, to string) {
	t.Helper()
	path := map[string][]string{
		mechops.OrderAssigned:   {mechops.OrderAssigned},
		mechops.OrderProcessing: {mechops.OrderAssigned, mechops.OrderProcessing},
		mechops.OrderResolved:   {mechops.OrderAssigned, mechops.OrderProcessing, mechops.OrderResolved},
	}[to]
	if path == nil {
		t.Fatalf("vfyAdvanceTo: 不支持的终点 %q", to)
	}
	for _, step := range path {
		if resp := vfyTransition(t, h, id, step, nil); resp.Status != http.StatusOK {
			t.Fatalf("%d → %s 失败：status = %d（body %.300s）", id, step, resp.Status, resp.Body)
		}
	}
}

// vfyReview 提交复盘，body 直接给 JSON 字符串（便于注入各种畸形载荷）。
func vfyReview(t *testing.T, h *harness, id uint64, body string) response {
	t.Helper()
	return h.doRaw(http.MethodPost, "/v1/mechops/orders/"+uitoa(id)+"/review", []byte(body), super, nil)
}

// vfyReviewOK 提交复盘并要求 200，返回解析后的 review_json。
func vfyReviewOK(t *testing.T, h *harness, id uint64, body string) map[string]any {
	t.Helper()
	resp := vfyReview(t, h, id, body)
	if resp.Status != http.StatusOK {
		t.Fatalf("%d 复盘 status = %d（body %.300s）", id, resp.Status, resp.Body)
	}
	var out struct {
		OK         bool   `json:"ok"`
		ReviewJSON string `json:"review_json"`
	}
	resp.JSON(t, &out)
	if !out.OK || out.ReviewJSON == "" {
		t.Fatalf("%d 复盘响应形状变了：%.300s", id, resp.Body)
	}
	parsed := map[string]any{}
	if err := json.Unmarshal([]byte(out.ReviewJSON), &parsed); err != nil {
		t.Fatalf("%d 的 review_json 不是对象：%q", id, out.ReviewJSON)
	}
	return parsed
}

// vfyDetail 是 GET /orders/{id} 里本任务关心的一段。
type vfyDetail struct {
	Order struct {
		ID          uint64     `json:"id"`
		Status      string     `json:"status"`
		ReviewDueAt *time.Time `json:"review_due_at"`
		ReviewedAt  *time.Time `json:"reviewed_at"`
		// 四列成本：用来证明"成本全空照样能关单"。
		LaborMinutes       *int   `json:"labor_minutes"`
		PartsCostCent      *int64 `json:"parts_cost_cent"`
		ContractorCostCent *int64 `json:"contractor_cost_cent"`
	} `json:"order"`
	Review struct {
		State       string         `json:"state"`
		Timing      string         `json:"timing"`
		DueAt       *time.Time     `json:"due_at"`
		ReviewedAt  *time.Time     `json:"reviewed_at"`
		LateMinutes int            `json:"late_minutes"`
		Incomplete  bool           `json:"incomplete"`
		Review      map[string]any `json:"review"`
	} `json:"review"`
}

func vfyGetDetail(t *testing.T, h *harness, id uint64) vfyDetail {
	t.Helper()
	resp := h.do(http.MethodGet, "/v1/mechops/orders/"+uitoa(id), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET order %d: status = %d（body %.300s）", id, resp.Status, resp.Body)
	}
	var d vfyDetail
	resp.JSON(t, &d)
	return d
}

// vfyRawReviewedAt 用 raw SQL 读 reviewed_at 列（不走模型，避免"模型读对了但
// 库没落"的假绿；也避免 JSON tag 的 omitempty 把 NULL 与空串混起来）。
func vfyRawReviewedAt(t *testing.T, h *harness, id uint64) string {
	t.Helper()
	var s string
	if err := h.DB.Raw(
		"SELECT COALESCE(CAST(reviewed_at AS TEXT), '') FROM mechops_work_orders WHERE id = ?", id).
		Row().Scan(&s); err != nil {
		t.Fatalf("读 %d 的 reviewed_at: %v", id, err)
	}
	return s
}

// vfySQL 执行一条 raw SQL（造"存量行"/"历史数据"用）。
func vfySQL(t *testing.T, h *harness, query string, args ...any) {
	t.Helper()
	if err := h.DB.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// vfyBlockerSet 从 409 响应里取 details.blockers。
func vfyBlockerSet(t *testing.T, resp response) []string {
	t.Helper()
	var env struct {
		Code    string                     `json:"code"`
		Details map[string]json.RawMessage `json:"details"`
	}
	resp.JSON(t, &env)
	var blockers []string
	if raw, ok := env.Details["blockers"]; ok {
		if err := json.Unmarshal(raw, &blockers); err != nil {
			t.Fatalf("decode blockers: %v（details=%v）", err, env.Details)
		}
	}
	return blockers
}

// vfyFirstIncident 拿 DomA 的第一条 incident。
func vfyFirstIncident(t *testing.T, h *harness) uint64 {
	t.Helper()
	incs := h.DS.IncidentsIn(fixtures.DomA)
	if len(incs) == 0 {
		t.Fatal("夹具里 DomA 没有 incident")
	}
	return incs[0].ID
}

// ---------------------------------------------------------------------------
// ① 状态准入 + ② write-once（同一张单走完 processing → resolved → closed）
// ---------------------------------------------------------------------------

func TestVerifyReviewAdmissionAndWriteOnce(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)

	// ---- 拒绝档：409，且不写 reviewed_at、不写事件 --------------------------
	reject := []struct {
		status string
		setup  func(id uint64)
		why    string
	}{
		{mechops.OrderPending, func(uint64) {}, "还没人接单，写出来的复盘只能是编的"},
		{mechops.OrderAssigned, func(id uint64) { vfyAdvanceTo(t, h, id, mechops.OrderAssigned) }, "同上"},
		{mechops.OrderEscalated, func(id uint64) {
			if resp := vfyTransition(t, h, id, mechops.OrderEscalated, nil); resp.Status != http.StatusOK {
				t.Fatalf("pending→escalated: %d（body %.300s）", resp.Status, resp.Body)
			}
		}, "升级中，先回 processing"},
		{mechops.OrderCancelled, func(id uint64) {
			if resp := vfyTransition(t, h, id, mechops.OrderCancelled, nil); resp.Status != http.StatusOK {
				t.Fatalf("pending→cancelled: %d（body %.300s）", resp.Status, resp.Body)
			}
		}, "「这件事不做了」，没有复盘对象"},
	}
	for _, c := range reject {
		id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
		c.setup(id)
		before := h.orderEventCount(id)
		beforeReviewed := vfyRawReviewedAt(t, h, id)

		resp := vfyReview(t, h, id, `{"root_cause_class":"编的"}`)
		if resp.Status != http.StatusConflict {
			t.Fatalf("status=%s 的复盘 = %d, want 409（%s；body %.300s）",
				c.status, resp.Status, c.why, resp.Body)
		}
		var env struct {
			Code string `json:"code"`
		}
		resp.JSON(t, &env)
		if env.Code != "mechops.conflict" {
			t.Fatalf("status=%s 的错误码 = %q, want mechops.conflict", c.status, env.Code)
		}
		// 被拒时**不得**有任何写入。
		if after := vfyRawReviewedAt(t, h, id); after != beforeReviewed {
			t.Fatalf("status=%s 被拒绝却写了 reviewed_at：%q → %q", c.status, beforeReviewed, after)
		}
		if after := h.orderEventCount(id); after != before {
			t.Fatalf("status=%s 被拒绝却写了事件：%d → %d", c.status, before, after)
		}
	}

	// ---- 允许档：processing → resolved → closed 全程 200 -------------------
	id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, id, mechops.OrderProcessing)

	first := vfyReviewOK(t, h, id, `{"root_cause_class":"光纤收发器光衰","rework":"no","parts_used":{"status":"none"}}`)
	colAfterFirst := vfyRawReviewedAt(t, h, id)
	if colAfterFirst == "" {
		t.Fatal("processing 上复盘成功却没写 reviewed_at 列：逾期判定没有依据了")
	}

	// resolved 上再来一版（改了几个字段）。
	if resp := vfyTransition(t, h, id, mechops.OrderResolved, nil); resp.Status != http.StatusOK {
		t.Fatalf("processing→resolved: %d（body %.300s）", resp.Status, resp.Body)
	}
	// 睡过 1 秒：review_json.reviewed_at 是秒级 RFC3339，同秒内两次提交长得一样，
	// 那样"两个 reviewed_at 语义不同"这件事就没被证明（会假绿）。
	time.Sleep(1100 * time.Millisecond)
	second := vfyReviewOK(t, h, id, `{"root_cause_class":"光纤收发器光衰（订正）","rework":"no","parts_used":{"status":"none"}}`)

	// **本设计的核心断言**：列不变，JSON 变。
	colAfterSecond := vfyRawReviewedAt(t, h, id)
	t.Logf("reviewed_at 列：第一次=%q 第二次=%q", colAfterFirst, colAfterSecond)
	t.Logf("review_json.reviewed_at：第一次=%v 第二次=%v", first["reviewed_at"], second["reviewed_at"])
	if colAfterSecond != colAfterFirst {
		t.Fatalf("reviewed_at 列被第二次提交覆写了：%q → %q。"+
			"逾期判定必须用第一次的时刻，否则「按时补了又改一版」会被判成逾期（T-49 绩效虚低）",
			colAfterFirst, colAfterSecond)
	}
	if second["reviewed_at"] == first["reviewed_at"] {
		t.Fatalf("review_json.reviewed_at 没更新（%v）：它代表「最后一次修订」，与列（第一次）是两个东西",
			second["reviewed_at"])
	}

	// closed 上再来一版（验收的地基：不放开 closed，这条验收在代码上不可实现）。
	if err := func() error {
		h.putAlertLabel(vfyIncidentOf(t, h, id), super)
		resp := vfyTransition(t, h, id, mechops.OrderClosed, map[string]any{"resolution": "已更换光纤收发器并复测"})
		if resp.Status != http.StatusOK {
			return fmt.Errorf("resolved→closed: %d（body %.300s）", resp.Status, resp.Body)
		}
		return nil
	}(); err != nil {
		t.Fatalf("%v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	vfyReviewOK(t, h, id, `{"root_cause_class":"光纤收发器光衰（关单后补）","rework":"no","parts_used":{"status":"none"}}`)
	if got := vfyRawReviewedAt(t, h, id); got != colAfterFirst {
		t.Fatalf("关单后补写复盘把 reviewed_at 列改成了 %q（原 %q）—— 列是 write-once", got, colAfterFirst)
	}
	d := vfyGetDetail(t, h, id)
	if d.Review.ReviewedAt == nil {
		t.Fatal("详情 review 段没透出 reviewed_at")
	}
	// 第一次复盘发生在关单之前 → before_close（不是 on_time）。
	if d.Review.Timing != string(biz.ReviewTimingBeforeClose) {
		t.Fatalf("边干边写的复盘 timing = %q, want before_close（否则「按时复盘率」一开始就虚高）", d.Review.Timing)
	}
	if d.Review.State != string(biz.ReviewStateDone) {
		t.Fatalf("已复盘的 state = %q, want done", d.Review.State)
	}
}

// vfyIncidentOf 从库里取回单的 incident_id（本次复盘用例需要给它打标注）。
func vfyIncidentOf(t *testing.T, h *harness, id uint64) uint64 {
	t.Helper()
	var v uint64
	if err := h.DB.Raw("SELECT COALESCE(incident_id, 0) FROM mechops_work_orders WHERE id = ?", id).Row().Scan(&v); err != nil {
		t.Fatalf("读 %d 的 incident_id: %v", id, err)
	}
	return v
}

// ---------------------------------------------------------------------------
// ③ review_timing 四档 + 边界
// ---------------------------------------------------------------------------

func TestVerifyReviewTimingBuckets(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)
	id := vfyCreateOrder(t, h, inc, mechops.LevelP3)

	// closed_at 固定在 T0（35h 前）；due = T0 + 24h（11h 前）。
	t0 := time.Now().UTC().Add(-35 * time.Hour).Truncate(time.Second)
	due := t0.Add(biz.ReviewWindow)

	setTimes := func(closedAt, dueAt, reviewedAt any) {
		vfySQL(t, h, "UPDATE mechops_work_orders SET status = 'closed', closed_at = ?, review_due_at = ?, reviewed_at = ? WHERE id = ?",
			closedAt, dueAt, reviewedAt, id)
	}

	cases := []struct {
		name       string
		reviewedAt any
		wantTiming string
		wantState  string
		why        string
	}{
		{"关单前 1h 写的", t0.Add(-time.Hour), string(biz.ReviewTimingBeforeClose), string(biz.ReviewStateDone),
			"草稿不算按时"},
		{"reviewed_at == closed_at（边界）", t0, string(biz.ReviewTimingOnTime), string(biz.ReviewStateDone),
			"同一秒关单并复盘是按时，不是提前"},
		{"关单后 2h", t0.Add(2 * time.Hour), string(biz.ReviewTimingOnTime), string(biz.ReviewStateDone), ""},
		{"reviewed_at == due_at（边界）", due, string(biz.ReviewTimingOnTime), string(biz.ReviewStateDone),
			"闭区间：截止时刻本身不算迟到"},
		{"due + 6h", due.Add(6 * time.Hour), string(biz.ReviewTimingLate), string(biz.ReviewStateDone),
			"迟到"},
		{"未复盘", nil, "", string(biz.ReviewStateOverdue), "空串是「还没复盘」，不是第四种及时性"},
	}
	for _, c := range cases {
		setTimes(t0, due, c.reviewedAt)
		d := vfyGetDetail(t, h, id)
		if d.Review.Timing != c.wantTiming {
			t.Errorf("%s: timing = %q, want %q（%s）", c.name, d.Review.Timing, c.wantTiming, c.why)
		}
		if d.Review.State != c.wantState {
			t.Errorf("%s: state = %q, want %q", c.name, d.Review.State, c.wantState)
		}
		// late_minutes 与 timing 同源：late 才有正数。
		if c.wantTiming == string(biz.ReviewTimingLate) {
			if d.Review.LateMinutes != 360 {
				t.Errorf("%s: late_minutes = %d, want 360", c.name, d.Review.LateMinutes)
			}
		} else if d.Review.LateMinutes != 0 {
			t.Errorf("%s: late_minutes = %d, want 0", c.name, d.Review.LateMinutes)
		}
	}

	// 亚分钟迟到：登记一处**注释与实现的细微不一致**（P3，不影响本任务判定）。
	// review_state.go 的 ReviewLateMinutes 注释写「Late > 0 与 Timing == late
	// 必须同时成立」，但 int 截断让迟到 30s 时 timing=late 而 late_minutes=0。
	// 若 T-49 用 `late_minutes > 0` 数逾期，会漏掉亚分钟级的迟到。
	setTimes(t0, due, due.Add(30*time.Second))
	sub := vfyGetDetail(t, h, id)
	if sub.Review.Timing != string(biz.ReviewTimingLate) {
		t.Fatalf("迟到 30s 的 timing = %q, want late", sub.Review.Timing)
	}
	t.Logf("P3 观察：迟到 30s 时 timing=%q 而 late_minutes=%d（注释声称二者同源，"+
		"亚分钟区间实际不同源；T-49 应按 timing 计数，不要按 late_minutes > 0）",
		sub.Review.Timing, sub.Review.LateMinutes)
}

// ---------------------------------------------------------------------------
// ④ 现场报修单（无 incident / 无 label 行）：不因缺返修/根因判不完整
// ---------------------------------------------------------------------------

func TestVerifyReportOrderReviewNotIncomplete(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)

	// 造一张"现场报修单"：incident_id 为空、props.source=field_report。
	// 这就是 report_uc.go 产出的形状（labelMissing 对它一律早退 → 永远没有 label 行）。
	id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfySQL(t, h, "UPDATE mechops_work_orders SET incident_id = NULL, props_json = ? WHERE id = ?",
		`{"source":"field_report"}`, id)
	var labelRows int64
	if err := h.DB.Raw("SELECT COUNT(*) FROM mechops_alert_labels WHERE incident_id = ?", inc).Scan(&labelRows).Error; err != nil {
		t.Fatalf("count labels: %v", err)
	}
	if labelRows != 0 {
		t.Fatalf("夹具污染：incident %d 已经有 %d 行标注", inc, labelRows)
	}

	// 只填根因分类 + 备件答案（复盘的**全部**可填项里与返修/根因无关的那些）。
	vfyAdvanceTo(t, h, id, mechops.OrderResolved)
	review := vfyReviewOK(t, h, id,
		`{"root_cause_class":"栏杆机限位开关磨损","rework":"no","parts_used":{"status":"used","items":[{"name":"限位开关","qty":1}]}}`)
	_ = review
	d := vfyGetDetail(t, h, id)
	if d.Review.Incomplete {
		t.Fatal("现场报修单（无 incident、无 label 行）填了备件之后仍被判不完整 —— " +
			"review_incomplete 里被塞进了「缺返修/缺根因」，而这类单永远没有 label 行，" +
			"用户也没法把它填完整（复盘里没有这两个字段）")
	}

	// 反向：不给 parts_used → r25（FR-405）起三问必填，直接 400 拒绝（不再接受
	// 后再标 incomplete；unknown 与「没换件」不可混，缺失就不该落库）。
	id2 := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfySQL(t, h, "UPDATE mechops_work_orders SET incident_id = NULL, props_json = ? WHERE id = ?",
		`{"source":"field_report"}`, id2)
	vfyAdvanceTo(t, h, id2, mechops.OrderResolved)
	if resp := vfyReview(t, h, id2, `{"root_cause_class":"只写了叙述","rework":"no"}`); resp.Status != http.StatusBadRequest {
		t.Fatalf("缺 parts_used 时 status = %d, want 400（必填三问）", resp.Status)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 关单门禁只有两道；复盘是「关闭后 24h 内」（PRD-001 FR-405）
// ---------------------------------------------------------------------------

func TestVerifyCloseGatesTwoAndReviewAfterClose(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)
	h.putAlertLabel(inc, super)

	// P3 单：四列成本全空、复盘一次都没做 → 仍必须能关单。
	// 成本**从来不是**关单前置；复盘按 FR-405 也从门禁降级为关闭后 24h 内的欠账。
	p3 := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, p3, mechops.OrderResolved)

	// 不带 resolution → 只报第一道（成本的缺席不该出现在 blockers 里）。
	nope := vfyTransition(t, h, p3, mechops.OrderClosed, nil)
	if nope.Status != http.StatusConflict {
		t.Fatalf("P3 不带处置措施关单 = %d, want 409", nope.Status)
	}
	if got := strings.Join(vfyBlockerSet(t, nope), ","); got != biz.CloseBlockerResolution {
		t.Fatalf("P3 的 blockers = %q, want 只有 %q（成本不是关单前置，复盘也不是）",
			got, biz.CloseBlockerResolution)
	}

	okResp := vfyTransition(t, h, p3, mechops.OrderClosed, map[string]any{"resolution": "已更换电源模块并复测"})
	if okResp.Status != http.StatusOK {
		t.Fatalf("P3 单（成本全空、未复盘）关单 = %d, want 200（body %.300s）。"+
			"新增第 3 道门禁会让所有在途单永远关不掉 —— T-29 踩过的坑", okResp.Status, okResp.Body)
	}
	d := vfyGetDetail(t, h, p3)
	if d.Order.Status != mechops.OrderClosed {
		t.Fatalf("关单后 status = %q", d.Order.Status)
	}
	if d.Order.LaborMinutes != nil || d.Order.PartsCostCent != nil || d.Order.ContractorCostCent != nil {
		t.Fatalf("成本列不是全空（夹具没造对）：labor=%v parts=%v contractor=%v",
			d.Order.LaborMinutes, d.Order.PartsCostCent, d.Order.ContractorCostCent)
	}
	// 关单那一刻必须冻结 due = closed_at + 24h（T-33 的唯一写入点）。
	if d.Review.DueAt == nil {
		t.Fatal("关单时没有冻结 review_due_at：这张单会永远显示 not_closed")
	}
	if d.Order.ReviewDueAt == nil {
		t.Fatal("order.review_due_at 没透出")
	}
	if d.Review.State != string(biz.ReviewStatePending) {
		t.Fatalf("刚关单的 state = %q, want pending", d.Review.State)
	}

	// P1 单：**未复盘也能关单**。说明书 FR-405 的原话是「关闭后 24 小时内复盘」，
	// 这句话落在 FR-405（复盘）而不是 FR-401（关闭），且 FR-401 的验收原文只写
	// 「未填处置措施不能关闭」；FR-405 的三条验收（逾期标记 / 知识候选需审核入库 /
	// 复盘率可统计）全部以"关单之后还能提交复盘"为前提。留一道 review_missing
	// 会让这四条验收同时不可实现。
	p1 := vfyCreateOrder(t, h, inc, mechops.LevelP1)
	vfyAdvanceTo(t, h, p1, mechops.OrderResolved)
	closed := vfyTransition(t, h, p1, mechops.OrderClosed, map[string]any{"resolution": "已处置"})
	if closed.Status != http.StatusOK {
		t.Fatalf("P1 未复盘关单 = %d, want 200（body %.300s）。"+
			"FR-405 是「关闭后 24h 内复盘」，关单前拦复盘与说明书直接冲突",
			closed.Status, closed.Body)
	}
	before := vfyGetDetail(t, h, p1)
	if before.Order.Status != mechops.OrderClosed {
		t.Fatalf("P1 关单后 status = %q", before.Order.Status)
	}
	if before.Review.State != string(biz.ReviewStatePending) {
		t.Fatalf("P1 刚关单（未复盘）的 state = %q, want pending —— "+
			"门禁摘了但复盘窗口必须还在，否则整条 FR-405 变成「关单即消失」",
			before.Review.State)
	}

	// 关单之后 POST /orders/{id}/review 必须 200（SubmitReview 早就对 closed 放开，
	// 这里的价值是把"摘了门禁之后这条路真的通"钉住）。
	vfyReviewOK(t, h, p1, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"}}`)
	after := vfyGetDetail(t, h, p1)
	if after.Review.State != string(biz.ReviewStateDone) {
		t.Fatalf("关单后补复盘，state = %q, want done（补了就不算逾期，没有标记要清）",
			after.Review.State)
	}
	if after.Order.ReviewedAt == nil {
		t.Fatal("关单后复盘成功却没写 reviewed_at 列")
	}
	if after.Review.Timing != string(biz.ReviewTimingOnTime) {
		t.Fatalf("24h 内补的复盘 timing = %q, want on_time", after.Review.Timing)
	}
}

// 关单后超 24h 未复盘 → review_state=overdue（FR-405「逾期计入绩效」的取数前提）。
//
// 这条是 ⑤ 的另一半：门禁摘掉之后，"不盘会怎样"必须由 review_state 接住 —— 否则
// 复盘就从"关单前必须做"直接变成"没人管"，比原来的门禁更难验收。
func TestVerifyReviewOverdueAfter24h(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)
	h.putAlertLabel(inc, super)

	p1 := vfyCreateOrder(t, h, inc, mechops.LevelP1)
	vfyAdvanceTo(t, h, p1, mechops.OrderResolved)
	if resp := vfyTransition(t, h, p1, mechops.OrderClosed, map[string]any{"resolution": "已处置"}); resp.Status != http.StatusOK {
		t.Fatalf("P1 未复盘关单 = %d, want 200（body %.300s）", resp.Status, resp.Body)
	}
	fresh := vfyGetDetail(t, h, p1)
	if fresh.Review.DueAt == nil {
		t.Fatal("关单时没冻结 review_due_at，下面的 overdue 断言无从谈起")
	}
	if fresh.Review.State != string(biz.ReviewStatePending) {
		t.Fatalf("刚关单的 state = %q, want pending", fresh.Review.State)
	}

	// 把这行推到"31 小时前关的单"（due 一并前移：真实行上 due = closed_at + 24h，
	// 且关单那一刻就冻结 —— 这里用 raw SQL 造的是"时间过去了 31 小时"）。
	now := time.Now().UTC().Truncate(time.Second)
	vfySQL(t, h, "UPDATE mechops_work_orders SET closed_at = ?, review_due_at = ? WHERE id = ?",
		now.Add(-31*time.Hour), now.Add(-7*time.Hour), p1)

	d := vfyGetDetail(t, h, p1)
	if d.Review.State != string(biz.ReviewStateOverdue) {
		t.Fatalf("关单后 31h 未复盘，state = %q, want overdue（FR-405 的「逾期」标记）", d.Review.State)
	}
	if d.Review.Timing != "" {
		t.Fatalf("未复盘时 timing = %q, want 空串（空串是「还没复盘」，不是第四种及时性）", d.Review.Timing)
	}

	// 逾期单要能被 ?review_state=overdue 捞出来，否则 T-52 的催办无从下手。
	resp := h.do(http.MethodGet, "/v1/mechops/orders?page=1&page_size=200&review_state=overdue", nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET orders?review_state=overdue = %d（body %.300s）", resp.Status, resp.Body)
	}
	var list struct {
		Items []mechops.WorkOrder `json:"items"`
	}
	resp.JSON(t, &list)
	found := false
	for _, o := range list.Items {
		if o.ID == p1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("逾期单 %d 没出现在 ?review_state=overdue 列表里", p1)
	}

	// 补一版复盘 → 立刻变 done（"补了就不算逾期"，没有标记要清）。
	vfyReviewOK(t, h, p1, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"}}`)
	done := vfyGetDetail(t, h, p1)
	if done.Review.State != string(biz.ReviewStateDone) {
		t.Fatalf("逾期后补复盘，state = %q, want done", done.Review.State)
	}
	if done.Review.Timing != string(biz.ReviewTimingLate) {
		t.Fatalf("逾期后补复盘的 timing = %q, want late（迟到要有据可查，进绩效）", done.Review.Timing)
	}
	if done.Review.LateMinutes <= 0 {
		t.Fatalf("逾期后补复盘的 late_minutes = %d, want > 0", done.Review.LateMinutes)
	}
}

// ---------------------------------------------------------------------------
// ⑥ mttr 用 resolved_at
// ---------------------------------------------------------------------------

func TestVerifyMTTRUsesResolvedAt(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)
	h.putAlertLabel(inc, super)

	id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, id, mechops.OrderResolved)
	if resp := vfyTransition(t, h, id, mechops.OrderClosed, map[string]any{"resolution": "已处置"}); resp.Status != http.StatusOK {
		t.Fatalf("关单 = %d（body %.300s）", resp.Status, resp.Body)
	}

	// 真实形态：3 天前就恢复了（用了 45 分钟），拖到"现在"才复盘。
	now := time.Now().UTC().Truncate(time.Second)
	resolvedAt := now.Add(-72 * time.Hour)
	startedAt := resolvedAt.Add(-45 * time.Minute)
	vfySQL(t, h, "UPDATE mechops_work_orders SET fault_started_at = ?, resolved_at = ? WHERE id = ?",
		startedAt, resolvedAt, id)

	review := vfyReviewOK(t, h, id, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"}}`)
	mttr, ok := review["mttr_minutes"].(float64)
	if !ok {
		t.Fatalf("mttr_minutes 不是数字：%v", review["mttr_minutes"])
	}
	if mttr != 45 {
		t.Fatalf("mttr_minutes = %v, want 45。用 time.Now() 会得到 ~4365 —— "+
			"「拖了 3 天才复盘」不该算进 MTTR（放开 closed 不需要连带改算法）", mttr)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 知识候选：status 闭集只有一个值 + 上限 5
// ---------------------------------------------------------------------------

func TestVerifyKnowledgeCandidateBoundaries(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)

	id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, id, mechops.OrderResolved)
	// 客户端伪造 status / submitted_by —— 服务端必须改写。
	review := vfyReviewOK(t, h, id, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"},`+
		`"knowledge_candidates":[{"title":"隧道 PLC 失联先查光纤收发器","status":"published","submitted_by":999}]}`)
	list, ok := review["knowledge_candidates"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("knowledge_candidates = %v, want 1 条", review["knowledge_candidates"])
	}
	entry := list[0].(map[string]any)
	if entry["status"] != biz.KnowledgeStatusPendingReview {
		t.Fatalf("候选 status = %v, want %q（本期唯一值；传 published 必须被改写，"+
			"否则就是绕过 T-44 审核的口子）", entry["status"], biz.KnowledgeStatusPendingReview)
	}
	if entry["submitted_by"] == float64(999) {
		t.Fatal("submitted_by 用了客户端给的值（可以冒名投稿）")
	}
	if s, _ := entry["submitted_at"].(string); s == "" {
		t.Fatal("submitted_at 没被服务端填")
	}

	// 全库扫一遍：任何一张单的 review_json 里出现非 pending_review 都算违约。
	var raws []string
	if err := h.DB.Raw("SELECT review_json FROM mechops_work_orders WHERE review_json LIKE '%knowledge_candidates%'").Scan(&raws).Error; err != nil {
		t.Fatalf("scan review_json: %v", err)
	}
	if len(raws) == 0 {
		t.Fatal("没有一张单带 knowledge_candidates，上面的闭集断言没被证到")
	}
	for _, raw := range raws {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("review_json 不是对象：%q", raw)
		}
		for _, item := range obj["knowledge_candidates"].([]any) {
			if got := item.(map[string]any)["status"]; got != biz.KnowledgeStatusPendingReview {
				t.Fatalf("落库的候选 status = %v, want 只有 %q", got, biz.KnowledgeStatusPendingReview)
			}
		}
	}

	// 上限：5 条可以，6 条必须 400（设计 §5.1：超过就是「把一个复盘写成知识库」）。
	okFive := make([]string, 0, biz.ReviewMaxKnowledgeCandidates)
	for i := 0; i < biz.ReviewMaxKnowledgeCandidates; i++ {
		okFive = append(okFive, fmt.Sprintf(`{"title":"标题%d"}`, i))
	}
	id5 := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, id5, mechops.OrderResolved)
	vfyReviewOK(t, h, id5, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"},"knowledge_candidates":[`+
		strings.Join(okFive, ",")+`]}`)

	six := append(okFive, `{"title":"第六条"}`)
	id6 := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, id6, mechops.OrderResolved)
	resp := vfyReview(t, h, id6, `{"root_cause_class":"x","rework":"no","parts_used":{"status":"none"},"knowledge_candidates":[`+
		strings.Join(six, ",")+`]}`)
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("%d 条候选 = %d, want 400（设计定的是**拒绝**，不是截断）",
			len(six), resp.Status)
	}
	if got := vfyRawReviewedAt(t, h, id6); got != "" {
		t.Fatalf("候选超限被拒却写了 reviewed_at = %q", got)
	}

	// 空标题同样 400（审核队列里不能出现一行看不见的空白）。
	idBlank := vfyCreateOrder(t, h, inc, mechops.LevelP3)
	vfyAdvanceTo(t, h, idBlank, mechops.OrderResolved)
	if resp := vfyReview(t, h, idBlank, `{"knowledge_candidates":[{"title":"   "}]}`); resp.Status != http.StatusBadRequest {
		t.Fatalf("空标题 = %d, want 400", resp.Status)
	}
}

// ---------------------------------------------------------------------------
// ⑧ review_state 四桶在 HTTP 侧互斥且穷尽
// ---------------------------------------------------------------------------

func TestVerifyReviewStateFilterPartitionOverHTTP(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)

	// 造 5 张覆盖四个桶的单。due 一律离 now 至少 1 分钟，避免边界抖动。
	now := time.Now().UTC().Truncate(time.Second)
	mk := func(closedAt, due, reviewed any) uint64 {
		id := vfyCreateOrder(t, h, inc, mechops.LevelP3)
		vfySQL(t, h, "UPDATE mechops_work_orders SET closed_at = ?, review_due_at = ?, reviewed_at = ? WHERE id = ?",
			closedAt, due, reviewed, id)
		return id
	}
	ids := map[uint64]string{}
	for _, c := range []struct {
		closed, due, reviewed any
		want                  string
	}{
		{now.Add(-4 * time.Hour), now.Add(20 * time.Hour), nil, string(biz.ReviewStatePending)},
		{now.Add(-30 * time.Hour), now.Add(-6 * time.Hour), nil, string(biz.ReviewStateOverdue)},
		{now.Add(-30 * time.Hour), now.Add(-6 * time.Hour), now.Add(-5 * time.Hour), string(biz.ReviewStateDone)},
		{nil, nil, nil, string(biz.ReviewStateNotClosed)},
		{now.Add(-2 * time.Hour), now.Add(22 * time.Hour), nil, string(biz.ReviewStatePending)},
	} {
		ids[mk(c.closed, c.due, c.reviewed)] = c.want
	}

	listAll := func(query string) map[uint64]bool {
		t.Helper()
		resp := h.do(http.MethodGet, "/v1/mechops/orders?page=1&page_size=200"+query, nil, super)
		if resp.Status != http.StatusOK {
			t.Fatalf("GET orders%s = %d（body %.300s）", query, resp.Status, resp.Body)
		}
		var body struct {
			Items []mechops.WorkOrder `json:"items"`
		}
		resp.JSON(t, &body)
		out := map[uint64]bool{}
		for _, o := range body.Items {
			out[o.ID] = true
		}
		return out
	}

	buckets := map[string]map[uint64]bool{}
	for _, s := range biz.AllReviewStates() {
		buckets[s] = listAll("&review_state=" + s)
	}
	// 每张夹具单恰好落进一个桶，且落的是预期的那个。
	for id, want := range ids {
		hits := 0
		for s, set := range buckets {
			if set[id] {
				hits++
				if s != want {
					t.Fatalf("单 %d 出现在 ?review_state=%q，预期 %q", id, s, want)
				}
			}
		}
		if hits != 1 {
			t.Fatalf("单 %d 落在 %d 个桶里（互斥+穷尽 = 恰好 1）", id, hits)
		}
	}
	// pending ∩ overdue = ∅（同一时刻不可能同时两个状态）。
	for id := range buckets[string(biz.ReviewStatePending)] {
		if buckets[string(biz.ReviewStateOverdue)][id] {
			t.Fatalf("单 %d 同时是 pending 和 overdue —— 边界上不互补", id)
		}
	}
	// 非法值 400，且不静默当"不过滤"。
	for _, bad := range []string{"overdu", "OVERDUE", "done,overdue"} {
		resp := h.do(http.MethodGet, "/v1/mechops/orders?review_state="+bad, nil, super)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("review_state=%q = %d, want 400（拼错的参数会变成「看全部单」）", bad, resp.Status)
		}
	}
}

// ---------------------------------------------------------------------------
// ⑨ 反向哨兵：设备级门禁**没有**被这批夹具的 force 削弱
// ---------------------------------------------------------------------------

// TestVerifyDeviceDedupeStillBlocksWithoutForce 钉住"改的是夹具、不是门禁"。
//
// 上面 14 处 `vfyCreateOrder` 都带 `force`（同设备有意多单）。这条用例反着走一遍：
// 同一个 incident（= 同一台设备、同一来源类型）连开两张**都不带 force** →
// 第二张**必须** 409 `mechops.order_duplicate`，并且错误里带 existing_order /
// related_count。门禁哪天被误删或放宽，这条立刻红。
func TestVerifyDeviceDedupeStillBlocksWithoutForce(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := vfyFirstIncident(t, h)

	body := func(title string) map[string]any {
		return map[string]any{"incident_id": inc, "level_code": mechops.LevelP3, "title": title}
	}
	if resp := h.do(http.MethodPost, "/v1/mechops/orders", body("设备级门禁 第一张"), super); resp.Status != http.StatusOK {
		t.Fatalf("第一张（不带 force）建单 status = %d（body %.300s）", resp.Status, resp.Body)
	}

	resp := h.do(http.MethodPost, "/v1/mechops/orders", body("设备级门禁 第二张"), super)
	if resp.Status != http.StatusConflict {
		t.Fatalf("同设备第二张（不带 force）status = %d, want 409（设备级门禁被削弱了？body %.300s）",
			resp.Status, resp.Body)
	}
	var e verifyErrorBody
	resp.JSON(t, &e)
	if e.Code != "mechops.order_duplicate" {
		t.Fatalf("code = %q, want mechops.order_duplicate", e.Code)
	}
	if !strings.Contains(e.Error, "already in flight") {
		t.Fatalf("409 文案缺 'already in flight'（找不到在途单就说明走的不是门禁）：%s", e.Error)
	}

	// 带上合法出口（force + 理由）就能过 —— 门禁是"要理由"，不是"要绕过"。
	bypass := body("设备级门禁 第三张（走 force 出口）")
	bypass["force"] = true
	bypass["dedupe_bypass_reason"] = "验收夹具：确认同设备有意多单"
	if resp := h.do(http.MethodPost, "/v1/mechops/orders", bypass, super); resp.Status != http.StatusOK {
		t.Fatalf("带 force 的第三张 status = %d, want 200（body %.300s）", resp.Status, resp.Body)
	}
}
