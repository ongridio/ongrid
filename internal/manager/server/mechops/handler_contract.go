package mechops

import (
	"net/http"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// 数据契约（FR-101）
//
// POST /data-contracts 在重复 (resource_type, vendor, model, version) 时返回
// 409 mechops.contract_conflict；POST /collect/targets 在非 icmp 协议缺少在用
// 契约时返回 409 mechops.no_contract（gate 在 biz/collect_uc.go）。
// ---------------------------------------------------------------------------

func (h *Handler) listDataContracts(w http.ResponseWriter, r *http.Request) {
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListDataContracts(r.Context(), p, biz.ContractQuery{
		ResourceType: r.URL.Query().Get("resource_type"),
		Protocol:     r.URL.Query().Get("protocol"),
		Status:       r.URL.Query().Get("status"),
		Keyword:      r.URL.Query().Get("keyword"),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createDataContract(w http.ResponseWriter, r *http.Request) {
	var in mechops.DataContract
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateDataContract(r.Context(), &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsContractCreate, out.ContractCode, out.ResourceType,
		map[string]any{
			"protocol": out.Protocol, "vendor": out.Vendor, "model": out.Model,
			"version": out.Version, "status": out.Status, "owner": out.Owner,
		})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) getDataContract(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().GetDataContract(r.Context(), id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateDataContract(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.DataContract
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetDataContract(ctx, id); gerr == nil && cur != nil {
		before = contractAuditView(cur)
	}
	out, err := h.svc.Domain().UpdateDataContract(ctx, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsContractUpdate, out.ContractCode, out.ResourceType,
		auditChange(before, contractAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) testDataContract(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.ContractTestInput
	// An empty body is legal: without cases the endpoint only re-validates the
	// contract definition, which is what the "版本回归" button does first.
	if r.ContentLength > 0 {
		if err := decode(r, &in); err != nil {
			writeErr(w, r, err)
			return
		}
	}
	out, err := h.svc.Domain().TestDataContract(r.Context(), id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code := ""
	if out.Contract != nil {
		code = out.Contract.ContractCode
	}
	auditSuccess(r, auditmodel.ActionMechopsContractTest, code, "",
		map[string]any{"valid": out.Valid, "cases": len(out.Cases), "activated": out.Activated})
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 资源生命周期与变更事件（FR-102）
// ---------------------------------------------------------------------------

func (h *Handler) setResourceLifecycle(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.LifecycleInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().SetResourceLifecycle(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsResourceLifecycle,
		out.Resource.ResourceCode, out.Resource.Name,
		map[string]any{"before": map[string]any{"lifecycle_state": out.From},
			"after": map[string]any{"lifecycle_state": out.To}, "reason": in.Reason})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) listResourceChanges(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	items, total, err := h.svc.Domain().ListAssetChanges(r.Context(), sc, id, p, r.URL.Query().Get("change_type"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createResourceChange(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.AssetChangeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateAssetChange(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAssetChangeCreate, out.ChangeCode, out.ChangeType,
		map[string]any{
			"old_resource_id": out.OldResourceID, "new_resource_id": out.NewResourceID,
			"verification_state": out.VerificationState,
			"downtime_minutes":   out.DowntimeMinutes,
		})
	writeJSON(w, http.StatusOK, out)
}

// contractAuditView is the change-audit projection of a data contract. The
// three JSON documents are digested: the point table template can be large, and
// audit_logs must not become a second copy of the contract definition.
func contractAuditView(c *mechops.DataContract) map[string]any {
	if c == nil {
		return map[string]any{}
	}
	return map[string]any{
		"protocol":      c.Protocol,
		"vendor":        c.Vendor,
		"model":         c.Model,
		"owner":         c.Owner,
		"version":       c.Version,
		"status":        c.Status,
		"firmware":      c.FirmwareRange,
		"point_table":   digest(c.PointTableTemplateJSON),
		"state_mapping": digest(c.StateMappingJSON),
		"test_cases":    digest(c.TestCasesJSON),
	}
}

// faAuditView is the change-audit projection of a functional asset.
func faAuditView(fa *mechops.FunctionalAsset) map[string]any {
	if fa == nil {
		return map[string]any{}
	}
	return map[string]any{
		"fa_type":            fa.FaType,
		"template_code":      fa.TemplateCode,
		"pattern":            fa.Pattern,
		"fa_level":           fa.FaLevel,
		"parent_fa_id":       fa.ParentFaID,
		"site_id":            fa.SiteID,
		"criticality_weight": fa.CriticalityWeight,
		"redundancy_mode":    fa.RedundancyMode,
		"min_required":       fa.MinRequired,
		"confirmed_at":       fa.ConfirmedAt,
	}
}
