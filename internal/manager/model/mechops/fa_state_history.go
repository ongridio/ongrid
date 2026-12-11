package mechops

import "time"

// ---------------------------------------------------------------------------
// 功能体状态流水（FR-105 / T-13）
//
// 只追加，不更新、不删除（保留期清理除外）——与 mechops_asset_changes 同一
// 口径。它回答的是「这条功能体什么时候因为什么变过状态」，所以**只在状态
// 变化时写一行**：9.5 万台按分钟采样，把每次采样都落库会把这张表撑爆，而且
// 问题问的不是「每分钟什么状态」，是「什么时候变的」。
//
// 不软删：流水没有"删除"这个语义。保留期到点后由 PruneFAStateHistory 硬删。
// ---------------------------------------------------------------------------

// FaStateHistoryRetentionDays 是流水的保留期（PRD 定 180 天）。
//
// 180 天而不是 365：功能体状态流水的主要用途是故障复盘与月度 SA 复算（周/月
// 粒度），半年足够覆盖一个季度复盘加一个季度缓冲；再长的话单表行数会到十亿级，
// 而查询模式（按 FA + 时间范围）决定了它不适合无限增长。
const FaStateHistoryRetentionDays = 180

// FaStateHistory is one row of mechops_fa_state_history.
type FaStateHistory struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	// FunctionalAssetID + OccurredAt 是复合索引：页面按一条功能体的时间线读，
	// 清理按时间扫，两个方向都被这一个索引覆盖。
	FunctionalAssetID uint64 `gorm:"column:functional_asset_id;not null;index:idx_fsh_fa,priority:1" json:"functional_asset_id"`
	FaCode            string `gorm:"column:fa_code;size:64;not null;default:''" json:"fa_code"`
	// FromState 为空串表示**首次观测**（这条功能体第一次被评估），不是"从正常
	// 变过来"。重启后内存里的 pending 归零，第一拍会为每台功能体再写一行
	// FromState="" —— 读端（时间线）看到它应当理解为"重新开始观测"，而不是一次
	// 状态迁移；不要据此统计"故障次数"。
	FromState  string    `gorm:"column:from_state;size:16;not null;default:''" json:"from_state"`
	ToState    string    `gorm:"column:to_state;size:16;not null" json:"to_state"`
	Reason     string    `gorm:"column:reason;size:64;not null;default:''" json:"reason"`
	Score      float64   `gorm:"column:score;type:decimal(5,4);not null;default:0" json:"score"`
	OccurredAt time.Time `gorm:"column:occurred_at;not null;index:idx_fsh_fa,priority:2;index:idx_fsh_occurred" json:"occurred_at"`
	CreatedAt  time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

func (FaStateHistory) TableName() string { return "mechops_fa_state_history" }
