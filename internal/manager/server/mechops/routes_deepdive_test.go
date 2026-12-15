package mechops

// ---------------------------------------------------------------------------
// FR-207 诊断深采的三条 HTTP 端点（T-16 接线 / 验收缺陷 P1-3）
//
//	GET  /v1/mechops/collect/deep
//	POST /v1/mechops/collect/deep
//	POST /v1/mechops/collect/deep/{id}/stop
//
// 两组断言：
//
//	① 权限键：三条都挂 mechops:collect:test（A/D 持有）。用"缺键角色 → 403"
//	   与"有键角色 → 非 403"两个方向夹出来（同 routes_h5_spec62_test.go 的做法：
//	   只断 403 会把"路由没挂上"和"端口没装配"混进来）。
//	② 生命周期：开会话 → 列表能看见 → 结束 → 列表空了，且审计留了痕。
// ---------------------------------------------------------------------------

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

// --- 最小端口替身 ------------------------------------------------------------

type ddCollectRepo struct {
	biz.CollectRepo
	profiles map[uint64]*mechops.CollectProfile
	targets  []*mechops.CollectTarget
}

func (f *ddCollectRepo) TargetsByEdge(_ context.Context, edgeID uint64) ([]*mechops.CollectTarget, error) {
	out := make([]*mechops.CollectTarget, 0, len(f.targets))
	for _, t := range f.targets {
		if t.EdgeID == edgeID && t.DeleteMarker == 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *ddCollectRepo) GetProfile(_ context.Context, id uint64) (*mechops.CollectProfile, error) {
	p, ok := f.profiles[id]
	if !ok {
		return nil, fmt.Errorf("%w: profile", errs.ErrNotFound)
	}
	return p, nil
}

func (f *ddCollectRepo) MarkDispatched(_ context.Context, _ uint64, generation int64) error {
	for _, t := range f.targets {
		t.Generation = generation
	}
	return nil
}

func (f *ddCollectRepo) UpdateTargetTier(_ context.Context, targetID uint64, tier string, intervalSeconds int) error {
	for _, t := range f.targets {
		if t.ID == targetID {
			t.SpecOverrideJSON = fmt.Sprintf(`{"tier":%q,"interval_seconds":%d}`, tier, intervalSeconds)
		}
	}
	return nil
}

type ddEdgeConfig struct{ calls int }

func (f *ddEdgeConfig) Dispatch(_ context.Context, _ uint64, _ int64, _ string) error {
	f.calls++
	return nil
}

func (f *ddEdgeConfig) StageCredentials(context.Context, uint64, int64, map[string]string) error {
	return nil
}

type ddResourceRepo struct {
	biz.ResourceRepo
	byID map[uint64]*mechops.Resource
}

func (f *ddResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

type ddFARepo struct {
	biz.FaRepo
	fas     map[uint64]*mechops.FunctionalAsset
	members map[uint64][]*mechops.FaMember
}

func (f *ddFARepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if fa, ok := f.fas[id]; ok {
		return fa, nil
	}
	return nil, fmt.Errorf("%w: fa", errs.ErrNotFound)
}

func (f *ddFARepo) ListMembers(_ context.Context, faID uint64) ([]*mechops.FaMember, error) {
	return f.members[faID], nil
}

func (f *ddFARepo) FAsOfResource(_ context.Context, resourceID uint64) ([]uint64, error) {
	out := make([]uint64, 0, len(f.members))
	for faID, ms := range f.members {
		for _, m := range ms {
			if m.ResourceID == resourceID {
				out = append(out, faID)
				break
			}
		}
	}
	return out, nil
}

// --- 装配 --------------------------------------------------------------------

const ddEdgeID = uint64(7)

type ddServer struct {
	router chi.Router
	audit  *auditRowRecorder
	edge   *ddEdgeConfig
}

func newDeepDiveServer(t *testing.T, role string) *ddServer {
	t.Helper()
	edgeID := ddEdgeID
	resources := &ddResourceRepo{byID: map[uint64]*mechops.Resource{
		801: {ID: 801, ResourceCode: "CAM-801", ResourceType: "camera", Dom: "dom:1", EdgeID: &edgeID},
	}}
	fa := &mechops.FunctionalAsset{
		ID: 901, FaCode: "FA-901", FaType: "tunnel", Pattern: mechops.FaPatternSegment,
		FaLevel: 1, SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom:1",
		CriticalityWeight: 3, MinRequired: 1, State: mechops.FaStateNormal, Enabled: true,
		RedundancyRulesJSON: "{}",
	}
	faRepo := &ddFARepo{
		fas:     map[uint64]*mechops.FunctionalAsset{fa.ID: fa},
		members: map[uint64][]*mechops.FaMember{fa.ID: {{FaID: fa.ID, ResourceID: 801, MemberRole: "required"}}},
	}
	collect := &ddCollectRepo{
		profiles: map[uint64]*mechops.CollectProfile{
			1: {ID: 1, ProfileCode: "P1", AdapterKey: "onvif", Protocol: "onvif", IntervalSeconds: 60, SpecJSON: "{}"},
		},
		targets: []*mechops.CollectTarget{
			{ID: 11, Enabled: true, ProfileID: 1, ResourceID: ptrOf(801), EdgeID: ddEdgeID, TargetKey: "cam-801", SpecOverrideJSON: "{}"},
		},
	}
	edge := &ddEdgeConfig{}
	domain := biz.New(biz.Options{Collect: collect, EdgeConfig: edge, Resources: resources, FA: faRepo})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withStockRole(role, false))
	handler.Register(router)
	return &ddServer{router: router, audit: recorder, edge: edge}
}

func ptrOf(v uint64) *uint64 { return &v }

func (s *ddServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// deepDiveRoutes 是三条端点 + 守卫键 + 两个夹具角色。
//
// deniedBy=mechops_section（S 持 30 键，**刻意没有** collect:test）；
// allowedBy=mechops_operator（D 持 collect:test）。
var deepDiveRoutes = []struct {
	method, path string
	key          string
	deniedBy     string
	allowedBy    string
}{
	{"GET", "/v1/mechops/collect/deep", "mechops:collect:test", "mechops_section", "mechops_operator"},
	{"POST", "/v1/mechops/collect/deep", "mechops:collect:test", "mechops_section", "mechops_operator"},
	{"POST", "/v1/mechops/collect/deep/t2-7-1/stop", "mechops:collect:test", "mechops_section", "mechops_operator"},
}

// TestDeepDiveRoutesGuardKeys 是 ①：两个方向夹出守卫键。
func TestDeepDiveRoutesGuardKeys(t *testing.T) {
	for _, rt := range deepDiveRoutes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			// 缺键角色 → 403（不是 404：路由在，只是键不在）。
			denied := newDeepDiveServer(t, rt.deniedBy)
			rec := denied.do(t, rt.method, rt.path, `{"fa_id":901}`)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("缺键角色 %s 打 %s %s 得到 %d，want 403（键=%q，body=%s）",
					rt.deniedBy, rt.method, rt.path, rec.Code, rt.key, rec.Body.String())
			}
			// 有键角色 → 不是 403（handler 跑到哪一步由端口装配决定）。
			allowed := newDeepDiveServer(t, rt.allowedBy)
			rec = allowed.do(t, rt.method, rt.path, `{"fa_id":901}`)
			if rec.Code == http.StatusForbidden {
				t.Fatalf("有键角色 %s 打 %s %s 仍然 403（body=%s）",
					rt.allowedBy, rt.method, rt.path, rec.Body.String())
			}
			if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
				t.Fatalf("%s %s 返回 %d：路由没挂上", rt.method, rt.path, rec.Code)
			}
		})
	}
}

// TestDeepDiveLifecycle 是 ②：开 → 列 → 停 → 空，并且每次下发都是 generation+1。
func TestDeepDiveLifecycle(t *testing.T) {
	s := newDeepDiveServer(t, "mechops_operator")

	// 空库：列表 200 且空。
	rec := s.do(t, http.MethodGet, "/v1/mechops/collect/deep", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("空列表 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}

	// 开会话（按 fa_id）：edge 由功能体成员的设备反查出来。
	rec = s.do(t, http.MethodPost, "/v1/mechops/collect/deep",
		`{"fa_id":901,"ttl_seconds":600}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("开会话 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var started biz.DeepDiveResult
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatalf("解不出开会话响应：%v（body=%s）", err, rec.Body.String())
	}
	if started.Session == nil || started.Session.ID == "" {
		t.Fatalf("响应里没有会话：%s", rec.Body.String())
	}
	if started.Session.EdgeID != ddEdgeID {
		t.Fatalf("会话 edge_id = %d，want %d（由设备反查出来）", started.Session.EdgeID, ddEdgeID)
	}
	if started.Dispatch == nil || started.Dispatch.Generation < 1 {
		t.Fatalf("开会话没有产生下发：%+v", started.Dispatch)
	}
	if s.edge.calls != 1 {
		t.Fatalf("下发次数 = %d，want 1（升档）", s.edge.calls)
	}

	// 列表能看见它。
	rec = s.do(t, http.MethodGet, "/v1/mechops/collect/deep", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("列表 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var list struct {
		Items []biz.T2Session `json:"items"`
		Total int64           `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("解不出列表：%v（body=%s）", err, rec.Body.String())
	}
	if list.Total != 1 || len(list.Items) != 1 || list.Items[0].ID != started.Session.ID {
		t.Fatalf("列表 = %+v，want 1 条 (%s)", list, started.Session.ID)
	}

	// 结束（不需要传 edge_id：从会话里取）。
	rec = s.do(t, http.MethodPost, "/v1/mechops/collect/deep/"+started.Session.ID+"/stop", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("结束会话 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if s.edge.calls != 2 {
		t.Fatalf("下发次数 = %d，want 2（升档 + 回退）", s.edge.calls)
	}

	// 结束之后列表空了。
	rec = s.do(t, http.MethodGet, "/v1/mechops/collect/deep", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("解不出列表：%v", err)
	}
	if list.Total != 0 {
		t.Fatalf("结束后列表 total = %d，want 0", list.Total)
	}

	// 审计：一开一停各一条，action 分别是两个新常量。
	want := []string{"mechops_deep_dive_stop", "mechops_deep_dive_start"}
	got := map[string]int{}
	for _, row := range s.audit.rows {
		got[row.Action]++
	}
	for _, action := range want {
		if got[action] != 1 {
			t.Errorf("审计 %s 行数 = %d，want 1（rows=%d）", action, got[action], len(s.audit.rows))
		}
	}
}

// TestDeepDiveTTLValidation：ttl_seconds 的边界（0=默认，60..14400）。
func TestDeepDiveTTLValidation(t *testing.T) {
	s := newDeepDiveServer(t, "mechops_operator")
	for _, bad := range []string{`{"fa_id":901,"ttl_seconds":-1}`, `{"fa_id":901,"ttl_seconds":30}`,
		`{"fa_id":901,"ttl_seconds":86400}`} {
		rec := s.do(t, http.MethodPost, "/v1/mechops/collect/deep", bad)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s → %d，want 400（body=%s）", bad, rec.Code, rec.Body.String())
		}
	}
	// ttl_seconds=0 用默认（30 分钟）。
	rec := s.do(t, http.MethodPost, "/v1/mechops/collect/deep", `{"fa_id":901}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ttl_seconds 缺省 = %d，want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var started biz.DeepDiveResult
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatalf("解不出响应：%v", err)
	}
	if started.Session == nil {
		t.Fatal("没有会话")
	}
	ttl := started.Session.ExpiresAt.Sub(started.Session.CreatedAt)
	if ttl != biz.DefaultT2SessionTTL {
		t.Fatalf("默认 TTL = %v，want %v", ttl, biz.DefaultT2SessionTTL)
	}
	// 结束掉，避免影响同进程里的其它用例（会话在 manager 进程内是全局的）。
	if rec := s.do(t, http.MethodPost, "/v1/mechops/collect/deep/"+started.Session.ID+"/stop", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("cleanup stop = %d（body=%s）", rec.Code, rec.Body.String())
	}
	_ = time.Second
}
