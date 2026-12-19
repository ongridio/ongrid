package store

// T-18 正式版：症状行的写入与双向追溯。
//
// 症状仍然是 alert_incidents 的**一行**（scope_type='fa'，parent_id 为 NULL），
// 证据行通过 parent_id 指向它。文件分工：
//
//	symptom.go            影子扫描（预测口径，只读）
//	symptom_backfill.go   存量 fa_id 补写（只读 + 一次写回填）
//	symptom_write.go      ← 本文件：Pass A 的读写与双向追溯
//	symptom_reconcile.go  Pass B/C 的状态收敛
//	symptom_convergence.go 正式收敛比（事实口径）
//
// 三处**必须**保持的约束（改之前先各读一遍理由）：
//
//  1. **不复用 UpsertIncidents**。设备告警的写入口在创建分支硬编码
//     scope_type="resource"、更新分支无条件覆写 labels_json 与
//     `event_count = event_count + 1`、reopen 分支把 first_fired_at 设为本次
//     FiredAt —— 四条语义对症状全都不成立。往最热的写路径里塞 if 会让两种语义
//     互相污染，所以症状的写入独立成 UpsertSymptoms，共享的只是"先批量 SELECT
//     既有行、再 INSERT/UPDATE"这个**模式**。
//  2. **parent_id 只写 `WHERE parent_id IS NULL`**：一条证据一旦归属就不再改写。
//     这既是幂等保险（重试不会把证据挪到别的症状下），也是正确性保险（同一设备
//     的不同规则命中是不同 incident 行，不会互抢）。
//  3. **绝不软删症状行**。dedupe_key 是单列唯一索引（不与 deleted_at 复合），
//     软删会永久占住这条 key —— 症状再也建不回来。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// symptomEvidenceSelect 是证据行的统一投影（ListUnboundEvidence /
// ListSymptomEvidence 共用）。
//
// labels_json 只在投影表没有 level_code 时才带内容：症状组里最常见的行都已
// 被投影（projection tick 2s < 聚合 tick 30s），为 2000 行都搬一次 TEXT 列
// 是白花钱。真没投影到的那几行由 biz 用 labels 兜底解析 level 与 resource_id
// （SymptomLevelOf / SymptomResourceIDOf）。
const symptomEvidenceSelect = `i.id AS incident_id,
	COALESCE(s.primary_resource_id, 0) AS resource_id,
	COALESCE(r.resource_code, '') AS resource_code,
	COALESCE(i.fa_id, 0) AS fa_id,
	COALESCE(i.fault_family, '') AS fault_family,
	COALESCE(s.level_code, '') AS level_code,
	CASE WHEN COALESCE(s.level_code, '') = '' THEN i.labels_json ELSE '' END AS labels_json,
	COALESCE(s.section_code, '') AS section_code,
	COALESCE(fa.fa_code, '') AS fa_code,
	i.first_fired_at AS first_fired_at,
	i.last_fired_at AS last_fired_at,
	COALESCE(i.parent_id, 0) AS parent_id`

// symptomEvidenceJoins 是证据投影的三个 LEFT JOIN（都必须 LEFT：未投影的行也要
// 能被读到，否则"投影积压期间症状不建"会变成一个静默的数据空洞）。
const symptomEvidenceJoins = `LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id
LEFT JOIN mechops_resources r ON r.id = s.primary_resource_id
LEFT JOIN mechops_functional_assets fa ON fa.id = i.fa_id`

// ListUnboundEvidence 取"还没被任何症状认领"的设备级证据行（Pass A 的输入）。
//
// 谓词逐条都有理由，去掉任何一条都会产出一类错数据：
//   - `scope='mechops'`：alert 域自己的规则不参与机电的聚合；
//   - `scope_type <> 'fa'`：症状行永远不是证据（否则症状会把症状聚起来）；
//   - `parent_id IS NULL`：已归属的证据不重复参与（否则同一批证据每拍都被
//     重新绑定，event_count 会无限膨胀）；
//   - `status <> 'resolved'`：已恢复的证据不该再拉出一条新症状；
//   - `fa_id IS NOT NULL` 且 `fault_family <> ”`：没有功能体归属 / 未归类的行
//     逐条成组等于虚构收敛（降级版 §1.4.3），正式版更保守 —— **不聚合**。
//
// 排序 + LIMIT 让"哪一拍的哪 N 条"可复现；调用方用 limit+1 识别截断。
func (r *Repo) ListUnboundEvidence(ctx context.Context, limit int) ([]biz.EvidenceRow, error) {
	if limit <= 0 {
		limit = biz.SymptomEvidenceLimit
	}
	var out []biz.EvidenceRow
	err := r.ctx(ctx).Table("alert_incidents i").
		Select(symptomEvidenceSelect).
		Joins(symptomEvidenceJoins).
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		Where("COALESCE(i.scope_type, '') <> ?", biz.SymptomScopeTypeFA).
		Where("i.parent_id IS NULL").
		Where("i.status <> ?", alertmodel.StatusResolved).
		Where("i.fa_id IS NOT NULL").
		Where("COALESCE(i.fault_family, '') <> ''").
		Order("i.first_fired_at ASC").Order("i.id ASC").
		Limit(limit + 1). // +1 只为了识别截断，调用方自己不返回它
		Scan(&out).Error
	if err != nil {
		return nil, err
	}
	if len(out) > limit {
		out = out[:limit]
	}
	// 空表返回 (nil, nil)：没有待聚合的证据是**正常状态**，不是故障。
	return out, nil
}

// ListSymptomEvidence 是"症状 → 全部成员"（T-23 的下钻入口）。
//
// 症状 resolved 之后证据行**保留** parent_id（历史可追溯），所以这里返回的是
// "这个症状历史上绑定过的全部证据"，不是"当前活跃成员" —— 后者要再加
// `AND i.status <> 'resolved'`，属调用方的选择。
func (r *Repo) ListSymptomEvidence(ctx context.Context, symptomID uint64, limit int) ([]biz.EvidenceRow, error) {
	if symptomID == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = escalationScanLimit
	}
	var out []biz.EvidenceRow
	err := r.ctx(ctx).Table("alert_incidents i").
		Select(symptomEvidenceSelect).
		Joins(symptomEvidenceJoins).
		Where("i.parent_id = ? AND i.deleted_at IS NULL", symptomID).
		Order("i.first_fired_at ASC").Order("i.id ASC").
		Limit(limit).
		Scan(&out).Error
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetSymptomOfEvidence 是"成员 → 所属症状"（运营最常见的问法：这台设备的这条
// 告警被并到哪去了）。
//
// `(nil, nil)` = 这条告警没有父（普通设备告警 / 症状行自己 / 不存在的 id）：
// 那是**正常状态**，不是错误。把"没有父"报成 not-found 会让调用方没有干净的
// 分支可用（它们真正关心的只是"有没有"）。
func (r *Repo) GetSymptomOfEvidence(ctx context.Context, incidentID uint64) (*biz.SymptomRow, error) {
	if incidentID == 0 {
		return nil, nil
	}
	var child struct {
		ParentID *uint64 `gorm:"column:parent_id"`
	}
	res := r.ctx(ctx).Table("alert_incidents").
		Select("parent_id").
		Where("id = ? AND deleted_at IS NULL", incidentID).
		Scan(&child)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 || child.ParentID == nil || *child.ParentID == 0 {
		return nil, nil
	}
	var row alertmodel.Incident
	if err := r.ctx(ctx).Where("id = ? AND deleted_at IS NULL", *child.ParentID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 症状行被硬删了（不该发生，但不要因此让查询报错）。
			return nil, nil
		}
		return nil, err
	}
	out := toSymptomRow(&row)
	return &out, nil
}

// ListSymptomsByKeys 按 dedupe_key 批量取既有症状行。
//
// 用 `Unscoped` **不加**：症状永不软删，普通作用域就够了；加了反而会把将来可能
// 出现的软删行读成"不存在"，导致重复建行撞唯一键。
func (r *Repo) ListSymptomsByKeys(ctx context.Context, keys []string) (map[string]biz.SymptomRow, error) {
	out := make(map[string]biz.SymptomRow, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	var rows []alertmodel.Incident
	if err := r.ctx(ctx).Where("dedupe_key IN ?", keys).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].DedupeKey] = toSymptomRow(&rows[i])
	}
	return out, nil
}

// toSymptomRow 把库里的行投影成端口类型。
//
// LevelCode 从 labels_json 的 mechops_level 解析 —— alert_incidents 没有独立的
// level 列（level 在投影表 mechops_alert_scope 上），而症状行的权威级别只存在于
// 它自己的 label 里（Pass A 写、只升不降）。
func toSymptomRow(row *alertmodel.Incident) biz.SymptomRow {
	level, _ := biz.SymptomLevelOf("", row.LabelsJSON)
	out := biz.SymptomRow{
		ID: row.ID, DedupeKey: row.DedupeKey, Status: row.Status, LevelCode: level,
		Severity: row.Severity, EventCount: row.EventCount,
		FirstFiredAt: row.FirstFiredAt, LastFiredAt: row.LastFiredAt,
		ResolvedAt: row.ResolvedAt, FaultFamily: row.FaultFamily,
		LabelsJSON: row.LabelsJSON,
	}
	if row.FaID != nil {
		out.FaID = *row.FaID
	}
	return out
}

// UpsertSymptoms 在一个事务里完成"建/更新症状行 + 绑定证据"。
//
// 语义清单（每一条都对应设计里的一个验收项）：
//   - 首次 → INSERT，status='open'，event_count = 本批证据条数（至少 1）；
//   - 再次 → UPDATE，**不碰 status**（用户 ack/silence 过的症状不能被聚合打回
//     open；reopen 只发生在 Pass C，判据是"新证据的 first_fired_at 晚于
//     resolved_at"）；
//   - **不碰 resolved_at / resolved_by / deleted_at**；
//   - level **只升不降**（与 escalation.go 的 "escalation must not lower the
//     level" 同一口径），severity 跟着 level 走；
//   - `last_fired_at` 取"既有与本批的更晚者"，`first_fired_at` 取更早者
//     （症状的开始时间不该被后来的证据推后）；
//   - 证据绑定只在 `parent_id IS NULL` 时发生，返回的 Bound 是**实际**行数。
//
// 并发（多实例 / 重试）撞 dedupe_key 唯一索引时：捕获 uniqueViolation → 重读 →
// 走 UPDATE 分支，最终仍然是一行。这里不能靠"先 SELECT 再写"保证不撞：两个
// 实例可能同时 SELECT 到 nil。
func (r *Repo) UpsertSymptoms(ctx context.Context, batch []biz.SymptomUpsert) ([]biz.SymptomWrite, error) {
	if len(batch) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(batch))
	for _, b := range batch {
		if b.DedupeKey == "" {
			return nil, fmt.Errorf("%w: symptom upsert without dedupe_key", errs.ErrInvalid)
		}
		if b.FaID == 0 || b.FaultFamily == "" {
			// 这两个键是分组键，缺一个症状就失去了"同一设施 / 同一类故障"的
			// 立足点。宁可报错，也不要写一行无法解释的症状。
			return nil, fmt.Errorf("%w: symptom upsert needs fa_id and fault_family", errs.ErrInvalid)
		}
		keys = append(keys, b.DedupeKey)
	}
	out := make([]biz.SymptomWrite, 0, len(batch))
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		existing, err := loadSymptomRows(tx, keys)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, b := range batch {
			cur := existing[b.DedupeKey]
			if cur == nil {
				row := buildSymptomRow(b, now)
				if cerr := tx.Create(row).Error; cerr != nil {
					if !errors.Is(uniqueViolation(cerr), errs.ErrConflict) {
						return cerr
					}
					// 并发插入：另一个实例刚建了同一行。重读后走更新分支。
					var again alertmodel.Incident
					if ferr := tx.Where("dedupe_key = ?", b.DedupeKey).First(&again).Error; ferr != nil {
						return ferr
					}
					cur = &again
				} else {
					bound, berr := bindEvidence(tx, row.ID, b.EvidenceIDs)
					if berr != nil {
						return berr
					}
					// event_count 是"累计绑定的证据条数"。建行时先按 1 写，
					// 绑定成功后再校准成实际行数（不能绑到 0 条：一条症状至少
					// 意味着一条证据）。
					if counted := int64(bound); counted > 1 {
						if uerr := tx.Table("alert_incidents").Where("id = ?", row.ID).
							Update("event_count", counted).Error; uerr != nil {
							return uerr
						}
					}
					out = append(out, biz.SymptomWrite{ID: row.ID, Created: true, Bound: bound})
					continue
				}
			}
			// ---- UPDATE 分支 ----
			curLevel, _ := biz.SymptomLevelOf("", cur.LabelsJSON)
			level := biz.SymptomStrongerLevel(curLevel, b.LevelCode)
			total := cur.EventCount + b.EventCount
			anchor := symptomAnchorOf(cur.LabelsJSON)
			if anchor == 0 {
				anchor = b.AnchorResourceID
			}
			firstFired := cur.FirstFiredAt
			if !b.FirstFiredAt.IsZero() && (firstFired.IsZero() || b.FirstFiredAt.Before(firstFired)) {
				firstFired = b.FirstFiredAt
			}
			lastFired := cur.LastFiredAt
			if b.LastFiredAt.After(lastFired) {
				lastFired = b.LastFiredAt
			}
			updates := map[string]any{
				"labels_json": biz.SymptomLabels(anchor, level, b.FaID, b.FaultFamily, int(total)),
				"severity":    mechops.SeverityForLevel(level),
				"event_count": total,
				"title":       b.Title,
				"summary":     b.Summary,
				"description": b.Summary,
				// 更晚的 last_fired_at 让症状浮到 /alerts 顶部；更早的
				// first_fired_at 保留症状真正的开始时间（不被后来的证据推后）。
				"last_fired_at":  lastFired,
				"first_fired_at": firstFired,
			}
			// 注意**不写** status / resolved_at / resolved_by / deleted_at：
			// status 只由 ReconcileSymptoms 改（尊重人工 ack/silence）。
			if uerr := tx.Table("alert_incidents").Where("id = ?", cur.ID).Updates(updates).Error; uerr != nil {
				return uerr
			}
			bound, berr := bindEvidence(tx, cur.ID, b.EvidenceIDs)
			if berr != nil {
				return berr
			}
			out = append(out, biz.SymptomWrite{ID: cur.ID, Bound: bound})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// buildSymptomRow 把一次 upsert 变成待插入的症状行。
//
// status 固定 open：新建的症状意味着一批**未恢复**的证据，open 是唯一正确的
// 起点。source_type='custom' 与设备告警一致（alert_incidents.source_type 的既有
// 取值集合，新增取值会在 alert 域的统计里变成未分类）。
func buildSymptomRow(b biz.SymptomUpsert, now time.Time) *alertmodel.Incident {
	count := b.EventCount
	if count == 0 {
		count = 1
	}
	return &alertmodel.Incident{
		Title: b.Title, Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Severity: b.Severity, Status: alertmodel.StatusOpen,
		Summary: b.Summary, Description: b.Summary,
		DedupeKey: b.DedupeKey, LabelsJSON: b.LabelsJSON,
		AnnotationsJSON: "{}", EventCount: count,
		FirstFiredAt: b.FirstFiredAt, LastFiredAt: b.LastFiredAt,
		FaID: copyFaID(&b.FaID), FaultFamily: faultFamilyOrOther(b.FaultFamily),
		SourceType: "custom",
		// 显式给时间戳：GORM 的 autoCreateTime 也会填，但显式传同一个 now 让
		// "同一拍建的行时间一致"这件事可断言（测试与排障都靠它）。
		CreatedAt: now, UpdatedAt: now,
		// ParentID 留 nil：症状是父，不是证据。
	}
}

// bindEvidence 把证据行的 parent_id 指向症状，**只在它还是 NULL 时**。
//
// 用 Table(...) 而不是 Model(&Incident{})：需要完全控制生成的 SQL ——
//   - 不触发 autoUpdateTime（"被认领"不是这条告警的内容变化，改 updated_at 会让
//     别处按 updated_at 做的增量同步多捞一遍）；
//   - 不依赖 GORM 的软删子句注入（这里显式写 deleted_at IS NULL，两种方言一致）。
func bindEvidence(tx *gorm.DB, symptomID uint64, ids []uint64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	res := tx.Table("alert_incidents").
		Where("id IN ? AND parent_id IS NULL AND deleted_at IS NULL", ids).
		Update("parent_id", symptomID)
	if res.Error != nil {
		return 0, res.Error
	}
	return int(res.RowsAffected), nil
}

// loadSymptomRows 按 dedupe_key 批量读既有行（事务内用，不复用 ListSymptomsByKeys
// 是为了把 tx 拿在手里做读-写一致）。
func loadSymptomRows(tx *gorm.DB, keys []string) (map[string]*alertmodel.Incident, error) {
	var rows []*alertmodel.Incident
	if err := tx.Where("dedupe_key IN ?", keys).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]*alertmodel.Incident, len(rows))
	for _, row := range rows {
		out[row.DedupeKey] = row
	}
	return out, nil
}

// symptomAnchorOf 从症状行的 labels 里取锚点 resource_id（0 = 没有）。
func symptomAnchorOf(labelsJSON string) uint64 {
	return biz.SymptomResourceIDOf(0, labelsJSON)
}
