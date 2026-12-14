package mechops

// ---------------------------------------------------------------------------
// T-49 / T-50 绩效与周期报表的 HTTP 适配层（FR-704 / FR-705）
//
// 十三条路由，**零新增权限键**（键面冻结在 45 个，D-1 锁定）：
//
//	1. GET  /performance                           绩效五维视图
//	2. GET  /performance/locks                     已锁周期列表
//	3. POST /performance/locks                     锁定（快照冻结）
//	4. GET  /performance/export                    CSV 导出（FR-704「导出留痕」）
//	5. GET  /reports/schedules                     报表排期列表
//	6. POST /reports/schedules                     建排期（daily/weekly/monthly）
//	7. PATCH /reports/schedules/{id}               启停 / 改渠道 / 改时区
//	8. POST /reports/schedules/{id}/run-now        立刻跑一次（当期）
//	9. POST /reports/runs                          ad_hoc 触发（{from,to,scope}）
//	10. GET /reports/runs                          跑批列表
//	11. GET /reports/runs/{id}                     跑批详情
//	12. POST /reports/runs/{id}/redeliver          重发（失败可重试，上限 3）
//	13. GET /reports/cost-analysis                 单均成本（按 FA / 中心 / 供应商）
//
// **全部挂 `mechops:performance:list`**。为什么 5 条写路由可以挂在"读键"上：
// ① 键面冻结，45 键里没有 performance:write；② `performance:list` **事实上是
// A/S 专属键**（D / V / F 都没有，`roles.go` 三段逐一核过），所以"读键承载写
// 路由"不扩大任何授权面；③ 真正要保护的是 **V 不能看绩效、不能导出**
// （PRD P0-3.1/3.2），V 没有这个键，两条都是键级拒绝（403 + 一条 denied 审计）。
//
// 本层只做解析 / 响应 / 审计。三条既有纪律照旧：
//
//  1. 错误到状态码的映射在 routes.go 的 mapError（**顺序 switch**）—— 新 code
//     必须排在它 wrap 的通用哨兵之前（T-21 起反复踩过）；
//  2. 失败也要留审计（审计在 auditmw、事务之外，回滚带不走它）；
//  3. 响应结构只增字段。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 解析辅助
// ---------------------------------------------------------------------------

// perfQuery 解析绩效的公共过滤集（period / scope / dims）。
//
// `dims` 支持逗号分隔（`?dims=center,team`）与重复键（`?dims=center&dims=team`）
// 两种写法：前者是 curl 的手写习惯，后者是前端的 `URLSearchParams` 行为 ——
// 只支持一种会让另一边的调用方拿到"全部维度"而毫无提示。
func perfQuery(r *http.Request) biz.PerformanceQuery {
	q := r.URL.Query()
	return biz.PerformanceQuery{
		Period: strings.TrimSpace(q.Get("period")),
		Scope:  strings.TrimSpace(q.Get("scope")),
		Dims:   splitCommaList(q["dims"]),
	}
}

// splitCommaList 把多值 query 参数摊平成列表（空元素丢掉）。
func splitCommaList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// queryTime 解析必填的 RFC3339 时间参数（ad_hoc 的 from/to）。
//
// 严格拒绝而不是"解析不出来就当没给"：一个解析失败的 to 被忽略会变成"窗口到
// 现在为止"，而调用方以为自己在要一个已结束的窗口。
func queryTime(q map[string][]string, key string) (time.Time, error) {
	raw := ""
	if v, ok := q[key]; ok && len(v) > 0 {
		raw = strings.TrimSpace(v[0])
	}
	if raw == "" {
		return time.Time{}, fmt.Errorf("%w: %s 必填（RFC3339）", errs.ErrInvalid, key)
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s 必须是 RFC3339 时间（例如 2026-11-01T00:00:00Z）",
			errs.ErrInvalid, key)
	}
	return t, nil
}

// ---------------------------------------------------------------------------
// ①..④ 绩效
// ---------------------------------------------------------------------------

// getPerformance  GET /v1/mechops/performance
//
// 未锁 → 实时聚合（source=live）；已锁 → 读快照（source=snapshot）。
// **响应自带对账字段**（`dimensions[i].total.additive`），所以验收 ①「五维之和
// = 总量」可以只靠响应断言，不需要连库。
func (h *Handler) getPerformance(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().GetPerformance(r.Context(), sc, perfQuery(r))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// listPerformanceLocks  GET /v1/mechops/performance/locks
func (h *Handler) listPerformanceLocks(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListPerformanceLocks(r.Context(), sc, biz.PerformanceLocksQuery{
		Page: svc.Page(q.Get("page"), q.Get("page_size")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// lockPerformanceInput 是 POST /performance/locks 的请求体。
type lockPerformanceInput struct {
	Period string `json:"period"`
	Scope  string `json:"scope"`
	Note   string `json:"note"`
}

// lockPerformance  POST /v1/mechops/performance/locks
//
// 锁 = **快照冻结**（不是"一个布尔值"）。「不可改」只有在"读过的那份数被存下来了"
// 时才成立 —— 纯实时聚合下，下一次工单变化就让结论变了。
//
// 审计 `mechops_performance_lock`：这一行是"五维之和 = 总量**曾被证明过**"的
// 唯一外部证据（成功时响应里只有一个数，证明过程在锁定那一刻发生）。
func (h *Handler) lockPerformance(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in lockPerformanceInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"period": in.Period, "scope": in.Scope,
	}
	res, err := h.svc.Domain().LockPerformance(r.Context(), sc, biz.LockPerformanceInput{
		Period: in.Period, Scope: in.Scope, Note: in.Note,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsPerformanceLock, "", err, payload)
		writeErr(w, r, err)
		return
	}
	payload["period_key"] = res.PeriodKey
	payload["scope_key"] = res.ScopeKey
	payload["buckets"] = res.Buckets
	payload["as_of"] = res.AsOf.UTC().Format(time.RFC3339)
	if in.Note != "" {
		payload["note"] = in.Note
	}
	auditSuccess(r, auditmodel.ActionMechopsPerformanceLock, res.PeriodKey, res.ScopeKey, payload)
	writeJSON(w, http.StatusOK, res)
}

// exportPerformance  GET /v1/mechops/performance/export
//
// **FR-704 的验收原文就是「导出留痕」** —— 这条审计不是可选项。
//
// 未锁也允许导出（那是最容易被当成"正式结论"带走的一份数，最该留痕），所以
// 文件名带 `-live` 后缀：CSV 里塞注释行会破坏 `encoding/csv` 的消费方，而
// `LabelExportCSV` 也没有注释行的先例。
//
// **不记导出内容本身**（内容可由快照复算；把整份数据抄进审计会让审计表变成
// 第二份产物，而审计 180 天 ≠ 快照永久，两者必然对不上）。谁 / 何时 / 从哪来
// 由审计行自带字段与 center 覆盖。
func (h *Handler) exportPerformance(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	exp, rows, err := h.svc.PerformanceExportCSV(r.Context(), sc, perfQuery(r))
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsPerformanceExport, "", err,
			map[string]any{"period": r.URL.Query().Get("period"), "scope": r.URL.Query().Get("scope")})
		writeErr(w, r, err)
		return
	}
	name := "mechops-performance-" + exp.PeriodKey + ".csv"
	if exp.Source == biz.PerfSourceLive {
		name = "mechops-performance-" + exp.PeriodKey + "-live.csv"
	}
	if exp.ScopeKey != mechops.PerfScopeAll {
		name = strings.ReplaceAll(name, ".csv", "-"+strings.ReplaceAll(exp.ScopeKey, ":", "_")+".csv")
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_ = svc.CSV(w, svc.PerformanceExportHeader, rows)
	auditSuccess(r, auditmodel.ActionMechopsPerformanceExport, exp.PeriodKey, exp.ScopeKey, map[string]any{
		"period_key": exp.PeriodKey,
		"scope_key":  exp.ScopeKey,
		"source":     exp.Source,
		"as_of":      exp.AsOf.UTC().Format(time.RFC3339),
		"dims":       exp.Dims,
		"rows":       len(rows),
		"format":     "csv",
	})
}

// ---------------------------------------------------------------------------
// ⑤..⑧ 排期
// ---------------------------------------------------------------------------

// listReportSchedules  GET /v1/mechops/reports/schedules
func (h *Handler) listReportSchedules(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, err := h.svc.Domain().ListReportSchedules(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// createReportScheduleInput 是 POST /reports/schedules 的请求体。
type createReportScheduleInput struct {
	Kind       string   `json:"kind"`
	Name       string   `json:"name"`
	CronSpec   string   `json:"cron_spec"`
	Timezone   string   `json:"timezone"`
	Scope      string   `json:"scope"`
	ChannelIDs []uint64 `json:"channel_ids"`
}

// createReportSchedule  POST /v1/mechops/reports/schedules
//
// 建的是**平台 `report_schedules` 的一行**（C-04 冻结），`scope_json` 里写
// `{"kind":"mechops","scope":"…"}` —— 那是唯一的域标记。
//
// 为什么不能借用平台的排期器就完事：平台的 `FactsCollector` 只认 fleet_tags /
// edge_ids / severity_min 三个字段，`ParseScope` 对未知键**静默忽略** —— 它会把
// mechops 的范围读成零值（= 全域）并生成一份**平台车队报告**。所以生成端必须
// 按 `scope_json.kind` 分流（cmd/ongrid/mechops_report.go 的 router）。
func (h *Handler) createReportSchedule(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in createReportScheduleInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{"op": "create", "kind": in.Kind, "scope": in.Scope}
	out, err := h.svc.Domain().CreateReportSchedule(r.Context(), sc, biz.ReportScheduleCreate{
		Name: in.Name, Kind: in.Kind, CronSpec: in.CronSpec, Timezone: in.Timezone,
		ScopeKey: in.Scope, ChannelIDs: in.ChannelIDs, CreatedBy: sc.UserID,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsReportSchedule, "", err, payload)
		writeErr(w, r, err)
		return
	}
	payload["schedule_id"] = out.ID
	payload["kind"] = out.Kind
	payload["scope_key"] = out.ScopeKey
	payload["channel_ids"] = out.ChannelIDs
	auditSuccess(r, auditmodel.ActionMechopsReportSchedule,
		strconv.FormatUint(out.ID, 10), out.Name, payload)
	writeJSON(w, http.StatusCreated, out)
}

// patchReportScheduleInput 是 PATCH /reports/schedules/{id} 的请求体。
//
// 全指针：`enabled:false` 与"没带 enabled"必须能分开 —— 用值语义会让"只想改
// 渠道"顺手把排期停掉。
type patchReportScheduleInput struct {
	Enabled    *bool    `json:"enabled"`
	ChannelIDs []uint64 `json:"channel_ids"`
	Timezone   *string  `json:"timezone"`
	Name       *string  `json:"name"`
}

// updateReportSchedule  PATCH /v1/mechops/reports/schedules/{id}
func (h *Handler) updateReportSchedule(w http.ResponseWriter, r *http.Request) {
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
	var in patchReportScheduleInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{"op": "update", "schedule_id": id}
	out, err := h.svc.Domain().UpdateReportSchedule(r.Context(), sc, biz.ReportSchedulePatch{
		ID: id, Enabled: in.Enabled, ChannelIDs: in.ChannelIDs,
		Timezone: in.Timezone, Name: in.Name,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsReportSchedule, strconv.FormatUint(id, 10), err, payload)
		writeErr(w, r, err)
		return
	}
	// payload 带 op：建与改共用一个 action（折叠规则同前四个切片），
	// 而"改了哪个字段"进 payload。
	if in.Enabled != nil {
		payload["enabled"] = *in.Enabled
	}
	if in.ChannelIDs != nil {
		payload["channel_ids"] = in.ChannelIDs
	}
	if in.Timezone != nil {
		payload["timezone"] = *in.Timezone
	}
	auditSuccess(r, auditmodel.ActionMechopsReportSchedule,
		strconv.FormatUint(id, 10), out.Name, payload)
	writeJSON(w, http.StatusOK, out)
}

// runReportScheduleNow  POST /v1/mechops/reports/schedules/{id}/run-now
//
// 立刻跑一次（当期）。窗口由**平台的 PeriodFor** 算（"当期"的定义只有一处），
// 所以本函数不接受 from/to —— 想指定窗口请用 ad_hoc。
func (h *Handler) runReportScheduleNow(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().TriggerReportNow(r.Context(), sc, biz.ReportTriggerInput{
		ScheduleID: &id,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsReportTrigger, strconv.FormatUint(id, 10), err,
			map[string]any{"schedule_id": id})
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"schedule_id": id,
		"run_id":      out.ID,
		"period_key":  out.PeriodKey,
		"scope_key":   out.ScopeKey,
		"report_type": out.ReportType,
		"existing":    out.Existing,
	}
	// 失败后重跑要与"首次触发"区分：run 行上没有 retry_count 列，数这两行审计
	// 就是"重试了几次"的答案（不新增第二个 action —— 同一件事，子品类进 payload）。
	if out.Retried {
		payload["retry_of_failed"] = true
	}
	auditSuccess(r, auditmodel.ActionMechopsReportTrigger,
		strconv.FormatUint(out.ID, 10), out.PeriodKey, payload)
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// ⑨..⑫ 跑批
// ---------------------------------------------------------------------------

// triggerReportInput 是 POST /reports/runs（ad_hoc）的请求体。
type triggerReportInput struct {
	Type  string `json:"type"`
	From  string `json:"from"`
	To    string `json:"to"`
	Scope string `json:"scope"`
}

// triggerReportRun  POST /v1/mechops/reports/runs —— ad_hoc 触发。
//
// **返回 200 而不是 201**：幂等接口的两种结果（新建 / 命中既有）用同一个状态码
// 加一个 `existing` 布尔位，前端不必按两个分支渲染（同 T-37 扫码空箱的裁定）。
//
// 「同周期不产生第二行」的兑现：第二次同窗口触发在这里就返回既有 run，
// **一次都不调平台的 GenerateNow** → `reports` 表不会多出第二行。
func (h *Handler) triggerReportRun(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in triggerReportInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	from, err := parseBodyTime(in.From, "from")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	to, err := parseBodyTime(in.To, "to")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"type": in.Type, "scope": in.Scope,
		"from": from.UTC().Format(time.RFC3339), "to": to.UTC().Format(time.RFC3339),
	}
	out, err := h.svc.Domain().TriggerReportNow(r.Context(), sc, biz.ReportTriggerInput{
		Type: in.Type, From: from, To: to, Scope: in.Scope,
	})
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsReportTrigger, "", err, payload)
		writeErr(w, r, err)
		return
	}
	payload["run_id"] = out.ID
	payload["period_key"] = out.PeriodKey
	payload["scope_key"] = out.ScopeKey
	payload["existing"] = out.Existing
	// 同 run-now：failed 之后的重跑必须在审计里可辨（否则"这一期试过几次"查不出来）。
	if out.Retried {
		payload["retry_of_failed"] = true
	}
	auditSuccess(r, auditmodel.ActionMechopsReportTrigger,
		strconv.FormatUint(out.ID, 10), out.PeriodKey, payload)
	writeJSON(w, http.StatusOK, out)
}

// parseBodyTime 解析请求体里的时间字符串（RFC3339）。
func parseBodyTime(raw, field string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("%w: %s 必填（RFC3339）", errs.ErrInvalid, field)
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s 必须是 RFC3339 时间", errs.ErrInvalid, field)
	}
	return t, nil
}

// listReportRuns  GET /v1/mechops/reports/runs
func (h *Handler) listReportRuns(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListReportRuns(r.Context(), sc, biz.ReportRunQuery{
		ReportType: strings.TrimSpace(q.Get("type")),
		PeriodKey:  strings.TrimSpace(q.Get("period")),
		Status:     strings.TrimSpace(q.Get("status")),
		Page:       svc.Page(q.Get("page"), q.Get("page_size")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// getReportRun  GET /v1/mechops/reports/runs/{id}
//
// 含 delivery（逐渠道结果）、产物摘要（report_id）与 redeliver_count ——
// "为什么这次没收到"与"还能重发几次"都在这一条响应里。
func (h *Handler) getReportRun(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().GetReportRun(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// redeliverReportRun  POST /v1/mechops/reports/runs/{id}/redeliver
//
// 推送失败可重试（FR-705 验收）。**手动**（D-3 的裁决）、上限 3 次、每次一条
// 审计（payload 带 attempt 与结果）。
//
// 为什么不自动重试：自动重试会与"失败不阻断"打架（报表已经 ready，自动重试失败
// 只会把"这次投递真的挂了"埋在日志里）；通知渠道自身有重试；再加一个后台 loop
// 还要考虑单实例锁，收益不抵成本。
func (h *Handler) redeliverReportRun(w http.ResponseWriter, r *http.Request) {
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
	res, err := h.svc.Domain().RedeliverReportRun(r.Context(), sc, id)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsReportRedeliver, strconv.FormatUint(id, 10), err,
			map[string]any{"run_id": id})
		writeErr(w, r, err)
		return
	}
	// attempt 进 payload：第 4 次会被 409 挡掉，那一次也要有痕迹（失败分支已经
	// 留了一条），而成功的这几次要能数出"重发了几次"。
	auditSuccess(r, auditmodel.ActionMechopsReportRedeliver, strconv.FormatUint(id, 10), "", map[string]any{
		"run_id":         res.RunID,
		"attempt":        res.Attempt,
		"delivery_state": res.DeliveryState,
		"outcomes":       len(res.Outcomes),
	})
	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// ⑬ 成本分析
// ---------------------------------------------------------------------------

// costAnalysis  GET /v1/mechops/reports/cost-analysis
//
// 窗口缺省 = 近 30 天（与 `/orders/cost-summary` 同一个缺省）；上限 366 天
// （同一个常量）。`group_by` 缺省 fa，闭集外 → 400。
//
// `overall` 与 `/orders/cost-summary` 的 overall **逐字段相等** —— 那是 FR-705
// 验收「单均成本可复算」的直接判据（同一窗口下两个页面必须给出同一个数）。
func (h *Handler) costAnalysis(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	to := time.Now().UTC()
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			writeErr(w, r, fmt.Errorf("%w: to 必须是 RFC3339 时间", errs.ErrInvalid))
			return
		}
		to = parsed
	}
	from := to.AddDate(0, 0, -biz.CostSummaryDefaultWindowDays)
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			writeErr(w, r, fmt.Errorf("%w: from 必须是 RFC3339 时间", errs.ErrInvalid))
			return
		}
		from = parsed
	}
	out, err := h.svc.Domain().CostAnalysis(r.Context(), sc, biz.CostAnalysisQuery{
		From: from, To: to,
		GroupBy: strings.TrimSpace(q.Get("group_by")),
		TopN:    svc.AtoiDefault(q.Get("top_n"), 0),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// decodeBody 解析 JSON 请求体。
//
// 不做"空体 → 零值"的特殊处理：空体在 `decode` 里会得到 EOF 并变成 400，
// 而那正是我们想要的 —— 一个没有请求体的 POST /performance/locks 应该报
// "period 必填"而不是去锁一个空周期。
func decodeBody(r *http.Request, dst any) error {
	return decode(r, dst)
}
