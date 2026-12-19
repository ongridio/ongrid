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
//  3. **企微 userid → 平台用户由 Resolve 注入**（DT-C-03 前是恒 nil，等于
//     "配了企微也 100% 403"）：企微的 userid 是字符串，而平台用户是 uint64，
//     这里不做"猜"（比如把数字当 ID），映射规则属于身份的职责 —— 现在的来源是
//     `mechops_technicians.wecom_user_id`（DirectoryResolver，运维入口是
//     POST/PATCH /v1/mechops/technicians）。解析不到就给 403 h5_identity_unmapped，
//     而不是拿 0 当用户继续往下走。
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

	// resolve maps a WeCom userid onto a platform user. nil = 无法映射（目录未装配），
	// 此时所有登录都返回 403 h5_identity_unmapped —— 这是 fail-closed，不是兜底。
	//
	// 生产值由 WithResolver 注入（bootstrap_mechops.go 的 H5 段）：它来自
	// `mechops_technicians.wecom_user_id`（见 bizmechops.H5IdentityDirectory）。
	resolve H5IdentityResolver

	// now 注入，便于测试 token 过期。
	now func() time.Time
}

// H5IdentityResolver is the one shape every resolver has to satisfy.
//
// 三个返回值的分工（DT-C-03 定死，别把第三项塞进第二项）：
//
//	(id, true, nil)   → 映射成功，签发这个身份
//	(零值, false, nil) → 企微这个人没有平台账号 → 403 h5_identity_unmapped
//	(零值, false, err) → **查不了**（数据库挂了 / 重复绑定）→ 原样上抛（5xx 家族）
//
// 第三项存在的理由：把"查不了"折叠成"没账号"会让现场技师收到"请找管理员开账号"，
// 而真正该做的是看数据库 —— 与 h5_uc.go 里 ErrH5Upstream 的分流同一条纪律。
type H5IdentityResolver func(ctx context.Context, wecomUserID string) (bizmechops.H5Identity, bool, error)

// WithResolver 注入"企微 userid → 平台用户"的映射。
//
// 传 nil = 清除映射（回到 fail-closed 的 403）。返回 *WeComOAuth 以便链式构造：
//
//	wecom := NewWeComOAuth(cfg).WithResolver(DirectoryResolver(repo))
func (w *WeComOAuth) WithResolver(fn H5IdentityResolver) *WeComOAuth {
	if w == nil {
		return w
	}
	w.resolve = fn
	return w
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
		return nil, fmt.Errorf("%w: %w: no directory mapping for %s",
			errs.ErrForbidden, bizmechops.ErrH5IdentityUnmapped, wecomID)
	}
	id, ok, err := w.resolve(ctx, wecomID)
	if err != nil {
		// 查不了 ≠ 没账号：原样上抛，让 HTTP 层按 5xx 家族处理（不要让运维去查
		// "这个人为什么没账号"）。真实原因写在 error 里，日志/响应都看得到。
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %w: wecom user %s has no platform account",
			errs.ErrForbidden, bizmechops.ErrH5IdentityUnmapped, wecomID)
	}
	cp := id
	// WeComUserID 留原文（不归一化）：它只用于审计与排查，不是匹配键。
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

// WeComIdentityResolver maps WeCom userids onto platform users from an explicit
// in-memory table.
//
// 这个版本保留给"离线/无库"场景与测试：它是一张显式的 map，**没有任何推断**
// （"userid 是数字就用它当 ID" 那条路刻意不存在 —— 那会让"企微里有个叫 1001
// 的人"直接拿到平台 1001 号用户的全部权限，是最好利用的越权口子）。
//
// 生产走的是 DirectoryResolver（数据源是 mechops_technicians.wecom_user_id）。
func WeComIdentityResolver(byWeComID map[string]uint64, names map[string]string) H5IdentityResolver {
	return func(_ context.Context, wecomUserID string) (bizmechops.H5Identity, bool, error) {
		key := bizmechops.NormalizeWeComUserID(wecomUserID)
		id, ok := byWeComID[key]
		if !ok || id == 0 {
			return bizmechops.H5Identity{}, false, nil
		}
		return bizmechops.H5Identity{UserID: id, UserName: names[key]}, true, nil
	}
}

// DirectoryResolver 把身份目录（bizmechops.H5IdentityDirectory）接成一个 resolver。
//
// DT-C-03 的落点：bootstrap 在 `cfg.WeCom.H5Enabled()` 分支里把它装进 WeComOAuth，
// 数据源是 `mechops_technicians.wecom_user_id`（运维入口：POST / PATCH /technicians）。
//
// 目录为 nil 时返回 nil（= 保持 fail-closed 的 403 h5_identity_unmapped）：**不**回退
// 到"userid 即用户 ID"那种兜底。
func DirectoryResolver(dir bizmechops.H5IdentityDirectory) H5IdentityResolver {
	if dir == nil {
		return nil
	}
	return func(ctx context.Context, wecomUserID string) (bizmechops.H5Identity, bool, error) {
		key := bizmechops.NormalizeWeComUserID(wecomUserID)
		if key == "" {
			return bizmechops.H5Identity{}, false, nil
		}
		return dir.H5IdentityByWeComUserID(ctx, key)
	}
}

// compile-time proof that the adapter satisfies the port.
var _ bizmechops.H5IdentityPort = (*WeComOAuth)(nil)

// SignerIssuer adapts the platform JWT signer to the H5 session port.
//
// 复用同一个签发器（团队裁决）：H5 拿到的是一枚普通 access token，只是
// role=mechops_field、TTL 8 小时（一个班次）。这样 H5 与 PC 走同一套验证，
// 不需要第二套密钥或第二套中间件逻辑。
//
// ⚠️ 用 `SignAccessWithTTL` 而不是 `SignWithTTL`：上游 `db537932` 起
// `SignWithTTL` 签的是 `use="ticket"`（内部反代跳转用），而中间件按
// `VerifyAccess` 校验、只认 `use=="access"` —— 用 SignWithTTL 签出来的 H5 令牌
// 会被判 `invalid token`（合并 upstream 时实测过）。
type SignerIssuer struct {
	signer interface {
		SignAccessWithTTL(c auth.Claims, ttl time.Duration) (string, error)
	}
}

// NewSignerIssuer wraps the platform signer.
func NewSignerIssuer(signer interface {
	SignAccessWithTTL(c auth.Claims, ttl time.Duration) (string, error)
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
	return s.signer.SignAccessWithTTL(auth.Claims{
		UserID:   id.UserID,
		Email:    id.UserName,
		Role:     bizmechops.RoleField,
		DeviceID: id.DeviceID,
	}, time.Duration(ttlSeconds)*time.Second)
}

var _ bizmechops.H5SessionIssuerPort = (*SignerIssuer)(nil)
