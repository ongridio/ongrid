package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 功能体状态循环（T-13）
//
// 每分钟（可配）把所有功能体过一遍：取实时成员状态 → EvaluateFAState →
// 变了就写一行流水。
//
// 三条工程约束：
//   - **必须有退出条件**：ctx.Done() 立刻返回（AGENTS.md 的硬要求）。
//   - **单实例**：S1 只有一个 Manager，不加分布式锁；重启后 pending 从零开始，
//     代价只是重启后第一次变更多等一个周期。
//   - **一条出错不能拖垮整轮**：单台功能体读失败记 Debug 日志后继续，
//     整轮失败记 Warn 后等下一个 tick。
// ---------------------------------------------------------------------------

// FAStateLoopConfig is the loop's tuning. 零值由 withDefaults 填成生产默认。
type FAStateLoopConfig struct {
	// Interval 是一轮扫描的周期。PRD 没有给具体值；取 60s 与
	// StatusEvalSeconds 的默认量级一致（资源状态每分钟评估一次），流水的时间
	// 分辨率也就在分钟级 —— 抖动窗口是 2 分钟，比它更细没有意义。
	Interval time.Duration
	// UnknownTimeout 见 EvaluateFAState。
	UnknownTimeout time.Duration
	Debounce       FAStateDebounce
	// PageSize 是游标分页大小。
	PageSize int
	// PruneBatch / PruneEvery / Retention 控制流水清理。
	PruneBatch int
	PruneEvery time.Duration
	Retention  time.Duration
}

// withDefaults fills every zero field.
func (c FAStateLoopConfig) withDefaults() FAStateLoopConfig {
	if c.Interval <= 0 {
		c.Interval = 60 * time.Second
	}
	if c.UnknownTimeout <= 0 {
		c.UnknownTimeout = DefaultFAUnknownTimeout
	}
	c.Debounce = EffectiveDebounce(c.Debounce)
	if c.PageSize <= 0 {
		c.PageSize = 200
	}
	if c.PruneBatch <= 0 {
		c.PruneBatch = 5000
	}
	if c.PruneEvery <= 0 {
		c.PruneEvery = 6 * time.Hour
	}
	if c.Retention <= 0 {
		c.Retention = mechops.FaStateHistoryRetentionDays * 24 * time.Hour
	}
	return c
}

// FAStateLoopDefaults is the production tuning, for the process wiring.
func FAStateLoopDefaults() FAStateLoopConfig { return FAStateLoopConfig{}.withDefaults() }

// requireFAState fails fast when the loop's collaborators are not wired.
func (s *Service) requireFAState() error {
	if s.dep.FAState == nil {
		return fmt.Errorf("%w: functional asset state feed is not wired", errs.ErrNotWiredYet)
	}
	if s.dep.FAStateHistory == nil {
		return fmt.Errorf("%w: functional asset state history is not wired", errs.ErrNotWiredYet)
	}
	if s.dep.FA == nil {
		return fmt.Errorf("%w: functional assets are not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// RunFAStateLoop runs the state derivation until ctx is cancelled.
func (s *Service) RunFAStateLoop(ctx context.Context, cfg FAStateLoopConfig) error {
	cfg = cfg.withDefaults()
	if err := s.requireFAState(); err != nil {
		return err
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	pending := make(map[uint64]FAStatePending)
	lastPrune := time.Time{}
	for {
		select {
		case <-ctx.Done():
			// 退出条件：正常返回 nil，不把取消当错误。
			return nil
		case now := <-ticker.C:
			if err := s.RunFAStateTick(ctx, cfg, pending, now); err != nil {
				s.log.Warn("mechops: fa state tick failed", "err", err)
			}
			if lastPrune.IsZero() || now.Sub(lastPrune) >= cfg.PruneEvery {
				lastPrune = now
				s.pruneFAStateHistory(ctx, cfg, now)
			}
		}
	}
}

// RunFAStateTick is one pass over every functional asset.
//
// 单独导出（包内可见）是为了让测试用固定 now 驱动它，而不必等真时钟。
// pending 由调用方持有，本轮会就地更新。
func (s *Service) RunFAStateTick(ctx context.Context, cfg FAStateLoopConfig, pending map[uint64]FAStatePending, now time.Time) error {
	cfg = cfg.withDefaults()
	if err := s.requireFAState(); err != nil {
		return err
	}
	var afterID uint64
	visited := make(map[uint64]struct{}, len(pending))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := s.dep.FAState.ListFAsForState(ctx, afterID, cfg.PageSize)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, fa := range batch {
			afterID = fa.ID
			visited[fa.ID] = struct{}{}
			if err := s.evaluateOneFA(ctx, cfg, pending, fa, now); err != nil {
				// 单条失败不打断整轮：下一轮会重试，而且一台设备的数据问题不该
				// 让全场功能体停止更新。
				s.log.Debug("mechops: fa state eval failed", "fa", fa.FaCode, "err", err)
			}
		}
		if len(batch) < cfg.PageSize {
			break
		}
	}
	// 这一轮没见到的 FA（被删了）从 pending 里清掉，避免内存随删除增长。
	for id := range pending {
		if _, ok := visited[id]; !ok {
			delete(pending, id)
		}
	}
	return nil
}

// evaluateOneFA derives one FA's state and appends a history row when it changed.
func (s *Service) evaluateOneFA(ctx context.Context, cfg FAStateLoopConfig, pending map[uint64]FAStatePending, fa *mechops.FunctionalAsset, now time.Time) error {
	live, err := s.dep.FAState.LoadLiveState(ctx, fa.ID)
	if err != nil {
		return err
	}
	decision := EvaluateFAState(FAStateEvalInput{
		Fa:             fa,
		Live:           live,
		Prev:           pending[fa.ID],
		Now:            now,
		UnknownTimeout: cfg.UnknownTimeout,
		Debounce:       cfg.Debounce,
	})
	// 实体状态与流水一起落（同事务）。**每一拍都要写**，不只是有变化时：
	// computed_at 是"上次评估时刻"，子功能体的 unknown 超时就是靠它判断
	// "这条子件还在被算吗"。只在小变化时写，会让一个状态长期不变的子件看起来
	// 像"很久没评估过"，进而被判成 unknown → 父节点（隧道）恒 down。
	transition := FAStateTransition{
		State:       decision.State,
		StateReason: truncateReason(decision.Reason),
		ComputedAt:  now.UTC(),
	}
	if decision.Changed {
		transition.History = FAStateHistoryRow(fa, decision, now)
	}
	if err := s.dep.FA.ApplyFAStateTransition(ctx, fa.ID, transition); err != nil {
		return err
	}
	// 内存里的对象也同步一份，调用方（测试/日志）拿到的 fa 与实际一致。
	fa.State = decision.State
	fa.StateReason = transition.StateReason
	applied := transition.ComputedAt
	fa.ComputedAt = &applied
	// 必须**总是**记住已生效状态：Next.State 就是下一拍的"原状态"，抖判要拿它
	// 做比较。早先这里在"没有候选"时把条目删掉，结果下一拍 Prev.State 为空、
	// 被当成首次评估，于是每拍都写一行流水（10 次同状态 10 行）。
	// 删条目的职责只属于"这一轮没见到它"（见 RunFAStateTick 的 visited 清理）。
	pending[fa.ID] = decision.Next
	return nil
}

// pruneFAStateHistory deletes expired rows in batches.
func (s *Service) pruneFAStateHistory(ctx context.Context, cfg FAStateLoopConfig, now time.Time) {
	cutoff := now.UTC().Add(-cfg.Retention)
	var total int64
	for i := 0; i < 1000; i++ { // 上限防一次清理跑太久
		n, err := s.dep.FAStateHistory.PruneFAStateHistory(ctx, cutoff, cfg.PruneBatch)
		if err != nil {
			s.log.Warn("mechops: prune fa state history failed", "err", err)
			return
		}
		total += n
		if n < int64(cfg.PruneBatch) {
			break
		}
		if err := ctx.Err(); err != nil {
			return
		}
	}
	if total > 0 {
		s.log.Info("mechops: fa state history pruned", "rows", total, "cutoff", cutoff)
	}
}
