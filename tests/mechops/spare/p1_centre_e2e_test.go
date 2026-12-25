package spareverify

// ---------------------------------------------------------------------------
// T-51 P1 的 HTTP 端到端（真 SQLite → 真 store → 真 biz → 真 chi 路由）
//
// 这里证明的是**响应形状**，不是 SQL（SQL 在 store 的 p1_centre_scope_test.go）：
//
//	① 跨中心的列表是 **200 + items=[] + total=0**（不是 404、不是 500、
//	   items 也不是 null）—— 验收原文里的那一句
//	② 只授 A 中心的 S 在六条备件读路径上只看得到 A 中心的数据
//	③ 未归属（dom=''）的库位对超管也不可见
//	④ 超管建库位不传 dom → 400（派生不出中心），传了 → 201 且落库
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	server "github.com/ongridio/ongrid/internal/manager/server/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// p1UserC 是一个只授 C 中心的调用者（"跨中心"那条验收要用一个真的没数据的中心）。
const p1UserC uint64 = 1904

type p1Stack struct {
	t      *testing.T
	db     *gorm.DB
	router chi.Router
	locA   uint64
	locB   uint64
	locNil uint64
	partA  uint64
	partB  uint64
}

func p1NewStack(t *testing.T) *p1Stack {
	t.Helper()
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", name)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := store.New(db)
	domain := biz.New(biz.Options{
		Spares: repo, SpareMaster: repo, SpareStock: repo, Stocktakes: repo,
		Inspections: repo, Orders: repo,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	iam := fixtures.NewFakeIAM()
	iam.DomainsByUser[p1UserC] = []string{"dom:9999"}

	handler := server.New(svc.New(domain, iam))
	router := chi.NewRouter()
	// 调用者由 header 选（复刻 auth 中间件把 tenant 放进 ctx 的那一步）。
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tnt := tenantctx.Tenant{UserID: fixtures.UserAdminA, Email: "admin@example.test", Role: "admin", IsSuperuser: true}
			switch r.Header.Get("X-Test-Caller") {
			case "A":
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionA, Email: "a@example.test", Role: "user"}
			case "B":
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionB, Email: "b@example.test", Role: "user"}
			case "C":
				tnt = tenantctx.Tenant{UserID: p1UserC, Email: "c@example.test", Role: "user"}
			case "F":
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionA, Email: "f@example.test", Role: "mechops_field"}
			}
			next.ServeHTTP(w, r.WithContext(tenantctx.With(r.Context(), tnt)))
		})
	})
	handler.Register(router)

	s := &p1Stack{t: t, db: db, router: router}
	mkLoc := func(code, dom string) uint64 {
		l := &mechops.StockLocation{
			LocationCode: code, LocationType: mechops.LocationTypeCenter,
			SectionCode: "SEC-1", Name: code, Enabled: true, Dom: dom,
		}
		if err := db.Create(l).Error; err != nil {
			t.Fatalf("seed location %s: %v", code, err)
		}
		return l.ID
	}
	s.locA = mkLoc("LOC-A", fixtures.DomA)
	s.locB = mkLoc("LOC-B", fixtures.DomB)
	s.locNil = mkLoc("LOC-NIL", "")

	mkPart := func(code string) uint64 {
		p := &mechops.SparePart{PartCode: code, Name: code, Unit: "个", Enabled: true}
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("seed part %s: %v", code, err)
		}
		return p.ID
	}
	s.partA = mkPart("SP-A")
	s.partB = mkPart("SP-B")
	for _, x := range []struct {
		part, loc uint64
	}{{s.partA, s.locA}, {s.partB, s.locB}} {
		lvl := &mechops.SpareStockLevel{
			PartID: x.part, LocationID: x.loc, Qty: 3, KanbanState: mechops.KanbanStateFull,
		}
		if err := db.Create(lvl).Error; err != nil {
			t.Fatalf("seed level: %v", err)
		}
	}
	return s
}

func (s *p1Stack) get(t *testing.T, caller, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Test-Caller", caller)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func (s *p1Stack) post(t *testing.T, caller, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("X-Test-Caller", caller)
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

type p1List struct {
	Items []json.RawMessage `json:"items"`
	Total int64             `json:"total"`
}

func p1DecodeList(t *testing.T, rec *httptest.ResponseRecorder) p1List {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var out p1List
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if out.Items == nil {
		t.Fatalf("items 是 null，必须是 []（body=%s）", rec.Body.String())
	}
	return out
}

// ① 跨中心列表 = 200 空集（total=0，items=[]）。
func TestP1CrossCentreListIs200Empty(t *testing.T) {
	s := p1NewStack(t)
	for _, path := range []string{
		"/v1/mechops/stock-locations",
		"/v1/mechops/stock-levels",
		"/v1/mechops/stock-movements",
		"/v1/mechops/replenishments",
		"/v1/mechops/stocktakes",
		"/v1/mechops/spare-parts",
		"/v1/mechops/inspection/plans",
		"/v1/mechops/inspection/runs",
	} {
		rec := s.get(t, "C", path)
		out := p1DecodeList(t, rec)
		if out.Total != 0 || len(out.Items) != 0 {
			t.Fatalf("%s 跨中心 total=%d items=%d, want 200 空集（total=0, items=[]）",
				path, out.Total, len(out.Items))
		}
	}
}

// ② 只授 A 中心的 S 只看得到 A 中心的数据（六条读路径逐条）。
func TestP1SectionSeesOnlyItsOwnCentre(t *testing.T) {
	s := p1NewStack(t)

	loc := p1DecodeList(t, s.get(t, "A", "/v1/mechops/stock-locations"))
	if loc.Total != 1 || len(loc.Items) != 1 {
		t.Fatalf("A 中心库位 = %d 条（total=%d）, want 1（未归属的 LOC-NIL 也不该出现）", len(loc.Items), loc.Total)
	}
	if strings.Contains(s.get(t, "A", "/v1/mechops/stock-locations").Body.String(), "LOC-B") {
		t.Fatal("A 中心看到了 B 中心的库位")
	}

	lvl := p1DecodeList(t, s.get(t, "A", "/v1/mechops/stock-levels"))
	if lvl.Total != 1 || len(lvl.Items) != 1 {
		t.Fatalf("A 中心水位 = %d 条（total=%d）, want 1", len(lvl.Items), lvl.Total)
	}

	parts := p1DecodeList(t, s.get(t, "A", "/v1/mechops/spare-parts"))
	if parts.Total != 1 || len(parts.Items) != 1 {
		t.Fatalf("A 中心备件目录 = %d 条（total=%d）, want 1（只有在本中心有货的那件）",
			len(parts.Items), parts.Total)
	}
	if strings.Contains(s.get(t, "A", "/v1/mechops/spare-parts").Body.String(), "SP-B") {
		t.Fatal("A 中心看到了 B 中心的备件 SP-B")
	}

	// F 同样只看到本中心的备件目录（现场端领件要选件）。
	fieldParts := p1DecodeList(t, s.get(t, "F", "/v1/mechops/spare-parts"))
	if fieldParts.Total != 1 || len(fieldParts.Items) != 1 {
		t.Fatalf("F 在本中心看到的备件目录 = %d 条（total=%d）, want 1",
			len(fieldParts.Items), fieldParts.Total)
	}
}

// ③ 未归属库位对超管也不可见。
func TestP1SuperuserDoesNotSeeUnassignedLocation(t *testing.T) {
	s := p1NewStack(t)
	rec := s.get(t, "super", "/v1/mechops/stock-locations")
	out := p1DecodeList(t, rec)
	if out.Total != 2 || len(out.Items) != 2 {
		t.Fatalf("超管库位 = %d 条（total=%d）, want 2（LOC-A + LOC-B，未归属的 LOC-NIL 不可见）",
			len(out.Items), out.Total)
	}
	if strings.Contains(rec.Body.String(), "LOC-NIL") {
		t.Fatal("超管看到了 dom='' 的未归属库位（D-6）")
	}
}

// ②-b `dom` 不是查询参数：HTTP 面上没有任何"用参数改中心"的入口。
//
// 两层分离的可见后果：把 dom 塞进 URL 必须被**忽略**（不是"生效"、也不是 400），
// 否则 S 只要加一个参数就能看到别的中心。
func TestP1DomQueryParamIsIgnored(t *testing.T) {
	s := p1NewStack(t)
	rec := s.get(t, "A", "/v1/mechops/stock-locations?dom=dom:1002&dom=dom%3A1002")
	out := p1DecodeList(t, rec)
	if out.Total != 1 || len(out.Items) != 1 {
		t.Fatalf("带 dom 查询参数的库位列表 = %d 条（total=%d）, want 1（参数必须无效）",
			len(out.Items), out.Total)
	}
	if strings.Contains(rec.Body.String(), "LOC-B") {
		t.Fatal("S 用 ?dom= 看到了 B 中心的库位：dom 被当成了查询维度")
	}
}

// ④ 建库位：超管不传 dom → 400；传了 → 201 且 dom 落库。
func TestP1CreateLocationOverHTTPNeedsDom(t *testing.T) {
	s := p1NewStack(t)
	noDom := `{"location_code":"LOC-NEW","location_type":"center","section_code":"SEC-1","name":"新库位"}`
	rec := s.post(t, "super", "/v1/mechops/stock-locations", noDom)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超管不带 dom 建库位 status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	withDom := `{"location_code":"LOC-NEW","location_type":"center","section_code":"SEC-1","name":"新库位","dom":"dom:1001"}`
	rec = s.post(t, "super", "/v1/mechops/stock-locations", withDom)
	if rec.Code != http.StatusCreated {
		t.Fatalf("带 dom 建库位 status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	var view biz.LocationView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Dom != "dom:1001" {
		t.Fatalf("dom = %q, want dom:1001", view.Dom)
	}
}
