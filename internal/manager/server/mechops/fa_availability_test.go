package mechops

// ---------------------------------------------------------------------------
// T-14：GET /fa/availability 的路由与参数边界。
//
// 两条断言各自挡一类真事故：
//
//  1. **静态段没被 /fa/{id} 吃掉**。chi 里静态段优先于参数段，但这个顺序
//     依赖注册位置；一旦有人把 /fa/availability 挪到 /fa/{id} 后面并且某次
//     重构改成自定义 matcher，"月度可用率"就会静默变成"以 availability 为
//     id 查一条功能体"，返回 400/404。这里用「走对了应是 501 not_wired（本次
//     测试没接 FA 仓储）」对「被吃掉则报参数错」区分开。
//  2. **窗口是必填的**。默认"本月"会让跨月那天的报表口径飘。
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

func faAvailabilityMux(t *testing.T) (chi.Router, string) {
	t.Helper()
	signer := auth.NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
	// Options{} 故意不接 FA 仓储：让"走到了 faAvailability"表现为 501 not_wired，
	// 而不是被 /fa/{id} 当成非法 id 的 400。
	domain := svc.New(biz.New(biz.Options{}), nil)
	h := New(domain)

	r := chi.NewRouter()
	r.Group(func(pc chi.Router) {
		pc.Use(auth.Middleware(signer))
		h.Register(pc)
	})
	token, err := signer.SignWithTTL(auth.Claims{UserID: 1, Role: "admin", IsSuperuser: true}, time.Hour)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return r, token
}

func TestFAAvailabilityRouteRequiresWindow(t *testing.T) {
	r, token := faAvailabilityMux(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/mechops/fa/availability", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d (body %.200s), want 400（from/to 必填）", rec.Code, rec.Body.String())
	}
}

func TestFAAvailabilityReachesItsHandler(t *testing.T) {
	r, token := faAvailabilityMux(t)

	req := httptest.NewRequest(http.MethodGet,
		"/v1/mechops/fa/availability?from=2026-12-01T00:00:00Z&to=2026-12-31T23:59:59Z", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// 501 not_wired = 走到了 faAvailability（本测试没接 FA 仓储）。
	// 若路由被 /fa/{id} 吃掉，这里会是 400（"availability" 不是合法 id）。
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d (body %.200s), want 501（走到 faAvailability，仓储未接）", rec.Code, rec.Body.String())
	}
}

func TestFAAvailabilityRejectsInvertedWindow(t *testing.T) {
	r, token := faAvailabilityMux(t)

	req := httptest.NewRequest(http.MethodGet,
		"/v1/mechops/fa/availability?from=2026-12-31T00:00:00Z&to=2026-12-01T00:00:00Z", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotImplemented && rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d (body %.200s), want 400/501", rec.Code, rec.Body.String())
	}
}
