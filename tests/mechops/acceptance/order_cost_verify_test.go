package acceptance

// ---------------------------------------------------------------------------
// T-30 独立验证（QA）：真实 SQLite + 真实 store + 真实 biz + 真实 chi 路由
//
// 为什么另起一套栈：工程师的用例各层各用一份 fake（biz 用 fakeOrderRepo /
// fakeSettings，server 用 routeCostOrders），缝从来没有被同时穿过。本文件把
// **真实 setting.Service（含缓存）+ 真实 store.Repo + 真实 biz + 真实 HTTP**
// 串起来，专门走那几条缝。
//
// 六组断言（对应主理人给的六件事）：
//
//	① 「可复算」：把 settings 端口换成永远报错的实现，详情页的金额一个分都不变，
//	   且 GET 期间对 settings 的读取次数为 0；改费率（真实 PUT）只影响新单
//	② NULL ≠ 0：三张单 → avg 分母 = 2、下界分母 = 3，金额级可区分；cancelled 不进
//	③ SLA 与 T-29 同源：incident 单 due-minutes == fault_started_at（精确到秒）；
//	   手工单 due 为 NULL 且 unknown/source_missing；改级别时限只影响新单
//	④ 超时升级幂等：6 格矩阵，**第 3 格（推回 processing 后不二次升级）**
//	⑤ 成本列不被状态流转覆盖（store 层另有一份 raw SQL 版本）
//	⑥ 费率"未配置"（409 + details）与"读失败"（500）必须分开；关单不受阻
// ---------------------------------------------------------------------------

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	auditbiz "github.com/ongridio/ongrid/internal/manager/biz/audit"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	bizsetting "github.com/ongridio/ongrid/internal/manager/biz/setting"
	auditstore "github.com/ongridio/ongrid/internal/manager/data/audit/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	settingstore "github.com/ongridio/ongrid/internal/manager/data/setting/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	settingserver "github.com/ongridio/ongrid/internal/manager/server/setting"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// 可脚本化的 settings 端口
// ---------------------------------------------------------------------------

// errVerifySettingsDown 模拟"数据库读不了"（不是"没有这一行"）。
var errVerifySettingsDown = errors.New("verify: settings store unavailable")

// verifySettingsPort 是"真实 setting.Service + 可注入故障 + 读次数计数"的适配器。
//
// 它同时是两件事的判据：
//   - 把 err 设上 → 一切"复算偷偷读 settings"的实现都会立刻露出来（不是变慢，
//     而是 500 或数字变化）
//   - calls 计数 → "复算一次都不读"是可数的断言，而不是注释里的承诺
type verifySettingsPort struct {
	mu    sync.Mutex
	inner bizmechops.SettingsPort
	err   error
	calls int
}

func (p *verifySettingsPort) Get(ctx context.Context, category, key string) (string, bool, error) {
	p.mu.Lock()
	p.calls++
	err := p.err
	p.mu.Unlock()
	if err != nil {
		return "", false, err
	}
	return p.inner.Get(ctx, category, key)
}

// Set 是 T-52 给 SettingsPort 加的写侧。**不计入 calls**：这个替身的全部
// 断言都是"复算不读 settings"，把写也计进读次数会让那条计数失真。
func (p *verifySettingsPort) Set(ctx context.Context, category, key, value string, sensitive bool) error {
	return p.inner.Set(ctx, category, key, value, sensitive)
}

// Calls 返回累计读取次数（含失败的那些）。
func (p *verifySettingsPort) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Fail 打开/关闭"数据库读不了"的故障注入。
func (p *verifySettingsPort) Fail(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.err = errVerifySettingsDown
		return
	}
	p.err = nil
}

// settingServicePort 是 biz/setting.Service → bizmechops.SettingsPort 的适配
// （与 cmd/ongrid 的 settingsAdapter 同形；那边在 package main，导不进来）。
type settingServicePort struct {
	svc *bizsetting.Service
}

func (a settingServicePort) Get(ctx context.Context, category, key string) (string, bool, error) {
	return a.svc.Get(ctx, category, key)
}

// Set 是 T-52 给 SettingsPort 加的写侧。这里如实转发（而不是 panic）：本文件
// 的断言全都关于"复算不读 settings"，没有任何一条会走写路径；实现它只是为了
// 让这个替身继续满足端口。
func (a settingServicePort) Set(ctx context.Context, category, key, value string, sensitive bool) error {
	return a.svc.Set(ctx, category, key, value, sensitive)
}

// ---------------------------------------------------------------------------
// 全套栈
// ---------------------------------------------------------------------------

type verifyStack struct {
	tb       testing.TB
	DB       *gorm.DB
	DS       *fixtures.Dataset
	Repo     *mechopsdata.Repo
	Domain   *bizmechops.Service
	Settings *bizsetting.Service
	Port     *verifySettingsPort
	Server   *httptest.Server
}

// newVerifyStack 装配"路由 → service → biz → store → SQLite"的完整链路，
// 只把 IAM 换成脚本化的域集合（与既有 acceptance 栈同一取舍）。
func newVerifyStack(tb testing.TB) *verifyStack {
	tb.Helper()

	db, ds := fixtures.SeededDBWith(tb, fixtures.DefaultOptions())
	if err := settingstore.Migrate(db); err != nil {
		tb.Fatalf("setting store Migrate: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	repo := mechopsdata.New(db)
	settings := bizsetting.New(settingstore.NewRepo(db), log)
	port := &verifySettingsPort{inner: settingServicePort{svc: settings}}
	iam := fixtures.NewFakeIAM()

	domain := bizmechops.New(bizmechops.Options{
		Config:    bizmechops.Config{Enabled: true, SeedCatalogs: true},
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		Contracts: repo,
		FA:        repo,
		Ledger:    repo,
		Audit:     repo,
		Labels:    repo,
		IAM:       iam,
		// 这是本文件的核心：成本用例读的就是这个端口，换成真/坏都靠它。
		Settings: port,
		Log:      log,
	})
	svc := mechopssvc.New(domain, iam)
	auditUC := auditbiz.New(auditstore.New(db), log)

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(auditUC))
	router.Use(verifyIdentityMiddleware)
	mechopsserver.New(svc).Register(router)
	// 费率配置的真实入口：运维就是用它改 mechops_cost/*。
	settingserver.NewHandler(settings, nil).Register(router)

	s := &verifyStack{
		tb: tb, DB: db, DS: ds, Repo: repo, Domain: domain,
		Settings: settings, Port: port,
	}
	s.Server = httptest.NewServer(router)
	tb.Cleanup(s.Server.Close)
	return s
}

// verifyIdentityMiddleware 把脚本化身份塞进 context（与 harness_test.go 的
// identityMiddleware 等价，但本文件不依赖那套 harness 的装配）。
func verifyIdentityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t, ok := tenantFor(r.Header.Get(callerSelector)); ok {
			tenantctx.SetOnSlot(r.Context(), t)
			r = r.WithContext(tenantctx.With(r.Context(), t))
		}
		next.ServeHTTP(w, r)
	})
}

// do 发一次真实 HTTP 请求。
func (s *verifyStack) do(method, path string, body any, as caller) response {
	s.tb.Helper()
	raw := marshalBody(s.tb, body)
	var reader io.Reader
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.Server.URL+path, reader)
	if err != nil {
		s.tb.Fatalf("new request: %v", err)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if as.Name != "" {
		req.Header.Set(callerSelector, as.Name)
	}
	resp, err := s.Server.Client().Do(req)
	if err != nil {
		s.tb.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		s.tb.Fatalf("read body: %v", err)
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: buf}
}

// verifyDetail 是 GET /orders/{id} 里本文件要断言的三段。
type verifyDetail struct {
	Order mechops.WorkOrder    `json:"order"`
	Cost  *bizmechops.CostView `json:"cost"`
	SLA   *bizmechops.SLAView  `json:"sla"`
}

// verifyErrorBody 是错误响应体（带 details）。
type verifyErrorBody struct {
	Error   string          `json:"error"`
	Code    string          `json:"code"`
	Details json.RawMessage `json:"details"`
}

// detail 取一张单的详情（必须 200）。
func (s *verifyStack) detail(id uint64) (verifyDetail, []byte) {
	s.tb.Helper()
	resp := s.do(http.MethodGet, "/v1/mechops/orders/"+uitoa(id), nil, super)
	if resp.Status != http.StatusOK {
		s.tb.Fatalf("GET order %d: status = %d (body %.400s)", id, resp.Status, resp.Body)
	}
	var out verifyDetail
	resp.JSON(s.tb, &out)
	if out.Cost == nil || out.SLA == nil {
		s.tb.Fatalf("GET order %d: cost/sla 段缺失（cost=%v sla=%v）", id, out.Cost, out.SLA)
	}
	// 单独把 cost 段的原始字节留下来：第 ① 条要逐字节比对。
	var raw struct {
		Cost json.RawMessage `json:"cost"`
	}
	resp.JSON(s.tb, &raw)
	return out, raw.Cost
}

// createOrder 走真实建单端点（告警转工单）。
func (s *verifyStack) createOrder(body map[string]any) mechops.WorkOrder {
	s.tb.Helper()
	resp := s.do(http.MethodPost, "/v1/mechops/orders", body, super)
	if resp.Status != http.StatusOK {
		s.tb.Fatalf("POST /orders: status = %d (body %.400s)", resp.Status, resp.Body)
	}
	var o mechops.WorkOrder
	resp.JSON(s.tb, &o)
	return o
}

// createOrderBypass 是**同设备再开一张单**的合法出口：`force=true` +
// `dedupe_bypass_reason`（理由 ≥4 字符，`DedupeBypass.validate`）。
//
// 为什么这些夹具需要它：r44/P2-11 的**设备级门禁** `checkResourceOrderDedupe`
// 在 `fa_id == 0 || fault_family == ""` 时接管（夹具 incident 由 fixtures 直写，
// 告警表没有 fa_id / fault_family → 永远走这条），它按「同设备 + 同来源类型」
// 判"还有没有在途单"。本文件的成本 / SLA 用例都在**同一个 fixture incident**
// （= 同一台设备、同一 kind）上连开 2~3 张单，而前一张仍在途 → 第二张必 409。
// 门禁本身是对的（r44 有意新增），缺的是这些夹具没跟上 —— 所以走 force 出口，
// **不改门禁、不改断言**。
//
// createOrder 的签名刻意不动（qa_s3a_acceptance_test.go 也在用）。
func (s *verifyStack) createOrderBypass(body map[string]any, reason string) mechops.WorkOrder {
	s.tb.Helper()
	withForce := make(map[string]any, len(body)+2)
	for k, v := range body {
		withForce[k] = v
	}
	withForce["force"] = true
	withForce["dedupe_bypass_reason"] = reason
	return s.createOrder(withForce)
}

// insertOrder 直接落一行（用于"SLA 快照已在库里"的夹具，绕开建单路径）。
func (s *verifyStack) insertOrder(o *mechops.WorkOrder) *mechops.WorkOrder {
	s.tb.Helper()
	if o.LevelCode == "" {
		o.LevelCode = mechops.LevelP3
	}
	if o.Status == "" {
		o.Status = mechops.OrderPending
	}
	o.Dom = "dom-a"
	o.ResourceIDsJSON = "[]"
	o.ImpactScopeJSON = "{}"
	o.AttachmentsJSON = "{}"
	if o.PropsJSON == "" {
		o.PropsJSON = "{}"
	}
	if o.ReviewJSON == "" {
		o.ReviewJSON = "{}"
	}
	if err := s.DB.Create(o).Error; err != nil {
		s.tb.Fatalf("insert order %s: %v", o.OrderNo, err)
	}
	return o
}

// putRate 用真实运维入口改费率（admin 身份 + chi 路由 + setting.Service）。
func (s *verifyStack) putRate(key, value string) {
	s.tb.Helper()
	resp := s.do(http.MethodPut, "/v1/system-settings/mechops_cost/"+key,
		map[string]any{"value": value}, super)
	if resp.Status != http.StatusOK {
		s.tb.Fatalf("PUT mechops_cost/%s = %q: status = %d (body %.300s)",
			key, value, resp.Status, resp.Body)
	}
}

// patchCost 打一次成本补录（返回原始响应，让调用方断言状态码）。
func (s *verifyStack) patchCost(id uint64, body map[string]any) response {
	s.tb.Helper()
	return s.do(http.MethodPatch, "/v1/mechops/orders/"+uitoa(id)+"/cost", body, super)
}

// transition 走一次状态流转。
func (s *verifyStack) transition(id uint64, body map[string]any) response {
	s.tb.Helper()
	return s.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(id)+"/events", body, super)
}

// escalateEvents 数一张单的 escalated 事件行。
func (s *verifyStack) escalateEvents(id uint64) []mechops.WorkOrderEvent {
	s.tb.Helper()
	var rows []mechops.WorkOrderEvent
	if err := s.DB.Where("order_id = ? AND event_type = ?", id, mechops.WOEventEscalated).
		Order("id asc").Find(&rows).Error; err != nil {
		s.tb.Fatalf("query escalated events of %d: %v", id, err)
	}
	return rows
}

// ---------------------------------------------------------------------------
// ① 可复算：settings 全挂时金额一个分都不变，且 GET 一次都不读它
// ---------------------------------------------------------------------------

func TestVerifyCostRecomputableWithSettingsDown(t *testing.T) {
	s := newVerifyStack(t)
	s.putRate("labor_rate_cent_per_hour", "12000")
	s.putRate("downtime_loss_cent_per_minute", "500")

	inc := s.DS.IncidentsIn(fixtures.DomA)[0]
	o := s.createOrder(map[string]any{
		"incident_id": inc.ID, "level_code": "P2", "title": "可复算夹具",
	})

	// 四列填全：人工 90min×12000/h = 18000；停机 120min×500 = 60000；
	// 备件 5000；外委 0（"确实没花"）。
	if got := s.patchCost(o.ID, map[string]any{
		"labor_minutes": 90, "parts_cost_cent": 5000, "contractor_cost_cent": 0,
	}); got.Status != http.StatusOK {
		t.Fatalf("PATCH cost: status = %d (body %.300s)", got.Status, got.Body)
	}
	// 停机分钟数由 resolved 边算出来（不手工写）。
	for _, to := range []string{"assigned", "processing", "resolved"} {
		if got := s.transition(o.ID, map[string]any{"to_status": to, "note": "夹具 " + to}); got.Status != http.StatusOK {
			t.Fatalf("transition → %s: status = %d (body %.300s)", to, got.Status, got.Body)
		}
	}

	// 前置：端口确实被用上了（否则下面"0 次"会是因为根本没接线）
	if s.Port.Calls() == 0 {
		t.Fatal("前置不成立：首次补录一次都没读 settings，端口可能没接线")
	}
	callsBefore := s.Port.Calls()
	healthy, healthyCost := s.detail(o.ID)
	if delta := s.Port.Calls() - callsBefore; delta != 0 {
		t.Fatalf("GET 详情读了 settings %d 次：复算 = 一次都不读", delta)
	}

	wantLabor := int64((90*12000 + 30) / 60) // 18000
	// downtime_minutes 由 resolved 边算出（now − fault_started_at），夹具不写死它：
	// 断言的是"派生式成立"，即 loss = 库里的分钟数 × 行上的快照费率。
	if healthy.Cost.DowntimeMinutes == nil || *healthy.Cost.DowntimeMinutes <= 0 {
		t.Fatalf("停机分钟数 = %v，resolved 边没算出它，用例前提不成立", healthy.Cost.DowntimeMinutes)
	}
	wantDowntime := int64(*healthy.Cost.DowntimeMinutes) * 500
	wantTotal := wantLabor + 5000 + 0 + wantDowntime
	if healthy.Cost.LaborCostCent == nil || *healthy.Cost.LaborCostCent != wantLabor {
		t.Fatalf("labor_cost_cent = %v, want %d", healthy.Cost.LaborCostCent, wantLabor)
	}
	if healthy.Cost.DowntimeLossCent == nil || *healthy.Cost.DowntimeLossCent != wantDowntime {
		t.Fatalf("downtime_loss_cent = %v, want %d（downtime_minutes=%v × 500）",
			healthy.Cost.DowntimeLossCent, wantDowntime, healthy.Cost.DowntimeMinutes)
	}
	if !healthy.Cost.CostComplete || healthy.Cost.CostTotalCent == nil || *healthy.Cost.CostTotalCent != wantTotal {
		t.Fatalf("cost_total_cent = %v (complete=%v), want %d",
			healthy.Cost.CostTotalCent, healthy.Cost.CostComplete, wantTotal)
	}

	// 把 settings 彻底拿掉：读不到（err != nil，不是 found=false）
	s.Port.Fail(true)
	defer s.Port.Fail(false)

	broken, brokenCost := s.detail(o.ID)
	if !bytes.Equal(healthyCost, brokenCost) {
		t.Fatalf("settings 读失败后 cost 段变了：\n healthy=%s\n broken =%s", healthyCost, brokenCost)
	}
	if broken.Cost.CostTotalCent == nil || *broken.Cost.CostTotalCent != wantTotal {
		t.Fatalf("settings 读失败后 total = %v, want %d（复算不该依赖 settings）",
			broken.Cost.CostTotalCent, wantTotal)
	}
	if broken.Cost.LaborRateCent == nil || *broken.Cost.LaborRateCent != 12000 {
		t.Fatalf("快照费率 = %v, want 12000（必须来自行上的快照）", broken.Cost.LaborRateCent)
	}
}

// TestVerifyRateChangeOnlyAffectsNewOrders 是 ① 的另一半：金额级验证。
func TestVerifyRateChangeOnlyAffectsNewOrders(t *testing.T) {
	s := newVerifyStack(t)
	s.putRate("labor_rate_cent_per_hour", "12000")
	s.putRate("downtime_loss_cent_per_minute", "500")

	inc := s.DS.IncidentsIn(fixtures.DomA)[0]
	// force：第二张起走 r44 设备级门禁的合法出口（同 incident 连开两张，前一张
	// 仍在途）。**第一张仍走无 force 的生产路径** —— 门禁若回归挂掉，第一张的
	// 断言不受掩盖。
	mk := func(title string, force bool) mechops.WorkOrder {
		var o mechops.WorkOrder
		if force {
			o = s.createOrderBypass(map[string]any{
				"incident_id": inc.ID, "level_code": "P3", "title": title,
			}, "验收夹具：同设备第二张单（费率快照新旧对照）")
		} else {
			o = s.createOrder(map[string]any{"incident_id": inc.ID, "level_code": "P3", "title": title})
		}
		if got := s.patchCost(o.ID, map[string]any{"labor_minutes": 60}); got.Status != http.StatusOK {
			t.Fatalf("PATCH cost: status = %d (body %.300s)", got.Status, got.Body)
		}
		return o
	}

	oldOrder := mk("改费率前的老单", false)
	before, _ := s.detail(oldOrder.ID)
	if before.Cost.LaborCostCent == nil || *before.Cost.LaborCostCent != 12000 {
		t.Fatalf("老单人工成本 = %v, want 12000（60min × 120 元/时）", before.Cost.LaborCostCent)
	}

	// 运维把人工费率从 120 元/时 改成 200 元/时（真实 PUT）
	s.putRate("labor_rate_cent_per_hour", "20000")

	after, _ := s.detail(oldOrder.ID)
	if after.Cost.LaborCostCent == nil || *after.Cost.LaborCostCent != 12000 {
		t.Fatalf("改费率后老单人工成本变成 %v，应当仍是 12000（快照生效）", after.Cost.LaborCostCent)
	}
	if after.Cost.LaborRateCent == nil || *after.Cost.LaborRateCent != 12000 {
		t.Fatalf("老单 labor_rate_cent = %v, want 12000", after.Cost.LaborRateCent)
	}

	// 再补录一次（改备件金额）也不得动快照：write-once 不只挡"读"
	if got := s.patchCost(oldOrder.ID, map[string]any{"parts_cost_cent": 1234}); got.Status != http.StatusOK {
		t.Fatalf("第二次 PATCH: status = %d (body %.300s)", got.Status, got.Body)
	}
	again, _ := s.detail(oldOrder.ID)
	if again.Cost.LaborCostCent == nil || *again.Cost.LaborCostCent != 12000 {
		t.Fatalf("第二次补录后老单人工成本变成 %v, want 12000", again.Cost.LaborCostCent)
	}

	// 新单按新费率
	newOrder := mk("改费率后的新单", true)
	fresh, _ := s.detail(newOrder.ID)
	if fresh.Cost.LaborRateCent == nil || *fresh.Cost.LaborRateCent != 20000 {
		t.Fatalf("新单 labor_rate_cent = %v, want 20000", fresh.Cost.LaborRateCent)
	}
	if fresh.Cost.LaborCostCent == nil || *fresh.Cost.LaborCostCent != 20000 {
		t.Fatalf("新单人工成本 = %v, want 20000（60min × 200 元/时）", fresh.Cost.LaborCostCent)
	}
}

// ---------------------------------------------------------------------------
// ② NULL ≠ 0：两个分母的金额级区分
// ---------------------------------------------------------------------------

func TestVerifyCostSummaryNullVsZeroDenominators(t *testing.T) {
	s := newVerifyStack(t)
	s.putRate("labor_rate_cent_per_hour", "12000")
	s.putRate("downtime_loss_cent_per_minute", "500")
	inc := s.DS.IncidentsIn(fixtures.DomA)[0]

	mk := func(title string) mechops.WorkOrder {
		return s.createOrder(map[string]any{"incident_id": inc.ID, "level_code": "P3", "title": title})
	}
	closeRow := func(o mechops.WorkOrder, status string) {
		t.Helper()
		closedAt := time.Now().Add(-time.Hour)
		if err := s.DB.Model(&mechops.WorkOrder{}).Where("id = ?", o.ID).
			Updates(map[string]any{"status": status, "closed_at": &closedAt}).Error; err != nil {
			t.Fatalf("fixture close %d: %v", o.ID, err)
		}
	}

	// A：四列全填 → 18000 + 15000 + 3000 + 60000 = 96000
	a := mk("A 全填")
	if got := s.patchCost(a.ID, map[string]any{
		"labor_minutes": 90, "parts_cost_cent": 15000, "contractor_cost_cent": 3000,
	}); got.Status != http.StatusOK {
		t.Fatalf("PATCH A: %d (%.300s)", got.Status, got.Body)
	}
	if err := s.DB.Model(&mechops.WorkOrder{}).Where("id = ?", a.ID).
		Updates(map[string]any{"downtime_minutes": 120}).Error; err != nil {
		t.Fatalf("fixture downtime A: %v", err)
	}
	closeRow(a, mechops.OrderClosed)

	// B：labor_minutes = 0（确实没花人工），其余显式 0 → 可算完，total 0
	b := mk("B 确实为零")
	if got := s.patchCost(b.ID, map[string]any{
		"labor_minutes": 0, "parts_cost_cent": 0, "contractor_cost_cent": 0,
	}); got.Status != http.StatusOK {
		t.Fatalf("PATCH B: %d (%.300s)", got.Status, got.Body)
	}
	if err := s.DB.Model(&mechops.WorkOrder{}).Where("id = ?", b.ID).
		Updates(map[string]any{"downtime_minutes": 0}).Error; err != nil {
		t.Fatalf("fixture downtime B: %v", err)
	}
	closeRow(b, mechops.OrderClosed)

	// C：成本列全 NULL（待补录）→ 不进主口径分母
	c := mk("C 待补录")
	closeRow(c, mechops.OrderClosed)

	// D：cancelled + 大额成本 → 永不进任何分母
	d := mk("D 已取消")
	if got := s.patchCost(d.ID, map[string]any{
		"labor_minutes": 3000, "parts_cost_cent": 400000, "contractor_cost_cent": 0,
	}); got.Status != http.StatusOK {
		t.Fatalf("PATCH D: %d (%.300s)", got.Status, got.Body)
	}
	closeRow(d, mechops.OrderCancelled)

	// 时间用 unix 秒：RFC3339 里的 "+08:00" 在 query string 里会被解成空格。
	from := strconv.FormatInt(time.Now().Add(-24*time.Hour).Unix(), 10)
	to := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	resp := s.do(http.MethodGet, "/v1/mechops/orders/cost-summary?from="+from+"&to="+to, nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("cost-summary: status = %d (body %.400s)", resp.Status, resp.Body)
	}
	var sum bizmechops.CostSummary
	resp.JSON(t, &sum)

	if sum.Overall.OrdersTotal != 3 {
		t.Fatalf("orders_total = %d, want 3（cancelled 不进任何分母）", sum.Overall.OrdersTotal)
	}
	if sum.Overall.OrdersCostComplete != 2 || sum.Overall.OrdersCostPending != 1 {
		t.Fatalf("cost_complete/pending = %d/%d, want 2/1（C 是待补录，B 是确实为零）",
			sum.Overall.OrdersCostComplete, sum.Overall.OrdersCostPending)
	}
	if sum.Overall.AvgCostCent == nil || *sum.Overall.AvgCostCent != 48000 {
		t.Fatalf("avg_cost_cent = %v, want 48000（96000/2；把 C 当 0 计入会得到 32000）",
			sum.Overall.AvgCostCent)
	}
	if sum.Overall.AvgCostLowerBoundCent == nil || *sum.Overall.AvgCostLowerBoundCent != 32000 {
		t.Fatalf("avg_cost_lower_bound_cent = %v, want 32000（96000/3；cancelled 进分母会得到 24000）",
			sum.Overall.AvgCostLowerBoundCent)
	}
}

// ---------------------------------------------------------------------------
// ③ SLA 派生与 T-29 同源 + 快照只对新单生效
// ---------------------------------------------------------------------------

func TestVerifySLADerivationAndSnapshot(t *testing.T) {
	s := newVerifyStack(t)
	inc := s.DS.IncidentsIn(fixtures.DomA)[0]

	// 告警单：起点继承 incident.first_fired_at，来源 incident
	alert := s.createOrder(map[string]any{
		"incident_id": inc.ID, "level_code": "P2", "title": "告警单 SLA",
	})
	alertDetail, _ := s.detail(alert.ID)
	if alertDetail.SLA.SLAMinutes == nil || *alertDetail.SLA.SLAMinutes != 30 {
		t.Fatalf("告警单 sla_minutes = %v, want 30（mechops_alert_levels.P2）",
			alertDetail.SLA.SLAMinutes)
	}
	if alertDetail.SLA.SLADueAt == nil {
		t.Fatal("告警单 sla_due_at 为 NULL：来源可考就必须冻结")
	}
	back := alertDetail.SLA.SLADueAt.Add(-time.Duration(*alertDetail.SLA.SLAMinutes) * time.Minute)
	if !back.Equal(inc.FiredAt) {
		t.Fatalf("sla_due_at - sla_minutes = %v, want fault_started_at = %v（必须与 T-29 同源，精确到秒）",
			back, inc.FiredAt)
	}

	// 手工单：显式传 fault_started_at → 来源不可考 → 不得用 created_at 兜底
	//
	// force：与上一条同一个 incident（设备级门禁的在途单冲突），走合法出口。
	manualStart := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	manual := s.createOrderBypass(map[string]any{
		"incident_id":      inc.ID,
		"level_code":       "P2",
		"title":            "调用方显式传起点的单",
		"fault_started_at": manualStart.Format(time.RFC3339),
	}, "验收夹具：SLA 快照对照（第 2 张）")
	var manualRow mechops.WorkOrder
	if err := s.DB.Where("id = ?", manual.ID).First(&manualRow).Error; err != nil {
		t.Fatalf("reload manual order: %v", err)
	}
	if manualRow.SLADueAt != nil || manualRow.SLAMinutes != nil {
		t.Fatalf("来源不可考的单不该留 SLA 快照：due=%v minutes=%v",
			manualRow.SLADueAt, manualRow.SLAMinutes)
	}
	manualDetail, _ := s.detail(manual.ID)
	if manualDetail.SLA.State != bizmechops.SLAStateUnknown ||
		manualDetail.SLA.UnknownReason != bizmechops.SLAUnknownSourceMissing {
		t.Fatalf("手工单 sla = %s/%s, want unknown/source_missing（不得用 created_at 兜底）",
			manualDetail.SLA.State, manualDetail.SLA.UnknownReason)
	}

	// 运维把 P2 的时限从 30 改成 45：老单快照不动，新单 45
	if err := s.DB.Model(&mechops.AlertLevel{}).Where("level_code = ?", "P2").
		Update("default_sla_minutes", 45).Error; err != nil {
		t.Fatalf("update level P2: %v", err)
	}
	oldAgain, _ := s.detail(alert.ID)
	if oldAgain.SLA.SLAMinutes == nil || *oldAgain.SLA.SLAMinutes != 30 {
		t.Fatalf("改级别时限后老单 sla_minutes = %v, want 30（快照失效）", oldAgain.SLA.SLAMinutes)
	}
	backAgain := oldAgain.SLA.SLADueAt.Add(-30 * time.Minute)
	if !backAgain.Equal(inc.FiredAt) {
		t.Fatalf("老单 sla_due_at 变了：%v", oldAgain.SLA.SLADueAt)
	}

	// force：第 3 张（前两张仍在途）。
	fresh := s.createOrderBypass(map[string]any{
		"incident_id": inc.ID, "level_code": "P2", "title": "改时限后的新单",
	}, "验收夹具：SLA 快照对照（第 3 张）")
	freshDetail, _ := s.detail(fresh.ID)
	if freshDetail.SLA.SLAMinutes == nil || *freshDetail.SLA.SLAMinutes != 45 {
		t.Fatalf("新单 sla_minutes = %v, want 45（改一次要生效）", freshDetail.SLA.SLAMinutes)
	}
	if got := freshDetail.SLA.SLADueAt.Add(-45 * time.Minute); !got.Equal(inc.FiredAt) {
		t.Fatalf("新单 sla_due_at - 45min = %v, want %v", got, inc.FiredAt)
	}
}

// ---------------------------------------------------------------------------
// ④ 超时升级幂等：6 格矩阵
// ---------------------------------------------------------------------------

func TestVerifySLAEscalationIdempotencyMatrix(t *testing.T) {
	ctx := context.Background()
	s := newVerifyStack(t)
	now := time.Now()
	overdue := now.Add(-3 * time.Hour)
	future := now.Add(3 * time.Hour)
	escalatedAt := now.Add(-2 * time.Hour)

	sourceKnown := `{"source":"alert","fault_started_source":"incident"}`
	started := now.Add(-4 * time.Hour)

	mk := func(no, status string, due *time.Time, esc *time.Time, extra func(*mechops.WorkOrder)) *mechops.WorkOrder {
		minutes := 30
		o := &mechops.WorkOrder{
			OrderNo: no, Title: no, LevelCode: mechops.LevelP2, Status: status,
			SLAMinutes: &minutes, SLADueAt: due, SLAEscalatedAt: esc,
			FaultStartedAt: &started, PropsJSON: sourceKnown, PrimaryResourceID: 1,
		}
		if extra != nil {
			extra(o)
		}
		return s.insertOrder(o)
	}

	// 格 1 + "一次扫描多张各自都升"
	e1 := mk("MO-VFY-E1", mechops.OrderPending, &overdue, nil, nil)
	e2 := mk("MO-VFY-E2", mechops.OrderAssigned, &overdue, nil, nil)
	// 格 4：resolved 但曾超时 → 不升级（违规要记）
	resolvedAt := now.Add(-time.Hour)
	r1 := mk("MO-VFY-R1", mechops.OrderResolved, &overdue, nil, func(o *mechops.WorkOrder) { o.ResolvedAt = &resolvedAt })
	// 格 6：cancelled
	mk("MO-VFY-X1", mechops.OrderCancelled, &overdue, nil, nil)
	// 格 5：手工单（无 SLA 快照）→ 永不升级
	mk("MO-VFY-M1", mechops.OrderPending, nil, nil, nil)
	// 格"已升级过 + 仍在途"：不得再升
	already := mk("MO-VFY-A1", mechops.OrderProcessing, &overdue, &escalatedAt, nil)
	// 未超时
	mk("MO-VFY-F1", mechops.OrderPending, &future, nil, nil)

	// --- 第 1 轮 ---
	res, err := s.Domain.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("ScanOrderSLA: %v", err)
	}
	if res.Scanned != 2 || res.Escalated != 2 {
		t.Fatalf("第一轮 scanned=%d escalated=%d, want 2/2（E1+E2，各自都升，不漏）",
			res.Scanned, res.Escalated)
	}
	for _, id := range []uint64{e1.ID, e2.ID} {
		var row mechops.WorkOrder
		if err := s.DB.Where("id = ?", id).First(&row).Error; err != nil {
			t.Fatalf("reload order %d: %v", id, err)
		}
		if row.Status != mechops.OrderEscalated {
			t.Fatalf("order %d status = %q, want escalated", id, row.Status)
		}
		if row.SLAEscalatedAt == nil {
			t.Fatalf("order %d sla_escalated_at 未落值", id)
		}
		evs := s.escalateEvents(id)
		if len(evs) != 1 {
			t.Fatalf("order %d escalated 事件 = %d 条, want 1", id, len(evs))
		}
		if evs[0].Source != mechops.EventSourceSystem || evs[0].ActorID != nil {
			t.Fatalf("自动升级事件必须 source=system / actor_id=NULL，得到 %q / %v",
				evs[0].Source, evs[0].ActorID)
		}
	}
	// 未升级的三张保持原状
	var resolvedRow, cancelledRow, manualRow, alreadyRow mechops.WorkOrder
	s.DB.Where("id = ?", r1.ID).First(&resolvedRow)
	if resolvedRow.SLAEscalatedAt != nil {
		t.Fatal("resolved 的单被升级了：违规要记、升级不必")
	}
	s.DB.Where("order_no = ?", "MO-VFY-X1").First(&cancelledRow)
	if cancelledRow.SLAEscalatedAt != nil {
		t.Fatal("cancelled 的单被升级了")
	}
	s.DB.Where("order_no = ?", "MO-VFY-M1").First(&manualRow)
	if manualRow.SLAEscalatedAt != nil {
		t.Fatal("没有 SLA 快照的手工单被升级了")
	}
	s.DB.Where("id = ?", already.ID).First(&alreadyRow)
	if alreadyRow.SLAEscalatedAt == nil || !alreadyRow.SLAEscalatedAt.Equal(escalatedAt) {
		t.Fatal("已升级过的时间戳被改写了（write-once 失效）")
	}

	// 格 4 的另一半：resolved 且曾超时 → 派生状态是 breached
	resolvedDetail, _ := s.detail(r1.ID)
	if resolvedDetail.SLA.State != bizmechops.SLAStateBreached {
		t.Fatalf("resolved 且超时的单 sla.state = %q, want breached", resolvedDetail.SLA.State)
	}

	// --- 第 2 轮（格 2：幂等主断言）---
	before := len(s.escalateEvents(e1.ID))
	res, err = s.Domain.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("ScanOrderSLA 第二轮: %v", err)
	}
	if res.Scanned != 0 || res.Escalated != 0 {
		t.Fatalf("第二轮 scanned=%d escalated=%d, want 0/0（升级过的单不该再被扫出）",
			res.Scanned, res.Escalated)
	}
	if got := len(s.escalateEvents(e1.ID)); got != before {
		t.Fatalf("第二轮新增了 escalated 事件（%d → %d）", before, got)
	}

	// --- 格 3（最容易写错）：升级后被人推回 processing，仍超时 → 不得二次升级 ---
	if got := s.transition(e1.ID, map[string]any{"to_status": "processing", "note": "有人接回来"}); got.Status != http.StatusOK {
		t.Fatalf("escalated→processing: status = %d (body %.300s)", got.Status, got.Body)
	}
	var pushedBack mechops.WorkOrder
	s.DB.Where("id = ?", e1.ID).First(&pushedBack)
	if pushedBack.Status != mechops.OrderProcessing {
		t.Fatalf("推回后 status = %q, want processing", pushedBack.Status)
	}
	stamp := *pushedBack.SLAEscalatedAt
	eventsBefore := len(s.escalateEvents(e1.ID))

	res, err = s.Domain.ScanOrderSLA(ctx)
	if err != nil {
		t.Fatalf("ScanOrderSLA 第三轮: %v", err)
	}
	if res.Scanned != 0 {
		t.Fatalf("第三轮 scanned = %d, want 0（sla_escalated_at 非空的单不该被扫出）", res.Scanned)
	}
	if res.Escalated != 0 {
		t.Fatalf("第三轮 escalated = %d, want 0（二次升级！这是本矩阵最关键的一格）", res.Escalated)
	}
	var afterPush mechops.WorkOrder
	s.DB.Where("id = ?", e1.ID).First(&afterPush)
	if afterPush.Status != mechops.OrderProcessing {
		t.Fatalf("二次升级把状态改成了 %q", afterPush.Status)
	}
	if afterPush.SLAEscalatedAt == nil || !afterPush.SLAEscalatedAt.Equal(stamp) {
		t.Fatalf("sla_escalated_at 被改写：%v → %v", stamp, afterPush.SLAEscalatedAt)
	}
	if got := len(s.escalateEvents(e1.ID)); got != eventsBefore {
		t.Fatalf("推回 processing 后又被升级了一次（事件 %d → %d）", eventsBefore, got)
	}

	// --- 边界 3：escalated→pending **必须不存在**（只能回 processing / resolved）---
	// 行为级断言，不读代码里的 map：e2 此时仍是 escalated。
	if got := s.transition(e2.ID, map[string]any{"to_status": "pending", "note": "不该被允许"}); got.Status != http.StatusConflict {
		t.Fatalf("escalated→pending: status = %d, want 409（这条边必须不存在）(body %.300s)",
			got.Status, got.Body)
	}
	var stillEscalated mechops.WorkOrder
	s.DB.Where("id = ?", e2.ID).First(&stillEscalated)
	if stillEscalated.Status != mechops.OrderEscalated {
		t.Fatalf("非法流转把状态改成了 %q", stillEscalated.Status)
	}
	// 原有两条出边仍然通：escalated→resolved
	if got := s.transition(e2.ID, map[string]any{"to_status": "resolved", "note": "直接给结果"}); got.Status != http.StatusOK {
		t.Fatalf("escalated→resolved: status = %d, want 200 (body %.300s)", got.Status, got.Body)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 费率"未配置" vs "读失败"，以及关单不受阻
// ---------------------------------------------------------------------------

func TestVerifyRateMissingVersusReadFailure(t *testing.T) {
	s := newVerifyStack(t)
	inc := s.DS.IncidentsIn(fixtures.DomA)[0]
	o := s.createOrder(map[string]any{"incident_id": inc.ID, "level_code": "P3", "title": "缺费率夹具"})

	// --- 未配置（found=false）→ 409 + details ---
	resp := s.patchCost(o.ID, map[string]any{"labor_minutes": 30})
	if resp.Status != http.StatusConflict {
		t.Fatalf("缺费率 PATCH: status = %d, want 409 (body %.400s)", resp.Status, resp.Body)
	}
	var body verifyErrorBody
	resp.JSON(t, &body)
	if body.Code != "mechops.cost_rate_missing" {
		t.Fatalf("缺费率 code = %q, want mechops.cost_rate_missing", body.Code)
	}
	var details struct {
		Category string   `json:"category"`
		Key      string   `json:"key"`
		Endpoint string   `json:"endpoint"`
		Reason   string   `json:"reason"`
		Keys     []string `json:"keys"`
	}
	if err := json.Unmarshal(body.Details, &details); err != nil {
		t.Fatalf("缺费率 details 解不出来（%q）：%v", string(body.Details), err)
	}
	if details.Category != "mechops_cost" || details.Key != "labor_rate_cent_per_hour" ||
		details.Reason != "missing" {
		t.Fatalf("details = %+v, want category=mechops_cost / key=labor_rate_cent_per_hour / reason=missing",
			details)
	}
	if details.Endpoint != "PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour" {
		t.Fatalf("details.endpoint = %q，必须是实例化的全路径", details.Endpoint)
	}
	if len(details.Keys) != 2 {
		t.Fatalf("details.keys = %v, want 两个都缺（缺一个也要一次给全）", details.Keys)
	}
	if got := rateLineCount(body.Error); got != 2 {
		t.Fatalf("两个都缺时文案给了 %d 行端点，want 2：\n%s", got, body.Error)
	}
	// 正文必须带 category/key、端点、单位 —— 运维要能照着做
	for _, want := range []string{
		"mechops_cost/labor_rate_cent_per_hour",
		"mechops_cost/downtime_loss_cent_per_minute",
		"PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour",
		"PUT /v1/system-settings/mechops_cost/downtime_loss_cent_per_minute",
		"分/小时", "分/分钟",
	} {
		if !strings.Contains(body.Error, want) {
			t.Fatalf("409 文案缺 %q：\n%s", want, body.Error)
		}
	}

	// 读详情不是错误：这是数据状态，必须 200。
	//
	// 注意语义：这张单**还没有任何成本输入**，所以第一 blocker 是
	// labor_minutes_missing —— rate_missing 只在"有输入但没有费率快照"时才为
	// true（设计 §10.2 的示例即 `rate_missing:false` + `blockers:[...]`）。
	// 两个状态分开验，避免把"没填工时"误报成"没配费率"。
	d, _ := s.detail(o.ID)
	if !containsBlocker(d.Cost.Blockers, bizmechops.CostBlockerLaborMinutes) {
		t.Fatalf("空成本单的 blockers = %v, want 含 labor_minutes_missing", d.Cost.Blockers)
	}

	// 真正的"有输入没费率"：存量单（旧二进制写入的工时 / 回滚残留）——
	// 直接落一行，验证读侧如实报 rate_missing 而不是把人工成本算成 0。
	noRate := s.insertOrder(&mechops.WorkOrder{
		OrderNo: "MO-VFY-NORATE", Title: "有工时没费率", Status: mechops.OrderProcessing,
		LaborMinutes: func() *int { v := 60; return &v }(),
	})
	noRateDetail, _ := s.detail(noRate.ID)
	if !noRateDetail.Cost.RateMissing {
		t.Fatalf("有工时但无费率快照时 rate_missing = false（blockers=%v）：这会让 0 元人工静默进报表",
			noRateDetail.Cost.Blockers)
	}
	if !containsBlocker(noRateDetail.Cost.Blockers, bizmechops.CostBlockerLaborRate) {
		t.Fatalf("blockers = %v, want 含 labor_rate_missing", noRateDetail.Cost.Blockers)
	}
	if noRateDetail.Cost.LaborCostCent != nil {
		t.Fatalf("无费率时 labor_cost_cent = %v, 必须是 null（不是 0）", noRateDetail.Cost.LaborCostCent)
	}

	// --- 读失败（err != nil）→ 500，且不得被判成"未配置" ---
	s.Port.Fail(true)
	brokenResp := s.patchCost(o.ID, map[string]any{"labor_minutes": 30})
	s.Port.Fail(false)
	if brokenResp.Status == http.StatusConflict {
		t.Fatalf("settings 读失败被判成了 409（%s）：数据库故障不能被伪装成未配置",
			brokenResp.Body)
	}
	if brokenResp.Status != http.StatusInternalServerError {
		t.Fatalf("settings 读失败 status = %d, want 500 (body %.400s)",
			brokenResp.Status, brokenResp.Body)
	}
	var brokenBody verifyErrorBody
	brokenResp.JSON(t, &brokenBody)
	if brokenBody.Code == "mechops.cost_rate_missing" {
		t.Fatalf("settings 读失败的 code 仍是 mechops.cost_rate_missing")
	}

	// --- 关单不受阻：费率一直没配，单子照样能走到 closed ---
	// force：本用例的第二张单（`o` 仍 pending，同一 incident = 同一台设备）。
	closeMe := s.createOrderBypass(map[string]any{
		"incident_id": inc.ID, "level_code": "P3", "title": "无费率的单",
	}, "验收夹具：缺费率关单不受阻（同设备第 2 张）")
	for _, to := range []string{"assigned", "processing"} {
		if got := s.transition(closeMe.ID, map[string]any{"to_status": to, "note": "夹具 " + to}); got.Status != http.StatusOK {
			t.Fatalf("transition → %s: %d (%.300s)", to, got.Status, got.Body)
		}
	}
	// 前置：成本补录**确实**被 409 挡住（否则"关单不受阻"没有说服力）
	if got := s.patchCost(closeMe.ID, map[string]any{"parts_cost_cent": 100}); got.Status != http.StatusConflict {
		t.Fatalf("前置不成立：无费率时补录应当 409，得到 %d", got.Status)
	}
	if got := s.transition(closeMe.ID, map[string]any{"to_status": "resolved", "note": "修好了"}); got.Status != http.StatusOK {
		t.Fatalf("resolved: %d (%.300s)", got.Status, got.Body)
	}
	s.do(http.MethodPost, "/v1/mechops/alerts/"+uitoa(inc.ID)+"/label", map[string]any{
		"is_true": "true", "root_cause_confirmed": "confirmed", "rework": "no", "note": "验收夹具",
	}, super)
	closed := s.transition(closeMe.ID, map[string]any{
		"to_status": "closed", "note": "无成本也要能关", "resolution": "已更换保险并复测",
	})
	if closed.Status != http.StatusOK {
		t.Fatalf("无成本关单: status = %d, want 200（成本不是第四道门禁）(body %.400s)",
			closed.Status, closed.Body)
	}
	var final mechops.WorkOrder
	s.DB.Where("id = ?", closeMe.ID).First(&final)
	if final.Status != mechops.OrderClosed {
		t.Fatalf("最终 status = %q, want closed", final.Status)
	}
	if final.LaborMinutes != nil || final.PartsCostCent != nil || final.ContractorCostCent != nil {
		t.Fatalf("没补录成功却出现了成本值：%+v", final)
	}

	// --- 同一个 code 的两种情形必须能被区分：缺配置（去新增）vs 配错了（去改）---
	if err := s.Settings.Set(context.Background(), "mechops_cost",
		"labor_rate_cent_per_hour", "120元/小时", false); err != nil {
		t.Fatalf("seed invalid rate: %v", err)
	}
	invalid := s.patchCost(o.ID, map[string]any{"labor_minutes": 30})
	if invalid.Status != http.StatusConflict {
		t.Fatalf("费率值非法 PATCH: status = %d, want 409 (body %.300s)", invalid.Status, invalid.Body)
	}
	var invalidBody verifyErrorBody
	invalid.JSON(t, &invalidBody)
	if invalidBody.Code != "mechops.cost_rate_missing" {
		t.Fatalf("费率值非法的 code = %q, want mechops.cost_rate_missing（同一个 code，可区分的是 reason）",
			invalidBody.Code)
	}
	var invalidDetails struct {
		Reason string `json:"reason"`
		Value  string `json:"value"`
	}
	if err := json.Unmarshal(invalidBody.Details, &invalidDetails); err != nil {
		t.Fatalf("费率非法 details 解不出来：%v", err)
	}
	if invalidDetails.Reason != "invalid" {
		t.Fatalf("details.reason = %q, want invalid（与 missing 必须可分：一个去新增、一个去改）",
			invalidDetails.Reason)
	}
	if invalidDetails.Value != "120元/小时" {
		t.Fatalf("details.value = %q, want 回显实际读到的值", invalidDetails.Value)
	}
}

// ---------------------------------------------------------------------------
// ⑥′ 409 文案"只列实际缺失的那几项"（设计 §8.2 硬要求 4）
// ---------------------------------------------------------------------------

// TestVerifyCostRate409ListsOnlyMissingKeys 钉的是比"两行都在"强得多的断言：
// **已配好的键一个字符都不许出现在文案里**。
//
// 为什么这条值得单独一个用例：运维看到清单会照着填。列出一个已经配好的键，
// 轻则让他以为要重填，重则他把那个键的值改成"另一个键的单位"（分/小时 vs
// 分/分钟，差 60 倍），而当场看不出来。
func TestVerifyCostRate409ListsOnlyMissingKeys(t *testing.T) {
	const (
		category       = "mechops_cost"
		laborKey       = "labor_rate_cent_per_hour"
		downtimeKey    = "downtime_loss_cent_per_minute"
		laborUnitZh    = "分/小时"
		downtimeUnitZh = "分/分钟"
	)
	ctx := context.Background()
	s := newVerifyStack(t)
	inc := s.DS.IncidentsIn(fixtures.DomA)[0]
	o := s.createOrder(map[string]any{"incident_id": inc.ID, "level_code": "P3", "title": "只缺一个的夹具"})

	type gapDetails struct {
		Category string   `json:"category"`
		Key      string   `json:"key"`
		Endpoint string   `json:"endpoint"`
		Reason   string   `json:"reason"`
		Keys     []string `json:"keys"`
	}
	patchOnce := func() (verifyErrorBody, gapDetails) {
		t.Helper()
		resp := s.patchCost(o.ID, map[string]any{"labor_minutes": 30})
		if resp.Status != http.StatusConflict {
			t.Fatalf("PATCH: status = %d, want 409 (body %.400s)", resp.Status, resp.Body)
		}
		var body verifyErrorBody
		resp.JSON(t, &body)
		if body.Code != "mechops.cost_rate_missing" {
			t.Fatalf("code = %q, want mechops.cost_rate_missing", body.Code)
		}
		var d gapDetails
		if err := json.Unmarshal(body.Details, &d); err != nil {
			t.Fatalf("details 解不出来（%q）：%v", string(body.Details), err)
		}
		return body, d
	}

	// --- 情形 1：只配了人工费率 → 文案里只该有停机那一行 ---
	if err := s.Settings.Set(ctx, category, laborKey, "12000", false); err != nil {
		t.Fatalf("seed labor rate: %v", err)
	}
	body, d := patchOnce()
	if got := rateLineCount(body.Error); got != 1 {
		t.Fatalf("只缺停机费率时文案给了 %d 行端点，want 1（不许列已配好的键）：\n%s", got, body.Error)
	}
	if strings.Contains(body.Error, laborKey) {
		t.Fatalf("人工费率**已配好**却出现在了文案里（会让运维重填或填错单位）：\n%s", body.Error)
	}
	if strings.Contains(body.Error, laborUnitZh) {
		t.Fatalf("文案里出现了 %q，但那一行（人工）不该输出：\n%s", laborUnitZh, body.Error)
	}
	if !strings.Contains(body.Error, downtimeKey) || !strings.Contains(body.Error, downtimeUnitZh) {
		t.Fatalf("文案缺停机那一行（键 + 单位）：\n%s", body.Error)
	}
	if d.Key != downtimeKey {
		t.Fatalf("details.key = %q, want %q", d.Key, downtimeKey)
	}
	if d.Endpoint != "PUT /v1/system-settings/"+category+"/"+downtimeKey {
		t.Fatalf("details.endpoint = %q，必须是实际缺失那个键的实例化路径", d.Endpoint)
	}
	if len(d.Keys) != 1 || d.Keys[0] != downtimeKey {
		t.Fatalf("details.keys = %v, want 只有 [%s]", d.Keys, downtimeKey)
	}
	if d.Reason != "missing" {
		t.Fatalf("details.reason = %q, want missing", d.Reason)
	}

	// 上一轮被 409 挡下，成本列与快照都没写 → 情形 2 仍会重新读两个键。
	// --- 情形 2：反过来，只配了停机损失费率 → 只该有人工那一行 ---
	if err := s.Settings.Set(ctx, category, downtimeKey, "500", false); err != nil {
		t.Fatalf("seed downtime rate: %v", err)
	}
	if err := s.Settings.Delete(ctx, category, laborKey); err != nil {
		t.Fatalf("delete labor rate: %v", err)
	}
	body, d = patchOnce()
	if got := rateLineCount(body.Error); got != 1 {
		t.Fatalf("只缺人工费率时文案给了 %d 行端点，want 1：\n%s", got, body.Error)
	}
	if strings.Contains(body.Error, downtimeKey) {
		t.Fatalf("停机费率**已配好**却出现在了文案里：\n%s", body.Error)
	}
	if strings.Contains(body.Error, downtimeUnitZh) {
		t.Fatalf("文案里出现了 %q，但那一行（停机）不该输出：\n%s", downtimeUnitZh, body.Error)
	}
	if !strings.Contains(body.Error, laborKey) || !strings.Contains(body.Error, laborUnitZh) {
		t.Fatalf("文案缺人工那一行（键 + 单位）：\n%s", body.Error)
	}
	if d.Key != laborKey || len(d.Keys) != 1 || d.Keys[0] != laborKey {
		t.Fatalf("details.key/keys = %q/%v, want %q", d.Key, d.Keys, laborKey)
	}
}

// rateLineCount 数"可执行下一步"的行数（每一行就是一个 PUT 全路径）。
func rateLineCount(body string) int {
	return strings.Count(body, "PUT /v1/system-settings/mechops_cost/")
}

// containsBlocker 判断 blocker 闭集里有没有某一项。
func containsBlocker(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
