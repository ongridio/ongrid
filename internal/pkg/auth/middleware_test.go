package auth

// ---------------------------------------------------------------------------
// T-24：cookie 鉴权的**隔离**验收。
//
// 两条必须成对，只写一条证明不了隔离：
//   - PC 组（AllowCookie=false）带 cookie → 401
//   - H5 组（AllowCookie=true）带同一枚 cookie → 200
//
// 这条性质是"H5 需要 cookie"唯一没有扩大攻击面的地方：cookie 由浏览器自动
// 携带，一旦给 PC 组也开，整个控制台就重新暴露在 CSRF 之下。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newTestSigner(t *testing.T) *Signer {
	t.Helper()
	return NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

func TestCookieIsOnlyAcceptedWhereAllowed(t *testing.T) {
	signer := newTestSigner(t)
	tok, err := signer.SignWithTTL(Claims{UserID: 42, Role: "mechops_field"}, 8*time.Hour)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	pcRouter := Middleware(signer)(okHandler())        // PC：默认不认 cookie
	h5Router := MiddlewareWithOptions(signer, Options{ // H5：认 cookie
		AllowCookie: true, CookieName: "ongrid_h5_token",
	})(okHandler())

	// 1) PC 组：只有 cookie、没有 Authorization → 401
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mechops/orders", nil)
	req.AddCookie(&http.Cookie{Name: "ongrid_h5_token", Value: tok})
	rec := httptest.NewRecorder()
	pcRouter.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("PC 组带 cookie 返回 %d, want 401（PC 只认 Authorization header）", rec.Code)
	}

	// 2) H5 组：同一枚 cookie → 200
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/mechops/h5/session", nil)
	req2.AddCookie(&http.Cookie{Name: "ongrid_h5_token", Value: tok})
	rec2 := httptest.NewRecorder()
	h5Router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("H5 组带 cookie 返回 %d, want 200", rec2.Code)
	}

	// 3) H5 组：没有 cookie 也没有 header → 401（不能因为开了 cookie 就放行匿名）
	//    用 /h5/me 而不是 /h5/session：后者是登录端点（企微 OAuth code 换 cookie），
	//    调用时还没有 token 可带，T-24 的匿名 401 断言用错了路径（DT-C-03/H5 装配缺陷）。
	rec3 := httptest.NewRecorder()
	h5Router.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/v1/mechops/h5/me", nil))
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("H5 组匿名请求返回 %d, want 401", rec3.Code)
	}

	// 4) PC 组：header 照常工作（开了 cookie 开关没有影响原有路径）
	req4 := httptest.NewRequest(http.MethodGet, "/api/v1/mechops/orders", nil)
	req4.Header.Set("Authorization", "Bearer "+tok)
	rec4 := httptest.NewRecorder()
	pcRouter.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("PC 组带 header 返回 %d, want 200", rec4.Code)
	}
}

// TestPublicPathBypassesAuthMiddleware：H5 登录端点必须能匿名到达 handler
// （它用企微 OAuth code 换 cookie，调用时没有 token）。同一组里其它路由仍然 401。
func TestPublicPathBypassesAuthMiddleware(t *testing.T) {
	signer := newTestSigner(t)
	h5 := MiddlewareWithOptions(signer, Options{
		AllowCookie: true, CookieName: "ongrid_h5_token",
		PublicPaths: []string{"/api/v1/mechops/h5/session"},
	})(okHandler())

	// session path without any token → reaches the handler
	rec := httptest.NewRecorder()
	h5.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mechops/h5/session", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("public session path without token = %d, want 200", rec.Code)
	}
	// any other path in the same group still requires a token
	rec2 := httptest.NewRecorder()
	h5.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/mechops/h5/me", nil))
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("other path without token = %d, want 401", rec2.Code)
	}
}
