package mechops

import (
	"context"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 功能体状态的实时取数（T-13）—— 消费方定义的接口
//
// biz 不 import data 的具体包，所以循环要什么，就在这里声明什么。
// 实现见 data/mechops/store/fa_state.go。
// ---------------------------------------------------------------------------

// FAMemberSnapshot is one member's live state plus when it was last observed.
type FAMemberSnapshot struct {
	ResourceID      uint64
	Role            string
	RedundancyGroup string
	State           string
	Weight          float64
	// ObservedAt 是该成员最后一次被采到的时刻。零值 = 从未采到 —— 评估层按
	// unknown 超时处理，不当成"正常"。
	ObservedAt time.Time
}

// FAChildSnapshot is one child functional asset's state.
type FAChildSnapshot struct {
	FaID       uint64
	State      string
	Weight     float64
	ObservedAt time.Time
}

// FALiveState is everything the derivation needs about one FA at one instant.
type FALiveState struct {
	Members  []FAMemberSnapshot
	Children []FAChildSnapshot
}

// FAStateFeed reads the live inputs of the state loop.
type FAStateFeed interface {
	// ListFAsForState walks functional assets by id cursor (id > afterID).
	ListFAsForState(ctx context.Context, afterID uint64, limit int) ([]*mechops.FunctionalAsset, error)
	// LoadLiveState returns one FA's members / children with observation times.
	LoadLiveState(ctx context.Context, faID uint64) (*FALiveState, error)
}

// FAStateHistoryRepo owns mechops_fa_state_history (append-only + retention).
type FAStateHistoryRepo interface {
	AppendFAStateHistory(ctx context.Context, h *mechops.FaStateHistory) error
	ListFAStateHistory(ctx context.Context, faID uint64, limit int) ([]*mechops.FaStateHistory, error)
	PruneFAStateHistory(ctx context.Context, before time.Time, limit int) (int64, error)

	// ListFAStateHistoryWindow 返回 from 时刻之前（含）最后一条迁移，加上
	// (from, to] 区间内的全部迁移（T-14 的 SA 用）。
	//
	// 为什么要带上窗口之前那一条：流水只有"状态变了"才写，窗口开头那一刻的
	// 状态不会自己出现在区间里。少这一条，整段开头会被算成 unknown —— SA 偏低，
	// 而且偏得没有规律（取决于窗口怎么切），这种错最难被发现。
	ListFAStateHistoryWindow(ctx context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error)
}
