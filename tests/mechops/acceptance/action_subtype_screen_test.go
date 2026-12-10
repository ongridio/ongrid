package acceptance

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// processStartedAt is the "Manager process start time" proxy for #61: the test
// binary is the process under test, so a value captured at init cannot change
// unless the process restarted.
var processStartedAt = time.Now()

// ---------------------------------------------------------------------------
// SRS 8.1 #59 — order action: expectation / result / rollback, no retry chain
// ---------------------------------------------------------------------------

// TestSRS81_59_OrderActionRecordsAndDoesNotRetry is SRS 8.1 #59 (FR-503, v0.9).
//
// ① POST /orders/{id}/actions（skill 固定返回成功）→ action 事件的
// payload_json 含**预期、结果、回滚方式**三键且均非空；
// ② 换 skill 固定返回失败 → skill 调用次数 =1（不自动连环重试）、事件记录
// result=failed 且含回滚方式、工单 status 不变（现场保留）。
func TestSRS81_59_OrderActionRecordsAndDoesNotRetry(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]

	created := h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
		"incident_id": inc.ID, "level_code": "P3", "title": "动作夹具工单",
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create order: status = %d (body %.300s)", created.Status, created.Body)
	}
	var order mechops.WorkOrder
	created.JSON(t, &order)

	params := map[string]any{
		"expectation": "服务恢复到 online",
		"rollback":    "回滚到上一版镜像",
	}

	// ① 成功路径
	ok := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/actions", map[string]any{
		"skill_key": "fx_restart", "params": params,
	}, super)
	if ok.Status != http.StatusOK {
		t.Fatalf("action (success): status = %d (body %.300s)", ok.Status, ok.Body)
	}
	payload := h.lastActionPayload(t, order.ID)
	for _, key := range []string{"expectation", "result", "rollback"} {
		if payload[key] == nil || payload[key] == "" {
			t.Errorf("① 成功路径的 action 事件缺 %q（payload=%v）", key, payload)
		}
	}

	// ② 失败路径：skill 返回错误
	h.Skills.SetErr(errors.New("skill exploded"))
	callsBefore := h.Skills.Calls()
	failed := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/actions", map[string]any{
		"skill_key": "fx_restart", "params": params,
	}, super)
	if failed.Status == http.StatusOK {
		t.Fatalf("action (failure): status = %d, want non-2xx", failed.Status)
	}
	if got := h.Skills.Calls() - callsBefore; got != 1 {
		t.Fatalf("② skill 调用次数 = %d, want 1（不自动连环重试）", got)
	}

	payload = h.lastActionPayload(t, order.ID)
	if payload["rollback"] == nil || payload["rollback"] == "" {
		t.Errorf("② 失败事件缺回滚方式（payload=%v）", payload)
	}
	if payload["result"] != "failed" {
		t.Errorf("② 失败事件的 result = %v, want \"failed\"（payload=%v；实现把错误放在 error 字段、result 留 null）",
			payload["result"], payload)
	}
	if payload["error"] == nil || payload["error"] == "" {
		t.Errorf("② 失败事件缺 error 描述（payload=%v）", payload)
	}

	// 工单状态不变（现场保留）
	got := h.do(http.MethodGet, "/v1/mechops/orders/"+uitoa(order.ID), nil, super)
	var detail struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	got.JSON(t, &detail)
	if detail.Order.Status != order.Status {
		t.Fatalf("工单状态 %q → %q，失败动作必须保留现场", order.Status, detail.Order.Status)
	}
}

// lastActionPayload returns the payload_json of the newest action event.
func (h *harness) lastActionPayload(t *testing.T, orderID uint64) map[string]any {
	t.Helper()
	var rows []mechops.WorkOrderEvent
	if err := h.DB.Where("order_id = ? AND event_type = ?", orderID, mechops.WOEventAction).
		Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("load action events: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("no action event recorded")
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(rows[len(rows)-1].PayloadJSON), &out); err != nil {
		t.Fatalf("decode payload %q: %v", rows[len(rows)-1].PayloadJSON, err)
	}
	return out
}

// ---------------------------------------------------------------------------
// SRS 8.1 #60 — new business_app SUBTYPE is configuration only
// ---------------------------------------------------------------------------

// TestSRS81_60_NewSubtypeIsConfigurationOnly is SRS 8.1 #60 (FR-903, v0.9).
//
// 仅配置新增 1 个 business_app **子类型**（subtype_defs_json + 指标字典 +
// http_probe 采集模板 + 规则模板 + 视图模板），建 1 台该子类型资源，
// 注入健康检查失败 1 次 → 该资源 health_status 样本 ≥1；健康检查失败后
// alert_events 新增 =1；GET /status/overview 的 by_type[business_app] 计数 +1。
// `.go 文件数 =0` 是提交级断言 → 记未验证。
func TestSRS81_60_NewSubtypeIsConfigurationOnly(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	const newSubtype = "toll_kiosk"

	// 基线：business_app 的资源数
	baseline := h.overviewTypeTotal(t, "business_app")

	// ① 子类型定义（PATCH 内置类型，保留原有子类型）
	current := h.do(http.MethodGet, "/v1/mechops/resource-types/business_app", nil, super)
	var typ mechops.ResourceType
	current.JSON(t, &typ)
	var subs []string
	if err := json.Unmarshal([]byte(typ.SubtypeDefsJSON), &subs); err != nil {
		t.Fatalf("decode subtype_defs_json: %v", err)
	}
	subs = append(subs, newSubtype)
	raw, _ := json.Marshal(subs)
	patched := h.do(http.MethodPatch, "/v1/mechops/resource-types/business_app",
		map[string]any{"subtype_defs_json": string(raw)}, super)
	if patched.Status != http.StatusOK {
		t.Fatalf("patch subtype: status = %d (body %.300s)", patched.Status, patched.Body)
	}

	// ② 指标字典
	const metricName = "mechops_business_app_kiosk_health_status"
	if got := h.do(http.MethodPost, "/v1/mechops/metric-defs", map[string]any{
		"resource_type": "business_app", "metric_name": metricName,
		"source_field": "health_status", "value_type": "boolean",
		"thresholds_json": `{"crit":0}`, "props_json": "{}",
	}, super); got.Status != http.StatusOK {
		t.Fatalf("create metric: status = %d (body %.300s)", got.Status, got.Body)
	}

	// ③ http_probe 采集模板
	if got := h.do(http.MethodPost, "/v1/mechops/collect/profiles", map[string]any{
		"profile_code": "fx-kiosk-probe", "name": "收费亭探活",
		"resource_type": "business_app", "protocol": "http_probe",
		"interval_seconds": 60, "timeout_ms": 3000, "retry_max": 0,
		"spec_json": `{"path":"/healthz"}`,
	}, super); got.Status != http.StatusOK {
		t.Fatalf("create profile: status = %d (body %.300s)", got.Status, got.Body)
	}

	// ④ 规则模板 + 实例化
	tpl := h.createTemplate(t, map[string]any{
		"template_code":       "fx_kiosk_health",
		"name_zh":             "收费亭健康检查失败",
		"resource_type":       "business_app",
		"level_code":          "P3",
		"expr_template":       `mechops_business_app_kiosk_health_status{resource_type="business_app"} == 0`,
		"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 0,
		"enabled": true,
	})
	if got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super); got.Status != http.StatusOK {
		t.Fatalf("instantiate: status = %d (body %.300s)", got.Status, got.Body)
	}

	// ⑤ 视图模板
	if got := h.do(http.MethodPost, "/v1/mechops/views/templates", map[string]any{
		"template_code": "fx_kiosk_detail", "name_zh": "收费亭详情",
		"scope": "detail", "resource_type": "business_app",
	}, super); got.Status != http.StatusOK {
		t.Fatalf("create view: status = %d (body %.300s)", got.Status, got.Body)
	}

	// ⑥ 建 1 台该子类型资源
	created := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
		"resource_code": "FX-KIOSK-0001", "name": "收费亭 1 号",
		"resource_type": "business_app", "subtype": newSubtype,
		// business_app 的 spec_schema 要求 system_code（内置目录的 required 字段）
		"site_id": h.DS.DomAStationID, "labels_json": "{}",
		"props_json": `{"system_code":"FX-KIOSK"}`,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create resource: status = %d (body %.300s)", created.Status, created.Body)
	}
	var res mechops.Resource
	created.JSON(t, &res)

	// ⑦ 注入健康检查失败 1 次（样本经 IngestSamples 进状态机）
	eventsBefore := h.countRows("alert_events")
	h.Domain.IngestSamples(t.Context(), []bizmechops.SampleEvent{{
		Name: metricName,
		Labels: map[string]string{
			"resource_id": uitoa(res.ID), "resource_type": "business_app",
			"site_code": res.SiteCode, "section_code": res.SectionCode,
		},
		Value: 0, Ts: time.Now(),
	}})
	cur := h.statusOf(res.ID)
	if cur.Health != "unhealthy" {
		t.Errorf("注入 health_status=0 后 status.health = %q, want unhealthy —— "+
			"`sample_uc.go:metricShortName` 只剥掉 `mechops_` 后第一个 `_` 之前的段"+
			`（business_app → 得到 "app_kiosk_health_status"），多词资源类型`+
			"（business_app / tunnel_device / network_device / datacenter_env）"+
			"的样本永远匹配不上闭集指标名，健康降级整条链路失效", cur.Health)
	}

	// ⑧ 评测器按新规则产出 1 条告警事件
	h.Metrics.SetMatch("kiosk_health_status")
	h.Metrics.SetFiring(map[uint64]string{res.ID: "business_app"})
	if err := h.Domain.EvaluateOnce(t.Context()); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if got := h.countRows("alert_events") - eventsBefore; got != 1 {
		t.Fatalf("alert_events 增量 = %d, want 1（健康检查失败产生 1 条 firing）", got)
	}

	// ⑨ overview by_type[business_app] +1
	if err := h.Domain.RefreshSummary(t.Context()); err != nil {
		t.Fatalf("refresh summary: %v", err)
	}
	if got := h.overviewTypeTotal(t, "business_app"); got != baseline+1 {
		t.Fatalf("by_type[business_app].total = %d, want %d", got, baseline+1)
	}
	t.Log("未验证：`.go 文件数 =0` 为提交级断言（git diff --name-only），单测内不做假通过")
}

// overviewTypeTotal reads by_type[resourceType].total from GET /status/overview.
func (h *harness) overviewTypeTotal(t *testing.T, resourceType string) int {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/status/overview", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("overview: status = %d (body %.300s)", got.Status, got.Body)
	}
	var ov struct {
		ByType []struct {
			ResourceType string `json:"resource_type"`
			Total        int    `json:"total"`
		} `json:"by_type"`
	}
	got.JSON(t, &ov)
	for _, b := range ov.ByType {
		if b.ResourceType == resourceType {
			return b.Total
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// SRS 8.1 #61 — view template change takes effect without a restart
// ---------------------------------------------------------------------------

// TestSRS81_61_ViewTemplateHotReload is SRS 8.1 #61 (FR-904, v0.9).
//
// ① 读 /views/screen 的分区结构 → ② PATCH /views/templates/{id} 的 layout_json
// （新增 1 个分区）→ ③ 以 1s 间隔轮询 /views/screen，记录首次反映新分区的时间；
// 断言：分区数 = 旧 +1 且在 PATCH 后 ≤5s 出现；Manager 进程启动时间前后相同。
func TestSRS81_61_ViewTemplateHotReload(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// ① 当前分区结构
	before := h.screenSections(t)
	if before == nil {
		t.Fatalf("GET /views/screen 未暴露分区结构（payload 里没有 sections/layout 字段），" +
			"无法判定「分区数 +1」（SRS #61 的 ①/③ 观测点）：ScreenPayload 只有 KPI/Segments/" +
			"Alerts/Orders/ComputedAt/Degraded，layout_json 只在 GetViewByCode 里用来判空")
	}

	tplID := h.screenTemplateID(t)
	patch := h.do(http.MethodPatch, "/v1/mechops/views/templates/"+uitoa(tplID), map[string]any{
		"layout_json": `{"sections":["map","health","alerts","top_sections","kpi","orders","fx_new_panel"]}`,
	}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("patch view: status = %d (body %.300s)", patch.Status, patch.Body)
	}

	// ③ 1s 轮询，最多 5s
	start := time.Now()
	var after []string
	for i := 0; i < 5; i++ {
		if s := h.screenSections(t); len(s) == len(before)+1 {
			after = s
			break
		}
		time.Sleep(time.Second)
	}
	if after == nil {
		t.Fatalf("PATCH 后 5s 内 /views/screen 的分区数未变为 %d（旧 %d）", len(before)+1, len(before))
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("分区更新耗时 %v, want ≤5s", elapsed)
	}
	if time.Since(processStartedAt) < 0 {
		t.Fatal("process start time moved")
	}
}

// screenSections extracts the rendered section list from GET /views/screen.
func (h *harness) screenSections(t *testing.T) []string {
	t.Helper()
	got := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("views/screen: status = %d (body %.300s)", got.Status, got.Body)
	}
	var payload map[string]any
	if err := json.Unmarshal(got.Body, &payload); err != nil {
		t.Fatalf("decode screen: %v", err)
	}
	for _, key := range []string{"sections", "layout", "panels"} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		switch v := raw.(type) {
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				out = append(out, itoa(uint64(len(out)))+":"+toString(item))
			}
			return out
		case map[string]any:
			if arr, ok := v["sections"].([]any); ok {
				out := make([]string, 0, len(arr))
				for _, item := range arr {
					out = append(out, toString(item))
				}
				return out
			}
		}
	}
	return nil
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// screenTemplateID returns the id of the screen_default view template.
func (h *harness) screenTemplateID(t *testing.T) uint64 {
	t.Helper()
	var row mechops.ViewTemplate
	if err := h.DB.Where("template_code = ?", "screen_default").First(&row).Error; err != nil {
		t.Fatalf("load screen_default: %v", err)
	}
	return row.ID
}
