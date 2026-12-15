package mechops

// T-52 / T-53 的 QA 独立验证（不复用工程师的任何替身）。
//
// 为什么不复用 s3a_settings_retention_test.go 的夹具：那份用例有四处在
// **用同一个假设证明同一个结论**，换一份独立实现才能把假设打出来：
//
//	① 批间隔    工程师断言的是"整个 pass 的 elapsed ≥ pace"。2 批数据只有 1 次
//	            停顿，所以"循环里真的每批之间都停"没有被证明（停最后一次就够了）。
//	            这里记录**每次调用的时刻**，断言相邻两次之间的间隔本身。
//	② 三表独立  工程师把 fa 配成 30、labels 配成 365，然后只证明"30 天那张删了"。
//	            "365 天那张没删"用的是**默认值**而不是配置值，所以"三个保留期
//	            各自可配"只被证明了一半。这里两个方向各翻一次。
//	③ 禁用      工程师用 len(faLimits)==0 断言"一次都没调用"，这是对的；但同一个
//	            文件里没有"启用时确实调用了 1 次"的对照，所以"计数器恒为 0"这个
//	            实现缺陷不会被发现。这里加对照组。
//	④ 未知≠0   工程师只验"未装配时不可声称测过"。这里追加"装配后计数是实测的"：
//	            删掉一行再数一次，数字必须变小 —— 缓存一个 0 是最省事的作弊。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// ---------------------------------------------------------------------------
// 替身
// ---------------------------------------------------------------------------

// qaRow 是一行"有时间的、可被清理的"数据。
type qaRow struct{ at time.Time }

// qaPruneCall 记录一次 prune 调用：什么时候发生、给了什么上限、删了几行。
//
// `at` 是这条用例的全部意义：批间隔只能靠"相邻两次调用的时间差"测量，靠总耗时
// 只能证明"至少停过一次"。
type qaPruneCall struct {
	at      time.Time
	before  time.Time
	limit   int
	removed int64
}

// qaRetentionStub 用两个切片模拟两张表，如实实现 limit（不截断就测不出分批）。
type qaRetentionStub struct {
	mu     sync.Mutex
	fa     []qaRow
	labels []qaRow

	faCalls    []qaPruneCall
	labelCalls []qaPruneCall
	countCalls int
	countErr   error
}

// prune 删掉 rows 里 at < before 的最多 limit 行。
func (q *qaRetentionStub) prune(rows []qaRow, before time.Time, limit int) ([]qaRow, int64) {
	if limit <= 0 {
		return rows, 0
	}
	kept := make([]qaRow, 0, len(rows))
	removed := int64(0)
	for _, r := range rows {
		if removed < int64(limit) && r.at.Before(before) {
			removed++
			continue
		}
		kept = append(kept, r)
	}
	return kept, removed
}

func (q *qaRetentionStub) PruneFAStateHistory(_ context.Context, before time.Time, limit int) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	at := time.Now()
	kept, n := q.prune(q.fa, before, limit)
	q.fa = kept
	q.faCalls = append(q.faCalls, qaPruneCall{at: at, before: before, limit: limit, removed: n})
	return n, nil
}

func (q *qaRetentionStub) PruneAlertLabels(_ context.Context, before time.Time, limit int) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	at := time.Now()
	kept, n := q.prune(q.labels, before, limit)
	q.labels = kept
	q.labelCalls = append(q.labelCalls, qaPruneCall{at: at, before: before, limit: limit, removed: n})
	return n, nil
}

func (q *qaRetentionStub) CountFAStateHistoryBefore(_ context.Context, before time.Time) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.countCalls++
	if q.countErr != nil {
		return 0, q.countErr
	}
	var n int64
	for _, r := range q.fa {
		if r.at.Before(before) {
			n++
		}
	}
	return n, nil
}

func (q *qaRetentionStub) CountAlertLabelsBefore(_ context.Context, before time.Time) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.countCalls++
	if q.countErr != nil {
		return 0, q.countErr
	}
	var n int64
	for _, r := range q.labels {
		if r.at.Before(before) {
			n++
		}
	}
	return n, nil
}

func (q *qaRetentionStub) CountStatusHistoryBefore(_ context.Context, _ time.Time) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.countErr != nil {
		return 0, q.countErr
	}
	return 0, nil
}

func (q *qaRetentionStub) ListArchiveRows(_ context.Context, _ ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	return []*mechops.ArchiveRow{}, 0, nil
}

func (q *qaRetentionStub) CountArchiveRows(_ context.Context, _ ArchiveQuery) (int64, error) {
	return 0, nil
}

func (q *qaRetentionStub) snapshotFA() []qaPruneCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]qaPruneCall(nil), q.faCalls...)
}

func (q *qaRetentionStub) snapshotLabels() []qaPruneCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]qaPruneCall(nil), q.labelCalls...)
}

func (q *qaRetentionStub) faRows() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.fa)
}

func (q *qaRetentionStub) labelRows() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.labels)
}

// qaSettings 是最小的 SettingsPort 替身：一个 map + 读写计数。
//
// 与工程师的 recordingSettings 的差别只有一处：Get 计数是"这一份快照读了几次库"
// 的唯一证据，所以它必须独立于 Set 计数（写一次要让缓存失效，读一次要看得见）。
type qaSettings struct {
	mu     sync.Mutex
	values map[string]string
	gets   int
	sets   int
}

func newQASettings() *qaSettings { return &qaSettings{values: map[string]string{}} }

func (s *qaSettings) Get(_ context.Context, category, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	v, ok := s.values[category+"|"+key]
	return v, ok, nil
}

func (s *qaSettings) Set(_ context.Context, category, key, value string, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sets++
	s.values[category+"|"+key] = value
	return nil
}

// put 直接写一行，模拟"另一个进程改了配置"（**不**经过写入口 = 不失效缓存）。
func (s *qaSettings) put(category, key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[category+"|"+key] = value
}

func (s *qaSettings) getCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

// ---------------------------------------------------------------------------
// ① 批间隔：相邻两次 prune 之间必须 ≥200ms
// ---------------------------------------------------------------------------

// TestQA_RetentionBatchGapIsMeasuredBetweenCalls 钉住 T-53 的"批间隔 ≥200ms"。
//
// 断言对象是**相邻两次调用的时间差**，不是"整个 pass 用了多久"：后者只要在最后
// 停一次就能满足，而循环写错（比如只在循环外 sleep 一次）依然是"每批之间不停"。
func TestQA_RetentionBatchGapIsMeasuredBetweenCalls(t *testing.T) {
	ctx := context.Background()
	const overdue = 12000 // 12000 / 5000 → 5000 + 5000 + 2000，共 3 个非空批
	base := time.Now().AddDate(0, 0, -300)
	rows := make([]qaRow, 0, overdue)
	for i := 0; i < overdue; i++ {
		rows = append(rows, qaRow{at: base.Add(time.Duration(i) * time.Second)})
	}
	stub := &qaRetentionStub{fa: rows}
	svc := New(Options{Retention: stub}) // 未配置 settings → 默认 180 天

	res, err := svc.RunRetentionPass(ctx)
	if err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if res.PrunedFAStateHistory != overdue {
		t.Fatalf("删了 %d 行, want %d（必须删到底）", res.PrunedFAStateHistory, overdue)
	}
	if got := stub.faRows(); got != 0 {
		t.Fatalf("清理后还剩 %d 行过期流水", got)
	}

	calls := stub.snapshotFA()
	// 3 个非空批 + 1 次"删 0 行"的收尾调用：收尾那次是退出条件，也是最后一次停顿
	// 之后的调用，所以它必须存在，否则"删到底"是靠猜的。
	if len(calls) != 4 {
		t.Fatalf("prune 调用次数 = %d, want 4（5000/5000/2000/0）", len(calls))
	}
	for i, c := range calls {
		if c.limit > 5000 {
			t.Fatalf("第 %d 次调用的 limit = %d, 验收要求每批 ≤5000", i+1, c.limit)
		}
		if c.removed > 5000 {
			t.Fatalf("第 %d 批删了 %d 行, 超过验收上限 5000", i+1, c.removed)
		}
	}
	// 每批实际删的行数（PerBatch 是给验收看的证据，不是实现细节）。
	want := []int64{5000, 5000, 2000}
	if len(res.LastPerBatch) != len(want) {
		t.Fatalf("LastPerBatch = %v, want %v", res.LastPerBatch, want)
	}
	for i := range want {
		if res.LastPerBatch[i] != want[i] {
			t.Fatalf("LastPerBatch = %v, want %v", res.LastPerBatch, want)
		}
	}
	// ★ 批间隔：相邻两次调用之间必须 ≥200ms。
	for i := 1; i < len(calls); i++ {
		gap := calls[i].at.Sub(calls[i-1].at)
		if gap < 200*time.Millisecond {
			t.Fatalf("第 %d 批与第 %d 批之间只隔了 %v, 验收要求 ≥200ms", i, i+1, gap)
		}
	}
	// 接口上给出的两个数字必须与行为一致（页面拿它们向运维解释节奏）。
	st, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.BatchCeiling > 5000 || st.BatchCeiling <= 0 {
		t.Fatalf("batch_ceiling = %d, 验收要求 0 < ceiling ≤ 5000", st.BatchCeiling)
	}
	if st.PaceMillis < 200 {
		t.Fatalf("pace_millis = %d, 验收要求 ≥200", st.PaceMillis)
	}
}

// ---------------------------------------------------------------------------
// ② 保留期 0 = 一次都不调用（与"调用一次删 0 行"必须可区分）
// ---------------------------------------------------------------------------

// TestQA_RetentionZeroDisablesTheCallItself 钉住 `<= 0` 的语义。
//
// 判据是**调用次数**，不是"删了几行"：一个把 0 当成"删 0 行"的实现会发起一次
// DELETE，那在真实库上意味着一次全表扫描 + 写锁，而且它会在日志里留下"我跑过"。
// 对照组（启用 + 0 行过期）让这个计数器本身也被证明是活的。
func TestQA_RetentionZeroDisablesTheCallItself(t *testing.T) {
	ctx := context.Background()
	old := time.Now().AddDate(0, 0, -500)

	t.Run("disabled", func(t *testing.T) {
		store := newQASettings()
		store.put("mechops_ops", "retention_fa_state_history_days", "0")
		store.put("mechops_ops", "retention_alert_labels_days", "0")
		stub := &qaRetentionStub{
			fa:     []qaRow{{at: old}},
			labels: []qaRow{{at: old}},
		}
		svc := New(Options{Settings: store, Retention: stub})
		res, err := svc.RunRetentionPass(ctx)
		if err != nil {
			t.Fatalf("retention pass: %v", err)
		}
		if n := len(stub.snapshotFA()); n != 0 {
			t.Fatalf("fa 表被调用了 %d 次：保留期 0 必须一次都不删（不是删 0 行）", n)
		}
		if n := len(stub.snapshotLabels()); n != 0 {
			t.Fatalf("labels 表被调用了 %d 次：保留期 0 必须一次都不删", n)
		}
		if res.Skipped["mechops_fa_state_history"] != "disabled" ||
			res.Skipped["mechops_alert_labels"] != "disabled" {
			t.Fatalf("skipped = %v, want 两张表都记 disabled", res.Skipped)
		}
		if stub.faRows() != 1 || stub.labelRows() != 1 {
			t.Fatalf("禁用后行数变了：fa=%d labels=%d", stub.faRows(), stub.labelRows())
		}
	})

	// 对照组：同样的端口、没有过期行、保留期正常 → 必须调用**一次**（收尾的
	// "删 0 行"）。没有这一组，上面那条断言在"计数器永远是 0"的实现下也绿。
	t.Run("enabled control", func(t *testing.T) {
		stub := &qaRetentionStub{}
		svc := New(Options{Retention: stub})
		if _, err := svc.RunRetentionPass(ctx); err != nil {
			t.Fatalf("retention pass: %v", err)
		}
		if n := len(stub.snapshotFA()); n != 1 {
			t.Fatalf("fa 的调用次数 = %d, want 1（启用时至少要发一次语句才知道没有过期行）", n)
		}
		if n := len(stub.snapshotLabels()); n != 1 {
			t.Fatalf("labels 的调用次数 = %d, want 1", n)
		}
	})
}

// ---------------------------------------------------------------------------
// ③ 三个保留期各自可配（两个方向都翻一次）
// ---------------------------------------------------------------------------

// TestQA_RetentionPeriodsAreIndependentBothWays 钉住"改一个不影响另一个"。
//
// 两个方向各一次，因为单向只能证明"配小的那张会删"：
//
//	方向 ① fa=365 labels=180 → 200 天前的行：fa 留、labels 删
//	方向 ② fa=180 labels=365 → 同一批数据：fa 删、labels 留
//
// 一个"共用保留期"的实现会在其中一个方向露馅；一个"只对 fa 生效"的实现会在
// 另一个方向露馅。
func TestQA_RetentionPeriodsAreIndependentBothWays(t *testing.T) {
	ctx := context.Background()
	day := 24 * time.Hour
	d200 := time.Now().Add(-200 * day)
	d500 := time.Now().Add(-500 * day)

	run := func(faDays, labelDays string) RetentionPassResult {
		t.Helper()
		store := newQASettings()
		store.put("mechops_ops", "retention_fa_state_history_days", faDays)
		store.put("mechops_ops", "retention_alert_labels_days", labelDays)
		stub := &qaRetentionStub{
			fa:     []qaRow{{at: d200}, {at: d500}},
			labels: []qaRow{{at: d200}, {at: d500}},
		}
		svc := New(Options{Settings: store, Retention: stub})
		res, err := svc.RunRetentionPass(ctx)
		if err != nil {
			t.Fatalf("retention pass: %v", err)
		}
		return res
	}

	// 方向 ①：fa 365 / labels 180。
	res := run("365", "180")
	if res.PrunedFAStateHistory != 1 {
		t.Fatalf("fa 保留期 365 天：200 天前的行被删了（删了 %d 行，want 只删 500 天前那 1 行）",
			res.PrunedFAStateHistory)
	}
	if res.PrunedAlertLabels != 2 {
		t.Fatalf("labels 保留期 180 天：应删 2 行（200 天 + 500 天前），got %d", res.PrunedAlertLabels)
	}

	// 方向 ②：fa 180 / labels 365（同一批数据，只把两个天数对调）。
	res = run("180", "365")
	if res.PrunedFAStateHistory != 2 {
		t.Fatalf("fa 保留期 180 天：应删 2 行，got %d", res.PrunedFAStateHistory)
	}
	if res.PrunedAlertLabels != 1 {
		t.Fatalf("labels 保留期 365 天：200 天前的行不该被删（got 删了 %d 行，want 1）",
			res.PrunedAlertLabels)
	}
}

// TestQA_DefaultRetentionMatchesTheAcceptanceNumbers 钉住"未配置时"的三个保留期。
//
// 三张表的天数是**验收原文的数字**（180 / 1 年 / 90），而"可配"不等于"配对了"：
// 三个可配项全配成 180 的实现也能让"各自可配"那组用例全绿。所以默认值要单独钉，
// 并且用**行为**钉（造 300 天前的标注，默认保留期下它必须活着）。
func TestQA_DefaultRetentionMatchesTheAcceptanceNumbers(t *testing.T) {
	ctx := context.Background()

	policy := DefaultRetentionPolicy()
	if policy.FAStateHistoryDays != 180 {
		t.Fatalf("fa_state_history 默认保留期 = %d 天, 验收要求 180", policy.FAStateHistoryDays)
	}
	if policy.AlertLabelsDays != 365 {
		t.Fatalf("alert_labels 默认保留期 = %d 天, 验收要求 1 年（365）", policy.AlertLabelsDays)
	}
	if policy.StatusHistoryDays != 90 {
		t.Fatalf("status_history 默认保留期 = %d 天, want 90（既有行为）", policy.StatusHistoryDays)
	}

	// 行为：未配置 settings 时，200 天前的流水该删、300 天前的标注不该删
	// （180 vs 365 的差就在这里；两个都 180 的实现会连标注一起删）。
	stub := &qaRetentionStub{
		fa: []qaRow{{at: time.Now().AddDate(0, 0, -200)}},
		labels: []qaRow{
			{at: time.Now().AddDate(0, 0, -300)},
			{at: time.Now().AddDate(0, 0, -400)},
		},
	}
	svc := New(Options{Retention: stub})
	res, err := svc.RunRetentionPass(ctx)
	if err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if res.PrunedFAStateHistory != 1 {
		t.Fatalf("默认 180 天下 200 天前的流水应被删，got %d", res.PrunedFAStateHistory)
	}
	if res.PrunedAlertLabels != 1 {
		t.Fatalf("默认 365 天下只该删 400 天前那 1 条标注（300 天前必须留着），got %d",
			res.PrunedAlertLabels)
	}
	if stub.labelRows() != 1 {
		t.Fatalf("剩余标注 = %d 行, want 1（300 天前那条）", stub.labelRows())
	}
}

// ---------------------------------------------------------------------------
// ④ "没测" ≠ "测出来是 0"
// ---------------------------------------------------------------------------

// TestQA_OverdueUnknownIsNeverReportedAsZero 钉住 T-53 唯一可观测口径的诚实性。
func TestQA_OverdueUnknownIsNeverReportedAsZero(t *testing.T) {
	ctx := context.Background()

	// ① 端口未装配：三张表都不能声称"测过"。把"没验"报成 0 就是这套验收最怕的
	//    那种通过 —— 报表干净，数据还在。
	unwired, err := New(Options{}).GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, row := range unwired.Tables {
		if row.OverdueKnown {
			t.Fatalf("%s 声称测过了（overdue_known=true），但端口没装配", row.Table)
		}
		if row.Overdue != 0 {
			t.Fatalf("%s 未测却报 %d 行过期", row.Table, row.Overdue)
		}
	}
	// mechops_status_history 即使装配了也没有计数端口（T-53 不改它的删除路径）：
	// 这条必须一直是 false，否则"清理后过期数据为 0"里混进一个没数过的 0。
	stub := &qaRetentionStub{fa: []qaRow{{at: time.Now().AddDate(-2, 0, 0)}}}
	svc := New(Options{Retention: stub})
	wired, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if row := qaTable(wired, "mechops_status_history"); row.OverdueKnown {
		t.Fatal("mechops_status_history 不该声称测过（没有计数端口）")
	}

	// ② 装配后：计数必须是实测的，不是缓存的一个 0。
	row := qaTable(wired, "mechops_fa_state_history")
	if !row.OverdueKnown || row.Overdue != 1 {
		t.Fatalf("fa 过期行 = %d (known=%v), want 1/true", row.Overdue, row.OverdueKnown)
	}
	if _, err := svc.RunRetentionPass(ctx); err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	after, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if row := qaTable(after, "mechops_fa_state_history"); !row.OverdueKnown || row.Overdue != 0 {
		t.Fatalf("清理后 fa 过期行 = %d (known=%v), want 0/true", row.Overdue, row.OverdueKnown)
	}
	// 再塞一行过期的：如果上一步的 0 是被缓存的，这里会继续报 0 → 红。
	stub.mu.Lock()
	stub.fa = append(stub.fa, qaRow{at: time.Now().AddDate(-3, 0, 0)})
	stub.mu.Unlock()
	again, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if row := qaTable(again, "mechops_fa_state_history"); row.Overdue != 1 {
		t.Fatalf("新塞进一行过期数据后仍报 %d 行过期：过期计数被缓存了（不是一个测量）", row.Overdue)
	}
}

func qaTable(st *RetentionStatus, table string) RetentionTable {
	for _, row := range st.Tables {
		if row.Table == table {
			return row
		}
	}
	return RetentionTable{}
}

// ---------------------------------------------------------------------------
// ⑤ 热更新是"带 TTL 的缓存快照"，不是"每次读 DB"
// ---------------------------------------------------------------------------

// TestQA_OpsSettingsIsASnapshotNotAPerRequestRead 钉住 T-52 的实现形状。
//
// 判据有两半，缺一半就证明不了"30s 生效"是真的：
//
//	TTL 之内改库（不走写入口）→ **读不到**新值，且 Get 次数不增加
//	    → 说明真的有一份快照在顶着；如果读到了，那"30s 生效"是假的
//	    （它其实是"每次都读"，验收里那句 30s 变成了空话）
//	TTL 之后 → 必须读到新值（否则快照永远不会过期，改配置要重启）
func TestQA_OpsSettingsIsASnapshotNotAPerRequestRead(t *testing.T) {
	ctx := context.Background()
	store := newQASettings()
	svc := New(Options{
		Settings: store,
		Tuning:   TuningConfig{OpsSettingsTTL: 40 * time.Millisecond},
	})

	// 填一份快照。
	if !svc.OpsSettings(ctx).NotificationsEnabled {
		t.Fatal("未配置时开关应为开（T-52 之前的行为就是有渠道就发）")
	}
	getsAfterSnapshot := store.getCount()

	// 另一个进程改了库（绕过写入口 → 不失效快照）。
	store.put("mechops_ops", "notifications_enabled", "false")

	if svc.OpsSettings(ctx).NotificationsEnabled != true {
		t.Fatal("TTL 之内读到了新值：说明每次决策都在查 system_settings" +
			"（那条路是告警分发的热路径），'30s 生效'这个验收也就不成立")
	}
	if got := store.getCount(); got != getsAfterSnapshot {
		t.Fatalf("TTL 之内又打了 %d 次库（snapshot 后共 %d 次）：快照没起作用",
			got-getsAfterSnapshot, got)
	}

	// 走写入口：保存即生效，不等 TTL。
	off := false
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotificationsEnabled: &off}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if svc.OpsSettings(ctx).NotificationsEnabled {
		t.Fatal("保存之后仍读到旧值：写端点必须立刻失效快照（否则运维以为没保存上）")
	}

	// TTL 之后：绕过入口改的值也必须被读到（这是"另一个进程改配置"的路径）。
	store.put("mechops_ops", "notifications_enabled", "true")
	time.Sleep(60 * time.Millisecond)
	if !svc.OpsSettings(ctx).NotificationsEnabled {
		t.Fatal("TTL 之后仍是旧值：快照永不过期 = 改配置只能重启")
	}

	// 生产默认值就是验收原文的 30 秒，页面上的"最长 30s"由它推出。
	if DefaultOpsSettingsTTL != 30*time.Second {
		t.Fatalf("DefaultOpsSettingsTTL = %v, want 30s", DefaultOpsSettingsTTL)
	}
	if prod := New(Options{Settings: store}); prod.opsTTL != 30*time.Second {
		t.Fatalf("生产默认 TTL = %v, want 30s", prod.opsTTL)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 通知可达：两道门是"与"关系，未知级别 fail-closed
// ---------------------------------------------------------------------------

// qaNotifyCounter 只数投递次数（不碰 incident 存储）。
type qaNotifyCounter struct{ calls int }

func (c *qaNotifyCounter) Notify(_ context.Context, _ NotifyRequest) (NotifyResult, error) {
	c.calls++
	return NotifyResult{Sent: 1}, nil
}

// TestQA_NotifyGatesAreIndependentAndFailClosed 钉住 T-52「通知可达」。
//
// 三个判据，都走**写入口**改配置（而不是直接改库），因为这正是运维的动作顺序：
// 在设置页保存 → 下一条告警就按新策略走。
//
//	① 总开关与级别下限是两道**独立的与**门：关掉总开关之后，即使级别够高也不发
//	② 级别下限生效：critical 下限下 warning 不发
//	③ 未知级别 fail-closed：宁可少发一条，也不要在凌晨三点为"se v1"这种拼写报警
func TestQA_NotifyGatesAreIndependentAndFailClosed(t *testing.T) {
	ctx := context.Background()
	store := newQASettings()
	notifier := &qaNotifyCounter{}
	svc := New(Options{Settings: store, Notify: notifier})
	incident := func(severity string) *IncidentRow {
		return &IncidentRow{ID: 1, Severity: severity, Rule: "mechops_qa"}
	}

	// 未配置：开关开 + 无级别下限 → warning 也发。
	svc.notifyIncident(ctx, incident("warning"), 0)
	if notifier.calls != 1 {
		t.Fatalf("默认策略下 warning 告警投递 %d 次, want 1（T-52 之前的行为是有渠道就发）",
			notifier.calls)
	}

	// ① 级别下限 critical（写入口）→ warning 被挡，critical 放行。
	critical := "critical"
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotifyMinSeverity: &critical}); err != nil {
		t.Fatalf("update severity: %v", err)
	}
	svc.notifyIncident(ctx, incident("warning"), 0)
	if notifier.calls != 1 {
		t.Fatalf("critical 下限下 warning 被投递（共 %d 次）：级别下限没生效", notifier.calls)
	}
	svc.notifyIncident(ctx, incident("critical"), 0)
	if notifier.calls != 2 {
		t.Fatalf("critical 级别被挡（共 %d 次）：下限把够级的告警也拦了", notifier.calls)
	}

	// ② 未知级别 fail-closed。
	svc.notifyIncident(ctx, incident("sev1"), 0)
	if notifier.calls != 2 {
		t.Fatalf("未知级别 %q 被投递了：级别无法判定时必须按低于下限处理", "sev1")
	}

	// ③ 总开关关闭 → 连 critical 也不发（两道门是"与"，不是"或"）。
	off := false
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotificationsEnabled: &off}); err != nil {
		t.Fatalf("update switch: %v", err)
	}
	svc.notifyIncident(ctx, incident("critical"), 0)
	if notifier.calls != 2 {
		t.Fatalf("总开关关闭后 critical 仍被投递（共 %d 次）：运维会以为告警可以静默",
			notifier.calls)
	}

	// ④ 重新打开 → 立刻恢复投递（保存即生效，不等 30s TTL）。
	on := true
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotificationsEnabled: &on}); err != nil {
		t.Fatalf("update switch: %v", err)
	}
	svc.notifyIncident(ctx, incident("critical"), 0)
	if notifier.calls != 3 {
		t.Fatalf("重新打开开关后 critical 未投递（共 %d 次）：保存没有立刻生效", notifier.calls)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 例外表没有变成口子
// ---------------------------------------------------------------------------

// qaMenuGateAccepts 复刻 permissions_menu_test 的两条门禁的**判据**：
//
//	obj_act 要么是读类键，要么该菜单项在 menuWriteKeyAsReadKey 里登记过。
//
// 它必须与那两条用例同源，否则"未登记的写键会被拒"这句话没有证据。
func qaMenuGateAccepts(key, objAct string) bool {
	if _, ok := menuWriteKeyAsReadKey[key]; ok {
		return true
	}
	return actFor(objAct) == "read"
}

// TestQA_MenuWriteExceptionTableHasExactlyOneEntry 钉住例外表的规模与内容。
//
// "例外表"最大的风险是它变成第二个"菜单 → 键"映射表（设计 R-7 明令禁止）。
// 所以除了"settings 在不在"，还要钉"只有一个"。
func TestQA_MenuWriteExceptionTableHasExactlyOneEntry(t *testing.T) {
	if len(menuWriteKeyAsReadKey) != 1 {
		t.Fatalf("menuWriteKeyAsReadKey 有 %d 条：例外必须逐条具名，多一条就多一个口子（%v）",
			len(menuWriteKeyAsReadKey), menuWriteKeyAsReadKey)
	}
	reason, ok := menuWriteKeyAsReadKey["settings"]
	if !ok {
		t.Fatalf("例外表里没有 settings，只有 %v", menuWriteKeyAsReadKey)
	}
	if strings.TrimSpace(reason) == "" {
		t.Fatal("settings 的例外没写理由：没有理由的例外就是下一个口子")
	}
	// 保存按钮的判据：can_write 用 menuWriteKey 覆盖推导式。没有这一行，
	// TrimSuffix(":list") 会推出 "mechops:settings:write:write" 这个不存在的键，
	// 结果是"管理员看得见页面、所有保存按钮被隐藏"。
	if got := menuWriteKey["settings"]; got != "mechops:settings:write" {
		t.Fatalf("menuWriteKey[settings] = %q, want mechops:settings:write", got)
	}
}

// TestQA_UnregisteredWriteBucketMenuKeyIsRejected 钉住"例外没有变成口子"。
//
// 三件事：
//   - 真实菜单里，凡是落在**写桶**的 obj_act，必须都在例外表里（双向：登记的
//     那几条也必须真的在菜单里，否则例外表就成了没人用的死代码）
//   - 对照：未登记的写键被拒
//   - 反向对照：读键不登记也必须通过（例外表不是白名单）
func TestQA_UnregisteredWriteBucketMenuKeyIsRejected(t *testing.T) {
	ctx := context.Background()
	view, err := New(Options{}).PermissionsMe(ctx, superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	seen := map[string]bool{}
	for _, item := range view.Menu {
		seen[item.Key] = true
		if actFor(item.ObjAct) == "read" {
			continue
		}
		if _, registered := menuWriteKeyAsReadKey[item.Key]; !registered {
			t.Errorf("菜单 %q 的 obj_act %q 是写类键却没登记例外："+
				"两条门禁（TestMenuItemsNameARealReadKey / TestMenuObjActsOpenTheirOwnReadRoute）"+
				"必须拒它，否则『入口可见 == 页面打得开』这条不变式就破了", item.Key, item.ObjAct)
		}
	}
	for key := range menuWriteKeyAsReadKey {
		if !seen[key] {
			t.Fatalf("例外表登记了 %q，但菜单里没有这一项：死例外会被下一个人当成模板", key)
		}
	}

	// 对照 ①：未登记的写键 → 拒。
	if qaMenuGateAccepts("qa-not-registered", "mechops:orders:write") {
		t.Fatal("未登记的写类键被门禁放行了：例外表变成了口子")
	}
	// 对照 ②：把 settings 的 obj_act 挂在一个**别的 key** 上 → 也要拒
	//（判据必须是"菜单项具名"，不能是"这个键本身特殊"）。
	if qaMenuGateAccepts("qa-alias", "mechops:settings:write") {
		t.Fatal("换一个菜单 key 挂 settings:write 被放行了：例外是按 obj_act 而不是按条目放的")
	}
	// 对照 ③：读键不登记也通过（例外表只增加写键，不收窄读键）。
	if !qaMenuGateAccepts("qa-read", "mechops:orders:list") {
		t.Fatal("读类键被门禁拒了：判据写反了")
	}
}

// TestQA_SettingsMenuGrantsWriteSoSaveButtonsShow 钉住"管理员进设置页，保存按钮在"。
//
// 前端按钮按 menu[].can_write 判（web/src/pages/mechops/Settings.tsx），而
// can_write 由 menuWriteKey 推出。这条断言的是**接口给出的**两个布尔值。
func TestQA_SettingsMenuGrantsWriteSoSaveButtonsShow(t *testing.T) {
	ctx := context.Background()
	view, err := New(Options{}).PermissionsMe(ctx, superScope())
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	var settings *MenuItem
	for i := range view.Menu {
		if view.Menu[i].Key == "settings" {
			settings = &view.Menu[i]
		}
	}
	if settings == nil {
		t.Fatal("菜单里没有 settings 项")
	}
	if settings.Path != "/mechops/settings" {
		t.Fatalf("settings 菜单的 path = %q", settings.Path)
	}
	if !settings.CanRead {
		t.Fatal("admin 看不到设置入口")
	}
	if !settings.CanWrite {
		t.Fatal("admin 看得到设置页但 can_write=false：页内所有保存/测试按钮会被隐藏")
	}
}

// ---------------------------------------------------------------------------
// ⑧ T-51 的三组数字仍然自洽
// ---------------------------------------------------------------------------

// TestQA_T51GateNumbersAfterOneSettlement 钉住 T-51 欠账逐轮销账后的三个数字。
//
// 45（键面）− 2（欠账）= 43（有路由的守卫键）。三个数字必须一起对：
// 任何一个单独漂了，routes_t51_gate_test 的"45 − len(Pending)"与字面量 43
// 会给出互相矛盾的结论，而那正是"门禁变成橡皮图章"的形状。
//
// 欠账的销账史（每一轮都在同一提交里删行 + 落路由，这是 TestPendingEndpointsAreHonest
// 强制的形状）：
//
//	T-51 建账 5 条 → T-52 销 settings:write（4 条）→ T-44/T-45 销两条 knowledge 键（2 条）
//	→ T-49/T-50 销 performance:list（1 条）
func TestQA_T51GateNumbersAfterOneSettlement(t *testing.T) {
	if mechopsperm.KeyCount != 45 {
		t.Fatalf("KeyCount = %d, want 45（T-51 D-2 冻结的键面）", mechopsperm.KeyCount)
	}
	if got := len(mechopsperm.PendingEndpoints); got != 2 {
		t.Fatalf("PendingEndpoints = %d 条, want 2（settings:write 在 T-52、两条 knowledge 键在 T-44/T-45、performance:list 在 T-49/T-50 销账；PRD-001 §2.3.2 新增 orders:action 欠账）: %v",
			got, mechopsperm.PendingEndpoints)
	}
	if mechopsperm.PendingEndpointsMax != len(mechopsperm.PendingEndpoints) {
		t.Fatalf("PendingEndpointsMax = %d, len(PendingEndpoints) = %d：两者必须相等，否则上限失去意义",
			mechopsperm.PendingEndpointsMax, len(mechopsperm.PendingEndpoints))
	}
	if want := 43; mechopsperm.KeyCount-len(mechopsperm.PendingEndpoints) != want {
		t.Fatalf("45 − 2 = %d, want 43", mechopsperm.KeyCount-len(mechopsperm.PendingEndpoints))
	}
	// PRD-001 §2.3.2：`orders:action` 的端点（POST /orders/{id}/actions）已按
	// 裁决③下线（FR-404 是 P2/二期），键面冻结在 45，所以它必须**在欠账表里**
	// 被记名 —— 少这一行就等于"一个键既没路由也没记账"。
	if owner, ok := mechopsperm.PendingEndpoints["mechops:orders:action"]; !ok {
		t.Fatal("欠账表里少了 mechops:orders:action：它的端点已经删了，账必须记")
	} else if owner == "" {
		t.Fatal("mechops:orders:action 的欠账没有 owner：欠账必须记名")
	}
	// 销账的两面：settled 的键必须已从欠账表移除，且仍在键面里。
	for _, key := range []string{
		"mechops:settings:write",
		"mechops:knowledge:list",
		"mechops:knowledge:write",
		"mechops:performance:list",
	} {
		if _, still := mechopsperm.PendingEndpoints[key]; still {
			t.Fatalf("%s 还在欠账表里：它的端点已经落了，账没销", key)
		}
		if !mechopsperm.Has(key) {
			t.Fatalf("%s 不在 45 键面里：路由守卫会拒掉所有人", key)
		}
	}
	// 剩下的那一条必须是 T-26 后续 —— 不是"随便一条"。
	// （T-49/T-50 已把 performance:list 销掉：13 条绩效/报表路由都挂在它上面。）
	for _, key := range []string{"mechops:symptoms:write"} {
		if _, ok := mechopsperm.PendingEndpoints[key]; !ok {
			t.Fatalf("欠账表里缺 %s：剩下这一条是已知的、有 owner 的欠账", key)
		}
	}
	if _, ok := mechopsperm.PendingEndpoints["mechops:performance:list"]; ok {
		t.Fatal("performance:list 还在欠账表里：13 条绩效/报表路由已经落地（TestPendingEndpointsAreHonest 会红）")
	}
}
