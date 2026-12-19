package mechops

import (
	"fmt"
	"sort"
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
// 两条容易做错的语义，写在这里：
//
//  1. **会话是 FA 级的，不是 Edge 级的**。给"3 号隧道"开深采，同一条边上的
//     其它功能体不该跟着变成 5 秒采一次（那会把 Edge 和链路压满，而且排障时
//     满屏高频数据反而看不清）。所以 Create 必须给至少一个 FaID，匹配时严格
//     按 FaIDs 命中。
//
//  2. **时钟是注入的**（now func() time.Time）。过期判定全靠它，测试里把时间
//     往前推就能验"过期后不再抬档"，不需要 sleep。
//
// 过期清理是惰性的（ActiveFor / Create / Renew 里顺手剔除该 Edge 的过期会话）：
// 一个只有几十条记录的表，不值得再养一条常驻 goroutine 和一个"必须记得写
// 退出条件"的地方。
// ---------------------------------------------------------------------------

// MaxT2SessionsPerEdge 是 PRD 的硬上限（≤5 会话/Edge）。
const MaxT2SessionsPerEdge = 5

// DefaultT2SessionTTL 是会话的默认存活时间。
//
// 30 分钟：排障现场一般是"看一眼波形、改一次参数"，30 分钟够用；深采是 5 秒
// 一次的高频采集，长时间开着会把 Edge 与链路压满，需要更久就显式续期。
const DefaultT2SessionTTL = 30 * time.Minute

// T2Session is one on-demand deep-dive session.
type T2Session struct {
	ID        string    `json:"id"`
	EdgeID    uint64    `json:"edge_id"`
	FaIDs     []uint64  `json:"fa_ids"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// T2SessionStore is the process-local registry (RWMutex-guarded: the API writes
// while the tier pass reads).
type T2SessionStore struct {
	mu       sync.RWMutex
	sessions map[uint64]map[string]*T2Session
	seq      uint64
	// now 注入而不是方法内调 time.Now()：过期是这套逻辑的核心输入，
	// 不能靠 sleep 去测。
	now func() time.Time
}

// NewT2SessionStore builds a store. nil now → time.Now.
func NewT2SessionStore(now func() time.Time) *T2SessionStore {
	if now == nil {
		now = time.Now
	}
	return &T2SessionStore{sessions: make(map[uint64]map[string]*T2Session), now: now}
}

// purgeLocked drops expired sessions of one edge. Caller holds the write lock.
func (s *T2SessionStore) purgeLocked(edgeID uint64, now time.Time) {
	set, ok := s.sessions[edgeID]
	if !ok {
		return
	}
	for id, sess := range set {
		if !sess.ExpiresAt.After(now) {
			delete(set, id)
		}
	}
	if len(set) == 0 {
		delete(s.sessions, edgeID)
	}
}

// Create opens one session, enforcing the per-edge ceiling.
func (s *T2SessionStore) Create(edgeID uint64, faIDs []uint64, ttl time.Duration) (*T2Session, error) {
	if edgeID == 0 {
		return nil, invalid("edge_id is required")
	}
	// 空 FaIDs 不允许：那等于"整条边深采"，与"会话是 FA 级的"相矛盾，
	// 而且运营很难发现自己给整条边开了 5 秒采集。
	if len(faIDs) == 0 {
		return nil, invalid("a deep-dive session must name at least one functional asset")
	}
	if ttl <= 0 {
		ttl = DefaultT2SessionTTL
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.purgeLocked(edgeID, now)

	existing := s.sessions[edgeID]
	if len(existing) >= MaxT2SessionsPerEdge {
		// 409 而不是 400：参数没错，是这个 Edge 现在满了；换参数重试也一样，
		// 必须先结束一个会话。
		return nil, fmt.Errorf("%w: edge %d already has %d active deep-dive sessions (limit %d); end one first",
			errs.ErrConflict, edgeID, len(existing), MaxT2SessionsPerEdge)
	}

	s.seq++
	sess := &T2Session{
		ID:        fmt.Sprintf("t2-%d-%d", edgeID, s.seq),
		EdgeID:    edgeID,
		FaIDs:     append([]uint64(nil), faIDs...),
		CreatedAt: now.UTC(),
		ExpiresAt: now.UTC().Add(ttl),
	}
	if existing == nil {
		existing = make(map[string]*T2Session, MaxT2SessionsPerEdge)
		s.sessions[edgeID] = existing
	}
	existing[sess.ID] = sess
	out := *sess
	return &out, nil
}

// Renew extends one session's expiry.
func (s *T2SessionStore) Renew(sessionID string, ttl time.Duration) (*T2Session, error) {
	if ttl <= 0 {
		ttl = DefaultT2SessionTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for edgeID, set := range s.sessions {
		sess, ok := set[sessionID]
		if !ok {
			continue
		}
		if !sess.ExpiresAt.After(now) {
			delete(set, sessionID)
			if len(set) == 0 {
				delete(s.sessions, edgeID)
			}
			return nil, fmt.Errorf("%w: deep-dive session %s has already expired", errs.ErrConflict, sessionID)
		}
		sess.ExpiresAt = now.UTC().Add(ttl)
		out := *sess
		return &out, nil
	}
	return nil, notFound("deep-dive session " + sessionID)
}

// ActiveFor lists the live sessions of one edge (expired ones purged).
func (s *T2SessionStore) ActiveFor(edgeID uint64) []*T2Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(edgeID, s.now())
	set := s.sessions[edgeID]
	out := make([]*T2Session, 0, len(set))
	for _, sess := range set {
		cp := *sess
		out = append(out, &cp)
	}
	// map 迭代无序 → 按 id 排序，让接口输出与断言可复现。
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Active returns every live session of every edge, ordered by (edge_id, id).
//
// 与 ActiveFor 的区别只有一处：它先按**全局**清理过期会话，而不是只清某一个
// Edge 的。GET /collect/deep 不带 edge_id 时走这里；如果只按某个 Edge 清理，
// 其它 Edge 上已过期但没人访问过的会话会一直挂在列表里（惰性清理的固有代价）。
func (s *T2SessionStore) Active() []*T2Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	edges := make([]uint64, 0, len(s.sessions))
	for edgeID := range s.sessions {
		edges = append(edges, edgeID)
	}
	sort.Slice(edges, func(i, j int) bool { return edges[i] < edges[j] })
	out := make([]*T2Session, 0, len(edges))
	for _, edgeID := range edges {
		s.purgeLocked(edgeID, now)
		for _, sess := range s.sessions[edgeID] {
			cp := *sess
			out = append(out, &cp)
		}
	}
	// purgeLocked 只保证每个 Edge 内按 map 迭代，这里再按 id 排一次，
	// 让接口输出与断言可复现（同 ActiveFor）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].EdgeID != out[j].EdgeID {
			return out[i].EdgeID < out[j].EdgeID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Find returns one session by id, or nil when it is unknown or already expired.
//
// Read-only lookup（不改 map）: 过期判定与 purgeLocked 用同一个比较，所以
// "Find 说还在" 与 "Active 列得出来" 永远不会互相矛盾。
func (s *T2SessionStore) Find(sessionID string) *T2Session {
	if sessionID == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now()
	for _, set := range s.sessions {
		sess, ok := set[sessionID]
		if !ok {
			continue
		}
		if !sess.ExpiresAt.After(now) {
			return nil
		}
		cp := *sess
		return &cp
	}
	return nil
}

// End closes one session. 幂等：已经结束或已被惰性清理掉也算成功 ——
// 结束一个不存在的会话不该让排障流程卡住。
func (s *T2SessionStore) End(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for edgeID, set := range s.sessions {
		if _, ok := set[sessionID]; !ok {
			continue
		}
		delete(set, sessionID)
		if len(set) == 0 {
			delete(s.sessions, edgeID)
		}
		return nil
	}
	return nil
}

// ActiveForFA reports whether an active session covers one functional asset.
//
// 严格 FA 级：会话只抬它列出的 FaIDs，同一条边上的其它功能体不受影响。
func (s *T2SessionStore) ActiveForFA(edgeID, faID uint64) bool {
	if edgeID == 0 || faID == 0 {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.now()
	for _, sess := range s.sessions[edgeID] {
		if !sess.ExpiresAt.After(now) {
			continue
		}
		for _, id := range sess.FaIDs {
			if id == faID {
				return true
			}
		}
	}
	return false
}
