package mechops

// ---------------------------------------------------------------------------
// T-24 企微 OAuth 适配器的验收（不需要真凭据：BaseURL 指向 httptest）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func newTestOAuth(t *testing.T, handler http.HandlerFunc, resolve H5IdentityResolver) (*WeComOAuth, *int64) {
	t.Helper()
	var tokenCalls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
			atomic.AddInt64(&tokenCalls, 1)
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	o := NewWeComOAuth(WeComSettings{CorpID: "corp", Secret: "s", AgentID: "1", BaseURL: srv.URL})
	o.WithResolver(resolve)
	return o, &tokenCalls
}

func okToken(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok-1","expires_in":7200}`))
}

func resolver(id uint64) H5IdentityResolver {
	return func(_ context.Context, wecomID string) (bizmechops.H5Identity, bool, error) {
		if wecomID != "zhangsan" {
			return bizmechops.H5Identity{}, false, nil
		}
		return bizmechops.H5Identity{UserID: id, UserName: "张三"}, true, nil
	}
}

// 验收：access_token 有缓存 —— 连续两次 ExchangeCode 只打一次 gettoken。
func TestWeComTokenIsCachedAcrossExchanges(t *testing.T) {
	o, tokenCalls := newTestOAuth(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
			okToken(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"userid":"zhangsan"}`))
	}, resolver(42))

	for i := 0; i < 2; i++ {
		id, err := o.ExchangeCode(context.Background(), "code-1")
		if err != nil {
			t.Fatalf("exchange %d: %v", i+1, err)
		}
		if id.UserID != 42 || id.UserName != "张三" || id.WeComUserID != "zhangsan" {
			t.Fatalf("identity = %+v", id)
		}
	}
	if got := atomic.LoadInt64(tokenCalls); got != 1 {
		t.Fatalf("gettoken 调了 %d 次, want 1（token 必须缓存）", got)
	}
}

// token 过期后必须重新换一次。
func TestWeComTokenRefreshesAfterExpiry(t *testing.T) {
	o, tokenCalls := newTestOAuth(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
			okToken(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"userid":"zhangsan"}`))
	}, resolver(42))

	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return now }
	if _, err := o.ExchangeCode(context.Background(), "c1"); err != nil {
		t.Fatalf("exchange 1: %v", err)
	}
	now = now.Add(3 * time.Hour) // 超过 2 小时有效期
	if _, err := o.ExchangeCode(context.Background(), "c2"); err != nil {
		t.Fatalf("exchange 2: %v", err)
	}
	if got := atomic.LoadInt64(tokenCalls); got != 2 {
		t.Fatalf("gettoken 调了 %d 次, want 2（过期后必须刷新）", got)
	}
}

// 验收：code 无效 → 401；企微 5xx → 502（两类错误必须分得开）。
func TestWeComErrorClassification(t *testing.T) {
	t.Run("invalid_code_is_unauthorized", func(t *testing.T) {
		o, _ := newTestOAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
				okToken(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"errcode":40029,"errmsg":"invalid code"}`))
		}, resolver(42))
		_, err := o.ExchangeCode(context.Background(), "bad")
		if !errors.Is(err, errs.ErrUnauthorized) {
			t.Fatalf("err = %v, want errs.ErrUnauthorized（401）", err)
		}
	})

	t.Run("upstream_5xx_is_bad_gateway", func(t *testing.T) {
		o, _ := newTestOAuth(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}, resolver(42))
		_, err := o.ExchangeCode(context.Background(), "c")
		if !errors.Is(err, bizmechops.ErrH5Upstream) {
			t.Fatalf("err = %v, want ErrH5Upstream（502）", err)
		}
		if errors.Is(err, errs.ErrUnauthorized) {
			t.Fatal("企微 5xx 被报成了 401 —— 监控会看不到真故障")
		}
	})

	t.Run("unmapped_user_is_forbidden", func(t *testing.T) {
		o, _ := newTestOAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
				okToken(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"userid":"lisi"}`))
		}, resolver(42))
		_, err := o.ExchangeCode(context.Background(), "c")
		if !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want errs.ErrForbidden（h5_identity_unmapped）", err)
		}
		if !errors.Is(err, bizmechops.ErrH5IdentityUnmapped) {
			t.Fatalf("err = %v, want 同时命中 ErrH5IdentityUnmapped（HTTP 层据此给专用 code）", err)
		}
	})

	t.Run("nil_resolver_never_guesses", func(t *testing.T) {
		o, _ := newTestOAuth(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
				okToken(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"userid":"1001"}`))
		}, nil)
		// 企微 userid 恰好是数字也不能直接当平台用户 ID 用（最好利用的越权口子）。
		if _, err := o.ExchangeCode(context.Background(), "c"); !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden", err)
		}
	})
}

// ---------------------------------------------------------------------------
// DT-C-03：注入 resolver 后的 ExchangeCode（"配了企微就能登录"）
//
// 这一组是 DT-C-03 的回归锁：缺陷的形态是"resolve 恒 nil → 配了企微也 100% 403"，
// 所以断言必须落在**注入真 resolver 之后能拿到身份**，而不是只断言"注入后不 403"。
// ---------------------------------------------------------------------------

// fakeDirectory 是 bizmechops.H5IdentityDirectory 的替身（数据源在 store，
// 这里只验"resolver 怎么用它"）。
type fakeDirectory struct {
	byKey map[string]bizmechops.H5Identity
	err   error
	asked []string
}

func (d *fakeDirectory) H5IdentityByWeComUserID(_ context.Context, wecomUserID string) (bizmechops.H5Identity, bool, error) {
	d.asked = append(d.asked, wecomUserID)
	if d.err != nil {
		return bizmechops.H5Identity{}, false, d.err
	}
	id, ok := d.byKey[wecomUserID]
	if !ok {
		return bizmechops.H5Identity{}, false, nil
	}
	return id, true, nil
}

// wecomServer 把 getuserinfo 固定回一个企微 userid，省掉每条用例重复写 handler。
func wecomServer(userID string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/gettoken") {
			okToken(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"userid":"` + userID + `"}`))
	}
}

// TestDirectoryResolverExchangeCodeSucceeds：注入目录后 ExchangeCode 拿到平台身份。
func TestDirectoryResolverExchangeCodeSucceeds(t *testing.T) {
	dir := &fakeDirectory{byKey: map[string]bizmechops.H5Identity{
		// 目录按归一化后的键存（store 侧同一条口径）。
		"zhangsan": {UserID: 4242, UserName: "张三"},
	}}
	o, _ := newTestOAuth(t, wecomServer("ZhangSan"), DirectoryResolver(dir))

	id, err := o.ExchangeCode(context.Background(), "code-1")
	if err != nil {
		t.Fatalf("ExchangeCode: %v（DT-C-03 的形态就是这里恒 403）", err)
	}
	if id.UserID != 4242 || id.UserName != "张三" {
		t.Fatalf("identity = %+v, want UserID=4242 UserName=张三", id)
	}
	// WeComUserID 留企微原文（审计与排查用），不是归一化后的值。
	if id.WeComUserID != "ZhangSan" {
		t.Fatalf("WeComUserID = %q, want 企微原文 ZhangSan", id.WeComUserID)
	}
	// resolver 必须把 userid 归一化后再查目录（否则 SQLite 上大小写敏感会查不到）。
	if len(dir.asked) != 1 || dir.asked[0] != "zhangsan" {
		t.Fatalf("目录收到的 key = %v, want [zhangsan]", dir.asked)
	}
}

// TestDirectoryResolverUnmappedStaysForbidden：目录里没有这个人 → 仍然 403（不放水）。
func TestDirectoryResolverUnmappedStaysForbidden(t *testing.T) {
	dir := &fakeDirectory{byKey: map[string]bizmechops.H5Identity{
		"zhangsan": {UserID: 4242, UserName: "张三"},
	}}
	o, _ := newTestOAuth(t, wecomServer("lisi"), DirectoryResolver(dir))

	if _, err := o.ExchangeCode(context.Background(), "code-1"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want errs.ErrForbidden（h5_identity_unmapped）", err)
	} else if !errors.Is(err, bizmechops.ErrH5IdentityUnmapped) {
		t.Fatalf("err = %v, want 同时命中 ErrH5IdentityUnmapped", err)
	}
}

// TestDirectoryResolverNilIsFailClosed：目录没装配 → 恒 403，不退回"猜一个用户"。
func TestDirectoryResolverNilIsFailClosed(t *testing.T) {
	if DirectoryResolver(nil) != nil {
		t.Fatal("DirectoryResolver(nil) 必须返回 nil（fail-closed），不能造出一个永远成功的 resolver")
	}
	o, _ := newTestOAuth(t, wecomServer("zhangsan"), nil)
	if _, err := o.ExchangeCode(context.Background(), "code-1"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want errs.ErrForbidden", err)
	} else if !errors.Is(err, bizmechops.ErrH5IdentityUnmapped) {
		t.Fatalf("err = %v, want 同时命中 ErrH5IdentityUnmapped（无目录映射）", err)
	}
	// WithResolver 传 nil 也是同一个状态（可用来"拆掉映射"）。
	o.WithResolver(DirectoryResolver(&fakeDirectory{}))
	o.WithResolver(nil)
	if _, err := o.ExchangeCode(context.Background(), "code-1"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("err = %v, want errs.ErrForbidden（WithResolver(nil) 后必须回到 fail-closed）", err)
	} else if !errors.Is(err, bizmechops.ErrH5IdentityUnmapped) {
		t.Fatalf("err = %v, want 同时命中 ErrH5IdentityUnmapped", err)
	}
}

// TestDirectoryLookupErrorIsNotReportedAsForbidden
//
// 目录查不了（数据库挂了 / userid 重复绑定）**不是**"你没有账号"：把它报成 403
// 会让现场技师去找管理员开账号，而真正该做的是看数据库。
func TestDirectoryLookupErrorIsNotReportedAsForbidden(t *testing.T) {
	boom := errors.New("db is down")
	o, _ := newTestOAuth(t, wecomServer("zhangsan"),
		DirectoryResolver(&fakeDirectory{err: boom}))

	_, err := o.ExchangeCode(context.Background(), "code-1")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want 原样上抛的 %v", err, boom)
	}
	if errors.Is(err, errs.ErrForbidden) || errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("目录故障被报成了 403/401（%v）—— 会让人去申请权限而不是看数据库", err)
	}
}

// TestStaticMapResolverStillWorks：静态表版本（离线/无库场景）保持可用，且同样归一化。
func TestStaticMapResolverStillWorks(t *testing.T) {
	r := WeComIdentityResolver(map[string]uint64{"zhangsan": 77}, map[string]string{"zhangsan": "张三"})
	o, _ := newTestOAuth(t, wecomServer("ZHANGSAN"), r)
	id, err := o.ExchangeCode(context.Background(), "c")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if id.UserID != 77 || id.UserName != "张三" {
		t.Fatalf("identity = %+v, want 77/张三", id)
	}
	if _, ok, err := r(context.Background(), "  "); ok || err != nil {
		t.Fatalf("空 userid 必须不映射（ok=%v err=%v）", ok, err)
	}
}

// TestSignerIssuerCarriesDeviceID：DT-C-07 终端绑定 —— 会话签发器把 DeviceID
// 写进 JWT claim，a​uth 中间件才能在后续请求里比对请求头。
func TestSignerIssuerCarriesDeviceID(t *testing.T) {
	signer := auth.NewSigner("test-secret-0123456789", time.Hour, 24*time.Hour)
	issuer := NewSignerIssuer(signer)
	tok, err := issuer.IssueH5Token(context.Background(), &bizmechops.H5Identity{
		UserID: 7, UserName: "张三", DeviceID: "device-001",
	}, 3600)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	// VerifyAccess（上游把 Verify 拆成 VerifyAccess/VerifyTicket/VerifyRefresh，
	// 按 `use` 声明分流）：H5 令牌必须是 access —— 用 SignWithTTL 签会变成
	// ticket，这里就校验不过。该 signer 没挂 session store，所以不查会话。
	claims, err := signer.VerifyAccess(context.Background(), tok)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Use != "access" {
		t.Fatalf("token_use = %q, want access（H5 会话是 access 语义）", claims.Use)
	}
	if claims.DeviceID != "device-001" {
		t.Fatalf("claims.DeviceID = %q, want device-001", claims.DeviceID)
	}
	if claims.Role != bizmechops.RoleField {
		t.Fatalf("role = %q, want %q", claims.Role, bizmechops.RoleField)
	}
}
