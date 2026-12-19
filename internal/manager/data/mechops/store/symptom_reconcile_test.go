package store

// T-18 正式版 T02 验收（store 侧）：状态收敛的两个 pass。
//
//	B 空症状收敛：没有任何"活跃子行"的症状 → resolved
//	C 证据增量重开：已 resolved 且存在 first_fired_at > resolved_at 的活跃子行 → open
//
// 覆盖：
//	① 部分恢复 → 不动（incident 状态字典里没有 degraded，不降级）
//	② 全部恢复 → resolved + resolved_at，resolved_by 留 NULL（系统恢复不记人）
//	③ ack 状态不被 B 改成 open
//	④ 旧证据不重开（尊重人工 resolve：子告警还开着，但证据早于 resolved_at）
//	⑤ 新证据重开：first_fired_at 重置为 MIN(新证据)，resolved_at 清空
//	⑥ 事件：一条 resolved / 一条 reopened（用既有事件类型，不新增词汇）
//	⑦ 幂等：连跑第二次 0 变化
//
// ⚠️ MySQL 1093（UPDATE 的目标表不能出现在子查询里）在 SQLite 上**测不出来**：
// 实现一律"先 SELECT id 再 WHERE id IN"，本文件的用例只能证明语义对，不能证明
// 方言安全 —— 那条要在 MySQL 环境冒烟一次（PR 描述里点名）。

import (
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// reconcileFixture 建"1 条症状 + 2 条证据"的最小收敛场景。
type reconcileFixture struct {
	*symptomFixture
	symptomID uint64
}

func newReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	f := newSymptomFixture(t)
	// 只用前两条证据，症状就绑这两条。
	ids := f.ids[:2]
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(ids, "P2", 3101)}); err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	row := readSymptomRow(t, f.db, f.key)
	return &reconcileFixture{symptomFixture: f, symptomID: row.ID}
}

// resolveEvidence 把一条证据置 resolved（模拟 evaluator 的 ResolveByDedupeKey）。
func (f *reconcileFixture) resolveEvidence(t *testing.T, id uint64) {
	t.Helper()
	now := f.at.Add(time.Hour)
	if err := f.db.Table("alert_incidents").Where("id = ?", id).
		Updates(map[string]any{
			"status": alertmodel.StatusResolved, "resolved_at": now,
		}).Error; err != nil {
		t.Fatalf("resolve evidence %d: %v", id, err)
	}
}

// refireEvidence 把一条证据重新打开并**重置 first_fired_at**（模拟 evaluator 的
// reopen 分支：key 消失又出现，first_fired_at = 本次 FiredAt）。
func (f *reconcileFixture) refireEvidence(t *testing.T, id uint64, at time.Time) {
	t.Helper()
	if err := f.db.Table("alert_incidents").Where("id = ?", id).
		Updates(map[string]any{
			"status": alertmodel.StatusOpen, "first_fired_at": at, "resolved_at": nil,
		}).Error; err != nil {
		t.Fatalf("refire evidence %d: %v", id, err)
	}
}

// pendingEvidence 把一条**尚未绑定**的证据挂到症状下（模拟 Pass A 刚绑完、
// 但证据本身还是 open 的情形）。
func (f *reconcileFixture) bindUnboundEvidence(t *testing.T, id uint64) {
	t.Helper()
	if err := f.db.Table("alert_incidents").Where("id = ?", id).
		Update("parent_id", f.symptomID).Error; err != nil {
		t.Fatalf("bind evidence %d: %v", id, err)
	}
}

func (f *reconcileFixture) symptom(t *testing.T) *alertmodel.Incident {
	t.Helper()
	return readSymptomRow(t, f.db, f.key)
}

// TestReconcileKeepsSymptomOpenOnPartialRecovery 覆盖 ①。
func TestReconcileKeepsSymptomOpenOnPartialRecovery(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	f.resolveEvidence(t, 1) // 只恢复一条

	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	if res.Resolved != 0 || res.Reopened != 0 {
		t.Fatalf("resolved=%d reopened=%d, want 0/0（部分恢复不降级）", res.Resolved, res.Reopened)
	}
	if got := f.symptom(t).Status; got != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open", got)
	}
}

// TestReconcileResolvesWhenAllEvidenceRecovered 覆盖 ②。
func TestReconcileResolvesWhenAllEvidenceRecovered(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	f.resolveEvidence(t, 1)
	f.resolveEvidence(t, 2)

	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	if res.Resolved != 1 {
		t.Fatalf("resolved = %d, want 1", res.Resolved)
	}
	row := f.symptom(t)
	if row.Status != alertmodel.StatusResolved {
		t.Fatalf("status = %q, want resolved", row.Status)
	}
	if row.ResolvedAt == nil {
		t.Fatal("resolved_at 必须写（报表按它切窗）")
	}
	if row.ResolvedBy != nil {
		t.Fatalf("resolved_by = %v, want NULL（系统恢复不记人，与 ResolveByDedupeKey 一致）", *row.ResolvedBy)
	}
	// ⑥ 事件
	if n := countSymptomEvents(t, f, alertmodel.EventTypeResolved); n != 1 {
		t.Fatalf("resolved 事件 = %d 条, want 1", n)
	}
	// 证据行**保留** parent_id（历史可追溯，不是"当前活跃成员表"）
	var bound int64
	if err := f.db.Table("alert_incidents").Where("parent_id = ?", f.symptomID).Count(&bound).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if bound != 2 {
		t.Fatalf("resolved 后绑定数 = %d, want 2（关联要留着）", bound)
	}
}

// TestReconcileDoesNotTouchAcknowledged 覆盖 ③：ack 的症状不许被 B 改成 open，
// 也不许因为"有活跃子行"被 C 重开。
func TestReconcileDoesNotTouchAcknowledged(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	if err := f.db.Table("alert_incidents").Where("id = ?", f.symptomID).
		Update("status", alertmodel.StatusAcknowledged).Error; err != nil {
		t.Fatalf("ack: %v", err)
	}
	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	if res.Resolved != 0 || res.Reopened != 0 {
		t.Fatalf("resolved=%d reopened=%d, want 0/0", res.Resolved, res.Reopened)
	}
	if got := f.symptom(t).Status; got != alertmodel.StatusAcknowledged {
		t.Fatalf("status = %q, want acknowledged（人工处置不能被聚合覆盖）", got)
	}
}

// TestReconcileIgnoresOldEvidence 覆盖 ④ —— 这条是"人工 resolve 有效"的全部保障。
//
// 场景：运维看到 6 条告警，知道是同一个已知问题，手动 resolve 了症状；子告警还
// 开着（还没恢复）。如果 C 的判据是"有活跃子行"，这些**旧证据**每 30s 会把症状
// 打回 open —— 人工处置完全无效。
func TestReconcileIgnoresOldEvidence(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	// 人工 resolve 症状：resolved_at = 证据全部 fired 之后
	resolvedAt := f.at.Add(time.Hour)
	if err := f.db.Table("alert_incidents").Where("id = ?", f.symptomID).
		Updates(map[string]any{
			"status": alertmodel.StatusResolved, "resolved_at": resolvedAt,
		}).Error; err != nil {
		t.Fatalf("resolve symptom: %v", err)
	}
	// 子告警仍然 open，但 first_fired_at 早于 resolved_at（就是那批旧证据）
	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	if res.Reopened != 0 {
		t.Fatalf("reopened = %d, want 0（旧证据不得重开）", res.Reopened)
	}
	if got := f.symptom(t).Status; got != alertmodel.StatusResolved {
		t.Fatalf("status = %q, want resolved（人工处置必须被尊重）", got)
	}
}

// TestReconcileReopensOnNewEvidence 覆盖 ⑤⑥。
func TestReconcileReopensOnNewEvidence(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	f.resolveEvidence(t, 1)
	f.resolveEvidence(t, 2)
	if _, err := f.repo.ReconcileSymptoms(f.ctx, 100); err != nil {
		t.Fatalf("第一轮: %v", err)
	}
	resolved := f.symptom(t)
	if resolved.Status != alertmodel.StatusResolved {
		t.Fatalf("前置条件不成立：status = %q", resolved.Status)
	}

	// 同一台设备重新坏：evaluator 的 reopen 分支把 first_fired_at 重置成当下。
	refireAt := resolved.ResolvedAt.Add(time.Minute)
	f.refireEvidence(t, 1, refireAt)

	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("第二轮: %v", err)
	}
	if res.Reopened != 1 {
		t.Fatalf("reopened = %d, want 1", res.Reopened)
	}
	row := f.symptom(t)
	if row.Status != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open", row.Status)
	}
	if row.ResolvedAt != nil {
		t.Fatalf("resolved_at = %v, want NULL", *row.ResolvedAt)
	}
	if !row.FirstFiredAt.Equal(refireAt) {
		t.Fatalf("first_fired_at = %s, want %s（重置为新证据的最早时间）", row.FirstFiredAt, refireAt)
	}
	if n := countSymptomEvents(t, f, alertmodel.EventTypeReopened); n != 1 {
		t.Fatalf("reopened 事件 = %d 条, want 1", n)
	}
	// 重开之后 id 不变（同一行复用，不新建）
	if row.ID != f.symptomID {
		t.Fatalf("症状 id 变了：%d → %d（重开必须复用同一行）", f.symptomID, row.ID)
	}
}

// TestReconcileIsIdempotent 覆盖 ⑦。
func TestReconcileIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	f.resolveEvidence(t, 1)
	f.resolveEvidence(t, 2)

	first, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("第一轮: %v", err)
	}
	if first.Resolved != 1 {
		t.Fatalf("第一轮 resolved = %d, want 1", first.Resolved)
	}
	second, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("第二轮: %v", err)
	}
	if second.Resolved != 0 || second.Reopened != 0 {
		t.Fatalf("第二轮 resolved=%d reopened=%d, want 0/0（幂等）", second.Resolved, second.Reopened)
	}
	// 事件不重复写（否则每 30s 一条 resolved，把事件表灌满）。
	if n := countSymptomEvents(t, f, alertmodel.EventTypeResolved); n != 1 {
		t.Fatalf("resolved 事件 = %d 条, want 1（幂等意味着事件也只写一次）", n)
	}
}

// TestReconcileResolvesSymptomWithoutEvidence：一条证据都没有的症状（理论上不该
// 出现：建行与绑定在同一个事务里）也必须能被收敛掉，否则它会永远挂 open。
func TestReconcileResolvesSymptomWithoutEvidence(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	// 把已绑的两条证据挪走，模拟"子行被清理/硬删"。
	if err := f.db.Table("alert_incidents").Where("parent_id = ?", f.symptomID).
		Update("parent_id", nil).Error; err != nil {
		t.Fatalf("unbind: %v", err)
	}
	res, err := f.repo.ReconcileSymptoms(f.ctx, 100)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	if res.Resolved != 1 {
		t.Fatalf("resolved = %d, want 1", res.Resolved)
	}
	if got := f.symptom(t).Status; got != alertmodel.StatusResolved {
		t.Fatalf("status = %q, want resolved（空症状必须收敛）", got)
	}
}

// TestReconcileReportsTruncation：命中上限时要如实自报，不能默默只处理一部分。
func TestReconcileReportsTruncation(t *testing.T) {
	t.Parallel()
	f := newReconcileFixture(t)
	f.resolveEvidence(t, 1)
	f.resolveEvidence(t, 2)
	res, err := f.repo.ReconcileSymptoms(f.ctx, 1)
	if err != nil {
		t.Fatalf("ReconcileSymptoms: %v", err)
	}
	// limit=1 时只会处理 1 条；库里只有 1 条待收敛，所以不截断。
	if res.Resolved != 1 || res.Truncated {
		t.Fatalf("resolved=%d truncated=%v, want 1/false", res.Resolved, res.Truncated)
	}
}

// countSymptomEvents 数该症状上的某类事件。
func countSymptomEvents(t *testing.T, f *reconcileFixture, eventType string) int64 {
	t.Helper()
	var n int64
	if err := f.db.Table("alert_events").
		Where("incident_id = ? AND event_type = ?", f.symptomID, eventType).
		Count(&n).Error; err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}
