package mechops

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func invalidErr(msg string) error { return fmt.Errorf("%w: %s", errs.ErrInvalid, msg) }

// orderNo pulls the order number out of an OrderDetail for the audit
// resource_name column. Nil-safe: a missing order leaves the column blank
// rather than panicking inside the response path.
func orderNo(d *biz.OrderDetail) string {
	if d == nil || d.Order == nil {
		return ""
	}
	return d.Order.OrderNo
}

// ---------------------------------------------------------------------------
// D. alerts
// ---------------------------------------------------------------------------

func (h *Handler) listAlertLevels(w http.ResponseWriter, r *http.Request) {
	items, total, err := h.svc.Domain().ListAlertLevels(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) listRuleTemplates(w http.ResponseWriter, r *http.Request) {
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListRuleTemplates(r.Context(), p,
		r.URL.Query().Get("resource_type"), r.URL.Query().Get("level_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createRuleTemplate(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in mechops.RuleTemplate
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SaveRuleTemplate(r.Context(), sc.UserID, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsRuleTemplateCreate, strconv.FormatUint(out.ID, 10), out.TemplateCode,
		map[string]any{"resource_type": out.ResourceType, "level_code": out.LevelCode})
	writeJSON(w, http.StatusOK, out)
}

// updateRuleTemplate applies a partial edit. The body binds to
// biz.RuleTemplatePatch rather than the model so that "field absent" and
// "field explicitly set to its zero value" stay distinguishable — see the
// pointer rationale on that type.
func (h *Handler) updateRuleTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.RuleTemplatePatch
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetRuleTemplate(ctx, id); gerr == nil && cur != nil {
		before = ruleTemplateAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateRuleTemplate(ctx, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsRuleTemplateUpdate, strconv.FormatUint(id, 10), out.TemplateCode,
		auditChange(before, ruleTemplateAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteRuleTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteRuleTemplate(r.Context(), id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsRuleTemplateDelete, strconv.FormatUint(id, 10), "", nil)
	writeOK(w)
}

// previewRuleTemplate compiles an unsaved edit and returns the full
// CompiledRule field set (preview ≡ instantiate).
func (h *Handler) previewRuleTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	base, err := h.svc.Domain().RuleTemplate(r.Context(), id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.RuleTemplate
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	merged := *base
	if in.ExprTemplate != "" {
		merged.ExprTemplate = in.ExprTemplate
	}
	if in.LevelCode != "" {
		merged.LevelCode = in.LevelCode
		merged.MappedSeverity = mechops.SeverityForLevel(in.LevelCode)
	}
	if in.EvalWindowSeconds != 0 {
		merged.EvalWindowSeconds = in.EvalWindowSeconds
	}
	if in.ForDurationSeconds != 0 {
		merged.ForDurationSeconds = in.ForDurationSeconds
	}
	if in.DebounceSeconds != 0 {
		merged.DebounceSeconds = in.DebounceSeconds
	}
	if in.NotifyChannelIDsJSON != "" {
		merged.NotifyChannelIDsJSON = in.NotifyChannelIDsJSON
	}
	if in.AnnotationsJSON != "" {
		merged.AnnotationsJSON = in.AnnotationsJSON
	}
	// Pass the raw body too: PreviewRuleTemplate validates any window the request
	// explicitly set (non-zero) even though eval/for never reach the output, while
	// leaving an untouched stored legacy value alone.
	compiled, err := h.svc.Domain().PreviewRuleTemplate(merged, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, biz.CompiledRuleJSON(compiled))
}

func (h *Handler) instantiateRuleTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().InstantiateRuleTemplate(r.Context(), id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsRuleTemplateInstantiate, strconv.FormatUint(out.RuleID, 10), out.RuleKey,
		map[string]any{"template_id": id, "created": out.Created})
	writeJSON(w, http.StatusOK, map[string]any{
		"rule_id": out.RuleID, "rule_key": out.RuleKey, "created": out.Created, "compiled": out.Compiled,
	})
}

// parentIDParam 解析可选的 `parent_id` 过滤（T-18 正式版的症状下钻）。
//
// 语义（三条都要成立，否则前端会拿到一个"看起来能用但结果不对"的过滤器）：
//   - 不传 / 空串 → 0（不过滤，列表默认行集合与改动前完全一致）；
//   - `0` → 也是不过滤（0 不是合法的 incident id，"等于 0 的行"不存在）；
//   - 非数字 → 400 mechops.invalid_argument（**早于任何查询**，否则一个拼错的
//     参数会静默变成"不过滤"，运维以为自己在看一个症状的证据，其实在看全部告警）。
func parentIDParam(raw string) (uint64, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0, nil
	}
	id, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, invalidErr("parent_id must be a non-negative integer")
	}
	return id, nil
}

func (h *Handler) listAlerts(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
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
	parentID, err := parentIDParam(q.Get("parent_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// T-31：按资源过滤（"这台设备上现在响的是哪几条"）。缺省不加谓词，
	// 列表默认行集合与改动前完全一致。
	resourceID, err := optionalUint(q.Get("resource_id"), "resource_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListAlerts(r.Context(), sc, biz.IncidentQuery{
		Page:      svc.Page(q.Get("page"), q.Get("page_size")),
		LevelCode: q.Get("level_code"), Status: q.Get("status"),
		SectionCode: q.Get("section_code"), ResourceType: q.Get("resource_type"),
		From: from, To: to, ParentID: parentID, ResourceID: resourceID,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) getAlert(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetAlert(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) ackAlert(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	_ = decode(r, &in)
	out, err := h.svc.Domain().AckAlert(r.Context(), sc, id, in.Note)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAlertAck, strconv.FormatUint(id, 10), out.Title,
		map[string]any{"note": in.Note})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) silenceAlert(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Until  time.Time `json:"until"`
		Reason string    `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SilenceAlert(r.Context(), sc, id, in.Until, in.Reason)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAlertSilence, strconv.FormatUint(id, 10), out.Name,
		map[string]any{"until": in.Until, "reason": in.Reason})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) escalateAlert(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		LevelCode string `json:"level_code"`
		Reason    string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().EscalateAlert(r.Context(), sc, id, in.LevelCode, in.Reason)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAlertEscalate, strconv.FormatUint(id, 10), out.Title,
		map[string]any{"level_code": in.LevelCode, "reason": in.Reason})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) resolveAlert(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ResolveAlert(r.Context(), sc, id, in.Reason)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAlertResolve, strconv.FormatUint(id, 10), out.Title,
		map[string]any{"reason": in.Reason})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listAlertEvents(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	incidentID, err := svc.UintPtr(q.Get("incident_id"))
	if err != nil || incidentID == nil {
		writeErr(w, r, invalidErr("incident_id is required"))
		return
	}
	items, total, err := h.svc.Domain().ListAlertEvents(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")), *incidentID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) listDeliveries(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	incidentID, _ := svc.UintPtr(q.Get("incident_id"))
	var id uint64
	if incidentID != nil {
		id = *incidentID
	}
	items, total, err := h.svc.Domain().ListDeliveries(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")), id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// ---------------------------------------------------------------------------
// E. diagnosis & work orders
// ---------------------------------------------------------------------------

func (h *Handler) diagnosisTopology(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	resourceID, err := svc.UintPtr(r.URL.Query().Get("resource_id"))
	if err != nil || resourceID == nil {
		writeErr(w, r, invalidErr("resource_id is required"))
		return
	}
	depth := svc.AtoiDefault(r.URL.Query().Get("depth"), 0)
	out, err := h.svc.Domain().DiagnosisTopology(r.Context(), sc, *resourceID, depth)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// diagnosisImpact 是 GET /v1/mechops/diagnosis/impact。
//
// T-31 起响应多了五个键（total / truncated / affected_fa_ids /
// active_incidents / active_truncated），既有四个键的语义与顺序一字未改。
//
// **给前端的消费规则（T-40/T-31 共同约定，别在页面里重新发挥）**：
//
//	total == null   → 只能显示"至少 N 台（已截断）"，N = len(affected_resources)。
//	                  **不得**回退成 len(affected_resources) 当总数展示 —— 那正是
//	                  这次修掉的静默低报（250 台只报 200 台）。
//	truncated=true  → summary / affected_fa_ids / active_incidents **全部是下界**
//	                  （都由那 200 行派生），不得当成精确值参与统计。
//	total != null   → 它才是总数；它可能比 len(affected_resources) 大（锚点被
//	                  排除）也只在"无拓扑过滤"时发生，那个差值是 1 台锚点。
func (h *Handler) diagnosisImpact(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	resourceID, err := svc.UintPtr(q.Get("resource_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	faID, err := optionalUint(q.Get("fa_id"), "fa_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// P2-10 / FR-402: an anchor is mandatory. A bare /diagnosis/impact used to
	// return the whole ledger as the "impact surface"; now it is a 400.
	if resourceID == nil && faID == 0 && strings.TrimSpace(q.Get("section_code")) == "" && strings.TrimSpace(q.Get("stake_number")) == "" {
		writeErr(w, r, invalidErr("one of resource_id, fa_id, section_code or stake_number is required"))
		return
	}
	out, err := h.svc.Domain().DiagnosisImpact(r.Context(), sc,
		q.Get("section_code"), q.Get("stake_number"), resourceID, faID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) investigation(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "incidentId")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().Investigation(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// rootCauses 是 GET /v1/mechops/diagnosis/root-causes（T-31 根因候选 Top-5）。
//
// 参数：
//
//	incident_id  必填。定位不到设备 → 403（与 investigation 同一口径）
//	limit        1..5，默认 5。**>5 直接 400**，不静默截到 5
//	depth        1..5，0/越界 → 配置值 ImpactMaxDepth
//
// 响应是七段结构（candidates / factors / evidence / score / max_score /
// retrieval_mode / degraded），`score` 与 `max_score` **同时**出现：百分比 =
// score / max_score，后端不给百分比，也不保证 max_score 永远是 100。
//
// 为什么是 GET + incident_id，不是 POST + resource_id：根因候选必须锚在一个
// **发生过的故障**上（要有 rule / fault_family / level_code 才能匹配"同码"）。
// 只给 resource_id 时"这次是什么故障"没有答案，评分会全部退化成拓扑先验。
func (h *Handler) rootCauses(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	incidentID, err := svc.UintPtr(q.Get("incident_id"))
	if err != nil || incidentID == nil || *incidentID == 0 {
		writeErr(w, r, invalidErr("incident_id is required"))
		return
	}
	limit := svc.AtoiDefault(q.Get("limit"), biz.RootCauseMaxN)
	depth := svc.AtoiDefault(q.Get("depth"), 0)
	out, err := h.svc.Domain().RootCauses(r.Context(), sc, *incidentID, limit, depth)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// listOrders 是 GET /v1/mechops/orders。
//
// T-29 加了三个可选过滤键（全部下推到 SQL，不是取回来再过滤 —— 先查后过滤在
// 分页下会少页）：
//
//	fa_id         "这张功能体有哪些单"
//	fault_family  与 fa_id 一起构成判重键的读面
//	incident_id   症状转单的反查：incident_id **就是症状行 id**
//	              （`GET /orders?incident_id=<symptomID>`，走 idx_order_incident）
//
// T-33 加了第四个：`review_state`（not_closed / pending / overdue / done）。
// 它是**唯一**的新过滤维度，取值范围是闭集，非法值 400 —— handler 只透传，
// 闭集校验在 biz.ListOrders（与 level_code 的既有分层一致）。
func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	faID, err := optionalUint(q.Get("fa_id"), "fa_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	incidentID, err := optionalUint(q.Get("incident_id"), "incident_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	resourceID, err := optionalUint(q.Get("resource_id"), "resource_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListOrders(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")),
		biz.OrderListFilter{
			Status:      q.Get("status"),
			LevelCode:   q.Get("level_code"),
			SectionCode: q.Get("section_code"),
			FaID:        faID,
			FaultFamily: strings.TrimSpace(q.Get("fault_family")),
			IncidentID:  incidentID,
			ReviewState: strings.TrimSpace(q.Get("review_state")),
			ResourceID:  resourceID,
		})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// orderReviewRate is GET /v1/mechops/orders/review-rate (P2-7 / FR-405).
//
// It reuses the same filters and domain/field scope as GET /orders and returns
// total / reviewed / overdue-unreviewed counts plus the review rate.
func (h *Handler) orderReviewRate(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	faID, err := optionalUint(q.Get("fa_id"), "fa_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	incidentID, err := optionalUint(q.Get("incident_id"), "incident_id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().OrderReviewRate(r.Context(), sc, biz.OrderListFilter{
		Status:      q.Get("status"),
		LevelCode:   q.Get("level_code"),
		SectionCode: q.Get("section_code"),
		FaID:        faID,
		FaultFamily: strings.TrimSpace(q.Get("fault_family")),
		IncidentID:  incidentID,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// optionalUint 解析可选的整型查询参数。
//
// 空串 → 0（不过滤）；非数字 → 400（**早于任何查询**）。静默当成"不过滤"会让
// 一个拼错的参数变成"给你看全部单"，而调用方以为自己在看一张 FA 的单。
func optionalUint(raw, name string) (uint64, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0, nil
	}
	id, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, invalidErr(name + " must be a non-negative integer")
	}
	return id, nil
}

// orderCreateBody 是 POST /v1/mechops/orders 的请求体。
//
// 用匿名嵌入而不是复制一遍 WorkOrder 的 20 个字段：DTO 与模型同形是本域的
// 既有约定（handler 直接把 body 绑到 mechops.WorkOrder），T-29 只多两个字段。
//
// force / dedupe_bypass_reason 是**两个不同的字段**，不是"force 带个理由字符串"：
// force 决定要不要放宽判重，reason 是审计留痕。合成一个会让"想留理由但不想
// 绕过"的表达变得不可能（而那正是最该被记录的情形）。
type orderCreateBody struct {
	mechops.WorkOrder
	Force              bool   `json:"force"`
	DedupeBypassReason string `json:"dedupe_bypass_reason"`
	// client_op_id 在 WorkOrder 里已有（T-27 的列与唯一索引），这里不重复声明。
}

// createOrder 是 POST /v1/mechops/orders（告警转工单）。
//
// 409 现在有**两种**可能：
//   - `mechops.order_duplicate`（同 FA 同族已有在途单，可以 force + 理由重建）
//     响应带 details.existing_order（id / order_no / status / level_code /
//     title / created_at / assignee{id,team}；**无 name**，见 OrderAssignerView）；
//   - `mechops.conflict`（非法流转 / 其它业务冲突），保持原样。
//
// 前端**不要按 409 状态码统一处理**（T-40）。
func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var body orderCreateBody
	if err := decode(r, &body); err != nil {
		writeErr(w, r, err)
		return
	}
	bypass := biz.DedupeBypass{Force: body.Force, Reason: body.DedupeBypassReason}
	out, err := h.svc.Domain().CreateOrder(r.Context(), sc, &body.WorkOrder, bypass)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderCreate, strconv.FormatUint(out.ID, 10), out.OrderNo,
		map[string]any{
			"incident_id": body.IncidentID, "level_code": out.LevelCode,
			"fa_id": out.FaID, "fault_family": out.FaultFamily,
			"force": body.Force, "dedupe_bypass_reason": body.DedupeBypassReason,
		})
	writeJSON(w, http.StatusOK, out)
}

// createSymptomOrder 是 POST /v1/mechops/symptoms/{id}/orders（T-29 症状转单）。
//
// 权限 mechops:orders:write（见 routes.go 的注释：F 有 orders:write 而没有
// alerts:write，用后者会让最该派单的症状只有调度能转）。
//
// 请求体（全部可选）：
//
//	{"level_code":"P2", "note":"换班交接", "force":false, "dedupe_bypass_reason":""}
//
// 响应 200 + 工单（与 POST /orders 同形）；前端随后刷新
// `GET /orders?incident_id=<symptomID>` 看这条症状转过几张单。
//
// 三个 409 的语义必须分清：
//   - `mechops.order_duplicate` → 这条症状的同族已有在途单（可 force 重建）；
//   - `mechops.conflict` → 症状已 resolved（等它 reopen）或没有 FA / 族 / 锚点；
//   - `mechops.not_found` → id 不是一条症状行。
func (h *Handler) createSymptomOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.SymptomOrderInput
	// body 可以完全为空（全部字段可选）：EOF 不算错误，与 h5Report 同做法。
	_ = decode(r, &in)
	out, err := h.svc.Domain().CreateOrderFromSymptom(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderCreate, strconv.FormatUint(out.ID, 10), out.OrderNo,
		map[string]any{
			"symptom_id": id, "fa_id": out.FaID, "fault_family": out.FaultFamily,
			"level_code": out.LevelCode, "source": "symptom",
			"force": in.Force, "dedupe_bypass_reason": in.BypassReason,
		})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) getOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetOrder(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// updateOrderCost 是 PATCH /v1/mechops/orders/{id}/cost（T-30 成本补录）。
//
// 请求体是**三个可选的列**，缺键 = 不动那一列：
//
//	{"labor_minutes":90, "parts_cost_cent":12000, "contractor_cost_cent":0}
//
// 三种拒绝，前端要能分开处理（不要按状态码统一提示）：
//
//	400 `mechops.invalid_argument`   —— 一个成本列都没带，或数值越界
//	409 `mechops.cost_rate_missing`  —— 首次写成本但费率未配置/配错了。
//	     `details` 带 {category, key, endpoint, reason, value?}，"去哪儿配"不用
//	     去翻代码；reason 区分"未配置"（去新增）与"配错了"（去改）。
//	501 `mechops.not_wired`          —— settings 端口没装配（装配缺陷）
//
// **不加"仅 closed 单"限制**：补录本来就发生在关单之后（"待补录"就是这个
// 意思），禁止补录等于让 parts_cost_cent 永远是 NULL。
func (h *Handler) updateOrderCost(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.CostPatch
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateOrderCost(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 留痕有两条：biz 追加的 note 事件（永久、在事件链里）与这条审计行
	// （跨模块可查）。成本是钱，两条都要。
	auditSuccess(r, auditmodel.ActionMechopsOrderTransition, strconv.FormatUint(id, 10), orderNo(out),
		map[string]any{"cost_patch": in.ChangedColumns()})
	writeJSON(w, http.StatusOK, out)
}

// orderCostSummary 是 GET /v1/mechops/orders/cost-summary（T-30 单均成本）。
//
// 窗口按 `closed_at` 半开 [from, to)，两端都可选：都不给 → 近 30 天；
// 只给 from → 到当前时刻。上限 366 天（一年以上的"单均成本"把价格口径变迁、
// 费率调整揉成一个数，没有解释力）。
//
// 响应里两个平均值**各有名字**，客户端不要混用：
//
//	avg_cost_cent             分母 = 四列可算的单（主口径，可信）
//	avg_cost_lower_bound_cent 分母 = 窗口内全部 closed 单（未知按 0，下界）
//
// 分母为 0 时两者都是 `null` 而不是 0：0 会被读成"每单不花钱"。
// `orders_cost_pending > 0` 时前端应显示"有 N 张单成本待补录"（T-40）。
func (h *Handler) orderCostSummary(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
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
	out, err := h.svc.Domain().CostSummary(r.Context(), sc, biz.CostSummaryInput{From: from, To: to})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// getOrderCost 是 GET /v1/mechops/orders/{id}/cost（T-32 补齐的读面）。
//
// **薄端点**：返回的对象与 `GET /orders/{id}` 响应里 `cost` 段**逐字段相同**
// （同一个 biz 用例、同一份派生），不新增任何计算逻辑。存在的理由是任务书 §7.2
// 列了这一条，而 T-30 只实现了 `PATCH` 与 `GET /orders/cost-summary`。
//
// 为什么不给独立的分页/窗口参数：成本的四列输入与两列费率快照都在工单行上，
// 这张单的成本就是那一个数 —— 加窗口只会让人以为它和 cost-summary 是同一件事。
func (h *Handler) getOrderCost(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetOrderCost(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// assignCandidates 是 GET /v1/mechops/orders/{id}/assign-candidates（T-32）。
//
// 参数：
//
//	limit  1..20，默认 5。**>20 直接 400**，不静默截到 20
//	       （静默截断会让"我要 50 个"变成一个看起来正常的 5）。
//
// 响应七段：items / total（**截断前**的候选数）/ reason / directory_available /
// excluded_inactive / target。
//
// 三条给前端的消费规则（不要按状态码统一处理，这里根本没有错误状态）：
//
//	items 为空 + reason  → 200 的正常状态，不是 404/409：
//	                       no_technicians（本路段没人，去登记）
//	                       no_on_duty     （有人但当班 0，去点上班或改派）
//	                       no_active_account（当班的人账号都停了，去 IAM 处理）
//	directory_available=false → 本次**没有**做停用账号过滤（依据缺失）；
//	                       要提示"名单可能包含已停用账号"，不要当成"全员已停用"。
//	skills_unregistered / skills_invalid 逐行 → 技能分是中性 50，排序由位置+负荷
//	                       决定；面板必须把这件事说出来，否则读者以为那是技能排序。
func (h *Handler) assignCandidates(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	limit := biz.DispatchDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, perr := strconv.Atoi(raw)
		if perr != nil || v < 1 {
			writeErr(w, r, invalidErr("limit must be an integer between 1 and 20"))
			return
		}
		if v > biz.DispatchMaxLimit {
			// 明确拒绝而不是悄悄截断：截断会让调用方以为看全了。
			writeErr(w, r, invalidErr("limit must be at most 20"))
			return
		}
		limit = v
	}
	out, err := h.svc.Domain().DispatchCandidates(r.Context(), sc, id, limit)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// assignOrder 是 POST /v1/mechops/orders/{id}/assign（T-32 代派）。
//
// 请求体：
//
//	{"user_id": 1007, "note": "张工在 3 号隧道附近"}
//
// **注意请求里带的是平台用户 ID（= technician.user_id），不是技术员表的自增
// 主键**：工单的 assignee_id 与 F 的行级隔离都靠这个域，客户端不该知道内部 id。
//
// 四种拒绝，前端要能分开处理：
//
//	403 `mechops.forbidden`                     F 派给别人（只能自领）
//	    —— 同一个 403 还覆盖"F 碰别人名下的单"（T51-20 的行级守卫）。两者靠
//	    audit_logs.deny_code 区分：前者是兜底码（收单人越权），后者是
//	    out_of_assignee（对象越界）。响应体一字节不差，前端仍只需处理 403。
//	404 `mechops.technician_not_found`          该 user_id 没有技术员档案
//	409 `mechops.dispatch_cross_section`        技术员不在本路段，details 带两侧
//	409 `mechops.dispatch_not_allowed`          状态不是 pending / assigned
//	    （processing 及之后：人已经在干了，改派等于抢活）
//
// 首派与改派的事件都是 `assigned`（既有 11 类之一，不扩闭集）：
// 首派 from=pending，改派 from==to==assigned（与 note / action / part_issued 同形）。
func (h *Handler) assignOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		UserID uint64 `json:"user_id"`
		Note   string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	if in.UserID == 0 {
		writeErr(w, r, invalidErr("user_id is required"))
		return
	}
	out, err := h.svc.Domain().AssignOrder(r.Context(), sc, id, in.UserID, in.Note)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 留痕两条：工单事件（永久、在事件链里，带 mode/previous_assignee_id）与
	// 这条审计行（跨模块可查）。派单是"谁把活交给了谁"，两条都要。
	assignee := uint64(0)
	if out != nil && out.Order != nil && out.Order.AssigneeID != nil {
		assignee = *out.Order.AssigneeID
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderTransition, strconv.FormatUint(id, 10), orderNo(out),
		map[string]any{"assign_user_id": in.UserID, "assignee_id": assignee, "note": in.Note})
	writeJSON(w, http.StatusOK, out)
}

// transitionOrder 是 POST /v1/mechops/orders/{id}/events。
//
// ⚠️ **T-30 起合法边集变宽了**（对 HLD 7.4 的登记偏离）：`pending→escalated`
// 与 `assigned→escalated` 两条边被加入 `orderTransitions`，所以**手工流转也
// 能走这两条** —— 调度现在可以把一张还没人接的单直接升级。
//
// 这是刻意的，副作用要一起量出来：
//   - "人升的"与"系统升的"靠事件的 `source` 区分（`api` / `system`），不靠
//     事件类型（都是 `WOEventEscalated`），所以详情页能一眼看出是不是谁按的；
//   - 手工升级**不写** `sla_escalated_at`（那是自动升级的幂等主闸）。人工把单
//     升级之后再被超时扫描扫到，仍会自动升级一次并留下时间戳 —— 语义上是
//     "人工注意到 → 系统确认已超时"，两条事件都在，不矛盾。
//
// T-29 起 body 多收一个可选字段 `resolution`（处置措施）。它是关单第一道门禁
// 的**补偿动作**：`resolution` 列此前没有任何写入路径（只有 store.UpdateOrder
// 的白名单里提到它，处理层从未赋值），只加门禁而不给写入口等于让所有工单都
// 关不掉 —— 没有补偿动作的门禁不是质量约束，是停机开关。
//
//	{"to_status":"closed","resolution":"已更换电源模块","note":"关单"}
//
// 处置措施写进**本次流转的同一次 UPDATE**（一个事务、一条事件），所以：
//   - 事件链仍是 created→assigned→acknowledged→resolved→closed（SRS 8.1 #25）；
//   - 门禁拒绝时处置措施也不会落库 —— 客户端把表单里的值再发一次即可。
func (h *Handler) transitionOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		EventType string `json:"event_type"`
		ToStatus  string `json:"to_status"`
		Note      string `json:"note"`
		// Resolution 可选：非空时随本次流转一起写入（关单门禁的补偿动作）。
		Resolution string `json:"resolution"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().TransitionOrder(r.Context(), sc, id, in.ToStatus, in.Note, in.Resolution)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderTransition, strconv.FormatUint(id, 10), orderNo(out),
		map[string]any{
			"to_status": in.ToStatus, "note": in.Note,
			"resolution_written": strings.TrimSpace(in.Resolution) != "",
		})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) reviewOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.ReviewInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SubmitReview(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderReview, strconv.FormatUint(id, 10), "",
		map[string]any{"review_json_bytes": len(out.ReviewJSON)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "review_json": out.ReviewJSON})
}

// PRD-001 §2.3.2（裁决③）：`orderAction`（POST /orders/{id}/actions，FR-404）
// 已删除。审计常量 `auditmodel.ActionMechopsOrderAction` **保留**：历史
// audit_logs 行里已有 `mechops_order_action` 这个 action 字符串，删常量会让
// 审计查询的取值集合对不上。

// ---------------------------------------------------------------------------
// F. audit
// ---------------------------------------------------------------------------

func (h *Handler) auditQuery(r *http.Request) (biz.AuditQuery, error) {
	q := r.URL.Query()
	from, err := svc.Time(q.Get("from"))
	if err != nil {
		return biz.AuditQuery{}, err
	}
	to, err := svc.Time(q.Get("to"))
	if err != nil {
		return biz.AuditQuery{}, err
	}
	actor, err := svc.UintPtr(q.Get("actor_id"))
	if err != nil {
		return biz.AuditQuery{}, err
	}
	return biz.AuditQuery{
		Page:    svc.Page(q.Get("page"), q.Get("page_size")),
		ActorID: actor, Obj: q.Get("obj"), From: from, To: to,
	}, nil
}

func (h *Handler) listAudit(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := h.auditQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().AuditList(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// auditExportConfirmHeader / auditExportConfirmQuery 是"二次授权"的两个载体。
//
// FR-903 的验收列写着「导出需二次授权」。权限键（`mechops:audit:export`）不是
// 二次授权 —— 它是**能不能点这个按钮**，而二次授权回答的是"这一次、为什么"。
// 审计导出是把一个时间段里"谁改了什么"整批拿走（人员动向 + 设备台账 + 中心分布
// 全在里面），一个被借用的 A/S 账号点一下就能把整月痕迹拷走，这是最需要留下
// "为什么要"的一步。
//
// 取两个载体而不是一个：
//   - 头 `X-Confirm-Reason`：浏览器下载（<a href>/window.open）带不了自定义头，
//     所以它是给脚本/运维客户端用的；header 不进 URL，不会留在访问日志与历史记录里。
//   - 查询参数 `confirm_reason`：前端下载链接只能用它（没有 dialog 时也能拼出来）。
//
// 两个都空 → 400（不是 403）：请求本身缺了必填的确认理由，而不是"你没权限"——
// 报 403 会让人去求管理员开权限，而真正缺的是"写一句为什么"。
const (
	auditExportConfirmHeader = "X-Confirm-Reason"
	auditExportConfirmQuery  = "confirm_reason"
	// auditExportConfirmMinRunes 是最短理由（按 rune 数，中文一字算一）。
	// 4 是"季度审计"的长度：再短的"ok"/"1" 只是走过场，留不下能读的痕迹。
	auditExportConfirmMinRunes = 4
)

// auditExportConfirmReason 取二次授权的确认理由（头优先，其次查询参数）。
func auditExportConfirmReason(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get(auditExportConfirmHeader)); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get(auditExportConfirmQuery))
}

func (h *Handler) exportAudit(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := h.auditQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 二次授权（FR-903 / DT-C-08）：先要"为什么导"，再谈导什么。
	reason := auditExportConfirmReason(r)
	if utf8.RuneCountInString(reason) < auditExportConfirmMinRunes {
		err := invalidErr(fmt.Sprintf(
			"审计导出需要二次授权：请用请求头 %s 或查询参数 %s 写一句导出理由（≥%d 字，例如「2026Q4 内审取证」）",
			auditExportConfirmHeader, auditExportConfirmQuery, auditExportConfirmMinRunes))
		// 被拒的尝试也留痕：与「越权也留痕」同一条纪律 —— 谁在什么时候试图导出、
		// 缺的是什么，事后要能回答。
		auditFailure(r, auditmodel.ActionMechopsAuditExport, "", err, map[string]any{
			"rows": 0, "obj": r.URL.Query().Get("obj"), "actor_id": r.URL.Query().Get("actor_id"),
			"reconfirm": "missing",
		})
		writeErr(w, r, err)
		return
	}
	q.Page.PageSize = 200
	rows, total, err := h.svc.AuditExportCSV(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 单页最多 200 行，必须显式告知是否截断，避免把"第一页"当成"全部"（DT-C2-09）。
	truncated := total > int64(len(rows))
	w.Header().Set("X-Total-Count", strconv.FormatInt(total, 10))
	w.Header().Set("X-Exported-Rows", strconv.Itoa(len(rows)))
	w.Header().Set("X-Truncated", strconv.FormatBool(truncated))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mechops-audit.csv"`)
	_ = svc.CSV(w, svc.AuditExportHeader, rows)
	// reason 必须进审计 payload：导出本身已经留痕，但"为什么要这批数据"是二次授权
	// 唯一的产物，不记它等于这一步什么都没有留下。
	auditSuccess(r, auditmodel.ActionMechopsAuditExport, "", "", map[string]any{
		"rows": len(rows), "total": total, "truncated": truncated,
		"obj": r.URL.Query().Get("obj"), "actor_id": r.URL.Query().Get("actor_id"),
		"reason": reason,
	})
}

func (h *Handler) auditByResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "resourceId")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().AuditByResource(r.Context(), sc, id,
		r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// G. permissions
// ---------------------------------------------------------------------------

func (h *Handler) permissionsMe(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().PermissionsMe(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) permissionsDomains(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	doms, err := h.svc.Domain().Domains(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": doms, "total": len(doms)})
}

func (h *Handler) permissionsCheck(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in struct {
		Dom        string  `json:"dom"`
		Obj        string  `json:"obj"`
		Act        string  `json:"act"`
		ResourceID *uint64 `json:"resource_id"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CheckPermission(r.Context(), sc, in.Dom, in.Obj, in.Act, in.ResourceID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// I. extension points
// ---------------------------------------------------------------------------

func (h *Handler) extensionPoints(w http.ResponseWriter, r *http.Request) {
	items := []map[string]string{
		{"key": "EP-1", "name": "新增设备类型", "description": "插入 mechops_resource_types + 指标 + 规则 + 视图 + 采集模板，零改 Go 代码"},
		{"key": "EP-2", "name": "新增协议适配器", "description": "实现 Edge Adapter 并在 Registry 注册一行"},
		{"key": "EP-3", "name": "新增点位层级", "description": "沿 mechops_sites.parent_id 增加层级，不改表结构"},
		{"key": "EP-4", "name": "新增视图模板", "description": "mechops_view_templates 配置驱动，变更即时生效"},
		{"key": "EP-5", "name": "新增规则模板", "description": "mechops_rule_templates 编译为 alert_rules 镜像行，由本域评测器求值"},
		{"key": "EP-6", "name": "处置动作扩展", "description": "外部 skill.json 包，复用 ONGRID_SKILLS_EXTERNAL_DIRS"},
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

// PRD-001 §2.3.2（裁决③）：`extensionSkills`（GET /extension-points/skills，
// FR-404 的技能清单）已删除。`extensionPoints`（FR-906，非二期）保留。

// ---------------------------------------------------------------------------
// 规则生命周期（FR-403 治理 / T-19）
//
// POST /rule-templates/{code}/stage
//   body: {"action":"promote|demote|retire|evaluate","reason":"..."}
//
// 四种动作走同一个端点：它们都是"把这个阶段从哪儿挪到哪儿"，分成四个 URL 只会
// 让权限与审计分散。每次成功都写一行审计（action 复用 rules:update 的
// mechops.rule_template.update，payload 带 from/to/reason）。
// ---------------------------------------------------------------------------

func (h *Handler) ruleStage(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	var in struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	now := time.Now()
	dom := h.svc.Domain()
	var (
		out *biz.RuleStageTransition
		err error
	)
	switch in.Action {
	case "promote":
		out, err = dom.PromoteToShadow(r.Context(), code, in.Reason, now)
	case "demote":
		out, err = dom.DemoteToShadow(r.Context(), code, in.Reason, now)
	case "retire":
		out, err = dom.RetireRule(r.Context(), code, in.Reason, now)
	case "evaluate":
		out, err = dom.EvaluateRuleStage(r.Context(), code, now)
	default:
		writeErr(w, r, invalidErr("action must be one of promote / demote / retire / evaluate"))
		return
	}
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsRuleTemplateUpdate, code, "",
		map[string]any{"stage_from": out.From, "stage_to": out.To, "reason": out.Reason, "manual": out.Manual})
	writeJSON(w, http.StatusOK, out)
}
