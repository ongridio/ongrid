package mechops

// ---------------------------------------------------------------------------
// T-44 / T-45 知识条目的 HTTP 适配层（FR-601 / FR-602）
//
// 十二条路由，**零新增权限键**（键面冻结在 45 个，D-1 锁定）：
//
//	mechops:knowledge:list   A/D/S/V/F —— 条目列表/详情、检索、审核队列、
//	                         `POST .../hits`（"我读了这条"，任何能读的人都能触发；
//	                         用 write 会把它变成"只有管理员能承认自己读过"）
//	mechops:knowledge:write  **只有 A**（roles.go 里 D/S/V/F 都只有 list）
//	                         —— 这条事实决定了裁决 R-2 的落地形状：审核人只能是 A，
//	                         所以单管理员部署靠"自审留痕"而不是硬性四眼原则。
//
// 本层只做解析/响应/审计，不含业务规则。三条既有纪律照旧：
//
//  1. 错误到状态码的映射在 routes.go 的 mapError（**顺序 switch**，新 code 必须
//     排在它 wrap 的通用哨兵之前）；
//  2. 失败也要留审计（审计在 auditmw、事务之外，回滚带不走它）——
//     "驳回一条知识"正是最需要那一行的一刻；
//  3. 响应结构只增字段。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// knowledgeCode 取路径里的 entry_code（KB-YYYYMM-####）。
//
// 不走 pathID：编码是业务键不是主键，而把"用户抄错一位编码"报成
// `mechops.invalid_argument`（400）会让人以为自己拼错了请求体 —— 它其实该是
// 404（"没有这条知识"）。
func knowledgeCode(r *http.Request) (string, error) {
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" {
		return "", fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	return code, nil
}

// parseRFC3339 解析可选的 RFC3339 时间参数（空 = nil = 用缺省窗口）。
//
// 严格拒绝而不是"解析不出来就当没给"：`?since=` 是一个**缩小扫描窗口**的参数
// （审核队列要读工单的 review_json，成本随窗口线性增长）。解析失败被静默忽略
// 会让"我想只看这周"变成"扫了 30 天"，而人拿不到任何提示。
func parseRFC3339(raw string) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: since 必须是 RFC3339 时间（例如 2026-12-01T00:00:00Z）", errs.ErrInvalid)
	}
	return &t, nil
}

// parseSelfReviewed 严格解析三值查询参数（缺省 = 不过滤）。
//
// 不用 svc.Bool：它把任何非 "1"/"true" 的值当成 false —— 于是
// `?self_reviewed=yes` 会静默变成"只看非自审"，而调用方以为自己在看自审清单。
// 这是一个**审计用的筛选项**，静默理解错比报错严重得多。
func parseSelfReviewed(raw string) (*bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return nil, nil
	case "1", "true":
		v := true
		return &v, nil
	case "0", "false":
		v := false
		return &v, nil
	default:
		return nil, fmt.Errorf("%w: self_reviewed 必须是 true / false", errs.ErrInvalid)
	}
}

// ---------------------------------------------------------------------------
// 读
// ---------------------------------------------------------------------------

// listKnowledgeEntries  GET /v1/mechops/knowledge/entries
//
// 过滤：status / fault_code / resource_type / q / self_reviewed / 分页。
//
// `q` 是 **SQL LIKE 三字段**（title / symptom / cause），不是向量检索：
// 向量检索有自己的端点（GET /knowledge/search），把两者合成一个会让"这条
// 为什么没搜到"永远查不清（列表要的是"包含这个词的条目"，检索要的是"像不像"）。
//
// `self_reviewed=true` 是**给审计用的筛选项**（裁决 R-2 的配套）：哪些知识是
// 自审上线的随时可查，而不是靠人肉翻日志。它不需要新端点。
func (h *Handler) listKnowledgeEntries(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	query := biz.KnowledgeQuery{
		Page:         svc.Page(q.Get("page"), q.Get("page_size")),
		Status:       strings.TrimSpace(q.Get("status")),
		FaultCode:    strings.TrimSpace(q.Get("fault_code")),
		ResourceType: strings.TrimSpace(q.Get("resource_type")),
		Q:            q.Get("q"),
	}
	flag, bErr := parseSelfReviewed(q.Get("self_reviewed"))
	if bErr != nil {
		writeErr(w, r, bErr)
		return
	}
	query.SelfReviewed = flag
	items, total, err := h.svc.Domain().ListKnowledge(r.Context(), sc, query)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// getKnowledgeEntry  GET /v1/mechops/knowledge/entries/{code}
//
// 响应带 `anchors`（四段固定锚点）与 `index`（三态 + 尝试次数 + 错误原文）：
// 后者是"这条为什么搜不到"的唯一可见面，没有它排障只能去查日志。
func (h *Handler) getKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().GetKnowledge(r.Context(), sc, code)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// listKnowledgeCandidates  GET /v1/mechops/knowledge/candidates
//
// 审核队列。**候选不是行**：它们是工单 review_json 里的数组元素（≤5 条、没有
// ID），所以这个端点读的是工单表并在 Go 侧解析 —— 跨方言铁律禁止在 SQL 里
// 解析 JSON。
//
// `?since=` 缺省 = 30 天前（裁决 R-3：候选**不落库**，按时间窗自动出队）。
func (h *Handler) listKnowledgeCandidates(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	query := biz.CandidateQuery{
		Dom: strings.TrimSpace(q.Get("dom")),
	}
	if since, sErr := parseRFC3339(q.Get("since")); sErr != nil {
		writeErr(w, r, sErr)
		return
	} else if since != nil {
		query.Since = *since
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n <= 0 {
			writeErr(w, r, errs.ErrInvalid)
			return
		}
		query.Limit = n
	}
	items, total, err := h.svc.Domain().ListKnowledgeCandidates(r.Context(), sc, query)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// searchKnowledge  GET /v1/mechops/knowledge/search
//
// §6.1 的响应结构：`retrieval_mode` / `degraded` / `min_score` / `refusal` /
// `answer` / `citations` / `took_ms` 七段齐。
//
// **拒答也是 200**（`refusal.refused=true`）：拒答是正常结果，不是错误 —— 用
// 4xx 会让前端把"没有匹配的知识"渲染成报错，而验收要的正是"没有证据时明确
// 说不知道"。
//
// 这个 GET **没有副作用**：`hit_count` 由独立端点累加（读端点写库会让一条
// 热门知识变成写放大热点，并与 publish/archive 争锁）。
func (h *Handler) searchKnowledge(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	query := biz.KnowledgeSearchQuery{
		Q:            q.Get("q"),
		FaultCode:    strings.TrimSpace(q.Get("fault_code")),
		ResourceType: strings.TrimSpace(q.Get("resource_type")),
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n <= 0 {
			writeErr(w, r, errs.ErrInvalid)
			return
		}
		query.Limit = n
	}
	out, err := h.svc.Domain().SearchKnowledge(r.Context(), sc, query)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 写
// ---------------------------------------------------------------------------

// createKnowledgeEntry  POST /v1/mechops/knowledge/entries
//
// 请求体带 `source` 则记来源工单（未复盘 → 409），带 `source.candidate_index`
// 则走"采纳候选"（比对 title 防串行）；带 `review` 则**同一个事务**里直接发布。
//
// 201 而不是 200：这是"建了一条资源"，而 200 会让前端无法区分"建成功"与
// "命中既有"（后者在别的端点是幂等重放）。
func (h *Handler) createKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.KnowledgeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().CreateKnowledge(r.Context(), sc, &in)
	if err != nil {
		// 失败也留痕：409 的 details 只活在响应里，日志里查不到"他为什么建不了"。
		auditFailure(r, auditmodel.ActionMechopsKnowledgeCreate, "", err, map[string]any{
			"title":      in.Title,
			"fault_code": in.FaultCode,
			"source":     in.Source,
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgeCreate, view.EntryCode, view.Title, map[string]any{
		"entry_code":     view.EntryCode,
		"title":          view.Title,
		"status":         view.Status,
		"fault_code":     view.FaultCode,
		"resource_type":  view.ResourceType,
		"published":      view.Status == "published",
		"self_reviewed":  view.SelfReviewed,
		"source_order":   in.Source,
		"candidate_from": "manual_or_candidate",
	})
	writeJSON(w, http.StatusCreated, view)
}

// updateKnowledgeEntry  PATCH /v1/mechops/knowledge/entries/{code}
//
// 白名单两组（元数据 / 正文）。**改正文会把条目退回 draft 并清空审核证据**，
// 响应里 `requires_review` / `review_reset` 为 true —— 这不是错误，是状态迁移，
// 必须说清楚，否则前端会把"保存成功但状态变了"渲染成失败。
func (h *Handler) updateKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.KnowledgePatchInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().UpdateKnowledge(r.Context(), sc, code, &in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgePublish, code, err, map[string]any{
			"kind": "update",
		})
		writeErr(w, r, err)
		return
	}
	// 正文变更复用 publish 动作：它是最需要留痕的一次编辑（"这次改动把条目
	// 打回了 draft"）。payload.review_reset 就是那个标记。
	auditSuccess(r, auditmodel.ActionMechopsKnowledgePublish, view.EntryCode, view.Title, map[string]any{
		"kind":            "update",
		"status":          view.Status,
		"requires_review": view.RequiresReview,
		"review_reset":    view.ReviewReset,
	})
	writeJSON(w, http.StatusOK, view)
}

// publishKnowledgeEntry  POST /v1/mechops/knowledge/entries/{code}/publish
//
// `decision=approve` → 发布（version+1）；`decision=reject` → **不写库**，只留
// 审计（`review_json` 不能回写候选标记 —— 它每次覆写，写进去会在下次复盘时
// 被冲掉，产出"同一候选被采纳两次"的复现缺陷）。
//
// 自审留痕（裁决 R-2）：`approve` 且 created_by == 审核人 时 note 必填。
// payload 里带 `self_reviewed`，所以"哪些知识是自审上线的"在审计里也查得到。
func (h *Handler) publishKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.KnowledgeReviewInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().PublishKnowledge(r.Context(), sc, code, &in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgePublish, code, err, map[string]any{
			"decision": in.Decision,
			"note":     in.Note,
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgePublish, view.EntryCode, view.Title, map[string]any{
		"decision":      in.Decision,
		"note":          in.Note,
		"status":        view.Status,
		"version":       view.Version,
		"self_reviewed": view.SelfReviewed,
	})
	writeJSON(w, http.StatusOK, view)
}

// archiveKnowledgeEntry  POST /v1/mechops/knowledge/entries/{code}/archive
func (h *Handler) archiveKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.ArchiveInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().ArchiveKnowledge(r.Context(), sc, code, &in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgeArchive, code, err, map[string]any{
			"reason": in.Reason,
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgeArchive, view.EntryCode, view.Title, map[string]any{
		"reason": in.Reason,
		"status": view.Status,
	})
	writeJSON(w, http.StatusOK, view)
}

// restoreKnowledgeEntry  POST /v1/mechops/knowledge/entries/{code}/restore
//
// 恢复成 **draft**，绝不直接回 published（否则"归档再恢复"就是一条免审核
// 上线通道）。
func (h *Handler) restoreKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().RestoreKnowledge(r.Context(), sc, code)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgePublish, code, err, map[string]any{
			"kind": "restore",
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgePublish, view.EntryCode, view.Title, map[string]any{
		"kind":   "restore",
		"status": view.Status,
	})
	writeJSON(w, http.StatusOK, view)
}

// deleteKnowledgeEntry  DELETE /v1/mechops/knowledge/entries/{code}
//
// 只允许 draft / archived。已发布 → 409 且 details 给 archive 动作（"只报错
// 不给动作不算通过"）。
func (h *Handler) deleteKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	if err := h.svc.Domain().DeleteKnowledge(r.Context(), sc, code); err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgeArchive, code, err, map[string]any{
			"kind": "delete",
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgeArchive, code, "", map[string]any{
		"kind": "delete",
	})
	writeOK(w)
}

// reindexKnowledgeEntry  POST /v1/mechops/knowledge/entries/{code}/reindex
//
// 手动重试索引（`next_index_at = NULL` = "我马上要"的逃生门）。运维修好
// Qdrant 之后不必等退避表走到 6 小时那一档。
func (h *Handler) reindexKnowledgeEntry(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().ReindexKnowledge(r.Context(), sc, code)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsKnowledgeReindex, code, err, nil)
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsKnowledgeReindex, view.EntryCode, view.Title, map[string]any{
		"index_state": view.Index.State,
	})
	writeJSON(w, http.StatusOK, view)
}

// incKnowledgeHit  POST /v1/mechops/knowledge/entries/{code}/hits
//
// 前端点开引用时调用（§6.5：读路径不写库，hit_count 由这个独立端点累加）。
//
// 权限是 **list** 而不是 write：语义是"我读了这条"，任何能读的人都能触发；
// 用 write 会把它变成"只有管理员能承认自己读过"。
//
// hits 是唯一"写库但不记审计"的知识端点：它一分钟可能被调几十次，
// 写进审计会灌满表并降低真审计的信噪比（与"检索降级不写审计"同一裁定）。
func (h *Handler) incKnowledgeHit(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	count, err := h.svc.Domain().IncKnowledgeHit(r.Context(), sc, code)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hit_count": count})
}

// createKnowledgeEvalCase  POST /v1/mechops/knowledge/entries/{code}/eval-cases
//
// T-48：从一条知识条目跳评测，录一条问答金标（300 条知识问答的单个录入入口）。
//
// 为什么挂在知识条目上而不是 /ai-eval 下：问答金标天然带 `entry_code`（"这条
// 应该被引用的知识"），校验"条目存在且 status=published"是**它自己的形状**给出
// 来的约束 —— 指向一条草稿或已归档条目的问答金标，是一个永远不会被检索到的期望。
//
// 权限键用 **mechops:governance:write**（不是 knowledge:write）：这是一次
// "批准 AI 模型的能力边界"的动作（金标集决定模型能不能上线），与录根因金标、
// 出证据卡、批模型 stage 是同一族治理动作。knowledge:write 只发 A、本键也只发
// A，所以这次选择不改变任何授权面，纯粹是语义归属。
//
// 幂等：同一条目 + 同一个问题重复录 → 200 + idempotent:true（不写第二行）。
func (h *Handler) createKnowledgeEvalCase(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, err := knowledgeCode(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Question      string `json:"question"`
		ExpectRefusal bool   `json:"expect_refusal"`
	}
	if derr := decode(r, &in); derr != nil {
		writeErr(w, r, derr)
		return
	}
	out, err := h.svc.Domain().ImportKnowledgeEvalCase(r.Context(), sc, code, in.Question, in.ExpectRefusal)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsAIEvalGoldenImport, code, err, map[string]any{
			"facet": "knowledge_qa", "entry_code": code,
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAIEvalGoldenImport, code, code, map[string]any{
		"facet":          out.Facet,
		"entry_code":     out.EntryCode,
		"case_id":        out.CaseID,
		"seq":            out.Seq,
		"written":        out.Written,
		"idempotent":     out.Idempotent,
		"expect_refusal": in.ExpectRefusal,
	})
	status := http.StatusCreated
	if out.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, out)
}
