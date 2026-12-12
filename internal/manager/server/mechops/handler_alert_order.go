package mechops

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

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
	items, total, err := h.svc.Domain().ListAlerts(r.Context(), sc, biz.IncidentQuery{
		Page:      svc.Page(q.Get("page"), q.Get("page_size")),
		LevelCode: q.Get("level_code"), Status: q.Get("status"),
		SectionCode: q.Get("section_code"), ResourceType: q.Get("resource_type"),
		From: from, To: to, ParentID: parentID,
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
	q := r.URL.Query()
	incidentID, err := svc.UintPtr(q.Get("incident_id"))
	if err != nil || incidentID == nil {
		writeErr(w, r, invalidErr("incident_id is required"))
		return
	}
	items, total, err := h.svc.Domain().ListAlertEvents(r.Context(),
		svc.Page(q.Get("page"), q.Get("page_size")), *incidentID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) listDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	incidentID, _ := svc.UintPtr(q.Get("incident_id"))
	var id uint64
	if incidentID != nil {
		id = *incidentID
	}
	items, total, err := h.svc.Domain().ListDeliveries(r.Context(),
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

func (h *Handler) diagnosisImpact(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	resourceID, err := svc.UintPtr(r.URL.Query().Get("resource_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().DiagnosisImpact(r.Context(), sc,
		r.URL.Query().Get("section_code"), r.URL.Query().Get("stake_number"), resourceID)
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

func (h *Handler) listOrders(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListOrders(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")),
		q.Get("status"), q.Get("level_code"), q.Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createOrder(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in mechops.WorkOrder
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateOrder(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderCreate, strconv.FormatUint(out.ID, 10), out.OrderNo,
		map[string]any{"incident_id": in.IncidentID, "level_code": in.LevelCode})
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
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().TransitionOrder(r.Context(), sc, id, in.ToStatus, in.Note)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderTransition, strconv.FormatUint(id, 10), orderNo(out),
		map[string]any{"to_status": in.ToStatus, "note": in.Note})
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

func (h *Handler) orderAction(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		SkillKey string         `json:"skill_key"`
		Params   map[string]any `json:"params"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().RunOrderAction(r.Context(), sc, id, in.SkillKey, in.Params)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderAction, strconv.FormatUint(id, 10), in.SkillKey,
		map[string]any{"skill_key": in.SkillKey})
	writeJSON(w, http.StatusOK, map[string]any{"result": out})
}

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

func (h *Handler) exportAudit(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := h.auditQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q.Page.PageSize = 200
	rows, err := h.svc.AuditExportCSV(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mechops-audit.csv"`)
	_ = svc.CSV(w, svc.AuditExportHeader, rows)
	auditSuccess(r, auditmodel.ActionMechopsAuditExport, "", "", map[string]any{
		"rows": len(rows), "obj": r.URL.Query().Get("obj"), "actor_id": r.URL.Query().Get("actor_id"),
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

func (h *Handler) extensionSkills(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.Domain().ListSkills(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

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
