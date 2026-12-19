package mechops

// ---------------------------------------------------------------------------
// QA 独立验证 S3-C（T-49 五维绩效 / T-50 周期报表）—— HTTP 边界
//
// 这一层只放**必须在边界上才能成立**的断言：
//
//	① 孤儿单 + 软删资源 + 空 dom 三类行同时在场时，读绩效**必须 200**。
//	   把任何一个 LEFT JOIN 写成 INNER 都会让行数变少 → A/B 两条算法路径分叉
//	   → 读 500（锁 409）。这是"五维之和 = 总量"这条验收唯一能被打破的入口，
//	   所以断言的靶子是**状态码**，不是那个恒等式。
//	② 快照里若有一维的总量与其余四维不等，读路径必须 500 而不是"静默取一边"；
//	   而且它不能被悄悄重锁覆盖（重锁给 409）。
//	③ ad_hoc 的幂等：同一日历格子内换秒 → 同一行；换格子 → 新的一行。
//	   并且 —— "先插 run 再触发生成"是可以被观测的（生成时库里已经有 run）。
//	④ 重发 ≠ 重算：重发过程中平台生成器一次都不被调、report_id 不变；
//	   投递失败**不回退** status（不阻断）。
//	⑤ 单均成本三口径各自出表，overall 与 /orders/cost-summary 逐字段相等，
//	   而且数值能用手算复算（独立于两个端点互相印证）。
//	⑥ 导出留痕：payload 记 {period_key, scope_key, source, dims, rows}，
//	   **不记导出正文**。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// ---------------------------------------------------------------------------
// 可观测的平台生成替身
// ---------------------------------------------------------------------------

// qaS3cPort 在既有替身外面补两件可观测性：
//
//	runsAtTrigger  生成被调用的**那一刻**库里已经有几条 run（验"先插 run 再生成"）
//	triggerErr     让生成端失败（验"生成失败留下可见的 failed 行"）
type qaS3cPort struct {
	*perfFakeReportPort
	mu          sync.Mutex
	db          *gorm.DB
	triggerErr  error
	runsAtTrigs []int64
}

func (p *qaS3cPort) TriggerNow(ctx context.Context, t biz.ReportTrigger) (biz.ReportTriggerResult, error) {
	p.mu.Lock()
	var n int64
	if p.db != nil {
		_ = p.db.Model(&mechops.ReportRun{}).Count(&n).Error
	}
	p.runsAtTrigs = append(p.runsAtTrigs, n)
	err := p.triggerErr
	p.mu.Unlock()
	if err != nil {
		return biz.ReportTriggerResult{}, err
	}
	return p.perfFakeReportPort.TriggerNow(ctx, t)
}

// qaS3cStack 是自带替身的成套栈（newPerfStack 的端口是固定的，这里要自己的）。
type qaS3cStack struct {
	router chi.Router
	db     *gorm.DB
	repo   *store.Repo
	audits *qaKnowAudit
	port   *qaS3cPort
	base   *perfFakeReportPort
}

// qaS3cSeq 是资源编码 / 工单号的唯一序号源（Windows 时钟粒度约 15ms）。
var qaS3cSeq atomic.Uint64

func qaS3cLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newQAS3cStack(t *testing.T, role string, super bool) *qaS3cStack {
	t.Helper()
	t.Setenv(mechopsperm.EnvMode, string(mechopsperm.ModeOff))
	mechopsperm.ResetModeCache()
	t.Cleanup(mechopsperm.ResetModeCache)

	name := strings.NewReplacer("/", "_", " ", "_", "-", "_").Replace(t.Name())
	dsn := fmt.Sprintf("file:qas3c_%s_%d?mode=memory&cache=shared", name, qaS3cSeq.Add(1))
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
	base := newPerfFakeReportPort()
	port := &qaS3cPort{perfFakeReportPort: base, db: db}
	domain := biz.New(biz.Options{
		Performance:  repo,
		ReportRuns:   repo,
		Orders:       repo,
		PeriodReport: port,
		Log:          qaS3cLogger(),
	})
	audits := &qaKnowAudit{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(audits, nil)))
	router.Use(perfTenant(7001, role, super))
	New(svc.New(domain, nil)).Register(router)
	return &qaS3cStack{router: router, db: db, repo: repo, audits: audits, port: port, base: base}
}

func (s *qaS3cStack) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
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

func (s *qaS3cStack) auditCount(action string) int {
	n := 0
	for _, row := range s.audits.rows {
		if row.Action == action {
			n++
		}
	}
	return n
}

func (s *qaS3cStack) lastAudit(action string) *auditmodel.Log {
	var out *auditmodel.Log
	for i := range s.audits.rows {
		if s.audits.rows[i].Action == action {
			out = &s.audits.rows[i]
		}
	}
	return out
}

// seedOrder 直接落一行工单（本文件的用例只需要绩效/成本能读到它）。
func (s *qaS3cStack) seedOrder(t *testing.T, o *mechops.WorkOrder) *mechops.WorkOrder {
	t.Helper()
	if o.OrderNo == "" {
		o.OrderNo = fmt.Sprintf("QAMO-%d", qaS3cSeq.Add(1))
	}
	if o.Title == "" {
		o.Title = "QA 绩效用例工单"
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

// qaS3cSeedResource 直接落一条资源（HTTP 层只关心绩效读到的列）。
func (s *qaS3cStack) qaS3cSeedResource(t *testing.T, res *mechops.Resource) *mechops.Resource {
	t.Helper()
	if res.ResourceCode == "" {
		res.ResourceCode = fmt.Sprintf("QARES-%d", qaS3cSeq.Add(1))
	}
	if res.Name == "" {
		res.Name = "QA 设备"
	}
	if res.ResourceType == "" {
		res.ResourceType = "camera"
	}
	if res.SectionCode == "" {
		res.SectionCode = "S1"
	}
	if res.SiteCode == "" {
		res.SiteCode = "SITE-QA"
	}
	if err := s.db.Create(res).Error; err != nil {
		t.Fatalf("seed resource: %v", err)
	}
	return res
}

// qaS3cPerfView 是本文件的响应形状。
//
// 可加列一律用 **int64** 解码：如果哪天有人把某个可加列改成 float（或被
// 四舍五入过），Unmarshal 会直接失败 —— 那正是「整数相等」的机器判据。
type qaS3cPerfView struct {
	Source   string     `json:"source"`
	Locked   bool       `json:"locked"`
	LockedAt *time.Time `json:"locked_at"`
	LockedBy *uint64    `json:"locked_by"`
	AsOf     time.Time  `json:"as_of"`
	Cohort   struct {
		Received  int64 `json:"received"`
		Cancelled int64 `json:"cancelled"`
		Effective int64 `json:"effective"`
	} `json:"cohort"`
	Metrics struct {
		Received   int64 `json:"received"`
		Timeliness struct {
			Num    int64 `json:"num"`
			Den    int64 `json:"den"`
			RateBp *int  `json:"rate_bp"`
		} `json:"timeliness"`
		Availability struct {
			Num    int64 `json:"num"`
			Den    int64 `json:"den"`
			RateBp *int  `json:"rate_bp"`
		} `json:"availability"`
	} `json:"metrics"`
	Dimensions []struct {
		Dim     string `json:"dim"`
		Label   string `json:"label"`
		Buckets []struct {
			Bucket   string           `json:"bucket"`
			Label    string           `json:"label"`
			Additive map[string]int64 `json:"additive"`
		} `json:"buckets"`
		Total struct {
			Additive map[string]int64 `json:"additive"`
		} `json:"total"`
	} `json:"dimensions"`
	Drift struct {
		Orders int64 `json:"orders"`
		Stale  bool  `json:"stale"`
	} `json:"drift"`
}

// qaS3cDecodePerf 解码绩效响应（可加列按 int64 解）。
func qaS3cDecodePerf(t *testing.T, rec *httptest.ResponseRecorder) qaS3cPerfView {
	t.Helper()
	var v qaS3cPerfView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode performance view: %v（可加列必须是整数：%T 解码失败说明出现了 float）", err, v)
	}
	return v
}

// qaS3cAssertFiveDimInvariant 逐列断言：Σ 桶 == total（每维）且五维 total 相等。
func qaS3cAssertFiveDimInvariant(t *testing.T, v qaS3cPerfView) {
	t.Helper()
	if len(v.Dimensions) != 5 {
		t.Fatalf("维度数 = %d，want 5", len(v.Dimensions))
	}
	var ref map[string]int64
	var refDim string
	for _, d := range v.Dimensions {
		sum := map[string]int64{}
		for _, b := range d.Buckets {
			for k, n := range b.Additive {
				sum[k] += n
			}
		}
		for k, want := range d.Total.Additive {
			if got := sum[k]; got != want {
				t.Fatalf("维度 %s 的 %s：Σ 桶 %d ≠ total %d", d.Dim, k, got, want)
			}
		}
		if ref == nil {
			ref, refDim = d.Total.Additive, d.Dim
			continue
		}
		for k, want := range ref {
			got, ok := d.Total.Additive[k]
			if !ok {
				t.Fatalf("维度 %s 的 total 缺列 %s", d.Dim, k)
			}
			if got != want {
				t.Fatalf("维度 %s 与 %s 的 %s 不等：%d vs %d（五个维度划的是同一批工单）",
					d.Dim, refDim, k, got, want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ① 孤儿单 / 软删资源 / 空 dom：读绩效必须 200（而不是 500）
// ---------------------------------------------------------------------------

// TestQAS3cPerformanceReadSurvivesOrphansAndSoftDeletedResources
//
// 这是「五维之和 = 总量」这条验收**唯一能被打破的入口**：
//
//	单 A 正常单（资源列齐全）
//	单 B 孤儿单（primary_resource_id 指向不存在的资源）
//	单 C 软删资源（delete_marker = 1）+ 空 dom
//
// 如果把 ListCohortOrders 的任何一个 LEFT JOIN 写成 INNER，行数就会变少，而
// B 路径（CohortTotal，不连资源表）仍然数到 4 张 —— 两条算法路径分叉，读路径
// 当场 500 /mechops.performance_invariant_broken，锁路径 409。
//
// 注意：**光断言"五个维度总量逐列相等"抓不住这个 bug** —— 漏行之后五个维度
// 会一起漏，它们仍然互相相等。所以这条用例的靶子是状态码 200 + 行数。
func TestQAS3cPerformanceReadSurvivesOrphansAndSoftDeletedResources(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	created := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)

	live := stack.qaS3cSeedResource(t, &mechops.Resource{
		Dom: "dom:G3", OwnerTeam: "养护一班",
		Vendor: "海康", Manufacturer: "海康", MaintenanceVendor: "外委甲",
	})
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: live.ID, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created,
	})
	// 孤儿单：资源不存在，班组为空 → team 维 __unassigned__、contractor 维 __self__。
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4_242_424, Dom: "dom:G9", AssigneeTeam: "",
		Status: mechops.OrderPending, CreatedAt: created.Add(time.Hour),
	})
	// 软删资源 + 空 dom → center 维 __unassigned__、supplier/manufacturer 维 __unknown__。
	goneRes := stack.qaS3cSeedResource(t, &mechops.Resource{
		Dom: "dom:G8", Vendor: "已删供应商", Manufacturer: "已删制造商",
		MaintenanceVendor: "已删外委",
	})
	if err := stack.db.Model(&mechops.Resource{}).Where("id = ?", goneRes.ID).
		Update("delete_marker", 1).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: goneRes.ID, Dom: "", AssigneeTeam: "",
		Status: mechops.OrderPending, CreatedAt: created.Add(2 * time.Hour),
	})
	// 第四张单挂着一张"没有资源"的正常 dom（让四个维度各自有两个以上的桶）。
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 7_070_707, Dom: "dom:G3", AssigneeTeam: "养护二班",
		Status: mechops.OrderResolved, CreatedAt: created.Add(3 * time.Hour),
	})
	// 可用率侧也放两条样本（空 dom 的资源）：五个维度在可用率上也要各出一份桶。
	availRes := stack.qaS3cSeedResource(t, &mechops.Resource{Dom: "", OwnerTeam: ""})
	for i, st := range []string{"online", "offline"} {
		if err := stack.db.Create(&mechops.StatusHistory{
			ResourceID: availRes.ID, ToStatus: st, SampleJSON: "{}",
			ObservedAt: created.Add(time.Duration(i) * time.Hour),
		}).Error; err != nil {
			t.Fatalf("seed status history: %v", err)
		}
	}

	rec := stack.do(t, "GET", "/v1/mechops/performance?period=2026-11&scope=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET performance = %d，want 200：%s\n"+
			"（500 说明 A/B 两条算法路径分叉 —— 最典型的原因是把 LEFT JOIN 写成了 INNER）",
			rec.Code, rec.Body.String())
	}
	v := qaS3cDecodePerf(t, rec)
	if v.Source != "live" || v.Locked {
		t.Fatalf("未锁时 source=%q locked=%v", v.Source, v.Locked)
	}
	if v.Cohort.Received != 4 {
		t.Fatalf("cohort.received = %d，want 4（孤儿单与软删资源单都在同期群里）", v.Cohort.Received)
	}
	qaS3cAssertFiveDimInvariant(t, v)

	// 三个哨兵桶都要能在这份响应里看到。
	seen := map[string]map[string]bool{}
	for _, d := range v.Dimensions {
		m := map[string]bool{}
		for _, b := range d.Buckets {
			if b.Bucket == "" {
				t.Fatalf("维度 %s 出现空串桶", d.Dim)
			}
			m[b.Bucket] = true
		}
		seen[d.Dim] = m
	}
	for _, c := range []struct{ dim, bucket string }{
		{mechops.PerfDimCenter, mechops.PerfBucketUnassigned},
		{mechops.PerfDimTeam, mechops.PerfBucketUnassigned},
		{mechops.PerfDimContractor, mechops.PerfBucketSelf},
		{mechops.PerfDimSupplier, mechops.PerfBucketUnknown},
		{mechops.PerfDimManufacturer, mechops.PerfBucketUnknown},
	} {
		if !seen[c.dim][c.bucket] {
			t.Fatalf("响应里看不到维度 %s 的哨兵桶 %s：%v", c.dim, c.bucket, seen[c.dim])
		}
	}
	// 可用率在两个维度上都必须真的被分摊进去（不是只挂在其中一维）。
	for _, d := range v.Dimensions {
		var up, total int64
		for _, b := range d.Buckets {
			up += b.Additive["avail_up_cnt"]
			total += b.Additive["avail_total_cnt"]
		}
		if total != 2 || up != 1 {
			t.Fatalf("维度 %s 的可用率样本 = up %d / total %d，want 1 / 2 —— "+
				"五个维度必须是同一批样本的五个投影", d.Dim, up, total)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 快照不完整 / 不自洽：读路径 500，且不能被悄悄重锁覆盖
// ---------------------------------------------------------------------------

// TestQAS3cBrokenSnapshotIsRefusedOnReadAndCannotBeRelocked
//
// 读路径的不变量破了要给 500（不是静默取一边），因为那说明**代码错了**；
// 而"已经存在快照行"这件事又让重锁给 409 —— 坏快照不会被悄悄换掉一份新的
// （那等于给「锁定后不可改」开后门）。两件事合起来：坏快照必须由人发现。
func TestQAS3cBrokenSnapshotIsRefusedOnReadAndCannotBeRelocked(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)
	now := time.Now().UTC()

	// 直接落一组"不自洽"的快照：center 维 5 张、其余四维 4 张。
	// 这是任何正确写入路径都不会产生的形状 —— 它模拟"某次重构让一维漏了行"。
	for i, dim := range mechops.PerfDims() {
		received := 4
		if i == 0 {
			received = 5
		}
		if err := stack.db.Create(&mechops.PerformanceSnapshot{
			PeriodKey: "2026-11", PeriodFrom: from, PeriodTo: to,
			ScopeKey: "all", Dim: dim, Bucket: "b1", BucketLabel: "b1",
			Received: received, LockedAt: now, LockedBy: 7001, AsOf: now,
		}).Error; err != nil {
			t.Fatalf("seed snapshot: %v", err)
		}
	}

	rec := stack.do(t, "GET", "/v1/mechops/performance?period=2026-11&scope=all", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("读一组不自洽的快照 = %d，want 500：%s\n"+
			"（500 是「我们算错了」的信号；静默取一边会让错的那边永远发现不了）",
			rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 500: %v", err)
	}
	if errBody.Code != "mechops.performance_invariant_broken" {
		t.Fatalf("code = %q，want mechops.performance_invariant_broken（锁 409 / 读 500 是同一个 code）",
			errBody.Code)
	}

	// 重锁：既有的快照行让它给 409（不是把坏数据覆盖成新的）。
	rec = stack.do(t, "POST", "/v1/mechops/performance/locks",
		`{"period":"2026-11","scope":"all"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("对已存在快照的 (period, scope) 重锁 = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.period_locked" {
		t.Fatalf("code = %q，want mechops.period_locked", errBody.Code)
	}
	var n int64
	if err := stack.db.Model(&mechops.PerformanceSnapshot{}).Count(&n).Error; err != nil {
		t.Fatalf("count snapshot: %v", err)
	}
	if n != 5 {
		t.Fatalf("快照行 = %d，want 5（重锁被拒，没有多写也没有覆盖）", n)
	}
}

// ---------------------------------------------------------------------------
// ③ ad_hoc 幂等：同一日历格子内换秒 → 同一行；换格子 → 新行；且"先插 run"
// ---------------------------------------------------------------------------

// TestQAS3cAdHocIdempotentWithinCellButNewAcrossCells
//
// ad_hoc 的 schedule_id 是 NULL，平台 `uniq_report_sched_period` 不去重 NULL ——
// 所以幂等**只能**靠 uk_mrrun_period(report_type, period_key, scope_key)，
// 而 period_key 必须按日历格子归一（分钟粒度压缩窗口）。这条用例打两个方向：
//
//	同一节点内换秒 → 必须复用同一行，且**平台生成器一次都不再被调**
//	换一个节点     → 必须产生新的一行（否则第二个窗口被当幂等命中，根本不生成）
//
// 顺带验"先插 run 再触发生成"：生成器被调用的那一刻，库里已经有那条 run。
func TestQAS3cAdHocIdempotentWithinCellButNewAcrossCells(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)

	first := `{"type":"ad_hoc","from":"2026-11-01T00:00:05Z","to":"2026-11-30T23:59:00Z","scope":"all"}`
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs", first)
	if rec.Code != http.StatusOK {
		t.Fatalf("first trigger = %d：%s", rec.Code, rec.Body.String())
	}
	var r1 struct {
		ID         uint64 `json:"id"`
		PeriodKey  string `json:"period_key"`
		Existing   bool   `json:"existing"`
		ReportType string `json:"report_type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r1); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r1.Existing {
		t.Fatal("第一次触发不该标 existing")
	}
	if r1.PeriodKey != "20261101T0000-20261130T2359" {
		t.Fatalf("period_key = %q，want 20261101T0000-20261130T2359（按日历格子归一）", r1.PeriodKey)
	}
	// 「先插 run 再生成」：生成器被调用的那一刻库里已经有这条 run。
	stack.port.mu.Lock()
	atTrigger := append([]int64{}, stack.port.runsAtTrigs...)
	stack.port.mu.Unlock()
	if len(atTrigger) != 1 || atTrigger[0] != 1 {
		t.Fatalf("触发时库里的 run 数 = %v，want [1]（必须先插 run 再触发生成）", atTrigger)
	}
	if stack.base.triggers != 1 {
		t.Fatalf("平台生成被调 %d 次，want 1", stack.base.triggers)
	}

	// 同一节点内换秒（分钟粒度的压缩窗口把它归一到同一个键）。
	second := `{"type":"ad_hoc","from":"2026-11-01T00:00:59Z","to":"2026-11-30T23:59:30Z","scope":"all"}`
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", second)
	if rec.Code != http.StatusOK {
		t.Fatalf("second trigger = %d：%s", rec.Code, rec.Body.String())
	}
	var r2 struct {
		ID        uint64 `json:"id"`
		PeriodKey string `json:"period_key"`
		Existing  bool   `json:"existing"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !r2.Existing {
		t.Fatalf("同一日历格子内换秒后应当幂等命中，得到 existing=false（period_key=%q）", r2.PeriodKey)
	}
	if r2.ID != r1.ID {
		t.Fatalf("幂等命中必须返回同一行：%d vs %d", r1.ID, r2.ID)
	}
	if stack.base.triggers != 1 {
		t.Fatalf("幂等命中时平台生成一次都不该被调，实际 %d 次（=第二份产物）", stack.base.triggers)
	}

	// 换一个节点（次日）→ 必须是新的一行，而且真的生成。
	third := `{"type":"ad_hoc","from":"2026-11-02T00:00:00Z","to":"2026-11-30T23:59:00Z","scope":"all"}`
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", third)
	if rec.Code != http.StatusOK {
		t.Fatalf("third trigger = %d：%s", rec.Code, rec.Body.String())
	}
	var r3 struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r3); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r3.Existing || r3.ID == r1.ID {
		t.Fatalf("换节点之后应当是新行：existing=%v id=%d（首次 %d）", r3.Existing, r3.ID, r1.ID)
	}
	if stack.base.triggers != 2 {
		t.Fatalf("换节点之后应当再生成一次，实际共 %d 次", stack.base.triggers)
	}

	var n int64
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 2 {
		t.Fatalf("跑批行 = %d，want 2（两个节点各一行，同节点内不产生第二行）", n)
	}
	// 两次「同节点内」的触发各留一条审计（含幂等命中那次）。
	if got := stack.auditCount(auditmodel.ActionMechopsReportTrigger); got != 3 {
		t.Fatalf("触发审计 = %d 条，want 3（三次请求，含一次幂等命中）", got)
	}
}

// TestQAS3cTriggerFailureLeavesVisibleFailedRun
//
// 生成端失败时**不能**留一条空白：run 必须落成 failed 并带 error_msg（可查），
// 而且不能因为失败就多出第二行（唯一索引仍然是裁判）。
//
// ⚠️ 语义已按产品裁定更新（T-50 修正 2c643726）：原来"失败后再触发 = 幂等命中
// 那条 failed 行"把这一期**永久封死**（redeliver 要求 status=ready，它是"投递
// 重试"不是"生成重试"）。现在的裁定是「failed 可以在**同一行上**重跑」：
//
//	existing  retried   含义
//	false     false     首次触发
//	true      false     幂等命中（ready / pending / generating，一次都不生成）
//	false     true      failed 之后的重跑（同一行，这次确实又生成了一次）
//
// 本用例钉新语义，并保留旧断言里仍然成立的那一半（失败留 1 行 / failed /
// error_msg 带原因 / report_id 空 / 全程只有 1 行）。
func TestQAS3cTriggerFailureLeavesVisibleFailedRun(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	stack.port.mu.Lock()
	stack.port.triggerErr = errors.New("platform generator is down")
	stack.port.mu.Unlock()

	body := `{"type":"ad_hoc","from":"2026-11-01T00:00:00Z","to":"2026-11-30T23:59:00Z","scope":"all"}`
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code == http.StatusOK {
		t.Fatalf("生成失败却返回 200：%s", rec.Body.String())
	}

	var runs []mechops.ReportRun
	if err := stack.db.Find(&runs).Error; err != nil {
		t.Fatalf("read runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("跑批行 = %d，want 1（失败也必须留一行，不能是「点了没反应」）", len(runs))
	}
	if runs[0].Status != mechops.ReportRunFailed {
		t.Fatalf("status = %q，want failed", runs[0].Status)
	}
	if !strings.Contains(runs[0].ErrorMsg, "generator is down") {
		t.Fatalf("error_msg = %q，没有带上失败原因", runs[0].ErrorMsg)
	}
	if runs[0].ReportID != "" {
		t.Fatalf("失败的跑批不该有 report_id，得到 %q", runs[0].ReportID)
	}
	// 生成端恢复后，同一周期再触发：幂等命中那条 failed 行（不产生第二行）。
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
	// 重跑**仍然是同一行**：连 INSERT 都没有发生过（"同周期不产生第二行"没松）。
	if again.ID != runs[0].ID {
		t.Fatalf("failed 之后的重跑必须落在同一行：got id=%d want %d", again.ID, runs[0].ID)
	}
	// existing 与 retried 必须成对读：existing=true 承诺"什么都没发生"，而这次
	// 确实又生成了一次 —— 所以 existing=false + retried=true。
	if again.Existing || !again.Retried {
		t.Fatalf("failed 之后的重触发应当重跑：existing 必须 false 且 retried 必须 true，"+
			"得到 existing=%v retried=%v", again.Existing, again.Retried)
	}
	if again.Status != mechops.ReportRunPending {
		t.Fatalf("重跑成功应当把 status 转成 pending（让生成器回头翻 ready），得到 %q", again.Status)
	}
	if again.ReportID == "" {
		t.Fatal("重跑成功应当绑上新的 report_id，得到空串")
	}
	if again.ErrorMsg != "" {
		t.Fatalf("重跑成功必须清掉上一次的失败原因，得到 %q（不清会读成「这次也失败了同一句」）",
			again.ErrorMsg)
	}

	// 库里那一行：仍然只有 1 行，且状态/产物 id/失败原因都已按重跑更新。
	var n int64
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("跑批行 = %d，want 1（重跑不许产生第二行）", n)
	}
	var after mechops.ReportRun
	if err := stack.db.Where("id = ?", runs[0].ID).Take(&after).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if after.Status != mechops.ReportRunPending || after.ReportID == "" || after.ErrorMsg != "" {
		t.Fatalf("库里的行没跟着重跑更新：status=%q report_id=%q error_msg=%q",
			after.Status, after.ReportID, after.ErrorMsg)
	}

	// 失败那一次 + 重跑那一次，各一条 mechops_report_trigger 审计；重跑那条带
	// retry_of_failed（**不新增 action**：同一件事，子品类进 payload）。
	if got := stack.auditCount(auditmodel.ActionMechopsReportTrigger); got != 2 {
		t.Fatalf("触发审计 = %d 条，want 2（失败 1 条 + 重跑 1 条）", got)
	}
	if got := stack.auditCountWithPayload("mechops_report_trigger", `"retry_of_failed":true`); got != 1 {
		t.Fatalf("带 retry_of_failed 的审计 = %d 条，want 1（恰好一条，且不新增第二个 action）", got)
	}

	// 第三次触发：这次 status=pending（不是 failed）→ 幂等命中，**不再生成**。
	// 这一条正是"修重试没有把幂等修松"的反向闸门。
	before := stack.base.triggers
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("第三次触发 = %d：%s", rec.Code, rec.Body.String())
	}
	var third struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Retried  bool   `json:"retried"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &third); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !third.Existing || third.Retried || third.ID != runs[0].ID {
		t.Fatalf("pending 状态的幂等命中必须 existing=true / retried=false：%+v", third)
	}
	if stack.base.triggers != before {
		t.Fatalf("pending 的幂等命中又调了生成（%d → %d）—— 幂等被修松了",
			before, stack.base.triggers)
	}
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("三次触发之后跑批行 = %d，want 1", n)
	}
}

// ---------------------------------------------------------------------------
// ④ 重发 ≠ 重算；投递失败不阻断
// ---------------------------------------------------------------------------

// TestQAS3cRedeliverDoesNotRegenerateAndFailureDoesNotBlock
//
// 三件事一起成立才算「推送失败不阻断且可重试」：
//
//	① 投递失败后 run 的 status 仍是 ready（回退 status 会让"内容没了"与
//	   "没发出去"变成同一件事，于是重发无从下手）
//	② 重发过程中平台**生成器一次都不被调**、report_id 不变（重发 ≠ 重算）
//	③ 上限 3 次，第 4 次 409；每一次（含失败那几次）都留审计
func TestQAS3cRedeliverDoesNotRegenerateAndFailureDoesNotBlock(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)

	sched, err := stack.base.CreateSchedule(t.Context(), biz.ReportScheduleCreate{
		Name: "机电运维月报", Kind: "monthly", CronSpec: "0 0 1 * *", Timezone: "UTC",
		ScopeKey: "all", ChannelIDs: []uint64{9, 10}, CreatedBy: 7001,
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	run := &mechops.ReportRun{
		ReportType: mechops.ReportTypeMonthly,
		PeriodKey:  "2026-11",
		PeriodFrom: from, PeriodTo: to, ScopeKey: "all",
		ScheduleID: &sched.ID,
		ReportID:   "rpt-content-1",
		Status:     mechops.ReportRunReady,
		CreatedBy:  7001,
	}
	if err := stack.db.Create(run).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}

	// ① 投递失败：仍然 200（不阻断），状态落 failed，run.status 不动。
	stack.base.mu.Lock()
	stack.base.sendStatus = "failed"
	stack.base.mu.Unlock()
	rec := stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("投递失败时的重发 = %d，want 200（推送失败不阻断）：%s", rec.Code, rec.Body.String())
	}
	var res struct {
		Attempt       int    `json:"attempt"`
		DeliveryState string `json:"delivery_state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Attempt != 1 || res.DeliveryState != mechops.DeliveryStateFailed {
		t.Fatalf("重发结果 = %+v，want attempt=1 / delivery_state=failed", res)
	}

	var got mechops.ReportRun
	if err := stack.db.Where("id = ?", run.ID).Take(&got).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if got.Status != mechops.ReportRunReady {
		t.Fatalf("投递失败把 run.status 改成了 %q —— 回退 status 会让重发无从下手（内容还在）", got.Status)
	}
	if got.ReportID != "rpt-content-1" {
		t.Fatalf("report_id 变了：%q（重发不该重新生成内容）", got.ReportID)
	}
	if stack.base.triggers != 0 {
		t.Fatalf("重发调了 %d 次平台生成器 —— 重发 ≠ 重算", stack.base.triggers)
	}

	// ② 渠道恢复：再发 2 次成功，第 4 次 409 exhausted。
	stack.base.mu.Lock()
	stack.base.sendStatus = "sent"
	stack.base.mu.Unlock()
	for i := 2; i <= 3; i++ {
		rec = stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次重发 = %d：%s", i, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Attempt != i || res.DeliveryState != mechops.DeliveryStateSent {
			t.Fatalf("第 %d 次重发结果 = %+v", i, res)
		}
	}
	if stack.base.redelivers != 3 {
		t.Fatalf("平台重投 %d 次，want 3", stack.base.redelivers)
	}
	rec = stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", run.ID), "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("第 4 次重发 = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.report_redeliver_exhausted" {
		t.Fatalf("code = %q，want mechops.report_redeliver_exhausted", errBody.Code)
	}
	if stack.base.triggers != 0 {
		t.Fatalf("四次重发之后平台生成器被调了 %d 次 —— 一次都不该被调", stack.base.triggers)
	}
	// ③ 每次重发（含被拒的第 4 次）各一条审计：4 条。
	if n := stack.auditCount(auditmodel.ActionMechopsReportRedeliver); n != 4 {
		t.Fatalf("重发审计 = %d 条，want 4（3 次成功 + 1 次被拒，被拒那次也要留痕）", n)
	}
	// 被拒之后 run 的计数与状态都不动。
	if err := stack.db.Where("id = ?", run.ID).Take(&got).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if got.RedeliverCount != 3 || got.DeliveryState != mechops.DeliveryStateSent {
		t.Fatalf("第 4 次被拒后 run = (count %d, state %q)，want (3, sent)", got.RedeliverCount, got.DeliveryState)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 单均成本：三口径各自出表，overall 逐字段相等且可手算复算
// ---------------------------------------------------------------------------

// qaS3cCostTotal 手算一张"成本四列全已知"的已关单体（独立于被测代码的算法）。
//
// 人工 = minutes × rate / 60 四舍五入到分；停机 = minutes × rate；
// 合计 = 人工 + 备件 + 外委 + 停机。
func qaS3cCostTotal(minutes int, rate int64, parts, contractor int64, dMinutes int, dRate int64) int64 {
	labor := (int64(minutes)*rate + 30) / 60
	return labor + parts + contractor + int64(dMinutes)*dRate
}

// TestQAS3cCostAnalysisThreeScopesOverRealData
//
// 工程师的用例只在**空窗口**上比了两个端点。空窗口证明不了什么：两边都返回
// 零值也"逐字段相等"。这里落 5 张单（2 张成本完整、1 张缺列、1 张取消、
// 1 张未关单）并用手算的数独立复算，然后才比两个端点。
func TestQAS3cCostAnalysisThreeScopesOverRealData(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	closedAt := from.Add(72 * time.Hour)

	fa12 := uint64(12)
	fa13 := uint64(13)
	resHik := stack.qaS3cSeedResource(t, &mechops.Resource{Dom: "dom:G3", Vendor: "海康"})

	// O1 全部已知：人工 6000 + 备件 500 + 外委 700 + 停机 300 = 7500
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: resHik.ID, Dom: "dom:G3", FaID: &fa12,
		Status: mechops.OrderClosed, CreatedAt: from.Add(1 * time.Hour), ClosedAt: &closedAt,
		LaborMinutes: intPtrHTTP(60), LaborRateCent: int64PtrHTTP(6000),
		PartsCostCent: int64PtrHTTP(500), ContractorCostCent: int64PtrHTTP(700),
		DowntimeMinutes: intPtrHTTP(10), DowntimeLossRateCent: int64PtrHTTP(30),
	})
	// O2 全部已知但三无（无 fa / 空 dom / 孤儿资源）：人工 3000 + 备件 100 = 3100
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 8_080_808, Dom: "",
		Status: mechops.OrderClosed, CreatedAt: from.Add(2 * time.Hour), ClosedAt: &closedAt,
		LaborMinutes: intPtrHTTP(30), LaborRateCent: int64PtrHTTP(6000),
		PartsCostCent: int64PtrHTTP(100), ContractorCostCent: int64PtrHTTP(0),
		DowntimeMinutes: intPtrHTTP(0), DowntimeLossRateCent: int64PtrHTTP(0),
	})
	// O3 缺三列：只有人工 6000 → 进下界口径不进主口径
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: resHik.ID, Dom: "dom:G3", FaID: &fa13,
		Status: mechops.OrderClosed, CreatedAt: from.Add(3 * time.Hour), ClosedAt: &closedAt,
		LaborMinutes: intPtrHTTP(60), LaborRateCent: int64PtrHTTP(6000),
	})
	// O4 取消单：永不进任何成本口径
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: resHik.ID, Dom: "dom:G3", Status: mechops.OrderCancelled,
		CreatedAt: from.Add(4 * time.Hour), ClosedAt: &closedAt,
		LaborMinutes: intPtrHTTP(600), LaborRateCent: int64PtrHTTP(60000),
		PartsCostCent: int64PtrHTTP(999999),
	})
	// O5 未关单：不进（窗口内没关）
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: resHik.ID, Dom: "dom:G3", Status: mechops.OrderProcessing,
		CreatedAt:    from.Add(5 * time.Hour),
		LaborMinutes: intPtrHTTP(120), LaborRateCent: int64PtrHTTP(6000),
		PartsCostCent: int64PtrHTTP(888888),
	})

	wantTotal1 := qaS3cCostTotal(60, 6000, 500, 700, 10, 30)
	wantTotal2 := qaS3cCostTotal(30, 6000, 100, 0, 0, 0)
	wantSumComplete := wantTotal1 + wantTotal2
	wantLowerKnown := wantTotal1 + wantTotal2 + 6000 // O3 的已知部分
	wantClosed := int64(3)
	wantComplete := int64(2)
	wantLabor := int64(6000 + 3000 + 6000)
	wantParts := int64(500 + 100)
	wantContractor := int64(700)

	// overall 的绝对值先独立算一遍（不依赖两个端点互相印证）。
	q := fmt.Sprintf("from=%s&to=%s", from.Format(time.RFC3339), to.Format(time.RFC3339))
	rec := stack.do(t, "GET", "/v1/mechops/reports/cost-analysis?group_by=fa&"+q, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cost-analysis = %d：%s", rec.Code, rec.Body.String())
	}
	var view struct {
		GroupBy string `json:"group_by"`
		Overall struct {
			OrdersTotal        int    `json:"orders_total"`
			OrdersClosed       int    `json:"orders_closed"`
			OrdersCostComplete int    `json:"orders_cost_complete"`
			OrdersCostPending  int    `json:"orders_cost_pending"`
			AvgCostCent        *int64 `json:"avg_cost_cent"`
			AvgLowerBoundCent  *int64 `json:"avg_cost_lower_bound_cent"`
			LaborCent          int64  `json:"labor_cost_cent"`
			PartsCent          int64  `json:"parts_cost_cent"`
			ContractorCent     int64  `json:"contractor_cost_cent"`
			DowntimeCent       int64  `json:"downtime_loss_cent"`
		} `json:"overall"`
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode cost-analysis: %v", err)
	}
	o := view.Overall
	if int64(o.OrdersClosed) != wantClosed {
		t.Fatalf("overall.orders_closed = %d，want %d（取消单与未关单都不进）", o.OrdersClosed, wantClosed)
	}
	if int64(o.OrdersCostComplete) != wantComplete {
		t.Fatalf("overall.orders_cost_complete = %d，want %d", o.OrdersCostComplete, wantComplete)
	}
	if o.AvgCostCent == nil || *o.AvgCostCent != wantSumComplete/wantComplete {
		t.Fatalf("overall.avg_cost_cent = %v，want %d（手算：%d / %d）",
			o.AvgCostCent, wantSumComplete/wantComplete, wantSumComplete, wantComplete)
	}
	if o.AvgLowerBoundCent == nil || *o.AvgLowerBoundCent != wantLowerKnown/wantClosed {
		t.Fatalf("overall.avg_cost_lower_bound_cent = %v，want %d（未知按 0，分母是全部已关单）",
			o.AvgLowerBoundCent, wantLowerKnown/wantClosed)
	}
	if o.LaborCent != wantLabor || o.PartsCent != wantParts || o.ContractorCent != wantContractor {
		t.Fatalf("overall 分项 = 人工 %d / 备件 %d / 外委 %d，want %d / %d / %d",
			o.LaborCent, o.PartsCent, o.ContractorCent, wantLabor, wantParts, wantContractor)
	}

	// 三个口径各出一次表，每个口径的 overall 都必须与 /orders/cost-summary 相等。
	recSum := stack.do(t, "GET", "/v1/mechops/orders/cost-summary?"+q, "")
	if recSum.Code != http.StatusOK {
		t.Fatalf("cost-summary = %d：%s", recSum.Code, recSum.Body.String())
	}
	var summary struct {
		Overall map[string]any `json:"overall"`
	}
	if err := json.Unmarshal(recSum.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode cost-summary: %v", err)
	}

	expectKeys := map[string][]string{
		biz.CostGroupByFA:     {"fa:12", "fa:0", "fa:13"},
		biz.CostGroupByDom:    {"dom:G3", mechops.PerfBucketUnassigned},
		biz.CostGroupByVendor: {"海康", mechops.PerfBucketUnknown},
	}
	for _, groupBy := range biz.CostGroupBys() {
		rec := stack.do(t, "GET", "/v1/mechops/reports/cost-analysis?group_by="+groupBy+"&"+q, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("cost-analysis(%s) = %d：%s", groupBy, rec.Code, rec.Body.String())
		}
		var v struct {
			GroupBy string           `json:"group_by"`
			Overall map[string]any   `json:"overall"`
			Rows    []map[string]any `json:"rows"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatalf("decode cost-analysis(%s): %v", groupBy, err)
		}
		if v.GroupBy != groupBy {
			t.Fatalf("group_by = %q，want %q", v.GroupBy, groupBy)
		}
		// ① 逐字段相等（这是「可复算」的直接判据）。
		for k, want := range summary.Overall {
			got, ok := v.Overall[k]
			if !ok {
				t.Fatalf("group_by=%s 的 overall 缺字段 %q", groupBy, k)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("group_by=%s：overall.%s = %v，而 /orders/cost-summary 给 %v",
					groupBy, k, got, want)
			}
		}
		// ② 三口径都要真的出分组行，且分组行里能看到该口径的兜底桶。
		if len(v.Rows) == 0 {
			t.Fatalf("group_by=%s 一行分组都没有", groupBy)
		}
		keys := map[string]bool{}
		var sumClosed, sumComplete, sumLabor int64
		for _, row := range v.Rows {
			key, _ := row["key"].(string)
			keys[key] = true
			sumClosed += qaS3cAnyInt(row["orders_closed"])
			sumComplete += qaS3cAnyInt(row["orders_cost_complete"])
			sumLabor += qaS3cAnyInt(row["labor_cost_cent"])
		}
		for _, k := range expectKeys[groupBy] {
			if !keys[k] {
				t.Fatalf("group_by=%s 缺分组 %q：%v", groupBy, k, keys)
			}
		}
		// ③ Σ 分组 == overall（Top N 截断之后的"其余 N 项合并"行保证了这一点）。
		if sumClosed != wantClosed || sumComplete != wantComplete || sumLabor != wantLabor {
			t.Fatalf("group_by=%s 的分组合计 = (closed %d, complete %d, labor %d)，"+
				"overall = (%d, %d, %d) —— Σ 分组必须等于 overall",
				groupBy, sumClosed, sumComplete, sumLabor, wantClosed, wantComplete, wantLabor)
		}
	}
}

// qaS3cAnyInt 把 JSON 里的数字（float64 / json.Number / int）折成 int64。
func qaS3cAnyInt(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return 0
	}
}

// ---------------------------------------------------------------------------
// ⑥ 导出留痕：payload 记五件事，不记正文
// ---------------------------------------------------------------------------

// TestQAS3cExportAuditRecordsMetadataButNoBody
//
// FR-704 的验收原文是「导出留痕」。payload 要能回答"谁、什么时候、导了哪个
// 周期哪个范围、从哪份口径、多少行"，但**不能把正文抄进审计表** —— 审计保留
// 180 天、快照永久，两者必然对不上，抄一份就等于造了第二份产物。
func TestQAS3cExportAuditRecordsMetadataButNoBody(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	created := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4_242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created,
	})

	// 先锁，再导出 —— 已锁导出的 source 必须是 snapshot、文件名不带 -live。
	rec := stack.do(t, "POST", "/v1/mechops/performance/locks",
		`{"period":"2026-11","scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("lock = %d：%s", rec.Code, rec.Body.String())
	}
	rec = stack.do(t, "GET", "/v1/mechops/performance/export?period=2026-11&scope=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\ufeff") {
		t.Fatal("CSV 必须以 UTF-8 BOM 开头（Excel on Windows 才不乱码）")
	}
	if !strings.Contains(body, "\r\n") {
		t.Fatal("CSV 必须是 CRLF 行尾")
	}
	if cd := rec.Header().Get("Content-Disposition"); strings.Contains(cd, "-live") {
		t.Fatalf("已锁导出的文件名不该带 -live：%q", cd)
	}
	// CSV 正文里确实有桶名（否则"payload 不含正文"这条断言是空的）。
	if !strings.Contains(body, "dom:G3") {
		t.Fatalf("CSV 正文里应当有桶名 dom:G3：%q", qaS3cHead(body, 200))
	}

	row := stack.lastAudit(auditmodel.ActionMechopsPerformanceExport)
	if row == nil {
		t.Fatal("导出没有留下审计行 —— FR-704 的验收原文就是「导出留痕」")
	}
	for _, key := range []string{`"period_key"`, `"scope_key"`, `"source"`, `"dims"`, `"rows"`} {
		if !strings.Contains(row.PayloadJSON, key) {
			t.Fatalf("导出审计 payload 缺 %s：%s", key, row.PayloadJSON)
		}
	}
	if !strings.Contains(row.PayloadJSON, `"source":"snapshot"`) {
		t.Fatalf("已锁导出的 payload.source 必须是 snapshot：%s", row.PayloadJSON)
	}
	// 不记正文：payload 里不该出现 CSV 的内容（桶名 / 表头行 / 逗号行长串）。
	if strings.Contains(row.PayloadJSON, "dom:G3") {
		t.Fatalf("导出审计 payload 里出现了导出正文（桶名）：%s", row.PayloadJSON)
	}
	if strings.Contains(row.PayloadJSON, "dim,bucket") {
		t.Fatalf("导出审计 payload 里出现了 CSV 表头：%s", row.PayloadJSON)
	}
	// 只有一个 rows 计数（不是带桶数据的数组）。
	if strings.Contains(row.PayloadJSON, `"rows":[`) {
		t.Fatalf("payload.rows 应当是数量而不是行数据数组：%s", row.PayloadJSON)
	}
}

// min 是本文件的小工具（Go 1.21+ 内建 min 已存在，这里不用它以免版本差异）。
func qaS3cHead(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ---------------------------------------------------------------------------
// ⑦ 权限：V 看不了绩效、导不出
// ---------------------------------------------------------------------------

// TestQAS3cViewerCannotSeePerformanceOrExport
//
// P0-3.1/3.2：V 角色不可见绩效、不可导出。这十三条路由全部挂在既有的
// `mechops:performance:list`（A/S 专属键）上，所以"读键能拒"就是"写也被拒"。
//
// 这里只打两条最要紧的读端点（全量 13 条的覆盖在工程师的用例里），但断言
// 多一条：**每一次 403 恰好一条 denied 审计，deny_code=no_key**。
func TestQAS3cViewerCannotSeePerformanceOrExport(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleViewer, false)
	for _, path := range []string{
		"/v1/mechops/performance?period=2026-11",
		"/v1/mechops/performance/export?period=2026-11",
		"/v1/mechops/reports/cost-analysis?group_by=fa",
	} {
		before := stack.auditCount("mechops:performance:list")
		rec := stack.do(t, "GET", path, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("V 访问 %s = %d，want 403：%s", path, rec.Code, rec.Body.String())
		}
		var errBody struct {
			Code    string `json:"code"`
			Details struct {
				DenyCode string `json:"deny_code"`
			} `json:"details"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("decode 403: %v", err)
		}
		if errBody.Code != "mechops.forbidden" {
			t.Fatalf("%s 的 code = %q，want mechops.forbidden", path, errBody.Code)
		}
		row := stack.lastAudit("mechops:performance:list")
		if row == nil {
			t.Fatalf("%s 的 403 没有留下 denied 审计", path)
		}
		if row.DenyCode != "no_key" {
			t.Fatalf("%s 的 deny_code = %q，want no_key（键面拒的，不是行级）", path, row.DenyCode)
		}
		if got := stack.auditCount("mechops:performance:list"); got != before+1 {
			t.Fatalf("%s 应当恰好产生 1 条 denied 审计：before=%d after=%d", path, before, got)
		}
	}
}

// ---------------------------------------------------------------------------
// ⑧ mapError：新哨兵的状态码与顺序（带 details 的不能被 errs.ErrConflict 吞）
// ---------------------------------------------------------------------------

// TestQAS3cMapErrorStatusesForNewSentinels
//
// 这一批新哨兵里有一半同时 `Is(errs.ErrConflict)`（因为它们要带 details 的
// 409），所以 mapError 的顺序 switch 必须把它们排在通用的 errs.ErrConflict
// **之前** —— 写反了前端只会看到 mechops.conflict，拿不到 locked_at / locked_by
// 这类"下一步动作"。
//
// 读路径的不变量是唯一的例外：它**不能**匹配 ErrConflict（否则会被吞成 409，
// 而 500 才是"代码错了"的正确信号）。
func TestQAS3cMapErrorStatusesForNewSentinels(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"重复锁", &biz.PeriodLockedError{PeriodKey: "2026-11", ScopeKey: "all", LockedAt: now, LockedBy: 7, AsOf: now},
			http.StatusConflict, "mechops.period_locked"},
		{"锁定时不变量破", &biz.PerfInvariantError{Dim: "center", Field: "received", SumOfBuckets: 1, Total: 2},
			http.StatusConflict, "mechops.performance_invariant_broken"},
		{"读时不变量破", &biz.PerfInvariantError{Dim: "center", Field: "received", SumOfBuckets: 1, Total: 2, OnRead: true},
			http.StatusInternalServerError, "mechops.performance_invariant_broken"},
		{"空窗口不能锁", &biz.NothingToLockError{PeriodKey: "2026-11", ScopeKey: "all"},
			http.StatusBadRequest, "mechops.performance_nothing_to_lock"},
		{"窗口过大", biz.ErrWindowTooLarge, http.StatusBadRequest, "mechops.window_too_large"},
		{"重发次数用尽", &biz.ReportRedeliverExhaustedError{RunID: 1, Count: 3},
			http.StatusConflict, "mechops.report_redeliver_exhausted"},
		{"排期重复", &biz.ReportScheduleDuplicateError{Kind: "daily", ScopeKey: "all", Existing: 1},
			http.StatusConflict, "mechops.report_schedule_duplicate"},
		{"跑批重复", &biz.ReportPeriodDuplicateError{ReportType: "ad_hoc", PeriodKey: "k", ScopeKey: "all", RunID: 1},
			http.StatusConflict, "mechops.report_period_duplicate"},
		{"跑批没有产物", biz.ErrReportNotReady, http.StatusConflict, "mechops.report_not_ready"},
		{"报表窗口过宽", biz.ErrReportWindowTooWide, http.StatusBadRequest, "mechops.report_window_too_wide"},
		{"没有可用渠道", biz.ErrReportNoChannels, http.StatusBadRequest, "mechops.report_no_channels"},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		status, code := mapError(c.err)
		if status != c.wantStatus || code != c.wantCode {
			t.Fatalf("%s：mapError = (%d, %q)，want (%d, %q)", c.name, status, code, c.wantStatus, c.wantCode)
		}
		seen[code] = true
	}
	// 十个不同的 code：任何一个被通用的 mechops.conflict 吞掉，这里就会少一个。
	if len(seen) != 10 {
		t.Fatalf("新哨兵对应的不同 code 数 = %d，want 10：%v", len(seen), seen)
	}
	// 兜底没有被破坏：一个未分类的错误仍然是 mechops.internal。
	if _, code := mapError(errors.New("boom")); code != "mechops.internal" {
		t.Fatalf("未分类错误 code = %q，want mechops.internal", code)
	}
}

// ---------------------------------------------------------------------------
// ⑨ D-2：锁定后不可改，但事实还在变 —— drift 必须看得见
// ---------------------------------------------------------------------------

// TestQAS3cLockedSnapshotUnchangedButDriftVisible
//
// D-2 的裁决是「锁后补录落已锁窗口的单算下一期：不重开锁、不重算」。这条裁决
// 能成立的前提是**它能被看见**：快照的数不变（不可改），同时响应里有一个
// drift 告诉读者"这个窗口之后又被改动了几张单"。
//
// 少了 drift，月报说 92%、工单列表里却多出几张单，两个数之间没有任何解释。
func TestQAS3cLockedSnapshotUnchangedButDriftVisible(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	created := time.Date(2026, 11, 7, 3, 0, 0, 0, time.UTC)

	// updated_at 显式摆成 UTC：GORM 的 autoUpdateTime 写的是**宿主本地时区**的
	// 时间串，而 CountDrift 传的参数是 UTC —— 在 SQLite（时间列按字符串比较）上
	// 两者混用会让 `updated_at > as_of` 恒真（偏移量当成了时间差）。这条用例
	// 只验 D-2 的可见性，把两边都摆成 UTC 以免被测到那个**既有**的方言坑
	// （已作为平台级观察项上报，不是本次切片引入的）。
	stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4_242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created, UpdatedAt: created,
	})
	rec := stack.do(t, "POST", "/v1/mechops/performance/locks",
		`{"period":"2026-11","scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("lock = %d：%s", rec.Code, rec.Body.String())
	}
	before := qaS3cDecodePerf(t, stack.do(t, "GET",
		"/v1/mechops/performance?period=2026-11&scope=all", ""))
	if before.Source != "snapshot" || before.Cohort.Received != 1 {
		t.Fatalf("锁定后 source=%q received=%d，want snapshot/1", before.Source, before.Cohort.Received)
	}
	if before.Drift.Orders != 0 || before.Drift.Stale {
		t.Fatalf("刚锁定时 drift = %+v，want 0 / false", before.Drift)
	}

	// 锁后补录一张单（落已锁窗口），并把 updated_at 推到口径时刻之后 ——
	// 显式推是为了不依赖 Windows 约 15ms 的时钟粒度（否则可能相等而不算 drift）。
	added := stack.seedOrder(t, &mechops.WorkOrder{
		PrimaryResourceID: 4_242, Dom: "dom:G3", AssigneeTeam: "养护一班",
		Status: mechops.OrderPending, CreatedAt: created.Add(time.Hour),
		UpdatedAt: created.Add(time.Hour),
	})
	later := time.Now().UTC().Add(24 * time.Hour) // 明显晚于口径时刻，且是 UTC
	if err := stack.db.Model(&mechops.WorkOrder{}).Where("id = ?", added.ID).
		UpdateColumn("updated_at", later).Error; err != nil {
		t.Fatalf("bump updated_at: %v", err)
	}

	after := qaS3cDecodePerf(t, stack.do(t, "GET",
		"/v1/mechops/performance?period=2026-11&scope=all", ""))
	if after.Source != "snapshot" {
		t.Fatalf("补录之后 source = %q，want snapshot（不重开锁）", after.Source)
	}
	if after.Cohort.Received != 1 {
		t.Fatalf("补录之后快照的 received = %d，want 1 —— 快照被重算了（「锁定后不可改」被破坏）",
			after.Cohort.Received)
	}
	if after.Drift.Orders != 1 || !after.Drift.Stale {
		t.Fatalf("drift = %+v，want orders=1 stale=true（补录的单必须看得见）", after.Drift)
	}
	// 快照仍然满足不变量（读路径的那条护栏在快照上也要成立）。
	qaS3cAssertFiveDimInvariant(t, after)

	// 未锁的**另一个**窗口仍然能锁（drift 不阻塞后续周期）。
	rec = stack.do(t, "POST", "/v1/mechops/performance/locks",
		`{"period":"2026-12","scope":"all"}`)
	if rec.Code == http.StatusConflict {
		t.Fatalf("另一个周期被挡成 409：%s", rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// ⑩ 「failed 可重跑」的边界：只有 failed 放行，其它状态一律不重生成
// ---------------------------------------------------------------------------

// auditCountWithPayload 数某个 action 里 payload 含指定片段的审计行。
func (s *qaS3cStack) auditCountWithPayload(action, substr string) int {
	n := 0
	for _, row := range s.audits.rows {
		if row.Action == action && strings.Contains(row.PayloadJSON, substr) {
			n++
		}
	}
	return n
}

// TestQAS3cRetryOnlyUnlocksFailedRuns
//
// 裁定是「**failed** 可以在同一行上重跑」。这条放行的边界必须和它的理由一样窄，
// 否则"修重试"就会把幂等修松成"每次触发都重生成一遍"：
//
//	ready      —— 已经发布的结论，重算会让同一期出现两个不同的数
//	pending    —— 正在生成，再来一次就是真的"第二份工作"
//	generating —— 同上（这个状态在跑批闭集里，也必须不放行）
//
// 三种状态必须全部 existing=true / retried=false / **平台生成器一次都不被调**。
// 同时验 redeliver 的语义没有被串：它对 failed 仍然 409 report_not_ready（它是
// 投递重试，不是生成重试 —— 两种语义不能混，混了就会"重发一份没有内容的报表"）。
func TestQAS3cRetryOnlyUnlocksFailedRuns(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)

	type window struct {
		from, to time.Time
		status   string
		reportID string
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	windows := []window{
		{base, base.Add(24 * time.Hour), mechops.ReportRunReady, "rpt-ready-1"},
		{base.AddDate(0, 0, 2), base.AddDate(0, 0, 3), mechops.ReportRunPending, ""},
		{base.AddDate(0, 0, 4), base.AddDate(0, 0, 5), mechops.ReportRunGenerating, ""},
	}
	for _, w := range windows {
		periodKey := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, w.from, w.to)
		run := &mechops.ReportRun{
			ReportType: mechops.ReportTypeAdHoc,
			PeriodKey:  periodKey,
			PeriodFrom: w.from, PeriodTo: w.to,
			ScopeKey:  mechops.PerfScopeAll,
			ReportID:  w.reportID,
			Status:    w.status,
			CreatedBy: 7001,
		}
		if err := stack.db.Create(run).Error; err != nil {
			t.Fatalf("seed run(%s): %v", w.status, err)
		}
	}

	for _, w := range windows {
		body := fmt.Sprintf(`{"type":"ad_hoc","from":"%s","to":"%s","scope":"all"}`,
			w.from.Format(time.RFC3339), w.to.Format(time.RFC3339))
		rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 的重复触发 = %d：%s", w.status, rec.Code, rec.Body.String())
		}
		var got struct {
			ID       uint64 `json:"id"`
			Existing bool   `json:"existing"`
			Retried  bool   `json:"retried"`
			Status   string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !got.Existing || got.Retried {
			t.Fatalf("status=%s 的幂等命中必须 existing=true / retried=false，得到 %+v", w.status, got)
		}
		if got.Status != w.status {
			t.Fatalf("status=%s 被改成了 %q —— 非 failed 的状态一个都不该动", w.status, got.Status)
		}
		if stack.base.triggers != 0 {
			t.Fatalf("status=%s 的幂等命中调了平台生成（累计 %d 次）—— 只有 failed 才放行重跑",
				w.status, stack.base.triggers)
		}
	}
	if stack.base.triggers != 0 {
		t.Fatalf("ready/pending/generating 三种状态加起来调了 %d 次平台生成，want 0", stack.base.triggers)
	}

	// redeliver 的语义没被串：failed 的跑批没有内容可发 → 409 report_not_ready。
	stack.port.mu.Lock()
	stack.port.triggerErr = errors.New("platform generator is down")
	stack.port.mu.Unlock()
	failFrom := base.AddDate(0, 0, 6)
	failTo := failFrom.Add(24 * time.Hour)
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs",
		fmt.Sprintf(`{"type":"ad_hoc","from":"%s","to":"%s","scope":"all"}`,
			failFrom.Format(time.RFC3339), failTo.Format(time.RFC3339)))
	if rec.Code == http.StatusOK {
		t.Fatalf("生成失败却返回 200：%s", rec.Body.String())
	}
	var failed mechops.ReportRun
	if err := stack.db.Where("status = ?", mechops.ReportRunFailed).Take(&failed).Error; err != nil {
		t.Fatalf("找不到 failed 的跑批行：%v", err)
	}
	rec = stack.do(t, "POST", fmt.Sprintf("/v1/mechops/reports/runs/%d/redeliver", failed.ID), "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("对 failed 的跑批 redeliver = %d，want 409：%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.Code != "mechops.report_not_ready" {
		t.Fatalf("code = %q，want mechops.report_not_ready（重发 ≠ 生成重试）", errBody.Code)
	}
	// redeliver 失败之后那一行仍然是 failed（没有被顺手改成别的状态）。
	var still mechops.ReportRun
	if err := stack.db.Where("id = ?", failed.ID).Take(&still).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if still.Status != mechops.ReportRunFailed || still.RedeliverCount != 0 {
		t.Fatalf("redeliver 之后 run = (status %q, count %d)，want (failed, 0)",
			still.Status, still.RedeliverCount)
	}
}

// ---------------------------------------------------------------------------
// ⑪ 快照维度不齐：不是"数对不上"，是"缺了一维"
// ---------------------------------------------------------------------------

// TestQAS3cSnapshotMissingDimIsRefusedWithDimMissing
//
// QA 上一轮指出的"注释里的假护栏"已被改成真断言（2c643726）：`dimsFromSnapshot`
// 按 `PerfDims()` 逐个校验。
//
// 这条用例独立构造两种坏快照，断言读路径 500 且 **details.field 是 dim_missing /
// dim_unknown 而不是 received** —— 后者会把人引去查 SQL 的 WHERE，而真相是
// "锁的那次写入少写了一维"（或快照来自不认识的版本），排查方向完全不同。
func TestQAS3cSnapshotMissingDimIsRefusedWithDimMissing(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 1, 0)

	seed := func(t *testing.T, dims []string) *qaS3cStack {
		t.Helper()
		stack := newQAS3cStack(t, biz.RoleAdmin, true)
		now := time.Now().UTC()
		for _, dim := range dims {
			// 数值完全一致（4）—— 所以"数对不上"这条路一定不成立，
			// 能不能红只取决于维度齐备性这一条。
			if err := stack.db.Create(&mechops.PerformanceSnapshot{
				PeriodKey: "2026-11", PeriodFrom: from, PeriodTo: to,
				ScopeKey: "all", Dim: dim, Bucket: "b1", BucketLabel: "b1",
				Received: 4, LockedAt: now, LockedBy: 7001, AsOf: now,
			}).Error; err != nil {
				t.Fatalf("seed snapshot(%s): %v", dim, err)
			}
		}
		return stack
	}

	type errBody struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	do := func(t *testing.T, stack *qaS3cStack) errBody {
		t.Helper()
		rec := stack.do(t, "GET", "/v1/mechops/performance?period=2026-11&scope=all", "")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("读一组长不齐的快照 = %d，want 500：%s", rec.Code, rec.Body.String())
		}
		var body errBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode 500: %v", err)
		}
		if body.Code != "mechops.performance_invariant_broken" {
			t.Fatalf("code = %q，want mechops.performance_invariant_broken", body.Code)
		}
		return body
	}

	// ① 少一维：四维齐全、数值一致，缺 manufacturer。
	all := mechops.PerfDims()
	missing := all[len(all)-1]
	body := do(t, seed(t, all[:len(all)-1]))
	if got := fmt.Sprint(body.Details["field"]); got != "dim_missing" {
		t.Fatalf("details.field = %q，want dim_missing（不是 received：这不是数对不上）：%v",
			got, body.Details)
	}
	if got := fmt.Sprint(body.Details["dim"]); got != missing {
		t.Fatalf("details.dim = %q，want %q（缺的是哪一维必须直说）", got, missing)
	}

	// ② 多一维：五维齐全 + 一个闭集外的维度（只可能来自不认识的版本）。
	extra := append(append([]string{}, all...), "region")
	body = do(t, seed(t, extra))
	if got := fmt.Sprint(body.Details["field"]); got != "dim_unknown" {
		t.Fatalf("details.field = %q，want dim_unknown：%v", got, body.Details)
	}
	if got := fmt.Sprint(body.Details["dim"]); got != "region" {
		t.Fatalf("details.dim = %q，want region", got)
	}
}

// TestQAS3cRetryFailureAgainKeepsFailedWithLatestReason
//
// 重跑**再失败**时必须满足三件事（否则"重试"会把失败信息弄丢）：
//
//	① 行还是那一行（表里 1 行、id 不变）—— 重试不等于"再来一份"
//	② status 仍是 failed、report_id 仍为空（没有内容就没有产物 id）
//	③ error_msg 覆盖成**最近一次**的原因：留着第一次的原因，会被读成
//	   "这一次也失败了同样的原因"，把排查方向带偏
//
// 之后再成功一次 → 仍同一行 → status=pending、error_msg 清空、report_id 非空。
func TestQAS3cRetryFailureAgainKeepsFailedWithLatestReason(t *testing.T) {
	stack := newQAS3cStack(t, biz.RoleAdmin, true)
	body := `{"type":"ad_hoc","from":"2026-11-01T00:00:00Z","to":"2026-11-30T23:59:00Z","scope":"all"}`

	setErr := func(msg string) {
		stack.port.mu.Lock()
		if msg == "" {
			stack.port.triggerErr = nil
		} else {
			stack.port.triggerErr = errors.New(msg)
		}
		stack.port.mu.Unlock()
	}

	setErr("first failure: db is restarting")
	if rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body); rec.Code == http.StatusOK {
		t.Fatalf("第一次生成失败却返回 200：%s", rec.Body.String())
	}
	var first mechops.ReportRun
	if err := stack.db.Take(&first).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if first.Status != mechops.ReportRunFailed || !strings.Contains(first.ErrorMsg, "first failure") {
		t.Fatalf("第一次失败的落库 = %+v", first)
	}

	// 重跑，但生成端仍然挂着（换成另一个原因）。
	setErr("second failure: platform rejected the request")
	rec := stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code == http.StatusOK {
		t.Fatalf("重跑仍然失败却返回 200：%s", rec.Body.String())
	}
	var second mechops.ReportRun
	if err := stack.db.Where("id = ?", first.ID).Take(&second).Error; err != nil {
		t.Fatalf("read run: %v", err)
	}
	if second.Status != mechops.ReportRunFailed {
		t.Fatalf("重跑失败之后 status = %q，want failed", second.Status)
	}
	if second.ReportID != "" {
		t.Fatalf("重跑失败不该留下 report_id，得到 %q", second.ReportID)
	}
	if !strings.Contains(second.ErrorMsg, "second failure") {
		t.Fatalf("error_msg 没有覆盖成最近一次的原因：%q", second.ErrorMsg)
	}
	if strings.Contains(second.ErrorMsg, "first failure") {
		t.Fatalf("error_msg 里还留着第一次的原因：%q（会被读成「这次也失败在同一句」）", second.ErrorMsg)
	}
	var n int64
	if err := stack.db.Model(&mechops.ReportRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("两次失败之后跑批行 = %d，want 1", n)
	}

	// 第三次：生成端恢复 → 同一行重跑成功。
	setErr("")
	rec = stack.do(t, "POST", "/v1/mechops/reports/runs", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复后重跑 = %d：%s", rec.Code, rec.Body.String())
	}
	var third struct {
		ID       uint64 `json:"id"`
		Existing bool   `json:"existing"`
		Retried  bool   `json:"retried"`
		Status   string `json:"status"`
		ReportID string `json:"report_id"`
		ErrorMsg string `json:"error_msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &third); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if third.ID != first.ID || third.Existing || !third.Retried {
		t.Fatalf("恢复后的重跑应当在同一行上重跑（existing=false / retried=true）：%+v", third)
	}
	if third.Status != mechops.ReportRunPending || third.ReportID == "" || third.ErrorMsg != "" {
		t.Fatalf("恢复后的重跑结果 = %+v，want pending + report_id + 空 error_msg", third)
	}
	// 审计：三次触发三条 mechops_report_trigger（**不新增 action**）。
	if got := stack.auditCount(auditmodel.ActionMechopsReportTrigger); got != 3 {
		t.Fatalf("触发审计合计 = %d 条，want 3（1 次首次 + 2 次重跑）", got)
	}
	// 但 `retry_of_failed` 只出现在**成功**的那次重跑上（= 1 条）：
	// 失败路径根本走不到那段 payload 填充 —— 服务在失败时返回零值 view + error，
	// handler 只能写出 {type, scope, from, to}。所以"数 retry_of_failed"数的是
	// **成功的重跑次数**，不是尝试次数；尝试次数要数同一窗口的 trigger 行总数。
	//
	// 这条断言把现状钉住（而不是假装它已覆盖）：要数"这一期试过几次"，读的是
	// `mechops_report_trigger` 的总行数（失败的也算），不是 `retry_of_failed` 的行数。
	// 纯属可观测性缺口（尝试本身有痕迹：status=failure + from/to），已作为观察项上报。
	if got := stack.auditCountWithPayload("mechops_report_trigger", `"retry_of_failed":true`); got != 1 {
		t.Fatalf("带 retry_of_failed 的审计 = %d 条，want 1（只有成功的重跑才带得到这个标记）", got)
	}
}
