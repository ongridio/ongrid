package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #36 — projection is eventually consistent and fail-closed
// ---------------------------------------------------------------------------

// TestSRS81_36_ProjectionFailClosedThenVisible is SRS 8.1 #36 (VP-6 / R-15).
//
// 投影失败注入：incident 的资源解析不到时 `ProjectScopes` 跳过该条（fail-closed）
// → `/alerts` 的 items/total 不含该 id、`GET /alerts/{id}` 拒绝；恢复后以 1s
// 间隔轮询 `GET /alerts`，**≤5s** 内可见（计时起点 = 恢复时刻，终点 = 1s 轮询
// 首次读到该 id 的时刻；依据 2s 轮询 + 单轮 ≤3s，见 HLD 5.1.14 / 不变量 #14）。
//
// 注：SRS 写的是「`ScopePort.Upsert` 打桩返回 error」，但 `ScopePort` 在本仓
// 是**调用方 scope 解析器**（`ports.go:412 Scope(ctx)`），没有 Upsert 方法；
// 投影写入走 `Alerts.UpsertScope`（store，不对外暴露打桩点）。因此这里验证
// 生产代码里**等价且真实**的 fail-closed 通路：资源解析失败 → 跳过投影 →
// 接口不可见；恢复后最终一致。
func TestSRS81_36_ProjectionFailClosedThenVisible(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	if err := h.DB.Model(&mechops.RuleTemplate{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		t.Fatalf("disable templates: %v", err)
	}
	tpl := h.createTemplate(t, map[string]any{
		"template_code": "fx_proj_rule", "name_zh": "投影夹具", "resource_type": "server",
		"level_code": "P2", "metric_name": "mechops_server_reachable",
		"expr_template":       `mechops_server_reachable{resource_type="server"} == 0`,
		"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 0,
		"enabled": true,
	})
	if got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super); got.Status != http.StatusOK {
		t.Fatalf("instantiate: status = %d", got.Status)
	}

	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	h.Metrics.SetMatch("mechops_server_reachable")
	h.Metrics.SetFiring(map[uint64]string{res.ID: "server"})
	if err := h.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	dedupeKey := "mechops:mechops_fx_proj_rule:" + uitoa(res.ID)
	var inc projIncidentRow
	if err := h.DB.Raw(`SELECT id, status FROM alert_incidents WHERE dedupe_key = ?`, dedupeKey).
		Scan(&inc).Error; err != nil {
		t.Fatalf("load incident: %v", err)
	}
	if inc.ID == 0 {
		t.Fatal("incident not created by the evaluator")
	}

	// ① 注入「投影失败」：资源暂时不可解析（软删）→ fail-closed
	// Unscoped: the soft-delete plugin would add "delete_marker = 0" to the
	// WHERE clause, so the restore below would match zero rows.
	if err := h.DB.Unscoped().Model(&mechops.Resource{}).Where("id = ?", res.ID).
		Update("delete_marker", time.Now().UnixMilli()).Error; err != nil {
		t.Fatalf("soft-delete resource: %v", err)
	}
	if _, err := h.Domain.ProjectScopes(ctx, 0); err != nil {
		t.Fatalf("project (failure injection): %v", err)
	}
	if h.alertVisible(t, dedupeKey) {
		t.Fatal("投影失败时 incident 仍然可见（应 fail-closed）")
	}
	detail := h.do(http.MethodGet, "/v1/mechops/alerts/"+uitoa(inc.ID), nil, sectionA)
	if detail.Status == http.StatusOK {
		t.Fatalf("GET /alerts/%d 在投影缺失时返回 200，want 拒绝（fail-closed）", inc.ID)
	}
	var list alertList
	h.do(http.MethodGet, "/v1/mechops/alerts?page_size=200", nil, sectionA).JSON(t, &list)
	for _, it := range list.Items {
		if it.ID == inc.ID {
			t.Fatalf("投影失败的 incident %d 出现在 /alerts 列表里", inc.ID)
		}
	}

	// ② 恢复：以 1s 间隔轮询，≤5s 内可见
	restoreAt := time.Now()
	if err := h.DB.Unscoped().Model(&mechops.Resource{}).Where("id = ?", res.ID).
		Update("delete_marker", 0).Error; err != nil {
		t.Fatalf("restore resource: %v", err)
	}
	var visibleAt time.Time
	for i := 0; i < 5; i++ {
		if _, err := h.Domain.ProjectScopes(ctx, 0); err != nil {
			t.Fatalf("project (recovery): %v", err)
		}
		if h.alertVisible(t, dedupeKey) {
			visibleAt = time.Now()
			break
		}
		time.Sleep(time.Second)
	}
	if visibleAt.IsZero() {
		t.Fatalf("恢复后 5s 内 incident %d 仍不可见（判失败；允许重跑 1 次）", inc.ID)
	}
	if elapsed := visibleAt.Sub(restoreAt); elapsed > 5*time.Second {
		t.Fatalf("恢复后可见耗时 %v, want ≤5s", elapsed)
	}
	if got := h.do(http.MethodGet, "/v1/mechops/alerts/"+uitoa(inc.ID), nil, sectionA); got.Status != http.StatusOK {
		t.Fatalf("恢复后 GET /alerts/%d status = %d, want 200", inc.ID, got.Status)
	}
}

// projIncidentRow is a minimal incident projection for the assertions.
type projIncidentRow struct {
	ID     uint64
	Status string
}

// ---------------------------------------------------------------------------
// SRS 8.1 #27 — P1 review guard on the resolved→closed edge
// ---------------------------------------------------------------------------

// TestSRS81_27_P1ReviewGuard is SRS 8.1 #27 (FR-504 / D-5).
//
// P1 工单 resolved 未复盘直接 resolved→closed → 首次 409 mechops.conflict；
// 分别以 A / D / S（本路段）token 提交 POST /orders/{id}/review → 均 200；
// S（跨路段）提交 1 次 → 403 mechops.forbidden + denied 行 =1；
// 复盘后重试 close → 200、status=closed。
func TestSRS81_27_P1ReviewGuard(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]

	created := h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
		"incident_id": inc.ID, "level_code": "P1", "title": "P1 复盘夹具",
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create P1 order: status = %d (body %.300s)", created.Status, created.Body)
	}
	var order mechops.WorkOrder
	created.JSON(t, &order)
	if order.LevelCode != "P1" {
		t.Fatalf("level_code = %q, want P1", order.LevelCode)
	}

	// pending→assigned→processing→resolved
	for _, to := range []string{"assigned", "processing", "resolved"} {
		got := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
			map[string]any{"to_status": to, "note": "fixture " + to}, super)
		if got.Status != http.StatusOK {
			t.Fatalf("transition → %s: status = %d (body %.300s)", to, got.Status, got.Body)
		}
	}

	// 未复盘直接 close → 409。**必须先标注**：T-21 的标注门禁排在复盘门禁
	// 之前（标注是全量条件、复盘是分级条件），不先标注的话这里拿到的是
	// mechops.label_required 而不是本用例要验的 mechops.conflict。
	h.putAlertLabel(inc.ID, super)
	// T-29：第一个 blocker 是"处置措施未填"，所以本次请求带上 resolution
	// （handler 先写这一列再走状态机）—— 这样 409 才会落到"复盘缺失"上，
	// 也就是本用例真正要验的那道分级门禁。
	closeAttempt := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
		map[string]any{
			"to_status": "closed", "note": "skip review",
			"resolution": "已更换交换机并复测",
		}, super)
	if closeAttempt.Status != http.StatusConflict {
		t.Fatalf("未复盘 close: status = %d, want 409 (body %.300s)", closeAttempt.Status, closeAttempt.Body)
	}
	var env errorEnvelope
	closeAttempt.JSON(t, &env)
	if env.Code != "mechops.conflict" {
		t.Fatalf("未复盘 close: code = %q, want mechops.conflict", env.Code)
	}

	reviewBody := map[string]any{
		"root_cause_class": "hardware",
		"timeline":         []string{"t0 告警", "t1 到场", "t2 恢复"},
		"improvements":     []string{"加强巡检"},
		"sla_met":          true,
	}

	// A / D / S（本路段）均可提交复盘
	for _, who := range []struct {
		name   string
		caller caller
	}{
		{"A 管理员", super},
		{"D 调度", dispatcher},
		{"S 单路段", sectionA},
	} {
		got := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/review", reviewBody, who.caller)
		if got.Status != http.StatusOK {
			t.Fatalf("%s 提交复盘: status = %d (body %.300s)", who.name, got.Status, got.Body)
		}
	}

	// S（跨路段）→ 403 + denied =1
	deniedBefore := h.deniedCount()
	cross := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/review", reviewBody, sectionB)
	if cross.Status != http.StatusForbidden {
		t.Fatalf("跨路段复盘: status = %d, want 403 (body %.300s)", cross.Status, cross.Body)
	}
	var crossEnv errorEnvelope
	cross.JSON(t, &crossEnv)
	if crossEnv.Code != "mechops.forbidden" {
		t.Fatalf("跨路段复盘: code = %q, want mechops.forbidden", crossEnv.Code)
	}
	if got := h.deniedCount() - deniedBefore; got != 1 {
		t.Fatalf("跨路段复盘的 denied 行 = %d, want 1", got)
	}

	// 复盘后重试 close → 200、status=closed。
	// T-29：处置措施随流转一起写入（被拒的那次不落库），所以重试时要一并带上。
	closed := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
		map[string]any{
			"to_status": "closed", "note": "复盘完成",
			"resolution": "已更换交换机并复测",
		}, super)
	if closed.Status != http.StatusOK {
		t.Fatalf("复盘后 close: status = %d (body %.300s)", closed.Status, closed.Body)
	}
	var detail struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	closed.JSON(t, &detail)
	if detail.Order.Status != "closed" {
		t.Fatalf("最终 status = %q, want closed", detail.Order.Status)
	}
}
