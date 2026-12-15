package mechops

// ---------------------------------------------------------------------------
// T-24：H5 路由组的注册条件。
//
// 现场端整组只在企微三件套配齐时挂载。这条用一个真实的 chi 路由复刻
// cmd/ongrid/http.go 的装配方式（cmd 包在本机无法编译测试：onnxruntime 的
// build constraint），断言的是同一件事：
//
//	未配齐 → POST /v1/mechops/h5/session 是 404（路由不存在）
//	配齐   → 同一路径是 401（路由存在，只是没带身份）
// ---------------------------------------------------------------------------

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auth"
)

// mountLikeProduction mirrors the two groups in cmd/ongrid/http.go.
func mountLikeProduction(t *testing.T, h5Enabled bool) chi.Router {
	t.Helper()
	signer := auth.NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
	domain := svc.New(biz.New(biz.Options{}), nil)
	h := New(domain)

	r := chi.NewRouter()
	// PC 组：只认 header。
	r.Group(func(pc chi.Router) {
		pc.Use(auth.Middleware(signer))
		h.Register(pc)
	})
	if h5Enabled {
		// H5 组：允许 cookie（与 http.go 的 MiddlewareWithOptions 一致）。
		r.Group(func(h5 chi.Router) {
			h5.Use(auth.MiddlewareWithOptions(signer, auth.Options{
				AllowCookie: true, CookieName: biz.H5SessionCookieName,
			}))
			h.RegisterH5(h5)
		})
	}
	return r
}

func TestH5RoutesAreAbsentWhenWeComIsNotConfigured(t *testing.T) {
	cfg := struct{ corp, secret, agent string }{}
	enabled := cfg.corp != "" && cfg.secret != "" && cfg.agent != ""
	r := mountLikeProduction(t, enabled)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mechops/h5/session", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未配置企微时 H5 登录返回 %d, want 404（整组不该挂载）", rec.Code)
	}
	// PC 端点仍在（服务没被企微配置拖垮）。
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/v1/mechops/orders", nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("PC 端点返回 %d, want 401（路由存在、缺 token）", rec2.Code)
	}
}

func TestH5RoutesExistWhenWeComIsConfigured(t *testing.T) {
	r := mountLikeProduction(t, true)

	// 配齐后：路径存在，缺身份 → 401（不是 404）。
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mechops/h5/session", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("配齐企微后 H5 登录返回 %d, want 401（路由存在、缺身份）", rec.Code)
	}
}

// h5Spec62AllPaths 是 §6.2 的 16 条（PRD-001 §2.4.1）。它在这条用例里的作用
// 只有一个：证明**整组**是随企微配置一起挂/不挂的 —— 逐条 401 vs 404。
//
// 这不是 routes_h5_spec62_test.go 的重复：那一份证明的是"键对不对"，
// 这一份证明的是"装配条件对不对"（配齐企微才挂 H5 组）。两条一起才是
// "16 条都在、都在正确的条件下"。
var h5Spec62AllPaths = []struct{ method, path string }{
	{http.MethodPost, "/v1/mechops/h5/session"},
	{http.MethodGet, "/v1/mechops/h5/me"},
	{http.MethodGet, "/v1/mechops/h5/devices/CAM-701"},
	{http.MethodGet, "/v1/mechops/h5/resources/CAM-701"},
	{http.MethodPost, "/v1/mechops/h5/reports"},
	{http.MethodPost, "/v1/mechops/h5/orders"},
	{http.MethodPost, "/v1/mechops/h5/orders/1/result"},
	{http.MethodGet, "/v1/mechops/h5/reports/preview"},
	{http.MethodGet, "/v1/mechops/h5/inspection/tasks"},
	{http.MethodPost, "/v1/mechops/h5/inspection/runs"},
	{http.MethodPost, "/v1/mechops/h5/inspection/runs/9/results"},
	{http.MethodGet, "/v1/mechops/h5/orders"},
	{http.MethodPost, "/v1/mechops/h5/orders/1/part-issues"},
	{http.MethodPost, "/v1/mechops/h5/spare/issue"},
	{http.MethodGet, "/v1/mechops/h5/stock-levels"},
	{http.MethodPost, "/v1/mechops/h5/sync"},
}

// TestH5Spec62GroupMountsAllSixteenTogether：配齐企微 ⇒ 16 条全部存在（401），
// 未配齐 ⇒ 16 条全部不存在（404）。少一条就是"有人单独挂了一条 H5 路由"，
// 那条会绕过企微装配条件（在生产上表现为"现场端点对全网开放"）。
func TestH5Spec62GroupMountsAllSixteenTogether(t *testing.T) {
	if len(h5Spec62AllPaths) != 16 {
		t.Fatalf("清单 %d 条，want 16（§6.2）", len(h5Spec62AllPaths))
	}
	enabled := mountLikeProduction(t, true)
	disabled := mountLikeProduction(t, false)
	for _, p := range h5Spec62AllPaths {
		rec := httptest.NewRecorder()
		enabled.ServeHTTP(rec, httptest.NewRequest(p.method, p.path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("配齐企微后 %s %s 返回 %d, want 401（路由存在、缺身份）", p.method, p.path, rec.Code)
		}
		rec = httptest.NewRecorder()
		disabled.ServeHTTP(rec, httptest.NewRequest(p.method, p.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("未配企微时 %s %s 返回 %d, want 404（H5 整组不该挂）", p.method, p.path, rec.Code)
		}
	}
}
