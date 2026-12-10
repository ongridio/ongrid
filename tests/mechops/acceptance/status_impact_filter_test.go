package acceptance

import (
	"context"
	"net/http"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #56 — status list filters + metric trend
// ---------------------------------------------------------------------------

// TestSRS81_56_StatusFilterAndTrend is SRS 8.1 #56 (FR-303, v0.9).
//
// 夹具 3 台资源各写 6 个连续时刻的 cpu_usage_pct 样本（值 10..60）；
// GET /status/current?resource_type=server&status=degraded&section_code=G3 →
// total = 夹具中同时满足三条件的资源数（=1）且 items[0] 的 resource_id = 夹具 id；
// GET /status/metrics?resource_id=R1&metric_name=cpu_usage_pct&from=t0&to=t5&step=60
// → series 点数 =6、时间戳严格升序、样本值逐一等于 10,20,30,40,50,60。
func TestSRS81_56_StatusFilterAndTrend(t *testing.T) {
	h := newHarnessWith(t, fixtures.ServerStatusOptions())

	// 夹具自检：三台 server，恰好一台 degraded
	var degraded *mechops.Resource
	counts := map[string]int{}
	for _, r := range h.DS.ResourcesIn(fixtures.DomA) {
		counts[r.Status]++
		if r.Status == "degraded" {
			degraded = r
		}
	}
	if counts["degraded"] != 1 || counts["online"] != 1 || counts["offline"] != 1 {
		t.Fatalf("fixture statuses = %v, want exactly 1 degraded / 1 online / 1 offline", counts)
	}

	got := h.do(http.MethodGet,
		"/v1/mechops/status/current?resource_type=server&status=degraded&section_code="+fixtures.SectionA,
		nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status/current: status = %d (body %.300s)", got.Status, got.Body)
	}
	var list struct {
		Items []struct {
			ID         uint64 `json:"id"`
			ResourceID uint64 `json:"resource_id"`
			Status     string `json:"status"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	got.JSON(t, &list)
	if list.Total != 1 || len(list.Items) != 1 {
		t.Fatalf("total/items = %d/%d, want 1 (三条件同时满足的资源数)", list.Total, len(list.Items))
	}
	// 快照行的业务标识是 resource_id（id 是快照主键）。
	if list.Items[0].ResourceID != degraded.ID {
		t.Fatalf("items[0].resource_id = %d, want %d (夹具 degraded server)", list.Items[0].ResourceID, degraded.ID)
	}
	if list.Items[0].Status != "degraded" {
		t.Fatalf("items[0].status = %q, want degraded", list.Items[0].Status)
	}

	// 趋势：6 个点、时间升序、值 10..60
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	points := make([]bizmechops.MetricPoint, 0, 6)
	for i := 0; i < 6; i++ {
		points = append(points, bizmechops.MetricPoint{
			Ts:    t0.Add(time.Duration(i) * time.Minute),
			Value: float64((i + 1) * 10),
		})
	}
	h.Metrics.SetRangeSeries("cpu_usage_pct", points)

	url := "/v1/mechops/status/metrics?resource_id=" + uitoa(degraded.ID) +
		"&metric_name=cpu_usage_pct&" +
		"from=" + itoa(uint64(t0.Unix())) + "&to=" + itoa(uint64(t0.Add(5*time.Minute).Unix())) + "&step=60"
	trend := h.do(http.MethodGet, url, nil, super)
	if trend.Status != http.StatusOK {
		t.Fatalf("status/metrics: status = %d (body %.300s)", trend.Status, trend.Body)
	}
	var result bizmechops.MetricQueryResult
	trend.JSON(t, &result)
	if len(result.Series) != 1 {
		t.Fatalf("series = %d, want 1", len(result.Series))
	}
	gotPoints := result.Series[0].Values
	if len(gotPoints) != 6 {
		t.Fatalf("points = %d, want 6", len(gotPoints))
	}
	for i, p := range gotPoints {
		want := float64((i + 1) * 10)
		if p.Value != want {
			t.Fatalf("point %d value = %v, want %v", i, p.Value, want)
		}
		if i > 0 && !p.Ts.After(gotPoints[i-1].Ts) {
			t.Fatalf("timestamps not strictly ascending at %d: %v then %v", i, gotPoints[i-1].Ts, p.Ts)
		}
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #57 — impact walk: depth bound + cycle safety
// ---------------------------------------------------------------------------

// chainGraph is the fixture topology R1→R2→R3→R4 with R4→R2 closing a cycle.
type chainGraph struct {
	edges      map[uint64][]uint64
	descriptio map[uint64]bizmechops.ImpactNode
}

func newChainGraph() *chainGraph {
	return &chainGraph{
		edges: map[uint64][]uint64{
			1: {2},
			2: {1, 3},
			3: {2, 4},
			4: {3, 2}, // 环：R4 → R2
		},
		descriptio: map[uint64]bizmechops.ImpactNode{
			1: {NodeID: 1, NodeType: "server", Name: "R1", ResourceID: 9001, Distance: 0},
			2: {NodeID: 2, NodeType: "switch", Name: "R2", ResourceID: 9002, Distance: 0},
			3: {NodeID: 3, NodeType: "camera", Name: "R3", ResourceID: 9003, Distance: 0},
			4: {NodeID: 4, NodeType: "ups", Name: "R4", ResourceID: 9004, Distance: 0},
		},
	}
}

func (g *chainGraph) Neighbours(_ context.Context, nodeID uint64) ([]uint64, error) {
	return g.edges[nodeID], nil
}

func (g *chainGraph) Describe(_ context.Context, nodeID uint64) (*bizmechops.ImpactNode, error) {
	if n, ok := g.descriptio[nodeID]; ok {
		cp := n
		return &cp, nil
	}
	return nil, nil
}

// TestSRS81_57_ImpactWalkDepthAndCycle is SRS 8.1 #57 (FR-305, v0.9).
//
// 夹具拓扑 R1→R2→R3→R4（3 层）+ R4→R2 成环；GET /diagnosis/impact?resource_id=R1
// → affected_resources = {R2,R3,R4}（夹具构造）；最大深度 ≤
// ONGRID_MECHOPS_IMPACT_MAX_DEPTH（默认 6，夹具 3 层 → 实际 3）；有环时
// R2/R3/R4 各出现 1 次（不重复、不死循环）。
//
// 两部分：① `WalkImpact` 的遍历契约（单元级）；② HTTP 端点必须返回同一集合。
// ② 目前是红的：DiagnosisImpact 仍按 section/stake 列资源，没有接
// TopologyPort / WalkImpact。
func TestSRS81_57_ImpactWalkDepthAndCycle(t *testing.T) {
	graph := newChainGraph()
	nodes, err := bizmechops.WalkImpact(context.Background(), graph, 1, 6)
	if err != nil {
		t.Fatalf("WalkImpact: %v", err)
	}
	seen := map[uint64]int{}
	maxDepth := 0
	for _, n := range nodes {
		seen[n.NodeID]++
		if n.Distance > maxDepth {
			maxDepth = n.Distance
		}
	}
	for _, id := range []uint64{2, 3, 4} {
		if seen[id] != 1 {
			t.Fatalf("node %d appears %d times in the walk, want exactly 1 (有环不重复)", id, seen[id])
		}
	}
	if maxDepth != 3 {
		t.Fatalf("max depth = %d, want 3 (夹具链式 3 层，上限 6)", maxDepth)
	}
	if maxDepth > 6 {
		t.Fatalf("max depth = %d exceeds ONGRID_MECHOPS_IMPACT_MAX_DEPTH=6", maxDepth)
	}

	// ② HTTP 端点：期望集合 = 夹具构造的 {R2,R3,R4}
	h := newHarnessWith(t, fixtures.SectionABOptions())
	anchor := h.DS.ResourcesIn(fixtures.DomA)[0]
	siblings := h.DS.ResourcesIn(fixtures.DomA)[1:]

	got := h.do(http.MethodGet, "/v1/mechops/diagnosis/impact?resource_id="+uitoa(anchor.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("diagnosis/impact: status = %d (body %.300s)", got.Status, got.Body)
	}
	var impact impactPayload
	got.JSON(t, &impact)

	gotIDs := map[uint64]int{}
	for _, r := range impact.AffectedResources {
		gotIDs[r.ID]++
	}
	if len(gotIDs) != len(siblings) {
		t.Fatalf("affected_resources = %d 台，want %d（夹具拓扑的下游集合）；实际 id=%v "+
			"—— DiagnosisImpact 仍是「同 section + 同桩号列资源」（桩号各不相同故只剩自身），"+
			"未接 TopologyPort / WalkImpact，因此也无法证明深度上限与环安全（#57）",
			len(gotIDs), len(siblings), idsOf(gotIDs))
	}
	for _, s := range siblings {
		if gotIDs[s.ID] != 1 {
			t.Fatalf("downstream %d appears %d times, want 1", s.ID, gotIDs[s.ID])
		}
	}
	if gotIDs[anchor.ID] != 0 {
		t.Fatalf("root %d must be excluded from affected_resources", anchor.ID)
	}
	_ = seen
}

// idsOf renders a set for error messages.
func idsOf(m map[uint64]int) []uint64 {
	out := make([]uint64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// ---------------------------------------------------------------------------
// SRS 8.1 #58 — alert filters
// ---------------------------------------------------------------------------

// TestSRS81_58_AlertFilters is SRS 8.1 #58 (FR-404 筛选, v0.9).
//
// 夹具 6 条 incident：P1×2 / P2×2 / P3×2；A 段×4 / B 段×2；open×4 /
// acknowledged×2；时间分散在 3 天内。A 域用户按级别 / 类型 / 路段 / 状态 /
// 时间范围及组合查询 GET /alerts → 每次返回集合 = 夹具按该条件构造的期望集合；
// 所有查询 B 段 2 条出现次数 =0。
func TestSRS81_58_AlertFilters(t *testing.T) {
	h := newHarnessWith(t, fixtures.FilterOptions())

	if len(h.DS.Incidents) != 6 {
		t.Fatalf("fixture incidents = %d, want 6", len(h.DS.Incidents))
	}

	// 夹具自检：期望值全部来自 ds.Incidents（不来自接口返回值）
	expected := func(pred func(*fixtures.Incident) bool) map[uint64]bool {
		out := map[uint64]bool{}
		for _, inc := range h.DS.IncidentsIn(fixtures.DomA) {
			if pred(inc) {
				out[inc.ID] = true
			}
		}
		return out
	}
	day2 := h.DS.Options.Now.Add(-48 * time.Hour)
	day3 := h.DS.Options.Now.Add(-1 * time.Minute)

	cases := []struct {
		name  string
		query string
		want  map[uint64]bool
	}{
		{"level_code=P1", "level_code=P1", expected(func(i *fixtures.Incident) bool { return i.LevelCode == "P1" })},
		{"resource_type=camera", "resource_type=camera", expected(func(i *fixtures.Incident) bool { return i.Resource.ResourceType == "camera" })},
		{"section_code=A", "section_code=" + fixtures.SectionA, expected(func(i *fixtures.Incident) bool { return true })},
		{"status=open", "status=open", expected(func(i *fixtures.Incident) bool { return i.Status == "open" })},
		{"status=acknowledged", "status=acknowledged", expected(func(i *fixtures.Incident) bool { return i.Status == "acknowledged" })},
		{
			"P2 & open & day2..day3",
			"level_code=P2&status=open&from=" + itoa(uint64(day2.Unix())) + "&to=" + itoa(uint64(day3.Unix())),
			expected(func(i *fixtures.Incident) bool {
				return i.LevelCode == "P2" && i.Status == "open" &&
					!i.FiredAt.Before(day2) && !i.FiredAt.After(day3)
			}),
		},
	}

	// 单条件计数必须与 SRS 的示例一致（P1=2、A 段=4、open=4、ack=2）
	// 单条件计数与 SRS 示例一致的两项：level_code=P1 → 2、A 段 → 4。
	//
	// 注：SRS 的「open×4 / acknowledged×2」描述的是**夹具整体**（A+B 六条），
	// 而本条用例的查询主体是 **A 域用户**（A 段只有 4 条：3 open + 1 ack）。
	// 「A 段×4」与「open×4」在 A 域视角下不可同时成立，因此这里以
	// 「期望集合由夹具构造」为准（SRS 断言列的原话），不硬套 4/2。
	wantTotals := map[string]int64{
		"level_code=P1":          2,
		"section_code=A":         4,
		"resource_type=camera":   1,
		"P2 & open & day2..day3": 1,
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := h.do(http.MethodGet, "/v1/mechops/alerts?page_size=200&"+tc.query, nil, sectionA)
			if got.Status != http.StatusOK {
				t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
			}
			var list alertList
			got.JSON(t, &list)

			if int64(len(list.Items)) != int64(len(tc.want)) || list.Total != int64(len(tc.want)) {
				t.Fatalf("items/total = %d/%d, want %d (query %q)",
					len(list.Items), list.Total, len(tc.want), tc.query)
			}
			for _, it := range list.Items {
				if !tc.want[it.ID] {
					t.Fatalf("unexpected incident %d for query %q (expected set %v)", it.ID, tc.query, idsOf2(tc.want))
				}
			}
			// B 段永不出现
			for _, inc := range h.DS.IncidentsIn(fixtures.DomB) {
				if contains2(list.Items, inc.ID) {
					t.Fatalf("dom B incident %d leaked into query %q", inc.ID, tc.query)
				}
			}
			if want := wantTotals[tc.name]; want != 0 && list.Total != want {
				t.Fatalf("totals[%s] = %d, want %d (SRS 示例值)", tc.name, list.Total, want)
			}
		})
	}
}

func idsOf2(m map[uint64]bool) []uint64 {
	out := make([]uint64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

func contains2(items []struct {
	ID        uint64 `json:"id"`
	DedupeKey string `json:"dedupe_key"`
}, id uint64) bool {
	for _, it := range items {
		if it.ID == id {
			return true
		}
	}
	return false
}
