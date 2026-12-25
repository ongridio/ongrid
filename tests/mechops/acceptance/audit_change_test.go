package acceptance

// SRS 8.1 #29 — FR-602：状态迁移 + 配置变更各自的留痕形状.
//
// 两半：
//  1. 状态迁移 1 次 → `mechops_status_history` 增量 =1，且含
//     `from_status` / `to_status` / `reason_code`；
//  2. 采集配置变更 1 次 → `audit_logs` 的 payload 含**旧/新摘要各 1**
//     （`{"before": {...}, "after": {...}}`）。
//
// 第 2 半是 D-24：v0.9 的实现只把新值铺平存进 payload（如 profile update 只有
// `{"enabled":…, "interval_seconds":…}`），审计行无法回答「改了什么」。
// `audit_change.go` 落地后改为「只记变更字段的 before/after」，本用例是它的护栏：
// 除了要求两个键都在，还要求 `before` 真的是改前的值（防止把 after 复制成
// before 糊过去），并要求未改动的字段不出现在 diff 里（防止退化成整行快照）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// TestSRS81_29_ConfigChangeAuditCarriesBeforeAfter is SRS 8.1 #29 (FR-602).
func TestSRS81_29_ConfigChangeAuditCarriesBeforeAfter(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	// ---------- 第 1 半：状态迁移 1 次 ----------
	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	prev := h.statusOf(res.ID).Status
	if prev == mechops.StatusMaintenance {
		t.Fatalf("夹具前置不满足：资源 %d 当前已是 maintenance，需要一个可迁移的起始状态", res.ID)
	}
	beforeRows := h.countRows("mechops_status_history")

	manual := h.do(http.MethodPatch, "/v1/mechops/status/manual", map[string]any{
		"resource_id": res.ID, "status": mechops.StatusMaintenance, "reason": "fx29_manual",
	}, super)
	if manual.Status != http.StatusOK {
		t.Fatalf("手动置 maintenance: status = %d (body %.300s)", manual.Status, manual.Body)
	}

	if delta := h.countRows("mechops_status_history") - beforeRows; delta != 1 {
		t.Fatalf("status_history 增量 = %d, want 1（一次迁移只落一行）", delta)
	}
	var row mechops.StatusHistory
	if err := h.DB.Where("resource_id = ?", res.ID).Order("id desc").First(&row).Error; err != nil {
		t.Fatalf("load latest history row: %v", err)
	}
	if row.FromStatus != prev {
		t.Errorf("from_status = %q, want %q", row.FromStatus, prev)
	}
	if row.ToStatus != mechops.StatusMaintenance {
		t.Errorf("to_status = %q, want %q", row.ToStatus, mechops.StatusMaintenance)
	}
	if row.ReasonCode == "" {
		t.Error("reason_code 为空 —— 迁移行必须能回答「为什么」")
	}

	// ---------- 第 2 半：配置变更的旧/新摘要 ----------
	listed := h.do(http.MethodGet, "/v1/mechops/collect/profiles?page_size=50", nil, super)
	var profiles resourceListOf[mechops.CollectProfile]
	listed.JSON(t, &profiles)
	if len(profiles.Items) == 0 {
		t.Fatalf("夹具前置不满足：mechops_collect_profiles 期望 ≥1 行，实际 0 行")
	}
	target := profiles.Items[0]
	oldInterval := target.IntervalSeconds
	newInterval := oldInterval + 15 // 仍然 ≥ ONGRID_MECHOPS_COLLECT_MIN_INTERVAL_SECONDS(15)

	// PATCH 整个对象（值语义的 UpdateCollectProfile 会把缺省字段写成零值，
	// 只发一个字段会让「未改动字段不该进 diff」的断言失真）。
	body := map[string]any{
		"name": target.Name, "protocol": target.Protocol, "adapter_key": target.AdapterKey,
		"interval_seconds": newInterval, "timeout_ms": target.TimeoutMS,
		"retry_max": target.RetryMax, "enabled": target.Enabled,
		"spec_json": target.SpecJSON,
	}
	patched := h.do(http.MethodPatch,
		"/v1/mechops/collect/profiles/"+uitoa(target.ID), body, super)
	if patched.Status != http.StatusOK {
		t.Fatalf("PATCH profile: status = %d (body %.300s)", patched.Status, patched.Body)
	}

	// 取该次变更的审计行（最后一条 profile.update）。
	rows := h.auditRows(auditmodel.StatusSuccess)
	var entry *auditmodel.Log
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Action == auditmodel.ActionMechopsProfileUpdate {
			entry = &rows[i]
			break
		}
	}
	if entry == nil {
		t.Fatal("没有找到 ActionMechopsProfileUpdate 的审计行")
	}
	if entry.PayloadJSON == "" {
		t.Fatal("审计行 PayloadJSON 为空 —— 配置变更必须留摘要")
	}
	var payload struct {
		Before map[string]any `json:"before"`
		After  map[string]any `json:"after"`
	}
	if err := json.Unmarshal([]byte(entry.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 不是 {before,after} 结构：%v (raw=%.300s)", err, entry.PayloadJSON)
	}
	if payload.Before == nil || payload.After == nil {
		t.Fatalf("payload 缺 before/after 之一（SRS #29 要求旧/新摘要各 1）：%.300s", entry.PayloadJSON)
	}
	t.Logf("info: 配置变更审计 before=%v after=%v", payload.Before, payload.After)
	// after 是新值
	gotNew, ok := payload.After["interval_seconds"]
	if !ok {
		t.Fatalf("after 里没有 interval_seconds：%.300s", entry.PayloadJSON)
	}
	if toInt(gotNew) != newInterval {
		t.Errorf("after.interval_seconds = %v, want %d", gotNew, newInterval)
	}
	// before 必须真的是改前的值（防「把 after 复制成 before」）
	gotOld, ok := payload.Before["interval_seconds"]
	if !ok {
		t.Fatalf("before 里没有 interval_seconds —— 旧摘要缺失：%.300s", entry.PayloadJSON)
	}
	if toInt(gotOld) != oldInterval {
		t.Errorf("before.interval_seconds = %v, want %d（旧摘要必须是改前的值，不是 after 的副本）",
			gotOld, oldInterval)
	}
	// 只记变更字段：未改动的 name 不应出现在 diff 里
	if _, present := payload.After["name"]; present {
		t.Errorf("未改动的 name 出现在 after 里 —— diff 退化成了整行快照：%.300s",
			entry.PayloadJSON)
	}
	if _, present := payload.Before["name"]; present {
		t.Errorf("未改动的 name 出现在 before 里 —— diff 退化成了整行快照：%.300s",
			entry.PayloadJSON)
	}
	// FR-602：凭据材料绝不进审计 payload
	for _, needle := range []string{"credential_ref", "secret", "password", "v1:sealed"} {
		if strings.Contains(entry.PayloadJSON, needle) {
			t.Errorf("审计 payload 含凭据字段 %q：%.300s", needle, entry.PayloadJSON)
		}
	}
}

// toInt normalises the JSON number/float forms a diff map can carry.
func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return -1
	}
}
