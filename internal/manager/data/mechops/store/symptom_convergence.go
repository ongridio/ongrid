package store

// T-18 正式版：**正式口径**的收敛比（事实口径）。
//
// 与影子口径的区别必须一眼看清，否则报表读者会把两个数字当同一个：
//
//	ScanShadow（symptom.go）  "如果按 (fa_id, fault_family) 聚合，会是什么样"
//	                          —— 预测，输入是设备级告警
//	ScanSymptomConvergence     "真的聚合成了什么样" —— 事实，输入是症状行
//	                          → 它绑定的证据条数
//
// 两者**互不为输入**：影子扫的是设备级行（已排除 scope_type='fa'），这里扫的
// 只有症状行。把症状行喂进影子会让分子分母同时 +1、收敛比凭空掉三成（设计 M4）。
//
// 跨方言约束（与 symptom.go 同一套，改之前先读那份文件头）：
//   - **没有日期函数、没有 JSON 函数**：切窗用绑定参数，级别解析在 Go 侧做；
//   - SELECT 列表里的标量子查询（`(SELECT COUNT(*) ... )`）两种方言都支持，
//     而且 1093 只约束 UPDATE/DELETE 的目标表，这里只是读；
//   - LIMIT 用 limit+1 识别截断。
//
// 窗口切在**症状行的 first_fired_at**（不是证据行的）：分子（证据条数）是
// "这些症状各自绑了多少条证据"，分母（症状数）是"窗口内有多少症状"。切在证据行
// 上会出现"证据在窗内、症状在窗外"，分子分母对不上，比率可以大于真实收敛比。

import (
	"context"
	"sort"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// symptomConvergenceScanLimit 是单次正式口径扫描的行数上限（与影子同量级）。
const symptomConvergenceScanLimit = 50000

// symptomConvergenceRow 是 SQL 层的一行：一个症状 + 它的证据条数。
type symptomConvergenceRow struct {
	SymptomID   uint64 `gorm:"column:symptom_id"`
	FaultFamily string `gorm:"column:fault_family"`
	SectionCode string `gorm:"column:section_code"`
	Status      string `gorm:"column:status"`
	LevelCode   string `gorm:"column:level_code"`
	LabelsJSON  string `gorm:"column:labels_json"`
	Evidence    int    `gorm:"column:evidence"`
}

// ScanSymptomConvergence 取窗口内每个症状的证据条数，并按 GroupBy 聚合。
//
// Evidence 统计的是**绑定过的全部证据**（含已恢复的）：它们都是这条症状的证据，
// 只是有人把它们处理掉了。只数活跃证据会让"处置完成的症状"的收敛比变成 0，
// 而那条症状正是收敛得最好的样本。
func (r *Repo) ScanSymptomConvergence(ctx context.Context, q biz.ConvergenceQuery) ([]biz.ConvergenceRow, error) {
	limit := q.Limit
	if limit <= 0 || limit > symptomConvergenceScanLimit {
		limit = symptomConvergenceScanLimit
	}
	db := r.ctx(ctx).Table("alert_incidents s").
		Select(`s.id AS symptom_id,
			COALESCE(s.fault_family, '') AS fault_family,
			COALESCE(sc.section_code, '') AS section_code,
			s.status AS status,
			COALESCE(sc.level_code, '') AS level_code,
			CASE WHEN COALESCE(sc.level_code, '') = '' THEN s.labels_json ELSE '' END AS labels_json,
			(SELECT COUNT(*) FROM alert_incidents c
			  WHERE c.parent_id = s.id AND c.deleted_at IS NULL) AS evidence`).
		Joins("LEFT JOIN mechops_alert_scope sc ON sc.incident_id = s.id").
		Where("s.scope = ? AND s.deleted_at IS NULL", "mechops").
		Where("s.scope_type = ?", biz.SymptomScopeTypeFA).
		Where("s.first_fired_at >= ? AND s.first_fired_at < ?", q.From, q.To)
	// 可选谓词在 Go 里拼（与 noiseRows / ScanShadow 同一做法）：`(? = 0 OR ...)`
	// 的占位符技巧会让绑定参数个数依赖分支，容易错位。
	if q.FaID > 0 {
		db = db.Where("s.fa_id = ?", q.FaID)
	}
	if q.FaultFamily != "" {
		db = db.Where("s.fault_family = ?", q.FaultFamily)
	}
	if q.SectionCode != "" {
		db = db.Where("sc.section_code = ?", q.SectionCode)
	}
	if len(q.Domains) > 0 {
		db = db.Where("sc.dom IN ?", q.Domains)
	}
	var rows []symptomConvergenceRow
	if err := db.Order("s.id ASC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return aggregateConvergence(rows, q.GroupBy), nil
}

// CountOpenSymptoms 数当前未 resolved 的症状行数（MechopsSymptomOpenCount）。
//
// 一条 COUNT(*)，没有任何子查询 —— 排除掉"用窗口扫一遍再数"那种写法：症状是
// 按天累积的，扫全表会随运行时长线性变慢，而这是个每 30s 都要读一次的数。
func (r *Repo) CountOpenSymptoms(ctx context.Context) (int, error) {
	var n int64
	if err := r.ctx(ctx).Table("alert_incidents").
		Where("scope = ? AND deleted_at IS NULL", "mechops").
		Where("scope_type = ?", biz.SymptomScopeTypeFA).
		Where("status <> ?", "resolved").
		Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

// aggregateConvergence 把逐症状的行折成按族 / 按路段的一行。
// 排序是**确定性**的（族名字典序 / 路段字典序）：map 遍历顺序不确定，报表列会
// 随进程重启变序，而前端表头与后端的顺序不一致时，读的人第一反应是数据错了。
func aggregateConvergence(rows []symptomConvergenceRow, groupBy string) []biz.ConvergenceRow {
	buckets := make(map[string]*biz.ConvergenceRow, len(rows))
	order := make([]string, 0, len(rows))
	for _, row := range rows {
		key := row.FaultFamily
		if groupBy == "section" {
			key = row.FaultFamily + "\x00" + row.SectionCode
		}
		cur, ok := buckets[key]
		if !ok {
			cur = &biz.ConvergenceRow{FaultFamily: row.FaultFamily, SectionCode: row.SectionCode}
			buckets[key] = cur
			order = append(order, key)
		}
		cur.Symptoms++
		cur.Evidence += row.Evidence
		if row.Status != "resolved" {
			cur.OpenSymptoms++
		}
		if level, known := biz.SymptomLevelOf(row.LevelCode, row.LabelsJSON); known && level == "P1" {
			cur.P1Symptoms++
		}
	}
	out := make([]biz.ConvergenceRow, 0, len(buckets))
	for _, key := range order {
		out = append(out, *buckets[key])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FaultFamily != out[j].FaultFamily {
			return out[i].FaultFamily < out[j].FaultFamily
		}
		return out[i].SectionCode < out[j].SectionCode
	})
	return out
}
