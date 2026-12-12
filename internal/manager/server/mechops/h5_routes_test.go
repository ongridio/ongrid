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
