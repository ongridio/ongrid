package mechops

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// decode binds a JSON body, wrapping malformed input as 400.
func decode(r *http.Request, dst any) error {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		return errors.Join(errs.ErrInvalid, err)
	}
	return nil
}

func pathID(r *http.Request, name string) (uint64, error) {
	raw := chi.URLParam(r, name)
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errors.Join(errs.ErrInvalid, errors.New("invalid "+name))
	}
	return id, nil
}

// ---------------------------------------------------------------------------
// A. catalog & ledger
// ---------------------------------------------------------------------------

func (h *Handler) listResourceTypes(w http.ResponseWriter, r *http.Request) {
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListResourceTypes(r.Context(), p,
		r.URL.Query().Get("category"), svc.Bool(r.URL.Query().Get("enabled")))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createResourceType(w http.ResponseWriter, r *http.Request) {
	var in mechops.ResourceType
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateResourceType(r.Context(), &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceTypeCreate, out.Name, out.DisplayNameZh,
		map[string]any{"category": out.Category})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) getResourceType(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Domain().GetResourceType(r.Context(), chi.URLParam(r, "name"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateResourceType(w http.ResponseWriter, r *http.Request) {
	var in biz.UpdateResourceTypeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	name := chi.URLParam(r, "name")
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetResourceType(ctx, name); gerr == nil && cur != nil {
		before = resourceTypeAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateResourceType(ctx, name, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceTypeUpdate, out.Name, out.DisplayNameZh,
		auditChange(before, resourceTypeAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) validateResourceType(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TypeName string `json:"type_name"`
		Name     string `json:"name"`
		Sample   string `json:"sample"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	name := in.TypeName
	if name == "" {
		name = in.Name
	}
	valid, problems, err := h.svc.Domain().ValidateTypeSpec(r.Context(), name, in.Sample)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"valid": valid, "errors": problems})
}

func (h *Handler) listMetricDefs(w http.ResponseWriter, r *http.Request) {
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListMetricDefs(r.Context(), p, r.URL.Query().Get("resource_type"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createMetricDef(w http.ResponseWriter, r *http.Request) {
	var in mechops.MetricDef
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateMetricDef(r.Context(), &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsMetricDefCreate, out.MetricName, out.ResourceType,
		map[string]any{"value_type": out.ValueType, "enabled": out.Enabled})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listSites(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	parentID, err := svc.UintPtr(r.URL.Query().Get("parent_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListSites(r.Context(), sc, p,
		r.URL.Query().Get("site_type"), r.URL.Query().Get("section_code"), parentID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) siteTree(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	rootID, err := svc.UintPtr(r.URL.Query().Get("root_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// include_counts accepts both the literal this handler shipped with ("1")
	// and the SRS 8.1 #5 spelling ("true"), per svc.Bool.
	include := false
	if flag := svc.Bool(r.URL.Query().Get("include_counts")); flag != nil {
		include = *flag
	}
	nodes, err := h.svc.Domain().SiteTree(r.Context(), sc, rootID, include)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": nodes})
}

func (h *Handler) createSite(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in mechops.Site
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateSite(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSiteCreate, strconv.FormatUint(out.ID, 10), out.NameZh,
		map[string]any{"site_code": out.SiteCode, "site_type": out.SiteType})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateSite(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.Site
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetSite(ctx, sc, id); gerr == nil && cur != nil {
		before = siteAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateSite(ctx, sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSiteUpdate, strconv.FormatUint(id, 10), out.NameZh,
		auditChange(before, siteAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteSite(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteSite(r.Context(), sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsSiteDelete, strconv.FormatUint(id, 10), "", nil)
	writeOK(w)
}

func (h *Handler) listResources(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	out, total, err := h.svc.Domain().ListResources(r.Context(), sc, biz.ResourceQuery{
		Page:         svc.Page(q.Get("page"), q.Get("page_size")),
		ResourceType: q.Get("resource_type"), Subtype: q.Get("subtype"), Status: q.Get("status"),
		LifecycleState: q.Get("lifecycle_state"),
		SiteCode:       q.Get("site_code"), SectionCode: q.Get("section_code"),
		Keyword: q.Get("q"), SortBy: q.Get("sort_by"), Order: q.Get("order"),
		CollectState: q.Get("collect_state"), InFA: svc.Bool(q.Get("in_fa")),
		HasOpenOrder:    svc.Bool(q.Get("has_open_order")) != nil && *svc.Bool(q.Get("has_open_order")),
		HasOpenAlert:    svc.Bool(q.Get("has_open_alert")) != nil && *svc.Bool(q.Get("has_open_alert")),
		WarrantyExpired: svc.Bool(q.Get("warranty_expired")) != nil && *svc.Bool(q.Get("warranty_expired")),
		Missing:         q.Get("missing"),
		IncludeRetired:  svc.Bool(q.Get("include_retired")) != nil && *svc.Bool(q.Get("include_retired")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, out, total)
}

func (h *Handler) createResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in mechops.Resource
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateResource(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceCreate, strconv.FormatUint(out.ID, 10), out.Name,
		map[string]any{"resource_code": out.ResourceCode, "resource_type": out.ResourceType})
	writeJSON(w, http.StatusOK, out)
}

// scanResource  GET /scan/{code}
//
// T-28：扫的是贴在现场的二维码，内容恒为 resource_code（不是 URL，也不是
// 主键）。未命中返回 404，不做前缀/模糊匹配。
func (h *Handler) scanResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	out, err := h.svc.Domain().GetResourceByCode(r.Context(), sc, chi.URLParam(r, "code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// printResourceQR  POST /resources/{id}/qrcode-print
//
// 打印一次记一条审计（T-28「打印 1 次 1 条留痕」）。不新增表、不改 resources：
// 打印是"谁在什么时候贴的标签"，属于操作审计，不是资产状态——把它写进
// asset_changes 会让"资产发生了什么变化"这条时间线上多出一堆无意义的行。
//
// 返回 content 让前端拿到服务端认可的码值：二维码内容必须来自后端，不能由
// 前端拼 resource_code，否则改了编号规则两边就会不一致。
func (h *Handler) printResourceQR(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	detail, err := h.svc.Domain().GetResource(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// FR-109 R-109-4：未审批赋码的草稿不得贴标打印。
	//
	// 判在 handler 而不是 biz 打印用例里，是因为"打印"这件事本来就是 handler
	// （只写审计、不改资产，所以它没有独立的 biz 用例）。判据仍走 biz 的
	// IsCodeApproved —— 三处守卫用同一个函数，不各写一遍。
	//
	// 为什么不生成载荷而不是"打个 PENDING-… 的标签"：那张标签贴上去之后扫出来
	// 是个占位码，而码不会自己变成正式码 —— 已经贴出去的标签要么重打要么误导。
	if !biz.IsCodeApproved(detail.Resource) {
		writeErr(w, r, biz.NewCodeNotApprovedError(detail.Resource.ID, biz.CodeRequestIDOf(detail.Resource), "resource.qrcode.print"))
		return
	}
	code := strings.TrimSpace(detail.Resource.ResourceCode)
	auditSuccess(r, auditmodel.ActionMechopsResourceQrPrint, strconv.FormatUint(id, 10),
		detail.Resource.Name, map[string]any{"resource_code": code})
	writeJSON(w, http.StatusOK, map[string]any{
		"content":       code,
		"resource_code": code,
		"resource_id":   id,
	})
}

func (h *Handler) getResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetResource(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// resourceContext GET /v1/mechops/resources/{id}/context — cross-module
// context for the ledger drawer (FA / open alerts / in-flight orders / collect).
func (h *Handler) resourceContext(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetResourceContext(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// lifecycleImpact GET /v1/mechops/resources/{id}/lifecycle-impact — preview of
// what retiring the asset will stop / detach / leave for manual follow-up.
func (h *Handler) lifecycleImpact(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetResourceLifecycleImpact(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// resourceCompleteness GET /v1/mechops/resources/completeness — per-field
// missing counts for the ledger completeness card (R-09).
func (h *Handler) resourceCompleteness(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	out, err := h.svc.Domain().ResourceCompleteness(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// resourceOpsSummary GET /v1/mechops/resources/ops-summary — the ledger health
// bar in one round trip (r44 / P1-02 / D-7).
//
// 三行照 resourceCompleteness：scope 由 svc 解析，未装配的端口会得到 501
// mechops.not_wired（前端据 `opsSummary == null` 整块不渲染，而不是显示 0）。
func (h *Handler) resourceOpsSummary(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	out, err := h.svc.Domain().ResourceOpsSummary(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		mechops.Resource
		ClearFields []string `json:"clear_fields"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetResource(ctx, sc, id); gerr == nil && cur != nil && cur.Resource != nil {
		before = resourceAuditView(cur.Resource)
	}
	out, err := h.svc.Domain().UpdateResourceWithClear(ctx, sc, id, &in.Resource, in.ClearFields)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceUpdate, strconv.FormatUint(id, 10), out.Name,
		auditChange(before, resourceAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteResource(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteResource(r.Context(), sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceDelete, strconv.FormatUint(id, 10), "", nil)
	writeOK(w)
}

func (h *Handler) importResources(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in struct {
		Rows []*mechops.Resource `json:"rows"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ImportResources(r.Context(), sc, in.Rows)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceImport, "", "",
		map[string]any{"created": out.Created, "skipped": out.Skipped, "failed": len(out.Errors)})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) exportResources(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	rows, err := h.svc.ResourceExportCSV(r.Context(), sc, biz.ResourceQuery{
		ResourceType: q.Get("resource_type"), Subtype: q.Get("subtype"), Status: q.Get("status"),
		LifecycleState: q.Get("lifecycle_state"),
		SiteCode:       q.Get("site_code"), SectionCode: q.Get("section_code"), Keyword: q.Get("q"),
		CollectState: q.Get("collect_state"), InFA: svc.Bool(q.Get("in_fa")),
		HasOpenOrder:    svc.Bool(q.Get("has_open_order")) != nil && *svc.Bool(q.Get("has_open_order")),
		HasOpenAlert:    svc.Bool(q.Get("has_open_alert")) != nil && *svc.Bool(q.Get("has_open_alert")),
		WarrantyExpired: svc.Bool(q.Get("warranty_expired")) != nil && *svc.Bool(q.Get("warranty_expired")),
		Missing:         q.Get("missing"),
		// r44 / A3：导出口径必须与列表逐行相等（同一个 resourceFilters），
		// 否则"页面 122 行、导出 127 行"会被当成导出 bug 报上来。
		IncludeRetired: svc.Bool(q.Get("include_retired")) != nil && *svc.Bool(q.Get("include_retired")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mechops-resources.csv"`)
	_ = svc.CSV(w, svc.ResourceExportHeader, rows)
	auditSuccess(r, auditmodel.ActionMechopsResourcesExport, "", "", map[string]any{
		"rows": len(rows), "resource_type": q.Get("resource_type"), "subtype": q.Get("subtype"),
		"status": q.Get("status"), "site_code": q.Get("site_code"), "section_code": q.Get("section_code"),
	})
}
