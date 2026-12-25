package mechops

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// ---------------------------------------------------------------------------
// 按需深采会话（PRD FR-201「按需深采，会话制」/ FR-207 / T-16）
//
//	POST /collect/deep            开一个会话（抬档下发，generation+1）
//	POST /collect/deep/{id}/stop  结束会话（回到原档，generation+1）
//	GET  /collect/deep            当前活跃会话（?edge_id= 收窄到一条边）
//
// 三条设计线：
//
//  1. **权限键复用 mechops:collect:test**（A/D 持有，零新增键 —— 键面 45
//     冻结）。选它的理由：深采与"目标可达性测试"是同一类动作（临时性的
//     排障手段，不是配置），两者的授权面完全相同；新开一个键会让
//     /permissions/me 里多出一个没有任何页面加载的可见项，还要动 KeyCount
//     × 5 张矩阵 + casbin 种子（同 T-48 的裁决）。
//  2. **业务判定全在 biz**：三种入参（edge_id / fa_id / resource_id）怎么
//     落到同一对 (edge, FA) 由 ResolveDeepDiveTarget 决定（它复用 tier_uc 的
//     primaryFAOf，避免"预览一套口径、下发另一套口径"）。handler 只做
//     binding + 审计。
//  3. **到期回收不在 handler 里**：会话过期由 `RunDeepDiveSweepLoop`（biz）
//     在 worker 里回收。HTTP 层只有人的两个动作，于是审计里"谁开了深采"
//     永远是人，不会被系统行淹没。
// ---------------------------------------------------------------------------

// 会话 TTL 的边界。
//
// 上限 4 小时是"运维纪律"而不是技术限制：深采是 5 秒一轮的高频采集，一条边
// 长期压在这个档位会把 Edge 与链路打满，而排障现场不会持续 4 小时。写上限
// 而不是只靠默认值：默认值能被绕过（前端传 ttl_seconds 就绕过了），上限不能。
const (
	deepDiveTTLMinSeconds = 60
	deepDiveTTLMaxSeconds = 4 * 3600
)

// deepDiveRequest 是 POST /collect/deep 的请求体。
//
// fa_ids 与 fa_id 并存：单条用 fa_id（前端最常用），批量用 fa_ids；两者都
// 给时以 fa_ids 为准（它是更明确的那个）。resource_id 是"从设备页开深采"
// 的入口 —— 现场点的是设备，不是功能体。
type deepDiveRequest struct {
	EdgeID     uint64   `json:"edge_id"`
	FaID       uint64   `json:"fa_id"`
	FaIDs      []uint64 `json:"fa_ids"`
	ResourceID uint64   `json:"resource_id"`
	TTLSeconds int      `json:"ttl_seconds"`
}

// startDeepDive  POST /collect/deep
func (h *Handler) startDeepDive(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in deepDiveRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	ttl, err := deepDiveTTL(in.TTLSeconds)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	faIDs := in.FaIDs
	if len(faIDs) == 0 && in.FaID != 0 {
		faIDs = []uint64{in.FaID}
	}
	target, err := h.svc.Domain().ResolveDeepDiveTarget(r.Context(), sc, in.EdgeID, faIDs, in.ResourceID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().StartDeepDive(r.Context(), target.EdgeID, target.FaIDs, ttl)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	sessionID := ""
	if out != nil && out.Session != nil {
		sessionID = out.Session.ID
	}
	auditSuccess(r, auditmodel.ActionMechopsDeepDiveStart, sessionID, "",
		map[string]any{
			"edge_id": target.EdgeID, "fa_ids": target.FaIDs,
			"ttl_seconds": int(ttl.Seconds()),
		})
	writeJSON(w, http.StatusOK, out)
}

// stopDeepDive  POST /collect/deep/{id}/stop
func (h *Handler) stopDeepDive(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(chi.URLParam(r, "id"))
	if sessionID == "" {
		writeErr(w, r, invalidErr("session id is required"))
		return
	}
	edgeID, err := svc.UintPtr(r.URL.Query().Get("edge_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var edge uint64
	if edgeID != nil {
		edge = *edgeID
	}
	out, err := h.svc.Domain().StopDeepDiveByID(r.Context(), sessionID, edge)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsDeepDiveStop, sessionID, "",
		map[string]any{"edge_id": edge})
	writeJSON(w, http.StatusOK, out)
}

// listDeepDives  GET /collect/deep
//
// 会话语义上不过域（它属于 Edge / 采集面而不是台账），但列表仍然可以按
// edge_id 收窄 —— 与 GET /collect/health 同一形状的过滤键。
func (h *Handler) listDeepDives(w http.ResponseWriter, r *http.Request) {
	edgeID, err := svc.UintPtr(r.URL.Query().Get("edge_id"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, err := h.svc.Domain().ListDeepDiveSessions(edgeID)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, int64(len(items)))
}

// deepDiveTTL 把请求里的 ttl_seconds 折成 duration，并守住上下限。
//
// 0 = 用默认值（30 分钟，biz 的 DefaultT2SessionTTL）；60 秒以下不收 ——
// 一次排障连 1 分钟都不到，那更像是误点；4 小时以上不收（见上面常量的注释）。
func deepDiveTTL(seconds int) (time.Duration, error) {
	if seconds == 0 {
		return 0, nil
	}
	if seconds < deepDiveTTLMinSeconds || seconds > deepDiveTTLMaxSeconds {
		return 0, invalidErr("ttl_seconds must be 0 (default 30 minutes) or within 60..14400")
	}
	return time.Duration(seconds) * time.Second, nil
}
