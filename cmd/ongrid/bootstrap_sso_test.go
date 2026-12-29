package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/ongridio/ongrid/internal/iam/data/iamtest"
	membershipdata "github.com/ongridio/ongrid/internal/iam/data/membership/store"
	ssodata "github.com/ongridio/ongrid/internal/iam/data/sso"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/config"
)

type testOIDCCode struct {
	challenge string
	claims    jwt.MapClaims
}

// Use real discovery, token exchange, S256 and RSA verification. Each test
// chooses the signed claims before handing the browser code to the Manager.
func newTestOIDC(t *testing.T) (string, *sync.Map, *atomic.Int32) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	codes := new(sync.Map)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	issuer := server.URL
	respond := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "userinfo_endpoint": issuer + "/userinfo", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	// A non-negative value simulates an outage and counts attempted requests.
	var failedUserInfo atomic.Int32
	failedUserInfo.Store(-1)
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if failedUserInfo.Load() >= 0 {
			failedUserInfo.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(401)
			return
		}
		respond(w, map[string]any{"sub": "mapped", "work_email": "mapped@example.test", "work_verified": "true", "display": "Mapped viewer", "teams": []string{"Ops", "Support", "External"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		respond(w, map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test", "alg": "RS256", "use": "sig", "e": "AQAB", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes())}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		id, pw, ok := r.BasicAuth()
		entry, found := codes.LoadAndDelete(r.FormValue("code"))
		if !ok || !found || id != "test-client" || pw != "test-client-secret" || r.FormValue("redirect_uri") != "https://console.example/login/oidc" {
			http.Error(w, "bad client or invalid code", 401)
			return
		}
		code := entry.(testOIDCCode)
		if oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != code.challenge {
			http.Error(w, "bad PKCE", 400)
			return
		}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, code.claims)
		token.Header["kid"] = "test"
		raw, err := token.SignedString(key)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		respond(w, map[string]any{"access_token": "test", "token_type": "Bearer", "id_token": raw})
	})
	return issuer, codes, &failedUserInfo
}

func TestSSOLifecycle(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect, func(t *testing.T) { testSSOLifecycle(t, dialect) })
	}
}

func testSSOLifecycle(t *testing.T, dialect string) {
	t.Setenv("ONGRID_SECRET_KEY", "isolated-test-key")
	db := iamtest.Open(t, dialect)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Org{}))
	require.NoError(t, membershipdata.Migrate(db))
	require.NoError(t, ssodata.Migrate(db))
	require.NoError(t, ssodata.Migrate(db))
	legacy := model.User{Email: "legacy@example.test", Role: model.RoleViewer}
	require.NoError(t, db.Create(&legacy).Error)
	cfg := &config.Config{JWT: config.JWTConfig{Secret: "test-issuer-secret", AccessTTL: time.Hour, RefreshTTL: time.Hour}}
	cfg.Admin.Email = "owner@example.test"
	cfg.Admin.Password = "test-only-password"
	var router http.Handler
	var iam *iamModule
	storage := &storageModule{db: db}
	boot := func() {
		t.Helper()
		// The first call simulates a restart after the previous DDL finished
		// but before the first membership backfill could commit.
		require.NoError(t, membershipdata.Migrate(db))
		var err error
		iam, err = bootstrapIAM(context.Background(), cfg, slog.Default(), storage)
		require.NoError(t, err)
		mux := chi.NewRouter()
		iam.iamHandler.RegisterPublic(mux)
		mux.Group(func(r chi.Router) {
			r.Use(auth.Middleware(iam.signer))
			iam.iamHandler.RegisterProtected(r)
			for _, act := range []string{"read", "write", "exec"} {
				r.With(iam.authzMW.Require("device:shell", act)).Get("/"+act, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
			}
		})
		router = mux
	}
	boot()
	var membership model.OrgMembership
	require.NoError(t, db.Where("user_id = ?", legacy.ID).First(&membership).Error)
	require.Equal(t, model.MembershipRoleViewer, membership.Role)
	require.NoError(t, db.Delete(&membership).Error)
	_, err := iam.userUC.Register(t.Context(), cfg.Admin.Email, cfg.Admin.Password, model.RoleAdmin)
	require.NoError(t, err)
	admin, err := iam.userUC.Login(t.Context(), cfg.Admin.Email, cfg.Admin.Password)
	require.NoError(t, err)
	// A second Manager shares the database and JWT key, but has its own
	// in-memory Casbin policies. Keep it running across membership changes.
	newPeer := func() func(string, string, int) {
		t.Helper()
		peer, err := bootstrapIAM(t.Context(), cfg, slog.Default(), storage)
		require.NoError(t, err)
		return func(token, action string, want int) {
			t.Helper()
			req := httptest.NewRequest("GET", "/"+action, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			allowed := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
			auth.Middleware(peer.signer)(peer.authzMW.Require("device:shell", action)(allowed)).ServeHTTP(w, req)
			assert.Equal(t, want, w.Code, "second Manager: %s", action)
		}
	}
	peer := newPeer()
	type body = map[string]any
	var event auditctx.Event
	call := func(method, path, token string, in body, cookie *http.Cookie, want int) (body, *http.Cookie) {
		t.Helper()
		data, err := json.Marshal(in)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		req = req.WithContext(auditctx.WithSlot(req.Context()))
		router.ServeHTTP(w, req)
		event, _ = auditctx.GetAuditEvent(req.Context())
		require.Equal(t, want, w.Code, "%s %s", method, path)
		var out body
		if w.Body.Len() > 0 && w.Header().Get("Content-Type") == "application/json" {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		}
		cookies := w.Result().Cookies()
		if len(cookies) > 0 {
			return out, cookies[0]
		}
		return out, nil
	}
	// Interactive password sessions and single-use refresh credentials.
	const selfSessions = "/v1/me/sessions"
	// A rejected admin change must preserve the profile and the current session.
	adminPath := fmt.Sprintf("/v1/users/%d", admin.UserID)
	for _, change := range []struct {
		method, path string
		input        body
	}{
		{"PATCH", adminPath, body{"status": "disabled", "display_name": "rejected"}},
		{"PATCH", adminPath + "/role", body{"role": "user"}},
		{"DELETE", adminPath, nil},
	} {
		rejected, _ := call(change.method, change.path, admin.AccessToken, change.input, nil, 409)
		require.Equal(t, "last_local_admin", rejected["code"])
	}
	stillAdmin, _ := call("GET", "/v1/me", admin.AccessToken, nil, nil, 200)
	require.Equal(t, "admin", stillAdmin["role"])
	require.Equal(t, "active", stillAdmin["status"])
	require.NotEqual(t, "rejected", stillAdmin["display_name"])
	const refreshPath = "/v1/auth/refresh"
	pass, _ := call("POST", "/v1/auth/login", "", body{"email": cfg.Admin.Email, "password": cfg.Admin.Password}, nil, 200)
	require.Equal(t, auditctx.ActionAuthLogin, event.Action)
	require.Equal(t, "password", event.ResourceName)
	oldAccess, oldRefresh := pass["access_token"].(string), pass["refresh_token"].(string)
	call("GET", selfSessions, oldRefresh, nil, nil, 401)
	call("POST", refreshPath, "", body{"refresh_token": oldAccess}, nil, 401)
	rotated, _ := call("POST", refreshPath, "", body{"refresh_token": oldRefresh}, nil, 200)
	require.NotEqual(t, oldRefresh, rotated["refresh_token"])
	call("POST", refreshPath, "", body{"refresh_token": oldRefresh}, nil, 401)
	call("POST", "/v1/auth/logout", rotated["access_token"].(string), body{}, nil, 204)
	require.Equal(t, auditctx.ActionAuthLogout, event.Action)
	call("GET", selfSessions, oldAccess, nil, nil, 401)
	call("POST", refreshPath, "", body{"refresh_token": rotated["refresh_token"]}, nil, 401)
	issuer, codes, failedUserInfo := newTestOIDC(t)
	const manage = "/v1/iam/sso/providers"
	const start = "/v1/auth/sso/1/start"
	const finish = "/v1/auth/sso/complete"
	const link = "/v1/me/identities/1/start"
	const bound = "/v1/me/identities/complete"
	settings := body{"name": "Example", "issuer": issuer, "client_id": "test-client", "client_secret": "test-client-secret", "redirect_url": "https://console.example/login/oidc", "enabled": true, "auto_register": true, "org_id": membership.OrgID}
	call("POST", manage, admin.AccessToken, settings, nil, 400)
	settings["policy"] = body{"allowed_domains": []string{"*.example.test"}}
	call("POST", manage, admin.AccessToken, settings, nil, 400)
	settings["policy"] = body{"allowed_domains": []string{"example.test"}, "session_hours": 721}
	call("POST", manage, admin.AccessToken, settings, nil, 400)
	settings["policy"] = body{"allowed_domains": []string{"Example.Test"}, "session_hours": 2}
	saved, _ := call("POST", manage, admin.AccessToken, settings, nil, 200)
	require.Equal(t, false, saved["policy"].(body)["allow_unverified_email"])
	require.NotContains(t, saved, "client_secret")
	call("POST", manage, admin.AccessToken, settings, nil, 409)
	const providerPath = manage + "/1"
	version := body{"version": saved["version"]}
	call("DELETE", providerPath, "", version, nil, 401)
	call("DELETE", manage+"/0", admin.AccessToken, version, nil, 400)
	call("DELETE", providerPath, admin.AccessToken, body{}, nil, 400)
	rejected, _ := call("DELETE", providerPath, admin.AccessToken, version, nil, 409)
	require.Equal(t, "provider_enabled", rejected["code"])
	var p model.SSOProvider
	require.NoError(t, db.First(&p).Error)
	require.NotEmpty(t, p.ClientSecret)
	require.NotContains(t, p.ClientSecret, "test-client-secret")
	public, _ := call("GET", "/v1/auth/sso/providers", "", nil, nil, 200)
	require.Equal(t, []any{body{"id": float64(1), "name": "Example"}}, public["items"])
	begin := func(path, token, sub, email string, extra body) (body, *http.Cookie) {
		t.Helper()
		input := body{}
		if token != "" {
			input["password"] = cfg.Admin.Password
		}
		resp, cookie := call("POST", path, token, input, nil, 200)
		require.NotNil(t, cookie)
		require.True(t, cookie.HttpOnly && cookie.Secure)
		u, err := url.Parse(resp["url"].(string))
		require.NoError(t, err)
		q := u.Query()
		require.Equal(t, "S256", q.Get("code_challenge_method"))
		require.Equal(t, oauth2.S256ChallengeFromVerifier(cookie.Value), q.Get("code_challenge"))
		require.NotEmpty(t, q.Get("nonce"))
		claims := jwt.MapClaims{"iss": issuer, "aud": "test-client", "sub": sub, "nonce": q.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "email": email, "email_verified": true, "role": "admin", "groups": []string{"org_admin"}}
		for key, v := range extra {
			claims[key] = v
		}
		code := oauth2.GenerateVerifier()
		codes.Store(code, testOIDCCode{challenge: q.Get("code_challenge"), claims: claims})
		return body{"code": code, "state": q.Get("state")}, cookie
	}
	login := func(sub, email string, extra body, status int) body {
		t.Helper()
		in, cookie := begin(start, "", sub, email, extra)
		out, _ := call("POST", finish, "", in, cookie, status)
		return out
	}
	const addr = "new@example.test"
	const testStart = manage + "/1/test"
	const testFinish = "/v1/iam/sso/test/complete"
	const restrictions = manage + "/1/members"
	otherAdmin, err := iam.userUC.Login(t.Context(), cfg.Admin.Email, cfg.Admin.Password)
	require.NoError(t, err)
	testBody, testCookie := begin(testStart, admin.AccessToken, "preview", addr, nil)
	call("POST", finish, "", testBody, testCookie, 400)
	call("POST", bound, admin.AccessToken, testBody, testCookie, 400)
	call("POST", testFinish, otherAdmin.AccessToken, testBody, testCookie, 400)
	report, _ := call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "eligible", report["registration"])
	require.Equal(t, "n***@example.test", report["identity"])
	require.NotContains(t, report, "access_token")
	call("POST", testFinish, admin.AccessToken, testBody, testCookie, 400)
	var before int64
	require.NoError(t, db.Model(&model.ExternalIdentity{}).Count(&before).Error)
	require.Zero(t, before)
	require.NoError(t, db.Model(&model.User{}).Where("email = ?", addr).Count(&before).Error)
	require.Zero(t, before)
	wrongIssuer, issuerCookie := begin(start, "", "new", addr, nil)
	wrongIssuer["iss"] = "https://wrong.example"
	call("POST", finish, "", wrongIssuer, issuerCookie, 400)
	login("new", "a@sub.example.test", nil, 403)
	require.Equal(t, auditctx.ActionAuthLoginFailed, event.Action)
	require.Equal(t, "Example", event.ResourceName)
	require.Equal(t, "registration_denied", event.ErrorCode)
	login("new", "a@badexample.test", nil, 403)
	login("new", addr, body{"email_verified": "false"}, 403)
	login("new", addr, body{"nonce": "invalid"}, 400)
	login("new", addr, body{"aud": "another-client"}, 400)
	login("new", addr, body{"aud": []string{"test-client", "other-client"}}, 400)
	login("new", addr, body{"azp": "other-client"}, 400)
	login("new", addr, body{"at_hash": "invalid"}, 400)
	login("new", addr, body{"iss": "https://wrong.example"}, 400)
	login("new", addr, body{"exp": time.Now().Add(-time.Minute).Unix()}, 400)
	login("new", addr, body{"email_verified": false}, 403)
	login("conflict", cfg.Admin.Email, nil, 409)
	in, cookie := begin(start, "", "new", addr, body{"email_verified": "true"})
	call("POST", finish, "", in, nil, 400)
	call("POST", bound, admin.AccessToken, in, cookie, 400)
	session, _ := call("POST", finish, "", in, cookie, 200)
	require.Equal(t, auditctx.ActionAuthLogin, event.Action)
	require.Equal(t, "Example", event.ResourceName)
	require.NotNil(t, event.UserID)
	auditJSON, err := json.Marshal(event)
	require.NoError(t, err)
	require.NotContains(t, string(auditJSON), session["access_token"])
	require.NotContains(t, string(auditJSON), in["code"])
	call("POST", finish, "", in, cookie, 400)
	require.Equal(t, "viewer", session["role"])
	viewer := session["access_token"].(string)
	peer(viewer, "read", 200)
	peer(viewer, "write", 403)
	call("POST", testStart, viewer, body{}, nil, 403)
	call("GET", restrictions, viewer, nil, nil, 403)
	members, _ := call("GET", restrictions, admin.AccessToken, nil, nil, 200)
	require.Equal(t, float64(1), members["total"])
	call("GET", manage, viewer, nil, nil, 403)
	call("POST", manage, viewer, settings, nil, 403)
	call("DELETE", providerPath, viewer, version, nil, 403)
	call("GET", "/read", viewer, nil, nil, 200)
	call("GET", "/write", viewer, nil, nil, 403)
	call("GET", "/exec", viewer, nil, nil, 403)
	var user model.User
	require.NoError(t, db.Where("email = ?", addr).First(&user).Error)
	require.Empty(t, user.PassHash)
	require.False(t, user.IsSuperuser)
	rolePath := fmt.Sprintf("/v1/users/%d/role", user.ID)
	deniedRole, _ := call("PATCH", rolePath, admin.AccessToken, body{"role": "admin"}, nil, 409)
	require.Equal(t, "admin_password_required", deniedRole["code"])
	// Listing never exposes a refresh digest. Users may revoke only their own sessions.
	self, _ := call("GET", selfSessions, viewer, nil, nil, 200)
	require.Len(t, self["items"], 1)
	row := self["items"].([]any)[0].(body)
	require.Equal(t, true, row["current"])
	require.Equal(t, "Example", row["provider"])
	require.NotContains(t, row, "refresh_digest")
	adminSessions := fmt.Sprintf("/v1/users/%d/sessions", user.ID)
	call("GET", adminSessions, viewer, nil, nil, 403)
	call("DELETE", adminSessions, viewer, nil, nil, 403)
	adminClaims, err := iam.signer.VerifyAccess(t.Context(), admin.AccessToken)
	require.NoError(t, err)
	call("DELETE", selfSessions+"/"+adminClaims.SessionID, viewer, nil, nil, 404)
	call("GET", adminSessions, admin.AccessToken, nil, nil, 200)
	copySession := login("new", addr, nil, 200)
	copyClaims, err := iam.signer.VerifyAccess(t.Context(), copySession["access_token"].(string))
	require.NoError(t, err)
	var stored model.LoginSession
	require.NoError(t, db.First(&stored, "id = ?", copyClaims.SessionID).Error)
	require.NotNil(t, stored.LimitAt)
	require.WithinDuration(t, time.Now().Add(2*time.Hour), *stored.LimitAt, 10*time.Second)
	capAt := time.Now().Add(3 * time.Minute).Truncate(time.Second)
	require.NoError(t, db.Model(&stored).Update("limit_at", capAt).Error)
	capped, err := iam.userUC.Refresh(t.Context(), copySession["refresh_token"].(string))
	require.NoError(t, err)
	for _, token := range []string{capped.AccessToken, capped.RefreshToken} {
		claims := &auth.Claims{}
		_, _, err := jwt.NewParser().ParseUnverified(token, claims)
		require.NoError(t, err)
		require.Equal(t, capAt.Unix(), claims.ExpiresAt.Unix())
	}
	ticket, err := iam.signer.SignWithTTL(auth.Claims{UserID: user.ID, SessionID: copyClaims.SessionID}, time.Hour)
	require.NoError(t, err)
	_, err = iam.signer.VerifyTicket(t.Context(), ticket)
	require.NoError(t, err)
	call("GET", selfSessions, ticket, nil, nil, 401)
	call("DELETE", adminSessions+"/"+copyClaims.SessionID, admin.AccessToken, nil, nil, 204)
	require.Equal(t, auditctx.ActionSessionRevoke, event.Action)
	call("GET", selfSessions, capped.AccessToken, nil, nil, 401)
	_, err = iam.signer.VerifyTicket(t.Context(), ticket)
	require.Error(t, err)
	_, err = iam.userUC.Refresh(t.Context(), capped.RefreshToken)
	require.Error(t, err)
	call("GET", selfSessions, viewer, nil, nil, 200)
	_, err = iam.userUC.Login(t.Context(), addr, "guess")
	require.Error(t, err)
	require.NoError(t, iam.userUC.ResetPassword(t.Context(), user.ID, "password-local-test"))
	call("GET", "/read", viewer, nil, nil, 401)
	session = login("new", addr, nil, 200)
	viewer = session["access_token"].(string)
	passwordPair, err := iam.userUC.Login(t.Context(), addr, "password-local-test")
	require.NoError(t, err)
	requirePath := fmt.Sprintf("%s/%d", restrictions, user.ID)
	call("PUT", requirePath, viewer, body{"required": true}, nil, 403)
	call("PUT", requirePath, admin.AccessToken, body{"required": true}, nil, 204)
	deniedRole, _ = call("PATCH", rolePath, admin.AccessToken, body{"role": "admin"}, nil, 409)
	require.Equal(t, "admin_password_required", deniedRole["code"])
	call("GET", "/write", viewer, nil, nil, 403)
	call("GET", selfSessions, passwordPair.AccessToken, nil, nil, 401)
	options, _ := call("GET", "/v1/me/identities", viewer, nil, nil, 200)
	require.Equal(t, false, options["can_edit"])
	require.Equal(t, true, options["required"])
	require.Equal(t, []any{body{"id": float64(1), "name": "Example", "linked": true, "required": true}}, options["items"])
	call("POST", "/v1/auth/login", "", body{"email": addr, "password": "wrong"}, nil, 401)
	denied, _ := call("POST", "/v1/auth/login", "", body{"email": addr, "password": "password-local-test"}, nil, 403)
	require.Equal(t, "oidc_required", denied["code"])
	_, err = iam.userUC.Login(t.Context(), addr, "password-local-test")
	require.Error(t, err)
	_, err = iam.userUC.Refresh(t.Context(), passwordPair.RefreshToken)
	require.Error(t, err)
	refreshed, err := iam.userUC.Refresh(t.Context(), session["refresh_token"].(string))
	require.NoError(t, err)
	require.Equal(t, "viewer", refreshed.Role)
	call("DELETE", "/v1/me/identities/1", viewer, body{"password": "password-local-test"}, nil, 403)
	saved["enabled"] = false
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	rejected, _ = call("DELETE", providerPath, admin.AccessToken, body{"version": saved["version"]}, nil, 409)
	require.Equal(t, "provider_linked", rejected["code"])
	_, err = iam.userUC.Refresh(t.Context(), refreshed.RefreshToken)
	require.Error(t, err)
	call("GET", selfSessions, viewer, nil, nil, 401)
	_, err = iam.userUC.Login(t.Context(), addr, "password-local-test")
	require.Error(t, err)
	call("PUT", requirePath, admin.AccessToken, body{"required": false}, nil, 204)
	call("PUT", requirePath, admin.AccessToken, body{"required": true}, nil, 403)
	rejected, _ = call("DELETE", providerPath, admin.AccessToken, body{"version": saved["version"]}, nil, 409)
	require.Equal(t, "provider_linked", rejected["code"])
	_, err = iam.userUC.Login(t.Context(), addr, "password-local-test")
	require.NoError(t, err)
	saved["enabled"] = true
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	check := func(want string) {
		t.Helper()
		var rows []model.OrgMembership
		require.NoError(t, db.Where("user_id = ?", user.ID).Find(&rows).Error)
		if want == "" {
			require.Empty(t, rows)
			return
		}
		require.Len(t, rows, 1)
		require.Equal(t, want, rows[0].Role)
		require.Equal(t, membership.OrgID, rows[0].OrgID)
	}
	check("viewer")
	boot()
	check("viewer")
	var count int64
	require.NoError(t, db.Model(&model.OrgMembership{}).Where("user_id = ?", legacy.ID).Count(&count).Error)
	require.Zero(t, count)
	call("PATCH", rolePath, admin.AccessToken, body{"role": "admin"}, nil, 204)
	call("PATCH", rolePath, admin.AccessToken, body{"role": "user"}, nil, 204)
	memberPath := fmt.Sprintf("/v1/orgs/%d/members/%d", membership.OrgID, user.ID)
	call("PATCH", memberPath, admin.AccessToken, body{"role": "member"}, nil, 204)
	boot()
	session = login("new", "changed@outside.test", nil, 200)
	require.Equal(t, "user", session["role"])
	require.Equal(t, addr, session["email"])
	check("member")
	memberToken := session["access_token"].(string)
	call("GET", "/write", memberToken, nil, nil, 200)
	peer(memberToken, "write", 200)
	peerWithGrant := newPeer()
	peerWithGrant(memberToken, "exec", 200)
	call("PATCH", memberPath, admin.AccessToken, body{"role": "viewer"}, nil, 204)
	peerWithGrant(memberToken, "read", 200)
	peerWithGrant(memberToken, "write", 403)
	peerWithGrant(memberToken, "exec", 403)
	call("PATCH", memberPath, admin.AccessToken, body{"role": "member"}, nil, 204)
	peerWithGrant(memberToken, "write", 200)
	call("DELETE", memberPath, admin.AccessToken, nil, nil, 204)
	peerWithGrant(memberToken, "read", 403)
	peerWithGrant(memberToken, "write", 403)
	boot()
	session = login("new", addr, nil, 200)
	call("GET", "/write", session["access_token"].(string), nil, nil, 403)
	call("GET", "/read", session["access_token"].(string), nil, nil, 403)
	check("")
	require.NoError(t, iam.userUC.SetStatus(t.Context(), user.ID, model.StatusDisabled))
	call("GET", selfSessions, session["access_token"].(string), nil, nil, 401)
	login("new", addr, nil, 403)
	// Simulate a provider that supplies custom fields only from UserInfo.
	team := model.Org{Name: "Operations", ParentID: &membership.OrgID}
	require.NoError(t, db.Create(&team).Error)
	saved["policy"] = body{"allowed_domains": []string{"example.test"}, "userinfo": true,
		"email_claim": "work_email", "verified_claim": "work_verified", "name_claim": "display", "groups_claim": "teams",
		"extra_scopes": []string{"groups"}, "require_group": true,
		"group_mappings": []body{{"group": "Ops", "org_id": team.ID}, {"group": "Support", "org_id": team.ID}}}
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	login("wrong-sub", "", nil, 502)
	login("mapped", "", body{"teams": []string{"ops"}}, 403)
	login("mapped", "", body{"work_verified": false}, 403)
	login("mapped", "", body{"work_email": "different@example.test"}, 403)
	mapped := login("mapped", "", nil, 200)
	require.Equal(t, "mapped@example.test", mapped["email"])
	var mappedUser model.User
	require.NoError(t, db.Where("email = ?", mapped["email"]).First(&mappedUser).Error)
	require.Equal(t, "Mapped viewer", mappedUser.DisplayName)
	mappedPath := fmt.Sprintf("/v1/users/%d/sessions", mappedUser.ID)
	// A verified returning subject needs no profile fetch. Unknown subjects
	// and the administrator's registration preview still require UserInfo.
	failedUserInfo.Store(0)
	otherMapped := login("mapped", "", nil, 200)
	require.Equal(t, mapped["email"], otherMapped["email"])
	require.Equal(t, mapped["role"], otherMapped["role"])
	login("mapped", "", body{"nonce": "invalid"}, 400)
	require.Zero(t, failedUserInfo.Load())
	unavailable := login("unknown", "", nil, 502)
	require.Equal(t, "userinfo_failed", unavailable["code"])
	testBody, testCookie = begin(testStart, admin.AccessToken, "mapped", "", nil)
	call("POST", testFinish, admin.AccessToken, testBody, testCookie, 502)
	require.EqualValues(t, 2, failedUserInfo.Load())
	// An optional verification claim alone must not trigger UserInfo.
	saved["policy"].(body)["allow_unverified_email"] = true
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	testBody, testCookie = begin(testStart, admin.AccessToken, "preview", "", body{
		"work_email": "preview@example.test", "display": "Preview", "teams": "Ops",
	})
	report, _ = call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "eligible", report["registration"])
	require.Equal(t, false, report["verified"])
	require.Equal(t, false, report["from_userinfo"])
	require.EqualValues(t, 2, failedUserInfo.Load())
	failedUserInfo.Store(-1)
	// UserInfo may supply a missing address but cannot reverse an explicit negative.
	testBody, testCookie = begin(testStart, admin.AccessToken, "mapped", "", body{"work_verified": "false"})
	report, _ = call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "eligible", report["registration"])
	require.Equal(t, false, report["verified"])
	require.Equal(t, true, report["from_userinfo"])
	call("DELETE", mappedPath, admin.AccessToken, nil, nil, 204)
	call("GET", selfSessions, mapped["access_token"].(string), nil, nil, 401)
	call("GET", selfSessions, otherMapped["access_token"].(string), nil, nil, 401)
	call("GET", selfSessions, admin.AccessToken, nil, nil, 200)
	var grants []model.OrgMembership
	require.NoError(t, db.Where("user_id = ?", mappedUser.ID).Find(&grants).Error)
	require.Len(t, grants, 1)
	require.Equal(t, team.ID, grants[0].OrgID)
	require.Equal(t, "viewer", grants[0].Role)
	require.NoError(t, iam.userUC.Delete(t.Context(), mappedUser.ID))
	// Two matches for the same organization count once. A third match can
	// add a second organization, without re-applying either on later login.
	saved["policy"] = body{"allowed_domains": []string{"example.test"}, "require_group": true, "allow_unverified_email": true,
		"group_mappings": []body{{"group": "Ops", "org_id": team.ID}, {"group": "Support", "org_id": team.ID}, {"group": "Support", "org_id": membership.OrgID}}}
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	groups := body{"groups": []string{"Ops", "Support", "Support"}, "email_verified": false}
	login("multi", "multi@outside.test", groups, 403)
	login("multi", "multi@example.test", body{"email_verified": false}, 403)
	login("multi", cfg.Admin.Email, groups, 409)
	multi := login("multi", "multi@example.test", groups, 200)
	require.Equal(t, "viewer", multi["role"])
	var multiUser model.User
	require.NoError(t, db.Where("email = ?", multi["email"]).First(&multiUser).Error)
	require.NoError(t, db.Where("user_id = ?", multiUser.ID).Find(&grants).Error)
	require.Len(t, grants, 2)
	require.ElementsMatch(t, []uint64{membership.OrgID, team.ID}, []uint64{grants[0].OrgID, grants[1].OrgID})
	for _, grant := range grants {
		require.Equal(t, model.MembershipRoleViewer, grant.Role)
	}
	call("DELETE", fmt.Sprintf("/v1/orgs/%d/members/%d", team.ID, multiUser.ID), admin.AccessToken, nil, nil, 204)
	login("multi", "multi@example.test", groups, 200)
	require.NoError(t, db.Where("user_id = ?", multiUser.ID).Find(&grants).Error)
	require.Len(t, grants, 1)
	require.Equal(t, membership.OrgID, grants[0].OrgID)
	require.NoError(t, iam.userUC.Delete(t.Context(), multiUser.ID))
	call("DELETE", fmt.Sprintf("/v1/orgs/%d", team.ID), admin.AccessToken, nil, nil, 204)
	// Matching both a valid target and a deleted one must not preview a
	// partial grant. Updates that omit policy inherit the deleted mapping.
	testBody, testCookie = begin(testStart, admin.AccessToken, "deleted-org", "deleted-org@example.test", groups)
	report, _ = call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "missing_organization", report["registration"])
	require.Empty(t, report["org_ids"])
	delete(saved, "policy")
	badUpdate, _ := call("POST", manage, admin.AccessToken, saved, nil, 400)
	require.Equal(t, "missing_organization", badUpdate["code"])
	login("deleted-org", "deleted-org@example.test", groups, 403)
	require.NoError(t, db.Model(&model.User{}).Where("email = ?", "deleted-org@example.test").Count(&count).Error)
	require.Zero(t, count)
	saved["policy"] = settings["policy"]
	// An incomplete, disabled draft can be tested and repaired before enabling it.
	saved["org_id"], saved["enabled"] = team.ID, false
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	testBody, testCookie = begin(testStart, admin.AccessToken, "preview-default", addr, nil)
	report, _ = call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "missing_organization", report["registration"])
	saved["enabled"] = true
	badUpdate, _ = call("POST", manage, admin.AccessToken, saved, nil, 400)
	require.Equal(t, "missing_organization", badUpdate["code"])
	saved["org_id"] = membership.OrgID
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	in, cookie = begin(start, "", "pending", addr, nil)
	saved["auto_register"] = false
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	call("POST", finish, "", in, cookie, 403)
	login("other", "other@example.test", nil, 403)
	call("POST", link, admin.AccessToken, body{"password": "wrong"}, nil, 403)
	in, cookie = begin(link, admin.AccessToken, "conflict", cfg.Admin.Email, nil)
	call("POST", finish, "", in, cookie, 400)
	call("POST", bound, otherAdmin.AccessToken, in, cookie, 400)
	preview, _ := call("POST", bound, admin.AccessToken, in, cookie, 200)
	require.Equal(t, "o***@example.test", preview["identity"])
	login("conflict", cfg.Admin.Email, nil, 403)
	const confirm = "/v1/me/identities/confirm"
	call("POST", confirm, viewer, in, cookie, 401)
	call("POST", confirm, otherAdmin.AccessToken, in, cookie, 400)
	// Rotation preserves the originating session, another login does not.
	admin, err = iam.userUC.Refresh(t.Context(), admin.RefreshToken)
	require.NoError(t, err)
	call("POST", confirm, admin.AccessToken, in, cookie, 204)
	call("POST", confirm, admin.AccessToken, in, cookie, 400)
	session = login("conflict", cfg.Admin.Email, nil, 200)
	require.Equal(t, "admin", session["role"])
	var owner model.User
	require.NoError(t, db.Where("email = ?", cfg.Admin.Email).First(&owner).Error)
	call("PUT", fmt.Sprintf("%s/%d", restrictions, owner.ID), admin.AccessToken, body{"required": true}, nil, 403)
	call("DELETE", "/v1/me/identities/1", admin.AccessToken, body{"password": cfg.Admin.Password}, nil, 204)
	_, err = iam.userUC.Refresh(t.Context(), session["refresh_token"].(string))
	require.Error(t, err)
	login("conflict", cfg.Admin.Email, nil, 403)
	saved["enabled"] = false
	saved, _ = call("POST", manage, admin.AccessToken, saved, nil, 200)
	call("POST", start, "", body{}, nil, 403)
	testBody, testCookie = begin(testStart, admin.AccessToken, "preview", addr, nil)
	report, _ = call("POST", testFinish, admin.AccessToken, testBody, testCookie, 200)
	require.Equal(t, "disabled", report["registration"])
	call("DELETE", fmt.Sprintf("/v1/orgs/%d", membership.OrgID), admin.AccessToken, nil, nil, 204)
	boot()
	check("")
	require.NoError(t, db.Model(&model.User{}).Count(&count).Error)
	require.Equal(t, int64(3), count)
	require.NoError(t, iam.userUC.Delete(t.Context(), user.ID))
	require.NoError(t, db.Model(&model.ExternalIdentity{}).Count(&count).Error)
	require.Zero(t, count)
	// A disabled provider can still have a pending administrator test.
	testBody, testCookie = begin(testStart, admin.AccessToken, "preview", addr, nil)
	rejected, _ = call("DELETE", providerPath, admin.AccessToken, version, nil, 409)
	require.Equal(t, "conflict", rejected["code"])
	current := body{"version": saved["version"]}
	call("DELETE", providerPath, admin.AccessToken, current, nil, 204)
	require.Equal(t, auditctx.ActionSettingDelete, event.Action)
	require.Equal(t, auditctx.ResourceSetting, event.ResourceType)
	require.Equal(t, "sso/1", event.ResourceID)
	require.Equal(t, auditctx.StatusSuccess, event.Status)
	call("POST", testFinish, admin.AccessToken, testBody, testCookie, 400)
	call("DELETE", providerPath, admin.AccessToken, current, nil, 404)
	remaining, _ := call("GET", manage, admin.AccessToken, nil, nil, 200)
	require.Empty(t, remaining["items"])
	settings["enabled"] = false
	recreated, _ := call("POST", manage, admin.AccessToken, settings, nil, 200)
	require.NotEqual(t, saved["id"], recreated["id"])
}
