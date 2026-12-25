package store

// T-23 下钻：**点一个功能体，看它聚合出了哪些症状**。
//
// 为什么单独一个文件：symptom.go 是影子扫描（读设备级行），
// symptom_convergence.go 是正式收敛比（按族折叠），symptom_write.go 是写入。
// 这里是第三种读法 —— 「按 fa_id 分页列症状行」，键、排序、返回形状都不同。
//
// 四条口径写在这里，改之前先读：
//
//  1. **只读 alert_incidents，不加表不加视图**（表数保持不变）。症状行仍然是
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
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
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
		// D-10: subtree form of site_code + section filter for the big-screen
		// open-symptom KPI. Empty slices/strings add no predicate.
		if len(q.SiteCodes) > 0 {
			db = db.Where("sc.site_code IN ?", q.SiteCodes)
		}
		if q.SectionCode != "" {
			db = db.Where("sc.section_code = ?", q.SectionCode)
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
		// T-51 F 读面行级隔离（PRD-001 §2.2.5）：F 拿到 alerts:list 之后症状列表
		// 也要收窄。判据是 **FA 成员**：症状挂在功能体上，没有自己的 resource 列，
		// "这条症状背后有没有一台我能看的设备"只能查 mechops_fa_members。
		//
		// ⚠️ 必须留在 filter() 里 —— COUNT 与分页 SELECT 共用同一份谓词（同 parent_id）。
		// 空串不拼（非 F 的 SQL 逐字节不变）。
		if q.FieldUserID != "" {
			db = db.Where("i.fa_id IN (SELECT m.fa_id FROM mechops_fa_members m WHERE m.delete_marker = 0 AND m.resource_id IN "+
				biz.FieldScopedResourceIDsSubquery+")", q.FieldUserID, q.FieldUserID)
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

// ---------------------------------------------------------------------------
// T-29 症状转单的读模型：GetSymptomForOrder
// ---------------------------------------------------------------------------

// symptomOrderScanRow 是症状行 + 投影列 + 锚点的扫描目标（列名与 Select 别名
// 一一对应）。
type symptomOrderScanRow struct {
	ID               uint64    `gorm:"column:id"`
	FaID             uint64    `gorm:"column:fa_id"`
	FaCode           string    `gorm:"column:fa_code"`
	FaultFamily      string    `gorm:"column:fault_family"`
	Status           string    `gorm:"column:status"`
	LevelCode        string    `gorm:"column:level_code"`
	Title            string    `gorm:"column:title"`
	LabelsJSON       string    `gorm:"column:labels_json"`
	FirstFiredAt     time.Time `gorm:"column:first_fired_at"`
	AnchorResourceID uint64    `gorm:"column:anchor_resource_id"`
}

// GetSymptomForOrder 是"症状 → 工单"的一次性读模型（T-29）。
//
// 两条 SQL，都不是逐条 COUNT：
//
//	① 症状行本身（fa_id / fault_family / status / 标题 / first_fired_at /
//	   投影表的 level_code 与 primary_resource_id / FA 的 fa_code）；
//	② 证据按**设备**分组（`GROUP BY COALESCE(primary_resource_id,0)`）：一组
//	   一行，同时给出"这台设备有几条证据"与设备 id 集合。
//
// 为什么 ② 按设备分组而不是按证据行取：证据条数可能上千，而工单要的是
// **设备集合**（resource_ids_json）加**总条数**（evidence_count 文案）。
// 按设备分组的结果行数被设备数上界，一次查询就给全两个数，不用第三条 SQL。
//
// 判据与 ListSymptoms 逐字一致（scope='mechops' + scope_type='fa' +
// parent_id IS NULL + deleted_at IS NULL，站点/域不过滤 —— 域校验在 biz 层
// 用锚点设备的 dom 做）。**不是症状行 → errs.ErrNotFound**。
func (r *Repo) GetSymptomForOrder(ctx context.Context, symptomID uint64) (*biz.SymptomOrderSource, error) {
	if symptomID == 0 {
		return nil, fmt.Errorf("%w: symptom", errs.ErrNotFound)
	}
	var row symptomOrderScanRow
	res := r.ctx(ctx).Table("alert_incidents i").
		// LEFT JOIN 投影表：投影积压时症状行仍然要能转单（level / 锚点走
		// labels_json 兜底），INNER JOIN 会让"投影落后两秒"变成 404。
		Joins("LEFT JOIN mechops_alert_scope sc ON sc.incident_id = i.id").
		// LEFT JOIN FA 只为标题用的 fa_code；FA 被删也照转（fa_id 仍在行上）。
		Joins("LEFT JOIN mechops_functional_assets fa ON fa.id = i.fa_id AND fa.delete_marker = 0").
		Select(`i.id AS id,
			COALESCE(i.fa_id, 0) AS fa_id,
			COALESCE(fa.fa_code, '') AS fa_code,
			COALESCE(i.fault_family, '') AS fault_family,
			i.status AS status,
			COALESCE(sc.level_code, '') AS level_code,
			i.title AS title,
			i.labels_json AS labels_json,
			i.first_fired_at AS first_fired_at,
			COALESCE(sc.primary_resource_id, 0) AS anchor_resource_id`).
		Where("i.id = ?", symptomID).
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		Where("i.scope_type = ?", biz.SymptomScopeTypeFA).
		Where("i.parent_id IS NULL").
		Limit(1).
		Scan(&row)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		// 调用方拿 symptom id 打进来，找不到就该 404：拿一条证据行去转单会
		// 建出一张指向错对象的单，而且不报错。
		return nil, fmt.Errorf("%w: symptom %d", errs.ErrNotFound, symptomID)
	}

	src := &biz.SymptomOrderSource{
		ID:           row.ID,
		FaID:         row.FaID,
		FaCode:       row.FaCode,
		FaultFamily:  row.FaultFamily,
		Status:       row.Status,
		Title:        row.Title,
		FirstFiredAt: row.FirstFiredAt,
		// 级别口径：投影表优先、labels 兜底（与 shadowRowLevel /
		// SymptomLevelOf 同一条），解析不出是空串（biz 落 P3）。
		LevelCode: "",
		// 锚点同理：0 = 未投影 → labels.resource_id 兜底。
		AnchorResourceID: biz.SymptomResourceIDOf(row.AnchorResourceID, row.LabelsJSON),
	}
	if level, ok := biz.SymptomLevelOf(row.LevelCode, row.LabelsJSON); ok {
		src.LevelCode = level
	}

	groups, err := r.symptomEvidenceGroups(ctx, symptomID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		src.EvidenceCount += g.N
		if g.ResourceID == 0 {
			// 未投影的证据行：条数照算（它真实存在），但设备集合里不写 0。
			continue
		}
		if len(src.EvidenceResourceIDs) >= biz.SymptomOrderMaxEvidence {
			continue
		}
		src.EvidenceResourceIDs = append(src.EvidenceResourceIDs, g.ResourceID)
	}
	return src, nil
}

// symptomEvidenceGroups 按设备分组数证据（一条 SQL，结果行数被设备数上界）。
type symptomEvidenceGroup struct {
	ResourceID uint64 `gorm:"column:resource_id"`
	N          int    `gorm:"column:n"`
}

func (r *Repo) symptomEvidenceGroups(ctx context.Context, symptomID uint64) ([]symptomEvidenceGroup, error) {
	var rows []symptomEvidenceGroup
	err := r.ctx(ctx).Table("alert_incidents e").
		Joins("LEFT JOIN mechops_alert_scope sc ON sc.incident_id = e.id").
		Select("COALESCE(sc.primary_resource_id, 0) AS resource_id, COUNT(*) AS n").
		Where("e.parent_id = ? AND e.deleted_at IS NULL", symptomID).
		Group("COALESCE(sc.primary_resource_id, 0)").
		Order("resource_id asc").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}
