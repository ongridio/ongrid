package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-13 的六条口径 —— 流水只在变化时写、unknown 超时的三个边界、
// 抖动抑制的两条触发条件、循环的退出与隔离、D-06 快照、两处写入是否一致。
//
// 为什么 fa_state_loop_test.go 没覆盖：
//   - 「10 拍同状态只写 1 行」验过了，但**没有验重启**：pending 是内存 map，
//     重启后 Prev.State 为空 → 走"首次评估"分支 → 每台 FA 都会多写一行
//     from_state="" 的流水。9.5 万台 × 每次重启 = 一堆无意义行，而现有用例
//     全部从空 pending 开始，恰好把这个行为当成"正常首拍"。
//   - unknown 超时只验了 5 分钟 / 11 分钟两个点，**没有 9'59" 与 10'01" 的
//     边界对**（`>` 还是 `>=` 决定了整分钟的判据），也没有验「状态本身是
//     unknown」与「超时判成 unknown」在输出上能否区分。
//   - 抖动抑制只验了 process 内的连续调用，**没有验「换候选要清零」与
//     「窗口内保持原状态但不写流水」这两条同时成立**，也没验 A→B→A→B
//     在循环里（而不只是 EvaluateFAState 里）不写流水。
//   - 两处写入（流水 to_state 与 FA.state）用的是 fakeFA，UpdateFA 只 +1，
//     **从不检查写了哪几列**；我上一份 store 探针已经证明真库的 UpdateFA
//     根本不写 state，这里用"照着真 store 的白名单办事"的 fake 把不一致钉住。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// --- 自有构造器（避免与 fa_state_loop_test.go 的 helper 互相牵连） ----------

func s1f13fa(id uint64, pattern string, minRequired int, rulesJSON string) *mechops.FunctionalAsset {
	return &mechops.FunctionalAsset{
		ID: id, FaCode: "PROBE-FA-" + itoa10(int(id)), Pattern: pattern, FaLevel: 1,
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		MinRequired: minRequired, CriticalityWeight: 3, RedundancyMode: mechops.FaRedundancyNone,
		State: mechops.FaStateUnknown, Enabled: true, RedundancyRulesJSON: rulesJSON,
	}
}

func s1f13member(id uint64, role, state string, observed time.Time) FAMemberSnapshot {
	return FAMemberSnapshot{ResourceID: id, Role: role, State: state, Weight: 1, ObservedAt: observed}
}

var s1f13cfg = FAStateLoopConfig{
	Interval:       time.Minute,
	UnknownTimeout: 10 * time.Minute,
	Debounce:       FAStateDebounce{Samples: 3, Window: 2 * time.Minute},
	PageSize:       50, PruneBatch: 100, PruneEvery: time.Hour, Retention: 24 * time.Hour,
}

// s1f13ledger 是同名 fake 的包装，只为了拿计数。
type s1f13ledger struct {
	hist *fakeHistory
}

func newS1f13Service(feed *fakeFeed, hist *fakeHistory) *Service {
	fa := &fakeFA{}
	// 状态回写现在是"实体 + 流水同一个事务"（ApplyFAStateTransition），
	// 所以 fake 需要知道流水 fake 才能模拟一次完整写回。
	fa.hist = hist
	return New(Options{
		FA: fa, FAState: feed, FAStateHistory: hist,
		Log: slog.New(slog.NewTextHandler(discardWriter{}, &slog.HandlerOptions{Level: slog.LevelError})),
	})
}

// ===========================================================================
// 怀疑 1：流水「只在变化时写」
// ===========================================================================

func TestS1HistoryRowsOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(1, mechops.FaPatternSegment, 1, "{}")
	live := func(at time.Time, state string) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			s1f13member(11, mechops.FaMemberRequired, state, at),
		}}
	}
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: live(now, mechops.StatusOnline)}}
	hist := &fakeHistory{}
	svc := newS1f13Service(feed, hist)
	pending := map[uint64]FAStatePending{}

	// 10 拍同状态（normal）。
	for i := 0; i < 10; i++ {
		at := now.Add(time.Duration(i) * time.Minute)
		feed.live[1] = live(at, mechops.StatusOnline)
		if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, at); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
	if hist.appended != 1 {
		t.Fatalf("10 拍同状态写了 %d 行, want 1", hist.appended)
	}
	if hist.rows[0].FromState != "" || hist.rows[0].ToState != mechops.FaStateNormal {
		t.Fatalf("首行 = %q → %q, want \"\" → normal", hist.rows[0].FromState, hist.rows[0].ToState)
	}

	// 再走 normal → degraded → down → normal 三次变化。
	// 每次变化都要连续 3 个样本才确认，所以每个目标状态喂 3 拍。
	moves := []struct {
		state string
		want  string
	}{
		{mechops.StatusOffline, mechops.FaStateDown},  // required 掉线 → down
		{mechops.StatusOnline, mechops.FaStateNormal}, // 恢复
	}
	tick := 10
	for _, mv := range moves {
		for i := 0; i < 3; i++ {
			tick++
			at := now.Add(time.Duration(tick) * time.Minute)
			feed.live[1] = live(at, mv.state)
			if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, at); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
	}
	// 1（首拍）+ 2（两次变化）= 3 行；中间那 4 个被抑制的拍不写。
	if hist.appended != 3 {
		t.Fatalf("首拍 + 两次变化共写了 %d 行, want 3（抑制期不许写）", hist.appended)
	}
	if hist.rows[2].ToState != mechops.FaStateNormal {
		t.Fatalf("最后一行 to_state = %q, want normal", hist.rows[2].ToState)
	}
}

// TestS1RestartWritesOneExtraRowPerFA 是 engineer 说的「重启后从零开始计数」的
// 真实代价：pending 是内存 map，重启后 Prev.State 为空 → 走"首次评估"分支 →
// **每台 FA 立刻多写一行 from_state="" 的流水**（不是"晚一个周期确认"）。
//
// 这条不是要砍掉首拍直接生效（否则新 FA 要等 3 拍才有状态），而是要把代价
// 量化：9.5 万台 × 每次重启 = 9.5 万行 from_state="" 的噪声。是否需要
// 「启动时从 functional_assets.state 预填 pending」取决于流水读端的口径。
func TestS1RestartWritesOneExtraRowPerFA(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(1, mechops.FaPatternSegment, 1, "{}")
	live := func(at time.Time) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			s1f13member(11, mechops.FaMemberRequired, mechops.StatusOnline, at),
		}}
	}
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{1: live(now)}}
	hist := &fakeHistory{}
	svc := newS1f13Service(feed, hist)

	pending := map[uint64]FAStatePending{}
	if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, now); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if hist.appended != 1 {
		t.Fatalf("首拍写了 %d 行, want 1", hist.appended)
	}

	// 状态没变，再跑 5 拍：不该再写。
	for i := 1; i <= 5; i++ {
		at := now.Add(time.Duration(i) * time.Minute)
		feed.live[1] = live(at)
		if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, at); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	if hist.appended != 1 {
		t.Fatalf("稳定期写了 %d 行, want 1", hist.appended)
	}

	// 进程重启：pending 丢失。
	pending = map[uint64]FAStatePending{}
	at := now.Add(6 * time.Minute)
	feed.live[1] = live(at)
	if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, at); err != nil {
		t.Fatalf("post-restart tick: %v", err)
	}
	if hist.appended != 2 {
		t.Fatalf("重启后写了 %d 行（累计）, want 2 —— 重启会把每台 FA 再写一行", hist.appended)
	}
	row := hist.rows[1]
	t.Logf("重启后新增行：from=%q to=%q —— 状态没变，只是 from 空了",
		row.FromState, row.ToState)
	if row.FromState != "" || row.ToState != mechops.FaStateNormal {
		t.Fatalf("重启后的行 = %q → %q, want \"\" → normal（from 为空是「没有原状态」的痕迹）",
			row.FromState, row.ToState)
	}
}

// ===========================================================================
// 怀疑 2：unknown 超时的边界
// ===========================================================================

func TestS1UnknownTimeoutBoundaries(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(2, mechops.FaPatternChannel, 1, "{}")

	probe := func(observed time.Time) FAStateDecision {
		return EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				s1f13member(21, mechops.FaMemberRequired, mechops.StatusOnline, observed),
			}},
			Prev: FAStatePending{State: mechops.FaStateNormal},
			Now:  now, UnknownTimeout: 10 * time.Minute,
			Debounce: FAStateDebounce{Samples: 3, Window: 2 * time.Minute},
		})
	}

	t.Run("9m59s_is_still_fresh", func(t *testing.T) {
		d := probe(now.Add(-(10*time.Minute - time.Second)))
		if d.Reason == FaReasonRequiredUnavailable {
			t.Fatalf("9'59\" 就被判不可用：reason=%q，阈值是 10 分钟", d.Reason)
		}
		if len(d.UnknownMembers) != 0 {
			t.Fatalf("9'59\" 进 UnknownMembers：%v", d.UnknownMembers)
		}
	})

	t.Run("exactly_10m_is_still_fresh", func(t *testing.T) {
		// 实现是 `now.Sub(observed) > timeout`（严格大于），恰好在阈值上不算过期。
		// 这条把「>」与「>=」的区别钉住：改成 >= 时它会红。
		d := probe(now.Add(-10 * time.Minute))
		if len(d.UnknownMembers) != 0 {
			t.Fatalf("恰好 10 分钟就判超时（实现用的是严格大于）；UnknownMembers=%v", d.UnknownMembers)
		}
	})

	t.Run("10m01s_is_stale", func(t *testing.T) {
		d := probe(now.Add(-(10*time.Minute + time.Second)))
		if len(d.UnknownMembers) != 1 || d.UnknownMembers[0] != 21 {
			t.Fatalf("10'01\" 没进 UnknownMembers：%v", d.UnknownMembers)
		}
		if d.Reason != FaReasonRequiredUnavailable {
			t.Fatalf("10'01\" reason = %q, want %q", d.Reason, FaReasonRequiredUnavailable)
		}
	})

	t.Run("never_observed_counts_as_stale", func(t *testing.T) {
		d := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				{ResourceID: 22, Role: mechops.FaMemberRequired, State: mechops.StatusOnline},
			}},
			Prev: FAStatePending{State: mechops.FaStateNormal},
			Now:  now, UnknownTimeout: 10 * time.Minute,
		})
		if len(d.UnknownMembers) != 1 || d.UnknownMembers[0] != 22 {
			t.Fatalf("从未采到没进 UnknownMembers：%v", d.UnknownMembers)
		}
	})

	t.Run("reason_cannot_distinguish_timeout_from_reported_unknown", func(t *testing.T) {
		// 成员自己上报 unknown（样本新鲜）vs 超时判成 unknown：两者的 Reason 相同，
		// 只有 UnknownMembers 能区分。这是 current design 的边界，钉住它。
		fresh := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				s1f13member(23, mechops.FaMemberRequired, mechops.StatusUnknown, now),
			}},
			Prev: FAStatePending{State: mechops.FaStateNormal},
			Now:  now, UnknownTimeout: 10 * time.Minute,
		})
		timeout := EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				s1f13member(23, mechops.FaMemberRequired, mechops.StatusOnline, now.Add(-20*time.Minute)),
			}},
			Prev: FAStatePending{State: mechops.FaStateNormal},
			Now:  now, UnknownTimeout: 10 * time.Minute,
		})
		if fresh.Reason != timeout.Reason {
			t.Fatalf("两种 unknown 的 reason 不同了（%q vs %q），说明有专门的区分码，请更新本注释",
				fresh.Reason, timeout.Reason)
		}
		if len(fresh.UnknownMembers) != 0 {
			t.Fatalf("自己上报 unknown 的成员被当成超时：%v", fresh.UnknownMembers)
		}
		if len(timeout.UnknownMembers) != 1 {
			t.Fatalf("超时成员没被标出：%v", timeout.UnknownMembers)
		}
		t.Logf("两种 unknown 的 reason 都是 %q；区分只靠 UnknownMembers（超时=1 条，自报=0 条）",
			fresh.Reason)
	})
}

// ===========================================================================
// 怀疑 3：抖动抑制的两条触发条件
// ===========================================================================

func TestS1DebounceBothTriggers(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(3, mechops.FaPatternSegment, 1, "{}")
	db := FAStateDebounce{Samples: 3, Window: 2 * time.Minute}
	eval := func(prev FAStatePending, at time.Time, state string) FAStateDecision {
		return EvaluateFAState(FAStateEvalInput{
			Fa: fa,
			Live: &FALiveState{Members: []FAMemberSnapshot{
				s1f13member(31, mechops.FaMemberRequired, state, at),
			}},
			Prev: prev, Now: at, UnknownTimeout: 10 * time.Minute, Debounce: db,
		})
	}

	t.Run("three_samples", func(t *testing.T) {
		prev := FAStatePending{State: mechops.FaStateNormal}
		for i := 1; i <= 2; i++ {
			d := eval(prev, now.Add(time.Duration(i)*10*time.Second), mechops.StatusOffline)
			if d.Changed {
				t.Fatalf("第 %d 个样本就确认了", i)
			}
			prev = d.Next
		}
		d := eval(prev, now.Add(30*time.Second), mechops.StatusOffline)
		if !d.Changed || d.State != mechops.FaStateDown {
			t.Fatalf("第 3 个样本后 changed=%v state=%q, want true/down", d.Changed, d.State)
		}
	})

	t.Run("two_minutes_window", func(t *testing.T) {
		// 只有 2 个样本，但候选已经活了 2 分 05 秒。
		prev := FAStatePending{
			State: mechops.FaStateNormal, PendingState: mechops.FaStateDown,
			PendingSince: now.Add(-2*time.Minute - 5*time.Second), PendingSamples: 1,
		}
		d := eval(prev, now, mechops.StatusOffline)
		if !d.Changed || d.State != mechops.FaStateDown {
			t.Fatalf("持续 2 分钟后 changed=%v state=%q, want true/down", d.Changed, d.State)
		}
	})

	t.Run("just_under_two_minutes_two_samples_not_confirmed", func(t *testing.T) {
		// 对照组：2 个样本、1 分 59 秒 —— 两条条件都不满足。
		prev := FAStatePending{
			State: mechops.FaStateNormal, PendingState: mechops.FaStateDown,
			PendingSince: now.Add(-119 * time.Second), PendingSamples: 1,
		}
		d := eval(prev, now, mechops.StatusOffline)
		if d.Changed {
			t.Fatalf("1'59\" / 2 个样本就确认了，抖动抑制失效")
		}
		if d.State != mechops.FaStateNormal {
			t.Fatalf("抑制期状态 = %q, want 保持 normal", d.State)
		}
	})

	t.Run("candidate_switch_resets_the_counter", func(t *testing.T) {
		// A→B→A：第二次的 B 不能沿用第一次的累加。
		prev := FAStatePending{State: mechops.FaStateNormal}
		d1 := eval(prev, now.Add(10*time.Second), mechops.StatusOffline)
		d2 := eval(d1.Next, now.Add(20*time.Second), mechops.StatusOnline) // 换回 normal
		if d2.Changed {
			t.Fatalf("换候选就把计数清零了，不该确认：state=%q", d2.State)
		}
		if d2.Next.PendingState != "" {
			t.Fatalf("回到原状态时 pending 应该被清空，got %+v", d2.Next)
		}
		d3 := eval(d2.Next, now.Add(30*time.Second), mechops.StatusOffline)
		if d3.Next.PendingSamples != 1 {
			t.Fatalf("换候选后样本数 = %d, want 1（重新计数）", d3.Next.PendingSamples)
		}
	})
}

// TestS1FlappingAtLoopLevelWritesNothing 在循环层（而不只是纯函数层）验
// A→B→A→B 每 30 秒不写流水。
func TestS1FlappingAtLoopLevelWritesNothing(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(4, mechops.FaPatternSegment, 1, "{}")
	live := func(at time.Time, state string) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			s1f13member(41, mechops.FaMemberRequired, state, at),
		}}
	}
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{4: live(now, mechops.StatusOnline)}}
	hist := &fakeHistory{}
	svc := newS1f13Service(feed, hist)
	pending := map[uint64]FAStatePending{}

	// 首拍建立 normal。
	if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, now); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if hist.appended != 1 {
		t.Fatalf("首拍写了 %d 行, want 1", hist.appended)
	}
	// A→B→A→B 每 30 秒，共 8 拍。
	seq := []string{
		mechops.StatusOffline, mechops.StatusOnline, mechops.StatusOffline, mechops.StatusOnline,
		mechops.StatusOffline, mechops.StatusOnline, mechops.StatusOffline, mechops.StatusOnline,
	}
	for i, st := range seq {
		at := now.Add(time.Duration(i+1) * 30 * time.Second)
		feed.live[4] = live(at, st)
		if err := svc.RunFAStateTick(ctx, s1f13cfg, pending, at); err != nil {
			t.Fatalf("tick %d: %v", i+2, err)
		}
	}
	if hist.appended != 1 {
		t.Fatalf("抖动期间写了 %d 行, want 1（只应有首拍那一行）", hist.appended)
	}
}

// ===========================================================================
// 怀疑 4：循环的退出与隔离
// ===========================================================================

func TestS1LoopExitIsFastAndNil(t *testing.T) {
	feed := &fakeFeed{}
	svc := newS1f13Service(feed, &fakeHistory{})
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- svc.RunFAStateLoop(ctx, FAStateLoopConfig{Interval: 5 * time.Millisecond}) }()
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("取消后返回 %v, want nil（取消不是错误）", err)
		}
		t.Logf("取消到返回耗时 %v", time.Since(start)-30*time.Millisecond)
	case <-time.After(2 * time.Second):
		t.Fatal("取消后 2 秒内没退出")
	}
}

func TestS1TickErrorDoesNotAbortTheRound(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	// 3 台 FA，第 2 台读失败。
	fas := []*mechops.FunctionalAsset{
		s1f13fa(1, mechops.FaPatternSegment, 1, "{}"),
		s1f13fa(2, mechops.FaPatternSegment, 1, "{}"),
		s1f13fa(3, mechops.FaPatternSegment, 1, "{}"),
	}
	live := func(id uint64) *FALiveState {
		return &FALiveState{Members: []FAMemberSnapshot{
			s1f13member(id*10, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}
	}
	feed := &fakeFeed{
		fas:    fas,
		live:   map[uint64]*FALiveState{1: live(1), 3: live(3)},
		failOn: map[uint64]error{2: errors.New("status_current unreadable")},
	}
	hist := &fakeHistory{}
	svc := newS1f13Service(feed, hist)
	pending := map[uint64]FAStatePending{}

	if err := svc.RunFAStateTick(context.Background(), s1f13cfg, pending, now); err != nil {
		t.Fatalf("单条失败不该让整轮返回错误：%v", err)
	}
	if hist.appended != 2 {
		t.Fatalf("好 FA 写了 %d 行, want 2", hist.appended)
	}
	seen := map[uint64]bool{}
	for _, r := range hist.rows {
		seen[r.FunctionalAssetID] = true
	}
	if seen[2] {
		t.Fatal("读失败的那台仍然写了流水 —— 会产生脏数据")
	}
	if _, ok := pending[2]; ok {
		t.Fatal("读失败的那台在 pending 里留了条目，下一拍会被当成「已有原状态」")
	}
}

// ===========================================================================
// 怀疑 5：D-06 快照与解析
// ===========================================================================

func TestS1MinRuleKindDistribution(t *testing.T) {
	// engineer 说 18 类是 9 ratio / 3 percent / 6 phrase。
	counts := map[string]int{}
	groupScoped := 0
	for _, tpl := range mechops.AllFaTemplates() {
		spec := mechops.ParseMinRule(tpl.MinRule)
		counts[spec.Kind]++
		if spec.GroupScoped {
			groupScoped++
		}
	}
	if counts[mechops.MinRuleRatio] != 9 || counts[mechops.MinRulePercent] != 3 || counts[mechops.MinRulePhrase] != 6 {
		t.Fatalf("MinRule 分布 = ratio %d / percent %d / phrase %d, want 9/3/6",
			counts[mechops.MinRuleRatio], counts[mechops.MinRulePercent], counts[mechops.MinRulePhrase])
	}
	// 只有 2 条是"组内比例"：ETC 门架的「可 1/2」与通风段的「≥2/3 风机」。
	if groupScoped != 2 {
		t.Fatalf("GroupScoped 的模板 = %d, want 2（etc_gantry + tunnel_ventilation_segment）", groupScoped)
	}
}

func TestS1ResolveRedundancyRulesOnlyForRealGroupTemplates(t *testing.T) {
	want := map[string]map[string]int{
		"etc_gantry":                 {"rsu": 1},
		"tunnel_ventilation_segment": {"fan": 2},
	}
	for _, tpl := range mechops.AllFaTemplates() {
		rules := tpl.ResolveRedundancyRules()
		exp, ok := want[tpl.Code]
		if !ok {
			if rules != nil {
				t.Fatalf("模板 %s（MinRule=%q）解析出了组规则 %v，want nil（不猜）", tpl.Code, tpl.MinRule, rules)
			}
			continue
		}
		if len(rules) != len(exp) {
			t.Fatalf("模板 %s 组规则 = %v, want %v", tpl.Code, rules, exp)
		}
		for k, v := range exp {
			if rules[k] != v {
				t.Fatalf("模板 %s 组规则[%s] = %d, want %d", tpl.Code, k, rules[k], v)
			}
		}
	}
}

func TestS1InstantiateSnapshotAndTemplateIndependence(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "etc_gantry", &InstantiateFaInput{
		FaCode: "PROBE-GANTRY", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if got := out.FunctionalAsset.RedundancyRulesJSON; got != `{"rsu":1}` {
		t.Fatalf("etc_gantry 快照 = %q, want {\"rsu\":1}", got)
	}
	// 推导只读实例列：即使模板目录里的 MinRule 变了（代码资产，发版就变），
	// 已落库的实例不受影响。这里用「改实例的 min_required」验证 UpdateFA 不会
	// 顺手把快照冲掉（白名单里没有 redundancy_rules_json）。
	if _, err := h.svc.UpdateFA(ctx, superScope(), out.FunctionalAsset.ID,
		&mechops.FunctionalAsset{MinRequired: 3}); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, err := h.fa.GetFA(ctx, out.FunctionalAsset.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if again.RedundancyRulesJSON != `{"rsu":1}` {
		t.Fatalf("改建模参数后快照 = %q, want 原样", again.RedundancyRulesJSON)
	}
	// 风机组：3 台 2/3 → degraded，1/3 → down（用实例快照驱动，不传 Groups）。
	fan := s1f13fa(9, mechops.FaPatternSegment, 2, `{"fan":2}`)
	fans := func(states ...string) *FALiveState {
		now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		out := make([]FAMemberSnapshot, 0, 3)
		for i, s := range states {
			out = append(out, FAMemberSnapshot{
				ResourceID: uint64(90 + i), Role: mechops.FaMemberRedundant,
				RedundancyGroup: "fan", State: s, Weight: 1, ObservedAt: now,
			})
		}
		return &FALiveState{Members: out}
	}
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	d := EvaluateFAState(FAStateEvalInput{
		Fa: fan, Live: fans(mechops.StatusOnline, mechops.StatusOnline, mechops.StatusOffline), Now: now,
	})
	if d.State != mechops.FaStateDegraded {
		t.Fatalf("风机 2/3 → %q, want degraded", d.State)
	}
	d = EvaluateFAState(FAStateEvalInput{
		Fa: fan, Live: fans(mechops.StatusOnline, mechops.StatusOffline, mechops.StatusOffline), Now: now,
	})
	if d.State != mechops.FaStateDown || d.Reason != FaReasonRedundancyBelowMin {
		t.Fatalf("风机 1/3 → %q/%q, want down/%q", d.State, d.Reason, FaReasonRedundancyBelowMin)
	}
}

// ===========================================================================
// 怀疑 6：两处写入（流水 to_state / FA.state）是否一致
// ===========================================================================

// s1f13WhitelistFA 复刻真实 store 的行为：UpdateFA 只写白名单里的列，
// state / state_reason / computed_at 不写。用它驱动循环，就能看见两处写入的
// 真实差异（fakeFA 只 +1，所以永远看不出问题）。
type s1f13WhitelistFA struct {
	FaRepo
	rows map[uint64]mechops.FunctionalAsset
	hist *fakeHistory
}

// ApplyFAStateTransition 是 T-13 修复后循环走的入口：实体状态与流水一起写。
// 这个 fake 仍然保留 UpdateFA 的"窄白名单"行为（那条路径不该写状态），
// 两条路径各司其职才是真实契约。
func (f *s1f13WhitelistFA) ApplyFAStateTransition(_ context.Context, id uint64, t FAStateTransition) error {
	row := f.rows[id]
	row.State, row.StateReason = t.State, t.StateReason
	if !t.ComputedAt.IsZero() {
		computed := t.ComputedAt
		row.ComputedAt = &computed
	}
	f.rows[id] = row
	if t.History != nil && f.hist != nil {
		f.hist.rows = append(f.hist.rows, t.History)
		f.hist.appended++
	}
	return nil
}

func (f *s1f13WhitelistFA) UpdateFA(_ context.Context, fa *mechops.FunctionalAsset) error {
	row := f.rows[fa.ID]
	// 白名单：store/fa.go:28-31。
	row.FaType, row.TemplateCode, row.FaLevel, row.Pattern = fa.FaType, fa.TemplateCode, fa.FaLevel, fa.Pattern
	row.MinRequired, row.CriticalityWeight = fa.MinRequired, fa.CriticalityWeight
	// state / state_reason / computed_at 不在名单里 —— 保持原值。
	f.rows[fa.ID] = row
	return nil
}

func TestS1HistoryRowAndFAStateMustAgree(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := s1f13fa(7, mechops.FaPatternSegment, 1, "{}")
	hist := &fakeHistory{}
	faStore := &s1f13WhitelistFA{rows: map[uint64]mechops.FunctionalAsset{
		7: {ID: 7, FaCode: fa.FaCode, State: mechops.FaStateUnknown},
	}, hist: hist}
	feed := &fakeFeed{
		fas: []*mechops.FunctionalAsset{fa},
		live: map[uint64]*FALiveState{7: {Members: []FAMemberSnapshot{
			s1f13member(71, mechops.FaMemberRequired, mechops.StatusOnline, now),
		}}},
	}
	svc := New(Options{
		FA: faStore, FAState: feed, FAStateHistory: hist,
		Log: slog.New(slog.NewTextHandler(discardWriter{}, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	if err := svc.RunFAStateTick(ctx, s1f13cfg, map[uint64]FAStatePending{}, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if hist.appended != 1 {
		t.Fatalf("流水写了 %d 行, want 1", hist.appended)
	}
	row := hist.rows[0]
	stored := faStore.rows[7]
	if stored.State != row.ToState {
		t.Fatalf("两处写入不一致：流水 to_state=%q，functional_assets.state=%q。\n"+
			"fa_state_loop.go:170-184 是两次独立写入：AppendFAStateHistory 一定成功，"+
			"UpdateFA 走 store/fa.go:25 的 Select 白名单（不含 state/state_reason/computed_at），"+
			"于是流水说 %q、实体还是 %q —— 列表页与时间线会各说一套",
			row.ToState, stored.State, row.ToState, stored.State)
	}
}
