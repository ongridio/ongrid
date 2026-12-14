package mechops

// ---------------------------------------------------------------------------
// 现场端（H5）端点（T-24）
//
//	POST /h5/session         {code}  → 换身份、种 HttpOnly cookie
//	GET  /h5/devices/{code}         → 设备卡（不在台账/不在可见范围 → 403 device_unbound）
//	POST /h5/reports                → 现场报修（T-26）：建单并带出同组设备的在途单
//
// T-39（H5 巡检与领件）再挂 6 条。它们**全部是"同一个 biz 用例的第二条路由"**，
// 不是路由复用：`cmd/ongrid/http.go` 只对 H5 组开 `AllowCookie`，企微内嵌浏览器
// 不带 Authorization header，调 PC 端点必然 401。所以"能复用就复用"这件事只在
// 用例层成立，路由层必须各挂一条。
//
// 登录端点本身不要求 bearer（它用 OAuth code 换身份），数据端点走同一条
// 鉴权链，只是 H5 路由组额外允许从 cookie 取 token（见 cmd/ongrid/http.go）。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

func (h *Handler) h5Session(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateH5Session(r.Context(), strings.TrimSpace(in.Code))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// HttpOnly + Secure + SameSite=Lax：token 不进 JS 可达的地方。
	// Secure 在本地 http 调试时会让浏览器丢弃这个 cookie —— 这是刻意的，
	// 生产（企微内嵌浏览器）一定是 https。
	http.SetCookie(w, &http.Cookie{
		Name:     biz.H5SessionCookieName,
		Value:    out.Token,
		Path:     "/",
		MaxAge:   biz.H5SessionTTL,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"user_name":  out.Identity.UserName,
		"worker_no":  biz.FieldUserLabel(out.Identity),
		"expires_in": biz.H5SessionTTL,
	})
}

func (h *Handler) h5Device(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	res, err := h.svc.Domain().BindH5Device(r.Context(), sc, chi.URLParam(r, "code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// h5Report 是现场报修（T-26）。
//
// 返回 201 而不是 200：这条请求**创建了**一条工单，前端据状态码决定是
// "报修成功，单号 MOxxx" 还是"已有同组设备的在途单，要去看看吗"。
func (h *Handler) h5Report(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.FieldReportInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ReportFaultFromField(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// h5ReportPreview 是报修页第一屏的预检：同组设备 24h 内有没有在途单。
func (h *Handler) h5ReportPreview(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().PreviewFieldReport(r.Context(), sc, r.URL.Query().Get("resource_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// T-39 / FR-501 H5 巡检与领件（6 条，复用既有用例，0 个新权限键）
// ---------------------------------------------------------------------------

// h5InspectionTasks  GET /v1/mechops/h5/inspection/tasks
//
// 离线缓存的**唯一数据源**：一次往返给出 plans[]（含 check_items 与 updated_at）
// 与今日 running 的 runs[]（含已有 results）。分成两个端点的话，断网前那次刷新
// 可能只成功一半（拿到计划、没拿到 run），现场就会为一次已在进行的巡检重复建单。
func (h *Handler) h5InspectionTasks(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ListH5InspectionTasks(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// h5CreateInspectionRun  POST /v1/mechops/h5/inspection/runs
//
// 「服务端没有相应 run，现场自主执行」走这条。与 PC 的 `POST /inspection/runs`
// **同一个用例**，唯一区别是这里**强制 source = h5_offline**。
//
// 为什么不信客户端声明的 source：用例只拒了 `scheduler`（那是 worker 专用），
// `manual` 仍然可以被冒充。而 `source` 是报表区分"计划巡检 vs 现场自主"的
// **唯一依据** —— 让客户端自己选，等于让它自己决定这次算不算完成率的分母。
func (h *Handler) h5CreateInspectionRun(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.InspectionRunInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	in.Source = mechops.InspectionSourceH5Offline
	out, replayed, err := h.svc.Domain().CreateInspectionRun(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"plan_id": out.PlanID, "run_code": out.RunCode, "state": out.State,
		"source": out.Source, "dry_run": out.DryRun, "replayed": replayed,
		"results": len(out.Results), "channel": "h5",
	}
	if out.ClientOpID != nil {
		payload["client_op_id"] = *out.ClientOpID
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionRunSubmit,
		strconv.FormatUint(out.ID, 10), out.RunCode, payload)
	writeJSON(w, http.StatusOK, out)
}

// h5MergeInspectionRunResults  POST /v1/mechops/h5/inspection/runs/{id}/results
//
// 「巡检项已被他人完成则跳过不覆盖」的**唯一落点**（T-39 的核心）。
// 响应必须带 skipped_codes：不带的话 H5 会把别人做过的项当成自己做的划掉。
func (h *Handler) h5MergeInspectionRunResults(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.InspectionMergeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().MergeInspectionRunResults(r.Context(), sc, id, &in)
	if err != nil {
		// 失败也要留痕：合并被拒（终态 / 并发 / 400）是事后复盘"这批为什么没交上"的第一问，
		// 而 409 的 details 只活在响应里。
		auditFailure(r, auditmodel.ActionMechopsInspectionRunSubmit,
			strconv.FormatUint(id, 10), err,
			map[string]any{"verb": "merge", "channel": "h5", "ok": false})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionRunSubmit, strconv.FormatUint(out.RunID, 10), "",
		map[string]any{
			"verb": "merge", "channel": "h5", "state": out.State,
			"applied": out.AppliedCodes, "skipped": out.SkippedCodes,
			"finished_at": formatTimePtr(out.FinishedAt),
		})
	writeJSON(w, http.StatusOK, out)
}

// h5Orders  GET /v1/mechops/h5/orders?status=&page=&page_size=
//
// 领件页的工单来源。**不做 `GET /h5/orders/{id}`**：列表已经够用，多一个端点
// 只是把同一个结构再取一次（多一次断网时可能失败的机会）。
//
// 响应里的 `status` 与 `section_code` 两个字段是领件页的**前置条件**：
// 已取消的单不能领（服务端 409 也拦，但现场不该点进去才知道），
// 库位要与工单同中心（T-37 的 `mechops.stock_cross_section`）。
func (h *Handler) h5Orders(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListOrders(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")),
		biz.OrderListFilter{
			Status:      q.Get("status"),
			LevelCode:   q.Get("level_code"),
			SectionCode: q.Get("section_code"),
		})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// h5PartIssue  POST /v1/mechops/h5/orders/{id}/part-issues
//
// 与 PC 端点**同键同用例**（`orders:write` + `IssueParts`）：领件是"能改工单的
// 人才该能做"的动作，/permissions/me 的回答必须与 PC 一致。多行、原子扣减、
// 409 短缺明细全在 T-37，这里只换鉴权方式。
//
// 审计多一个 `channel: h5`：现场绕过 PC 直接领件这件事，事后要能一眼看出来。
func (h *Handler) h5PartIssue(w http.ResponseWriter, r *http.Request) {
	h.recordPartIssueAt(w, r, "h5")
}

// h5StockLevels  GET /v1/mechops/h5/stock-levels?location_id=
//
// 领件页选件时看余量。**刻意不缓存**（设计 §16.3）：余量随时在变，缓存会让
// 现场白跑一趟 —— 这正是"离线队列不装领件"的同一条理由的另一面。
// 直接复用 PC 的 handler：它的查询参数与响应形状完全一样，另写一份只会分叉。
func (h *Handler) h5StockLevels(w http.ResponseWriter, r *http.Request) {
	h.listStockLevels(w, r)
}
