package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 路由层验收：静态段路由排序、权限键、两个 409/400 的 code 与
// details、提交成功/失败各一条审计
//
// 为什么这几条必须在 HTTP 层验：
//
//	① `/stocktakes/preview` 与 `/stocktakes/summary` 是 2 段静态路径，若排在
//	   `/stocktakes/{id}` 之后会被 `{id}` 吃掉 —— 表现为"预览接口 404 说找不到
//	   id=preview 的盘点单"，而单测（直接调 biz）永远发现不了。
//	② 两个 409/400 的 `code` 与 `details` 是**对外契约**（前端靠它弹哪个表单），
//	   只有真 mapError + 真 writeErr 才证得出来。
//	③ 审计在 auditmw、事务之外 —— 提交失败也要留痕，而 store 层看不见审计。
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
// fake
// ---------------------------------------------------------------------------

// routeStocktakeRepo 是 StocktakeRepo 的内存实现（只覆盖本文件用到的路径）。
type routeStocktakeRepo struct {
	biz.StocktakeRepo

	rows int // CountStocktakeRows 的返回值
	// submitErr 非 nil 时提交直接返回它（用真实的错误类型构造 400/409）。
	submitErr error
	// detail 是详情/提交成功时返回的单据。
	detail *biz.StocktakeDetail
	// createErr / patchErr 供个别用例注入。
	createErr error
	patchErr  error

	creates int
	patches int
	submits int
}

func newRouteStocktakeRepo() *routeStocktakeRepo {
	return &routeStocktakeRepo{
		rows: 3,
		detail: &biz.StocktakeDetail{
			StocktakeRow: biz.StocktakeRow{
				ID: 1, TakeCode: "ST-1", State: mechops.StocktakeStateDraft,
				LineCount: 3, CountedCount: 3, CreatedBy: 42,
				CreatedAt: time.Now(),
			},
			DenominatorNote: mechops.StocktakeRateDenominatorNote,
		},
	}
}

func (f *routeStocktakeRepo) CountStocktakeRows(_ context.Context, _ biz.StocktakeScope) (int, error) {
	return f.rows, nil
}

func (f *routeStocktakeRepo) CreateStocktakeTx(_ context.Context, w biz.CreateStocktakeWrite) (*biz.StocktakeDetail, error) {
	f.creates++
	if f.createErr != nil {
		return nil, f.createErr
	}
	out := *f.detail
	out.TakeCode = w.TakeCode
	return &out, nil
}

func (f *routeStocktakeRepo) GetStocktake(_ context.Context, id uint64) (*biz.StocktakeDetail, error) {
	if id != f.detail.ID {
		return nil, fmt.Errorf("%w: stocktake", errs.ErrNotFound)
	}
	return f.detail, nil
}

func (f *routeStocktakeRepo) ListStocktakes(_ context.Context, _ biz.StocktakeQuery) ([]biz.StocktakeRow, int64, error) {
	return []biz.StocktakeRow{f.detail.StocktakeRow}, 1, nil
}

func (f *routeStocktakeRepo) ListStocktakeItems(_ context.Context, _ biz.StocktakeItemQuery) ([]biz.StocktakeItemRow, int64, error) {
	three := 3
	return []biz.StocktakeItemRow{{
		ID: 11, StocktakeID: 1, PartID: 7, PartCode: "SP-0007", LocationID: 3,
		LocationCode: "LOC-S01-C", BookQty: 5, ActualQty: &three,
		State: mechops.StocktakeItemCounted, PartEnabled: true, LocationEnabled: true,
	}}, 1, nil
}

func (f *routeStocktakeRepo) PatchItems(_ context.Context, w biz.PatchItemsWrite) (*biz.StocktakeDetail, error) {
	f.patches++
	if f.patchErr != nil {
		return nil, f.patchErr
	}
	return f.detail, nil
}

func (f *routeStocktakeRepo) CreateItem(_ context.Context, _ biz.CreateItemWrite) (*biz.StocktakeDetail, error) {
	return f.detail, nil
}

func (f *routeStocktakeRepo) SetItemState(_ context.Context, _ biz.ItemStateWrite) (*biz.StocktakeDetail, error) {
	return f.detail, nil
}

func (f *routeStocktakeRepo) SubmitStocktakeTx(_ context.Context, w biz.SubmitStocktakeWrite) (*biz.StocktakeDetail, error) {
	f.submits++
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	out := *f.detail
	out.State = mechops.StocktakeStateSubmitted
	out.SubmittedBy = &w.SubmittedBy
	at := w.Now
	out.SubmittedAt = &at
	out.Rate = 66.7
	return &out, nil
}

func (f *routeStocktakeRepo) ReopenStocktakeTx(_ context.Context, w biz.ReopenStocktakeWrite) (*biz.StocktakeDetail, error) {
	out := *f.detail
	out.ID = f.detail.ID + 1
	out.TakeCode = w.TakeCode
	return &out, nil
}

func (f *routeStocktakeRepo) DeleteStocktake(_ context.Context, id uint64) error {
	if id != f.detail.ID {
		return fmt.Errorf("%w: stocktake", errs.ErrNotFound)
	}
	return nil
}

func (f *routeStocktakeRepo) StocktakeSummary(_ context.Context, _ biz.StocktakeSummaryQuery) ([]biz.StocktakeSummaryRow, error) {
	return []biz.StocktakeSummaryRow{{
		StocktakeID: 1, TakeCode: "ST-1", SubmittedLines: 3, NoDiffLines: 2,
		ShortageLines: 1, ShortageQty: 2, Rate: 66.7,
	}}, nil
}

// ---------------------------------------------------------------------------
// 装置
// ---------------------------------------------------------------------------

type stocktakeServer struct {
	router chi.Router
	take   *routeStocktakeRepo
	audit  *auditRowRecorder
}

func newStocktakeServer(t *testing.T, role string, superuser bool) *stocktakeServer {
	t.Helper()
	orders := newRouteOrderRepo()
	spares := newRouteSpareRepo(orders)
	stock := newRouteSpareStockRepo(spares, orders)
	take := newRouteStocktakeRepo()
	domain := biz.New(biz.Options{
		Spares: spares, Orders: orders, SpareStock: stock, Stocktakes: take,
	})
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
				UserID: 4242, Email: "keeper@example.test", Role: role, IsSuperuser: superuser,
			})
			next.ServeHTTP(w, r)
		})
	})
	New(svc.New(domain, nil)).Register(router)
	return &stocktakeServer{router: router, take: take, audit: recorder}
}

func (s *stocktakeServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

func (s *stocktakeServer) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return s.do(t, http.MethodPost, path, body)
}

// ---------------------------------------------------------------------------
// ① 静态段路由：preview / summary 不能被 {id} 吃掉
// ---------------------------------------------------------------------------

// TestStocktakeStaticRoutesWin：`/stocktakes/preview` 与 `/stocktakes/summary`
// 必须命中自己的 handler。
//
// 这条只能在 HTTP 层验：biz 单测直接调用例，永远发现不了路由被 `{id}` 吃掉。
// 症状是 404 "找不到 id=preview 的盘点单" —— 一个看起来像数据问题、其实是
// 路由注册顺序的错误。
func TestStocktakeStaticRoutesWin(t *testing.T) {
	s := newStocktakeServer(t, "mechops_admin", true)

	rec := s.do(t, http.MethodGet, "/v1/mechops/stocktakes/preview?location_ids=3&all=false", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stocktakes/preview → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var preview struct {
		EstimatedRows         int  `json:"estimated_rows"`
		RequiresDoubleConfirm bool `json:"requires_double_confirm"`
		AllConfirmThreshold   int  `json:"all_confirm_threshold"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if preview.EstimatedRows != 3 || preview.AllConfirmThreshold <= 0 {
		t.Fatalf("preview = %+v, want estimated_rows=3 且阈值外露", preview)
	}

	rec = s.do(t, http.MethodGet, "/v1/mechops/stocktakes/summary", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stocktakes/summary → %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var summary struct {
		Items []struct {
			TakeCode string  `json:"take_code"`
			Rate     float64 `json:"rate"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if len(summary.Items) != 1 || summary.Items[0].TakeCode != "ST-1" {
		t.Fatalf("summary = %+v, want 1 行 ST-1", summary)
	}
	// 而 /stocktakes/{id} 仍然拿得到真正的详情。
	if rec := s.do(t, http.MethodGet, "/v1/mechops/stocktakes/1", ""); rec.Code != http.StatusOK {
		t.Fatalf("GET /stocktakes/1 → %d, want 200", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ② 权限：写端点要 stock:write
// ---------------------------------------------------------------------------

// TestStocktakeWritesRequireStockWrite：O / V / F 拿不到 `stock:write`，
// 四个写端点都必须 403 且**一次都没碰存储**（R-38-10：只有库管能建单与提交）。
func TestStocktakeWritesRequireStockWrite(t *testing.T) {
	for _, role := range []string{"mechops_operator", "mechops_viewer", "mechops_field"} {
		t.Run(role, func(t *testing.T) {
			s := newStocktakeServer(t, role, false)
			cases := []struct{ method, path, body string }{
				{http.MethodPost, "/v1/mechops/stocktakes", `{"scope":{"location_ids":[3]}}`},
				{http.MethodPatch, "/v1/mechops/stocktakes/1/items", `{"items":[{"item_id":11,"actual_qty":3}]}`},
				{http.MethodPost, "/v1/mechops/stocktakes/1/submit", ``},
				{http.MethodDelete, "/v1/mechops/stocktakes/1", ``},
			}
			for _, c := range cases {
				rec := s.do(t, c.method, c.path, c.body)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s %s → %d, want 403（body=%s）", c.method, c.path, rec.Code, rec.Body.String())
				}
			}
			if s.take.creates != 0 || s.take.patches != 0 || s.take.submits != 0 {
				t.Fatalf("被拒绝的请求仍调用了存储：create=%d patch=%d submit=%d",
					s.take.creates, s.take.patches, s.take.submits)
			}
			// 读端点不受写权限连坐（resources:list 五角色都有）。
			if rec := s.do(t, http.MethodGet, "/v1/mechops/stocktakes/1", ""); rec.Code != http.StatusOK {
				t.Fatalf("读端点对 %s 返回 %d，want 200（不要连坐）", role, rec.Code)
			}
		})
	}
	// S（中心库管）有写键：建单 201 且留一条审计。
	s := newStocktakeServer(t, "mechops_section", true)
	rec := s.post(t, "/v1/mechops/stocktakes", `{"scope":{"location_ids":[3]}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("S 建单 → %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsStocktakeCreate {
		t.Fatalf("审计行 = %+v, want 1 条 %s", s.audit.rows, auditmodel.ActionMechopsStocktakeCreate)
	}
}

// ---------------------------------------------------------------------------
// ③ 409 账面已变：code + details 的两个动作
// ---------------------------------------------------------------------------

// TestSubmitBookChangedHTTP：409 `mechops.stocktake_book_changed`，
// details 带受影响清单 + **reopen / abandon 两个动作的真实路径**。
//
// R-38-6 的验收原文是"只报错不给动作不算通过"，而这条契约只有 HTTP 层能证明。
func TestSubmitBookChangedHTTP(t *testing.T) {
	s := newStocktakeServer(t, "mechops_section", true)
	s.take.submitErr = &biz.BookChangedError{
		StocktakeID: 1, TakeCode: "ST-1",
		Lines: []biz.BookChangedLine{{
			ItemID: 11, PartID: 7, PartCode: "SP-0007", LocationID: 3,
			LocationCode: "LOC-S01-C", BookQty: 5, CurrentQty: 2, Delta: -3,
		}},
	}
	rec := s.post(t, "/v1/mechops/stocktakes/1/submit", ``)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.stocktake_book_changed" {
		t.Fatalf("code = %q, want mechops.stocktake_book_changed"+
			"（mapError 这条分支必须排在 errs.ErrConflict 之前）", code)
	}
	var body struct {
		Items []struct {
			PartCode   string `json:"part_code"`
			BookQty    int    `json:"book_qty"`
			CurrentQty int    `json:"current_qty"`
			Delta      int    `json:"delta"`
		} `json:"items"`
		Actions []struct {
			Action string `json:"action"`
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &body); err != nil {
		t.Fatalf("details 解不出来：%v（details=%s）", err, string(details))
	}
	if len(body.Items) != 1 || body.Items[0].BookQty != 5 || body.Items[0].CurrentQty != 2 ||
		body.Items[0].Delta != -3 || body.Items[0].PartCode != "SP-0007" {
		t.Fatalf("details.items = %+v, want 账面 5 / 当前 2 / 差 -3", body.Items)
	}
	if len(body.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（reopen / abandon）", len(body.Actions))
	}
	paths := map[string]string{}
	for _, a := range body.Actions {
		paths[a.Action] = a.Method + " " + a.Path
	}
	if paths["reopen"] != "POST /v1/mechops/stocktakes/1/reopen" {
		t.Fatalf("reopen 动作 = %q", paths["reopen"])
	}
	if paths["abandon"] != "DELETE /v1/mechops/stocktakes/1" {
		t.Fatalf("abandon 动作 = %q", paths["abandon"])
	}
	// 失败也要留一条审计（审计在事务外）。
	if len(s.audit.rows) != 1 || s.audit.rows[0].Status != auditmodel.StatusFailure {
		t.Fatalf("审计行 = %+v, want 1 条 failure", s.audit.rows)
	}
	if s.audit.rows[0].ErrorCode != "mechops.stocktake_book_changed" {
		t.Fatalf("审计 error_code = %q, want mechops.stocktake_book_changed", s.audit.rows[0].ErrorCode)
	}
}

// ---------------------------------------------------------------------------
// ④ 400 未盘行 / 400 方向不符
// ---------------------------------------------------------------------------

// TestSubmitUnenteredHTTP：400 `mechops.stocktake_unentered` + `unentered_count`。
func TestSubmitUnenteredHTTP(t *testing.T) {
	s := newStocktakeServer(t, "mechops_section", true)
	s.take.submitErr = &biz.UnenteredError{
		StocktakeID: 1, TakeCode: "ST-1",
		Lines: []biz.StocktakeUnenteredLine{
			{ItemID: 11, PartCode: "SP-0007", LocationCode: "LOC-S01-C", BookQty: 5},
		},
	}
	rec := s.post(t, "/v1/mechops/stocktakes/1/submit", ``)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.stocktake_unentered" {
		t.Fatalf("code = %q, want mechops.stocktake_unentered（必须排在 errs.ErrInvalid 之前）", code)
	}
	var body struct {
		UnenteredCount int `json:"unentered_count"`
		Lines          []struct {
			ItemID   uint64 `json:"item_id"`
			PartCode string `json:"part_code"`
		} `json:"lines"`
		Actions []struct {
			Action string `json:"action"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &body); err != nil {
		t.Fatalf("details 解不出来：%v", err)
	}
	if body.UnenteredCount != 1 || len(body.Lines) != 1 || body.Lines[0].PartCode != "SP-0007" {
		t.Fatalf("details = %+v, want 1 行未盘且带件号", body)
	}
	// 每一行都必须带**真实 item_id**：前端要靠它逐行调 exclude（P2）。
	if body.Lines[0].ItemID != 11 {
		t.Fatalf("details.lines[0].item_id = %d, want 11（排除要按行发起，缺 id 就做不到）", body.Lines[0].ItemID)
	}
	// 而且**不能**给带模板占位符的动作：`{item_id}` 展开不了，前端照着点必失败。
	for _, a := range body.Actions {
		if strings.ContainsAny(a.Path, "{}") {
			t.Fatalf("details.actions 里出现了模板路径 %q（action=%s）：模板占位符无法展开，"+
				"点下去会打到 /items/%%7Bitem_id%%7D/exclude", a.Path, a.Action)
		}
	}
}

// TestPatchReasonDirectionHTTP：400 `mechops.stocktake_reason_direction`
// + details `{reason, allowed, actual}`。
func TestPatchReasonDirectionHTTP(t *testing.T) {
	s := newStocktakeServer(t, "mechops_section", true)
	// 走**真实的 biz 校验路径**：fake 的明细行是 book=5 / actual=3 / counted，
	// 这里提交 actual=8（→ 盘盈）配原因 lost（只允许盘亏），于是方向校验在 biz
	// 就把它拦下，store 一次都不会被调用（patchCalls 会证明这一点）。
	rec := s.do(t, http.MethodPatch, "/v1/mechops/stocktakes/1/items",
		`{"items":[{"item_id":11,"actual_qty":8,"diff_reason":"lost"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.stocktake_reason_direction" {
		t.Fatalf("code = %q, want mechops.stocktake_reason_direction", code)
	}
	var body struct {
		Reason  string   `json:"reason"`
		Allowed []string `json:"allowed"`
	}
	if err := json.Unmarshal(details, &body); err != nil {
		t.Fatalf("details 解不出来：%v", err)
	}
	if body.Reason != "lost" || len(body.Allowed) != 1 || body.Allowed[0] != "盘亏" {
		t.Fatalf("details = %+v, want reason=lost / allowed=[盘亏]", body)
	}
	if s.take.patches != 0 {
		t.Fatalf("方向校验在 biz 就该拦下，却调用了存储 %d 次", s.take.patches)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 提交成功：审计带 created_by 与 submitted_by
// ---------------------------------------------------------------------------

// TestSubmitAuditRecordsBothActors：R-38-10 的"提交人 ≠ 建单人时两者都要留痕"。
//
// 审计 payload 同时带 `created_by`（建单，42）与 `submitted_by`（提交，4242）——
// 只记一个的话，"这张单是谁盘的、谁签的字"就答不全。
func TestSubmitAuditRecordsBothActors(t *testing.T) {
	s := newStocktakeServer(t, "mechops_section", true)
	rec := s.post(t, "/v1/mechops/stocktakes/1/submit", ``)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		State       string  `json:"state"`
		Rate        float64 `json:"rate"`
		SubmittedBy *uint64 `json:"submitted_by"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.State != mechops.StocktakeStateSubmitted || body.SubmittedBy == nil || *body.SubmittedBy != 4242 {
		t.Fatalf("提交响应 = %+v, want state=submitted / submitted_by=4242", body)
	}
	if len(s.audit.rows) != 1 || s.audit.rows[0].Action != auditmodel.ActionMechopsStocktakeSubmit {
		t.Fatalf("审计行 = %+v, want 1 条 %s", s.audit.rows, auditmodel.ActionMechopsStocktakeSubmit)
	}
	var payload struct {
		CreatedBy   uint64  `json:"created_by"`
		SubmittedBy *uint64 `json:"submitted_by"`
		Rate        float64 `json:"rate"`
	}
	if err := json.Unmarshal([]byte(s.audit.rows[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 解不出来：%v（payload=%s）", err, s.audit.rows[0].PayloadJSON)
	}
	if payload.CreatedBy != 42 {
		t.Fatalf("审计 created_by = %d, want 42（R-38-10 双留痕）", payload.CreatedBy)
	}
	if payload.SubmittedBy == nil || *payload.SubmittedBy != 4242 {
		t.Fatalf("审计 submitted_by = %v, want 4242（R-38-10 双留痕）", payload.SubmittedBy)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 12 个端点都在 PC 组（不是 H5）
// ---------------------------------------------------------------------------

// TestStocktakeRoutesAreMountedOnThePCRouter：盘点端点全在 Register（PC 组）。
//
// 盘点是库管的 PC 端动作，不该出现在企微 H5 组（那里只有现场报修与领件）。
func TestStocktakeRoutesAreMountedOnThePCRouter(t *testing.T) {
	domain := biz.New(biz.Options{})
	h := New(svc.New(domain, nil))
	pc := chi.NewRouter()
	h.Register(pc)
	h5 := chi.NewRouter()
	h.RegisterH5(h5)

	walk := func(r chi.Router, method, path string) bool {
		found := false
		_ = chi.Walk(r, func(m, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if m == method && route == path {
				found = true
			}
			return nil
		})
		return found
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/mechops/stocktakes"},
		{http.MethodGet, "/v1/mechops/stocktakes/preview"},
		{http.MethodGet, "/v1/mechops/stocktakes/summary"},
		{http.MethodPost, "/v1/mechops/stocktakes"},
		{http.MethodGet, "/v1/mechops/stocktakes/{id}"},
		{http.MethodDelete, "/v1/mechops/stocktakes/{id}"},
		{http.MethodGet, "/v1/mechops/stocktakes/{id}/items"},
		{http.MethodPatch, "/v1/mechops/stocktakes/{id}/items"},
		{http.MethodPost, "/v1/mechops/stocktakes/{id}/items"},
		{http.MethodPost, "/v1/mechops/stocktakes/{id}/items/{itemId}/exclude"},
		{http.MethodPost, "/v1/mechops/stocktakes/{id}/submit"},
		{http.MethodPost, "/v1/mechops/stocktakes/{id}/reopen"},
	} {
		if !walk(pc, c.method, c.path) {
			t.Fatalf("%s %s 必须挂在 PC 组", c.method, c.path)
		}
		if walk(h5, c.method, c.path) {
			t.Fatalf("%s %s 不该出现在 H5 组（盘点只在 PC 端）", c.method, c.path)
		}
	}
}
