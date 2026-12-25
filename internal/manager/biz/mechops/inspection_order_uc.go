package mechops

// ---------------------------------------------------------------------------
// T-35 / FR-502 巡检失败项转单
//
// 一条端点：POST /v1/mechops/inspection/runs/{id}/orders
//
// 三件必须成立的事，也是本文件存在的全部理由：
//
//  1. **来源可追**。单子上落 `inspection_run_id`（唯一索引），于是"这次巡检开了
//     几张单、后来处置了多久"能 JOIN 出来。T-41 的前端一直没放那个按钮，就是因为
//     没有这一列时它建出来的单和巡检之间没有任何连接。
//  2. **一次巡检最多一张单**。连点两次、断网重试、两个人同时点，都只成功一次。
//     唯一索引是最终保证，`GetOrderByInspectionRun` 只是让第二次点击拿到既有单号。
//  3. **没有失败项就不建单**。空单会污染工单统计（单均成本、SLA 达成率的分母），
//     而且它是"点了没反应"最坏的形态 —— 界面说成功，列表里多一张什么都不是的单。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	errs "github.com/ongridio/ongrid/internal/pkg/errs"
)

// InspectionOrderInput 是 POST /inspection/runs/{id}/orders 的请求体。
//
// `ResourceID` 必填：工单的 dom / section / site 全由设备推导，没有设备锚点就
// 建不出一张合法的单（`primary_resource_id` 是 NOT NULL）。巡检项本身是"查什么"
// 而不是"查了谁"，所以服务端不去猜。
type InspectionOrderInput struct {
	ResourceID uint64   `json:"resource_id"`
	LevelCode  string   `json:"level_code"`
	Title      string   `json:"title"`
	Note       string   `json:"note"`
	CheckCodes []string `json:"check_codes"`
}

// CreateOrderFromInspectionRun 把一次巡检的失败项转成一张工单。
//
// 返回值第二项 `replayed` 表示"这次没有新建，返回的是已有的那张单"。重复点击
// 与断网重试都走这一条 —— 与 H5 补传同一口径：把"重试"变成一个 409，等于让
// 现场那趟活白干。
func (s *Service) CreateOrderFromInspectionRun(
	ctx context.Context, sc Scope, runID uint64, in *InspectionOrderInput,
) (*mechops.WorkOrder, bool, error) {
	if runID == 0 {
		return nil, false, invalid("inspection run id is required")
	}
	if in == nil {
		in = &InspectionOrderInput{}
	}
	if err := s.requireInspections(); err != nil {
		return nil, false, err
	}
	if s.dep.Orders == nil {
		return nil, false, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	if s.dep.Resources == nil {
		return nil, false, fmt.Errorf("%w: resources are not wired", errs.ErrNotWiredYet)
	}

	// 先查一次：这是三层幂等里的第一层，常见路径（连点两下）在这里就结束，
	// 不必走到建单再吃唯一约束错误。
	if existing, err := s.dep.Orders.GetOrderByInspectionRun(ctx, runID); err == nil && existing != nil {
		return existing, true, nil
	}

	run, err := s.dep.Inspections.GetRun(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	if run == nil {
		return nil, false, notFound("inspection run")
	}
	// T-51 P1-3（收尾）：中心守卫也要在写路径上，且**先中心、再其它**
	// （设计 §十 16：先判"这个对象是不是你的"，再判"你这个动作合不合规"）。
	//
	// run 的中心从 plan_id 继承。转单会拿一条 run 的结论去建工单，跨中心转单等于
	// 让 A 中心的人把 B 中心的巡检发现派成自己中心的活（工单的 dom 由锚点设备
	// 决定，见下面的 requireDomain）—— 那两张单的中心会不一致，而这张单的来源
	// 记录指向别人中心的 run。所以这里必须先拦。
	//
	// 计划取不到时不在这里报错（转单本身不读计划的字段，只在标题里用计划号；
	// 计划缺失是另一条更早就会被别的用例撞到的装配问题）。判不了中心 → 交回
	// 既有的后续校验，不新增一条 500 路径。
	if plan, perr := s.dep.Inspections.GetPlan(ctx, run.PlanID); perr == nil && plan != nil {
		if err := requireDerivedCentreVisible(sc, plan.Dom,
			ActionInspectionOrderWrite, TargetInspectionRun, uitoa(run.ID)); err != nil {
			return nil, false, err
		}
	}
	// running 的 run 还没有结论（结果是提交时一次写进来的），转单会转出一张
	// "不知道要修什么"的空单。等它终态再来。
	if run.State == mechops.InspectionRunning {
		return nil, false, conflict("inspection run %d is still running; wait for its result", runID)
	}
	bad := failedCheckResults(ParseResults(run.ResultsJSON), in.CheckCodes)
	if len(bad) == 0 {
		return nil, false, conflict("inspection run %d has no failed item to transfer", runID)
	}

	if in.ResourceID == 0 {
		return nil, false, invalid("resource_id is required: a work order cannot be created without an anchor device")
	}
	res, err := s.dep.Resources.GetResource(ctx, in.ResourceID)
	if err != nil {
		return nil, false, err
	}
	// 域校验在这一层：巡检 run 不知道自己涉及哪些 dom，工单的 dom 由设备决定。
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, false, err
	}

	level := in.LevelCode
	if level == "" {
		// 与症状转单同一裁定：解析不出级别 → P3。不猜 P1 —— 把未知道成 P1
		// 会让高优先级队列虚高，而虚高会让真正的 P1 被淹没。
		level = mechops.LevelP3
	}
	if !mechops.IsValidLevelCode(level) {
		return nil, false, invalid("invalid level_code")
	}

	order, ev := s.buildOrderFromInspectionRun(ctx, sc, run, res, bad, level, in.Note)
	// SLA 冻结：这条路径的 props 里没有 fault_started_source（巡检发现的是
	// "此刻不对"，不是"故障何时开始"），所以这里必然是 no-op。仍然调用，理由
	// 与另外四条建单路径相同：只有一处答案能回答"这张单为什么没有 sla_minutes"。
	s.stampSLAOnCreate(ctx, order)
	if err := s.dep.Orders.CreateOrder(ctx, order, ev); err != nil {
		// 并发兜底：两个请求同时过了第一层"先查"，第二个会撞 uk_order_inspection_run。
		// 此时把既有单返回，而不是把约束错误抛给调用方。
		if existing, gerr := s.dep.Orders.GetOrderByInspectionRun(ctx, runID); gerr == nil && existing != nil {
			return existing, true, nil
		}
		return nil, false, err
	}
	return order, false, nil
}

// failedCheckResults 取本次要转单的失败项。
//
// `codes` 为空表示"全部异常项"。非空时按 code 挑，但**只认确实 abnormal 的**：
// 调用方点了一个已经正常的项，不该因此建出一张单来。
func failedCheckResults(results []CheckResult, codes []string) []CheckResult {
	want := make(map[string]bool, len(codes))
	for _, c := range codes {
		if c != "" {
			want[c] = true
		}
	}
	out := make([]CheckResult, 0, len(results))
	for _, r := range results {
		// 只认 abnormal（**发现了问题**）。`failed` 是"这一项没做成"，把它转成
		// 工单等于让维修工去修一个没人确认存在的东西 —— 该做的是重跑那一项。
		if r.State != mechops.InspectionResultAbnormal {
			continue
		}
		if len(want) > 0 && !want[r.Code] {
			continue
		}
		out = append(out, r)
	}
	return out
}

// buildOrderFromInspectionRun 是逐列映射的唯一落点。
//
// 与症状转单相比，缺的三列都是**刻意的空**：
//
//	incident_id   —— 巡检不是告警
//	fa_id         —— 巡检项不指向功能体；"设备不属于活跃 FA"本就是合法状态
//	fault_family  —— 巡检发现的是"不符合期望"，不是某个故障族
//
// 所以这张单**不参与 24h 判重**（FaID 为 NULL 的单按设计不参与），它靠
// inspection_run_id 的唯一索引去重 —— 两套幂等各管一件事，互不干扰。
func (s *Service) buildOrderFromInspectionRun(
	ctx context.Context, sc Scope, run *mechops.InspectionRun, res *mechops.Resource,
	bad []CheckResult, level, note string,
) (*mechops.WorkOrder, *mechops.WorkOrderEvent) {
	codes := make([]string, 0, len(bad))
	for _, r := range bad {
		codes = append(codes, r.Code)
	}
	resourceIDs := []uint64{res.ID}
	resourceIDsJSON := marshalJSON(resourceIDs)

	// 计划号只用于标题可读性：run 行上没有 plan_code，读一次 plan。
	// 读不到就退回 run_code —— 标题难看一点，比因为一个装饰性字段让转单失败好。
	planCode := ""
	if s.dep.Inspections != nil {
		if plan, perr := s.dep.Inspections.GetPlan(ctx, run.PlanID); perr == nil && plan != nil {
			planCode = plan.PlanCode
		}
	}

	title := fmt.Sprintf("巡检失败项转单：%s", run.RunCode)
	if planCode != "" {
		title = fmt.Sprintf("巡检失败项转单：%s（%s）", planCode, run.RunCode)
	}

	props := map[string]any{
		"source":             OrderSourceInspection,
		"inspection_run_id":  run.ID,
		"inspection_run_no":  run.RunCode,
		"plan_code":          planCode,
		"failed_check_codes": codes,
	}

	eventPayload := map[string]any{
		"inspection_run_id":  run.ID,
		"inspection_run_no":  run.RunCode,
		"failed_check_codes": codes,
	}

	order := &mechops.WorkOrder{
		OrderNo: NewOrderNo(),
		Title:   title,
		// 锚点设备由调用方给，resource_ids 只有它一个：巡检一次覆盖几十台设备，
		// 而这张单只对"用户指出来的那一台"负责。把整份 scope 塞进来会让派单
		// 与成本统计按错误的分母算。
		PrimaryResourceID: res.ID,
		ResourceIDsJSON:   resourceIDsJSON,
		InspectionRunID:   uint64Ptr(run.ID),
		LevelCode:         level,
		Status:            mechops.OrderPending,
		SectionCode:       res.SectionCode,
		SiteCode:          res.SiteCode,
		Dom:               res.Dom,
		// 故障起点留空：巡检不知道"从什么时候开始坏"。填 now 会让 MTTR 从
		// 转单时刻起算，得数永远偏小。
		ImpactScopeJSON: resourceIDsJSON,
		AttachmentsJSON: "[]",
		PropsJSON:       marshalJSON(props),
		ReviewJSON:      "{}",
	}

	evNote := note
	if evNote == "" {
		evNote = fmt.Sprintf("巡检失败项转单（%s，%d 项异常）", run.RunCode, len(bad))
	}
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: mechops.OrderPending,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(eventPayload),
		Note:        evNote,
	}
	return order, ev
}
