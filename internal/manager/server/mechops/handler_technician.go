package mechops

// T-32 / FR-403 技术员档案的三个 handler（GET / POST / PATCH /technicians）。
//
// 单独一个文件而不是并进 handler_alert_order.go：那里已经是 1000 行的告警 +
// 工单混合体，而技术员档案与前两者没有共享逻辑（与 handler_symptom.go /
// handler_spare.go 拆开的理由一致）。
//
// 三个端点都复用既有权限键，**零新增键**：
//
//	GET   /technicians       mechops:orders:list    A/O/S/F（F 只读，dom 过滤后）
//	POST  /technicians       mechops:orders:write   F → 403（用例里判）
//	PATCH /technicians/{id}  mechops:orders:write   F → 仅自己的 on_duty
//
// **没有 DELETE**：停用由 on_duty=false 与 IAM 账号状态表达；删行会让历史工单的
// assignee_id 变成悬空引用，而候选查询本来就会过滤掉不该派的人。

import (
	"net/http"
	"strconv"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// listTechnicians 是 GET /v1/mechops/technicians。
//
// 查询参数（全部可选，全部下推到 SQL）：
//
//	section_code  必须支持 —— 只加 dom 不加 section，调度会看到全域的人
//	team_code     班组
//	on_duty       1/0（显式 false 是**有意义的过滤**：核对"谁没点上班"）
//	page / page_size
//
// 响应是 {items,total}，每行带 duty_state（on/off/stale）、user_status、
// user_missing、skills_unregistered / skills_invalid 三个诊断标记：
// 它们是这一屏唯一的"数据质量入口"（设计 R-10）。
func (h *Handler) listTechnicians(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListTechnicians(r.Context(), sc, biz.TechnicianListFilter{
		SectionCode: q.Get("section_code"),
		TeamCode:    q.Get("team_code"),
		OnDuty:      svc.Bool(q.Get("on_duty")),
		Page:        svc.Page(q.Get("page"), q.Get("page_size")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// createTechnician 是 POST /v1/mechops/technicians。
//
// 三种拒绝：
//
//	400 `mechops.invalid_argument`   技能里有闭集外的值 / home_site_id 不存在 / 缺 user_id
//	400 `mechops.unknown_user`       目录可用但 user_id 不在里面（登记一个不存在的账号）
//	409 `mechops.technician_exists`  该 user_id 已有档案，`details{technician_id,user_id}`
//	    —— **不 upsert**：upsert 会用新人的技能覆盖老人的，不可撤销
//
// 403（F 建档案）由用例判：路由键 orders:write 是 F 也有的，照字面实现等于让 F
// 给自己加技能。
func (h *Handler) createTechnician(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	var in biz.TechnicianCreateInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().CreateTechnician(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsTechnicianCreate, strconv.FormatUint(out.ID, 10), out.Name,
		map[string]any{
			"user_id": out.UserID, "team_code": out.TeamCode,
			"home_site_id": out.HomeSiteID, "on_duty": out.OnDuty,
			"skills_unregistered": out.SkillsUnregistered,
		})
	writeJSON(w, http.StatusOK, out)
}

// updateTechnician 是 PATCH /v1/mechops/technicians/{id}。
//
// 请求体全部可选（指针语义：缺键 = 不动）：
//
//	{"name":"张伟","team_code":"TUN-A-1","home_site_id":42,
//	 "skills":{"resource_types":["camera"],"fault_families":["unreachable"]},
//	 "on_duty":true}
//
// **`on_duty` 出现时 on_duty_updated_at 由用例在同一次写入里盖上**：只改布尔不写
// 时间戳，"上班"会立刻被判 stale（三态设计失效）。
//
// F 的可见行为：`{"on_duty":true}` → 200；只带 on_duty 以外任何字段 → 403；
// 改别人 → 403；id 不存在 → 404 `mechops.technician_not_found`（F 不能建档案，
// 所以"没登记"是常见状态，见 Q-8）。
func (h *Handler) updateTechnician(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var patch biz.TechnicianPatch
	if err := decode(r, &patch); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().UpdateTechnician(r.Context(), sc, id, patch)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// 审计只记"改了哪几个键"，不复制技能正文（同 T-30 成本补录的
	// cost_patch: ChangedColumns() 做法：正文在表里，副本只会制造两个版本）。
	auditSuccess(r, auditmodel.ActionMechopsTechnicianUpdate, strconv.FormatUint(id, 10), out.Name,
		map[string]any{
			"user_id": out.UserID,
			"changed": technicianPatchKeys(patch),
			"on_duty": out.OnDuty, "duty_state": out.DutyState,
		})
	writeJSON(w, http.StatusOK, out)
}

// technicianPatchKeys 列出本次实际带上的键（顺序固定，便于比对审计行）。
func technicianPatchKeys(p biz.TechnicianPatch) []string {
	keys := make([]string, 0, 6)
	if p.Name != nil {
		keys = append(keys, "name")
	}
	if p.TeamCode != nil {
		keys = append(keys, "team_code")
	}
	if p.HomeSiteID != nil {
		keys = append(keys, "home_site_id")
	}
	if p.Skills != nil {
		keys = append(keys, "skills")
	}
	if p.OnDuty != nil {
		keys = append(keys, "on_duty")
	}
	// DT-C-03：wecom_user_id 也要出现在审计的 changed 里 —— 它决定"谁能从 H5 登录"，
	// 改它必须留痕（审计行看不出这次改了身份映射的话，事后追不到是谁开的门）。
	if p.WeComUserID != nil {
		keys = append(keys, "wecom_user_id")
	}
	return keys
}
