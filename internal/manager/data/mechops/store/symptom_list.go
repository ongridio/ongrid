package store

// T-23 下钻：**点一个功能体，看它聚合出了哪些症状**。
//
// 为什么单独一个文件：symptom.go 是影子扫描（读设备级行），
// symptom_convergence.go 是正式收敛比（按族折叠），symptom_write.go 是写入。
// 这里是第三种读法 —— 「按 fa_id 分页列症状行」，键、排序、返回形状都不同。
//
// 四条口径写在这里，改之前先读：
//
//  1. **只读 alert_incidents，不加表不加视图**（表数保持 27）。症状行仍然是
//     `scope='mechops' AND scope_type='fa'` 的一行，判据与全部读侧隔离同一处
//     （biz.SymptomScopeTypeFA）。**再加一道 `parent_id IS NULL`**：症状是父、
//     证据是子，自相矛盾的"fa 行带 parent_id"不许进列表（详见 filter() 里的注释）。
//  2. **evidence_count 用一条聚合查询批量取**（`GROUP BY parent_id WHERE
//     parent_id IN (...)`），不是逐条 COUNT。当前页 20 条 → 1 次往返；逐条数
//     就是 20 次，而且面板一打开就会跳 20 次数。
//  3. **证据含已恢复的**（不加 `status <> 'resolved'`）：绑过的证据都是这条
//     症状的证据，只数活跃证据会让"处置完成的症状"变成 0 条 —— 而它恰恰是
//     收敛得最好的样本（与 ScanSymptomConvergence 同一口径）。
//  4. **排序 last_fired_at DESC, id DESC**：面板要看的是"最近还在动的那条"。
//     加 id 是决定性兜底：同一拍写入的多条症状 last_fired_at 完全相同，只按时间
//     排会让分页在两次请求之间漏行/重行。
//
// 站点 / 域过滤走 LEFT JOIN mechops_alert_scope：症状自身没有 site_code / dom
// 列（这两个值只存在于 1:1 投影表）。**LEFT 而不是 INNER**：投影积压时症状行
// 仍然要能看见（INNER 会让整张列表在投影落后的那几秒里凭空空掉）；而域过滤
// 一旦生效（`sc.dom IN (?)`），未投影行自然落到 NULL 被排除 —— fail-closed，
// 与 ScanSymptomConvergence 逐字一致。

import (
	"context"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// symptomListMaxPageSize 是 store 侧的防御上限，与 biz 的
// SymptomListMaxPageSize 对齐（业务上限在 biz / handler 各有一道，这里是第三道：
// 实现可以被直接调用，不应该依赖调用方先规范化）。
const symptomListMaxPageSize = 100

// symptomListScanRow 是 SQL 层的扫描目标（列名与 Select 别名一一对应）。
//
// 时间列直接扫进 time.Time / *time.Time：SQLite 存的是带偏移的字符串、MySQL
// 是 DATETIME，gorm 两种方言都会走驱动的时间解析；自己转字符串再 parse 会在
// 偏移写法上出错（这正是 first_fired_at 时区坑的同一条根因）。
type symptomListScanRow struct {
	ID          uint64     `gorm:"column:id"`
	FaID        uint64     `gorm:"column:fa_id"`
	FaultFamily string     `gorm:"column:fault_family"`
	Status      string     `gorm:"column:status"`
	LevelCode   string     `gorm:"column:level_code"`
	Title       string     `gorm:"column:title"`
	LabelsJSON  string     `gorm:"column:labels_json"`
	FirstFired  time.Time  `gorm:"column:first_fired_at"`
	LastFired   time.Time  `gorm:"column:last_fired_at"`
	EventCount  uint64     `gorm:"column:event_count"`
	ResolvedAt  *time.Time `gorm:"column:resolved_at"`
}

// ListSymptoms 按功能体分页列症状行，每条带证据条数。
//
// 三件事按顺序做（顺序有意义：先数总数，空就直接返回，不扫行也不做聚合）：
//  1. COUNT(*) 拿分页器的 total（谓词与列表完全一致，否则"第 2 页是空的、
//     但 total 说还有 40 条"）；
//  2. 取当前页的行；
//  3. 一条 GROUP BY 批量补 evidence_count。
func (r *Repo) ListSymptoms(ctx context.Context, q biz.SymptomQuery) ([]biz.SymptomListRow, int64, error) {
	filter := func() *gorm.DB {
		db := r.ctx(ctx).Table("alert_incidents i").
			Joins("LEFT JOIN mechops_alert_scope sc ON sc.incident_id = i.id").
			Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
			Where("i.scope_type = ?", biz.SymptomScopeTypeFA).
			// parent_id IS NULL 是**第二道隔离**（第一道是 scope_type='fa'）：
			// 症状是父，parent_id 恒为 NULL；证据行的 scope_type 是 'resource'。
			// 所以"scope_type='fa' 且有 parent_id"是一条**自相矛盾的行** ——
			// 数据契约上不该存在，但迁移/修复脚本写错一次就会有。
			//
			// 后果不对称，所以值得一行谓词：漏进来的话，前端下钻会把它显示成
			// "一条症状"（人看不出它其实是证据行），排查时先怀疑聚合算法、再怀疑
			// 数据，两天起步；而多这一行的代价是零（走同一个 parent_id 索引）。
			//
			// ⚠️ 必须留在 filter() 里：COUNT 与分页 SELECT 共用同一份谓词，
			// 写两处就会出现"total 比 items 多 1 条"的错位。
			Where("i.parent_id IS NULL")
		// 可选谓词在 Go 里拼（与 ScanShadow / noiseRows 同一做法）：
		// `(? = 0 OR ...)` 的占位符技巧会让绑定参数个数依赖分支，容易错位。
		if q.FaID > 0 {
			db = db.Where("i.fa_id = ?", q.FaID)
		}
		if q.SiteCode != "" {
			db = db.Where("sc.site_code = ?", q.SiteCode)
		}
		switch q.Status {
		case biz.SymptomStatusResolved:
			db = db.Where("i.status = ?", biz.SymptomStatusResolved)
		case biz.SymptomStatusOpen:
			// 两态投影：ack / silenced 仍属"未恢复"，见 SymptomQuery.Status。
			db = db.Where("i.status <> ?", biz.SymptomStatusResolved)
		}
		if len(q.Domains) > 0 {
			db = db.Where("sc.dom IN ?", q.Domains)
		}
		return db
	}

	var total int64
	if err := filter().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		// 空结果是**正常状态**：返回空切片而不是 nil，前端拿 null 会崩。
		return []biz.SymptomListRow{}, 0, nil
	}

	page, size := q.Page.Page, q.Page.PageSize
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = biz.SymptomListDefaultPageSize
	}
	if size > symptomListMaxPageSize {
		size = symptomListMaxPageSize
	}

	var scan []symptomListScanRow
	err := filter().
		Select(`i.id AS id,
			COALESCE(i.fa_id, 0) AS fa_id,
			COALESCE(i.fault_family, '') AS fault_family,
			i.status AS status,
			COALESCE(sc.level_code, '') AS level_code,
			i.title AS title,
			i.labels_json AS labels_json,
			i.first_fired_at AS first_fired_at,
			i.last_fired_at AS last_fired_at,
			i.event_count AS event_count,
			i.resolved_at AS resolved_at`).
		Order("i.last_fired_at DESC").Order("i.id DESC").
		Offset((page - 1) * size).Limit(size).
		Scan(&scan).Error
	if err != nil {
		return nil, 0, err
	}
	if len(scan) == 0 {
		// 超出末页：total 仍如实返回（分页器要它），items 是 []。
		return []biz.SymptomListRow{}, total, nil
	}

	ids := make([]uint64, 0, len(scan))
	for _, row := range scan {
		ids = append(ids, row.ID)
	}
	counts, err := r.countEvidenceByParents(ctx, ids)
	if err != nil {
		return nil, 0, err
	}

	out := make([]biz.SymptomListRow, 0, len(scan))
	for _, row := range scan {
		out = append(out, biz.SymptomListRow{
			ID:            row.ID,
			FaID:          row.FaID,
			FaultFamily:   row.FaultFamily,
			Status:        row.Status,
			LevelCode:     row.LevelCode,
			Title:         row.Title,
			LabelsJSON:    row.LabelsJSON,
			FirstFiredAt:  row.FirstFired,
			LastFiredAt:   row.LastFired,
			EventCount:    row.EventCount,
			ResolvedAt:    row.ResolvedAt,
			EvidenceCount: counts[row.ID],
		})
	}
	return out, total, nil
}

// countEvidenceByParents 一条查询取"每个症状聚了多少条证据"。
//
// `parent_id IN (?)` 只对本页 ≤100 个 id 展开，走 idx_alert_incidents_parent_id。
// 没有任何证据的症状不会出现在 GROUP BY 结果里 → map 缺 key = 0 条（不是错误）。
func (r *Repo) countEvidenceByParents(ctx context.Context, ids []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ParentID uint64 `gorm:"column:parent_id"`
		Evidence int    `gorm:"column:evidence"`
	}
	err := r.ctx(ctx).Table("alert_incidents").
		Select("parent_id AS parent_id, COUNT(*) AS evidence").
		Where("parent_id IN ? AND deleted_at IS NULL", ids).
		Group("parent_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ParentID] = row.Evidence
	}
	return out, nil
}
