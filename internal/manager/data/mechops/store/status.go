package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// errStatusCASLost 是 ApplyManualStatus 内部的控制流哨兵：CAS 没抢到（另一个
// worker 先写了这一行）时必须把整笔事务回滚掉 —— 包括那条已经插进去的流水。
// 它**不会**返回给调用方，见 ApplyManualStatus。
var errStatusCASLost = errors.New("mechops: status CAS lost")

func (r *Repo) GetCurrent(ctx context.Context, resourceID uint64) (*mechops.StatusCurrent, error) {
	var out mechops.StatusCurrent
	if err := r.ctx(ctx).Where("resource_id = ?", resourceID).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "status snapshot")
	}
	return &out, nil
}

func (r *Repo) ListCurrent(ctx context.Context, p biz.Page, domains []string, status, sectionCode, resourceType, subtype, fieldUserID string) ([]*mechops.StatusCurrent, int64, error) {
	q := r.ctx(ctx).Table("mechops_status_current sc").
		Joins("JOIN mechops_resources r ON r.id = sc.resource_id AND r.delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("r.dom IN ?", domains)
	}
	if status != "" {
		q = q.Where("sc.status = ?", status)
	}
	if sectionCode != "" {
		q = q.Where("r.section_code = ?", sectionCode)
	}
	if resourceType != "" {
		q = q.Where("r.resource_type = ?", resourceType)
	}
	if subtype != "" {
		q = q.Where("r.subtype = ?", subtype)
	}
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）。空串不拼 —— 非 F 的 SQL 逐字节不变。
	if fieldUserID != "" {
		q = q.Where("sc.resource_id IN "+biz.FieldScopedResourceIDsSubquery, fieldUserID, fieldUserID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.StatusCurrent
	if err := q.Select("sc.*").Order("sc.id asc").
		Limit(p.PageSize).Offset(p.Offset()).Scan(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// UpsertCurrent performs the CAS write: an UPDATE guarded by the expected
// generation, falling back to an INSERT for brand-new rows. A false return
// means another worker won the race and the caller must drop the transition
// (invariant #1).
func (r *Repo) UpsertCurrent(ctx context.Context, sc *mechops.StatusCurrent, expectedGeneration int64) (bool, error) {
	return upsertCurrent(r.ctx(ctx), sc, expectedGeneration)
}

// upsertCurrent 是 CAS 写法的本体。
//
// 为什么挂在 *gorm.DB 上而不是 *Repo 上：ApplyManualStatus 要在**一笔事务里**
// 复用它（事务句柄 tx 不是 r.db），而两处各抄一份 "UPDATE 撞 0 行就 INSERT"
// 的话，那两处必然会漂 —— 其中一处漂掉的那天，手工置状态与采集写状态就会给出
// 两种 generation 语义。
func upsertCurrent(db *gorm.DB, sc *mechops.StatusCurrent, expectedGeneration int64) (bool, error) {
	nextGen := expectedGeneration + 1
	updates := map[string]any{
		"status": sc.Status, "reachability": sc.Reachability, "health": sc.Health,
		"availability": sc.Availability, "availability_rate": sc.AvailabilityRate,
		"reason_code": sc.ReasonCode, "reason_detail": sc.ReasonDetail, "source": sc.Source,
		"observed_at": sc.ObservedAt, "last_change_at": sc.LastChangeAt,
		"degraded_since": sc.DegradedSince, "consecutive_failures": sc.ConsecutiveFailures,
		"generation": nextGen, "pending_incident_id": sc.PendingIncidentID,
	}
	res := db.Model(&mechops.StatusCurrent{}).
		Where("resource_id = ? AND generation = ?", sc.ResourceID, expectedGeneration).
		Updates(updates)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	// No row (new resource) → insert. A concurrent insert loses on the
	// unique index and the caller treats it as a lost CAS.
	row := *sc
	row.Generation = nextGen
	row.ID = 0
	if err := db.Create(&row).Error; err != nil {
		if isUniqueViolation(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ApplyManualStatus 把"当前快照"与"一行流水"写进**同一笔事务**（D-01 / FR-205）。
//
// 为什么必须同事务：手工置状态原来是先 AppendHistory、再 UpsertCurrent 两次
// 独立写。在没有 mechops_status_current 行的资源上，第二步会因为 observed_at
// 被拷进零值（'0000-00-00'）而被 MySQL 的 NO_ZERO_DATE 拒绝 —— 于是 47 上出现
// 了"流水说这台设备 online 过、当前状态表里没有它"（A 组 5 行 + B 组 3 行 +
// C 组 1 行脏流水，共 10 行）。两个动作描述的是同一件事：流水是变更历史，快照
// 是当前状态，只写一半的那一半比不写更坏 —— 它让"这台设备到底在什么状态"有
// 两个互相矛盾的答案。
//
// 返回值沿用 UpsertCurrent 的 CAS 语义：false = 另一个 worker 赢了这次竞争，
// 调用方丢弃整次跃迁。**这一次连流水一起回滚** —— 没生效的变更不该在历史里
// 留痕，否则"流水有、当前无"会以另一种形式回来。
func (r *Repo) ApplyManualStatus(ctx context.Context, next *mechops.StatusCurrent, expectedGeneration int64, history *mechops.StatusHistory) (bool, error) {
	applied := false
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		ok, err := upsertCurrent(tx, next, expectedGeneration)
		if err != nil {
			return err
		}
		if !ok {
			// CAS 没抢到：回滚（含下面还没写的流水），由外层翻译成 (false, nil)。
			return errStatusCASLost
		}
		if history != nil {
			if err := tx.Create(history).Error; err != nil {
				// 流水写不进去 → 连快照一起回滚。半写的状态机比慢更糟。
				return err
			}
		}
		applied = true
		return nil
	})
	if errors.Is(err, errStatusCASLost) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return applied, nil
}

func isUniqueViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique constraint") || strings.Contains(msg, "1062")
}

func (r *Repo) AppendHistory(ctx context.Context, h *mechops.StatusHistory) error {
	return r.ctx(ctx).Create(h).Error
}

func (r *Repo) ListHistory(ctx context.Context, p biz.Page, resourceID uint64, from, to *time.Time, fieldUserID string) ([]*mechops.StatusHistory, int64, error) {
	q := r.ctx(ctx).Model(&mechops.StatusHistory{})
	if resourceID != 0 {
		q = q.Where("resource_id = ?", resourceID)
	}
	if from != nil {
		q = q.Where("observed_at >= ?", *from)
	}
	if to != nil {
		q = q.Where("observed_at <= ?", *to)
	}
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：`resource_id == 0` 的"全量历史"
	// 读面最需要这一句 —— 列表被隔离而历史没有，等于把同一条信息从侧门漏出去。
	// 空串不拼（非 F 的 SQL 逐字节不变）。
	if fieldUserID != "" {
		q = q.Where("resource_id IN "+biz.FieldScopedResourceIDsSubquery, fieldUserID, fieldUserID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.StatusHistory
	if err := q.Order("observed_at desc").Order("id desc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ReplaceSummary recomputes the derived table. Passing nil rows triggers the
// in-store GROUP BY; explicit rows are written verbatim (tests).
func (r *Repo) ReplaceSummary(ctx context.Context, rows []*mechops.StatusSummary) error {
	if rows == nil {
		rows = []*mechops.StatusSummary{}
		var agg []*mechops.StatusSummary
		err := r.ctx(ctx).Table("mechops_status_current sc").
			Select(`r.section_code AS section_code, r.resource_type AS resource_type,
				r.subtype AS subtype, sc.status AS status, COUNT(*) AS resource_count`).
			Joins("JOIN mechops_resources r ON r.id = sc.resource_id AND r.delete_marker = 0").
			Group("r.section_code, r.resource_type, r.subtype, sc.status").
			Scan(&agg).Error
		if err != nil {
			return err
		}
		now := time.Now()
		for _, a := range agg {
			a.ComputedAt = now
			rows = append(rows, a)
		}
	}
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("1 = 1").Delete(&mechops.StatusSummary{}).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for start := 0; start < len(rows); start += 500 {
			end := start + 500
			if end > len(rows) {
				end = len(rows)
			}
			if err := tx.Create(rows[start:end]).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Repo) ListSummary(ctx context.Context, domains []string, sectionCode string) ([]*mechops.StatusSummary, error) {
	// R-01: aggregate from the ledger itself (resources LEFT JOIN current
	// snapshot) instead of reading the rollup table that only contains assets
	// with a snapshot. Resources without any snapshot are real "unknown" rows
	// and retired assets are a separate bucket; leaving them out made the
	// overview total (55) disagree with the ledger (161) and data_trust 100%.
	q := r.ctx(ctx).Table("mechops_resources r").
		Select(`r.section_code AS section_code, r.resource_type AS resource_type, r.subtype AS subtype,
			CASE WHEN r.lifecycle_state = 'retired' THEN 'retired' ELSE COALESCE(sc.status, 'unknown') END AS status,
			COUNT(*) AS resource_count`).
		Joins("LEFT JOIN mechops_status_current sc ON sc.resource_id = r.id").
		Where("r.delete_marker = 0")
	if sectionCode != "" {
		q = q.Where("r.section_code = ?", sectionCode)
	}
	if len(domains) > 0 {
		q = q.Where("r.dom IN ?", domains)
	}
	q = q.Group(`r.section_code, r.resource_type, r.subtype,
		CASE WHEN r.lifecycle_state = 'retired' THEN 'retired' ELSE COALESCE(sc.status, 'unknown') END`)
	var out []*mechops.StatusSummary
	if err := q.Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ListSummaryForSites aggregates the KPI buckets for an explicit site subtree
// (D-10). The rollup table has no site column, so this reads resources ⨝
// status_current with the same count semantics as ReplaceSummary (one row per
// resource that has a status snapshot). Callers resolve site_code → siteIDs
// with the same subtree rule the ledger/FA list uses.
func (r *Repo) ListSummaryForSites(ctx context.Context, domains []string, sectionCode string, siteIDs []uint64) ([]*mechops.StatusSummary, error) {
	if len(siteIDs) == 0 {
		return []*mechops.StatusSummary{}, nil
	}
	q := r.ctx(ctx).Table("mechops_resources r").
		Select(`r.section_code AS section_code, r.resource_type AS resource_type,
			r.subtype AS subtype,
			CASE WHEN r.lifecycle_state = 'retired' THEN 'retired' ELSE COALESCE(sc.status, 'unknown') END AS status,
			COUNT(*) AS resource_count`).
		Joins("LEFT JOIN mechops_status_current sc ON sc.resource_id = r.id").
		Where("r.delete_marker = 0 AND r.site_id IN ?", siteIDs)
	if sectionCode != "" {
		q = q.Where("r.section_code = ?", sectionCode)
	}
	if len(domains) > 0 {
		q = q.Where("r.dom IN ?", domains)
	}
	var out []*mechops.StatusSummary
	if err := q.Group(`r.section_code, r.resource_type, r.subtype,
		CASE WHEN r.lifecycle_state = 'retired' THEN 'retired' ELSE COALESCE(sc.status, 'unknown') END`).Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) SummaryComputedAt(ctx context.Context) (time.Time, error) {
	var row struct{ TS *time.Time }
	if err := r.ctx(ctx).Model(&mechops.StatusSummary{}).
		Select("MAX(computed_at) AS ts").Scan(&row).Error; err != nil {
		return time.Time{}, err
	}
	if row.TS == nil {
		return time.Time{}, nil
	}
	return *row.TS, nil
}

// PruneHistory deletes at most `limit` history rows older than `before`.
//
// D-22: GORM's Delete builder only emits DELETE/FROM/WHERE
// (gorm/callbacks.deleteClauses), so `.Limit()` on a Delete chain is silently
// dropped — the statement became "DELETE FROM mechops_status_history WHERE
// observed_at < ?" and wiped the whole backlog in one transaction, defeating
// the caller's batch pacing (SRS 8.1 #67 "清理不能把库压死"). The rows are
// therefore selected first and deleted by id, the same dialect-agnostic shape
// DeleteOrphanScopes uses (and the metric tier store solves with a rowid
// subselect; id-list keeps it portable to MySQL).
//
// limit <= 0 is a no-op rather than "unlimited": an accidental zero must never
// turn into a full-table DELETE.
//
// FR-905：同一事务里先把本批整行归档到 mechops_archive_rows，再按 id 删除；
// 归档失败则回滚、一行不删并返回错误。
func (r *Repo) PruneHistory(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deleted int64
	err := r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		var rows []mechops.StatusHistory
		if err := tx.Where("observed_at < ?", before).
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
			archived[i] = newArchiveRow(mechops.ArchiveSourceStatusHistory, rows[i].ID, payload, now)
		}
		if err := insertArchiveRows(tx, archived); err != nil {
			return err
		}
		res := tx.Where("id IN ?", ids).Delete(&mechops.StatusHistory{})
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

// CountStatusHistoryBefore 数还有多少行过期的状态流水（P2-9 / FR-905）。
//
// 切 `observed_at`（与 PruneHistory 的删除谓词逐字一致；状态流水没有
// occurred_at 列）。验收口径与另外两张表相同：清理后回头数一遍，而不是相信
// "上一轮删了 N 行"的日志。
func (r *Repo) CountStatusHistoryBefore(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.StatusHistory{}).
		Where("observed_at < ?", before).Count(&n).Error
	return n, err
}

func (r *Repo) ListStaleCurrent(ctx context.Context, olderThan time.Time, limit int) ([]*mechops.StatusCurrent, error) {
	var out []*mechops.StatusCurrent
	if err := r.ctx(ctx).
		Where("observed_at < ? AND status NOT IN ?", olderThan, []string{mechops.StatusMaintenance, mechops.StatusRetired}).
		Order("observed_at asc").Limit(limit).Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// QualitySnapshot aggregates the current snapshot per (section, type).
//
// 用 SQL 的 CASE 汇总，而不是把行捞进 Go 里数：status_current 与资源表在
// 六千公里路网下是万级行，一次 GROUP BY 比全量扫描 + map 计数省一个数量级
// 的内存。报表是低频路径，但没必要为它留一条全表兜底。
//
// B5-Q2：这里**不再**产出四个 reason_* 计数。
//
// 原来那四列是 `SUM(CASE WHEN sc.reason_code = 'offline' ...)`，而
// status_current.reason_code 的写入词表是 offline_timeout / sample_timeout /
// health_degraded / debounce_wait / event_* —— 与四值失败原因**永不相交**，
// 于是 /collect/quality 的 failure_counts 在 47 上恒为 0（实测 target 侧
// timeout 8 / collect_failed 1 / auth_failed 1 / offline 1，报表全 0）。
//
// 现在失败原因按**资源**归约，口径在 biz（CollectQuality + failureReasonForResource）：
// 单位是资源、取已启用 target 里 last_collect_at 最新的那个原因。放在 biz 而不是
// 这里，是因为"一个资源多 target 时取哪个"是业务裁定（并列时的优先级表），
// 而且要参与统计的资源集合本身就与完整度同源（窗口内有样本的那批）。
func (r *Repo) QualitySnapshot(ctx context.Context, sectionCode, resourceType string) ([]biz.QualitySnapshotRow, error) {
	q := r.ctx(ctx).Table("mechops_status_current sc").
		Joins("JOIN mechops_resources r ON r.id = sc.resource_id AND r.delete_marker = 0").
		Select(`r.section_code AS section_code,
			r.resource_type AS resource_type,
			COUNT(*) AS resources,
			SUM(CASE WHEN sc.status = 'degraded' THEN 1 ELSE 0 END) AS degraded,
			SUM(CASE WHEN sc.status = 'offline' THEN 1 ELSE 0 END) AS offline,
			SUM(CASE WHEN sc.status = 'unknown' THEN 1 ELSE 0 END) AS unknown_count`)
	if sectionCode != "" {
		q = q.Where("r.section_code = ?", sectionCode)
	}
	if resourceType != "" {
		q = q.Where("r.resource_type = ?", resourceType)
	}
	var out []biz.QualitySnapshotRow
	if err := q.Group("r.section_code, r.resource_type").
		Order("r.section_code asc, r.resource_type asc").
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// Availability aggregates transitions in the window. Rates are computed from
// state-transition counts (a transition-weighted approximation of dwell time)
// because mechops_status_history is append-only and stores edges, not
// durations; the response documents this so operators can reconcile.
func (r *Repo) Availability(ctx context.Context, q biz.AvailabilityQuery) ([]mechops.AvailabilityPoint, error) {
	groupCol := "r.section_code"
	switch q.GroupBy {
	case "type":
		groupCol = "r.resource_type"
	case "vendor":
		groupCol = "COALESCE(NULLIF(r.vendor, ''), 'unknown')"
	}
	// 分母口径（PRD 3.1 状态字典 + FR-105 的三条边界）：
	//
	//   up      online / degraded —— degraded 是"服务可用但冗余受损"，按 PRD 计 0.5，
	//           本函数算的是「可用次数占比」，所以它与 online 同样进分子。
	//   down    offline —— 一次真实故障。
	//   unknown 缺数据不等于正常，**进分母不进分子**（FR-105 边界第 1 条）。
	//           它单独计数而不是并进 down_cnt：unknown 不是一次故障，不能拿去
	//           除 MTTR/MTBF（那会把"没采到数"算成"修了多久"）。
	//   剔除    retired（退役不进分母）与检修窗口内的样本（"检修不背锅"）。
	//
	// ⚠️ 检修窗口的取数来源：**现有表里没有计划窗口的起止时间**（
	// mechops_work_orders 只有 fault_started_at/acknowledged_at/resolved_at/
	// closed_at 这些实际发生时刻，没有计划窗口；也没有独立的检修计划表）。
	// 因此这里用两个可得的代理信号：
	//   1. r.lifecycle_state = 'maintenance' —— 该资源当前处于检修生命周期；
	//   2. h.to_status = 'maintenance'       —— 这条样本本身就落在检修状态里；
	//      （对应"工单驱动、lifecycle 仍是 in_service"的那种检修）
	// 两个信号都不是时间窗口：一个长期停检后复役的资源，历史上正常运行的样本
	// 也会被一起剔出分母（可用率虚高）。真正的窗口判定需要计划起止时间，
	// 属数据模型缺口，已作为 ISSUE-04 的遗留项上报，**没有擅自加列**。
	// 分桶（ISSUE-03）：granularity 为空时保持旧行为 —— 每个 grp 一行、覆盖整窗；
	// 给了粒度就变成每个 (桶, grp) 一行。
	//
	// 桶用「日历格子」而不是滑动窗口：日报要能和运维的排班表、工单日期对上，
	// 滑动 24h 窗口永远对不上"昨天"。
	bucketCol := bucketColumn(r.db.Dialector.Name(), q.Granularity)
	selectCols := groupCol + " AS grp, "
	groupByCols := groupCol
	orderBy := "grp ASC"
	if bucketCol != "" {
		selectCols = bucketCol + " AS bucket, " + groupCol + " AS grp, "
		groupByCols = bucketCol + ", " + groupCol
		orderBy = "bucket ASC, grp ASC"
	}

	// 分母谓词用 store/performance.go 的 `availBaseWhere`（T-49 抽出的共享常量）：
	// 绩效的 `AggregateAvailabilityByDim` 与这里必须**逐字同口径** —— 两套写法
	// 必然漂，而漂了之后"看板说 99%、绩效说 97%"没有任何报错。行为逐字不变，
	// 只是那四行 WHERE 子句从此只有一处定义。
	sql := `SELECT ` + selectCols + `
		SUM(CASE WHEN h.to_status IN ('online','degraded') THEN 1 ELSE 0 END) AS up_cnt,
		SUM(CASE WHEN h.to_status = 'offline' THEN 1 ELSE 0 END) AS down_cnt,
		SUM(CASE WHEN h.to_status = 'unknown' THEN 1 ELSE 0 END) AS unknown_cnt,
		COUNT(*) AS total_cnt
		FROM mechops_status_history h
		JOIN mechops_resources r ON r.id = h.resource_id AND r.delete_marker = 0
		WHERE ` + availBaseWhere
	args := []any{q.From, q.To}
	if q.SectionCode != "" {
		sql += " AND r.section_code = ?"
		args = append(args, q.SectionCode)
	}
	if len(q.Domains) > 0 {
		sql += " AND r.dom IN ?"
		args = append(args, q.Domains)
	}
	sql += " GROUP BY " + groupByCols + " ORDER BY " + orderBy

	var rows []struct {
		Bucket     string
		Grp        string
		UpCnt      int64
		DownCnt    int64
		UnknownCnt int64
		TotalCnt   int64
	}
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	// MTBF/MTTR 的分母是「这段时间」而不是「这个窗口」：分桶后若继续用整窗
	// 时长，日报里的 MTBF 会变成周报的 7 倍，而它看起来完全正常。
	//
	// 首末桶可能不满（窗口从 12:00 开始，首桶只有 12 小时），这里按整桶算，
	// 最多偏一个桶的量级。要精确到小时，得让桶带上 from/to 的裁剪信息，
	// 属报表精度问题，不在 ISSUE-03 范围内 —— 但必须写出来，否则下一个人会
	// 拿它当精确值做 SLA 考核。
	spanHours := q.To.Sub(q.From).Hours()
	if q.Granularity != "" {
		spanHours = nominalBucketHours(q.Granularity)
	}

	out := make([]mechops.AvailabilityPoint, 0, len(rows))
	for _, row := range rows {
		// unknown 进分母、不进分子：缺数据的时段按"不可用"计入，而不是当它不存在。
		denom := row.UpCnt + row.DownCnt + row.UnknownCnt
		pct := 0.0
		if denom > 0 {
			pct = float64(row.UpCnt) / float64(denom) * 100
		}
		mtbf := 0.0
		if row.DownCnt > 0 {
			mtbf = spanHours / float64(row.DownCnt)
		}
		mttr := 0.0
		if row.DownCnt > 0 {
			mttr = spanHours * 60 / float64(row.DownCnt)
		}
		// PRD-001 §2.6.3：可信度用的是**同一段 SQL 已有的三个计数**（up/down/unknown），
		// 零新增查询。known = up + down（up 已含 degraded），unknown 只进分母。
		trust := 0.0
		if denom > 0 {
			trust = float64(row.UpCnt+row.DownCnt) / float64(denom) * 100
		}
		out = append(out, mechops.AvailabilityPoint{
			Bucket: row.Bucket, Key: row.Grp,
			AvailabilityPct: round2(pct), MTBFHours: round2(mtbf), MTTRMinutes: round2(mttr),
			DataTrustPct: round2(trust),
		})
	}
	return out, nil
}

// bucketColumn maps observed_at onto a calendar bucket for the given dialect.
//
// 为什么不用窗口函数把两张引擎的写法统一：day/week/month 的"周从周一开始"
// 在两边分别是 WEEKDAY() 与 strftime('%w')，没有一个公共表达式能同时表达；
// 而在 Go 里分桶需要先把样本拉回来，那是几十万行的事。所以这里接受一处
// 引擎分支，换成前端拿到的 bucket 字符串两边完全一样。
func bucketColumn(dialect, granularity string) string {
	if granularity == "" {
		return ""
	}
	sqlite := dialect == "sqlite"
	switch granularity {
	case "day":
		if sqlite {
			return "strftime('%Y-%m-%d', h.observed_at)"
		}
		return "DATE_FORMAT(h.observed_at, '%Y-%m-%d')"
	case "week":
		// 桶 key 取该周**周一**的日期，两边一致。
		// SQLite：%w 是 0(周日)..6(周六)，(w+6)%7 把周一映射到 0，再往前减。
		if sqlite {
			return "strftime('%Y-%m-%d', h.observed_at, '-' || ((strftime('%w', h.observed_at) + 6) % 7) || ' days')"
		}
		// MySQL：WEEKDAY() 本来就是周一=0。
		return "DATE_FORMAT(DATE_SUB(h.observed_at, INTERVAL WEEKDAY(h.observed_at) DAY), '%Y-%m-%d')"
	case "month":
		if sqlite {
			return "strftime('%Y-%m', h.observed_at)"
		}
		return "DATE_FORMAT(h.observed_at, '%Y-%m')"
	}
	return ""
}

// nominalBucketHours is the span a bucket is assumed to cover when computing
// MTBF/MTTR. month uses 30 days —— 2 月与 31 天的月份会有 ±1 天误差，
// 这是 MTBF 这个指标本身的粒度限制，不是实现缺陷。
func nominalBucketHours(granularity string) float64 {
	switch granularity {
	case "day":
		return 24
	case "week":
		return 24 * 7
	case "month":
		return 24 * 30
	}
	return 0
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
