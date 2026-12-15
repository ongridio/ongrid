package mechops

// ---------------------------------------------------------------------------
// T-30 成本补录与单均成本（FR-406）
//
// 三条纪律写在这里，改之前先读：
//
//  1. **费率读 system_settings，但不 seed、不硬编码默认值**。缺配置 → 拒绝
//     写入（409）+ 指路文案；读失败 → 500。两者必须分开：把数据库故障伪装成
//     "未配置"会让运维改一遍配置而问题仍在。
//  2. **快照只在首次写入时冻结**，之后沿用行上的值、不再读 settings。所以
//     "改一次费率，去年 12 个月的成本全变"在结构上不可能。
//  3. **派生（GET 详情）一次都不读 settings**。派生只用行上的列，这是
//     "可复算"的定义，也是 TestCostRecomputableWithoutSettings 的断言对象。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ErrCostRateMissing 是"成本费率未配置"的哨兵（409 mechops.cost_rate_missing）。
//
// 它同时 Is(errs.ErrConflict)（兜底 409，防 mapError 漏配变 500）—— 与
// labelRequiredError / OrderConflictError 同一手法，所以 mapError 里这条分支
// **必须排在 errs.ErrConflict 之前**。
var ErrCostRateMissing = errors.New("mechops.cost_rate_missing")

// 费率问题的两种情形。两者都是 409、都用同一个 code，但必须能被区分：
// 现场看到"未配置"会去新增一行，看到"配错了"会去改既有那一行。
const (
	costRateReasonMissing = "missing"
	costRateReasonInvalid = "invalid"
)

// 409 文案的逐字模板（设计 §8.2「409 的逐字文案（必须照抄）」）。
//
// **这四段是硬要求，改之前先读那四条**：
//  1. category 与 key 必须逐字出现 —— 这条错误是**运维**看到的，不是开发看到的；
//  2. 端点路径必须是实例化形式（`PUT /v1/system-settings/{category}/{key}`），
//     那是这条错误唯一的可执行下一步；
//  3. **单位必须出现**（分/小时、分/分钟）。少了单位，运维极可能填成"元/小时"
//     —— 差 100 倍，而且填进去之后当场看不出来，一个月后才在成本分析会上发现；
//  4. 运行时**只输出实际缺失的那几行**（缺一个就一行，两个都缺就两行），
//     不列已配好的键，否则运维会以为要重填。
const (
	costRateHeader = "mechops.cost_rate_missing: 成本费率未配置，无法计算成本。"
	costRateAction = "请先在系统设置中配置以下项后重试："
	// 两行里 path 与全角括号之间的空格数不同，是为了让两行的括号对齐 ——
	// 逐字照抄，不要"顺手"统一成同样数量的空格。
	costRateLineLabor    = "  PUT /v1/system-settings/mechops_cost/labor_rate_cent_per_hour      （人工费率，单位：分/小时）"
	costRateLineDowntime = "  PUT /v1/system-settings/mechops_cost/downtime_loss_cent_per_minute （停机损失费率，单位：分/分钟）"
)

// costRateGap 是一个**实际的**配置缺口（缺失或值非法）。
//
// 用切片承载而不是单个 key：两个费率都缺时文案要给两行，只报一行会让运维
// 改一项、重试、再发现还要改第二项（与关单门禁"一次给全 blockers"同一条
// 产品判断）。
type costRateGap struct {
	Key    string
	Unit   string
	Line   string
	Reason string
	Value  string
}

// CostRateDetail 是 409 的 `details` 段。
//
// `Endpoint` 一起给：只说"费率未配置"会让人去翻代码找 key 名和设置入口，
// 而这两样后端本来就知道。`Keys` 给全部缺口（单数三个字段取第一个缺口，
// 便于简单客户端只读一个）。
type CostRateDetail struct {
	Category string `json:"category"`
	Key      string `json:"key"`
	Endpoint string `json:"endpoint"`
	Reason   string `json:"reason"`
	// Value 只在"配错了"时有值（把实际读到的内容回显，省一次翻库）。
	Value string `json:"value,omitempty"`
	// Keys 是本次全部缺口的键（缺一个就一个，两个都缺就两个）。
	Keys []string `json:"keys"`
}

// costRateError 是费率缺失 / 非法的 409。
type costRateError struct {
	Gaps []costRateGap
}

// settingsEndpoint 是"去哪儿配"的唯一表达式。
func settingsEndpoint(category, key string) string {
	return fmt.Sprintf("PUT /v1/system-settings/%s/%s", category, key)
}

// costRateGapFor 造一个缺口（把"键 → 单位 → 逐字端点行"的映射收在一处）。
//
// 单位不是给人看的装饰：`labor_rate_cent_per_hour` 与
// `downtime_loss_cent_per_minute` 一个按小时、一个按分钟，填错口径就是 60 倍
// 的错账，而两个键名长得很像。
func costRateGapFor(key, reason, value string) costRateGap {
	g := costRateGap{Key: key, Reason: reason, Value: value}
	switch key {
	case setting.KeyMechopsLaborRateCentPerHour:
		g.Unit = "分/小时"
		g.Line = costRateLineLabor
	case setting.KeyMechopsDowntimeLossCentPerMinute:
		g.Unit = "分/分钟"
		g.Line = costRateLineDowntime
	default:
		g.Unit = "分"
		g.Line = "  " + settingsEndpoint(setting.CategoryMechopsCost, key)
	}
	return g
}

// Error 输出设计 §8.2 的逐字文案（只列实际缺口）。
//
// 一条错误要能被"照着做"：三行之内给出 category/key、端点、单位。
func (e *costRateError) Error() string {
	if e == nil || len(e.Gaps) == 0 {
		return ErrCostRateMissing.Error()
	}
	invalid := false
	for _, g := range e.Gaps {
		if g.Reason == costRateReasonInvalid {
			invalid = true
			break
		}
	}
	var b strings.Builder
	if invalid {
		// 「配错了」与「没配」是两种不同的动作（改 vs 增），但可执行的那一步
		// 是同一个端点，所以沿用同一段模板，只换首行。
		b.WriteString(ErrCostRateMissing.Error() + ": 成本费率配置值非法，无法计算成本。\n")
	} else {
		b.WriteString(costRateHeader + "\n")
	}
	b.WriteString(costRateAction + "\n")
	for _, g := range e.Gaps {
		if g.Reason == costRateReasonInvalid {
			b.WriteString(fmt.Sprintf("  %s/%s = %q 不是合法的非负整数（单位：%s）\n",
				setting.CategoryMechopsCost, g.Key, g.Value, g.Unit))
		}
		b.WriteString(g.Line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Is 同时命中 ErrCostRateMissing（可区分的 code）与 errs.ErrConflict（409 兜底）。
func (e *costRateError) Is(target error) bool {
	return target == ErrCostRateMissing || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段（单数三个字段取第一个缺口）。
func (e *costRateError) ErrorDetail() any {
	detail := CostRateDetail{Category: setting.CategoryMechopsCost}
	if e == nil || len(e.Gaps) == 0 {
		return detail
	}
	first := e.Gaps[0]
	detail.Key = first.Key
	detail.Endpoint = settingsEndpoint(setting.CategoryMechopsCost, first.Key)
	detail.Reason = first.Reason
	detail.Value = first.Value
	detail.Keys = make([]string, 0, len(e.Gaps))
	for _, g := range e.Gaps {
		detail.Keys = append(detail.Keys, g.Key)
	}
	return detail
}

// validate 是三条成本输入的唯一边界校验。
//
// 上限挡的不是恶意，是"单位填错"（把 8 小时填成 480 小时）与"多了两个零"：
// 一个这样的输入会静默污染整月报表，而报表上只是一个数字大了一点。
func (p CostPatch) validate() error {
	if p.LaborMinutes != nil {
		if v := *p.LaborMinutes; v < 0 || v > OrderLaborMinutesMax {
			return invalid("labor_minutes must be between 0 and %d (got %d)", OrderLaborMinutesMax, v)
		}
	}
	amounts := []struct {
		name string
		v    *int64
	}{
		{"parts_cost_cent", p.PartsCostCent},
		{"contractor_cost_cent", p.ContractorCostCent},
	}
	for _, a := range amounts {
		if a.v == nil {
			continue
		}
		if *a.v < 0 || *a.v > OrderCostMaxCent {
			return invalid("%s must be between 0 and %d (got %d)", a.name, OrderCostMaxCent, *a.v)
		}
	}
	return nil
}

// readCostRate 读一个费率配置项并解析成"分"。
//
// 三种结果必须分开（这是本文件最容易写错的地方）：
//
//	found = false        → *costRateError(missing) → 409，运维该去配置
//	err != nil           → 原样上抛 → 500，真问题是数据库
//	值不是非负整数       → *costRateError(invalid) → 409，运维该去改
//
// 把第二行折进第一行（"读失败就当没配置"）会让一次数据库故障表现成
// "请去配置费率"，然后运维配了、问题还在。
func (s *Service) readCostRate(ctx context.Context, key string) (int64, error) {
	category := setting.CategoryMechopsCost
	if s.dep.Settings == nil {
		return 0, fmt.Errorf("%w: cost rates are not wired (mechops.cost_rate_not_wired)", errs.ErrNotWiredYet)
	}
	raw, found, err := s.dep.Settings.Get(ctx, category, key)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, &costRateError{Gaps: []costRateGap{costRateGapFor(key, costRateReasonMissing, "")}}
	}
	text := strings.TrimSpace(raw)
	v, parseErr := strconv.ParseInt(text, 10, 64)
	if parseErr != nil || v < 0 || v > OrderCostMaxCent {
		return 0, &costRateError{Gaps: []costRateGap{costRateGapFor(key, costRateReasonInvalid, raw)}}
	}
	return v, nil
}

// resolveCostRateSnapshot 一次读出**本次真正需要冻结**的两列费率快照。
//
// 与"逐项读、遇到第一个缺口就返回"的区别就在这一次收集：两个费率都缺时，
// 409 文案必须一次给出两行（设计 §8.2 硬要求 4）。否则运维改一项、重试、
// 再发现还要改第二项。
//
// 三件事严格分开（顺序即理由）：
//
//	仅"没这一行 / 值非法" → 收集进 Gaps → 最后拼成一条 409
//	读失败（err != nil）    → 立刻原样上抛 → 500，**绝不**折进 Gaps
//	行上已有快照           → 不传 need*，一次也不读 settings
func (s *Service) resolveCostRateSnapshot(ctx context.Context, needLabor, needDowntime bool) (*int64, *int64, error) {
	var labor, downtime *int64
	gaps := make([]costRateGap, 0, 2)
	if needLabor {
		v, err := s.readCostRate(ctx, setting.KeyMechopsLaborRateCentPerHour)
		if err != nil {
			var rateErr *costRateError
			if !errors.As(err, &rateErr) {
				return nil, nil, err
			}
			gaps = append(gaps, rateErr.Gaps...)
		} else {
			labor = &v
		}
	}
	if needDowntime {
		v, err := s.readCostRate(ctx, setting.KeyMechopsDowntimeLossCentPerMinute)
		if err != nil {
			var rateErr *costRateError
			if !errors.As(err, &rateErr) {
				return nil, nil, err
			}
			gaps = append(gaps, rateErr.Gaps...)
		} else {
			downtime = &v
		}
	}
	if len(gaps) > 0 {
		return nil, nil, &costRateError{Gaps: gaps}
	}
	return labor, downtime, nil
}

// costRatesConfigured 报告两个费率当前是否都配置且可用（只用于报表的
// `rate_configured` 标志，不参与任何金额计算）。
//
// 读失败照 §8.3 原样上抛：报表是运维判断"成本数据能不能信"的地方，一次
// 数据库故障不该被显示成"费率未配置"。
func (s *Service) costRatesConfigured(ctx context.Context) (bool, error) {
	if s.dep.Settings == nil {
		return false, nil
	}
	for _, key := range []string{
		setting.KeyMechopsLaborRateCentPerHour,
		setting.KeyMechopsDowntimeLossCentPerMinute,
	} {
		if _, err := s.readCostRate(ctx, key); err != nil {
			if errors.Is(err, ErrCostRateMissing) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

// UpdateOrderCost 是 PATCH /v1/mechops/orders/{id}/cost 的用例。
//
// 流程（顺序即理由）：
//  1. 校验入参（不该为了"至少带一列"去查两次库）；
//  2. 读单 + 域校验 + **行校验**（跨域的单不该因为"命中费率门禁"而暴露存在性；
//     别人名下的单同样不该因为"费率没配"先回 409 —— 越界一律 403 在前）；
//  3. 行上缺费率快照时才读 settings —— 已有快照就沿用，**不重新读**；
//  4. 一个事务里写成本列 + 快照 + 留痕事件；
//  5. 重新读整单返回（响应里的 cost 段必须是从库里读回来的派生值，不是内存里
//     的意图值）。
//
// ⚠️ **关单门禁仍然恰好两道，成本不是第三道**（T-29 的两道记录类门禁：处置
// 措施 → 三问标注，一个字不加；`emergency_unreplaced` 是实物类，在
// TransitionOrder 里单独判，不在这两道里。P1/P2 复盘原为第三道，已按说明书
// FR-405「关闭后 24h 内复盘」摘除 —— 见 order_guards.go checkCloseGates）。
// 四条理由：
//
//   - `checkCloseGates` 只在 `resolved→closed` 这条边上生效，而且**没有旁路**
//     （`force` 只放宽建单判重，不放宽任何关单门禁）。加一道成本门禁 = 加一道
//     谁都无法绕过的墙。
//   - **存量在途单的成本列全是 NULL**（这四列是 T-30 才加的）。加门禁会让所有
//     历史在途单**永远关不掉** —— 而这正是 T-29 在 `resolution` 上踩过的复发点：
//     只加门禁、不给写入口，等于停机开关。
//   - 补录本来就发生在关单**之后**：备件金额要等 T-37 才可能有自动来源，外委
//     结算往往滞后数周。"待补录"（`parts_cost_pending`）表达的就是这个状态，
//     它是**可被数出来的数据状态**，不是阻塞条件。
//   - 成本是"事后算账"，关单是"活干完了"。把前者变成后者的前置条件，只会让人
//     为了关单去填一个 0 —— 那是比 NULL 更糟的数据。
func (s *Service) UpdateOrderCost(ctx context.Context, sc Scope, id uint64, patch CostPatch) (*OrderDetail, error) {
	if id == 0 {
		return nil, invalid("order id is required")
	}
	if patch.Empty() {
		return nil, invalid("at least one of labor_minutes / parts_cost_cent / contractor_cost_cent is required")
	}
	if err := patch.validate(); err != nil {
		return nil, err
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	o, err := s.dep.Orders.GetOrder(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, o.Dom); err != nil {
		return nil, err
	}
	// 行级：成本是**写面**，与读面（GetOrderCost / GetOrderDetail）同一条判据。
	//
	// T-51 之前这里只有 requireDomain —— 于是 F（持有 orders:write）能给同中心
	// **任何人**的工单改工时、备件金额、外委金额。键级（orders:write）与中心级
	// （requireDomain）都过了，缺的正是"这张单是不是我的"。
	//
	// 为什么 F 仍然能补录：requireOrderAccess 放行"我名下的单"与"未派单"两种
	// （见 rowlevel.go 的口径 ②），现场自领后填工时这条路一个字节都没变。
	if err := requireOrderAccess(sc, o, ActionOrderCostWrite); err != nil {
		return nil, err
	}

	w := OrderCostWrite{
		OrderID:            o.ID,
		LaborMinutes:       patch.LaborMinutes,
		PartsCostCent:      patch.PartsCostCent,
		ContractorCostCent: patch.ContractorCostCent,
	}
	// 快照 write-once：只有行上为 NULL 的那一列才去读配置。已经冻结过的费率
	// 永远不再读 —— 这是"历史成本不随费率变化"的实现要点。
	labor, downtime, err := s.resolveCostRateSnapshot(ctx, o.LaborRateCent == nil, o.DowntimeLossRateCent == nil)
	if err != nil {
		return nil, err
	}
	w.LaborRateCent = labor
	w.DowntimeLossRateCent = downtime

	// 留痕：成本是钱，每次写入追加一条 note 事件。payload 只记**改动的列名**，
	// 不复制值 —— 值在工单行上，复制一份会让同一句话有两个可能不一致的副本。
	ev := &mechops.WorkOrderEvent{
		EventType:  mechops.WOEventNote,
		FromStatus: o.Status,
		ToStatus:   o.Status,
		ActorID:    &sc.UserID,
		ActorName:  sc.UserName,
		Source:     mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(map[string]any{
			"cost_patch": patch.ChangedColumns(),
			"rates_frozen": map[string]any{
				"labor_rate_cent":         w.LaborRateCent != nil,
				"downtime_loss_rate_cent": w.DowntimeLossRateCent != nil,
			},
		}),
		Note: "成本补录",
	}
	if err := s.dep.Orders.UpdateOrderCost(ctx, w, ev); err != nil {
		return nil, err
	}
	return s.GetOrder(ctx, sc, id)
}

// CostSummaryInput 是 GET /v1/mechops/orders/cost-summary 的过滤集。
//
// 两个时间都可选：都不给 → 近 30 天；只给 from → 到当前时刻。
type CostSummaryInput struct {
	From *time.Time
	To   *time.Time
}

// CostSummary 是单均成本报表的用例。
//
// 两个数一起给（为什么不是一个，见 CostSummaryRow 的注释）：可信单均
// （分母 = 四列可算的单）与下界（分母 = 窗口内全部 closed 单，未知按 0）。
//
// `cancelled` 永不进任何分母；平均值在分母为 0 时是 **null 而不是 0**。
func (s *Service) CostSummary(ctx context.Context, sc Scope, in CostSummaryInput) (*CostSummary, error) {
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	now := time.Now()
	to := now
	if in.To != nil {
		to = *in.To
	}
	from := to.AddDate(0, 0, -CostSummaryDefaultWindowDays)
	if in.From != nil {
		from = *in.From
	}
	if !from.Before(to) {
		return nil, invalid("from must be before to")
	}
	if maxTo := from.AddDate(0, 0, CostSummaryMaxWindowDays); to.After(maxTo) {
		return nil, invalid("window must be at most %d days", CostSummaryMaxWindowDays)
	}

	q := CostSummaryQuery{From: from, To: to}
	domains, filtered := domFilter(sc)
	if filtered {
		q.Domains = domains
	}
	aggs, err := s.dep.Orders.CostSummary(ctx, q)
	if err != nil {
		return nil, err
	}
	rateConfigured, err := s.costRatesConfigured(ctx)
	if err != nil {
		return nil, err
	}

	summary := &CostSummary{
		From:           from,
		To:             to,
		RateConfigured: rateConfigured,
		Overall:        CostSummaryRow{Scope: "overall"},
		ByLevel:        make([]CostSummaryRow, 0, 4),
	}

	var (
		sumComplete int64
		sumKnown    int64
	)
	byLevel := make(map[string]CostSummaryRow, len(aggs))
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
		byLevel[a.LevelCode] = row
		summary.OrdersRateMissing += a.OrdersRateMissing
		sumComplete += a.SumCompleteCent
		sumKnown += a.SumKnownCent
		mergeCostSummaryRows(&summary.Overall, row)
	}
	summary.Overall = withAverages(summary.Overall, sumComplete, sumKnown)

	// by_level 固定给 P1..P4（缺席的级别给一行全零、平均值为 null）：
	// 客户端画图时不需要处理"这个级别这周没有单"这种缺行情况，而"没有单"
	// 与"成本为 0"在响应里也不会混。数据库里若出现闭集之外的级别，
	// 追加在四个之后而不是丢掉（丢掉等于静默隐藏数据）。
	seen := make(map[string]bool, 4)
	for _, level := range []string{mechops.LevelP1, mechops.LevelP2, mechops.LevelP3, mechops.LevelP4} {
		seen[level] = true
		row, ok := byLevel[level]
		if !ok {
			row = CostSummaryRow{Scope: level}
		}
		summary.ByLevel = append(summary.ByLevel, row)
	}
	for _, a := range aggs {
		if seen[a.LevelCode] {
			continue
		}
		summary.ByLevel = append(summary.ByLevel, byLevel[a.LevelCode])
	}
	return summary, nil
}

// hasPartIssuedEvent 报告事件链里是否存在一次备件领用。
//
// 它只影响 blocker 的**说法**（`parts_cost_pending` vs `parts_cost_missing`），
// 不影响任何金额：本期备件表没有单价列，从事件只能推出件数、推不出钱。
func hasPartIssuedEvent(events []*mechops.WorkOrderEvent) bool {
	for _, ev := range events {
		if ev != nil && ev.EventType == mechops.WOEventPartIssued {
			return true
		}
	}
	return false
}

// decorateCost / decorateSLA 是 OrderDetail 的两段派生视图。
//
// **它们不读 settings、不读任何其他表**：输入的 o 与 events 已经是调用方读到
// 的全部事实。这就是"可复算"的落点 —— 把 settings 端口换成永远返回 error 的
// 实现，这两个函数的输出一个字节都不变。
func decorateCost(o *mechops.WorkOrder, events []*mechops.WorkOrderEvent) CostView {
	return DeriveOrderCost(o, hasPartIssuedEvent(events))
}

func decorateSLA(o *mechops.WorkOrder, now time.Time) SLAView {
	return DeriveOrderSLA(o, now)
}
