package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// T-04 影子 worker：每小时补一批存量 fa_id，再算昨日 24h 的收敛比。
//
// 为什么是 worker 而不是请求路径：补写是**写操作**，且一次要扫几千行存量告警；
// 挂在 HTTP 上会让运维的一次刷新变成一次全表写。收敛比则相反 —— 它是"随时
// 算得出"的读数，接口层按需实时算（GET /symptoms/shadow），worker 每小时只把
// 它打进日志和 2 个无 label 的 gauge，供趋势观察。
//
// ⚠️ 必须与 RunStatusLoop / RunFAStateLoop / RunSpareForecastLoop 一起挂在
// cmd/ongrid 的 advisory-lock 组里：补写虽是幂等的（WHERE fa_id IS NULL 保证
// 结果正确），但多实例同时补同一批会产生无谓的写冲突与锁等待，而报表的
// "本轮补写 N 行"日志也会变成 N 份互相矛盾的计数。

const (
	// symptomShadowTick 是整轮（补写 + 汇总）的周期。1 小时足够：收敛比是
	// 按天看的指标，补写是一次性的存量治理。
	symptomShadowTick = time.Hour
	// symptomBackfillBatchesPerTick 限住一拍最多补几批（4 × 500 = 2000 行/小时）。
	// 有上限而不是"补到没有为止"：存量可能有几十万行，一口气补完会把 DB 的
	// 写带宽占满 —— 而那正是告警写入最需要带宽的时候。
	symptomBackfillBatchesPerTick = 4
	// symptomBackfillBatch 是一批的取数上限。500 与 evaluatorBatchSize 同量级：
	// 一条语句的写放大可控，也不会撞上两个方言的绑定变量上限。
	symptomBackfillBatch = 500
)

// RunSymptomShadowLoop drives the shadow worker. ctx.Done() 是唯一退出条件。
//
// 端口没接上时返回 not-wired 而不是挂一个空转的循环：后者会让"影子报表一直是
// 空的"看起来像"没有收敛问题"。
func (s *Service) RunSymptomShadowLoop(ctx context.Context) error {
	if s.dep.Symptoms == nil {
		return fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	tick := time.NewTicker(symptomShadowTick)
	defer tick.Stop()
	for {
		s.runSymptomShadowOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// runSymptomShadowOnce 是一拍：先补写，再汇总。
//
// 顺序有意义：补写会改变 fa_id 的分布，先补再算是同一个 tick 内自洽的读数；
// 反过来会让报表总是落后一小时。
func (s *Service) runSymptomShadowOnce(ctx context.Context) {
	res, err := s.BackfillFaIDOnce(ctx)
	if err != nil {
		s.log.Warn("mechops: symptom fa_id backfill failed", "err", err)
	} else if res.Scanned > 0 || res.Updated > 0 {
		s.log.Info("mechops: symptom fa_id backfill",
			"scanned", res.Scanned, "attributed", res.Attributed,
			"unattributed", res.Unattributed, "updated", res.Updated)
	}
	// 汇总窗口用**本地** now：first_fired_at 由 evaluator 以 time.Now() 写入
	// （进程本地时区），窗口必须同基准，否则 SQLite 下字符串比较会失配、扫到 0 行。
	to := time.Now()
	if _, err := s.ShadowSummaryOnce(ctx, to.Add(-ShadowDefaultWindow), to); err != nil {
		s.log.Warn("mechops: symptom shadow summary failed", "err", err)
	}
}

// BackfillFaIDOnce 补写一批存量行的 fa_id（最多 symptomBackfillBatchesPerTick 批）。
//
// 幂等：第二次跑扫到的都是新行或 0 行（`WHERE fa_id IS NULL`）。
// 返回的计数是**实际发生的事**，不是"打算做的事"：Updated 来自 RowsAffected。
func (s *Service) BackfillFaIDOnce(ctx context.Context) (BackfillResult, error) {
	var out BackfillResult
	if s.dep.Symptoms == nil || s.dep.FA == nil {
		return out, fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	afterID := uint64(0)
	for batch := 0; batch < symptomBackfillBatchesPerTick; batch++ {
		rows, err := s.dep.Symptoms.ListFaIDMissing(ctx, afterID, symptomBackfillBatch)
		if err != nil {
			return out, err
		}
		if len(rows) == 0 {
			return out, nil
		}
		out.Scanned += len(rows)
		// 游标必须无条件推进到本批最大 id —— 包括那些"拿不到 resource_id、
		// 补不出来"的行；否则最后一条这样的行会把游标永久卡住，后面的行永远
		// 补不到。
		for _, row := range rows {
			if row.IncidentID > afterID {
				afterID = row.IncidentID
			}
		}
		resourceIDs := make([]uint64, 0, len(rows))
		seen := make(map[uint64]struct{}, len(rows))
		for _, row := range rows {
			if row.ResourceID == 0 {
				continue
			}
			if _, ok := seen[row.ResourceID]; ok {
				continue
			}
			seen[row.ResourceID] = struct{}{}
			resourceIDs = append(resourceIDs, row.ResourceID)
		}
		attribution := map[uint64]uint64{}
		if len(resourceIDs) > 0 {
			attribution, err = s.dep.FA.FaIDsOfResources(ctx, resourceIDs)
			if err != nil {
				// 反查失败：本轮不写库（写了会把"查不到"当成"无归属"），
				// 下一轮从同一个游标重试即可 —— 幂等让重试是安全的。
				return out, err
			}
		}
		sets := make([]IncidentFaIDSet, 0, len(rows))
		for _, row := range rows {
			faID, ok := attribution[row.ResourceID]
			if !ok || faID == 0 {
				// 查不到就不写：它们本来就是 NULL，再写一次是无意义的写放大，
				// 而且写入侧将来算出的归属不该被这轮补写抹回去。
				out.Unattributed++
				continue
			}
			sets = append(sets, IncidentFaIDSet{IncidentID: row.IncidentID, FaID: faID})
		}
		out.Attributed += len(sets)
		if len(sets) == 0 {
			continue
		}
		updated, err := s.dep.Symptoms.SetIncidentFaIDs(ctx, sets)
		if err != nil {
			return out, err
		}
		out.Updated += int(updated)
	}
	return out, nil
}

// ShadowSummaryOnce 算一段窗口的收敛比并打日志 + 2 个无 label 的 gauge。
//
// 用 superuser scope：这是系统自己的观测读数，不是某个用户的视图。运维要看
// "本路段"的收敛比，走 GET /symptoms/shadow（带自己的 scope）。
//
// gauge 不带 label：fa_id / section_code 放进 label 会是无界基数，触 AGENTS.md
// 的高基数红线（Prometheus label 不得使用 user_id、任意 URL 这类值）。
func (s *Service) ShadowSummaryOnce(ctx context.Context, from, to time.Time) (*ShadowReport, error) {
	report, err := s.SymptomShadowReport(ctx, Scope{IsSuperuser: true}, ShadowQuery{From: from, To: to})
	if err != nil {
		return nil, err
	}
	faScoped := -1.0
	if report.Convergence.FaScopedRatio != nil {
		faScoped = *report.Convergence.FaScopedRatio
	}
	s.log.Info("mechops: symptom shadow",
		"from", report.Window.From.Format(time.RFC3339),
		"to", report.Window.To.Format(time.RFC3339),
		"incidents", report.Convergence.Incidents,
		"groups", report.Convergence.Groups,
		"overall_ratio", report.Convergence.OverallRatio,
		"fa_scoped_ratio", faScoped,
		"fa_id_null_ratio", report.Convergence.FaIDNullRatio,
		"p1_groups", report.P1.GroupsWithP1,
		"truncated", report.Truncated,
	)
	SetSymptomShadowRatio(report.Convergence.OverallRatio)
	SetSymptomFaIDNullRatio(report.Convergence.FaIDNullRatio)
	return report, nil
}
