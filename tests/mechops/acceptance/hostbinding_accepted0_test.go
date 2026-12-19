package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #70 — Edge host binding (S-9) + Accepted:0 visibility
// ---------------------------------------------------------------------------

// TestSRS81_70_HostBindingAndAcceptedZero is SRS 8.1 #70 (S-9, v0.9).
//
// 两半：
// ① 对未绑定 `edge_devices(type=host)` 的 Edge `POST /collect/dispatch`
// 必须 409 `mechops.conflict` 且不下发；
// ② 运行期 `push_prom_samples` 返回 `Accepted:0` 时，`/collect/health` 必须
// 显式暴露（`accepted_0_streak` > 0，不静默），并产生采集健康告警 =1（P3）。
func TestSRS81_70_HostBindingAndAcceptedZero(t *testing.T) {
	h := newHarnessWithConfig(t, fixtures.SectionABOptions(), bizmechops.Config{
		Enabled: true, SeedCatalogs: true,
		OfflineTimeoutSeconds: 180, DegradedFailures: 3, StateDebounceSeconds: 60,
	})
	edgeID := h.DS.EdgeID

	// ---- ① 未绑定 host 的 Edge → 409，且不下发 ----
	t.Run("未绑定 host 的 Edge 拒发", func(t *testing.T) {
		h.Edges.SetHostBound(edgeID, false)
		dispatchedBefore := h.EdgeConfig.Count()

		got := h.do(http.MethodPost, "/v1/mechops/collect/dispatch",
			map[string]any{"edge_id": edgeID}, super)
		if got.Status != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body %.300s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.conflict" {
			t.Fatalf("code = %q, want mechops.conflict", env.Code)
		}
		if after := h.EdgeConfig.Count(); after != dispatchedBefore {
			t.Fatalf("未绑定 host 的 Edge 仍被下发 %d 次，want 0", after-dispatchedBefore)
		}

		// 正向对照：绑定后同一条请求必须成功（避免"全拒绝也算通过"）
		h.Edges.SetHostBound(edgeID, true)
		ok := h.do(http.MethodPost, "/v1/mechops/collect/dispatch",
			map[string]any{"edge_id": edgeID}, super)
		if ok.Status != http.StatusOK {
			t.Fatalf("绑定后 dispatch: status = %d, want 200 (body %.300s)", ok.Status, ok.Body)
		}
		if after := h.EdgeConfig.Count(); after != dispatchedBefore+1 {
			t.Fatalf("绑定后下发次数 = %d, want %d", after-dispatchedBefore, 1)
		}
	})

	// ---- ② Accepted:0 必须显式暴露 + 采集健康告警 =1（P3）----
	t.Run("Accepted:0 不静默", func(t *testing.T) {
		// 取一台**有采集目标**的资源：/collect/health 的 streak 来自该资源的
		// consecutive_failures，所以必须通过 target → resource 关联上。
		var targetResourceID uint64
		for _, tg := range h.DS.CollectTargets {
			if tg.EdgeID == edgeID && tg.ResourceID != nil {
				targetResourceID = *tg.ResourceID
				break
			}
		}
		if targetResourceID == 0 {
			t.Fatal("fixture has no collect target bound to a resource")
		}
		for _, r := range h.DS.Resources {
			if r.ID == targetResourceID {
				h.resetStatus(r.ID)
			}
		}

		p3Before := h.countCollectDegradedAlerts(t)

		// 连续 3 个采集周期「Accepted:0」= 连续失败 3 次（DegradedFailures=3）
		for i := 0; i < 3; i++ {
			if err := h.Domain.ApplyFailure(context.Background(), targetResourceID, "accepted_zero"); err != nil {
				t.Fatalf("round %d ApplyFailure: %v", i+1, err)
			}
		}

		// 资源进入 degraded（状态机侧证据）
		if got := h.statusOf(targetResourceID).Status; got != "degraded" {
			t.Fatalf("status = %q, want degraded", got)
		}

		// /collect/health 显式暴露：streak > 0（不得静默）
		got := h.do(http.MethodGet, "/v1/mechops/collect/health?edge_id="+uitoa(edgeID), nil, super)
		if got.Status != http.StatusOK {
			t.Fatalf("collect/health: status = %d (body %.300s)", got.Status, got.Body)
		}
		var payload struct {
			Items []struct {
				TargetKey       string `json:"target_key"`
				State           string `json:"state"`
				LastError       string `json:"last_error"`
				Accepted0Streak int    `json:"accepted_0_streak"`
				BufferDepth     int    `json:"buffer_depth"`
				BufferOverflow  bool   `json:"buffer_overflow"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		got.JSON(t, &payload)
		if payload.Total == 0 || len(payload.Items) == 0 {
			t.Fatalf("/collect/health 为空，want 至少 1 条目标")
		}
		var streak int
		for _, it := range payload.Items {
			if it.Accepted0Streak > streak {
				streak = it.Accepted0Streak
			}
		}
		if streak == 0 {
			t.Errorf("/collect/health 的 accepted_0_streak 全为 0 —— Accepted:0 被静默了"+
				"（SRS #70② 要求显式暴露；payload=%s）", got.Body)
		}

		// 采集健康告警 =1（P3）
		if delta := h.countCollectDegradedAlerts(t) - p3Before; delta != 1 {
			t.Errorf("采集健康告警增量 = %d, want 1（P3、rule=%q）", delta, "mechops_collect_degraded")
		}
		var inc alertmodel.Incident
		if err := h.DB.Where("rule = ?", "mechops_collect_degraded").First(&inc).Error; err != nil {
			t.Fatalf("load collect-degraded incident: %v", err)
		}
		if inc.Severity != "warning" {
			t.Errorf("采集健康告警 severity = %q, want warning（P3 → warning）", inc.Severity)
		}
		if got := h.countRows("alert_events"); got == 0 {
			t.Error("一次告警都没落事件")
		}
	})
}

// countCollectDegradedAlerts counts the FR-204 collection-health incidents.
func (h *harness) countCollectDegradedAlerts(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := h.DB.Model(&alertmodel.Incident{}).
		Where("rule = ?", "mechops_collect_degraded").Count(&n).Error; err != nil {
		t.Fatalf("count collect-degraded incidents: %v", err)
	}
	return n
}

// TestSRS81_50_Note records that SRS 8.1 #50 is blocked by a missing Edge-side
// metric rather than by the harness: the 250-camera cadence assertion reads
// `mechops_camera_probe_total{level,result}`, which the Edge adapter does not
// publish yet (batch 6 did not cover it). The 20ms fake device and the
// retry_max=0 profile are already available in tests/mechops/fixtures.
func TestSRS81_50_Note(t *testing.T) {
	t.Log("FAIL（未实现）：#50 需要 Edge 侧 mechops_camera_probe_total{level,result}，" +
		"批 6 未实现该分级探测计数；夹具侧 20ms 假设备与 retry_max=0 已就绪，" +
		"指标落地后即可补齐（无需真实设备）")
}

// silence unused import when the file is trimmed during refactors
var _ = mechops.StatusDegraded
var _ = time.Now
