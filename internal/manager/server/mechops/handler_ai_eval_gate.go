package mechops

// ---------------------------------------------------------------------------
// T-48 AI 评测台的 HTTP 适配层（6 条路由）
//
//	GET  /v1/mechops/ai-eval/golden-cases                        @ alerts:list
//	POST /v1/mechops/ai-eval/golden-cases                        @ governance:write
//	GET  /v1/mechops/ai-eval/models                              @ alerts:list
//	POST /v1/mechops/ai-eval/models/{code}/evidence-cards        @ governance:write
//	GET  /v1/mechops/ai-eval/models/{code}/evidence-cards        @ diagnosis:list
//	POST /v1/mechops/ai-eval/models/{code}/stage                 @ governance:write
//
// 第 7 条（从知识条目录问答金标）在 handler_knowledge.go 里，与知识条目的其余
// 写端点同处。
//
// ## 为什么这个文件是新的，而不是往 handler_ai_eval.go 里加
//
// T-47 的 QA 有一条**源码字符串断言**读 `handler_ai_eval.go` 的原文，禁
// "audit" / "Audit" / "http.MethodPost" / "Upsert" / "Insert" —— 那两条只读
// 报表端点"只有解析与转发"的证明就是它。T-48 的写端点在**新文件**里，
// `handler_ai_eval.go` 一个字都不动 ⇒ 那条断言自动保持绿（这是结构性的红利，
// 不是"我们小心一点"）。
//
// ## 权限：0 个新键
//
// 4 条写路由**全部**挂 `mechops:governance:write`（**A-only**，roles.go 里
// D/S/V/F 都不持）。为什么不用 `alerts:list` 承载写：V（只读角色）持
// `alerts:list` —— 用读键承载写会让 V 获得"批准 AI 模型上线"的能力，而那正是
// 这把钥匙的全部意义（同 T-51 P0-3.1 为"V 能取走 CSV"专门开一个键的先例）。
//
// 为什么不新建 `mechops:ai:eval`（第 46 键）：键面 45 冻结，扩键要动 KeyCount × 5
// 处矩阵 + casbin 种子 + 126 条 p 行 + 9 处测试字面量，而 `governance:write`
// 的语义（"批准上线/下线"）与持有者（只 A）与评测台**完全一致**。
//
// 本层只做解析 / 转发 / 审计 / 409 的 details，一条业务判断都没有。
// ---------------------------------------------------------------------------

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// aiModelCode 取路径里的 model_code（ai-eval 的模型编码不是数字主键）。
//
// 空编码按 404 报（同 knowledgeCode 的理由）：把"拼错了模型名"报成 400 会让
// 调用方以为自己的请求体有问题，而它其实是路径。
func aiModelCode(r *http.Request) (string, error) {
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" {
		return "", notFoundErr("ai model")
	}
	return code, nil
}

// notFoundErr 是 handler 侧的 404（与 biz 的 notFound 同语义，避免跨包导出）。
func notFoundErr(what string) error {
	return &handlerNotFound{what: what}
}

// handlerNotFound 让空路径参数也走 404 而不是 500。
type handlerNotFound struct{ what string }

func (e *handlerNotFound) Error() string { return errs.ErrNotFound.Error() + ": " + e.what }
func (e *handlerNotFound) Is(target error) bool {
	return target == errs.ErrNotFound
}

// ---------------------------------------------------------------------------
// 金标集
// ---------------------------------------------------------------------------

// goldenCases  GET /v1/mechops/ai-eval/golden-cases
//
// 三份金标集的实测规模。**空库三份都 unverified（no_golden_set）**，绝不 pass。
func (h *Handler) goldenCases(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().GoldenCases(r.Context(), sc, biz.GoldenCasesQuery{
		Facet: strings.TrimSpace(r.URL.Query().Get("facet")),
	})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// importGoldenCases  POST /v1/mechops/ai-eval/golden-cases
//
// 幂等：同 case_id 重复 → skipped（不报错、不写第二行）。
func (h *Handler) importGoldenCases(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.GoldenImportInput
	if derr := decode(r, &in); derr != nil {
		writeErr(w, r, derr)
		return
	}
	out, err := h.svc.Domain().ImportGoldenCases(r.Context(), sc, in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsAIEvalGoldenImport, in.Facet, err, map[string]any{
			"facet": in.Facet,
			"items": len(in.Items),
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAIEvalGoldenImport, out.Facet, out.Facet, map[string]any{
		"facet":      out.Facet,
		"items":      len(in.Items),
		"written":    out.Written,
		"skipped":    out.Skipped,
		"duplicates": out.Duplicates,
		"next_seq":   out.NextSeq,
	})
	writeJSON(w, http.StatusCreated, out)
}

// ---------------------------------------------------------------------------
// 模型与闸门
// ---------------------------------------------------------------------------

// anomalyModels  GET /v1/mechops/ai-eval/models
//
// 每条模型带 `degraded`（§7.2 的显式标注）与 `gate`（能不能 promote / rollback、
// 卡在哪、凭什么）。
func (h *Handler) anomalyModels(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().AnomalyModels(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// moveModelStage  POST /v1/mechops/ai-eval/models/{code}/stage
//
// 五个动作：promote / rollback / demote / retire / evaluate。
//
// 门禁不满足 → **409**（`mechops.evidence_card_required` 或
// `mechops.stage_transition_invalid`），**不是 403** —— 调用方有权限，是状态不
// 满足。失败**也留审计**：409 的 details 只活在响应里，"谁试图在没有证据卡的
// 时候把模型推上线"必须能在日志里查到（审计在 auditmw、事务之外）。
func (h *Handler) moveModelStage(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, cerr := aiModelCode(r)
	if cerr != nil {
		writeErr(w, r, cerr)
		return
	}
	var in biz.ModelStageInput
	if derr := decode(r, &in); derr != nil {
		writeErr(w, r, derr)
		return
	}
	out, err := h.svc.Domain().MoveModelStage(r.Context(), sc, code, in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsAIEvalStage, code, err, map[string]any{
			"model_code":   code,
			"action":       in.Action,
			"reason":       in.Reason,
			"block_reason": blockReasonOf(err),
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAIEvalStage, code, out.ModelCode, map[string]any{
		"model_code":        code,
		"action":            out.Action,
		"stage_from":        out.From,
		"stage_to":          out.To,
		"enabled":           out.Enabled,
		"degraded":          out.Degraded,
		"degrade_reason":    out.DegradeReason,
		"took_ms":           out.TookMS,
		"readback_stage":    out.Readback.Stage,
		"readback_enabled":  out.Readback.Enabled,
		"already_in_target": out.AlreadyInTarget,
		"reason":            out.Reason,
	})
	writeJSON(w, http.StatusOK, out)
}

// blockReasonOf 从错误里取出 block_reason（没有就空串）。
//
// 审计的 payload 必带 facts：半年后要能回答"这次上线是被什么拦住的"。
func blockReasonOf(err error) string {
	var detailed interface {
		ErrorDetail() any
	}
	if !errors.As(err, &detailed) {
		return ""
	}
	switch d := detailed.ErrorDetail().(type) {
	case biz.EvidenceCardDetail:
		return d.BlockReason
	case biz.StageTransitionDetail:
		return d.Reason
	}
	return ""
}

// ---------------------------------------------------------------------------
// 证据卡
// ---------------------------------------------------------------------------

// issueEvidenceCard  POST /v1/mechops/ai-eval/models/{code}/evidence-cards
//
// 同一指纹再调 → **200 + idempotent:true（不写第二行）**；新卡 → 201。
func (h *Handler) issueEvidenceCard(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, cerr := aiModelCode(r)
	if cerr != nil {
		writeErr(w, r, cerr)
		return
	}
	var in biz.EvidenceCardInput
	if derr := decode(r, &in); derr != nil {
		writeErr(w, r, derr)
		return
	}
	out, err := h.svc.Domain().IssueEvidenceCard(r.Context(), sc, code, in)
	if err != nil {
		auditFailure(r, auditmodel.ActionMechopsAIEvalEvidenceCard, code, err, map[string]any{
			"model_code": code,
		})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsAIEvalEvidenceCard, code, code, map[string]any{
		"model_code":   code,
		"card_id":      out.CardID,
		"run_no":       out.RunNo,
		"fingerprint":  out.Fingerprint,
		"golden":       out.GoldenDigest,
		"written":      out.Written,
		"idempotent":   out.Idempotent,
		"card_verdict": out.Verdict,
		"self_signed":  out.SelfSigned,
	})
	status := http.StatusCreated
	if out.Idempotent {
		// 撞指纹：返回同一张卡，**不写第二行** —— "指标可复现"的机读化。
		status = http.StatusOK
	}
	writeJSON(w, status, out)
}

// evidenceCards  GET /v1/mechops/ai-eval/models/{code}/evidence-cards
//
// `?current_only=true` 只回当前有效的那一张（0 或 1 条）；`?limit=` 限条数。
func (h *Handler) evidenceCards(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	code, cerr := aiModelCode(r)
	if cerr != nil {
		writeErr(w, r, cerr)
		return
	}
	q := r.URL.Query()
	query := biz.EvidenceCardQuery{}
	if flag := svc.Bool(q.Get("current_only")); flag != nil {
		query.CurrentOnly = *flag
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 {
			writeErr(w, r, invalidErr("limit must be a positive integer"))
			return
		}
		query.Limit = n
	}
	view, err := h.svc.Domain().EvidenceCards(r.Context(), sc, code, query)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}
