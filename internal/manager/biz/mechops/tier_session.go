package mechops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// T2 深采会话（PRD FR-201「按需深采，会话制，≤5 会话/Edge」/ T-15）
//
// 为什么放内存不落表：
//   - 会话是短期的（排障用，分钟到小时级），落表要额外养一个清理任务；
//   - S1 只有一个 Manager，没有跨实例共享的需求；
//   - 重启丢会话可接受 —— 排障会话本来就要重开。
//
// 过期清理是**惰性**的：每次创建/查询/续期时顺手清掉该 Edge 的过期会话。
// 不为它单开一个 goroutine：一个只有几十条记录的表，多养一条常驻循环不划算，
// 而且少一条 goroutine 就少一个"必须记得写退出条件"的地方。
// ---------------------------------------------------------------------------

// MaxT2SessionsPerEdge 是 PRD 的硬上限（≤5 会话/Edge）。
const MaxT2SessionsPerEdge = 5

// DefaultT2SessionTTL 是会话的默认存活时间。
//
// 30 分钟：排障现场一般是"看一眼波形、改一次参数"，30 分钟够用；深采是 5 秒
// 一次的高频采集，长时间开着会把 Edge 与链路压满，所以默认给得比较短，需要
// 更久就显式续期。
const DefaultT2SessionTTL = 30 * time.Minute

// T2Session is one on-demand deep-dive session.
type T2Session struct {
	ID     string `json:"id"`
	EdgeID uint64 `json:"edge_id"`
	// FaIDs 是这次深采覆盖的功能体；空表示"这条 Edge 上所有设备"。
	FaIDs     []uint64  `json:"fa_ids,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// t2SessionStore is the process-local registry. Guarded by a RWMutex because
// the state loop / preview / apply can read it concurrently with the API.
type t2SessionStore struct {
	mu     sync.RWMutex
	byEdge map[uint64]map[string]*T2Session
	seq    uint64
}

func newT2SessionStore() *t2SessionStore {
	return &t2SessionStore{byEdge: make(map[uint64]map[string]*T2Session)}
}

// purgeLocked drops expired sessions of one edge. Caller holds the write lock.
func (s *t2SessionStore) purgeLocked(edgeID uint64, now time.Time) {
	sessions, ok := s.byEdge[edgeID]
	if !ok {
		return
	}
	for id, sess := range sessions {
		if !sess.ExpiresAt.After(now) {
			delete(sessions, id)
		}
	}
	if len(sessions) == 0 {
		delete(s.byEdge, edgeID)
	}
}

// Start creates one session, enforcing the per-edge ceiling.
func (s *Service) StartT2Session(ctx context.Context, edgeID uint64, faIDs []uint64, ttl time.Duration, now time.Time) (*T2Session, error) {
	if edgeID == 0 {
		return nil, invalid("edge_id is required")
	}
	if ttl <= 0 {
		ttl = DefaultT2SessionTTL
	}
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: t2 session store is not initialised", errs.ErrNotWiredYet)
	}

	s.t2.mu.Lock()
	defer s.t2.mu.Unlock()
	s.t2.purgeLocked(edgeID, now)

	existing := s.t2.byEdge[edgeID]
	if len(existing) >= MaxT2SessionsPerEdge {
		// 409 而不是 400：不是参数错了，是"这个 Edge 现在就是这样"，
		// 换一批参数重试也一样，必须先结束一个会话。
		return nil, conflict("edge %d already has %d active deep-dive sessions (limit %d); end one first",
			edgeID, len(existing), MaxT2SessionsPerEdge)
	}

	s.t2.seq++
	sess := &T2Session{
		ID:        fmt.Sprintf("t2-%d-%d", edgeID, s.t2.seq),
		EdgeID:    edgeID,
		FaIDs:     append([]uint64(nil), faIDs...),
		CreatedAt: now.UTC(),
		ExpiresAt: now.UTC().Add(ttl),
	}
	if existing == nil {
		existing = make(map[string]*T2Session, MaxT2SessionsPerEdge)
		s.t2.byEdge[edgeID] = existing
	}
	existing[sess.ID] = sess
	out := *sess
	return &out, nil
}

// Renew extends one session's expiry.
func (s *Service) RenewT2Session(ctx context.Context, sessionID string, ttl time.Duration, now time.Time) (*T2Session, error) {
	if ttl <= 0 {
		ttl = DefaultT2SessionTTL
	}
	if s.t2 == nil {
		return nil, fmt.Errorf("%w: t2 session store is not initialised", errs.ErrNotWiredYet)
	}
	s.t2.mu.Lock()
	defer s.t2.mu.Unlock()
	for edgeID, sessions := range s.t2.byEdge {
		sess, ok := sessions[sessionID]
		if !ok {
			continue
		}
		if !sess.ExpiresAt.After(now) {
			delete(sessions, sessionID)
			if len(sessions) == 0 {
				delete(s.t2.byEdge, edgeID)
			}
			return nil, conflict("deep-dive session %s has already expired", sessionID)
		}
		sess.ExpiresAt = now.UTC().Add(ttl)
		out := *sess
		return &out, nil
	}
	return nil, notFound("deep-dive session " + sessionID)
}

// End closes one session. 幂等：已经结束（或过期被惰性清掉）也算成功 ——
// 结束一个不存在的会话不该让排障流程卡住。
func (s *Service) EndT2Session(ctx context.Context, sessionID string) error {
	if s.t2 == nil {
		return fmt.Errorf("%w: t2 session store is not initialised", errs.ErrNotWiredYet)
	}
	s.t2.mu.Lock()
	defer s.t2.mu.Unlock()
	for edgeID, sessions := range s.t2.byEdge {
		if _, ok := sessions[sessionID]; !ok {
			continue
		}
		delete(sessions, sessionID)
		if len(sessions) == 0 {
			delete(s.t2.byEdge, edgeID)
		}
		return nil
	}
	return nil
}

// ActiveT2Sessions lists the live sessions of one edge (expired ones purged).
func (s *Service) ActiveT2Sessions(ctx context.Context, edgeID uint64, now time.Time) []*T2Session {
	if s.t2 == nil {
		return nil
	}
	s.t2.mu.Lock()
	defer s.t2.mu.Unlock()
	s.t2.purgeLocked(edgeID, now)
	sessions := s.t2.byEdge[edgeID]
	out := make([]*T2Session, 0, len(sessions))
	for _, sess := range sessions {
		cp := *sess
		out = append(out, &cp)
	}
	// map 迭代无序 → 按创建时间排序，让接口输出可复现。
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// t2ActiveForFA reports whether an active session covers one functional asset.
//
// 会话的 FaIDs 为空 = 覆盖整条 Edge（排障时最常见："这台边上的都给我深采"）。
func (s *Service) t2ActiveForFA(edgeID, faID uint64, now time.Time) bool {
	if s.t2 == nil || edgeID == 0 {
		return false
	}
	s.t2.mu.RLock()
	defer s.t2.mu.RUnlock()
	for _, sess := range s.t2.byEdge[edgeID] {
		if !sess.ExpiresAt.After(now) {
			continue
		}
		if len(sess.FaIDs) == 0 {
			return true
		}
		for _, id := range sess.FaIDs {
			if id == faID {
				return true
			}
		}
	}
	return false
}

// SessionIDOf normalises an operator-supplied session id.
func SessionIDOf(raw string) string { return strings.TrimSpace(raw) }
