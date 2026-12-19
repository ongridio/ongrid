package mechops

// ---------------------------------------------------------------------------
// T-55 备件消耗基线（FR-606 的数据侧）+ T-37 领用扣减（FR-504）
//
// 端点（PRD-001 §2.3.3 删掉了读的那半边，写的那半边保留）：
//
//	POST /v1/mechops/orders/{id}/part-issues   领用（多行 + 原子扣减）
//
// 写端点挂在工单下面（而不是 T-37 的 POST /spare-issues）：领用必须关联工单，
// 路径本身就把这条约束说清楚了。**T-37 起它真的扣库存了**（一个事务里扣减 +
// 写流水 + 写事件 + 同步汇总），不再是 T-55 那个"仅登记"的形态。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

// PRD-001 §2.3.3（裁决③）：`spareForecasts`（GET /spare-forecasts）已删除。
//
// 这是本轮**唯一一处"删端点留数据"**的裁决，三条理由写在这里：
//  ① 表 `mechops_spare_forecasts` 在说明书 §5.1 的 40 张表内，属一期范围；
//  ② 累积是时间函数：`months_required = 12` 只有"从今天开始逐月攒"才可能达标，
//     删 worker 等于把 FR-606 的二期前置条件永久推后 12 个月；
//  ③ 被删的是**对外查询入口**（FR-606 标 P2/二期），且前端零调用。
// 响应曾经是报表结构（accumulation / rows / totals / truncated / notes）而不是
// {items,total} —— 二期把它加回来时请照 `GET /collect/quality` 的形状，别套信封。

// recordPartIssue  POST /v1/mechops/orders/{id}/part-issues
//
// 权限：mechops:orders:write（A / S / mechops_operator / F 持有，V 没有 ——
// 与"V 不能改工单"的既有语义一致）。领用必须关联工单，所以写在工单下。
//
// 请求（两套字段二选一，同时出现 → 400）：
//
//	{"items":[{"spare_part_id":7,"location_id":3,"qty":2,
//	           "substitute_for_part_id":9,"replace_back_due_at":"...",
//	           "confirm_adapted":true,"note":"..."}],"note":"换整套电源"}
//	{"spare_part_id":7,"qty":2,"location_id":3,"note":"..."}   ← T-55 旧形态
//
// 响应：`{events,[event],lines,stock_mismatch}`（200）。`event` 只在恰好 1 行时
// 给，供 T-55 的旧客户端继续读（设计 §8 第 7 条：响应结构只增字段）。
//
// # 失败时为什么必须记一条审计
//
// 审计在 `auditmw` 里、**事务外**，所以事务回滚不影响它 —— 这是五维回滚里
// 唯一"必须有记录"的一维（设计 §5.1）。"事务回滚 = 审计也回滚"是错的：领用
// 失败恰恰是最需要留痕的一刻（事后要判断是"填错了数量"还是"真的缺货"，
// 而 409 的 details 只活在响应里，日志里查不到）。
//
// 审计的 `status` 由 middleware 按响应码落（4xx → failure），这里只需把
// **失败明细**放进 payload。
func (h *Handler) recordPartIssue(w http.ResponseWriter, r *http.Request) {
	h.recordPartIssueAt(w, r, "pc")
}

// recordPartIssueAt 是领件的实现，`channel` 只进审计（pc / h5）。
//
// 为什么要区分渠道：T-39 给 H5 挂了同一条用例的第二条路由（cookie 鉴权），
// 而"这次领件是从现场手机发的还是从控制台发的"在事后复盘里是两个不同的问题
// （现场是否有绕过 PC 的路径、那条路径有没有人审）。用例**一份**，审计字段多一个。
func (h *Handler) recordPartIssueAt(w http.ResponseWriter, r *http.Request, channel string) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	orderID, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.IssuePartsInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	h.issuePartsAt(w, r, sc, channel, orderID, &in)
}

// issuePartsAt 是两条领件路由（`POST /orders/{id}/part-issues` 与
// `POST /h5/spare/issue`）共用的"调用 + 审计"段。
//
// 抽出来的理由只有一条：审计形状必须**只有一份**。H5 那条路由把请求体整形成
// `IssuePartsInput` 之后落到同一个用例，如果审计各写一份，"领件审计长什么样"
// 就有两个答案，而事后复盘要按同一个字段集筛。
func (h *Handler) issuePartsAt(
	w http.ResponseWriter, r *http.Request, sc biz.Scope, channel string,
	orderID uint64, in *biz.IssuePartsInput,
) {
	out, err := h.svc.Domain().IssueParts(r.Context(), sc, orderID, in)
	if err != nil {
		h.auditPartIssueFailure(r, orderID, in, err)
		writeErr(w, r, err)
		return
	}
	// 审计里记**实际扣减的每一行**（来自 out.Lines），不是请求体：请求体可能
	// 是旧单行形态（`spare_part_id/qty` 在外面），直接抄过去会让审计里
	// `lines` 为空 —— 而"这张单领了什么、几个、扣完还剩几个"正是审计要回答的。
	lines := make([]map[string]any, 0, len(out.Lines))
	for _, l := range out.Lines {
		lines = append(lines, map[string]any{
			"line_no":       l.LineNo,
			"spare_part_id": l.PartID,
			"location_id":   l.LocationID,
			"qty":           l.Qty,
			"qty_after":     l.QtyAfter,
			// D-2：`confirm_adapted` 是调用方自报的布尔，如果不落进审计，
			// "谁确认了这次需要改造的替代"就无处可查 —— 而 PRD R-36-5 要求
			// "工单内须留改造记录"。事件 Note 里也有一句，这里给结构化的一份。
			"confirm_adapted": l.ConfirmAdapted,
		})
	}
	auditSuccess(r, auditmodel.ActionMechopsPartIssue, strconv.FormatUint(orderID, 10), "",
		map[string]any{
			"order_id": orderID,
			"lines":    lines,
			"note":     in.Note,
			"events":   len(out.Events),
			"channel":  channel,
		})
	writeJSON(w, http.StatusOK, out)
}

// auditPartIssueFailure 记一条"领用失败"（五维回滚的第四维）。
//
// payload 带**用户提交了什么** + **错误说了什么**，不带库存快照：错误文本里
// 已经有逐行短缺（"要 3 个、只剩 1 个"），再抄一份进审计会让两处数字有机会
// 不一致。status 显式写 failure（middleware 也会按 4xx 落成 failure，但显式写
// 能保证 409 之外的 4xx 也标对）。
func (h *Handler) auditPartIssueFailure(r *http.Request, orderID uint64, in *biz.IssuePartsInput, err error) {
	lines := in.Items
	if len(lines) == 0 && in.SparePartID != 0 {
		// 旧单行形态：把外面那三个字段补成一行，否则失败审计里 `lines` 是空的，
		// 而"他到底想领什么"正是要查的第一个问题。
		line := biz.IssueLineInput{SparePartID: in.SparePartID, Qty: in.Qty}
		if in.LocationID != nil {
			line.LocationID = *in.LocationID
		}
		lines = []biz.IssueLineInput{line}
	}
	auditmw.SetAuditEvent(r, auditctx.Event{
		Action:       auditmodel.ActionMechopsPartIssue,
		ResourceType: auditctx.ResourceMechops,
		ResourceID:   strconv.FormatUint(orderID, 10),
		Status:       auditctx.StatusFailure,
		ErrorCode:    errorCodeOf(err),
		ErrorMessage: err.Error(),
		Payload: map[string]any{
			"order_id": orderID,
			"lines":    lines,
			"note":     in.Note,
			"ok":       false,
		},
	})
}

// errorCodeOf 把错误映射成与响应体一致的 code（审计里也要能按 code 筛）。
func errorCodeOf(err error) string {
	if err == nil {
		return ""
	}
	_, code := mapError(err)
	return code
}
