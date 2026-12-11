package mechops

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// T-13 的四条验收：不写重复流水 / 变化写一行 / unknown 超时 / 抖动抑制
// + D-06 的两条（组规则生效、模板变更不影响实例）
// ---------------------------------------------------------------------------

// --- fakes -----------------------------------------------------------------

type fakeFeed struct {
	fas  []*mechops.FunctionalAsset
	live map[uint64]*FALiveState
	// failOn 让某条功能体读失败，验证"一条出错不拖垮整轮"。
	failOn map[uint64]error
}

func (f *fakeFeed) ListFAsForState(_ context.Context, afterID uint64, limit int) ([]*mechops.FunctionalAsset, error) {
	out := make([]*mechops.FunctionalAsset, 0, limit)
	for _, fa := range f.fas {
		if fa.ID <= afterID {
			continue
		}
		out = append(out, fa)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (f *fakeFeed) LoadLiveState(_ context.Context, faID uint64) (*FALiveState, error) {
	if err, ok := f.failOn[faID]; ok {
		return nil, err
	}
	if live, ok := f.live[faID]; ok {
		return live, nil
	}
	return &FALiveState{}, nil
}

type fakeHistory struct {
	rows     []*mechops.FaStateHistory
	appended int
}

func (h *fakeHistory) AppendFAStateHistory(_ context.Context, row *mechops.FaStateHistory) error {
	h.rows = append(h.rows, row)
	h.appended++
	return nil
}

func (h *fakeHistory) ListFAStateHistory(_ context.Context, _ uint64, _ int) ([]*mechops.FaStateHistory, error) {
	return h.rows, nil
}

func (h *fakeHistory) PruneFAStateHistory(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

// ListFAStateHistoryWindow 是 T-14 加的读法：窗口前最后一条 + 窗口内全部。
// 这里按真实实现的语义筛，避免"测试替身比实现宽松"掩盖拼接错误。
func (h *fakeHistory) ListFAStateHistoryWindow(_ context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error) {
	out := make([]*mechops.FaStateHistory, 0, len(h.rows))
	var prev *mechops.FaStateHistory
	for _, r := range h.rows {
		if r.FunctionalAssetID != faID {
			continue
		}
		if !r.OccurredAt.After(from) {
			if prev == nil || r.OccurredAt.After(prev.OccurredAt) {
				prev = r
			}
			continue
		}
		if !r.OccurredAt.After(to) {
			out = append(out, r)
		}
	}
	if prev != nil {
		out = append([]*mechops.FaStateHistory{prev}, out...)
	}
	return out, nil
}

// fakeFA implements just the FA repo method the loop needs (UpdateFA).
type fakeFA struct {
	FaRepo
	updates int
	// applied 记录每次 ApplyFAStateTransition 的入参，让"回写到底写了什么"在
	// 单元测试里可观测（这正是之前漏掉 P1 的原因：只数次数看不出写了哪些列）。
	applied []FAStateTransition
	// hist 是同一个 Service 的流水 fake：回写与流水现在是一件事，
	// 测试里也让它们落在同一个 fake 上，才能断言"两者一致"。
	hist *fakeHistory
	// failApply 模拟事务失败。
	failApply bool
}

func (f *fakeFA) UpdateFA(context.Context, *mechops.FunctionalAsset) error {
	f.updates++
	return nil
}

func (f *fakeFA) ApplyFAStateTransition(_ context.Context, _ uint64, t FAStateTransition) error {
	if f.failApply {
		return errors.New("apply transition failed")
	}
	f.applied = append(f.applied, t)
	if t.History != nil && f.hist != nil {
		f.hist.rows = append(f.hist.rows, t.History)
		f.hist.appended++
	}
	return nil
}

func newStateService(feed *fakeFeed, hist *fakeHistory, fa *fakeFA) *Service {
	fa.hist = hist
	return New(Options{
		FA:             fa,
		FAState:        feed,
		FAStateHistory: hist,
		Log:            slog.New(slog.NewTextHandler(discardWriter{}, &slog.HandlerOptions{Level: slog.LevelError})),
	})
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func faOf(id uint64, pattern string, minRequired int, rulesJSON string) *mechops.FunctionalAsset {
	return &mechops.FunctionalAsset{
		ID: id, FaCode: "FA-" + string(rune('A'+id)), Pattern: pattern, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		MinRequired: minRequired, CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone,
		State: mechops.FaStateUnknown, Enabled: true, RedundancyRulesJSON: rulesJSON,
	}
}

func member(id uint64, role, state string, observed time.Time) FAMemberSnapshot {
	return FAMemberSnapshot{ResourceID: id, Role: role, State: state, Weight: 1, ObservedAt: observed}
}

var cfgFast = FAStateLoopConfig{
	Interval:       time.Minute,
	UnknownTimeout: time.Minute,
	Debounce:       FAStateDebounce{Samples: 3, Window: 2 * time.Minute},
	PageSize:       50,
	PruneBatch:     100,
	PruneEvery:     time.Hour,
	Retention:      24 * time.Hour,
}

// ---------------------------------------------------------------------------
// 验收 1：状态不变时不写流水
// ---------------------------------------------------------------------------

func TestRunFAStateTickWritesNothingWhenStateIsStable(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(1, mechops.FaPatternSegment, 1, "{}")
	feed := &fakeFeed{
		fas: []*mechops.FunctionalAsset{fa},
		live: map[uint64]*FALiveState{1: {Members: []FAMemberSnapshot{
			member(11, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}},
	}
	hist := &fakeHistory{}
	svc := newStateService(feed, hist, &fakeFA{})
	pending := map[uint64]FAStatePending{}

	// 第一次：没有原状态 → 立刻生效，写 1 行（不能等 3 个周期才有状态）。
	if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, now); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if hist.appended != 1 {
		t.Fatalf("首次评估写了 %d 行, want 1", hist.appended)
	}

	// 再连续 9 个周期（状态一直是 normal）→ 一行都不该再写。
	for i := 1; i <= 9; i++ {
		at := now.Add(time.Duration(i) * time.Minute)
		feed.live[1] = &FALiveState{Members: []FAMemberSnapshot{
			member(11, mechops.FaMemberRequired, mechops.StatusOnline, at),
		}}
		if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, at); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
	if hist.appended != 1 {
		t.Fatalf("10 次同状态写了 %d 行, want 1（状态没变就不写流水）", hist.appended)
	}
	if hist.rows[0].ToState != mechops.FaStateNormal {
		t.Fatalf("首行 to_state = %q, want normal", hist.rows[0].ToState)
	}
}

// ---------------------------------------------------------------------------
// 验收 2：状态变化时写一行，from / to / reason 都对
// ---------------------------------------------------------------------------

func TestRunFAStateTickWritesOneRowOnChange(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(2, mechops.FaPatternSegment, 2, "{}")
	// 3 台冗余风机，2 台在线 1 台故障 → degraded（仍在 min_required=2 之上）。
	live := func(at time.Time, third string) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			member(21, mechops.FaMemberRedundant, mechops.StatusOnline, at),
			member(22, mechops.FaMemberRedundant, mechops.StatusOnline, at),
			member(23, mechops.FaMemberRedundant, third, at),
		}}
	}
	feed := &fakeFeed{
		fas:  []*mechops.FunctionalAsset{fa},
		live: map[uint64]*FALiveState{2: live(now, mechops.StatusOnline)},
	}
	hist := &fakeHistory{}
	svc := newStateService(feed, hist, &fakeFA{})
	pending := map[uint64]FAStatePending{}

	// 第 1 拍：normal。
	if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, now); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	// 第 2~4 拍：第三台故障 → degraded，需要连续 3 个样本才确认。
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i) * 20 * time.Second)
		feed.live[2] = live(at, mechops.StatusOffline)
		if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, at); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
		if i < 3 && hist.appended != 1 {
			t.Fatalf("第 %d 个降级样本就写了流水（抖动抑制失效）", i)
		}
	}
	if hist.appended != 2 {
		t.Fatalf("变化后共写了 %d 行, want 2", hist.appended)
	}
	row := hist.rows[1]
	if row.FromState != mechops.FaStateNormal || row.ToState != mechops.FaStateDegraded {
		t.Fatalf("流水 = %s → %s, want normal → degraded", row.FromState, row.ToState)
	}
	if row.Reason != FaReasonRedundancyImpaired {
		t.Fatalf("reason = %q, want %q", row.Reason, FaReasonRedundancyImpaired)
	}
	if row.FunctionalAssetID != fa.ID || row.OccurredAt.IsZero() {
		t.Fatalf("流水缺少标识或时间：%+v", row)
	}
}

// ---------------------------------------------------------------------------
// 验收 3：unknown 超时
// ---------------------------------------------------------------------------

func TestEvaluateFAStateUnknownTimeout(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(3, mechops.FaPatternChannel, 1, "{}")

	t.Run("fresh_sample_keeps_normal", func(t *testing.T) {
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				member(31, mechops.FaMemberRequired, mechops.StatusOnline, now.Add(-5*time.Minute)),
			}},
			Now: now, UnknownTimeout: 10 * time.Minute,
		})
		if d.State != mechops.FaStateNormal {
			t.Fatalf("5 分钟前的样本判成 %q, want normal", d.State)
		}
		if len(d.UnknownMembers) != 0 {
			t.Fatalf("未超时的成员被标成 unknown：%v", d.UnknownMembers)
		}
	})

	t.Run("stale_sample_becomes_unavailable", func(t *testing.T) {
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				// status_current 里还挂着 online，但已经 11 分钟没更新了。
				member(31, mechops.FaMemberRequired, mechops.StatusOnline, now.Add(-11*time.Minute)),
			}},
			Now: now, UnknownTimeout: 10 * time.Minute,
		})
		// T-12 的判定里 unknown 按不可用计：一条 required 通道断链 → down。
		if d.State != mechops.FaStateDown {
			t.Fatalf("超时成员判成 %q, want down（unknown 按不可用计）", d.State)
		}
		if d.Reason != FaReasonRequiredUnavailable {
			t.Fatalf("reason = %q, want %q", d.Reason, FaReasonRequiredUnavailable)
		}
		if len(d.UnknownMembers) != 1 || d.UnknownMembers[0] != 31 {
			t.Fatalf("UnknownMembers = %v, want [31]（要能指出是哪台不报数了）", d.UnknownMembers)
		}
	})

	t.Run("never_observed_counts_as_unknown", func(t *testing.T) {
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				{ResourceID: 31, Role: mechops.FaMemberRequired, State: mechops.StatusOnline},
			}},
			Now: now, UnknownTimeout: 10 * time.Minute,
		})
		if d.State != mechops.FaStateDown {
			t.Fatalf("从未采集过的成员判成 %q, want down", d.State)
		}
	})
}

// ---------------------------------------------------------------------------
// 验收 4：抖动抑制
// ---------------------------------------------------------------------------

func TestEvaluateFAStateFlappingIsSuppressed(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(4, mechops.FaPatternSegment, 1, "{}")
	debounce := FAStateDebounce{Samples: 3, Window: 2 * time.Minute}

	prev := FAStatePending{State: mechops.FaStateNormal}
	// A→B→A→B，每 30 秒一次：每次换候选都把计数清零，永远到不了 3 个样本；
	// 而窗口 2 分钟也撑不到（候选只活 30 秒）。
	seq := []string{mechops.StatusOffline, mechops.StatusOnline, mechops.StatusOffline, mechops.StatusOnline}
	for i, state := range seq {
		at := now.Add(time.Duration(i+1) * 30 * time.Second)
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				member(41, mechops.FaMemberRequired, state, at),
			}},
			Prev: prev, Now: at, UnknownTimeout: 10 * time.Minute, Debounce: debounce,
		})
		if d.Changed {
			t.Fatalf("第 %d 拍（%s）就确认了状态变更，抖动抑制失效", i+1, state)
		}
		if d.State != mechops.FaStateNormal {
			t.Fatalf("第 %d 拍状态 = %q, want 保持 normal", i+1, d.State)
		}
		prev = d.Next
	}

	// 反向对照：连续 3 个同样的样本必须能确认 —— 否则上面"不写"可能只是永远不写。
	prev = FAStatePending{State: mechops.FaStateNormal}
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i) * 20 * time.Second)
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				member(41, mechops.FaMemberRequired, mechops.StatusOffline, at),
			}},
			Prev: prev, Now: at, UnknownTimeout: 10 * time.Minute, Debounce: debounce,
		})
		if i < 3 && d.Changed {
			t.Fatalf("第 %d 个样本就确认了，want 等到第 3 个", i)
		}
		if i == 3 {
			if !d.Changed || d.State != mechops.FaStateDown {
				t.Fatalf("第 3 个样本后 state=%q changed=%v, want down/true", d.State, d.Changed)
			}
		}
		prev = d.Next
	}
}

func TestEvaluateFAStateDebounceByDuration(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(5, mechops.FaPatternSegment, 1, "{}")
	// 只有 2 个样本，但第一个样本已经是 2 分多钟前 —— 时间条件先满足。
	d := EvaluateFAState(FAStateEvalInput{
		Fa: fa,
		Live: &FALiveState{Members: []FAMemberSnapshot{
			member(51, mechops.FaMemberRequired, mechops.StatusOffline, now),
		}},
		Prev: FAStatePending{
			State: mechops.FaStateNormal, PendingState: mechops.FaStateDown,
			PendingSince: now.Add(-2*time.Minute - 5*time.Second), PendingSamples: 1,
		},
		Now: now, UnknownTimeout: 10 * time.Minute,
		Debounce: FAStateDebounce{Samples: 3, Window: 2 * time.Minute},
	})
	if !d.Changed || d.State != mechops.FaStateDown {
		t.Fatalf("持续 2 分钟后 state=%q changed=%v, want down/true", d.State, d.Changed)
	}
}

// ---------------------------------------------------------------------------
// D-06：组规则从实例列生效（而不是从模板）
// ---------------------------------------------------------------------------

func TestEvaluateFAStateUsesInstanceGroupRules(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	// 双 RSU：2 台冗余，组规则 rsu>=1。坏 1 台 → 组仍达标 → degraded（不是 down）。
	fa := faOf(6, mechops.FaPatternChannel, 3, `{"rsu":1}`)
	live := func(second string) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			{ResourceID: 61, Role: mechops.FaMemberRequired, State: mechops.StatusOnline, Weight: 1, ObservedAt: now},
			{ResourceID: 62, Role: mechops.FaMemberRedundant, RedundancyGroup: "rsu", State: mechops.StatusOnline, Weight: 1, ObservedAt: now},
			{ResourceID: 63, Role: mechops.FaMemberRedundant, RedundancyGroup: "rsu", State: second, Weight: 1, ObservedAt: now},
		}}
	}

	d := EvaluateFAState(FAStateEvalInput{Fa: fa, Live: live(mechops.StatusOnline), Now: now})
	if d.State != mechops.FaStateNormal {
		t.Fatalf("双 RSU 全好 → %q, want normal", d.State)
	}

	d = EvaluateFAState(FAStateEvalInput{Fa: fa, Live: live(mechops.StatusOffline), Now: now})
	if d.State != mechops.FaStateDegraded {
		t.Fatalf("双 RSU 坏 1 → %q, want degraded（rsu>=1 仍满足）", d.State)
	}

	// 没有组规则列（老实例）时，n=1 兜底给出同样结论 —— 但两台的场景下
	// 真正拉开差距的是"两台都坏"：
	faNoRules := faOf(7, mechops.FaPatternChannel, 3, "{}")
	both := &FALiveState{Members: []FAMemberSnapshot{
		{ResourceID: 61, Role: mechops.FaMemberRequired, State: mechops.StatusOnline, Weight: 1, ObservedAt: now},
		{ResourceID: 62, Role: mechops.FaMemberRedundant, RedundancyGroup: "rsu", State: mechops.StatusOffline, Weight: 1, ObservedAt: now},
		{ResourceID: 63, Role: mechops.FaMemberRedundant, RedundancyGroup: "rsu", State: mechops.StatusOffline, Weight: 1, ObservedAt: now},
	}}
	d = EvaluateFAState(FAStateEvalInput{Fa: faNoRules, Live: both, Now: now})
	if d.State != mechops.FaStateDown {
		t.Fatalf("双 RSU 全坏 → %q, want down", d.State)
	}
}

func TestEvaluateFAStateUsesFanGroupRule(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	// 风机组 fan>=2（3 台北至少 2 台）。
	fa := faOf(8, mechops.FaPatternSegment, 2, `{"fan":2}`)
	fans := func(states ...string) *FALiveState {
		out := make([]FAMemberSnapshot, 0, len(states))
		for i, s := range states {
			out = append(out, FAMemberSnapshot{
				ResourceID: uint64(80 + i), Role: mechops.FaMemberRedundant, RedundancyGroup: "fan",
				State: s, Weight: 1, ObservedAt: now,
			})
		}
		return &FALiveState{Members: out}
	}

	// 2/3 在线 → degraded
	d := EvaluateFAState(FAStateEvalInput{
		Fa: fa, Live: fans(mechops.StatusOnline, mechops.StatusOnline, mechops.StatusOffline), Now: now,
	})
	if d.State != mechops.FaStateDegraded {
		t.Fatalf("2/3 在线 → %q, want degraded", d.State)
	}
	// 1/3 在线 → down
	d = EvaluateFAState(FAStateEvalInput{
		Fa: fa, Live: fans(mechops.StatusOnline, mechops.StatusOffline, mechops.StatusOffline), Now: now,
	})
	if d.State != mechops.FaStateDown {
		t.Fatalf("1/3 在线 → %q, want down", d.State)
	}
	if d.Reason != FaReasonRedundancyBelowMin {
		t.Fatalf("1/3 在线 reason = %q, want %q", d.Reason, FaReasonRedundancyBelowMin)
	}
}

// group rule snapshot round-trip belongs here (both functions live in biz).
func TestParseFAStateGroupsAndSnapshot(t *testing.T) {
	if got := SnapshotRedundancyRules(nil); got != "{}" {
		t.Fatalf("空规则序列化 = %q, want {}", got)
	}
	rules := ParseFAStateGroups(SnapshotRedundancyRules(map[string]int{"rsu": 1}))
	if len(rules) != 1 || rules[0].Name != "rsu" || rules[0].MinAvailable != 1 {
		t.Fatalf("round trip = %+v, want rsu>=1", rules)
	}
	if got := ParseFAStateGroups("{oops"); got != nil {
		t.Fatalf("非法 JSON 解析出 %+v, want nil", got)
	}
	// 0 / 负数 / 空组名都是垃圾，忽略而不是当成"必须 >=0 台"。
	if got := ParseFAStateGroups(`{"a":0,"b":-1,"":2,"ok":1}`); len(got) != 1 || got[0].Name != "ok" {
		t.Fatalf("垃圾规则 = %+v, want 只剩 ok", got)
	}
}

// ---------------------------------------------------------------------------
// 循环的退出与容错
// ---------------------------------------------------------------------------

func TestRunFAStateLoopStopsOnContextCancel(t *testing.T) {
	feed := &fakeFeed{}
	svc := newStateService(feed, &fakeHistory{}, &fakeFA{})
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- svc.RunFAStateLoop(ctx, FAStateLoopConfig{Interval: 5 * time.Millisecond}) }()

	time.Sleep(20 * time.Millisecond) // 让它跑几拍
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunFAStateLoop 返回 %v, want nil（取消不是错误）", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 2 秒内没退出 —— goroutine 没有退出条件")
	}
}

func TestRunFAStateLoopNotWired(t *testing.T) {
	svc := New(Options{})
	err := svc.RunFAStateLoop(context.Background(), FAStateLoopConfig{})
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("未装配时返回 %v, want errs.ErrNotWiredYet", err)
	}
}

func TestRunFAStateTickIsolatesOneFailingFA(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	bad := faOf(1, mechops.FaPatternSegment, 1, "{}")
	good := faOf(2, mechops.FaPatternSegment, 1, "{}")
	feed := &fakeFeed{
		fas:    []*mechops.FunctionalAsset{bad, good},
		failOn: map[uint64]error{1: errors.New("db down for this row")},
		live: map[uint64]*FALiveState{2: {Members: []FAMemberSnapshot{
			member(21, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}},
	}
	hist := &fakeHistory{}
	svc := newStateService(feed, hist, &fakeFA{})

	if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("单条读失败不该让整轮失败：%v", err)
	}
	if hist.appended != 1 {
		t.Fatalf("好的那条没被评估：写了 %d 行, want 1", hist.appended)
	}
}

// ---------------------------------------------------------------------------
// D-06 验收 4：实例快照了模板的组规则，模板事后变化不会改写已确认实例
// ---------------------------------------------------------------------------

func TestInstantiateSnapshotsRedundancyRules(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	// ETC 门架：双 RSU 是一个冗余组（rsu，2 台），附录 B 写的是「3/3（双 RSU 可 1/2）」。
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "etc_gantry", &InstantiateFaInput{
		FaCode: "FA-GANTRY-01", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	fa := out.FunctionalAsset
	if fa.RedundancyRulesJSON != `{"rsu":1}` {
		t.Fatalf("redundancy_rules_json = %q, want {\"rsu\":1}（快照自模板 MinRule）",
			fa.RedundancyRulesJSON)
	}

	// 「已确认实例」的语义：把这行重新读出来，规则仍然在；此时即使模板目录
	// 里的 MinRule 变了（模板是代码资产，发版就会变），实例也不会跟着变 ——
	// 因为推导只读实例这一列。
	stored, err := h.fa.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa: %v", err)
	}
	if stored.RedundancyRulesJSON != `{"rsu":1}` {
		t.Fatalf("落库后 = %q, want {\"rsu\":1}", stored.RedundancyRulesJSON)
	}

	// 真正会踩到的是"后续更新把快照冲掉"：UpdateFA 改一次建模参数，
	// 组规则列必须原样保留（它不属于可编辑字段）。
	if _, err := h.svc.UpdateFA(ctx, superScope(), fa.ID, &mechops.FunctionalAsset{MinRequired: 2}); err != nil {
		t.Fatalf("update fa: %v", err)
	}
	again, err := h.fa.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa again: %v", err)
	}
	if again.RedundancyRulesJSON != `{"rsu":1}` {
		t.Fatalf("更新建模参数后组规则变成 %q, want {\"rsu\":1}", again.RedundancyRulesJSON)
	}
	if again.MinRequired != 2 {
		t.Fatalf("min_required = %d, want 2（更新本身要生效）", again.MinRequired)
	}
}

func TestInstantiateWithoutGroupRuleStoresEmptyObject(t *testing.T) {
	h := newS0Service(t)
	out, err := h.svc.InstantiateFaTemplate(context.Background(), superScope(), "toll_lane", &InstantiateFaInput{
		FaCode: "FA-LANE-RULES", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if out.FunctionalAsset.RedundancyRulesJSON != "{}" {
		t.Fatalf("无组规则的模板写成 %q, want {}（唯一一种「没有规则」的表示）",
			out.FunctionalAsset.RedundancyRulesJSON)
	}
}

// ---------------------------------------------------------------------------
// T-13 P1：流水与实体必须一致（同一次写回里两件事一起落）
// ---------------------------------------------------------------------------

// TestFAStateWriteBackKeepsHistoryAndEntityInSync 驱动一整拍，断言"流水最后一行
// 的 to_state"与"实体当前状态"是同一个值。
//
// 修复前：流水走 AppendFAStateHistory、实体走 UpdateFA（白名单不含 state）→
// 流水说 degraded、实体仍是 unknown，而 pending 已推进，下一拍不会重试，永远补
// 不回来。这条用例替换掉 QA 那个用"白名单 fake"驱动的版本（见交付说明）。
func TestFAStateWriteBackKeepsHistoryAndEntityInSync(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(7, mechops.FaPatternSegment, 1, "{}")
	fa.State = mechops.FaStateUnknown
	feed := &fakeFeed{
		fas: []*mechops.FunctionalAsset{fa},
		live: map[uint64]*FALiveState{7: {Members: []FAMemberSnapshot{
			member(71, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}},
	}
	hist := &fakeHistory{}
	faRepo := &fakeFA{}
	svc := newStateService(feed, hist, faRepo)

	if err := svc.RunFAStateTick(context.Background(), cfgFast, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(hist.rows) != 1 {
		t.Fatalf("流水 = %d 行, want 1", len(hist.rows))
	}
	if len(faRepo.applied) != 1 {
		t.Fatalf("回写 = %d 次, want 1", len(faRepo.applied))
	}
	applied := faRepo.applied[0]
	if applied.History == nil {
		t.Fatal("状态变化了却没带流水")
	}
	if applied.State != applied.History.ToState {
		t.Fatalf("同一次写回里两份状态不一致：entity=%q history.to_state=%q",
			applied.State, applied.History.ToState)
	}
	if hist.rows[0].ToState != applied.State {
		t.Fatalf("流水 to_state=%q 与实体 %q 不一致", hist.rows[0].ToState, applied.State)
	}
	if applied.ComputedAt.IsZero() {
		t.Fatal("computed_at 没写（子功能体的 unknown 超时会因此误判）")
	}
}

// TestFAStateWriteBackRefreshesComputedAtWhenUnchanged 覆盖"无变化也要刷新
// computed_at"：否则一条状态长期不变的子 FA 会被父当成"很久没评估过"。
func TestFAStateWriteBackRefreshesComputedAtWhenUnchanged(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(8, mechops.FaPatternSegment, 1, "{}")
	feed := &fakeFeed{
		fas: []*mechops.FunctionalAsset{fa},
		live: map[uint64]*FALiveState{8: {Members: []FAMemberSnapshot{
			member(81, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}},
	}
	hist := &fakeHistory{}
	faRepo := &fakeFA{}
	svc := newStateService(feed, hist, faRepo)
	pending := map[uint64]FAStatePending{}

	// 第一拍：首次评估 → 写一行流水。
	if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, now); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	// 第二拍：状态没变 → 不写流水，但仍要回写（刷新 computed_at）。
	later := now.Add(time.Minute)
	feed.live[8] = &FALiveState{Members: []FAMemberSnapshot{
		member(81, mechops.FaMemberRequired, mechops.StatusOnline, later),
	}}
	if err := svc.RunFAStateTick(context.Background(), cfgFast, pending, later); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if len(hist.rows) != 1 {
		t.Fatalf("流水 = %d 行, want 1（状态没变不写流水）", len(hist.rows))
	}
	if len(faRepo.applied) != 2 {
		t.Fatalf("回写 = %d 次, want 2（没变化也要刷新 computed_at）", len(faRepo.applied))
	}
	if faRepo.applied[1].History != nil {
		t.Fatal("无变化的回写却带了流水")
	}
	if !faRepo.applied[1].ComputedAt.Equal(later) {
		t.Fatalf("computed_at = %v, want %v", faRepo.applied[1].ComputedAt, later)
	}
}
