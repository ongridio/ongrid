package mechops

// ---------------------------------------------------------------------------
// QA 独立验证：两条 /ai-eval/* 端点的**权限面 / 键面 / 只读面**
//
// 与 routes_ai_eval_test.go（工程师自证）不共享断言：本文件只回答三个问题，
// 每个都用 QA 自己的判别式：
//
//	A. 权限矩阵：F（现场技师）两边都 403；A/O/S/V 四个角色两边都 200
//	B. 键面冻结：KeyCount 45 / RouteKeys 43 / 欠账 2 条**一个都没动**，
//	   且新增的两条路由**没有引入任何含 ai/eval 的新键**
//	   （PRD-001 §2.3.2 删掉 `POST /orders/{id}/actions`，orders:action 进欠账表：
//	   RouteKeys 44 → 43、欠账 1 → 2；6 条新 H5 路由零新键，所以这两个数只受
//	   删除影响。）
//	C. 只读面：两个端点只注册了 GET（没有 POST/PATCH/DELETE 的同名前缀路由），
//	   handler 里没有审计 action、没有写调用
//
// T-48 之后 C 项改了口径（**新功能合法地改变既有断言**，由 QA 自己改）：
// `/ai-eval/` 下现在有 3 条写路由，所以"只读面"升级成"写面白名单"——
// 写路由只能是白名单里的 3 条、守卫键必须逐字是 mechops:governance:write、
// 白名单逐条必须真存在（同数校验）、该键在矩阵里只有 A 持有。前两条断言
// （handler_ai_eval.go 源码不含 audit/MethodPost、两条 GET 注册）一个字没动。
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
	// F（现场技师）在本轮（PRD-001 §2.4 M3）拿到了 alerts:list，所以
	// merge/shadow 的键级拒绝不再成立 —— 它读的是**中心粒度的聚合报表**
	// （无设备标识行），与 §2.2.5 明确登记"允许留在中心粒度"的那一族同型
	// （overview / availability / collect health / quality-board / labels rate）。
	// root-cause/quality 挂 diagnosis:list，F 仍然没有该键 → 403 不变。
	//
	// 逐条期望值写死在这里而不是 loop 一个 403：把两种答案写成一个期望值会得到
	// 一条看似严谨、实际没在测权限的用例（同 routes_t51_qa_field_surface 的理由）。
	wantField := map[string]int{
		"/v1/mechops/ai-eval/merge/shadow":       http.StatusOK,
		"/v1/mechops/ai-eval/root-cause/quality": http.StatusForbidden,
	}
	fieldRouter := qaS3DRouter(t, biz.RoleField)
	for _, path := range qaS3DPaths {
		rec := httptest.NewRecorder()
		fieldRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if want := wantField[path]; rec.Code != want {
			t.Errorf("F 读 %s 得到 %d，want %d（body=%s）", path, rec.Code, want, rec.Body.String())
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

	if len(keys) != 43 {
		t.Errorf("RouteKeys = %d 条，want 43（45 − 2 欠账；PRD-001 §2.3.2 把 orders:action 记进欠账）", len(keys))
	}
	if mechopsperm.KeyCount != 45 {
		t.Errorf("mechopsperm.KeyCount = %d，want 45（本期不新建键）", mechopsperm.KeyCount)
	}
	if len(mechopsperm.PendingEndpoints) != 2 {
		t.Errorf("欠账 %d 条，want 2（symptoms:write + orders:action）", len(mechopsperm.PendingEndpoints))
	}
	if mechopsperm.PendingEndpointsMax != 2 {
		t.Errorf("PendingEndpointsMax = %d，want 2", mechopsperm.PendingEndpointsMax)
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
	// ---- 写面白名单（T-48 把这条断言从"只读面"升级成"写面白名单"）----
	//
	// T-46/T-47 时这里守的是"全 routes.go 里一条 /ai-eval/ 的写方法都没有"。
	// T-48 的评测台必须在 /ai-eval/ 下注册写路由（出卡、录金标、批 stage），
	// 那是**新功能合法地改变既有断言**，所以判据从"一条都不许有"升级成
	// "**只能**是这几条，而且钥匙只能是 A 的"。守的东西一分没丢：多一条就红、
	// 钥匙被换成读键就红、白名单里虚报一条也红。
	//
	// 四个判据（缺一条这条断言就形同虚设）：
	//
	//	1. 白名单封闭：/ai-eval/ 下的写路由只能是这 3 条，未登记 ⇒ 红
	//	2. 钥匙逐字：每条写路由的守卫键必须逐字 == mechops:governance:write
	//	   （不接受 alerts:list 之类的读键承载写：V 持 alerts:list，用读键承载
	//	   写等于把"批准一个 AI 模型上线"交给只读角色）
	//	3. 同数校验：白名单里每条都必须真出现在 routes.go，且条数 = 3/3
	//	   （否则白名单可以靠"写几条其实不存在的"来躲过 1）
	//	4. A-only：这个键在 45×5 角色矩阵里只有 A 持有（D/S/V/F 一个都没有）
	wantWrites := map[string]string{
		"/ai-eval/golden-cases":                 "mechops:governance:write",
		"/ai-eval/models/{code}/evidence-cards": "mechops:governance:write",
		"/ai-eval/models/{code}/stage":          "mechops:governance:write",
	}
	seenWrite := map[string]bool{}
	for _, ln := range strings.Split(string(rsrc), "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "//") || !strings.Contains(trimmed, "/ai-eval/") {
			continue
		}
		if !strings.Contains(trimmed, `"POST"`) && !strings.Contains(trimmed, `"PATCH"`) &&
			!strings.Contains(trimmed, `"DELETE"`) && !strings.Contains(trimmed, `"PUT"`) {
			continue
		}
		hit := false
		for path, wantKey := range wantWrites {
			if !strings.Contains(trimmed, `"`+path+`"`) {
				continue
			}
			hit = true
			seenWrite[path] = true
			// 判据 2：守卫键逐字（用带引号的串比，避免子串误命中）。
			if !strings.Contains(trimmed, `"`+wantKey+`"`) {
				t.Errorf("写路由 %s 的守卫键不是 %s（A-only）：%s", path, wantKey, trimmed)
			}
		}
		// 判据 1：未登记的 /ai-eval/ 写路由 —— 先登记再挂。
		if !hit {
			t.Errorf("未登记的 /ai-eval/ 写路由（先登记白名单，守卫键必须是 mechops:governance:write）：%s", trimmed)
		}
	}
	// 判据 3：白名单逐条必须在 routes.go 里真出现（不许虚报）。
	for path := range wantWrites {
		if !seenWrite[path] {
			t.Errorf("白名单里的 %s 在 routes.go 里找不到写方法注册（白名单不许虚报）", path)
		}
	}
	if len(seenWrite) != len(wantWrites) {
		t.Errorf("/ai-eval/ 写路由 = %d 条，want %d 条（白名单同数校验）",
			len(seenWrite), len(wantWrites))
	}
	// 判据 4：这个键只有 A 持有（从 45×5 矩阵读，不靠"我记得"）。
	for _, role := range mechopsperm.Roles {
		held := false
		for _, k := range mechopsperm.KeysOf(role) {
			if k == "mechops:governance:write" {
				held = true
				break
			}
		}
		wantHeld := role == mechopsperm.RoleAdmin
		if held != wantHeld {
			t.Errorf("角色 %s 是否持 mechops:governance:write = %v，want %v（写面必须 A-only）",
				role, held, wantHeld)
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
