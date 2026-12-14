package store

// QA 独立验证（严过关）：**重启回归** —— T-18 正式版最大的风险面（设计 R-1 / T04 验收 ⑤）。
//
// 为什么这条用例必须存在，而且必须**自己**走一遍 `seedEvaluatorState` 那条路：
//
//	ActiveIncidentsByPrefix 是 evaluator 重启后的种子，它的谓词是
//	`rule LIKE 'mechops!_%'` —— 症状行的 rule='mechops_symptom' 也匹配。
//	种子把 `mechops_symptom → {症状 dedupe key}` 灌进 lastFired；下一拍
//	EvaluateOnce 的 seen 由**模板命中**构造（模板里永远没有 mechops_symptom），
//	于是 resolveMissing 认为这些 key 都"消失"了 → 逐个
//	ResolveByDedupeKey(症状 key) → **进程每重启一次，全场 open 症状被静默
//	resolved**。日志里只有一条 resolved 事件，两周内几乎发现不了。
//
// 所以本文件的用例不是"读代码确认有过滤"，而是**跑一遍真实的评估循环**：
//
//	造 N 条 open/acknowledged 症状 + 1 条设备级 open 告警
//	  → RunEvaluatorLoop（真实路径：内嵌 seedEvaluatorState + 每拍 EvaluateOnce）
//	    → 断言 N 条症状的 status / resolved_at / first_fired_at / last_fired_at
//	      逐 id **一字不变**
//	    → 断言那条设备级告警**确实被 resolved**（正面对照：证明评估真的跑过，
//	      否则本用例在"评估根本没启动"的情况下也是绿的 —— 假绿）
//
// ⚠️ 正面对照是这条用例的命门：只断言"症状没变"证明不了过滤在起作用，
// 它同样能证明"评估没跑"。

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// vfMetric 是满足 biz.MetricPort 的空实现：本用例没有任何规则模板，
// 所以一次 Query 都不会发出来（真发出来也返回空序列）。
type vfMetric struct{}

func (vfMetric) Query(context.Context, string) ([]biz.MetricSeries, error) { return nil, nil }

func (vfMetric) QueryRange(context.Context, string, time.Time, time.Time, time.Duration) ([]biz.MetricSeries, error) {
	return nil, nil
}

// vfIncidentSnapshot 是一条告警"重启绝不能改"的字段快照（全部渲染成字符串，
// 避免 *time.Time / *uint64 直接比较指针地址造成的假红）。
type vfIncidentSnapshot struct {
	ID          uint64
	Status      string
	ResolvedAt  string
	FirstFired  string
	LastFired   string
	ResolvedBy  string
	ScopeType   string
	FailMessage string // 非空 = 这一行在快照时不存在
}

// vfSnapshotIncidents 直接读库（raw SQL），按 id 升序。
func vfSnapshotIncidents(t *testing.T, db *gorm.DB, ids []uint64) []vfIncidentSnapshot {
	t.Helper()
	var rows []struct {
		ID         uint64  `gorm:"column:id"`
		Status     string  `gorm:"column:status"`
		ResolvedAt *string `gorm:"column:resolved_at"`
		FirstFired *string `gorm:"column:first_fired_at"`
		LastFired  *string `gorm:"column:last_fired_at"`
		ResolvedBy *string `gorm:"column:resolved_by"`
		ScopeType  string  `gorm:"column:scope_type"`
	}
	if err := db.Raw(`SELECT id, status, resolved_at, first_fired_at, last_fired_at,
		resolved_by, COALESCE(scope_type,'') AS scope_type
		FROM alert_incidents WHERE id IN ? ORDER BY id`, ids).Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot incidents: %v", err)
	}
	byID := make(map[uint64]vfIncidentSnapshot, len(rows))
	for _, r := range rows {
		get := func(p *string) string {
			if p == nil {
				return "<NULL>"
			}
			return *p
		}
		byID[r.ID] = vfIncidentSnapshot{
			ID: r.ID, Status: r.Status, ResolvedAt: get(r.ResolvedAt),
			FirstFired: get(r.FirstFired), LastFired: get(r.LastFired),
			ResolvedBy: get(r.ResolvedBy), ScopeType: r.ScopeType,
		}
	}
	out := make([]vfIncidentSnapshot, 0, len(ids))
	for _, id := range ids {
		if snap, ok := byID[id]; ok {
			out = append(out, snap)
			continue
		}
		out = append(out, vfIncidentSnapshot{ID: id, FailMessage: "行在快照时不存在"})
	}
	return out
}

// vfWaitEvaluatorRuns 启动真实评估循环，等到**至少跑过一拍**后停掉它。
//
// 用 LastRunAt 作为"真的跑过"的凭据：只等墙钟会在"评估因端口未装配被 early
// return"时静默变成假绿。
func vfWaitEvaluatorRuns(t *testing.T, svc *biz.Service) biz.EvaluatorStats {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.RunEvaluatorLoop(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("RunEvaluatorLoop 没有响应 ctx.Done()")
		}
	}()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		stats := svc.EvaluatorStats()
		if !stats.LastRunAt.IsZero() {
			return stats
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("评估循环在 8s 内没有跑过任何一拍（LastRunAt 仍是零值）：重启回归无从判定")
	return biz.EvaluatorStats{}
}

// TestVerifyRestartSeedingDoesNotResolveSymptoms 是 R-1 的唯一防线。
func TestVerifyRestartSeedingDoesNotResolveSymptoms(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := vfBase()

	// 三条症状：open / open / acknowledged（种子把三种活跃状态都捞进去，
	// acknowledged 是最坏的一种 —— 运维已经接手了，被静默关掉没人会察觉）
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, base, alertmodel.StatusOpen)
	insertSymptomRow(t, db, 901, 13, biz.FaultFamilyServiceDown, base, alertmodel.StatusOpen)
	insertSymptomRow(t, db, 902, 14, biz.FaultFamilyPerformance, base, alertmodel.StatusAcknowledged)
	// 正面对照：一条设备级 open 告警（rule 以 mechops_ 开头、没有任何模板命中）
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, base)

	watched := []uint64{900, 901, 902}
	before := vfSnapshotIncidents(t, db, watched)

	svc := biz.New(biz.Options{
		Config:   biz.Config{RuleEvalSeconds: 1},
		Alerts:   repo,
		Symptoms: repo,
		Metrics:  vfMetric{},
	})
	stats := vfWaitEvaluatorRuns(t, svc)

	after := vfSnapshotIncidents(t, db, watched)
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("重启后症状 %d 被改动了（M1：ActiveIncidentsByPrefix 没排除 scope_type='fa'）：\n"+
				"before %+v\nafter  %+v", before[i].ID, before[i], after[i])
		}
	}

	// 逐字段点名（比对结构体相等失败时的可读版本也在这里兜一层）
	if after[0].Status != alertmodel.StatusOpen || after[1].Status != alertmodel.StatusOpen {
		t.Fatalf("open 症状被改状态：%q / %q", after[0].Status, after[1].Status)
	}
	if after[2].Status != alertmodel.StatusAcknowledged {
		t.Fatalf("acknowledged 症状被改状态：%q（人工接手的行最不该被系统动）", after[2].Status)
	}
	for _, s := range after {
		if s.ResolvedAt != "<NULL>" {
			t.Fatalf("症状 %d 的 resolved_at 从 NULL 变成了 %q：重启把全场症状静默关掉了",
				s.ID, s.ResolvedAt)
		}
		if s.ScopeType != biz.SymptomScopeTypeFA {
			t.Fatalf("症状 %d 的 scope_type 变成 %q", s.ID, s.ScopeType)
		}
	}

	// ★ 正面对照：设备级告警必须**确实**被 resolveMissing 关掉 —— 这证明
	// EvaluateOnce 真的跑了、resolveMissing 真的在工作。去掉这条，整个用例
	// 在"评估没启动"时也是绿的。
	device := vfSnapshotIncidents(t, db, []uint64{1})[0]
	if device.Status != alertmodel.StatusResolved {
		t.Fatalf("设备级告警 status = %q, want resolved：评估根本没跑，"+
			"本用例是假绿（症状没变 ≠ 过滤起作用）", device.Status)
	}
	if stats.Resolved != 1 {
		t.Fatalf("EvaluatorStats.Resolved = %d, want 1（正面对照：只该关掉那条设备告警）",
			stats.Resolved)
	}
}

// TestVerifyRestartSeedSkipsSymptomsButKeepsDeviceRows 是同一个风险面的**读侧**
// 断言（不依赖 evaluator 的状态机，直接看种子的行集合）。
//
// 与上面那条互补：上面证明"结果没坏"，这条证明"手段对"——
// 种子必须仍然包含设备级告警（否则设备告警的重启防重放会失效），且不含症状。
func TestVerifyRestartSeedSkipsSymptomsButKeepsDeviceRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	base := vfBase()

	// 设备级：open / acknowledged / resolved 各一条（只有前两条该进种子）
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, base)
	insertShadowIncident(t, db, 2, "mechops_camera_offline", ptrU64(12),
		biz.FaultFamilyUnreachable, base)
	if err := db.Table("alert_incidents").Where("id = ?", 2).
		Update("status", alertmodel.StatusAcknowledged).Error; err != nil {
		t.Fatalf("ack incident 2: %v", err)
	}
	insertShadowIncident(t, db, 3, "mechops_service_down", ptrU64(12),
		biz.FaultFamilyServiceDown, base)
	if err := db.Table("alert_incidents").Where("id = ?", 3).
		Updates(map[string]any{"status": alertmodel.StatusResolved, "resolved_at": time.Now()}).Error; err != nil {
		t.Fatalf("resolve incident 3: %v", err)
	}
	// 症状：open + acknowledged（都不该进种子）
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, base, alertmodel.StatusOpen)
	insertSymptomRow(t, db, 901, 13, biz.FaultFamilyServiceDown, base, alertmodel.StatusAcknowledged)

	rows, err := repo.ActiveIncidentsByPrefix(context.Background())
	if err != nil {
		t.Fatalf("ActiveIncidentsByPrefix: %v", err)
	}
	got := map[uint64]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	if !got[1] || !got[2] {
		t.Fatalf("种子丢了设备级告警（got=%v）：重启后会把它们重新 fire 一遍", got)
	}
	if got[3] {
		t.Fatal("种子捞进了 resolved 的设备告警")
	}
	if got[900] || got[901] {
		t.Fatalf("种子捞进了症状行（got=%v）：这些 key 下一拍就会被 resolveMissing 关掉", got)
	}
	if len(rows) != 2 {
		t.Fatalf("种子 = %d 行, want 2（id=1,2）", len(rows))
	}
}

// vfIDsOf 是断言消息用的 id 列表。
func vfIDsOf(rows []*biz.IncidentRow) string {
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return fmt.Sprintf("%v", ids)
}
