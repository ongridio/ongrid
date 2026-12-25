package acceptance

// ---------------------------------------------------------------------------
// T-32（FR-403 技术人员画像与派单候选）的**独立验证**用例。
//
// 与既有 harness_test.go 分开的第一个理由：本文件不复用 harness 的 caller
// 白名单（那里只有六个固定身份），而 T-32 需要"任意 user_id 的 F 角色"，且
// 被验证的正是 assignee_id 与 user_id 的**同域**性质 —— 用固定 id 反而看不出来。
// 所以这里自带一个极小栈：真实 SQLite（fixtures.SeededDBWith）+ 真实 store
// （mechopsdata.New）+ 真实 biz + 真实 chi 路由，三层贯通；只有 IAM 是脚本替身
// （与生产一致，它是跨模块端口）。
//
// 每条断言对应任务书里"必须独立证伪的七件事"之一，失败信息直接写出**期望值
// 与实测值**，便于判定是源码缺陷还是用例缺陷：
//
//	① 首派 / 改派两条路（事件 from/to）
//	② assignee_id 写的是 technician.user_id（raw SQL + F 可见性）
//	③ on_duty 与 on_duty_updated_at 同一条 UPDATE
//	④ POST 撞 user_id → 409 且不覆盖
//	⑤ 没有 load_score 列
//	⑥ 三维打分的口径与两次查询的确定性
//	⑦ 权限（F 的写面只有自己的 on_duty；零新增权限键）
//	⑧ 三条边界（跨中心 / cost 薄端点一致 / 事件闭集与表数）
// ---------------------------------------------------------------------------

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	modelmechops "github.com/ongridio/ongrid/internal/manager/model/mechops"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// verifyCallerHeader 是本文件的身份选择器（与 harness 的 X-Test-Caller 分开，
// 免得两个文件的名字空间互相影响）。
const verifyCallerHeader = "X-Verify-Caller"

// ---------------------------------------------------------------------------
// 极小全栈
// ---------------------------------------------------------------------------

type vHarness struct {
	T      *testing.T
	DB     *gorm.DB
	DS     *fixtures.Dataset
	IAM    *fixtures.FakeIAM
	Domain *bizmechops.Service
	Srv    *httptest.Server

	tenants map[string]tenantctx.Tenant
}

func newVerifyHarness(t *testing.T) *vHarness {
	t.Helper()
	db, ds := fixtures.SeededDBWith(t, fixtures.DefaultOptions())
	iam := fixtures.NewFakeIAM()
	repo := mechopsdata.New(db)
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	domain := bizmechops.New(bizmechops.Options{
		Config:      bizmechops.Config{Enabled: true, SeedCatalogs: true},
		Types:       repo,
		Sites:       repo,
		Resources:   repo,
		Collect:     repo,
		Status:      repo,
		Alerts:      repo,
		Orders:      repo,
		Views:       repo,
		Contracts:   repo,
		FA:          repo,
		Ledger:      repo,
		Audit:       repo,
		Labels:      repo,
		Technicians: repo,
		IAM:         iam,
		Log:         log,
	})

	h := &vHarness{
		T: t, DB: db, DS: ds, IAM: iam, Domain: domain,
		tenants: map[string]tenantctx.Tenant{},
	}
	router := chi.NewRouter()
	router.Use(h.identity)
	mechopsserver.New(mechopssvc.New(domain, iam)).Register(router)
	h.Srv = httptest.NewServer(router)
	t.Cleanup(h.Srv.Close)
	return h
}

// addCaller 注册一个身份；F（mechops_field）同时绑上 dom A，否则 scope 是
// fail-closed 的（一个 dom 都没有 = 什么都看不到），会把断言变成"401/403 到处有"。
func (h *vHarness) addCaller(name string, t tenantctx.Tenant) string {
	h.tenants[name] = t
	if t.UserID != 0 && len(h.IAM.DomainsByUser[t.UserID]) == 0 && !t.IsSuperuser {
		h.IAM.DomainsByUser[t.UserID] = []string{fixtures.DomA}
	}
	return name
}

func (h *vHarness) identity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t, ok := h.tenants[r.Header.Get(verifyCallerHeader)]; ok {
			r = r.WithContext(tenantctx.With(r.Context(), t))
		}
		next.ServeHTTP(w, r)
	})
}

// 三个固定身份：超管（跨域登记用）、调度 D（派单）、F（现场技师）。
func (h *vHarness) super() string {
	return h.addCaller("super", tenantctx.Tenant{
		UserID: 9000, Email: "super@verify.test", Role: "admin", IsSuperuser: true,
	})
}

func (h *vHarness) dispatcher() string {
	return h.addCaller("dispatcher", tenantctx.Tenant{
		UserID: fixtures.UserDispatcher, Email: "dispatch@verify.test", Role: "mechops_operator",
	})
}

// field 注册一个 F 身份（角色 mechops_field → Scope.IsFieldScope()==true）。
func (h *vHarness) field(userID uint64) string {
	name := "field-" + strconv.FormatUint(userID, 10)
	return h.addCaller(name, tenantctx.Tenant{
		UserID: userID, Email: name + "@verify.test", Role: "mechops_field",
	})
}

type vResp struct {
	Status int
	Body   []byte
}

func (r vResp) decode(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode %q: %v", string(r.Body), err)
	}
}

func (r vResp) code(t *testing.T) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(r.Body, &body)
	return body.Code
}

func (h *vHarness) do(method, path string, body any, as string) vResp {
	h.T.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.T.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.Srv.URL+path, reader)
	if err != nil {
		h.T.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(verifyCallerHeader, as)
	resp, err := h.Srv.Client().Do(req)
	if err != nil {
		h.T.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.T.Fatalf("read body: %v", err)
	}
	return vResp{Status: resp.StatusCode, Body: raw}
}

// ---------------------------------------------------------------------------
// 夹具与数据读取
// ---------------------------------------------------------------------------

// siteID 在 fixture 站点树里按 (dom, site_type) 找一行。
func (h *vHarness) siteID(dom, siteType string) uint64 {
	h.T.Helper()
	for _, s := range h.DS.Sites {
		if s.Dom == dom && s.SiteType == siteType {
			return s.ID
		}
	}
	h.T.Fatalf("fixture 里没有 dom=%s site_type=%s 的站点", dom, siteType)
	return 0
}

// pendingOrder 返回 dom A 的 pending 单（fixture 保证存在）。
func (h *vHarness) pendingOrder() *modelmechops.WorkOrder {
	h.T.Helper()
	wo, ok := h.DS.WorkOrderIn(fixtures.DomA)
	if !ok {
		h.T.Fatal("fixture 没有 dom A 的工单")
	}
	var row modelmechops.WorkOrder
	if err := h.DB.Where("id = ?", wo.ID).First(&row).Error; err != nil {
		h.T.Fatalf("read order %d: %v", wo.ID, err)
	}
	return &row
}

// primaryResource 返回工单主设备（派单目标技能的来源）。
func (h *vHarness) primaryResource(order *modelmechops.WorkOrder) *modelmechops.Resource {
	h.T.Helper()
	for _, r := range h.DS.Resources {
		if r.ID == order.PrimaryResourceID {
			return r
		}
	}
	h.T.Fatalf("fixture 里没有资源 %d", order.PrimaryResourceID)
	return nil
}

func (h *vHarness) orderRow(id uint64) *modelmechops.WorkOrder {
	h.T.Helper()
	var row modelmechops.WorkOrder
	if err := h.DB.Where("id = ?", id).First(&row).Error; err != nil {
		h.T.Fatalf("read order %d: %v", id, err)
	}
	return &row
}

func (h *vHarness) events(orderID uint64) []modelmechops.WorkOrderEvent {
	h.T.Helper()
	var rows []modelmechops.WorkOrderEvent
	if err := h.DB.Where("order_id = ?", orderID).Order("id asc").Find(&rows).Error; err != nil {
		h.T.Fatalf("read events: %v", err)
	}
	return rows
}

// lastAssignedEvent 返回最后一条 assigned 事件（首派 / 改派各写一条）。
func (h *vHarness) lastAssignedEvent(orderID uint64) modelmechops.WorkOrderEvent {
	h.T.Helper()
	rows := h.events(orderID)
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].EventType == modelmechops.WOEventAssigned {
			return rows[i]
		}
	}
	h.T.Fatalf("工单 %d 没有任何 assigned 事件；事件数=%d", orderID, len(rows))
	return modelmechops.WorkOrderEvent{}
}

// vTechRow 是 raw SQL 读出来的技术员行（**故意走 raw SQL**：这一层要看的是
// 库里到底写了什么，而不是 store 读回来投影成什么样）。
type vTechRow struct {
	ID                uint64     `gorm:"column:id"`
	UserID            uint64     `gorm:"column:user_id"`
	Name              string     `gorm:"column:name"`
	SkillsJSON        string     `gorm:"column:skills_json"`
	OnDuty            bool       `gorm:"column:on_duty"`
	OnDutyUpdatedAt   *time.Time `gorm:"column:on_duty_updated_at"`
	HomeSiteID        uint64     `gorm:"column:home_site_id"`
	TechnicianDeleted int        `gorm:"column:delete_marker"`
}

func (h *vHarness) techRowByUser(userID uint64) vTechRow {
	h.T.Helper()
	var row vTechRow
	if err := h.DB.Raw(`SELECT id, user_id, name, skills_json, on_duty, on_duty_updated_at,
		home_site_id, delete_marker FROM mechops_technicians WHERE user_id = ?`, userID).
		Scan(&row).Error; err != nil {
		h.T.Fatalf("raw select technician user_id=%d: %v", userID, err)
	}
	return row
}

// createTech 走真实端点 POST /technicians（不直接插库：登记路径本身就是被测对象）。
func (h *vHarness) createTech(as string, body map[string]any) uint64 {
	h.T.Helper()
	resp := h.do(http.MethodPost, "/v1/mechops/technicians", body, as)
	if resp.Status != http.StatusOK {
		h.T.Fatalf("POST /technicians (user_id=%v) = %d, body %s",
			body["user_id"], resp.Status, resp.Body)
	}
	var out struct {
		ID uint64 `json:"id"`
	}
	resp.decode(h.T, &out)
	if out.ID == 0 {
		h.T.Fatalf("POST /technicians 没有回填 id: %s", resp.Body)
	}
	return out.ID
}

type vCandidate struct {
	TechnicianID       uint64 `json:"technician_id"`
	UserID             uint64 `json:"user_id"`
	Name               string `json:"name"`
	HomeSiteID         uint64 `json:"home_site_id"`
	Distance           int    `json:"distance"`
	DutyState          string `json:"duty_state"`
	InFlight           int    `json:"in_flight"`
	Score              int    `json:"score"`
	MaxScore           int    `json:"max_score"`
	SkillsUnregistered bool   `json:"skills_unregistered"`
	SkillsInvalid      bool   `json:"skills_invalid"`
	DutyStale          bool   `json:"duty_stale"`
	Factors            []struct {
		ID    string `json:"id"`
		Value int    `json:"value"`
	} `json:"factors"`
}

type vCandidatesView struct {
	Items              []vCandidate `json:"items"`
	Total              int          `json:"total"`
	Reason             string       `json:"reason"`
	DirectoryAvailable bool         `json:"directory_available"`
	ExcludedInactive   int          `json:"excluded_inactive"`
	Target             struct {
		ResourceID   uint64 `json:"resource_id"`
		ResourceType string `json:"resource_type"`
		FaultFamily  string `json:"fault_family"`
		SiteID       uint64 `json:"site_id"`
		SectionCode  string `json:"section_code"`
	} `json:"target"`
}

func (h *vHarness) candidates(orderID uint64, as string) vCandidatesView {
	h.T.Helper()
	resp := h.do(http.MethodGet,
		"/v1/mechops/orders/"+strconv.FormatUint(orderID, 10)+"/assign-candidates?limit=20", nil, as)
	if resp.Status != http.StatusOK {
		h.T.Fatalf("GET assign-candidates = %d, body %s", resp.Status, resp.Body)
	}
	var view vCandidatesView
	resp.decode(h.T, &view)
	return view
}

func (v vCandidatesView) byUser(userID uint64) (vCandidate, bool) {
	for _, it := range v.Items {
		if it.UserID == userID {
			return it, true
		}
	}
	return vCandidate{}, false
}

func (v vCandidatesView) userIDs() []uint64 {
	out := make([]uint64, 0, len(v.Items))
	for _, it := range v.Items {
		out = append(out, it.UserID)
	}
	return out
}

func (c vCandidate) factor(id string) (int, bool) {
	for _, f := range c.Factors {
		if f.ID == id {
			return f.Value, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// ① 首派与改派走两条不同的路
// ---------------------------------------------------------------------------

func TestVerifyT32FirstAssignThenReassign(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	order := h.pendingOrder()
	site := h.siteID(fixtures.DomA, "toll_station")

	first := uint64(9301)
	second := uint64(9302)
	h.createTech(disp, map[string]any{
		"user_id": first, "name": "首派甲", "home_site_id": site, "on_duty": true,
	})
	h.createTech(disp, map[string]any{
		"user_id": second, "name": "改派乙", "home_site_id": site, "on_duty": true,
	})

	// --- 首派：pending → assigned，走状态机合法边 ---
	resp := h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": first, "note": "首派"}, disp)
	if resp.Status != http.StatusOK {
		t.Fatalf("首派 status = %d, want 200 (body %s)", resp.Status, resp.Body)
	}
	ev := h.lastAssignedEvent(order.ID)
	if ev.FromStatus != modelmechops.OrderPending || ev.ToStatus != modelmechops.OrderAssigned {
		t.Errorf("首派事件 from/to = %q→%q, want pending→assigned", ev.FromStatus, ev.ToStatus)
	}
	if got := h.orderRow(order.ID).Status; got != modelmechops.OrderAssigned {
		t.Fatalf("首派后 order.status = %q, want assigned", got)
	}
	t.Logf("① 首派事件: from=%q to=%q actor=%v", ev.FromStatus, ev.ToStatus, ev.ActorID)

	// --- 改派：assigned → assigned，**不走状态机**（不是合法边） ---
	resp = h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": second, "note": "改派"}, disp)
	if resp.Status != http.StatusOK {
		t.Fatalf("改派 status = %d, want 200 —— assigned→assigned 不是状态机边，"+
			"改派若塞进 TransitionOrder 会在这里 409 (body %s)", resp.Status, resp.Body)
	}
	ev = h.lastAssignedEvent(order.ID)
	if ev.FromStatus != modelmechops.WOEventAssigned || ev.ToStatus != modelmechops.WOEventAssigned {
		t.Errorf("改派事件 from/to = %q→%q, want assigned→assigned",
			ev.FromStatus, ev.ToStatus)
	}
	if string(ev.PayloadJSON) == "" || !strings.Contains(ev.PayloadJSON, `"previous_assignee_id"`) {
		t.Errorf("改派事件 payload 缺 previous_assignee_id: %s", ev.PayloadJSON)
	}
	if !strings.Contains(ev.PayloadJSON, strconv.FormatUint(first, 10)) {
		t.Errorf("改派事件 payload 里的 previous_assignee_id 不是首派人 %d: %s", first, ev.PayloadJSON)
	}
	t.Logf("① 改派事件: from=%q to=%q payload=%s", ev.FromStatus, ev.ToStatus, ev.PayloadJSON)

	row := h.orderRow(order.ID)
	if row.AssigneeID == nil || *row.AssigneeID != second {
		t.Fatalf("改派后 assignee_id = %v, want %d", row.AssigneeID, second)
	}

	// --- processing 之后不许派（人已在干，改派等于抢活） ---
	resp = h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/events",
		map[string]any{"to_status": modelmechops.OrderProcessing}, disp)
	if resp.Status != http.StatusOK {
		t.Fatalf("assigned→processing status = %d, body %s", resp.Status, resp.Body)
	}
	resp = h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": first}, disp)
	if resp.Status != http.StatusConflict {
		t.Fatalf("processing 状态代派 status = %d, want 409 (body %s)", resp.Status, resp.Body)
	}
	if code := resp.code(t); code != "mechops.dispatch_not_allowed" {
		t.Errorf("processing 代派 code = %q, want mechops.dispatch_not_allowed", code)
	}
	if got := h.orderRow(order.ID).AssigneeID; got == nil || *got != second {
		t.Errorf("被拒的改派改动了 assignee_id: %v, want 仍为 %d", got, second)
	}
}

// ---------------------------------------------------------------------------
// ② assignee_id 写的是 technician.user_id，不是技术员表的自增 id
// ---------------------------------------------------------------------------

func TestVerifyT32AssigneeIsUserIDNotTechnicianPK(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	order := h.pendingOrder()
	site := h.siteID(fixtures.DomA, "toll_station")

	// 先在库里塞几条别人的档案，把自增 id 抬起来，让 user_id 与 id 必然不同。
	for _, uid := range []uint64{9311, 9312, 9313} {
		h.createTech(disp, map[string]any{
			"user_id": uid, "name": "填充", "home_site_id": site, "on_duty": false,
		})
	}
	target := uint64(9314)
	techID := h.createTech(disp, map[string]any{
		"user_id": target, "name": "目标", "home_site_id": site, "on_duty": true,
	})

	raw := h.techRowByUser(target)
	if raw.ID == 0 {
		t.Fatalf("raw SQL 没有读到技术员 user_id=%d", target)
	}
	if raw.ID == raw.UserID {
		t.Fatalf("夹具失效：technician.id(%d) 与 user_id(%d) 相同，这条用例证明不了任何事",
			raw.ID, raw.UserID)
	}
	if raw.ID != techID {
		t.Fatalf("POST 返回的 id(%d) 与库里的 id(%d) 不一致", techID, raw.ID)
	}
	t.Logf("② 技术员行: technician.id=%d technician.user_id=%d（故意不同）", raw.ID, raw.UserID)

	resp := h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": target}, disp)
	if resp.Status != http.StatusOK {
		t.Fatalf("代派 status = %d, body %s", resp.Status, resp.Body)
	}

	var got struct {
		AssigneeID *uint64 `gorm:"column:assignee_id"`
	}
	if err := h.DB.Raw("SELECT assignee_id FROM mechops_work_orders WHERE id = ?", order.ID).
		Scan(&got).Error; err != nil {
		t.Fatalf("raw select assignee_id: %v", err)
	}
	if got.AssigneeID == nil {
		t.Fatalf("raw SQL: order.assignee_id IS NULL")
	}
	t.Logf("② raw SQL: order.assignee_id=%d（technician.id=%d）", *got.AssigneeID, raw.ID)
	if *got.AssigneeID != target {
		t.Fatalf("order.assignee_id = %d, want %d（= technician.user_id）；"+
			"若这里是 %d 说明写的是技术员表主键 —— field_scope 的 F 行级隔离会静默失效",
			*got.AssigneeID, target, raw.ID)
	}
	if *got.AssigneeID == raw.ID {
		t.Fatalf("order.assignee_id 写成了技术员表主键 %d（应为 user_id %d）", raw.ID, target)
	}

	// F 行级隔离的可见性：写错 id 时 SQL 不报错，只是"查不到"。
	// 这一步是上一条断言的**可观察后果**，也是它存在的理由。
	f := h.field(target)
	listResp := h.do(http.MethodGet, "/v1/mechops/orders?page_size=100", nil, f)
	if listResp.Status != http.StatusOK {
		t.Fatalf("F 查工单列表 status = %d, body %s", listResp.Status, listResp.Body)
	}
	var list struct {
		Items []struct {
			ID uint64 `json:"id"`
		} `json:"items"`
	}
	listResp.decode(t, &list)
	found := false
	for _, it := range list.Items {
		if it.ID == order.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("F(user_id=%d) 看不到派给自己的单 %d（items=%d 条）："+
			"assignee_id 与 user_id 不同域时就是这个症状 —— SQL 不报错，只是查不到",
			target, order.ID, len(list.Items))
	}

	// 反向：另一个 F 不能看到这张单。
	other := h.field(9319)
	otherResp := h.do(http.MethodGet, "/v1/mechops/orders?page_size=100", nil, other)
	var otherList struct {
		Items []struct {
			ID uint64 `json:"id"`
		} `json:"items"`
	}
	otherResp.decode(t, &otherList)
	for _, it := range otherList.Items {
		if it.ID == order.ID {
			t.Fatalf("F(user_id=9319) 看到了别人名下的单 %d：行级隔离失效", order.ID)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ on_duty 与 on_duty_updated_at 必须同一条 UPDATE
// ---------------------------------------------------------------------------

func TestVerifyT32DutyTimestampWrittenTogether(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	site := h.siteID(fixtures.DomA, "toll_station")

	// (a) POST 之后时间戳必须非空 —— 两种 on_duty 值都验（工程师声称"无条件盖"）。
	for _, onDuty := range []bool{true, false} {
		userID := uint64(9321)
		if !onDuty {
			userID = 9322
		}
		id := h.createTech(disp, map[string]any{
			"user_id": userID, "name": "新建", "home_site_id": site, "on_duty": onDuty,
		})
		raw := h.techRowByUser(userID)
		if raw.ID != id {
			t.Fatalf("id 不一致: %d vs %d", raw.ID, id)
		}
		if raw.OnDutyUpdatedAt == nil {
			t.Fatalf("POST /technicians (on_duty=%v) 之后 on_duty_updated_at 是 NULL："+
				"新建即 stale，三态设计在新数据上先错一次", onDuty)
		}
		if d := time.Since(*raw.OnDutyUpdatedAt); d > time.Minute || d < -time.Minute {
			t.Errorf("POST 写入的 on_duty_updated_at = %v，离 now 有 %v", raw.OnDutyUpdatedAt, d)
		}
		t.Logf("③ POST on_duty=%v → on_duty_updated_at=%v（非空）", onDuty, raw.OnDutyUpdatedAt)
	}

	// (b) PATCH 只带 {"on_duty": true}：时间戳必须≈now，派生状态从 stale 变 on。
	userID := uint64(9323)
	id := h.createTech(disp, map[string]any{
		"user_id": userID, "name": "上班的人", "home_site_id": site, "on_duty": false,
	})
	// 把时间戳改到 30 天前（模拟"上次点上班是上个月"）。
	stale := time.Now().Add(-30 * 24 * time.Hour)
	if err := h.DB.Exec(`UPDATE mechops_technicians SET on_duty = 0, on_duty_updated_at = ? WHERE id = ?`,
		stale, id).Error; err != nil {
		t.Fatalf("backdate on_duty_updated_at: %v", err)
	}

	resp := h.do(http.MethodPatch, "/v1/mechops/technicians/"+strconv.FormatUint(id, 10),
		map[string]any{"on_duty": true}, disp)
	if resp.Status != http.StatusOK {
		t.Fatalf("PATCH on_duty status = %d, body %s", resp.Status, resp.Body)
	}
	var view struct {
		OnDuty          bool       `json:"on_duty"`
		DutyState       string     `json:"duty_state"`
		OnDutyUpdatedAt *time.Time `json:"on_duty_updated_at"`
	}
	resp.decode(t, &view)
	raw := h.techRowByUser(userID)
	if raw.OnDutyUpdatedAt == nil {
		t.Fatalf("PATCH on_duty=true 之后 on_duty_updated_at 仍是 NULL")
	}
	if d := time.Since(*raw.OnDutyUpdatedAt); d > 2*time.Minute || d < -2*time.Minute {
		t.Fatalf("PATCH 只带 on_duty 时时间戳没被刷新：库里是 %v（%v 前写的），"+
			"stale 判定会读到一个几周前的时间 → 刚点上班立刻被判过期",
			raw.OnDutyUpdatedAt, d)
	}
	if view.DutyState != bizmechops.DutyStateOn {
		t.Errorf("PATCH 后 duty_state = %q, want %q（时间戳与布尔必须在同一条 UPDATE 里）",
			view.DutyState, bizmechops.DutyStateOn)
	}
	if !raw.OnDuty {
		t.Errorf("PATCH 后库里 on_duty = false, want true")
	}
	t.Logf("③ PATCH {\"on_duty\":true} → on_duty=%v on_duty_updated_at=%v duty_state=%q",
		raw.OnDuty, raw.OnDutyUpdatedAt, view.DutyState)
}

// ---------------------------------------------------------------------------
// ④ POST 撞 user_id → 409 且不覆盖
// ---------------------------------------------------------------------------

func TestVerifyT32DuplicateUserIDConflictWithoutOverwrite(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	site := h.siteID(fixtures.DomA, "toll_station")

	userID := uint64(9331)
	h.createTech(disp, map[string]any{
		"user_id": userID, "name": "第一份档案", "home_site_id": site, "on_duty": true,
		"skills": map[string]any{"resource_types": []string{"camera"}},
	})
	firstRaw := h.techRowByUser(userID)

	// 同样的 user_id，技能换成 server（若实现是 upsert，这一行会被覆盖）。
	resp := h.do(http.MethodPost, "/v1/mechops/technicians", map[string]any{
		"user_id": userID, "name": "第二份档案", "home_site_id": site, "on_duty": false,
		"skills": map[string]any{"resource_types": []string{"server"}},
	}, disp)
	if resp.Status != http.StatusConflict {
		t.Fatalf("重复 user_id 的 POST status = %d, want 409 (body %s)", resp.Status, resp.Body)
	}
	if code := resp.code(t); code != "mechops.technician_exists" {
		t.Errorf("重复 user_id 的 code = %q, want mechops.technician_exists", code)
	}
	var detail struct {
		Details map[string]any `json:"details"`
	}
	resp.decode(t, &detail)
	if detail.Details == nil {
		t.Fatalf("409 body 没有 details 段: %s", resp.Body)
	}
	gotTechID, ok := detail.Details["technician_id"]
	if !ok {
		t.Fatalf("409 details 里没有 technician_id（调用方无法直接跳去 PATCH）: %s", resp.Body)
	}
	if num, isNum := gotTechID.(float64); !isNum || uint64(num) != firstRaw.ID {
		t.Errorf("409 details.technician_id = %v, want %d", gotTechID, firstRaw.ID)
	}

	after := h.techRowByUser(userID)
	if after.SkillsJSON != firstRaw.SkillsJSON {
		t.Errorf("重复 POST 覆盖了技能：之前 %q，现在 %q（应为原值不变，既不是新值也不是合并值）",
			firstRaw.SkillsJSON, after.SkillsJSON)
	}
	if bytes.Contains([]byte(after.SkillsJSON), []byte("server")) {
		t.Errorf("技能被写成了第二次请求里的 server: %q", after.SkillsJSON)
	}
	if after.Name != "第一份档案" {
		t.Errorf("重复 POST 覆盖了 name：%q", after.Name)
	}
	t.Logf("④ 409 details.technician_id=%v；技能仍为 %q", gotTechID, after.SkillsJSON)
}

// ---------------------------------------------------------------------------
// ⑤ 没有 load_score 列
// ---------------------------------------------------------------------------

func TestVerifyT32NoLoadScoreColumn(t *testing.T) {
	h := newVerifyHarness(t)

	type column struct {
		Name string `gorm:"column:name"`
		Type string `gorm:"column:type"`
	}
	var cols []column
	if err := h.DB.Raw(`SELECT name, type FROM pragma_table_info('mechops_technicians')`).
		Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info(mechops_technicians): %v", err)
	}
	if len(cols) == 0 {
		t.Fatalf("mechops_technicians 表不存在或没有列")
	}
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		names = append(names, c.Name)
		if strings.EqualFold(c.Name, "load_score") {
			t.Fatalf("mechops_technicians 出现了 load_score 列（%v）：负荷是「此刻在途单数」，"+
				"实时 COUNT，派生值不落库 —— 它的输入无法冻结，落库必然过期且过期了看不出来", names)
		}
	}
	for _, want := range []string{"id", "user_id", "name", "team_code", "home_site_id",
		"skills_json", "on_duty", "on_duty_updated_at", "created_at", "updated_at", "delete_marker"} {
		if !vContains(names, want) {
			t.Errorf("mechops_technicians 缺列 %q（现有 %v）", want, names)
		}
	}
	t.Logf("⑤ 列清单（无 load_score）：%v", names)
}

func vContains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ⑥ 三维打分的可复算与确定性
// ---------------------------------------------------------------------------

func TestVerifyT32ScoringSemanticsAndDeterminism(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	order := h.pendingOrder()
	res := h.primaryResource(order)
	site := h.siteID(fixtures.DomA, "toll_station")

	// 工单自己的 fault_family 决定"族"这一维。fixture 生成的单这一列是空串，
	// 先写成一个合法族，才能区分"类型命中+族命中(100)"与"仅类型命中(70)"。
	const family = "unreachable"
	if err := h.DB.Exec(`UPDATE mechops_work_orders SET fault_family = ? WHERE id = ?`,
		family, order.ID).Error; err != nil {
		t.Fatalf("set order fault_family: %v", err)
	}
	t.Logf("⑥ 目标：resource_type=%q fault_family=%q site_id=%d section=%q",
		res.ResourceType, family, res.SiteID, order.SectionCode)

	type spec struct {
		userID    uint64
		name      string
		skills    map[string]any
		onDuty    bool
		staleBy   time.Duration // >0 时把时间戳往前拨
		wantSkill int
		// home 非 0 时用这个站点（默认用订单主设备所在的收费站）。
		home uint64
	}
	specs := []spec{
		// 类型命中 + 族命中 → 100
		{userID: 9401, name: "全命中", skills: map[string]any{
			"resource_types": []string{res.ResourceType},
			"fault_families": []string{family},
		}, onDuty: true, wantSkill: 100},
		// **未登记 → 中性 50**（不是 0）
		{userID: 9402, name: "未登记", onDuty: true, wantSkill: 50},
		// 类型未命中、族命中 → 0（族不能越过类型给分）
		{userID: 9403, name: "只有族", skills: map[string]any{
			"fault_families": []string{family},
		}, onDuty: true, wantSkill: 0},
		// 类型命中、族未声明 → 70
		{userID: 9404, name: "只有类型", skills: map[string]any{
			"resource_types": []string{res.ResourceType},
		}, onDuty: true, wantSkill: 70},
		// 与 9401 同分，但 stale（用于验证 duty 这一维的排序）
		{userID: 9405, name: "全命中但过期", skills: map[string]any{
			"resource_types": []string{res.ResourceType},
			"fault_families": []string{family},
		}, onDuty: true, staleBy: 13 * time.Hour, wantSkill: 100},
		// 与 9402 完全同分同状态（用于验证最后一维 user_id 的唯一性）。
		//
		// ⚠️ 它**id 比 9402 小**：存储层按 t.id asc 返回，如果排序少了最后一维
		// （user_id asc），这段顺序会原样保留 → 9406 排在 9402 前面。这样"并列时
		// 靠引擎返回顺序"这个 bug 才是可杀的（若建号顺序与 user_id 同向，去掉
		// user_id 维也看不出差别，那条断言等于没写）。
		{userID: 9406, name: "未登记二号", onDuty: true, wantSkill: 50},
		{userID: 9407, name: "未登记三号(先建)", onDuty: true, wantSkill: 50},
		// ⚠️ 驻地是**父站点**（路段站），不是主设备所在的收费站：
		//    站点树上相距 1 跳 → location=80。若实现拿了拓扑图跳数或干脆算不出，
		//    这一行的 distance/location 会与 0/100、-1/50 都不符。
		{userID: 9408, name: "父站点", onDuty: true, wantSkill: 50,
			home: h.siteID(fixtures.DomA, "section")},
	}

	byUser := make(map[uint64]spec, len(specs))
	for _, sp := range specs {
		byUser[sp.userID] = sp
	}
	// 建号顺序**故意不是 user_id 升序**：并列组（9402/9406/9407）里 9402 最后建，
	// 于是 t.id 顺序是 9406 < 9407 < 9402，而期望输出顺序是 user_id 升序
	// （9402 → 9406 → 9407）。少了最后一维 user_id 的排序实现会原样返回
	// "9406, 9407, 9402" —— 这条断言才有杀伤力。
	createOrder := []uint64{9406, 9401, 9407, 9405, 9404, 9403, 9402, 9408}
	for _, userID := range createOrder {
		sp := byUser[userID]
		homeSite := site
		if sp.home != 0 {
			homeSite = sp.home
		}
		body := map[string]any{
			"user_id": sp.userID, "name": sp.name, "home_site_id": homeSite, "on_duty": sp.onDuty,
		}
		if sp.skills != nil {
			body["skills"] = sp.skills
		}
		id := h.createTech(disp, body)
		if sp.staleBy > 0 {
			if err := h.DB.Exec(
				`UPDATE mechops_technicians SET on_duty_updated_at = ? WHERE id = ?`,
				time.Now().Add(-sp.staleBy), id).Error; err != nil {
				t.Fatalf("backdate duty for %d: %v", sp.userID, err)
			}
		}
	}

	view := h.candidates(order.ID, disp)
	if view.Total != len(specs) {
		t.Fatalf("候选 total = %d, want %d（items=%d）", view.Total, len(specs), len(view.Items))
	}
	if view.Target.ResourceType != res.ResourceType || view.Target.FaultFamily != family {
		t.Errorf("target 回显 = {%q,%q}, want {%q,%q}",
			view.Target.ResourceType, view.Target.FaultFamily, res.ResourceType, family)
	}

	for _, sp := range specs {
		c, ok := view.byUser(sp.userID)
		if !ok {
			t.Fatalf("候选里没有 user_id=%d（%s）", sp.userID, sp.name)
		}
		skill, hasSkill := c.factor(bizmechops.FactorSkill)
		if !hasSkill {
			t.Fatalf("user_id=%d 的 factors 里没有 skill", sp.userID)
		}
		if skill != sp.wantSkill {
			t.Errorf("user_id=%d(%s) 的 skill 因子 = %d, want %d",
				sp.userID, sp.name, skill, sp.wantSkill)
		}
		loc, _ := c.factor(bizmechops.FactorLocation)
		wantDistance := 0
		wantLocation := bizmechops.LocationScoreSameSite
		if sp.home != 0 {
			// 父站点（路段站）与主设备所在的收费站相距 1 跳（站点树 LCA）。
			wantDistance = 1
			wantLocation = bizmechops.LocationScoreParentChild
		}
		if c.Distance != wantDistance || loc != wantLocation {
			t.Errorf("user_id=%d(%s) distance=%d location=%d, want distance=%d location=%d"+
				"（位置口径是站点树 LCA 跳数，不是拓扑图）",
				sp.userID, sp.name, c.Distance, loc, wantDistance, wantLocation)
		}
		load, _ := c.factor(bizmechops.FactorLoad)
		if load != bizmechops.LoadScoreMax {
			t.Errorf("user_id=%d 无在途单却 load=%d, want %d", sp.userID, load, bizmechops.LoadScoreMax)
		}
		// 可复算：Σ factors × weight == score（按 biz 的权重，不手抄算式）
		sum := skill*bizmechops.WeightSkill + loc*bizmechops.WeightLocation + load*bizmechops.WeightLoad
		if sum != c.Score {
			t.Errorf("user_id=%d 复算 %d != score %d（factors=%v）", sp.userID, sum, c.Score, c.Factors)
		}
		if c.MaxScore != bizmechops.MaxDispatchScore {
			t.Errorf("user_id=%d max_score = %d, want %d", sp.userID, c.MaxScore, bizmechops.MaxDispatchScore)
		}
		if sp.wantSkill == bizmechops.SkillScoreUnregistered && !c.SkillsUnregistered {
			t.Errorf("user_id=%d 未登记技能却没有 skills_unregistered 标记（面板会以为那是技能排序）", sp.userID)
		}
		if sp.wantSkill != bizmechops.SkillScoreUnregistered && c.SkillsUnregistered {
			t.Errorf("user_id=%d 已登记技能却被标成 skills_unregistered", sp.userID)
		}
	}

	// 确定性：同一张单连查两次，逐项顺序完全一致。
	second := h.candidates(order.ID, disp)
	if got, want := second.userIDs(), view.userIDs(); !equalUint64s(got, want) {
		t.Fatalf("两次候查询顺序不同：第一次 %v，第二次 %v（最后一维 user_id 必须唯一才谈得上确定性）",
			want, got)
	}
	t.Logf("⑥ 两次查询顺序一致：%v", view.userIDs())

	// 期望顺序：score desc → duty(on 优先) → in_flight asc → distance asc → user_id asc
	//
	//	9401 skill=100 → 900, on
	//	9405 skill=100 → 900, stale   （同分，duty 让 on 在前）
	//	9404 skill=70  → 850
	//	9402 skill=50  → 750（未登记）
	//	9406 skill=50  → 750（未登记）
	//	9407 skill=50  → 750（未登记）
	//	    ↑ 三者全并列，由 user_id asc 定序；它们的 t.id 顺序是 9406<9407<9402，
	//	      所以输出顺序 9402→9406→9407 只能由 user_id 那一维产生。
	//	9408 skill=50, location=80 → 690（父站点：技能中性但位置掉一档）
	//	9403 skill=0   → 500（类型未命中）
	wantOrder := []uint64{9401, 9405, 9404, 9402, 9406, 9407, 9408, 9403}
	if !equalUint64s(view.userIDs(), wantOrder) {
		t.Errorf("候选顺序 = %v, want %v（score desc → duty on>stale → in_flight asc → distance asc → user_id asc）",
			view.userIDs(), wantOrder)
	}
}

func equalUint64s(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// ⑦ 权限
// ---------------------------------------------------------------------------

func TestVerifyT32Permissions(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	site := h.siteID(fixtures.DomA, "toll_station")
	order := h.pendingOrder()

	self := uint64(9501)
	other := uint64(9502)
	selfID := h.createTech(disp, map[string]any{
		"user_id": self, "name": "自己", "home_site_id": site, "on_duty": true,
	})
	otherID := h.createTech(disp, map[string]any{
		"user_id": other, "name": "别人", "home_site_id": site, "on_duty": true,
	})
	f := h.field(self)

	// (a) F 不能建档案
	resp := h.do(http.MethodPost, "/v1/mechops/technicians", map[string]any{
		"user_id": 9599, "name": "F 想给自己建档案", "home_site_id": site, "on_duty": true,
	}, f)
	if resp.Status != http.StatusForbidden {
		t.Errorf("F 调 POST /technicians = %d, want 403（否则 F 能给自己加技能、给自己开在岗）", resp.Status)
	}

	// (b) F 改别人的档案 → 403
	resp = h.do(http.MethodPatch, "/v1/mechops/technicians/"+strconv.FormatUint(otherID, 10),
		map[string]any{"on_duty": true}, f)
	if resp.Status != http.StatusForbidden {
		t.Errorf("F 改别人的档案 = %d, want 403", resp.Status)
	}

	// (c) F 改自己的档案但带 on_duty 之外的字段 → 403
	resp = h.do(http.MethodPatch, "/v1/mechops/technicians/"+strconv.FormatUint(selfID, 10),
		map[string]any{"skills": map[string]any{"resource_types": []string{"camera"}}}, f)
	if resp.Status != http.StatusForbidden {
		t.Errorf("F 改自己的 skills = %d, want 403（F 的写面只有 on_duty）", resp.Status)
	}
	resp = h.do(http.MethodPatch, "/v1/mechops/technicians/"+strconv.FormatUint(selfID, 10),
		map[string]any{"team_code": "TEAM-X"}, f)
	if resp.Status != http.StatusForbidden {
		t.Errorf("F 改自己的 team_code = %d, want 403", resp.Status)
	}

	// (d) F 只改自己的 on_duty → 200
	resp = h.do(http.MethodPatch, "/v1/mechops/technicians/"+strconv.FormatUint(selfID, 10),
		map[string]any{"on_duty": false}, f)
	if resp.Status != http.StatusOK {
		t.Errorf("F 改自己的 on_duty = %d, want 200 (body %s)", resp.Status, resp.Body)
	}

	// (e) F 派单给别人 → 403
	resp = h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": other}, f)
	if resp.Status != http.StatusForbidden {
		t.Errorf("F 派单给别人 = %d, want 403", resp.Status)
	}

	// (f) 零新增权限键：mechops 的键集合里不得出现 technician 相关新键。
	for _, key := range bizmechops.AllObjActs() {
		if strings.Contains(strings.ToLower(key), "technician") {
			t.Errorf("权限键集合里出现了 technician 相关的新键 %q（T-32 要求零新增权限键）", key)
		}
	}
	t.Logf("⑦ 权限键总数 = %d，无 technician 新键", len(bizmechops.AllObjActs()))
}

// ---------------------------------------------------------------------------
// ⑧ 三条边界
// ---------------------------------------------------------------------------

func TestVerifyT32CrossSectionBoundary(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	super := h.super()
	order := h.pendingOrder()
	inSection := h.siteID(fixtures.DomA, "toll_station")
	outSection := h.siteID(fixtures.DomB, "toll_station")

	local := uint64(9601)
	foreign := uint64(9602)
	h.createTech(disp, map[string]any{
		"user_id": local, "name": "本路段", "home_site_id": inSection, "on_duty": true,
	})
	// 跨中心档案只有超管能建（requireDomain 会拦住非本域的调用方）。
	h.createTech(super, map[string]any{
		"user_id": foreign, "name": "外路段", "home_site_id": outSection, "on_duty": true,
	})

	view := h.candidates(order.ID, disp)
	if _, ok := view.byUser(foreign); ok {
		t.Fatalf("跨中心的人出现在候选列表里（user_id=%d）：候选查询必须 INNER JOIN + section 谓词", foreign)
	}
	if _, ok := view.byUser(local); !ok {
		t.Fatalf("本路段的人不在候选列表里（user_id=%d）", local)
	}

	// 绕过列表直接构造请求 → 409（不是 403，也不是 200）。
	resp := h.do(http.MethodPost, "/v1/mechops/orders/"+strconv.FormatUint(order.ID, 10)+"/assign",
		map[string]any{"user_id": foreign}, disp)
	if resp.Status != http.StatusConflict {
		t.Fatalf("跨中心代派 status = %d, want 409（403 会让调用方去求权限，而问题在组织边界）body %s",
			resp.Status, resp.Body)
	}
	if code := resp.code(t); code != "mechops.dispatch_cross_section" {
		t.Errorf("跨中心代派 code = %q, want mechops.dispatch_cross_section", code)
	}
	if got := h.orderRow(order.ID).AssigneeID; got != nil {
		t.Errorf("被拒的跨中心代派改动了 assignee_id = %v", *got)
	}
	t.Logf("⑧ 跨中心：候选 %v，直接代派 → %d %s", view.userIDs(), resp.Status, resp.code(t))
}

func TestVerifyT32CostThinEndpointMatchesDetail(t *testing.T) {
	h := newVerifyHarness(t)
	disp := h.dispatcher()
	order := h.pendingOrder()
	orderPath := "/v1/mechops/orders/" + strconv.FormatUint(order.ID, 10)

	detailResp := h.do(http.MethodGet, orderPath, nil, disp)
	if detailResp.Status != http.StatusOK {
		t.Fatalf("GET /orders/{id} = %d, body %s", detailResp.Status, detailResp.Body)
	}
	var detail struct {
		Cost json.RawMessage `json:"cost"`
	}
	detailResp.decode(t, &detail)

	costResp := h.do(http.MethodGet, orderPath+"/cost", nil, disp)
	if costResp.Status != http.StatusOK {
		t.Fatalf("GET /orders/{id}/cost = %d, body %s", costResp.Status, costResp.Body)
	}
	if len(detail.Cost) == 0 {
		t.Fatalf("GET /orders/{id} 里没有 cost 段: %s", detailResp.Body)
	}
	got := strings.TrimSpace(string(costResp.Body))
	want := strings.TrimSpace(string(detail.Cost))
	if got != want {
		t.Fatalf("cost 薄端点与详情里的 cost 段不一致：\n thin = %s\n detail= %s", got, want)
	}
	t.Logf("⑧ cost 逐字节相同（%d 字节）：%s", len(want), want)
}

func TestVerifyT32EventClosedSetAndTableCount(t *testing.T) {
	h := newVerifyHarness(t)

	// 事件闭集仍 11 类：11 个模型常量必须都合法，第 12 个必须非法。
	known := []string{
		modelmechops.WOEventCreated, modelmechops.WOEventAssigned,
		modelmechops.WOEventAcknowledged, modelmechops.WOEventEscalated,
		modelmechops.WOEventNote, modelmechops.WOEventAction,
		modelmechops.WOEventResolved, modelmechops.WOEventClosed,
		modelmechops.WOEventReopened, modelmechops.WOEventCancelled,
		modelmechops.WOEventPartIssued,
	}
	if len(known) != 11 {
		t.Fatalf("已知事件常量 %d 个，期望 11 个", len(known))
	}
	for _, ev := range known {
		if !modelmechops.IsValidWOEventType(ev) {
			t.Errorf("IsValidWOEventType(%q) = false，闭集被改小了", ev)
		}
	}
	for _, bogus := range []string{"dispatched", "reassigned", "assign", ""} {
		if modelmechops.IsValidWOEventType(bogus) {
			t.Errorf("IsValidWOEventType(%q) = true：事件闭集被扩了（T-32 明确要求零扩集，改派仍是 assigned）", bogus)
		}
	}

	// 表数：**引用 store 的 mechopsTableCount**（经导出的 TableCount），不写字面量。
	//
	// 这条断言原本写死 30（"T-32 的 28 + T-34 的两张"），S2 把表数从 22 拉到 36
	// 之后它就一直红 —— 而且红得没有信息量：它表达的不是"表少了"，只是"这个
	// 数字没被收进常量"。T-36 收口时改了 11 处，这一处漏在 tests/ 下的黑盒用例里
	// （不在 internal/ 的 grep 范围内）。修法只能是引用同一个源头，不能把 30
	// 改成 36 —— 改数字只是把下一次加表的同一个坑往后推。
	var tableCount int64
	if err := h.DB.Raw(`SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name LIKE 'mechops\_%' ESCAPE '\'`).Scan(&tableCount).Error; err != nil {
		t.Fatalf("count mechops_ tables: %v", err)
	}
	wantTables := mechopsdata.TableCount()
	if int(tableCount) != wantTables {
		var names []string
		_ = h.DB.Raw(`SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'mechops\_%' ESCAPE '\' ORDER BY name`).
			Scan(&names).Error
		t.Errorf("mechops_ 表数 = %d, want %d（store.mechopsTableCount，即 allModels() 的长度）；现有：%v",
			tableCount, wantTables, names)
	}
	var hasTech int64
	if err := h.DB.Raw(`SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'mechops_technicians'`).Scan(&hasTech).Error; err != nil {
		t.Fatalf("check mechops_technicians: %v", err)
	}
	if hasTech != 1 {
		t.Errorf("mechops_technicians 表不存在（第 28 张表）")
	}
	t.Logf("⑧ 事件闭集 11 类、mechops_ 表数 %d", tableCount)
}
