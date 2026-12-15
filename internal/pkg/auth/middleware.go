package auth

import (
	"net/http"
	"strings"

	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// Middleware returns an HTTP middleware that:
//  1. reads Authorization: Bearer <token>
//     OR ?token=<jwt> query string (WebSocket fallback — browsers
//     can't set headers on the native WebSocket constructor)
//  2. verifies the JWT via signer
//  3. writes tenantctx.Tenant onto the request context
//
// On any failure it responds 401 and does NOT invoke next.
//
// No DB lookup is performed. Per-route role checks live in the
// iam / manager HTTP handlers which have access to tenantctx.From.
func Middleware(signer *Signer) func(http.Handler) http.Handler {
	return MiddlewareWithOptions(signer, Options{})
}

// Options tunes the bearer policy per route group.
type Options struct {
	// AllowCookie 允许从 HttpOnly cookie 里取 token（T-24 的 H5 端点）。
	//
	// 默认 false，**只给 H5 路由组开**：cookie 会被浏览器自动带上，等于重新
	// 引入 CSRF 面；PC 控制台维持"只认 Authorization header"，不要因为 H5
	// 的需求放松全局。
	AllowCookie bool
	// CookieName is the cookie to read when AllowCookie is set.
	CookieName string
	// PublicPaths lists the only routes of this group that may be reached
	// WITHOUT a token (exact full-URL-path match). The single production user
	// is the H5 login endpoint POST /api/v1/mechops/h5/session: it exchanges
	// a WeCom OAuth code for a session cookie, so the caller has no token yet
	// when it calls it — gating it behind the auth middleware makes H5 login
	// impossible ("missing bearer token"). Empty by default: every route in
	// the group needs a token.
	PublicPaths []string
}

// MiddlewareWithOptions is Middleware with the per-group cookie switch.
func MiddlewareWithOptions(signer *Signer, opts Options) func(http.Handler) http.Handler {
	cookieName := opts.CookieName
	if cookieName == "" {
		cookieName = "ongrid_h5_token"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, p := range opts.PublicPaths {
				if p != "" && r.URL.Path == p {
					next.ServeHTTP(w, r)
					return
				}
			}
			tok := extractBearer(r)
			if tok == "" && opts.AllowCookie {
				if c, err := r.Cookie(cookieName); err == nil {
					tok = c.Value
				}
			}
			if tok == "" {
				http.Error(w, "missing bearer token", http.StatusUnauthorized)
				return
			}
			claims, err := signer.Verify(tok)
			if err != nil {
				http.Error(w, "invalid token", http.StatusUnauthorized)
				return
			}
			// IsSuperuser comes from the JWT claim when present; old
			// tokens (pre-claim) fall back to Role=="admin" so an
			// existing session still has full system privileges after
			// an upgrade. Renewals will fill the explicit field.
			isSuper := claims.IsSuperuser || claims.Role == "admin"
			t := tenantctx.Tenant{
				UserID:      claims.UserID,
				Email:       claims.Email,
				Role:        claims.Role,
				IsSuperuser: isSuper,
			}
			// Mirror onto the OUTER mutable slot (installed by audit
			// middleware) so outer middlewares can see the tenant even
			// though their `r` doesn't carry our deeper WithContext.
			tenantctx.SetOnSlot(r.Context(), t)
			ctx := tenantctx.With(r.Context(), t)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// extractBearer pulls the JWT from the Authorization: Bearer <tok>
// header, falling back to ?token=<tok> for WebSocket upgrades (where
// browsers can't set request headers on the native WebSocket).
func extractBearer(r *http.Request) string {
	const prefix = "Bearer "
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, prefix) {
		return strings.TrimPrefix(h, prefix)
	}
	if q := r.URL.Query().Get("token"); q != "" {
		return q
	}
	return ""
}
