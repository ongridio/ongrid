package acceptance

// T-31 P2/P3 复验（QA / 严过关）。**真实 SQLite + 真实 store + 真实 biz +
// 真实 chi 路由**，断言落在**原始 JSON 字节**上。
//
// 为什么必须读原始字节而不是解进 Go 结构体：P2 把 `total` 改成了 `*int` 三态，
// 而 `json.Unmarshal` 把 `null` 解进 `int` 会静默留下 0 —— "null"、"缺键"、"0"
// 在 Go 侧长得一模一样。这三个状态里只有一个是对的，所以只能看字节。
//
// 覆盖：
//
//	① 无拓扑过滤 + 250 台 → total 字面量 "250"（不是 200）、truncated "true"
//	② 有拓扑过滤 + 恰好 200 台 + 带锚点 + 无实际截断 → total "199"、
//	   truncated "false"（旧判据 `sourceTotal > len(affected)` 会在这里误报）
//	③ 有拓扑过滤 + 撞上限 → total 字面量 **null**（键必须在，值必须是 null）
//	④ P3：症状锚点 + 零邻居 → matched_local / score 80 / level_match 贡献 0 /
//	   证据设备 distance -1 且不再产出 topology_proximity 因子 / Σ == 80

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// qaTopoPort 是可控的拓扑端口。
//
// 它是**跨 BC 端口**（生产由 devices 模块实现），所以这里用脚本替身是正当的；
// 除此之外整条链（store → biz → service → chi → JSON）全是真货。
type qaTopoPort struct {
	nodes map[uint64][]bizmechops.ImpactNode
	calls int
}

func (p *qaTopoPort) Impact(_ context.Context, nodeID uint64, _ int) ([]bizmechops.ImpactNode, error) {
	p.calls++
	return p.nodes[nodeID], nil
}

// qaWireTopology 重建一个**拓扑端口已装配**的 domain + router。
//
// 验收栈的默认 harness 没接 Topology / Symptoms，不重装的话 P2 的拓扑过滤分支
// 与 P3 的症状分支根本跑不到（会以"端口未装配"的降级路径假绿）。
//
// 与 root_cause_verify_test.go 的 wireSymptoms 同形：只替换 h.Server，DB / IAM /
// 审计链路保持原样。
func qaWireTopology(t *testing.T, h *harness, topo bizmechops.TopologyPort) *mechopsdata.Repo {
	t.Helper()
	repo := mechopsdata.New(h.DB)
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	domain := bizmechops.New(bizmechops.Options{
		Config:     bizmechops.Config{Enabled: true, SeedCatalogs: true},
		Types:      repo,
		Sites:      repo,
		Resources:  repo,
		Collect:    repo,
		Status:     repo,
		Alerts:     repo,
		Orders:     repo,
		Views:      repo,
		Contracts:  repo,
		FA:         repo,
		Ledger:     repo,
		Audit:      repo,
		IAM:        h.IAM,
		Metrics:    h.Metrics,
		Notify:     h.Notify,
		EdgeConfig: h.EdgeConfig,
		Skills:     h.Skills,
		Edges:      h.Edges,
		Labels:     repo,
		Symptoms:   repo,
		Topology:   topo,
		Log:        log,
	})
	svc := mechopssvc.New(domain, h.IAM)
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(h.Audit))
	router.Use(h.identityMiddleware)
	mechopsserver.New(svc).Register(router)
	h.Server.Close()
	h.Server = httptest.NewServer(router)
	t.Cleanup(h.Server.Close)
	return repo
}

// qaRawFields 把响应解成"键 → 原始 JSON 片段"，值一律按字节断言。
func qaRawFields(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode body: %v（body=%.400s）", err, body)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[k] = string(v)
	}
	return out
}

// qaCountArray 数一个 JSON 数组里有几个元素。
func qaCountArray(t *testing.T, fragment string) int {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(fragment), &items); err != nil {
		t.Fatalf("decode array %.200s: %v", fragment, err)
	}
	return len(items)
}

func qaHasU64(list []uint64, v uint64) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// qaRepo 每次现取一个 store.Repo（同一个 *gorm.DB，无状态）：这样"先建数据、
// 后装服务"的顺序不会因为漏传变量而变成两套东西。
func qaRepo(h *harness) *mechopsdata.Repo { return mechopsdata.New(h.DB) }

// qaRootCauseBody 是本文件自己的响应模型（不复用 rootCauseBody）。
//
// 为什么不复用：这里要断言 **distance**（P3 把证据设备的初始距离从 0 改成 -1，
// 那个值只出现在响应体里）。给既有类型加字段会动到别人的用例，宁可自己写一份，
// 顺带把"我到底断言了哪些键"写清楚。
type qaRootCauseBody struct {
	IncidentID    uint64 `json:"incident_id"`
	Axis          string `json:"axis"`
	RetrievalMode string `json:"retrieval_mode"`
	Score         int    `json:"score"`
	MaxScore      int    `json:"max_score"`
	Degraded      []string
	Candidates    []struct {
		Rank         int    `json:"rank"`
		ResourceID   uint64 `json:"resource_id"`
		Distance     int    `json:"distance"`
		Basis        string `json:"basis"`
		RawScore     int    `json:"raw_score"`
		Contribution int    `json:"contribution"`
		Factors      []struct {
			ID    string `json:"id"`
			Value int    `json:"value"`
		} `json:"factors"`
	} `json:"candidates"`
}

// qaAssertSumInvariant 是验收硬约束在本文件里的版本（不空集 / 每行 >= 1 /
// Σ factors == raw_score / Σ contribution == score / 刻度恒定）。
func qaAssertSumInvariant(t *testing.T, b qaRootCauseBody) {
	t.Helper()
	if b.MaxScore != 100 {
		t.Fatalf("max_score = %d, want 100", b.MaxScore)
	}
	if b.Score <= 0 || b.Score > b.MaxScore {
		t.Fatalf("score = %d, want 0 < score <= %d", b.Score, b.MaxScore)
	}
	if len(b.Candidates) < 1 {
		t.Fatal("候选为空：验收要求不空集")
	}
	sum := 0
	for i, c := range b.Candidates {
		if c.Rank != i+1 {
			t.Fatalf("第 %d 条 rank = %d", i, c.Rank)
		}
		if c.Contribution < 1 {
			t.Fatalf("第 %d 条 contribution = %d, want >= 1", i, c.Contribution)
		}
		fsum := 0
		for _, f := range c.Factors {
			fsum += f.Value
		}
		if fsum != c.RawScore {
			t.Fatalf("第 %d 条 Σ factors = %d != raw_score %d（T-47 无法复算）",
				i, fsum, c.RawScore)
		}
		sum += c.Contribution
	}
	if sum != b.Score {
		t.Fatalf("Σ contribution = %d != score = %d（验收硬约束破了）", sum, b.Score)
	}
}

// ---------------------------------------------------------------------------
// ① P2 第一态：无拓扑过滤 → total = ListResources 的 total
// ---------------------------------------------------------------------------

func TestQA2ImpactTotalWithoutTopologyFilter(t *testing.T) {
	h := newHarness(t)
	qaWireTopology(t, h, &qaTopoPort{})
	const section = "QAT250"
	const n = 250
	for i := 0; i < n; i++ {
		seedVerifyResource(t, h, qaRepo(h), fmt.Sprintf("QAT-250-%03d", i), section, nil)
	}

	resp := h.do(http.MethodGet, "/v1/mechops/diagnosis/impact?section_code="+section, nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	keys := qaRawFields(t, resp.Body)

	if got := keys["total"]; got != "250" {
		t.Fatalf("total 的原始 JSON = %s, want 250。截断了还报总数 200 是自相矛盾："+
			"既然截断，总数不可能正好等于页大小（body=%.300s）", got, resp.Body)
	}
	if got := keys["truncated"]; got != "true" {
		t.Fatalf("truncated = %s, want true（库里 250 台、只回了 200 行）", got)
	}
	if got := qaCountArray(t, keys["affected_resources"]); got != 200 {
		t.Fatalf("affected_resources = %d 行, want 200（PageSize 固定 200）", got)
	}
}

// ---------------------------------------------------------------------------
// ② P2 那处细化：带锚点、正好满页、没有实际截断 → truncated 不得误报
// ---------------------------------------------------------------------------

func TestQA2ImpactTruncatedIsNotAFalsePositiveWithAnchor(t *testing.T) {
	h := newHarness(t)
	const section = "QAT200"
	const n = 200

	topo := &qaTopoPort{nodes: map[uint64][]bizmechops.ImpactNode{}}
	qaWireTopology(t, h, topo)

	// 锚点先建（id 最小），它的节点是走图起点。
	anchor := seedVerifyResource(t, h, qaRepo(h), "QAT-200-ANCHOR", section, verifyUint64Ptr(9000))
	nodes := []bizmechops.ImpactNode{{NodeID: 9000, ResourceID: anchor.ID, Distance: 0}}
	for i := 0; i < n-1; i++ {
		res := seedVerifyResource(t, h, qaRepo(h), fmt.Sprintf("QAT-200-%03d", i), section,
			verifyUint64Ptr(uint64(9001+i)))
		nodes = append(nodes, bizmechops.ImpactNode{NodeID: uint64(9001 + i), ResourceID: res.ID, Distance: 1})
	}
	topo.nodes[9000] = nodes

	resp := h.do(http.MethodGet,
		fmt.Sprintf("/v1/mechops/diagnosis/impact?resource_id=%d", anchor.ID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	keys := qaRawFields(t, resp.Body)

	if got := keys["truncated"]; got != "false" {
		t.Fatalf("truncated = %s, want false：source(200) == PageSize，一行都没被丢掉。"+
			"带锚点时 affected 恒少一台（锚点是原因不是受害面），判据若写成 "+
			"sourceTotal > len(affected) 就会在这里永远误报（body=%.300s）", got, resp.Body)
	}
	if got := qaCountArray(t, keys["affected_resources"]); got != n-1 {
		t.Fatalf("affected_resources = %d 行, want %d（锚点被排除）", got, n-1)
	}
	if got := keys["total"]; got != fmt.Sprintf("%d", n-1) {
		t.Fatalf("total 的原始 JSON = %s, want %d（未截断 ⇒ 过滤后的条数就是真总数）", got, n-1)
	}
}

// ---------------------------------------------------------------------------
// ③ P2 第三态：拓扑过滤撞上限 → total 必须是 null
// ---------------------------------------------------------------------------

func TestQA2ImpactTotalIsNullWhenTopologyFilterCapped(t *testing.T) {
	h := newHarness(t)
	const section = "QAT251"
	const devices = 250

	topo := &qaTopoPort{nodes: map[uint64][]bizmechops.ImpactNode{}}
	qaWireTopology(t, h, topo)

	anchor := seedVerifyResource(t, h, qaRepo(h), "QAT-251-ANCHOR", section, verifyUint64Ptr(8000))
	nodes := []bizmechops.ImpactNode{{NodeID: 8000, ResourceID: anchor.ID, Distance: 0}}
	for i := 0; i < devices; i++ {
		res := seedVerifyResource(t, h, qaRepo(h), fmt.Sprintf("QAT-251-%03d", i), section,
			verifyUint64Ptr(uint64(8001+i)))
		nodes = append(nodes, bizmechops.ImpactNode{NodeID: uint64(8001 + i), ResourceID: res.ID, Distance: 1})
	}
	topo.nodes[8000] = nodes

	resp := h.do(http.MethodGet,
		fmt.Sprintf("/v1/mechops/diagnosis/impact?resource_id=%d", anchor.ID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	keys := qaRawFields(t, resp.Body)

	totalJSON, present := keys["total"]
	if !present {
		t.Fatalf("响应里**没有** total 键（body=%.400s）：不可知要序列化成 null，"+
			"缺键会让消费方分不清'这个字段还不存在'与'值不可知'", resp.Body)
	}
	if totalJSON != "null" {
		t.Fatalf("total 的原始 JSON = %s, want null。拓扑过滤撞上限 ⇒ 过滤后的总数不可知："+
			"给 0 是'没有受影响设备'，给 200 是'正好 200 台'，两个都是谎（body=%.300s）",
			totalJSON, resp.Body)
	}
	if got := keys["truncated"]; got != "true" {
		t.Fatalf("truncated = %s, want true", got)
	}
	if got := qaCountArray(t, keys["affected_resources"]); got != 200 {
		t.Fatalf("affected_resources = %d 行, want 200", got)
	}
}

// ---------------------------------------------------------------------------
// ④ P3：症状锚点 + 零邻居 → 80 档
// ---------------------------------------------------------------------------

func TestQA2SymptomZeroNeighboursDropsTo80(t *testing.T) {
	h := newHarness(t)
	topo := &qaTopoPort{nodes: map[uint64][]bizmechops.ImpactNode{}}
	repo := qaWireTopology(t, h, topo)
	now := time.Now()

	anchor := seedVerifyResource(t, h, repo, "QAT-P3-ANCHOR", "QAP3", verifyUint64Ptr(7000))
	const symptomID = uint64(997001)
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: symptomID, Scope: "mechops", ScopeType: "fa", Rule: "mechops_symptom",
		RuleName: "symptom", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "症状：一段路通信中断", DedupeKey: "qat-p3-sym", EventCount: 3,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-time.Hour),
	}, anchor)

	// 3 台证据设备，各自一条同族告警（parent_id 指向症状行）。
	evidenceIDs := make([]uint64, 0, 3)
	for i := 0; i < 3; i++ {
		res := seedVerifyResource(t, h, repo, fmt.Sprintf("QAT-P3-EV-%d", i), "QAP3", nil)
		evidenceIDs = append(evidenceIDs, res.ID)
		seedVerifyIncident(t, h, repo, &alertmodel.Incident{
			ID: uint64(997100 + i), Scope: "mechops", ScopeType: "resource",
			Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Severity: "major", Status: alertmodel.StatusOpen,
			Title: fmt.Sprintf("证据 %d", i), DedupeKey: fmt.Sprintf("qat-p3-ev-%d", i),
			EventCount: 1, FaultFamily: "unreachable",
			FirstFiredAt: now.Add(-time.Hour),
			ParentID:     verifyUint64Ptr(symptomID),
		}, res)
	}

	// 拓扑：只有锚点自己 —— 零邻居。
	topo.nodes[7000] = []bizmechops.ImpactNode{{NodeID: 7000, ResourceID: anchor.ID, Distance: 0}}

	resp := h.do(http.MethodGet,
		fmt.Sprintf("/v1/mechops/diagnosis/root-causes?incident_id=%d", symptomID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body qaRootCauseBody
	resp.JSON(t, &body)
	qaAssertSumInvariant(t, body)

	// ① 预算：零邻居 = 拓扑不可用 = matched_local / 80。
	if body.RetrievalMode != "matched_local" || body.Score != 80 {
		t.Fatalf("mode/score = %q/%d, want matched_local/80：拓扑端口装配了但一台邻居都"+
			"没映射出来，这一档就是'没有拓扑依据'（degraded=%v）。拿到 100 分说明 "+
			"topologyUsable 把症状证据设备数当成了邻居数",
			body.RetrievalMode, body.Score, body.Degraded)
	}
	// ② 自曝。
	if !contains(body.Degraded, "topology_unavailable") {
		t.Fatalf("degraded = %v, want 含 topology_unavailable（零邻居必须自曝）", body.Degraded)
	}
	// ③ 证据设备的因子组成。
	if len(body.Candidates) != 3 {
		t.Fatalf("候选 %d 条, want 3（3 台证据设备各一条）", len(body.Candidates))
	}
	sawEvidence := false
	for _, c := range body.Candidates {
		if !qaHasU64(evidenceIDs, c.ResourceID) {
			continue
		}
		sawEvidence = true
		if c.Distance != -1 {
			t.Fatalf("证据设备 %d 的 distance = %d, want -1（跳数未知；0 的语义是"+
				"'就是这台设备'，会让它白拿锚点待遇）", c.ResourceID, c.Distance)
		}
		levelMatch, hasLevel, hasProximity := 0, false, false
		for _, f := range c.Factors {
			switch f.ID {
			case "level_match":
				hasLevel, levelMatch = true, f.Value
			case "topology_proximity":
				hasProximity = true
			}
		}
		if !hasLevel {
			t.Fatalf("证据设备 %d 的因子表里没有 level_match（它是恒存在的因子）", c.ResourceID)
		}
		if levelMatch != 0 {
			t.Fatalf("证据设备 %d 的 level_match = %d, want 0（非锚点设备不得拿这 10 分）",
				c.ResourceID, levelMatch)
		}
		if hasProximity {
			t.Fatalf("证据设备 %d 的因子表里出现了 topology_proximity：距离未知（-1）时"+
				"不产出邻近因子（rootCauseFactors 的 distance >= 0 分支）", c.ResourceID)
		}
		// 手算：active_same 30 + history_volume min(30,6*1)=6 + level_match 0 +
		// recency 12（1 小时内）= 48。无邻近、无知识、无入链。
		if c.RawScore != 48 {
			t.Fatalf("证据设备 %d 的 raw_score = %d, 手算 = 48（30+6+0+12）", c.ResourceID, c.RawScore)
		}
	}
	if !sawEvidence {
		t.Fatalf("候选里没有任何一台证据设备：%+v", body.Candidates)
	}
	// ④ n=3 @ 80：raw 全等 48 → spare=77,sum=144,q=25(r96) → Σq=75，deficit=2
	//    → 前两名各 +1 → 27/27/26，Σ = 80。
	want := []int{27, 27, 26}
	if len(body.Candidates) != len(want) {
		t.Fatalf("候选 %d 条, want %d", len(body.Candidates), len(want))
	}
	sum := 0
	for i, c := range body.Candidates {
		if c.Contribution != want[i] {
			t.Fatalf("第 %d 条 contribution = %d, 手算 = %d（raw 全等 48、预算 80；"+
				"实得 %v）", i, c.Contribution, want[i], body.Candidates)
		}
		sum += c.Contribution
	}
	if sum != body.Score {
		t.Fatalf("Σ contributions = %d != score = %d", sum, body.Score)
	}
}
