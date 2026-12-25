package acceptance

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #67 — retention cleanup
// ---------------------------------------------------------------------------

// TestSRS81_67_RetentionCleanup is SRS 8.1 #67 (NFR-08).
//
// 写入 >10,000 行（夹具 12,000 行）mechops_status_history，保留期置 1 天
// （ONGRID_MECHOPS_STATUS_HISTORY_RETENTION_DAYS=1），其中 5,000 行
// observed_at 置 2 天前 → 触发清理 1 次 → 清理后保留期外行 =0；保留期内行
// =7,000（不误删）；每批删除 ≤5000 行、批间隔 ≥200ms。
//
// 入口是 `Service.CleanupOnce(ctx)`（`RunCleanupLoop` 的 6h ticker 内部调的就是
// 它，D-22 已导出）。批策略由 `CleanupResult.PerBatch / Batches / Elapsed` 暴露，
// 不需要等 6 小时，也不需要伪造 ticker。
func TestSRS81_67_RetentionCleanup(t *testing.T) {
	h := newHarnessWithConfig(t, fixtures.DefaultOptions(), bizmechops.Config{
		Enabled: true, SeedCatalogs: true,
		HistoryRetentionDays: 1, // ONGRID_MECHOPS_STATUS_HISTORY_RETENTION_DAYS=1
	})
	ctx := context.Background()
	if got := h.Domain.Config().HistoryRetentionDays; got != 1 {
		t.Fatalf("HistoryRetentionDays = %d, want 1（注入生效）", got)
	}

	// 12,000 行：5,000 行 2 天前（保留期外）+ 7,000 行 1 小时前（保留期内）
	const total, outside = 12000, 5000
	resID := h.DS.ResourcesIn(fixtures.DomA)[0].ID
	// 夹具本身就播种了每台资源 1 行历史（9 台），基线要减掉
	var baseline int64
	h.DB.Model(&mechops.StatusHistory{}).Count(&baseline)
	now := time.Now()
	rows := make([]*mechops.StatusHistory, 0, total)
	for i := 0; i < total; i++ {
		observed := now.Add(-1 * time.Hour)
		if i < outside {
			observed = now.Add(-48 * time.Hour)
		}
		rows = append(rows, &mechops.StatusHistory{
			ResourceID: resID, FromStatus: "online", ToStatus: "online",
			Reachability: "reachable", Health: "healthy", Availability: "available",
			ReasonCode: "sample_ok", Source: "edge_sample", SampleJSON: "{}",
			ObservedAt: observed,
		})
	}
	if err := h.DB.CreateInBatches(rows, 500).Error; err != nil {
		t.Fatalf("seed status history: %v", err)
	}
	var seeded int64
	h.DB.Model(&mechops.StatusHistory{}).Count(&seeded)
	if seeded < total {
		t.Fatalf("seeded rows = %d, want ≥%d", seeded, total)
	}

	// ---- 触发清理 1 次 ----
	writer := &recordingMetricWriter{}
	h.Domain.SetMetricWriter(writer)
	started := time.Now()
	res, err := h.Domain.CleanupOnce(ctx)
	if err != nil {
		t.Fatalf("CleanupOnce: %v", err)
	}
	elapsed := time.Since(started)

	// 保留期语义：只有 2 天前的 5,000 行被删，1 小时前的 7,000 行不得误删
	cutoff := time.Now().AddDate(0, 0, -h.Domain.Config().HistoryRetentionDays)
	if res.PrunedHistory != outside {
		t.Errorf("清理行数 = %d, want %d（只有保留期外的 2 天前行）", res.PrunedHistory, outside)
	}
	var remaining, stillOutside int64
	h.DB.Model(&mechops.StatusHistory{}).Count(&remaining)
	h.DB.Model(&mechops.StatusHistory{}).Where("observed_at < ?", cutoff).Count(&stillOutside)
	if stillOutside != 0 {
		t.Errorf("清理后保留期外行 = %d, want 0", stillOutside)
	}
	if want := baseline + int64(total-outside); remaining != want {
		t.Errorf("保留期内行 = %d, want %d（夹具基线 %d + 本次 7000，不得误删）", remaining, want, baseline)
	}

	// ---- 批策略：每批 ≤5000 行、批间隔 ≥200ms（SRS 原文口径）----
	if len(res.PerBatch) != res.Batches {
		t.Fatalf("Batches = %d, want len(PerBatch) = %d（批数必须可观测）",
			res.Batches, len(res.PerBatch))
	}
	for i, n := range res.PerBatch {
		if n > 5000 {
			t.Errorf("第 %d 批删除 %d 行，超过 SRS 的 ≤5000 上限", i+1, n)
		}
		if n <= 0 {
			t.Errorf("第 %d 批删除 %d 行（空批应终止循环，不进 PerBatch）", i+1, n)
		}
	}
	// Batches 批之间至少有 Batches-1 个 ≥200ms 的间隔
	if want := time.Duration(res.Batches-1) * 200 * time.Millisecond; elapsed < want {
		t.Errorf("清理 %d 批耗时 %v，want ≥%v（SRS 要求批间隔 ≥200ms）",
			res.Batches, elapsed.Round(time.Millisecond), want)
	}
	if d := elapsed - res.Elapsed; d > 100*time.Millisecond || d < -100*time.Millisecond {
		t.Errorf("CleanupResult.Elapsed = %v, 实测 %v（相差 %v，埋点不准）",
			res.Elapsed.Round(time.Millisecond), elapsed.Round(time.Millisecond), d.Round(time.Millisecond))
	}
	if writer.historyPruned != res.PrunedHistory {
		t.Errorf("清理指标累计 = %d, want %d（每批必须记一次 IncHistoryPruned）",
			writer.historyPruned, res.PrunedHistory)
	}
	t.Logf("info: CleanupOnce 清理 %d 行 / %d 批 / 每批 %v / 总耗时 %v",
		res.PrunedHistory, res.Batches, res.PerBatch, elapsed.Round(time.Millisecond))

	// ---- 批上限必须真的生效：积压 >5000 行时不许一条 DELETE 全删 ----
	//
	// SRS 的场景只有 5,000 行保留期外数据，恰好等于上限，无法区分「分批」和
	// 「一条语句全删」。这里再积压 7,000 行 —— 若 `PruneHistory` 的 limit 被
	// 丢弃（GORM 的 delete 构建子句只有 DELETE/FROM/WHERE，Limit 会被静默
	// 忽略），就会出现「单批 7,000 行」，直接违反「每批 ≤5000」。
	const backlog = 7000
	more := make([]*mechops.StatusHistory, 0, backlog)
	for i := 0; i < backlog; i++ {
		more = append(more, &mechops.StatusHistory{
			ResourceID: resID, FromStatus: "online", ToStatus: "online",
			Reachability: "reachable", Health: "healthy", Availability: "available",
			ReasonCode: "sample_ok", Source: "edge_sample", SampleJSON: "{}",
			ObservedAt: now.Add(-72 * time.Hour),
		})
	}
	if err := h.DB.CreateInBatches(more, 500).Error; err != nil {
		t.Fatalf("seed backlog: %v", err)
	}
	backlogAt := time.Now()
	res2, err := h.Domain.CleanupOnce(ctx)
	if err != nil {
		t.Fatalf("CleanupOnce (backlog): %v", err)
	}
	backlogElapsed := time.Since(backlogAt)
	if res2.PrunedHistory != backlog {
		t.Errorf("积压清理行数 = %d, want %d", res2.PrunedHistory, backlog)
	}
	total2 := int64(0)
	for i, n := range res2.PerBatch {
		if n > 5000 {
			t.Errorf("积压清理第 %d 批删除 %d 行，超过 SRS 的 ≤5000 上限"+
				"（PerBatch=%v：批量上限没有生效，一条 DELETE 把积压全删了）", i+1, n, res2.PerBatch)
		}
		total2 += n
	}
	if res2.Batches < 2 {
		t.Errorf("积压 %d 行的批数 = %d, want ≥2（必须分批，不能一条语句删完）",
			backlog, res2.Batches)
	}
	// 同样按 SRS 的「批间隔 ≥200ms」核对
	if want := time.Duration(res2.Batches-1) * 200 * time.Millisecond; backlogElapsed < want {
		t.Errorf("积压清理 %d 批耗时 %v，want ≥%v（批间隔 ≥200ms）",
			res2.Batches, backlogElapsed.Round(time.Millisecond), want)
	}
	t.Logf("info: 积压清理 %d 行 / %d 批 / 每批 %v / 总耗时 %v",
		total2, res2.Batches, res2.PerBatch, backlogElapsed.Round(time.Millisecond))
}

// ---------------------------------------------------------------------------
// SRS 8.1 #49 — Manager restart rebuilds state from the database
// ---------------------------------------------------------------------------

// TestSRS81_49_RestartRebuildsFromDB is SRS 8.1 #49 (NFR-03).
//
// 采集运行中重启 Manager 1 次（保留 DB，不清库）→
//   - mechops_collect_targets 中 enabled=true 行数差值 =0
//   - generation 单调不减、无回退
//   - 重启后 ≤2 个心跳周期（60s）内恢复 TargetHealth 上报
//     （计时起点 = Manager /readyz 首次 200）
//   - status_history 中 unknown 跃迁数 =0
//
// 「重启」用「同一 SQLite 上新建一个 Service」实现：内存态全丢、只能从表恢复。
func TestSRS81_49_RestartRebuildsFromDB(t *testing.T) {
	cfg := bizmechops.Config{
		Enabled: true, SeedCatalogs: true,
		OfflineTimeoutSeconds: 180, DegradedFailures: 3, StateDebounceSeconds: 60,
	}
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), cfg)
	ctx := context.Background()

	// 启动一个采集周期：先派发一轮，让 target 有 generation / applied_at
	if _, err := h.Domain.Dispatch(ctx, h.DS.EdgeID, 0); err != nil {
		t.Fatalf("dispatch before restart: %v", err)
	}

	var enabledBefore int64
	h.DB.Model(&mechops.CollectTarget{}).Where("enabled = ?", true).Count(&enabledBefore)
	var maxGenBefore int64
	h.DB.Model(&mechops.CollectTarget{}).Select("COALESCE(MAX(generation),0)").Scan(&maxGenBefore)
	unknownBefore := h.countUnknownTransitions()
	targetsBefore, _ := h.targetsSnapshot()

	if enabledBefore == 0 {
		t.Fatal("fixture has no enabled collect target")
	}

	// ==== 重启：新 Service 冷启动（同一 DB）====
	fresh := h.newDomainOnSameDB(cfg)
	if fresh == h.Domain {
		t.Fatal("restart helper returned the same instance")
	}

	// ① /readyz 首次 200 作为计时起点
	restartAt := time.Now()
	ready := h.doRaw(http.MethodGet, "/readyz", nil, super, nil)
	if ready.Status != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", ready.Status)
	}

	// ② 目标行数与 generation 单调不减
	var enabledAfter int64
	h.DB.Model(&mechops.CollectTarget{}).Where("enabled = ?", true).Count(&enabledAfter)
	if enabledAfter != enabledBefore {
		t.Fatalf("重启前后 enabled target 行数 %d → %d, want 差值 =0", enabledBefore, enabledAfter)
	}
	var maxGenAfter int64
	h.DB.Model(&mechops.CollectTarget{}).Select("COALESCE(MAX(generation),0)").Scan(&maxGenAfter)
	if maxGenAfter < maxGenBefore {
		t.Fatalf("generation 回退：%d → %d（必须单调不减）", maxGenBefore, maxGenAfter)
	}
	targetsAfter, _ := h.targetsSnapshot()
	for key, gen := range targetsBefore {
		if after, ok := targetsAfter[key]; ok && after < gen {
			t.Fatalf("target %s 的 generation 回退 %d → %d", key, gen, after)
		}
	}

	// ③ 冷启动后 worker 能继续跑一轮派发（generation 只能前进）
	res, err := fresh.Dispatch(ctx, h.DS.EdgeID, 0)
	if err != nil {
		t.Fatalf("dispatch after restart: %v", err)
	}
	if res.Generation < maxGenAfter {
		t.Fatalf("重启后新 generation = %d, want ≥ %d", res.Generation, maxGenAfter)
	}

	// ④ status_history 的 unknown 跃迁数 =0
	if got := h.countUnknownTransitions() - unknownBefore; got != 0 {
		t.Fatalf("重启窗口内 unknown 跃迁 = %d, want 0", got)
	}

	// ⑤ TargetHealth 上报恢复（D-21 已接生产心跳链路的入口）
	//
	// 冷启动后只喂一次心跳（`IngestTargetHealth`，生产里由
	// frontierbound heartbeat → mechops 触发），`/collect/health` 必须在一个
	// 心跳周期内恢复出 `last_collect_at`；计时起点 = /readyz 首次 200。
	repo := mechopsdata.New(h.DB)
	target, err := repo.GetTarget(ctx, h.DS.CollectTargets[0].ID)
	if err != nil {
		t.Fatalf("load target: %v", err)
	}
	// 重启后先把 last_collect_at 清掉，模拟「内存态丢失 / 尚未收到新心跳」
	if err := h.DB.Model(&mechops.CollectTarget{}).Where("id = ?", target.ID).
		Update("last_collect_at", nil).Error; err != nil {
		t.Fatalf("reset last_collect_at: %v", err)
	}
	hbAt := time.Now()
	if err := fresh.IngestTargetHealth(ctx, h.DS.EdgeID, []bizmechops.TargetHealth{{
		ID: target.TargetKey, Name: target.TargetKey, Kind: "onvif",
		State: "running", Samples: 6, LastSuccessAt: hbAt, UpdatedAt: hbAt,
	}}); err != nil {
		t.Fatalf("ingest target health: %v", err)
	}

	// 2 个心跳周期（60s）内可见；进程内是毫秒级，但仍按 SRS 的时间预算判定
	deadline := restartAt.Add(60 * time.Second)
	var recovered bool
	var elapsed time.Duration
	for time.Now().Before(deadline) {
		if h.collectHealthHasLastCollectAt(t, target.TargetKey) {
			recovered = true
			elapsed = time.Since(restartAt)
			break
		}
		if time.Since(restartAt) > 5*time.Second {
			break // 进程内不该等到 60s；5s 仍无说明链路有问题
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("重启后 %v 内 /collect/health 的 last_collect_at 仍未恢复（SRS 预算 2 个心跳周期 = 60s）",
			time.Since(restartAt).Round(time.Millisecond))
	}
	if elapsed > 60*time.Second {
		t.Fatalf("TargetHealth 恢复耗时 %v, want ≤60s（2 个心跳周期）", elapsed)
	}
	t.Logf("info: 冷启动后 TargetHealth 恢复耗时 %v（预算 60s）", elapsed.Round(time.Millisecond))
}

// collectHealthHasLastCollectAt reports whether /collect/health carries a
// last_collect_at for one target key.
func (h *harness) collectHealthHasLastCollectAt(t *testing.T, targetKey string) bool {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/collect/health", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("collect/health: status = %d (body %.300s)", got.Status, got.Body)
	}
	var payload struct {
		Items []struct {
			TargetKey     string     `json:"target_key"`
			LastCollectAt *time.Time `json:"last_collect_at"`
		} `json:"items"`
	}
	got.JSON(t, &payload)
	for _, it := range payload.Items {
		if it.TargetKey == targetKey && it.LastCollectAt != nil {
			return true
		}
	}
	return false
}

// countUnknownTransitions counts status_history rows whose to_status is unknown.
func (h *harness) countUnknownTransitions() int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Model(&mechops.StatusHistory{}).
		Where("to_status = ?", "unknown").Count(&n).Error; err != nil {
		h.TB.Fatalf("count unknown transitions: %v", err)
	}
	return n
}

// targetsSnapshot maps target_key → generation.
func (h *harness) targetsSnapshot() (map[string]int64, error) {
	var rows []struct {
		TargetKey  string
		Generation int64
	}
	if err := h.DB.Model(&mechops.CollectTarget{}).
		Select("target_key, generation").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("snapshot targets: %w", err)
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.TargetKey] = r.Generation
	}
	return out, nil
}
