package mechops

// ---------------------------------------------------------------------------
// T-29 症状转单（手动，一条症状 → 一张工单）
//
// 入口：`POST /v1/mechops/symptoms/{id}/orders`，权限复用 `mechops:orders:write`。
//
// 为什么不让前端自己拼 `POST /orders`：四个字段必须在服务端一次算对 ——
// fa_id / fault_family 从症状继承、resource_ids_json 取证据集合、first_fired_at
// 作故障起点、props.source=symptom。让浏览器拼要多打两次读接口，而且正确性
// 会分散在三个地方（前端、/orders、症状面板）。
//
// 关联字段用**现有的 incident_id = 症状行 id**（不新加列）：
//  1. 症状就是 alert_incidents 的一行（scope_type='fa'），落在 incident_id 的
//     定义域内（"这张单从哪条告警 / 症状来"）；
//  2. incident_id 已有索引（idx_order_incident），"这条症状转过单吗"= 一次
//     索引 range scan；改写成 props_json LIKE 会变成全表扫 + 误匹配；
//  3. **T-21 的关单标注门禁自动生效，零代码**：门禁读 GetLabel(incident_id)，
//     而 incident_id = 症状 id → 关闭症状单必须给这条症状打三问。这是 T-18
//     §8.2 想要的闭环，不需要在症状侧加任何东西。
//
// **不写回症状行**：症状的 status 归 T-18 的 Pass B/C 收敛（空症状 → resolved；
// 新证据 → reopen）。工单生命周期不能去推它 —— 一张单关掉不代表这个功能体好了，
// ReconcileSymptoms 下一拍会把没恢复的症状重开，两个状态机会互相打脸。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// SymptomOrderMaxEvidence 是转出的工单里 resource_ids_json 的设备数上限。
//
// 上限是**响应体**考虑而不是性能考虑：resource_ids_json 是 TEXT，每次列表查询
// 都会搬出来；一条症状绑 2000 条证据时那会是几十 KB × 20 行。完整证据链仍然
// 在 alert_incidents（parent_id 指向症状），不受这个上限影响。
const SymptomOrderMaxEvidence = 200

// symptomOrderEventEvidenceLimit 是创建事件 payload 里 evidence_ids 的自限。
//
// 与上面那个上限分开：payload 是审计 / 排障用的快照，100 个 id 足够定位，
// 完整集合在 resource_ids_json 里。
const symptomOrderEventEvidenceLimit = 100

// SymptomOrderInput 是 POST /symptoms/{id}/orders 的请求体。
//
// LevelCode 可覆盖症状级别（**不限制上调或下调**）：级别是调度判断，任何
// "服务端猜的规则"都会在真实现场被打回来，留给人。
// Force / BypassReason 只在"这条症状的同族已有在途单"时才有意义，语义与
// POST /orders 完全一致（≥4 字理由，留痕进创建事件）。
type SymptomOrderInput struct {
	LevelCode    string `json:"level_code"`
	Note         string `json:"note"`
	Force        bool   `json:"force"`
	BypassReason string `json:"dedupe_bypass_reason"`
}

// CreateOrderFromSymptom 把一条症状转成一张待派工单。
//
// 一条症状**能转多张**（换班交接、跨中心协同各留一张），但第二张走同一
// `checkOrderDedupe`：既有单占位 → 409 带既有单；`force` + 理由 → 建第二张并
// 留痕。**不做"症状已转单"的幂等键**：判重就是幂等层，多一层幂等键会与判重
// 打架（一个说"转过就不要再转"，一个说"force 可以再转"）。
func (s *Service) CreateOrderFromSymptom(ctx context.Context, sc Scope, symptomID uint64, in SymptomOrderInput) (*mechops.WorkOrder, error) {
	if symptomID == 0 {
		return nil, invalid("symptom id is required")
	}
	if s.dep.Symptoms == nil {
		return nil, fmt.Errorf("%w: mechops.symptoms_not_wired", errs.ErrNotWiredYet)
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	if s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: resources are not wired", errs.ErrNotWiredYet)
	}
	src, err := s.dep.Symptoms.GetSymptomForOrder(ctx, symptomID)
	if err != nil {
		return nil, err
	}
	if src == nil {
		// 端口约定：不是症状行 → ErrNotFound。这里再兜一层，避免某个实现返回
		// (nil, nil) 时在下面解引用崩掉。
		return nil, notFound("symptom")
	}
	// Q-4 裁定：只允许 status <> resolved 的症状转单。
	//
	// 已恢复的症状没有要处置的东西；而"它又坏了"这件事由 Pass C 负责 —— 会
	// reopen 成 open，再来转单。允许 resolved 转单只会让"恢复中"的症状产生空单。
	if src.Status == SymptomStatusResolved {
		return nil, conflict("symptom %d is resolved; wait for it to reopen before creating a work order", symptomID)
	}
	// FaID / FaultFamily / 锚点为空 = 数据缺口（T-18 建行时就该保证非空）。
	// 不猜、不兜底：拿不到判重键的单会绕过门禁，拿不到锚点的单建不出 dom。
	if src.FaID == 0 {
		return nil, conflict("symptom %d has no functional asset; cannot derive the work order scope", symptomID)
	}
	if src.FaultFamily == "" {
		return nil, conflict("symptom %d has no fault family; cannot dedupe the work order", symptomID)
	}
	if src.AnchorResourceID == 0 {
		return nil, conflict("symptom %d has no anchor device; cannot derive dom/section for the work order", symptomID)
	}
	res, err := s.dep.Resources.GetResource(ctx, src.AnchorResourceID)
	if err != nil {
		return nil, err
	}
	// 域校验在这一层，不在症状查询里：症状查询是"读 alert_incidents"，它不知道
	// 调用者能碰哪些域；而工单的域由锚点设备决定。
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	level := in.LevelCode
	if level == "" {
		level = src.LevelCode
	}
	if level == "" {
		// 解析不出级别 → P3（**不猜 P1**：把未知道成 P1 会让 P1 队列虚高）。
		level = mechops.LevelP3
	}
	if !mechops.IsValidLevelCode(level) {
		return nil, invalid("invalid level_code")
	}

	bypass := DedupeBypass{Force: in.Force, Reason: in.BypassReason}
	duplicateOf, err := s.checkOrderDedupe(ctx, sc, src.FaID, src.FaultFamily, bypass)
	if err != nil {
		return nil, err
	}
	duplicateID := uint64(0)
	if duplicateOf != nil {
		duplicateID = duplicateOf.ID
	}

	order := s.buildOrderFromSymptom(sc, src, res, level, in.Note, bypass, duplicateID)
	// SLA 冻结（T-30）：症状单的 props 里已有 fault_started_source=symptom，
	// 起点就是 symptom.first_fired_at，与 downtime_minutes 同源。
	s.stampSLAOnCreate(ctx, order.Order)
	if err := s.dep.Orders.CreateOrder(ctx, order.Order, order.Event); err != nil {
		return nil, err
	}
	return order.Order, nil
}

// symptomOrderBuild 把"要写的工单行"与"要写的事件"配成一对。
//
// 分成一个结构体返回是因为 CreateOrder 的端口签名要求两者同时进一个事务：
// 调用方不该有机会先写行、再决定写不写事件。
type symptomOrderBuild struct {
	Order *mechops.WorkOrder
	Event *mechops.WorkOrderEvent
}

// buildOrderFromSymptom 是逐列映射的唯一落点（设计 §5.3 的表）。
//
// 每一列的取值与理由都写在它旁边 —— 这张表是本次任务最容易被"顺手改一下"
// 的地方，而改错任何一列都会让 T-21 的标注门禁或 24h 判重静默失效。
func (s *Service) buildOrderFromSymptom(
	sc Scope, src *SymptomOrderSource, res *mechops.Resource,
	level, note string, bypass DedupeBypass, duplicateOf uint64,
) *symptomOrderBuild {
	resourceIDs := symptomOrderResourceIDs(src)
	resourceIDsJSON := marshalJSON(resourceIDs)

	title := src.Title
	if title == "" {
		faCode := src.FaCode
		if faCode == "" {
			faCode = fmt.Sprintf("fa#%d", src.FaID)
		}
		title = faCode + " · " + FaultFamilyLabel(src.FaultFamily)
	}

	props := map[string]any{
		"source":               OrderSourceSymptom,
		"symptom_id":           src.ID,
		"evidence_count":       src.EvidenceCount,
		"fault_started_source": FaultStartedSourceSymptom,
	}
	for k, v := range orderBypassPayload(bypass, duplicateOf) {
		props[k] = v
	}

	eventPayload := map[string]any{
		"symptom_id":     src.ID,
		"evidence_count": src.EvidenceCount,
		"evidence_ids":   limitIDs(resourceIDs, symptomOrderEventEvidenceLimit),
	}
	for k, v := range orderBypassPayload(bypass, duplicateOf) {
		eventPayload[k] = v
	}

	order := &mechops.WorkOrder{
		// 单号用 NewOrderNo()：同一秒两次转单（换班交接）必撞 uk_order_no。
		OrderNo:           NewOrderNo(),
		Title:             title,
		PrimaryResourceID: src.AnchorResourceID,
		ResourceIDsJSON:   resourceIDsJSON,
		// 关联字段就是它（= 症状行 id）：T-21 的标注门禁据此生效。
		IncidentID: uint64Ptr(src.ID),
		// 判重键从症状继承，write-once（UpdateOrder 的白名单里没有这两列）。
		FaID:        uint64Ptr(src.FaID),
		FaultFamily: src.FaultFamily,
		LevelCode:   level,
		// 建单即待派；assignee 留 NULL（派单是 T-32）。
		Status:      mechops.OrderPending,
		SectionCode: res.SectionCode,
		SiteCode:    res.SiteCode,
		Dom:         res.Dom,
		// 故障起点 = 症状的 first_fired_at（**不是 time.Now()**）：那是"这次
		// 故障从什么时候开始"的唯一已知事实。用 now 会让 MTTR 从转单时刻起算，
		// 挂了两天的症状转出来的单永远显示 0 分钟。
		FaultStartedAt:  timePtrNonZero(src.FirstFiredAt),
		ImpactScopeJSON: resourceIDsJSON,
		AttachmentsJSON: "[]",
		PropsJSON:       marshalJSON(props),
		ReviewJSON:      "{}",
	}

	evNote := note
	if evNote == "" {
		evNote = "症状转单"
	}
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: mechops.OrderPending,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(eventPayload),
		Note:        evNote,
	}
	return &symptomOrderBuild{Order: order, Event: ev}
}

// symptomOrderResourceIDs 是"证据设备集合 + 锚点置首"的唯一实现。
//
// 三条规则：
//   - 锚点（primary_resource_id）**置首**：它是工单的 primary_resource_id，
//     列表/详情读 resource_ids_json 时第一台就是"这张单为谁开的"。
//   - 去重 + 跳过 0（未投影的证据行不该在影响面里留一个 "0"）。
//   - 上限 SymptomOrderMaxEvidence；空集合退化为 [anchor]（症状至少有一条证据，
//     空只可能是投影积压）。
func symptomOrderResourceIDs(src *SymptomOrderSource) []uint64 {
	out := make([]uint64, 0, len(src.EvidenceResourceIDs)+1)
	seen := make(map[uint64]bool, len(src.EvidenceResourceIDs)+1)
	if src.AnchorResourceID > 0 {
		out = append(out, src.AnchorResourceID)
		seen[src.AnchorResourceID] = true
	}
	for _, id := range src.EvidenceResourceIDs {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) >= SymptomOrderMaxEvidence {
			break
		}
	}
	if len(out) == 0 && src.AnchorResourceID > 0 {
		out = append(out, src.AnchorResourceID)
	}
	return out
}

// limitIDs 截断 payload 里的 id 列表（不修改入参切片）。
func limitIDs(ids []uint64, limit int) []uint64 {
	if len(ids) <= limit {
		return ids
	}
	return ids[:limit]
}
