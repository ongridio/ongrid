package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 企微 OAuth 适配器（T-24）
//
// 两步：access_token（缓存 2 小时、提前 5 分钟刷新）→ code 换 userid。
//
// 三条刻意的选择：
//
//  1. **token 缓存在进程内**，不是每个请求都去换：企微对 token 接口有频率限制
//     （同一 corp 每天有上限），一个 H5 登录高峰就能把额度打光。用一把 mutex
//     保证并发只换一次（singleflight 的够用版本 —— 一次登录风暴里，多换一次
//     的代价远小于引入一个依赖）。
//  2. **错误分流**：code 无效 → errs.ErrUnauthorized（401）；企微 5xx/超时 →
//     bizmechops.ErrH5Upstream（502）。都报 401 会让"企微挂了"看起来像
//     "每个人的 code 都过期了"，监控永远看不到真故障。
//  3. **企微 userid → 平台用户由 Resolve 注入**：企微的 userid 是字符串，
//     而平台用户是 uint64。这里不做"猜"（比如把数字当 ID），映射规则属于
//     组织目录的职责；解析不到就给 403 h5_identity_unmapped，而不是拿 0 当
//     用户继续往下走。
// ---------------------------------------------------------------------------

// wecomOAuth implements bizmechops.H5IdentityPort.
type WeComOAuth struct {
	corpID  string
	secret  string
	baseURL string
	client  *http.Client

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time

	// resolve maps a WeCom userid onto a platform user. nil = 无法映射（还没接
	// 组织目录），此时所有登录都返回 403 h5_identity_unmapped。
	resolve func(ctx context.Context, wecomUserID string) (bizmechops.H5Identity, bool)

	// now 注入，便于测试 token 过期。
	now func() time.Time
}

func NewWeComOAuth(cfg WeComSettings) *WeComOAuth {
	base := cfg.BaseURL
	if base == "" {
		base = "https://qyapi.weixin.qq.com"
	}
	return &WeComOAuth{
		corpID: cfg.CorpID, secret: cfg.Secret, baseURL: strings.TrimRight(base, "/"),
		client: &http.Client{Timeout: 10 * time.Second},
		now:    time.Now,
	}
}

type WeComSettings struct {
	CorpID, Secret, AgentID, BaseURL string
}

// ExchangeCode implements bizmechops.H5IdentityPort.
func (w *WeComOAuth) ExchangeCode(ctx context.Context, code string) (*bizmechops.H5Identity, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, fmt.Errorf("%w: code is required", errs.ErrUnauthorized)
	}
	token, err := w.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("access_token", token)
	q.Set("code", code)
	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		UserID  string `json:"userid"`
		OpenID  string `json:"openid"`
	}
	if err := w.getJSON(ctx, "/cgi-bin/auth/getuserinfo?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	// 40029 = code 无效；40014/42001 = token 无效（换一次再试一次就够了，
	// 这里直接当上游问题上报，避免无限重试打爆企微）。
	switch out.ErrCode {
	case 0:
	case 40029, 40163:
		return nil, fmt.Errorf("%w: invalid oauth code", errs.ErrUnauthorized)
	default:
		return nil, fmt.Errorf("%w: getuserinfo errcode=%d msg=%s", bizmechops.ErrH5Upstream, out.ErrCode, out.ErrMsg)
	}
	wecomID := out.UserID
	if wecomID == "" {
		wecomID = out.OpenID
	}
	if wecomID == "" {
		return nil, fmt.Errorf("%w: wecom returned no userid", errs.ErrUnauthorized)
	}
	if w.resolve == nil {
		return nil, fmt.Errorf("%w: no directory mapping for %s", errs.ErrForbidden, wecomID)
	}
	id, ok := w.resolve(ctx, wecomID)
	if !ok {
		return nil, fmt.Errorf("%w: wecom user %s has no platform account", errs.ErrForbidden, wecomID)
	}
	cp := id
	cp.WeComUserID = wecomID
	return &cp, nil
}

// accessToken returns a cached token, refreshing it when it is about to expire.
func (w *WeComOAuth) accessToken(ctx context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	// 提前 5 分钟刷新：token 有效期 7200 秒，卡在边界上会让一批请求同时失败。
	if w.token != "" && now.Before(w.tokenExpiry.Add(-5*time.Minute)) {
		return w.token, nil
	}
	q := url.Values{}
	q.Set("corpid", w.corpID)
	q.Set("corpsecret", w.secret)
	var out struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := w.getJSON(ctx, "/cgi-bin/gettoken?"+q.Encode(), &out); err != nil {
		return "", err
	}
	if out.ErrCode != 0 || out.AccessToken == "" {
		return "", fmt.Errorf("%w: gettoken errcode=%d msg=%s", bizmechops.ErrH5Upstream, out.ErrCode, out.ErrMsg)
	}
	ttl := out.ExpiresIn
	if ttl <= 0 {
		ttl = 7200
	}
	w.token = out.AccessToken
	w.tokenExpiry = now.Add(time.Duration(ttl) * time.Second)
	return w.token, nil
}

// getJSON performs one GET and decodes the body, classifying transport errors.
func (w *WeComOAuth) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", bizmechops.ErrH5Upstream, err)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", bizmechops.ErrH5Upstream, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: read body: %v", bizmechops.ErrH5Upstream, err)
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("%w: wecom returned %d", bizmechops.ErrH5Upstream, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: wecom returned %d", errs.ErrUnauthorized, resp.StatusCode)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("%w: decode body: %v", bizmechops.ErrH5Upstream, err)
	}
	return nil
}

// weComIdentityResolver maps WeCom userids onto platform users.
//
// 现在的实现只有一张显式的映射表（来自配置或未来接入的组织目录）。
// **刻意不实现"userid 是数字就用它当 ID"** —— 那会让"企微里有个叫 1001 的人"
// 直接拿到平台 1001 号用户的全部权限，是最好利用的越权口子。
func WeComIdentityResolver(byWeComID map[string]uint64, names map[string]string) func(context.Context, string) (bizmechops.H5Identity, bool) {
	return func(_ context.Context, wecomUserID string) (bizmechops.H5Identity, bool) {
		id, ok := byWeComID[strings.ToLower(strings.TrimSpace(wecomUserID))]
		if !ok || id == 0 {
			return bizmechops.H5Identity{}, false
		}
		return bizmechops.H5Identity{UserID: id, UserName: names[strings.ToLower(wecomUserID)]}, true
	}
}

// compile-time proof that the adapter satisfies the port.
var _ bizmechops.H5IdentityPort = (*WeComOAuth)(nil)

// SignerIssuer adapts the platform JWT signer to the H5 session port.
//
// 复用同一个签发器（团队裁决）：H5 拿到的是一枚普通 access token，只是
// role=mechops_field、TTL 8 小时（一个班次）。这样 H5 与 PC 走同一套验证，
// 不需要第二套密钥或第二套中间件逻辑。
type SignerIssuer struct {
	signer interface {
		SignWithTTL(c auth.Claims, ttl time.Duration) (string, error)
	}
}

// NewSignerIssuer wraps the platform signer.
func NewSignerIssuer(signer interface {
	SignWithTTL(c auth.Claims, ttl time.Duration) (string, error)
}) *SignerIssuer {
	return &SignerIssuer{signer: signer}
}

// IssueH5Token signs an 8h token carrying the field role.
func (s *SignerIssuer) IssueH5Token(_ context.Context, id *bizmechops.H5Identity, ttlSeconds int) (string, error) {
	if id == nil || id.UserID == 0 {
		return "", fmt.Errorf("%w: h5 identity is required", errs.ErrUnauthorized)
	}
	// Role 恒为 mechops_field：H5 会话不允许带 PC 角色进来，否则一个现场账号
	// 可以拿这枚 token 去调 PC 端点。
	return s.signer.SignWithTTL(auth.Claims{
		UserID: id.UserID,
		Email:  id.UserName,
		Role:   bizmechops.RoleField,
	}, time.Duration(ttlSeconds)*time.Second)
}

var _ bizmechops.H5SessionIssuerPort = (*SignerIssuer)(nil)
