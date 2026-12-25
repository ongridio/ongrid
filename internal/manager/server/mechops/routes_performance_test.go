package mechops

// ---------------------------------------------------------------------------
// T-49 / T-50 的 HTTP 层验收（FR-704 / FR-705）
//
// 为什么必须在 HTTP 层验：这份切片有四条只能在边界上成立 ——
//
//	① **V 看不了绩效、导不出**：键级判定在 guard 里，只有走真路由才知道 403
//	   长什么样，以及"一次 403 恰好一条 denied 审计"。
//	② **锁定后不可改**：POST 200 → 再 POST 409（details 带既有锁信息）→
//	   GET 的 source 变成 snapshot。
//	③ **导出留痕**：CSV 要真的带 BOM + CRLF，而且**产生一条**
//	   mechops_performance_export 审计（payload 带 source / period / rows）。
//	④ **同周期不产生第二行**：ad_hoc 二次触发必须 200 + existing=true，且
//	   平台的"生成"一次都不被调用（我们断言那个替身被调用的次数）。
//
// 档位钉在 **off**：既是最常见的回滚档，也顺带证明 T-51/T-52 的 off 行为没有被
// 本次改动破坏。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	store "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// ---------------------------------------------------------------------------
// 平台 report 域的替身
// ---------------------------------------------------------------------------

// perfFakeReportPort 是 PeriodReportPort 的内存替身。
//
// 它记 `triggers`（TriggerNow 被调了几次）—— 那就是"同周期不产生第二行"的
// 判据：幂等命中时**一次都不该调**（调了就等于在平台上建了第二份产物）。
type perfFakeReportPort struct {
	mu       sync.Mutex
	triggers int
	scheds   map[uint64]biz.ReportScheduleView
	nextID   uint64
	// period 是 SchedulePeriod 的返回值（run-now 的窗口）。
	period biz.ReportPeriod
	// channels 是 Redeliver 收到的渠道（重发"同一批渠道"的判据）。
	lastChannels []uint64
	redelivers   int
	sendStatus   string // 空 = "sent"
	// triggerErr 非空 → TriggerNow 返回它（模拟平台生成端一次失败）。
	triggerErr error
}

func newPerfFakeReportPort() *perfFakeReportPort {
	return &perfFakeReportPort{scheds: map[uint64]biz.ReportScheduleView{}, nextID: 1}
}

func (f *perfFakeReportPort) CreateSchedule(_ context.Context, in biz.ReportScheduleCreate) (biz.ReportScheduleView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := biz.ReportScheduleView{
		ID: f.nextID, Name: in.Name, Kind: in.Kind, CronSpec: in.CronSpec,
		Timezone: in.Timezone, ScopeKey: in.ScopeKey, ChannelIDs: in.ChannelIDs,
		Enabled: true, CreatedBy: in.CreatedBy, CreatedAt: time.Now().UTC(),
	}
	f.scheds[v.ID] = v
	f.nextID++
	return v, nil
}

func (f *perfFakeReportPort) UpdateSchedule(_ context.Context, in biz.ReportSchedulePatch) (biz.ReportScheduleView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.scheds[in.ID]
	if !ok {
		return biz.ReportScheduleView{}, fmt.Errorf("%w: schedule %d", errs.ErrNotFound, in.ID)
	}
	if in.Enabled != nil {
		v.Enabled = *in.Enabled
	}
	if in.ChannelIDs != nil {
		v.ChannelIDs = in.ChannelIDs
	}
	if in.Timezone != nil {
		v.Timezone = *in.Timezone
	}
	if in.Name != nil {
		v.Name = *in.Name
	}
	f.scheds[v.ID] = v
	return v, nil
}

func (f *perfFakeReportPort) GetSchedule(_ context.Context, id uint64) (biz.ReportScheduleView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.scheds[id]
	if !ok {
		return biz.ReportScheduleView{}, fmt.Errorf("%w: schedule %d", errs.ErrNotFound, id)
	}
	return v, nil
}

func (f *perfFakeReportPort) ListSchedules(context.Context) ([]biz.ReportScheduleView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]biz.ReportScheduleView, 0, len(f.scheds))
	for _, v := range f.scheds {
		out = append(out, v)
	}
	return out, nil
}

func (f *perfFakeReportPort) SchedulePeriod(context.Context, uint64, time.Time) (biz.ReportPeriod, error) {
	return f.period, nil
}

func (f *perfFakeReportPort) TriggerNow(context.Context, biz.ReportTrigger) (biz.ReportTriggerResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggers++
	// triggerErr 非空 = 平台生成端"这一拍挂了"（模拟 DB 抖动 / 平台报错）。
	// 注意 `triggers` **先 ++**：失败的尝试也算一次调用，这样"重跑到底调了几次"
	// 才数得准。
	if f.triggerErr != nil {
		return biz.ReportTriggerResult{}, f.triggerErr
	}
	return biz.ReportTriggerResult{
		ReportID: fmt.Sprintf("rpt-%d", f.triggers),
		Title:    "机电运维报表",
	}, nil
}

func (f *perfFakeReportPort) GetReport(context.Context, string) (biz.ReportArtifact, error) {
	return biz.ReportArtifact{ID: "rpt-1", Status: "ready", ContentMD: "# md"}, nil
}

func (f *perfFakeReportPort) Redeliver(_ context.Context, _ string, channelIDs []uint64) ([]biz.DeliveryOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redelivers++
	f.lastChannels = append([]uint64{}, channelIDs...)
	status := f.sendStatus
	if status == "" {
		status = "sent"
	}
	out := make([]biz.DeliveryOutcome, 0, len(channelIDs))
	for _, id := range channelIDs {
		out = append(out, biz.DeliveryOutcome{ChannelID: id, Status: status, SentAt: time.Now().UTC()})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 栈
// ---------------------------------------------------------------------------

type perfStack struct {
	router chi.Router
	db     *gorm.DB
	repo   *store.Repo
	audits *qaKnowAudit // 复用 QA 那个收集器（同一包里的既有类型）
	port   *perfFakeReportPort
}

// perfSeedSeq 是本文件的唯一序号源。不用 time.Now().UnixNano()：Windows 的
// 时钟粒度约 15ms，同一毫秒内连种三张单会得到同一个 order_no 并撞唯一键。
var perfSeedSeq atomic.Uint64

func perfTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// perfTenant 与生产同形地把身份写进 tenantctx 槽。
func perfTenant(userID uint64, role string, super bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := tenantctx.WithSlot(r.Context())
			tenantctx.SetOnSlot(ctx, tenantctx.Tenant{
				UserID: userID, Email: "perf@example.test", Role: role, IsSuperuser: super,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// newPerfStack 装配一套真库 + 真路由的栈（档位钉在 off）。
func newPerfStack(t *testing.T, role string, super bool) *perfStack {
	t.Helper()
	t.Setenv(mechopsperm.EnvMode, string(mechopsperm.ModeOff))
	mechopsperm.ResetModeCache()
	t.Cleanup(mechopsperm.ResetModeCache)

	name := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(t.Name())
	dsn := fmt.Sprintf("file:perf_%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}

	repo := store.New(db)
	port := newPerfFakeReportPort()
	domain := biz.New(biz.Options{
		Performance:  repo,
		ReportRuns:   repo,
		Orders:       repo,
		PeriodReport: port,
		Log:          perfTestLogger(),
	})
	audits := &qaKnowAudit{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(audits, nil)))
	router.Use(perfTenant(7001, role, super))
	New(svc.New(domain, nil)).Register(router)
	return &perfStack{router: router, db: db, repo: repo, audits: audits, port: port}
}

func (s *perfStack) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

func (s *perfStack) countAudit(action string) int {
	n := 0
	for _, row := range s.audits.rows {
		if row.Action == action {
			n++
		}
	}
	return n
}

// countAuditOK 数某个 action 的**成功**审计行。
//
// 为什么按 status 分：失败也留痕（auditFailure 用的是同一个 action），所以
// "记了几条"必须说清是"成功几条"还是"总共几条" —— 只数 action 会把一次 409
// 的失败行算成"多记了一条成功"。
func (s *perfStack) countAuditOK(action string) int {
	n := 0
	for _, row := range s.audits.rows {
		if row.Action == action && row.Status == "success" {
			n++
		}
	}
	return n
}

func (s *perfStack) lastAudit(action string) *auditmodel.Log {
	var out *auditmodel.Log
	for i := range s.audits.rows {
		if s.audits.rows[i].Action == action {
			out = &s.audits.rows[i]
		}
	}
	return out
}

// perfSeedOrder 直接落一行工单（这条用例只需要绩效能读到它）。
func (s *perfStack) seedOrder(t *testing.T, o *mechops.WorkOrder) *mechops.WorkOrder {
	t.Helper()
	if o.OrderNo == "" {
		o.OrderNo = fmt.Sprintf("MO-%d", perfSeedSeq.Add(1))
	}
	if o.Title == "" {
		o.Title = "绩效用例工单"
	}
	if o.LevelCode == "" {
		o.LevelCode = mechops.LevelP3
	}
	if o.Status == "" {
		o.Status = mechops.OrderPending
	}
	if o.PropsJSON == "" {
		o.PropsJSON = "{}"
	}
	if o.ResourceIDsJSON == "" {
		o.ResourceIDsJSON = "[]"
	}
	if o.ImpactScopeJSON == "" {
		o.ImpactScopeJSON = "{}"
	}
	if o.AttachmentsJSON == "" {
		o.AttachmentsJSON = "[]"
	}
	if o.ReviewJSON == "" {
		o.ReviewJSON = "{}"
	}
	if err := s.db.Create(o).Error; err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return o
}

// perfView 是 GET /performance 响应的测试侧视图（只取断言要用的字段）。
type perfView struct {
	PeriodKey string `json:"period_key"`
	ScopeKey  string `json:"scope_key"`
	Source    string `json:"source"`
	Locked    bool   `json:"locked"`
	AsOf      string `json:"as_of"`
	Cohort    struct {
		Received  int64 `json:"received"`
		Cancelled int64 `json:"cancelled"`
		Effective int64 `json:"effective"`
	} `json:"cohort"`
	Dimensions []struct {
		Dim     string `json:"dim"`
		Label   string `json:"label"`
		Buckets []struct {
			Bucket   string         `json:"bucket"`
			Label    string         `json:"label"`
			Additive map[string]any `json:"additive"`
		} `json:"buckets"`
		Total struct {
			Additive map[string]any `json:"additive"`
		} `json:"total"`
	} `json:"dimensions"`
}

// ---------------------------------------------------------------------------
// ① V 看不了绩效、导不出（键级 403 + 一条 denied 审计）
// ---------------------------------------------------------------------------

// TestPerformanceRoutesAreKeyGated 逐条打 13 个端点，V（viewer）必须全部 403。
//
// 为什么"不能看绩效"是 P0：PRD P0-3.1/3.2 明写 V 角色不可见绩效、不可导出。
// 而那 5 条写路由挂的是同一个读键 —— 所以"读键能拒"就是"写也被拒"。
func TestPerformanceRoutesAreKeyGated(t *testing.T) {
	stack := newPerfStack(t, biz.RoleViewer, false)

	cases := []struct {
		method, path, body string
	}{
		{"GET", "/v1/mechops/performance?period=2026-11", ""},
		{"GET", "/v1/mechops/performance/locks", ""},
		{"POST", "/v1/mechops/performance/locks", `{"period":"2026-11"}`},
		{"GET", "/v1/mechops/performance/export?period=2026-11", ""},
		{"GET", "/v1/mechops/reports/schedules", ""},
		{"POST", "/v1/mechops/reports/schedules", `{"kind":"daily"}`},
		{"PATCH", "/v1/mechops/reports/schedules/1", `{"enabled":true}`},
		{"POST", "/v1/mechops/reports/schedules/1/run-now", ""},
		{"POST", "/v1/mechops/reports/runs", `{"type":"ad_hoc"}`},
		{"GET", "/v1/mechops/reports/runs", ""},
		{"GET", "/v1/mechops/reports/runs/1", ""},
		{"POST", "/v1/mechops/reports/runs/1/redeliver", ""},
		{"GET", "/v1/mechops/reports/cost-analysis", ""},
	}
	for _, c := range cases {
		before := stack.countAudit("mechops:performance:list")
		rec := stack.do(t, c.method, c.path, c.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d，want 403（V 没有 performance:list）", c.method, c.path, rec.Code)
		}
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Code != "mechops.forbidden" {
			t.Fatalf("%s %s code = %q，want mechops.forbidden", c.method, c.path, body.Code)
		}
		if got := stack.countAudit("mechops:performance:list"); got != before+1 {
			t.Fatalf("%s %s 应当恰好产生 1 条 denied 审计（before=%d after=%d）", c.method, c.path, before, got)
		}
	}
	// 键级拒绝没有对象，所以 center 为空、deny_code 必须非空（P0-6.3）。
	last := stack.lastAudit("mechops:performance:list")
	if last == nil {
		t.Fatal("没有 denied 审计行")
	}
	if last.DenyCode != "no_key" {
		t.Fatalf("deny_code = %q，want no_key（键面拒的，不是行级）", last.DenyCode)
	}
}

// ---------------------------------------------------------------------------
// ② 五维之和 = 总量（响应自带对账字段）+ 锁定 → 409 → source 变 snapshot
// ---------------------------------------------------------------------------

// TestPerformanceLockFreezesAndRejectsSecondLock 是验收 ①② 的 HTTP 侧。
//
// 断言：
//
//	· 五个维度的 total **逐列相等**，且每个维度 Σ buckets == total（只看响应）
//	· POST 锁 → 200；再 POST → 409 mechops.period_locked（details 带既有锁信息）
//	· 锁定后 GET 的 source = snapshot
//	· 未锁时 source = live（先验前者，再锁）
func TestPerformanceLockFreezesAndRejectsSecondLock(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	created := time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC)
	resolved := created.Add(30 * time.Minute)
	// 一张孤儿单（资源不存在）+ 一张取消单：两条最容易实现错的边界。
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderResolved, CreatedAt: created, ResolvedAt: &resolved,
	})
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderCancelled, CreatedAt: created.Add(time.Hour),
	})

	// ① 未锁 → live
	rec := stack.do(t, "GET", "/v1/mechops/performance?period=2026-11", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET performance: %d %s", rec.Code, rec.Body.String())
	}
	var live perfView
	if err := json.Unmarshal(rec.Body.Bytes(), &live); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if live.Source != "live" || live.Locked {
		t.Fatalf("未锁时 source=%q locked=%v，want live/false", live.Source, live.Locked)
	}
	if len(live.Dimensions) != 5 {
		t.Fatalf("维度数 = %d，want 5", len(live.Dimensions))
	}
	if live.Cohort.Received != 2 || live.Cohort.Cancelled != 1 || live.Cohort.Effective != 1 {
		t.Fatalf("cohort = %+v，want 2/1/1", live.Cohort)
	}
	assertFiveDimInvariant(t, live)

	// ② 锁定 → 200
	rec = stack.do(t, "POST", "/v1/mechops/performance/locks",
		`{"period":"2026-11","scope":"all","note":"月末关账"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("lock: %d %s", rec.Code, rec.Body.String())
	}
	var lockRes struct {
		Locked   bool   `json:"locked"`
		Buckets  int    `json:"buckets"`
		AsOf     string `json:"as_of"`
		LockedBy uint64 `json:"locked_by"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lockRes); err != nil {
		t.Fatalf("decode lock: %v", err)
	}
	if !lockRes.Locked || lockRes.Buckets == 0 {
		t.Fatalf("锁定结果：%+v", lockRes)
	}
	if lockRes.LockedBy != 7001 {
		t.Fatalf("locked_by = %d，want 7001（调用者）", lockRes.LockedBy)
	}
	if got := stack.countAuditOK(auditmodel.ActionMechopsPerformanceLock); got != 1 {
		t.Fatalf("锁定应当产生 1 条成功审计，得到 %d", got)
	}

	// ③ 重复锁 → 409（details 带既有锁信息）
	rec = stack.do(t, "POST", "/v1/mechops/performance/locks", `{"period":"2026-11","scope":"all"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复锁 = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 409: %v", err)
	}
	if errBody.Code != "mechops.period_locked" {
		t.Fatalf("code = %q，want mechops.period_locked（不是 mechops.conflict）", errBody.Code)
	}
	for _, k := range []string{"locked_at", "locked_by", "as_of"} {
		if _, ok := errBody.Details[k]; !ok {
			t.Fatalf("409 details 缺 %q：%v", k, errBody.Details)
		}
	}
	if next := stack.countAuditOK(auditmodel.ActionMechopsPerformanceLock); next != 1 {
		t.Fatalf("重复锁失败不该多记一条 success 审计（成功 %d 条）", next)
	}
	// 但失败要留痕：那条 409 必须有一条 failure 行（否则"什么时候被拒过"无从查）。
	if got := stack.countAudit(auditmodel.ActionMechopsPerformanceLock); got != 2 {
		t.Fatalf("锁定动作的审计行 = %d 条，want 2（1 成功 + 1 失败）", got)
	}

	// ④ 已锁 → source = snapshot
	rec = stack.do(t, "GET", "/v1/mechops/performance?period=2026-11", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET after lock: %d", rec.Code)
	}
	var snap perfView
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Source != "snapshot" || !snap.Locked {
		t.Fatalf("已锁时 source=%q locked=%v，want snapshot/true", snap.Source, snap.Locked)
	}
	if snap.Cohort.Received != 2 {
		t.Fatalf("快照的 received = %d，want 2", snap.Cohort.Received)
	}
	// 已锁后的行仍满足不变量（读路径那条护栏）。
	assertFiveDimInvariant(t, snap)

	// ⑤ 锁后新增工单**不改快照**，但要在 drift 里看得见。
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created.Add(2 * time.Hour),
	})
	rec = stack.do(t, "GET", "/v1/mechops/performance?period=2026-11", "")
	var after perfView
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if after.Cohort.Received != 2 {
		t.Fatalf("锁定后快照变了：received = %d，want 2（**不可改**）", after.Cohort.Received)
	}
}

// assertFiveDimInvariant 只看响应断言「五维之和 = 总量」与「五维总量逐列相等」。
//
// 这就是验收里的那条不变量在客户端能验的全部 —— 不连库、不看快照表。
func assertFiveDimInvariant(t *testing.T, v perfView) {
	t.Helper()
	var ref map[string]any
	for _, d := range v.Dimensions {
		sum := map[string]float64{}
		for _, b := range d.Buckets {
			for k, raw := range b.Additive {
				f, _ := raw.(float64)
				sum[k] += f
			}
		}
		for k, raw := range d.Total.Additive {
			want, _ := raw.(float64)
			if got := sum[k]; got != want {
				t.Fatalf("%s 的 %s：Σ 桶 %v ≠ total %v", d.Dim, k, got, want)
			}
		}
		if ref == nil {
			ref = d.Total.Additive
			continue
		}
		for k, raw := range ref {
			want, _ := raw.(float64)
			gotRaw := d.Total.Additive[k]
			got, _ := gotRaw.(float64)
			if got != want {
				t.Fatalf("%s 的总量与 center 维的 %s 不等：%v vs %v（五个维度划的是同一批工单）",
					d.Dim, k, got, want)
			}
		}
	}
	if ref == nil {
		t.Fatal("响应里没有任何维度")
	}
}

// ---------------------------------------------------------------------------
// ③ 导出留痕（CSV 带 BOM + CRLF + 一条审计）
// ---------------------------------------------------------------------------

// TestPerformanceExportCsvAndAudit 是 FR-704「导出留痕」的 HTTP 侧。
func TestPerformanceExportCsvAndAudit(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	created := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created,
	})

	rec := stack.do(t, "GET", "/v1/mechops/performance/export?period=2026-11&scope=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\ufeff") {
		t.Fatal("CSV 必须以 UTF-8 BOM 开头（Excel on Windows 才不乱码）")
	}
	if !strings.Contains(body, "\r\n") {
		t.Fatal("CSV 必须是 CRLF 行尾")
	}
	// 未锁 → 文件名带 -live（CSV 里塞注释行会破坏 encoding/csv 的消费方）。
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "-live") {
		t.Fatalf("未锁导出的文件名应带 -live：%q", cd)
	}
	// 表头必须是固定的那一份。
	if !strings.Contains(body, "dim,bucket,bucket_label,received,cancelled,resolved") {
		t.Fatalf("表头不对：%q", firstLine(body))
	}

	if got := stack.countAudit(auditmodel.ActionMechopsPerformanceExport); got != 1 {
		t.Fatalf("导出必须产生恰好 1 条审计，得到 %d", got)
	}
	row := stack.lastAudit(auditmodel.ActionMechopsPerformanceExport)
	if row == nil {
		t.Fatal("没有导出审计行")
	}
	for _, key := range []string{`"source"`, `"period_key"`, `"rows"`} {
		if !strings.Contains(row.PayloadJSON, key) {
			t.Fatalf("导出审计 payload 缺 %s：%s", key, row.PayloadJSON)
		}
	}
	if !strings.Contains(row.PayloadJSON, `"source":"live"`) {
		t.Fatalf("未锁导出的审计 payload.source 必须是 live：%s", row.PayloadJSON)
	}
}

// firstLine 取 CSV 的第一行（去掉 BOM）。
func firstLine(s string) string {
	s = strings.TrimPrefix(s, "\ufeff")
	if i := strings.Index(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// ---------------------------------------------------------------------------
// ④ ad_hoc 幂等：同周期不产生第二行
// ---------------------------------------------------------------------------

// TestAdHocTriggerIsIdempotent 是 FR-705 验收「同周期不产生第二行」的 HTTP 侧。
//
// 关键断言是 `port.triggers == 1`：第二次触发**一次都没调平台的生成** ——
// 调了就等于在平台上建了第二份产物（"不产生第二行"就没有载体了）。
func TestAdHocTriggerIsIdempotent(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	body := `{"type":"ad_hoc","from":"2026-11-01T00:00:00Z","to":"2026-11-30T23:59:59Z","scope":"all"}`

	rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("first trigger: %d %s", rec.Code, rec.Body.String())
	}
	var first struct {
		ID         uint64 `json:"id"`
		PeriodKey  string `json:"period_key"`
		ReportType string `json:"report_type"`
		Existing   bool   `json:"existing"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if first.Existing {
		t.Fatal("第一次触发不该标 existing")
	}
	// period_key 必须按日历格子归一（不是 period_start 原样）。
	if first.PeriodKey != "20261101T0000-20261130T2359" {
		t.Fatalf("period_key = %q，want 20261101T0000-20261130T2359", first.PeriodKey)
	}
	if first.ReportType != "ad_hoc" {
		t.Fatalf("report_type = %q", first.ReportType)
	}
	if stack.port.triggers != 1 {
		t.Fatalf("第一次触发应当调一次平台生成，得到 %d", stack.port.triggers)
	}

	// 第二次同窗口 → 200 existing=true，**且不再调平台生成**。
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("second trigger: %d %s", rec.Code, rec.Body.String())
	}
	var second struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !second.Existing {
		t.Fatal("第二次同窗口触发必须标 existing=true（幂等）")
	}
	if second.ID != first.ID {
		t.Fatalf("幂等命中必须返回**同一行**：first=%d second=%d", first.ID, second.ID)
	}
	if stack.port.triggers != 1 {
		t.Fatalf("幂等命中时一次都不该调平台生成，实际调了 %d 次", stack.port.triggers)
	}
	// 跑批表里只有一行。
	var n int64
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("mechops_report_runs = %d 行，want 1（同周期不产生第二行）", n)
	}
	// 两次触发各留一条审计（第二次的 payload 带 existing=true）。
	if got := stack.countAudit(auditmodel.ActionMechopsReportTrigger); got != 2 {
		t.Fatalf("触发审计 = %d 条，want 2", got)
	}
}

// TestAdHocWindowTooWide 验 366 天上限（400，不是静默接受）。
func TestAdHocWindowTooWide(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs",
		`{"type":"ad_hoc","from":"2025-01-01T00:00:00Z","to":"2026-11-30T00:00:00Z","scope":"all"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("超宽窗口 = %d，want 400：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.report_window_too_wide" {
		t.Fatalf("code = %q", body.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 重发：上限 3 次，第 4 次 409
// ---------------------------------------------------------------------------

// TestRedeliverIsCappedAtThree 是 D-3（手动重试，上限 3，每次一条审计）。
func TestRedeliverIsCappedAtThree(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	// 造一条 ready 的跑批（重发要有内容可发）。
	if err := stack.db.Create(&mechops.ReportRun{
		ReportType: "ad_hoc",
		PeriodKey:  "20261101T0000-20261130T2359",
		PeriodFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeriodTo:   time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC),
		ScopeKey:   "all",
		ReportID:   "rpt-1",
		Status:     mechops.ReportRunReady,
		CreatedBy:  7001,
	}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	var run mechops.ReportRun
	if err := stack.db.Where("period_key = ?", "20261101T0000-20261130T2359").Take(&run).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	// ad_hoc 没有排期 → 没有渠道 → 400（"发给谁"没配过，猜一个比报错糟）。
	rec := stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ad_hoc 重发 = %d，want 400（无渠道）：%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.report_no_channels" {
		t.Fatalf("code = %q，want mechops.report_no_channels", errBody.Code)
	}

	// 挂一个带渠道的排期，再跑三次成功、第四次 409。
	sched, err := stack.port.CreateSchedule(context.Background(), biz.ReportScheduleCreate{
		Name: "月报", Kind: "monthly", CronSpec: "0 0 1 * *", Timezone: "UTC",
		ScopeKey: "all", ChannelIDs: []uint64{9, 10}, CreatedBy: 7001,
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	if err := stack.db.Model(&mechops.ReportRun{}).Where("id = ?", run.ID).
		Update("schedule_id", sched.ID).Error; err != nil {
		t.Fatalf("bind schedule: %v", err)
	}
	for i := 1; i <= 3; i++ {
		rec = stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次重发 = %d：%s", i, rec.Code, rec.Body.String())
		}
		var res struct {
			Attempt       int    `json:"attempt"`
			DeliveryState string `json:"delivery_state"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Attempt != i {
			t.Fatalf("attempt = %d，want %d", res.Attempt, i)
		}
		if res.DeliveryState != "sent" {
			t.Fatalf("delivery_state = %q，want sent", res.DeliveryState)
		}
	}
	if stack.port.redelivers != 3 {
		t.Fatalf("平台重投 %d 次，want 3", stack.port.redelivers)
	}
	// 重发用的是**同一批渠道**。
	if len(stack.port.lastChannels) != 2 {
		t.Fatalf("重发渠道 = %v，want 排期那两个", stack.port.lastChannels)
	}
	// 第四次 → 409。
	rec = stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("第 4 次重发 = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.report_redeliver_exhausted" {
		t.Fatalf("code = %q，want mechops.report_redeliver_exhausted", errBody.Code)
	}
	// 每次重发（含失败那次）都留审计。
	// 5 行 = 无渠道那次 400 + 3 次成功 + 第 4 次 409（**每次**都要留痕）。
	if got := stack.countAudit(auditmodel.ActionMechopsReportRedeliver); got != 5 {
		t.Fatalf("重发审计 = %d 条，want 5（400 + 3 成功 + 409）", got)
	}
	if got := stack.countAuditOK(auditmodel.ActionMechopsReportRedeliver); got != 3 {
		t.Fatalf("重发成功审计 = %d 条，want 3", got)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 排期：建 / 改 / 重复 409
// ---------------------------------------------------------------------------

// TestReportScheduleCrud 验排期的建、改、重复 409 与"ad_hoc 不能当排期"。
func TestReportScheduleCrud(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)

	rec := stack.do(t, "POST", "/v1/mechops/reports/schedules",
		`{"kind":"monthly","scope":"dom:G3","channel_ids":[3]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create schedule: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID       uint64 `json:"id"`
		ScopeKey string `json:"scope_key"`
		Kind     string `json:"kind"`
		Enabled  bool   `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ScopeKey != "dom:G3" || created.Kind != "monthly" || !created.Enabled {
		t.Fatalf("建排期结果不对：%+v", created)
	}

	// 同 type + 同 scope 再建一条 → 409（details 给既有 id）。
	rec = stack.do(t, "POST", "/v1/mechops/reports/schedules",
		`{"kind":"monthly","scope":"dom:G3"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复排期 = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.report_schedule_duplicate" {
		t.Fatalf("code = %q", errBody.Code)
	}
	if _, ok := errBody.Details["existing_schedule_id"]; !ok {
		t.Fatalf("details 应当给既有 id：%v", errBody.Details)
	}

	// ad_hoc 不是排期 → 400。
	rec = stack.do(t, "POST", "/v1/mechops/reports/schedules", `{"kind":"ad_hoc"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ad_hoc 排期 = %d，want 400", rec.Code)
	}

	// PATCH 启停。
	rec = stack.do(t, "PATCH", fmt.Sprintf("/v1/mechops/reports/schedules/%d", created.ID),
		`{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch schedule: %d %s", rec.Code, rec.Body.String())
	}
	var patched struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched.Enabled {
		t.Fatal("启停没生效")
	}
	// 空 PATCH → 400（"一个字段都没带"不能静默返回改好了）。
	rec = stack.do(t, "PATCH", fmt.Sprintf("/v1/mechops/reports/schedules/%d", created.ID), `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("空 PATCH = %d，want 400", rec.Code)
	}
	// 列表能列出它。
	rec = stack.do(t, "GET", "/v1/mechops/reports/schedules", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list schedules: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "dom:G3") {
		t.Fatalf("列表里没有刚建的排期：%s", rec.Body.String())
	}
	// 建与改共用 mechops_report_schedule 一个 action（折叠规则）。
	if got := stack.countAudit(auditmodel.ActionMechopsReportSchedule); got < 4 {
		t.Fatalf("排期审计 = %d 条（建/重复失败/空 PATCH 失败/改），want ≥4", got)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 成本分析：overall 与 /orders/cost-summary 同口径
// ---------------------------------------------------------------------------

// TestCostAnalysisMatchesOrderCostSummary 是 FR-705 验收「单均成本可复算」的
// 直接判据：同一窗口下两个端点的 overall 必须**逐字段相等**。
//
// 空窗口也算一次（两边都为零值、平均值为 null）—— 那是最容易被写错的一档：
// 一边给 0、一边给 null 就会暴露"分母为 0 的处理不一致"。
func TestCostAnalysisMatchesOrderCostSummary(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	rec := stack.do(t, "GET",
		fmt.Sprintf("/v1/mechops/reports/cost-analysis?group_by=fa&from=%s&to=%s",
			from.Format(time.RFC3339), to.Format(time.RFC3339)), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cost-analysis: %d %s", rec.Code, rec.Body.String())
	}
	var view struct {
		GroupBy string         `json:"group_by"`
		Overall map[string]any `json:"overall"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.GroupBy != "fa" {
		t.Fatalf("group_by = %q", view.GroupBy)
	}

	rec = stack.do(t, "GET",
		fmt.Sprintf("/v1/mechops/orders/cost-summary?from=%s&to=%s",
			from.Format(time.RFC3339), to.Format(time.RFC3339)), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cost-summary: %d %s", rec.Code, rec.Body.String())
	}
	var summary struct {
		Overall map[string]any `json:"overall"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for k, want := range summary.Overall {
		got, ok := view.Overall[k]
		if !ok {
			t.Fatalf("cost-analysis 的 overall 缺字段 %q", k)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("overall.%s = %v，而 /orders/cost-summary 给 %v —— 两个页面的单均成本必须相等",
				k, got, want)
		}
	}
	// 闭集外的 group_by → 400。
	rec = stack.do(t, "GET", "/v1/mechops/reports/cost-analysis?group_by=level", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 group_by = %d，want 400", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 生成失败之后的重跑（team-lead 裁定的可用性修复）
// ---------------------------------------------------------------------------

// TestAdHocRetryAfterFailureRegeneratesSameRow 是「failed 之后同周期还能拿到报表」。
//
// 修的缺陷：生成失败 → run 落 failed（report_id 为空）→ 同周期再触发走幂等分支
// 返回那条 failed 行 → redeliver 要求 status=ready → 409 report_not_ready。
// 结论是**这个周期永久拿不到报表**（只能等下个周期或换 scope 绕过）。而生成失败
// 多半是瞬时故障（DB 抖动 / 平台报错），没有重试入口意味着那一期报表永久缺失。
//
// 新语义（**「同周期不产生第二行」一个字都没松**）：
//
//	① 首次失败 → 落 1 行 failed + error_msg、report_id 为空（行为不变）
//	② 同周期再触发 → **重跑**，仍是同一行（id 不变、表里仍 1 行）
//	   → existing=false + retried=true（"命中了旧行"与"这次确实又生成了一次"
//	     是两件事：existing=true 会告诉客户端"什么都没发生"）
//	   → status=pending、error_msg 清空、report_id 换上新的
//	③ 再一次触发（这次状态是 pending）→ 幂等命中，**生成器一次都不再被调**
func TestAdHocRetryAfterFailureRegeneratesSameRow(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	body := `{"type":"ad_hoc","from":"2026-11-01T00:00:00Z","to":"2026-11-30T23:59:00Z","scope":"all"}`

	// ① 平台生成端挂了。
	stack.port.mu.Lock()
	stack.port.triggerErr = fmt.Errorf("platform generator is down")
	stack.port.mu.Unlock()
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code == http.StatusOK {
		t.Fatalf("生成失败却返回 200：%s", rec.Body.String())
	}
	var runs []mechops.ReportRun
	if err := stack.db.Find(&runs).Error; err != nil {
		t.Fatalf("read runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("跑批行 = %d，want 1（失败也必须留一行）", len(runs))
	}
	if runs[0].Status != mechops.ReportRunFailed {
		t.Fatalf("status = %q，want failed", runs[0].Status)
	}
	if !strings.Contains(runs[0].ErrorMsg, "generator is down") {
		t.Fatalf("error_msg = %q，没带上失败原因", runs[0].ErrorMsg)
	}
	if runs[0].ReportID != "" {
		t.Fatalf("失败的跑批不该有 report_id，得到 %q", runs[0].ReportID)
	}
	failedID := runs[0].ID
	if stack.port.triggers != 1 {
		t.Fatalf("失败那次也算一次调用：triggers = %d，want 1", stack.port.triggers)
	}

	// ② 生成端恢复 → 同周期再触发必须**真的重跑**（同 id、不新建行）。
	stack.port.mu.Lock()
	stack.port.triggerErr = nil
	stack.port.mu.Unlock()
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("重触发 = %d：%s", rec.Code, rec.Body.String())
	}
	var again struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Retried  bool   `json:"retried"`
		Status   string `json:"status"`
		ReportID string `json:"report_id"`
		ErrorMsg string `json:"error_msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &again); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if again.ID != failedID {
		t.Fatalf("重跑必须是**同一行**：id = %d，want %d", again.ID, failedID)
	}
	if again.Existing {
		t.Fatal("重跑那次不能标 existing=true（这次确实又生成了一次）")
	}
	if !again.Retried {
		t.Fatal("重跑那次必须标 retried=true（审计与客户端靠它区分首次/重试）")
	}
	if again.Status != mechops.ReportRunPending {
		t.Fatalf("重跑成功之后 status = %q，want pending（生成器回头把它翻 ready）", again.Status)
	}
	if again.ReportID == "" {
		t.Fatal("重跑成功必须绑上新的 report_id")
	}
	if again.ErrorMsg != "" {
		t.Fatalf("上一次的失败原因必须清掉，否则会被读成「这次也失败了同一句」：%q", again.ErrorMsg)
	}
	if stack.port.triggers != 2 {
		t.Fatalf("重跑必须真的调一次平台生成：triggers = %d，want 2", stack.port.triggers)
	}
	// 表里仍然只有 1 行 —— 「同周期不产生第二行」的核心不变量。
	var n int64
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("跑批行 = %d，want 1（重跑写的是同一行）", n)
	}
	var row mechops.ReportRun
	if err := stack.db.Where("id = ?", failedID).Take(&row).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if row.Status != mechops.ReportRunPending || row.ErrorMsg != "" || row.ReportID == "" {
		t.Fatalf("库里那一行没跟着变：%+v", row)
	}

	// ③ 这一次状态是 pending（不是 failed）→ 幂等命中，**不再生成**。
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("第三次触发 = %d", rec.Code)
	}
	var third struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Retried  bool   `json:"retried"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &third); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !third.Existing || third.Retried || third.ID != failedID {
		t.Fatalf("pending 的 run 再次触发必须幂等命中：%+v", third)
	}
	if stack.port.triggers != 2 {
		t.Fatalf("幂等命中不该再调平台生成：triggers = %d，want 2", stack.port.triggers)
	}

	// 审计：四次请求（1 失败 + 1 重跑 + 1 幂等命中）共用 report_trigger 一个 action，
	// 重跑那次靠 payload.retry_of_failed 才分得出来（**不新增第二个 action**）。
	if got := stack.countAudit(auditmodel.ActionMechopsReportTrigger); got != 3 {
		t.Fatalf("触发审计 = %d 条，want 3", got)
	}
	retryAudits := 0
	for _, row := range stack.audits.rows {
		if row.Action == auditmodel.ActionMechopsReportTrigger &&
			strings.Contains(row.PayloadJSON, `"retry_of_failed":true`) {
			retryAudits++
		}
	}
	if retryAudits != 1 {
		t.Fatalf("带 retry_of_failed 的审计 = %d 条，want 1（只有重跑那一次）", retryAudits)
	}
}

// TestReadyRunIsNotRegenerated 是上面那条的**边界**：已经 ready 的周期不许重跑。
//
// 为什么这条边界必须钉死：给 failed 开放重跑的同时很容易顺手把 ready 也放开
// （"反正都是状态不对"）。但 ready 的含义是"这一期已经出过报表了" —— 重跑等于
// 用今天的数覆盖已发布的结论，而锁定语义（D-2：锁后不可改、补录算下一期）
// 正是靠"不重算"成立的。
func TestReadyRunIsNotRegenerated(t *testing.T) {
	stack := newPerfStack(t, biz.RoleAdmin, true)
	if err := stack.db.Create(&mechops.ReportRun{
		ReportType: "ad_hoc",
		PeriodKey:  "20261101T0000-20261130T2359",
		PeriodFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		PeriodTo:   time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC),
		ScopeKey:   "all",
		ReportID:   "rpt-ready-1",
		Status:     mechops.ReportRunReady,
		CreatedBy:  7001,
	}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	var run mechops.ReportRun
	if err := stack.db.Where("period_key = ?", "20261101T0000-20261130T2359").Take(&run).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}

	rec := stack.do(t, "POST", "/v1/mechops/reports/runs",
		`{"type":"ad_hoc","from":"2026-11-01T00:00:00Z","to":"2026-11-30T23:59:00Z","scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("ready 的周期再触发 = %d：%s", rec.Code, rec.Body.String())
	}
	var again struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Retried  bool   `json:"retried"`
		Status   string `json:"status"`
		ReportID string `json:"report_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &again); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if again.ID != run.ID {
		t.Fatalf("id = %d，want %d", again.ID, run.ID)
	}
	if !again.Existing {
		t.Fatal("ready 的 run 再触发必须 existing=true（幂等命中）")
	}
	if again.Retried {
		t.Fatal("ready 的 run 不许标 retried=true（那等于把已发布的结论重算一遍）")
	}
	if again.Status != mechops.ReportRunReady {
		t.Fatalf("status = %q，want ready（幂等命中不该改历史）", again.Status)
	}
	if again.ReportID != "rpt-ready-1" {
		t.Fatalf("report_id = %q，want 原值 rpt-ready-1", again.ReportID)
	}
	if stack.port.triggers != 0 {
		t.Fatalf("ready 的周期不许再调平台生成：triggers = %d，want 0", stack.port.triggers)
	}
}
