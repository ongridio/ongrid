package mechops

// T-31 T05 验收：**HTTP 层**（GET /v1/mechops/diagnosis/root-causes）。
//
// 五组断言：
//
//	① 200 的响应形状：score / max_score 同时出现、candidates 非空、
//	   factors / evidence 落在**响应体里**（T-47 的"可复算"依赖它）、
//	   axis 与 retrieval_mode 都在（历史数据口径靠它们分批）；
//	② `limit > 5` → **400**，不是静默截到 5；
//	③ 缺 incident_id → 400；跨域 → 403（与 investigation 同一口径）；
//	④ 路由挂载：静态段 /diagnosis/root-causes 与 {incidentId} 通配段不冲突；
//	⑤ 权限键复用 mechops:diagnosis:list（viewer 有 → 200，无该键的角色 → 403）。
//
// 为什么要在 HTTP 层再测一遍已在使用层测过的东西：`score`/`max_score` 这两个
// 名字是**给别人读**的（前端、T-47 的评测脚本）。Go 结构体里写对了但 json tag
// 写错，Go 侧测试全都不会红。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestRootCausesHTTPShape(t *testing.T) {
	s := newRootCauseServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v（body=%s）", err, rec.Body.String())
	}
	// 七段结构一个都不能少；`score` 与 `max_score` **必须同时出现**（只出现一个
	// 时消费方无从算百分比，会把 score 直接当百分比用）。
	for _, key := range []string{
		"incident_id", "anchor_resource_id", "axis", "fault_code", "fault_family",
		"retrieval_mode", "score", "max_score", "candidates_total",
		"scoring_version", "generated_at", "degraded", "candidates",
	} {
		if _, ok := body[key]; !ok {
			t.Fatalf("响应缺 %q 键（body=%s）", key, rec.Body.String())
		}
	}
	var score, maxScore int
	if err := json.Unmarshal(body["score"], &score); err != nil {
		t.Fatalf("score: %v", err)
	}
	if err := json.Unmarshal(body["max_score"], &maxScore); err != nil {
		t.Fatalf("max_score: %v", err)
	}
	if maxScore != 100 || score <= 0 || score > maxScore {
		t.Fatalf("score/max_score = %d/%d, want 0 < score <= 100", score, maxScore)
	}
	var mode, axis string
	_ = json.Unmarshal(body["retrieval_mode"], &mode)
	_ = json.Unmarshal(body["axis"], &axis)
	if mode != "matched_topology" {
		t.Fatalf("retrieval_mode = %q, want matched_topology", mode)
	}
	if axis != "fault_code" {
		t.Fatalf("axis = %q, want fault_code（症状锚点才会是 fault_family）", axis)
	}

	var candidates []map[string]json.RawMessage
	if err := json.Unmarshal(body["candidates"], &candidates); err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("candidates 为空：验收要求'不空集'")
	}
	// 每一行都必须带 factors 与 evidence（**在响应体里**，不是中间变量）。
	sum := 0
	for i, c := range candidates {
		for _, key := range []string{"rank", "resource_id", "resource_code", "distance", "axis",
			"basis", "factors", "evidence", "raw_score", "contribution", "title"} {
			if _, ok := c[key]; !ok {
				t.Fatalf("第 %d 条候选缺 %q（%v）", i, key, c)
			}
		}
		var raw, contribution int
		_ = json.Unmarshal(c["raw_score"], &raw)
		_ = json.Unmarshal(c["contribution"], &contribution)
		// 两套刻度不许混：raw_score 可以比 score 大，contribution 必须是份数。
		if contribution < 1 {
			t.Fatalf("第 %d 条 contribution = %d, want >= 1", i, contribution)
		}
		sum += contribution
		var factors []map[string]any
		if err := json.Unmarshal(c["factors"], &factors); err != nil {
			t.Fatalf("第 %d 条 factors: %v", i, err)
		}
		fsum := 0
		for _, f := range factors {
			v, ok := f["value"].(float64)
			if !ok {
				t.Fatalf("第 %d 条的因子缺 value：%v", i, f)
			}
			fsum += int(v)
		}
		if fsum != raw {
			t.Fatalf("第 %d 条 Σ factors = %d != raw_score %d（T-47 无法复算）", i, fsum, raw)
		}
	}
	if sum != score {
		t.Fatalf("Σ contribution = %d != score = %d", sum, score)
	}
}

func TestRootCausesHTTPRejectsLimitAboveMaxN(t *testing.T) {
	s := newRootCauseServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021&limit=6", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（limit>5 不许静默截断，body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", env.Code)
	}
	// 边界：5 是允许的。
	if ok := s.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021&limit=5", nil); ok.Code != http.StatusOK {
		t.Fatalf("limit=5 status = %d, want 200", ok.Code)
	}
	// 0 / 负数由 AtoiDefault 落到默认值，不报错（与既有 depth 参数同口径）。
	if ok := s.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021&limit=0", nil); ok.Code != http.StatusOK {
		t.Fatalf("limit=0 status = %d, want 200（按默认值处理）", ok.Code)
	}
}

func TestRootCausesHTTPRequiresIncidentID(t *testing.T) {
	s := newRootCauseServer(t, "admin")
	for _, path := range []string{
		"/v1/mechops/diagnosis/root-causes",
		"/v1/mechops/diagnosis/root-causes?incident_id=",
		"/v1/mechops/diagnosis/root-causes?incident_id=abc",
		"/v1/mechops/diagnosis/root-causes?incident_id=0",
	} {
		rec := s.do(t, http.MethodGet, path, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400（body=%s）", path, rec.Code, rec.Body.String())
		}
		if env := decodeEnvelope(t, rec); env.Code != "mechops.invalid_argument" {
			t.Fatalf("%s code = %q, want mechops.invalid_argument", path, env.Code)
		}
	}
}

func TestRootCausesHTTPCrossDomainIsForbidden(t *testing.T) {
	// 必须用**非超级用户**才有域过滤：admin 的 Scope.AllDomains() 为真，
	// requireDomain 直接放行（同 withLabelRole 的既有语义）。
	s := newRootCauseServer(t, "viewer")
	s.alertRepo.byID[9021] = buildIncident(9021, 3101)
	// 资源在 dom:2，调用者只有 dom:1 → 403（不兜底：没有设备就没有拓扑起点）。
	s.resourceRepo.byID[3101] = buildResource(3101, "dom:2", 100)
	rec := s.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", env.Code)
	}
}

func TestRootCausesHTTPRouteIsMounted(t *testing.T) {
	s := newRootCauseServer(t, "admin")
	var found bool
	for _, line := range walkAll(s.router) {
		if line == "GET /v1/mechops/diagnosis/root-causes" {
			found = true
		}
	}
	if !found {
		t.Fatal("GET /v1/mechops/diagnosis/root-causes 没有挂到 Register（PC 组）")
	}
	// 与新端点并列的既有通配段仍然在（chi 按整段匹配，静态段不抢 {incidentId}）。
	var investigation bool
	for _, line := range walkAll(s.router) {
		if line == "GET /v1/mechops/diagnosis/investigation/{incidentId}" {
			investigation = true
		}
	}
	if !investigation {
		t.Fatal("GET /diagnosis/investigation/{incidentId} 不见了：新端点抢走了既有路由")
	}
}

func TestRootCausesHTTPRequiresDiagnosisKey(t *testing.T) {
	// 权限键复用 mechops:diagnosis:list：viewer 有这个键 → 200；
	// 没有该键的角色 → 403（且不该发生任何查询）。
	ok := newRootCauseServer(t, "viewer")
	if rec := ok.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021", nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer status = %d, want 200（viewer 有 diagnosis:list，body=%s）", rec.Code, rec.Body.String())
	}
	denied := newRootCauseServer(t, "field")
	if rec := denied.do(t, http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=9021", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("field status = %d, want 403（F 没有 diagnosis:list）", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// 装配
// ---------------------------------------------------------------------------

type rootCauseServer struct {
	router       chi.Router
	alertRepo    *routeRootCauseAlertRepo
	resourceRepo *routeResourceRepo
}

// newRootCauseServer 装配"告警 9021 → 设备 3101（dom:1，node 100）→ 邻居 3102"。
func newRootCauseServer(t *testing.T, role string) *rootCauseServer {
	t.Helper()
	alerts := &routeRootCauseAlertRepo{byID: map[uint64]*biz.IncidentRow{
		9021: buildIncident(9021, 3101),
	}}
	alerts.history = []biz.FaultHistoryRow{{
		ResourceID: 3101, RuleKey: "mechops_server_unreachable", FaultFamily: biz.FaultFamilyUnreachable,
		Total: 2, Resolved: 1, Active: 1, LastFiredAt: time.Now().Add(-time.Hour),
	}}
	alerts.briefs = []biz.ActiveIncidentBrief{{
		ID: 9021, ResourceID: 3101, Rule: "mechops_server_unreachable",
		LevelCode: "P2", Status: "open", FaultFamily: biz.FaultFamilyUnreachable,
		Title: "核心交换机不可达", FirstFiredAt: time.Now().Add(-time.Hour),
	}}
	resources := &routeResourceRepo{byID: map[uint64]*mechops.Resource{
		3101: buildResource(3101, "dom:1", 100),
		3102: buildResource(3102, "dom:1", 101),
	}}
	domain := biz.New(biz.Options{
		Alerts: alerts, Resources: resources,
		Topology: &routeTopology{nodes: map[uint64][]biz.ImpactNode{
			100: {
				{NodeID: 100, ResourceID: 3101, Distance: 0},
				{NodeID: 101, ResourceID: 3102, Distance: 1},
			},
		}},
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &rootCauseServer{router: router, alertRepo: alerts, resourceRepo: resources}
}

func buildIncident(id, resourceID uint64) *biz.IncidentRow {
	return &biz.IncidentRow{
		ID: id, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Severity: "major", Status: "open", FaultFamily: biz.FaultFamilyUnreachable,
		ScopeType: "resource", Title: "核心交换机不可达",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, resourceID),
	}
}

func buildResource(id uint64, dom string, nodeID uint64) *mechops.Resource {
	node := nodeID
	return &mechops.Resource{
		ID: id, ResourceCode: fmt.Sprintf("SW-%d", id), Name: "交换机",
		ResourceType: "switch", SectionCode: "S01", SiteCode: "SITE-1",
		Dom: dom, NodeID: &node, Status: mechops.StatusOnline,
	}
}

func (s *rootCauseServer) do(t *testing.T, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// routeRootCauseAlertRepo 只实现根因用例真正会调到的四个方法。
type routeRootCauseAlertRepo struct {
	biz.AlertRepo
	byID    map[uint64]*biz.IncidentRow
	history []biz.FaultHistoryRow
	briefs  []biz.ActiveIncidentBrief
}

func (f *routeRootCauseAlertRepo) GetIncident(_ context.Context, id uint64) (*biz.IncidentRow, error) {
	if row, ok := f.byID[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("%w: incident", errs.ErrNotFound)
}

func (f *routeRootCauseAlertRepo) EnabledRuleTemplates(_ context.Context) ([]*mechops.RuleTemplate, error) {
	return []*mechops.RuleTemplate{{
		ID: 1, TemplateCode: "server_unreachable", ResourceType: "switch",
		LevelCode: "P2", Enabled: true, Version: 1,
	}}, nil
}

func (f *routeRootCauseAlertRepo) FaultHistoryByResources(_ context.Context, q biz.FaultHistoryQuery) ([]biz.FaultHistoryRow, error) {
	out := make([]biz.FaultHistoryRow, 0, len(f.history))
	for _, row := range f.history {
		out = append(out, row)
	}
	return out, nil
}

func (f *routeRootCauseAlertRepo) ActiveIncidentsByResources(_ context.Context, _ []uint64, _ []string, _ int) ([]biz.ActiveIncidentBrief, error) {
	return f.briefs, nil
}

// routeTopology 是最小的图遍历替身。
type routeTopology struct {
	nodes map[uint64][]biz.ImpactNode
}

func (f *routeTopology) Impact(_ context.Context, nodeID uint64, _ int) ([]biz.ImpactNode, error) {
	return f.nodes[nodeID], nil
}
