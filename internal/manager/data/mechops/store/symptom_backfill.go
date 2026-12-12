package store

import (
	"context"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// T-04 存量补写：把降级版上线前的老告警的 fa_id 补上。
//
// 为什么需要补写：写侧（evaluator → UpsertIncidents）只覆盖"上线之后又响了一次"
// 的告警。一条挂了 3 天没再触发的告警永远不会经过写侧，它会一直 fa_id=NULL，
// 于是报表的归因率永远偏低、overall_ratio 被拉低 —— 而"聚合算法弱"和"归因率低"
// 是两件事，混在一起看会得出错误的结论（设计 1.4.2）。
//
// 补写只做一件事：`fa_id IS NULL` 的行，按 resource_id 反查出归属就写上。
// 三条纪律：
//
//  1. **不覆盖已有值**（`WHERE fa_id IS NULL`）：补写跑在 worker 里、写入侧跑在
//     evaluator 里，两者完全并发。没有这个条件，一轮补写会把写入侧刚算出的新归属
//     改回旧值。
//  2. **查不到就不写**：它们本来就是 NULL，再写一次 NULL 是无意义的写放大，而且
//     一旦写入侧将来算出了归属，这轮补写不该把它抹回去。
//  3. **游标用 i.id > afterID**：补写是边扫边写，OFFSET 会因为上一批被更新
//     （不再命中 WHERE fa_id IS NULL）而跳过行。

// symptomBackfillBatch 是一批的行数上限（与 evaluatorBatchSize 同量级：500 行
// 一条语句，远低于两个方言的绑定变量上限）。
const symptomBackfillBatch = 500

// ListFaIDMissing 按 id 游标取 fa_id 仍为 NULL 的 mechops 告警。
//
// 只返回能定位到 resource_id 的行：拿不到 resource_id（没被投影进
// mechops_alert_scope）的行补不出来，跳过 —— 但**仍要出现在游标推进里**，
// 否则一条没有 resource_id 的老行会把游标永久卡住。
func (r *Repo) ListFaIDMissing(ctx context.Context, afterID uint64, limit int) ([]biz.ShadowRow, error) {
	if limit <= 0 || limit > symptomBackfillBatch {
		limit = symptomBackfillBatch
	}
	var rows []biz.ShadowRow
	if err := r.ctx(ctx).Table("alert_incidents i").
		Select(`i.id AS incident_id,
			COALESCE(s.primary_resource_id, 0) AS resource_id,
			COALESCE(s.section_code, '') AS section_code,
			COALESCE(i.fault_family, '') AS fault_family,
			i.first_fired_at AS first_fired_at`).
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Where("i.scope = ? AND i.deleted_at IS NULL AND i.fa_id IS NULL AND i.id > ?", "mechops", afterID).
		Order("i.id ASC").Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// SetIncidentFaIDs 批量补写 fa_id，返回**实际被更新**的行数。
//
// 事务包住一批：部分成功会让"游标已经推进"和"这批只写了一半"同时成立，补写就
// 永远补不齐（下一轮从更靠后的 id 开始，漏掉的那几条再无机会）。
func (r *Repo) SetIncidentFaIDs(ctx context.Context, sets []biz.IncidentFaIDSet) (int64, error) {
	if len(sets) == 0 {
		return 0, nil
	}
	var updated int64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		for _, set := range sets {
			if set.IncidentID == 0 || set.FaID == 0 {
				// FaID=0 不是合法功能体 id（自增从 1 开始），防御性跳过。
				continue
			}
			res := tx.Table("alert_incidents").
				Where("id = ? AND fa_id IS NULL", set.IncidentID).
				Update("fa_id", set.FaID)
			if res.Error != nil {
				return res.Error
			}
			updated += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}
