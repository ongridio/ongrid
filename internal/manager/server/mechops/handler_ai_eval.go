package mechops

import (
	"net/http"
	"strconv"
	"strings"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）：两条**只读**报表端点
//
//	GET /v1/mechops/ai-eval/merge/shadow         @ mechops:alerts:list
//	GET /v1/mechops/ai-eval/root-cause/quality   @ mechops:diagnosis:list
//
// 这个 handler 没有业务规则：解析参数、转发给 Service、原样写出报表结构。
//
// ## 权限：**不新增任何键**（键面 45 冻结，本期一条都不销也不加）
//
// 两个键的持有者集合**完全相同**（A/D/S/V，roles.go 逐行核对），所以这次选择
// 不改变任何授权面，纯粹是语义归属：
//
//	merge/shadow      数据源是 alert_incidents 的设备级聚合，与 /alerts、
//	                  /symptoms、/symptoms/shadow 同源同敏感级 → alerts:list
//	root-cause/quality 质询的是 /diagnosis/root-causes 的输出 → diagnosis:list
//
// **F（现场技师）两者都没有** —— 正确：这是运维质量指标，不是现场动作入口。
//
// ⚠️ 已知欠账（D-1 的裁决）：`mechops:ai:eval` 这个键**不存在**（45 键里没有
// 任何 AI 相关键）。本期用上面两个既有键兜住。**T-48 开工前必须先定**"用一个
// 读键承载写端点"还是"扩第 46 个键"（动 KeyCount 45×5 矩阵 + casbin 种子 +
// TestKeySurfaceIsFortyFive）—— 那件事不在本任务里，但登记在这里，免得 T-48
// 到了现场才发现。
//
// ## 路径前缀用 /ai-eval/* 而不是 /diagnosis/*
//
// T-48 的评测台（金标集、离线跑批、证据卡、回退开关）需要 6~9 条端点，它们只能
// 挂在 /ai-eval/* 或 /knowledge/* 下。留一个语义正确的前缀给 T-48，比让它在
// /diagnosis/ 下开一堆评测端点好；`/diagnosis/root-causes/quality` 这种命名会
// 把"评测"和"诊断"混进同一个命名空间。
//
// ## 空结果不是 404
//
// 200 + 完整报表 + verdict=unverified / verdict_reason=no_samples（同 /symptoms
// 的立场：没有告警是正常状态，404 会把"还没有数据"逼成"加载失败"）。
// ---------------------------------------------------------------------------

// mergeShadow 是 GET /v1/mechops/ai-eval/merge/shadow。
func (h *Handler) mergeShadow(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseMergeShadowQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	report, err := h.svc.Domain().MergeShadowReport(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// rootCauseQuality 是 GET /v1/mechops/ai-eval/root-cause/quality。
func (h *Handler) rootCauseQuality(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseRootCauseQualityQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	view, err := h.svc.Domain().DiagnosisRootCauseQuality(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// parseMergeShadowQuery 复用 parseShadowQuery 的窗口解析（**不重写一套**）。
//
// 复用的三件事：`to > from`、跨度 ≤ 168h（超了 400）、fa_id 的整数校验。
// 三处校验必须有 —— 更长的窗口必然撞上 5 万行硬上限，截断后的比率有偏，
// 报错比给一个错的数字好。
//
// 顺带被校验的 `group_by` / `limit` 在本端点不适用（归并报表是整段消费的），
// 代价是一个本端点用不上的参数写错会 400。这个代价换的是"域里只有一套窗口
// 解析"，而两套一定会漂（漂了之后"为什么这个端点接受 8 天"没人答得上）。
func parseMergeShadowQuery(r *http.Request) (biz.MergeShadowQuery, error) {
	sq, err := parseShadowQuery(r)
	if err != nil {
		return biz.MergeShadowQuery{}, err
	}
	return biz.MergeShadowQuery{
		From:         sq.From,
		To:           sq.To,
		PreviewLimit: sq.PreviewLimit,
		FaID:         sq.FaID,
		SectionCode:  sq.SectionCode,
	}, nil
}

// parseRootCauseQualityQuery 解析质量报表的参数（窗口同样复用 parseShadowQuery）。
//
// `samples` 的上界**不在这里判**：真正的上界是 model 的
// `params.samples_per_run`（biz 侧按它夹）。handler 只挡"非正整数" —— 把上限
// 抄进 handler 会让"改上限要改两个地方"，而其中一个没有任何测试盯着。
func parseRootCauseQualityQuery(r *http.Request) (biz.RootCauseQualityQuery, error) {
	sq, err := parseShadowQuery(r)
	if err != nil {
		return biz.RootCauseQualityQuery{}, err
	}
	q := biz.RootCauseQualityQuery{From: sq.From, To: sq.To}
	if v := strings.TrimSpace(r.URL.Query().Get("samples")); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 1 {
			return q, invalidErr("samples must be a positive integer")
		}
		q.Samples = n
	}
	return q, nil
}
