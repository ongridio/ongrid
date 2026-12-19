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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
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
	// H5 会话令牌是 access 语义（用 SignWithTTL 签出来的是 ticket，会被
	// 中间件的 VerifyAccess 判 invalid token）。
	token, err := signer.SignAccessWithTTL(auth.Claims{UserID: 1, Role: "admin", IsSuperuser: true}, time.Hour)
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

// ---------------------------------------------------------------------------
// PRD-001 §2.6.2：`GET /fa/availability` 的五个新字段（JSON 层）
//
// 纯函数在 biz 层已经逐条钉住（sa_uc_test.go 的表驱动用例）。这里只回答一个
// 只有 HTTP 层能回答的问题：**这些字段真的出现在响应里、名字对、平铺在同级、
// 且既有字段一个都没改**。
//
// 「平铺在同级」值得单独断言：设计 §4 的跨文件约定写的是"JSON 平铺与既有字段
// 同级"，而把它们塞进一个 `extra: {...}` 或 `trust: {...}` 里在 Go 侧照样能
// 编译、测试也能过 —— 只有读 JSON 才能发现。
// ---------------------------------------------------------------------------

// faAvailRepo 是最小的 FA 仓储替身（只实现 availability 用到的两个读法）。
type faAvailRepo struct {
	biz.FaRepo
	fa *mechops.FunctionalAsset
}

func (f *faAvailRepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if f.fa != nil && f.fa.ID == id {
		return f.fa, nil
	}
	return nil, fmt.Errorf("%w: fa", errs.ErrNotFound)
}

func (f *faAvailRepo) ListFAs(_ context.Context, _ biz.FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	if f.fa == nil {
		return nil, 0, nil
	}
	return []*mechops.FunctionalAsset{f.fa}, 1, nil
}

// faAvailHistory 是 FA 状态流水的替身，语义与真实实现一致（窗口前最后一条 +
// 窗口内全部）—— 替身比实现宽松会掩盖拼接错误。
type faAvailHistory struct {
	biz.FAStateHistoryRepo
	rows []*mechops.FaStateHistory
}

func (f *faAvailHistory) ListFAStateHistoryWindow(
	_ context.Context, faID uint64, from, to time.Time,
) ([]*mechops.FaStateHistory, error) {
	out := make([]*mechops.FaStateHistory, 0, len(f.rows))
	var prev *mechops.FaStateHistory
	for _, r := range f.rows {
		if r.FunctionalAssetID != faID {
			continue
		}
		if !r.OccurredAt.After(from) {
			if prev == nil || r.OccurredAt.After(prev.OccurredAt) {
				prev = r
			}
			continue
		}
		if !r.OccurredAt.After(to) {
			out = append(out, r)
		}
	}
	if prev != nil {
		out = append([]*mechops.FaStateHistory{prev}, out...)
	}
	return out, nil
}

func faAvailabilityRouter(t *testing.T, rows []*mechops.FaStateHistory) chi.Router {
	t.Helper()
	const faID = uint64(7)
	fa := &mechops.FunctionalAsset{
		ID: faID, FaCode: "FA-TUNNEL-01", FaType: "tunnel", Pattern: "group",
		SiteCode: "HF-K12", SectionCode: "G3", Dom: "dom:1", State: mechops.FaStateNormal,
	}
	for _, r := range rows {
		r.FunctionalAssetID = faID
	}
	domain := biz.New(biz.Options{
		FA:             &faAvailRepo{fa: fa},
		FAStateHistory: &faAvailHistory{rows: rows},
	})
	h := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	r := chi.NewRouter()
	// AuditMiddleware 顺带装上 tenant 槽（withLabelRole 只往槽里写）—— 少了它
	// svc.Scope 拿不到 tenant，所有请求都是 401（与 newLabelServer 同一套装配）。
	r.Use(auditmw.AuditMiddleware(audit.New(&auditRowRecorder{}, nil)))
	r.Use(withLabelRole("admin"))
	h.Register(r)
	return r
}

func TestFAAvailabilityCarriesTrustAndImpactFields(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 720h 窗口：642h normal、72h degraded、6h down（与 biz 的月度算例同一份数据）。
	rows := []*mechops.FaStateHistory{
		{ToState: mechops.FaStateNormal, OccurredAt: base},
		{ToState: mechops.FaStateDegraded, OccurredAt: base.Add(100 * time.Hour)},
		{ToState: mechops.FaStateDown, OccurredAt: base.Add(172 * time.Hour)},
		{ToState: mechops.FaStateNormal, OccurredAt: base.Add(178 * time.Hour)},
	}
	r := faAvailabilityRouter(t, rows)

	req := httptest.NewRequest(http.MethodGet,
		"/v1/mechops/fa/availability?fa_id=7&from=2026-12-01T00:00:00Z&to=2026-12-31T00:00:00Z", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %.300s), want 200", rec.Code, rec.Body.String())
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// 顶层三个汇总字段。
	for _, key := range []string{"data_trust_pct", "should_know_seconds", "impact_minutes"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("顶层缺 %q（§2.6.2 的汇总字段）", key)
		}
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw["items"], &items); err != nil {
		t.Fatalf("decode items: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	// 五个新字段必须**平铺**在 item 同级，与 availability_pct / counted_seconds 并列。
	for _, key := range []string{
		"data_trust_pct", "impact_minutes", "down_minutes", "degraded_minutes", "should_know_seconds",
	} {
		if _, ok := items[0][key]; !ok {
			t.Fatalf("item 缺 %q（必须是同级平铺字段，不能塞进子对象）", key)
		}
	}
	for _, key := range []string{"availability_pct", "counted_seconds", "state_seconds", "fa_code"} {
		if _, ok := items[0][key]; !ok {
			t.Fatalf("既有字段 %q 丢了（本轮只加不改）", key)
		}
	}

	var one biz.FAAvailability
	itemJSON, err := json.Marshal(items[0])
	if err != nil {
		t.Fatalf("re-marshal item: %v", err)
	}
	if err := json.Unmarshal(itemJSON, &one); err != nil {
		t.Fatalf("decode item: %v", err)
	}
	// 既有口径不改：整窗 720h 都在分母里（检修才剔）。
	if one.CountedSec != 720*3600 {
		t.Fatalf("counted_seconds = %v, want %v", one.CountedSec, 720*3600)
	}
	// 应知秒与 counted 恒等（同一个分母的两个名字）。
	if one.ShouldKnowSeconds != one.CountedSec {
		t.Fatalf("should_know_seconds %v != counted_seconds %v", one.ShouldKnowSeconds, one.CountedSec)
	}
	// 这份数据没有 unknown ⇒ 可信度 100%。
	if one.DataTrustPct == nil || *one.DataTrustPct != 100 {
		t.Fatalf("data_trust_pct = %v, want 100（无 unknown）", one.DataTrustPct)
	}
	// 影响分钟 = 6h×60 + 72h×30 = 2520。
	if one.ImpactMinutes != 2520 {
		t.Fatalf("impact_minutes = %v, want 2520", one.ImpactMinutes)
	}
	if one.DownMinutes != 360 || one.DegradedMinutes != 4320 {
		t.Fatalf("down/degraded minutes = %v/%v, want 360/4320", one.DownMinutes, one.DegradedMinutes)
	}
	// SA 由 impact 可复算（FR-105 的 ≤0.1pp）：1 − 2520/(720×60) = 94.17。
	recomputed := 100 - one.ImpactMinutes/(one.ShouldKnowSeconds/60)*100
	if one.AvailabilityPct == nil || *one.AvailabilityPct != 94.17 {
		t.Fatalf("availability_pct = %v, want 94.17", one.AvailabilityPct)
	}
	if diff := recomputed - *one.AvailabilityPct; diff > 0.1 || diff < -0.1 {
		t.Fatalf("由 impact 复算 SA = %v，与 availability_pct %v 差 %v（要求 ≤0.1pp）",
			recomputed, *one.AvailabilityPct, diff)
	}
	// 顶层汇总（单条模式下等于那一条的值）。
	var rep biz.FaSaReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if rep.DataTrustPct == nil || *rep.DataTrustPct != 100 {
		t.Fatalf("顶层 data_trust_pct = %v, want 100", rep.DataTrustPct)
	}
	if rep.ImpactMinutes != 2520 || rep.ShouldKnowSeconds != 720*3600 {
		t.Fatalf("顶层 impact/should_know = %v/%v, want 2520/%v",
			rep.ImpactMinutes, rep.ShouldKnowSeconds, 720*3600)
	}
}

// TestFAAvailabilityTrustIsNullWhenWindowIsAllMaintenance：整窗检修 ⇒
// data_trust_pct 是 **null**（不是 0），与同响应的 availability_pct 一致。
//
// 这一条只能读 JSON 才能测：Go 侧 nil 指针 marshal 成 null，而如果实现写成
// "0 也序列化成 null"（omitempty）或"null 变成 0"，类型断言看不出来。
func TestFAAvailabilityTrustIsNullWhenWindowIsAllMaintenance(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	r := faAvailabilityRouter(t, []*mechops.FaStateHistory{
		{ToState: mechops.FaStateMaintenance, OccurredAt: base},
	})
	req := httptest.NewRequest(http.MethodGet,
		"/v1/mechops/fa/availability?fa_id=7&from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body %.300s), want 200", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(raw["data_trust_pct"]) != "null" {
		t.Fatalf("顶层 data_trust_pct = %s, want null（整窗检修 = 没有可算的时间）", raw["data_trust_pct"])
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw["items"], &items); err != nil {
		t.Fatalf("decode items: %v", err)
	}
	if string(items[0]["data_trust_pct"]) != "null" {
		t.Fatalf("item data_trust_pct = %s, want null", items[0]["data_trust_pct"])
	}
	if string(items[0]["availability_pct"]) != "null" {
		t.Fatalf("item availability_pct = %s, want null（既有约定不变）", items[0]["availability_pct"])
	}
}
