package store

// T-31 根因候选的两条存储读路径。
//
// 为什么放在 mechops 自己的 store 而不是 alert 域的 data：alert 域零改动是
// 会签边界（AGENTS 架构表 + 设计 §13）。两条查询都只**读** alert_incidents，
// 依赖的都是**既有**索引（idx_alert_incidents_rule / idx_scope_res），不新增
// 表、不新增索引、不新增列。
//
// 谓词集合是这份实现里最要紧的东西，三条隔离条件漏一条就会静默多算：
//
//	scope='mechops'                     ← 只数本域
//	COALESCE(scope_type,'') <> 'fa'     ← 症状行永远不是设备级证据
//	deleted_at IS NULL                  ← 软删的行不是事实
//
// 第二条尤其容易漏（T-18 正式版已在 ActiveIncidentsByPrefix / NoiseRows /
// ListUnackedIncidents 上各踩过一次）：症状行的 rule='mechops_symptom' 天然
// 命中任何"按规则"的谓词，漏掉它会把聚合体当故障数一遍。

import (
	"context"
	"fmt"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// faultHistoryAggregate 是 GROUP BY 的原始行（(设备, 规则, 族) 一组）。
type faultHistoryAggregate struct {
	ResourceID    uint64 `gorm:"column:resource_id"`
	RuleKey       string `gorm:"column:rule_key"`
	FaultFamily   string `gorm:"column:fault_family"`
	Total         int    `gorm:"column:total"`
	Resolved      int    `gorm:"column:resolved"`
	Active        int    `gorm:"column:active"`
	MaxEventCount uint64 `gorm:"column:max_event_count"`
	// LastFiredAtRaw 是 `MAX(last_fired_at)` 的**原样字符串**。
	//
	// 为什么要一个 string 字段而不是 time.Time：MAX() 是**表达式列**，没有声明
	// 类型，SQLite 驱动按值返回 string（直接取列时它才会按列类型返回 time.Time），
	// 把 string 扫进 time.Time 会报 "unsupported Scan" —— 于是"最近一次同码故障"
	// 这个因子在生产上根本查不出来。解析在 Go 侧用 store 里**唯一**的时间入口
	// parseDBTimeString（与 symptom_reconcile.go 同一套写法）。
	LastFiredAtRaw string `gorm:"column:last_fired_at"`
}

// FaultHistoryByResources 见 biz.AlertRepo 的契约注释。
//
// 时间轴用 first_fired_at（不是 last_fired_at）：一条长挂的告警只归属它**首次**
// 发生的那个窗口，否则它会在每个窗口里重复计入，"同码历史 N 次"会随窗口滑动
// 自己变大。返回的 LastFiredAt 才是最近一次的时间（时效因子用）。
func (r *Repo) FaultHistoryByResources(ctx context.Context, q biz.FaultHistoryQuery) ([]biz.FaultHistoryRow, error) {
	if len(q.ResourceIDs) == 0 {
		return []biz.FaultHistoryRow{}, nil
	}
	window := q.Window
	if window <= 0 {
		window = biz.RootCauseHistoryWindow
	}
	from := time.Now().Add(-window)

	db := r.ctx(ctx).Table("alert_incidents i").
		Joins("INNER JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Select(`s.primary_resource_id AS resource_id,
			i.rule AS rule_key,
			COALESCE(i.fault_family, '') AS fault_family,
			COUNT(*) AS total,
			SUM(CASE WHEN i.status = ? THEN 1 ELSE 0 END) AS resolved,
			SUM(CASE WHEN i.status <> ? THEN 1 ELSE 0 END) AS active,
			COALESCE(MAX(i.event_count), 0) AS max_event_count,
			MAX(i.last_fired_at) AS last_fired_at`,
			alertmodel.StatusResolved, alertmodel.StatusResolved).
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		Where("COALESCE(i.scope_type, '') <> ?", biz.SymptomScopeTypeFA).
		Where("i.first_fired_at >= ?", from).
		Where("s.primary_resource_id IN ?", q.ResourceIDs)
	if q.RuleKey != "" {
		db = db.Where("i.rule = ?", q.RuleKey)
	}
	if q.FaultFamily != "" {
		db = db.Where("COALESCE(i.fault_family, '') = ?", q.FaultFamily)
	}
	if len(q.Domains) > 0 {
		db = db.Where("s.dom IN ?", q.Domains)
	}

	var rows []faultHistoryAggregate
	if err := db.Group("s.primary_resource_id, i.rule, COALESCE(i.fault_family, '')").
		Scan(&rows).Error; err != nil {
		return nil, err
	}

	// 一台设备可能命中多个 (rule, family) 分组 —— 族轴下几乎必然如此（一个族
	// 覆盖 5 个模板）。契约是**一行一台设备**，所以在这里合：
	// 次数相加、时间取最近、event_count 取最大。
	out := make([]biz.FaultHistoryRow, 0, len(rows))
	index := make(map[uint64]int, len(rows))
	for _, row := range rows {
		lastFired, err := parseDBTimeString(row.LastFiredAtRaw)
		if err != nil && row.LastFiredAtRaw != "" {
			return nil, fmt.Errorf("mechops: fault history last_fired_at: %w", err)
		}
		if pos, ok := index[row.ResourceID]; ok {
			cur := &out[pos]
			cur.Total += row.Total
			cur.Resolved += row.Resolved
			cur.Active += row.Active
			if row.MaxEventCount > cur.MaxEventCount {
				cur.MaxEventCount = row.MaxEventCount
			}
			if lastFired.After(cur.LastFiredAt) {
				cur.LastFiredAt = lastFired
			}
			if row.RuleKey > cur.RuleKey {
				cur.RuleKey = row.RuleKey
			}
			continue
		}
		index[row.ResourceID] = len(out)
		out = append(out, biz.FaultHistoryRow{
			ResourceID:    row.ResourceID,
			RuleKey:       row.RuleKey,
			FaultFamily:   row.FaultFamily,
			Total:         row.Total,
			Resolved:      row.Resolved,
			Active:        row.Active,
			MaxEventCount: row.MaxEventCount,
			LastFiredAt:   lastFired,
		})
	}
	return out, nil
}

// activeIncidentRow 是一条活跃告警的原始投影（字段名即列别名）。
type activeIncidentRow struct {
	ID           uint64    `gorm:"column:id"`
	ResourceID   uint64    `gorm:"column:resource_id"`
	Rule         string    `gorm:"column:rule"`
	LevelCode    string    `gorm:"column:level_code"`
	Status       string    `gorm:"column:status"`
	FaultFamily  string    `gorm:"column:fault_family"`
	Title        string    `gorm:"column:title"`
	FirstFiredAt time.Time `gorm:"column:first_fired_at"`
}

// ActiveIncidentsByResources 见 biz.AlertRepo 的契约注释。
//
// 两份消费者共用这一份 SQL：
//   - 影响面的 ImpactView.ActiveIncidents（"这些设备上现在还在响的是哪几条"）
//   - 根因候选的 active_same 因子与 active_incident 出处
//
// 排序 (last_fired_at desc, id desc)：调用方按资源分组后取前 N 条做出处，
// 需要的是"最近的那几条"，而不是数据库的物理顺序。
func (r *Repo) ActiveIncidentsByResources(ctx context.Context, resourceIDs []uint64, domains []string, limit int) ([]biz.ActiveIncidentBrief, error) {
	if len(resourceIDs) == 0 {
		return []biz.ActiveIncidentBrief{}, nil
	}
	if limit <= 0 {
		limit = biz.RootCauseActiveIncidentLimit
	}
	db := r.ctx(ctx).Table("alert_incidents i").
		Joins("INNER JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Select(`i.id AS id,
			s.primary_resource_id AS resource_id,
			i.rule AS rule,
			COALESCE(s.level_code, '') AS level_code,
			i.status AS status,
			COALESCE(i.fault_family, '') AS fault_family,
			i.title AS title,
			i.first_fired_at AS first_fired_at`).
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		Where("COALESCE(i.scope_type, '') <> ?", biz.SymptomScopeTypeFA).
		Where("i.status <> ?", alertmodel.StatusResolved).
		Where("s.primary_resource_id IN ?", resourceIDs)
	if len(domains) > 0 {
		db = db.Where("s.dom IN ?", domains)
	}
	var rows []activeIncidentRow
	if err := db.Order("i.last_fired_at desc").Order("i.id desc").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]biz.ActiveIncidentBrief, 0, len(rows))
	for _, row := range rows {
		out = append(out, biz.ActiveIncidentBrief{
			ID: row.ID, ResourceID: row.ResourceID, Rule: row.Rule,
			LevelCode: row.LevelCode, Status: row.Status, FaultFamily: row.FaultFamily,
			Title: row.Title, FirstFiredAt: row.FirstFiredAt,
		})
	}
	return out, nil
}
