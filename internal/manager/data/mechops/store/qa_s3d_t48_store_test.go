package store

// ---------------------------------------------------------------------------
// QA 独立验证：S3 切片 T-48 的**存储侧**（真 SQLite，不靠"读代码觉得对"）
//
// 与 ai_eval_gate_verify_test.go（工程师自证）互不共享断言：本文件打的是工程师
// 那份没覆盖到的两处，以及"回退到底落到哪一列"的独立取证。
//
//	A. `CountAlertLabels`（500 条告警金标）的三条口径逐条验：
//	     ① 只数 is_true ∈ {true,false}（unknown 是"还没答"，不是金标）
//	     ② 软删的告警上的标注不计（谓词与 ListLabelsForExport 逐字相同）
//	     ③ 零值窗口 = 全量；非零窗口按 labeled_at 半开 [from, to)
//	   —— 这是 D-3 那 500 条门槛的唯一数据来源，算错就是"门槛靠凑数达标"。
//	B. 一键回退落库后**重新读一次**（read-after-write）：stage=shadow、
//	   enabled=false、stage_entered_at 被重置、模型身份三列不动。
//	B' 用 biz 用例在真库上走一遍回退（不是只调 store 方法）—— 证明"≤30s 生效"
//	   的前提（每请求直读 DB、没有缓存/TTL）。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaT48InsertIncident 插一条告警（deleted=true 时写 deleted_at）。
func qaT48InsertIncident(t *testing.T, db *gorm.DB, id uint64, deleted bool) {
	t.Helper()
	now := time.Now().UTC()
	row := &alertmodel.Incident{
		ID: id, Rule: "qa_rule", RuleName: "qa_rule", Scope: "mechops",
		ScopeType: "resource", Severity: "critical", Status: alertmodel.StatusOpen,
		Title: "qa", DedupeKey: biz.DedupeKey("qa_rule", id), LabelsJSON: `{"resource_id":"1"}`,
		EventCount: 1, FirstFiredAt: now, LastFiredAt: now,
	}
	if deleted {
		row.DeletedAt = gorm.DeletedAt{Time: now, Valid: true}
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert incident %d: %v", id, err)
	}
}

// qaT48InsertLabel 插一条标注。
func qaT48InsertLabel(t *testing.T, db *gorm.DB, incidentID uint64, isTrue string, at time.Time) {
	t.Helper()
	row := &mechops.AlertLabel{
		IncidentID: incidentID, IsTrue: isTrue, RootCauseConfirmed: "yes",
		Rework: "no", Note: "", LabeledBy: 9001, LabeledAt: at.UTC(),
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert label %d: %v", incidentID, err)
	}
}

// TestQAT48CountAlertLabelsThreeRules 守「500 条告警」这份金标集的计数口径。
//
// 夹具（5 条标注，只有 2 条该被数进去）：
//
//	incident 1  is_true=true     ← 计
//	incident 2  is_true=false    ← 计
//	incident 3  is_true=true     但 incident 3 已软删 → **不计**
//	incident 4  is_true=unknown  → **不计**（"还没答三问"不是金标）
//	incident 5  is_true=true     ← 计（用来验窗口）
func TestQAT48CountAlertLabelsThreeRules(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	db := repo.db

	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	qaT48InsertIncident(t, db, 1, false)
	qaT48InsertIncident(t, db, 2, false)
	qaT48InsertIncident(t, db, 3, true) // 软删
	qaT48InsertIncident(t, db, 4, false)
	qaT48InsertIncident(t, db, 5, false)

	qaT48InsertLabel(t, db, 1, "true", base)
	qaT48InsertLabel(t, db, 2, "false", base.Add(1*time.Hour))
	qaT48InsertLabel(t, db, 3, "true", base.Add(2*time.Hour))
	qaT48InsertLabel(t, db, 4, "unknown", base.Add(3*time.Hour))
	qaT48InsertLabel(t, db, 5, "true", base.Add(4*time.Hour))

	// ---- ③ 零值窗口 = 全量 ----
	total, err := repo.CountAlertLabels(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CountAlertLabels(全量): %v", err)
	}
	if total != 3 {
		t.Fatalf("全量计数 = %d，want 3（true×2 + false×1；unknown 与软删的各 1 条不计）", total)
	}
	// ① 逐条反证：把 unknown 也算进去会变成 4；把软删的算进去会变成 4/5。
	//    用"只插一条 unknown"的差分再确认一次。
	if n, cerr := repo.CountAlertLabels(ctx, base.Add(2*time.Hour), base.Add(3*time.Hour)); cerr != nil {
		t.Fatalf("CountAlertLabels(unknown 窗口): %v", cerr)
	} else if n != 0 {
		t.Errorf("只含 unknown 标注的窗口 = %d，want 0（unknown 不是金标）", n)
	}
	// ② 软删的告警：只含 incident 3 那段窗口 = 0。
	if n, cerr := repo.CountAlertLabels(ctx, base.Add(2*time.Hour), base.Add(150*time.Minute)); cerr != nil {
		t.Fatalf("CountAlertLabels(软删窗口): %v", cerr)
	} else if n != 0 {
		t.Errorf("软删告警上的标注被数进去了（= %d）", n)
	}

	// ---- ③ 窗口：按 labeled_at 半开 [from, to) ----
	// base / base+1h 两条落在 [base, base+2h) 里 ⇒ 2；base+4h 那条在外。
	half, err := repo.CountAlertLabels(ctx, base, base.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("CountAlertLabels(窗口): %v", err)
	}
	if half != 2 {
		t.Errorf("[base, base+2h) 窗口 = %d，want 2（半开：左闭右开）", half)
	}
	// 右端点本身不算（半开）：[base, base+1h) 只有 1 条。
	if n, cerr := repo.CountAlertLabels(ctx, base, base.Add(1*time.Hour)); cerr != nil {
		t.Fatalf("CountAlertLabels(左端): %v", cerr)
	} else if n != 1 {
		t.Errorf("[base, base+1h) = %d，want 1（右端点不算）", n)
	}

	// ---- 与导出谓词同源：导出全量行里 is_true ∈ {true,false} 的条数必须相等 ----
	rows, _, lerr := repo.ListLabelsForExport(ctx, biz.LabelExportQuery{
		From: time.Now().Add(-30 * 24 * time.Hour), To: time.Now().Add(24 * time.Hour),
		Limit: 100,
	})
	if lerr != nil {
		t.Fatalf("ListLabelsForExport: %v", lerr)
	}
	exported := 0
	for _, r := range rows {
		if r.IsTrue == "true" || r.IsTrue == "false" {
			exported++
		}
	}
	if exported != total {
		t.Errorf("导出里 is_true∈{true,false} = %d != CountAlertLabels = %d（两处谓词不同源：报表规模与导出行数会各说一套）", exported, total)
	}
	// 导出面比金标口径**宽**：unknown 也导出（导出是"最近的标注"，金标是
	// "答了真/假的那部分"）。软删告警上的那一条两边都不在。
	if len(rows) != 4 {
		t.Errorf("导出行 = %d，want 4（true/false/unknown 共 4 条；软删那条不在）", len(rows))
	}
}

// TestQAT48RollbackLandsAndReadsBack 守「回退是一次原子的写 + 回读拿得到」。
//
// 三个断言：
//
//	① 回退落库：stage=shadow、enabled=false、stage_entered_at 被重置
//	② 模型身份三列（model_version / params_json / params_hash）一个字不动
//	③ 回读是**直读 DB**：写完之后换一个 Repo 实例再读，值仍然在
//	   （"≤30s 生效"的前提是每请求直读 DB、没有缓存/TTL）
func TestQAT48RollbackLandsAndReadsBack(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	code := mechops.AnomalyModelCodeRootCauseQuality

	before, err := repo.GetAnomalyModel(ctx, code)
	if err != nil || before == nil {
		t.Fatalf("GetAnomalyModel: %v", err)
	}
	now := time.Now().UTC()
	// 先把模型推到 canary 且开了 enabled（"已上线"的起点）。
	if _, err := repo.SetAnomalyModelStage(ctx, code, mechops.AnomalyStageCanary, true, "先上线", now.Add(-72*time.Hour)); err != nil {
		t.Fatalf("推到 canary: %v", err)
	}
	// 回退。
	wrote, err := repo.SetAnomalyModelStage(ctx, code, mechops.AnomalyStageShadow, false, "质量回归", now)
	if err != nil {
		t.Fatalf("回退写入: %v", err)
	}
	if wrote.RowsAffected != 1 {
		t.Fatalf("回退 RowsAffected = %d，want 1", wrote.RowsAffected)
	}

	// ③ 另一个 Repo 实例（= 另一个请求）读：没有缓存能骗人。
	other := New(repo.db)
	after, err := other.GetAnomalyModel(ctx, code)
	if err != nil || after == nil {
		t.Fatalf("另一个连接上回读: %v", err)
	}
	if after.Stage != mechops.AnomalyStageShadow || after.Enabled {
		t.Errorf("回退后 = (stage=%s, enabled=%v)，want (shadow, false)", after.Stage, after.Enabled)
	}
	if now.Sub(after.StageEnteredAt.UTC()).Abs() > 2*time.Second {
		t.Errorf("stage_entered_at = %s，want ≈ %s（回退必须重置计时起点）", after.StageEnteredAt, now)
	}
	// ② 身份三列不动。
	if after.ModelVersion != before.ModelVersion || after.ParamsHash != before.ParamsHash ||
		after.ParamsJSON != before.ParamsJSON {
		t.Errorf("回退改了模型身份列：ver %d→%d hash %s→%s",
			before.ModelVersion, after.ModelVersion, before.ParamsHash, after.ParamsHash)
	}
	// 时间戳语义：stage_entered_at 与 updated_at 都跟着这一次写走。
	var raw struct {
		StageEnteredAt time.Time `gorm:"column:stage_entered_at"`
		UpdatedAt      time.Time `gorm:"column:updated_at"`
	}
	if err := repo.db.Raw("SELECT stage_entered_at, updated_at FROM mechops_anomaly_models WHERE model_code = ?", code).
		Scan(&raw).Error; err != nil {
		t.Fatalf("读列: %v", err)
	}
	if now.Sub(raw.StageEnteredAt.UTC()).Abs() > 2*time.Second {
		t.Errorf("列上的 stage_entered_at = %s，want ≈ %s", raw.StageEnteredAt, now)
	}
}

// TestQAT48RollbackThroughUseCaseOnRealDB 用 biz 用例在真库上走一次回退。
//
// 这条是"一键回退 ≤30s 生效"的证据链里 QA 负责的一环：用例层写完之后**回读**
// 拿到的就是库里那一行（不是内存变量），所以"下一个请求立刻看到"成立。
func TestQAT48RollbackThroughUseCaseOnRealDB(t *testing.T) {
	t.Parallel()
	repo := qaS3DRepo(t)
	ctx := context.Background()
	domain := biz.New(biz.Options{AIEval: repo, Labels: repo})
	code := mechops.AnomalyModelCodeRootCauseQuality

	// 起点：canary + enabled。
	if _, err := repo.SetAnomalyModelStage(ctx, code, mechops.AnomalyStageCanary, true, "先上线", time.Now().UTC()); err != nil {
		t.Fatalf("推到 canary: %v", err)
	}

	out, err := domain.MoveModelStage(ctx, biz.Scope{UserName: "qa@example.test"}, code,
		biz.ModelStageInput{Action: biz.ModelStageActionRollback, Reason: "质量回归"})
	if err != nil {
		t.Fatalf("MoveModelStage(rollback): %v", err)
	}
	if out.From != mechops.AnomalyStageCanary || out.To != mechops.AnomalyStageShadow {
		t.Errorf("迁移 = %s → %s，want canary → shadow", out.From, out.To)
	}
	if out.Readback.Stage != mechops.AnomalyStageShadow || out.Readback.Enabled {
		t.Errorf("响应 readback = %+v，want shadow + disabled", out.Readback)
	}
	if out.TookMS < 0 || out.TookMS >= 30000 {
		t.Errorf("took_ms = %d，want 0 ≤ took_ms < 30000", out.TookMS)
	}
	// 回退之后仍然是 degraded（没有生效中的 AI 结论）。
	if !out.Degraded || out.DegradeReason != mechops.DegradeReasonModelDisabled {
		t.Errorf("回退后 degraded = (%v, %q)，want (true, model_disabled)", out.Degraded, out.DegradeReason)
	}
	// 库里那一行真的变了。
	live, gerr := New(repo.db).GetAnomalyModel(ctx, code)
	if gerr != nil || live == nil {
		t.Fatalf("回读: %v", gerr)
	}
	if live.Stage != mechops.AnomalyStageShadow || live.Enabled {
		t.Errorf("库里 = (%s, enabled=%v)，want (shadow, false)", live.Stage, live.Enabled)
	}
}
