package mechops

// ---------------------------------------------------------------------------
// T-55 备件消耗基线（FR-606 的数据侧）
//
// 两个端点，一读一写：
//
//	GET  /v1/mechops/spare-forecasts           消耗基线报表
//	POST /v1/mechops/orders/{id}/part-issues   登记一次备件领用
//
// 读端点的响应**不是** {items,total} 而是报表结构（accumulation / rows /
// totals / truncated / notes），与 GET /collect/quality 的 QualityReport 同形：
// {items,total} 表达不了"数据积累中"这个状态，前端就只能靠 total==0 去猜，
// 而 0 行的原因可能是"还没积累"也可能是"筛选没命中"。
//
// 写端点挂在工单下面（而不是 T-37 的 POST /spare-issues）：领用必须关联工单，
// 路径本身就把这条约束说清楚了。T-37 落地"扣库存 + 写事件"时复用同一个
// biz 用例，本端点保留为"仅登记"的轻量形态。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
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
// 请求：{"spare_part_id": 7, "qty": 2, "location_id": 3, "note": "..."}
// 响应：{"event": <WorkOrderEvent>}（200）；qty<=0 / 缺 spare_part_id → 400，
// 工单或备件不存在 → 404，工单已取消 → 409，跨 dom → 403。
//
// 本期不扣库存（T-37 负责）。审计动作 mechops_part_issue 记一条，
// payload 带 part/qty/location —— 事后要回答的就是"谁在哪张单上领了什么、几个"。
func (h *Handler) recordPartIssue(w http.ResponseWriter, r *http.Request) {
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
	var in biz.RecordPartIssueInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ev, err := h.svc.Domain().RecordPartIssue(r.Context(), sc, orderID, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"order_id":      orderID,
		"spare_part_id": in.SparePartID,
		"qty":           in.Qty,
	}
	if in.LocationID != nil && *in.LocationID != 0 {
		payload["location_id"] = *in.LocationID
	}
	// ResourceID 用工单 ID：本用例只回事件（设计 §3.3 的签名），工单号在
	// 事件里没有，而工单 ID 是这条审计最自然的锚点（order_id 也在 payload 里）。
	auditSuccess(r, auditmodel.ActionMechopsPartIssue, strconv.FormatUint(orderID, 10), "", payload)
	writeJSON(w, http.StatusOK, map[string]any{"event": ev})
}
