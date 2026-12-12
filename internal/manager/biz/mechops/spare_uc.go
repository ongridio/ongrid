package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// T-55 备件消耗基线（FR-606 的数据侧）。
//
// 本任务只做三件事：
//
//  1. 每月把 part_issued 领用流水汇总成 (备件, 中心, 月) 的 actual_qty 事实行；
//  2. 给出「数据积累中（第 N/12 月）」这个读模型 —— 表空时必须 200 而不是报错；
//  3. 提供一个**可测的写入路径** RecordPartIssue（只写事件、不扣库存），
//     否则聚合任务永远扫到 0 条，整条链路无法证明能出数。
//
// 三个必须解释清楚的取舍：
//
//   - **为什么 payload 在 Go 侧解析**：MySQL 是 JSON_EXTRACT、SQLite 是
//     json_extract（还依赖 JSON1 扩展的编译开关，那套开关不在本项目控制范围），
//     在 SQL 里解析等于选择一种方言。代价是每月把该月的事件搬进内存 ——
//     月增量千级，一次 500 条流式处理，内存有界。
//   - **为什么 samples_months 在 Go 侧算**：min(12, 已有月份数 + 1) 是
//     "读-改-写"，不是一条 SQL 能表达的幂等增量。写成
//     `samples_months = samples_months + 1` 会让每次重跑重复累加。
//   - **为什么 worker 必须单实例**：同上。两个 manager 同时跑会让两条语句
//     交叉，把 samples_months 多加一次。RunSpareForecastLoop 因此挂在
//     cmd/ongrid 的 advisory-lock 组里，与 RunStatusLoop 同组。
//
// 本期**不产生任何预测值**：forecast_qty / confidence 恒 NULL，method 恒
// 'none'。二期 FR-606 只需回填这三列，不需要重构这张表。

// ForecastMonthWindow 是消耗基线的滚动窗口（月）。它同时是 samples_months 的
// 上限：窗口内有数的月份数达到 12 就封顶。
//
// 注意 samples_months 的语义是"窗口内**有数**的月份数"，不是"表存在了多少
// 个月"。一段 12 个月里只有 3 个月有领用记录的备件，samples_months 会是 3
// 而不是 12 —— 二期判断"样本是否充足"时必须结合 actual_qty 的零值分布，
// 不能只看它等于 12。
const ForecastMonthWindow = 12

// spareForecastTick 是 worker 的检查周期。月界只在整月翻页时变化，每小时
// 看一次已经足够细（最多让上月数据晚 1 小时出现在报表里）；再密只是空转。
const spareForecastTick = time.Hour

// partIssuePageSize 是一次游标分页的事件条数。
const partIssuePageSize = 500

// spareReportRowLimit 是报表一次返回的最大行数。超过时 truncated=true 并在
// notes 里写明"命中 M 行，仅返回前 N 行"，不静默丢数据（做法同 ListScreenSites
// 的 "showing N of M"）。
const spareReportRowLimit = 2000

// spareNoteMaxRunes 与 mechops_work_order_events.note 的 size:1024 对齐。
const spareNoteMaxRunes = 1024

// monthLayout 是 period_month 的唯一格式（CHAR(7)）。
const monthLayout = "2006-01"

// ---------------------------------------------------------------------------
// 纯函数：月界
// ---------------------------------------------------------------------------

// monthWindow 把 "YYYY-MM" 换算成 UTC 半开区间 [本月1日00:00Z, 次月1日00:00Z)。
//
// 为什么用半开区间而不是 `<= 月末`：月末的那一毫秒不存在明确归属，闭区间
// 会让 23:59:59.999 与次日 00:00:00 同时落进两个月。这与 noise_uc.go 的
// DailyRuleHits 同一口径。
//
// 已知隐患（Q-2）：AppendOrderEvent 用 time.Now() 写入 created_at，MySQL
// DATETIME 本身不带时区。若部署时区不是 UTC 且 DSN 未固定 loc，这里的 UTC
// 月界会整体偏移 8 小时 —— 月初/月末几小时的领用会落到错的月份。本期不改
// 写入侧（属 T-27 既有行为），在报表 notes 里声明并把口径登记到
// deliverables/S0-Known-Issues-清单.md。
func monthWindow(periodMonth string) (time.Time, time.Time, error) {
	start, err := time.ParseInLocation(monthLayout, periodMonth, time.UTC)
	if err != nil {
		return time.Time{}, time.Time{}, invalid("period_month must be YYYY-MM, got %q", periodMonth)
	}
	return start, start.AddDate(0, 1, 0), nil
}

// previousUTCMonth 返回 now 所在 UTC 月的上一个月，以及它的半开区间。
//
// 用 UTC 而不是进程本地时间：月界的定义必须与报表口径一致，任何一个
// 环节换成 time.Local 都会让"上月"在跨时区部署下变成"这个月"。
func previousUTCMonth(now time.Time) (string, time.Time, time.Time) {
	n := now.UTC()
	start := time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, time.UTC)
	from := start.AddDate(0, -1, 0)
	return from.Format(monthLayout), from, start
}

// shiftPeriod 把 "YYYY-MM" 平移 delta 个月。
//
// 用 AddDate 而不是自己算年月：12 月 + 1 要进位成次年 1 月，手写取模容易
// 在 12 的倍数上出错（0 月、13 月）。
func shiftPeriod(periodMonth string, delta int) (string, error) {
	start, _, err := monthWindow(periodMonth)
	if err != nil {
		return "", err
	}
	return start.AddDate(0, delta, 0).Format(monthLayout), nil
}

// validPeriod reports whether s looks like a "YYYY-MM" month key.
func validPeriod(s string) bool {
	if len(s) != len("2006-01") {
		return false
	}
	_, err := time.ParseInLocation(monthLayout, s, time.UTC)
	return err == nil
}

// ---------------------------------------------------------------------------
// 月度聚合
// ---------------------------------------------------------------------------

// partIssuePayload 是 part_issued 事件 payload_json 的形状。
//
// 只有三个字段：中心码刻意**不**在这里 —— 它取自工单
// （LEFT JOIN mechops_work_orders）。payload 里再抄一份会漂移：派单侧改了
// 工单的中心，历史 payload 里那份不会跟着变，报表就会出现两套口径。
type partIssuePayload struct {
	SparePartID uint64  `json:"spare_part_id"`
	Qty         int     `json:"qty"`
	LocationID  *uint64 `json:"location_id,omitempty"`
}

// ConsumptionComputeResult 是一次月度聚合的可观测结果（不是只写日志）。
//
// 每一项都对应一个真实的排查问题：Scanned 为 0 说明写入侧没接上；
// Skipped 非 0 说明有人写坏了 payload；Keys 与 RowsUpserted 应该相等
// （每 key 一行）；Elapsed 给运维判断"这个月的量是不是已经大到需要换算法"。
type ConsumptionComputeResult struct {
	PeriodMonth   string
	EventsScanned int
	EventsSkipped int
	Keys          int
	RowsUpserted  int
	Elapsed       time.Duration
}

// ComputeMonthlyConsumption 汇总一个 UTC 自然月的领用流水。
//
// periodMonth 空串 = 上一个 UTC 自然月（worker 的常规调用）；非空必须是
// "YYYY-MM"，供人工补跑某个月。
//
// 幂等：同一 periodMonth 重跑结果相同。actual_qty 由当月全部事件重新累加
// 得出（不是增量叠加），samples_months 在"本月行已存在"时沿用已记录值
// 而不是 +1。所以补跑、重放、多跑一次都不会改变结果 —— 除了 computed_at。
func (s *Service) ComputeMonthlyConsumption(ctx context.Context, periodMonth string) (ConsumptionComputeResult, error) {
	started := time.Now()
	out := ConsumptionComputeResult{}
	if s.dep.Spares == nil {
		return out, fmt.Errorf("%w: mechops.spare_not_wired", errs.ErrNotWiredYet)
	}

	var from, to time.Time
	var err error
	periodMonth = strings.TrimSpace(periodMonth)
	if periodMonth == "" {
		periodMonth, from, to = previousUTCMonth(time.Now())
	} else {
		if from, to, err = monthWindow(periodMonth); err != nil {
			return out, err
		}
	}
	out.PeriodMonth = periodMonth

	// acc 的键是 (备件, 中心)：中心来自工单，不是 payload。
	acc := map[ForecastKey]int{}
	var afterID uint64
	for {
		page, err := s.dep.Spares.ListPartIssuedEvents(ctx, from, to, afterID, partIssuePageSize)
		if err != nil {
			out.Elapsed = time.Since(started)
			return out, fmt.Errorf("mechops: list part_issued events: %w", err)
		}
		if len(page) == 0 {
			break
		}
		next := afterID
		for _, ev := range page {
			if ev.EventID > next {
				next = ev.EventID
			}
			out.EventsScanned++
			var payload partIssuePayload
			// 坏 payload 只跳过、不中断整月：一条脏数据不该让 12 个月窗口
			// 断掉一个月（断了之后 samples_months 会永久少一个月，而报表
			// 上看不出是"没人领用"还是"解析失败"）。
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &payload); err != nil ||
				payload.SparePartID == 0 || payload.Qty <= 0 {
				out.EventsSkipped++
				continue
			}
			acc[ForecastKey{SparePartID: payload.SparePartID, SectionCode: ev.SectionCode}] += payload.Qty
		}
		if len(page) < partIssuePageSize {
			break
		}
		// 防御：游标没有前进（例如存储层忽略了 id > afterID）时要退出，
		// 否则这里会变成死循环 —— 一个"报表不出来"问题会升级成"CPU 打满"。
		if next <= afterID {
			s.log.Warn("mechops: part_issued cursor did not advance", "period", periodMonth, "after_id", afterID)
			break
		}
		afterID = next
	}
	if out.EventsSkipped > 0 {
		s.log.Warn("mechops: spare consumption skipped unparsable part_issued events",
			"period", periodMonth, "skipped", out.EventsSkipped, "scanned", out.EventsScanned)
	}
	if len(acc) == 0 {
		// 这个月没有任何领用：不写空行。表里没有行 == 那个月没有消耗，
		// 用 actual_qty=0 的行去表达"没有"只会让 samples_months 虚高。
		out.Elapsed = time.Since(started)
		return out, nil
	}

	keys := make([]ForecastKey, 0, len(acc))
	partIDs := make([]uint64, 0, len(acc))
	seenPart := make(map[uint64]struct{}, len(acc))
	for k := range acc {
		keys = append(keys, k)
		if _, ok := seenPart[k.SparePartID]; !ok {
			seenPart[k.SparePartID] = struct{}{}
			partIDs = append(partIDs, k.SparePartID)
		}
	}
	// 排序只为让 upsert 顺序稳定（同一批数据在两次运行里写同样的语句，
	// 排查时 SQL 日志可以直接 diff）。报表的最终顺序由读侧 ORDER BY 决定。
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].SparePartID != keys[j].SparePartID {
			return keys[i].SparePartID < keys[j].SparePartID
		}
		return keys[i].SectionCode < keys[j].SectionCode
	})
	sort.Slice(partIDs, func(i, j int) bool { return partIDs[i] < partIDs[j] })

	// 窗口 = 本月 + 前 11 个月。只读这一段，历史更早的月份对
	// samples_months 没有贡献（封顶 12）。
	windowStart, err := shiftPeriod(periodMonth, -(ForecastMonthWindow - 1))
	if err != nil {
		return out, err
	}
	history, err := s.dep.Spares.ForecastHistory(ctx, partIDs, windowStart)
	if err != nil {
		out.Elapsed = time.Since(started)
		return out, fmt.Errorf("mechops: read forecast history: %w", err)
	}

	computedAt := time.Now().UTC()
	rows := make([]*mechops.SpareForecast, 0, len(keys))
	for _, key := range keys {
		months := history[key]
		var samples uint8
		if existing, ok := months[periodMonth]; ok {
			// 本月这一行已经存在 = 重跑。沿用已记录的月数，绝不 +1：
			// 否则每重跑一次，这个备件就"多积累了一个月"。
			samples = clampMonths(existing)
		} else {
			samples = clampMonths(len(months) + 1)
		}
		rows = append(rows, &mechops.SpareForecast{
			SparePartID: key.SparePartID,
			SectionCode: key.SectionCode,
			PeriodMonth: periodMonth,
			ActualQty:   acc[key],
			// 本期不产生预测值（FR-606 属二期）。
			ForecastQty:   nil,
			Method:        mechops.ForecastMethodNone,
			Confidence:    nil,
			SamplesMonths: samples,
			ComputedAt:    computedAt,
		})
	}
	out.Keys = len(rows)
	if err := s.dep.Spares.UpsertForecasts(ctx, rows); err != nil {
		out.Elapsed = time.Since(started)
		return out, fmt.Errorf("mechops: upsert spare forecasts: %w", err)
	}
	out.RowsUpserted = len(rows)
	out.Elapsed = time.Since(started)
	return out, nil
}

// clampMonths 把月份数收敛到 [0, ForecastMonthWindow]。
//
// 历史行的 samples_months 可能是脏数据（手工改过、旧版本写坏过），直接
// 塞进 uint8 的 tinyint 列会在 MySQL 严格模式下报错。收敛比分类型更省事。
func clampMonths(n int) uint8 {
	if n < 0 {
		return 0
	}
	if n > ForecastMonthWindow {
		return ForecastMonthWindow
	}
	return uint8(n)
}

// ---------------------------------------------------------------------------
// 报表（读模型）
// ---------------------------------------------------------------------------

// SpareConsumptionQuery is the filter set of GET /spare-forecasts.
type SpareConsumptionQuery struct {
	SectionCode string
	PartID      uint64
	FromPeriod  string
	ToPeriod    string
}

// Accumulation 是「数据积累中（第 N/12 月）」这一段。
//
// N 的公式（前端不要各自猜）：**N = min(MonthsAccumulated + 1, MonthsRequired)**。
// N 表示"正在积累第 N 个月"；表空时 MonthsAccumulated = 0 → 第 1/12 月。
type Accumulation struct {
	MonthsAccumulated int    `json:"months_accumulated"`
	MonthsRequired    int    `json:"months_required"`
	State             string `json:"state"`
	LatestPeriod      string `json:"latest_period"`
}

// ConsumptionTotals 是报表的合计行。全域数字由事实行求和得出 ——
// 表里没有空串 section_code 的派生汇总行，所以这里的 SUM 不可能重复计数。
type ConsumptionTotals struct {
	ActualQty int `json:"actual_qty"`
	Parts     int `json:"parts"`
	Sections  int `json:"sections"`
}

// SpareConsumptionReport is the whole payload.
//
// 它是**统计报表**而不是列表：响应结构与 GET /collect/quality 的
// QualityReport 同形（accumulation / rows / totals / notes），不套
// {items,total} 那个信封 —— {items,total} 表达不了"数据积累中"这个状态，
// 前端就只能靠 total==0 去猜，而 0 行的原因可能是"还没积累"也可能是
// "筛选没命中"。
type SpareConsumptionReport struct {
	Accumulation Accumulation       `json:"accumulation"`
	Rows         []SpareForecastRow `json:"rows"`
	Totals       ConsumptionTotals  `json:"totals"`
	Truncated    bool               `json:"truncated"`
	Notes        []string           `json:"notes,omitempty"`
}

// 积累状态闭集。ready 只表示"窗口内有 12 个月的数据"，不表示预测可用。
const (
	AccumulationStateAccumulating = "accumulating"
	AccumulationStateReady        = "ready"
)

// SpareConsumptionReport 读取备件消耗基线报表。
//
// 表空时**必须**返回 200 + state=accumulating：这是验收项「表空时报表显示
// 数据积累中而不是报错」。所以这里对空结果不返回任何错误，也不返回 nil。
//
// sc 目前不参与过滤：spare_forecasts 没有 dom 列，section_code 也不是 casbin
// 的 dom（后者形如 "dom:<orgID>"），硬把两者比较会把报表清空 —— 那种
// "查不到数据"比"多看到几个中心"更难排查。与 GET /collect/quality 的处理
// 一致；dom 级隔离要等 T-36 给备件/库位加上中心归属之后再下推。
func (s *Service) SpareConsumptionReport(ctx context.Context, _ Scope, q SpareConsumptionQuery) (*SpareConsumptionReport, error) {
	if s.dep.Spares == nil {
		return nil, fmt.Errorf("%w: mechops.spare_not_wired", errs.ErrNotWiredYet)
	}
	if q.FromPeriod != "" && !validPeriod(q.FromPeriod) {
		return nil, invalid("from_period must be YYYY-MM, got %q", q.FromPeriod)
	}
	if q.ToPeriod != "" && !validPeriod(q.ToPeriod) {
		return nil, invalid("to_period must be YYYY-MM, got %q", q.ToPeriod)
	}
	if q.FromPeriod != "" && q.ToPeriod != "" && q.FromPeriod > q.ToPeriod {
		return nil, invalid("from_period %q is after to_period %q", q.FromPeriod, q.ToPeriod)
	}

	months, err := s.dep.Spares.CountForecastMonths(ctx, q.SectionCode)
	if err != nil {
		return nil, fmt.Errorf("mechops: count forecast months: %w", err)
	}
	rows, total, err := s.dep.Spares.ListForecasts(ctx, ForecastQuery{
		SectionCode: q.SectionCode,
		PartID:      q.PartID,
		FromPeriod:  q.FromPeriod,
		ToPeriod:    q.ToPeriod,
		Limit:       spareReportRowLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("mechops: list spare forecasts: %w", err)
	}
	if rows == nil {
		rows = []SpareForecastRow{}
	}

	report := &SpareConsumptionReport{
		Rows:      rows,
		Truncated: total > int64(len(rows)),
	}
	if months > ForecastMonthWindow {
		months = ForecastMonthWindow
	}
	report.Accumulation = Accumulation{
		MonthsAccumulated: months,
		MonthsRequired:    ForecastMonthWindow,
		State:             AccumulationStateAccumulating,
	}
	if months >= ForecastMonthWindow {
		report.Accumulation.State = AccumulationStateReady
	}
	if len(rows) > 0 {
		report.Accumulation.LatestPeriod = rows[0].PeriodMonth
	}

	// 合计：行是事实行，直接求和即可。"全域"就是所有行，不需要另一套口径。
	parts := map[uint64]struct{}{}
	sections := map[string]struct{}{}
	for _, row := range rows {
		report.Totals.ActualQty += row.ActualQty
		parts[row.SparePartID] = struct{}{}
		sections[row.SectionCode] = struct{}{}
	}
	report.Totals.Parts = len(parts)
	report.Totals.Sections = len(sections)

	report.Notes = []string{
		"actual_qty 为领用出库的月度汇总；本期不产生任何预测值（FR-606 属二期）。",
		"每一行都是事实行（某备件在某中心某 UTC 自然月的实际领用），全域数字由各行求和得出，" +
			"表内不存在空串 section_code 的派生汇总行，因此不会重复计数。",
		"领用流水时间戳按写入进程时区落库；若部署时区非 UTC，月界可能偏移（已登记 ISSUE-17）。",
		"「第 N/12 月」的 N = min(months_accumulated + 1, 12)，表空时为第 1/12 月。",
	}
	if report.Truncated {
		report.Notes = append(report.Notes,
			fmt.Sprintf("命中 %d 行，仅返回前 %d 行；请用 section_code / part_id / 期间收窄条件。",
				total, len(rows)))
	}
	return report, nil
}

// ---------------------------------------------------------------------------
// 登记领用（可测的写入路径）
// ---------------------------------------------------------------------------

// RecordPartIssueInput is the POST /orders/{id}/part-issues body.
type RecordPartIssueInput struct {
	SparePartID uint64  `json:"spare_part_id"`
	Qty         int     `json:"qty"`
	LocationID  *uint64 `json:"location_id,omitempty"`
	Note        string  `json:"note,omitempty"`
}

// RecordPartIssue 登记一次备件领用（写一条 part_issued 工单事件）。
//
// 本期**不扣库存**：库存的原子扣减与"不足整单回滚"属 T-37。这个端点是
// "仅登记"的轻量形态，T-37 落地时把本用例扩成"扣库存 + 写事件"一个事务，
// 端点保留，不再重复实现第二条写入口。
//
// 校验顺序有意为之（每一步都对应一个明确的 HTTP 状态）：
//
//	工单存在 → 404；工单已取消 → 409；跨 dom → 403；
//	备件不存在 → 404；库位不存在 → 400（库位是入参的一部分，不是资源路径）
func (s *Service) RecordPartIssue(ctx context.Context, sc Scope, orderID uint64, in *RecordPartIssueInput) (*mechops.WorkOrderEvent, error) {
	if s.dep.Spares == nil || s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: mechops.spare_not_wired", errs.ErrNotWiredYet)
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if orderID == 0 {
		return nil, invalid("order id is required")
	}
	if in.SparePartID == 0 {
		return nil, invalid("spare_part_id is required")
	}
	if in.Qty <= 0 {
		return nil, invalid("qty must be greater than 0")
	}
	if len([]rune(in.Note)) > spareNoteMaxRunes {
		return nil, invalid("note must be at most %d characters", spareNoteMaxRunes)
	}

	order, err := s.dep.Orders.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, order.Dom); err != nil {
		return nil, err
	}
	// 已取消的单不能再领件：取消的含义是"这件事不做了"，允许继续领用会让
	// 库存和成本挂到一张永远不会被结算的工单上。
	if order.Status == mechops.OrderCancelled {
		return nil, conflict("order %s is cancelled", order.OrderNo)
	}

	if _, err := s.dep.Spares.GetPart(ctx, in.SparePartID); err != nil {
		return nil, err
	}
	if in.LocationID != nil && *in.LocationID != 0 {
		if _, err := s.dep.Spares.GetLocation(ctx, *in.LocationID); err != nil {
			// 库位是请求体的一部分，不是被寻址的资源：它的"不存在"是参数
			// 错误（400），不是 404。否则前端会把"库位填错了"当成"工单没了"。
			if errors.Is(err, errs.ErrNotFound) {
				return nil, invalid("location_id %d does not exist", *in.LocationID)
			}
			return nil, err
		}
	}

	payload := partIssuePayload{SparePartID: in.SparePartID, Qty: in.Qty}
	if in.LocationID != nil && *in.LocationID != 0 {
		payload.LocationID = in.LocationID
	}
	ev := &mechops.WorkOrderEvent{
		OrderID:     order.ID,
		EventType:   mechops.WOEventPartIssued,
		FromStatus:  order.Status,
		ToStatus:    order.Status, // 领用不是状态流转
		ActorName:   sc.UserName,
		Source:      mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(payload),
		Note:        in.Note,
	}
	if sc.UserID != 0 {
		ev.ActorID = uint64Ptr(sc.UserID)
	}
	if err := s.dep.Orders.AppendOrderEvent(ctx, ev); err != nil {
		return nil, fmt.Errorf("mechops: append part_issued event: %w", err)
	}
	return ev, nil
}
