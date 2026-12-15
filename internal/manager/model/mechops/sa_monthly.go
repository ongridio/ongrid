package mechops

import "time"

// ---------------------------------------------------------------------------
// FR-703 月度关账（第 42 张表）
//
// 「月度关账」的语义是**快照冻结**：调用一次 POST /fa/availability/monthly-close
// 后，该 (month, scope_key) 的 SA 报告（含 ranking）就固化成一行，之后再读只能
// 拿到这份快照，不会被后续补录的状态流水改掉。它与 GET /fa/availability 的
// 区别正是这一点：后者每次实时重算，前者是「这个月已经关账了，数字以这份为准」。
//
// 三条结构性决定：
//
//  1. **没有 delete_marker、没有 UPDATE 路径**。关账是不可逆的冻结，唯一索引
//     uk_sa_monthly_closing(month, scope_key) 是幂等锚点：并发关账撞索引时由
//     store 映射为冲突，biz 回读既有行返回 already_closed=true。
//  2. **payload 是整份 FaSaReport 的 JSON**（不拆列）。报告本身已经包含 items /
//     ranking / 汇总字段，拆列会制造第二份会漂的口径。`type:text` 且**不带
//     default 字面量** —— MySQL 8.0 的 TEXT 列不接受 DEFAULT（Error 1101）。
//  3. **scope_key 两个取值形态**：`all`（超管/全中心）或排序后逗号拼接的 dom
//     列表（如 `dom:2,dom:3`）。非超管只能读写自己 scope_key 的那一行，跨作用域
//     读不到（biz 按调用方作用域点查，不做「按 month 随便读一条」的接口）。
// ---------------------------------------------------------------------------

// SAMonthlyClosing 是一行月度关账快照（mechops_sa_monthly_closings）。
type SAMonthlyClosing struct {
	ID       uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	Month    string `gorm:"column:month;size:7;not null;uniqueIndex:uk_sa_monthly_closing,priority:1" json:"month"`
	ScopeKey string `gorm:"column:scope_key;size:191;not null;uniqueIndex:uk_sa_monthly_closing,priority:2" json:"scope_key"`
	WindowFrom time.Time `gorm:"column:window_from;not null" json:"window_from"`
	WindowTo   time.Time `gorm:"column:window_to;not null" json:"window_to"`
	// Payload 是 FaSaReport 的 JSON 快照。type:text 列不许带 default 标签。
	Payload  string    `gorm:"column:payload;type:text;not null" json:"payload"`
	ClosedBy string    `gorm:"column:closed_by;size:191;not null;default:''" json:"closed_by"`
	ClosedAt time.Time `gorm:"column:closed_at;not null" json:"closed_at"`
}

// TableName pins the physical name: a rename here would make AutoMigrate
// silently create a second table and leave the first one orphaned.
func (SAMonthlyClosing) TableName() string { return "mechops_sa_monthly_closings" }
