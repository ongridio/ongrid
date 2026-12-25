package mechops

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 按需深采的开关（T-16 / PRD FR-201 的 B-3 裁决）
//
// 一次深采会话对 Edge 产生**恰好两次**下发：
//
//	起点  StartDeepDive → 重新分档（该 FA 的 target 落到 T2 5 秒）→ dispatch，generation +1
//	终点  StopDeepDive  → 重新分档（回到原档）→ dispatch，generation +1
//
// 为什么必须显式两次，而不是"交给下一次定时分档"：
//
//	定时分档的周期是分钟级，而深采 TTL 是 30 分钟。靠定时器兜底意味着深采
//	结束后 Edge 还会用 5 秒档多采最多一个周期 —— 排障完了链路还在被压满，
//	而运营什么都看不见。而且"恰好两次"是可断言的，定时器兜底不是。
//
// 为什么 Start 失败要回滚会话：内存里留着一个"活会话"而 Edge 没升档，是一致性
// 缺口；等 TTL 到期触发回退下发时，会把这个缺口放大成一次多余的下发。
// ---------------------------------------------------------------------------

// DeepDiveResult is the outcome of opening or closing one session.
type DeepDiveResult struct {
	Session  *T2Session      `json:"session,omitempty"`
	ClosedID string          `json:"closed_session_id,omitempty"`
	Dispatch *DispatchResult `json:"dispatch,omitempty"`
}

// StartDeepDive opens a session and immediately re-dispatches the edge (uplift).
func (s *Service) StartDeepDive(ctx context.Context, edgeID uint64, faIDs []uint64, ttl time.Duration) (*DeepDiveResult, error) {
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	sess, err := s.t2.Create(edgeID, faIDs, ttl)
	if err != nil {
		return nil, err
	}
	disp, err := s.ApplyEdgeTiers(ctx, edgeID, 0)
	if err != nil {
		// 下发失败要回滚会话：内存里留着一个"活的会话"而 Edge 没升档，是一致性
		// 缺口；等 TTL 到期触发回退下发时，会把这个缺口放大成一次多余的下发。
		// End 是幂等的、不会失败（见 T2SessionStore.End），所以直接丢弃返回值。
		_ = s.t2.End(sess.ID)
		return nil, err
	}
	return &DeepDiveResult{Session: sess, Dispatch: disp}, nil
}

// StopDeepDive closes a session and immediately re-dispatches the edge (restore).
//
// 幂等：结束一个不存在/已过期的会话不算错误 —— 排障时用户连点两次"结束"、
// 或者会话刚好在这时过期，都不该让流程卡住。下发仍然执行，因为"以当前会话
// 集合重新分档"是幂等的。
func (s *Service) StopDeepDive(ctx context.Context, edgeID uint64, sessionID string) (*DeepDiveResult, error) {
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	if err := s.t2.End(sessionID); err != nil {
		return nil, err
	}
	disp, err := s.ApplyEdgeTiers(ctx, edgeID, 0)
	if err != nil {
		return nil, err
	}
	return &DeepDiveResult{ClosedID: sessionID, Dispatch: disp}, nil
}

// SweepExpiredDeepDives re-dispatches every edge that lost an expired session.
//
// 会话过期是**惰性**的（T2SessionStore 只在被访问时清理），所以"到期"这件事
// 本身不会触发回退下发 —— 必须有这么一个主动扫描，否则深采 TTL 一到，Edge 会
// 一直按 5 秒采下去，直到下一个主动开关或重启。
//
// 接线：`RunDeepDiveSweepLoop`（本文件）+ `cmd/ongrid/workers.go` 的 mechops
// 有状态 worker 组。放在那一组是因为它会下发（写 target 档位 + generation），
// 多实例同时扫会让同一个 Edge 收到两次回退下发。
func (s *Service) SweepExpiredDeepDives(ctx context.Context) ([]uint64, error) {
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	edges := s.t2.SweepExpired()
	out := make([]uint64, 0, len(edges))
	var firstErr error
	for _, edgeID := range edges {
		if _, err := s.ApplyEdgeTiers(ctx, edgeID, 0); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out = append(out, edgeID)
	}
	return out, firstErr
}

// RunDeepDiveSweepLoop 周期回收过期深采会话（FR-207「到期自动停止」）。
//
// 周期取 30s：T2 的采集周期是 5s，会话粒度是分钟级（默认 TTL 30 分钟），
// 30s 的回收误差相对 TTL 是 1.7%，而每拍只是一次内存 map 扫描（没有会话时
// 一次空转）—— 比它更快的唯一收益是把"多采 30 秒"变成"多采 5 秒"，不值得
// 多一个 5s 定时器。
//
// 必须在这个循环里**不吞掉端口未装配**：t2 为空（New 之前 / 测试）时报
// not-wired 而不是空转 —— 空转会让"到期没回退"看起来像"本来就没会话"。
func (s *Service) RunDeepDiveSweepLoop(ctx context.Context, interval time.Duration) error {
	if s.t2 == nil {
		return fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	if interval <= 0 {
		interval = DefaultDeepDiveSweepTick
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// 退出条件：取消不是错误。
			return nil
		case <-ticker.C:
			edges, err := s.SweepExpiredDeepDives(ctx)
			if err != nil {
				s.log.Warn("mechops: deep-dive sweep failed", "err", err)
			}
			if len(edges) > 0 {
				s.log.Info("mechops: deep-dive sessions expired; tiers restored", "edges", edges)
			}
		}
	}
}

// DefaultDeepDiveSweepTick 是深采会话到期回收的默认周期。
const DefaultDeepDiveSweepTick = 30 * time.Second

// DeepDiveTarget is what a deep-dive request resolved to: one edge plus the
// functional assets the session uplifts.
type DeepDiveTarget struct {
	EdgeID uint64   `json:"edge_id"`
	FaIDs  []uint64 `json:"fa_ids"`
}

// ResolveDeepDiveTarget 把"调深采的人手上有哪个 id"解析成 (edge, fa_ids)。
//
// 为什么解析放在 biz 而不是 handler：三种入参（edge_id+fa_ids / fa_id /
// resource_id）都要落到同一对 (edge, FA)，而"resource_id → 它属于哪个功能体"
// 的算法（primaryFAOf：取关键度最高的那个）已经在 tier_uc.go 里 —— handler
// 再实现一遍就是两套口径，最终表现为"预览算 T2、实际下发不抬档"。
func (s *Service) ResolveDeepDiveTarget(ctx context.Context, sc Scope, edgeID uint64, faIDs []uint64, resourceID uint64) (*DeepDiveTarget, error) {
	if s.dep.FA == nil || s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: functional assets are not wired", errs.ErrNotWiredYet)
	}
	target := &DeepDiveTarget{EdgeID: edgeID}
	seen := map[uint64]bool{}
	for _, id := range faIDs {
		if id != 0 {
			seen[id] = true
		}
	}
	if len(seen) == 0 && resourceID != 0 {
		res, err := s.dep.Resources.GetResource(ctx, resourceID)
		if err != nil {
			return nil, err
		}
		if err := requireDomain(sc, res.Dom); err != nil {
			return nil, err
		}
		fa := s.primaryFAOf(ctx, res.ID)
		if fa == nil {
			// 会话是 FA 级的（见 t2_session.go 的注释 1）：给一台不属于任何
			// 功能体的设备开深采，等价于给它自己开 5 秒档 —— 那不在会话模型
			// 里，必须说清楚而不是悄悄放过。
			return nil, invalid("resource %d is not a member of any functional asset; a deep-dive session is FA-scoped", res.ID)
		}
		seen[fa.ID] = true
		if target.EdgeID == 0 && res.EdgeID != nil {
			target.EdgeID = *res.EdgeID
		}
	}
	if len(seen) == 0 {
		return nil, invalid("fa_id or resource_id is required: a deep-dive session must name at least one functional asset")
	}
	// 逐个 FA 过域校验：越权的那一个必须让整个请求 403，绝不"跳过它继续开"。
	ids := make([]uint64, 0, len(seen))
	for id := range seen {
		fa, err := s.dep.FA.GetFA(ctx, id)
		if err != nil {
			return nil, err
		}
		if fa == nil {
			return nil, notFound(fmt.Sprintf("functional asset %d", id))
		}
		if err := requireDomain(sc, fa.Dom); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	target.FaIDs = ids
	if target.EdgeID == 0 {
		target.EdgeID = s.edgeOfFA(ctx, target.FaIDs[0])
	}
	if target.EdgeID == 0 {
		return nil, invalid("edge_id could not be resolved: the functional asset has no collection target yet")
	}
	return target, nil
}

// StopDeepDiveByID closes one session chosen by id (POST /collect/deep/{id}/stop).
//
// 会话还在 → 走 StopDeepDive（结束 + 回退下发），边号从会话里取，调用方不必
// 再记一遍。会话已经不在了（连点两次"结束"，或者它刚好过期被 sweep 回收）:
// 这时候"结束"这件事本身已经成立，不做任何下发并如实返回 closed_id ——
// 把 404/400 抛给一个已经达成目的的人，只会让他去查一个不存在的故障。
func (s *Service) StopDeepDiveByID(ctx context.Context, sessionID string, edgeID uint64) (*DeepDiveResult, error) {
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	if sessionID == "" {
		return nil, invalid("session id is required")
	}
	sess := s.t2.Find(sessionID)
	if sess != nil {
		edgeID = sess.EdgeID
	}
	if edgeID == 0 {
		_ = s.t2.End(sessionID)
		return &DeepDiveResult{ClosedID: sessionID}, nil
	}
	return s.StopDeepDive(ctx, edgeID, sessionID)
}

// edgeOfFA 从功能体成员的设备行反查它挂在哪个 Edge 上。
//
// 取"第一个带 edge_id 的成员"而不是要求全部一致：换机/迁移期间同一个功能体
// 的成员可能短暂挂在两个 Edge 上，要求一致会让深采在最需要它的时刻（正在换机）
// 打不开。会话下发到该 Edge 之后，档位只抬这个 Edge 上的 target，语义仍然自洽。
func (s *Service) edgeOfFA(ctx context.Context, faID uint64) uint64 {
	if s.dep.FA == nil || s.dep.Resources == nil || faID == 0 {
		return 0
	}
	members, err := s.dep.FA.ListMembers(ctx, faID)
	if err != nil {
		return 0
	}
	for _, m := range members {
		res, err := s.dep.Resources.GetResource(ctx, m.ResourceID)
		if err != nil || res == nil || res.EdgeID == nil || *res.EdgeID == 0 {
			continue
		}
		return *res.EdgeID
	}
	return 0
}

// ListDeepDiveSessions 返回当前活跃的深采会话（GET /collect/deep）。
//
// edgeID 为 nil = 全量；给了就只列那一条边上的（与 GET /collect/health 同一
// 形状的过滤键，前端按 Edge 排障时不必自己过滤）。
func (s *Service) ListDeepDiveSessions(edgeID *uint64) ([]*T2Session, error) {
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: deep-dive sessions are not wired", errs.ErrNotWiredYet)
	}
	if edgeID != nil {
		return s.t2.ActiveFor(*edgeID), nil
	}
	return s.t2.Active(), nil
}

// SweepExpired drops every expired session and returns the affected edges
// (sorted: the caller re-dispatches them, and a stable order keeps logs and
// tests deterministic).
func (s *T2SessionStore) SweepExpired() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]uint64, 0, len(s.sessions))
	for edgeID, set := range s.sessions {
		before := len(set)
		s.purgeLocked(edgeID, now)
		// purgeLocked 在没有剩余会话时会删掉整个 edge 键，所以用"清理前有、
		// 清理后该 edge 的会话数变少"来判断 —— 直接看 s.sessions[edgeID]
		// 在清空后会读到 nil。
		if after := len(s.sessions[edgeID]); after < before {
			out = append(out, edgeID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
