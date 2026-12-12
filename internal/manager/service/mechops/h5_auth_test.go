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
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func newTestOAuth(t *testing.T, handler http.HandlerFunc, resolve func(context.Context, string) (bizmechops.H5Identity, bool)) (*WeComOAuth, *int64) {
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
	o.resolve = resolve
	return o, &tokenCalls
}

func okToken(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok-1","expires_in":7200}`))
}

func resolver(id uint64) func(context.Context, string) (bizmechops.H5Identity, bool) {
	return func(_ context.Context, wecomID string) (bizmechops.H5Identity, bool) {
		if wecomID != "zhangsan" {
			return bizmechops.H5Identity{}, false
		}
		return bizmechops.H5Identity{UserID: id, UserName: "张三"}, true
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
