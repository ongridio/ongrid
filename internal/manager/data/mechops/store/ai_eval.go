package store

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）的存储侧
//   mechops_anomaly_models   = 第 40 张表（模型注册表）
//   mechops_anomaly_results  = 第 41 张表（结果，append-only）
//
// 本文件是 biz/mechops.AIEvalRepo 的唯一 GORM 实现。六条纪律，每条都在下游
// 有个具体后果：
//
//  1. **结果表只有 INSERT / SELECT**。端口没有 Update、没有 Delete，写入是
//     `INSERT ... ON CONFLICT DO NOTHING`，表里没有 delete_marker ——
//     「指标可复现」就是这三件事一起成立。**别"顺手"补一个 UpdateResult：
//     补了之后"重算给出同一个数"就不再是约束，而是运气。**
//  2. **输入谓词一律走 applyDeviceIncidentScope**（symptom.go）。手写三条
//     Where 的后果不是报错，而是归并压缩比与症状收敛比口径不可比；漏掉
//     `COALESCE(scope_type,'') <> 'fa'` 更会让症状行（T-18 的产出）进分子分母。
//  3. **时区基准完全由调用方给**：`first_fired_at` 由 evaluator 用 time.Now()
//     写入（进程本地时区），SQLite 下绑定 UTC 区间会扫到 0 行（T-18 的 R-13
//     实测）。这里不做任何 UTC 归一化，也不做任何时区转换。
//  4. **跨方言三禁**：不在 SQL 里解析 JSON、不用方言日期函数、不用 CAST。
//     分桶在 Go（SymptomBucket）、`labels_json` 只在 Go 侧反序列化、
//     `subject_id` 的日窗口起点由 biz 算成 unix 秒再落列。
//  5. **`ensureAnomalyModels` 幂等且不重置 stage_entered_at**。它是"影子 2 周"
//     计时起点的唯一写入口：行已存在就什么都不做（重启/重部署/迁移都不清零）。
//     冲突时只补 `params_hash` 的空缺（老行手改过 params_json 但没有 hash）。
//  6. **不加外键**（项目惯例：全库无 FK）。model_id 指向的行可能被直改库改掉，
//     INNER JOIN 会让结果行整批消失 —— ReadAnomalyResults 按 kind 过滤时的
//     JOIN 因此是 **INNER 但只用于过滤**（kind 未知 = 不是这次查询的对象），
//     而不是"结果行必须存在模型行才可见"。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// 编译期保证 *Repo 实现 T-46/T-47 的端口（bootstrap 把同一个 *Repo 交给所有
// 消费方；少一个方法只会在打二进制时才暴露，而没有 cgo 的机器根本打不出 manager）。
var _ biz.AIEvalRepo = (*Repo)(nil)

// ---------------------------------------------------------------------------
// 模型注册表
// ---------------------------------------------------------------------------

// GetAnomalyModel 按 model_code 读一个模型；不存在 → (nil, nil)。
//
// 返回 (nil, nil) 而不是 ErrNotFound：首次部署时模型行由 `Migrate` 里的
// `ensureAnomalyModels` 种下，调用方需要能区分"没种上"（not-seeded，501/日志）
// 与"读库失败"（500）。
func (r *Repo) GetAnomalyModel(ctx context.Context, modelCode string) (*mechops.AnomalyModel, error) {
	var out mechops.AnomalyModel
	err := r.ctx(ctx).Where("model_code = ?", modelCode).First(&out).Error
	if err != nil {
		if isRecordNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// ListAnomalyModels 按 kind 列模型（kind == "" 表示不限）。
//
// 按 id 升序：模型表是一个**注册表**（O(10) 行），顺序稳定比"按更新时间"有
// 意义 —— 报表里的模型顺序不该随一次运维改动而变。
func (r *Repo) ListAnomalyModels(ctx context.Context, kind string) ([]mechops.AnomalyModel, error) {
	db := r.ctx(ctx).Model(&mechops.AnomalyModel{})
	if kind != "" {
		db = db.Where("kind = ?", kind)
	}
	out := []mechops.AnomalyModel{}
	if err := db.Order("id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 结果表（append-only）
// ---------------------------------------------------------------------------

// InsertAnomalyResults 批量写入结果行，撞唯一键的行被忽略。
//
// `DoNothing: true` 而不是 `UpdateAll`：这张表的语义是"发生过的一次计算"，
// 重算不该覆盖既有结论（append-only 的兑现方式）。返回值取 RowsAffected ——
// 调用方据此区分"新写了 1 行"与"这个日窗口已经算过了"（两者都是正常的）。
//
// 空切片直接返回 (0, nil)：一次没有结果的拍不该打一次空 INSERT（MySQL 会
// 报 "Empty slice found"，SQLite 不会 —— 两个方言的差异不该在运行期发现）。
func (r *Repo) InsertAnomalyResults(ctx context.Context, rows []mechops.AnomalyResult) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	res := r.ctx(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model_id"}, {Name: "subject_type"}, {Name: "subject_id"}},
		DoNothing: true,
	}).Create(&rows)
	if res.Error != nil {
		return 0, res.Error
	}
	return int(res.RowsAffected), nil
}

// GetAnomalyResult 读一行；不存在 → (nil, nil)。
func (r *Repo) GetAnomalyResult(ctx context.Context, modelID uint64, subjectType string, subjectID uint64) (*mechops.AnomalyResult, error) {
	var out mechops.AnomalyResult
	err := r.ctx(ctx).
		Where("model_id = ? AND subject_type = ? AND subject_id = ?", modelID, subjectType, subjectID).
		First(&out).Error
	if err != nil {
		if isRecordNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// ListAnomalyResults 按过滤集列结果行，返回 (rows, total)。
//
// `Kind` 非空时连一次 models 表：kind 是模型属性，冗余进结果表会多出一个可能
// 不一致的副本（"模型被改成另一种 kind，历史结果还写着老的"）。JOIN 在
// model_id 上，走 uk_anomaly_result 的前缀，代价可忽略。
//
// 排序 `(subject_type, subject_id, model_id)`：这是唯一索引的前三列的重排 ——
// 按 subject 分组读（"这个日窗口有哪些模型算过"）是报表与 T-48 的主问法，
// 而按 id 排会让同一天的多模型结果散在不同页。
func (r *Repo) ListAnomalyResults(ctx context.Context, q biz.AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	limit := q.Limit
	if limit <= 0 || limit > biz.AnomalyResultListLimit {
		limit = biz.AnomalyResultListLimit
	}
	db := r.ctx(ctx).Table("mechops_anomaly_results r")
	if q.Kind != "" {
		db = db.Joins("JOIN mechops_anomaly_models m ON m.id = r.model_id AND m.kind = ?", q.Kind)
	}
	if q.ModelID != 0 {
		db = db.Where("r.model_id = ?", q.ModelID)
	}
	if q.ModelVersion != 0 {
		db = db.Where("r.model_version = ?", q.ModelVersion)
	}
	if q.SubjectType != "" {
		db = db.Where("r.subject_type = ?", q.SubjectType)
	}
	// From / To 用 >0 判"有没有给"（0 不是合法 subject_id，见 SubjectIDOfDay）。
	if q.From > 0 {
		db = db.Where("r.subject_id >= ?", q.From)
	}
	if q.To > 0 {
		db = db.Where("r.subject_id <= ?", q.To)
	}
	out := []mechops.AnomalyResult{}
	if err := db.Select("r.*").Order("r.subject_type ASC").Order("r.subject_id ASC").
		Order("r.model_id ASC").Limit(limit).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	// total 用同谓词再 COUNT 一次：limit 截断后 len(out) 与真实总数不同，而
	// "还有多少行没进来"必须能被调用方看见（同本仓所有列表端点的口径）。
	countDB := r.ctx(ctx).Table("mechops_anomaly_results r")
	if q.Kind != "" {
		countDB = countDB.Joins("JOIN mechops_anomaly_models m ON m.id = r.model_id AND m.kind = ?", q.Kind)
	}
	if q.ModelID != 0 {
		countDB = countDB.Where("r.model_id = ?", q.ModelID)
	}
	if q.ModelVersion != 0 {
		countDB = countDB.Where("r.model_version = ?", q.ModelVersion)
	}
	if q.SubjectType != "" {
		countDB = countDB.Where("r.subject_type = ?", q.SubjectType)
	}
	if q.From > 0 {
		countDB = countDB.Where("r.subject_id >= ?", q.From)
	}
	if q.To > 0 {
		countDB = countDB.Where("r.subject_id <= ?", q.To)
	}
	var total int64
	if err := countDB.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// CountAnomalyResultDays 数窗口内某 subject_type 的日行数 + 首尾 subject_id。
//
// 一条 SQL 出三件事（COUNT / MIN / MAX），**不在 SQL 里解析 JSON**。
// 空表时 COUNT=0、MIN/MAX 走 COALESCE 成 0 —— 拿 NULL 进 Go 的 uint64 会在
// 某些驱动上报错，而"没有行"用 0 表达是安全的（subject_id 0 不是合法值）。
func (r *Repo) CountAnomalyResultDays(ctx context.Context, modelID uint64, subjectType string, from, to time.Time) (biz.AnomalyDaySpan, error) {
	out := biz.AnomalyDaySpan{}
	db := r.ctx(ctx).Table("mechops_anomaly_results").
		Where("model_id = ? AND subject_type = ?", modelID, subjectType)
	if !from.IsZero() {
		db = db.Where("subject_id >= ?", uint64(from.Unix()))
	}
	if !to.IsZero() {
		db = db.Where("subject_id < ?", uint64(to.Unix()))
	}
	var row struct {
		Days     int    `gorm:"column:days"`
		FirstDay uint64 `gorm:"column:first_day"`
		LastDay  uint64 `gorm:"column:last_day"`
	}
	if err := db.Select("COUNT(*) AS days, COALESCE(MIN(subject_id), 0) AS first_day, COALESCE(MAX(subject_id), 0) AS last_day").
		Scan(&row).Error; err != nil {
		return out, err
	}
	out.Days = row.Days
	out.FirstDay = row.FirstDay
	out.LastDay = row.LastDay
	return out, nil
}

// CountEvalCases 数金标集规模（`subject_type='eval'` 的行数，按 kind 过滤）。
//
// **INNER JOIN 是故意的**：kind 未知的行不属于这次查询的对象（不是"结果行被
// 藏起来"）。金标集是 T-48 的种子资产，本期只有读。
func (r *Repo) CountEvalCases(ctx context.Context, kind string) (int, error) {
	db := r.ctx(ctx).Table("mechops_anomaly_results r").
		Joins("JOIN mechops_anomaly_models m ON m.id = r.model_id").
		Where("r.subject_type = ?", mechops.AnomalySubjectEval)
	if kind != "" {
		db = db.Where("m.kind = ?", kind)
	}
	var n int64
	if err := db.Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// ---------------------------------------------------------------------------
// 归并输入 / 质量样本（与 T-18 的 ScanShadow 同源谓词）
// ---------------------------------------------------------------------------

// ScanMergeInput 实现 biz.AIEvalRepo：取窗口内的设备级 mechops 告警。
//
// 与 `ScanShadow`（symptom.go）的差别只有两处，都是 T-46 需要的、而 T-18 不需要的：
// 多取 `rule`（→ fault_code）与 `title`（相似度输入）。**谓词一个字符不差**：
// 都走 `applyDeviceIncidentScope`，JOIN 也逐字同构（含 shadowFaMembershipSubquery
// 的存量兜底）—— 两个口径若不同源，压缩比与收敛比就不可比。
//
// 窗口 `[From, To)` 半开、时区基准由调用方给（见文件头第 3 条）。
func (r *Repo) ScanMergeInput(ctx context.Context, q biz.MergeScanQuery) ([]biz.MergeRow, int64, error) {
	limit := q.Limit
	if limit <= 0 || limit > shadowScanLimit {
		limit = shadowScanLimit
	}
	db := applyDeviceIncidentScope(r.ctx(ctx).Table("alert_incidents i")).
		Select(`i.id AS incident_id,
			COALESCE(i.fa_id, fm.fa_id, 0) AS fa_id,
			COALESCE(fa.fa_code, '') AS fa_code,
			COALESCE(i.rule, '') AS rule_key,
			COALESCE(i.fault_family, '') AS fault_family,
			COALESCE(i.title, '') AS title,
			COALESCE(s.level_code, '') AS level_code,
			CASE WHEN COALESCE(s.level_code, '') = '' THEN COALESCE(i.labels_json, '') ELSE '' END AS labels_json,
			i.first_fired_at AS first_fired_at`).
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Joins("LEFT JOIN "+shadowFaMembershipSubquery+" ON fm.resource_id = s.primary_resource_id").
		Joins("LEFT JOIN mechops_functional_assets fa ON fa.id = COALESCE(i.fa_id, fm.fa_id)").
		Where("i.first_fired_at >= ? AND i.first_fired_at < ?", q.From, q.To)
	// 可选谓词在 Go 里拼（与 noiseRows / ScanShadow 同一做法）：不用
	// `(? = 0 OR ...)` 的占位符技巧，它会让绑定参数个数依赖分支，容易错位。
	if q.FaID > 0 {
		db = db.Where("COALESCE(i.fa_id, fm.fa_id) = ?", q.FaID)
	}
	if q.SectionCode != "" {
		db = db.Where("s.section_code = ?", q.SectionCode)
	}
	if len(q.Domains) > 0 {
		db = db.Where("s.dom IN ?", q.Domains)
	}
	if q.NewestFirst {
		// "最近的 N 条"：先时间降序、再 id 降序，让同刻的行也有稳定次序
		// （否则同一批数据的两次采样会取到不同的行 —— 可复现性从这里开始）。
		db = db.Order("i.first_fired_at DESC").Order("i.id DESC")
	} else {
		db = db.Order("i.first_fired_at ASC").Order("i.id ASC")
	}
	rows := []biz.MergeRow{}
	// +1 只为了识别截断，不返回给调用方。
	scanned := db.Limit(limit + 1)
	if err := scanned.Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	total := int64(len(rows))
	if len(rows) > limit {
		rows = rows[:limit]
	}
	// 空表返回 (空切片, 0, nil) —— 不报错。空窗口是正常状态，不是故障。
	return rows, total, nil
}

// ---------------------------------------------------------------------------
// 模型种子（Migrate 无条件调用）
// ---------------------------------------------------------------------------

// anomalyModelSeeds 是两条 AI 线的模型种子（**代码的运行契约，不是业务目录**）。
//
// 为什么它必须在 `Migrate` 里无条件种（放在 `if !seed` 之前）：模型注册表不是
// 运维该录的类型/指标/级别，而是"缺它则 worker 无处写结果、报表读不到 model
// 行"的运行前提。`seed=false` 的部署（不重置目录）也必须把它补上。
//
// `StageEnteredAt` 在下面用 now 填 —— **只在行不存在时**。
func anomalyModelSeeds(now time.Time) []mechops.AnomalyModel {
	merge := mechops.MergeParams{
		WindowSeconds:   mechops.DefaultMergeWindowSeconds,
		MinSimBP:        mechops.DefaultMergeMinSimBP,
		MaxClusterCodes: mechops.DefaultMergeMaxClusterCodes,
	}
	quality := mechops.QualityParams{
		TargetTop5BP:   mechops.DefaultQualityTargetTop5BP,
		SamplesPerRun:  mechops.DefaultQualitySamplesPerRun,
		MinGoldenCases: mechops.DefaultQualityMinGoldenCases,
	}
	return []mechops.AnomalyModel{
		{
			ModelCode:      mechops.AnomalyModelCodeMerge,
			Kind:           mechops.AnomalyKindMerge,
			Stage:          mechops.AnomalyStageShadow,
			StageEnteredAt: now,
			ModelVersion:   1,
			ParamsJSON:     merge.JSON(),
			ParamsHash:     merge.Hash(),
			Enabled:        true,
		},
		{
			ModelCode:      mechops.AnomalyModelCodeRootCauseQuality,
			Kind:           mechops.AnomalyKindRootCause,
			Stage:          mechops.AnomalyStageShadow,
			StageEnteredAt: now,
			ModelVersion:   1,
			ParamsJSON:     quality.JSON(),
			ParamsHash:     quality.Hash(),
			Enabled:        true,
		},
	}
}

// ensureAnomalyModels 幂等地种下两条模型行。
//
// 三条必须成立的语义：
//
//  1. **行已存在就什么都不改** —— 尤其 `stage_entered_at`。它是"影子 2 周"的
//     唯一计时起点，**不可重算**；重启 / 重部署 / 迁移都不能把两周清零。
//  2. **`params_hash` 的空缺会被补上**（老行手改过 params_json 但没写 hash 的
//     情形）—— 这不是"覆盖运维的值"，而是补一个派生列。
//  3. **不覆盖运维改过的 `stage` / `params_json` / `enabled`**：冲突走
//     `DoNothing`，没有任何 UPDATE 触及这三列。
func ensureAnomalyModels(db *gorm.DB) error {
	seeds := anomalyModelSeeds(time.Now())
	for i := range seeds {
		if err := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "model_code"}},
			DoNothing: true,
		}).Create(&seeds[i]).Error; err != nil {
			return fmt.Errorf("ensure anomaly model %s: %w", seeds[i].ModelCode, err)
		}
		// 只补空的派生列（params_hash）；WHERE params_hash = '' 让它幂等且
		// 不改任何运维写的值。
		if err := db.Model(&mechops.AnomalyModel{}).
			Where("model_code = ? AND params_hash = ?", seeds[i].ModelCode, "").
			UpdateColumn("params_hash", seeds[i].ParamsHash).Error; err != nil {
			return fmt.Errorf("backfill anomaly model params_hash %s: %w", seeds[i].ModelCode, err)
		}
	}
	return nil
}
