package edge

import (
	"context"
	"testing"

	model "github.com/ongridio/ongrid/internal/manager/model/edge"
)

// FetchForEdge 是 Edge 拿插件配置的唯一入口（get_plugin_configs RPC）。
// mechops 插件早已注册在 Edge 二进制里、UpsertSpec 也会写 row，但如果这个
// knownPlugins 清单漏了它，快照里就永远没有 mechops → Edge 插件槽 enabled_count
// 恒 0，采集目标和分档下发全部落空。
func TestFetchForEdgeIncludesMechopsConfig(t *testing.T) {
	ctx := context.Background()
	uc := NewPluginConfigUC(newFakePluginConfigRepo(), nil, fakeEndpointResolver{}, nil)
	spec := map[string]interface{}{
		"generation": float64(1),
		"targets": []interface{}{
			map[string]interface{}{"id": "mechops-22-3", "protocol": "onvif"},
		},
	}
	if _, err := uc.Set(ctx, 22, model.PluginNameMechOps, SetInput{Enabled: true, Spec: spec}); err != nil {
		t.Fatalf("Set(mechops): %v", err)
	}
	snap, err := uc.FetchForEdge(ctx, 22, false)
	if err != nil {
		t.Fatalf("FetchForEdge: %v", err)
	}
	cfg, ok := snap.Configs[model.PluginNameMechOps]
	if !ok {
		t.Fatal("FetchForEdge 快照缺少 mechops 插件配置：Edge 永远不会加载采集插件")
	}
	if !cfg.Enabled {
		t.Fatal("mechops 配置 enabled=false，want true（row 覆盖默认关闭）")
	}
	if len(cfg.Spec) == 0 {
		t.Fatal("mechops 配置 spec 为空，Edge 拿不到 target 列表")
	}

	// 未配置的 Edge：仍要出现在快照里且默认关闭（supervisor 才能停掉残留插件）。
	other, err := uc.FetchForEdge(ctx, 23, false)
	if err != nil {
		t.Fatalf("FetchForEdge(23): %v", err)
	}
	if c, ok := other.Configs[model.PluginNameMechOps]; !ok || c.Enabled {
		t.Fatalf("未配置 Edge 的 mechops = %+v (present=%v), want present & disabled", c, ok)
	}

	// UI 列表同样要能看到它，否则运维无法排查"配置有没有下发"。
	rows, err := uc.ListForUI(ctx, 22)
	if err != nil {
		t.Fatalf("ListForUI: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.PluginName == model.PluginNameMechOps {
			found = true
			if !r.Enabled {
				t.Fatal("ListForUI: mechops 已配置但 enabled=false")
			}
		}
	}
	if !found {
		t.Fatal("ListForUI 缺少 mechops 行")
	}
}
