package mechops

import (
	"context"
	"errors"
	"testing"
	"time"
)

// T-04 验收：存量补写的幂等性、不覆盖、失败不写库、拍上限、ctx 退出、not-wired。

// backfillRepo 是一个"会记住写入"的 fake：幂等性只有在状态能保留下来的时候
// 才可验证（返回固定 Updated 的假实现会让"第二次跑仍然写了两行"看起来是绿的）。
type backfillRepo struct {
	SymptomRepo
	rows     []ShadowRow
	assigned map[uint64]uint64
	sets     [][]IncidentFaIDSet
	listErr  error
	setErr   error
}

func newBackfillRepo(rows ...ShadowRow) *backfillRepo {
	return &backfillRepo{rows: rows, assigned: map[uint64]uint64{}}
}

func (f *backfillRepo) ListFaIDMissing(_ context.Context, afterID uint64, limit int) ([]ShadowRow, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]ShadowRow, 0, len(f.rows))
	for _, row := range f.rows {
		if row.IncidentID <= afterID {
			continue
		}
		if _, done := f.assigned[row.IncidentID]; done {
			continue // 已补写：不再出现在待补写集合里
		}
		out = append(out, row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ScanShadow 让同一拍里的影子汇总能跑通（本文件的用例只关心补写）。
func (f *backfillRepo) ScanShadow(_ context.Context, _ ShadowQuery) ([]ShadowRow, int64, error) {
	return nil, 0, nil
}

// ScanSymptomConvergence / CountOpenSymptoms 是 T-18 正式版加的端口方法。
// 本文件的用例只关心补写，但影子汇总现在会在报表末尾补一段 formal，所以这两个
// 方法必须存在（返回"窗口内没有症状行"这一诚实答案，而不是靠嵌入的 nil 接口
// panic —— 那样红的是用例，看不出是哪个口径缺实现）。
func (f *backfillRepo) ScanSymptomConvergence(_ context.Context, _ ConvergenceQuery) ([]ConvergenceRow, error) {
	return nil, nil
}

func (f *backfillRepo) CountOpenSymptoms(_ context.Context) (int, error) { return 0, nil }

func (f *backfillRepo) SetIncidentFaIDs(_ context.Context, sets []IncidentFaIDSet) (int64, error) {
	if f.setErr != nil {
		return 0, f.setErr
	}
	f.sets = append(f.sets, sets)
	var updated int64
	for _, set := range sets {
		if _, done := f.assigned[set.IncidentID]; done {
			continue // WHERE fa_id IS NULL 的等价语义：已有值不覆盖
		}
		f.assigned[set.IncidentID] = set.FaID
		updated++
	}
	return updated, nil
}

func backfillRow(incidentID, resourceID uint64) ShadowRow {
	return ShadowRow{IncidentID: incidentID, ResourceID: resourceID}
}

func TestBackfillFaIDOnceIsIdempotent(t *testing.T) {
	repo := newBackfillRepo(backfillRow(1, 3101), backfillRow(2, 3200))
	fa := &evalFaFake{byResource: map[uint64]uint64{3101: 12, 3200: 13}}
	svc := New(Options{Symptoms: repo, FA: fa})

	first, err := svc.BackfillFaIDOnce(context.Background())
	if err != nil {
		t.Fatalf("first BackfillFaIDOnce: %v", err)
	}
	if first.Scanned != 2 || first.Attributed != 2 || first.Updated != 2 {
		t.Fatalf("第一次 = %+v, want scanned/attributed/updated = 2/2/2", first)
	}
	second, err := svc.BackfillFaIDOnce(context.Background())
	if err != nil {
		t.Fatalf("second BackfillFaIDOnce: %v", err)
	}
	if second.Scanned != 0 || second.Updated != 0 {
		t.Fatalf("第二次 = %+v, want 全 0（幂等）", second)
	}
	if repo.assigned[1] != 12 || repo.assigned[2] != 13 {
		t.Fatalf("补写结果 = %v, want {1:12, 2:13}", repo.assigned)
	}
}

func TestBackfillFaIDOnceDoesNotOverwriteExisting(t *testing.T) {
	// 1 号已经有值（99），只补 2 号。
	repo := newBackfillRepo(backfillRow(1, 3101), backfillRow(2, 3200))
	repo.assigned[1] = 99
	fa := &evalFaFake{byResource: map[uint64]uint64{3101: 12, 3200: 13}}
	svc := New(Options{Symptoms: repo, FA: fa})

	res, err := svc.BackfillFaIDOnce(context.Background())
	if err != nil {
		t.Fatalf("BackfillFaIDOnce: %v", err)
	}
	if res.Scanned != 1 || res.Updated != 1 {
		t.Fatalf("res = %+v, want scanned/updated = 1/1（已有值的行不该进待补写集合）", res)
	}
	if repo.assigned[1] != 99 {
		t.Fatalf("已有 fa_id 被改成了 %d, want 99", repo.assigned[1])
	}
	if repo.assigned[2] != 13 {
		t.Fatalf("2 号 = %d, want 13", repo.assigned[2])
	}
}

func TestBackfillFaIDOnceWritesNothingWhenLookupFails(t *testing.T) {
	repo := newBackfillRepo(backfillRow(1, 3101))
	fa := &evalFaFake{err: errors.New("fa_members unavailable")}
	svc := New(Options{Symptoms: repo, FA: fa})

	if _, err := svc.BackfillFaIDOnce(context.Background()); err == nil {
		t.Fatal("反查失败必须把错误抛出去（下一轮重试）")
	}
	if len(repo.sets) != 0 {
		t.Fatalf("反查失败却写了 %d 批（会把「查不到」当成「无归属」）", len(repo.sets))
	}
	if len(repo.assigned) != 0 {
		t.Fatalf("反查失败却改了数据：%v", repo.assigned)
	}
}

func TestBackfillFaIDOnceSkipsUnattributed(t *testing.T) {
	repo := newBackfillRepo(backfillRow(1, 3101), backfillRow(2, 9999))
	fa := &evalFaFake{byResource: map[uint64]uint64{3101: 12}}
	svc := New(Options{Symptoms: repo, FA: fa})

	res, err := svc.BackfillFaIDOnce(context.Background())
	if err != nil {
		t.Fatalf("BackfillFaIDOnce: %v", err)
	}
	if res.Attributed != 1 || res.Unattributed != 1 || res.Updated != 1 {
		t.Fatalf("res = %+v, want attributed/unattributed/updated = 1/1/1", res)
	}
	// 查不到的行**不写 NULL**（它本来就是 NULL，写一次是无谓的写放大）。
	if _, written := repo.assigned[2]; written {
		t.Fatal("查不到归属的行不该产生任何写操作")
	}
	// 但游标必须推进过它，否则下一轮会永远从它开始（把它之后的行卡住）。
	if res.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2（含补不出来的行）", res.Scanned)
	}
}

func TestBackfillFaIDOnceIsCappedPerTick(t *testing.T) {
	rows := make([]ShadowRow, 0, 2500)
	for i := uint64(1); i <= 2500; i++ {
		rows = append(rows, backfillRow(i, 3101))
	}
	repo := newBackfillRepo(rows...)
	fa := &evalFaFake{byResource: map[uint64]uint64{3101: 12}}
	svc := New(Options{Symptoms: repo, FA: fa})

	res, err := svc.BackfillFaIDOnce(context.Background())
	if err != nil {
		t.Fatalf("BackfillFaIDOnce: %v", err)
	}
	want := symptomBackfillBatchesPerTick * symptomBackfillBatch
	if res.Scanned != want {
		t.Fatalf("一拍扫了 %d 行, want %d（有上限，剩下的下一拍继续）", res.Scanned, want)
	}
	// 剩下的仍然待补（下一拍继续）。
	remaining, err := repo.ListFaIDMissing(context.Background(), uint64(want), symptomBackfillBatch)
	if err != nil {
		t.Fatalf("ListFaIDMissing: %v", err)
	}
	if len(remaining) != symptomBackfillBatch {
		t.Fatalf("剩余 = %d 行, want %d", len(remaining), symptomBackfillBatch)
	}
}

func TestRunSymptomShadowLoopStopsOnContextCancel(t *testing.T) {
	repo := newBackfillRepo()
	svc := New(Options{Symptoms: repo, FA: &evalFaFake{byResource: map[uint64]uint64{}}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.RunSymptomShadowLoop(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil && !isNotWired(err) {
			t.Fatalf("ctx 取消后应返回 nil，got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 worker 没有退出（goroutine 泄漏）")
	}
}

func TestShadowSummaryOnceReportsZeroWithoutSamples(t *testing.T) {
	repo := &fakeSymptomRepo{}
	svc := New(Options{Symptoms: repo})
	to := shadowBase.Add(time.Hour)
	report, err := svc.ShadowSummaryOnce(context.Background(), to.Add(-ShadowDefaultWindow), to)
	if err != nil {
		t.Fatalf("ShadowSummaryOnce: %v", err)
	}
	if report.Convergence.Incidents != 0 {
		t.Fatalf("incidents = %d, want 0", report.Convergence.Incidents)
	}
	if got := repo.lastQuery.To.Sub(repo.lastQuery.From); got != ShadowDefaultWindow {
		t.Fatalf("汇总窗口 = %s, want %s", got, ShadowDefaultWindow)
	}
	// 汇总用 superuser scope：这是系统读数，不带任何人的 dom 过滤。
	if repo.lastQuery.Domains != nil {
		t.Fatalf("domains = %v, want nil（系统读数不按用户过滤）", repo.lastQuery.Domains)
	}
}
