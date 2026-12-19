package mechops

// ---------------------------------------------------------------------------
// T-32 HTTP 层验收（FR-403）：派单候选 / 代派 / 成本读面
//
// 六组断言：
//
//	① 候选 200 + 七段结构（items / total / reason / directory_available /
//	   excluded_inactive / target），空列表是 200 而不是 404/409
//	② limit 的边界（1..20；0 与 99 都是 400，不静默截断）
//	③ 代派的四种拒绝：403（F 派别人）/ 404（没档案）/ 409 跨中心 / 409 状态
//	④ F 的写面：派给自己 200、派给别人 403
//	⑤ 权限：候选要 orders:list（V 可读）、代派要 orders:write（V 不可）
//	⑥ `GET /orders/{id}/cost` 与 `GET /orders/{id}` 的 `cost` 段**逐字节相等**，
//	   且 `/orders/{id}/assign-candidates` 没有被 `/orders/{id}` 吃掉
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

// withLabelRole 固定 UserID = 4242（见 routes_label_test.go）。T-32 的 F 用例
// 用的就是这个身份，所以 fixture 里给它也建一条技术员档案。
const routeFieldUserID = uint64(4242)

const (
	routeTechZhang = uint64(7001) // 张伟：同站点、技能全中
	routeTechLi    = uint64(7002) // 李强：同站点、未登记技能
	routeTechCross = uint64(7003) // 王五：跨中心（SEC-2）
	routeTechOff   = uint64(7004) // 孙七：下班
)

// routeTechSites 是候选用例的站点树：
//
//	1 TUN-A SEC-1 dom:1   ← 订单主设备的站点
//	2 TUN-B SEC-2 dom:1   ← 跨中心
//	3 STAKE-A SEC-1 dom:1（parent 1）
func routeTechSites() map[uint64]*mechops.Site {
	parent := func(v uint64) *uint64 { return &v }
	return map[uint64]*mechops.Site{
		1: {ID: 1, SiteCode: "TUN-A", NameZh: "A 隧道", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-1", Dom: "dom:1"},
		2: {ID: 2, SiteCode: "TUN-B", NameZh: "B 隧道", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-2", Dom: "dom:1"},
		3: {ID: 3, SiteCode: "STAKE-A", NameZh: "A1 桩号", SiteType: mechops.SiteTypeStake, ParentID: parent(1), SectionCode: "SEC-1", Dom: "dom:1"},
	}
}

// routeTechnicians 是 biz.TechnicianRepo 的 HTTP 层替身。
type routeTechnicians struct {
	biz.TechnicianRepo
	rows     []*mechops.Technician
	nextID   uint64
	inFlight map[uint64]int
	sites    map[uint64]*mechops.Site
	touched  []uint64
}

func newRouteTechnicians(sites map[uint64]*mechops.Site) *routeTechnicians {
	return &routeTechnicians{nextID: 1, inFlight: map[uint64]int{}, sites: sites}
}

func (f *routeTechnicians) add(t *mechops.Technician) *mechops.Technician {
	t.ID = f.nextID
	f.nextID++
	f.rows = append(f.rows, t)
	return t
}

func (f *routeTechnicians) CreateTechnician(_ context.Context, t *mechops.Technician) error {
	for _, row := range f.rows {
		if row.UserID == t.UserID && row.DeleteMarker == 0 {
			return fmt.Errorf("%w: duplicate user_id", errs.ErrConflict)
		}
	}
	f.add(t)
	return nil
}

func (f *routeTechnicians) UpdateTechnician(_ context.Context, t *mechops.Technician) error {
	for i, row := range f.rows {
		if row.ID == t.ID {
			f.rows[i] = t
			return nil
		}
	}
	return fmt.Errorf("%w: technician", errs.ErrNotFound)
}

func (f *routeTechnicians) GetTechnician(_ context.Context, id uint64) (*mechops.Technician, error) {
	for _, row := range f.rows {
		if row.ID == id && row.DeleteMarker == 0 {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: technician", errs.ErrNotFound)
}

func (f *routeTechnicians) GetTechnicianByUser(_ context.Context, userID uint64) (*mechops.Technician, error) {
	for _, row := range f.rows {
		if row.UserID == userID && row.DeleteMarker == 0 {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: technician", errs.ErrNotFound)
}

func (f *routeTechnicians) rowOf(t *mechops.Technician) biz.TechnicianRow {
	row := biz.TechnicianRow{
		ID: t.ID, UserID: t.UserID, Name: t.Name, TeamCode: t.TeamCode,
		HomeSiteID: t.HomeSiteID, SkillsJSON: t.SkillsJSON, OnDuty: t.OnDuty,
		OnDutyUpdatedAt: t.OnDutyUpdatedAt, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
	if site, ok := f.sites[t.HomeSiteID]; ok && site != nil {
		row.HomeSiteCode = site.SiteCode
		row.SectionCode = site.SectionCode
		row.Dom = site.Dom
	}
	return row
}

func (f *routeTechnicians) ListTechnicians(_ context.Context, q biz.TechnicianQuery) ([]biz.TechnicianRow, int64, error) {
	page := q.Page
	page.Normalize()
	out := make([]biz.TechnicianRow, 0, len(f.rows))
	for _, t := range f.rows {
		if t.DeleteMarker != 0 {
			continue
		}
		row := f.rowOf(t)
		if q.SectionCode != "" && row.SectionCode != q.SectionCode {
			continue
		}
		if q.TeamCode != "" && row.TeamCode != q.TeamCode {
			continue
		}
		if q.OnDuty != nil && row.OnDuty != *q.OnDuty {
			continue
		}
		if len(q.Domains) > 0 {
			hit := false
			for _, d := range q.Domains {
				if d == row.Dom {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, row)
	}
	total := int64(len(out))
	if page.Offset() >= len(out) {
		return []biz.TechnicianRow{}, total, nil
	}
	return out[page.Offset():], total, nil
}

func (f *routeTechnicians) ListDispatchCandidates(_ context.Context, q biz.DispatchCandidateQuery) ([]biz.TechnicianRow, int64, error) {
	var total int64
	out := make([]biz.TechnicianRow, 0, len(f.rows))
	for _, t := range f.rows {
		row := f.rowOf(t)
		if row.SectionCode != q.SectionCode {
			continue
		}
		if q.Dom != "" && row.Dom != q.Dom {
			continue
		}
		total++
		if !row.OnDuty {
			continue
		}
		out = append(out, row)
	}
	return out, total, nil
}

func (f *routeTechnicians) InFlightCounts(_ context.Context, userIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(userIDs))
	for _, id := range userIDs {
		if n, ok := f.inFlight[id]; ok {
			out[id] = n
		}
	}
	return out, nil
}

func (f *routeTechnicians) TouchOnDuty(_ context.Context, userID uint64, at time.Time) error {
	f.touched = append(f.touched, userID)
	for _, row := range f.rows {
		if row.UserID == userID {
			row.OnDutyUpdatedAt = &at
		}
	}
	return nil
}

// routeDispatchOrders 只实现这三条路由走到的方法。
type routeDispatchOrders struct {
	biz.OrderRepo
	orders map[uint64]*mechops.WorkOrder
	events []*mechops.WorkOrderEvent
}

func (f *routeDispatchOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
}

func (f *routeDispatchOrders) ListOrderEvents(_ context.Context, _ uint64) ([]*mechops.WorkOrderEvent, error) {
	return append([]*mechops.WorkOrderEvent{}, f.events...), nil
}

func (f *routeDispatchOrders) UpdateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	if _, ok := f.orders[o.ID]; !ok {
		return fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	f.orders[o.ID] = o
	if ev != nil {
		f.events = append(f.events, ev)
	}
	return nil
}

// routeDispatchResources 只实现 GetResource（target 推导用）。
type routeDispatchResources struct {
	biz.ResourceRepo
	byID map[uint64]*mechops.Resource
}

func (f *routeDispatchResources) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

// routeDispatchSites 只实现 GetSite 与 SiteParentIndex。
type routeDispatchSites struct {
	biz.SiteRepo
	sites map[uint64]*mechops.Site
}

func (f *routeDispatchSites) GetSite(_ context.Context, id uint64) (*mechops.Site, error) {
	if s, ok := f.sites[id]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("%w: site", errs.ErrNotFound)
}

func (f *routeDispatchSites) SiteParentIndex(_ context.Context, _ []string) ([]biz.SiteParentRow, error) {
	out := make([]biz.SiteParentRow, 0, len(f.sites))
	for _, s := range f.sites {
		out = append(out, biz.SiteParentRow{ID: s.ID, ParentID: s.ParentID, SiteCode: s.SiteCode})
	}
	return out, nil
}

// routeDirectory 是账号目录替身（statuses 为 nil = 目录不可用）。
type routeDirectory struct {
	statuses map[uint64]string
	err      error
}

func (f *routeDirectory) Statuses(_ context.Context) (map[uint64]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.statuses, nil
}

type dispatchRouteServer struct {
	router chi.Router
	orders *routeDispatchOrders
	techs  *routeTechnicians
	dir    *routeDirectory
}

func newDispatchRouteServer(t *testing.T, role string) *dispatchRouteServer {
	t.Helper()
	sites := routeTechSites()
	techs := newRouteTechnicians(sites)
	orders := &routeDispatchOrders{orders: map[uint64]*mechops.WorkOrder{
		// 501：待派单（首派路径）。成本四列里填了两列，供 ⑥ 的读面比对。
		501: {
			ID: 501, OrderNo: "MO-501", Title: "3 号隧道摄像机离线",
			LevelCode: mechops.LevelP1, Status: mechops.OrderPending, Dom: "dom:1",
			SectionCode: "SEC-1", SiteCode: "TUN-A", PrimaryResourceID: 601,
			FaultFamily: biz.FaultFamilyUnreachable, FaultStartedAt: timePtrHTTP(time.Now().Add(-30 * time.Minute)),
			LaborMinutes: intPtrHTTP(90), LaborRateCent: int64PtrHTTP(12000),
			PartsCostCent: int64PtrHTTP(12000), DowntimeMinutes: intPtrHTTP(120),
			ReviewJSON: "{}", ResourceIDsJSON: "[]", ImpactScopeJSON: "{}",
			AttachmentsJSON: "[]", PropsJSON: "{}",
		},
		// 502：已在 processing（代派必须被拒）。
		502: {
			ID: 502, OrderNo: "MO-502", Title: "已开工的单", LevelCode: mechops.LevelP3,
			Status: mechops.OrderProcessing, Dom: "dom:1", SectionCode: "SEC-1",
			PrimaryResourceID: 601, ReviewJSON: "{}", ResourceIDsJSON: "[]",
			ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}",
		},
	}}
	resources := &routeDispatchResources{byID: map[uint64]*mechops.Resource{
		601: {ID: 601, ResourceCode: "CAM-1", Name: "A 隧道摄像机", ResourceType: "camera",
			SiteID: 1, SiteCode: "TUN-A", SectionCode: "SEC-1", Dom: "dom:1"},
	}}

	now := time.Now()
	recent := now.Add(-10 * time.Minute)
	old := now.Add(-30 * time.Hour)
	techs.add(&mechops.Technician{
		UserID: routeTechZhang, Name: "张伟", TeamCode: "TUN-A-1", HomeSiteID: 1,
		SkillsJSON: `{"resource_types":["camera"],"fault_families":["unreachable"]}`,
		OnDuty:     true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: routeTechLi, Name: "李强", TeamCode: "TUN-A-2", HomeSiteID: 3,
		SkillsJSON: "", OnDuty: true, OnDutyUpdatedAt: &old,
	})
	techs.add(&mechops.Technician{
		UserID: routeTechCross, Name: "王五", TeamCode: "TUN-B-1", HomeSiteID: 2,
		SkillsJSON: `{"resource_types":["camera"]}`, OnDuty: true, OnDutyUpdatedAt: &recent,
	})
	techs.add(&mechops.Technician{
		UserID: routeTechOff, Name: "孙七", TeamCode: "TUN-A-1", HomeSiteID: 1,
		SkillsJSON: "{}", OnDuty: false, OnDutyUpdatedAt: &old,
	})
	// F 自己（withLabelRole 固定 4242）：用于"PATCH 自己的 on_duty"与"派给自己"。
	techs.add(&mechops.Technician{
		UserID: routeFieldUserID, Name: "现场技师", TeamCode: "TUN-A-1", HomeSiteID: 1,
		SkillsJSON: "{}", OnDuty: true, OnDutyUpdatedAt: &recent,
	})

	dir := &routeDirectory{statuses: map[uint64]string{
		routeTechZhang: "active", routeTechLi: "active", routeTechCross: "active",
		routeTechOff: "active", routeFieldUserID: "active",
	}}

	domain := biz.New(biz.Options{
		Orders: orders, Resources: resources, Sites: &routeDispatchSites{sites: sites},
		Technicians: techs, Users: dir,
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &dispatchRouteServer{router: router, orders: orders, techs: techs, dir: dir}
}

func timePtrHTTP(v time.Time) *time.Time { return &v }

func (s *dispatchRouteServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// ---------------------------------------------------------------------------
// ① 候选：200 + 七段结构
// ---------------------------------------------------------------------------

func TestAssignCandidatesEndpointShape(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates?limit=5", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view struct {
		Items []struct {
			TechnicianID       uint64 `json:"technician_id"`
			UserID             uint64 `json:"user_id"`
			Name               string `json:"name"`
			TeamCode           string `json:"team_code"`
			HomeSiteCode       string `json:"home_site_code"`
			Distance           int    `json:"distance"`
			DutyState          string `json:"duty_state"`
			InFlight           int    `json:"in_flight"`
			Score              int    `json:"score"`
			MaxScore           int    `json:"max_score"`
			SkillsUnregistered bool   `json:"skills_unregistered"`
			DutyStale          bool   `json:"duty_stale"`
			Factors            []struct {
				ID    string `json:"id"`
				Value int    `json:"value"`
			} `json:"factors"`
		} `json:"items"`
		Total              int    `json:"total"`
		Reason             string `json:"reason"`
		DirectoryAvailable bool   `json:"directory_available"`
		ExcludedInactive   int    `json:"excluded_inactive"`
		Target             struct {
			ResourceType string `json:"resource_type"`
			FaultFamily  string `json:"fault_family"`
			SiteID       uint64 `json:"site_id"`
			SectionCode  string `json:"section_code"`
		} `json:"target"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if !view.DirectoryAvailable {
		t.Fatal("directory_available 必须是 true（目录正常）")
	}
	if view.Reason != "" {
		t.Fatalf("有候选时 reason 必须为空串，got %q", view.Reason)
	}
	if view.Target.ResourceType != "camera" || view.Target.FaultFamily != "unreachable" ||
		view.Target.SiteID != 1 || view.Target.SectionCode != "SEC-1" {
		t.Fatalf("target = %+v", view.Target)
	}
	if len(view.Items) == 0 {
		t.Fatalf("候选为空（body=%s）", rec.Body.String())
	}
	if view.Total != len(view.Items) {
		t.Fatalf("total = %d, items = %d（limit 足够时两者应相等）", view.Total, len(view.Items))
	}
	top := view.Items[0]
	if top.UserID != routeTechZhang {
		t.Fatalf("第一名 = %d, want %d（满分：技能全中 + 同站点 + 无在途）", top.UserID, routeTechZhang)
	}
	if top.Score != top.MaxScore || top.MaxScore != 1000 {
		t.Fatalf("score/max = %d/%d, want 1000/1000", top.Score, top.MaxScore)
	}
	if len(top.Factors) != 3 {
		t.Fatalf("factors = %v, want 三个", top.Factors)
	}
	for _, item := range view.Items {
		if item.UserID == routeTechOff {
			t.Fatal("on_duty=false 的人出现在候选里")
		}
		if item.UserID == routeTechCross {
			t.Fatal("跨中心的人出现在候选里")
		}
	}
	// 未登记技能 + 30h 未确认 → 两个标记都要在响应里。
	var li bool
	for _, item := range view.Items {
		if item.UserID == routeTechLi {
			li = true
			if !item.SkillsUnregistered {
				t.Fatal("未登记技能的行必须带 skills_unregistered=true")
			}
			if item.DutyState != "stale" || !item.DutyStale {
				t.Fatalf("30h 未确认必须是 stale，got %q/%v", item.DutyState, item.DutyStale)
			}
		}
	}
	if !li {
		t.Fatal("李强（stale）不在候选里：stale 要保留并标记，不能当 off")
	}
}

// 空列表是 200 + reason，不是 404/409。
func TestAssignCandidatesEmptyIs200WithReason(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	for _, row := range s.techs.rows {
		row.OnDuty = false
	}
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（空结果不是错误）", rec.Code)
	}
	var view struct {
		Items  []json.RawMessage `json:"items"`
		Reason string            `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Items == nil {
		t.Fatal("items 必须是 [] 而不是缺键/null（前端判据是长度）")
	}
	if len(view.Items) != 0 {
		t.Fatalf("items = %d, want 0", len(view.Items))
	}
	if view.Reason != "no_on_duty" {
		t.Fatalf("reason = %q, want no_on_duty", view.Reason)
	}
}

func TestAssignCandidatesOrderNotFound(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/9999/assign-candidates", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ② limit 的边界
// ---------------------------------------------------------------------------

func TestAssignCandidatesLimitBounds(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	for _, raw := range []string{"0", "-3", "99", "abc"} {
		rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates?limit="+raw, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("limit=%s → %d, want 400（不静默截断）", raw, rec.Code)
		}
		env := decodeEnvelope(t, rec)
		if env.Code != "mechops.invalid_argument" {
			t.Fatalf("limit=%s → code %q, want mechops.invalid_argument", raw, env.Code)
		}
	}
	rec := s.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates?limit=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=1 → %d, want 200", rec.Code)
	}
	var view struct {
		Items []json.RawMessage `json:"items"`
		Total int               `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(view.Items) != 1 {
		t.Fatalf("limit=1 返回 %d 条", len(view.Items))
	}
	if view.Total < 2 {
		t.Fatalf("total = %d, 应为截断前的候选数（至少 2）", view.Total)
	}
}

// ---------------------------------------------------------------------------
// ③ 代派的四种拒绝
// ---------------------------------------------------------------------------

func TestAssignOrderSuccess(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign",
		fmt.Sprintf(`{"user_id":%d,"note":"张工在 3 号隧道附近"}`, routeTechZhang))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var detail struct {
		Order struct {
			Status       string  `json:"status"`
			AssigneeID   *uint64 `json:"assignee_id"`
			AssigneeTeam string  `json:"assignee_team"`
		} `json:"order"`
		Events []struct {
			EventType  string `json:"event_type"`
			FromStatus string `json:"from_status"`
			ToStatus   string `json:"to_status"`
			Note       string `json:"note"`
		} `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if detail.Order.Status != "assigned" {
		t.Fatalf("status = %q, want assigned", detail.Order.Status)
	}
	// 响应里的 assignee_id 必须是 technician.user_id（与 F 的行级隔离同域）。
	if detail.Order.AssigneeID == nil || *detail.Order.AssigneeID != routeTechZhang {
		t.Fatalf("assignee_id = %v, want %d", detail.Order.AssigneeID, routeTechZhang)
	}
	if detail.Order.AssigneeTeam != "TUN-A-1" {
		t.Fatalf("assignee_team = %q, want TUN-A-1", detail.Order.AssigneeTeam)
	}
	if len(detail.Events) != 1 || detail.Events[0].EventType != "assigned" {
		t.Fatalf("events = %+v, want 一条 assigned", detail.Events)
	}
	if detail.Events[0].FromStatus != "pending" || detail.Events[0].ToStatus != "assigned" {
		t.Fatalf("event %s→%s, want pending→assigned", detail.Events[0].FromStatus, detail.Events[0].ToStatus)
	}
}

func TestAssignOrderCrossSection409(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign",
		fmt.Sprintf(`{"user_id":%d}`, routeTechCross))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（不是 403：能改的是请求本身）", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.dispatch_cross_section" {
		t.Fatalf("code = %q, want mechops.dispatch_cross_section", env.Code)
	}
	var detail struct {
		TechnicianSection string `json:"technician_section"`
		OrderSection      string `json:"order_section"`
	}
	if err := json.Unmarshal(env.Details, &detail); err != nil {
		t.Fatalf("decode details: %v（raw=%s）", err, env.Details)
	}
	if detail.TechnicianSection != "SEC-2" || detail.OrderSection != "SEC-1" {
		t.Fatalf("details = %+v", detail)
	}
}

func TestAssignOrderUnknownTechnician404(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign", `{"user_id":999999}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.technician_not_found" {
		t.Fatalf("code = %q, want mechops.technician_not_found（拿到 mechops.not_found 说明 mapError 的分支顺序反了）", env.Code)
	}
}

func TestAssignOrderNotAllowed409(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/502/assign",
		fmt.Sprintf(`{"user_id":%d}`, routeTechZhang))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（processing 之后改派等于抢活）", rec.Code)
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.dispatch_not_allowed" {
		t.Fatalf("code = %q, want mechops.dispatch_not_allowed", env.Code)
	}
}

func TestAssignOrderMissingUserID400(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign", `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ④ F 的写面
// ---------------------------------------------------------------------------

func TestAssignOrderByFieldToOther403(t *testing.T) {
	s := newDispatchRouteServer(t, "field")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign",
		fmt.Sprintf(`{"user_id":%d}`, routeTechZhang))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（F 只能自领）", rec.Code)
	}
	if s.orders.orders[501].AssigneeID != nil {
		t.Fatal("403 时不该写 assignee_id")
	}
}

func TestAssignOrderByFieldToSelf200(t *testing.T) {
	s := newDispatchRouteServer(t, "field")
	rec := s.do(t, http.MethodPost, "/v1/mechops/orders/501/assign",
		fmt.Sprintf(`{"user_id":%d}`, routeFieldUserID))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var detail struct {
		Order struct {
			AssigneeID *uint64 `json:"assignee_id"`
		} `json:"order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if detail.Order.AssigneeID == nil || *detail.Order.AssigneeID != routeFieldUserID {
		t.Fatalf("assignee_id = %v, want %d", detail.Order.AssigneeID, routeFieldUserID)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 权限
// ---------------------------------------------------------------------------

func TestDispatchEndpointsPermissionMatrix(t *testing.T) {
	// viewer：读得住（orders:list），写不住（没有 orders:write）。
	viewer := newDispatchRouteServer(t, "viewer")
	if rec := viewer.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer 读候选 status = %d, want 200（候选属于订单读面）", rec.Code)
	}
	if rec := viewer.do(t, http.MethodPost, "/v1/mechops/orders/501/assign",
		fmt.Sprintf(`{"user_id":%d}`, routeTechZhang)); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer 派单 status = %d, want 403（V 没有 orders:write）", rec.Code)
	}
	// field：两个键都有。
	field := newDispatchRouteServer(t, "field")
	if rec := field.do(t, http.MethodGet, "/v1/mechops/orders/501/assign-candidates", ""); rec.Code != http.StatusOK {
		t.Fatalf("field 读候选 status = %d, want 200", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 成本读面 + 路由顺序
// ---------------------------------------------------------------------------

// GET /orders/{id}/cost 与 GET /orders/{id} 的 cost 段**逐字节相等**。
func TestGetOrderCostEqualsDetailCostSegment(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	detail := s.do(t, http.MethodGet, "/v1/mechops/orders/501", "")
	if detail.Code != http.StatusOK {
		t.Fatalf("GET order status = %d（body=%s）", detail.Code, detail.Body.String())
	}
	cost := s.do(t, http.MethodGet, "/v1/mechops/orders/501/cost", "")
	if cost.Code != http.StatusOK {
		t.Fatalf("GET order cost status = %d（body=%s）", cost.Code, cost.Body.String())
	}

	var detailBody struct {
		Cost json.RawMessage `json:"cost"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &detailBody); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detailBody.Cost) == 0 {
		t.Fatal("GET /orders/{id} 没有 cost 段")
	}
	// 逐字节相等：同一个对象、同一份派生、同一个字段顺序。
	if strings.TrimSpace(string(detailBody.Cost)) != strings.TrimSpace(cost.Body.String()) {
		t.Fatalf("两处 cost 段不一致：\n详情：%s\n读面：%s", detailBody.Cost, cost.Body.String())
	}

	// 再按字段比一遍（不只依赖序列化顺序），并把"它确实是派生值"钉住。
	var fromDetail, fromEndpoint map[string]any
	if err := json.Unmarshal(detailBody.Cost, &fromDetail); err != nil {
		t.Fatalf("decode detail cost: %v", err)
	}
	if err := json.Unmarshal(cost.Body.Bytes(), &fromEndpoint); err != nil {
		t.Fatalf("decode endpoint cost: %v", err)
	}
	if len(fromDetail) == 0 || len(fromDetail) != len(fromEndpoint) {
		t.Fatalf("cost 字段数不同：详情 %d，读面 %d", len(fromDetail), len(fromEndpoint))
	}
	for key, want := range fromDetail {
		got, ok := fromEndpoint[key]
		if !ok {
			t.Fatalf("读面缺少字段 %q", key)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("字段 %q：详情 %v，读面 %v", key, want, got)
		}
	}
	// 90 分钟 × 120 元/小时 = 18000 分（派生，不是入参回显）。
	if fmt.Sprint(fromEndpoint["labor_cost_cent"]) != "18000" {
		t.Fatalf("labor_cost_cent = %v, want 18000", fromEndpoint["labor_cost_cent"])
	}
	// 这张单缺外委与停机费率 → 不完整，所以 cost_total_cent 是 null 而
	// **不是 0**（"还不知道"与"没花钱"是两件事，T-30 的口径）。两个 key
	// 必须同时出现在读面里，否则客户端无法区分这两种情形。
	if v, ok := fromEndpoint["cost_total_cent"]; !ok || v != nil {
		t.Fatalf("cost_total_cent = %v（存在=%v），want 显式 null（成本不完整）", v, ok)
	}
	if fmt.Sprint(fromEndpoint["cost_known_cent"]) != "30000" {
		t.Fatalf("cost_known_cent = %v, want 30000（人工 18000 + 备件 12000）", fromEndpoint["cost_known_cent"])
	}
	if fmt.Sprint(fromEndpoint["cost_complete"]) != "false" {
		t.Fatalf("cost_complete = %v, want false", fromEndpoint["cost_complete"])
	}
}

func TestGetOrderCostNotFound(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	if rec := s.do(t, http.MethodGet, "/v1/mechops/orders/9999/cost", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// 路由顺序：三条新路由都必须命中自己，不能被 `/orders/{id}` 或 `/technicians` 抢走。
func TestDispatchRoutesAreNotSwallowed(t *testing.T) {
	s := newDispatchRouteServer(t, "admin")
	cases := []struct {
		method, path string
		want         int
		why          string
	}{
		{http.MethodGet, "/v1/mechops/orders/501/assign-candidates", http.StatusOK,
			"3 段子资源不能被 /orders/{id}（2 段）吃掉"},
		{http.MethodGet, "/v1/mechops/orders/501/cost", http.StatusOK,
			"3 段子资源不能被 /orders/{id} 吃掉"},
		{http.MethodGet, "/v1/mechops/technicians", http.StatusOK,
			"/technicians 是静态 2 段，不能被任何通配段吃掉"},
	}
	for _, c := range cases {
		rec := s.do(t, c.method, c.path, "")
		if rec.Code != c.want {
			t.Errorf("%s %s → %d, want %d（%s）", c.method, c.path, rec.Code, c.want, c.why)
		}
	}
}

// 装配缺陷：Technicians 端口 nil → 501 not_wired（不是"这个路段没人"）。
func TestAssignCandidatesWithoutPort501(t *testing.T) {
	sites := routeTechSites()
	domain := biz.New(biz.Options{
		Orders: &routeDispatchOrders{orders: map[uint64]*mechops.WorkOrder{
			501: {ID: 501, OrderNo: "MO-501", Dom: "dom:1", Status: mechops.OrderPending,
				SectionCode: "SEC-1", ReviewJSON: "{}", ResourceIDsJSON: "[]",
				ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}"},
		}},
		Sites: &routeDispatchSites{sites: sites},
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	router := chi.NewRouter()
	// AuditMiddleware 必须先装：tenantctx.SetOnSlot 依赖它预先放进 ctx 的 slot，
	// 少这一步 withLabelRole 写不进去，请求会变成 401。
	router.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	router.Use(withLabelRole("admin"))
	handler.Register(router)
	req := httptest.NewRequest(http.MethodGet, "/v1/mechops/orders/501/assign-candidates", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501（装配缺陷不是「没人可派」）", rec.Code)
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.not_wired" {
		t.Fatalf("code = %q, want mechops.not_wired", env.Code)
	}
}
