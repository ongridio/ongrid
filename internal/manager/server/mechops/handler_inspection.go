package mechops

// ---------------------------------------------------------------------------
// T-34 / FR-501 巡检计划与执行的 6 个 handler
//
//	GET   /v1/mechops/inspection/plans              mechops:inspection:list  （本期新增键）
//	POST  /v1/mechops/inspection/plans              mechops:inspection:write
//	PATCH /v1/mechops/inspection/plans/{id}         mechops:inspection:write
//	GET   /v1/mechops/inspection/runs               mechops:inspection:list
//	POST  /v1/mechops/inspection/runs               mechops:inspection:write
//	GET   /v1/mechops/inspection/runs/{id}/report   mechops:inspection:list
//
// 单独一个文件而不是并进 handler_alert_order.go：那里已经是 1000 行的告警 +
// 工单混合体，而巡检与前两者没有共享逻辑（与 handler_technician.go /
// handler_spare.go 拆开的理由一致）。
//
// 三条 HTTP 层的硬约束（每一条都有对应的 400 用例）：
//   - `cron_spec` 非法 → 400 `mechops.invalid_argument`（写入时拦住第一道）
//   - `scope` 全空 → 400 `mechops.empty_scope`（**不"善意地"退化成扫全网**）
//   - `dry_run=false` → 400 `mechops.write_verify_locked`（第一道锁）
// ---------------------------------------------------------------------------

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// listInspectionPlans  GET /v1/mechops/inspection/plans?enabled=1&section_code=
//
// 响应 {items,total}。**不分页**：计划是十级（设计 §9.2）。
//
// 每行带四个派生字段：`scope` / `check_items`（解析后的结构化形态）、
// `runnable` + `reason`（cron 或 JSON 坏了时必须一眼看得出来 —— 否则"永不
// 触发"在监控里和"还没到点"一模一样）、`next_fire_at`（下一次该跑的时刻）。
func (h *Handler) listInspectionPlans(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListInspectionPlans(r.Context(), sc, biz.InspectionPlanFilter{
		Enabled:     svc.Bool(q.Get("enabled")),
		SectionCode: q.Get("section_code"),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createInspectionPlan  POST /v1/mechops/inspection/plans
//
// 请求：
//
//	{"plan_code":"TUN-A-DAILY","name":"隧道A日巡","cron_spec":"0 9 * * *",
//	 "scope":{"section_code":"TUN-A"},"check_items":[{"code":"cam_online",
//	 "title":"摄像机在线","type":"metric","required":true,
//	 "target":{"resource_type":"camera","metric_name":"online"}}],
//	 "enabled":true,"write_verify_enabled":false}
//
// 400 的四种：cron 非法 / scope 全空（`mechops.empty_scope`）/ check_items 空或
// code 重复或 type 不在闭集 / plan_code 缺失。409：plan_code 已存在。
//
// `write_verify_enabled` 缺省 **false**（不是 true）：这是"允许向设备下发写
// 操作"的能力开关，默认值是安全面，不是便利性。
func (h *Handler) createInspectionPlan(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.InspectionPlanCreateInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateInspectionPlan(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionPlanCreate,
		strconv.FormatUint(out.ID, 10), out.PlanCode,
		map[string]any{
			"plan_code": out.PlanCode, "cron_spec": out.CronSpec,
			"section_code": out.SectionCode, "enabled": out.Enabled,
			"write_verify_enabled": out.WriteVerifyEnabled,
			"check_items":          len(out.CheckItems),
		})
	writeJSON(w, http.StatusOK, out)
}

// updateInspectionPlan  PATCH /v1/mechops/inspection/plans/{id}
//
// 请求体全部可选（指针语义：缺键 = 不动）。`check_items` 传了就**整份替换**
// （它是数组，没有"部分更新"的语义可用）。
//
// **不接受 `last_scheduled_at`**：它是调度器自己的状态，只增不减。显式传它会
// 得到 400 而不是被静默忽略 —— 静默忽略会让调用方以为自己改成功了。
func (h *Handler) updateInspectionPlan(w http.ResponseWriter, r *http.Request) {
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
	var patch biz.InspectionPlanPatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateInspectionPlan(r.Context(), sc, id, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionPlanUpdate,
		strconv.FormatUint(id, 10), out.PlanCode,
		map[string]any{
			"changed": inspectionPatchKeys(patch),
			"enabled": out.Enabled, "write_verify_enabled": out.WriteVerifyEnabled,
			"cron_spec": out.CronSpec, "runnable": out.Runnable,
		})
	writeJSON(w, http.StatusOK, out)
}

// inspectionPatchKeys 列出本次实际带上的键（顺序固定，便于比对审计行）。
func inspectionPatchKeys(p biz.InspectionPlanPatch) []string {
	keys := make([]string, 0, 6)
	if p.Name != nil {
		keys = append(keys, "name")
	}
	if p.CronSpec != nil {
		keys = append(keys, "cron_spec")
	}
	if p.Scope != nil {
		keys = append(keys, "scope")
	}
	if p.CheckItems != nil {
		keys = append(keys, "check_items")
	}
	if p.Enabled != nil {
		keys = append(keys, "enabled")
	}
	if p.WriteVerifyEnabled != nil {
		keys = append(keys, "write_verify_enabled")
	}
	return keys
}

// listInspectionRuns  GET /v1/mechops/inspection/runs?plan_id=&state=&from=&to=
//
// 响应 {items,total}，**不含 `report_md`**（T-35 的验收原文：正文只在
// GET /runs/{id}/report 里给）。
func (h *Handler) listInspectionRuns(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	planID, err := svc.UintPtr(q.Get("plan_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	from, err := svc.Time(q.Get("from"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	to, err := svc.Time(q.Get("to"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var pid uint64
	if planID != nil {
		pid = *planID
	}
	items, total, err := h.svc.Domain().ListInspectionRuns(r.Context(), sc, biz.InspectionRunFilter{
		Page:   svc.Page(q.Get("page"), q.Get("page_size")),
		PlanID: pid,
		State:  q.Get("state"),
		From:   from,
		To:     to,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createInspectionRun  POST /v1/mechops/inspection/runs
//
// 一条端点同时承担"管理端手工发起"与"H5 离线补传"（T-39）：body 里直接带
// `results[]`，**一次提交整条 run**。离线场景下"先建 run 再逐项 PATCH"会让
// 半条 run 卡在 running 里。
//
// 请求：
//
//	{"plan_id":3,"source":"h5_offline","dry_run":true,
//	 "client_op_id":"3f2a...","started_at":"2026-03-01T09:00:00+08:00",
//	 "finished_at":"2026-03-01T09:20:00+08:00",
//	 "results":[{"code":"cam_online","state":"abnormal","detail":"3 号机离线"}]}
//
// 关键行为：
//   - `dry_run=false` → **400 `mechops.write_verify_locked`**（本期唯一的第二道锁
//     在装配层：InspectionActionPort 恒为 nil）
//   - `client_op_id` 命中既有 run → **200 且返回既有 run**（不是 409）
//   - `source` 由**路由组**决定，客户端传什么都不看：PC 组强制 `manual`，
//     H5 组强制 `h5_offline`（见 h5CreateInspectionRun）。用例内部仍只拒
//     `scheduler`（调度产生的 run 只由 RunInspectionLoop 建）
//   - `state` 由服务端派生，客户端传了也不看
//
// # 为什么在这里强制 source（T-43 收口 R4）
//
// `source` 是报表区分"计划巡检 vs 现场自主"的**唯一依据**，而两者的 `finish`
// 语义不同：`h5_offline` 允许"只交一部分、保持 running"（现场走一段交一段），
// `manual` 缺必填项就是 failed（一次交完）。如果允许客户端自己声明，PC 上一个
// 调用方就能自称 h5_offline，把一张没交完的单变成"进行中"—— 报表从此分不清。
//
// 收口放在**路由组**而不是 `CreateInspectionRun` 内部：一个 biz 用例被两个入口
// 共用时，"这个入口属于哪种会话形态"是**入口**的属性，不是用例的属性。写成路由
// 组白名单之后，答案只有一处，用例里那条 h5_offline 分支一个字符都不用改。
func (h *Handler) createInspectionRun(w http.ResponseWriter, r *http.Request) {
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
	// 路由组白名单：PC 入口只可能是手工录入。客户端传的 `h5_offline` / `manual`
	// 一律被改写成 manual（见上面的注释）。
	in.Source = mechops.InspectionSourceManual
	out, replayed, err := h.svc.Domain().CreateInspectionRun(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"plan_id": out.PlanID, "run_code": out.RunCode, "state": out.State,
		"source": out.Source, "dry_run": out.DryRun, "replayed": replayed,
		"results": len(out.Results),
	}
	if out.ClientOpID != nil {
		payload["client_op_id"] = *out.ClientOpID
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionRunSubmit,
		strconv.FormatUint(out.ID, 10), out.RunCode, payload)
	// 幂等命中同样回 200：断网补传被拒（409）等于把现场那趟活白干。
	writeJSON(w, http.StatusOK, out)
}

// inspectionRunReport  GET /v1/mechops/inspection/runs/{id}/report
//
// 返回 `{id, run_code, plan_id, state, report_md}`。T-35 会把 report_md 的版式
// 重写，本任务只保证"有这个端点、正文能读出来"。
//
// 路径是 4 段静态后缀（`/inspection/runs/{id}/report`），与 `/inspection/runs`
// （3 段）不冲突 —— chi 按整段匹配。
func (h *Handler) inspectionRunReport(w http.ResponseWriter, r *http.Request) {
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
	report, err := h.svc.Domain().InspectionReport(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// createInspectionRunOrder  POST /v1/mechops/inspection/runs/{id}/orders
//
// T-35：把一次巡检的失败项转成一张工单，来源落在 `orders.inspection_run_id`。
//
// 请求：`{"resource_id":42,"level_code":"P3","title":"可选","note":"可选",
// "check_codes":["cam_online"]}`
//
//   - `resource_id` **必填**：工单的 dom/section 由设备推导，没有锚点建不出
//     合法的单（primary_resource_id 是 NOT NULL）。巡检项说的是"查什么"，
//     不是"查了谁"。
//   - `check_codes` 缺省 = 全部异常项；给了就只转这几项。
//
// 三种拒绝，语义不同，前端要分开提示：
//
//	409 `mechops.conflict`  run 还在跑 / 没有异常项可转
//	400 `mechops.invalid_argument`  缺 resource_id 或级别非法
//	404                     run 或设备不存在
//
// **重复点击不是错误**：一次巡检最多一张单（唯一索引），第二次请求返回既有单
// 并带 `replayed=true`。把它做成 409 会让"网络超时后再点一次"变成一个死路，
// 与 H5 补传同一口径。
func (h *Handler) createInspectionRunOrder(w http.ResponseWriter, r *http.Request) {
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
	var in biz.InspectionOrderInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, replayed, err := h.svc.Domain().CreateOrderFromInspectionRun(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderCreate, strconv.FormatUint(out.ID, 10), out.OrderNo,
		map[string]any{
			"source": biz.OrderSourceInspection, "inspection_run_id": id,
			"resource_id": in.ResourceID, "level_code": out.LevelCode,
			"check_codes": in.CheckCodes, "replayed": replayed,
		})
	// 200 而不是 201：重放也走这一条，状态码区分不了"新建/既有"，用 replayed 表达。
	writeJSON(w, http.StatusOK, map[string]any{"order": out, "replayed": replayed})
}
