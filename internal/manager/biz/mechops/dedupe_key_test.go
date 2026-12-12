package mechops

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-02 验收 ⑥：DedupeKey 的语义**一个字符不动**。
//
// 这条测试的唯一目的是"钉住当前值"，不是"验证一个算法"。T-18 之后会有人为了
// 让症状行走另一套去重去改 DedupeKey（比如加 fa 前缀、加 family 段），那会让
// 所有**在途**告警在升级瞬间换 identity：旧行按旧 key 收不到更新，新行按新 key
// 再开一条，同一条设备故障在 /alerts 里变成两行，而且 resolve 永远追不上。
// 会签单 §3 写了「`DedupeKey` 语义不动，FA 症状只是新增一种 key 变体（具体格式
// 在 T-18 定型，会签不预置）」，本期（降级版）不建症状行，所以这里的期望值就是
// 升级前的值。
func TestDedupeKeyPinnedValue(t *testing.T) {
	cases := []struct {
		ruleKey    string
		resourceID uint64
		want       string
	}{
		{"mechops_server_unreachable", 3101, "mechops:mechops_server_unreachable:3101"},
		{"server_unreachable", 3101, "mechops:server_unreachable:3101"},
		{"camera_offline", 1, "mechops:camera_offline:1"},
		{"collect_health", 0, "mechops:collect_health:0"},
	}
	for _, tc := range cases {
		if got := DedupeKey(tc.ruleKey, tc.resourceID); got != tc.want {
			t.Errorf("DedupeKey(%q, %d) = %q, want %q（去重语义被改动了，见会签单 §3）",
				tc.ruleKey, tc.resourceID, got, tc.want)
		}
	}
	// 前缀必须恰好是 "mechops:"：ActiveIncidentsByPrefix 的 seed 扫描、投影的
	// rule 前缀判定、以及 SymptomsRepo 的 scope 过滤都依赖它。
	if got := DedupeKey("x", 1); got[:len("mechops:")] != "mechops:" {
		t.Fatalf("DedupeKey 前缀 = %q, want \"mechops:\"", got)
	}
}

// ---------------------------------------------------------------------------
// fakes：只实现 EvaluateOnce 真正会碰的方法，其余靠嵌入接口继承（被调到就 panic）
// ---------------------------------------------------------------------------

type evalAlertFake struct {
	AlertRepo
	templates []*mechops.RuleTemplate
	upserts   [][]*IncidentUpsert
	events    []*AlertEventRow
	nextID    uint64
}

func newEvalAlertFake(templates ...*mechops.RuleTemplate) *evalAlertFake {
	return &evalAlertFake{templates: templates, nextID: 1}
}

func (f *evalAlertFake) EnabledRuleTemplates(_ context.Context) ([]*mechops.RuleTemplate, error) {
	return f.templates, nil
}

func (f *evalAlertFake) ListActiveSilences(_ context.Context) ([]*SilenceRow, error) {
	return nil, nil
}

func (f *evalAlertFake) UpsertIncidents(_ context.Context, batch []*IncidentUpsert) ([]*IncidentWrite, error) {
	f.upserts = append(f.upserts, batch)
	out := make([]*IncidentWrite, 0, len(batch))
	for _, b := range batch {
		row := &IncidentRow{
			ID: f.nextID, Rule: b.RuleKey, RuleName: b.RuleName, DedupeKey: b.DedupeKey,
			Severity: b.Severity, Status: "open", Title: b.Title, Summary: b.Summary,
			LabelsJSON: b.LabelsJSON, FirstFiredAt: b.FiredAt, LastFiredAt: b.FiredAt,
			EventCount: 1, FaID: b.FaScope.FaID, FaultFamily: b.FaScope.Family,
		}
		f.nextID++
		out = append(out, &IncidentWrite{Row: row, Created: true})
	}
	return out, nil
}

func (f *evalAlertFake) AppendEvent(_ context.Context, e *AlertEventRow) error {
	f.events = append(f.events, e)
	return nil
}

// allUpserts 把分批写入摊平，断言时不用关心 evaluatorBatchSize。
func (f *evalAlertFake) allUpserts() []*IncidentUpsert {
	out := make([]*IncidentUpsert, 0)
	for _, batch := range f.upserts {
		out = append(out, batch...)
	}
	return out
}

type evalMetricFake struct {
	MetricPort
	series []MetricSeries
	err    error
}

func (f *evalMetricFake) Query(_ context.Context, _ string) ([]MetricSeries, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.series, nil
}

type evalFaFake struct {
	FaRepo
	byResource map[uint64]uint64
	err        error
	calls      int
	lastIDs    []uint64
}

func (f *evalFaFake) FaIDsOfResources(_ context.Context, resourceIDs []uint64) (map[uint64]uint64, error) {
	f.calls++
	f.lastIDs = resourceIDs
	if f.err != nil {
		return nil, f.err
	}
	return f.byResource, nil
}

func seriesFor(resourceIDs ...uint64) []MetricSeries {
	out := make([]MetricSeries, 0, len(resourceIDs))
	for _, rid := range resourceIDs {
		out = append(out, MetricSeries{
			Labels: map[string]string{"resource_id": uitoa64(rid)},
			Values: []MetricPoint{{Ts: time.Now(), Value: 1}},
		})
	}
	return out
}

func uitoa64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func unreachableTemplate() *mechops.RuleTemplate {
	return &mechops.RuleTemplate{
		ID: 1, TemplateCode: "server_unreachable", NameZh: "服务器不可达",
		ResourceType: "server", LevelCode: "P2", MappedSeverity: "critical",
		ExprTemplate: `mechops_server_reachable{resource_type="server"} == 0`,
		JoinMode:     "all", Enabled: true, Version: 1,
	}
}

// ---------------------------------------------------------------------------
// 写入侧：一次反查 → 两列写进 batch，DedupeKey 保持不变
// ---------------------------------------------------------------------------

func TestEvaluateOnceFillsFaScopeAndKeepsDedupeKey(t *testing.T) {
	alerts := newEvalAlertFake(unreachableTemplate())
	fa := &evalFaFake{byResource: map[uint64]uint64{3101: 12}}
	metrics := &evalMetricFake{series: seriesFor(3101, 3102)}
	svc := New(Options{Alerts: alerts, FA: fa, Metrics: metrics})

	if err := svc.EvaluateOnce(context.Background()); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}

	upserts := alerts.allUpserts()
	if len(upserts) != 2 {
		t.Fatalf("写入 %d 条，want 2", len(upserts))
	}
	// 一次批量反查，参数是两个 distinct resource（不是两次点查）。
	if fa.calls != 1 {
		t.Fatalf("反查 %d 次，want 1（批量，不是每 hit 一次）", fa.calls)
	}
	if len(fa.lastIDs) != 2 {
		t.Fatalf("反查请求 %d 个 resource，want 2", len(fa.lastIDs))
	}

	for _, up := range upserts {
		// ⑥ 去重键：必须等于 DedupeKey(ruleKey, resourceID)，一个字符不差。
		if want := DedupeKey(up.RuleKey, up.ResourceID); up.DedupeKey != want {
			t.Fatalf("DedupeKey = %q, want %q（T-18 不允许改动去重语义）", up.DedupeKey, want)
		}
		if !up.FaScope.Resolved {
			t.Fatalf("反查成功时 Resolved 必须为 true：%+v", up.FaScope)
		}
		if up.FaScope.Family != FaultFamilyUnreachable {
			t.Fatalf("fault_family = %q, want %q（server_unreachable → unreachable）",
				up.FaScope.Family, FaultFamilyUnreachable)
		}
		switch up.ResourceID {
		case 3101:
			if up.FaScope.FaID == nil || *up.FaScope.FaID != 12 {
				t.Fatalf("3101 的 fa_id = %v, want 12", up.FaScope.FaID)
			}
		case 3102:
			// 设备不属于任何 FA → 写 NULL（不是 0），且族照写。
			if up.FaScope.FaID != nil {
				t.Fatalf("3102 的 fa_id = %v, want nil（无法归属 ≠ 0）", *up.FaScope.FaID)
			}
		}
	}
}

// TestEvaluateOnceDegradesWhenAttributionFails 是"告警写入不能被反查拖挂"的
// 回归：反查报错时 batch 仍然写出去，只是两列都不写（Resolved=false）。
func TestEvaluateOnceDegradesWhenAttributionFails(t *testing.T) {
	alerts := newEvalAlertFake(unreachableTemplate())
	fa := &evalFaFake{err: errors.New("fa_members unavailable")}
	svc := New(Options{Alerts: alerts, FA: fa, Metrics: &evalMetricFake{series: seriesFor(3101)}})

	if err := svc.EvaluateOnce(context.Background()); err != nil {
		t.Fatalf("反查失败不该让整轮评估失败: %v", err)
	}
	upserts := alerts.allUpserts()
	if len(upserts) != 1 {
		t.Fatalf("反查失败时告警必须照写，got %d 条", len(upserts))
	}
	if upserts[0].FaScope.Resolved {
		t.Fatal("反查失败时 Resolved 必须为 false（否则会把旧值洗成 NULL）")
	}
	if upserts[0].FaScope.FaID != nil || upserts[0].FaScope.Family != "" {
		t.Fatalf("Resolved=false 时两列都必须留空，got %+v", upserts[0].FaScope)
	}
}

// TestEvaluateOnceSkipsLookupWithoutHits 钉住短路：没有命中时一次查询都不发
// （稳态下这是最常见的一拍，多一次 round-trip 就是白花）。
func TestEvaluateOnceSkipsLookupWithoutHits(t *testing.T) {
	alerts := newEvalAlertFake(unreachableTemplate())
	fa := &evalFaFake{byResource: map[uint64]uint64{}}
	svc := New(Options{Alerts: alerts, FA: fa, Metrics: &evalMetricFake{series: nil}})

	if err := svc.EvaluateOnce(context.Background()); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	if fa.calls != 0 {
		t.Fatalf("没有命中却发了 %d 次反查", fa.calls)
	}
	if len(alerts.allUpserts()) != 0 {
		t.Fatalf("没有命中却写了 %d 条", len(alerts.allUpserts()))
	}
}
