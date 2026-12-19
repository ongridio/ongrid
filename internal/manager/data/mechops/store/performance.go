package store

// ---------------------------------------------------------------------------
// T-49 绩效五维评价的存储侧（FR-704，mechops_performance_snapshots 是第 38 张表）
//
// 本文件是 biz/mechops.PerformanceRepo 的唯一 GORM 实现。六条纪律，每条都在
// 下游有个具体后果：
//
//  1. **工单侧只有一条查询**（ListCohortOrders）：把窗口内的同期群连它需要的
//     三个 LEFT JOIN 一次取回。**不是 5 条 GROUP BY** —— 理由有三条，改之前
//     先读：① SLA 判定要读 props_json（跨方言铁律禁止在 SQL 里解析 JSON），
//     下推等于两处各写一遍判定（口径必然漂）；② `TIMESTAMPDIFF` / `julianday`
//     是两套方言两套写法；③ 5 条查询是 5 个快照 —— 期间有人改一张单，"中心维
//     总量"与"班组维总量"就会不等，而那正是我们要防的现象。
//     取回一份切片后，五个维度是**同一份内存切片的五次分组**（biz 纯函数）。
//  2. **两个 JOIN 都是 LEFT**。`primary_resource_id` 指向的行可能不存在（台账
//     删除）—— INNER JOIN 会让那张单**从所有桶里消失**，于是「五维之和 = 总量」
//     **静默不成立**。LEFT JOIN + 哨兵桶把"台账缺行"变成"未登记桶 +1"，看得见。
//     `mechops_alert_labels` 同理（无告警的单没有标注行）。
//  3. **CohortTotal 是"另一条算法路径"**：它**不连资源表**、不带 GROUP BY，
//     只 `COUNT(*)` / `SUM(CASE ...)`。这一点是它的全部价值 —— 如果它也连
//     资源表，那么"有人把 LEFT 写成 INNER"会让两条路径一起漏同一批行，对账
//     就变成同义反复。
//  4. **快照表只有 INSERT / SELECT**。没有 UPDATE、没有 DELETE、表里没有
//     delete_marker —— 「锁定后不可改」就是这三件事一起成立。
//  5. **唯一冲突一律走 uniqueViolation**（→ errs.ErrConflict）。调用方据此回读
//     既有锁信息拼 409 details；把冲突吞成 500 会让"重复锁"看起来像数据库故障。
//  6. **跨方言三禁**：不在 SQL 里解析 JSON、不用方言日期函数、不用 CAST。
//     需要 JSON（SLA 的 fault_started_source）与时间差（处置分钟）的判定全在
//     biz 的纯函数里。
//
// 关于 `availBaseWhere`：可用率的分母口径与 `Availability`（status.go）**共用
// 同一个字符串常量**。两套写法必然漂，而漂了之后"看板说 99%、绩效说 97%"
// 没有任何报错。
// ---------------------------------------------------------------------------

import (
	"context"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// 编译期保证 *Repo 实现 T-49 的端口（bootstrap 把同一个 *Repo 交给所有消费方；
// 少一个方法只会在打二进制时才暴露，而没有 cgo 的机器根本打不出 manager）。
var _ biz.PerformanceRepo = (*Repo)(nil)

// availBaseWhere 是可用率的分母谓词（**唯一一处定义**）。
//
// 两个占位符是窗口边界（半开闭的 `[from, to]`，与既有 Availability 逐字相同）。
// 四条子句的含义：
//
//	r.lifecycle_state NOT IN ('retired','maintenance')  退役不进分母、检修期不背锅
//	h.to_status <> 'maintenance'                        这条样本本身就落在检修里
//	h.observed_at >= ? AND h.observed_at <= ?           窗口
//
// `up = online|degraded`、`down = offline`、`unknown` **进分母不进分子**（缺数据
// 不等于正常）—— 分子那半句在各查询里，因为它们要按不同维度分组，但分母的
// 谓词只有这一份。
const availBaseWhere = `h.observed_at >= ? AND h.observed_at <= ?
	  AND r.lifecycle_state NOT IN ('retired','maintenance')
	  AND h.to_status <> 'maintenance'`

// cohortSelect 是工单侧那条查询的列清单。
//
// 三个 LEFT JOIN 的结果一律 `COALESCE(..., 0/”)`：拿 NULL 进 Go 的 string
// 字段在某些驱动上会报错，而"空串 → 哨兵桶"是 biz 纯函数（BucketKey）的职责。
// `COALESCE(l.id, 0) AS label_id` 里的 0 是"没有标注行"的标记（自增主键从 1
// 开始，0 不可能是真实 id），同 PerfOrderRow 的注释。
//
// ⚠️ 与设计文档的列清单相比，这里**多了三列** `sla_minutes` / `sla_due_at` /
// `sla_escalated_at`：`DeriveOrderSLA` 需要它们才能判出 met/breached —— 少了
// 它们，整批单都会落成 `unknown/level_unknown`，即时率恒为 null，而且**不会
// 有任何报错**。
const cohortSelect = `o.id, o.order_no, o.dom, o.assignee_team, o.status,
	o.created_at, o.updated_at, o.resolved_at, o.closed_at, o.incident_id, o.fa_id,
	o.fault_started_at, o.props_json,
	o.sla_minutes, o.sla_due_at, o.sla_escalated_at,
	o.labor_minutes, o.labor_rate_cent, o.parts_cost_cent, o.contractor_cost_cent,
	o.downtime_minutes, o.downtime_loss_rate_cent,
	COALESCE(r.vendor, '') AS vendor,
	COALESCE(r.manufacturer, '') AS manufacturer,
	COALESCE(r.maintenance_vendor, '') AS maintenance_vendor,
	COALESCE(r.owner_team, '') AS owner_team,
	COALESCE(r.dom, '') AS r_dom,
	COALESCE(l.rework, '') AS rework,
	COALESCE(l.id, 0) AS label_id`

// cohortWhere 是同期群的谓词（**唯一一处定义**）：窗口 + 软删 + 范围。
//
// 为什么范围用 `dom IN ?` 而不是"在内存里过滤"：范围是行级权限（T-51 §4.3），
// 放进内存过滤等于让越界的行先被读出来再被丢掉 —— 而漏写那一行过滤就是静默
// 越权。
func cohortWhere(q biz.PerfCohortQuery) (string, []any) {
	where := ` WHERE o.delete_marker = 0 AND o.created_at >= ? AND o.created_at < ?`
	args := []any{q.From, q.To}
	switch {
	case q.Domains == nil:
		// 不限范围（全体中心）。
	case len(q.Domains) == 0:
		// 非 nil 的空切片 = fail-closed 的"什么都看不见"。写成恒假而不是跳过，
		// 否则一个"用户没有任何中心"的账号会看到全域数据。
		where += " AND 1 = 0"
	default:
		where += " AND o.dom IN ?"
		args = append(args, q.Domains)
	}
	return where, args
}

// ListCohortOrders 取窗口内的整批工单（见文件头第 1 条）。
//
// ORDER BY o.id：让切片顺序稳定，于是"同一批数据的两次分组"给出同一个桶顺序
// （快照行的 id 顺序也因此稳定，不做二次排序）。
func (r *Repo) ListCohortOrders(ctx context.Context, q biz.PerfCohortQuery) ([]biz.PerfOrderRow, error) {
	where, args := cohortWhere(q)
	sql := `SELECT ` + cohortSelect + `
		FROM mechops_work_orders o
		LEFT JOIN mechops_resources r ON r.id = o.primary_resource_id AND r.delete_marker = 0
		LEFT JOIN mechops_alert_labels l ON l.incident_id = o.incident_id` +
		where + ` ORDER BY o.id ASC`
	var out []biz.PerfOrderRow
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// CohortTotal 是 B 路径的独立总量（见文件头第 3 条）。
//
// 三个"不"：**不连资源表**、不带 GROUP BY、不在 SQL 里解析 JSON。前两个是
// 为了让它的算法与 A 路径（Go 分组求和）真的不同 —— 相等才有信息量。
//
// `COALESCE(SUM(...), 0)` 不能省：0 行时 SUM 返回 NULL，扫进 int 会报
// "converting NULL to int is unsupported"，而空窗口是完全正常的（一个新中心
// 的第一天）。
func (r *Repo) CohortTotal(ctx context.Context, q biz.PerfCohortQuery) (biz.PerfCohortTotal, error) {
	where, args := cohortWhere(q)
	sql := `SELECT
		COUNT(*) AS received,
		COALESCE(SUM(CASE WHEN o.status = 'cancelled' THEN 1 ELSE 0 END), 0) AS cancelled,
		COALESCE(SUM(CASE WHEN o.status <> 'cancelled' AND o.resolved_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS resolved,
		COALESCE(SUM(CASE WHEN o.status <> 'cancelled' AND l.id IS NOT NULL THEN 1 ELSE 0 END), 0) AS labeled,
		COALESCE(SUM(CASE WHEN o.status <> 'cancelled' AND l.rework = 'yes' THEN 1 ELSE 0 END), 0) AS rework_yes
		FROM mechops_work_orders o
		LEFT JOIN mechops_alert_labels l ON l.incident_id = o.incident_id` + where
	var out biz.PerfCohortTotal
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&out).Error; err != nil {
		return biz.PerfCohortTotal{}, err
	}
	return out, nil
}

// availCubeRow 是"按五个列分组"的一条 cube 结果。
type availCubeRow struct {
	Dom               string
	OwnerTeam         string
	MaintenanceVendor string
	Vendor            string
	Manufacturer      string
	UpCnt             int64
	TotalCnt          int64
}

// AggregateAvailabilityByDim 取可用率样本的分组计数（**一条 SQL 按五个列分组**）。
//
// 为什么不是 5 条 GROUP BY（设计 §3.4 原来写的是 5 条，这里收紧成 1 条）：
// 5 条查询是 5 个快照 —— 期间写入一条样本，两个维度的总量就会不等，于是
// 「五个维度总量逐列相等」这条不变量会**随机**报 500，而那是最难查的一类
// 故障（重跑就好）。一条 cube 查询 + Go 侧按维度累加 → 五个维度划的是同一批
// 样本，总量结构上必然相等。
//
// 分组基数不会失控：cube 的行数 ≤ 五个列的组合数 ≤ 资源表的行数（每个资源
// 恰好一个元组），与"把样本全捞回来"不是一个量级。
func (r *Repo) AggregateAvailabilityByDim(ctx context.Context, q biz.PerfAvailQuery) ([]biz.PerfAvailRow, error) {
	sql := `SELECT r.dom AS dom, r.owner_team AS owner_team,
		r.maintenance_vendor AS maintenance_vendor, r.vendor AS vendor,
		r.manufacturer AS manufacturer,
		SUM(CASE WHEN h.to_status IN ('online','degraded') THEN 1 ELSE 0 END) AS up_cnt,
		COUNT(*) AS total_cnt
		FROM mechops_status_history h
		JOIN mechops_resources r ON r.id = h.resource_id AND r.delete_marker = 0
		WHERE ` + availBaseWhere
	args := []any{q.From, q.To}
	switch {
	case q.Domains == nil:
	case len(q.Domains) == 0:
		sql += " AND 1 = 0"
	default:
		sql += " AND r.dom IN ?"
		args = append(args, q.Domains)
	}
	sql += ` GROUP BY r.dom, r.owner_team, r.maintenance_vendor, r.vendor, r.manufacturer`

	var cube []availCubeRow
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&cube).Error; err != nil {
		return nil, err
	}
	if len(cube) == 0 {
		return nil, nil
	}

	// 五个维度是**同一份 cube 的五个投影**：每个维度把这个元组按它自己的取列
	// 归一成一个桶（空值进该维的哨兵桶）。
	dims := mechops.PerfDimColumns()
	type bucketKey struct{ dim, bucket string }
	acc := map[bucketKey]*biz.PerfAvailRow{}
	for _, row := range cube {
		for _, d := range dims {
			raw := strings.TrimSpace(availCubeValue(row, d.AvailColumn))
			bucket := raw
			if bucket == "" {
				bucket = d.EmptyBucket
			}
			k := bucketKey{dim: d.Dim, bucket: bucket}
			got, ok := acc[k]
			if !ok {
				got = &biz.PerfAvailRow{Dim: d.Dim, Bucket: bucket}
				acc[k] = got
			}
			got.UpCnt += row.UpCnt
			got.TotalCnt += row.TotalCnt
		}
	}

	out := make([]biz.PerfAvailRow, 0, len(acc))
	for _, v := range acc {
		out = append(out, *v)
	}
	// 排序：维度按设计顺序、桶按字典序。快照行的写入顺序依赖它，所以**不能**
	// 依赖 map 的随机遍历顺序（否则同一批数据两次锁会写出两种行序）。
	order := map[string]int{}
	for i, d := range dims {
		order[d.Dim] = i
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dim != out[j].Dim {
			return order[out[i].Dim] < order[out[j].Dim]
		}
		return out[i].Bucket < out[j].Bucket
	})
	return out, nil
}

// availCubeValue 按维度取列名从 cube 行里取值（`PerfDimColumn.AvailColumn`）。
//
// 未知列名返回空串 —— 它会落进该维的哨兵桶而不是"跳过这一行"。这一条是刻意的：
// 漏一个维度会让该维的总量与其余四维不等（不变量报红），而"跳过"会让那批样本
// 直接消失（总量悄悄变小）。
func availCubeValue(row availCubeRow, column string) string {
	switch column {
	case "dom":
		return row.Dom
	case "owner_team":
		return row.OwnerTeam
	case "maintenance_vendor":
		return row.MaintenanceVendor
	case "vendor":
		return row.Vendor
	case "manufacturer":
		return row.Manufacturer
	default:
		return ""
	}
}

// InsertSnapshot 把一个 `(period, scope)` 的全部桶行在一个事务里写入。
//
// **原子性由事务保证**：「已锁」= 存不存在这些行，写一半等于"锁了但少了几个桶"
// —— 那会让五维之和静默不成立。撞 `uk_perf_snapshot` → errs.ErrConflict。
func (r *Repo) InsertSnapshot(ctx context.Context, rows []mechops.PerformanceSnapshot) error {
	if len(rows) == 0 {
		return nil
	}
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.CreateInBatches(&rows, 100).Error; err != nil {
			return uniqueViolation(err)
		}
		return nil
	})
}

// GetSnapshot 读一个 `(period, scope)` 的快照。**0 行 = 未锁**（(nil, nil)）。
//
// ORDER BY id ASC：写入时的顺序就是（维度设计序 × 桶字典序），biz 依赖它拼
// 响应。按 `dim` 排序会变成字母序（center, contractor, manufacturer, supplier,
// team）—— 与 PRD 的五维顺序不一致。
func (r *Repo) GetSnapshot(ctx context.Context, periodKey, scopeKey string) ([]mechops.PerformanceSnapshot, error) {
	var out []mechops.PerformanceSnapshot
	if err := r.ctx(ctx).
		Where("period_key = ? AND scope_key = ?", periodKey, scopeKey).
		Order("id ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// CountDrift 数"窗口内 updated_at 超过快照口径时刻的工单"。
//
// 为什么必须能数出来：D-2 的裁决是**锁后补录落已锁窗口的单算下一期**（不重开锁、
// 不重算）。那是业务口径，但"月报说 92%"与"工单列表里多出 3 张单"之间必须
// 有一个可查的解释 —— 这个数就是它。
func (r *Repo) CountDrift(ctx context.Context, q biz.PerfDriftQuery) (int64, error) {
	sql := `SELECT COUNT(*) FROM mechops_work_orders o
		WHERE o.delete_marker = 0 AND o.created_at >= ? AND o.created_at < ?
		  AND o.updated_at > ?`
	args := []any{q.From, q.To, q.AsOf}
	switch {
	case q.Domains == nil:
	case len(q.Domains) == 0:
		sql += " AND 1 = 0"
	default:
		sql += " AND o.dom IN ?"
		args = append(args, q.Domains)
	}
	var n int64
	if err := r.ctx(ctx).Raw(sql, args...).Scan(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// ListLockedPeriods 列已锁的 `(period, scope)`（一个锁一行）。
//
// 三步而不是一条聚合：`MAX(datetime_col)` 这类**聚合结果**在 SQLite 上没有
// 时间列类型，扫进 time.Time 会失败（而这点只在 SQLite 上暴露 —— 测试机就是
// SQLite）。所以第一步只取 DISTINCT 的键（纯字符串）、第二步按这些键取原始行
// 在 Go 侧去重、第三步数总数。
func (r *Repo) ListLockedPeriods(ctx context.Context, scopeKeys []string, p biz.Page) ([]biz.PerfLockRow, int64, error) {
	p.Normalize()

	where := ""
	var args []any
	switch {
	case scopeKeys == nil:
	case len(scopeKeys) == 0:
		// fail-closed：没有任何中心的调用者一条都看不见。
		return nil, 0, nil
	default:
		where = " WHERE scope_key IN ?"
		args = append(args, scopeKeys)
	}

	var total int64
	countSQL := `SELECT COUNT(*) FROM (SELECT DISTINCT period_key, scope_key
		FROM mechops_performance_snapshots` + where + `) t`
	if err := r.ctx(ctx).Raw(countSQL, args...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, nil
	}

	var pairs []struct {
		PeriodKey string
		ScopeKey  string
	}
	pageSQL := `SELECT DISTINCT period_key, scope_key FROM mechops_performance_snapshots` +
		where + ` ORDER BY period_key DESC, scope_key ASC LIMIT ? OFFSET ?`
	if err := r.ctx(ctx).Raw(pageSQL, append(append([]any{}, args...), p.PageSize, p.Offset())...).
		Scan(&pairs).Error; err != nil {
		return nil, 0, err
	}
	if len(pairs) == 0 {
		return nil, total, nil
	}

	periodKeys := make([]string, 0, len(pairs))
	for _, pr := range pairs {
		periodKeys = append(periodKeys, pr.PeriodKey)
	}
	// 只取这一页涉及的行（每对最多 5 维 × 桶数行），在 Go 侧按 (period, scope)
	// 去重成一行锁记录，桶数 = 该对的行数。
	rowSQL := `SELECT period_key, scope_key, period_from, period_to,
		locked_at, locked_by, as_of
		FROM mechops_performance_snapshots
		WHERE period_key IN ?`
	rowArgs := []any{periodKeys}
	if where != "" {
		rowSQL += ` AND scope_key IN ?`
		rowArgs = append(rowArgs, scopeKeys)
	}
	rowSQL += ` ORDER BY period_key DESC, scope_key ASC, id ASC`

	var rows []struct {
		PeriodKey  string
		ScopeKey   string
		PeriodFrom time.Time
		PeriodTo   time.Time
		LockedAt   time.Time
		LockedBy   uint64
		AsOf       time.Time
	}
	if err := r.ctx(ctx).Raw(rowSQL, rowArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}

	// 只保留**这一页**里的 `(period, scope)`：第二步的行查询按 period_key 取，
	// 所以同一周期的其它范围也会被带回来 —— 不过滤就会把不属于本页的锁塞进
	// 响应（分页就不成立了）。
	want := make(map[string]struct{}, len(pairs))
	for _, pr := range pairs {
		want[pr.PeriodKey+"\x00"+pr.ScopeKey] = struct{}{}
	}

	seen := map[string]int{}
	out := make([]biz.PerfLockRow, 0, len(pairs))
	for _, row := range rows {
		key := row.PeriodKey + "\x00" + row.ScopeKey
		if _, ok := want[key]; !ok {
			continue
		}
		if idx, ok := seen[key]; ok {
			out[idx].Buckets++
			continue
		}
		lockedAt := row.LockedAt
		asOf := row.AsOf
		seen[key] = len(out)
		out = append(out, biz.PerfLockRow{
			PeriodKey:  row.PeriodKey,
			PeriodFrom: row.PeriodFrom,
			PeriodTo:   row.PeriodTo,
			ScopeKey:   row.ScopeKey,
			LockedAt:   &lockedAt,
			LockedBy:   row.LockedBy,
			AsOf:       &asOf,
			Buckets:    1,
		})
	}
	return out, total, nil
}
