package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// retentionStatusStub 只用来满足 s.dep.Status != nil（GetRetentionStatus 的
// wired 判据需要「清理循环端口」存在，不调用它的方法）。
type retentionStatusStub struct{ StatusRepo }

// retentionTestRepo 实现 RetentionRepo 的完整测试替身：
//   - statusHistory 用于 P2-9 过期计数；
//   - archiveRows / lastArchiveQuery 用于 FR-905 归档查询。
type retentionTestRepo struct {
	faOverdue      int64
	labelOverdue   int64
	statusOverdue  int64
	statusCountHit int
	statusBefore   time.Time

	archiveRows      []*mechops.ArchiveRow
	lastArchiveQuery ArchiveQuery
	listArchiveErr   error
	countArchiveErr  error
}

func (r *retentionTestRepo) PruneFAStateHistory(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (r *retentionTestRepo) PruneAlertLabels(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (r *retentionTestRepo) CountFAStateHistoryBefore(context.Context, time.Time) (int64, error) {
	return r.faOverdue, nil
}
func (r *retentionTestRepo) CountAlertLabelsBefore(context.Context, time.Time) (int64, error) {
	return r.labelOverdue, nil
}
func (r *retentionTestRepo) CountStatusHistoryBefore(_ context.Context, before time.Time) (int64, error) {
	r.statusCountHit++
	r.statusBefore = before
	return r.statusOverdue, nil
}
func (r *retentionTestRepo) ListArchiveRows(_ context.Context, q ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	r.lastArchiveQuery = q
	if r.listArchiveErr != nil {
		return nil, 0, r.listArchiveErr
	}
	return r.archiveRows, int64(len(r.archiveRows)), nil
}
func (r *retentionTestRepo) CountArchiveRows(_ context.Context, q ArchiveQuery) (int64, error) {
	if r.countArchiveErr != nil {
		return 0, r.countArchiveErr
	}
	return int64(len(r.archiveRows)), nil
}

func TestRetentionStatusStatusHistoryWiredAndOverdueCounted(t *testing.T) {
	repo := &retentionTestRepo{faOverdue: 2, labelOverdue: 1, statusOverdue: 7}
	svc := New(Options{
		Status:    &retentionStatusStub{},
		Retention: repo,
	})
	ctx := context.Background()
	st, err := svc.GetRetentionStatus(ctx)
	if err != nil {
		t.Fatalf("GetRetentionStatus: %v", err)
	}
	row := tableRow(st, "mechops_status_history")
	if !row.Wired {
		t.Fatalf("status_history wired=false, want true（Status + Retention 都已装配）")
	}
	if !row.OverdueKnown || row.Overdue != 7 {
		t.Fatalf("status_history overdue=%d known=%v, want 7/true", row.Overdue, row.OverdueKnown)
	}
	if repo.statusCountHit != 1 {
		t.Fatalf("CountStatusHistoryBefore calls = %d, want 1", repo.statusCountHit)
	}
	// 保留期默认 90 天：count 的 cutoff 必须 ≈ now-90d。
	wantCutoff := time.Now().AddDate(0, 0, -row.RetentionDays)
	if diff := repo.statusBefore.Sub(wantCutoff); diff < -5*time.Second || diff > 5*time.Second {
		t.Fatalf("status cutoff = %v, want ≈ %v", repo.statusBefore, wantCutoff)
	}
	if row.LastPruned != 0 {
		t.Fatalf("status_history last_pruned = %d, want 0（由 CleanupOnce 的 PruneHistory 清理，不计入 RunRetentionPass）", row.LastPruned)
	}
	// 另两行保持既有 wire/count 语义。
	if fr := tableRow(st, "mechops_fa_state_history"); !fr.Wired || !fr.OverdueKnown || fr.Overdue != 2 {
		t.Fatalf("fa_state_history row = %+v, want wired/known/2", fr)
	}
	if lr := tableRow(st, "mechops_alert_labels"); !lr.Wired || !lr.OverdueKnown || lr.Overdue != 1 {
		t.Fatalf("alert_labels row = %+v, want wired/known/1", lr)
	}
}

func TestRetentionStatusStatusHistoryDisabledIsZeroAndKnown(t *testing.T) {
	settings := newRecordingSettings()
	settings.put("mechops_ops", "retention_status_history_days", "0")
	repo := &retentionTestRepo{statusOverdue: 99}
	svc := New(Options{
		Settings:  settings,
		Status:    &retentionStatusStub{},
		Retention: repo,
	})
	st, err := svc.GetRetentionStatus(context.Background())
	if err != nil {
		t.Fatalf("GetRetentionStatus: %v", err)
	}
	row := tableRow(st, "mechops_status_history")
	if row.Enabled {
		t.Fatalf("status_history enabled=true, want false（0 天 = 禁用）")
	}
	if !row.OverdueKnown || row.Overdue != 0 {
		t.Fatalf("disabled status_history overdue=%d known=%v, want 0/true", row.Overdue, row.OverdueKnown)
	}
	if repo.statusCountHit != 0 {
		t.Fatalf("disabled table still counted %d times, want 0", repo.statusCountHit)
	}
}

func TestRetentionStatusStatusHistoryUnwiredHonest(t *testing.T) {
	// 只装 Retention、没有 Status（清理循环端口）→ 如实 wired=false/known=false。
	repo := &retentionTestRepo{statusOverdue: 5}
	svc := New(Options{Retention: repo})
	st, err := svc.GetRetentionStatus(context.Background())
	if err != nil {
		t.Fatalf("GetRetentionStatus: %v", err)
	}
	row := tableRow(st, "mechops_status_history")
	if row.Wired || row.OverdueKnown {
		t.Fatalf("status_history wired=%v known=%v, want false/false（Status 未装配）", row.Wired, row.OverdueKnown)
	}
	if row.Overdue != 0 {
		t.Fatalf("unwired status_history overdue = %d, want 0", row.Overdue)
	}
	// 完全未装配：三行都不能声称测过。
	unwired, err := New(Options{}).GetRetentionStatus(context.Background())
	if err != nil {
		t.Fatalf("unwired status: %v", err)
	}
	for _, r := range unwired.Tables {
		if r.OverdueKnown || r.Wired {
			t.Fatalf("%s wired=%v known=%v, want false/false when unwired", r.Table, r.Wired, r.OverdueKnown)
		}
	}
}

func TestListRetentionArchiveValidatesAndReturnsRawPayload(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.Local)
	repo := &retentionTestRepo{archiveRows: []*mechops.ArchiveRow{
		{ID: 9, SourceTable: mechops.ArchiveSourceStatusHistory, SourceID: 101,
			Payload: `{"id":101,"to_status":"online"}`, ArchivedAt: at},
		{ID: 10, SourceTable: mechops.ArchiveSourceAlertLabels, SourceID: 202,
			Payload: `not-json`, ArchivedAt: at.Add(time.Hour)},
	}}
	svc := New(Options{Retention: repo})
	ctx := context.Background()

	page, err := svc.ListRetentionArchive(ctx, superScope(), ArchiveQuery{})
	if err != nil {
		t.Fatalf("ListRetentionArchive: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 || page.Page != 1 || page.PageSize != 20 {
		t.Fatalf("page = total %d items %d page %d size %d, want 2/2/1/20",
			page.Total, len(page.Items), page.Page, page.PageSize)
	}
	if repo.lastArchiveQuery.Page.Page != 1 || repo.lastArchiveQuery.Page.PageSize != 20 {
		t.Fatalf("store received page %+v, want 1/20", repo.lastArchiveQuery.Page)
	}
	// payload 必须是 JSON（RawMessage 原样嵌入对象），不是被转义的字符串。
	raw, err := json.Marshal(page.Items[0])
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal item: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(obj["payload"], &payload); err != nil {
		t.Fatalf("payload is not a JSON object: %s (%v)", obj["payload"], err)
	}
	if payload["id"] != float64(101) || payload["to_status"] != "online" {
		t.Fatalf("payload = %v, want decoded original row", payload)
	}
	// 坏 payload 不炸整页，退化为 {}。
	if string(page.Items[1].Payload) != "{}" {
		t.Fatalf("bad payload fallback = %s, want {}", page.Items[1].Payload)
	}

	// 分页钳制：默认 1/20，上限 100。
	if _, err := svc.ListRetentionArchive(ctx, superScope(), ArchiveQuery{Page: Page{Page: -1, PageSize: 500}}); err != nil {
		t.Fatalf("clamp call: %v", err)
	}
	if repo.lastArchiveQuery.Page.Page != 1 || repo.lastArchiveQuery.Page.PageSize != 100 {
		t.Fatalf("clamped page = %+v, want 1/100", repo.lastArchiveQuery.Page)
	}

	// 白名单校验：非法表名 / 时间倒置 → 400 invalid；合法表名透传。
	if _, err := svc.ListRetentionArchive(ctx, superScope(), ArchiveQuery{SourceTable: "mechops_resources"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("invalid table err = %v, want ErrInvalid", err)
	}
	from := at.Add(time.Hour)
	to := at
	if _, err := svc.ListRetentionArchive(ctx, superScope(), ArchiveQuery{From: &from, To: &to}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("inverted range err = %v, want ErrInvalid", err)
	}
	if _, err := svc.ListRetentionArchive(ctx, superScope(), ArchiveQuery{
		SourceTable: mechops.ArchiveSourceFAStateHistory, From: &to, To: &from,
	}); err != nil {
		t.Fatalf("valid query: %v", err)
	}
	if repo.lastArchiveQuery.SourceTable != mechops.ArchiveSourceFAStateHistory {
		t.Fatalf("source_table = %q, want forwarded", repo.lastArchiveQuery.SourceTable)
	}
}

func TestListRetentionArchiveNotWired(t *testing.T) {
	svc := New(Options{})
	if _, err := svc.ListRetentionArchive(context.Background(), superScope(), ArchiveQuery{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet", err)
	}
}
