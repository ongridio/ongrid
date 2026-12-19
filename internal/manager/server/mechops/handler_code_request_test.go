package mechops

// ---------------------------------------------------------------------------
// FR-109 编码申请 / 审批 / 字典 / 查询的**HTTP 边界**验证（T-65）
//
// 这一组测的是只有"真实中间件 + 真实路由守卫 + 真实 biz 用例"的链上才成立的
// 东西：
//
//	① 12 条路由各自的**守卫键**（方案 A）：读 resources:list、写 resources:write、
//	   审批/驳回/字典写 types:write、字典读 types:list、导出 resources:export
//	   —— 断言方式是"用不该有该键的角色打它，看 403 的 audit action 是不是那个键"；
//	② 业务错误码 → HTTP 状态码 → 响应体 code / data 的映射（9 个新码逐条）；
//	③ 写端点的审计留痕（含 approve 的赋码清单、export 的条数）；
//	④ R-109-4 的打印守卫（贴标打印 409 code_not_approved）。
//
// 为什么守卫键要用"打一下看 audit action"而不是读路由表：RouteKeys() 只给
// "用到了哪些键"的集合，不给"哪条路由用哪个键"。能证明某条路由挂的是哪个键的
// 只有它的拒绝审计行 —— 而那正是生产上排查越界时看的东西。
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

// --- 替身 -------------------------------------------------------------------

// crHTTPRepo 是 CodeRequestRepo 的内存实现（真的做对齐与赋码记账，不打桩）。
type crHTTPRepo struct {
	biz.CodeRequestRepo
	requests map[uint64]*mechops.CodeRequest
	nextID   uint64
	seq      map[string]int
	versions []*mechops.CodeDictVersion
	nextVer  uint64
	drafts   map[uint64]*mechops.Resource
	nextRes  uint64
	maxSeq   map[string]int
	seeded   []*mechops.Resource
}

func newCRHTTPRepo() *crHTTPRepo {
	return &crHTTPRepo{
		requests: map[uint64]*mechops.CodeRequest{}, nextID: 1,
		seq: map[string]int{}, nextVer: 1,
		drafts: map[uint64]*mechops.Resource{}, nextRes: 1,
		maxSeq: map[string]int{},
	}
}

func (f *crHTTPRepo) CreateCodeRequest(_ context.Context, r *mechops.CodeRequest) error {
	r.ID = f.nextID
	f.nextID++
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

func (f *crHTTPRepo) UpdateCodeRequest(_ context.Context, r *mechops.CodeRequest) error {
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

// UpdateCodeRequestIfStatus / CancelCodeRequestAtomic 是 CodeRequestStatusWriter
// （可选能力，QA-R3-03）。替身也实现它们：不实现的话 biz 会走降级路径，HTTP 层的
// 取消/提交用例就测不到真正的 CAS 语义。
func (f *crHTTPRepo) UpdateCodeRequestIfStatus(_ context.Context, r *mechops.CodeRequest, allowedFrom []string) error {
	cur, ok := f.requests[r.ID]
	if !ok {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, r.ID)
	}
	if !containsStr(allowedFrom, cur.Status) {
		return fmt.Errorf("%w: code request is %s（不在 %v 里）", errs.ErrConflict, cur.Status, allowedFrom)
	}
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

func (f *crHTTPRepo) CancelCodeRequestAtomic(_ context.Context, id uint64, allowedFrom []string) error {
	cur, ok := f.requests[id]
	if !ok {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !containsStr(allowedFrom, cur.Status) {
		return fmt.Errorf("%w: code request is %s（不在 %v 里）", errs.ErrConflict, cur.Status, allowedFrom)
	}
	cur.Status = biz.CodeRequestCancelled
	for did, d := range f.drafts {
		if d.CodeRequestID != nil && *d.CodeRequestID == id && d.CodeState == biz.CodeStatePending {
			delete(f.drafts, did)
		}
	}
	return nil
}

func (f *crHTTPRepo) GetCodeRequest(_ context.Context, id uint64) (*mechops.CodeRequest, error) {
	r, ok := f.requests[id]
	if !ok {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	cp := *r
	return &cp, nil
}

func (f *crHTTPRepo) ListCodeRequests(_ context.Context, q biz.CodeRequestQuery) ([]*mechops.CodeRequest, int64, error) {
	out := []*mechops.CodeRequest{}
	for _, r := range f.requests {
		if len(q.Domains) > 0 && !containsStr(q.Domains, r.Dom) {
			continue
		}
		if q.Status != "" && r.Status != q.Status {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	return out, int64(len(out)), nil
}

func (f *crHTTPRepo) NextCodeRequestSeq(_ context.Context, dayPrefix string) (int, error) {
	f.seq[dayPrefix]++
	return f.seq[dayPrefix], nil
}

func (f *crHTTPRepo) ListDictVersions(_ context.Context, dictType string) ([]*mechops.CodeDictVersion, error) {
	out := []*mechops.CodeDictVersion{}
	for _, v := range f.versions {
		if dictType != "" && v.DictType != dictType {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (f *crHTTPRepo) CreateDictVersion(_ context.Context, v *mechops.CodeDictVersion) error {
	for _, cur := range f.versions {
		if cur.DictType == v.DictType && cur.Version == v.Version {
			return fmt.Errorf("%w: duplicate code dict version", errs.ErrConflict)
		}
	}
	v.ID = f.nextVer
	f.nextVer++
	f.versions = append(f.versions, v)
	return nil
}

func (f *crHTTPRepo) MaxDictVersion(_ context.Context, dictType string) (string, error) {
	max := ""
	for _, v := range f.versions {
		if v.DictType == dictType && (max == "" || biz.NextDictVersion(max) == v.Version) {
			max = v.Version
		}
	}
	return max, nil
}

func (f *crHTTPRepo) SetResourceProvinceFields(context.Context, uint64, biz.ProvinceFields) error {
	return nil
}

func (f *crHTTPRepo) AssignCodesAndApprove(_ context.Context, req *mechops.CodeRequest, as []biz.CodeAssignment) error {
	for _, a := range as {
		r, ok := f.drafts[a.ResourceID]
		if !ok || r.CodeState != biz.CodeStatePending {
			return fmt.Errorf("%w: draft %d is not pending", errs.ErrConflict, a.ResourceID)
		}
		r.ResourceCode, r.CodeState = a.Code, biz.CodeStateApproved
		r.EquipNameCode, r.EquipPositionCode, r.EquipPosition = a.EquipNameCode, a.EquipPositionCode, a.EquipPosition
	}
	cp := *req
	f.requests[req.ID] = &cp
	return nil
}

func (f *crHTTPRepo) EnsureCodeDrafts(_ context.Context, req *mechops.CodeRequest) ([]uint64, []string, error) {
	var existing []*mechops.Resource
	for _, d := range f.drafts {
		if d.CodeRequestID != nil && *d.CodeRequestID == req.ID && d.CodeState == biz.CodeStatePending {
			existing = append(existing, d)
		}
	}
	for i := 1; i < len(existing); i++ {
		for j := i; j > 0 && existing[j-1].ID > existing[j].ID; j-- {
			existing[j-1], existing[j] = existing[j], existing[j-1]
		}
	}
	ids := []uint64{}
	codes := []string{}
	for _, d := range existing {
		ids = append(ids, d.ID)
		codes = append(codes, d.ResourceCode)
	}
	for i := len(existing); i < req.Qty; i++ {
		id := f.nextRes
		f.nextRes++
		reqID := req.ID
		f.drafts[id] = &mechops.Resource{
			ID: id, ResourceCode: biz.PendingCodeOf(req.RequestNo, i+1),
			Name: fmt.Sprintf("%s（待赋码草稿 %d）", req.EquName, i+1), ResourceType: req.EquCode,
			Dom: req.Dom, LifecycleState: mechops.LifecyclePlanning,
			CodeState: biz.CodeStatePending, CodeRequestID: &reqID,
			EquipNameCode: req.EquCode, EquipPositionCode: req.EquPositionCode,
		}
		ids = append(ids, id)
		codes = append(codes, f.drafts[id].ResourceCode)
	}
	return ids, codes, nil
}

func (f *crHTTPRepo) ListCodeDrafts(_ context.Context, reqID uint64) ([]*mechops.Resource, error) {
	out := []*mechops.Resource{}
	for _, d := range f.drafts {
		if d.CodeRequestID != nil && *d.CodeRequestID == reqID && d.CodeState == biz.CodeStatePending {
			out = append(out, d)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].ID > out[j].ID; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out, nil
}

func (f *crHTTPRepo) RemovePendingDrafts(_ context.Context, reqID uint64) (int, error) {
	n := 0
	for id, d := range f.drafts {
		if d.CodeRequestID != nil && *d.CodeRequestID == reqID && d.CodeState == biz.CodeStatePending {
			delete(f.drafts, id)
			n++
		}
	}
	return n, nil
}

func (f *crHTTPRepo) MaxResourceCodeSeq(_ context.Context, prefix string) (int, error) {
	return f.maxSeq[prefix], nil
}

func (f *crHTTPRepo) QueryResourcesByCode(_ context.Context, domains []string, keyword string, includeLegacy bool, limit int) ([]*mechops.Resource, error) {
	out := []*mechops.Resource{}
	low := strings.ToLower(strings.TrimSpace(keyword))
	if low == "" {
		return out, nil
	}
	for _, r := range f.seeded {
		if len(domains) > 0 && !containsStr(domains, r.Dom) {
			continue
		}
		hay := strings.ToLower(r.ResourceCode + " " + r.Name + " " + r.EquipPositionCode)
		if includeLegacy {
			hay += " " + strings.ToLower(r.LegacyCode)
		}
		if strings.Contains(hay, low) {
			out = append(out, r)
		}
	}
	return out, nil
}

// crHTTPResources 是资源端口的替身（打印守卫用例读它）。
type crHTTPResources struct {
	biz.ResourceRepo
	byID map[uint64]*mechops.Resource
}

func (f *crHTTPResources) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource %d", errs.ErrNotFound, id)
}

func (f *crHTTPResources) FieldVisibleResourceID(context.Context, uint64, string, []string) (bool, error) {
	return true, nil
}

type crHTTPStatus struct{ biz.StatusRepo }

func (f *crHTTPStatus) GetCurrent(context.Context, uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

// --- 装配 -------------------------------------------------------------------

type crHTTPServer struct {
	router chi.Router
	audit  *auditRowRecorder
	repo   *crHTTPRepo
	res    *crHTTPResources
}

// newCRHTTPServer 装配"真实中间件 + 真实路由守卫 + 真实 biz 用例"。
//
// role 传平台角色或 mechops 角色字符串（"admin" / "mechops_section" /
// "viewer" / "mechops_field"）：off 档的单值回落把两者都认，而 RouteKeys 的
// 键级判定走的是同一份 grants 矩阵。
func newCRHTTPServer(t *testing.T, role string) *crHTTPServer {
	t.Helper()
	repo := newCRHTTPRepo()
	res := &crHTTPResources{byID: map[uint64]*mechops.Resource{}}
	domain := biz.New(biz.Options{
		Config: biz.Config{Enabled: true}, CodeRequests: repo, Resources: res,
		Status: &crHTTPStatus{},
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &crHTTPServer{router: router, audit: recorder, repo: repo, res: res}
}

func (s *crHTTPServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// errBodyOf 解出错误体（沿用 errorBody；code 与 data 是两个要断言的字段）。
func errBodyOf(t *testing.T, rec *httptest.ResponseRecorder) (code string, data map[string]any) {
	t.Helper()
	var body struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Error   string         `json:"error"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (raw=%s)", err, rec.Body.String())
	}
	if body.Message == "" || body.Message != body.Error {
		t.Errorf("message 与 error 必须同值（既有契约）：%q vs %q", body.Message, body.Error)
	}
	return body.Code, body.Data
}

// seedRequest 直接塞一张申请单（避开"申请人 == 审批人"的四眼冲突：
// withLabelRole 把所有请求都记成同一个 userID）。
func (s *crHTTPServer) seedRequest(status string, applicantID uint64, qty int) *mechops.CodeRequest {
	now := time.Now()
	sub := now.Add(-time.Hour)
	req := &mechops.CodeRequest{
		RequestNo: fmt.Sprintf("CR-20261217-%04d", s.repo.nextID), ApplicantID: applicantID,
		Applicant: "路段管理员", SysOrg: "dom:1", Dom: "dom:1",
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-T01",
		Qty: qty, Purpose: "隧道通风扩容", Status: status, AssignedCodesJSON: "[]",
	}
	if status == biz.CodeRequestSubmitted {
		req.SubmittedAt = &sub
	}
	id := s.repo.nextID
	s.repo.nextID++
	req.ID = id
	s.repo.requests[id] = req
	return req
}

// --- ① 守卫键（方案 A：一条路由一个键，逐条打） ------------------------------

func TestCodeRequestGuardKeys(t *testing.T) {
	// viewer 持 resources:list / types:list，但**没有** resources:write /
	// types:write / resources:export —— 于是它恰好能分辨这五把钥匙。
	s := newCRHTTPServer(t, "viewer")
	seeded := s.seedRequest(biz.CodeRequestDraft, 999, 1)

	cases := []struct {
		method, path string
		body         string
		wantStatus   int
		wantAction   string
	}{
		// 读：viewer 有 resources:list → 200（不是 403）。
		{"GET", "/v1/mechops/code-requests", "", http.StatusOK, ""},
		{"GET", fmt.Sprintf("/v1/mechops/code-requests/%d", seeded.ID), "", http.StatusOK, ""},
		{"GET", "/v1/mechops/code-dict/versions", "", http.StatusOK, ""},
		{"GET", "/v1/mechops/code-query?keyword=x", "", http.StatusOK, ""},
		// 写：viewer 没有 resources:write → 403，audit action = 那个键。
		{"POST", "/v1/mechops/code-requests", `{"dom":"dom:1","system_code":"XT5","equ_code":"SB010","equ_position_code":"ST-T01"}`, http.StatusForbidden, "mechops:resources:write"},
		{"PATCH", fmt.Sprintf("/v1/mechops/code-requests/%d", seeded.ID), `{"purpose":"x"}`, http.StatusForbidden, "mechops:resources:write"},
		{"POST", fmt.Sprintf("/v1/mechops/code-requests/%d/submit", seeded.ID), "", http.StatusForbidden, "mechops:resources:write"},
		{"POST", fmt.Sprintf("/v1/mechops/code-requests/%d/cancel", seeded.ID), "", http.StatusForbidden, "mechops:resources:write"},
		// 审批/驳回/字典写：viewer 没有 types:write → 403。
		{"POST", fmt.Sprintf("/v1/mechops/code-requests/%d/approve", seeded.ID), "", http.StatusForbidden, "mechops:types:write"},
		{"POST", fmt.Sprintf("/v1/mechops/code-requests/%d/reject", seeded.ID), `{"reason":"x"}`, http.StatusForbidden, "mechops:types:write"},
		{"POST", "/v1/mechops/code-dict/versions", `{"dict_type":"equ_name","added_codes":[{"code":"SB900","name":"x"}]}`, http.StatusForbidden, "mechops:types:write"},
		// 导出：viewer 没有 resources:export → 403（P0-3.1 同族：V 不能把数据带走）。
		{"GET", "/v1/mechops/code-query/export?keyword=x", "", http.StatusForbidden, "mechops:resources:export"},
	}
	for _, tc := range cases {
		s.audit.rows = nil
		rec := s.do(t, tc.method, tc.path, tc.body)
		if rec.Code != tc.wantStatus {
			t.Errorf("%s %s = %d, want %d（body=%s）", tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
			continue
		}
		if tc.wantAction == "" {
			continue
		}
		if len(s.audit.rows) != 1 {
			t.Errorf("%s %s 的 denied 审计行 = %d, want 恰好 1", tc.method, tc.path, len(s.audit.rows))
			continue
		}
		if s.audit.rows[0].Action != tc.wantAction {
			t.Errorf("%s %s 的守卫键 = %q, want %q", tc.method, tc.path, s.audit.rows[0].Action, tc.wantAction)
		}
		if code, _ := errBodyOf(t, rec); code != "mechops.forbidden" {
			t.Errorf("%s %s 键级 403 的 code = %q, want mechops.forbidden", tc.method, tc.path, code)
		}
	}
}

// TestCodeRequestSectionCannotApprove 断言 S 拿不到审批：types:write 只有 A 持。
func TestCodeRequestSectionCannotApprove(t *testing.T) {
	s := newCRHTTPServer(t, "mechops_section")
	seeded := s.seedRequest(biz.CodeRequestSubmitted, 999, 1)
	rec := s.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/approve", seeded.ID), "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("S 审批 = %d, want 403", rec.Code)
	}
	// S 能建单（resources:write）。
	rec = s.do(t, "POST", "/v1/mechops/code-requests",
		`{"system_code":"XT5","equ_code":"SB010","equ_position_code":"ST-T01","qty":1,"purpose":"扩容"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("S 建单 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
}

// --- ② 业务码 → HTTP 状态码 / code / data -----------------------------------

func TestCodeRequestHTTPErrorCodes(t *testing.T) {
	// 一部分用例要 A（能审批），另一部分要 S（能建单但不能审批）。
	admin := newCRHTTPServer(t, "admin")
	section := newCRHTTPServer(t, "mechops_section")

	// ① 四眼：admin 既是申请人又是审批人 → 403 code_self_approval。
	self := admin.seedRequest(biz.CodeRequestSubmitted, 4242, 1)
	rec := admin.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/approve", self.ID), "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("自审 = %d, want 403", rec.Code)
	}
	if code, _ := errBodyOf(t, rec); code != "mechops.code_self_approval" {
		t.Errorf("自审 code = %q, want mechops.code_self_approval", code)
	}

	// ② 状态非法：对 draft 调 approve → 409 + data{from,to,allowed}。
	draft := admin.seedRequest(biz.CodeRequestDraft, 999, 1)
	rec = admin.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft.ID), "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("draft 审批 = %d, want 409", rec.Code)
	}
	code, data := errBodyOf(t, rec)
	if code != "mechops.code_request_state_invalid" {
		t.Errorf("code = %q, want mechops.code_request_state_invalid", code)
	}
	if data["from"] != biz.CodeRequestDraft || data["to"] != biz.CodeRequestApproved {
		t.Errorf("data = %v, want from=draft / to=approved", data)
	}
	if allowed, ok := data["allowed"].([]any); !ok || len(allowed) != 2 {
		t.Errorf("data.allowed = %v, want draft 的两个出边", data["allowed"])
	}

	// ③ 驳回空原因 → 400 mechops.invalid_argument。
	sub := admin.seedRequest(biz.CodeRequestSubmitted, 999, 1)
	rec = admin.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/reject", sub.ID), `{"reason":"   "}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空原因驳回 = %d, want 400", rec.Code)
	}

	// ④ 字典缺码 → 400 code_dict_missing + data.missing。
	q := 1
	_ = q
	createRec := section.do(t, "POST", "/v1/mechops/code-requests",
		`{"system_code":"XT5","equ_code":"SB010","equ_position_code":"ST-XX9","qty":1,"purpose":"缺码"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("建单 = %d, want 201（body=%s）", createRec.Code, createRec.Body.String())
	}
	var created biz.CodeRequestView
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	rec = section.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/submit", created.ID), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺码提交 = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	code, data = errBodyOf(t, rec)
	if code != "mechops.code_dict_missing" {
		t.Errorf("code = %q, want mechops.code_dict_missing", code)
	}
	missing, ok := data["missing"].([]any)
	if !ok || len(missing) != 1 {
		t.Fatalf("data.missing = %v, want 1 项", data["missing"])
	}
	first, _ := missing[0].(map[string]any)
	if first["field"] != "equ_position_code" || first["value"] != "ST-XX9" {
		t.Errorf("missing[0] = %v", first)
	}
	if cands, ok := first["candidates"].([]any); !ok || len(cands) == 0 {
		t.Errorf("missing[0].candidates = %v，必须带候选（否则用户只能猜）", first["candidates"])
	}

	// ⑤ 字典重复 → 409 code_dict_duplicate；乐观锁 → 409 code_dict_version_conflict。
	rec = admin.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_name","added_codes":[{"code":"SB010","name":"重复"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("字典重复 = %d, want 409", rec.Code)
	}
	if code, _ = errBodyOf(t, rec); code != "mechops.code_dict_duplicate" {
		t.Errorf("code = %q, want mechops.code_dict_duplicate", code)
	}
	rec = admin.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_name","expected_version":"v9","added_codes":[{"code":"SB900","name":"新增"}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("字典乐观锁 = %d, want 409", rec.Code)
	}
	code, data = errBodyOf(t, rec)
	if code != "mechops.code_dict_version_conflict" {
		t.Errorf("code = %q, want mechops.code_dict_version_conflict", code)
	}
	if data["expected"] != "v9" || data["current"] != "v0" {
		t.Errorf("data = %v, want expected=v9 / current=v0（还没有任何版本）", data)
	}

	// ⑥ 跨中心写 → 403 code_dom_forbidden（S 只有 dom:1，单在 dom:9）。
	// 注意要在**同一个服务**上造这张单（两台夹具各有一个替身仓库）。
	other := section.seedRequestForDom("dom:9", biz.CodeRequestDraft)
	rec = section.do(t, "PATCH", fmt.Sprintf("/v1/mechops/code-requests/%d", other.ID), `{"purpose":"越界"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨中心改 = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
	if code, _ = errBodyOf(t, rec); code != "mechops.code_dom_forbidden" {
		t.Errorf("code = %q, want mechops.code_dom_forbidden", code)
	}
}

// seedRequestForDom 让"单在别的中心"这件事可构造（默认夹具都在 dom:1）。
func (s *crHTTPServer) seedRequestForDom(dom, status string) *mechops.CodeRequest {
	req := s.seedRequest(status, 999, 1)
	req.Dom = dom
	return req
}

// --- ③ 正路径 + 审计留痕 -----------------------------------------------------

func TestCodeRequestApproveWritesAuditWithCodes(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	req := s.seedRequest(biz.CodeRequestSubmitted, 999, 2)
	s.repo.maxSeq["XT5-SB010-ST-T01-"] = 5

	rec := s.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/approve", req.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("审批 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var out biz.CodeRequestView
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode approve: %v", err)
	}
	if out.Status != biz.CodeRequestApproved {
		t.Errorf("status = %q, want approved", out.Status)
	}
	if len(out.AssignedCodes) != 2 || out.AssignedCodes[0] != "XT5-SB010-ST-T01-0006" {
		t.Errorf("assigned_codes = %v, want 从 0006 起两个", out.AssignedCodes)
	}
	if len(out.AssignedResourceIDs) != 2 {
		t.Errorf("assigned_resource_ids = %v, want 2 个", out.AssignedResourceIDs)
	}
	// 审计：action + payload 里的码清单（那是标签上印的东西，事后唯一能追的是它）。
	if len(s.audit.rows) != 1 {
		t.Fatalf("审计行 = %d, want 1", len(s.audit.rows))
	}
	row := s.audit.rows[0]
	if row.Action != "mechops_code_request_approve" {
		t.Errorf("audit action = %q", row.Action)
	}
	if row.Status != "success" {
		t.Errorf("audit status = %q, want success", row.Status)
	}
	if !strings.Contains(row.PayloadJSON, "XT5-SB010-ST-T01-0006") {
		t.Errorf("审计 payload 没带赋码清单：%s", row.PayloadJSON)
	}
	if !strings.Contains(row.PayloadJSON, req.RequestNo) {
		t.Errorf("审计 payload 没带单号：%s", row.PayloadJSON)
	}
}

func TestCodeRequestCreateAndSubmitAudit(t *testing.T) {
	s := newCRHTTPServer(t, "mechops_section")
	rec := s.do(t, "POST", "/v1/mechops/code-requests",
		`{"system_code":"XT5","equ_code":"SB010","equ_position_code":"ST-T01","qty":2,"purpose":"扩容"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("建单 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != "mechops_code_request_create" {
		t.Fatalf("建单审计 = %+v", s.audit.rows)
	}
	var created biz.CodeRequestView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rec = s.do(t, "POST", fmt.Sprintf("/v1/mechops/code-requests/%d/submit", created.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("提交 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var submitted biz.CodeRequestView
	if err := json.Unmarshal(rec.Body.Bytes(), &submitted); err != nil {
		t.Fatalf("decode submit: %v", err)
	}
	if submitted.Status != biz.CodeRequestSubmitted || submitted.PendingDrafts != 2 {
		t.Errorf("提交后 = (%q, pending=%d), want (submitted, 2)", submitted.Status, submitted.PendingDrafts)
	}
	if len(s.audit.rows) != 2 || s.audit.rows[1].Action != "mechops_code_request_submit" {
		t.Fatalf("提交审计 = %+v", s.audit.rows)
	}
}

func TestCodeQueryAndExportAudit(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	s.repo.seeded = []*mechops.Resource{
		{ID: 501, ResourceCode: "XT5-SB010-ST-T01-0001", Name: "蜀山 1 号风机",
			ResourceType: "fan", Dom: "dom:1", EquipPositionCode: "ST-T01",
			LifecycleState: mechops.LifecycleInService, Status: mechops.StatusOnline,
			CodeState: biz.CodeStateApproved},
	}
	// 查询：纯读，**不写审计**（只读路径不留痕是既有裁定）。
	rec := s.do(t, "GET", "/v1/mechops/code-query?keyword=%E8%9C%80%E5%B1%B1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("查询 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Errorf("只读查询写了 %d 条审计（该为 0）", len(s.audit.rows))
	}
	var page struct {
		Items []biz.CodeQueryRow `json:"items"`
		Total int64              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode query: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ResourceID != 501 {
		t.Fatalf("查询结果 = %+v", page)
	}
	if !page.Items[0].FormatOK || !page.Items[0].Exists {
		t.Errorf("行 = %+v，应为格式对且存在", page.Items[0])
	}
	// 导出：CSV + 留痕（FR-109 验收原文「导出留痕」）。
	rec = s.do(t, "GET", "/v1/mechops/code-query/export?keyword=%E8%9C%80%E5%B1%B1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("导出 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "mechops-code-query.csv") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if body := rec.Body.String(); !strings.Contains(body, "XT5-SB010-ST-T01-0001") {
		t.Errorf("CSV 里没有命中的设备：%s", body)
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != "mechops_code_export" {
		t.Fatalf("导出审计 = %+v", s.audit.rows)
	}
	if !strings.Contains(s.audit.rows[0].PayloadJSON, `"rows":1`) {
		t.Errorf("导出审计没记条数：%s", s.audit.rows[0].PayloadJSON)
	}
}

func TestCodeDictVersionHTTP201(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	rec := s.do(t, "POST", "/v1/mechops/code-dict/versions",
		`{"dict_type":"equ_name","added_codes":[{"code":"SB900","name":"新设备"}],"remark":"首发"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("加字典版本 = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != "mechops_code_dict_add_version" {
		t.Fatalf("字典审计 = %+v", s.audit.rows)
	}
	// 列表：{items,total} 信封（沿用 mechops 的既有形状）。
	rec = s.do(t, "GET", "/v1/mechops/code-dict/versions?dict_type=equ_name", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("字典列表 = %d, want 200", rec.Code)
	}
	var page struct {
		Items []mechops.CodeDictVersion `json:"items"`
		Total int64                     `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode versions: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Version != "v1" {
		t.Fatalf("字典列表 = %+v", page)
	}
}

// --- ④ R-109-4：未审批草稿不得贴标打印 --------------------------------------

func TestPrintQRRejectsPendingDraft(t *testing.T) {
	s := newCRHTTPServer(t, "admin")
	reqID := uint64(999)
	s.res.byID[601] = &mechops.Resource{
		ID: 601, ResourceCode: "PENDING-CR-20261217-0001-01", Name: "草稿",
		ResourceType: "SB010", Dom: "dom:1", LifecycleState: mechops.LifecyclePlanning,
		CodeState: biz.CodeStatePending, CodeRequestID: &reqID,
	}
	rec := s.do(t, "POST", "/v1/mechops/resources/601/qrcode-print", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("pending 打印 = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, data := errBodyOf(t, rec)
	if code != "mechops.code_not_approved" {
		t.Errorf("code = %q, want mechops.code_not_approved", code)
	}
	if data["resource_id"] == nil || data["request_id"] == nil {
		t.Errorf("data = %v，要带 resource_id 与 request_id", data)
	}
	if msg, _ := data["message"].(string); msg != biz.CodeNotApprovedMessage {
		t.Errorf("data.message = %q, want 固定文案", msg)
	}
	if body := rec.Body.String(); strings.Contains(body, "PENDING-") {
		t.Errorf("拒绝响应里泄露了占位码载荷：%s", body)
	}
	// 已赋码的设备照常打印（存量流程零变化）。
	s.res.byID[602] = &mechops.Resource{
		ID: 602, ResourceCode: "XT5-SB010-ST-T01-0001", Name: "风机",
		ResourceType: "SB010", Dom: "dom:1", LifecycleState: mechops.LifecycleInService,
		CodeState: biz.CodeStateApproved,
	}
	rec = s.do(t, "POST", "/v1/mechops/resources/602/qrcode-print", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("已赋码打印 = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}
