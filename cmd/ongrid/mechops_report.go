package main

// ---------------------------------------------------------------------------
// T-50 周期报表的平台 report 域适配器
//
// **唯一允许 import 平台 report 域的 mechops 相关文件**（沿用
// mechops_knowledge.go 的先例）。`biz/mechops` 至今 0 个跨 biz import
// （`.go-arch-lint.yml` 允许但项目惯例不允许），本期不破例。架构边界由
// `grep -rn "manager/biz/report" internal/manager/biz/mechops/` 仍为 0 命中守住。
//
// 这个文件同时是两件事：
//
//	① `biz.PeriodReportPort` 的实现（排期 CRUD / 立即生成 / 重发）
//	② `report.Generator` 的**装饰器**（按 scope_json.kind 分流）
//
// 为什么必须有一个装饰器（不是"顺手复用平台生成器"）：
//
//	平台的 `FactsCollector` 只认 fleet_tags / edge_ids / severity_min 三个字段，
//	`ParseScope` 对未知键**静默忽略**。把 `{"kind":"mechops","scope":"dom:G3"}`
//	丢进去，它会读成零值 Scope（= 全域覆盖）并生成一份**平台车队报告** ——
//	不是报错，是一份看起来正常的错报告。所以生成端必须按 `scope_json.kind`
//	分流，而不是"传进去试试"。
//
// 三件"看不见的后果"也在这里兑现：
//
//	· 装饰器**不实现** `Ready(ctx) error` → 平台的 `ensureGeneratorReady` 放行，
//	  于是"没配 LLM 的部署里机电报表也能跑"。非 mechops 报表的 ready 检查在
//	  Generate 里显式做（见 Generate）。
//	· 非 mechops 报表一律委派给原生成器（平台行为不变）。
//	· LLM 不可用时，非 mechops 报表落一条 `failed` 行（原本是"每分钟报错且一行
//	  都不落"）—— 这是**可见化**，也是 D-1 点名的那处行为变化。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	reportbiz "github.com/ongridio/ongrid/internal/manager/biz/report"
	mechopsmodel "github.com/ongridio/ongrid/internal/manager/model/mechops"
	reportmodel "github.com/ongridio/ongrid/internal/manager/model/report"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// mechopsScopeKind 是 `scope_json.kind` 的唯一域标记（C-04）。
//
// 它**不在任何唯一键里**（`uk_mrrun_period` 不需要 kind：表名即域）；它需要
// 出现的地方只有两处：共享表 `report_schedules` / `reports` 的 scope_json，
// 以及生成端的分流判据。
const mechopsScopeKind = "mechops"

// mechopsScopeJSON 是本域写进 `scope_json` 的形状。
//
// 为什么要写 `scope` 而不是把中心塞进 fleet_tags 之类：平台那几个键的语义是
// "车队标签"，用它表达"哪个中心"会让平台报表与机电报表在同一个字段上互相
// 误读 —— 而这正是分流器要避免的那件事。
type mechopsScope struct {
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
}

// mechopsScopeJSONFor 编出 `{"kind":"mechops","scope":"dom:G3"}`。
func mechopsScopeJSONFor(scopeKey string) string {
	if strings.TrimSpace(scopeKey) == "" {
		scopeKey = "all"
	}
	b, err := json.Marshal(mechopsScope{Kind: mechopsScopeKind, Scope: scopeKey})
	if err != nil {
		return `{"kind":"mechops","scope":"all"}`
	}
	return string(b)
}

// parseMechopsScope 解 `scope_json`。不是本域的行返回 ("", false)。
//
// **未知字段静默忽略**是平台的既有行为，这里反过来：`kind` 不匹配就干脆不认
// 这一行（而不是"当它是本域但 scope 取零值"）。
func parseMechopsScope(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	var s mechopsScope
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return "", false
	}
	if s.Kind != mechopsScopeKind {
		return "", false
	}
	if strings.TrimSpace(s.Scope) == "" {
		s.Scope = "all"
	}
	return s.Scope, true
}

// scopeDomainsForPerf 把 scope_key 翻成下推用的 dom 列表（nil = 不限）。
func scopeDomainsForPerf(scopeKey string) []string {
	if scopeKey == "" || scopeKey == "all" {
		return nil
	}
	return []string{scopeKey}
}

// reportTypeOfPlatformKind 把平台的 reports.kind 映回本域的四类名。
//
// 唯一有差别的是 custom → ad_hoc（平台用 custom 表示"窗口由调用方给"）。
// 它决定 `period_key` 的构造规则，所以这个映射必须与
// `platformKindOfReportType` 严格互逆。
func reportTypeOfPlatformKind(kind string) string {
	switch kind {
	case reportmodel.KindCustom:
		return "ad_hoc"
	case reportmodel.KindDaily, reportmodel.KindWeekly, reportmodel.KindMonthly:
		return kind
	}
	return ""
}

// platformKindOfReportType 是上面那个的逆向。
func platformKindOfReportType(reportType string) string {
	if reportType == "ad_hoc" {
		return reportmodel.KindCustom
	}
	return reportType
}

// ---------------------------------------------------------------------------
// 适配器
// ---------------------------------------------------------------------------

// mechopsReportAdapter 实现 `biz.PeriodReportPort` 与 `report.Generator`。
type mechopsReportAdapter struct {
	repo      reportbiz.Repo
	readRepo  reportbiz.ReadRepo
	delegate  reportbiz.Generator
	deliverer reportbiz.Deliverer
	svc       *biz.Service
	publicURL string
	log       *slog.Logger
}

// 编译期断言：两个接口都要实现（cmd 层没有别的断言点，漏一个方法只会在打二进制
// 时才暴露 —— 而本机没有 cgo，打不出 manager）。
var (
	_ biz.PeriodReportPort = (*mechopsReportAdapter)(nil)
	_ reportbiz.Generator  = (*mechopsReportAdapter)(nil)
)

// mechopsReportDeps 是构造入参（参数对象：7 个字段的位置参数太容易传错）。
type mechopsReportDeps struct {
	Repo      reportbiz.Repo
	ReadRepo  reportbiz.ReadRepo
	Delegate  reportbiz.Generator
	Deliverer reportbiz.Deliverer
	Svc       *biz.Service
	PublicURL string
	Log       *slog.Logger
}

// newMechopsReportAdapter 构造适配器。svc 为 nil（ONGRID_MECHOPS_ENABLED=false）
// 时**仍返回对象**：所有方法会报 not-wired，而平台报表一次性通道不受影响。
func newMechopsReportAdapter(d mechopsReportDeps) *mechopsReportAdapter {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &mechopsReportAdapter{
		repo:      d.Repo,
		readRepo:  d.ReadRepo,
		delegate:  d.Delegate,
		deliverer: d.Deliverer,
		svc:       d.Svc,
		publicURL: d.PublicURL,
		log:       log.With(slog.String("comp", "mechops-report")),
	}
}

// requireSvc 是装配断言：domainSvc 为 nil 时给 501 not-wired，而不是 panic。
//
// ⚠️ 为什么它必须存在：`ONGRID_MECHOPS_ENABLED=false` 是默认配置，而
// ONGRID_MECHOPS_ENABLED=false 时 mechopsModule.domainSvc 是 nil
// （10.7.30.47 那次 rollout 踩过无条件解引用）。
func (a *mechopsReportAdapter) requireSvc() error {
	if a.svc == nil {
		return fmt.Errorf("%w: mechops domain service is not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ---------------------------------------------------------------------------
// biz.PeriodReportPort
// ---------------------------------------------------------------------------

// CreateSchedule 建一条本域排期（平台 `report_schedules` 的一行）。
func (a *mechopsReportAdapter) CreateSchedule(ctx context.Context, in biz.ReportScheduleCreate) (biz.ReportScheduleView, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportScheduleView{}, err
	}
	now := time.Now().UTC()
	spec := strings.TrimSpace(in.CronSpec)
	if spec == "" {
		s, err := reportbiz.CronSpecForKind(in.Kind)
		if err != nil {
			return biz.ReportScheduleView{}, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
		}
		spec = s
	}
	tz := in.Timezone
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return biz.ReportScheduleView{}, fmt.Errorf("%w: 时区不可用 %q", errs.ErrInvalid, tz)
	}
	next, err := reportbiz.CronNext(spec, loc, now)
	if err != nil {
		return biz.ReportScheduleView{}, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
	}
	channels, err := json.Marshal(in.ChannelIDs)
	if err != nil {
		return biz.ReportScheduleView{}, fmt.Errorf("%w: channel_ids 不可序列化", errs.ErrInvalid)
	}
	row := &reportmodel.ReportSchedule{
		CreatedBy:      in.CreatedBy,
		Name:           in.Name,
		Kind:           in.Kind,
		CronSpec:       spec,
		Timezone:       tz,
		ScopeJSON:      mechopsScopeJSONFor(in.ScopeKey),
		ChannelIDsJSON: string(channels),
		InAppVisible:   true,
		// AgentPersona 只是标记（本域不跑 reporter worker）：写一个可辨识的值，
		// 让平台 UI 的排期列表里一眼能看出这是机电的排期。
		AgentPersona: "mechops_report",
		Enabled:      true,
		NextFireAt:   &next,
	}
	if err := a.repo.CreateSchedule(ctx, row); err != nil {
		return biz.ReportScheduleView{}, err
	}
	return scheduleView(row), nil
}

// UpdateSchedule 改启停 / 渠道 / 时区 / 名字。
//
// **只认本域的行**：`scope_json.kind != mechops` → not-found（404）。不许改到
// 平台排期上 —— 那是跨域写，而且平台排期的 scope 语义完全不同（车队标签）。
func (a *mechopsReportAdapter) UpdateSchedule(ctx context.Context, in biz.ReportSchedulePatch) (biz.ReportScheduleView, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportScheduleView{}, err
	}
	row, err := a.mechopsSchedule(ctx, in.ID)
	if err != nil {
		return biz.ReportScheduleView{}, err
	}
	now := time.Now().UTC()
	if in.Name != nil {
		row.Name = strings.TrimSpace(*in.Name)
	}
	if in.Timezone != nil {
		tz := strings.TrimSpace(*in.Timezone)
		if tz == "" {
			tz = "UTC"
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return biz.ReportScheduleView{}, fmt.Errorf("%w: 时区不可用 %q", errs.ErrInvalid, tz)
		}
		row.Timezone = tz
		next, err := reportbiz.CronNext(row.CronSpec, loc, now)
		if err != nil {
			return biz.ReportScheduleView{}, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
		}
		row.NextFireAt = &next
	}
	if in.ChannelIDs != nil {
		b, err := json.Marshal(in.ChannelIDs)
		if err != nil {
			return biz.ReportScheduleView{}, fmt.Errorf("%w: channel_ids 不可序列化", errs.ErrInvalid)
		}
		row.ChannelIDsJSON = string(b)
	}
	if in.Enabled != nil {
		row.Enabled = *in.Enabled
		if !*in.Enabled {
			// 停用即清掉下一个触发时刻：否则排期器下一拍仍会扫到它（它按
			// `enabled AND next_fire_at <= now` 选）。
			row.NextFireAt = nil
		} else {
			loc, err := time.LoadLocation(row.Timezone)
			if err != nil {
				return biz.ReportScheduleView{}, fmt.Errorf("%w: 时区不可用 %q", errs.ErrInvalid, row.Timezone)
			}
			next, err := reportbiz.CronNext(row.CronSpec, loc, now)
			if err != nil {
				return biz.ReportScheduleView{}, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
			}
			row.NextFireAt = &next
		}
	}
	if err := a.repo.UpdateSchedule(ctx, row); err != nil {
		return biz.ReportScheduleView{}, err
	}
	return scheduleView(row), nil
}

// GetSchedule 取一条本域排期（不是本域的 → not-found）。
func (a *mechopsReportAdapter) GetSchedule(ctx context.Context, id uint64) (biz.ReportScheduleView, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportScheduleView{}, err
	}
	row, err := a.mechopsSchedule(ctx, id)
	if err != nil {
		return biz.ReportScheduleView{}, err
	}
	return scheduleView(row), nil
}

// ListSchedules 列本域的全部排期。
//
// **范围过滤不在这一层**：哪些中心可见是 biz 的行级逻辑（`sc.Domains`），放在
// 适配器里会让同一份规则出现两个实现。
//
// 过滤 `scope_json.kind` 只能在 Go 侧做（跨方言铁律：SQL 里不解析 JSON）。
func (a *mechopsReportAdapter) ListSchedules(ctx context.Context) ([]biz.ReportScheduleView, error) {
	if err := a.requireSvc(); err != nil {
		return nil, err
	}
	rows, err := a.readRepo.ListSchedules(ctx, 0, true)
	if err != nil {
		return nil, err
	}
	out := make([]biz.ReportScheduleView, 0, len(rows))
	for _, row := range rows {
		if _, ok := parseMechopsScope(row.ScopeJSON); !ok {
			continue
		}
		out = append(out, scheduleView(row))
	}
	return out, nil
}

// SchedulePeriod 算一个排期"当期"的窗口。
//
// 窗口必须由**平台那个 `PeriodFor`** 算（daily/weekly/monthly 的边界定义只有
// 一处），本域再写一遍就是第二份口径。
func (a *mechopsReportAdapter) SchedulePeriod(ctx context.Context, scheduleID uint64, fireAt time.Time) (biz.ReportPeriod, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportPeriod{}, err
	}
	row, err := a.mechopsSchedule(ctx, scheduleID)
	if err != nil {
		return biz.ReportPeriod{}, err
	}
	loc, err := time.LoadLocation(row.Timezone)
	if err != nil {
		return biz.ReportPeriod{}, fmt.Errorf("%w: 时区不可用 %q", errs.ErrInvalid, row.Timezone)
	}
	var prev time.Time
	if row.LastFireAt != nil {
		prev = *row.LastFireAt
	}
	p, err := reportbiz.PeriodFor(row.Kind, fireAt, loc, prev)
	if err != nil {
		return biz.ReportPeriod{}, fmt.Errorf("%w: %v", errs.ErrInvalid, err)
	}
	return biz.ReportPeriod{Start: p.Start, End: p.End}, nil
}

// TriggerNow 让平台为 (窗口, scope) 建一份 `reports` 行并**异步**生成。
//
// `GenerateNow` 的 schedule_id 是 nil（手动/ad_hoc 路径），平台那侧的同周期
// 唯一索引管不到它 —— 这就是 `mechops_report_runs` 必须存在的唯一硬理由。
func (a *mechopsReportAdapter) TriggerNow(ctx context.Context, in biz.ReportTrigger) (biz.ReportTriggerResult, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportTriggerResult{}, err
	}
	tz := in.Timezone
	if tz == "" {
		tz = "UTC"
	}
	rpt, err := a.generateNow(ctx, in.CreatedBy, platformKindOfReportType(in.Kind), tz,
		mechopsScopeJSONFor(in.ScopeKey), in.Locale, in.TaskRef,
		reportbiz.Period{Start: in.PeriodFrom, End: in.PeriodTo})
	if err != nil {
		return biz.ReportTriggerResult{}, err
	}
	return biz.ReportTriggerResult{
		ReportID:    rpt.ID,
		Title:       rpt.Title,
		PeriodStart: rpt.PeriodStart,
		PeriodEnd:   rpt.PeriodEnd,
	}, nil
}

// GetReport 读平台产物（标题 / 状态 / 内容）。
func (a *mechopsReportAdapter) GetReport(ctx context.Context, reportID string) (biz.ReportArtifact, error) {
	if err := a.requireSvc(); err != nil {
		return biz.ReportArtifact{}, err
	}
	rpt, err := a.repo.GetReport(ctx, reportID)
	if err != nil {
		return biz.ReportArtifact{}, err
	}
	if rpt == nil {
		return biz.ReportArtifact{}, fmt.Errorf("%w: report %s", errs.ErrNotFound, reportID)
	}
	return biz.ReportArtifact{
		ID:           rpt.ID,
		Title:        rpt.Title,
		Kind:         rpt.Kind,
		Status:       rpt.Status,
		ErrorMsg:     rpt.ErrorMsg,
		ContentMD:    rpt.ContentMD,
		ContentJSON:  rpt.ContentJSON,
		SummaryText:  rpt.SummaryText,
		PeriodStart:  rpt.PeriodStart,
		PeriodEnd:    rpt.PeriodEnd,
		GeneratedAt:  rpt.GeneratedAt,
		DeliveryJSON: rpt.DeliveryJSON,
	}, nil
}

// Redeliver 用**同一批渠道**重发一份已生成的内容（不重新生成）。
func (a *mechopsReportAdapter) Redeliver(ctx context.Context, reportID string, channelIDs []uint64) ([]biz.DeliveryOutcome, error) {
	if err := a.requireSvc(); err != nil {
		return nil, err
	}
	if a.deliverer == nil {
		// 没装投递器 = 没装通知渠道（in-app only）。这不是错误，是"没配"。
		return nil, nil
	}
	rpt, err := a.repo.GetReport(ctx, reportID)
	if err != nil {
		return nil, err
	}
	if rpt == nil {
		return nil, fmt.Errorf("%w: report %s", errs.ErrNotFound, reportID)
	}
	records := a.deliverer.Deliver(ctx, a.summaryFor(rpt), channelIDs)
	return deliveryOutcomes(records), nil
}

// summaryFor 组装投递摘要（与平台 report 域的 DeliverySummary 同形）。
//
// Hero 段从 content_json 里取不到（机电报表的 facts 不是平台的 Content 形状），
// 所以只给 Title / Headline / DeepLink —— 渠道渲染的是"标题 + 摘要 + 链接"，
// 少几个 Hero 数字不影响可读性，而硬凑一份平台 Content 会引入第二份口径。
func (a *mechopsReportAdapter) summaryFor(rpt *reportmodel.Report) reportbiz.DeliverySummary {
	link := ""
	if a.publicURL != "" {
		link = strings.TrimRight(a.publicURL, "/") + "/reports/" + rpt.ID
	}
	return reportbiz.DeliverySummary{
		Title:    rpt.Title,
		Headline: rpt.SummaryText,
		DeepLink: link,
		ReportID: rpt.ID,
	}
}

// generateNow 是"建一份手动报表并异步生成"的薄封装。
//
// 它**不调** `Usecase.GenerateNow`：Usecase 持有的 generator 就是这个适配器本身
// （见 bootstrap_automation.go 的装配），调它等于绕回自己。这里用平台 repo 的
// 同一个接口做同样两件事（CreateReport + 触发本适配器的 Generate），字段顺序
// 与 `usecase.go:GenerateNow` 逐字一致。
//
// ⚠️ 两条必须逐字一致的字段：
//
//	ScheduleID: nil   —— 手动路径**必须**是 nil，否则会撞平台那个
//	                     `uniq_report_sched_period(schedule_id, period_start)`，
//	                     把"手工跑一次"变成"和排期撞车"
//	PeriodStart/End   —— 窗口由调用方（biz 用 PeriodFor 算过）给定
func (a *mechopsReportAdapter) generateNow(ctx context.Context, createdBy uint64, kind, tz, scopeJSON, locale, taskRef string, p reportbiz.Period) (*reportmodel.Report, error) {
	rpt := &reportmodel.Report{
		ID:          newUUID(),
		ScheduleID:  nil,
		TaskID:      taskRef,
		RunID:       newUUID(),
		CreatedBy:   createdBy,
		Title:       reportbiz.TitleFor(kind, p, locale),
		Kind:        kind,
		PeriodStart: p.Start,
		PeriodEnd:   p.End,
		Timezone:    tz,
		Locale:      locale,
		Status:      reportmodel.StatusPending,
		ScopeJSON:   scopeJSON,
		ContentJSON: "",
		ContentMD:   "",
	}
	if err := a.repo.CreateReport(ctx, rpt); err != nil {
		return nil, err
	}
	// 异步生成（与平台 GenerateNow 同形）：不阻塞调用方。
	go a.Generate(context.WithoutCancel(ctx), rpt.ID)
	return rpt, nil
}

// mechopsSchedule 取一条排期并断言它属于本域（否则 not-found）。
func (a *mechopsReportAdapter) mechopsSchedule(ctx context.Context, id uint64) (*reportmodel.ReportSchedule, error) {
	row, err := a.repo.GetSchedule(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("%w: report schedule %d", errs.ErrNotFound, id)
	}
	if _, ok := parseMechopsScope(row.ScopeJSON); !ok {
		// 不是本域的排期 → 404（不是 403）：调用者不该知道这条平台排期存在，
		// 更不该能改它。
		return nil, fmt.Errorf("%w: report schedule %d", errs.ErrNotFound, id)
	}
	return row, nil
}

// scheduleView 把平台排期行摊成本域的视图。
func scheduleView(row *reportmodel.ReportSchedule) biz.ReportScheduleView {
	scopeKey, ok := parseMechopsScope(row.ScopeJSON)
	if !ok {
		scopeKey = "all"
	}
	channels := []uint64{}
	if strings.TrimSpace(row.ChannelIDsJSON) != "" {
		_ = json.Unmarshal([]byte(row.ChannelIDsJSON), &channels)
	}
	last := ""
	if row.LastReportID != nil {
		last = *row.LastReportID
	}
	return biz.ReportScheduleView{
		ID:         row.ID,
		Name:       row.Name,
		Kind:       row.Kind,
		CronSpec:   row.CronSpec,
		Timezone:   row.Timezone,
		ScopeKey:   scopeKey,
		ChannelIDs: channels,
		Enabled:    row.Enabled,
		NextFireAt: row.NextFireAt,
		LastFireAt: row.LastFireAt,
		LastReport: last,
		CreatedBy:  row.CreatedBy,
		CreatedAt:  row.CreatedAt,
	}
}

// deliveryOutcomes 把平台的 DeliveryRecord 转成本域的 DeliveryOutcome。
func deliveryOutcomes(records []reportbiz.DeliveryRecord) []biz.DeliveryOutcome {
	out := make([]biz.DeliveryOutcome, 0, len(records))
	for _, r := range records {
		out = append(out, biz.DeliveryOutcome{
			ChannelID:   r.ChannelID,
			ChannelType: r.ChannelType,
			Status:      r.Status,
			SentAt:      r.SentAt,
			Error:       r.Error,
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// report.Generator（装饰器：按 scope_json.kind 分流）
// ---------------------------------------------------------------------------

// reportReadyChecker 是平台那个**未导出**的 `readyChecker` 的形状。
//
// 结构类型接口，所以在 cmd 层也能断言（不必改平台代码去导出它）。
type reportReadyChecker interface {
	Ready(ctx context.Context) error
}

// Generate 是整个装饰器的入口。
//
// ⚠️ **本类型故意不实现 `Ready(ctx) error`** —— 平台的 `ensureGeneratorReady`
// 会对实现了它的 generator 调 Ready，而 `aiopsRuntime == nil` 时那个检查必然
// 失败，于是机电报表在"没配 LLM 的部署"里永远跑不起来（机电报表是纯 SQL +
// 模板 Markdown，不需要 LLM）。非 mechops 报表的 ready 检查在这里显式做。
func (a *mechopsReportAdapter) Generate(ctx context.Context, reportID string) {
	defer func() {
		if rec := recover(); rec != nil {
			a.log.Error("panic generating report",
				slog.String("report_id", reportID), slog.Any("panic", rec))
		}
	}()
	rpt, err := a.repo.GetReport(ctx, reportID)
	if err != nil || rpt == nil {
		a.log.Warn("report row not readable; skipping generation",
			slog.String("report_id", reportID), slog.Any("err", err))
		return
	}
	scopeKey, isMechops := parseMechopsScope(rpt.ScopeJSON)
	if !isMechops {
		// 平台报表：一行行为都不改，只多一个 ready 前置检查（见下）。
		if a.delegate == nil {
			a.failReport(ctx, rpt, "report generator is not configured")
			return
		}
		if rc, ok := a.delegate.(reportReadyChecker); ok {
			if rerr := rc.Ready(ctx); rerr != nil {
				// 原本这里是"每分钟报错且一行都不落"；现在落一条 failed 行。
				// 这是 D-1 点名的**可见化**：一行可见的失败比一份永远 pending 的
				// 行诚实（前者能回答"为什么没有报告"，后者不能）。
				a.failReport(ctx, rpt, "generator not ready: "+rerr.Error())
				return
			}
		}
		a.delegate.Generate(ctx, reportID)
		return
	}
	a.generateMechops(ctx, rpt, scopeKey)
}

// generateMechops 是机电报表的真实生成路径。
//
// 顺序（每一条都对应一个"顺序反了就不成立"的理由）：
//
//	① ClaimReportRun —— 幂等锚点。同一 (type, period_key, scope) 只有一个 run；
//	   撞键且 report_id 不是自己 → **不生成**，标 failed(duplicate_period) 可见
//	② BuildPeriodReport —— 同一个 AssemblePerformance（与绩效页同源）
//	③ 写回平台 reports（content_md/json + status=ready）
//	④ FinishReportRun —— 状态 / 口径标记（perf_locked / avail_clipped）
//	⑤ Deliver —— **失败不阻断**：只写 delivery_state，不回退 status
func (a *mechopsReportAdapter) generateMechops(ctx context.Context, rpt *reportmodel.Report, scopeKey string) {
	if err := a.requireSvc(); err != nil {
		a.failReport(ctx, rpt, err.Error())
		return
	}
	reportType := reportTypeOfPlatformKind(rpt.Kind)
	if reportType == "" {
		a.failReport(ctx, rpt, fmt.Sprintf("unknown report kind %q", rpt.Kind))
		return
	}
	periodKey := mechopsmodel.PeriodKeyFor(reportType, rpt.PeriodStart, rpt.PeriodEnd)
	if periodKey == "" {
		a.failReport(ctx, rpt, fmt.Sprintf("cannot derive period_key for %s", reportType))
		return
	}

	run, created, err := a.svc.ClaimReportRun(ctx, biz.ReportRunClaim{
		ReportType: reportType,
		PeriodKey:  periodKey,
		PeriodFrom: rpt.PeriodStart,
		PeriodTo:   rpt.PeriodEnd,
		ScopeKey:   scopeKey,
		ScheduleID: rpt.ScheduleID,
		ReportID:   rpt.ID,
		CreatedBy:  rpt.CreatedBy,
	})
	if err != nil {
		a.failReport(ctx, rpt, "claim report run: "+err.Error())
		return
	}
	if !created {
		// 同周期已经有一份跑批（且不是本产物）→ **不产生第二行**。
		// 落一条可见的失败行而不是静默：R-4 登记的残留竞态窗口就长这样。
		a.failReport(ctx, rpt, fmt.Sprintf("duplicate_period: run #%d", run.ID))
		return
	}

	content, err := a.svc.BuildPeriodReport(ctx, biz.BuildReportRequest{
		ReportType: reportType,
		Window: biz.PeriodWindow{
			PeriodKey: periodKey,
			From:      rpt.PeriodStart,
			To:        rpt.PeriodEnd,
		},
		ScopeKey: scopeKey,
		Domains:  scopeDomainsForPerf(scopeKey),
	})
	if err != nil {
		a.failReport(ctx, rpt, "build report: "+err.Error())
		a.finishRun(ctx, run.ID, reportmodel.StatusFailed, rpt.ID, err.Error(), nil, false, false)
		return
	}

	// ③ 内容先落库并置 ready（生成与投递分离：投递失败不回退这一行）。
	now := time.Now().UTC()
	rpt.ContentMD = content.Markdown
	rpt.ContentJSON = content.JSON
	rpt.SummaryText = summarizeReport(content.Facts)
	rpt.Status = reportmodel.StatusReady
	rpt.ErrorMsg = ""
	rpt.GeneratedAt = &now
	if err := a.repo.UpdateReport(ctx, rpt); err != nil {
		a.finishRun(ctx, run.ID, reportmodel.StatusFailed, rpt.ID, err.Error(), &now, content.PerfLocked, content.AvailClipped)
		return
	}
	a.finishRun(ctx, run.ID, reportmodel.StatusReady, rpt.ID, "", &now, content.PerfLocked, content.AvailClipped)

	// ⑤ 投递：只写 delivery_state。
	a.deliver(ctx, rpt, run.ID)
}

// deliver 按排期的渠道清单投递（ad_hoc 没有排期 → 没有渠道 → skipped）。
func (a *mechopsReportAdapter) deliver(ctx context.Context, rpt *reportmodel.Report, runID uint64) {
	channels := a.channelsOf(ctx, rpt)
	if a.deliverer == nil || len(channels) == 0 {
		// 没配渠道 = skipped（**不是失败**）：记成 failed 会让重发去重试一个
		// 不可能成功的投递。
		if err := a.svc.MarkRunDelivered(ctx, runID, nil); err != nil {
			a.log.Warn("mark report delivered failed", slog.Uint64("run", runID), slog.Any("err", err))
		}
		return
	}
	records := a.deliverer.Deliver(ctx, a.summaryFor(rpt), channels)
	outcomes := deliveryOutcomes(records)
	// 平台 reports.delivery_json 也镜像一份（前端「报告详情」直接渲染）。
	if b, err := json.Marshal(records); err == nil {
		rpt.DeliveryJSON = string(b)
		if uerr := a.repo.UpdateReport(ctx, rpt); uerr != nil {
			a.log.Warn("mirror delivery_json failed", slog.String("report", rpt.ID), slog.Any("err", uerr))
		}
	}
	if err := a.svc.MarkRunDelivered(ctx, runID, outcomes); err != nil {
		a.log.Warn("mark report delivered failed", slog.Uint64("run", runID), slog.Any("err", err))
	}
}

// channelsOf 取这份报表该发的渠道（来自它的排期；ad_hoc 无排期 → 空）。
func (a *mechopsReportAdapter) channelsOf(ctx context.Context, rpt *reportmodel.Report) []uint64 {
	if rpt.ScheduleID == nil {
		return nil
	}
	sched, err := a.repo.GetSchedule(ctx, *rpt.ScheduleID)
	if err != nil || sched == nil {
		return nil
	}
	var out []uint64
	if strings.TrimSpace(sched.ChannelIDsJSON) != "" {
		_ = json.Unmarshal([]byte(sched.ChannelIDsJSON), &out)
	}
	return out
}

// finishRun 回填跑批状态。
func (a *mechopsReportAdapter) finishRun(ctx context.Context, runID uint64, status, reportID, errMsg string, at *time.Time, perfLocked, availClipped bool) {
	patch := biz.ReportRunPatch{
		ReportID:     &reportID,
		Status:       &status,
		ErrorMsg:     &errMsg,
		GeneratedAt:  at,
		PerfLocked:   &perfLocked,
		AvailClipped: &availClipped,
	}
	if err := a.svc.FinishReportRun(ctx, runID, patch); err != nil {
		a.log.Warn("finish report run failed",
			slog.Uint64("run", runID), slog.String("status", status), slog.Any("err", err))
	}
}

// failReport 把平台那一行标成 failed（可见化：一行失败比一份永远 pending 诚实）。
func (a *mechopsReportAdapter) failReport(ctx context.Context, rpt *reportmodel.Report, msg string) {
	if rpt == nil {
		return
	}
	rpt.Status = reportmodel.StatusFailed
	rpt.ErrorMsg = truncateRunes(msg, 2000)
	rpt.GeneratedAt = nil
	if err := a.repo.UpdateReport(ctx, rpt); err != nil {
		a.log.Warn("mark report failed", slog.String("report", rpt.ID), slog.Any("err", err))
	}
	a.log.Warn("mechops report failed",
		slog.String("report_id", rpt.ID), slog.String("scope", rpt.ScopeJSON), slog.String("error", msg))
}

// summarizeReport 从 facts 里摘一句摘要（IM 预览 / 列表副标题用）。
//
// 只摘已经算好的整数，**不做任何新的计算**：摘要是同一份数的投影，不是第二个
// 口径（同 content.go 的 MustJSON + RenderMarkdown 双出模式）。
func summarizeReport(facts biz.PeriodReportFacts) string {
	if facts.Title == "" {
		return ""
	}
	return fmt.Sprintf("%s｜接报 %d 单（有效 %d）｜可用率 %s",
		facts.PeriodKey, facts.Cohort.Received, facts.Cohort.Effective,
		bpTextOrDash(facts.Metrics.Availability.RateBp))
}

// bpTextOrDash 把万分比渲染成百分比（**全整数**，nil → "—"）。
func bpTextOrDash(v *int) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%d.%02d%%", *v/100, *v%100)
}

// truncateRunes 按字符截断（同 biz 侧的同名意图：按字节截会把汉字切成半个）。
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

// countMechopsSchedules 数"本域有多少条启用中的排期"。
//
// **D-1 的保守替代就用它**：`reportSchedulerReady` 不再无条件置 true，而是
// "存在 kind=mechops 的启用排期"时才放行排期器。理由：无条件改会让平台自己
// 的报表在无 LLM 时从"报错不落行"变成"落一条 failed 行" —— 那是平台域的行为
// 变化，而本任务只该改机电域。
//
// 失败一律返回 0（= 不放行）：启动期的一次查询失败不该让排期器在"不确定该不该
// 跑"的状态下跑起来。
func countMechopsSchedules(ctx context.Context, repo reportbiz.ReadRepo, log *slog.Logger) int {
	if repo == nil {
		return 0
	}
	rows, err := repo.ListSchedules(ctx, 0, true)
	if err != nil {
		if log != nil {
			log.Warn("mechops: list report schedules failed", slog.Any("err", err))
		}
		return 0
	}
	n := 0
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		if _, ok := parseMechopsScope(row.ScopeJSON); ok {
			n++
		}
	}
	return n
}

// newUUID 是平台报表 id 的生成器（char(36)，与 report.Usecase 用的同一实现）。
func newUUID() string { return uuid.NewString() }

// errorsIsNotFound 是给上层判断用的小工具（保持 errors 导入有用途、也方便
// 将来把"平台报表不存在"翻成 404）。
func errorsIsNotFound(err error) bool { return errors.Is(err, errs.ErrNotFound) }
