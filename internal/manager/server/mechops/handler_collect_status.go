package mechops

import (
	"net/http"
	"strconv"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// B. collection
// ---------------------------------------------------------------------------

func (h *Handler) listProfiles(w http.ResponseWriter, r *http.Request) {
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListCollectProfiles(r.Context(), p,
		r.URL.Query().Get("resource_type"), r.URL.Query().Get("protocol"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createProfile(w http.ResponseWriter, r *http.Request) {
	var in mechops.CollectProfile
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SaveCollectProfile(r.Context(), &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsProfileCreate, strconv.FormatUint(out.ID, 10), out.Name,
		map[string]any{"resource_type": out.ResourceType, "protocol": out.Protocol})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateProfile(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.CollectProfile
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetCollectProfile(ctx, id); gerr == nil && cur != nil {
		before = profileAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateCollectProfile(ctx, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsProfileUpdate, strconv.FormatUint(id, 10), out.Name,
		auditChange(before, profileAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteProfile(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteCollectProfile(r.Context(), id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsProfileDelete, strconv.FormatUint(id, 10), "", nil)
	writeOK(w)
}

func (h *Handler) listTargets(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	edgeID, err := svc.UintPtr(q.Get("edge_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	profileID, err := svc.UintPtr(q.Get("profile_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListCollectTargets(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")), edgeID, q.Get("state"), profileID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createTarget(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in mechops.CollectTarget
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateCollectTarget(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsTargetCreate, strconv.FormatUint(out.ID, 10), "",
		map[string]any{"edge_id": out.EdgeID, "profile_id": out.ProfileID})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteTarget(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteCollectTarget(r.Context(), sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsTargetDelete, strconv.FormatUint(id, 10), "", nil)
	writeOK(w)
}

// patchTarget is PATCH /collect/targets/{id} (P2-4 / FR-202): disable or
// re-enable a target without deleting the row. A disabled target keeps its
// history and generation; the resource's edge_id/collect_target_id pointers
// are reconciled by the use case.
func (h *Handler) patchTarget(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	if in.Enabled == nil {
		writeErr(w, r, joinInvalid("enabled is required"))
		return
	}
	out, err := h.svc.Domain().SetCollectTargetEnabled(r.Context(), sc, id, *in.Enabled)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsTargetUpdate, strconv.FormatUint(id, 10), out.TargetKey,
		map[string]any{"enabled": *in.Enabled})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) testTarget(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().TestTarget(r.Context(), id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EdgeID     uint64 `json:"edge_id"`
		Generation int64  `json:"generation"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().Dispatch(r.Context(), in.EdgeID, in.Generation)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCollectDispatch, strconv.FormatUint(in.EdgeID, 10), "",
		map[string]any{"edge_id": in.EdgeID, "generation": in.Generation})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listAdapters(w http.ResponseWriter, r *http.Request) {
	items := h.svc.Domain().ListAdapters(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

func (h *Handler) collectHealth(w http.ResponseWriter, r *http.Request) {
	edgeID, err := svc.UintPtr(r.URL.Query().Get("edge_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().CollectHealth(r.Context(), edgeID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// collectQuality  GET /collect/quality?section_code=&resource_type=
//
// FR-206 时序质量：四值失败原因分布（offline / collect_failed / timeout /
// auth_failed）+ 采集完整度 + 时钟偏差与毛刺计数，按 路段×类型 汇总。
//
// 权限用 mechops:status:list 而不是 collect:list：这张报表回答的是"设备状态
// 数据可不可信"，读数的人是看状态的人，不是配采集的人。
func (h *Handler) collectQuality(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	report, err := h.svc.Domain().CollectQuality(r.Context(), q.Get("section_code"), q.Get("resource_type"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// ---------------------------------------------------------------------------
// C. status
// ---------------------------------------------------------------------------

func (h *Handler) listStatusCurrent(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListStatusCurrent(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")),
		q.Get("status"), q.Get("section_code"), q.Get("resource_type"), q.Get("subtype"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) getStatusCurrent(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "resourceId")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetStatusCurrent(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listStatusHistory(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	resourceID, err := svc.UintPtr(q.Get("resource_id"))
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
	var rid uint64
	if resourceID != nil {
		rid = *resourceID
	}
	items, total, err := h.svc.Domain().ListStatusHistory(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")), rid, from, to)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) queryMetrics(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	resourceID, err := svc.UintPtr(q.Get("resource_id"))
	if err != nil || resourceID == nil {
		writeErr(w, r, joinInvalid("resource_id is required"))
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
	now := time.Now()
	if from == nil {
		f := now.Add(-1 * time.Hour)
		from = &f
	}
	if to == nil {
		to = &now
	}
	step := time.Duration(svc.AtoiDefault(q.Get("step"), 60)) * time.Second
	out, err := h.svc.Domain().QueryMetrics(r.Context(), sc, *resourceID, q.Get("metric_name"), *from, *to, step)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	out, err := h.svc.Domain().Overview(r.Context(), sc, r.URL.Query().Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) availability(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	from, to, err := parseWindow(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().Availability(r.Context(), sc, from, to,
		r.URL.Query().Get("granularity"), r.URL.Query().Get("group_by"), r.URL.Query().Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "total": len(out)})
}

func (h *Handler) exportAvailability(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	from, to, err := parseWindow(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	rows, err := h.svc.AvailabilityExportCSV(r.Context(), sc, from, to,
		r.URL.Query().Get("granularity"), r.URL.Query().Get("group_by"), r.URL.Query().Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="mechops-availability.csv"`)
	_ = svc.CSV(w, svc.AvailabilityExportHeader, rows)
	auditSuccess(r, auditmodel.ActionMechopsStatusExport, "", "", map[string]any{
		"rows": len(rows), "granularity": r.URL.Query().Get("granularity"),
		"group_by": r.URL.Query().Get("group_by"), "section_code": r.URL.Query().Get("section_code"),
	})
}

func (h *Handler) manualStatus(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in struct {
		ResourceID uint64 `json:"resource_id"`
		Status     string `json:"status"`
		Reason     string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ManualStatus(r.Context(), sc, in.ResourceID, in.Status, in.Reason)
	if err != nil {
		// D-01 的另一半：失败的 5 次 500 在 audit_logs 里一行都没有（A 组 SQL
		// 取证），于是"运维什么时候试图手工置过状态、为什么没成"无从追溯。
		// 手工置状态是维护窗口里的越权面动作，失败也必须留痕（与同文件/相邻
		// handler 的 auditFailure 同写法）。
		auditFailure(r, auditmodel.ActionMechopsStatusManual, strconv.FormatUint(in.ResourceID, 10), err,
			map[string]any{"status": in.Status, "reason": in.Reason})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsStatusManual, strconv.FormatUint(in.ResourceID, 10), "",
		map[string]any{"status": in.Status, "reason": in.Reason})
	writeJSON(w, http.StatusOK, out)
}

func parseWindow(r *http.Request) (from, to time.Time, err error) {
	f, err := svc.Time(r.URL.Query().Get("from"))
	if err != nil {
		return from, to, err
	}
	t, err := svc.Time(r.URL.Query().Get("to"))
	if err != nil {
		return from, to, err
	}
	now := time.Now()
	if f == nil {
		v := now.AddDate(0, 0, -7)
		f = &v
	}
	if t == nil {
		t = &now
	}
	return *f, *t, nil
}

func joinInvalid(msg string) error { return invalidErr(msg) }

// ---------------------------------------------------------------------------
// H. views & screen
// ---------------------------------------------------------------------------

func (h *Handler) listViews(w http.ResponseWriter, r *http.Request) {
	items, total, err := h.svc.Domain().ListViewTemplates(r.Context(),
		r.URL.Query().Get("scope"), r.URL.Query().Get("resource_type"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createView(w http.ResponseWriter, r *http.Request) {
	var in mechops.ViewTemplate
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SaveViewTemplate(r.Context(), &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsViewTemplateCreate, strconv.FormatUint(out.ID, 10), out.TemplateCode,
		map[string]any{"scope": out.Scope, "resource_type": out.ResourceType})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateView(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.ViewTemplate
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetViewTemplate(ctx, id); gerr == nil && cur != nil {
		before = viewAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateViewTemplate(ctx, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsViewTemplateUpdate, strconv.FormatUint(id, 10), out.TemplateCode,
		auditChange(before, viewAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) screen(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	out, err := h.svc.Domain().ScreenWithSite(r.Context(), sc, q.Get("section_code"), q.Get("site_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) viewsOverview(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	out, err := h.svc.Domain().ViewsOverview(r.Context(), sc, r.URL.Query().Get("section_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) panels(w http.ResponseWriter, r *http.Request) {
	items, total, err := h.svc.Domain().Panels(r.Context(), r.URL.Query().Get("scope"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// ---------------------------------------------------------------------------
// 三档遥测（FR-201 / T-15）
//
// GET  /collect/tiers/preview   只读：给定筛选条件，各档会覆盖多少台、命中谁
// POST /collect/tiers/apply     按档位折算周期并走既有 dispatch（generation+1）
//
// 预览不写库：它是"如果这么配会怎样"的问句，运营看完不一定会点应用。
// ---------------------------------------------------------------------------

func (h *Handler) previewTiers(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	limit, err := intParam(r.URL.Query().Get("limit"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// P1-3：edge_id 之前没有透传，导致预览里的 T2 计数恒为 0 —— 深采会话是
	// 按 Edge 建的（t2_session.go 注释），不看 edge_id 就无法判断"这台设备
	// 此刻是不是在深采"。非法 edge_id 交给 svc.UintPtr 统一 400。
	edgeID, err := svc.UintPtr(r.URL.Query().Get("edge_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var edge uint64
	if edgeID != nil {
		edge = *edgeID
	}
	out, err := h.svc.Domain().PreviewCollectTiers(r.Context(), sc, biz.TierPreviewQuery{
		SectionCode:  r.URL.Query().Get("section_code"),
		SiteCode:     r.URL.Query().Get("site_code"),
		ResourceType: r.URL.Query().Get("resource_type"),
		EdgeID:       edge,
		Limit:        limit,
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) applyTiers(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EdgeID     uint64 `json:"edge_id"`
		Generation int64  `json:"generation"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ApplyEdgeTiers(r.Context(), in.EdgeID, in.Generation)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsCollectDispatch, strconv.FormatUint(in.EdgeID, 10), "",
		map[string]any{"edge_id": in.EdgeID, "generation": out.Generation, "tiers": true})
	writeJSON(w, http.StatusOK, out)
}
