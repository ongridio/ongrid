package mechops

// ---------------------------------------------------------------------------
// T-44 路由层验收：权限键、7 个错误码、409 的 details
//
// 用真实的 chi 路由 + 真实的 auditmw 复刻 cmd/ongrid/http.go 的装配方式，
// 断言四件在生产上会真出错的事：
//
//	① 读端点要 `knowledge:list`（五角色全给）、写端点要 `knowledge:write`
//	   （**只有 A**）—— viewer 用 POST 必须 403
//	② 六个 409（not_draft / not_published / published / order_taken /
//	   source_not_reviewed / candidate_stale）各自的 code 与 details
//	③ 未知条目 404 而不是 400（编码是业务键，"没有这条知识"与"请求写错了"是
//	   两件事）
//	④ 201 / 200 的状态码约定（建 → 201；其它写 → 200）
//
// 为什么这些必须在 HTTP 层测：mapError 是**顺序 switch**，新 code 排错位置就
// 只会吐 mechops.conflict，而业务用例全部绿。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// knowledgeRouteRepo 是路由层用的 fake：条目在内存里，建单时的唯一冲突与
// 来源工单的两种 409 都可编程。
type knowledgeRouteRepo struct {
	biz.KnowledgeRepo

	entries map[string]*mechops.KnowledgeEntry
	orders  map[uint64]*mechops.WorkOrder
	next    int
	// orderTaken 非空时 CreateEntryTx 返回唯一冲突（模拟 uk_kb_source 命中）。
	orderTaken *biz.CandidateGroup
}

func newKnowledgeRouteRepo() *knowledgeRouteRepo {
	return &knowledgeRouteRepo{
		entries: map[string]*mechops.KnowledgeEntry{},
		orders:  map[uint64]*mechops.WorkOrder{},
	}
}

func (f *knowledgeRouteRepo) put(e *mechops.KnowledgeEntry) *mechops.KnowledgeEntry {
	f.next++
	if e.ID == 0 {
		e.ID = uint64(f.next)
	}
	if e.EntryCode == "" {
		e.EntryCode = fmt.Sprintf("KB-202612-%04d", f.next)
	}
	f.entries[e.EntryCode] = e
	return e
}

func (f *knowledgeRouteRepo) CreateEntryTx(_ context.Context, in biz.KnowledgeCreate) (*mechops.KnowledgeEntry, error) {
	if f.orderTaken != nil {
		return nil, fmt.Errorf("%w: duplicate", errs.ErrConflict)
	}
	return f.put(&mechops.KnowledgeEntry{
		Title: in.Title, Symptom: in.Symptom, Cause: in.Cause,
		ActionsJSON: in.ActionsJSON, ConditionsJSON: in.ConditionsJSON, TagsJSON: in.TagsJSON,
		Status: mechops.KnowledgeStatusDraft, IndexState: mechops.KnowledgeIndexPending,
		CreatedBy: in.CreatedBy, CreatedByName: in.CreatedByName,
		SourceOrderID: in.SourceOrderID,
	}), nil
}

func (f *knowledgeRouteRepo) GetEntryByCode(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	e, ok := f.entries[code]
	if !ok {
		return nil, fmt.Errorf("%w: knowledge entry", errs.ErrNotFound)
	}
	return e, nil
}

func (f *knowledgeRouteRepo) ListEntries(_ context.Context, _ biz.KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error) {
	out := make([]*mechops.KnowledgeEntry, 0, len(f.entries))
	for _, e := range f.entries {
		out = append(out, e)
	}
	return out, int64(len(out)), nil
}

func (f *knowledgeRouteRepo) PublishEntryTx(_ context.Context, code string, in biz.KnowledgePublish) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	by := in.ReviewedBy
	e.Status = mechops.KnowledgeStatusPublished
	e.ReviewedBy = &by
	e.PublishedAt = ptrTimeNow()
	e.ReviewedAt = ptrTimeNow()
	e.SelfReviewed = in.SelfReviewed
	e.Version++
	return e, nil
}

func (f *knowledgeRouteRepo) ArchiveEntryTx(_ context.Context, code string, in biz.KnowledgeArchive) (*mechops.KnowledgeEntry, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return nil, err
	}
	e.Status = mechops.KnowledgeStatusArchived
	e.ArchiveReason = in.ArchiveReason
	return e, nil
}

func (f *knowledgeRouteRepo) SoftDeleteEntry(_ context.Context, code string) error {
	if _, err := f.GetEntryByCode(context.Background(), code); err != nil {
		return err
	}
	delete(f.entries, code)
	return nil
}

func (f *knowledgeRouteRepo) MarkIndexPending(_ context.Context, code string) (*mechops.KnowledgeEntry, error) {
	return f.GetEntryByCode(context.Background(), code)
}

func (f *knowledgeRouteRepo) IncHitCount(_ context.Context, code string) (int, error) {
	e, err := f.GetEntryByCode(context.Background(), code)
	if err != nil {
		return 0, err
	}
	e.HitCount++
	return e.HitCount, nil
}

func (f *knowledgeRouteRepo) SearchPublishedKeyword(_ context.Context, _ []string, _ biz.KnowledgeQuery, _ int) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, e := range f.entries {
		if e.Status == mechops.KnowledgeStatusPublished {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *knowledgeRouteRepo) GetPublishedByCodes(_ context.Context, codes []string) ([]*mechops.KnowledgeEntry, error) {
	out := []*mechops.KnowledgeEntry{}
	for _, code := range codes {
		if e, ok := f.entries[code]; ok && e.Status == mechops.KnowledgeStatusPublished {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *knowledgeRouteRepo) CountUnindexedPublished(_ context.Context) (int64, error) { return 0, nil }

func (f *knowledgeRouteRepo) ListReviewCandidates(_ context.Context, _ biz.CandidateQuery) ([]*biz.CandidateGroup, int64, error) {
	if f.orderTaken != nil {
		return []*biz.CandidateGroup{f.orderTaken}, 1, nil
	}
	return nil, 0, nil
}

// knowledgeRouteOrders 只实现 GetOrder（来源工单的两道校验要用它）。
type knowledgeRouteOrders struct {
	biz.OrderRepo
	orders map[uint64]*mechops.WorkOrder
}

func (o *knowledgeRouteOrders) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	order, ok := o.orders[id]
	if !ok {
		return nil, fmt.Errorf("%w: work order", errs.ErrNotFound)
	}
	return order, nil
}

// ---------------------------------------------------------------------------
// harness
// ---------------------------------------------------------------------------

type knowledgeServer struct {
	router chi.Router
	repo   *knowledgeRouteRepo
	orders *knowledgeRouteOrders
}

func withKnowledgeRole(role string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 与 auth.Middleware 同形：往**槽**里写身份（用 With 直接塞 ctx 值也
			// 可以，但槽才是 auth 中间件真实的形状，这里刻意不走捷径）。
			//
			// admin 额外标 IsSuperuser：本 harness 没有 IAM，非超管的中心集
			// （sc.Domains）只能为空，于是行级的 requireDomain 会拒掉来源工单
			// 校验 —— 那是与本节要测的 409 **无关**的另一层判定，不该混进来。
			// 键级判定不受影响：section/viewer/field 依旧被 403。
			ctx := tenantctx.WithSlot(r.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: 4242, Email: "keeper@example.test", Role: role,
				IsSuperuser: role == biz.RoleAdmin,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func newKnowledgeServer(t *testing.T, role string) *knowledgeServer {
	t.Helper()
	repo := newKnowledgeRouteRepo()
	orders := &knowledgeRouteOrders{orders: map[uint64]*mechops.WorkOrder{}}
	domain := biz.New(biz.Options{KnowledgeRepo: repo, Orders: orders, Log: knowledgeQuietLogger()})
	router := chi.NewRouter()
	router.Use(withKnowledgeRole(role))
	New(svc.New(domain, nil)).Register(router)
	return &knowledgeServer{router: router, repo: repo, orders: orders}
}

func (s *knowledgeServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

// knowledgeErr 解出错误信封里的 code 与 details。
func knowledgeErr(t *testing.T, rec *httptest.ResponseRecorder) (string, json.RawMessage) {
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

// knowledgeQuietLogger 让用例日志只留 Error（降级的 Warn 会淹掉断言失败）。
func knowledgeQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func ptrTimeNow() *time.Time {
	now := time.Now()
	return &now
}

// ---------------------------------------------------------------------------
// ① 权限：写端点只有 A
// ---------------------------------------------------------------------------

// TestKnowledgeWriteRoutesRefuseNonAdmin 钉住"`knowledge:write` 只给 A"。
//
// 这条事实是裁决 R-2（自审留痕）的**原因**：D/S/V/F 都只有 list，所以审核人
// 只能是 A，而单管理员部署里"自己建、自己发"必须有一条留痕路径。
func TestKnowledgeWriteRoutesRefuseNonAdmin(t *testing.T) {
	for _, role := range []string{biz.RoleSection, biz.RoleViewer, biz.RoleField} {
		t.Run(role, func(t *testing.T) {
			s := newKnowledgeServer(t, role)
			for _, c := range []struct{ method, path string }{
				{"POST", "/v1/mechops/knowledge/entries"},
				{"PATCH", "/v1/mechops/knowledge/entries/KB-202612-0001"},
				{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/publish"},
				{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/archive"},
				{"POST", "/v1/mechops/knowledge/entries/KB-202612-0001/reindex"},
				{"DELETE", "/v1/mechops/knowledge/entries/KB-202612-0001"},
			} {
				rec := s.do(t, c.method, c.path, "{}")
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s %s 对 %s 返回 %d, want 403", c.method, c.path, role, rec.Code)
				}
			}
			// 读端点必须放行（五角色都持 knowledge:list）。
			rec := s.do(t, "GET", "/v1/mechops/knowledge/entries", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET entries 对 %s 返回 %d, want 200", role, rec.Code)
			}
			// `POST .../hits` 用 list 键 —— 现场技师也能承认自己读过。
			rec = s.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-0001/hits", "")
			if rec.Code == http.StatusForbidden {
				t.Fatalf("POST hits 对 %s 403：它用 knowledge:list，任何能读的人都该能触发", role)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ② 六个 409 + 一个 404
// ---------------------------------------------------------------------------

func TestKnowledgeErrorCodes(t *testing.T) {
	t.Run("not_draft", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.repo.put(&mechops.KnowledgeEntry{
			Title: "已发布", Status: mechops.KnowledgeStatusPublished, CreatedBy: 99,
			ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		})
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-0001/publish",
			`{"decision":"approve","note":"再发一次试试"}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		code, details := knowledgeErr(t, rec)
		if code != "mechops.knowledge_not_draft" {
			t.Fatalf("code = %q, want mechops.knowledge_not_draft", code)
		}
		var d struct {
			Status  string `json:"status"`
			Actions []struct {
				Action string `json:"action"`
				Path   string `json:"path"`
			} `json:"actions"`
		}
		if err := json.Unmarshal(details, &d); err != nil {
			t.Fatalf("details: %v（%s）", err, details)
		}
		if d.Status != mechops.KnowledgeStatusPublished {
			t.Fatalf("details.status = %q", d.Status)
		}
		if len(d.Actions) == 0 {
			t.Fatal("details.actions 为空：报错没给下一步")
		}
	})

	t.Run("not_published", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.repo.put(&mechops.KnowledgeEntry{
			Title: "草稿", Status: mechops.KnowledgeStatusDraft, CreatedBy: 1,
			ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		})
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-0001/archive",
			`{"reason":"随便一个够长的理由"}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		if code, _ := knowledgeErr(t, rec); code != "mechops.knowledge_not_published" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("published", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.repo.put(&mechops.KnowledgeEntry{
			Title: "已发布", Status: mechops.KnowledgeStatusPublished, CreatedBy: 1,
			ActionsJSON: "[]", ConditionsJSON: "[]", TagsJSON: "[]",
		})
		rec := s.do(t, "DELETE", "/v1/mechops/knowledge/entries/KB-202612-0001", "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		code, details := knowledgeErr(t, rec)
		if code != "mechops.knowledge_published" {
			t.Fatalf("code = %q, want mechops.knowledge_published", code)
		}
		if !strings.Contains(string(details), "archive") {
			t.Fatalf("details 里没有 archive 动作：%s", details)
		}
	})

	t.Run("order_taken", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.repo.orderTaken = &biz.CandidateGroup{
			OrderID: 77, OrderNo: "MO-77", PromotedEntryCode: "KB-202612-0009",
			PromotedEntryTitle: "栏杆机不落杆（已采纳）",
		}
		s.orders.orders[77] = &mechops.WorkOrder{
			ID: 77, OrderNo: "MO-77", Dom: "",
			ReviewedAt: ptrTimeNow(), ReviewJSON: `{"knowledge_candidates":[{"title":"栏杆机不落杆","submitted_by":42}]}`,
		}
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries",
			`{"title":"栏杆机不落杆","symptom":"不落杆","cause":"限位开关","actions":["断电复位"],"source":{"order_id":77}}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		code, details := knowledgeErr(t, rec)
		if code != "mechops.knowledge_order_taken" {
			t.Fatalf("code = %q, want mechops.knowledge_order_taken", code)
		}
		if !strings.Contains(string(details), "KB-202612-0009") {
			t.Fatalf("details 里没有既有 entry_code：%s", details)
		}
	})

	t.Run("source_not_reviewed", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.orders.orders[88] = &mechops.WorkOrder{ID: 88, OrderNo: "MO-88", ReviewJSON: "{}"}
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries",
			`{"title":"未复盘的单","symptom":"s","cause":"c","actions":["a"],"source":{"order_id":88}}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		if code, _ := knowledgeErr(t, rec); code != "mechops.knowledge_source_not_reviewed" {
			t.Fatalf("code = %q", code)
		}
	})

	t.Run("candidate_stale", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		s.orders.orders[99] = &mechops.WorkOrder{
			ID: 99, OrderNo: "MO-99", ReviewedAt: ptrTimeNow(),
			ReviewJSON: `{"knowledge_candidates":[{"title":"已经改过的标题","body":"正文","submitted_by":42}]}`,
		}
		rec := s.do(t, "POST", "/v1/mechops/knowledge/entries",
			`{"title":"我以为的那条","symptom":"s","cause":"c","actions":["a"],`+
				`"source":{"order_id":99,"candidate_index":0}}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
		}
		code, details := knowledgeErr(t, rec)
		if code != "mechops.knowledge_candidate_stale" {
			t.Fatalf("code = %q, want mechops.knowledge_candidate_stale", code)
		}
		// details 必须回带**当前**候选，让人当场重新选。
		if !strings.Contains(string(details), "已经改过的标题") {
			t.Fatalf("details 里没有当前候选：%s", details)
		}
	})

	t.Run("not_found", func(t *testing.T) {
		s := newKnowledgeServer(t, biz.RoleAdmin)
		rec := s.do(t, "GET", "/v1/mechops/knowledge/entries/KB-202612-9999", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404（编码不存在不是 400）", rec.Code)
		}
		if code, _ := knowledgeErr(t, rec); code != "mechops.not_found" {
			t.Fatalf("code = %q", code)
		}
	})
}

// TestKnowledgeWriteStatusCodes 钉住 201/200 的分工。
func TestKnowledgeWriteStatusCodes(t *testing.T) {
	s := newKnowledgeServer(t, biz.RoleAdmin)
	rec := s.do(t, "POST", "/v1/mechops/knowledge/entries",
		`{"title":"新建的","symptom":"不落杆","cause":"限位开关","actions":["断电复位","更换限位开关"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("建条目 status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	// 发布 → 200（自审：创建者是 4242，调用者也是 4242，note 必填）。
	rec = s.do(t, "POST", "/v1/mechops/knowledge/entries/KB-202612-0001/publish",
		`{"decision":"approve","note":"自己建的，已现场验证两次"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("发布 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view struct {
		Status       string `json:"status"`
		SelfReviewed bool   `json:"self_reviewed"`
		Version      int    `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Status != mechops.KnowledgeStatusPublished || !view.SelfReviewed || view.Version != 1 {
		t.Fatalf("发布响应 = %+v, want published/self_reviewed/version 1", view)
	}
}
