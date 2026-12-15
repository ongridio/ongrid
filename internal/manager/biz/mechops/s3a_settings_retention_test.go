package mechops

// T-52 / T-53 的测试替身与验收用例。
//
// 替身分三类，各自只回答一个问题：
//
//	recordingSettings   写进去的值能不能被下一次读看到（热更新 30s 生效）
//	fakeRetentionRepo   三张表的清理是不是分批、每批多少、间隔多久
//	fakeNotifyProbe     "通知可达"是 sent>0 还是 not_wired

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// SettingsPort 的三处补齐（接口在 T-52 加了 Set）
// ---------------------------------------------------------------------------

// Set 让 s0 的 fakeSettings 继续满足端口。
//
// 不改那个文件里的其它部分：它的两个旋钮（未配置 / 查不了）是 T-30 的验收
// 依据，"查不了"必须继续能注入到**读**上，但**写**不该被同一个 err 挡住 ——
// 一个"读不了也写不了"的库在现实里不存在，用同一个 err 会让"写失败了"与
// "读不到了"在测试里无法区分。
func (f *fakeSettings) Set(_ context.Context, category, key, value string, _ bool) error {
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[category+"|"+key] = value
	return nil
}

// Set 让 order_cost_e2e 的 brokenSettings（"settings 彻底拿不到"）继续满足端口。
func (b *brokenSettings) Set(_ context.Context, _, _, _ string, _ bool) error {
	b.calls++
	return fmt.Errorf("settings store unavailable")
}

// ---------------------------------------------------------------------------
// recordingSettings 是 T-52 热更新的主替身
// ---------------------------------------------------------------------------

// recordingSettings 只做一件事：把写入的值存下来，让下一次 Get 读得到，
// 并记录写入次数（"保存一次只写一次"也是一个断言）。
type recordingSettings struct {
	mu      sync.Mutex
	values  map[string]string
	setErr  error
	getErr  error
	sets    []string
	getCall int
}

func newRecordingSettings() *recordingSettings {
	return &recordingSettings{values: map[string]string{}}
}

func (r *recordingSettings) Get(_ context.Context, category, key string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getCall++
	if r.getErr != nil {
		return "", false, r.getErr
	}
	v, ok := r.values[category+"|"+key]
	return v, ok, nil
}

func (r *recordingSettings) Set(_ context.Context, category, key, value string, _ bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.setErr != nil {
		return r.setErr
	}
	r.values[category+"|"+key] = value
	r.sets = append(r.sets, category+"|"+key)
	return nil
}

// put 直接写一行（模拟"另一个进程改了配置"）。
func (r *recordingSettings) put(category, key, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.values[category+"|"+key] = value
}

// SetCount 返回写入次数。
func (r *recordingSettings) SetCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sets)
}

// ---------------------------------------------------------------------------
// fakeRetentionRepo：分批 + 过期计数的替身
// ---------------------------------------------------------------------------

// retentionRow 是一行"有时间的、可被清理的"数据。
type retentionRow struct{ at time.Time }

// fakeRetentionRepo 用切片模拟两张表。
//
// 它**如实实现 limit**：调用方给多少上限就最多删多少行。测试正是靠这一点
// 检查"每批 ≤5000"——如果替身不截断，分批逻辑就永远测不出来（每批都是全删，
// 一轮退出，PerBatch 只有一项）。
type fakeRetentionRepo struct {
	mu     sync.Mutex
	fa     []retentionRow
	labels []retentionRow
	// status 模拟 mechops_status_history 的过期行（P2-9 计数用）。
	status []retentionRow
	// archiveRows 是归档查询的替身数据（FR-905）。
	archiveRows []*mechops.ArchiveRow
	// delay 让每次删除耗时接近真实（用来验证"删完一批之后**还要**停"）。
	delay time.Duration
	// calls 记下每次调用拿到的 limit，供"上限是 5000"直接断言。
	faLimits    []int
	labelLimits []int
	faErr       error
	labelErr    error
	countErr    error
}

func (f *fakeRetentionRepo) prune(rows []retentionRow, before time.Time, limit int) ([]retentionRow, int64) {
	if limit <= 0 {
		return rows, 0
	}
	kept := make([]retentionRow, 0, len(rows))
	removed := int64(0)
	// 按时间升序删：与 store 的 `ORDER BY id ASC LIMIT ?` 同构（先删最老的）。
	sorted := append([]retentionRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].at.Before(sorted[j].at) })
	dropped := make(map[time.Time]int, limit)
	for _, r := range sorted {
		if removed >= int64(limit) {
			break
		}
		if r.at.Before(before) {
			dropped[r.at]++
			removed++
		}
	}
	for _, r := range rows {
		if dropped[r.at] > 0 {
			dropped[r.at]--
			continue
		}
		kept = append(kept, r)
	}
	return kept, removed
}

func (f *fakeRetentionRepo) PruneFAStateHistory(_ context.Context, before time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faLimits = append(f.faLimits, limit)
	if f.faErr != nil {
		return 0, f.faErr
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	kept, n := f.prune(f.fa, before, limit)
	f.fa = kept
	return n, nil
}

func (f *fakeRetentionRepo) PruneAlertLabels(_ context.Context, before time.Time, limit int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.labelLimits = append(f.labelLimits, limit)
	if f.labelErr != nil {
		return 0, f.labelErr
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	kept, n := f.prune(f.labels, before, limit)
	f.labels = kept
	return n, nil
}

func (f *fakeRetentionRepo) CountFAStateHistoryBefore(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	var n int64
	for _, r := range f.fa {
		if r.at.Before(before) {
			n++
		}
	}
	return n, nil
}

func (f *fakeRetentionRepo) CountAlertLabelsBefore(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	var n int64
	for _, r := range f.labels {
		if r.at.Before(before) {
			n++
		}
	}
	return n, nil
}

func (f *fakeRetentionRepo) CountStatusHistoryBefore(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	var n int64
	for _, r := range f.status {
		if r.at.Before(before) {
			n++
		}
	}
	return n, nil
}

func (f *fakeRetentionRepo) ListArchiveRows(_ context.Context, q ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matched []*mechops.ArchiveRow
	for _, r := range f.archiveRows {
		if q.SourceTable != "" && r.SourceTable != q.SourceTable {
			continue
		}
		if q.From != nil && r.ArchivedAt.Before(*q.From) {
			continue
		}
		if q.To != nil && r.ArchivedAt.After(*q.To) {
			continue
		}
		matched = append(matched, r)
	}
	total := int64(len(matched))
	return matched, total, nil
}

func (f *fakeRetentionRepo) CountArchiveRows(_ context.Context, q ArchiveQuery) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, r := range f.archiveRows {
		if q.SourceTable != "" && r.SourceTable != q.SourceTable {
			continue
		}
		if q.From != nil && r.ArchivedAt.Before(*q.From) {
			continue
		}
		if q.To != nil && r.ArchivedAt.After(*q.To) {
			continue
		}
		n++
	}
	return n, nil
}

// faCount / labelCount 读剩余行数。
func (f *fakeRetentionRepo) faCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fa)
}

func (f *fakeRetentionRepo) labelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.labels)
}

// ---------------------------------------------------------------------------
// fakeNotifyProbe
// ---------------------------------------------------------------------------

type fakeNotifyProbe struct {
	channels []NotifyChannelRow
	sent     int
	failed   int
	// err 非空 = 端口"装配了但发送报错"（与"没装配"必须可区分）。
	err     error
	listErr error
	lastIn  NotifyProbeInput
	probes  int
}

func (f *fakeNotifyProbe) ListEnabledNotifyChannels(_ context.Context) ([]NotifyChannelRow, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.channels, nil
}

func (f *fakeNotifyProbe) Probe(_ context.Context, in NotifyProbeInput) (NotifyResult, error) {
	f.probes++
	f.lastIn = in
	if f.err != nil {
		return NotifyResult{}, f.err
	}
	return NotifyResult{Sent: f.sent, Failed: f.failed}, nil
}

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// TestOpsSettingsHotReloadTakesEffectWithinThirtySeconds 钉住 T-52 的第一条验收：
// **功能开关 30s 生效**。
//
// 断言的是语义而不是时钟：TTL 之内读到旧值（说明没在读 DB，热路径不会被
// settings 表拖住），TTL 之后读到新值（说明"生效"），且默认 TTL 就是 30s
// （验收原文的数字）。
func TestOpsSettingsHotReloadTakesEffectWithinThirtySeconds(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	// 测试把 TTL 压到 40ms（S-12 的时间压缩旋钮），生产恒为 30s。
	svc := New(Options{
		Settings: store,
		Tuning:   TuningConfig{OpsSettingsTTL: 40 * time.Millisecond},
	})

	if got := svc.OpsSettings(ctx); !got.NotificationsEnabled {
		t.Fatal("未配置时通知开关应为开（T-52 之前的行为就是有渠道就发）")
	}

	// ① TTL 之内：改了配置也**不该**立刻看到（快照还活着，读到的仍是旧值 true）。
	// 这一条防的是"每次决策都读 DB"——那种实现会让告警分发的 p99 绑在
	// system_settings 上（而它恰好是运维最常改的表）。
	store.put("mechops_ops", "notifications_enabled", "false")
	if got := svc.OpsSettings(ctx); !got.NotificationsEnabled {
		t.Fatal("TTL 之内读到了新值：说明每次都在读 DB（热路径会被 settings 表拖住）")
	}

	// ② TTL 之后：必须看到新值。
	time.Sleep(60 * time.Millisecond)
	got := svc.OpsSettings(ctx)
	if got.NotificationsEnabled {
		t.Fatal("TTL 之后仍是旧值：功能开关没有热更新，运维改了配置只能重启")
	}
	if got.Sources["notifications_enabled"] != "db" {
		t.Fatalf("source = %q, want db（页面靠它显示'库里的行在不在'）",
			got.Sources["notifications_enabled"])
	}

	// ③ 默认 TTL 就是验收原文的 30 秒。
	if DefaultOpsSettingsTTL != 30*time.Second {
		t.Fatalf("DefaultOpsSettingsTTL = %v, want 30s（T-52 验收：30s 生效）", DefaultOpsSettingsTTL)
	}
	if prod := New(Options{Settings: store}); prod.opsTTL != 30*time.Second {
		t.Fatalf("生产默认 TTL = %v, want 30s", prod.opsTTL)
	}
}

// TestUpdateOpsSettingsIsVisibleImmediately 钉住"保存即生效"：
// 走写端点的改动**不等** TTL，下一次读就是新值（否则运维会以为保存没生效）。
func TestUpdateOpsSettingsIsVisibleImmediately(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	svc := New(Options{Settings: store}) // 生产 TTL 30s

	if _, err := svc.GetOpsSettings(ctx); err != nil { // 先把快照填上
		t.Fatalf("get: %v", err)
	}
	off := false
	changes, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotificationsEnabled: &off})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(changes) != 1 || changes[0].Key != "notifications_enabled" ||
		changes[0].Previous != "true" || changes[0].Value != "false" {
		t.Fatalf("changes = %+v, want 一条 notifications_enabled true→false（审计要记改前/改后）", changes)
	}
	if got := svc.OpsSettings(ctx); got.NotificationsEnabled {
		t.Fatal("保存之后仍读到旧值：写端点必须立刻失效热更新快照")
	}
	if store.SetCount() != 1 {
		t.Fatalf("Set 次数 = %d, want 1（一次保存只写一个键）", store.SetCount())
	}
}

// TestUpdateOpsSettingsValidates 钉住三处校验：0 合法（禁用）、负数非法、
// 非法级别非法、空 patch 非法。
func TestUpdateOpsSettingsValidates(t *testing.T) {
	ctx := context.Background()
	svc := New(Options{Settings: newRecordingSettings()})

	zero := 0
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{RetentionAlertLabelsDays: &zero}); err != nil {
		t.Fatalf("0 天（= 完全禁用清理）必须被接受，got %v", err)
	}
	neg := -1
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{RetentionAlertLabelsDays: &neg}); err == nil {
		t.Fatal("负数天必须被拒绝：把 -1 当成 0 会让一个手滑的负号变成'停止清理'")
	}
	bad := "severe"
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{NotifyMinSeverity: &bad}); err == nil {
		t.Fatal("未知级别必须被拒绝（否则每个消费方都要再写一遍别名映射）")
	}
	if _, err := svc.UpdateOpsSettings(ctx, OpsSettingsPatch{}); err == nil {
		t.Fatal("空 patch 必须 400：空保存通常是前端把表单弄丢了，回 200 会把它藏起来")
	}
	// 端口没装配 → 501，不是静默成功。
	if _, err := New(Options{}).UpdateOpsSettings(ctx, OpsSettingsPatch{NotificationsEnabled: &zero2true}); err == nil {
		t.Fatal("settings 未装配时必须报 not-wired（501），不能假装写成功")
	}
}

var zero2true = true

// TestRetentionDisabledByZero 钉住 T-53 的"保留期 <= 0 完全禁用清理"
// （对齐 biz/audit.RunRetention 的既有语义：运维可能用外部归档代替）。
func TestRetentionDisabledByZero(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	repo := &fakeRetentionRepo{
		fa:     []retentionRow{{at: time.Now().AddDate(-1, 0, 0)}},
		labels: []retentionRow{{at: time.Now().AddDate(-2, 0, 0)}},
	}
	svc := New(Options{Settings: store, Retention: repo})
	store.put("mechops_ops", "retention_fa_state_history_days", "0")
	store.put("mechops_ops", "retention_alert_labels_days", "0")

	res, err := svc.RunRetentionPass(ctx)
	if err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if res.PrunedFAStateHistory != 0 || res.PrunedAlertLabels != 0 {
		t.Fatalf("保留期 0 时不应删任何行，got %+v", res)
	}
	if res.Skipped["mechops_fa_state_history"] != "disabled" ||
		res.Skipped["mechops_alert_labels"] != "disabled" {
		t.Fatalf("skipped = %v, want 两张表都记 disabled（'' 与'禁用'必须能区分）", res.Skipped)
	}
	if repo.faCount() != 1 || repo.labelCount() != 1 {
		t.Fatalf("禁用清理之后行数变了：fa=%d labels=%d", repo.faCount(), repo.labelCount())
	}
	if len(repo.faLimits) != 0 || len(repo.labelLimits) != 0 {
		t.Fatal("禁用的表不该被调用哪怕一次（连'删 0 行'都不该发）")
	}
}

// TestRetentionBatchesAndPace 钉住 T-53 的两条硬指标：
//
//	每批 ≤5,000 行；批间 ≥200ms。
//
// 并且**删到底**：7,000 行必须分 5,000 + 2,000 两批删完（不是"删一批就走"）。
func TestRetentionBatchesAndPace(t *testing.T) {
	ctx := context.Background()
	old := time.Now().AddDate(-2, 0, 0)
	rows := make([]retentionRow, 0, 7000)
	for i := 0; i < 7000; i++ {
		rows = append(rows, retentionRow{at: old.Add(time.Duration(i) * time.Minute)})
	}
	repo := &fakeRetentionRepo{fa: rows}
	svc := New(Options{Retention: repo}) // 未配置 settings → 默认 180 天

	started := time.Now()
	res, err := svc.RunRetentionPass(ctx)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if res.PrunedFAStateHistory != 7000 {
		t.Fatalf("删了 %d 行, want 7000（必须删到底，不是删一批就走）", res.PrunedFAStateHistory)
	}
	if repo.faCount() != 0 {
		t.Fatalf("还剩 %d 行过期数据", repo.faCount())
	}
	// ① 每批上限 ≤5000，且常量本身就是 5000。
	if retentionBatchCeiling > 5000 {
		t.Fatalf("retentionBatchCeiling = %d, 验收要求 ≤5000", retentionBatchCeiling)
	}
	for _, limit := range repo.faLimits {
		if limit > 5000 {
			t.Fatalf("某一次 prune 的 limit = %d, 验收要求 ≤5000", limit)
		}
	}
	if len(repo.faLimits) < 2 {
		t.Fatalf("7000 行只发起了 %d 批：分批没生效（一次全删会锁库）", len(repo.faLimits))
	}
	// ② 批间节奏 ≥200ms。
	if retentionPace < 200*time.Millisecond {
		t.Fatalf("retentionPace = %v, 验收要求 ≥200ms", retentionPace)
	}
	// 两批之间至少停过一次 → 总耗时不少于一个 pace。
	if elapsed < retentionPace {
		t.Fatalf("整个 pass 只用了 %v（< pace %v）：批间没有停顿", elapsed, retentionPace)
	}
	// ③ 每批的实际行数都不超过上限（PerBatch 是给验收看的证据）。
	for _, n := range res.LastPerBatch {
		if n > int64(retentionBatchCeiling) {
			t.Fatalf("某一批删了 %d 行, 超过上限 %d", n, retentionBatchCeiling)
		}
	}
}

// TestRetentionThreePeriodsAreIndependent 钉住"三个保留期各自可配"。
//
// 同一个服务上把三张表配成 30 / 180 / 365 天，构造"三张表都有 100 天前的行"，
// 只有 30 天那张该被删 —— 一个共用保留期的实现会在这里露馅。
func TestRetentionThreePeriodsAreIndependent(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	hundredDaysAgo := time.Now().AddDate(0, 0, -100)
	repo := &fakeRetentionRepo{
		fa:     []retentionRow{{at: hundredDaysAgo}},
		labels: []retentionRow{{at: hundredDaysAgo}},
	}
	svc := New(Options{Settings: store, Retention: repo})
	store.put("mechops_ops", "retention_fa_state_history_days", "30")
	store.put("mechops_ops", "retention_alert_labels_days", "365")

	res, err := svc.RunRetentionPass(ctx)
	if err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if res.PrunedFAStateHistory != 1 {
		t.Fatalf("30 天保留期下 100 天前的流水应被删，got %d", res.PrunedFAStateHistory)
	}
	if res.PrunedAlertLabels != 0 {
		t.Fatalf("365 天保留期下 100 天前的标注不该被删，got %d", res.PrunedAlertLabels)
	}
	if repo.faCount() != 0 || repo.labelCount() != 1 {
		t.Fatalf("剩余行数 fa=%d labels=%d, want 0 / 1", repo.faCount(), repo.labelCount())
	}
}

// TestRetentionStatusProvesOverdueIsZero 钉住验收原文"清理后过期数据为 0"
// 的可观测口径：清完之后回头数一遍，三张可测的表都必须是 0 且"测过了"。
func TestRetentionStatusProvesOverdueIsZero(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	old := time.Now().AddDate(-2, 0, 0)
	repo := &fakeRetentionRepo{
		fa:     []retentionRow{{at: old}, {at: old}},
		labels: []retentionRow{{at: old}},
	}
	svc := New(Options{Settings: store, Retention: repo})

	before, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if got := overdueOf(before, "mechops_fa_state_history"); got != 2 {
		t.Fatalf("清理前过期流水 = %d, want 2（这条断言证明计数真的在数）", got)
	}

	if _, err := svc.RunRetentionPass(ctx); err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	after, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, table := range []string{"mechops_fa_state_history", "mechops_alert_labels"} {
		row := tableRow(after, table)
		if !row.OverdueKnown {
			t.Fatalf("%s 的过期计数未知：OverdueKnown=false 不能当成 0", table)
		}
		if row.Overdue != 0 {
			t.Fatalf("%s 清理后仍有过期数据 %d 行", table, row.Overdue)
		}
		if row.LastPruned == 0 {
			t.Fatalf("%s 的 LastPruned = 0：sweep 的账没记上", table)
		}
	}
	if after.SweepAt == nil {
		t.Fatal("SweepAt 为空：页面无法回答'上次清理是什么时候'")
	}
	// 状态流水没有计数端口（T-53 不改它的删除路径），必须**如实说没测**，
	// 而不是给一个假的 0。
	if row := tableRow(after, "mechops_status_history"); row.OverdueKnown {
		t.Fatal("mechops_status_history 不该声称自己测过（没有计数端口）")
	}
}

func tableRow(st *RetentionStatus, table string) RetentionTable {
	for _, row := range st.Tables {
		if row.Table == table {
			return row
		}
	}
	return RetentionTable{}
}

func overdueOf(st *RetentionStatus, table string) int64 { return tableRow(st, table).Overdue }

// TestRetentionNotWiredIsSkippedNotFaked 钉住"端口没装配 ≠ 删了 0 行"。
func TestRetentionNotWiredIsSkippedNotFaked(t *testing.T) {
	ctx := context.Background()
	svc := New(Options{}) // 没有 Retention
	res, err := svc.RunRetentionPass(ctx)
	if err != nil {
		t.Fatalf("未装配时不该报错（后台任务没有 HTTP 调用方去收 501）: %v", err)
	}
	if res.Skipped["mechops_fa_state_history"] != "not_wired" {
		t.Fatalf("skipped = %v, want not_wired", res.Skipped)
	}
	if err := svc.requireRetention(); err == nil {
		t.Fatal("requireRetention 必须报 not-wired（端点用 501 如实说没装配）")
	}
}

// TestNotificationSwitchGatesDispatch 钉住"通知总开关真的挡住投递"，
// 且**不**影响 incident 本身（关通知 ≠ 关告警）。
func TestNotificationSwitchGatesDispatch(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	probe := &fakeNotifyProbe{}
	svc := New(Options{Settings: store, Notify: &countingNotify{}, NotifyProbe: probe})

	// 未配置 → 开 → 会调 Notify。
	n := &countingNotify{}
	svc.dep.Notify = n
	svc.notifyIncident(ctx, &IncidentRow{ID: 7, Severity: "critical", Rule: "mechops_x"}, 0)
	if n.calls != 1 {
		t.Fatalf("未配置开关时 notify 调用 %d 次, want 1", n.calls)
	}

	// 关掉 → 一次都不该调。
	store.put("mechops_ops", "notifications_enabled", "false")
	svc.InvalidateOpsSettings()
	svc.notifyIncident(ctx, &IncidentRow{ID: 8, Severity: "critical", Rule: "mechops_x"}, 0)
	if n.calls != 1 {
		t.Fatalf("开关关闭后仍调用了 notify（%d 次）：运维会以为告警停了", n.calls)
	}
}

// TestNotificationSeverityFloor 钉住级别下限（"凌晨三点被 warning 吵醒"）。
func TestNotificationSeverityFloor(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	store.put("mechops_ops", "notify_min_severity", "critical")
	n := &countingNotify{}
	svc := New(Options{Settings: store, Notify: n})

	svc.notifyIncident(ctx, &IncidentRow{ID: 1, Severity: "warning", Rule: "mechops_x"}, 0)
	if n.calls != 0 {
		t.Fatalf("warning 低于 critical 下限，不该投递（got %d）", n.calls)
	}
	svc.notifyIncident(ctx, &IncidentRow{ID: 2, Severity: "critical", Rule: "mechops_x"}, 0)
	if n.calls != 1 {
		t.Fatalf("critical 应投递（got %d）", n.calls)
	}
	// 未知级别 fail-closed：不投递。
	svc.notifyIncident(ctx, &IncidentRow{ID: 3, Severity: "sev1", Rule: "mechops_x"}, 0)
	if n.calls != 1 {
		t.Fatalf("未知级别必须按'低于下限'处理（fail-closed），got %d", n.calls)
	}
}

// TestTestNotificationDoesNotRequireSwitch 钉住"测试发送不受总开关约束"：
// 开关关着还发不出测试消息，就永远没法在真正打开之前验证渠道。
func TestTestNotificationDoesNotRequireSwitch(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	store.put("mechops_ops", "notifications_enabled", "false")
	probe := &fakeNotifyProbe{sent: 2, channels: []NotifyChannelRow{{ID: 1, Name: "企微"}}}
	svc := New(Options{Settings: store, NotifyProbe: probe})

	res, err := svc.SendTestNotification(ctx, NotifyProbeInput{})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if res.Sent != 2 {
		t.Fatalf("sent = %d, want 2", res.Sent)
	}
	if res.NotificationsEnabled {
		t.Fatal("返回体必须如实报告'总开关当前是关的'（否则运维以为生产告警也在发）")
	}
	if len(res.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(res.Channels))
	}
	// 未装配 → 501，不是 sent=0（sent=0 看起来像"渠道全挂了"）。
	if _, err := New(Options{}).SendTestNotification(ctx, NotifyProbeInput{}); err == nil {
		t.Fatal("未装配必须 501 not-wired")
	}
}

// TestOpsSettingsViewExposesSourcesAndTTL 钉住页面要的三个事实：
// 生效值、来源、热更新延迟（30s 由后端给出，前端不写死）。
func TestOpsSettingsViewExposesSourcesAndTTL(t *testing.T) {
	ctx := context.Background()
	store := newRecordingSettings()
	store.put("mechops_ops", "retention_fa_state_history_days", "120")
	channels := []NotifyChannelRow{{ID: 3, Name: "邮件"}}
	svc := New(Options{Settings: store, NotifyProbe: &fakeNotifyProbe{channels: channels}})

	view, err := svc.GetOpsSettings(ctx)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !view.Wired {
		t.Fatal("Wired 必须为 true（端口装配了）")
	}
	if view.RefreshWithinSeconds != 30 {
		t.Fatalf("RefreshWithinSeconds = %d, want 30", view.RefreshWithinSeconds)
	}
	if !view.Notify.ChannelsWired || len(view.Notify.Channels) != 1 {
		t.Fatalf("渠道块 = %+v, want 1 个渠道且 wired", view.Notify)
	}
	byKey := map[string]OpsSettingItem{}
	for _, item := range view.Items {
		byKey[item.Key] = item
	}
	fa := byKey["retention_fa_state_history_days"]
	if fa.Value != "120" || fa.Source != "db" {
		t.Fatalf("流水保留期 = %+v, want value=120 source=db", fa)
	}
	// 未配置的项必须是 default 来源，值是代码默认值（不是空串）。
	sev := byKey["notify_min_severity"]
	if sev.Source != "default" {
		t.Fatalf("未配置的级别下限 source = %q, want default", sev.Source)
	}
	labels := byKey["retention_alert_labels_days"]
	if labels.Value != strconv.Itoa(365) {
		t.Fatalf("标注保留期默认 = %q, want 365（验收定 1 年）", labels.Value)
	}
	// 五项都在（页面直接渲染 items，少一项就是少一个控件）。
	if len(view.Items) != 5 {
		t.Fatalf("items = %d, want 5", len(view.Items))
	}
}

// countingNotify counts Notify calls without touching the incident store.
type countingNotify struct{ calls int }

func (c *countingNotify) Notify(_ context.Context, _ NotifyRequest) (NotifyResult, error) {
	c.calls++
	return NotifyResult{Sent: 1}, nil
}
