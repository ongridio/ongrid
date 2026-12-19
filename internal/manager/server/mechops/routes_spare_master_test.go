package mechops

// ---------------------------------------------------------------------------
// T-36 / FR-503 路由层验收：权限键、状态码、409 的 details、404 的归属语义
//
// 用真实的 chi 路由 + 真实的 auditmw 复刻 cmd/ongrid/http.go 的装配方式，断言
// 六件在生产上会真出错的事：
//
//	① 读端点要 `resources:list`、写端点要 `mechops:stock:write`（O / V / F 拿不到）
//	② 新建回 201，编码重复回 409 `mechops.part_code_conflict` 且 body 里带
//	   settings 级的 details（existing + actions）—— 这是 errors.As 链路的端到端证据
//	③ 写 stock → 400，且文案指向重算端点（R-37-9 在 HTTP 层可见）
//	④ 停产 confirm=false → 200 + applied=false + 一条 POST 动作；不写库
//	⑤ binding 不属于该备件 → 404（不是 403、不是 200）
//	⑥ 替代推荐：无替代 → groups 三项都是 []（**不是 null**），message 非空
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
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// fakes（server 包不能 import biz 的 test 文件，所以这里自带一份最小的）
// ---------------------------------------------------------------------------

// routeSpareMasterRepo 实现 SpareMasterRepo 里本文件用到的那部分。
type routeSpareMasterRepo struct {
	biz.SpareMasterRepo

	parts  map[uint64]*mechops.SparePart
	byCode map[string]*mechops.SparePart
	locs   map[uint64]*mechops.StockLocation

	bindings    []*mechops.SpareFaultBinding
	substitutes []*mechops.SpareSubstitute
	qty         map[uint64]int // partID → 该库位数量（只用一个库位，够本文件断言）

	stock       map[uint64]int
	discontinue int
	creates     int
	nextID      uint64
}

func newRouteSpareMasterRepo() *routeSpareMasterRepo {
	return &routeSpareMasterRepo{
		parts:  map[uint64]*mechops.SparePart{},
		byCode: map[string]*mechops.SparePart{},
		locs: map[uint64]*mechops.StockLocation{
			3: {ID: 3, LocationCode: "LOC-S01-C", SectionCode: "S01", Enabled: true},
		},
		qty:    map[uint64]int{},
		stock:  map[uint64]int{},
		nextID: 100,
	}
}

func (f *routeSpareMasterRepo) seed(p *mechops.SparePart) *mechops.SparePart {
	f.nextID++
	p.ID = f.nextID
	f.parts[p.ID] = p
	f.byCode[p.PartCode] = p
	return p
}

func (f *routeSpareMasterRepo) GetPart(_ context.Context, id uint64) (*mechops.SparePart, error) {
	if p, ok := f.parts[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: spare part", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) GetLocation(_ context.Context, id uint64) (*mechops.StockLocation, error) {
	if l, ok := f.locs[id]; ok {
		return l, nil
	}
	return nil, fmt.Errorf("%w: stock location", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) GetPartByCode(_ context.Context, code string) (*mechops.SparePart, error) {
	if p, ok := f.byCode[code]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: spare part", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) CreatePart(_ context.Context, p *mechops.SparePart) error {
	f.creates++
	if _, ok := f.byCode[p.PartCode]; ok {
		return fmt.Errorf("%w: duplicate part_code %s", errs.ErrConflict, p.PartCode)
	}
	f.seed(p)
	return nil
}

func (f *routeSpareMasterRepo) UpdatePart(_ context.Context, p *mechops.SparePart) error {
	if _, ok := f.parts[p.ID]; !ok {
		return fmt.Errorf("%w: spare part", errs.ErrNotFound)
	}
	f.parts[p.ID] = p
	f.byCode[p.PartCode] = p
	return nil
}

func (f *routeSpareMasterRepo) DiscontinuePart(_ context.Context, id uint64, at time.Time) (bool, error) {
	p, ok := f.parts[id]
	if !ok {
		return false, fmt.Errorf("%w: spare part", errs.ErrNotFound)
	}
	if p.DiscontinuedAt != nil {
		return false, nil
	}
	f.discontinue++
	t := at
	p.DiscontinuedAt = &t
	return true, nil
}

func (f *routeSpareMasterRepo) StockTotal(_ context.Context, ids []uint64) (map[uint64]int, error) {
	out := map[uint64]int{}
	for _, id := range ids {
		if v, ok := f.stock[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f *routeSpareMasterRepo) LowStockLocations(_ context.Context, _ []uint64) (map[uint64]int, error) {
	return map[uint64]int{}, nil
}

func (f *routeSpareMasterRepo) CountBindings(_ context.Context, partID uint64) (int, error) {
	n := 0
	for _, b := range f.bindings {
		if b.SparePartID == partID {
			n++
		}
	}
	return n, nil
}

func (f *routeSpareMasterRepo) OpenOrderRefs(_ context.Context, _ uint64, _ int) (int, bool, error) {
	return 0, false, nil
}

func (f *routeSpareMasterRepo) RecountPartStock(_ context.Context, id uint64) (int, int, error) {
	p, ok := f.parts[id]
	if !ok {
		return 0, 0, fmt.Errorf("%w: spare part", errs.ErrNotFound)
	}
	return p.Stock, f.stock[id], nil
}

func (f *routeSpareMasterRepo) CreateBinding(_ context.Context, b *mechops.SpareFaultBinding) error {
	for _, cur := range f.bindings {
		if cur.SparePartID == b.SparePartID && cur.ResourceType == b.ResourceType &&
			cur.Subtype == b.Subtype && cur.FaultCode == b.FaultCode {
			return fmt.Errorf("%w: duplicate binding", errs.ErrConflict)
		}
	}
	f.nextID++
	b.ID = f.nextID
	f.bindings = append(f.bindings, b)
	return nil
}

func (f *routeSpareMasterRepo) DeleteBinding(_ context.Context, partID, bindingID uint64) error {
	for i, cur := range f.bindings {
		if cur.ID == bindingID && cur.SparePartID == partID {
			f.bindings = append(f.bindings[:i], f.bindings[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("%w: fault binding", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) ListBindings(_ context.Context, partID uint64) ([]biz.BindingRow, error) {
	out := make([]biz.BindingRow, 0, 2)
	for _, b := range f.bindings {
		if b.SparePartID == partID {
			out = append(out, biz.BindingRow{ID: b.ID, SparePartID: b.SparePartID, FaultCode: b.FaultCode, QtyPerRepair: b.QtyPerRepair, PartEnabled: true})
		}
	}
	return out, nil
}

func (f *routeSpareMasterRepo) ListBindingsByFault(_ context.Context, q biz.FaultQuery) ([]biz.BindingRow, error) {
	out := make([]biz.BindingRow, 0, 2)
	for _, b := range f.bindings {
		if b.ResourceType == q.ResourceType && b.Subtype == q.Subtype && b.FaultCode == q.FaultCode {
			out = append(out, biz.BindingRow{
				ID: b.ID, SparePartID: b.SparePartID, FaultCode: b.FaultCode,
				QtyPerRepair: b.QtyPerRepair, PartEnabled: true,
			})
		}
	}
	return out, nil
}

func (f *routeSpareMasterRepo) CreateSubstitute(_ context.Context, s *mechops.SpareSubstitute) error {
	for _, cur := range f.substitutes {
		if cur.PartID == s.PartID && cur.AltPartID == s.AltPartID {
			return fmt.Errorf("%w: duplicate substitute", errs.ErrConflict)
		}
	}
	f.nextID++
	s.ID = f.nextID
	f.substitutes = append(f.substitutes, s)
	return nil
}

func (f *routeSpareMasterRepo) GetSubstitute(_ context.Context, partID, subID uint64) (*mechops.SpareSubstitute, error) {
	for _, cur := range f.substitutes {
		if cur.ID == subID && cur.PartID == partID {
			return cur, nil
		}
	}
	return nil, fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) UpdateSubstitute(_ context.Context, s *mechops.SpareSubstitute) error {
	for _, cur := range f.substitutes {
		if cur.ID == s.ID {
			cur.Compatibility, cur.Remark = s.Compatibility, s.Remark
			return nil
		}
	}
	return fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) DeleteSubstitute(_ context.Context, partID, subID uint64) error {
	for i, cur := range f.substitutes {
		if cur.ID == subID && cur.PartID == partID {
			f.substitutes = append(f.substitutes[:i], f.substitutes[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("%w: spare substitute", errs.ErrNotFound)
}

func (f *routeSpareMasterRepo) ListSubstitutes(_ context.Context, partID uint64, direction string) ([]biz.SubstituteRow, error) {
	out := make([]biz.SubstituteRow, 0, 2)
	for _, s := range f.substitutes {
		if (direction == biz.DirectionIn && s.AltPartID != partID) ||
			(direction != biz.DirectionIn && s.PartID != partID) {
			continue
		}
		out = append(out, biz.SubstituteRow{
			ID: s.ID, PartID: s.PartID, AltPartID: s.AltPartID,
			Compatibility: s.Compatibility, Remark: s.Remark,
		})
	}
	return out, nil
}

func (f *routeSpareMasterRepo) PartQtyAt(_ context.Context, _ uint64, ids []uint64) (map[uint64]int, error) {
	out := map[uint64]int{}
	for _, id := range ids {
		if v, ok := f.qty[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

// routeTypeRepo / routeRuleRepo 是两处目录的最小实现（绑定校验要用）。
type routeTypeRepo struct {
	biz.ResourceTypeRepo
}

func (routeTypeRepo) GetType(_ context.Context, name string) (*mechops.ResourceType, error) {
	if name == "camera" {
		return &mechops.ResourceType{Name: "camera", SubtypeDefsJSON: `["bullet","dome"]`}, nil
	}
	return nil, fmt.Errorf("%w: resource type", errs.ErrNotFound)
}

type routeRuleRepo struct {
	biz.AlertRepo
}

func (routeRuleRepo) ListRuleTemplates(_ context.Context, p biz.Page, _, _ string) ([]*mechops.RuleTemplate, int64, error) {
	p.Normalize()
	all := []*mechops.RuleTemplate{{TemplateCode: "camera_offline"}, {TemplateCode: "tunnel_fire_alarm"}}
	if p.Offset() >= len(all) {
		return []*mechops.RuleTemplate{}, int64(len(all)), nil
	}
	return all[p.Offset():], int64(len(all)), nil
}

// ---------------------------------------------------------------------------
// router
// ---------------------------------------------------------------------------

type spareMasterServer struct {
	router chi.Router
	master *routeSpareMasterRepo
	audit  *auditRowRecorder
}

// withSpareMasterRole 把调用者身份塞进 tenant 槽（与 auth.Middleware 同形）。
// 用 mechops_admin / mechops_section / mechops_operator / mechops_viewer /
// mechops_field 这五个 roleFallback 里的名字：未知角色会被 fail-closed 全拒，
// 那样测不出"这个键没给那个角色"。
func withSpareMasterRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "keeper@example.test", Role: role,
			})
			next.ServeHTTP(w, r)
		})
	}
}

func newSpareMasterServer(t *testing.T, role string) *spareMasterServer {
	t.Helper()
	master := newRouteSpareMasterRepo()
	domain := biz.New(biz.Options{
		SpareMaster: master,
		Types:       routeTypeRepo{},
		Alerts:      routeRuleRepo{},
	})
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withSpareMasterRole(role))
	New(svc.New(domain, nil)).Register(router)
	return &spareMasterServer{router: router, master: master, audit: recorder}
}

func (s *spareMasterServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// decodeErr 把错误响应解成统一的信封（details 保留原始 JSON）。
func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) (code string, details json.RawMessage) {
	t.Helper()
	var body struct {
		Error   string          `json:"error"`
		Code    string          `json:"code"`
		Details json.RawMessage `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v（body=%s）", err, rec.Body.String())
	}
	return body.Code, body.Details
}

// ---------------------------------------------------------------------------
// ① 权限：读 resources:list、写 stock:write
// ---------------------------------------------------------------------------

func TestSpareMasterRequiresStockWrite(t *testing.T) {
	for _, role := range []string{"mechops_operator", "mechops_viewer", "mechops_field"} {
		t.Run(role, func(t *testing.T) {
			s := newSpareMasterServer(t, role)
			rec := s.do(t, http.MethodPost, "/v1/mechops/spare-parts",
				`{"part_code":"SP-1","name":"电源","unit":"个"}`)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
			}
			if s.master.creates != 0 {
				t.Fatalf("被拒绝的请求仍调用了存储写入 %d 次", s.master.creates)
			}
			// 同一角色**能读**（resources:list 五角色都有）：读权限不该被写权限
			// 的拒绝连坐 —— 否则现场连"有没有这件备件"都查不到。
			if got := s.do(t, http.MethodGet, "/v1/mechops/spare-parts/101", ""); got.Code == http.StatusForbidden {
				t.Fatalf("读端点不该对 %s 返回 403（它持有 resources:list）", role)
			}
		})
	}
	// S（中心库管）有写键。
	s := newSpareMasterServer(t, "mechops_section")
	rec := s.do(t, http.MethodPost, "/v1/mechops/spare-parts",
		`{"part_code":"SP-1","name":"电源","unit":"个"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("S 建备件 status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	// 审计一条（动作 = mechops_spare_part_create）。
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsSparePartCreate {
		t.Fatalf("审计行 = %+v, want 1 条 %s", s.audit.rows, auditmodel.ActionMechopsSparePartCreate)
	}
}

// ---------------------------------------------------------------------------
// ② 编码冲突 409 带 details（端到端 errors.As → ErrorDetail 链路）
// ---------------------------------------------------------------------------

func TestSparePartCodeConflictHTTP(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	s.master.seed(&mechops.SparePart{PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: true})
	rec := s.do(t, http.MethodPost, "/v1/mechops/spare-parts",
		`{"part_code":"SP-0007","name":"另一个名字","unit":"个"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.part_code_conflict" {
		t.Fatalf("code = %q, want mechops.part_code_conflict（mapError 分支必须排在 errs.ErrConflict 之前）", code)
	}
	var got struct {
		Existing struct {
			ID       uint64 `json:"id"`
			PartCode string `json:"part_code"`
			Name     string `json:"name"`
			Enabled  bool   `json:"enabled"`
		} `json:"existing"`
		Actions []struct {
			Action string `json:"action"`
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &got); err != nil {
		t.Fatalf("details 解不出来：%v（details=%s）", err, string(details))
	}
	if got.Existing.Name != "摄像机电源" || got.Existing.PartCode != "SP-0007" {
		t.Fatalf("details.existing = %+v, want 名称与编码（R-36-1「不能只说重复」）", got.Existing)
	}
	if len(got.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2", len(got.Actions))
	}
	if got.Actions[1].Method != http.MethodPatch || !strings.Contains(got.Actions[1].Path, "/spare-parts/") {
		t.Fatalf("第二个动作必须是 PATCH 既有那一条：%+v", got.Actions[1])
	}
}

// ---------------------------------------------------------------------------
// ③ 写 stock → 400，文案指向重算端点
// ---------------------------------------------------------------------------

func TestSparePartPatchRejectsStock(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	part := s.master.seed(&mechops.SparePart{PartCode: "SP-1", Name: "电源", Unit: "个", Enabled: true})
	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/spare-parts/%d", part.ID), `{"stock":42}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	code, _ := decodeErr(t, rec)
	if code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", code)
	}
	if !strings.Contains(rec.Body.String(), "stock-recount") {
		t.Fatalf("400 文案必须给出下一步（按明细重算的端点）：%s", rec.Body.String())
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("被拒绝的 PATCH 不该留审计行，got %d", len(s.audit.rows))
	}
}

// ---------------------------------------------------------------------------
// ④ 停产：预览不写、确认才写
// ---------------------------------------------------------------------------

func TestSparePartDiscontinuePreviewHTTP(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_section")
	part := s.master.seed(&mechops.SparePart{PartCode: "SP-300", Name: "老型号电源", Unit: "个", Enabled: true})
	s.master.stock[part.ID] = 12

	rec := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/spare-parts/%d/discontinue", part.ID), `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var preview biz.DiscontinueImpact
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if preview.Applied || s.master.discontinue != 0 {
		t.Fatalf("预览必须不写：applied=%v 调用次数=%d", preview.Applied, s.master.discontinue)
	}
	if preview.StockTotal != 12 {
		t.Fatalf("影响面在库数 = %d, want 12", preview.StockTotal)
	}
	if len(preview.Actions) != 1 || preview.Actions[0].Method != http.MethodPost {
		t.Fatalf("预览必须给出一条 POST 动作：%+v", preview.Actions)
	}
	if len(s.audit.rows) != 0 {
		t.Fatalf("预览不该留审计行，got %d", len(s.audit.rows))
	}

	rec = s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/spare-parts/%d/discontinue", part.ID), `{"confirm":true,"due_note":"厂家停产"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if s.master.discontinue != 1 {
		t.Fatalf("确认后应写一次，got %d", s.master.discontinue)
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsSparePartUpdate {
		t.Fatalf("确认停产必须留一条 %s 审计：%+v", auditmodel.ActionMechopsSparePartUpdate, s.audit.rows)
	}
	if !strings.Contains(string(s.audit.rows[0].PayloadJSON), "厂家停产") {
		t.Fatalf("due_note 必须落进审计 payload：%s", string(s.audit.rows[0].PayloadJSON))
	}
}

// ---------------------------------------------------------------------------
// ⑤ 归属：binding 不属于该备件 → 404
// ---------------------------------------------------------------------------

func TestSpareBindingBelongsToPart(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	owner := s.master.seed(&mechops.SparePart{PartCode: "SP-1", Name: "电源", Unit: "个", Enabled: true})
	other := s.master.seed(&mechops.SparePart{PartCode: "SP-2", Name: "风扇", Unit: "个", Enabled: true})
	s.master.bindings = append(s.master.bindings, &mechops.SpareFaultBinding{
		ID: 900, SparePartID: owner.ID, ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: 1,
	})
	// 用别人的备件 id 删 → 404（不是 403：这条路径下确实没有可删的东西）。
	rec := s.do(t, http.MethodDelete,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings/900", other.ID), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	// 正主删 → 200 + ok。
	rec = s.do(t, http.MethodDelete,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings/900", owner.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.master.bindings) != 0 {
		t.Fatalf("绑定没被删掉：%+v", s.master.bindings)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 替代推荐：分组必须是 []（不是 null）
// ---------------------------------------------------------------------------

func TestSpareAlternativesEmptyGroupsAreArrays(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_field") // 现场技师也要能看这一屏
	part := s.master.seed(&mechops.SparePart{PartCode: "SP-200", Name: "孤立件", Unit: "个", Enabled: true})
	rec := s.do(t, http.MethodGet,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/alternatives?location_id=3&qty=2", part.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var raw struct {
		Sufficient bool            `json:"sufficient"`
		Message    string          `json:"message"`
		Groups     json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if raw.Message == "" {
		t.Fatal("message 不能为空（R-36-5「不留空白」）")
	}
	// 三个分组必须是 JSON 数组，不能是 null —— null 会让前端把"没有方案"
	// 渲染成"还没加载完"。
	var groups map[string]json.RawMessage
	if err := json.Unmarshal(raw.Groups, &groups); err != nil {
		t.Fatalf("groups decode: %v", err)
	}
	for _, key := range []string{"full", "adapted", "emergency"} {
		v, ok := groups[key]
		if !ok {
			t.Fatalf("groups 缺 %q：%s", key, string(raw.Groups))
		}
		if string(v) != "[]" {
			t.Fatalf("groups.%s = %s, want []（空数组而不是 null）", key, string(v))
		}
	}
	if !strings.Contains(raw.Message, "无可用替代") {
		t.Fatalf("无替代时必须明说：%q", raw.Message)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 缺参 400（direction / fault-bindings 的必填过滤）
// ---------------------------------------------------------------------------

func TestSpareMasterQueryValidation(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	part := s.master.seed(&mechops.SparePart{PartCode: "SP-1", Name: "电源", Unit: "个", Enabled: true})

	// fault-bindings 缺 resource_type → 400（不能全表扫）。
	rec := s.do(t, http.MethodGet, "/v1/mechops/fault-bindings?fault_code=camera_offline", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 resource_type status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	// direction 越界 → 400（拼错的 "incoming" 若被当成 out，答案正好是反的）。
	rec = s.do(t, http.MethodGet,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes?direction=incoming", part.ID), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("direction 越界 status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	// qty 非数字 → 400（而不是静默按 1 算）。
	rec = s.do(t, http.MethodGet,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/alternatives?location_id=3&qty=abc", part.ID), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("qty=abc status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
}
