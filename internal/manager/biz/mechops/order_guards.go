package mechops

// ---------------------------------------------------------------------------
// T-29 判重 + 关单门禁（FR-106 的 24h 防重 + 关单质量门）
//
// 这个文件里有两组东西，它们的共同点是**都是门禁**：一组挡在"建单"前（判重），
// 一组挡在"关单"前（处置措施 / 三问标注；P1-P2 复盘曾经是第三道，已按说明书
// FR-405 降级为"关闭后 24h 内"，见 checkCloseGates 的说明）。分开写会让
// "force 只放宽判重、不放宽关单"这条最容易写错的边界散在两个文件里。
//
// 三条口径写在这里，改之前先读：
//
//  1. **判重键 = (fa_id, fault_family)**，不落成数据库唯一键。24h 是**滑动**
//     的，唯一索引只能表达静态唯一；若加 `order_dedupe_key UNIQUE`，一次关闭后
//     重开就会撞键，用户被迫改 key —— 于是又出现"改 key 就绕过"的旁路。现有
//     DedupeKey（告警侧）是"同一现象一条告警"的身份，工单是**动作**，动作可以
//     重复发生，两者语义不同（硬约束：DedupeKey 不动）。
//
//  2. **占位集合的权威有两个落点，且必须是同一口径**：
//     SQL 侧 = store/order.go 的 `LiveSince` 谓词（判重查询用它）；
//     Go 侧 = 本文件的 `orderOccupiesDedupeSlot`（候选集 ≤20 行的最终判定，
//     还要叠加"建议单不占位"）。
//     两处必须一起改 —— 只改一处会出现"预检说没有、提交说 409"的错位
//     （那正是 T-26 的注释在防的事）。
//
//  3. **force 只放宽判重**。关单门禁一律不放宽：半年后有人问"为什么同一故障
//     有两张单"，答案在库里；但"为什么这张单没写处置措施就关了"没有答案。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// OrderDedupeCooldown 是工单判重/预检共用的时间窗常量（全仓唯一 24h 定义）。
//
// 语义（2026-12-16 PRD-001 严格验收 S-01 修正后）：
//
//	pending/assigned/processing/escalated/resolved  永占位，**不看时间**
//	cancelled / closed / unknown                   永不占位（闭环即让位）
//
// PRD FR-401 原文：「同 FA + 同故障族 24 小时内未闭环 → 409」。只有**未闭环**
// 的在途单才占判重位；已 closed 的单不再拦截新的报修/建单（返修同故障重新开单
// 是真实场景，不应被旧单挡住）。OrderDedupeCooldown 仍保留给报修预检的
// "24h 内在途单提示"窗口（store CreatedAfter），不再参与判重占位判定。
const OrderDedupeCooldown = 24 * time.Hour

// dedupeCandidateLimit 是判重候选集的取数上限。
//
// 20 与列表页默认页大小一致。截断在这里**不影响结论**：判重只关心"有没有"，
// 不看全部命中（多对一时 409 只带最新的一张 + related_count）。
const dedupeCandidateLimit = 20

// resourceDedupeCandidateLimit 是"同设备同来源类型"门禁的候选集上限（r44 / P2-11）。
//
// 50 而不是 20：这条门禁不只看"有没有"，还要把命中的在途单**列表**给前端
// （`#8` 上就有 29 张），取 20 条会让 related_count 与列表对不上。仍然有上限：
// 一台设备的全部在途单不该被无界地拉进内存。
const resourceDedupeCandidateLimit = 50

// conflictOrdersPreviewLimit 是 409 details 里 `existing_orders` 的条数上限
// （r44 / W-3）。全量命中数由 `related_count` 表达。
const conflictOrdersPreviewLimit = 10

// MinDedupeBypassReasonRunes 是 force=true 时理由的最小长度（字符数）。
//
// 4 个字符不是"能写清"的保证，而是"必须真的写点什么"的下限：一个字的理由
// 等于没有理由，而这条记录的全部意义是半年后能回答"为什么同一故障有两张单"。
const MinDedupeBypassReasonRunes = 4

// 关单门禁的 blocker 取值。它们进 409 的 `details.blockers`，是**对外契约**
// （前端按 primary 决定弹哪个表单），不要改名。
//
// 这里曾经还有一个 `CloseBlockerReview = "review_missing"`（P1/P2 未复盘）。
// 按说明书 FR-405「关闭后 24 小时内复盘」，复盘不是关单前置，该取值已随门禁
// 一起删除 —— 摘了门禁却留着对外字符串，会让前端以为还能收到它。
const (
	// CloseBlockerResolution：未填处置措施（工单自身的一列，零依赖）。
	CloseBlockerResolution = "resolution_missing"
	// CloseBlockerLabel：未打关单三问（T-21，需读 mechops_alert_labels）。
	CloseBlockerLabel = "label_missing"
	// CloseBlockerEmergencyUnreplaced：领了「仅应急」的替代件还没换回（T-37）。
	//
	// 它是三道门禁里**唯一不能靠改表单解决**的一条：其余两条填几行字就过了，
	// 这一条要人真的走到设备旁把件换回原型号。所以它在 TransitionOrder 里
	// 单独判定、单独报错（不走 checkCloseGates 的 blockers 集合）—— 设计 §9
	// R-2 明确要求"不改 CloseGateError 结构"。
	CloseBlockerEmergencyUnreplaced = "emergency_unreplaced"
)

// ErrEmergencyUnreplaced 是"应急替代件未换回，不允许关单"的哨兵。
//
// 它与 errs.ErrConflict 一起被 Is 命中（同 labelRequiredError 的双 %w 手法），
// 所以 mapError 里这条分支**必须排在 errs.ErrConflict 之前**，否则前端只看到
// mechops.conflict，无法把它与"非法流转"分开。
var ErrEmergencyUnreplaced = errors.New("mechops.emergency_unreplaced")

// EmergencyUnreplacedDetail 是 409 body 的 details 段。
//
// 带逐条待换回事实而不是只报一个数量：用户要知道"哪一次领用的哪个件、什么时候
// 该换回、是不是已经逾期"，而一条汇总数字回答不了其中任何一个。
type EmergencyUnreplacedDetail struct {
	Lines   []UnreplacedEmergency `json:"lines"`
	Actions []ErrorAction         `json:"actions"`
}

// EmergencyUnreplacedError 是 R-36-4「未换回不允许关单」的 409。
//
// 为什么不用 CloseGateError 承载它：那个结构体的 Primary 是两条记录类 blocker
// 之一，而这一条是**实物欠账**，它的 details 形状也不同（逐条流水 + 换回入口）。
// 硬塞进 CloseGateError 会让两个不同的 payload 共用一个类型，前端只能靠
// primary 的值去猜要不要读 lines。
type EmergencyUnreplacedError struct {
	OrderID uint64
	Lines   []UnreplacedEmergency
}

// Error 输出"哪张单、欠哪几个件、各几个、什么时候该还"。
func (e *EmergencyUnreplacedError) Error() string {
	if e == nil {
		return ErrEmergencyUnreplaced.Error()
	}
	parts := make([]string, 0, len(e.Lines))
	for _, l := range e.Lines {
		ref := l.PartCode
		if ref == "" {
			ref = fmt.Sprintf("#%d", l.PartID)
		}
		state := "应于 " + l.DueAt.Format("2006-01-02") + " 前换回"
		if l.Overdue {
			state += "（已逾期）"
		}
		parts = append(parts, fmt.Sprintf("%s × %d（%s）", ref, l.Qty, state))
	}
	return fmt.Sprintf("%s: work order %d 有 %d 条「仅应急」替代领用还没换回：%s。"+
		"下一步：换回原型号后调用 POST /v1/mechops/stock-movements/{id}/replace-back 登记，然后再关单",
		ErrEmergencyUnreplaced.Error(), e.OrderID, len(e.Lines), strings.Join(parts, "、"))
}

// Is 同时命中 ErrEmergencyUnreplaced（可区分 code）与 errs.ErrConflict（409 兜底）。
func (e *EmergencyUnreplacedError) Is(target error) bool {
	return target == ErrEmergencyUnreplaced || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段（逐条事实 + 换回入口）。
func (e *EmergencyUnreplacedError) ErrorDetail() any {
	detail := EmergencyUnreplacedDetail{Lines: e.Lines}
	if len(e.Lines) > 0 {
		detail.Actions = []ErrorAction{{
			Action: "mark_replaced_back",
			Label:  "登记某条应急替代已换回原型号",
			Method: "POST",
			Path:   "/v1/mechops/stock-movements/" + strconv.FormatUint(e.Lines[0].MovementID, 10) + "/replace-back",
		}}
	}
	return detail
}

// orderDedupeWindowStart 是判重/预检窗口的唯一起点实现（24h 滑动窗口）。
//
// T-26 的预检提示（report_uc.go 的 existingOpenOrdersFor）使用它作为
// CreatedAfter；时间基准是 time.Now()（进程本地）—— go-sql-driver 按 DSN 的
// loc 归一化写入与参数，**写读两侧一致，所以本地 / UTC 传参等价**（设计 §12.4）。
func orderDedupeWindowStart(now time.Time) time.Time {
	return now.Add(-OrderDedupeCooldown)
}

// orderOccupiesDedupeSlot 判断一张既有单是否占据判重位。
//
// **口径隔离在这一个函数里**：PRD FR-401「同 FA + 同故障族 24 小时内未闭环 →
// 409」—— 只有未闭环状态占位。状态判定复用 report_uc.go 的 isOpenOrderStatus
// （一次定义）；closed / cancelled / 未知状态一律不占位（2026-12-16 S-01）。
// 建议单不占位由调用方叠加，见 isSuggestionOrder。
func orderOccupiesDedupeSlot(o *mechops.WorkOrder, _ time.Time) bool {
	if o == nil {
		return false
	}
	// pending / assigned / processing / escalated / resolved 永占位；
	// closed（已闭环）、cancelled 与未知状态不占位。
	return isOpenOrderStatus(o.Status)
}

// isSuggestionOrder 判断一张单是不是"系统建议单"。
//
// 本期**没有任何代码生产**这种单（S-13 明令不自动建单，T-31 的复盘候选是第一
// 个潜在生产者）。规则先落、测试先立，是为了 T-31 上线时不需要回来改判重 ——
// 改判重等于改一版已经跑通的 409 语义。
//
// 为什么用 props_json.source 而不是加一列：source 已是本域既定来源标记
// （field_report / ledger_check 在库里跑了两个版本）。**解析必须在 Go 侧**：
// TEXT 列没有索引，`LIKE '%"system_suggestion"%'` 既慢又会误匹配（同
// field_scope.go 拒绝用 JSON 匹配 resource_ids_json 的理由）。
func isSuggestionOrder(o *mechops.WorkOrder) bool {
	if o == nil || strings.TrimSpace(o.PropsJSON) == "" {
		return false
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(o.PropsJSON), &props); err != nil {
		// 坏 JSON 不做推断：当成普通单（占位）。反过来会让"删掉 props 里的
		// source"成为绕过判重的旁路。
		return false
	}
	src, _ := props["source"].(string)
	return strings.TrimSpace(src) == OrderSourceSystemSuggestion
}

// 工单来源的闭集（props_json.source）。
//
// T-29 把它补成全集：alert（告警单）/ symptom（症状转单）/
// field_report（现场报修，T-26）/ ledger_check（台账整改）/
// system_suggestion（系统建议单，**本期无生产者**）。
const (
	OrderSourceAlert            = "alert"
	OrderSourceSymptom          = "symptom"
	OrderSourceFieldReport      = "field_report"
	OrderSourceLedgerCheck      = "ledger_check"
	OrderSourceSystemSuggestion = "system_suggestion"
	// OrderSourceInspection：巡检失败项转单（T-35）。与其它来源并列，但它
	// **不写 fault_started_source**：巡检发现的是"此刻不对"，不是"故障从
	// 什么时候开始"——现场报修（field_report）同理。缺这个键的后果是 SLA
	// 派生落到 unknown/source_missing，那是正确结果，不是缺陷。
	OrderSourceInspection = "inspection"
)

// 故障起点的来源（props_json.fault_started_source）。
//
// 只有两个取值，对应两条各自有源头事件的写入口：
//
//	symptom   症状转单 → symptom.first_fired_at
//	incident  告警建单 → incident.first_fired_at
//
// 为什么告警单取"告警首发"而不是"建单时刻"：**截至 T-29**，本仓唯一的告警
// 建单入口是 `web/src/pages/mechops/Orders.tsx` 的手工表单（值班员手填
// incident_id），两者之差是**人工响应时延**（几分钟到几小时，P3 可能挂一夜）。
// 用建单时刻会低估 MTTR，而"以为恢复得比实际快"是最不该错的方向。
//
// 消费方：这两个取值的 fact 都已被 `TransitionOrder` 在 resolved 边上用来算
// `downtime_minutes`；T-30 的 SLA 派生按同一基线取，不另算。
//
// 手工单**不写这个键**，且两条路径的写法并不相同：
//
//	现场报修（report_uc）会写 fault_started_at = time.Now().UTC()
//	台账整改（ledger_uc）根本不写 fault_started_at
//
// 也就是说这个键缺失、或存在但基准不同，都不能当作可靠的故障起点：
// **T-30 不得据此计算 SLA**，跨类型汇总 MTTR 时更要先对齐基准。
//
// 告警建单里**调用方显式传 `fault_started_at`** 的路径同样**不写这个键**：
// 那个值的来源不可考（现场口述 / 上级工单 / 外部系统都可能），标成 "incident"
// 会让 SLA 归因归错源。语义已经闭合 —— **有键 = 来源可考，无键 = 来源不可考**。
// ⚠️ **不要加 `"caller"` 这类第三个取值**（曾经考虑过，已否决）：多一个取值就是
// 多一条分支 + 多一组组合测试，而它只服务一个罕见路径；"无键"已经表达了同一件事。
//
// ⚠️ 已知的基准差（不是本任务引入，也不要在这里顺手"修"）：现场报修写的是
// **UTC**，而告警单的 `incident.first_fired_at` 是**进程本地时区**（evaluator
// 用 time.Now() 写入）。两者相差一个时区偏移（部署在 UTC+8 时是 8 小时）。
// 影响面：手工单与告警单一旦放进同一列 `downtime_minutes` 做平均/对比，会得出
// "现场报修恢复得快 8 小时"这类荒谬结论。统一时间基准属**独立任务**（不在
// T-29）；改 report_uc 的 UTC 写法会让存量与新数据混两个基准，比现在更糟。
//
// 存量单同样没有这个键：缺键 = "没有可靠的故障起点"，不补、不猜、不写
// `"unknown"`（多一个取值就多一条分支，而它不携带任何信息）。
const (
	// FaultStartedSourceSymptom：症状转单。消费方 = TransitionOrder 的
	// downtime_minutes（已消费）与 T-30 的 SLA 派生（同一基线）。
	FaultStartedSourceSymptom = "symptom"
	// FaultStartedSourceIncident：告警建单。消费方同上。
	FaultStartedSourceIncident = "incident"
)

// DedupeBypass 是"显式绕过判重"的入参。
//
// 无出口的硬拒绝在两种真实现场会把用户卡死：① 既有单其实是误报、但状态还没人
// 改（P3 单没人管，挂三天）；② 换班 / 跨班组需要各自一张单留痕。所以 force 是
// 常设出口，但**必须留痕**（理由进事件 payload，见 order_guards 的调用方）。
type DedupeBypass struct {
	Force  bool
	Reason string
}

// validate 是"force 必须带理由"的唯一实现。
//
// 即使本次没有命中判重也会校验：这是审计问题，不是便利问题 —— 一个"我按了
// force 但其实没绕过"的请求不该静默变成普通请求，否则用户以为自己绕过了。
func (b DedupeBypass) validate() error {
	if !b.Force {
		return nil
	}
	if utf8.RuneCountInString(strings.TrimSpace(b.Reason)) < MinDedupeBypassReasonRunes {
		return invalid(
			"force requires dedupe_bypass_reason with at least %d characters",
			MinDedupeBypassReasonRunes)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 判重的错误形状
// ---------------------------------------------------------------------------

// ErrOrderDuplicate 是 T-29 判重的哨兵。
//
// 载体会同时 Is(errs.ErrConflict)（兜底 409，防漏配变 500）。这与
// labelRequiredError 的双 %w 是同一个坑：mapError 是顺序 switch，**这条分支
// 必须排在 errs.ErrConflict 之前**，否则前端永远只看到 mechops.conflict，
// 无法把"已有单在途（可以 force 重建）"与"非法流转"分开。
var ErrOrderDuplicate = errors.New("mechops.order_duplicate")

// ErrResolutionRequired 是关单缺处置措施的哨兵（T-29 新增）。
var ErrResolutionRequired = errors.New("mechops.resolution_required")

// OrderDedupeKey 是判重键的可读形式（只用于错误文本与事件 payload）。
type OrderDedupeKey struct {
	FaID        uint64
	FaultFamily string
}

// OrderAssignerView 是 409 里的责任人投影，**恰好两个键：id / team**。
//
// 曾经想加 `name`："自领是当前唯一的指派路径"，所以 assignee_id 就等于
// 操作人，从 assigned 事件里取 actor_name 不会错。**但 T-32 引入代派之后这个
// 推断会一本正经地显示派单人**——错得很自然，没人会怀疑。工单表里没有姓名
// 列，姓名属于 IAM；这里给 id，由前端用自己的用户字典渲染。
//
// 未指派时整个 `assignee` 是 null（不是 {id:0,team:""}）：0 不是合法用户 id，
// 前端要能一眼区分"还没派"与"派给了某人"。
type OrderAssignerView struct {
	ID   uint64 `json:"id"`
	Team string `json:"team"`
}

// OrderConflictView 是 409 里"既有单"的投影。
//
// 只给"当前该跟进的那张"（id DESC 最新一张）+ related_count，不放 N 张的完整
// 列表：响应体膨胀，前端也用不上。
type OrderConflictView struct {
	ID        uint64    `json:"id"`
	OrderNo   string    `json:"order_no"`
	Status    string    `json:"status"`
	LevelCode string    `json:"level_code"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	// Assignee **不带 omitempty**：未指派时要序列化成 `"assignee":null`，
	// 而不是"这个键不存在"。前端的判据是"null = 还没派"，缺键会被读成
	// "后端这个版本没有这个字段"。
	Assignee *OrderAssignerView `json:"assignee"`
}

// OrderConflictDetail 是 `mechops.order_duplicate` 的 `details` 段。
//
// AcceptForce 是给前端的显式提示：这个 409 **可以**带 force + 理由重建，
// 而 mechops.conflict 的 409 不行。不要把两者按状态码统一处理。
type OrderConflictDetail struct {
	ExistingOrder OrderConflictView `json:"existing_order"`
	RelatedCount  int               `json:"related_count"`
	AcceptForce   bool              `json:"accept_force"`
	// ExistingOrders 是"命中的在途单"清单（r44 / P2-11 / W-3）：最新在前，
	// 最多 conflictOrdersPreviewLimit（10）条，`related_count` 仍是**全量**命中数。
	//
	// 为什么不给全量：`#8` 那台设备上攒了 29 张在途单，29 个对象塞进 409 body 会
	// 把响应从几百字节推到十几 KB，而前端要表达的信息只是"共 29 张，最新 10 张
	// 是这些"。**永远不是 null**（空数组），旧客户端忽略这个键即可兼容。
	ExistingOrders []OrderConflictView `json:"existing_orders"`
}

// CloseGateDetail 是关单门禁 409 的 `details` 段。
//
// 主错误只一个（`code` 对应 primary），但 blocker 全集一起给：用户在同一屏里
// 能看到"还差哪几件事"，而不是补一件、提交、再发现还要补第二件。
type CloseGateDetail struct {
	Blockers []string `json:"blockers"`
	Primary  string   `json:"primary"`
}

// OrderConflictError 是判重命中时抛出的 409。
//
// 为什么是自定义类型而不是 fmt.Errorf("%w: %w: ...")：409 的 body 要带
// `details`（既有单 id/状态/责任人），那需要结构化载体；`ErrorDetail()`
// 由 server 的 writeErr 用 errors.As 取（只增字段，旧客户端忽略即兼容）。
type OrderConflictError struct {
	Key      OrderDedupeKey
	Existing *mechops.WorkOrder
	// RelatedCount 是命中的既有单总数（响应只带最新一张 + 这个数）。
	RelatedCount int
	// RelatedOrders 是全部命中的在途单（r44 / P2-11），`ErrorDetail` 里按 id DESC
	// 截前 conflictOrdersPreviewLimit 条给 `existing_orders`。留空 = 只有
	// `Existing` 那一张（老的 `(fa_id, fault_family)` 门禁不填这个字段，
	// 它的 details 里 existing_orders 就只有 1 条）。
	RelatedOrders []*mechops.WorkOrder
}

// Error 把"哪张单、什么状态、谁在跟"写进文本 —— 日志里能定位，别让人去查库。
//
// 前缀带哨兵 slug（`mechops.order_duplicate:`）：与 T-21 的
// `errs.ErrConflict: mechops.label_required: ...` 同形，排障时从一行日志就能
// 认出是哪条业务规则，不需要去猜动词。
func (e *OrderConflictError) Error() string {
	if e == nil || e.Existing == nil {
		return ErrOrderDuplicate.Error()
	}
	// 日志里也只写 id / team，不写姓名：日志与 409 载荷用同一套事实，
	// 免得"日志里看着对、界面里显示错"。
	owner := "未指派"
	if e.Existing.AssigneeID != nil {
		owner = fmt.Sprintf("assignee #%d", *e.Existing.AssigneeID)
		if e.Existing.AssigneeTeam != "" {
			owner += " (" + e.Existing.AssigneeTeam + ")"
		}
	}
	// r44：「同设备同来源类型」门禁不看 FA（Key.FaID 恒为 0）。写成
	// `fa 0 / camera` 会让排障的人以为「0 号功能体」，所以这种情况显式写
	// device-level —— 日志里必须能一眼看出是哪条门禁拦的。
	scope := fmt.Sprintf("fa %d / %s", e.Key.FaID, e.Key.FaultFamily)
	if e.Key.FaID == 0 {
		scope = fmt.Sprintf("device-level / %s", e.Key.FaultFamily)
	}
	return fmt.Sprintf(
		"%s: work order %d (%s, %s, %s) is already in flight for %s; %d related order(s)",
		ErrOrderDuplicate.Error(),
		e.Existing.ID, e.Existing.OrderNo, e.Existing.Status, owner,
		scope, e.RelatedCount)
}

// Is 让 errors.Is 同时命中 ErrOrderDuplicate（给可区分的错误码）与
// errs.ErrConflict（给 409 状态码的兜底）。
func (e *OrderConflictError) Is(target error) bool {
	switch target {
	case ErrOrderDuplicate, errs.ErrConflict:
		return true
	}
	return false
}

// ErrorDetail 返回 409 body 的 `details` 段。
func (e *OrderConflictError) ErrorDetail() any {
	detail := OrderConflictDetail{
		RelatedCount:   e.RelatedCount,
		AcceptForce:    true,
		ExistingOrders: []OrderConflictView{},
	}
	if e.Existing != nil {
		detail.ExistingOrder = orderConflictView(e.Existing)
	}
	// 命中清单：RelatedOrders（按 id DESC，截 conflictOrdersPreviewLimit 条）。
	// 没填 RelatedOrders 的老门禁（(fa_id, fault_family)）退化成"就一张"
	// —— 那是它的事实，不是缺省。
	if len(e.RelatedOrders) > 0 {
		rows := make([]*mechops.WorkOrder, 0, len(e.RelatedOrders))
		for _, o := range e.RelatedOrders {
			if o != nil {
				rows = append(rows, o)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].ID > rows[j].ID })
		if len(rows) > conflictOrdersPreviewLimit {
			rows = rows[:conflictOrdersPreviewLimit]
		}
		for _, o := range rows {
			detail.ExistingOrders = append(detail.ExistingOrders, orderConflictView(o))
		}
	} else if e.Existing != nil {
		detail.ExistingOrders = append(detail.ExistingOrders, detail.ExistingOrder)
	}
	return detail
}

// orderConflictView 是"既有单 → 409 视图"的唯一投影（r44：两个字段复用同一
// 份实现，免得 existing_order 与 existing_orders[] 有一天长得不一样）。
func orderConflictView(o *mechops.WorkOrder) OrderConflictView {
	view := OrderConflictView{
		ID:        o.ID,
		OrderNo:   o.OrderNo,
		Status:    o.Status,
		LevelCode: o.LevelCode,
		Title:     o.Title,
		CreatedAt: o.CreatedAt,
	}
	if o.AssigneeID != nil {
		view.Assignee = &OrderAssignerView{ID: *o.AssigneeID, Team: o.AssigneeTeam}
	}
	return view
}

// CloseGateError 是关单门禁的 409（两种 blocker 共用）。
//
// `Is` 按 primary 映射到两个哨兵：resolution → ErrResolutionRequired、
// label → ErrLabelRequired（T-21 既有）。两者都 Is errs.ErrConflict，所以
// mapError 漏配也只会退化成 409 而不是 500。
//
// 第三种 blocker（`review_missing`，P1/P2 未复盘）已随说明书 FR-405 的
// 「关闭后 24h 内复盘」摘除（见 checkCloseGates）。`default` 分支保留为**未知
// primary 的兜底**：新的记录类门禁忘了在 Error() 里补 case 时，仍然拿到一个
// 带 conflict slug 的 409，而不是空串。
type CloseGateError struct {
	OrderID    uint64
	IncidentID uint64
	Primary    string
	Blockers   []string
}

// Error 的文本必须能定位到"哪张单、差什么"—— 既有 T-21 用例断言错误文本里
// 同时出现工单 id、incident id 与**哨兵 slug**（前端/排障靠它认出业务规则），
// 这里保持同形：`<slug>: work order ... (blockers=...)`。
func (e *CloseGateError) Error() string {
	switch e.Primary {
	case CloseBlockerResolution:
		return fmt.Sprintf(
			"%s: work order %d cannot be closed: 处置措施（resolution）未填写 (blockers=%s)",
			ErrResolutionRequired.Error(), e.OrderID, strings.Join(e.Blockers, ","))
	case CloseBlockerLabel:
		return fmt.Sprintf(
			"%s: work order %d requires an alert label on incident %d before closing (blockers=%s)",
			ErrLabelRequired.Error(), e.OrderID, e.IncidentID, strings.Join(e.Blockers, ","))
	default:
		return fmt.Sprintf(
			"%s: work order %d cannot be closed: unknown close-gate blocker %q (blockers=%s)",
			errs.ErrConflict.Error(), e.OrderID, e.Primary, strings.Join(e.Blockers, ","))
	}
}

// Is 把 primary 映射到哨兵。
func (e *CloseGateError) Is(target error) bool {
	switch target {
	case errs.ErrConflict:
		return true
	case ErrResolutionRequired:
		return e.Primary == CloseBlockerResolution
	case ErrLabelRequired:
		return e.Primary == CloseBlockerLabel
	}
	return false
}

// ErrorDetail 返回 409 body 的 `details` 段（blockers 全集 + primary）。
func (e *CloseGateError) ErrorDetail() any {
	return CloseGateDetail{Blockers: e.Blockers, Primary: e.Primary}
}

// ---------------------------------------------------------------------------
// 判重
// ---------------------------------------------------------------------------

// checkOrderDedupe 是"同 FA 同族已有一张在途单"的硬门禁。
//
// 五条判据按顺序：
//  1. force 必须带理由（无论是否命中，见 DedupeBypass.validate）；
//  2. fa_id 为 0 或 fault_family 为空串 → **不参与判重**（见下）；
//  3. SQL 侧按 (fa_id, fault_family) + LiveSince 取候选（≤20 行）；
//  4. Go 侧按 orderOccupiesDedupeSlot 复判 + 排除建议单；
//  5. 命中且未 force → OrderConflictError（取 id 最大的一张）。
//
// **不按 primary_resource_id 兜底**：那会把"同一台设备的两个不同故障"判成
// 重复，而现场报修里最常见的正是"这台还有别的问题"（R-04 原文）。没有 FA 的
// 工序单与设备级告警之间本就不存在"同一设施"的关系。
//
// 返回值：`(nil, nil)` = 没命中；`(nil, *OrderConflictError)` = 命中且被拦；
// `(既有单, nil)` = 命中但调用方带了 force（调用方据此把 duplicate_of 写进
// 创建事件的 payload —— 半年后要靠它回答"为什么同一故障有两张单"）。
func (s *Service) checkOrderDedupe(ctx context.Context, sc Scope, faID uint64, family string, bypass DedupeBypass) (*mechops.WorkOrder, error) {
	if err := bypass.validate(); err != nil {
		return nil, err
	}
	if faID == 0 || strings.TrimSpace(family) == "" {
		return nil, nil
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	now := time.Now()
	since := orderDedupeWindowStart(now)
	candidates, total, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
		Page:        Page{Page: 1, PageSize: dedupeCandidateLimit},
		FaID:        faID,
		FaultFamily: family,
		LiveSince:   &since,
	})
	if err != nil {
		return nil, err
	}
	hits := make([]*mechops.WorkOrder, 0, len(candidates))
	for _, o := range candidates {
		if !orderOccupiesDedupeSlot(o, now) {
			continue
		}
		if isSuggestionOrder(o) {
			// 建议单不占判重位：机器猜出来的单不该把"人真正要建的单"挡在
			// 409 外面（§四.2）。
			continue
		}
		hits = append(hits, o)
	}
	if len(hits) == 0 {
		return nil, nil
	}
	latest := hits[0]
	for _, o := range hits[1:] {
		if o.ID > latest.ID {
			latest = o
		}
	}
	if bypass.Force {
		// force 在这一行之外什么都不做：三关单门禁不看它。
		return latest, nil
	}
	related := len(hits)
	if total > int64(related) {
		related = int(total)
	}
	return nil, &OrderConflictError{
		Key:          OrderDedupeKey{FaID: faID, FaultFamily: family},
		Existing:     latest,
		RelatedCount: related,
	}
}

// ---------------------------------------------------------------------------
// r44 / P2-11（D-8 / D-r44-1）：同设备 + 同来源类型在途单门禁
// ---------------------------------------------------------------------------

// OrderKind 是"同设备同来源类型"的判重键（r44 / P2-11 / Q-6）。
//
// 为什么"类型"不是 `fault_family`：存量 28 张重复单全部来自 **H5 现场报修**，
// 那条路径的工单 `fault_family` 为空、类型写在 `props.fault_type`（闭集
// FieldFaultTypes，空串是合法取值）。所以"类型"必须定义成**工单自身可读的**
// `(source, type)` 二元组：
//
//	orderKind(o) = ( props.source ,  props.fault_type ≠ "" ? props.fault_type : o.fault_family )
//
// 于是同设备 + 同类型在 PC（alert / symptom / inspection）与 H5（field_report）
// 两条入口是**同一个函数**，而"这台还有别的问题"（不同故障类型）不会被误判成
// 重复 —— 那正是 PRD D-8 选项 B 的误伤，验收里有一条专门守它。
type OrderKind struct {
	Source string
	Type   string
}

// orderKindOf 读出一张工单的 (source, type)。
//
// 解析方式与 isSuggestionOrder 逐字同源（解 props_json，**坏 JSON 不推断**）：
// 坏 JSON 当成"没有 source / 没有 fault_type"的普通单 —— 反过来（当成可旁路）
// 会让"删掉 props 里的 source"成为绕过判重的旁路。
//
// 两个字段都 TrimSpace：props 是自由 JSON，一个尾随空格不该让两台设备的单
// 看起来"不是同一个类型"。
func orderKindOf(o *mechops.WorkOrder) OrderKind {
	if o == nil {
		return OrderKind{}
	}
	kind := OrderKind{Type: strings.TrimSpace(o.FaultFamily)}
	if strings.TrimSpace(o.PropsJSON) != "" {
		var props map[string]any
		if err := json.Unmarshal([]byte(o.PropsJSON), &props); err == nil {
			if src, ok := props["source"].(string); ok {
				kind.Source = strings.TrimSpace(src)
			}
			// fault_type 只认字符串；其它类型（数字/对象）当没写。
			if ft, ok := props["fault_type"].(string); ok && strings.TrimSpace(ft) != "" {
				kind.Type = strings.TrimSpace(ft)
			}
		}
	}
	return kind
}

// checkResourceOrderDedupe 是"同设备 + 同来源类型已有在途单"的硬门禁
// （r44 / P2-11）。
//
// 与 checkOrderDedupe 的分工（D-r44-1）：那条的键是 `(fa_id, fault_family)` +
// 24h，是 FR-401 的原文口径，**本轮一个字不动**。它在两种情况下**判不了**：
// `fa_id == 0`（设备还没建模进功能体）或 `fault_family == ""`（现场报修就是
// 这种，类型在 props.fault_type）；而 H5 现场报修更是根本没走那条门禁。这条补
// 的就是那个空间。
//
// 该门禁**不设 24h 窗**：在途即在拦。24h 滑窗正是 `#8` 攒到 29 张的方式
// （每天可再建一张），而"还在途"这件事与时间无关。
//
// 五条判据（与 checkOrderDedupe 同构，便于对照）：
//
//  1. force 必须带理由（无论是否命中，见 DedupeBypass.validate）；
//  2. resourceID == 0 → 不参与判重；
//  3. SQL 侧按 primary_resource_id 取候选（≤ resourceDedupeCandidateLimit 行）；
//  4. Go 侧复判：未闭环（isOpenOrderStatus）+ 排除建议单 + orderKind 相等；
//  5. 命中且未 force → OrderConflictError（RelatedOrders 给出清单）。
//
// 返回值语义与 checkOrderDedupe 一致：`(nil, nil)` 没命中；`(nil, err)` 被拦；
// `(既有单, nil)` 命中但带 force（调用方据此把 duplicate_of 写进事件 payload）。
func (s *Service) checkResourceOrderDedupe(ctx context.Context, resourceID uint64, kind OrderKind, bypass DedupeBypass) (*mechops.WorkOrder, error) {
	if err := bypass.validate(); err != nil {
		return nil, err
	}
	if resourceID == 0 {
		return nil, nil
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	candidates, total, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
		Page:               Page{Page: 1, PageSize: resourceDedupeCandidateLimit},
		PrimaryResourceIDs: []uint64{resourceID},
	})
	if err != nil {
		return nil, err
	}
	hits := make([]*mechops.WorkOrder, 0, len(candidates))
	for _, o := range candidates {
		if o == nil || !isOpenOrderStatus(o.Status) {
			continue
		}
		if isSuggestionOrder(o) {
			// 建议单不占判重位（与 checkOrderDedupe 同一口径）：机器猜出来的单
			// 不该把"人真正要建的单"挡在 409 外面。
			continue
		}
		if orderKindOf(o) != kind {
			// 不同来源 / 不同类型 = "这台还有别的问题"（D-8 选项 A）。
			continue
		}
		hits = append(hits, o)
	}
	if len(hits) == 0 {
		return nil, nil
	}
	latest := hits[0]
	for _, o := range hits[1:] {
		if o.ID > latest.ID {
			latest = o
		}
	}
	if bypass.Force {
		return latest, nil
	}
	// related_count 是"命中数"，不是"这台设备上的单总数"：候选集被截断时
	// （取满 50 条）我们只知道下界，用仓库给的总数兜一个更保守的上界。
	related := len(hits)
	if len(candidates) >= resourceDedupeCandidateLimit && total > int64(related) {
		related = int(total)
	}
	return nil, &OrderConflictError{
		// Key.FaID 保持 0：这条门禁不看 FA，填一个猜出来的 fa_id 会让日志说谎。
		Key:           OrderDedupeKey{FaultFamily: kind.Type},
		Existing:      latest,
		RelatedCount:  related,
		RelatedOrders: hits,
	}
}

// ---------------------------------------------------------------------------
// 关单门禁（两道记录类 + 一道实物类，后者不在这里）
// ---------------------------------------------------------------------------

// OrderResolutionMaxRunes 是处置措施的字符上限（MySQL VARCHAR(1024) 计字符不计
// 字节，用 rune 数校验；用 len() 会把 342 个中文字符判成超长）。
const OrderResolutionMaxRunes = 1024

// checkCloseGates 是 resolved→closed 边上的**两道**门禁，**一次收集、按序报第一个**。
//
// 顺序（Q-5 裁定，设计 §6.2）：
//
//  1. resolution_missing —— 未填处置措施（工单自身的一列，**零依赖**）
//  2. label_missing      —— 三问标注缺失（T-21，需读 mechops_alert_labels）
//
// 三条理由：
//   - 两条都是**全量**条件（P3 也要），没有分级档，所以 P1/P2 用户不必来回
//     两趟；
//   - 按**依赖成本**排：resolution 不依赖任何端口，label 要读表（端口漏装配
//     → 501）。先报零依赖的那条，装配缺陷就不会伪装成"你没写处置措施"；
//   - 语义递进：先要求"活干完了没有"（事实），再要求"判断记录下来了没有"
//     （评价）。用户在同一屏里改一处就能过一关。
//
// 为什么这里**没有** review_missing（PRD-001 FR-405，裁决①）：
//
//	说明书 FR-405 的原话是「**关闭后 24 小时内**复盘；必填根因、是否返修、
//	是否需备件；可提交知识候选；逾期计入绩效」。这句话落在 FR-405（复盘）而
//	不是 FR-401（关闭），且 FR-401 的验收原文只写「未填处置措施不能关闭」；
//	FR-405 的三条验收（逾期标记 / 知识候选需审核入库 / 复盘率可统计）全部以
//	"关单之后还能提交复盘"为前提。把关单门禁留在复盘上，等于把 FR-405 的
//	"关闭后 24h 内"变成"关闭前必须先做"，与说明书直接冲突。
//
//	代码侧本来也只需要摘这一处：SubmitReview 早已对 closed 状态放开（它注释里
//	写的就是"逾期定义就是关单后 24h，不放开则整条验收不可实现"），所以门禁
//	是**唯一**阻塞点。复盘窗口（ReviewWindow = 24h）、review_due_at 的冻结与
//	回填、review_state 四态派生、复盘率统计一个字都没动，只是从"关单前置"
//	变成"关单后 24h 内的欠账"。
//
// `force` **不参与**这里的任何判断（只放宽判重）。
func (s *Service) checkCloseGates(ctx context.Context, o *mechops.WorkOrder) error {
	if o == nil {
		return nil
	}
	blockers := make([]string, 0, 2)
	if strings.TrimSpace(o.Resolution) == "" {
		blockers = append(blockers, CloseBlockerResolution)
	}
	missing, err := s.labelMissing(ctx, o)
	if err != nil {
		// "查不了"（DB 故障 / 端口漏装配）直接上抛：把它吞成"没标注"会让运维
		// 去催用户标注，而真正要查的是 DB 或 bootstrap。
		return err
	}
	if missing {
		blockers = append(blockers, CloseBlockerLabel)
	}
	if len(blockers) == 0 {
		return nil
	}
	incidentID := uint64(0)
	if o.IncidentID != nil {
		incidentID = *o.IncidentID
	}
	return &CloseGateError{
		OrderID:    o.ID,
		IncidentID: incidentID,
		Primary:    blockers[0],
		Blockers:   blockers,
	}
}

// checkEmergencyReplaceBack 是关单的**第三道门禁**（T-37 / R-36-4）：领了
// 「仅应急」的替代件却没换回原型号，不允许关单。
//
// 为什么它不在 checkCloseGates 里（设计 §9 R-2 的裁定）：那两道是"记录是否
// 完整"，而这一道是"实物还欠着"。两者的 details 形状不同（这边要给逐条流水 +
// 换回入口），塞进 CloseGateError 会让前端靠 primary 猜 payload。
//
// 为什么它排在 checkCloseGates **之前**：另外两道填几行字就过了，这一道要人
// 走到设备旁换件（可能几小时到几天）。先报它，用户可以在安排换件的同时把处置
// 措施与三问一起填掉；反过来先报"没写处置措施"，用户改完再撞上这一道，会以为
// 系统在刁难他。
//
// **端口未装配时跳过**（不是 501）：这道门禁依赖库存在端口，而工单流转是核心
// 链路 —— 让"库存端口没接"变成"所有单关不掉"代价过大（同 Edges 端口的既定
// 做法：nil = gate skipped，生产恒装配）。查不了（DB 故障）**上抛**：吞成
// "没有待换回"会让一次 DB 抖动把全部欠账放过去（同 labelMissing 的口径）。
func (s *Service) checkEmergencyReplaceBack(ctx context.Context, o *mechops.WorkOrder) error {
	if o == nil || s.dep.SpareStock == nil {
		return nil
	}
	lines, err := s.dep.SpareStock.HasUnreplacedEmergency(ctx, o.ID)
	if err != nil {
		return fmt.Errorf("mechops: check unreplaced emergency substitutes: %w", err)
	}
	if len(lines) == 0 {
		return nil
	}
	return &EmergencyUnreplacedError{OrderID: o.ID, Lines: lines}
}
