package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 库存流水与补货单（T-37 / FR-504，第 33、34 张表）
//
// 为什么是"一张流水表 + 一张补货单"，而不是"只给库存行加两列"：
//
//	流水  mechops_stock_movements 是**发生过的事**（append-only，没有软删、
//	      没有删除端点）。它承担三件别处都做不到的事：
//	      ① R-37-10 的流水查询（备件 + 库位 + 时间段 + 变动类型 + 来源单号）；
//	      ② Q-9 的「未扣减」派生标注 —— 某条 part_issued 是否扣过库存 =
//	         `存在 movement WHERE work_order_event_id = ? AND movement_type = 'issue'`。
//	         替代方案（全局基线时间戳 / 库位上的 stock_enabled_at）都答不对
//	         "A 中心先启用、B 中心后启用"这种分批切换；
//	      ③ R-36-4 的「仅应急」待换回事实（replace_back_due_at /
//	         replaced_back_at 两列都在流水行上，因为"该换回的是什么"就是
//	         那一次领用本身，不是备件属性）。
//
//	补货单 mechops_replenishments 承载 R-37-7 的幂等与 R-37-8 的「已到 N/M」：
//	需求量 M 必须在扫码那一刻**冻结**，否则入库过程中分母跟着变，"已到 N/M"
//	就没有意义了。冻结就要落库，落库就要一张表。
//
// 为什么补货需求与人工调拨**合成一张**（source 区分 kanban_scan / manual）：
// R-37-2 规定一切入库方向恒为自上而下，于是"扫码产生的需求"与"人工登记的
// 调拨"在结构上完全同形（part / from / to / 需求量 / 已到量 / 状态），只差
// 来源与初始状态。拆两张会造出"同一件事的两个状态机"。
// ---------------------------------------------------------------------------

// 库存变动类型闭集（movement_type）。
//
// 四个值对应四条会改 qty 的路径，一条不缺一条不多：
//
//	issue             领用出库（part_issued 事件的对偶）
//	replenish_out     调拨/补货的出库侧（来源库位减）
//	replenish_in      调拨/补货的入库侧（去向库位增）
//	stocktake_adjust  盘点调整（T-38 提交时写，正负都有可能）
//
// 为什么不复用 issue 表示 replenish_out：R-37-10 要求"可按变动类型查询"，
// 而"这个月领用了多少"与"这个月从中心库往下发了多少"是两个完全不同的报表
// 问题 —— 混成一个值，出库统计会把补货算成现场消耗。
const (
	MovementTypeIssue           = "issue"
	MovementTypeReplenishIn     = "replenish_in"
	MovementTypeReplenishOut    = "replenish_out"
	MovementTypeStocktakeAdjust = "stocktake_adjust"
)

// allMovementTypes 是变动类型的封闭集合。
var allMovementTypes = []string{
	MovementTypeIssue, MovementTypeReplenishIn,
	MovementTypeReplenishOut, MovementTypeStocktakeAdjust,
}

// AllMovementTypes returns a copy of the closed 4-value set.
func AllMovementTypes() []string {
	out := make([]string, len(allMovementTypes))
	copy(out, allMovementTypes)
	return out
}

// IsValidMovementType reports whether v is one of the 4 movement kinds.
func IsValidMovementType(v string) bool {
	for _, t := range allMovementTypes {
		if v == t {
			return true
		}
	}
	return false
}

// 变动来源单据类型闭集（source_type）。它决定 source_id 指向哪张表 ——
// 没有它，一个 42 既可能是工单也可能是补货单，追踪就断了。
const (
	MovementSourceWorkOrder     = "work_order"
	MovementSourceReplenishment = "replenishment"
	MovementSourceStocktake     = "stocktake"
)

// 补货单状态闭集。
//
//	open       还在等货（open_key = "open"）
//	fulfilled  已到量 >= 需求量
//	cancelled  人工作废（本期没有端点，保留取值给 T-38/T-42 的撤销入口）
const (
	ReplenishmentStateOpen      = "open"
	ReplenishmentStateFulfilled = "fulfilled"
	ReplenishmentStateCancelled = "cancelled"
)

// allReplenishmentStates 是补货单状态的封闭集合。
var allReplenishmentStates = []string{
	ReplenishmentStateOpen, ReplenishmentStateFulfilled, ReplenishmentStateCancelled,
}

// IsValidReplenishmentState reports whether v is one of the 3 states.
func IsValidReplenishmentState(v string) bool {
	for _, s := range allReplenishmentStates {
		if v == s {
			return true
		}
	}
	return false
}

// 补货单来源闭集。
//
//	kanban_scan  空箱扫码产生（R-37-7）
//	manual       人工调拨/入库登记（R-37-8）
const (
	ReplenishmentSourceKanbanScan = "kanban_scan"
	ReplenishmentSourceManual     = "manual"
)

// ReplenishmentOpenKey 是"这条需求还没关闭"的代数值，写进 open_key 列。
//
// 关闭时这一列必须置 **NULL**（不是空串、不是 "closed"）：MySQL 与 SQLite 的
// 唯一索引都允许多个 NULL，于是「同件同柜最多一条未完成需求」由
// uk_repl_open(part_id, to_location_id, open_key, delete_marker) 兜底，而多条
// 已完成单可以共存。置成空串会让第二条已完成单撞键（第二次补货永远建不出来），
// 置成 "closed" 同理。这是本项目 client_op_id / inspection_run_id 用过的同一手法。
const ReplenishmentOpenKey = "open"

// StockMovement 是一次库存变动的事实行（append-only）。
//
// ⚠️ **没有 delete_marker、没有 deleted_at、没有 updated_at**，也不提供删除
// 端点：它是"发生过的事"，与 mechops_work_order_events / mechops_inspection_runs
// 同级。别"顺手补上"软删 —— 唯一索引收尾 delete_marker 这条项目铁律的例外
// 就是 append-only 表（没有唯一索引，也没有删除动作，两件事一起成立才例外）。
//
// QtyAfter 是**变动之后**的库位数量：只存 delta 的话，"那一刻账面是多少"要靠
// 从期初一路累加，而期初本身又是人填的。存下来才能让盘点差异逐笔对齐。
//
// WorkOrderEventID 是 Q-9 的承重点：它与工单事件一对一，于是"这条领用扣过库存
// 没有"是一条 `WHERE work_order_event_id = ?` 的点查，跨方言、零 JSON 解析。
type StockMovement struct {
	ID         uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	PartID     uint64 `gorm:"column:part_id;not null;index:idx_mv_part_loc_time,priority:1" json:"part_id"`
	LocationID uint64 `gorm:"column:location_id;not null;index:idx_mv_part_loc_time,priority:2" json:"location_id"`
	// DeltaQty 带符号：出库为负、入库为正。用有符号列而不是两个"进/出"列，
	// 是因为 R-37-11 的"按明细重算汇总"就是 `SUM(delta_qty)` —— 分成两列会
	// 让每个消费方各写一次减法，而减法写反了不会报错。
	DeltaQty int `gorm:"column:delta_qty;not null" json:"delta_qty"`
	// QtyAfter 是变动后该库位的数量（见类型注释）。
	QtyAfter     int    `gorm:"column:qty_after;not null;default:0" json:"qty_after"`
	MovementType string `gorm:"column:movement_type;size:24;not null;index:idx_mv_type" json:"movement_type"`
	// SourceType / SourceID / SourceNo 是"追到来源单据"的三件套。
	//
	// SourceNo 是**冗余存下来的单号**（工单号 / 补货单号 / 盘点单号）：单号在
	// 来源表里，但流水是五年后还要能读的台账，届时那张单可能已被软删甚至归档。
	// 冗余一份单号让"这笔变动来自 MO20260101xxxx"这句话永远成立；它不是第二
	// 事实源（数量与归属仍以 source_id 为准），只是一份不可变快照。
	SourceType string `gorm:"column:source_type;size:24;not null;default:'';index:idx_mv_source,priority:1" json:"source_type"`
	SourceID   uint64 `gorm:"column:source_id;not null;default:0;index:idx_mv_source,priority:2" json:"source_id"`
	SourceNo   string `gorm:"column:source_no;size:64;not null;default:''" json:"source_no"`
	// WorkOrderEventID 只在 movement_type=issue 时有值（Q-9 的派生依据）。
	//
	// 单列索引而不是复合：查询恒为 `WHERE work_order_event_id = ?`（点查，
	// 每条事件问一次"扣过没有"），前缀再多一列没有收益。
	WorkOrderEventID *uint64 `gorm:"column:work_order_event_id;index:idx_mv_worep" json:"work_order_event_id,omitempty"`
	// SubstituteForPartID 非空 = 这次领用的是**替代件**，它本该用哪个件。
	// 与 SpareSubstitute 的方向一致：被领的件（PartID）顶替了 SubstituteForPartID。
	SubstituteForPartID *uint64 `gorm:"column:substitute_for_part_id" json:"substitute_for_part_id,omitempty"`
	// ReplaceBackDueAt / ReplacedBackAt 是 R-36-4「仅应急」的两列：
	// 前者在领用时必填（缺失 → 400），后者由"我已换回"的动作写入；
	// 两者同为非空之前，这张工单不允许关单（order_guards 的第四道门禁）。
	ReplaceBackDueAt *time.Time `gorm:"column:replace_back_due_at;index:idx_mv_replace" json:"replace_back_due_at,omitempty"`
	ReplacedBackAt   *time.Time `gorm:"column:replaced_back_at" json:"replaced_back_at,omitempty"`
	// ActorID / ActorName 是"谁动的柜子"。姓名一起存：五年后 IAM 里那个账号
	// 可能已经不在，而台账要能直接显示一个人名。
	ActorID   *uint64   `gorm:"column:actor_id" json:"actor_id,omitempty"`
	ActorName string    `gorm:"column:actor_name;size:128;not null;default:''" json:"actor_name"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime;index:idx_mv_part_loc_time,priority:3" json:"created_at"`
}

func (StockMovement) TableName() string { return "mechops_stock_movements" }

// IsUnreplacedEmergency 报告这一行是否是一条"还没换回"的应急替代领用。
//
// 判定放在 model 里（而不是各处各写一遍三个条件）：关单门禁、待办列表、
// 报表都会问同一个问题，而三处各写一遍的后果是漏掉一个条件的那种写法
// （最常见的是漏 replaced_back_at，于是换了回来仍然关不了单）。
func (m *StockMovement) IsUnreplacedEmergency() bool {
	if m == nil {
		return false
	}
	return m.ReplaceBackDueAt != nil && m.ReplacedBackAt == nil
}

// Replenishment 是一条补货需求 / 一次调拨登记（R-37-7 / R-37-8）。
//
// uk_repl_open 的四列顺序写死并带 priority 的理由见 ReplenishmentOpenKey：
// open_key 是"开区间唯一"的载体，关闭时置 NULL；它必须排在 delete_marker
// 之前，且 delete_marker 必须在末列（项目铁律，同 spare.go 的既有裁定）。
//
// idx_repl_to 是补货建议列表的形状（`part_id=? AND to_location_id=? AND state=?`）。
type Replenishment struct {
	ID       uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ReplCode string `gorm:"column:repl_code;size:32;not null;uniqueIndex:uk_repl_code,priority:1" json:"repl_code"`
	PartID   uint64 `gorm:"column:part_id;not null;uniqueIndex:uk_repl_open,priority:1;index:idx_repl_to,priority:1" json:"part_id"`
	// FromLocationID 是**上级库位**（货从哪来）。R-37-2 规定方向恒为自上而下，
	// 所以它只能是一级之上的库位，没有"平级调拨"。
	FromLocationID uint64 `gorm:"column:from_location_id;not null" json:"from_location_id"`
	// ToLocationID 是缺货的那一头。open_key 与它配对做开区间唯一。
	ToLocationID uint64 `gorm:"column:to_location_id;not null;uniqueIndex:uk_repl_open,priority:2;index:idx_repl_to,priority:2" json:"to_location_id"`
	// RequestedQty 是扫码/登记那一刻**冻结**的需求量（见类型注释）。
	RequestedQty int `gorm:"column:requested_qty;not null;default:0" json:"requested_qty"`
	// ReceivedQty 是累计到货量。部分入库时需求保留，页面显示"已到 N/M"。
	ReceivedQty int    `gorm:"column:received_qty;not null;default:0" json:"received_qty"`
	State       string `gorm:"column:state;size:16;not null;default:open;index:idx_repl_to,priority:3" json:"state"`
	Source      string `gorm:"column:source;size:16;not null;default:manual" json:"source"`
	// OpenKey 见 ReplenishmentOpenKey：open 时是常量 "open"，关闭时**必须**置
	// nil。⚠️ 两处 state 变更（fulfilled / cancelled）都要写，漏一处会让该库位
	// 永久不能再建补货单（唯一索引里那条旧的 "open" 还在）。
	OpenKey *string `gorm:"column:open_key;size:16;uniqueIndex:uk_repl_open,priority:3" json:"-"`
	Note    string  `gorm:"column:note;size:255;not null;default:''" json:"note"`
	// CreatedBy 是"谁发起的需求"。扫码补货的价值一半在"谁在什么时候发现缺货"。
	CreatedBy   uint64     `gorm:"column:created_by;not null;default:0" json:"created_by"`
	FulfilledAt *time.Time `gorm:"column:fulfilled_at" json:"fulfilled_at,omitempty"`
	CreatedAt   time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt   time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt   *time.Time `gorm:"column:deleted_at" json:"-"`
	// DeleteMarker 在唯一索引末列：作废过的补货单要能重新建回来（同 spare.go:152）。
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_repl_code,priority:2;uniqueIndex:uk_repl_open,priority:4" json:"-"`
}

func (Replenishment) TableName() string { return "mechops_replenishments" }
