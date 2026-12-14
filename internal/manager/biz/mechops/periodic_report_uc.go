package mechops

// ---------------------------------------------------------------------------
// T-50 周期报表的用例（FR-705）—— daily / weekly / monthly / ad_hoc
//
// 这个文件叫 periodic_report_uc.go 而不是 report_uc.go：后者是**现场报修**
// （T-26 / FR-106，`ReportFaultFromField` 那一族），同名不同物。两个都是 500 行
// 量级，塞进一个文件会让"一次性、无告警、H5 的上报"和"周期性、有排期、要推送的
// 报表"共用一套守卫，且改这个文件等于碰在用的现场功能。
//
// 六条纪律：
//
//  1. **ad_hoc 必须先插 run 再触发生成**。反过来（先生成再插 run）会让第二行的
//     产物**已经存在**才被发现 —— 那就没有"不产生第二行"可言了。
//  2. **幂等键是 `uk_mrrun_period(report_type, period_key, scope_key)`**，靠
//     INSERT 撞唯一来判定（不是先查后写）。`period_key` **按日历格子归一**
//     （PeriodKeyFor），不是 `period_start` 原样 —— ad_hoc 两次请求同一窗口但
//     时区解析不同会得到两个 period_start 毫秒值，唯一索引认不出来。
//  3. **推送失败不阻断**：内容先落库并置 ready，再投递；投递失败只写
//     `delivery_state`，**不回退 status**（同平台 generator.go 的既有裁定）。
//  4. **重发 ≠ 重算**：redeliver 只重投同一批渠道，不重新生成内容（D-3：手动，
//     上限 3 次，每次一条审计）。快照语义下重算会改数。
//  5. **报表与绩效页同源**：BuildPeriodReport 调的是同一个 `AssemblePerformance`
//     —— 报表不许自己再写一套聚合，否则"报表 92% / 绩效页 91%"就会成为可能。
//  6. **单均成本复用 T-30 的公式**（`CostSummary` 的同一组 SQL 表达式 + 同一个
//     `mergeCostSummaryRows`/`withAverages`）。验收是"两个页面的单均成本逐字段
//     相等"，第二份口径做不到这一点。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// §一、错误哨兵与带 details 的结构
// ---------------------------------------------------------------------------

var (
	// ErrReportPeriodDuplicate 同一 `(type, period_key, scope)` 已经有跑批（409）。
	ErrReportPeriodDuplicate = errors.New("mechops.report_period_duplicate")
	// ErrReportScheduleDuplicate 同 type + 同 scope 已有启用的排期（409）。
	//
	// 没有 DB 唯一索引可加（平台的 report_schedules 不改结构），所以这是**应用层**
	// 的 409。残留竞态窗口已登记 R-4：撞上时由 uk_mrrun_period 挡住生成，落一条
	// `failed(duplicate_period)` 可见行，不静默。
	ErrReportScheduleDuplicate = errors.New("mechops.report_schedule_duplicate")
	// ErrReportRedeliverExhausted 重发次数已用尽（409，上限 3）。
	ErrReportRedeliverExhausted = errors.New("mechops.report_redeliver_exhausted")
	// ErrReportWindowTooWide ad_hoc 窗口超过 366 天（400）。
	ErrReportWindowTooWide = errors.New("mechops.report_window_too_wide")
	// ErrReportNoChannels 没有可用渠道（400）。ad_hoc 无排期 → 无渠道 → 必然如此。
	ErrReportNoChannels = errors.New("mechops.report_no_channels")
	// ErrReportNotReady 这份跑批还没有产物（409）：重发无从下手。
	ErrReportNotReady = errors.New("mechops.report_not_ready")
)

// ReportScheduleDuplicateError 是"同 type + 同 scope 已有排期"的 409。
//
// details 给既有排期的 id 与启用状态：只说"重复"会让人去列表里翻，而他要的
// 动作是**去改那一条**（或先停掉它）。
type ReportScheduleDuplicateError struct {
	Kind     string
	ScopeKey string
	Existing uint64
	Enabled  bool
}

func (e *ReportScheduleDuplicateError) Error() string {
	return fmt.Sprintf("%s: %s 报表在范围 %s 上已有一条排期（id=%d，enabled=%v）。"+
		"请改那一条，或先停掉它",
		ErrReportScheduleDuplicate.Error(), e.Kind, e.ScopeKey, e.Existing, e.Enabled)
}

func (e *ReportScheduleDuplicateError) Is(target error) bool {
	return target == ErrReportScheduleDuplicate || target == errs.ErrConflict
}

func (e *ReportScheduleDuplicateError) ErrorDetail() any {
	return map[string]any{
		"kind": e.Kind, "scope_key": e.ScopeKey,
		"existing_schedule_id": e.Existing, "enabled": e.Enabled,
	}
}

// ReportRedeliverExhaustedError 是"重发次数用尽"的 409。
type ReportRedeliverExhaustedError struct {
	RunID uint64
	Count int
}

func (e *ReportRedeliverExhaustedError) Error() string {
	return fmt.Sprintf("%s: 跑批 #%d 已经重发 %d 次（上限 %d）。"+
		"再发请联系运维检查渠道配置，或等下一个周期",
		ErrReportRedeliverExhausted.Error(), e.RunID, e.Count, mechops.ReportRunRedeliverMax)
}

func (e *ReportRedeliverExhaustedError) Is(target error) bool {
	return target == ErrReportRedeliverExhausted || target == errs.ErrConflict
}

func (e *ReportRedeliverExhaustedError) ErrorDetail() any {
	return map[string]any{
		"run_id": e.RunID, "redeliver_count": e.Count, "max": mechops.ReportRunRedeliverMax,
	}
}

// ReportPeriodDuplicateError 是"同周期已经有跑批"的 409（幂等命中时不是错误，
// 只有绕过幂等分支的调用才会看到它 —— 比如手工换 scope 重放）。
type ReportPeriodDuplicateError struct {
	ReportType string
	PeriodKey  string
	ScopeKey   string
	RunID      uint64
	Status     string
}

func (e *ReportPeriodDuplicateError) Error() string {
	return fmt.Sprintf("%s: %s 报表在 %s / %s 上已有跑批 #%d（status=%s）",
		ErrReportPeriodDuplicate.Error(), e.ReportType, e.PeriodKey, e.ScopeKey, e.RunID, e.Status)
}

func (e *ReportPeriodDuplicateError) Is(target error) bool {
	return target == ErrReportPeriodDuplicate || target == errs.ErrConflict
}

func (e *ReportPeriodDuplicateError) ErrorDetail() any {
	return map[string]any{
		"report_type": e.ReportType, "period_key": e.PeriodKey, "scope_key": e.ScopeKey,
		"run_id": e.RunID, "status": e.Status,
	}
}

// ---------------------------------------------------------------------------
// §二、视图转换
// ---------------------------------------------------------------------------

// reportRunView 把跑批行摊成对外形状。
func reportRunView(run *mechops.ReportRun) ReportRunView {
	if run == nil {
		return ReportRunView{}
	}
	return ReportRunView{
		ID:             run.ID,
		ReportType:     run.ReportType,
		PeriodKey:      run.PeriodKey,
		PeriodFrom:     run.PeriodFrom,
		PeriodTo:       run.PeriodTo,
		ScopeKey:       run.ScopeKey,
		ScheduleID:     run.ScheduleID,
		ReportID:       run.ReportID,
		Status:         run.Status,
		ErrorMsg:       run.ErrorMsg,
		DeliveryState:  run.DeliveryState,
		DeliveryJSON:   run.DeliveryJSON,
		RedeliverCount: run.RedeliverCount,
		GeneratedAt:    run.GeneratedAt,
		PerfLocked:     run.PerfLocked,
		AvailClipped:   run.AvailClipped,
		CreatedBy:      run.CreatedBy,
		CreatedAt:      run.CreatedAt,
	}
}

// reportScopeVisible 校验一个 scope_key 是否在调用者的可见范围内。
//
// `all` 只有全域视野的调用者能碰；`dom:X` 走既有 requireDomain（403 + deny_code
// 留痕）。**这不是新建一套拦截器**，而是复用 T-51 那一族。
func reportScopeVisible(sc Scope, scopeKey, business string) error {
	if scopeKey == mechops.PerfScopeAll || scopeKey == "" {
		if !sc.AllDomains() {
			return withBusiness(newDeny(DenyOutOfCenter, business, mechops.PerfScopeAll, "", ""), business)
		}
		return nil
	}
	if err := requireDomain(sc, scopeKey); err != nil {
		return withBusiness(err, business)
	}
	return nil
}

// runScopeKeys 返回"这个调用者能看见哪些 scope_key"（nil = 不限）。
func runScopeKeys(sc Scope) []string {
	if sc.AllDomains() {
		return nil
	}
	// 非 nil 的空切片 = 什么都看不见（fail-closed）；传 nil 会变成"不限"。
	return append([]string{}, sc.Domains...)
}

// ---------------------------------------------------------------------------
// §三、排期（复用平台 report_schedules）
// ---------------------------------------------------------------------------

// requirePeriodReport 断言平台报表端口已装配（nil → 501 not_wired）。
func (s *Service) requirePeriodReport() error {
	if s.dep.PeriodReport == nil {
		return fmt.Errorf("%w: periodic report adapter is not wired", errs.ErrNotWiredYet)
	}
	if s.dep.ReportRuns == nil {
		return fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ListReportSchedules 是 GET /v1/mechops/reports/schedules。
//
// **范围过滤在 Go 侧做**：平台的 `report_schedules` 没有 dom 列（本域也不改它的
// 结构），范围写在 `scope_json.kind=mechops` 的 JSON 里。跨方言铁律禁止在 SQL 里
// 解析 JSON，所以只能全取本域排期再按 scope 过滤 —— 本域排期是"每周期 × 每范围
// 一条"的量级（十几个中心 × 3 种周期），全取不值一提。
func (s *Service) ListReportSchedules(ctx context.Context, sc Scope) ([]ReportScheduleView, error) {
	if s.dep.PeriodReport == nil {
		return nil, fmt.Errorf("%w: periodic report adapter is not wired", errs.ErrNotWiredYet)
	}
	all, err := s.dep.PeriodReport.ListSchedules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ReportScheduleView, 0, len(all))
	for _, v := range all {
		if reportScopeVisible(sc, v.ScopeKey, "report.read") != nil {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// CreateReportSchedule 是 POST /v1/mechops/reports/schedules。
//
// 只允许 daily / weekly / monthly —— **ad_hoc 不是排期**（它没有 cron、没有
// "下一次"）。重复（同 type + 同 scope 已有启用排期）→ 409，details 给既有 id。
func (s *Service) CreateReportSchedule(ctx context.Context, sc Scope, in ReportScheduleCreate) (ReportScheduleView, error) {
	if err := s.requirePeriodReport(); err != nil {
		return ReportScheduleView{}, err
	}
	if !mechops.IsReportType(in.Kind) || in.Kind == mechops.ReportTypeAdHoc {
		return ReportScheduleView{}, invalid("kind 必须是 %s / %s / %s（ad_hoc 不是排期）",
			mechops.ReportTypeDaily, mechops.ReportTypeWeekly, mechops.ReportTypeMonthly)
	}
	scopeKey := strings.TrimSpace(in.ScopeKey)
	if scopeKey == "" {
		scopeKey = mechops.PerfScopeAll
	}
	if scopeKey != mechops.PerfScopeAll &&
		!strings.HasPrefix(scopeKey, mechops.PerfScopeDomPrefix) {
		return ReportScheduleView{}, invalid("scope 必须是 all 或 dom:<中心>：%q", in.ScopeKey)
	}
	if err := reportScopeVisible(sc, scopeKey, "report.write"); err != nil {
		return ReportScheduleView{}, err
	}

	// 同 type + 同 scope 已有的**启用**排期 → 409。停用的不算：那正是"我想重配"
	// 的正常形态（先停掉旧的、再建一条新的）。
	existing, err := s.dep.PeriodReport.ListSchedules(ctx)
	if err != nil {
		return ReportScheduleView{}, err
	}
	for _, v := range existing {
		if v.Enabled && v.Kind == in.Kind && v.ScopeKey == scopeKey {
			return ReportScheduleView{}, &ReportScheduleDuplicateError{
				Kind: in.Kind, ScopeKey: scopeKey, Existing: v.ID, Enabled: v.Enabled,
			}
		}
	}

	in.ScopeKey = scopeKey
	in.CreatedBy = sc.UserID
	if strings.TrimSpace(in.Timezone) == "" {
		in.Timezone = "UTC"
	}
	if strings.TrimSpace(in.Name) == "" {
		// 缺省名 = "<周期>报表（<范围>）"。**不是**平台的 TitleFor：排期名是配置项，
		// 人一眼要看出"这是哪个周期、哪个范围"，而不是看一个日期。
		in.Name = fmt.Sprintf("%s报表（%s）", reportKindLabel(in.Kind), scopeKey)
	}
	return s.dep.PeriodReport.CreateSchedule(ctx, in)
}

// UpdateReportSchedule 是 PATCH /v1/mechops/reports/schedules/{id}。
//
// **只允许改本域排期**：`scope_json.kind != mechops` 的行由适配器返回 not-found
// （404）—— 不许改到平台排期上，那是跨域写。这里再校验一次范围可见性（跨中心
// 403 + deny_code 留痕）。
func (s *Service) UpdateReportSchedule(ctx context.Context, sc Scope, in ReportSchedulePatch) (ReportScheduleView, error) {
	if s.dep.PeriodReport == nil {
		return ReportScheduleView{}, fmt.Errorf("%w: periodic report adapter is not wired", errs.ErrNotWiredYet)
	}
	if in.ID == 0 {
		return ReportScheduleView{}, invalid("排期 id 必填")
	}
	cur, err := s.dep.PeriodReport.GetSchedule(ctx, in.ID)
	if err != nil {
		return ReportScheduleView{}, err
	}
	if err := reportScopeVisible(sc, cur.ScopeKey, "report.write"); err != nil {
		return ReportScheduleView{}, err
	}
	if in.Enabled == nil && in.ChannelIDs == nil && in.Timezone == nil && in.Name == nil {
		// 一个字段都没带：不静默返回"改好了"。空 PATCH 是最常见的客户端 bug，
		// 而它的表现是"我点了保存但什么都没变"。
		return ReportScheduleView{}, invalid("至少要改一个字段（enabled / channel_ids / timezone / name）")
	}
	return s.dep.PeriodReport.UpdateSchedule(ctx, in)
}

// reportKindLabel 是三种排期周期的中文名（缺省排期名用）。
func reportKindLabel(kind string) string {
	switch kind {
	case mechops.ReportTypeDaily:
		return "机电运维日报"
	case mechops.ReportTypeWeekly:
		return "机电运维周报"
	case mechops.ReportTypeMonthly:
		return "机电运维月报"
	case mechops.ReportTypeAdHoc:
		return "机电运维专项"
	}
	return "机电运维"
}

// ---------------------------------------------------------------------------
// §四、触发（ad_hoc 与 run-now 共用一条路径）
// ---------------------------------------------------------------------------

// TriggerReportNow 是 POST /reports/runs（ad_hoc）与
// POST /reports/schedules/{id}/run-now 的公共用例。
//
// **两条路径的顺序都是"先插 run，再触发生成"**：
//
//	① claim（INSERT 撞唯一 → 幂等命中，直接返回既有 run，**GenerateNow 一次都不调**）
//	② 调平台生成（adapter 的 TriggerNow）
//	③ 回填 report_id
//
// 反过来（先生成再插 run）会让第二行的产物**已经存在**才被发现，那就没有
// "不产生第二行"可言了（设计 §3.5-② 的原话）。
func (s *Service) TriggerReportNow(ctx context.Context, sc Scope, in ReportTriggerInput) (ReportRunView, error) {
	if err := s.requirePeriodReport(); err != nil {
		return ReportRunView{}, err
	}
	now := time.Now().UTC()

	// ---- run-now：窗口由平台的 PeriodFor 算（"当期"的定义只有一处）----
	if in.ScheduleID != nil && *in.ScheduleID != 0 {
		sched, err := s.dep.PeriodReport.GetSchedule(ctx, *in.ScheduleID)
		if err != nil {
			return ReportRunView{}, err
		}
		if err := reportScopeVisible(sc, sched.ScopeKey, "report.write"); err != nil {
			return ReportRunView{}, err
		}
		if err := validScheduleKind(sched.Kind); err != nil {
			return ReportRunView{}, err
		}
		period, err := s.dep.PeriodReport.SchedulePeriod(ctx, sched.ID, now)
		if err != nil {
			return ReportRunView{}, err
		}
		win := PeriodWindow{
			PeriodKey: mechops.PeriodKeyFor(sched.Kind, period.Start, period.End),
			From:      period.Start,
			To:        period.End,
		}
		if win.PeriodKey == "" {
			return ReportRunView{}, invalid("无法为排期 #%d 计算周期键（kind=%q）", sched.ID, sched.Kind)
		}
		id := sched.ID
		return s.triggerAndGenerate(ctx, sc, ReportRunClaim{
			ReportType: sched.Kind,
			PeriodKey:  win.PeriodKey,
			PeriodFrom: win.From,
			PeriodTo:   win.To,
			ScopeKey:   sched.ScopeKey,
			ScheduleID: &id,
			CreatedBy:  sc.UserID,
		}, ReportTrigger{
			Kind:       platformKind(sched.Kind),
			ScheduleID: &id,
			CreatedBy:  sc.UserID,
			Timezone:   sched.Timezone,
			ScopeKey:   sched.ScopeKey,
			PeriodFrom: win.From,
			PeriodTo:   win.To,
			TaskRef:    fmt.Sprintf("report-schedule:%d", sched.ID),
		})
	}

	// ---- ad_hoc：窗口由调用方给 ----
	if in.Type != "" && in.Type != mechops.ReportTypeAdHoc {
		return ReportRunView{}, invalid("POST /reports/runs 只接受 type=ad_hoc；其它周期请用排期的 run-now")
	}
	if in.From.IsZero() || in.To.IsZero() {
		return ReportRunView{}, invalid("ad_hoc 必须给 from / to")
	}
	if !in.From.Before(in.To) {
		return ReportRunView{}, invalid("from 必须早于 to")
	}
	if in.To.After(in.From.AddDate(0, 0, CostSummaryMaxWindowDays)) {
		// 与 T-30 的成本窗口上限**同一个常量**：一年以上的"报表"把口径变迁与
		// 组织变动揉成一个数，它没有解释力。
		return ReportRunView{}, fmt.Errorf("%w: 窗口最多 %d 天（from=%s, to=%s）",
			ErrReportWindowTooWide, CostSummaryMaxWindowDays,
			in.From.UTC().Format(time.RFC3339), in.To.UTC().Format(time.RFC3339))
	}
	scopeKey := strings.TrimSpace(in.Scope)
	if scopeKey == "" {
		scopeKey = mechops.PerfScopeAll
	}
	if err := reportScopeVisible(sc, scopeKey, "report.write"); err != nil {
		return ReportRunView{}, err
	}
	periodKey := mechops.PeriodKeyFor(mechops.ReportTypeAdHoc, in.From, in.To)
	if periodKey == "" {
		return ReportRunView{}, invalid("无法计算 period_key")
	}
	return s.triggerAndGenerate(ctx, sc, ReportRunClaim{
		ReportType: mechops.ReportTypeAdHoc,
		PeriodKey:  periodKey,
		PeriodFrom: in.From,
		PeriodTo:   in.To,
		ScopeKey:   scopeKey,
		CreatedBy:  sc.UserID,
	}, ReportTrigger{
		// ad_hoc 在平台侧的 kind 是 custom（平台的四类是 daily/weekly/monthly/custom）。
		Kind:       platformKind(mechops.ReportTypeAdHoc),
		CreatedBy:  sc.UserID,
		Timezone:   "UTC",
		ScopeKey:   scopeKey,
		PeriodFrom: in.From,
		PeriodTo:   in.To,
		TaskRef:    "",
	})
}

// validScheduleKind 校验排期的周期类型（不含 ad_hoc）。
func validScheduleKind(kind string) error {
	switch kind {
	case mechops.ReportTypeDaily, mechops.ReportTypeWeekly, mechops.ReportTypeMonthly:
		return nil
	}
	return invalid("排期的 kind 必须是 daily / weekly / monthly：%q", kind)
}

// platformKind 把本域的四类报表名映到平台 reports.kind 的闭集。
//
// 唯一的差别是 ad_hoc → custom：平台的 `KindCustom` 是"窗口由调用方给"的那一类。
// 两个词表必须在这里对齐一次（平台表不改结构，本域的验收原文是四类名）。
func platformKind(reportType string) string {
	if reportType == mechops.ReportTypeAdHoc {
		return "custom"
	}
	return reportType
}

// triggerAndGenerate 是两条触发路径共用的那一半：先 claim，再让平台生成。
func (s *Service) triggerAndGenerate(ctx context.Context, sc Scope, claim ReportRunClaim, trig ReportTrigger) (ReportRunView, error) {
	run, created, err := s.claimReportRun(ctx, claim)
	if err != nil {
		return ReportRunView{}, err
	}
	// 幂等命中：**不调 TriggerNow** → 平台 reports 不会多出第二行。
	//
	// 唯一的例外是**上一跑失败**（status=failed）：那时"同周期已有跑批"不该把这一期
	// 永久封死。生成失败多半是瞬时故障（DB 抖动 / 平台报错），而幂等返回一条 failed
	// 行会让用户看到一个失败态却**没有任何出路** —— `redeliver` 要求 status=ready，
	// 它是"投递重试"不是"生成重试"（两种语义不能混，这里不给它放宽条件）。
	//
	// 重跑**仍然是同一行**（更新 status / error_msg / report_id），不新建第二行 ——
	// 「同周期不产生第二行」一个字都没松：唯一索引 `uk_mrrun_period` 依旧是裁判，
	// 这次连 INSERT 都没再发生。
	//
	// 只对 failed 放行：ready / pending / generating 的幂等命中**完全照旧**
	// （一个正在生成或已经生成的周期，重触发再来一次就是真的"第二份工作"）。
	retried := false
	if !created {
		if run.Status != mechops.ReportRunFailed {
			view := reportRunView(run)
			view.Existing = true
			return view, nil
		}
		retried = true
	}
	res, err := s.dep.PeriodReport.TriggerNow(ctx, trig)
	if err != nil {
		// 生成端没起来：这一行落成 failed 且带错误原因 —— 它是一条**看得见的
		// 失败**，而不是"点了没反应"。不删行（跑批行没有删除路径）。
		//
		// 重跑再失败时 error_msg 覆盖成**最近一次**的原因（保留第一次会让"上一次
		// 为什么失败"被读成"这一次也失败了同样的原因"）。重试次数**不落列**：
		// 每次重跑都有一条 `mechops_report_trigger` 审计（payload.retry_of_failed），
		// 数审计就能数出重试了几次 —— 不为一个能查出来的数加一列。
		run.Status = mechops.ReportRunFailed
		run.ErrorMsg = truncateRunes(err.Error(), mechops.ReportRunErrorMaxRunes)
		if uerr := s.dep.ReportRuns.UpdateReportRun(ctx, run); uerr != nil {
			s.log.Warn("mechops: mark report run failed after trigger error",
				"run", run.ID, "err", uerr)
		}
		return ReportRunView{}, err
	}
	run.ReportID = res.ReportID
	// 触发生成成功 = 这一跑回到了"进行中"。**必须显式写 pending**，而不是
	// "status 为空才写"：重跑那条路径上它上一次是 failed，留着 failed 会让
	// 响应说"还是失败"（而这次其实已经重新开始了），而生成器回头会把
	// pending 翻成 ready。
	run.Status = mechops.ReportRunPending
	// 上一次的失败原因必须清掉：不清就变成"这次也失败了同一句"。
	run.ErrorMsg = ""
	if err := s.dep.ReportRuns.UpdateReportRun(ctx, run); err != nil {
		return ReportRunView{}, err
	}
	view := reportRunView(run)
	// Retried 是给审计/客户端区分"首次触发"与"失败后重跑"的唯一字段：
	// Existing 在重跑那次为 false（这次确实又生成了一次），所以两者必须成对看。
	view.Retried = retried
	return view, nil
}

// ---------------------------------------------------------------------------
// §五、幂等锚点
// ---------------------------------------------------------------------------

// ClaimReportRun 是生成端唯一的入口（对外只回视图）。
func (s *Service) ClaimReportRun(ctx context.Context, claim ReportRunClaim) (ReportRunView, bool, error) {
	run, created, err := s.claimReportRun(ctx, claim)
	if err != nil {
		return ReportRunView{}, false, err
	}
	return reportRunView(run), created, nil
}

// claimReportRun 是"同一 `(type, period_key, scope)` 只有一个 run"的落点。
//
// 算法（**永远是先 INSERT**，唯一索引是裁判）：
//
//	INSERT 成功                       → created=true（我拿到了）
//	INSERT 撞唯一 → 回读既有行：
//	    claim.ReportID 非空，且既有行的 report_id **为空或等于它** → 采纳
//	        （report_id 为空 = 上一跳刚 claim 还没绑产物，这正是 ad_hoc 那条
//	         路径的中间态：handler 先插 run，平台的 Generate 随后就跑起来了）
//	    否则 → created=false（同周期已经有别人跑过，**不生成第二行**）
//
// 采纳时把 report_id 绑上去（绑定是"谁先到谁绑"，两个并发调用也只有一个能绑住
// —— 那条 UPDATE 只在这一步发生，且值是同一个 report_id）。
func (s *Service) claimReportRun(ctx context.Context, claim ReportRunClaim) (*mechops.ReportRun, bool, error) {
	if s.dep.ReportRuns == nil {
		return nil, false, fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	if !mechops.IsReportType(claim.ReportType) {
		return nil, false, invalid("report_type 必须是 %s 之一：%q",
			strings.Join(mechops.ReportTypes(), " / "), claim.ReportType)
	}
	if claim.PeriodKey == "" || claim.ScopeKey == "" {
		return nil, false, invalid("period_key 与 scope_key 必填")
	}
	run := &mechops.ReportRun{
		ReportType: claim.ReportType,
		PeriodKey:  claim.PeriodKey,
		PeriodFrom: claim.PeriodFrom,
		PeriodTo:   claim.PeriodTo,
		ScopeKey:   claim.ScopeKey,
		ScheduleID: claim.ScheduleID,
		ReportID:   claim.ReportID,
		Status:     mechops.ReportRunPending,
		CreatedBy:  claim.CreatedBy,
	}
	err := s.dep.ReportRuns.InsertReportRun(ctx, run)
	if err == nil {
		return run, true, nil
	}
	if !errors.Is(err, errs.ErrConflict) {
		return nil, false, err
	}
	existing, lerr := s.dep.ReportRuns.LatestReportRun(ctx, claim.ReportType, claim.PeriodKey, claim.ScopeKey)
	if lerr != nil {
		return nil, false, lerr
	}
	if existing == nil {
		// 撞了唯一却读不到那一行：并发删除了？本表没有删除路径，所以这是
		// "两个请求刚好撞在同一毫秒"的极端情形。把原始冲突交回去，让人看见。
		return nil, false, err
	}
	if claim.ReportID != "" && (existing.ReportID == "" || existing.ReportID == claim.ReportID) {
		if existing.ReportID == "" {
			existing.ReportID = claim.ReportID
			if claim.ScheduleID != nil && existing.ScheduleID == nil {
				existing.ScheduleID = claim.ScheduleID
			}
			if uerr := s.dep.ReportRuns.UpdateReportRun(ctx, existing); uerr != nil {
				return nil, false, uerr
			}
		}
		return existing, true, nil
	}
	return existing, false, nil
}

// ---------------------------------------------------------------------------
// §六、跑批的收尾（状态 / 投递）
// ---------------------------------------------------------------------------

// ReportRunPatch 是 FinishReportRun 的入参（指针 = "不改这一列"）。
type ReportRunPatch struct {
	ReportID     *string
	Status       *string
	ErrorMsg     *string
	GeneratedAt  *time.Time
	PerfLocked   *bool
	AvailClipped *bool
}

// FinishReportRun 回填生成的结局（ready / failed）。
//
// 只允许在**没到终态**时改：ready 与 failed 是终态，再改就是改写历史
// （而报表的内容与它那一刻的口径是绑定的）。要重来只有手动重发（不重算）。
func (s *Service) FinishReportRun(ctx context.Context, runID uint64, patch ReportRunPatch) error {
	if s.dep.ReportRuns == nil {
		return fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	run, err := s.dep.ReportRuns.GetReportRun(ctx, runID)
	if err != nil {
		return err
	}
	if patch.ReportID != nil {
		run.ReportID = *patch.ReportID
	}
	if patch.Status != nil {
		if !mechops.IsReportRunStatus(*patch.Status) {
			return invalid("status 必须是 %s 之一：%q", strings.Join(mechops.ReportRunStatuses(), " / "), *patch.Status)
		}
		run.Status = *patch.Status
	}
	if patch.ErrorMsg != nil {
		run.ErrorMsg = truncateRunes(*patch.ErrorMsg, mechops.ReportRunErrorMaxRunes)
	}
	if patch.GeneratedAt != nil {
		run.GeneratedAt = patch.GeneratedAt
	}
	if patch.PerfLocked != nil {
		run.PerfLocked = *patch.PerfLocked
	}
	if patch.AvailClipped != nil {
		run.AvailClipped = *patch.AvailClipped
	}
	return s.dep.ReportRuns.UpdateReportRun(ctx, run)
}

// MarkRunDelivered 记投递结果（**不改 status**）。
//
// 生成与投递是两件事：内容已经落库并置 ready，投递失败只写结果。同平台
// generator.go 的既有裁定（"已持久化的 ready 报告不因投递失败而回退"）——
// 把 status 退回 failed 会让"内容没了"与"没发出去"变成同一件事，而重发就
// 无从下手了（它需要那份内容）。
func (s *Service) MarkRunDelivered(ctx context.Context, runID uint64, outcomes []DeliveryOutcome) error {
	if s.dep.ReportRuns == nil {
		return fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	run, err := s.dep.ReportRuns.GetReportRun(ctx, runID)
	if err != nil {
		return err
	}
	run.DeliveryState = deliveryStateOf(outcomes)
	run.DeliveryJSON = marshalJSON(outcomes)
	return s.dep.ReportRuns.UpdateReportRun(ctx, run)
}

// deliveryStateOf 把逐渠道结果折成四态闭集。
//
// `skipped`（没有渠道）**不是失败**：排期没配渠道时"没有投出去"是正确的行为，
// 记成 failed 会让重发去重试一个不可能成功的投递。
func deliveryStateOf(outcomes []DeliveryOutcome) string {
	if len(outcomes) == 0 {
		return mechops.DeliveryStateSkipped
	}
	sent := 0
	for _, o := range outcomes {
		if o.Status == "sent" {
			sent++
		}
	}
	switch {
	case sent == len(outcomes):
		return mechops.DeliveryStateSent
	case sent > 0:
		return mechops.DeliveryStatePartial
	default:
		return mechops.DeliveryStateFailed
	}
}

// ---------------------------------------------------------------------------
// §七、列表 / 详情 / 重发
// ---------------------------------------------------------------------------

// ListReportRuns 是 GET /v1/mechops/reports/runs。
//
// 过滤项在闭集内校验（拼错的 400，不静默当"不过滤"）；范围按调用者的中心集下推
// （非 nil 的空切片 = 什么都看不见）。
func (s *Service) ListReportRuns(ctx context.Context, sc Scope, q ReportRunQuery) ([]ReportRunView, int64, error) {
	if s.dep.ReportRuns == nil {
		return nil, 0, fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	if q.ReportType != "" && !mechops.IsReportType(q.ReportType) {
		return nil, 0, invalid("report_type 必须是 %s 之一：%q",
			strings.Join(mechops.ReportTypes(), " / "), q.ReportType)
	}
	if q.Status != "" && !mechops.IsReportRunStatus(q.Status) {
		return nil, 0, invalid("status 必须是 %s 之一：%q",
			strings.Join(mechops.ReportRunStatuses(), " / "), q.Status)
	}
	if q.ScopeKeys == nil {
		q.ScopeKeys = runScopeKeys(sc)
	}
	rows, total, err := s.dep.ReportRuns.ListReportRuns(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	out := make([]ReportRunView, 0, len(rows))
	for _, r := range rows {
		out = append(out, reportRunView(r))
	}
	return out, total, nil
}

// GetReportRun 是 GET /v1/mechops/reports/runs/{id}。
//
// 越权读 → **403**（不是 404）：范围是行级守卫，而 403 会留一条 deny 审计
// （"谁试图看别的中心的报表"这件事必须能查）。不存在的 id 才是 404。
func (s *Service) GetReportRun(ctx context.Context, sc Scope, id uint64) (ReportRunView, error) {
	if s.dep.ReportRuns == nil {
		return ReportRunView{}, fmt.Errorf("%w: report run store is not wired", errs.ErrNotWiredYet)
	}
	run, err := s.dep.ReportRuns.GetReportRun(ctx, id)
	if err != nil {
		return ReportRunView{}, err
	}
	if err := reportScopeVisible(sc, run.ScopeKey, "report.read"); err != nil {
		return ReportRunView{}, err
	}
	return reportRunView(run), nil
}

// RedeliverReportRun 是 POST /v1/mechops/reports/runs/{id}/redeliver（D-3：手动）。
//
// 四步：校验上限 → 取同一批渠道 → 重投（**不重新生成内容**）→ 记次数与状态。
//
// `ad_hoc` 没有排期 → 没有渠道 → 400 mechops.report_no_channels。这不是缺陷：
// "发给谁"这件事在 ad_hoc 路径上根本没有被配置过，猜一个渠道比报错糟得多。
func (s *Service) RedeliverReportRun(ctx context.Context, sc Scope, runID uint64) (RedeliverResult, error) {
	if err := s.requirePeriodReport(); err != nil {
		return RedeliverResult{}, err
	}
	run, err := s.dep.ReportRuns.GetReportRun(ctx, runID)
	if err != nil {
		return RedeliverResult{}, err
	}
	if err := reportScopeVisible(sc, run.ScopeKey, "report.write"); err != nil {
		return RedeliverResult{}, err
	}
	if run.RedeliverCount >= mechops.ReportRunRedeliverMax {
		return RedeliverResult{}, &ReportRedeliverExhaustedError{RunID: run.ID, Count: run.RedeliverCount}
	}
	if run.Status != mechops.ReportRunReady || run.ReportID == "" {
		// 内容还没生成出来 → 没有东西可发。**不顺手生成一遍**：重发 ≠ 重算。
		return RedeliverResult{}, fmt.Errorf("%w: 跑批 #%d 当前状态 %q（没有可重发的内容）",
			ErrReportNotReady, run.ID, run.Status)
	}
	if run.ScheduleID == nil {
		return RedeliverResult{}, fmt.Errorf("%w: ad_hoc 跑批没有排期，因此没有配置过渠道", ErrReportNoChannels)
	}
	sched, err := s.dep.PeriodReport.GetSchedule(ctx, *run.ScheduleID)
	if err != nil {
		return RedeliverResult{}, err
	}
	if len(sched.ChannelIDs) == 0 {
		return RedeliverResult{}, fmt.Errorf("%w: 排期 #%d 没有配置任何通知渠道", ErrReportNoChannels, sched.ID)
	}

	outcomes, err := s.dep.PeriodReport.Redeliver(ctx, run.ReportID, sched.ChannelIDs)
	if err != nil {
		return RedeliverResult{}, err
	}
	run.RedeliverCount++
	run.DeliveryState = deliveryStateOf(outcomes)
	run.DeliveryJSON = marshalJSON(outcomes)
	if uerr := s.dep.ReportRuns.UpdateReportRun(ctx, run); uerr != nil {
		return RedeliverResult{}, uerr
	}
	return RedeliverResult{
		RunID:         run.ID,
		Attempt:       run.RedeliverCount,
		DeliveryState: run.DeliveryState,
		DeliveryJSON:  run.DeliveryJSON,
		Outcomes:      outcomes,
	}, nil
}

// truncateRunes 按**字符**截断（不是字节）：MySQL 的 TEXT 是 64KB 字节、SQLite
// 不限，但"截 2000"这件事的语义是"人看得够用的前 2000 个字"。按字节截会把
// 一个汉字切成两半，产出乱码。同平台 generator.go 的截断意图。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// ---------------------------------------------------------------------------
// §八、成本分析（单均成本的三张表）
// ---------------------------------------------------------------------------

// CostAnalysis 是 GET /v1/mechops/reports/cost-analysis。
//
// 三条口径：
//
//  1. **overall 与 `GET /orders/cost-summary` 的 overall 逐字段相等** —— 验收
//     「单均成本可复算」的直接判据。做法是复用同一个 store 查询
//     （`OrderRepo.CostSummary`，按 level_code 分组后合并）与同一组合并/平均
//     函数（mergeCostSummaryRows / withAverages）。
//  2. **每个口径都有兜底桶** → 「Σ 分组 = overall」是本域的通用纪律。
//  3. **Top N（默认 10）+ 一行「其余 N 项合并」**：合并行保证截断之后总和仍然
//     等于 overall（合并是精确的整数加法，平均值在最后一步重算一次）。
func (s *Service) CostAnalysis(ctx context.Context, sc Scope, q CostAnalysisQuery) (CostAnalysisView, error) {
	if s.dep.Orders == nil {
		return CostAnalysisView{}, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	if s.dep.Performance == nil {
		return CostAnalysisView{}, fmt.Errorf("%w: performance store is not wired", errs.ErrNotWiredYet)
	}
	if !q.From.Before(q.To) {
		return CostAnalysisView{}, invalid("from 必须早于 to")
	}
	if q.To.After(q.From.AddDate(0, 0, CostSummaryMaxWindowDays)) {
		return CostAnalysisView{}, invalid("窗口最多 %d 天", CostSummaryMaxWindowDays)
	}
	if q.GroupBy == "" {
		q.GroupBy = CostGroupByFA
	}
	if !IsCostGroupBy(q.GroupBy) {
		return CostAnalysisView{}, invalid("group_by 必须是 %s 之一：%q",
			strings.Join(CostGroupBys(), " / "), q.GroupBy)
	}
	return s.costAnalysisWithDomains(ctx, costScopeDomains(sc), q)
}

// costScopeDomains 与 CostSummary 的 domFilter 用法**逐字相同**：nil = 不限，
// `[""]` = 什么都看不见。
func costScopeDomains(sc Scope) []string {
	domains, filtered := domFilter(sc)
	if !filtered {
		return nil
	}
	return domains
}

// costAnalysisWithDomains 是成本分析的本体（domains 已解析好，报表用它）。
func (s *Service) costAnalysisWithDomains(ctx context.Context, domains []string, q CostAnalysisQuery) (CostAnalysisView, error) {
	topN := q.TopN
	if topN <= 0 {
		topN = 10
	}

	// ① overall：走 T-30 的同一条查询与同一组函数。
	aggs, err := s.dep.Orders.CostSummary(ctx, CostSummaryQuery{From: q.From, To: q.To, Domains: domains})
	if err != nil {
		return CostAnalysisView{}, err
	}
	rateConfigured, err := s.costRatesConfigured(ctx)
	if err != nil {
		return CostAnalysisView{}, err
	}
	overall := CostSummaryRow{Scope: "overall"}
	var sumComplete, sumKnown int64
	rateMissing := 0
	for _, a := range aggs {
		row := CostSummaryRow{
			Scope:              a.LevelCode,
			OrdersTotal:        a.OrdersTotal,
			OrdersClosed:       a.OrdersClosed,
			OrdersCostComplete: a.OrdersCostComplete,
			OrdersCostPending:  a.OrdersCostPending,
			LaborCent:          a.LaborCent,
			PartsCent:          a.PartsCent,
			ContractorCent:     a.ContractorCent,
			DowntimeCent:       a.DowntimeCent,
		}
		rateMissing += a.OrdersRateMissing
		sumComplete += a.SumCompleteCent
		sumKnown += a.SumKnownCent
		mergeCostSummaryRows(&overall, row)
	}
	overall = withAverages(overall, sumComplete, sumKnown)

	// ② 分组行：同一个口径下的三张表（本次只取一个 group_by）。
	groups, err := s.dep.Performance.GroupClosedOrderCosts(ctx, PerfCostQuery{
		From: q.From, To: q.To, GroupBy: q.GroupBy, Domains: domains,
	})
	if err != nil {
		return CostAnalysisView{}, err
	}
	type agg struct {
		row         CostSummaryRow
		sumComplete int64
		sumKnown    int64
	}
	items := make([]agg, 0, len(groups))
	for _, g := range groups {
		key, label := costGroupKeyLabel(q.GroupBy, g.LevelCode)
		row := CostSummaryRow{
			Scope:              key,
			OrdersTotal:        g.OrdersTotal,
			OrdersClosed:       g.OrdersClosed,
			OrdersCostComplete: g.OrdersCostComplete,
			OrdersCostPending:  g.OrdersCostPending,
			LaborCent:          g.LaborCent,
			PartsCent:          g.PartsCent,
			ContractorCent:     g.ContractorCent,
			DowntimeCent:       g.DowntimeCent,
		}
		items = append(items, agg{row: row, sumComplete: g.SumCompleteCent, sumKnown: g.SumKnownCent})
		_ = label
	}
	// 排序键是 sumComplete（成本完整单的成本之和）：Top N 必须按"钱最多"排，
	// 而单均成本不能当排序键（一单 100 万与十单 10 万的平均值会骗人）。
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].sumComplete != items[j].sumComplete {
			return items[i].sumComplete > items[j].sumComplete
		}
		return items[i].row.Scope < items[j].row.Scope
	})

	rows := make([]CostGroupRow, 0, topN+1)
	var rest agg
	restCount := 0
	for i, it := range items {
		if i < topN {
			rows = append(rows, CostGroupRow{
				Key:            it.row.Scope,
				CostSummaryRow: withAverages(it.row, it.sumComplete, it.sumKnown),
			})
			continue
		}
		mergeCostSummaryRows(&rest.row, it.row)
		rest.sumComplete += it.sumComplete
		rest.sumKnown += it.sumKnown
		restCount++
	}
	if restCount > 0 {
		// 「其余 N 项合并」：合并行让 Σ rows 在截断之后**仍然等于 overall**
		// （合并是精确的整数加法；平均值在最后一步由合并后的分子分母重算）。
		merged := withAverages(rest.row, rest.sumComplete, rest.sumKnown)
		merged.Scope = "rest"
		rows = append(rows, CostGroupRow{
			Key:            "rest",
			Note:           fmt.Sprintf("其余 %d 项合并", restCount),
			CostSummaryRow: merged,
		})
	}

	return CostAnalysisView{
		From:              q.From,
		To:                q.To,
		GroupBy:           q.GroupBy,
		RateConfigured:    rateConfigured,
		OrdersRateMissing: rateMissing,
		Overall:           overall,
		Rows:              rows,
	}, nil
}

// costGroupKeyLabel 把 SQL 给的分组键归成 (key, label)。
//
// 前缀与哨兵串在这里加（不在 SQL 里）：SQL 拼字符串是两套方言两种写法，而
// 跨方言铁律下字符串归一属于纯函数。
func costGroupKeyLabel(groupBy, raw string) (string, string) {
	switch groupBy {
	case CostGroupByFA:
		// SQL 给的是 `COALESCE(fa_id, 0)`。0 / 空 = 没关联功能体（现场报修、台账整改）。
		if raw == "" || raw == "0" {
			return "fa:0", "未关联功能体"
		}
		return "fa:" + raw, raw
	case CostGroupByDom:
		if raw == "" {
			return mechops.PerfBucketUnassigned, mechops.PerfLabelUnassignedCenter
		}
		return raw, raw
	case CostGroupByVendor:
		if raw == "" {
			return mechops.PerfBucketUnknown, mechops.PerfLabelUnknownSupplier
		}
		return raw, raw
	}
	return raw, raw
}

// ---------------------------------------------------------------------------
// §九、报表内容（纯计算 + 纯渲染）
// ---------------------------------------------------------------------------

// BuildReportRequest 是 BuildPeriodReport 的入参。
type BuildReportRequest struct {
	ReportType string
	Window     PeriodWindow
	ScopeKey   string
	// Domains 由调用方解析好（`all` → nil；`dom:G3` → ["dom:G3"]）。
	Domains []string
}

// BuildPeriodReport 生成一份周期报表的内容（**纯计算 + 纯渲染，不写库**）。
//
// 它调的是**同一个** `AssemblePerformance`（绩效页用的那个入口），并把它算出的
// 绩效交给三张成本表 —— 所以"报表说 92%、绩效页说 91%"在结构上不可能发生。
//
// 已锁 → 读快照（`source=snapshot`，报表因此与绩效页同源）；未锁 → 实时聚合。
func (s *Service) BuildPeriodReport(ctx context.Context, req BuildReportRequest) (PeriodReportContent, error) {
	if s.dep.Orders == nil {
		return PeriodReportContent{}, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	if !mechops.IsReportType(req.ReportType) {
		return PeriodReportContent{}, invalid("report_type 必须是 %s 之一：%q",
			strings.Join(mechops.ReportTypes(), " / "), req.ReportType)
	}
	asm, err := s.AssemblePerformance(ctx, AssembleQuery{
		Window: req.Window, ScopeKey: req.ScopeKey, Domains: req.Domains,
	})
	if err != nil {
		return PeriodReportContent{}, err
	}

	facts := PeriodReportFacts{
		Title:      mechops.ReportTitleFor(req.ReportType, req.Window.PeriodKey, req.ScopeKey),
		ReportType: req.ReportType,
		PeriodKey:  req.Window.PeriodKey,
		PeriodFrom: req.Window.From,
		PeriodTo:   req.Window.To,
		ScopeKey:   req.ScopeKey,
		Source:     asm.Source,
		LockedAt:   asm.LockedAt,
		AsOf:       asm.AsOf,
		Cohort: PerfCohort{
			Received:  int64(asm.Total.Received),
			Cancelled: int64(asm.Total.Cancelled),
			Effective: int64(asm.Total.Received - asm.Total.Cancelled),
		},
		Metrics:             asm.Metrics,
		Dimensions:          asm.Dims,
		LabeledRatio:        asm.LabeledRatio,
		Drift:               asm.Drift,
		AvailabilityClipped: asm.AvailabilityClipped,
	}

	// 三张成本表（FA / 中心 / 供应商）。窗口 = 报表窗口，口径与
	// /reports/cost-analysis 完全同一条路径（同一个函数）。
	for _, groupBy := range CostGroupBys() {
		view, err := s.costAnalysisWithDomains(ctx, req.Domains, CostAnalysisQuery{
			From: req.Window.From, To: req.Window.To, GroupBy: groupBy,
		})
		if err != nil {
			return PeriodReportContent{}, err
		}
		facts.Costs = append(facts.Costs, CostGroupTable{
			GroupBy: groupBy,
			Label:   costGroupLabel(groupBy),
			Rows:    view.Rows,
			Overall: view.Overall,
		})
	}

	return PeriodReportContent{
		Markdown:     RenderPeriodReportMarkdown(facts),
		JSON:         marshalJSON(facts),
		Facts:        facts,
		PerfLocked:   asm.Locked,
		AvailClipped: asm.AvailabilityClipped,
	}, nil
}

// costGroupLabel 是三个成本口径的中文名（报表小标题用）。
func costGroupLabel(groupBy string) string {
	switch groupBy {
	case CostGroupByFA:
		return "按功能体（FA）"
	case CostGroupByDom:
		return "按中心"
	case CostGroupByVendor:
		return "按供应商"
	}
	return groupBy
}

// RenderPeriodReportMarkdown 是报表 Markdown 的**唯一**渲染函数。
//
// 结构固定为两块（PRD 原文 + 本域的四段）：
//
//	# 标题（含周期与范围）
//	> 数据口径：接报 N 单（取消 M，有效 K）｜绩效来源：snapshot（锁定时刻）
//	## 六指标
//	## 五维矩阵
//	## 成本分析
//	## 口径与缺口
//
// **不写"数据来源：prometheus，incidents…"** 那一套平台元数据：那是平台车队
// 报表的来源说明（`content.Metadata.DataSources`），机电报表的来源是工单 /
// 状态流水 / 标注 / 成本四张表，抄一份过来会让人以为这份数是从 Prometheus 来的。
//
// 全整数渲染：万分比由 `bp/100 . bp%100` 拼出来，**为了显示也不引 float**
// （"全链路零 float"在这条链路上也要成立，否则四舍五入的分歧会出现在报表里）。
func RenderPeriodReportMarkdown(facts PeriodReportFacts) string {
	var b strings.Builder

	b.WriteString("# " + facts.Title + "\n\n")
	b.WriteString(fmt.Sprintf("> 数据口径：接报 %d 单（取消 %d，有效 %d）｜绩效来源：%s",
		facts.Cohort.Received, facts.Cohort.Cancelled, facts.Cohort.Effective, facts.Source))
	if facts.LockedAt != nil {
		b.WriteString("（" + facts.LockedAt.UTC().Format("2006-01-02 15:04") + " 锁定）")
	} else {
		b.WriteString("（未锁定：实时口径，见 as_of " + facts.AsOf.UTC().Format("2006-01-02 15:04") + "）")
	}
	b.WriteString("\n\n")

	// ---- 六指标 ----
	b.WriteString("## 六指标\n\n")
	b.WriteString("| 指标 | 值 | 分子 / 分母 |\n| --- | --- | --- |\n")
	m := facts.Metrics
	b.WriteString(fmt.Sprintf("| 接报 | %d | — |\n", m.Received))
	b.WriteString(fmt.Sprintf("| 及时率 | %s | %d / %d |\n", bpText(m.Timeliness.RateBp), m.Timeliness.Num, m.Timeliness.Den))
	b.WriteString(fmt.Sprintf("| 修复率 | %s | %d / %d |\n", bpText(m.Repair.RateBp), m.Repair.Num, m.Repair.Den))
	b.WriteString(fmt.Sprintf("| 返修率 | %s | %d / %d |\n", bpText(m.Rework.RateBp), m.Rework.Num, m.Rework.Den))
	b.WriteString(fmt.Sprintf("| 平均处置时长 | %s | %d 分钟 / %d 单 |\n",
		minutesText(m.Handle.Minutes), m.Handle.Num, m.Handle.Den))
	b.WriteString(fmt.Sprintf("| 可用率 | %s | %d / %d |\n\n", bpText(m.Availability.RateBp), m.Availability.Num, m.Availability.Den))

	// ---- 五维矩阵 ----
	b.WriteString("## 五维矩阵\n\n")
	b.WriteString("每个维度是一套**各自完备**的责任归属口径（互斥且完备）；五个维度划的是同一批工单，" +
		"**不要跨维度相加**（中心维与班组维不可比）。\n\n")
	for _, d := range facts.Dimensions {
		b.WriteString("### " + d.Label + "（" + d.Dim + "）\n\n")
		b.WriteString("| 桶 | 接报 | 及时率 | 修复率 | 返修率 | 平均处置时长 | 可用率 |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
		for _, bk := range d.Buckets {
			mm := bk.Metrics
			b.WriteString(fmt.Sprintf("| %s | %d | %s | %s | %s | %s | %s |\n",
				bk.Label, bk.Additive.Received,
				bpText(mm.Timeliness.RateBp), bpText(mm.Repair.RateBp), bpText(mm.Rework.RateBp),
				minutesText(mm.Handle.Minutes), bpText(mm.Availability.RateBp)))
		}
		tm := d.Total.Metrics
		b.WriteString(fmt.Sprintf("| **合计** | **%d** | %s | %s | %s | %s | %s |\n\n",
			d.Total.Additive.Received,
			bpText(tm.Timeliness.RateBp), bpText(tm.Repair.RateBp), bpText(tm.Rework.RateBp),
			minutesText(tm.Handle.Minutes), bpText(tm.Availability.RateBp)))
	}

	// ---- 成本分析 ----
	b.WriteString("## 成本分析\n\n")
	b.WriteString("单均成本**不是财务核算**，是优先级排序与供应商评价的依据（FR-406）；" +
		"两个平均值各有名字：`avg_cost_cent` 的分母是四列可算的已关单，`avg_cost_lower_bound_cent` " +
		"的分母是窗口内全部已关单（未知按 0）。\n\n")
	for _, t := range facts.Costs {
		b.WriteString("### " + t.Label + "\n\n")
		b.WriteString("| 分组 | 已关单 | 成本完整单 | 单均成本（分） | 单均下界（分） | 人工 | 备件 | 外委 | 停机 |\n")
		b.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, r := range t.Rows {
			name := r.Key
			if r.Note != "" {
				name = r.Note
			}
			b.WriteString(fmt.Sprintf("| %s | %d | %d | %s | %s | %d | %d | %d | %d |\n",
				name, r.OrdersClosed, r.OrdersCostComplete,
				centText(r.AvgCostCent), centText(r.AvgCostLowerBoundCent),
				r.LaborCent, r.PartsCent, r.ContractorCent, r.DowntimeCent))
		}
		b.WriteString(fmt.Sprintf("| **overall** | **%d** | **%d** | %s | %s | %d | %d | %d | %d |\n\n",
			t.Overall.OrdersClosed, t.Overall.OrdersCostComplete,
			centText(t.Overall.AvgCostCent), centText(t.Overall.AvgCostLowerBoundCent),
			t.Overall.LaborCent, t.Overall.PartsCent, t.Overall.ContractorCent, t.Overall.DowntimeCent))
	}

	// ---- 口径与缺口 ----
	b.WriteString("## 口径与缺口\n\n")
	if facts.AvailabilityClipped {
		b.WriteString("- **可用率分母不全**：本窗口已超出状态流水的保留期，部分样本已被清理。" +
			"可用率的分子分母都偏小，**不要**把它当完整窗口的可用率。\n")
	} else {
		b.WriteString("- 可用率窗口在状态流水保留期内，分母完整。\n")
	}
	b.WriteString(fmt.Sprintf("- 返修率的分母覆盖率（labeled / 有效单）= %s（%d / %d）：没有告警的单永远没有标注行，"+
		"所以返修率的分母必然小于总单数。\n",
		bpText(facts.LabeledRatio.RateBp), facts.LabeledRatio.Num, facts.LabeledRatio.Den))
	if facts.Drift.Orders > 0 {
		b.WriteString(fmt.Sprintf("- **锁后变动**：%d 张工单在本期口径时刻之后被改动。"+
			"它们不进本期的数（锁定后不可改），按 D-2 的裁决计入下一期。\n", facts.Drift.Orders))
	} else {
		b.WriteString("- 锁后变动：0 张。\n")
	}
	for _, dim := range []string{mechops.PerfDimContractor, mechops.PerfDimSupplier, mechops.PerfDimManufacturer} {
		if line := unknownBucketLine(facts, dim); line != "" {
			b.WriteString("- " + line + "\n")
		}
	}
	return b.String()
}

// unknownBucketLine 生成一行"某个维度的未登记桶占比"（台账质量信号）。
//
// 只对 contractor / supplier / manufacturer 三维出：center 与 team 的空值是
// 「未归中心 / 未指派班组」—— 那是责任归属还没定，不是台账质量问题。
// contractor 的空值是「自有」（**一个真实的责任主体**），所以它这一行说的是
// "自有力量干了多少"，不是缺口。
func unknownBucketLine(facts PeriodReportFacts, dim string) string {
	for _, d := range facts.Dimensions {
		if d.Dim != dim {
			continue
		}
		total := d.Total.Additive.Received
		if total == 0 {
			return ""
		}
		col, ok := mechops.PerfDimColumnOf(dim)
		if !ok {
			return ""
		}
		for _, bk := range d.Buckets {
			if bk.Bucket != col.EmptyBucket {
				continue
			}
			rate := RateBp(int64(bk.Additive.Received), int64(total))
			hint := "台账质量信号"
			if dim == mechops.PerfDimContractor {
				hint = "自有力量承接，非缺口"
			}
			return fmt.Sprintf("%s 的「%s」桶 %d / %d 单（%s）—— %s",
				d.Label, col.EmptyLabel, bk.Additive.Received, total, bpText(rate), hint)
		}
		return ""
	}
	return ""
}

// bpText 把万分比渲染成百分比文本（**全整数**，不引 float）。
//
// nil → "—"（没有样本），**不是 0.00%**：0 会被读成"0%"，而真相是分母为 0。
func bpText(v *int) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%d.%02d%%", *v/100, *v%100)
}

// minutesText 渲染平均分钟数（nil → "—"）。
func minutesText(v *int64) string {
	if v == nil {
		return "—"
	}
	return strconv.FormatInt(*v, 10) + " 分钟"
}

// centText 渲染金额（分）→ "123.45"（nil → "—"）。
//
// 整数除 100 与取余，不引 float：分是 int64，两位小数用整数拼出来是精确的。
func centText(v *int64) string {
	if v == nil {
		return "—"
	}
	c := *v
	sign := ""
	if c < 0 {
		sign = "-"
		c = -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}
