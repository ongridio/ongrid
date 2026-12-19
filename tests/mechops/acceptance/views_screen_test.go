package acceptance

import (
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #39 — big-screen polling cadence
// ---------------------------------------------------------------------------

// TestSRS81_39_ScreenPollingContract is SRS 8.1 #39 (FR-801 / FR-802).
//
// SRS 断言：「打开 /mechops/screen 后切到后台标签页 → 15s 窗口内新增轮询
// 请求数：前台有请求；后台新增 =0（usePoll visibility 门控）」——这必须在浏览器
// （visibilitychange + Performance/Network 观测）里判定，本仓库的 Go 测试
// 通道无法执行，记「未验证」。
//
// 本用例锁住**服务端那一半契约**：大屏模板声明的轮询周期 = 15s（SPA 按它
// 轮询），屏幕聚合与面板接口可用。后端若把周期改成别的值，这条会先红。
func TestSRS81_39_ScreenPollingContract(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	views := h.do(http.MethodGet, "/v1/mechops/views/templates?scope=screen", nil, super)
	if views.Status != http.StatusOK {
		t.Fatalf("views/templates: status = %d (body %.200s)", views.Status, views.Body)
	}
	var list struct {
		Items []struct {
			TemplateCode string `json:"template_code"`
			Scope        string `json:"scope"`
			Refresh      int    `json:"refresh_interval_seconds"`
			Enabled      bool   `json:"enabled"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	views.JSON(t, &list)
	if list.Total == 0 {
		t.Fatal("no screen view template seeded")
	}
	var screenDefault bool
	for _, v := range list.Items {
		if v.TemplateCode == "screen_default" {
			screenDefault = true
			if v.Refresh != 15 {
				t.Fatalf("screen_default refresh_interval_seconds = %d, want 15 (SRS 15s 轮询)", v.Refresh)
			}
			if !v.Enabled {
				t.Fatal("screen_default is disabled")
			}
		}
	}
	if !screenDefault {
		t.Fatal("screen_default view template missing")
	}

	// 大屏聚合与面板接口可用（前台轮询的 payload 来源）
	screen := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, sectionA)
	if screen.Status != http.StatusOK {
		t.Fatalf("views/screen: status = %d (body %.200s)", screen.Status, screen.Body)
	}
	panels := h.do(http.MethodGet, "/v1/mechops/views/panels?scope=screen", nil, sectionA)
	if panels.Status != http.StatusOK {
		t.Fatalf("views/panels: status = %d (body %.200s)", panels.Status, panels.Body)
	}
	var panelPayload struct {
		Items []map[string]any `json:"items"`
		Total int64            `json:"total"`
	}
	panels.JSON(t, &panelPayload)
	if panelPayload.Total == 0 {
		t.Fatal("screen panels is empty")
	}

	t.Log("未验证：浏览器 visibility 门控（15s 内后台新增轮询 =0）需真实浏览器/Playwright")
}

// ---------------------------------------------------------------------------
// SRS 8.1 #40 — GIS degradation signal
// ---------------------------------------------------------------------------

// TestSRS81_40_GisDegradationSignal is SRS 8.1 #40 (FR-802 / Q-14).
//
// SRS 断言（浏览器）：断开内网底图服务 → 公网地图请求 =0、DOM 出现「降级态」
// 标记与 `<svg>` 线路示意、其余分区 HTTP 均 200。DOM/公网请求一半记「未验证」。
//
// 服务端这一半是可判定的：`GET /views/screen` 的 `degraded` 字段就是 SPA 切换
// SVG 降级态的信号，它必须由 screen 模板是否存在驱动，而不是恒 false。
func TestSRS81_40_GisDegradationSignal(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	ok := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, sectionA)
	if ok.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.200s)", ok.Status, ok.Body)
	}
	var healthy screenPayloadWithDegraded
	ok.JSON(t, &healthy)
	if healthy.Degraded {
		t.Fatal("degraded = true with the seeded screen_default template present")
	}

	// 拔掉 screen 模板 → 服务端必须切换到降级态
	if err := h.DB.Where("template_code = ?", "screen_default").
		Delete(&mechops.ViewTemplate{}).Error; err != nil {
		t.Fatalf("drop screen template: %v", err)
	}
	broken := h.do(http.MethodGet, "/v1/mechops/views/screen", nil, sectionA)
	if broken.Status != http.StatusOK {
		t.Fatalf("degraded status = %d, want 200 (其余分区不中断)", broken.Status)
	}
	var degraded screenPayloadWithDegraded
	broken.JSON(t, &degraded)
	if !degraded.Degraded {
		t.Fatal("degraded = false although the screen template is gone (SPA would never fall back)")
	}
	// 降级时其余分区仍然可用（KPI 非空）
	if degraded.KPI["total"] == 0 {
		t.Fatal("degraded screen lost its KPI section")
	}

	t.Log("未验证：DOM 降级标记 / <svg> / 公网地图请求=0（需浏览器与底图服务）")
}

// screenPayloadWithDegraded extends the screen payload with the fallback flag.
type screenPayloadWithDegraded struct {
	KPI      map[string]float64 `json:"kpi"`
	Degraded bool               `json:"degraded"`
}
