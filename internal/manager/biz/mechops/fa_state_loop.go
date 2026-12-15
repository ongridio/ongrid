package mechops

import (
	"context"
	"encoding/json"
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
		Fa:   fa,
		Live: live,
		// FR-105「检修不背锅」：有计划工单覆盖全部必需件 → maintenance，
		// 从可用率的分母里剔出去。推断放在这里（循环层）而不是 DeriveFAState：
		// 纯函数只透传调用方的判定，见 fa_state.go 顶部的说明。
		Maintenance:    s.faUnderMaintenance(ctx, fa, live),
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

// ---------------------------------------------------------------------------
// FR-105「检修不背锅」：maintenance override 的推断（验收缺陷 D-03）
//
// PRD 原文：「有计划工单覆盖全部必需件 → maintenance，剔出分母」。
// 缺的从来不是状态算法（DeriveFAState 的第一条规则就是 maintenance override），
// 而是**没有人算这个布尔值**：`evaluateOneFA` 构造 FAStateEvalInput 时从来没
// 设过 Maintenance，于是生产上 mechops_functional_assets.state 永远不会是
// maintenance，SA 的 maintenance 剔除分支永不触发。
//
// 判定三件套（全部用既有列，**不加表/不加列**）：
//
//	① 检修类工单  props_json 里的 work_type（"maintenance" / "planned_maintenance"）
//	             或 maintenance:true。工单表没有 kind 列，而 props_json 是
//	             CreateOrder 已经接受的自由字段（withPropsDefaults 保留调用方
//	             给的键）—— 于是这条判定在**不改 schema** 的前提下有一个真实的
//	             写入口：建检修单的人填 {"work_type":"maintenance"}。
//	② 进行中      status ∈ {assigned, processing}。pending 不算：那时候只是
//	             "有人报了单"，检修还没开始，把功能体提前剔出分母等于提前
//	             宣布"这段时间不用算可用率"。resolved / closed / cancelled /
//	             escalated 都不算（escalated 是超时升级，不是计划窗口）。
//	③ 覆盖全部必需件  工单的覆盖集（primary_resource_id ∪ resource_ids_json）
//	             包含该功能体的**全部 required 成员**。只覆盖一半时功能体
//	             仍然在做服务（另一半还在跑），按"少了就不算服务"的语义置
//	             maintenance 会让一次单台设备的检修把整条车道洗白。
//
// 为什么按成员设备查工单、而不是按 fa_id 查：fa_id 是工单**建单时从 incident
// 继承**的（WorkOrder.FaID 的注释），手工写的计划检修单常常没有 fa_id，甚至
// 根本没有 incident（`CreateOrder` 强制 incident_id，但台账/换机路径建的单
// 不带 fa_id）。而"覆盖了哪些设备"是每一张工单都有的字段 —— 用它当键，
// 两条建单路径都能命中。
// ---------------------------------------------------------------------------

// 检修类工单的 props_json 标记。
const (
	// OrderWorkTypeKey 是 props_json 里的工单类型键。
	OrderWorkTypeKey = "work_type"
	// OrderWorkTypeMaintenance 是"计划检修"的取值。
	OrderWorkTypeMaintenance = "maintenance"
	// OrderWorkTypePlannedMaintenance 是计划检修的另一种写法（现场单据上常写）。
	OrderWorkTypePlannedMaintenance = "planned_maintenance"
)

// faUnderMaintenance reports whether a planned maintenance order covers every
// required member of the functional asset.
//
// 端口没装配（Orders 为 nil）时返回 false 并**不报错**：不推断 ≠ 故障。把
// nil 当成"没有检修"是安全的（退化为改动前的行为），当成"正在检修"则是拿
// 可用率撒谎。
func (s *Service) faUnderMaintenance(ctx context.Context, fa *mechops.FunctionalAsset, live *FALiveState) bool {
	if fa == nil || live == nil || s.dep.Orders == nil {
		return false
	}
	required := requiredMemberIDs(live)
	if len(required) == 0 {
		// 没有必需件（全是 optional/redundant）就没有"全部必需件被覆盖"这句话
		// 可言，不猜。
		return false
	}
	orders, _, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
		Page: Page{Page: 1, PageSize: 200},
		// 按"主设备落在必需件集合里"下推（store 谓词走 idx_order_res）。
		// 覆盖集不完整时会在下面的 orderCoversResources 里被剔掉。
		PrimaryResourceIDs: required,
	})
	if err != nil {
		s.log.Debug("mechops: maintenance order lookup failed", "fa", fa.FaCode, "err", err)
		return false
	}
	for _, o := range orders {
		if o == nil || !orderInMaintenanceWindow(o.Status) || !IsMaintenanceOrder(o) {
			continue
		}
		if orderCoversResources(o, required) {
			return true
		}
	}
	return false
}

// requiredMemberIDs lists the resource ids of the FA's required members.
//
// 只取 required：redundant 组是"按 n 算"，optional 是"坏了只降级"，两者都不
// 进"必需件"的定义（见 model/mechops/functional_asset.go 的三态注释）。
func requiredMemberIDs(live *FALiveState) []uint64 {
	if live == nil {
		return nil
	}
	out := make([]uint64, 0, len(live.Members))
	seen := map[uint64]bool{}
	for _, m := range live.Members {
		if m.ResourceID == 0 || m.Role != mechops.FaMemberRequired || seen[m.ResourceID] {
			continue
		}
		seen[m.ResourceID] = true
		out = append(out, m.ResourceID)
	}
	return out
}

// orderInMaintenanceWindow reports whether the order's status means "the work
// is underway". 见上面 ② 的说明。
func orderInMaintenanceWindow(status string) bool {
	switch status {
	case mechops.OrderAssigned, mechops.OrderProcessing:
		return true
	}
	return false
}

// IsMaintenanceOrder reports whether a work order is a planned-maintenance
// order, decided by the props_json marker (there is no kind column).
//
// 导出是因为运维脚本/H5 侧要能用同一份判据把"检修单"筛出来（两处各写一份
// 必然漂）。
func IsMaintenanceOrder(o *mechops.WorkOrder) bool {
	if o == nil {
		return false
	}
	props := parseJSONObject(o.PropsJSON)
	if v, ok := props[OrderWorkTypeKey].(string); ok {
		switch lowerTrim(v) {
		case OrderWorkTypeMaintenance, OrderWorkTypePlannedMaintenance:
			return true
		}
	}
	if b, ok := props["maintenance"].(bool); ok && b {
		return true
	}
	return false
}

// orderCoversResources reports whether the order's coverage set contains every
// required resource.
func orderCoversResources(o *mechops.WorkOrder, required []uint64) bool {
	if o == nil || len(required) == 0 {
		return false
	}
	covered := make(map[uint64]bool, len(required))
	if o.PrimaryResourceID != 0 {
		covered[o.PrimaryResourceID] = true
	}
	for _, id := range orderResourceIDs(o.ResourceIDsJSON) {
		covered[id] = true
	}
	for _, id := range required {
		if !covered[id] {
			return false
		}
	}
	return true
}

// orderResourceIDs decodes resource_ids_json into ids.
//
// 坏 JSON 一律当空集（不是 panic、也不是"全部覆盖"）：一张单的影响面字段被
// 手工改坏时，宁可判"没覆盖"（功能体照常算可用率），也不要判"全覆盖"
// （整条车道的可用率被抹掉一个月）。
func orderResourceIDs(raw string) []uint64 {
	if raw == "" {
		return nil
	}
	var ids []uint64
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil
	}
	return ids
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
