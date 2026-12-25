package store

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-55 备件四表的存储层。
//
// 三条跨方言铁律，写在这个文件顶部因为它们决定了下面每一行的形状：
//
//  1. **period_month 是 CHAR(7) 的 "YYYY-MM" 字符串**。范围过滤、排序、分组
//     全用字符串比较，任何地方都不出现 DATE_FORMAT / strftime —— MySQL 与
//     SQLite 的日期函数不同名，SQLite 侧还要依赖 JSON1/日期扩展的编译开关，
//     而这套开关不在本项目控制范围内。
//  2. **payload_json 全在 Go 侧解析**。这里只把原始 text 搬给 biz；不用
//     JSON_EXTRACT（MySQL）/ json_extract（SQLite）。
//  3. **软删除读路径显式 delete_marker = 0**。Table() 起的语句不会经过
//     soft_delete 插件的查询子句（那个子句只在 Model() 解析出 schema 时生效），
//     所以手写 JOIN 的地方必须自己带上。
var _ biz.SpareRepo = (*Repo)(nil)

const (
	// spareWriteBatch 是单条语句的行数上限。SQLite 的绑定变量上限是
	// SQLITE_MAX_VARIABLE_NUMBER（3.4x 为 32766），按每行 8 列算 500 行只有
	// 4000 个变量，留足余量；MySQL 侧同样是安全的包大小。
	spareWriteBatch = 500
	// spareForecastReportLimit 是报表默认行数上限（与 LimitForecasts 的
	// 2000 一致）。超出时 truncated=true，不静默丢数据。
	spareForecastReportLimit = 2000
	// spareIDChunk 是 `spare_part_id IN (...)` 的分块大小。
	spareIDChunk = 500
)

func (r *Repo) GetPart(ctx context.Context, id uint64) (*mechops.SparePart, error) {
	var out mechops.SparePart
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "spare part")
	}
	return &out, nil
}

func (r *Repo) GetLocation(ctx context.Context, id uint64) (*mechops.StockLocation, error) {
	var out mechops.StockLocation
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "stock location")
	}
	return &out, nil
}

// ListPartIssuedEvents 按 id 升序游标分页取 part_issued 事件。
//
// 为什么 LEFT JOIN 工单而不是把 section_code 抄进 payload：见 ports.go 的
// SectionCode 说明。COALESCE 是必需的 —— 工单行不存在（历史脏数据 / 事件
// 指向已硬删的工单）时，NULL 会扫进 string 失败，而空串是"无法归属"这个
// 事实的正确表示。
//
// 为什么不过滤软删工单：领用是已发生的事实。工单事后被软删，上个月的领用
// 数字不该因此在下次重跑时变小 —— 那会让报表在两个取值之间来回跳。
//
// 索引：目前只有 idx_woe_type（单列 event_type）。part_issued 是工单事件的
// 小子集，月增量千级，单列索引 + created_at 时间窗足够。若 part_issued 累计
// 超过 10 万行，再补 idx_woe_type_time(event_type, created_at)（给已有表加
// 复合索引要评估锁表，见 AGENTS.md 大表变更）。
func (r *Repo) ListPartIssuedEvents(ctx context.Context, from, to time.Time, afterID uint64, limit int) ([]biz.PartIssueEvent, error) {
	if limit <= 0 {
		limit = spareWriteBatch
	}
	out := make([]biz.PartIssueEvent, 0, limit)
	err := r.ctx(ctx).
		Table("mechops_work_order_events AS e").
		Select("e.id AS event_id, e.order_id AS order_id, "+
			"COALESCE(o.section_code, '') AS section_code, "+
			"e.payload_json AS payload_json, e.created_at AS created_at").
		Joins("LEFT JOIN mechops_work_orders AS o ON o.id = e.order_id").
		Where("e.event_type = ?", mechops.WOEventPartIssued).
		Where("e.created_at >= ?", from.UTC()).
		Where("e.created_at < ?", to.UTC()).
		Where("e.id > ?", afterID).
		Order("e.id ASC").
		Limit(limit).
		Scan(&out).Error
	if err != nil {
		return nil, err
	}
	return out, nil
}

// forecastHistoryRow is the light projection of ForecastHistory. samples_months
// 读进 int 再收敛到 uint8：SQLite 侧整数一律回来成 int64，走一遍显式转换
// 比让 GORM 的 uint8 setter 去猜更稳。
type forecastHistoryRow struct {
	SparePartID   uint64 `gorm:"column:spare_part_id"`
	SectionCode   string `gorm:"column:section_code"`
	PeriodMonth   string `gorm:"column:period_month"`
	SamplesMonths int    `gorm:"column:samples_months"`
}

// ForecastHistory 返回滚动窗口内每个 (备件, 中心) 已有的月份 → 已积累月数。
//
// 为什么按 key 存整张 map 而不是只存"窗口内有几个月"：biz 需要区分
// 「本月这一行已经存在」（重跑）与「本月还没有」（首跑），前者要沿用已记录的
// samples_months，后者才 +1。只回一个计数无法区分，重跑就会多算一个月。
func (r *Repo) ForecastHistory(ctx context.Context, partIDs []uint64, windowStart string) (biz.ForecastHistoryMap, error) {
	out := biz.ForecastHistoryMap{}
	if len(partIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(partIDs); start += spareIDChunk {
		end := start + spareIDChunk
		if end > len(partIDs) {
			end = len(partIDs)
		}
		var rows []forecastHistoryRow
		if err := r.ctx(ctx).
			Table("mechops_spare_forecasts").
			Select("spare_part_id, section_code, period_month, samples_months").
			Where("delete_marker = 0").
			Where("period_month >= ?", windowStart).
			Where("spare_part_id IN ?", partIDs[start:end]).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			key := biz.ForecastKey{SparePartID: row.SparePartID, SectionCode: row.SectionCode}
			months := out[key]
			if months == nil {
				months = make(map[string]int, 4)
				out[key] = months
			}
			months[row.PeriodMonth] = row.SamplesMonths
		}
	}
	return out, nil
}

// UpsertForecasts 批量 upsert 月度事实行。
//
// 冲突目标恒为四列（含 delete_marker）：SQLite 会把 ON CONFLICT(...) 的列
// 清单和真实唯一索引逐列比对，少一列直接报错；MySQL 侧忽略该清单。写入侧
// 恒传 delete_marker = 0，所以冲突只会命中活行，语义正确。
//
// ⚠️ DoUpdates 白名单只有 actual_qty / samples_months / computed_at /
// updated_at。**绝不能加 forecast_qty / method / confidence**：本期它们是
// NULL，二期 FR-606 回填出真实预测值之后，每个月的聚合重跑都会把预测值
// 抹回 NULL，而且不报错 —— 报表会显示"预测一直没算出来"，排查方向完全错。
// TestUpsertForecastsKeepsPredictionColumns 盯着这一条。
func (r *Repo) UpsertForecasts(ctx context.Context, rows []*mechops.SpareForecast) error {
	if len(rows) == 0 {
		return nil
	}
	for start := 0; start < len(rows); start += spareWriteBatch {
		end := start + spareWriteBatch
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		if err := r.ctx(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{
				{Name: "spare_part_id"},
				{Name: "section_code"},
				{Name: "period_month"},
				{Name: "delete_marker"},
			},
			DoUpdates: clause.AssignmentColumns([]string{
				"actual_qty", "samples_months", "computed_at", "updated_at",
			}),
		}).Create(batch).Error; err != nil {
			return err
		}
	}
	return nil
}

// ListForecasts 是基线报表的读路径：事实行 JOIN 备件主数据。
//
// 备件主数据不做 delete_marker 过滤：历史事实行即使对应的备件已软删，
// 它仍然是那个月真实发生的消耗，报表数字不该因为主数据下线而变小。
// 排序按 period_month DESC + spare_part_id ASC + section_code ASC：
// 第一期"最近一个月"在最前，同一月内按备件稳定排列（不加 section_code
// 时同一备件的多中心行顺序会是随机的，前端表格每次刷新都跳动）。
func (r *Repo) ListForecasts(ctx context.Context, q biz.ForecastQuery) ([]biz.SpareForecastRow, int64, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = spareForecastReportLimit
	}
	// 每次 Count / Find 都重新拼一次语句：gorm 的链式对象带状态，
	// 复用同一条会让第二次查询继承第一次的 Select / Limit。
	base := func() *gorm.DB {
		db := r.ctx(ctx).
			Table("mechops_spare_forecasts AS f").
			Joins("JOIN mechops_spare_parts AS p ON p.id = f.spare_part_id").
			Where("f.delete_marker = 0")
		if q.SectionCode != "" {
			db = db.Where("f.section_code = ?", q.SectionCode)
		}
		if q.PartID > 0 {
			db = db.Where("f.spare_part_id = ?", q.PartID)
		}
		if q.FromPeriod != "" {
			db = db.Where("f.period_month >= ?", q.FromPeriod)
		}
		if q.ToPeriod != "" {
			db = db.Where("f.period_month <= ?", q.ToPeriod)
		}
		// T-51 P1-2：聚合报表的中心维度。事实行只有 (备件, section_code, 月份)，
		// 没有 dom 列 —— 所以"路段 → 中心"的唯一映射来源是库位表：
		//
		//	f.section_code IN (SELECT DISTINCT section_code FROM mechops_stock_locations
		//	                   WHERE dom <> '' AND dom IN (?))
		//
		// 三态：nil = 超管**不加谓词**（见下），空切片 = 匹配不到，否则按路段映射。
		//
		// 为什么这一处对超管不加谓词（与库存/流水/盘点不同）：那些行的锚点是
		// **带 dom 列的表**（库位 / 计划），锚点 dom='' 就是"未归属"，按 D-6
		// 谁都不该见；而消耗报表的锚点是 `section_code` 一个字符串，行上并没有
		// dom 列 —— "未归属"这个状态在这张表里根本不存在，硬按 `dom <> ''`
		// 裁的结果是"没有任何库位的路段，连超管都查不到它的消耗"，
		// 而那条路段可能正是运维要看的那一段。
		// 代价写清：**没有库位的路段**对受限调用者不可见（映射不到任何中心）。
		if q.Doms != nil {
			if len(q.Doms) == 0 {
				db = db.Where("1 = 0")
			} else {
				db = db.Where("f.section_code IN (SELECT DISTINCT section_code "+
					"FROM mechops_stock_locations WHERE dom <> '' AND dom IN ?)", q.Doms)
			}
		}
		return db
	}

	var total int64
	if err := base().Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]biz.SpareForecastRow, 0, limit)
	if err := base().
		Select("f.spare_part_id AS spare_part_id, p.part_code AS part_code, " +
			"p.name AS part_name, p.unit AS unit, f.section_code AS section_code, " +
			"f.period_month AS period_month, f.actual_qty AS actual_qty, " +
			"f.forecast_qty AS forecast_qty, f.method AS method, " +
			"f.confidence AS confidence, f.samples_months AS samples_months, " +
			"f.computed_at AS computed_at").
		Order("f.period_month DESC, f.spare_part_id ASC, f.section_code ASC").
		Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// CountForecastMonths 是「第 N/12 月」里的 N。
//
// 注意语义：它数的是"表里有数据的月份数"，不是"表存在了多久"。一个整月
// 完全没有领用就不会有行，N 因此停在那里 —— 这正是我们想要的：没有数据的
// 月份不该让"数据积累中"这个提示提前消失。空表返回 0 且不报错（验收要求）。
func (r *Repo) CountForecastMonths(ctx context.Context, sectionCode string) (int, error) {
	var n int
	q := r.ctx(ctx).Table("mechops_spare_forecasts").Where("delete_marker = 0")
	if sectionCode != "" {
		q = q.Where("section_code = ?", sectionCode)
	}
	if err := q.Select("COUNT(DISTINCT period_month) AS n").Scan(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}
