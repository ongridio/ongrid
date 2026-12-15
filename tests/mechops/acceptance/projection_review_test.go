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
// SRS 8.1 #27 — P1 复盘：从"关单前置"改为"关闭后 24h 内"（PRD-001 FR-405）
// ---------------------------------------------------------------------------

// TestSRS81_27_P1ReviewAfterClose is SRS 8.1 #27 (FR-504 / D-5) 的现行为。
//
// SRS 8.1 #27 原来表述为「P1 resolved 未复盘直接 resolved→closed → 409」，与说明书
// FR-405 的「**关闭后 24 小时内**复盘」直接冲突，PRD-001 裁决① 已把它按说明书
// 改掉（说明书把这句放在 FR-405 而不是 FR-401；FR-401 的验收只写「未填处置措施
// 不能关闭」；FR-405 的三条验收都以"关单之后还能提交复盘"为前提）。
//
// 本用例保留 #27 里**仍然成立**的那一半（复盘的权限矩阵与 denied 计数），并钉住
// 新语义：
//
//	已标注 + 有处置措施、**未复盘**的 P1 关单 → 200、status=closed
//	关单那一刻冻结 review_due_at（24h 欠账的计时起点），review.state = pending
//	关单后 A / D / S（本路段）提交 POST /orders/{id}/review → 均 200（closed 放开）
//	S（跨路段）提交 1 次 → 403 mechops.forbidden + denied 行 =1
//	补了复盘 → review.state = done
func TestSRS81_27_P1ReviewAfterClose(t *testing.T) {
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

	// 关单必须先把两道门禁补齐：标注（T-21）+ 处置措施（T-29）。复盘**不用**补
	// —— 它是关单后 24h 内的欠账（FR-405），不是关单前置。
	h.putAlertLabel(inc.ID, super)
	closed := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
		map[string]any{
			"to_status": "closed", "note": "未复盘直接关单",
			"resolution": "已更换交换机并复测",
		}, super)
	if closed.Status != http.StatusOK {
		t.Fatalf("P1 未复盘关单: status = %d, want 200 (body %.300s)。"+
			"说明书 FR-405 是「关闭后 24h 内复盘」，关单前拦复盘会与说明书直接冲突",
			closed.Status, closed.Body)
	}
	var closeDetail struct {
		Order struct {
			Status      string     `json:"status"`
			ReviewDueAt *time.Time `json:"review_due_at"`
		} `json:"order"`
		Review struct {
			State string `json:"state"`
		} `json:"review"`
	}
	closed.JSON(t, &closeDetail)
	if closeDetail.Order.Status != "closed" {
		t.Fatalf("关单后 status = %q, want closed", closeDetail.Order.Status)
	}
	// 门禁摘掉之后，"24h 内复盘"全靠这一列计时。
	if closeDetail.Order.ReviewDueAt == nil {
		t.Fatal("关单时没冻结 review_due_at：这张单会永远显示 not_closed，FR-405 没有计时起点")
	}
	if closeDetail.Review.State != "pending" {
		t.Fatalf("刚关单（未复盘）的 review.state = %q, want pending", closeDetail.Review.State)
	}

	reviewBody := map[string]any{
		"root_cause_class": "hardware",
		"rework":           "no",
		"parts_used":       map[string]any{"status": "none"},
		"timeline":         []string{"t0 告警", "t1 到场", "t2 恢复"},
		"improvements":     []string{"加强巡检"},
		"sla_met":          true,
	}

	// A / D / S（本路段）均可提交复盘 —— 关单之后同样可用（SubmitReview 早就
	// 对 closed 放开，这正是"摘掉门禁却仍能复盘"的落地路径）。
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

	// 补了复盘 → review.state 立刻从 pending 变 done（补了就不算逾期，没有标记要清）。
	final := h.do(http.MethodGet, "/v1/mechops/orders/"+uitoa(order.ID), nil, super)
	if final.Status != http.StatusOK {
		t.Fatalf("GET order: status = %d (body %.300s)", final.Status, final.Body)
	}
	var finalDetail struct {
		Review struct {
			State      string     `json:"state"`
			ReviewedAt *time.Time `json:"reviewed_at"`
		} `json:"review"`
	}
	final.JSON(t, &finalDetail)
	if finalDetail.Review.State != "done" {
		t.Fatalf("关单后补复盘，review.state = %q, want done", finalDetail.Review.State)
	}
	if finalDetail.Review.ReviewedAt == nil {
		t.Fatal("关单后复盘成功却没写 review.reviewed_at")
	}
}
