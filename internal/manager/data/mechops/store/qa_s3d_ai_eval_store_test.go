package store

// ---------------------------------------------------------------------------
// QA 独立验证：S3 诊断线（T-46 / T-47）的**存储侧**（第 40/41 张表）
//
// 与 ai_eval_verify_test.go（工程师自证）互不共享断言与替身：本文件用的是
// QA 自己写的 SQL/反射判别式。只复用本期之前就有的库夹具
// （newIsolatedDB / newLedgerDB / seedFaMember / insertShadowIncident /
// insertShadowScope）。
//
// 六个验点：
//
//	A. 表数 41（39→41），两张新表都**没有 delete_marker**
//	B. 种子**只有 shadow**：本期没有任何 canary/active 行；重启/重迁移都不重置
//	   stage_entered_at（"影子 2 周"的计时起点）
//	C. 结果表**真的 append-only**：二次写同一 (model, subject) 得 written=0，
//	   且既有行的 payload / score / verdict / ran_at **逐列不变**
//	D. 存储层的告警输入谓词**只有一处定义**（applyDeviceIncidentScope），
//	   ScanShadow 与 ScanMergeInput 都走它 —— 症状行（scope_type='fa'）进不了输入
//	E. 产品库没有金标集（CountEvalCases == 0），两张 *_day 行不会把它变成 1
//	F. 端口/实现里没有 Update / Delete（反射枚举 *Repo 的 Anomaly 方法）
// ---------------------------------------------------------------------------

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// qaS3DRepo 建一个隔离库 + Migrate（seed=false：模型种子被无条件种下）。
func qaS3DRepo(t *testing.T) *Repo {
	t.Helper()
	db := newLedgerDB(t)
	return New(db)
}

// ---------------------------------------------------------------------------
// A. 表数 41 / 无 delete_marker
// ---------------------------------------------------------------------------

func TestQAS3DTableCountIs41(t *testing.T) {
	t.Parallel()
	if got := TableCount(); got != 45 {
		t.Fatalf("TableCount() = %d，want 45（… FR-703 第 42、FR-905 第 43、FR-109 第 44/45）", got)
	}
	if mechopsTableCount != len(allModels()) {
		t.Fatalf("mechopsTableCount = %d != len(allModels()) = %d",
			mechopsTableCount, len(allModels()))
	}
	db := newLedgerDB(t)
	var tables []string
	if err := db.Raw(`SELECT name FROM sqlite_master
		WHERE type = 'table' AND name LIKE 'mechops\_%' ESCAPE '\'`).Scan(&tables).Error; err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 45 {
		t.Fatalf("库里 mechops_ 表 = %d 张，want 45（allModels 与常量必须同数）", len(tables))
	}
	names := map[string]bool{}
	for _, n := range tables {
		names[n] = true
	}
	for _, must := range []string{"mechops_anomaly_models", "mechops_anomaly_results"} {
		if !names[must] {
			t.Errorf("缺表 %s", must)
		}
	}
}

func TestQAS3DAnomalyTablesHaveNoDeleteMarker(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	for _, table := range []string{"mechops_anomaly_models", "mechops_anomaly_results"} {
		type colRow struct {
			Name string `gorm:"column:name"`
		}
		var cols []colRow
		if err := db.Raw("PRAGMA table_info('" + table + "')").Scan(&cols).Error; err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", table, err)
		}
		if len(cols) == 0 {
			t.Fatalf("%s 不存在", table)
		}
		for _, c := range cols {
			if c.Name == "delete_marker" {
				t.Errorf("%s 有 delete_marker —— 这两张表没有删除动作（结果表 append-only、"+
					"模型表终态是 retired）", table)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// B. 种子只有 shadow；重迁移不重置 stage_entered_at
// ---------------------------------------------------------------------------

func TestQAS3DSeedsAreShadowOnly(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	models, err := r.ListAnomalyModels(context.Background(), "")
	if err != nil {
		t.Fatalf("ListAnomalyModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("模型行 = %d 条，want 2（merge / rootcause 各一条）", len(models))
	}
	seen := map[string]bool{}
	for _, m := range models {
		seen[m.ModelCode] = true
		if m.Stage != mechops.AnomalyStageShadow {
			t.Errorf("%s 的 stage = %q，want shadow（D-4：本期只交付影子通道）", m.ModelCode, m.Stage)
		}
		if m.Stage == mechops.AnomalyStageCanary || m.Stage == mechops.AnomalyStageActive {
			t.Errorf("%s 处于 %q —— 本期不该有任何 canary/active 行", m.ModelCode, m.Stage)
		}
		if !m.Enabled {
			t.Errorf("%s enabled = false，want true", m.ModelCode)
		}
		if m.ParamsHash == "" {
			t.Errorf("%s 的 params_hash 为空 —— 参数不可复现", m.ModelCode)
		}
		if m.ModelVersion != 1 {
			t.Errorf("%s 的 model_version = %d，want 1", m.ModelCode, m.ModelVersion)
		}
		if m.StageEnteredAt.IsZero() {
			t.Errorf("%s 的 stage_entered_at 为零值 —— 「影子 2 周」没有计时起点", m.ModelCode)
		}
		// params_json 能解出来，且 hash 与内容一致（复算的前提）。
		switch m.Kind {
		case mechops.AnomalyKindMerge:
			p := m.MergeParams()
			if p.Hash() != m.ParamsHash {
				t.Errorf("%s params_hash 与 params_json 不一致", m.ModelCode)
			}
			if p.WindowSeconds != mechops.DefaultMergeWindowSeconds ||
				p.MinSimBP != mechops.DefaultMergeMinSimBP ||
				p.MaxClusterCodes != mechops.DefaultMergeMaxClusterCodes {
				t.Errorf("%s 的参数不是缺省值：%+v", m.ModelCode, p)
			}
		case mechops.AnomalyKindRootCause:
			q := m.QualityParams()
			if q.Hash() != m.ParamsHash {
				t.Errorf("%s params_hash 与 params_json 不一致", m.ModelCode)
			}
			if q.TargetTop5BP != mechops.DefaultQualityTargetTop5BP {
				t.Errorf("%s target_top5_bp = %d，want %d",
					m.ModelCode, q.TargetTop5BP, mechops.DefaultQualityTargetTop5BP)
			}
		}
	}
	for _, code := range []string{mechops.AnomalyModelCodeMerge, mechops.AnomalyModelCodeRootCauseQuality} {
		if !seen[code] {
			t.Errorf("缺模型种子 %s", code)
		}
	}
}

// TestQAS3DRemigrateNeverResetsShadowClock 守「影子 2 周」的计时起点不可重算。
//
// 做法：把 stage_entered_at 改成 30 天前、enabled=false、params_json 改成运维
// 手改的值 → 再跑一次 Migrate（等价于重启/重部署）→ 三列都必须**原样不动**。
func TestQAS3DRemigrateNeverResetsShadowClock(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	r := New(db)
	ctx := context.Background()

	models, err := r.ListAnomalyModels(ctx, mechops.AnomalyKindMerge)
	if err != nil || len(models) != 1 {
		t.Fatalf("ListAnomalyModels: %v (%d 条)", err, len(models))
	}
	oldClock := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	tuned := `{"window_seconds":900,"min_sim_bp":700,"max_cluster_codes":3}`
	if err := db.Table("mechops_anomaly_models").Where("model_code = ?", models[0].ModelCode).
		Updates(map[string]any{
			"stage_entered_at": oldClock,
			"enabled":          false,
			"params_json":      tuned,
		}).Error; err != nil {
		t.Fatalf("手动改模型行: %v", err)
	}

	// 再迁移两次（重启/重部署的等价物）。
	for i := 0; i < 2; i++ {
		if err := Migrate(db, false); err != nil {
			t.Fatalf("第 %d 次重迁移: %v", i+1, err)
		}
	}

	after, err := r.GetAnomalyModel(ctx, models[0].ModelCode)
	if err != nil || after == nil {
		t.Fatalf("GetAnomalyModel: %v", err)
	}
	if !after.StageEnteredAt.Equal(oldClock) {
		t.Fatalf("stage_entered_at 被重置：%v → %v（影子 2 周被清零）",
			oldClock, after.StageEnteredAt)
	}
	if after.Enabled {
		t.Fatal("enabled 被运维关掉后又变回 true —— 重迁移改了运维的值")
	}
	if after.ParamsJSON != tuned {
		t.Fatalf("params_json 被覆盖：%q → %q", tuned, after.ParamsJSON)
	}
	if after.Stage != mechops.AnomalyStageShadow {
		t.Fatalf("stage = %q，want shadow", after.Stage)
	}
}

// ---------------------------------------------------------------------------
// C. 结果表 append-only
// ---------------------------------------------------------------------------

func TestQAS3DResultIsAppendOnlyAndNeverOverwritten(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	ctx := context.Background()
	models, err := r.ListAnomalyModels(ctx, mechops.AnomalyKindMerge)
	if err != nil || len(models) != 1 {
		t.Fatalf("ListAnomalyModels: %v", err)
	}
	modelID := models[0].ID
	subject := uint64(1765500000)
	ranAt := time.Date(2026, 12, 12, 1, 2, 3, 0, time.Local)

	score := 833
	first := mechops.AnomalyResult{
		ModelID: modelID, ModelVersion: 1,
		SubjectType: mechops.AnomalySubjectMergeDay, SubjectID: subject,
		Score: &score, Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK,
		PayloadJSON: `{"counts":{"incidents":6}}`, RanAt: ranAt,
	}
	n, err := r.InsertAnomalyResults(ctx, []mechops.AnomalyResult{first})
	if err != nil || n != 1 {
		t.Fatalf("首写 = (%d, %v)，want (1, nil)", n, err)
	}

	// 第二次用**不同的数**写同一个 (model, subject) → 必须被忽略。
	other := 999
	second := first
	second.Score = &other
	second.Verdict = mechops.VerdictUnverified
	second.VerdictReason = mechops.VerdictReasonNoSamples
	second.PayloadJSON = `{"counts":{"incidents":999}}`
	second.RanAt = ranAt.Add(72 * time.Hour)
	n2, err := r.InsertAnomalyResults(ctx, []mechops.AnomalyResult{second})
	if err != nil {
		t.Fatalf("二写: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("二写 written = %d，want 0（ON CONFLICT DO NOTHING）", n2)
	}

	var rows int64
	if err := r.db.Table("mechops_anomaly_results").Count(&rows).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Fatalf("结果行 = %d，want 1（append-only：一个 subject 只会有一行）", rows)
	}
	got, err := r.GetAnomalyResult(ctx, modelID, mechops.AnomalySubjectMergeDay, subject)
	if err != nil || got == nil {
		t.Fatalf("GetAnomalyResult: %v", err)
	}
	if got.PayloadJSON != first.PayloadJSON {
		t.Fatalf("既有行的 payload 被覆盖：%q → %q", first.PayloadJSON, got.PayloadJSON)
	}
	if got.Score == nil || *got.Score != 833 {
		t.Fatalf("既有行的 score 被覆盖：%v", got.Score)
	}
	if got.Verdict != mechops.VerdictPass || got.VerdictReason != mechops.VerdictReasonOK {
		t.Fatalf("既有行的 verdict 被覆盖：%s/%s", got.Verdict, got.VerdictReason)
	}
	if !got.RanAt.Equal(ranAt) {
		t.Fatalf("既有行的 ran_at 被覆盖：%v → %v", ranAt, got.RanAt)
	}
}

// ---------------------------------------------------------------------------
// D. 谓词只有一处定义，且症状行进不了输入
// ---------------------------------------------------------------------------

// TestQAS3DSinglePredicateDefinition 是源码级守卫：AI 评测这条链的输入谓词
// **一处都不手写**，全部走 applyDeviceIncidentScope。
//
// 为什么不是"整个 store 包只有一处 i.scope"：包里另有 9 处（告警查询/标注/
// 症状写侧等，都是本期之前就有的）。要守的是**本次新增的读路径**与 T-18 同源：
//
//	ai_eval.go   零条手写的 scope / scope_type 谓词，且调 applyDeviceIncidentScope 一次
//	symptom.go   COALESCE(i.scope_type 只出现一次（在 applyDeviceIncidentScope 里），
//	             ScanShadow 也调它
func TestQAS3DSinglePredicateDefinition(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	aiEval := read("ai_eval.go")
	codeOnly := qaS3DStripComments(aiEval)
	for _, handWritten := range []string{"i.scope = ?", "scope_type", "deleted_at IS NULL"} {
		if strings.Contains(codeOnly, handWritten) {
			t.Errorf("ai_eval.go 里手写了谓词 %q —— 必须走 applyDeviceIncidentScope", handWritten)
		}
	}
	if n := strings.Count(aiEval, "applyDeviceIncidentScope("); n != 1 {
		t.Errorf("ai_eval.go 里 applyDeviceIncidentScope 调用 = %d，want 1（ScanMergeInput）", n)
	}

	sym := read("symptom.go")
	if n := strings.Count(sym, "COALESCE(i.scope_type"); n != 1 {
		t.Errorf("symptom.go 里 COALESCE(i.scope_type 出现 %d 次，want 1（唯一出处 = applyDeviceIncidentScope）", n)
	}
	if n := strings.Count(sym, "applyDeviceIncidentScope("); n != 2 {
		t.Errorf("symptom.go 里 applyDeviceIncidentScope 出现 %d 次，want 2（1 定义 + ScanShadow 调用）", n)
	}

	// 全包合计：1 次定义 + 2 次调用。
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	callSites := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		callSites += strings.Count(read(name), "applyDeviceIncidentScope(")
	}
	if callSites != 3 {
		t.Fatalf("applyDeviceIncidentScope 在 store 包出现 %d 次，want 3（1 定义 + ScanShadow + ScanMergeInput）", callSites)
	}
}

// qaS3DStripComments 去掉整行注释（谓词检查只看代码，不看注释里引用的原文）。
func qaS3DStripComments(src string) string {
	keep := make([]string, 0, 64)
	for _, ln := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "//") {
			continue
		}
		keep = append(keep, ln)
	}
	return strings.Join(keep, "\n")
}

// TestQAS3DSymptomRowsNeverEnterMergeInput 是行为级守卫（配上面那条源码守卫）。
func TestQAS3DSymptomRowsNeverEnterMergeInput(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	db := r.db
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)

	seedFaMember(t, db, 61, 6101, true)
	insertShadowIncident(t, db, 601, "mechops_server_unreachable", ptrU64(61), biz.FaultFamilyUnreachable, base)
	insertShadowScope(t, db, 601, 6101, "S01", "dom:1", "P1")
	// 症状行：scope_type='fa'（T-18 的产出，不是输入）。
	insertShadowIncident(t, db, 602, biz.SymptomRuleKey, ptrU64(61), biz.FaultFamilyUnreachable, base)
	if err := db.Exec(`UPDATE alert_incidents SET scope_type = ? WHERE id = ?`,
		biz.SymptomScopeTypeFA, 602).Error; err != nil {
		t.Fatalf("mark symptom row: %v", err)
	}
	insertShadowScope(t, db, 602, 6101, "S01", "dom:1", "P1")
	// 第三条：软删的行（deleted_at 非空）同样不是输入。
	insertShadowIncident(t, db, 603, "mechops_server_unreachable", ptrU64(61), biz.FaultFamilyUnreachable, base)
	if err := db.Exec(`UPDATE alert_incidents SET deleted_at = ? WHERE id = ?`, base, 603).Error; err != nil {
		t.Fatalf("soft delete row: %v", err)
	}
	insertShadowScope(t, db, 603, 6101, "S01", "dom:1", "P1")

	rows, _, err := r.ScanMergeInput(ctx, biz.MergeScanQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanMergeInput: %v", err)
	}
	if len(rows) != 1 || rows[0].IncidentID != 601 {
		ids := make([]uint64, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.IncidentID)
		}
		t.Fatalf("归并输入 = %v，want 只有 [601]（症状行与软删行都不是输入）", ids)
	}
	// 与 T-18 的影子扫描同源：同一时刻两条路径看到同一批行。
	shadow, _, err := r.ScanShadow(ctx, biz.ShadowQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(shadow) != len(rows) {
		t.Fatalf("ScanShadow = %d 行 vs ScanMergeInput = %d 行 —— 两个口径必须同源",
			len(shadow), len(rows))
	}
}

// ---------------------------------------------------------------------------
// E. 产品库没有金标集
// ---------------------------------------------------------------------------

func TestQAS3DProductDBNeverHasGoldenSet(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	ctx := context.Background()
	for _, kind := range mechops.AllAnomalyKinds() {
		n, err := r.CountEvalCases(ctx, kind)
		if err != nil {
			t.Fatalf("CountEvalCases(%s): %v", kind, err)
		}
		if n != 0 {
			t.Fatalf("新建产品库里 %s 的金标集 = %d 条，want 0", kind, n)
		}
	}
	// 写两条 *_day 行之后仍然是 0（产品路径只会写 *_day）。
	models, err := r.ListAnomalyModels(ctx, "")
	if err != nil {
		t.Fatalf("ListAnomalyModels: %v", err)
	}
	score := 600
	rows := make([]mechops.AnomalyResult, 0, len(models))
	for _, m := range models {
		st := mechops.AnomalySubjectMergeDay
		if m.Kind == mechops.AnomalyKindRootCause {
			st = mechops.AnomalySubjectRootCauseQualityDay
		}
		rows = append(rows, mechops.AnomalyResult{
			ModelID: m.ID, ModelVersion: m.ModelVersion, SubjectType: st,
			SubjectID: 1765500000, Score: &score,
			Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK,
			PayloadJSON: "{}", RanAt: time.Now(),
		})
	}
	if n, err := r.InsertAnomalyResults(ctx, rows); err != nil || n != 2 {
		t.Fatalf("写 day 行 = (%d, %v)，want (2, nil)", n, err)
	}
	for _, kind := range mechops.AllAnomalyKinds() {
		n, err := r.CountEvalCases(ctx, kind)
		if err != nil {
			t.Fatalf("CountEvalCases(%s): %v", kind, err)
		}
		if n != 0 {
			t.Fatalf("写了 day 行之后 %s 的金标集 = %d，want 0", kind, n)
		}
	}
	// 反向：手工插一条 eval 行（T-48 才会做的事）→ 计数必须能看见它，
	// 否则"0"可能只是计数器坏了。
	eval := mechops.AnomalyResult{
		ModelID: models[1].ID, ModelVersion: 1,
		SubjectType: mechops.AnomalySubjectEval, SubjectID: 1,
		PayloadJSON: `{"case_id":1,"incident_id":9021,"resource_id":55,"fault_code":"server_unreachable","scoring_version":"rc-v1"}`,
		Verdict:     mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples,
		RanAt: time.Now(),
	}
	if n, err := r.InsertAnomalyResults(ctx, []mechops.AnomalyResult{eval}); err != nil || n != 1 {
		t.Fatalf("插 eval 行 = (%d, %v)", n, err)
	}
	n, err := r.CountEvalCases(ctx, mechops.AnomalyKindRootCause)
	if err != nil {
		t.Fatalf("CountEvalCases: %v", err)
	}
	if n != 1 {
		t.Fatalf("插了一条 eval 行后计数 = %d，want 1（计数器必须看得见 eval 行）", n)
	}
	if n2, _ := r.CountEvalCases(ctx, mechops.AnomalyKindMerge); n2 != 0 {
		t.Fatalf("merge 侧计数 = %d，want 0（count 必须按 kind 过滤）", n2)
	}
}

// ---------------------------------------------------------------------------
// F. 端口/实现没有 Update / Delete
// ---------------------------------------------------------------------------

// TestQAS3DNoAnomalyUpdateOrDeleteMethod 用反射枚举两个类型的方法集。
//
// 两条口径不同，理由写在参数上：
//
//	AIEvalRepo（接口）  **全部**方法都查 —— 端口是影子的写面契约，多出任何一个
//	                   Update/Delete/Save/Remove/Purge 都是"影子能改结果/告警"
//	                   （名字里不必有 Anomaly：MUTATION 试过 DeleteIncidentAsQA）
//	*Repo（实现）       只查 *Anomaly* 方法 —— 它同时是全域仓库，别的域本来就有
//	                   Delete*（工单、备件…），按名字过滤才不会误报
func TestQAS3DNoAnomalyUpdateOrDeleteMethod(t *testing.T) {
	t.Parallel()
	check := func(name string, rt reflect.Type, onlyAnomaly bool) {
		t.Helper()
		hits := 0
		for i := 0; i < rt.NumMethod(); i++ {
			m := rt.Method(i).Name
			if onlyAnomaly && !strings.Contains(m, "Anomaly") {
				continue
			}
			hits++
			for _, bad := range []string{"Update", "Delete", "Save", "Remove", "Purge", "Silence"} {
				if strings.Contains(m, bad) {
					t.Errorf("%s.%s 命中了 %q —— 结果表必须是 append-only，影子不许有告警写面",
						name, m, bad)
				}
			}
		}
		if hits == 0 {
			t.Fatalf("%s 上一个方法都没查到 —— 这条断言会变成恒真", name)
		}
	}
	check("AIEvalRepo", reflect.TypeOf((*biz.AIEvalRepo)(nil)).Elem(), false)
	check("*Repo", reflect.TypeOf(&Repo{}), true)
}

// TestQAS3DListAnomalyResultsKindFilterJoinsModels 守 kind 过滤走 models 表。
func TestQAS3DListAnomalyResultsKindFilterJoinsModels(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	ctx := context.Background()
	models, err := r.ListAnomalyModels(ctx, "")
	if err != nil || len(models) != 2 {
		t.Fatalf("ListAnomalyModels: %v (%d)", err, len(models))
	}
	score := 700
	rows := []mechops.AnomalyResult{
		{ModelID: models[0].ID, ModelVersion: 1, SubjectType: mechops.AnomalySubjectMergeDay,
			SubjectID: 1000, Score: &score, Verdict: mechops.VerdictPass,
			VerdictReason: mechops.VerdictReasonOK, PayloadJSON: "{}", RanAt: time.Now()},
		{ModelID: models[1].ID, ModelVersion: 2, SubjectType: mechops.AnomalySubjectRootCauseQualityDay,
			SubjectID: 2000, Verdict: mechops.VerdictUnverified,
			VerdictReason: mechops.VerdictReasonNoGoldenSet, PayloadJSON: "{}", RanAt: time.Now()},
	}
	if n, err := r.InsertAnomalyResults(ctx, rows); err != nil || n != 2 {
		t.Fatalf("Insert = (%d, %v)", n, err)
	}

	got, total, err := r.ListAnomalyResults(ctx, biz.AnomalyResultQuery{Kind: mechops.AnomalyKindRootCause})
	if err != nil {
		t.Fatalf("ListAnomalyResults: %v", err)
	}
	if len(got) != 1 || total != 1 || got[0].SubjectID != 2000 {
		t.Fatalf("kind=rootcause 过滤后 = %d 行 (total=%d)，want 1 行 subject 2000", len(got), total)
	}
	// 版本分批：ModelVersion=1 只有 merge 那一行。
	byVer, _, err := r.ListAnomalyResults(ctx, biz.AnomalyResultQuery{ModelVersion: 1})
	if err != nil {
		t.Fatalf("ListAnomalyResults(version=1): %v", err)
	}
	if len(byVer) != 1 || byVer[0].SubjectID != 1000 {
		t.Fatalf("model_version=1 过滤后 = %d 行，want 1 行 subject 1000", len(byVer))
	}
	// 不分批时两行都在（total 由同谓词 COUNT 得到）。
	all, allTotal, err := r.ListAnomalyResults(ctx, biz.AnomalyResultQuery{})
	if err != nil {
		t.Fatalf("ListAnomalyResults(all): %v", err)
	}
	if len(all) != 2 || allTotal != 2 {
		t.Fatalf("不限过滤 = %d 行 (total=%d)，want 2/2", len(all), allTotal)
	}
}

// TestQAS3DCountAnomalyResultDaysSpan 守 days 与首尾日的口径（COUNT/MIN/MAX）。
func TestQAS3DCountAnomalyResultDaysSpan(t *testing.T) {
	t.Parallel()
	r := qaS3DRepo(t)
	ctx := context.Background()
	models, err := r.ListAnomalyModels(ctx, mechops.AnomalyKindMerge)
	if err != nil || len(models) != 1 {
		t.Fatalf("ListAnomalyModels: %v", err)
	}
	day := func(d int) uint64 {
		return uint64(time.Date(2026, 12, d, 0, 0, 0, 0, time.Local).Unix())
	}
	rows := []mechops.AnomalyResult{}
	for _, d := range []int{5, 6, 7} {
		rows = append(rows, mechops.AnomalyResult{
			ModelID: models[0].ID, ModelVersion: 1,
			SubjectType: mechops.AnomalySubjectMergeDay, SubjectID: day(d),
			Verdict: mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples,
			PayloadJSON: "{}", RanAt: time.Now(),
		})
	}
	// 别的 subject_type 不能被数进来。
	rows = append(rows, mechops.AnomalyResult{
		ModelID: models[0].ID, ModelVersion: 1,
		SubjectType: mechops.AnomalySubjectRootCauseQualityDay, SubjectID: day(9),
		Verdict: mechops.VerdictUnverified, VerdictReason: mechops.VerdictReasonNoSamples,
		PayloadJSON: "{}", RanAt: time.Now(),
	})
	if n, err := r.InsertAnomalyResults(ctx, rows); err != nil || n != 4 {
		t.Fatalf("Insert = (%d, %v)", n, err)
	}
	span, err := r.CountAnomalyResultDays(ctx, models[0].ID, mechops.AnomalySubjectMergeDay,
		time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CountAnomalyResultDays: %v", err)
	}
	if span.Days != 3 {
		t.Fatalf("days = %d，want 3（只数 merge_day）", span.Days)
	}
	if span.FirstDay != day(5) || span.LastDay != day(7) {
		t.Fatalf("first/last = %d/%d，want %d/%d", span.FirstDay, span.LastDay, day(5), day(7))
	}
	// 空窗口：0 天 + 首尾 0（不是 NULL 进 uint64）。
	empty, err := r.CountAnomalyResultDays(ctx, 99999, mechops.AnomalySubjectMergeDay,
		time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CountAnomalyResultDays(empty): %v", err)
	}
	if empty.Days != 0 || empty.FirstDay != 0 || empty.LastDay != 0 {
		t.Fatalf("空表 span = %+v，want 全 0", empty)
	}
}

// qaS3DEnsureNoAnomalyRows 是一个小工具：断言结果表在给定谓词下无行。
func qaS3DCountRows(t *testing.T, db *gorm.DB, where string, args ...any) int64 {
	t.Helper()
	var n int64
	q := db.Table("mechops_anomaly_results")
	if where != "" {
		q = q.Where(where, args...)
	}
	if err := q.Count(&n).Error; err != nil {
		t.Fatalf("count anomaly_results: %v", err)
	}
	return n
}
