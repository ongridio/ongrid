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
// ⚠️ 目前**没有接到任何定时循环**（manager 的 worker 注册在 cmd/ongrid，
// 本切片不动那条装配）。也就是说：显式 Start/Stop 的两条下发是通的，而
// 「到期自动回到原档」要等接线之后才生效。这是 T-16 的遗留项，不是已实现项。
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
