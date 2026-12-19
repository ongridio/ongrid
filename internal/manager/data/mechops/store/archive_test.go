package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func migrateArchiveDB(t *testing.T) *Repo {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(db)
}

func archivedRows(t *testing.T, repo *Repo, table string) []*mechops.ArchiveRow {
	t.Helper()
	rows, _, err := repo.ListArchiveRows(context.Background(), biz.ArchiveQuery{
		SourceTable: table,
		Page:        biz.Page{Page: 1, PageSize: 100},
	})
	if err != nil {
		t.Fatalf("list archive rows: %v", err)
	}
	return rows
}

func TestPruneFAStateHistoryArchivesBeforeDelete(t *testing.T) {
	t.Parallel()
	repo := migrateArchiveDB(t)
	ctx := context.Background()
	now := time.Now()
	oldAt := now.Add(-200 * 24 * time.Hour)

	ids := make([]uint64, 0, 3)
	for i := 0; i < 3; i++ {
		row := &mechops.FaStateHistory{
			FunctionalAssetID: 42, FaCode: "FA-ARCH", FromState: "normal",
			ToState: "down", Reason: "member_unavailable", Score: 1.5,
			OccurredAt: oldAt.Add(time.Duration(i) * time.Minute),
		}
		if err := repo.AppendFAStateHistory(ctx, row); err != nil {
			t.Fatalf("seed old fa history: %v", err)
		}
		ids = append(ids, row.ID)
	}
	fresh := &mechops.FaStateHistory{
		FunctionalAssetID: 42, FaCode: "FA-ARCH", ToState: "normal", OccurredAt: now,
	}
	if err := repo.AppendFAStateHistory(ctx, fresh); err != nil {
		t.Fatalf("seed fresh fa history: %v", err)
	}

	cutoff := now.Add(-180 * 24 * time.Hour)
	n, err := repo.PruneFAStateHistory(ctx, cutoff, 2)
	if err != nil || n != 2 {
		t.Fatalf("first prune = (%d, %v), want (2, nil)", n, err)
	}

	archived := archivedRows(t, repo, mechops.ArchiveSourceFAStateHistory)
	if len(archived) != 2 {
		t.Fatalf("archive rows after first prune = %d, want 2", len(archived))
	}
	// 按 id asc 删，归档的应是前两条；列表按 archived_at desc, id desc，所以
	// 这里按 source_id 建映射再逐条校验（不依赖同毫秒归档的展示顺序）。
	bySourceID := make(map[uint64]*mechops.ArchiveRow, len(archived))
	for _, a := range archived {
		bySourceID[a.SourceID] = a
	}
	for i := 0; i < 2; i++ {
		a, ok := bySourceID[ids[i]]
		if !ok {
			t.Fatalf("missing archive row for source_id %d (got %+v)", ids[i], archived)
		}
		if a.SourceTable != mechops.ArchiveSourceFAStateHistory {
			t.Fatalf("archive(source=%d).source_table = %q", ids[i], a.SourceTable)
		}
		var decoded mechops.FaStateHistory
		if err := json.Unmarshal([]byte(a.Payload), &decoded); err != nil {
			t.Fatalf("archive(source=%d) payload not JSON: %v (payload=%s)", ids[i], err, a.Payload)
		}
		if decoded.ID != ids[i] || decoded.FunctionalAssetID != 42 || decoded.FaCode != "FA-ARCH" ||
			decoded.FromState != "normal" || decoded.ToState != "down" ||
			decoded.Reason != "member_unavailable" || decoded.Score != 1.5 ||
			!decoded.OccurredAt.Equal(oldAt.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("archive(source=%d) decoded payload incomplete: %+v", ids[i], decoded)
		}
	}

	// 第二批删掉剩下 1 条过期；新鲜行必须还在、且没被归档。
	if n, err := repo.PruneFAStateHistory(ctx, cutoff, 2); err != nil || n != 1 {
		t.Fatalf("second prune = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := repo.PruneFAStateHistory(ctx, cutoff, 2); err != nil || n != 0 {
		t.Fatalf("third prune = (%d, %v), want (0, nil)", n, err)
	}
	if got := len(archivedRows(t, repo, mechops.ArchiveSourceFAStateHistory)); got != 3 {
		t.Fatalf("archive rows total = %d, want 3", got)
	}
	left, err := repo.ListFAStateHistory(ctx, 42, 10)
	if err != nil {
		t.Fatalf("list remaining: %v", err)
	}
	if len(left) != 1 || left[0].ID != fresh.ID {
		t.Fatalf("remaining history = %+v, want only fresh row %d", left, fresh.ID)
	}
}

func TestPruneAlertLabelsAndStatusHistoryArchiveCompleteRows(t *testing.T) {
	t.Parallel()
	repo := migrateArchiveDB(t)
	ctx := context.Background()
	now := time.Now()
	oldAt := now.AddDate(-2, 0, 0)

	// alert_labels：所有业务列都要进 payload。
	label := &mechops.AlertLabel{
		IncidentID: 9001, IsTrue: mechops.IsTrueFalse, RootCauseConfirmed: mechops.RootCauseSuspected,
		Rework: mechops.ReworkYes, Note: "false alarm", LabeledBy: 77, LabeledAt: oldAt,
	}
	if err := repo.ctx(ctx).Create(label).Error; err != nil {
		t.Fatalf("seed label: %v", err)
	}
	if n, err := repo.PruneAlertLabels(ctx, now.AddDate(-1, 0, 0), 10); err != nil || n != 1 {
		t.Fatalf("PruneAlertLabels = (%d, %v), want (1, nil)", n, err)
	}
	labels := archivedRows(t, repo, mechops.ArchiveSourceAlertLabels)
	if len(labels) != 1 {
		t.Fatalf("archived labels = %d, want 1", len(labels))
	}
	var decodedLabel mechops.AlertLabel
	if err := json.Unmarshal([]byte(labels[0].Payload), &decodedLabel); err != nil {
		t.Fatalf("label payload JSON: %v", err)
	}
	if decodedLabel.ID != label.ID || decodedLabel.IncidentID != 9001 ||
		decodedLabel.IsTrue != mechops.IsTrueFalse ||
		decodedLabel.RootCauseConfirmed != mechops.RootCauseSuspected ||
		decodedLabel.Rework != mechops.ReworkYes || decodedLabel.Note != "false alarm" ||
		decodedLabel.LabeledBy != 77 || !decodedLabel.LabeledAt.Equal(oldAt) {
		t.Fatalf("archived label payload incomplete: %+v", decodedLabel)
	}

	// status_history：按 observed_at 过期，payload 包含 from/to/sample_json 等。
	hist := &mechops.StatusHistory{
		ResourceID: 55, FromStatus: "online", ToStatus: "offline",
		Reachability: "unreachable", Health: "critical", Availability: "unavailable",
		ReasonCode: "offline", Source: "edge_sample", SampleJSON: `{"latency_ms":1234}`,
		ObservedAt: oldAt,
	}
	if err := repo.AppendHistory(ctx, hist); err != nil {
		t.Fatalf("seed status history: %v", err)
	}
	if got, err := repo.CountStatusHistoryBefore(ctx, now.AddDate(-1, 0, 0)); err != nil || got != 1 {
		t.Fatalf("CountStatusHistoryBefore = (%d, %v), want (1, nil)", got, err)
	}
	if n, err := repo.PruneHistory(ctx, now.AddDate(-1, 0, 0), 10); err != nil || n != 1 {
		t.Fatalf("PruneHistory = (%d, %v), want (1, nil)", n, err)
	}
	if got, err := repo.CountStatusHistoryBefore(ctx, now.AddDate(-1, 0, 0)); err != nil || got != 0 {
		t.Fatalf("CountStatusHistoryBefore after prune = (%d, %v), want (0, nil)", got, err)
	}
	shRows := archivedRows(t, repo, mechops.ArchiveSourceStatusHistory)
	if len(shRows) != 1 {
		t.Fatalf("archived status history = %d, want 1", len(shRows))
	}
	var decodedHist mechops.StatusHistory
	if err := json.Unmarshal([]byte(shRows[0].Payload), &decodedHist); err != nil {
		t.Fatalf("status history payload JSON: %v", err)
	}
	if decodedHist.ID != hist.ID || decodedHist.ResourceID != 55 ||
		decodedHist.FromStatus != "online" || decodedHist.ToStatus != "offline" ||
		decodedHist.Reachability != "unreachable" || decodedHist.Health != "critical" ||
		decodedHist.Availability != "unavailable" || decodedHist.ReasonCode != "offline" ||
		decodedHist.Source != "edge_sample" || decodedHist.SampleJSON != `{"latency_ms":1234}` ||
		!decodedHist.ObservedAt.Equal(oldAt) {
		t.Fatalf("archived status history payload incomplete: %+v", decodedHist)
	}
}

func TestPruneArchiveFailureRollsBackAndKeepsRows(t *testing.T) {
	t.Parallel()
	t.Run("archive table missing", func(t *testing.T) {
		t.Parallel()
		repo := migrateArchiveDB(t)
		ctx := context.Background()
		oldAt := time.Now().AddDate(0, 0, -10)
		row := &mechops.StatusHistory{
			ResourceID: 1, ToStatus: "online", SampleJSON: "{}", ObservedAt: oldAt,
		}
		if err := repo.AppendHistory(ctx, row); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := repo.db.Migrator().DropTable(&mechops.ArchiveRow{}); err != nil {
			t.Fatalf("drop archive table: %v", err)
		}
		n, err := repo.PruneHistory(ctx, time.Now().AddDate(0, 0, -1), 10)
		if err == nil {
			t.Fatal("PruneHistory succeeded with archive table missing")
		}
		if n != 0 {
			t.Fatalf("PruneHistory returned %d deleted rows on failure, want 0", n)
		}
		var left int64
		if err := repo.db.Model(&mechops.StatusHistory{}).Count(&left).Error; err != nil {
			t.Fatalf("count remaining: %v", err)
		}
		if left != 1 {
			t.Fatalf("remaining status history rows = %d, want 1（归档失败绝不能删原行）", left)
		}
	})

	t.Run("archive insert aborted by trigger", func(t *testing.T) {
		t.Parallel()
		repo := migrateArchiveDB(t)
		ctx := context.Background()
		oldAt := time.Now().AddDate(0, 0, -10)
		label := &mechops.AlertLabel{
			IncidentID: 5, IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseConfirmed,
			Rework: mechops.ReworkNo, LabeledBy: 1, LabeledAt: oldAt,
		}
		if err := repo.ctx(ctx).Create(label).Error; err != nil {
			t.Fatalf("seed label: %v", err)
		}
		if err := repo.db.Exec(`CREATE TRIGGER archive_fail BEFORE INSERT ON mechops_archive_rows
			BEGIN SELECT RAISE(ABORT, 'archive insert failed'); END;`).Error; err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		n, err := repo.PruneAlertLabels(ctx, time.Now().AddDate(0, 0, -1), 10)
		if err == nil {
			t.Fatal("PruneAlertLabels succeeded despite archive insert failure")
		}
		if n != 0 {
			t.Fatalf("PruneAlertLabels returned %d deleted rows on failure, want 0", n)
		}
		var left int64
		if err := repo.db.Model(&mechops.AlertLabel{}).Where("incident_id = ?", 5).Count(&left).Error; err != nil {
			t.Fatalf("count remaining label: %v", err)
		}
		if left != 1 {
			t.Fatalf("remaining label rows = %d, want 1（归档失败必须回滚删除）", left)
		}
	})
}

func TestListArchiveRowsFiltersPaginatesAndOrders(t *testing.T) {
	t.Parallel()
	repo := migrateArchiveDB(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 10, 8, 0, 0, 0, time.Local)
	seed := []*mechops.ArchiveRow{
		{SourceTable: mechops.ArchiveSourceFAStateHistory, SourceID: 1, Payload: `{"id":1}`, ArchivedAt: base},
		{SourceTable: mechops.ArchiveSourceFAStateHistory, SourceID: 2, Payload: `{"id":2}`, ArchivedAt: base.Add(time.Hour)},
		{SourceTable: mechops.ArchiveSourceAlertLabels, SourceID: 3, Payload: `{"id":3}`, ArchivedAt: base.Add(2 * time.Hour)},
		{SourceTable: mechops.ArchiveSourceStatusHistory, SourceID: 4, Payload: `{"id":4}`, ArchivedAt: base.Add(3 * time.Hour)},
	}
	for _, r := range seed {
		if err := repo.db.Create(r).Error; err != nil {
			t.Fatalf("seed archive row: %v", err)
		}
	}

	// 不带过滤：全部 4 条，按 archived_at desc, id desc。
	rows, total, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 4 || len(rows) != 4 {
		t.Fatalf("default list total=%d len=%d, want 4/4", total, len(rows))
	}
	for i, wantID := range []uint64{4, 3, 2, 1} {
		if rows[i].SourceID != wantID {
			t.Fatalf("rows[%d].source_id = %d, want %d（archived_at desc, id desc）", i, rows[i].SourceID, wantID)
		}
	}

	// 按 source_table 过滤。
	faRows, faTotal, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{SourceTable: mechops.ArchiveSourceFAStateHistory})
	if err != nil {
		t.Fatalf("list fa: %v", err)
	}
	if faTotal != 2 || len(faRows) != 2 || faRows[0].SourceID != 2 || faRows[1].SourceID != 1 {
		t.Fatalf("fa archive rows = %d/%d %+v, want 2 (2 then 1)", faTotal, len(faRows), faRows)
	}

	// 时间范围 [from, to] 含边界。
	from := base.Add(time.Hour)
	to := base.Add(2 * time.Hour)
	winRows, winTotal, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{From: &from, To: &to})
	if err != nil {
		t.Fatalf("list window: %v", err)
	}
	if winTotal != 2 || len(winRows) != 2 {
		t.Fatalf("window rows total=%d len=%d, want 2/2", winTotal, len(winRows))
	}
	if n, err := repo.CountArchiveRows(ctx, biz.ArchiveQuery{From: &from, To: &to}); err != nil || n != 2 {
		t.Fatalf("CountArchiveRows window = (%d, %v), want (2, nil)", n, err)
	}

	// 分页：page_size 默认 20；显式 page=2, page_size=2 → 第 3、4 条（source_id 2、1）。
	pageRows, pageTotal, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{Page: biz.Page{Page: 2, PageSize: 2}})
	if err != nil {
		t.Fatalf("list page: %v", err)
	}
	if pageTotal != 4 || len(pageRows) != 2 || pageRows[0].SourceID != 2 || pageRows[1].SourceID != 1 {
		t.Fatalf("page 2 = %+v total=%d, want [2,1]", pageRows, pageTotal)
	}

	// page_size > 100 被钳成 100；非法 source_table → ErrInvalid。
	if _, _, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{Page: biz.Page{Page: 1, PageSize: 500}}); err != nil {
		t.Fatalf("oversized page_size should be clamped, got err %v", err)
	}
	if _, _, err := repo.ListArchiveRows(ctx, biz.ArchiveQuery{SourceTable: "mechops_resources"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("invalid source_table err = %v, want errs.ErrInvalid", err)
	}
	if _, err := repo.CountArchiveRows(ctx, biz.ArchiveQuery{SourceTable: "nope"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("count invalid source_table err = %v, want errs.ErrInvalid", err)
	}
}
