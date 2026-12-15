package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 备件域（T-55 / T-36 / T-37）
//
// 四张表：备件主数据、库位、分地点库存、消耗基线。
//
// 为什么 T-55 就把 vendor / model / stock / min_qty / max_qty / kanban_state
// 一次建到位，而不是等 T-36/T-37 来了再改表：
//   - 这些列全部是 NOT NULL DEFAULT 或 NULL（见 Migrate 的滚动发布说明），
//     先加列不会让老进程读到写不出来的行；
//   - 表结构一次成型，T-36/T-37 只需要写代码，不需要再动 schema，
//     也就不会在同一个发布窗口里出现两次 AutoMigrate 变更。
//
// 但 T-55 **只读写**它真正用的那几列（见各字段注释），其余列由 T-36/T-37 维护。
// 一张表里"有一列还没人写"不等于"这张表还没实现"——它只是还没到那个任务。
// ---------------------------------------------------------------------------

// 库位类型闭集（§4.2）：集团库 / 中心库 / 站级柜 / 车载。
const (
	LocationTypeGroup   = "group"
	LocationTypeCenter  = "center"
	LocationTypeStation = "station"
	LocationTypeVehicle = "vehicle"
)

// allLocationTypes 是库位类型的封闭集合。顺序只影响展示。
var allLocationTypes = []string{
	LocationTypeGroup, LocationTypeCenter, LocationTypeStation, LocationTypeVehicle,
}

// AllLocationTypes returns a copy of the closed 4-value set.
func AllLocationTypes() []string {
	out := make([]string, len(allLocationTypes))
	copy(out, allLocationTypes)
	return out
}

// IsValidLocationType reports whether v is one of the 4 stock-location kinds.
func IsValidLocationType(v string) bool {
	for _, t := range allLocationTypes {
		if v == t {
			return true
		}
	}
	return false
}

// 看板状态闭集（§4.2）：满 / 半 / 空。T-37 的补货触发按它判断。
const (
	KanbanStateFull  = "full"
	KanbanStateHalf  = "half"
	KanbanStateEmpty = "empty"
)

// allKanbanStates 是看板状态的封闭集合。
var allKanbanStates = []string{KanbanStateFull, KanbanStateHalf, KanbanStateEmpty}

// AllKanbanStates returns a copy of the closed 3-value set.
func AllKanbanStates() []string {
	out := make([]string, len(allKanbanStates))
	copy(out, allKanbanStates)
	return out
}

// IsValidKanbanState reports whether v is one of the 3 kanban states.
func IsValidKanbanState(v string) bool {
	for _, s := range allKanbanStates {
		if v == s {
			return true
		}
	}
	return false
}

// ForecastMethod* 是消耗基线行的算法标记。本期**不产生任何预测值**，
// 所以 method 恒为 none；二期 FR-606 回填时才会出现移动平均 / 指数平滑等取值。
const (
	ForecastMethodNone = "none"
)

// 替代关系的兼容级别闭集（R-36-4，产品定义的三值，不是技术枚举）。
//
//	完全兼容 full      可直接替换，无需改造，性能与保修不受影响
//	需改造   adapted   需加装转接件 / 改接线 / 改参数才能用
//	仅应急   emergency 只用于抢修恢复，性能或寿命不达原型号
//
// 闭集常量放在本文件而不是 spare_binding.go：备件域的**词表**一直集中在
// spare.go（库位类型、看板状态、预测方法都在这里），而表结构按表分文件。
// 两套东西分开的好处是"备件域一共只有几个闭集"能一屏看完 —— 关系表里再放
// 一份闭集，下次加级别就会漏改其中一处。
//
// 级别的**业务后果不在 T-36 落地**：emergency 的"预计换回日期"挂在 T-37 的
// 领用行上，adapted 的"班组长确认"同理。T-36 只保证这个值在闭集内并被存下来，
// 以及在对外的 alternatives 视图里把它翻译成 need_confirm / 换回日期要求 ——
// 否则前端要靠自己 switch 字符串，而"漏了 emergency 那一支"在界面上表现为
// "没有提示"，正是这条规则要防的。
const (
	CompatibilityFull      = "full"
	CompatibilityAdapted   = "adapted"
	CompatibilityEmergency = "emergency"
)

// allCompatibilities 的顺序即**推荐顺序**：完全兼容 → 需改造 → 仅应急。
// 前端与 biz 的 alternatives 分组都按这个顺序输出，别按字母序重排。
var allCompatibilities = []string{
	CompatibilityFull, CompatibilityAdapted, CompatibilityEmergency,
}

// AllCompatibilities returns a copy of the closed 3-value set (in rank order).
func AllCompatibilities() []string {
	out := make([]string, len(allCompatibilities))
	copy(out, allCompatibilities)
	return out
}

// IsValidCompatibility reports whether v is one of the 3 compatibility levels.
func IsValidCompatibility(v string) bool {
	for _, c := range allCompatibilities {
		if v == c {
			return true
		}
	}
	return false
}

// CompatibilityPartialAlias 是 PRD-001 FR-506 对中间档的用词（"partial"）。
//
// 存储与读侧继续使用历史值 adapted（已有数据、alternatives 分组与
// 领用侧规则都认它），输入层把 partial 归一到 adapted —— 即"同一个
// 语义有两个拼写，写入口只保留一个规范值"。见 CanonicalCompatibility
// 与 biz.normalizeCompatibility；IsValidCompatibility 仍只认规范闭集。
const CompatibilityPartialAlias = "partial"

// CanonicalCompatibility 把外部输入（含 PRD 的 partial 别名）归一成存储闭集。
// 第二个返回值 false = 不在闭集里（调用方据此 400）。
func CanonicalCompatibility(v string) (string, bool) {
	switch v {
	case CompatibilityFull, CompatibilityAdapted, CompatibilityEmergency:
		return v, true
	case CompatibilityPartialAlias:
		return CompatibilityAdapted, true
	}
	return "", false
}

// CompatibilityRank 把级别映射成排序位（full=0 / adapted=1 / emergency=2）。
//
// 未知值返回 3 而不是 0：把不认识的值排到最前面等于"最可疑的替代最先推荐"，
// 而这正是读路径唯一不能犯的错。未知值只可能来自脏数据（写路径已校验闭集），
// 排到最后既不影响正常路径，也不会把它藏起来。
func CompatibilityRank(v string) int {
	for i, c := range allCompatibilities {
		if v == c {
			return i
		}
	}
	return len(allCompatibilities)
}

// SparePart is the spare-part master record (FR-601 主数据).
//
// T-55 读：part_code / name / unit / discontinued_at（报表列 + 停产标记）；
// T-36 写：全部列（enabled / discontinued_at 各有自己的端点）。
// stock 是**汇总值**，由 T-37 的分地点库存扣减路径维护，主数据写路径
// **不含**它（R-37-9：汇总不可写，只能按明细重算）。
//
// 三种"这件备件不能用了"的语义必须分清 —— 混成一个的后果是 UI 上一句
// "已停用"背后有六种不同的业务状态（设计 R-8）：
//
//	enabled=false        不再是有效主数据：不进补货建议、不进故障推荐，
//	                     **仍可被领用**（消耗现有库存）
//	discontinued_at≠NULL 不再采购：红标签、不进补货建议，**仍可被领用**
//	软删（delete_marker）编码可复用、不可再被引用，历史领用靠内部 id 仍指旧件
//
// 为什么"停用"不复用软删：R-36-1 的验收原文要求停用/停产的备件**仍可被领用**，
// 而软删之后 GetPart 返回 404，领用侧连"这是什么件"都读不到 —— 两条要求
// 直接矛盾，只能各给一个字段。
type SparePart struct {
	ID       uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	PartCode string `gorm:"column:part_code;size:64;not null;uniqueIndex:uk_part_code,priority:1" json:"part_code"`
	Name     string `gorm:"column:name;size:128;not null;default:''" json:"name"`
	Vendor   string `gorm:"column:vendor;size:64;not null;default:''" json:"vendor"`
	Model    string `gorm:"column:model;size:64;not null;default:''" json:"model"`
	Unit     string `gorm:"column:unit;size:16;not null;default:''" json:"unit"`
	// Stock 是全部库位的汇总数量（T-37 维护）。报表不展示它：同一个数字
	// 既在汇总列又在明细列，运维一旦发现两者不一致就不知道该信哪个。
	Stock int `gorm:"column:stock;not null;default:0" json:"stock"`
	// DiscontinuedAt 非空 = 备件已停产，只能消耗库存，不再采购。
	DiscontinuedAt *time.Time `gorm:"column:discontinued_at;index:idx_part_discontinued" json:"discontinued_at,omitempty"`
	// Enabled 是 T-36 的"停用"（设计 §2.3 加的唯一一列）。
	//
	// ⚠️ **写路径必须走 store.createHonoringEnabled**（write_guards.go:38）：
	// GORM 会把 bool 零值从 INSERT 列表里省略，于是 DDL 的 DEFAULT true 盖掉
	// 调用方要的 false —— "新建一件停用的备件"会静默变成"新建一件启用的"，
	// 而且没有任何报错。Update 路径用 map 语义（不含此坑）。
	//
	// 列级 `not null;default:true` 是为了滚动发布安全：旧进程不认识这一列，
	// INSERT 时省略它 → 落库为 true，正是旧代码眼里的"正常主数据"。
	Enabled      bool                  `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_part_code,priority:2" json:"-"`
}

func (SparePart) TableName() string { return "mechops_spare_parts" }

// StockLocation is one physical place spare parts sit in (§4.2).
//
// T-55 读：只读 location_code / section_code（校验领用库位存在）；
// 写：无（库位树由 T-36 维护）。
//
// idx_sl_section 用 (section_code, location_type) 而不是只有 section_code：
// 库位树与领用下拉的真实查询是
//
//	WHERE section_code = ? AND location_type IN ('center','station')
//
// 与 mechops 既有 idx_res_subtype / idx_order_dom 的"分区码在前"风格一致。
// §4.2 只写了索引名没给列序，这里补上并列进 migrate_indexes_test.go，
// 免得下一轮又被"更正"成单列。
type StockLocation struct {
	ID           uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	LocationCode string `gorm:"column:location_code;size:64;not null;uniqueIndex:uk_sl_code,priority:1" json:"location_code"`
	LocationType string `gorm:"column:location_type;size:16;not null;index:idx_sl_section,priority:2" json:"location_type"`
	SectionCode  string `gorm:"column:section_code;size:64;not null;default:'';index:idx_sl_section,priority:1" json:"section_code"`
	Name         string `gorm:"column:name;size:128;not null;default:''" json:"name"`
	// SiteID 非空 = 站级柜绑定了点位。
	SiteID *uint64 `gorm:"column:site_id" json:"site_id,omitempty"`
	// Dom 是库位的**中心归属**（T-51 P1-1，设计 §3.4）。
	//
	// 为什么必须加这一列而不是拿 section_code 去比：section_code 是路段码，
	// 与授权域 `dom:<orgID>` 之间没有函数依赖 —— 段码 S01 属于哪个中心是
	// 组织配置，SQL 里推不出来（§3.4 的第一行结论）。
	//
	// 空串 = **未归属**，按 D-6 对任何人不可见（含超管）：滚动发布期间老行
	// 都是空串，把"空串"读成"全局可见"会让灰度期所有存量库位裸奔。
	// not null + default '' 是为了滚动安全：旧进程 INSERT 时会省略这一列。
	Dom string `gorm:"column:dom;size:64;not null;default:'';index:idx_sl_dom" json:"dom"`
	// Enabled 的写路径必须走 store.createHonoringEnabled（见 write_guards.go）：
	// GORM 会把 bool 零值从 INSERT 列表里去掉，让 DDL 的 DEFAULT 1 盖掉"停用"。
	Enabled      bool                  `gorm:"column:enabled;not null;default:true" json:"enabled"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_sl_code,priority:2" json:"-"`
}

func (StockLocation) TableName() string { return "mechops_stock_locations" }

// SpareStockLevel is the per-location quantity of one part (§4.2).
//
// T-55 只读它做"库位存在"的旁证之一（实际上 T-55 读的是 StockLocation）；
// 写：无。qty 的扣减由 T-37 用 `UPDATE ... SET qty = qty - ? WHERE qty >= ?`
// 原子完成，本任务不碰。
//
// uk_ssl 是 (part_id, location_id, delete_marker) —— §4.2 原文只写了前两列。
// 这里按项目铁律补上 delete_marker：唯一索引不带软删标记时，
// "软删一条库存行，再给同一 (part, location) 建行"会被永久挡死
// （与 mechops_work_orders.uk_order_no 同一个形状）。这是对既有文档的更正，
// 已在 migrate_indexes_test.go 里断言列序，防止被改回两列。
type SpareStockLevel struct {
	ID           uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	PartID       uint64                `gorm:"column:part_id;not null;uniqueIndex:uk_ssl,priority:1" json:"part_id"`
	LocationID   uint64                `gorm:"column:location_id;not null;uniqueIndex:uk_ssl,priority:2" json:"location_id"`
	Qty          int                   `gorm:"column:qty;not null;default:0" json:"qty"`
	MinQty       int                   `gorm:"column:min_qty;not null;default:0" json:"min_qty"`
	MaxQty       int                   `gorm:"column:max_qty;not null;default:0" json:"max_qty"`
	ReorderPoint int                   `gorm:"column:reorder_point;not null;default:0" json:"reorder_point"`
	KanbanState  string                `gorm:"column:kanban_state;size:16;not null;default:full" json:"kanban_state"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_ssl,priority:3" json:"-"`
}

func (SpareStockLevel) TableName() string { return "mechops_spare_stock_levels" }

// SpareForecast is one month of consumption fact for one (part, section).
//
// 表里**只有事实行**：一行 = 某备件在某中心某 UTC 自然月实际领用了多少。
// 没有 section_code=” 的"synthetic 全域行"：全域数字由读侧对事实行 SUM 得出。
// 理由（Q-1 口径）：如果表里同时存在"各中心行"和一条"全域行"，任何
// `SUM(actual_qty)` 都会把同一笔领用算两遍，而这个错误**不会报错**。
// 空串 section_code 在本表里只表示"这批领用无法归属到中心"（工单没有
// section_code），它是一个事实，不是汇总。
//
// 本期只有 actual_qty / samples_months / computed_at 会被写：
// forecast_qty / method / confidence 恒 NULL / 'none'，由二期 FR-606 回填。
//
// uk_forecast 是四列 (spare_part_id, section_code, period_month, delete_marker)：
// 前三列是业务键，末列是软删标记。delete_marker 要显式写 priority:4 是为了
// **锁住列序**：priority 缺省时 GORM 按字段注册顺序把该列并入同名索引
// （本版本实测不会拆成单列索引，列序也正确），但列序就变成"随字段声明顺序
// 漂移"的隐式结果；而 upsert 的 ON CONFLICT 目标写死这四列，漂移后两边就不再
// 一一对应（migrate_indexes_test.go 有列序断言盯着）。
type SpareForecast struct {
	ID          uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SparePartID uint64 `gorm:"column:spare_part_id;not null;uniqueIndex:uk_forecast,priority:1" json:"spare_part_id"`
	SectionCode string `gorm:"column:section_code;size:64;not null;default:'';uniqueIndex:uk_forecast,priority:2" json:"section_code"`
	// PeriodMonth 是 CHAR(7) 的 "YYYY-MM"。字符串比较即时间序，
	// 范围过滤/排序/分组全用字符串，禁止 DATE_FORMAT / strftime（跨方言不通）。
	PeriodMonth string `gorm:"column:period_month;type:char(7);not null;uniqueIndex:uk_forecast,priority:3;index:idx_fc_period" json:"period_month"`
	// ActualQty 是该月该 (备件, 中心) 的领用出库汇总，本期唯一被写的量。
	ActualQty int `gorm:"column:actual_qty;not null;default:0" json:"actual_qty"`
	// ForecastQty / Confidence 本期恒 NULL（nil）。
	ForecastQty *int     `gorm:"column:forecast_qty" json:"forecast_qty"`
	Method      string   `gorm:"column:method;size:32;not null;default:none" json:"method"`
	Confidence  *float64 `gorm:"column:confidence;type:decimal(5,2)" json:"confidence"`
	// SamplesMonths 是"窗口内有数的月份数"，不是"表存在了多少个月"。
	// 封顶 12（biz.ForecastMonthWindow）；二期判断"样本是否充足"时必须
	// 结合 actual_qty 的零值分布，不能只看它等于 12。
	SamplesMonths uint8 `gorm:"column:samples_months;type:tinyint;not null;default:0" json:"samples_months"`
	// ComputedAt 是本行最后一次被聚合任务推进的时间（UTC）。
	ComputedAt   time.Time             `gorm:"column:computed_at;not null;index:idx_fc_computed" json:"computed_at"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_forecast,priority:4" json:"-"`
}

func (SpareForecast) TableName() string { return "mechops_spare_forecasts" }
