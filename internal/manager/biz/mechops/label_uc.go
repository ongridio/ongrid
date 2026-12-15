package mechops

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// T-21 告警标注闭环（FR-305 / PRD 5.4「关单三问」）
//
// 三件事在这里定死：
//
//  1. **关单门禁在 TransitionOrder 的 resolved→closed 边上**，不在 incident
//     侧。incident 的关闭会被 evaluator / sample_uc 自动调用（ResolveByDedupeKey），
//     没有用户在场，加门禁会让"采集恢复后告警永远关不掉"。
//  2. **标注率分母 = 窗口内已关闭的 incident**，不按"有没有工单"过滤。按工单
//     过滤等于把门禁的覆盖范围当成覆盖率的分母：一条被 /alerts/{id}/resolve
//     直接恢复的告警根本没有工单，会被整条漏掉，报表显示 100% 而实际大量
//     告警从未被标注。
//  3. **unknown 不进误报率分母**。这是三态设计最硬的量化理由：两态时 unknown
//     被迫塞进某一侧，"无法判断"要么被算成误报（冤枉规则）、要么被算成真故障
//     （放过坏规则），PRD 5.3 的 20%/15%/10% 阈值就无法解释。
// ---------------------------------------------------------------------------

// 口径常量。全部写死，不做配置项：标注率 95% 与误报率 20% 是 PRD 的验收阈值，
// 做成配置就等于允许"按需要调达标线"。
const (
	// LabelRateTarget 是 PRD T-21 验收的标注率目标：95%。
	LabelRateTarget = 0.95
	// MinFPRSample 是误报率"有数据"的最小样本数。
	//
	// 为什么必须有：T-19 用误报率决定规则能否进 canary（governance_uc.go 的
	// 20% 上限）。没有这个下限，一条只有 1 条标注且被标成"真故障"的规则会算出
	// 0% 误报率 → 在零证据的情况下被放行；反过来 2 条都标"误报"会算出 100%
	// → 永远进不了灰度。10 是"至少覆盖一个班次的两条规则命中"的经验值，不是
	// 统计推出来的，但它把两种极端都挡住了。
	MinFPRSample = 10
	// LabelExportMaxRows 是单次导出的行数上限。超出 → 400，不截断：
	// 影子报表是统计（截断后有偏但方向已知，带 truncated 仍可用），评测集是
	// 数据集（静默少 20% 会让指标不可复现，且没人知道少了哪一段）。
	LabelExportMaxRows = 50000
	// LabelRateDefaultWindow / LabelRateMaxWindow：默认 30 天；上限 366 天，
	// 与 T-53 的 1 年保留期对齐（回看超过保留期会扫到已被清理的行，分子静默
	// 变小，比率看起来"变差"而原因不在流程上）。
	LabelRateDefaultWindow = 30 * 24 * time.Hour
	LabelRateMaxWindow     = 366 * 24 * time.Hour
	// LabelNoteMaxRunes 是 note 的字符上限（MySQL VARCHAR(512) 计字符不计字节，
	// 用 rune 数校验；用 len() 会把 171 个中文字符判成超长）。
	LabelNoteMaxRunes = 512
	// labelFPWindow 是误报率的回看窗口（T-19 的端口签名没有窗口参数，由适配器
	// 定死）。90 天覆盖"两周影子 + 四周灰度"，是 PRD 5.2 的生命周期里最长的
	// 一段可评估期。
	labelFPWindow = 90 * 24 * time.Hour
)

// scope_type 的取值集合（标注率报表的分组键与过滤闭集）。
//
// 'unknown' 不是 alert_incidents.scope_type 里可能存的值（DDL 默认是空串），
// 而是**显示值**：空串 = 存量行、没写 scope_type。报表按显示值分组，过滤也按
// 显示值过滤，两处必须同口径（否则过滤 'unknown' 会一条也查不到）。
const (
	LabelScopeResource = "resource"
	LabelScopeFa       = "fa"
	LabelScopeUnknown  = "unknown"
)

// LabelScopeTypes 是 scope_type 的闭集（handler 的入参校验用）。
var LabelScopeTypes = []string{LabelScopeResource, LabelScopeFa, LabelScopeUnknown}

// IsValidLabelScopeType reports whether v belongs to the closed scope_type set.
func IsValidLabelScopeType(v string) bool { return containsString(LabelScopeTypes, v) }

// ErrLabelRequired 是 T-21 的门禁哨兵。
//
// 它同时包 errs.ErrConflict，所以忘了在 mapError 里单列时仍会退化成
// mechops.conflict（可见但不精确），而不是 500 —— 前者前端至少知道"不能关"，
// 后者会被当成服务故障。
var ErrLabelRequired = errors.New("mechops.label_required")

// labelRequiredError 构造"未标注不能关单"的 409。
//
// 两个 %w：errs.ErrConflict 给出状态码（409），ErrLabelRequired 给出可区分的
// 错误码（mechops.label_required）。mapError 是顺序 switch，**ErrLabelRequired
// 必须排在 errs.ErrConflict 之前**，否则前端永远只看到 mechops.conflict，
// 关单三问的弹窗就没有触发条件。
func labelRequiredError(format string, args ...any) error {
	return fmt.Errorf("%w: %w: %s", errs.ErrConflict, ErrLabelRequired, fmt.Sprintf(format, args...))
}

// ---------------------------------------------------------------------------
// 报表读模型
// ---------------------------------------------------------------------------

// LabelRateWindow 声明报表的窗口与切窗维度。
//
// Basis 固定是 resolved_at：把这个事实放进响应而不是留在文档里，是因为
// "按 labeled_at 切窗"会得到一个能 >100% 的比率，而错的那一版看起来也正常。
type LabelRateWindow struct {
	From          time.Time `json:"from"`
	To            time.Time `json:"to"`
	Basis         string    `json:"basis"`
	MaxWindowDays int       `json:"max_window_days"`
}

// LabelRateOverall 是主口径 + 三个诚实披露项。
//
// LabelRate < GatedRate 是**正常**的：差额来自"告警被直接恢复、从未走工单"
// 的那部分，它们永远进不了门禁。只报一个比率必被误读，所以三个一起给。
type LabelRateOverall struct {
	ResolvedIncidents int      `json:"resolved_incidents"`
	Labeled           int      `json:"labeled"`
	LabelRate         *float64 `json:"label_rate"`
	Target            float64  `json:"target"`
	MeetsTarget       bool     `json:"meets_target"`

	GatedIncidents int      `json:"gated_incidents"`
	GatedLabeled   int      `json:"gated_labeled"`
	GatedRate      *float64 `json:"gated_rate"`

	UngatedIncidents int `json:"ungated_incidents"`
	UngatedLabeled   int `json:"ungated_labeled"`

	// UnprojectedIncidents：没有 mechops_alert_scope 行的已关闭 incident。
	// >0 就是"投影管道有积压"的信号（只在 admin 视角下非零，见设计 R-9）。
	UnprojectedIncidents int `json:"unprojected_incidents"`
	// DataGapResolvedNoTime：status='resolved' 但 resolved_at IS NULL 的行。
	// 它们既不进分子也不进分母（静默消失），= 0 才说明分母可信。
	DataGapResolvedNoTime int `json:"data_gap_resolved_no_time"`
}

// LabelScopeRow 是 by_scope_type 的一行。
//
// 症状（scope_type='fa'）**计入主分母**（Q-1 已裁决；PRD 5.5 的误报率分母
// 原文就是"已处置症状"）但单独成行：症状上线那一周主比率会跳变，分项能让
// "跳了多少、跳的是不是症状那一类"一眼可读，不需要在那天改 SQL。
type LabelScopeRow struct {
	ScopeType string   `json:"scope_type"`
	Resolved  int      `json:"resolved"`
	Labeled   int      `json:"labeled"`
	Rate      *float64 `json:"rate"`
	Gated     int      `json:"gated"`
}

// TriStateCounts 是 is_true 的三态分布。
type TriStateCounts struct {
	True    int `json:"true"`
	False   int `json:"false"`
	Unknown int `json:"unknown"`
}

// RootCauseCounts 是 root_cause_confirmed 的三态分布。
type RootCauseCounts struct {
	Confirmed int `json:"confirmed"`
	Suspected int `json:"suspected"`
	Unknown   int `json:"unknown"`
}

// ReworkCounts 是 rework 的两态分布。
type ReworkCounts struct {
	Yes int `json:"yes"`
	No  int `json:"no"`
}

// AnswerDistribution 是三问的答案分布 + 两个派生比率。
//
// FalsePositiveRate 的分母**不含 unknown**；UnknownRatio 高说明**证据不足**
// （规则表达式取不到值、labels_json 缺字段），是规则侧的待办，不是误报率低的
// 好消息。
type AnswerDistribution struct {
	IsTrue            TriStateCounts  `json:"is_true"`
	RootCause         RootCauseCounts `json:"root_cause_confirmed"`
	Rework            ReworkCounts    `json:"rework"`
	FalsePositiveRate *float64        `json:"false_positive_rate"`
	UnknownRatio      *float64        `json:"unknown_ratio"`
}

// LabelRateReport 是 GET /alerts/labels/rate 的完整响应。
type LabelRateReport struct {
	Window      LabelRateWindow    `json:"window"`
	Overall     LabelRateOverall   `json:"overall"`
	ByScopeType []LabelScopeRow    `json:"by_scope_type"`
	Answers     AnswerDistribution `json:"answers"`
	Notes       []string           `json:"notes"`
}

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// requireLabels fails fast when the annotation repository is not wired.
//
// fail-closed（→ 501 mechops.not_wired），与 s0_gate_failopen_test.go 同一立场：
// 装配缺陷必须报成装配缺陷，不能报成业务拒绝（409 "确实没标注"会让运维去催
// 用户标注，而真正要查的是 bootstrap）。
func (s *Service) requireLabels() error {
	if s.dep.Labels == nil {
		return fmt.Errorf("%w: alert labels are not wired", errs.ErrNotWiredYet)
	}
	return nil
}

// validateLabelAnswer 是封闭集合 + 长度校验的唯一点。
//
// handler 与 biz 都调它：HTTP 之外的入口（将来的 H5、批处理导入）也要守住。
// note 按 **rune** 校验：len() 会把 171 个中文字符判成超长，而 MySQL 的
// VARCHAR(512) 计字符不计字节、SQLite 不限长 —— 用 len() 的话两边都测不出来。
func validateLabelAnswer(in LabelAnswer) error {
	if !mechops.IsValidIsTrue(in.IsTrue) {
		return invalid("is_true must be one of true|false|unknown")
	}
	if !mechops.IsValidRootCause(in.RootCauseConfirmed) {
		return invalid("root_cause_confirmed must be one of confirmed|suspected|unknown")
	}
	if !mechops.IsValidRework(in.Rework) {
		return invalid("rework must be one of yes|no")
	}
	if n := utf8.RuneCountInString(in.Note); n > LabelNoteMaxRunes {
		return invalid("note must be at most %d characters (got %d)", LabelNoteMaxRunes, n)
	}
	return nil
}

// PutAlertLabel 写一条标注（幂等 upsert）。
//
// 域校验走 alertWithDomain：调用方可能拿着任意的 incident_id，这里必须证明
// 他能碰这条告警。标注是**先于**关单的独立动作（用户在弹窗里先提交标注、再点
// 关单），所以它自己也要过一次域校验，不能只依赖关单门禁那一侧。
func (s *Service) PutAlertLabel(ctx context.Context, sc Scope, incidentID uint64, in LabelAnswer) (*AlertLabelRow, error) {
	if incidentID == 0 {
		return nil, invalid("incident_id is required")
	}
	if err := validateLabelAnswer(in); err != nil {
		return nil, err
	}
	if err := s.requireLabels(); err != nil {
		return nil, err
	}
	if _, err := s.alertWithDomain(ctx, sc, incidentID); err != nil {
		return nil, err
	}
	row := &AlertLabelRow{
		IncidentID:         incidentID,
		IsTrue:             in.IsTrue,
		RootCauseConfirmed: in.RootCauseConfirmed,
		Rework:             in.Rework,
		Note:               in.Note,
		LabeledBy:          sc.UserID,
		// 时间基准：进程本地时区（time.Now()），与 first_fired_at / parseWindow
		// 一致。labeled_at 被两处查询 —— idx_al_time 上的导出窗口（参数由
		// parseWindow 解析，本地基准）和 T-53 的保留期清理。写侧用 UTC 会让导出
		// 窗口整体偏移一个时区（T-18 实测过本地扫 3 行、UTC 扫 0 行）。
		LabeledAt: time.Now(),
	}
	if err := s.dep.Labels.UpsertLabel(ctx, row); err != nil {
		return nil, err
	}
	return row, nil
}

// GetAlertLabel 读一条标注。返回 nil（无错误）= 还没标注 —— 前端据此决定
// 关单按钮是否可点、弹窗要不要回显。
func (s *Service) GetAlertLabel(ctx context.Context, sc Scope, incidentID uint64) (*AlertLabelRow, error) {
	if incidentID == 0 {
		return nil, invalid("incident_id is required")
	}
	if err := s.requireLabels(); err != nil {
		return nil, err
	}
	if _, err := s.alertWithDomain(ctx, sc, incidentID); err != nil {
		return nil, err
	}
	return s.dep.Labels.GetLabel(ctx, incidentID)
}

// LabelRateReport 是标注率报表（FR-305 验收 3 的唯一产出）。
func (s *Service) LabelRateReport(ctx context.Context, sc Scope, q LabelRateQuery) (*LabelRateReport, error) {
	if err := s.requireLabels(); err != nil {
		return nil, err
	}
	if !q.To.After(q.From) {
		return nil, invalid("to must be after from")
	}
	if q.To.Sub(q.From) > LabelRateMaxWindow {
		return nil, invalid("window must not exceed %d days", int(LabelRateMaxWindow.Hours()/24))
	}
	if q.ScopeType != "" && !IsValidLabelScopeType(q.ScopeType) {
		return nil, invalid("scope_type must be one of resource|fa|unknown")
	}
	// fail-closed：空域的非管理员得到 [""]，匹配不到任何行。
	q.Domains, _ = domFilter(sc)

	rows, err := s.dep.Labels.ScanLabelRate(ctx, q)
	if err != nil {
		return nil, err
	}

	report := &LabelRateReport{
		Window: LabelRateWindow{
			From: q.From, To: q.To,
			Basis:         "resolved_at",
			MaxWindowDays: int(LabelRateMaxWindow.Hours() / 24),
		},
		ByScopeType: make([]LabelScopeRow, 0, len(rows)),
		Answers:     AnswerDistribution{},
	}
	overall := LabelRateOverall{Target: LabelRateTarget}
	// 逐行累加而不是再发一条 SQL：两次查询会给出可以互相矛盾的快照
	// （期间有新的关闭动作），而报表要的是同一时刻的一张切片。
	for _, r := range rows {
		overall.ResolvedIncidents += r.Resolved
		overall.Labeled += r.Labeled
		overall.GatedIncidents += r.Gated
		overall.GatedLabeled += r.GatedLabeled
		overall.UnprojectedIncidents += r.Unprojected
		overall.DataGapResolvedNoTime += r.DataGap

		report.Answers.IsTrue.True += r.IsTrueTrue
		report.Answers.IsTrue.False += r.IsTrueFalse
		report.Answers.IsTrue.Unknown += r.IsTrueUnknown
		report.Answers.RootCause.Confirmed += r.RootConfirmed
		report.Answers.RootCause.Suspected += r.RootSuspected
		report.Answers.RootCause.Unknown += r.RootUnknown
		report.Answers.Rework.Yes += r.ReworkYes
		report.Answers.Rework.No += r.ReworkNo

		report.ByScopeType = append(report.ByScopeType, LabelScopeRow{
			ScopeType: r.ScopeType, Resolved: r.Resolved, Labeled: r.Labeled,
			Rate: r.Rate(), Gated: r.Gated,
		})
	}

	// 空窗口 / 无样本 → 比率是 null 而不是 0：0 会被读成"一条都没标"，而真相
	// 是"没有样本"（同 T-18 对 fa_scoped_ratio 的处理）。
	overall.LabelRate = labelRatio(overall.Labeled, overall.ResolvedIncidents)
	overall.GatedRate = labelRatio(overall.GatedLabeled, overall.GatedIncidents)
	overall.UngatedIncidents = overall.ResolvedIncidents - overall.GatedIncidents
	overall.UngatedLabeled = overall.Labeled - overall.GatedLabeled
	overall.MeetsTarget = overall.LabelRate != nil && *overall.LabelRate >= LabelRateTarget

	report.Overall = overall
	report.Answers.FalsePositiveRate = labelRatio(
		report.Answers.IsTrue.False,
		report.Answers.IsTrue.True+report.Answers.IsTrue.False,
	)
	report.Answers.UnknownRatio = labelRatio(report.Answers.IsTrue.Unknown, overall.Labeled)
	report.Notes = labelRateNotes()
	return report, nil
}

// labelRateNotes 是报表里常驻的三句口径声明。
//
// 放在响应里而不是只写在文档里：读到数字的人未必读过设计文档，而这三个
// 误读每一个都会导致"看起来达标，实际有活没干"。
func labelRateNotes() []string {
	return []string{
		"标注率 = 已标注 ÷ 窗口内已关闭的 incident（按 resolved_at 切窗）。" +
			"门禁只覆盖有 alert 工单的关闭动作，所以 label_rate 低于 gated_rate 是正常的：" +
			"差额来自「告警被直接恢复、从未走工单」的那部分。",
		"false_positive_rate 的分母不含 unknown（无法判断既不是误报也不是真故障）。" +
			"unknown_ratio 高说明证据不足，不是误报少。",
		"症状行（scope_type=fa）计入主分母并单列在 by_scope_type：" +
			"症状上线当周 label_rate 会跳变，看分项而不是看总比。",
	}
}

// ExportLabels 取评测集行。
//
// 业务规则只有一条：行数超上限直接报错，**不允许**部分导出。窗口按 labeled_at
// 切（"最近标了什么"），与 LabelRateReport 的 resolved_at 故意不同 —— 两处都
// 写了理由，否则后来者会"统一"掉其中一个。
func (s *Service) ExportLabels(ctx context.Context, sc Scope, q LabelExportQuery) ([]*LabelExportRow, error) {
	if err := s.requireLabels(); err != nil {
		return nil, err
	}
	if !q.To.After(q.From) {
		return nil, invalid("to must be after from")
	}
	if q.To.Sub(q.From) > LabelRateMaxWindow {
		return nil, invalid("window must not exceed %d days", int(LabelRateMaxWindow.Hours()/24))
	}
	if q.ScopeType != "" && !IsValidLabelScopeType(q.ScopeType) {
		return nil, invalid("scope_type must be one of resource|fa|unknown")
	}
	if q.Limit <= 0 || q.Limit > LabelExportMaxRows {
		q.Limit = LabelExportMaxRows
	}
	q.Domains, _ = domFilter(sc)

	rows, total, err := s.dep.Labels.ListLabelsForExport(ctx, q)
	if err != nil {
		return nil, err
	}
	if total > int64(len(rows)) {
		return nil, invalid("export would exceed %d rows; narrow the window (数据集宁可不给，不可给一半)",
			q.Limit)
	}
	out := make([]*LabelExportRow, 0, len(rows))
	for i := range rows {
		row := rows[i]
		out = append(out, &row)
	}
	return out, nil
}

// labelMissing 是"这张单关单前还差标注吗"的唯一点查。
//
// T-29 把它从 requireAlertLabel 里抽出来：关单现在有两道记录类门禁（处置措施
// → 三问标注；P1/P2 复盘已按说明书 FR-405 降级为关闭后 24h 内，见
// order_guards.go checkCloseGates），它们要**一次收集全部未满足项**（409 的
// details.blockers 要给全集），所以判定必须能返回一个布尔值而不是直接抛错。
// requireAlertLabel 保留为薄包装（单门禁调用方仍然读得懂），行为一个字不变。
//
// 三条分支的义务：
//   - 没有关联 incident → 不差（现场报修 / 台账整改天生没有告警可标）；
//   - 端口没装配 → ErrNotWiredYet（501，fail-closed）；
//   - 查不到（nil, nil）→ missing=true；查不了（err）→ 原样上抛（500）。
//     "查不到 ≠ 查不了"，两者在门禁上的处置相反。
func (s *Service) labelMissing(ctx context.Context, o *mechops.WorkOrder) (bool, error) {
	if o == nil {
		return false, nil
	}
	if o.IncidentID == nil || *o.IncidentID == 0 {
		// 现场报修 / 台账整改：没有告警就没有可标注的对象。
		// 这不是"漏掉了门禁"，是门禁的定义域边界 —— 标注的主体是 incident。
		return false, nil
	}
	if err := s.requireLabels(); err != nil {
		return false, err
	}
	label, err := s.dep.Labels.GetLabel(ctx, *o.IncidentID)
	if err != nil {
		// 数据库故障不放行：把"查不了"当成"没标注"会让 DB 抖动变成一条
		// 误导用户去补标注的业务拒绝。
		return false, err
	}
	return label == nil, nil
}

// requireAlertLabel 是关单门禁的**单门禁**形态（T-21 的形状，T-29 起由
// checkCloseGates 统一调用，本函数保留给"只问标注"的调用方）。
//
// 三条分支的义务写在这里而不是 order_uc.go：门禁的判据属于标注域，order_uc
// 只负责"在 closed 边上调用它"。
//
//	① 没有关联 incident → 放行。现场报修（report_uc.go）与台账整改
//	   （ledger_uc.go）天生没有告警，要求它们标注等于要求"给不存在的告警打标"：
//	   要么逼用户编一条假标注（污染评测集），要么让现场报修单永远关不掉。
//	   这不是"漏掉了门禁"，是门禁的定义域边界 —— 标注的主体是 incident。
//	② 端口没装配 → ErrNotWiredYet（501）。fail-closed，与项目既有门禁同立场。
//	③ 查不到（nil, nil）→ 409；查不了（err）→ 原样上抛（500）。
//	   "查不到 ≠ 查不了"，两者在门禁上的处置相反。
func (s *Service) requireAlertLabel(ctx context.Context, o *mechops.WorkOrder) error {
	missing, err := s.labelMissing(ctx, o)
	if err != nil {
		return err
	}
	if !missing {
		return nil
	}
	return labelRequiredError(
		"work order %d requires an alert label on incident %d before closing",
		o.ID, *o.IncidentID)
}

// ---------------------------------------------------------------------------
// T-19 误报率端口的自愈装配
// ---------------------------------------------------------------------------

// falsePositiveAdapter 把 T-21 的标注数据接成 T-19 的 FalsePositiveRatePort。
//
// 与 budgetExceededAdapter 同形（service.go 的自愈装配）：没有外部注入时由
// newService 自己接上，**零 bootstrap 改动**。不接的话 governance_uc.go 的
// 裁决永远是 no_false_positive_data —— 所有规则卡在影子期，T-19 的准入闸门
// 永远打不开。
type falsePositiveAdapter struct{ svc *Service }

// FalsePositiveRate 返回 (误报率, 是否有数据)。
//
// 三条语义：
//   - 分母 = true + false，**unknown 不进分母**；
//   - 分母 < MinFPRSample → hasData=false（挡住"1 条标注决定规则生死"）；
//   - 端口未装配或仓储缺失 → hasData=false（宁可卡住，不放没验证的规则出去）。
func (a falsePositiveAdapter) FalsePositiveRate(ctx context.Context, ruleKey string) (float64, bool, error) {
	if a.svc == nil || a.svc.dep.Labels == nil {
		return 0, false, nil
	}
	now := time.Now()
	counts, err := a.svc.dep.Labels.RuleFalsePositive(ctx, ruleKey, now.Add(-labelFPWindow), now)
	if err != nil {
		// 查询失败上抛而不是返回 hasData=false：前者是"查不了"，后者会被读成
		// "还没有数据"，运维会去等标注而不是查数据库。
		return 0, false, err
	}
	denominator := counts.TrueCount + counts.FalseCount
	if denominator < MinFPRSample {
		return 0, false, nil
	}
	return float64(counts.FalseCount) / float64(denominator), true, nil
}

// compile-time assertion: the adapter satisfies the T-19 port.
var _ FalsePositiveRatePort = falsePositiveAdapter{}
