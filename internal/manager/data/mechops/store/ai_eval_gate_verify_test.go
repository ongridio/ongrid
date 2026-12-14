package store

// ---------------------------------------------------------------------------
// T-48 数据层验证（真库）
//
// 四件事（都在真 SQLite 上跑，不靠"读代码觉得对"）：
//
//	A. 金标/证据卡的写入是**幂等**的（撞 uk_anomaly_result 不写第二行）
//	B. `model_id = 0` 的问答金标**不被 CountEvalCases 看见**（INNER JOIN 的红利）
//	C. `SetAnomalyModelStage` 只写四列（stage / enabled / stage_entered_at /
//	   updated_at），不动 params_*、不动 model_version；回读拿得到新值
//	D. **只有评测台的两条端点能写 eval**（结构断言）：
//	     调 MergeShadowOnce + RootCauseQualityOnce → eval / eval_case 共 0 行
//	     调 ImportGoldenCases(2 条)              → 'eval' 行 = 2 且属于评测台
//	     调 IssueEvidenceCard                    → 'eval_case' 行 = 1
//	   把 T-47 那句"产品路径不存在能写 eval 的函数"从**注释**变成**测试**。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// countAnomalyRows 直接读库数（断言的是列里真实的值，不是某一层投影）。
func countAnomalyRows(t *testing.T, r *Repo, subjectType string) int {
	t.Helper()
	var n int64
	if err := r.db.Model(&mechops.AnomalyResult{}).
		Where("subject_type = ?", subjectType).Count(&n).Error; err != nil {
		t.Fatalf("count %s: %v", subjectType, err)
	}
	return int(n)
}

// TestT48InsertAnomalyResultsIsIdempotent 守幂等写（撞唯一键不写第二行）。
func TestT48InsertAnomalyResultsIsIdempotent(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	models, err := repo.ListAnomalyModels(ctx, "")
	if err != nil || len(models) != 2 {
		t.Fatalf("ListAnomalyModels: %v (%d)", err, len(models))
	}
	row := mechops.AnomalyResult{
		ModelID: models[1].ID, ModelVersion: models[1].ModelVersion,
		SubjectType: mechops.AnomalySubjectEval, SubjectID: 41,
		Verdict: mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples,
		PayloadJSON: `{"case_id":41}`, RanAt: time.Now(),
	}
	if n, ierr := repo.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row}); ierr != nil || n != 1 {
		t.Fatalf("首次写入 = (%d, %v)，want 1", n, ierr)
	}
	if n, ierr := repo.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row}); ierr != nil || n != 0 {
		t.Fatalf("重放 = (%d, %v)，want 0（撞唯一键不得写第二行）", n, ierr)
	}
	if got := countAnomalyRows(t, repo, mechops.AnomalySubjectEval); got != 1 {
		t.Fatalf("eval 行 = %d，want 1", got)
	}
}

// TestT48UnattributedEvalCasesAreInvisibleToCountEvalCases 守 model_id=0 的红利。
func TestT48UnattributedEvalCasesAreInvisibleToCountEvalCases(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	rows := make([]mechops.AnomalyResult, 0, 3)
	for i := 1; i <= 3; i++ {
		rows = append(rows, mechops.AnomalyResult{
			ModelID: 0, ModelVersion: 0, SubjectType: mechops.AnomalySubjectEval,
			SubjectID: uint64(i), Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoSamples,
			PayloadJSON:   `{"case_id":1,"facet":"knowledge_qa"}`, RanAt: time.Now(),
		})
	}
	if n, err := repo.InsertAnomalyResults(ctx, rows); err != nil || n != 3 {
		t.Fatalf("写入问答金标 = (%d, %v)，want 3", n, err)
	}
	// CountEvalCases 走 JOIN mechops_anomaly_models ON m.id = r.model_id ⇒ 看不见
	for _, kind := range []string{mechops.AnomalyKindRootCause, mechops.AnomalyKindMerge} {
		if n, err := repo.CountEvalCases(ctx, kind); err != nil || n != 0 {
			t.Errorf("CountEvalCases(%s) = (%d, %v)，want 0（model_id=0 不进任何 kind 的分母）", kind, n, err)
		}
	}
	if n, err := repo.CountUnattributedEvalCases(ctx, mechops.AnomalySubjectEval); err != nil || n != 3 {
		t.Errorf("CountUnattributedEvalCases = (%d, %v)，want 3", n, err)
	}
	// 按 subject_type 分别读：eval 只有这 3 行，eval_case 是 0 行（不混读）
	got, err := repo.ListAnomalyResultsByModel(ctx, 0, mechops.AnomalySubjectEval, 100)
	if err != nil || len(got) != 3 {
		t.Errorf("ListAnomalyResultsByModel(0, eval) = (%d, %v)，want 3", len(got), err)
	}
	cards, err := repo.ListAnomalyResultsByModel(ctx, 0, mechops.AnomalySubjectEvalCase, 100)
	if err != nil || len(cards) != 0 {
		t.Errorf("ListAnomalyResultsByModel(0, eval_case) = (%d, %v)，want 0", len(cards), err)
	}
}

// TestT48SetAnomalyModelStageWritesExactlyFourColumns 守"只写四列"。
func TestT48SetAnomalyModelStageWritesExactlyFourColumns(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	before, err := repo.GetAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
	if err != nil || before == nil {
		t.Fatalf("GetAnomalyModel: %v", err)
	}
	now := time.Now().UTC()
	wrote, err := repo.SetAnomalyModelStage(ctx, before.ModelCode, mechops.AnomalyStageCanary, false, "因为质量回归", now)
	if err != nil {
		t.Fatalf("SetAnomalyModelStage: %v", err)
	}
	if wrote.RowsAffected != 1 {
		t.Fatalf("RowsAffected = %d，want 1", wrote.RowsAffected)
	}

	after, err := repo.GetAnomalyModel(ctx, before.ModelCode)
	if err != nil || after == nil {
		t.Fatalf("回读: %v", err)
	}
	if after.Stage != mechops.AnomalyStageCanary || after.Enabled {
		t.Errorf("回读 = (stage=%s, enabled=%v)，want (canary, false)", after.Stage, after.Enabled)
	}
	if now.Sub(after.StageEnteredAt.UTC()).Abs() > time.Second {
		t.Errorf("stage_entered_at = %s，want ≈ %s（回退/上线都从这一刻重新计时）",
			after.StageEnteredAt, now)
	}
	// 三个"参数身份"列一个字都不动（改参数是另一条路径）
	if after.ModelVersion != before.ModelVersion || after.ParamsJSON != before.ParamsJSON ||
		after.ParamsHash != before.ParamsHash {
		t.Errorf("params_* 被改了：before=%d/%s after=%d/%s",
			before.ModelVersion, before.ParamsHash, after.ModelVersion, after.ParamsHash)
	}
	// 不存在的模型 → RowsAffected 0（调用方据此报 404，不假装成功）
	missing, err := repo.SetAnomalyModelStage(ctx, "nope.v1", mechops.AnomalyStageShadow, true, "x", now)
	if err != nil {
		t.Fatalf("不存在的模型: %v", err)
	}
	if missing.RowsAffected != 0 {
		t.Errorf("不存在的模型 RowsAffected = %d，want 0", missing.RowsAffected)
	}
}

// TestT48OnlyTheGateEndpointsCanWriteEval 是 §八-6 的结构断言（把注释变成测试）。
//
// 三步：
//
//	① 调两个 worker（MergeShadowOnce + RootCauseQualityOnce）→ eval / eval_case 共 0 行
//	② 调 ImportGoldenCases(2 条)                                → 'eval' 行 = 2，且只属于评测台
//	③ 调 IssueEvidenceCard                                      → 'eval_case' 行 = 1
//
// 这条断言的措辞是「**只有评测台两个端点能写 eval**」，而不是「没有任何路径能写
// eval」—— T-48 之后后者已经不成立，而把前者写下来才能继续拦住"顺手再加一个写
// eval 的地方"。
func TestT48OnlyTheGateEndpointsCanWriteEval(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	domain := biz.New(biz.Options{AIEval: repo, Labels: repo})
	now := time.Now()

	// ---- ① 两个 worker：产品路径写不出 eval / eval_case ----
	if _, err := domain.MergeShadowOnce(ctx, now); err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if _, err := domain.RootCauseQualityOnce(ctx, now); err != nil {
		t.Fatalf("RootCauseQualityOnce: %v", err)
	}
	if n := countAnomalyRows(t, repo, mechops.AnomalySubjectEval); n != 0 {
		t.Fatalf("两个 worker 之后 eval 行 = %d，want 0", n)
	}
	if n := countAnomalyRows(t, repo, mechops.AnomalySubjectEvalCase); n != 0 {
		t.Fatalf("两个 worker 之后 eval_case 行 = %d，want 0", n)
	}

	// ---- ② 评测台的录金标端点：写 2 行 eval ----
	in := biz.GoldenImportInput{
		Facet: mechops.GoldenFacetRootCauseCases,
		Items: []mechops.GoldenImportItem{
			{CaseID: 1, IncidentID: 9001, ResourceID: 7001, FaultCode: "FAULT_POWER_OFF",
				ScoringVersion: "rc-v1"},
			{CaseID: 2, IncidentID: 9002, ResourceID: 7002, FaultCode: "FAULT_POWER_OFF",
				ScoringVersion: "rc-v1"},
		},
	}
	out, err := domain.ImportGoldenCases(ctx, biz.Scope{UserName: "admin@example.test"}, in)
	if err != nil {
		t.Fatalf("ImportGoldenCases: %v", err)
	}
	if out.Written != 2 {
		t.Fatalf("ImportGoldenCases written = %d，want 2", out.Written)
	}
	if n := countAnomalyRows(t, repo, mechops.AnomalySubjectEval); n != 2 {
		t.Fatalf("录金标之后 eval 行 = %d，want 2", n)
	}
	// 这 2 行只属于评测台：都挂在 rootcause 模型上、verdict 是 unverified/no_samples
	model, merr := repo.GetAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
	if merr != nil || model == nil {
		t.Fatalf("GetAnomalyModel: %v", merr)
	}
	rows, _, err := repo.ListAnomalyResults(ctx, biz.AnomalyResultQuery{
		ModelID: model.ID, SubjectType: mechops.AnomalySubjectEval, Limit: 100,
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListAnomalyResults(eval) = (%d, %v)，want 2", len(rows), err)
	}
	for _, r := range rows {
		if r.Verdict != mechops.VerdictUnverified || r.VerdictReason != mechops.VerdictReasonNoSamples {
			t.Errorf("金标行 = (%s, %s)，want (unverified, no_samples)", r.Verdict, r.VerdictReason)
		}
		if r.Score != nil {
			t.Errorf("金标行 score 非空（= %d）", *r.Score)
		}
	}

	// ---- ③ 评测台的出卡端点：写 1 行 eval_case ----
	card, err := domain.IssueEvidenceCard(ctx, biz.Scope{UserName: "admin@example.test"},
		mechops.AnomalyModelCodeRootCauseQuality, biz.EvidenceCardInput{
			Owner:          "admin@example.test",
			ReviewDueAt:    now.Add(30 * 24 * time.Hour),
			RollbackRecipe: "POST /v1/mechops/ai-eval/models/rootcause.quality.v1/stage {\"action\":\"rollback\"}",
		})
	if err != nil {
		t.Fatalf("IssueEvidenceCard: %v", err)
	}
	if card.Written != 1 {
		t.Fatalf("出卡 written = %d，want 1", card.Written)
	}
	if n := countAnomalyRows(t, repo, mechops.AnomalySubjectEvalCase); n != 1 {
		t.Fatalf("出卡之后 eval_case 行 = %d，want 1", n)
	}
	// 再出一次（同指纹）⇒ 还是 1 行（幂等，不写第二张卡）
	again, err := domain.IssueEvidenceCard(ctx, biz.Scope{UserName: "admin@example.test"},
		mechops.AnomalyModelCodeRootCauseQuality, biz.EvidenceCardInput{
			Owner:          "admin@example.test",
			ReviewDueAt:    now.Add(30 * 24 * time.Hour),
			RollbackRecipe: "POST /v1/mechops/ai-eval/models/rootcause.quality.v1/stage {\"action\":\"rollback\"}",
		})
	if err != nil {
		t.Fatalf("重跑 IssueEvidenceCard: %v", err)
	}
	if !again.Idempotent {
		t.Error("同指纹第二次出卡不是幂等")
	}
	if n := countAnomalyRows(t, repo, mechops.AnomalySubjectEvalCase); n != 1 {
		t.Fatalf("重跑之后 eval_case 行 = %d，want 1（不得写第二张卡）", n)
	}
}
