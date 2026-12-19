package mechops

import (
	"math"
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 盘点单与盘点明细（T-38 / FR-505，第 35、36 张表）
//
// 为什么是两张表而不是"给库存行加几个字段"：盘点是**一次有边界的活动** ——
// 它有发起人、有范围、有开始与提交时刻、有"提交时账面已经变了"这个事实需要
// 留痕（R-38-6）。这些都不是某个 (备件, 库位) 的属性，而是"这一轮盘点"的属性。
//
// 三条口径写死在模型里，因为它们是整个切片的地基：
//
//  1. **`book_qty` 是冻结值，不是缓存**（R-38-1）。建单那一刻抄下来，之后
//     无论库位怎么被领用/补货，这一行都不再变 —— 否则"建单后领用 3 个，单据
//     账面数仍为原值"这条验收永远做不出来，因为读的时候会读到新值。
//  2. **`actual_qty IS NULL` 表示"没盘"，`0` 表示"盘出来是 0"**（R-38-2）。
//     用 0 表达"没盘"会让每一张草稿单在提交时凭空多出一批盘亏行，而盘亏是要
//     追责的。这条约束落在列的可空性上，而不是靠某个布尔位与它保持一致。
//  3. **`state` 三值（unentered / counted / excluded）**：`excluded` 是"本单
//     明确排除"（R-38-4），它**不计入相符率分母**；它与"没盘"是两件事 ——
//     前者是人做的决定，后者是还没干活。
// ---------------------------------------------------------------------------

// 盘点单状态闭集。
//
//	draft      草稿：可录、可改、可排除、可删；**库存数字一条都不动**
//	submitted  已提交：内容与库存都已定型，不可编辑（R-38-10）
//
// 为什么"已被重开单取代"不占一个 state 值：R-38-6 的动作①是"按当前账面重开
// **并保留已录实盘数**"，旧单的价值就是"当时那一版账面 + 那半天录的数"，它仍然
// 是一张 draft（只是不再可编辑、也不再挡住领用）。用一个独立的 `superseded_by`
// 列表达"被谁取代"比塞进 state 更准确 —— state 描述的是**单据的进度**，不是
// **单据之间的关系**。
const (
	StocktakeStateDraft     = "draft"
	StocktakeStateSubmitted = "submitted"
)

// allStocktakeStates 是盘点单状态的封闭集合。
var allStocktakeStates = []string{StocktakeStateDraft, StocktakeStateSubmitted}

// IsValidStocktakeState reports whether v is one of the 2 stocktake states.
func IsValidStocktakeState(v string) bool {
	for _, s := range allStocktakeStates {
		if v == s {
			return true
		}
	}
	return false
}

// AllStocktakeStates returns a copy of the closed 2-value set.
func AllStocktakeStates() []string {
	out := make([]string, len(allStocktakeStates))
	copy(out, allStocktakeStates)
	return out
}

// 盘点明细行的状态闭集（R-38-2 与 R-38-4 的落地）。
//
//	unentered  还没录（actual_qty IS NULL）—— **永不参与差异计算**，提交时拦下
//	counted    已录（actual_qty 非 NULL，含"盘出来是 0"）
//	excluded   本单明确排除 —— 不计入相符率分母，也不改库存
//
// 三者互斥且完备：任何一行在提交那一刻必须落在这三态之一，没有第四种。
const (
	StocktakeItemUnentered = "unentered"
	StocktakeItemCounted   = "counted"
	StocktakeItemExcluded  = "excluded"
)

// allStocktakeItemStates 是明细行状态的封闭集合。
var allStocktakeItemStates = []string{
	StocktakeItemUnentered, StocktakeItemCounted, StocktakeItemExcluded,
}

// IsValidStocktakeItemState reports whether v is one of the 3 item states.
func IsValidStocktakeItemState(v string) bool {
	for _, s := range allStocktakeItemStates {
		if v == s {
			return true
		}
	}
	return false
}

// AllStocktakeItemStates returns a copy of the closed 3-value set.
func AllStocktakeItemStates() []string {
	out := make([]string, len(allStocktakeItemStates))
	copy(out, allStocktakeItemStates)
	return out
}

// 差异方向闭集（R-38-5 的方向校验）。
//
//	shortage 盘亏（实盘 < 账面）
//	surplus  盘盈（实盘 > 账面）
//
// 方向**不是**用户填的字段，而是由 `actual_qty - book_qty` 的符号算出来的：
// 让用户填方向就多一个能填错的地方，而"盘亏行选了盘盈的原因"正是 R-38-5 要
// 防的那类错误。
const (
	DiffDirectionShortage = "shortage"
	DiffDirectionSurplus  = "surplus"
)

// 差异原因闭集（PRD §3.3 的 6 类，产品定稿）。
//
//	issue_unlogged      领用未登记     盘亏   现场取了件没走单（最常见的盘亏）
//	logged_not_shipped  登记未出库     盘盈   系统记了出库、实物仍在该库位
//	wrong_location      归错库位       双向   实物在另一个库位
//	lost                遗失 / 被盗    盘亏   需中心负责人确认
//	damaged             损坏报废       盘亏   本期只记原因，不建报废单
//	legacy_mismatch     历史账实不符   双向   **仅用于首次基线盘点**
//
// 存字符串而不是 tinyint：差异台账（R-38-9）要按原因分组输出给集团物资看，
// 枚举数字每次都得反查一遍表。
const (
	DiffReasonIssueUnlogged    = "issue_unlogged"
	DiffReasonLoggedNotShipped = "logged_not_shipped"
	DiffReasonWrongLocation    = "wrong_location"
	DiffReasonLost             = "lost"
	DiffReasonDamaged          = "damaged"
	DiffReasonLegacyMismatch   = "legacy_mismatch"
)

// allDiffReasons 的顺序即页面下拉框的顺序（按"最常见的先选"排，不是字母序）。
var allDiffReasons = []string{
	DiffReasonIssueUnlogged, DiffReasonLoggedNotShipped, DiffReasonWrongLocation,
	DiffReasonLost, DiffReasonDamaged, DiffReasonLegacyMismatch,
}

// AllDiffReasons returns a copy of the closed 6-value set (in display order).
func AllDiffReasons() []string {
	out := make([]string, len(allDiffReasons))
	copy(out, allDiffReasons)
	return out
}

// IsValidDiffReason reports whether v is one of the 6 diff reasons.
func IsValidDiffReason(v string) bool {
	for _, r := range allDiffReasons {
		if v == r {
			return true
		}
	}
	return false
}

// DiffReasonDirection 把原因映射成它允许的方向（R-38-5 的方向校验表）。
//
// 返回**空切片**表示"不是合法原因"（空闭集 ⊆ 任何集合会让校验静默通过，
// 所以调用方必须先 IsValidDiffReason 再调它 —— 两个函数的职责分开，别合并）。
//
// 为什么"归错库位"与"历史账实不符"是双向：前者是同一笔实物在另一处盘盈，
// 盘亏方选它、并在对应库位盘盈同一笔；后者是首次基线盘点时"追溯不到具体原因"
// 的合法答案，两个方向都可能。
func DiffReasonDirection(reason string) []string {
	switch reason {
	case DiffReasonIssueUnlogged, DiffReasonLost, DiffReasonDamaged:
		return []string{DiffDirectionShortage}
	case DiffReasonLoggedNotShipped:
		return []string{DiffDirectionSurplus}
	case DiffReasonWrongLocation, DiffReasonLegacyMismatch:
		return []string{DiffDirectionShortage, DiffDirectionSurplus}
	}
	return nil
}

// DiffDirectionBetween 返回实盘与账面之间的方向（相等时返回空串）。
//
// 方向由数字算出来，不由用户填 —— 见上面 DiffDirection* 的说明。
func DiffDirectionBetween(bookQty, actualQty int) string {
	switch {
	case actualQty < bookQty:
		return DiffDirectionShortage
	case actualQty > bookQty:
		return DiffDirectionSurplus
	}
	return ""
}

// DiffReasonAllowsDirection 是方向校验的唯一实现（R-38-5）。
func DiffReasonAllowsDirection(reason, direction string) bool {
	if direction == "" {
		// 无差异行：任何原因都不成立（PRD「无差异行不允许填原因」）。
		return false
	}
	for _, d := range DiffReasonDirection(reason) {
		if d == direction {
			return true
		}
	}
	return false
}

// StocktakeRateDenominatorNote 是相符率分母口径的**页面写死文案**（R-38-8）。
//
// 为什么不放在前端各写一遍：这个数字是考核指标，"你们的分母和我们的不一样"
// 是这类指标最常见的争议来源。口径跟着数据一起返回，页面照抄即可。
const StocktakeRateDenominatorNote = "相符率 = 无差异行数 ÷ 本单提交行数（含盘盈行，不含被排除的未盘行）；" +
	"保留 1 位小数百分比"

// StocktakeMatchRate 算相符率（百分比，保留 1 位小数，**四舍五入**）。
//
// submitted 是**本单提交行数**：counted 行 + 盘盈行，**不含 excluded**（R-38-4
// 与 Q-7 的裁定）。分母为 0 时返回 0 —— 一张空单的相符率没有定义，返回 0 比
// 返回 NaN 更不会污染报表（NaN 会一路传染到汇总页）。
//
// 纯函数、不落库：同一张已提交单据任何时候重算都得同一数字（R-38-8）。
//
// 为什么在**整数域**里 +submitted/2 而不是 `math.Round(noDiff/submitted*100*10)/10`：
// 两个理由，缺一不可。
//
//  1. **正确性**（DEFECT-T38-03）：`noDiff*1000/submitted` 是整数除法，已经
//     把小数点后全部截断；再套 `math.Round` 等于 Round 一个整数 —— 空操作。
//     后果是凡第三位小数 ≥ 5 的比例（2/3=66.66→66.7、3/7=42.85→42.9）都
//     **系统性偏低 0.1 个百分点**，而相符率是集团物资看的考核指标，偏差方向
//     还恒定朝下，属于"分母口径"之外第二类会被质询的数字。
//  2. **可复现**：float 路径在半分位（12.5 / 37.5 / 62.5）上受 binade 边界
//     影响，"同一数字算两次不一样"（R-38-8 的验收项）。整数算术没有这个问题：
//     `(n*1000 + s/2) / s` 对一个 (n, s) 只有一个结果。
//
// s/2 的截断误差上界是 0.5 个基点(=0.05pp)，而我们要的是 1 位小数(10 个基点)，
// 所以 `s/2`（向下取整）与 `(s+1)/2` 对最终 1 位小数的结果完全一样 —— 用前者
// 是因为它是标准的 round-half-up 写法，不需要额外解释。
func StocktakeMatchRate(noDiffLines, submittedLines int) float64 {
	if submittedLines <= 0 {
		return 0
	}
	basisPoints := (int64(noDiffLines)*1000 + int64(submittedLines)/2) / int64(submittedLines)
	return math.Round(float64(basisPoints)) / 10
}

// Stocktake 是一张盘点单（R-38-1 建单冻结、R-38-10 已提交不可编辑）。
type Stocktake struct {
	ID       uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TakeCode string `gorm:"column:take_code;size:32;not null;uniqueIndex:uk_take_code,priority:1" json:"take_code"`
	// ScopeJSON 是范围的**原始形状**（`{"location_ids":[],"part_ids":[],"all":false}`）。
	//
	// ⚠️ 它**不参与任何 SQL 判断**（跨方言铁律：SQL 里不解析 JSON）。判断用的是
	// 下面的 ScopeAll 与 SectionCode 两个列 —— 它们是 Go 侧从同一份 scope 派生的
	// 副本，写一次、读多次，永远不会与 JSON 打架（因为 JSON 只被展示与追溯用）。
	ScopeJSON string `gorm:"column:scope_json;type:text;not null" json:"scope_json"`
	// ScopeAll = scope.all 的落库副本。`HasOpenStocktake`（领用门禁）靠它回答
	// "有没有一张进行中的**全库**盘点"，而这个问题必须在 SQL 里回答得出来。
	//
	// 与 State 组成 idx_take_open (state, scope_all)：门禁的谓词是
	// `state='draft' AND ... AND (scope_all=1 OR section_code IN (...))`，
	// 等值前缀就是这两列。没有它，领用这条热路径每扣一件都要扫全表盘点单
	// （盘点单数量不多，但领用是每次扫码都走的路，而且扫描量随历史盘点线性增长）。
	ScopeAll bool `gorm:"column:scope_all;not null;default:false;index:idx_take_open,priority:2" json:"scope_all"`
	// SectionCode 空串 = 全库/跨中心（与 SpareForecast 的空串语义一致）。
	SectionCode string `gorm:"column:section_code;size:64;not null;default:'';index:idx_take_section,priority:1" json:"section_code"`
	State       string `gorm:"column:state;size:16;not null;default:draft;index:idx_take_section,priority:2;index:idx_take_open,priority:1" json:"state"`
	// CreatedBy / SubmittedBy 分开存：R-38-10 要求"提交人 ≠ 建单人时两者都要留痕"，
	// 而这两个人常常不是同一个（建单的人下班了，晚班的人替他提交）。
	CreatedBy   uint64     `gorm:"column:created_by;not null;default:0" json:"created_by"`
	SubmittedBy *uint64    `gorm:"column:submitted_by" json:"submitted_by,omitempty"`
	SubmittedAt *time.Time `gorm:"column:submitted_at" json:"submitted_at,omitempty"`
	// LineCount / UnenteredCount 是**缓存**，由明细现算后写回（列表页要显示
	// "还有 12 行没盘"，逐行 COUNT 会让列表变成 N+1 查询）。它们不参与提交判定
	// —— 提交判定永远现查 items，缓存只服务展示。
	LineCount      int `gorm:"column:line_count;not null;default:0" json:"line_count"`
	UnenteredCount int `gorm:"column:unentered_count;not null;default:0" json:"unentered_count"`
	// SupersededBy 非空 = 本单已被某张"重开单"取代（R-38-6 的动作①）。
	//
	// 设计 §5.2 明确写"原单标记 superseded_by，不变更库存"，而 §2.2 的列清单
	// 漏了这一列 —— 以 §5.2 的流程为准（没有它，重开之后旧单会继续挡住领用，
	// 因为它仍然是一张 draft）。
	SupersededBy *uint64    `gorm:"column:superseded_by" json:"superseded_by,omitempty"`
	CreatedAt    time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time `gorm:"column:deleted_at" json:"-"`
	// DeleteMarker 在唯一索引末列：作废一张草稿单之后，同一个 take_code 要能
	// 重新建回来（项目铁律，同 spare.go:152）。
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_take_code,priority:2" json:"-"`
}

func (Stocktake) TableName() string { return "mechops_stocktakes" }

// IsEditable 报告这张单现在还能不能改（草稿且未被取代）。
//
// 单独一个方法而不是各处写 `State == draft`：重开之后旧单仍然是 draft，
// 只判 state 会让它继续可编辑 —— 而它的 book_qty 已经过期，改它等于把两个
// 版本的账面混在一张单里。
func (s *Stocktake) IsEditable() bool {
	if s == nil {
		return false
	}
	return s.State == StocktakeStateDraft && s.SupersededBy == nil
}

// StocktakeItem 是盘点明细的一行（一个「备件 + 库位」）。
//
// uk_take_item 的四列顺序写死并带 priority：前三列是业务键（一张单内同一
// (件, 库位) 只能有一行 —— 盘盈行的 book_qty=0 也走同一键，于是"同件同柜盘
// 两次"被索引挡住），末列 delete_marker 是项目铁律。
type StocktakeItem struct {
	ID          uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	StocktakeID uint64 `gorm:"column:stocktake_id;not null;uniqueIndex:uk_take_item,priority:1;index:idx_ti_take_state,priority:1" json:"stocktake_id"`
	PartID      uint64 `gorm:"column:part_id;not null;uniqueIndex:uk_take_item,priority:2" json:"part_id"`
	LocationID  uint64 `gorm:"column:location_id;not null;uniqueIndex:uk_take_item,priority:3" json:"location_id"`
	// BookQty 是**建单那一刻**该库位的数量（R-38-1）。它永不更新：提交时的
	// 比对就是"这一列 vs 现在的 stock_levels.qty"。
	BookQty int `gorm:"column:book_qty;not null;default:0" json:"book_qty"`
	// ActualQty 为 NULL = 没盘（R-38-2 的核心）。0 是**有效值**（盘出来是 0），
	// 所以这一列必须可空 —— 用 0 表示"没盘"会让草稿单在提交时凭空多出盘亏。
	ActualQty *int `gorm:"column:actual_qty" json:"actual_qty,omitempty"`
	// State 见 StocktakeItem* 三值。它与 ActualQty 的一致性由写路径保证
	// （counted ⇔ ActualQty != nil，unentered ⇔ ActualQty == nil）。
	State      string     `gorm:"column:state;size:16;not null;default:unentered;index:idx_ti_take_state,priority:2" json:"state"`
	DiffReason string     `gorm:"column:diff_reason;size:32;not null;default:''" json:"diff_reason"`
	Note       string     `gorm:"column:note;size:255;not null;default:''" json:"note"`
	CreatedAt  time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt  time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt  *time.Time `gorm:"column:deleted_at" json:"-"`
	// delete_marker 在唯一索引末列：被排除/录错的行日后要能重新建回来。
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_take_item,priority:4" json:"-"`
}

func (StocktakeItem) TableName() string { return "mechops_stocktake_items" }

// DiffQty 返回实盘与账面的差额（未录入时返回 0 与 false）。
//
// 第二个返回值是"这一行算不算差异事实"：未录入（ActualQty == nil）不是差异，
// 是"还没盘" —— 这个区别就是 R-38-2 与 R-38-4 的全部内容。
func (i *StocktakeItem) DiffQty() (int, bool) {
	if i == nil || i.ActualQty == nil || i.State != StocktakeItemCounted {
		return 0, false
	}
	return *i.ActualQty - i.BookQty, true
}

// Direction 返回这一行的差异方向（无差异或未录入时返回空串）。
func (i *StocktakeItem) Direction() string {
	diff, ok := i.DiffQty()
	if !ok {
		return ""
	}
	return DiffDirectionBetween(0, diff)
}
