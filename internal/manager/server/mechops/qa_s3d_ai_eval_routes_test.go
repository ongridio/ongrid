package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：两条 /ai-eval/* 端点的**权限面 / 键面 / 只读面**
//
// 与 routes_ai_eval_test.go（工程师自证）不共享断言：本文件只回答三个问题，
// 每个都用 QA 自己的判别式：
//
//	A. 权限矩阵：F（现场技师）两边都 403；A/O/S/V 四个角色两边都 200
//	B. 键面冻结：KeyCount 45 / RouteKeys 44 / 欠账 1 条**一个都没动**，
//	   且新增的两条路由**没有引入任何含 ai/eval 的新键**
//	C. 只读面：两个端点只注册了 GET（没有 POST/PATCH/DELETE 的同名前缀路由），
//	   handler 里没有审计 action、没有写调用
// ---------------------------------------------------------------------------

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsperm "github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// qaS3DRepo 是 server 侧的 AIEvalRepo 最小替身（其余方法被调到即 panic）。
type qaS3DRepo struct {
	biz.AIEvalRepo
	models []mechops.AnomalyModel
	rows   []biz.MergeRow
	cases  int
}

func (f *qaS3DRepo) GetAnomalyModel(_ context.Context, code string) (*mechops.AnomalyModel, error) {
	for i := range f.models {
		if f.models[i].ModelCode == code {
			return &f.models[i], nil
		}
	}
	return nil, nil
}

func (f *qaS3DRepo) ScanMergeInput(_ context.Context, _ biz.MergeScanQuery) ([]biz.MergeRow, int64, error) {
	return f.rows, int64(len(f.rows)), nil
}

func (f *qaS3DRepo) CountAnomalyResultDays(_ context.Context, _ uint64, _ string, _, _ time.Time) (biz.AnomalyDaySpan, error) {
	return biz.AnomalyDaySpan{}, nil
}

func (f *qaS3DRepo) CountEvalCases(_ context.Context, _ string) (int, error) {
	return f.cases, nil
}

func (f *qaS3DRepo) GetAnomalyResult(_ context.Context, _ uint64, _ string, _ uint64) (*mechops.AnomalyResult, error) {
	return nil, nil
}

func (f *qaS3DRepo) ListAnomalyResults(_ context.Context, _ biz.AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error) {
	return nil, 0, nil
}

func (f *qaS3DRepo) ListAnomalyModels(_ context.Context, _ string) ([]mechops.AnomalyModel, error) {
	return f.models, nil
}

func (f *qaS3DRepo) InsertAnomalyResults(_ context.Context, _ []mechops.AnomalyResult) (int, error) {
	return 0, nil
}

// qaS3DRouter 装配一个只注入角色 + 只带 AI 评测端点的路由。
func qaS3DRouter(t *testing.T, role string) chi.Router {
	t.Helper()
	now := time.Now()
	merge := mechops.MergeParams{}
	quality := mechops.QualityParams{}
	repo := &qaS3DRepo{models: []mechops.AnomalyModel{
		{ID: 1, ModelCode: mechops.AnomalyModelCodeMerge, Kind: mechops.AnomalyKindMerge,
			Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
			ParamsJSON: merge.JSON(), ParamsHash: merge.Hash(), Enabled: true},
		{ID: 2, ModelCode: mechops.AnomalyModelCodeRootCauseQuality, Kind: mechops.AnomalyKindRootCause,
			Stage: mechops.AnomalyStageShadow, StageEnteredAt: now, ModelVersion: 1,
			ParamsJSON: quality.JSON(), ParamsHash: quality.Hash(), Enabled: true},
	}}
	domain := biz.New(biz.Options{AIEval: repo})
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// tenantctx 的读写走**外层槽**（AuditMiddleware 在真装配里会装它），
			// 所以这里先 WithSlot 再 SetOnSlot —— 否则 From() 拿不到租户（401）。
			ctx := tenantctx.WithSlot(req.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: 9001, Email: "qa@example.test", Role: role,
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.Register(r)
	return r
}

var qaS3DPaths = []string{
	"/v1/mechops/ai-eval/merge/shadow",
	"/v1/mechops/ai-eval/root-cause/quality",
}

// ---------------------------------------------------------------------------
// A. 权限矩阵
// ---------------------------------------------------------------------------

func TestQAS3DPermissionMatrix(t *testing.T) {
	// F（现场技师）两边都 403。
	fieldRouter := qaS3DRouter(t, biz.RoleField)
	for _, path := range qaS3DPaths {
		rec := httptest.NewRecorder()
		fieldRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("F 读 %s 得到 %d，want 403（body=%s）", path, rec.Code, rec.Body.String())
		}
	}
	// A/O/S/V 四个非现场角色都 200。
	allowed := []string{
		biz.RoleAdmin, biz.RoleOperator, biz.RoleSection, biz.RoleViewer,
	}
	for _, role := range allowed {
		for _, path := range qaS3DPaths {
			router := qaS3DRouter(t, role)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("角色 %s 读 %s 得到 %d，want 200（body=%s）",
					role, path, rec.Code, rec.Body.String())
			}
		}
	}
}

// ---------------------------------------------------------------------------
// B. 键面冻结（45 / 44 / 欠账 1）
// ---------------------------------------------------------------------------

func TestQAS3DKeySurfaceFrozen(t *testing.T) {
	h := New(nil)
	r := chi.NewRouter()
	h.Register(r)
	h.RegisterH5(r)
	keys := RouteKeys()
	mechopsperm.SetRouteKeys(keys)

	if len(keys) != 44 {
		t.Errorf("RouteKeys = %d 条，want 44（T-51 之后冻结）", len(keys))
	}
	if mechopsperm.KeyCount != 45 {
		t.Errorf("mechopsperm.KeyCount = %d，want 45（本期不新建键）", mechopsperm.KeyCount)
	}
	if len(mechopsperm.PendingEndpoints) != 1 {
		t.Errorf("欠账 %d 条，want 1（只剩 symptoms:write）", len(mechopsperm.PendingEndpoints))
	}
	if mechopsperm.PendingEndpointsMax != 1 {
		t.Errorf("PendingEndpointsMax = %d，want 1", mechopsperm.PendingEndpointsMax)
	}
	if _, ok := mechopsperm.PendingEndpoints["mechops:symptoms:write"]; !ok {
		t.Error("欠账表里少了 mechops:symptoms:write")
	}

	// 新增的两条路由不许引入新键：任何键名里都不该出现 ai / eval / anomaly。
	for _, k := range keys {
		lower := strings.ToLower(k)
		for _, bad := range []string{"ai:", "ai-", "eval", "anomaly"} {
			if strings.Contains(lower, bad) {
				t.Errorf("键 %q 命中了 %q —— 本期键面冻结，AI 评测必须复用既有键", k, bad)
			}
		}
	}
	// 复用的两个键必须还在被路由使用。
	used := map[string]bool{}
	for _, k := range keys {
		used[k] = true
	}
	for _, key := range []string{"mechops:alerts:list", "mechops:diagnosis:list"} {
		if !used[key] {
			t.Errorf("复用键 %q 没有路由在用", key)
		}
	}
}

// ---------------------------------------------------------------------------
// C. 只读面
// ---------------------------------------------------------------------------

// TestQAS3DEndpointsAreGetOnly 守「两条端点都是只读报表」：
// 同样的路径前缀下不得有写方法（POST/PATCH/DELETE/PUT）被注册。
func TestQAS3DEndpointsAreGetOnly(t *testing.T) {
	router := qaS3DRouter(t, biz.RoleAdmin)
	for _, path := range qaS3DPaths {
		for _, method := range []string{http.MethodPost, http.MethodPatch,
			http.MethodDelete, http.MethodPut} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
			// chi 对未注册的 (method, path) 回 405（路径已注册但不是这个方法）。
			if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
				t.Errorf("%s %s 返回 %d —— 这两条端点必须是只读的", method, path, rec.Code)
			}
		}
	}
}

// TestQAS3DHandlerHasNoWriteOrAuditAction 源码级守卫：handler 只有解析与转发。
func TestQAS3DHandlerHasNoWriteOrAuditAction(t *testing.T) {
	src, err := os.ReadFile("handler_ai_eval.go")
	if err != nil {
		t.Fatalf("读 handler_ai_eval.go: %v", err)
	}
	text := string(src)
	for _, bad := range []string{
		"audit", "Audit", "http.MethodPost", "h.r(r, \"POST", "h.r(r, \"PATCH",
		"h.r(r, \"DELETE", "Upsert", "Insert",
	} {
		if strings.Contains(text, bad) {
			t.Errorf("handler_ai_eval.go 里出现了 %q —— 这两条端点应当是纯读报表", bad)
		}
	}
	// 两条路由都必须是 GET（注册在 routes.go 里）。
	rsrc, err := os.ReadFile("routes.go")
	if err != nil {
		t.Fatalf("读 routes.go: %v", err)
	}
	for _, want := range []string{
		`h.r(r, "GET", "/ai-eval/merge/shadow", "mechops:alerts:list", h.mergeShadow)`,
		`h.r(r, "GET", "/ai-eval/root-cause/quality", "mechops:diagnosis:list", h.rootCauseQuality)`,
	} {
		if !strings.Contains(string(rsrc), want) {
			t.Errorf("routes.go 里找不到这条注册：%s", want)
		}
	}
	// 全 routes.go 里不许出现任何 /ai-eval/ 的写方法注册。
	for _, ln := range strings.Split(string(rsrc), "\n") {
		if !strings.Contains(ln, "/ai-eval/") {
			continue
		}
		if strings.Contains(ln, "POST") || strings.Contains(ln, "PATCH") ||
			strings.Contains(ln, "DELETE") {
			t.Errorf("routes.go 给 /ai-eval/ 注册了写方法：%s", strings.TrimSpace(ln))
		}
	}
}

// TestQAS3DNotWiredReturns501 守「端口未装配 → 501，不返回空报表」。
func TestQAS3DNotWiredReturns501(t *testing.T) {
	domain := biz.New(biz.Options{}) // AIEval 为 nil
	h := New(svc.New(domain, nil))
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := tenantctx.WithSlot(req.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: 9001, Email: "qa@example.test", Role: biz.RoleAdmin,
			})
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.Register(r)
	for _, path := range qaS3DPaths {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s 在端口未装配时返回 %d，want 501（body=%s）",
				path, rec.Code, rec.Body.String())
		}
		// 空报表长得像"一切安静" —— 响应体里不该出现报表段。
		if strings.Contains(rec.Body.String(), `"compression"`) ||
			strings.Contains(rec.Body.String(), `"top5"`) {
			t.Errorf("%s 在 501 时返回了报表字段：%s", path, rec.Body.String())
		}
	}
}
