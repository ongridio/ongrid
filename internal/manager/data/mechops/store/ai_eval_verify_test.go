package store

// ---------------------------------------------------------------------------
// T-46 / T-47 存储层验证（FR-603 / FR-604，第 40/41 张表）
//
// biz 层测的是"归并算术与三态 verdict"（纯函数）。这一层测的是**只有 SQL
// 能做到的那部分**：
//
//	① 表 40/41 真的建出来了、唯一索引的列顺序正确、**都没有 delete_marker**
//	② `ensureAnomalyModels` 幂等，且**不重置 stage_entered_at**
//	   （那是"影子 2 周"的唯一计时起点 —— 重启/重部署/迁移都不能把它清零）
//	③ 结果表 **append-only**：第二次写入撞唯一键被忽略（不覆盖、不新增行）
//	④ 空表读模型：CountEvalCases / CountAnomalyResultDays / GetXxx 都不报错
//	⑤ `ScanMergeInput` 走 `applyDeviceIncidentScope`：**症状行（scope_type='fa'）
//	   不进输入**。漏掉它会让分子分母同时 +1 —— 而它不会报任何错。
//	⑥ `CountEvalCases` 按 kind 过滤（串线的 kind 不能把别的金标集算进来）
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// aiEvalTestRepo 建一个隔离库 + Migrate（**seed=false**）。
//
// seed=false 是刻意的：模型种子由 `Migrate` 里的 `ensureAnomalyModels` 无条件
// 种下（在 `if !seed` 之前）—— 本文件的用例要证明的正是"不 seed 也有它"，
// 因为生产可以用 seed=false 启动（不重置目录）。
func aiEvalTestRepo(t *testing.T) *Repo {
	t.Helper()
	db := newLedgerDB(t)
	return New(db)
}

// aiEvalInsertResult 是写一行结果的最小夹具。
func aiEvalInsertResult(t *testing.T, r *Repo, modelID uint64, subjectType string, subjectID uint64, payload string) mechops.AnomalyResult {
	t.Helper()
	score := 542
	row := mechops.AnomalyResult{
		ModelID: modelID, ModelVersion: 1, SubjectType: subjectType, SubjectID: subjectID,
		Score: &score, Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK,
		PayloadJSON: payload, RanAt: time.Date(2026, 12, 12, 1, 0, 0, 0, time.Local),
	}
	n, err := r.InsertAnomalyResults(context.Background(), []mechops.AnomalyResult{row})
	if err != nil {
		t.Fatalf("InsertAnomalyResults: %v", err)
	}
	if n != 1 {
		t.Fatalf("InsertAnomalyResults wrote %d rows, want 1", n)
	}
	return row
}

// ---------------------------------------------------------------------------
// ① 两张表真的建出来了
// ---------------------------------------------------------------------------

func TestAnomalyTablesRegistered(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db

	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d，want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}
	// T-46 把表数从 39 推到 41（第 40/41 张）。
	if mechopsTableCount != 45 {
		t.Fatalf("mechopsTableCount = %d，want 45（… T-46 的 40/41；FR-703 月度关账第 42、FR-905 归档第 43；FR-109 编码申请第 44、字典版本第 45）", mechopsTableCount)
	}
	if got := (mechops.AnomalyModel{}).TableName(); got != "mechops_anomaly_models" {
		t.Fatalf("AnomalyModel.TableName() = %q", got)
	}
	if got := (mechops.AnomalyResult{}).TableName(); got != "mechops_anomaly_results" {
		t.Fatalf("AnomalyResult.TableName() = %q", got)
	}
	for _, name := range []string{"mechops_anomaly_models", "mechops_anomaly_results"} {
		if !db.Migrator().HasTable(name) {
			t.Fatalf("迁移后没有 %s 表", name)
		}
	}

	// 唯一索引的**列顺序**决定幂等锚点是不是它（乱序则同一组 (model, subject)
	// 会被当成不同行 —— 重算就会写出第二行、"指标可复现"当场不成立）。
	modelIdx := uniqueIndexColumns(t, db, "mechops_anomaly_models", "model_code")
	if len(modelIdx) != 1 {
		t.Fatalf("uk_anomaly_model 有 %d 列，want 1（只有 model_code）", len(modelIdx))
	}
	resultIdx := uniqueIndexColumns(t, db, "mechops_anomaly_results", "model_id")
	if len(resultIdx) != 3 || resultIdx[0] != "model_id" || resultIdx[1] != "subject_type" || resultIdx[2] != "subject_id" {
		t.Fatalf("uk_anomaly_result = %v，want [model_id subject_type subject_id]", resultIdx)
	}
}

// uniqueIndexColumns 读出某张表上"包含给定列"的那个唯一索引的全部列（按顺序）。
//
// 用 SQLite 的 PRAGMA index_list / index_info：这是**数据库自己的答案**，不读
// gorm 的 struct tag（tag 写对了但索引没建出来，正是要抓的那一类）。
func uniqueIndexColumns(t *testing.T, db *gorm.DB, table, mustContain string) []string {
	t.Helper()
	type idxRow struct {
		Seq     int    `gorm:"column:seq"`
		Name    string `gorm:"column:name"`
		Uniq    int    `gorm:"column:unique"`
		Origin  string `gorm:"column:origin"`
		Partial int    `gorm:"column:partial"`
	}
	var list []idxRow
	if err := db.Raw("PRAGMA index_list('" + table + "')").Scan(&list).Error; err != nil {
		t.Fatalf("PRAGMA index_list(%s): %v", table, err)
	}
	for _, idx := range list {
		if idx.Uniq != 1 {
			continue
		}
		var cols []struct {
			Seqno int    `gorm:"column:seqno"`
			Cid   int    `gorm:"column:cid"`
			Name  string `gorm:"column:name"`
		}
		if err := db.Raw("PRAGMA index_info('" + idx.Name + "')").Scan(&cols).Error; err != nil {
			t.Fatalf("PRAGMA index_info(%s): %v", idx.Name, err)
		}
		names := make([]string, 0, len(cols))
		for _, c := range cols {
			names = append(names, c.Name)
		}
		for _, n := range names {
			if n == mustContain {
				return names
			}
		}
	}
	return nil
}

// TestAnomalyTablesHaveNoDeleteMarker 守两条"无 delete_marker"的例外。
//
// 项目铁律是「唯一索引收尾 delete_marker」，例外正是"没有删除动作的表"。
// 加一列 delete_marker 就等于开了一条删除路径 —— 那会让"两周影子的证据"可以
// 被删掉，而 mechopsTableCount 的断言抓不到它（表数没变）。
func TestAnomalyTablesHaveNoDeleteMarker(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db
	for _, table := range []string{"mechops_anomaly_models", "mechops_anomaly_results"} {
		if db.Migrator().HasColumn(table, "delete_marker") {
			t.Fatalf("%s 不该有 delete_marker（结果表是 append-only，模型表的终态是 retired）", table)
		}
	}
}

// ---------------------------------------------------------------------------
// ② ensureAnomalyModels 幂等且不重置 stage_entered_at
// ---------------------------------------------------------------------------

func TestEnsureAnomalyModelsIsIdempotent(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db
	ctx := context.Background()

	// Migrate(seed=false) 已经种过两行（无条件、在 if !seed 之前）。
	var n int64
	if err := db.Model(&mechops.AnomalyModel{}).Count(&n).Error; err != nil {
		t.Fatalf("count models: %v", err)
	}
	if n != 2 {
		t.Fatalf("模型行数 = %d，want 2（merge + rootcause）", n)
	}

	merge, err := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	if err != nil || merge == nil {
		t.Fatalf("GetAnomalyModel(merge) = %v, %v", merge, err)
	}
	quality, err := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)
	if err != nil || quality == nil {
		t.Fatalf("GetAnomalyModel(rootcause) = %v, %v", quality, err)
	}
	if merge.Stage != mechops.AnomalyStageShadow || quality.Stage != mechops.AnomalyStageShadow {
		t.Fatalf("种子 stage = %q/%q，want shadow/shadow（本期只会是 shadow）", merge.Stage, quality.Stage)
	}
	if merge.Kind != mechops.AnomalyKindMerge || quality.Kind != mechops.AnomalyKindRootCause {
		t.Fatalf("种子 kind = %q/%q", merge.Kind, quality.Kind)
	}
	if merge.ModelVersion != 1 || quality.ModelVersion != 1 {
		t.Fatalf("种子 model_version = %d/%d，want 1/1", merge.ModelVersion, quality.ModelVersion)
	}

	// 把 stage_entered_at 推回一个月前（模拟"影子已经跑了一个月"），再跑三遍
	// Migrate —— 它**必须不变**。变了就等于"重部署把影子 2 周清零"。
	old := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	if err := db.Model(&mechops.AnomalyModel{}).
		Where("model_code = ?", mechops.AnomalyModelCodeMerge).
		UpdateColumn("stage_entered_at", old).Error; err != nil {
		t.Fatalf("backdate stage_entered_at: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := Migrate(db, false); err != nil {
			t.Fatalf("Migrate #%d: %v", i, err)
		}
	}
	after, err := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	if err != nil || after == nil {
		t.Fatalf("re-read model: %v, %v", after, err)
	}
	if !after.StageEnteredAt.Equal(old) {
		t.Fatalf("stage_entered_at 被重置了：%v → %v（影子 2 周的计时起点必须不可重算）",
			old, after.StageEnteredAt)
	}
	if err := db.Model(&mechops.AnomalyModel{}).Count(&n).Error; err != nil {
		t.Fatalf("count models: %v", err)
	}
	if n != 2 {
		t.Fatalf("跑 3 遍 Migrate 之后模型行数 = %d，want 2", n)
	}

	// params_hash 必须是规范 JSON 的 sha256 前 16 字节 —— 它是"同一份参数"的
	// 机读凭证（长度必须与 params_hash 的 varchar(64) 相容）。
	if len(merge.ParamsHash) != 32 {
		t.Fatalf("params_hash 长度 = %d（%q），want 32", len(merge.ParamsHash), merge.ParamsHash)
	}
	if got := merge.MergeParams().Hash(); got != merge.ParamsHash {
		t.Fatalf("params_hash = %q 与 params_json 的重算值 %q 不等", merge.ParamsHash, got)
	}
	if got := quality.QualityParams().Hash(); got != quality.ParamsHash {
		t.Fatalf("quality params_hash = %q 与重算值 %q 不等", quality.ParamsHash, got)
	}
}

func TestGetAnomalyModelMissingIsNotAnError(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	got, err := r.GetAnomalyModel(context.Background(), "no.such.model")
	if err != nil {
		t.Fatalf("GetAnomalyModel 缺失应返回 (nil, nil)，得到 err = %v", err)
	}
	if got != nil {
		t.Fatalf("GetAnomalyModel 缺失返回了 %+v", got)
	}
}

// ---------------------------------------------------------------------------
// ③ 结果表 append-only
// ---------------------------------------------------------------------------

func TestInsertAnomalyResultIsIdempotentAndNeverOverwrites(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	ctx := context.Background()
	merge, err := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	if err != nil || merge == nil {
		t.Fatalf("model: %v, %v", merge, err)
	}
	day := mechops.SubjectIDOfDay(time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local))
	aiEvalInsertResult(t, r, merge.ID, mechops.AnomalySubjectMergeDay, day, `{"counts":{"incidents":6}}`)

	// 第二次写同一个 (model, subject)：**被忽略**，不是覆盖。
	score := 111
	again := mechops.AnomalyResult{
		ModelID: merge.ID, ModelVersion: 1,
		SubjectType: mechops.AnomalySubjectMergeDay, SubjectID: day,
		Score: &score, Verdict: mechops.VerdictFail,
		VerdictReason: mechops.VerdictReasonMetricBelowTarget,
		PayloadJSON:   `{"counts":{"incidents":999}}`,
		RanAt:         time.Now(),
	}
	n, err := r.InsertAnomalyResults(ctx, []mechops.AnomalyResult{again})
	if err != nil {
		t.Fatalf("second insert: %v", err)
	}
	if n != 0 {
		t.Fatalf("第二次写入写了 %d 行，want 0（ON CONFLICT DO NOTHING）", n)
	}
	got, err := r.GetAnomalyResult(ctx, merge.ID, mechops.AnomalySubjectMergeDay, day)
	if err != nil || got == nil {
		t.Fatalf("GetAnomalyResult: %v, %v", got, err)
	}
	if got.Score == nil || *got.Score != 542 {
		t.Fatalf("既有行的 score 被覆盖了：%v（want 542）—— 表必须是 append-only", got.Score)
	}
	if got.PayloadJSON != `{"counts":{"incidents":6}}` {
		t.Fatalf("既有行的 payload 被覆盖了：%q", got.PayloadJSON)
	}

	// 空切片不报错（MySQL 会拒绝空 INSERT，SQLite 不会 —— 差异不该在运行期发现）。
	if n, err := r.InsertAnomalyResults(ctx, nil); err != nil || n != 0 {
		t.Fatalf("empty insert = (%d, %v)，want (0, nil)", n, err)
	}
}

func TestGetAnomalyResultMissingIsNotAnError(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	got, err := r.GetAnomalyResult(context.Background(), 1, mechops.AnomalySubjectMergeDay, 12345)
	if err != nil {
		t.Fatalf("缺失应返回 (nil, nil)，得到 err = %v", err)
	}
	if got != nil {
		t.Fatalf("缺失返回了 %+v", got)
	}
}

// ---------------------------------------------------------------------------
// ④ 空表读模型
// ---------------------------------------------------------------------------

func TestAnomalyReadModelsOnEmptyTable(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	ctx := context.Background()

	cases, err := r.CountEvalCases(ctx, mechops.AnomalyKindRootCause)
	if err != nil {
		t.Fatalf("CountEvalCases: %v", err)
	}
	if cases != 0 {
		t.Fatalf("空表 CountEvalCases = %d，want 0（0 → no_golden_set）", cases)
	}

	span, err := r.CountAnomalyResultDays(ctx, 1, mechops.AnomalySubjectMergeDay, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CountAnomalyResultDays: %v", err)
	}
	if span.Days != 0 || span.FirstDay != 0 || span.LastDay != 0 {
		t.Fatalf("空表 span = %+v，want 全零", span)
	}

	rows, total, err := r.ListAnomalyResults(ctx, biz.AnomalyResultQuery{SubjectType: mechops.AnomalySubjectEval})
	if err != nil {
		t.Fatalf("ListAnomalyResults: %v", err)
	}
	if len(rows) != 0 || total != 0 {
		t.Fatalf("空表 ListAnomalyResults = (%d, %d)，want (0, 0)", len(rows), total)
	}

	models, err := r.ListAnomalyModels(ctx, mechops.AnomalyKindMerge)
	if err != nil {
		t.Fatalf("ListAnomalyModels: %v", err)
	}
	if len(models) != 1 || models[0].ModelCode != mechops.AnomalyModelCodeMerge {
		t.Fatalf("ListAnomalyModels(merge) = %+v", models)
	}
}

func TestCountAnomalyResultDaysCountsOnlyItsOwnSubjectType(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	ctx := context.Background()
	merge, _ := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	quality, _ := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)

	base := time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)
	for i := 0; i < 3; i++ {
		day := mechops.SubjectIDOfDay(base.AddDate(0, 0, i))
		aiEvalInsertResult(t, r, merge.ID, mechops.AnomalySubjectMergeDay, day, `{}`)
		// 同一个 subject_id 但换一个 subject_type：不该被算进 merge_day 的天数。
		aiEvalInsertResult(t, r, quality.ID, mechops.AnomalySubjectRootCauseQualityDay, day, `{}`)
	}
	span, err := r.CountAnomalyResultDays(ctx, merge.ID, mechops.AnomalySubjectMergeDay, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CountAnomalyResultDays: %v", err)
	}
	if span.Days != 3 {
		t.Fatalf("days = %d，want 3（另三行是 rootcause_quality_day，不该算进来）", span.Days)
	}
	if span.FirstDay != mechops.SubjectIDOfDay(base) {
		t.Fatalf("first_day = %d，want %d", span.FirstDay, mechops.SubjectIDOfDay(base))
	}
	if span.LastDay != mechops.SubjectIDOfDay(base.AddDate(0, 0, 2)) {
		t.Fatalf("last_day = %d，want %d", span.LastDay, mechops.SubjectIDOfDay(base.AddDate(0, 0, 2)))
	}
}

// ---------------------------------------------------------------------------
// ⑤ ScanMergeInput 走 applyDeviceIncidentScope（症状行不进输入）
// ---------------------------------------------------------------------------

// TestScanMergeInputExcludesSymptomRows 是本文件最重要的一条。
//
// 症状行（scope_type='fa'）是 T-18 的**产出**，不是归并的输入。不排除的后果是
// 分子分母同时 +1（T-18 实测：收敛比从 6.4 掉到 3.7、上线当天验收指标自己判
// 自己不达标），而**它不会报任何错**。
//
// 断言用"两种跑法对照"：把症状行写进去之后，两次扫描的**行数相等**。
func TestScanMergeInputExcludesSymptomRows(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)

	seedFaMember(t, db, 21, 4101, true)
	// 两条设备级告警（收集的输入）
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(21), biz.FaultFamilyUnreachable, base)
	insertShadowScope(t, db, 1, 4101, "S01", "dom:1", "P1")
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", ptrU64(21), biz.FaultFamilyUnreachable, base.Add(60*time.Second))
	insertShadowScope(t, db, 2, 4101, "S01", "dom:1", "P1")

	before, _, err := r.ScanMergeInput(ctx, biz.MergeScanQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanMergeInput: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("设备级告警 = %d 行，want 2", len(before))
	}

	// 再写一条**症状行**（scope_type='fa'，rule='mechops_symptom'）。
	symptom := &mechops.AlertScope{
		IncidentID: 3, Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
		PrimaryResourceID: 4101, ResourceType: "network_device",
		LevelCode: "P1", Priority: mechops.PriorityForLevel("P1"), Status: "open",
	}
	insertShadowIncident(t, db, 3, biz.SymptomRuleKey, ptrU64(21), biz.FaultFamilyUnreachable, base)
	if err := db.Model(&incidentRow{}).Where("id = ?", 3).Update("scope_type", biz.SymptomScopeTypeFA).Error; err != nil {
		t.Fatalf("mark symptom scope_type: %v", err)
	}
	if err := db.Create(symptom).Error; err != nil {
		t.Fatalf("insert symptom scope: %v", err)
	}

	after, _, err := r.ScanMergeInput(ctx, biz.MergeScanQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanMergeInput after: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("症状行进输入了：%d → %d 行（症状行是产出，不是输入）", len(before), len(after))
	}
}

// incidentRow 只是给上面那句 UPDATE 一个表名（不引入 alert 域的结构体依赖）。
type incidentRow struct {
	ID uint64 `gorm:"column:id;primaryKey"`
}

func (incidentRow) TableName() string { return "alert_incidents" }

// TestScanMergeInputCarriesRuleAndTitle 守"多取两列"这条：归并要 rule（→
// fault_code）与 title（相似度输入）。少了它们，所有相似度都是 0、所有码都是
// 空 —— 报表不会报错，只会得出"一条都并不了"。
func TestScanMergeInputCarriesRuleAndTitle(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)

	seedFaMember(t, db, 22, 4201, true)
	insertShadowIncident(t, db, 11, "mechops_server_unreachable", ptrU64(22), biz.FaultFamilyUnreachable, base)
	if err := db.Model(&incidentRow{}).Where("id = ?", 11).
		Update("title", "核心交换机失联").Error; err != nil {
		t.Fatalf("set title: %v", err)
	}
	insertShadowScope(t, db, 11, 4201, "S02", "dom:1", "P1")

	rows, _, err := r.ScanMergeInput(ctx, biz.MergeScanQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanMergeInput: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d，want 1", len(rows))
	}
	got := rows[0]
	if got.RuleKey != "mechops_server_unreachable" {
		t.Fatalf("RuleKey = %q", got.RuleKey)
	}
	if got.Title != "核心交换机失联" {
		t.Fatalf("Title = %q", got.Title)
	}
	if got.FaID != 22 || got.FaCode != "FA-22" {
		t.Fatalf("fa = (%d, %q)，want (22, FA-22)", got.FaID, got.FaCode)
	}
	if got.LevelCode != "P1" {
		t.Fatalf("LevelCode = %q", got.LevelCode)
	}
	if code, ok := biz.FaultCodeOfRule(got.RuleKey); !ok || code != "server_unreachable" {
		t.Fatalf("FaultCodeOfRule(%q) = (%q, %v)", got.RuleKey, code, ok)
	}
}

// TestScanMergeInputNewestFirst 守 T-47 的 samples 取数：最近 N 条。
//
// 升序截断会让 samples 变成"最老的 50 条" —— 那与"最近的质量"完全是两个读数，
// 而它不会报错。同刻的行用 id 降序做稳定键（否则同一批数据的两次采样会取到
// 不同的行，可复现性从这里开始）。
func TestScanMergeInputNewestFirst(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	db := r.db
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.Local)

	seedFaMember(t, db, 23, 4301, true)
	for i := 0; i < 5; i++ {
		id := uint64(30 + i)
		insertShadowIncident(t, db, id, "mechops_server_unreachable", ptrU64(23), biz.FaultFamilyUnreachable, base.Add(time.Duration(i)*time.Minute))
		insertShadowScope(t, db, id, 4301, "S03", "dom:1", "P2")
	}
	rows, total, err := r.ScanMergeInput(ctx, biz.MergeScanQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour), Limit: 2, NewestFirst: true,
	})
	if err != nil {
		t.Fatalf("ScanMergeInput: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d，want 2", len(rows))
	}
	if total <= int64(len(rows)) {
		t.Fatalf("total = %d，want > %d（截断必须可见）", total, len(rows))
	}
	if rows[0].IncidentID != 34 || rows[1].IncidentID != 33 {
		t.Fatalf("newest-first = [%d %d]，want [34 33]", rows[0].IncidentID, rows[1].IncidentID)
	}
}

// ---------------------------------------------------------------------------
// ⑥ CountEvalCases 按 kind 过滤
// ---------------------------------------------------------------------------

func TestCountEvalCasesFiltersByKind(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	ctx := context.Background()
	merge, _ := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)
	quality, _ := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeRootCauseQuality)

	for i := 1; i <= 2; i++ {
		aiEvalInsertResult(t, r, merge.ID, mechops.AnomalySubjectEval, uint64(i), `{}`)
	}
	for i := 1; i <= 3; i++ {
		aiEvalInsertResult(t, r, quality.ID, mechops.AnomalySubjectEval, uint64(100+i), `{}`)
	}
	// subject_type='eval_case' 不是金标集的行（它是证据卡）—— 不该被算进规模。
	aiEvalInsertResult(t, r, quality.ID, mechops.AnomalySubjectEvalCase, 900, `{}`)

	rc, err := r.CountEvalCases(ctx, mechops.AnomalyKindRootCause)
	if err != nil {
		t.Fatalf("CountEvalCases(rootcause): %v", err)
	}
	if rc != 3 {
		t.Fatalf("CountEvalCases(rootcause) = %d，want 3（eval_case 不算，merge 的 2 条不算）", rc)
	}
	mg, err := r.CountEvalCases(ctx, mechops.AnomalyKindMerge)
	if err != nil {
		t.Fatalf("CountEvalCases(merge): %v", err)
	}
	if mg != 2 {
		t.Fatalf("CountEvalCases(merge) = %d，want 2", mg)
	}
	if all, err := r.CountEvalCases(ctx, ""); err != nil || all != 5 {
		t.Fatalf("CountEvalCases(不限) = (%d, %v)，want (5, nil)", all, err)
	}
}

// TestListAnomalyResultsFiltersByModelVersion 守"改阈值 = model_version + 1，
// 旧结果按版本分批不混算"这条口径：model_version 的谓词必须真的落到 SQL 上。
func TestListAnomalyResultsFiltersByModelVersion(t *testing.T) {
	t.Parallel()
	r := aiEvalTestRepo(t)
	ctx := context.Background()
	merge, _ := r.GetAnomalyModel(ctx, mechops.AnomalyModelCodeMerge)

	v1 := aiEvalInsertResult(t, r, merge.ID, mechops.AnomalySubjectMergeDay,
		mechops.SubjectIDOfDay(time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)), `{}`)
	_ = v1
	// 同一天但版本 2（改过阈值之后的那批）。
	score := 700
	row := mechops.AnomalyResult{
		ModelID: merge.ID, ModelVersion: 2,
		SubjectType: mechops.AnomalySubjectMergeDay,
		SubjectID:   mechops.SubjectIDOfDay(time.Date(2026, 12, 12, 0, 0, 0, 0, time.Local)),
		Score:       &score, Verdict: mechops.VerdictPass, VerdictReason: mechops.VerdictReasonOK,
		PayloadJSON: `{}`, RanAt: time.Now(),
	}
	if _, err := r.InsertAnomalyResults(ctx, []mechops.AnomalyResult{row}); err != nil {
		t.Fatalf("insert v2: %v", err)
	}
	got, total, err := r.ListAnomalyResults(ctx, biz.AnomalyResultQuery{
		ModelID: merge.ID, ModelVersion: 2, SubjectType: mechops.AnomalySubjectMergeDay,
	})
	if err != nil {
		t.Fatalf("ListAnomalyResults: %v", err)
	}
	if total != 1 || len(got) != 1 || got[0].ModelVersion != 2 {
		t.Fatalf("按版本过滤 = (%d 行, total=%d)，want 1 行（只有 v2）", len(got), total)
	}
}
