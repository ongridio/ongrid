package auth

import (
	"encoding/json"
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
// The production signer checks the session before dispatch. Role checks live in the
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
	// JSONErrors makes 401/403 responses a JSON envelope `{error, code}` instead
	// of the legacy plain-text body. Defaults to true when AllowCookie is set
	// (the H5 group), because the H5 client parses `{error, code}` and cannot
	// distinguish "session expired" from a network failure with a plain string.
	// PC group keeps the plain-text 401 byte-for-byte.
	JSONErrors bool
	// DeviceHeader enables H5 terminal binding (DT-C-07): when a token carries
	// a non-empty `device_id` claim, the request must present this header with
	// the same value or it is rejected with 403 `h5_device_mismatch`.
	// Defaults to "X-H5-Device-Id" when AllowCookie is set and this is empty.
	// Tokens without the claim (legacy/headless scripts) keep working.
	DeviceHeader string
}

// h5DefaultDeviceHeader mirrors bizmechops.H5DeviceHeader without importing biz.
const h5DefaultDeviceHeader = "X-H5-Device-Id"

func writeAuthError(w http.ResponseWriter, jsonMode bool, status int, msg, code string) {
	if !jsonMode {
		http.Error(w, msg, status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}

// MiddlewareWithOptions is Middleware with the per-group cookie switch.
func MiddlewareWithOptions(signer *Signer, opts Options) func(http.Handler) http.Handler {
	cookieName := opts.CookieName
	if cookieName == "" {
		cookieName = "ongrid_h5_token"
	}
	jsonErrors := opts.JSONErrors || opts.AllowCookie
	deviceHeader := opts.DeviceHeader
	if deviceHeader == "" && opts.AllowCookie {
		deviceHeader = h5DefaultDeviceHeader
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
				writeAuthError(w, jsonErrors, http.StatusUnauthorized, "missing bearer token", "mechops.unauthenticated")
				return
			}
			claims, err := signer.VerifyAccess(r.Context(), tok)
			if err != nil {
				writeAuthError(w, jsonErrors, http.StatusUnauthorized, "invalid token", "mechops.unauthenticated")
				return
			}
			// Terminal binding (DT-C-07): a token bound to a device must be used
			// from that same device. Missing claim = unbound legacy token (pass).
			if deviceHeader != "" && claims.DeviceID != "" {
				got := strings.TrimSpace(r.Header.Get(deviceHeader))
				if got == "" || got != claims.DeviceID {
					writeAuthError(w, jsonErrors, http.StatusForbidden,
						"h5_device_mismatch: request device is not bound to this session", "h5_device_mismatch")
					return
				}
			}
			// IsSuperuser comes from the JWT claim when present; old
			// tokens (pre-claim) fall back to Role=="admin" so an
			// existing session still has full system privileges after
			// an upgrade. Renewals will fill the explicit field.
			isSuper := claims.IsSuperuser || claims.Role == "admin"
			t := tenantctx.Tenant{
				SessionID:   claims.SessionID,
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
