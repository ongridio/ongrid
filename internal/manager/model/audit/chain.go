package audit

import "time"

// ChainHead 是审计哈希链的单行游标（主键恒为 1）。
//
// 作用有两个：
//  1. 写入串行化：每个 Insert 在事务里 SELECT ... FOR UPDATE 本行拿链头哈希，
//     多实例并发写时由数据库行锁排队，保证 prev_hash 不出现分叉。
//  2. 保留清理锚点：审计按 180 天滚动删除旧行时，链的起点由 PrunedLastID /
//     PrunedHash 锚定，避免"删老行 → 剩余链校验失败"；校验时同时能发现
//     前缀被多删/少删（首行 id 必须等于 PrunedLastID+1，prev_hash 必须等于
//     PrunedHash）。
type ChainHead struct {
	ID           uint64    `gorm:"primaryKey"`
	LastID       uint64    `gorm:"not null;default:0"`
	Hash         string    `gorm:"size:64;not null;default:''"`
	PrunedLastID uint64    `gorm:"not null;default:0"`
	PrunedHash   string    `gorm:"size:64;not null;default:''"`
	UpdatedAt    time.Time `gorm:"autoUpdateTime"`
}

// TableName pins the chain head table.
func (ChainHead) TableName() string { return "audit_chain_head" }

// ChainVerification is the result of one full-chain verification pass
// (PRD FR-903 篡改可发现).
type ChainVerification struct {
	Valid        bool   `json:"valid"`
	Checked      int    `json:"checked"`
	BrokenID     uint64 `json:"broken_id,omitempty"`
	Reason       string `json:"reason,omitempty"`
	HeadID       uint64 `json:"head_id"`
	HeadHash     string `json:"head_hash"`
	PrunedLastID uint64 `json:"pruned_last_id,omitempty"`
}
