package mechops

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 功能体（FR-104）
//
// GET    /fa                      列表（fa_type / pattern / level / site / state / parent）
// POST   /fa                      建模（pattern + min_required 必填）
// GET    /fa/{id}                 详情（含成员）
// PATCH  /fa/{id}                 改建模参数（不改 state：状态归 T-12/T-13）
// DELETE /fa/{id}                 删除（仍有子功能体时 409）
// GET    /fa/{id}/members         成员列表
// POST   /fa/{id}/members         加成员（1~50、节点已由子 FA 组成时挂资源 400、重复 409）
// DELETE /fa/{id}/members/{rid}   去成员（最后 1 个不可删）
// POST   /fa/{id}/confirm         现场确认（无成员 / min_required 越界 400）
//
// GET  /fa/templates                      18 类模板目录（PRD 附录 B），可按 pattern 过滤
// POST /fa/templates/{code}/instantiate   用模板建实例（可选直接绑设备）
//
// 模板是代码资产、不是表（见 model/mechops/fa_template.go），所以这里的两条
// 端点是纯读 + 一次正常的建模写入，没有模板 CRUD。
// ---------------------------------------------------------------------------

func (h *Handler) listFA(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	p := svc.Page(r.URL.Query().Get("page"), r.URL.Query().Get("page_size"))
	parentID, err := svc.UintPtr(r.URL.Query().Get("parent_fa_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	level, err := intParam(r.URL.Query().Get("fa_level"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListFAs(r.Context(), sc, biz.FaQuery{
		Page:        p,
		SiteCode:    r.URL.Query().Get("site_code"),
		SectionCode: r.URL.Query().Get("section_code"),
		FaType:      r.URL.Query().Get("fa_type"),
		Pattern:     r.URL.Query().Get("pattern"),
		State:       r.URL.Query().Get("state"),
		Keyword:     r.URL.Query().Get("keyword"),
		Level:       level,
		ParentFaID:  parentID,
		Enabled:     svc.Bool(r.URL.Query().Get("enabled")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

func (h *Handler) createFA(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in mechops.FunctionalAsset
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateFA(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFACreate, out.FaCode, out.FaType, faAuditView(out))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) getFA(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().GetFA(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) updateFA(w http.ResponseWriter, r *http.Request) {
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
	var in mechops.FunctionalAsset
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ctx := r.Context()
	var before map[string]any
	if cur, gerr := h.svc.Domain().GetFA(ctx, sc, id); gerr == nil && cur != nil {
		before = faAuditView(cur.FunctionalAsset)
	}
	out, err := h.svc.Domain().UpdateFA(ctx, sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFAUpdate, out.FaCode, out.FaType,
		auditChange(before, faAuditView(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) deleteFA(w http.ResponseWriter, r *http.Request) {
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
	ctx := r.Context()
	fa, gerr := h.svc.Domain().GetFA(ctx, sc, id)
	if err := h.svc.Domain().DeleteFA(ctx, sc, id); err != nil {
		writeErr(w, r, err)
		return
	}
	code := ""
	if gerr == nil && fa != nil {
		code = fa.FaCode
	}
	auditSuccess(r, auditmodel.ActionMechopsFADelete, code, "", map[string]any{"fa_id": id})
	writeOK(w)
}

func (h *Handler) listFAMembers(w http.ResponseWriter, r *http.Request) {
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
	items, err := h.svc.Domain().ListFAMembers(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

func (h *Handler) addFAMember(w http.ResponseWriter, r *http.Request) {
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
	var in mechops.FaMember
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().AddFAMember(r.Context(), sc, id, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFAMemberAdd, strconv.FormatUint(id, 10), "",
		map[string]any{
			"fa_id": id, "resource_id": out.ResourceID, "member_role": out.MemberRole,
			"redundancy_group": out.RedundancyGroup, "weight": out.Weight,
		})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) removeFAMember(w http.ResponseWriter, r *http.Request) {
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
	resourceID, err := pathID(r, "resourceId")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().RemoveFAMember(r.Context(), sc, id, resourceID); err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFAMemberRemove, strconv.FormatUint(id, 10), "",
		map[string]any{"fa_id": id, "resource_id": resourceID})
	writeOK(w)
}

func (h *Handler) confirmFA(w http.ResponseWriter, r *http.Request) {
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
	out, err := h.svc.Domain().ConfirmFA(r.Context(), sc, id)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFAConfirm, out.FaCode, out.FaType,
		map[string]any{"fa_id": out.ID, "confirmed_at": out.ConfirmedAt})
	writeJSON(w, http.StatusOK, out)
}

// intParam parses an optional positive integer query value; empty means 0.
func intParam(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, errors.Join(errs.ErrInvalid, errors.New("invalid integer parameter"))
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// 功能体模板（FR-104 / PRD 附录 B）
// ---------------------------------------------------------------------------

func (h *Handler) listFaTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.Domain().ListFaTemplates(r.Context(), r.URL.Query().Get("pattern"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

func (h *Handler) getFaTemplate(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Domain().GetFaTemplate(r.Context(), chi.URLParam(r, "code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) instantiateFaTemplate(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code := chi.URLParam(r, "code")
	var in biz.InstantiateFaInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().InstantiateFaTemplate(r.Context(), sc, code, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsFAInstantiate, out.FunctionalAsset.FaCode, code,
		map[string]any{
			"template_code": code, "fa_id": out.FunctionalAsset.ID,
			"members_bound": len(out.Members), "missing_required": out.MissingRequired,
		})
	writeJSON(w, http.StatusOK, out)
}
