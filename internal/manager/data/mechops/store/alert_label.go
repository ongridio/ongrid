package store

// T-21 告警标注的读写侧（mechops_alert_labels，第 27 张表；T-32 之后是 28 张，
// T-34 之后全库共 **30** 张）。
//
// 一个文件一个关注点：symptom.go 是"读症状聚合报表"，symptom_backfill.go 是
// "写存量回填"，这里是"标注 CRUD + 标注率统计 + 评测集导出"。三件事互不
// 相关，塞进同一个文件会让任一处改动都要重新读另外两处。
//
// 三条口径写死在这里，改之前先看 biz/mechops/label_uc.go 的报表说明：
//
//  1. **标注率按 i.resolved_at 切窗，导出按 l.labeled_at 切窗** —— 两者
//     **故意不同**。分子分母必须同一切窗维度（否则比率可以 >100%），而导出的
//     自然维度是"最近标了什么"。统一掉其中一个就会错，所以两处都写了理由。
//  2. **域过滤一律 LEFT JOIN mechops_alert_scope** —— INNER JOIN 会静默丢掉
//     未投影的 incident（ProjectScopes 在 resource_id==0 时 continue），分母
//     变小、标注率虚高。LEFT JOIN 下未投影行被计入并单独报 unprojected。
//  3. **SQL 里没有日期函数、没有 JSON 函数** —— 方言不通（T-55 踩过）。
//     labeled_at / resolved_at 的比较只传参数。
//
// 需要重新评估的触发条件（写进代码，不留口头约定）：
//   - 标注率单次 p95 > 2s，或 366 天窗口成为常态 → 给 alert_incidents.resolved_at
//     加索引（会签边界只批过 T-18 的两列，本期不加）。

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// 编译期保证 *Repo 实现新端口（bootstrap 把同一个 *Repo 交给所有消费方，
// 少一个方法只会在打二进制时才暴露 —— 而 manager 二进制在没装 cgo 的机器上
// 根本打不出来）。
var _ biz.LabelRepo = (*Repo)(nil)

// T-53：清理端口（两张表的硬删 + 过期行计数）。同一个 *Repo 同时满足它 ——
// 编译期声明，因为"少一个方法"只会在装机时才暴露，而 manager 二进制在没装
// cgo 的机器上根本打不出来。
var _ biz.RetentionRepo = (*Repo)(nil)

// closedOrderSubquery 是"有已关闭工单"的 incident 集合。
//
// 为什么是派生表 + DISTINCT 而不是 EXISTS：工单 ↔ incident 是**多对一**
// （重开、二次返修），直接 join 会让一条 incident 被数多遍，分母虚高。
// 排除软删工单：一张被删掉的单不该继续把 incident 留在"被门禁覆盖"里。
const closedOrderSubquery = `(
	SELECT DISTINCT incident_id
	  FROM mechops_work_orders
	 WHERE delete_marker = 0
	   AND status = 'closed'
	   AND incident_id IS NOT NULL
) g`

// UpsertLabel 幂等写入一条标注。
//
// 用 ON CONFLICT DO UPDATE 而不是"先查后写"：两者在并发下结果不同，先查后写
// 会撞 uk_al_incident。DoUpdates 的列清单**不含 created_at**：标注"第一次被
// 写下来的时刻"是事实，覆写它会让审计时间线自相矛盾。
//
// 写入后回读一次：MySQL 的 ON DUPLICATE KEY UPDATE 与 SQLite 的 ON CONFLICT
// DO UPDATE 在"更新分支"下返回的 id / RowsAffected 语义不同（MySQL 返回 2、
// SQLite 返回 1），靠 LastInsertId 拿 id 还要额外写方言分支。uk 点查是一次
// 索引查询，比维护两套方言分支便宜。
func (r *Repo) UpsertLabel(ctx context.Context, l *biz.AlertLabelRow) error {
	if l == nil {
		return errors.New("mechops store: nil alert label")
	}
	row := &mechops.AlertLabel{
		IncidentID:         l.IncidentID,
		IsTrue:             l.IsTrue,
		RootCauseConfirmed: l.RootCauseConfirmed,
		Rework:             l.Rework,
		Note:               l.Note,
		LabeledBy:          l.LabeledBy,
		LabeledAt:          l.LabeledAt,
	}
	if err := r.ctx(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "incident_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"is_true", "root_cause_confirmed", "rework", "note",
			"labeled_by", "labeled_at", "updated_at",
		}),
	}).Create(row).Error; err != nil {
		return uniqueViolation(err)
	}
	got, err := r.GetLabel(ctx, l.IncidentID)
	if err != nil {
		return err
	}
	if got != nil {
		*l = *got
	}
	return nil
}

// GetLabel 按 incident_id 点查，走 uk_al_incident。
//
// **(nil, nil) = 还没标注**，不是错误。关单门禁靠这个二元判定区分
// "没标注 → 409" 与 "查不了 → 500"；把两种情形混成一种会把数据库故障报成
// 业务拒绝，运维会去催用户标注而不是查 bootstrap。
func (r *Repo) GetLabel(ctx context.Context, incidentID uint64) (*biz.AlertLabelRow, error) {
	var row mechops.AlertLabel
	err := r.ctx(ctx).Where("incident_id = ?", incidentID).Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &biz.AlertLabelRow{
		ID: row.ID, IncidentID: row.IncidentID,
		IsTrue: row.IsTrue, RootCauseConfirmed: row.RootCauseConfirmed, Rework: row.Rework,
		Note: row.Note, LabeledBy: row.LabeledBy, LabeledAt: row.LabeledAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}, nil
}

// labelRateSelect 是标注率的一条 SQL。
//
// ⚠️ 三个 SUM 谓词必须逐字与 JOIN 类型对应：
//   - `labeled` 用 `l.id IS NOT NULL`（LEFT JOIN 下右表为 NULL 才是未标注）。
//     写成 `l.incident_id = i.id` 会恒假（NULL 比较），分子永远是 0 —— 而且
//     报表看起来完全正常，只是全 0。这是本任务最容易写错的一行。
//   - `gated` 用派生表是否存在，`gated_labeled` 再把两者相乘。
//   - 数据缺口行（resolved_at IS NULL）不计入任何比率项，只进 data_gap。
//
// ⚠️ 数据缺口行的取法：WHERE 里用 `(窗口内 OR resolved_at IS NULL)` 把它们
// 拉进来，再在 SUM 里区分。不这么做就只能再发一条 COUNT 查询，两次查询会给出
// 可以互相矛盾的快照。
const labelRateSelect = `COALESCE(NULLIF(i.scope_type, ''), 'unknown') AS scope_type,
	COALESCE(SUM(CASE WHEN i.resolved_at IS NULL THEN 0 ELSE 1 END), 0) AS resolved,
	COALESCE(SUM(CASE WHEN i.resolved_at IS NOT NULL AND l.id IS NOT NULL THEN 1 ELSE 0 END), 0) AS labeled,
	COALESCE(SUM(CASE WHEN i.resolved_at IS NULL OR g.incident_id IS NULL THEN 0 ELSE 1 END), 0) AS gated,
	COALESCE(SUM(CASE WHEN i.resolved_at IS NULL OR g.incident_id IS NULL OR l.id IS NULL THEN 0 ELSE 1 END), 0) AS gated_labeled,
	COALESCE(SUM(CASE WHEN l.is_true = 'true' THEN 1 ELSE 0 END), 0) AS is_true_true,
	COALESCE(SUM(CASE WHEN l.is_true = 'false' THEN 1 ELSE 0 END), 0) AS is_true_false,
	COALESCE(SUM(CASE WHEN l.is_true = 'unknown' THEN 1 ELSE 0 END), 0) AS is_true_unknown,
	COALESCE(SUM(CASE WHEN l.root_cause_confirmed = 'confirmed' THEN 1 ELSE 0 END), 0) AS root_confirmed,
	COALESCE(SUM(CASE WHEN l.root_cause_confirmed = 'suspected' THEN 1 ELSE 0 END), 0) AS root_suspected,
	COALESCE(SUM(CASE WHEN l.root_cause_confirmed = 'unknown' THEN 1 ELSE 0 END), 0) AS root_unknown,
	COALESCE(SUM(CASE WHEN l.rework = 'yes' THEN 1 ELSE 0 END), 0) AS rework_yes,
	COALESCE(SUM(CASE WHEN l.rework = 'no' THEN 1 ELSE 0 END), 0) AS rework_no,
	COALESCE(SUM(CASE WHEN s.incident_id IS NULL THEN 1 ELSE 0 END), 0) AS unprojected,
	COALESCE(SUM(CASE WHEN i.resolved_at IS NULL THEN 1 ELSE 0 END), 0) AS data_gap`

// ScanLabelRate 是一个 scope_type 一行的标注率统计。
//
// 窗口是**半开区间** [From, To)：右边界不计入，否则同一条告警会同时属于相邻
// 两个窗口而重复计数。时区基准由调用方决定（与 ScanShadow 同一条纪律：
// resolved_at 由 time.Now() 写入，SQLite 存带偏移的文本，UTC 归一化会整体错开）。
func (r *Repo) ScanLabelRate(ctx context.Context, q biz.LabelRateQuery) ([]biz.LabelRateRow, error) {
	db := r.ctx(ctx).Table("alert_incidents i").
		Select(labelRateSelect).
		Joins("LEFT JOIN mechops_alert_labels l ON l.incident_id = i.id").
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Joins("LEFT JOIN "+closedOrderSubquery+" ON g.incident_id = i.id").
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		Where("i.status = ?", "resolved").
		Where("((i.resolved_at >= ? AND i.resolved_at < ?) OR i.resolved_at IS NULL)", q.From, q.To)
	if len(q.Domains) > 0 {
		// LEFT JOIN 下的 dom 过滤：非 admin 的 s.dom IN (...) 让未投影行自然落选
		// （fail-closed 不变），admin 不过滤时它们全部留下并计入 unprojected。
		db = db.Where("s.dom IN ?", q.Domains)
	}
	if q.SectionCode != "" {
		db = db.Where("s.section_code = ?", q.SectionCode)
	}
	if q.ScopeType != "" {
		// 过滤的是**显示值**：'unknown' 要能命中存量行的 scope_type=''。
		db = db.Where("COALESCE(NULLIF(i.scope_type, ''), 'unknown') = ?", q.ScopeType)
	}
	var rows []biz.LabelRateRow
	if err := db.Group("COALESCE(NULLIF(i.scope_type, ''), 'unknown')").
		Order("COALESCE(NULLIF(i.scope_type, ''), 'unknown') ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	// 空窗口返回空切片（不是 nil）：JSON 里必须是 []，前端拿 null 会崩。
	if rows == nil {
		rows = []biz.LabelRateRow{}
	}
	return rows, nil
}

// labelExportSelect 是评测集的 26 列投影。
//
// 三处**刻意不做兜底**（与 T-18 影子报表故意不同）：
//   - `fa_id` 不 COALESCE 到 fa_members 派生值：评测集要的是"模型上线时能看到
//     什么"，而模型在推理时看到的是 incident 行上的值。用派生兜底填进去，等于
//     训练集里塞了推理时拿不到的特征。
//   - 空 `fault_family`（”）保持空单元格，不与 other 合并：空串 = 未归类，
//     other = 已判定为其他。合并就是"把不知道当成它们一样"。
//   - 空 `note` 留空，不写 "NULL" 字面量：写它会让 pandas 读成字符串、
//     让 isna() 失效。
const labelExportSelect = `l.id AS label_id,
	l.incident_id AS incident_id,
	l.is_true AS is_true,
	l.root_cause_confirmed AS root_cause_confirmed,
	l.rework AS rework,
	l.note AS note,
	l.labeled_by AS labeled_by,
	l.labeled_at AS labeled_at,
	COALESCE(i.scope_type, '') AS scope_type,
	COALESCE(i.rule, '') AS rule_key,
	COALESCE(i.rule_name, '') AS rule_name,
	COALESCE(i.severity, '') AS severity,
	COALESCE(s.level_code, '') AS level_code,
	COALESCE(i.fa_id, 0) AS fa_id,
	COALESCE(fa.fa_code, '') AS fa_code,
	COALESCE(i.fault_family, '') AS fault_family,
	COALESCE(s.section_code, '') AS section_code,
	COALESCE(s.dom, '') AS dom,
	COALESCE(s.primary_resource_id, 0) AS primary_resource_id,
	COALESCE(res.resource_code, '') AS resource_code,
	i.first_fired_at AS first_fired_at,
	i.resolved_at AS resolved_at,
	i.event_count AS event_count,
	COALESCE(i.title, '') AS title,
	COALESCE(i.labels_json, '') AS labels_json`

// ListLabelsForExport 按 labeled_at 半开窗口取评测集行。
//
// 与 ScanLabelRate 的切窗维度**故意不同**：导出问"最近标了什么"（labeled_at
// 是自然维度），比率问"最近关闭的那些标了没有"（必须与分子同维度）。
//
// LIMIT n+1 只为识别截断：调用方拿到 total > len(rows) 时必须**拒绝**导出，
// 而不是部分导出 —— 数据集宁可不给，不可给一半（少 20% 会让 T-46 的指标
// 不可复现，且没人知道少了哪一段）。
func (r *Repo) ListLabelsForExport(ctx context.Context, q biz.LabelExportQuery) ([]biz.LabelExportRow, int64, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = biz.LabelExportMaxRows
	}
	if limit > biz.LabelExportMaxRows {
		limit = biz.LabelExportMaxRows
	}
	db := r.ctx(ctx).Table("mechops_alert_labels l").
		Select(labelExportSelect).
		Joins("JOIN alert_incidents i ON i.id = l.incident_id AND i.deleted_at IS NULL").
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Joins("LEFT JOIN mechops_functional_assets fa ON fa.id = i.fa_id").
		Joins("LEFT JOIN mechops_resources res ON res.id = s.primary_resource_id").
		Where("l.labeled_at >= ? AND l.labeled_at < ?", q.From, q.To)
	if len(q.Domains) > 0 {
		db = db.Where("s.dom IN ?", q.Domains)
	}
	if q.SectionCode != "" {
		db = db.Where("s.section_code = ?", q.SectionCode)
	}
	if q.FaID > 0 {
		db = db.Where("i.fa_id = ?", q.FaID)
	}
	if q.ScopeType != "" {
		db = db.Where("COALESCE(NULLIF(i.scope_type, ''), 'unknown') = ?", q.ScopeType)
	}
	var rows []biz.LabelExportRow
	if err := db.Order("l.labeled_at ASC").Order("l.id ASC").
		Limit(limit + 1). // +1 只为了识别截断，不返回给调用方
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	total := int64(len(rows))
	if len(rows) > limit {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []biz.LabelExportRow{}
	}
	return rows, total, nil
}

// RuleFalsePositive 数一个规则在窗口内的三态分布（T-19 的准入闸门用）。
//
// 窗口按 resolved_at 切，与 ScanLabelRate 同口径：规则准入用的误报率与报表
// 上的误报率必须是同一个数字，否则两条结论可以同时"正确"地互相矛盾。
//
// COALESCE(SUM(...), 0)：空集上 SUM 是 NULL，扫进 int 会报错。
func (r *Repo) RuleFalsePositive(ctx context.Context, ruleKey string, from, to time.Time) (biz.FPCounts, error) {
	var out biz.FPCounts
	err := r.ctx(ctx).Table("mechops_alert_labels l").
		Select(`COALESCE(SUM(CASE WHEN l.is_true = 'true' THEN 1 ELSE 0 END), 0) AS true_count,
			COALESCE(SUM(CASE WHEN l.is_true = 'false' THEN 1 ELSE 0 END), 0) AS false_count,
			COALESCE(SUM(CASE WHEN l.is_true = 'unknown' THEN 1 ELSE 0 END), 0) AS unknown_count`).
		Joins("JOIN alert_incidents i ON i.id = l.incident_id AND i.deleted_at IS NULL").
		Where("i.scope = ? AND i.rule = ?", "mechops", ruleKey).
		Where("i.resolved_at >= ? AND i.resolved_at < ?", from, to).
		Scan(&out).Error
	if err != nil {
		return biz.FPCounts{}, err
	}
	return out, nil
}

// CountAlertLabels 数"500 条告警（真/假）"这份金标集的实测条数（T-48）。
//
// 三条口径：
//
//  1. **只数 `is_true ∈ {true,false}`**：§7.2 的原话是"500 条告警（真/假）"。
//     `unknown` 是"还没答三问"，把它算进来等于让门槛靠"没答"达标 —— 与 T-46
//     的 evaluateMisMerge 同一个口径（unknown 不进任何一边）。
//  2. **窗口切 labeled_at**（与 ListLabelsForExport 同维度）：评测集问的是
//     "标了多少条"，自然维度是标注时刻。两个 from/to 都零值 = 全量。
//  3. **软删的告警不计**：JOIN 谓词与 ListLabelsForExport **逐字相同**
//     （`i.deleted_at IS NULL`）。删掉的告警上的标注不是标注；两处谓词若不同，
//     "报表里的规模"与"导出的行数"会各说一套。
func (r *Repo) CountAlertLabels(ctx context.Context, from, to time.Time) (int, error) {
	db := r.ctx(ctx).Table("mechops_alert_labels l").
		Joins("JOIN alert_incidents i ON i.id = l.incident_id AND i.deleted_at IS NULL").
		Where("l.is_true IN ?", []string{"true", "false"})
	if !from.IsZero() {
		db = db.Where("l.labeled_at >= ?", from)
	}
	if !to.IsZero() {
		db = db.Where("l.labeled_at < ?", to)
	}
	var n int64
	if err := db.Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// ---------------------------------------------------------------------------
// T-53：标注的保留期清理（1 年）
// ---------------------------------------------------------------------------

// PruneAlertLabels 硬删 labeled_at < before 的标注，**单次最多 limit 行**。
//
// 与 PruneHistory / PruneFAStateHistory 同一形状（先取这一批 id 再按 id 删）：
// 一条 DELETE 扫掉一年的量会把库锁住，分批 + 批间让出是既有约定。调用方用返回
// 的行数决定"还有没有下一批"，所以**必须**真的按 limit 截断 —— 返回 limit+1
// 或忽略 limit 都会让清理循环的退出条件失真。
//
// 切 `labeled_at` 而不是 `updated_at`：标注是"某个时刻做出的判断"，改一次备注
// 不该让它再活一年。代价是"一年前标的那条，昨天补了个备注，今天会被删" ——
// 可以接受，因为评测集（T-48 金标集）导出的窗口最长一年，超期的标注本来就不
// 在它的取数范围里。
//
// 风险与缓解：删掉一条标注会让对应 incident 的"关单门禁"重新变成"未标注"。
// 实际不可达 —— 标注只在关单时被要求（关单后 incident 已 resolved），而一年前
// 的 incident 不可能还开着；即便如此，本方法也只在 before（一年前）之后不动，
// 所以"刚关的单被删标注"这件事的窗口是零。
//
// FR-905：同一事务里先整行归档（含 incident_id / is_true / root_cause_confirmed /
// rework / note / labeled_by / labeled_at 等全部业务列），再删原行；归档失败
// 则回滚、不删除、返回错误。
func (r *Repo) PruneAlertLabels(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deleted int64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []mechops.AlertLabel
		if err := tx.Where("labeled_at < ?", before).
			Order("id asc").Limit(limit).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint64, len(rows))
		archived := make([]*mechops.ArchiveRow, len(rows))
		now := time.Now()
		for i := range rows {
			ids[i] = rows[i].ID
			payload, err := marshalArchivePayload(&rows[i])
			if err != nil {
				return err
			}
			archived[i] = newArchiveRow(mechops.ArchiveSourceAlertLabels, rows[i].ID, payload, now)
		}
		if err := insertArchiveRows(tx, archived); err != nil {
			return err
		}
		res := tx.Where("id IN ?", ids).Delete(&mechops.AlertLabel{})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// CountAlertLabelsBefore 数还有多少行过期标注（T-53 验收"清理后过期数据为 0"
// 的唯一可观测口径：回头数一遍，而不是相信"删了几行"的日志）。
func (r *Repo) CountAlertLabelsBefore(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.AlertLabel{}).
		Where("labeled_at < ?", before).Count(&n).Error
	return n, err
}
