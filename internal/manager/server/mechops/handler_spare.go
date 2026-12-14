package mechops

// ---------------------------------------------------------------------------
// T-55 备件消耗基线（FR-606 的数据侧）+ T-37 领用扣减（FR-504）
//
// 两个端点，一读一写：
//
//	GET  /v1/mechops/spare-forecasts           消耗基线报表
//	POST /v1/mechops/orders/{id}/part-issues   领用（多行 + 原子扣减）
//
// 读端点的响应**不是** {items,total} 而是报表结构（accumulation / rows /
// totals / truncated / notes），与 GET /collect/quality 的 QualityReport 同形：
// {items,total} 表达不了"数据积累中"这个状态，前端就只能靠 total==0 去猜，
// 而 0 行的原因可能是"还没积累"也可能是"筛选没命中"。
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
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

// spareForecasts  GET /v1/mechops/spare-forecasts?section_code=&part_id=&from_period=&to_period=
//
// 权限：mechops:resources:list（A/S/V/F 四角色都持有的台账读键）。
// 备件消耗基线是台账物资数据的读延伸，现场技师（F）也该看得到自己领过的
// 耗用曲线；引入 mechops:spare:list 会在 /permissions/me 里多出一个没有
// 页面能加载的可见项，而 keys 的引入点属 T-36/T-37。
//
// 响应：报表结构（见 SpareConsumptionReport）。
//
//	accumulation.months_accumulated  已积累月份数（表里有的不重复月份数）
//	accumulation.months_required     12
//	accumulation.state               ready（>=12）| accumulating
//	accumulation.latest_period       最新月份，表空时 ""
//	rows / totals / truncated / notes
//
// 「第 N/12 月」的 N 由前端按 **N = min(months_accumulated + 1, 12)** 计算：
// N 表示"正在积累第 N 个月"，表空时 months_accumulated=0 → 第 1/12 月。
//
// 表空时返回 **200** + state=accumulating + rows=[]：这是验收项
// 「表空时显示数据积累中而不是报错」。
func (h *Handler) spareForecasts(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	partID, err := svc.UintPtr(q.Get("part_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var pid uint64
	if partID != nil {
		pid = *partID
	}
	report, err := h.svc.Domain().SpareConsumptionReport(r.Context(), sc, biz.SpareConsumptionQuery{
		SectionCode: q.Get("section_code"),
		PartID:      pid,
		FromPeriod:  q.Get("from_period"),
		ToPeriod:    q.Get("to_period"),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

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
	out, err := h.svc.Domain().IssueParts(r.Context(), sc, orderID, &in)
	if err != nil {
		h.auditPartIssueFailure(r, orderID, &in, err)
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
