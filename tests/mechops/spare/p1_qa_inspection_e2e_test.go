package spareverify

// ---------------------------------------------------------------------------
// T-51 P1-3 的端到端（QA 独立验证）：真 SQLite → 真 store → 真 biz → 真 chi
//
// 工程师的 p1_centre_e2e_test.go 只覆盖了备件线的响应形状；巡检线的 409
// （scope 跨中心）此前只在 server 包的**替身**上验过。这里把整条链在真库上
// 跑一遍，验三件事：
//
//	① scope 解析出的设备跨中心 → **409 mechops.inspection_cross_section**，
//	   details 里带 {dom, resource_ids}，且**计划没有落库**（不是 200 后悄悄写）
//	② 建计划不传 dom：多中心 → 400；单中心 → 派生并落库
//	③ 跨中心读报告 / 执行历史 / 计划 → 403 / 200 空集（中心经 plan 继承）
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

// qaMultiUser 被授权了**两个**中心 —— "派生不出 dom → 400"那条要用他。
const qaMultiUser uint64 = 2901

type qaInspStack struct {
	t      *testing.T
	db     *gorm.DB
	router chi.Router
	resA   uint64 // dom A 的设备
	resB   uint64 // dom B 的设备
}

func qaInspNewStack(t *testing.T) *qaInspStack {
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
		Inspections: repo, Orders: repo, Resources: repo, Sites: repo, Status: repo,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	iam := fixtures.NewFakeIAM()
	iam.DomainsByUser[qaMultiUser] = []string{fixtures.DomA, fixtures.DomB}

	handler := server.New(svc.New(domain, iam))
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tnt := tenantctx.Tenant{UserID: fixtures.UserAdminA, Email: "admin@example.test", Role: "admin", IsSuperuser: true}
			switch r.Header.Get("X-Test-Caller") {
			case "A": // 只授 A 中心（平台角色 user → 值班员列，没有 inspection:plan）
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionA, Email: "a@example.test", Role: "user"}
			case "B": // 只授 B 中心
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionB, Email: "b@example.test", Role: "user"}
			case "SA": // A 中心的 S（路段管理员：持 mechops:inspection:plan）
				tnt = tenantctx.Tenant{UserID: fixtures.UserSectionA, Email: "sa@example.test", Role: "mechops_section"}
			case "multi": // 被授权两个中心的 S
				tnt = tenantctx.Tenant{UserID: qaMultiUser, Email: "m@example.test", Role: "mechops_section"}
			}
			next.ServeHTTP(w, r.WithContext(tenantctx.With(r.Context(), tnt)))
		})
	})
	handler.Register(router)

	s := &qaInspStack{t: t, db: db, router: router}
	mkRes := func(code, dom string) uint64 {
		r := &mechops.Resource{
			ResourceCode: code, Name: code, ResourceType: "camera",
			SiteCode: "SITE-QA", SectionCode: "SEC-QA", Dom: dom, Status: "online",
		}
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("seed resource %s: %v", code, err)
		}
		return r.ID
	}
	s.resA = mkRes("QA-INS-A", fixtures.DomA)
	s.resB = mkRes("QA-INS-B", fixtures.DomB)
	return s
}

func (s *qaInspStack) do(method, caller, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Test-Caller", caller)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func qaPlanBody(code, dom string, resIDs ...uint64) string {
	ids := make([]string, 0, len(resIDs))
	for _, id := range resIDs {
		ids = append(ids, fmt.Sprint(id))
	}
	domPart := ""
	if dom != "" {
		domPart = fmt.Sprintf(`,"dom":%q`, dom)
	}
	return fmt.Sprintf(`{"plan_code":%q,"name":%q,"cron_spec":"0 9 * * *",`+
		`"scope":{"resource_ids":[%s]},"check_items":[{"code":"a","title":"在线","type":"manual"}]%s}`,
		code, code, strings.Join(ids, ","), domPart)
}

// ① scope 解析出的设备跨中心 → 409 mechops.inspection_cross_section，且不落库。
func TestQAP1InspectionPlanCrossCentreScopeIsDistinct409(t *testing.T) {
	s := qaInspNewStack(t)

	// A 中心的计划里混进了 B 中心的设备。
	rec := s.do(http.MethodPost, "super", "/v1/mechops/inspection/plans",
		qaPlanBody("QA-PL-X", fixtures.DomA, s.resA, s.resB))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Details struct {
			Dom         string   `json:"dom"`
			ResourceIDs []uint64 `json:"resource_ids"`
		} `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Code != "mechops.inspection_cross_section" {
		t.Fatalf("code = %q, want mechops.inspection_cross_section（排错位置就会变成 mechops.conflict）", body.Code)
	}
	if body.Details.Dom != fixtures.DomA {
		t.Fatalf("details.dom = %q, want %q", body.Details.Dom, fixtures.DomA)
	}
	if len(body.Details.ResourceIDs) != 1 || body.Details.ResourceIDs[0] != s.resB {
		t.Fatalf("details.resource_ids = %v, want [%d]（只该点名越界的那台）", body.Details.ResourceIDs, s.resB)
	}

	// 409 之后计划**不能**落库（否则"报错但脏写"最难查）。
	var n int64
	if err := s.db.Model(&mechops.InspectionPlan{}).Where("plan_code = ?", "QA-PL-X").Count(&n).Error; err != nil {
		t.Fatalf("count plans: %v", err)
	}
	if n != 0 {
		t.Fatalf("409 之后库里仍有 %d 条 QA-PL-X：越界的计划被写进去了", n)
	}

	// 同一份 scope，只要把 dom 换成设备所在的 B 中心 → 建成功（409 不是"禁止建跨中心计划"，
	// 而是"计划和它的设备必须在同一个中心"）。
	rec = s.do(http.MethodPost, "super", "/v1/mechops/inspection/plans",
		qaPlanBody("QA-PL-B", fixtures.DomB, s.resB))
	if rec.Code != http.StatusOK {
		t.Fatalf("同中心的计划 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}

// ② 不传 dom：多中心 → 400；单中心 → 派生。
func TestQAP1InspectionPlanDomDerivation(t *testing.T) {
	s := qaInspNewStack(t)

	for _, caller := range []string{"multi", "super"} {
		rec := s.do(http.MethodPost, caller, "/v1/mechops/inspection/plans",
			qaPlanBody("QA-PL-NODOM", "", s.resA))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 不传 dom status = %d, want 400（body=%s）", caller, rec.Code, rec.Body.String())
		}
	}

	// 单中心调用者：派生成本中心并落库。
	rec := s.do(http.MethodPost, "SA", "/v1/mechops/inspection/plans",
		qaPlanBody("QA-PL-DERIVED", "", s.resA))
	if rec.Code != http.StatusOK {
		t.Fatalf("单中心不传 dom status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view biz.InspectionPlanView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Dom != fixtures.DomA {
		t.Fatalf("派生的 dom = %q, want %q", view.Dom, fixtures.DomA)
	}

	// 单中心调用者显式传**别人的**中心 → 403（派生不等于可以越权指定）。
	rec = s.do(http.MethodPost, "SA", "/v1/mechops/inspection/plans",
		qaPlanBody("QA-PL-FOREIGN", fixtures.DomB, s.resB))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("传别人的中心 status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
}

// ③ 中心经 plan 继承：跨中心的报告 403、列表空集；本中心正常。
func TestQAP1InspectionReadsInheritCentreFromPlan(t *testing.T) {
	s := qaInspNewStack(t)

	rec := s.do(http.MethodPost, "super", "/v1/mechops/inspection/plans",
		qaPlanBody("QA-PL-A", fixtures.DomA, s.resA))
	if rec.Code != http.StatusOK {
		t.Fatalf("create plan status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var plan biz.InspectionPlanView
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}

	// 跑一条真 run。dry_run 用缺省值（true）：本版把 dry_run=false 锁在
	// `mechops.write_verify_locked`（写验证开关未开），那条与中心无关。
	runBody := fmt.Sprintf(`{"plan_id":%d,"results":[{"code":"a","state":"ok"}]}`, plan.ID)
	rec = s.do(http.MethodPost, "super", "/v1/mechops/inspection/runs", runBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("create run status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var run biz.InspectionRunView
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatalf("decode run: %v", err)
	}

	reportPath := fmt.Sprintf("/v1/mechops/inspection/runs/%d/report", run.ID)
	if rec := s.do(http.MethodGet, "A", reportPath, ""); rec.Code != http.StatusOK {
		t.Fatalf("A 中心读本中心报告 status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if rec := s.do(http.MethodGet, "B", reportPath, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("B 中心读 A 中心报告 status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}

	// 列表：B 中心在计划与执行历史上都是 200 空集。
	for _, path := range []string{"/v1/mechops/inspection/plans", "/v1/mechops/inspection/runs"} {
		recB := s.do(http.MethodGet, "B", path, "")
		if recB.Code != http.StatusOK {
			t.Fatalf("%s（B 中心）status = %d, want 200（body=%s）", path, recB.Code, recB.Body.String())
		}
		var out struct {
			Items []json.RawMessage `json:"items"`
			Total int64             `json:"total"`
		}
		if err := json.Unmarshal(recB.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s decode: %v（body=%s）", path, err, recB.Body.String())
		}
		if out.Total != 0 || len(out.Items) != 0 {
			t.Fatalf("%s（B 中心）total=%d items=%d, want 200 空集", path, out.Total, len(out.Items))
		}
		recA := s.do(http.MethodGet, "A", path, "")
		if recA.Code != http.StatusOK || !strings.Contains(recA.Body.String(), "QA-PL-A") && strings.Contains(path, "plans") {
			t.Fatalf("%s（A 中心）status = %d, body = %s（本中心的计划必须看得见，否则上面那条空集是假绿）",
				path, recA.Code, recA.Body.String())
		}
	}
}
