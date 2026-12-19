package mechops

// ---------------------------------------------------------------------------
// T-16 第一条追加验收（方案 §2.4.1）：深采期间暂停 collect_overdue 判定
//
// 基线是 2×interval：5 秒深采档下，10 秒没有成功样本就报采集过期。排障的人
// 开深采是为了看波形，结果先收到一条"采集失败" —— 而且它不是假警报，是真
// 按规则算出来的，最容易被当成设备问题去查。
// ---------------------------------------------------------------------------

import (
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/edgeagent/plugins"
)

func TestOverdueFlagIsSuppressedDuringDeepDive(t *testing.T) {
	p := New(nil, func() uint64 { return 1 }, nil)
	// 12 秒没有成功样本；5 秒档的阈值是 10 秒 —— 已越过。
	p.targets["cam-1"] = plugins.TargetHealth{
		ID: "cam-1", LastSuccessAt: time.Now().Add(-12 * time.Second),
	}

	// 先验基线：普通 5 秒档本来就该报。这一步如果为 0，说明下面的断言
	// 证明不了"抑制生效"（可能是别的原因让它是 0）。
	if got := p.overdueFlag(Target{ID: "cam-1", Interval: 5}); got != 1 {
		t.Fatalf("普通 5s 档 + 12s 无样本 = %v, want 1（抑制前的基线）", got)
	}

	suppressed := p.overdueFlag(Target{ID: "cam-1", Interval: 5, SuppressOverdue: true})
	if suppressed != 0 {
		t.Fatalf("深采期 = %v, want 0（suppress_overdue 必须让过期判定恒为 0）", suppressed)
	}
}

// 抑制只作用于被标记的 target：同一条边上别的设备照常判过期。
// 否则"给一台设备开深采"会顺手把整条边的采集健康告警全关掉。
func TestOverdueSuppressionIsPerTarget(t *testing.T) {
	p := New(nil, func() uint64 { return 1 }, nil)
	old := time.Now().Add(-12 * time.Second)
	p.targets["cam-1"] = plugins.TargetHealth{ID: "cam-1", LastSuccessAt: old}
	p.targets["env-1"] = plugins.TargetHealth{ID: "env-1", LastSuccessAt: old}

	if got := p.overdueFlag(Target{ID: "cam-1", Interval: 5, SuppressOverdue: true}); got != 0 {
		t.Fatalf("被抑制的 target = %v, want 0", got)
	}
	if got := p.overdueFlag(Target{ID: "env-1", Interval: 5}); got != 1 {
		t.Fatalf("未被抑制的 target = %v, want 1（不能连带关掉别人的过期判定）", got)
	}
}

// 抑制标记要能从下发的 spec 里解析出来 —— 否则 manager 传了、Edge 不认，
// 线上表现和没做一样。
func TestParseSpecCarriesSuppressOverdue(t *testing.T) {
	ts, err := parseSpec(map[string]any{
		"targets": []any{
			map[string]any{
				"id": "cam-1", "protocol": "snmp", "interval_seconds": 5, "suppress_overdue": true,
			},
			map[string]any{
				"id": "env-1", "protocol": "snmp", "interval_seconds": 60,
			},
		},
	})
	if err != nil {
		t.Fatalf("parseSpec: %v", err)
	}
	if len(ts) != 2 {
		t.Fatalf("targets = %d, want 2", len(ts))
	}
	if !ts[0].SuppressOverdue {
		t.Fatalf("cam-1 的 suppress_overdue 没有解析出来")
	}
	if ts[1].SuppressOverdue {
		t.Fatalf("env-1 没带 suppress_overdue，却解析成了 true")
	}
}
