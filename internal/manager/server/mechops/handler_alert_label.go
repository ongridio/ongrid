package mechops

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// T-21 告警标注闭环（FR-305 / PRD 5.4「关单三问」）
//
// 四个端点，权限键**零新增**（全部复用既有键，理由逐条写在下面）：
//
//	POST /v1/mechops/alerts/{id}/label   mechops:orders:write  写/改标注（幂等）
//	GET  /v1/mechops/alerts/{id}/label   mechops:orders:list   读单条（弹窗回显）
//	GET  /v1/mechops/alerts/labels/rate  mechops:alerts:list   标注率报表
//	GET  /v1/mechops/alerts/labels/export mechops:alerts:list  评测集 CSV
//
// 为什么单条用 orders 域键而不是 alerts 域键（这是本任务最容易"顺手统一"错
// 的地方）：roleFallback 的 RoleField（现场技师 F）有 orders:write/list，**刻意
// 没有** alerts:write/list（"告警规则治理不在一线"）。门禁挂在 orders:write 的
// 路径上，若标注要求 alerts:write，F 就会"必须先标注才能关单、但没有标注权限"，
// 他名下所有告警工单永远关不掉。**门禁与它的补偿动作必须在同一个权限域内。**
//
// 聚合与导出用 alerts:list 有直接先例：T-20 的 /alerts/quality-board/export
// 用的就是它（routes.go）。评测集里没有 PII（labeled_by 是内部 user id，
// 无姓名/邮箱），V 导出不构成越权。不新增 mechops:labels:export ——
// permissions_uc.go 的注释写明"在路由存在之前加键只会在菜单里多出加载不出来
// 的页面"，而本期不开前端入口。
// ---------------------------------------------------------------------------

// labelAnswerRequest 是 POST /alerts/{id}/label 的请求体。
//
// 四个字段都不带默认值：缺字段 → 空串 → 闭集校验拒（400）。三问都不允许
// "用默认值作答"（设计 §1.1 第 2 条：NOT NULL + 封闭枚举让漏写变成 400，
// 而不是一个看似合理的默认值）。
type labelAnswerRequest struct {
	IsTrue             string `json:"is_true"`              // true | false | unknown
	RootCauseConfirmed string `json:"root_cause_confirmed"` // confirmed | suspected | unknown
	Rework             string `json:"rework"`               // yes | no
	Note               string `json:"note"`
}

// putAlertLabel writes (or rewrites) one incident's annotation.
//
//	方法 / 路由：POST /v1/mechops/alerts/{id}/label
//	权限：mechops:orders:write（见文件头的死锁分析）
//	请求：{"is_true","root_cause_confirmed","rework","note"}
//	响应 200：标注行（含 id / labeled_by / labeled_at / created_at / updated_at）
//	错误：400 mechops.invalid_argument（闭集/长度/缺答）、
//	      403 mechops.forbidden（跨域）、404 mechops.not_found、
//	      501 mechops.not_wired
//
// 用 POST 不用 PUT：Handler.r 只支持 GET/POST/PATCH/DELETE，没有 PUT 分支 ——
// 为语义纯洁加一个 PUT 分支的收益为零。
func (h *Handler) putAlertLabel(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in labelAnswerRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	row, err := h.svc.Domain().PutAlertLabel(r.Context(), sc, id, biz.LabelAnswer{
		IsTrue:             strings.TrimSpace(in.IsTrue),
		RootCauseConfirmed: strings.TrimSpace(in.RootCauseConfirmed),
		Rework:             strings.TrimSpace(in.Rework),
		Note:               in.Note,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 每次写入（含覆写）都要留痕：这是唯一能手动改变误报率的动作（设计 R-2）。
	// payload 带写入后的三问，让"谁把 false 改成 true"可回溯。
	auditSuccess(r, auditmodel.ActionMechopsAlertLabel,
		strconv.FormatUint(row.IncidentID, 10), "",
		map[string]any{
			"is_true":              row.IsTrue,
			"root_cause_confirmed": row.RootCauseConfirmed,
			"rework":               row.Rework,
			"labeled_by":           row.LabeledBy,
		})
	writeJSON(w, http.StatusOK, row)
}

// getAlertLabel returns one incident's annotation.
//
//	方法 / 路由：GET /v1/mechops/alerts/{id}/label
//	权限：mechops:orders:list（F 要有 —— 否则关单弹窗读不到已有标注，只能盲填）
//	响应 200：标注行；**没有标注时返回 null**（不是 404）
//	错误：403 / 404 / 501
//
// 没有标注返回 200 + null 而不是 404：前者是"这个按钮该不该可点"的正常答案，
// 后者会让前端把"还没标"写成一条错误提示。
func (h *Handler) getAlertLabel(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	row, err := h.svc.Domain().GetAlertLabel(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if row == nil {
		// 顶层 null（writeJSON 对 nil body 会写空响应体，所以显式给一个 null
		// 字面量）：客户端一句 `if (res === null)` 就够了，不需要区分
		// "空 body" 与 "真的没有标注"。
		writeJSON(w, http.StatusOK, jsonNull)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

// jsonNull 是显式的 JSON null（writeJSON 对 nil 会写空响应体）。
var jsonNull = json.RawMessage("null")

// labelRate returns the annotation-rate report (FR-305 验收 3).
//
//	方法 / 路由：GET /v1/mechops/alerts/labels/rate?from=&to=&section_code=&scope_type=
//	权限：mechops:alerts:list（与 T-18 影子报表同口径：都是告警质量的聚合视图）
//	响应 200：报表结构（**不是** {items,total} 信封）
//	错误：400（窗口倒置 / 跨度 >366 天 / scope_type 非闭集）、501
//
// 窗口按**进程本地时区**解释（与 parseWindow、resolved_at 的写入基准一致）。
// 不在这里做 UTC 归一化：SQLite 把 datetime 存成带偏移的文本，UTC 参数与本
// 地时间戳在字符串比较下会整体错开一个时区（T-18 实测本地扫 3 行、UTC 扫 0 行）。
func (h *Handler) labelRate(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseLabelWindow(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	report, err := h.svc.Domain().LabelRateReport(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// exportLabels streams the evaluation dataset as CSV.
//
//	方法 / 路由：GET /v1/mechops/alerts/labels/export?from=&to=&section_code=&fa_id=&scope_type=
//	权限：mechops:alerts:list（T-20 红黑榜导出的直接先例）
//	响应 200：text/csv; charset=utf-8，UTF-8 BOM + CRLF，26 列
//	错误：400（窗口/闭集/**行数超 5 万**）、501
//
// 超上限**拒绝**而不是截断（与影子报表的 truncated 相反）：统计截断后比率有偏
// 但方向已知，数据集静默少 20% 会让 T-46 的指标不可复现且没人知道少了哪一段。
//
// ⚠️ 不要照抄 exportAudit 的 `q.Page.PageSize = 200`：那是审计导出的历史限制，
// 评测集要全量到 5 万。
func (h *Handler) exportLabels(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseLabelExportQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	rows, err := h.svc.LabelExportCSV(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 先渲染到内存再写响应：中途出错时至少不会吐出一份被截断的 CSV 加一个
	// 200 —— 那是最糟的形状（客户端会把它当成完整的评测集）。
	var buf bytes.Buffer
	if err := svc.CSV(&buf, svc.LabelExportHeader, rows); err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+labelExportFilename(q)+"\"")
	_, _ = w.Write(buf.Bytes())
	// 复用 mechops_alert_export 这个既有动作，用 payload 的 dataset 区分两份导出
	// （auditctx 的约定：子口味进 payload，不进动作名，否则筛选下拉会越来越长）。
	auditSuccess(r, auditmodel.ActionMechopsAlertExport, "", "", map[string]any{
		"dataset": svc.LabelDatasetVersion, "rows": len(rows),
	})
}

// labelExportFilename builds mechops-alert-labels-20261112-20261212.csv.
func labelExportFilename(q biz.LabelExportQuery) string {
	return "mechops-alert-labels-" + q.From.Format("20060102") + "-" + q.To.Format("20060102") + ".csv"
}

// parseLabelWindow 解析报表窗口：默认 30 天，上限 366 天。
//
// 三个校验必须有（400 早于任何查询）：
//   - to > from；
//   - 跨度 ≤ 366 天（与 T-53 的 1 年保留期对齐：超过就一定会扫到已被清理的行，
//     分子静默变小，比率看起来"变差"而原因不在流程上）；
//   - scope_type 闭集。
//
// ⚠️ 不做 UTC 归一化（刻意的）：RFC3339 带偏移的入参**原样保留**偏移，不传
// 时默认落在 time.Local。
func parseLabelWindow(r *http.Request) (biz.LabelRateQuery, error) {
	raw := r.URL.Query()
	to := time.Now()
	if v := strings.TrimSpace(raw.Get("to")); v != "" {
		parsed, err := svc.Time(v)
		if err != nil {
			return biz.LabelRateQuery{}, err
		}
		if parsed != nil {
			to = *parsed
		}
	}
	from := to.Add(-biz.LabelRateDefaultWindow)
	if v := strings.TrimSpace(raw.Get("from")); v != "" {
		parsed, err := svc.Time(v)
		if err != nil {
			return biz.LabelRateQuery{}, err
		}
		if parsed != nil {
			from = *parsed
		}
	}
	if !to.After(from) {
		return biz.LabelRateQuery{}, invalidErr("to must be after from")
	}
	if to.Sub(from) > biz.LabelRateMaxWindow {
		return biz.LabelRateQuery{}, invalidErr("window must not exceed 366 days")
	}
	scopeType := strings.ToLower(strings.TrimSpace(raw.Get("scope_type")))
	if scopeType != "" && !biz.IsValidLabelScopeType(scopeType) {
		return biz.LabelRateQuery{}, invalidErr("scope_type must be one of resource|fa|unknown")
	}
	return biz.LabelRateQuery{
		From:        from,
		To:          to,
		SectionCode: strings.TrimSpace(raw.Get("section_code")),
		ScopeType:   scopeType,
	}, nil
}

// parseLabelExportQuery 在 rate 的基础上多解析 fa_id（0 = 不限）。
//
// 两处窗口口径**故意不同**，都在这里、在 biz 层、在 store 层写明：
// 导出的自然维度是 labeled_at（"最近标了什么"），比率的切窗维度是 resolved_at
// （"最近关闭的那些标了没有"）。统一掉其中一个就会错。
func parseLabelExportQuery(r *http.Request) (biz.LabelExportQuery, error) {
	rate, err := parseLabelWindow(r)
	if err != nil {
		return biz.LabelExportQuery{}, err
	}
	faID := uint64(0)
	if v := strings.TrimSpace(r.URL.Query().Get("fa_id")); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return biz.LabelExportQuery{}, invalidErr("fa_id must be a non-negative integer")
		}
		faID = parsed
	}
	return biz.LabelExportQuery{
		From:        rate.From,
		To:          rate.To,
		SectionCode: rate.SectionCode,
		ScopeType:   rate.ScopeType,
		FaID:        faID,
		Limit:       biz.LabelExportMaxRows,
	}, nil
}
