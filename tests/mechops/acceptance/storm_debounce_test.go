package acceptance

import (
	"context"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #51 — storm shaping: 200 distinct keys vs 200 repeats of one key
// ---------------------------------------------------------------------------

// stormStack builds the evaluator + delivery chain with ONE rule pinned to ONE
// channel, so the storm assertions can count incidents / suppressions /
// deliveries without unrelated noise.
func stormStack(tb testing.TB, templateCode string, pinnedChannel uint64) *channelStack {
	tb.Helper()
	stack := newChannelStack(tb)
	ctx := context.Background()
	tpl := &mechops.RuleTemplate{
		TemplateCode: templateCode, NameZh: templateCode, NameEn: templateCode,
		ResourceType: "server", LevelCode: "P2",
		MetricName:    "mechops_server_reachable",
		ExprTemplate:  `mechops_server_reachable{resource_type="server"} == 0`,
		ConditionJSON: "{}", DebounceSeconds: 0, JoinMode: "all",
		SuppressKey: "server:" + templateCode, MappedSeverity: mechops.SeverityForLevel("P2"),
		NotifyChannelIDsJSON: "[" + uitoa(pinnedChannel) + "]", AnnotationsJSON: "{}",
		DefaultActionsJSON: "[]", ScopeType: "global", Enabled: true, Version: 1,
	}
	if err := stack.DB.Create(tpl).Error; err != nil {
		tb.Fatalf("seed storm template: %v", err)
	}
	if _, err := stack.Domain.InstantiateRuleTemplate(ctx, tpl.ID); err != nil {
		tb.Fatalf("instantiate storm template: %v", err)
	}
	return stack
}

// series100 builds n distinct hit series (one per resource id).
func distinctSeries(n int) []bizmechops.MetricSeries {
	out := make([]bizmechops.MetricSeries, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, bizmechops.MetricSeries{
			Labels: map[string]string{"resource_id": itoa(uint64(i)), "resource_type": "server"},
			Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 0}},
		})
	}
	return out
}

// TestSRS81_51_StormShaping is SRS 8.1 #51 (NFR-02③ / FR-403, v0.9 P0-5).
//
// 主支：1 个评测周期内一次性注入 200 个不同 dedupe_key 的命中（200 个资源、
// 同一 rule_key），注入后等待 ≥2 个 tick → alert_incidents 增量 =50
// （= ONGRID_MECHOPS_ALERT_STORM_MAX_PER_WINDOW）、storm_suppressed_total 增量
// =150、通知投递成功 =50。
// 对照支：同一 dedupe_key 重复命中 200 次 → incident =1、event_count =200、
// firing =1、storm_suppressed_total 增量 =0、「重复抑制」事件 =0。
func TestSRS81_51_StormShaping(t *testing.T) {
	registerMechopsMetrics()
	ctx := context.Background()

	t.Run("主支 200 个不同 dedupe_key", func(t *testing.T) {
		stack := stormStack(t, "fx_storm_distinct", fxChannelP1)
		ruleKey := "mechops_fx_storm_distinct"

		stack.Metrics.series = distinctSeries(200)
		baseStorm := testutil.ToFloat64(
			bizmechops.MechopsStormSuppressedTotal.WithLabelValues(ruleKey))
		incidentsBefore := stack.countIncidents()
		deliveriesBefore := stack.countDeliveries()

		// tick 1
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		// 再等 1 个 tick（SRS：注入后等待 ≥2 个 tick）
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 2: %v", err)
		}

		inc := stack.countIncidents() - incidentsBefore
		storm := testutil.ToFloat64(
			bizmechops.MechopsStormSuppressedTotal.WithLabelValues(ruleKey)) - baseStorm
		deliveries := stack.countDeliveries() - deliveriesBefore

		if inc != 50 {
			t.Errorf("alert_incidents 增量 = %d, want 50 (= ONGRID_MECHOPS_ALERT_STORM_MAX_PER_WINDOW，"+
				"在 60s 窗口内累计；若第二轮又放行 50 条，说明配额是「按轮重置」而不是「按窗口」)", inc)
		}
		if storm != 150 {
			t.Errorf("storm_suppressed_total 增量 = %v, want 150", storm)
		}
		if deliveries != 50 {
			t.Errorf("通知投递成功 = %d, want 50（被放行者照常通知，S-5）", deliveries)
		}
	})

	t.Run("对照支 同 dedupe_key 重复 200 次", func(t *testing.T) {
		stack := stormStack(t, "fx_storm_same", fxChannelP1)
		ruleKey := "mechops_fx_storm_same"

		stack.Metrics.series = []bizmechops.MetricSeries{{
			Labels: map[string]string{"resource_id": "1", "resource_type": "server"},
			Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 0}},
		}}
		baseStorm := testutil.ToFloat64(
			bizmechops.MechopsStormSuppressedTotal.WithLabelValues(ruleKey))
		incidentsBefore := stack.countIncidents()

		for tick := 0; tick < 200; tick++ {
			if err := stack.Domain.EvaluateOnce(ctx); err != nil {
				t.Fatalf("tick %d: %v", tick+1, err)
			}
		}

		if got := stack.countIncidents() - incidentsBefore; got != 1 {
			t.Errorf("alert_incidents 增量 = %d, want 1（去重路径）", got)
		}
		var row alertmodel.Incident
		if err := stack.DB.Where("rule = ?", ruleKey).First(&row).Error; err != nil {
			t.Fatalf("load incident: %v", err)
		}
		if row.EventCount != 200 {
			t.Errorf("event_count = %d, want 200", row.EventCount)
		}
		if got := stack.countEvents(row.ID, alertmodel.EventTypeFiring); got != 1 {
			t.Errorf("firing 事件 = %d, want 1（不变量 #17）", got)
		}
		if got := stack.countEvents(row.ID, "repeat_suppressed"); got != 0 {
			t.Errorf("repeat_suppressed 事件 = %d, want 0", got)
		}
		if storm := testutil.ToFloat64(
			bizmechops.MechopsStormSuppressedTotal.WithLabelValues(ruleKey)) - baseStorm; storm != 0 {
			t.Errorf("storm_suppressed_total 增量 = %v, want 0", storm)
		}
	})
}

func (s *channelStack) countIncidents() int64 {
	var n int64
	s.DB.Model(&alertmodel.Incident{}).Count(&n)
	return n
}

func (s *channelStack) countEvents(incidentID uint64, eventType string) int64 {
	var n int64
	s.DB.Model(&alertmodel.Event{}).
		Where("incident_id = ? AND event_type = ?", incidentID, eventType).Count(&n)
	return n
}

// ---------------------------------------------------------------------------
// SRS 8.1 #52 — debounce: exactly one notification, and reopened not throttled
// ---------------------------------------------------------------------------

// TestSRS81_52_DebounceNotificationOnce is SRS 8.1 #52 (FR-403 / NFR-02, D-3).
//
// 模板 debounce_seconds=60：
//   - 持续命中 ≥60s → 恰 1 条通知（首条通知发出时 now − first_fired_at ≥ 60s）
//   - 命中 <60s 即停止 → 通知 =0
//   - 该规则 incident 静默后恢复、再次命中（reopened 路径）→ 同样恰发 1 条
//
// 三支 incident 均 =1。
func TestSRS81_52_DebounceNotificationOnce(t *testing.T) {
	ctx := context.Background()

	t.Run("持续命中 ≥60s 恰发 1 条", func(t *testing.T) {
		stack := newNotifyStack(t, 60)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		id := mechopsIncidentID(t, stack.DB)
		if rows := deliveryRows(t, stack.DB, id); len(rows) != 0 {
			t.Fatalf("去抖窗口内的通知 = %d, want 0（now − first_fired_at < 60s）", len(rows))
		}

		backdateFirstFired(t, stack.DB, id, 61*time.Second)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		rows := deliveryRows(t, stack.DB, id)
		if len(rows) != 1 {
			t.Fatalf("持续命中 ≥60s 后通知 = %d, want 恰 1 条", len(rows))
		}
		var inc alertmodel.Incident
		if err := stack.DB.Where("id = ?", id).First(&inc).Error; err != nil {
			t.Fatalf("load incident: %v", err)
		}
		if rows[0].CreatedAt.Sub(inc.FirstFiredAt) < 60*time.Second {
			t.Fatalf("首条通知发出时 now − first_fired_at = %v, want ≥60s",
				rows[0].CreatedAt.Sub(inc.FirstFiredAt))
		}
		// 再命中一轮不得重复发
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 3: %v", err)
		}
		if got := len(deliveryRows(t, stack.DB, id)); got != 1 {
			t.Fatalf("第三轮后通知 = %d, want 1", got)
		}
	})

	t.Run("命中 <60s 即停止 通知 =0", func(t *testing.T) {
		stack := newNotifyStack(t, 60)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		id := mechopsIncidentID(t, stack.DB)
		// 停止命中 → 下一轮恢复（resolve）
		stack.Metrics.series = nil
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if rows := deliveryRows(t, stack.DB, id); len(rows) != 0 {
			t.Fatalf("命中不足 60s 就恢复，通知 = %d, want 0", len(rows))
		}
		var inc alertmodel.Incident
		if err := stack.DB.Where("id = ?", id).First(&inc).Error; err != nil {
			t.Fatalf("load incident: %v", err)
		}
		if inc.Status != "resolved" {
			t.Fatalf("status = %q, want resolved", inc.Status)
		}
	})

	t.Run("reopened 路径恰发 1 条", func(t *testing.T) {
		stack := newNotifyStack(t, 60)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		id := mechopsIncidentID(t, stack.DB)
		backdateFirstFired(t, stack.DB, id, 61*time.Second)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if got := len(deliveryRows(t, stack.DB, id)); got != 1 {
			t.Fatalf("firing 通知 = %d, want 1", got)
		}

		// 恢复 → resolved
		stack.Metrics.series = nil
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("recovery tick: %v", err)
		}
		var inc alertmodel.Incident
		if err := stack.DB.Where("id = ?", id).First(&inc).Error; err != nil {
			t.Fatalf("reload: %v", err)
		}
		if inc.Status != "resolved" {
			t.Fatalf("恢复后 status = %q, want resolved", inc.Status)
		}

		// 再次命中 → reopened，去抖不应拦截
		firing := []bizmechops.MetricSeries{{
			Labels: map[string]string{"resource_id": itoa(stack.Resource), "resource_type": "server"},
			Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 0}},
		}}
		stack.Metrics.series = firing
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("reopen tick: %v", err)
		}
		if got := countStr(incidentEvents(t, stack.DB, id), alertmodel.EventTypeReopened); got != 1 {
			t.Fatalf("reopened 事件 = %d, want 1（events=%v）", got, incidentEvents(t, stack.DB, id))
		}
		// reopened 同样受 60s 去抖窗口约束（S-4 只禁止「事件计数去抖」拦截，
		// 不豁免时间窗口），窗口内先断言不发，跨过窗口后恰发 1 条。
		if got := len(deliveryRows(t, stack.DB, id)); got != 1 {
			t.Fatalf("reopened 窗口内的通知总数 = %d, want 1（只有 firing 那条）", got)
		}
		backdateFirstFired(t, stack.DB, id, 61*time.Second)
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("post-reopen tick: %v", err)
		}
		if got := len(deliveryRows(t, stack.DB, id)); got != 2 {
			t.Fatalf("reopened 跨过去抖窗口后通知总数 = %d, want 2（firing 1 + reopened 1）", got)
		}
		// 三支 incident 各 1 条
		var n int64
		stack.DB.Model(&alertmodel.Incident{}).Where("rule = ?", acceptanceRuleKey).Count(&n)
		if n != 1 {
			t.Fatalf("incident 数 = %d, want 1", n)
		}
	})
}
