package mechops

// ---------------------------------------------------------------------------
// 越界拒绝：闭集原因码 + 带得动上下文的 403
//
// 这个文件回答两个问题，别把它们混起来：
//
//	① "为什么被拒" —— DenyCode（闭集 5 值）。它进 audit_logs.deny_code 列，
//	   P2-1 要靠它分组数出"哪类越界最多"。
//	② "拒的是哪个对象" —— DenyError 的 Center / TargetType / TargetID。
//	   它们进 audit_logs.center / resource_type / resource_id 三列。
//
// 三条不许破的口径：
//
//  1. **deny_code 不得为空**。空串在审计里与"没有这一行"无法区分（P0-6.3），
//     所以空值一律兜底成 role_unresolved 并 warn（DenyCodeOrFallback）。
//  2. **HTTP 契约零变化**。DenyError 实现 errs 哨兵语义（errors.Is(err,
//     errs.ErrForbidden) == true），且 Error() 逐字节等于改动前的
//     "forbidden: mechops.forbidden"。所以 mapError 仍映射到 403
//     mechops.forbidden，客户端拿到的 body 一个字节都没变 —— 细分只走
//     deny_code 列，前端不必为 5 种越界写 5 个分支（设计 §4.6）。
//  3. **业务动作是闭集**。payload.action 只允许下面这些常量，不允许在 handler
//     里现拼字符串：现拼的后果是同一件事在不同端点上有两个名字，审计按
//     action 分组时把它算成两件事。
// ---------------------------------------------------------------------------

import (
	"errors"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// DenyCode is the closed set of "why was this refused" reasons (T-51 §6).
//
// Why a code and not a boolean: the audit trail has to answer "who crossed which
// line, where" (P2-1), and a boolean cannot be grouped by. The five values are
// the whole vocabulary — anything outside it is a bug, not a new reason.
type DenyCode string

const (
	// DenyNoKey: the caller has a mechops role, but that role's matrix has no
	// such key. This is the everyday "V tried to export" case.
	DenyNoKey DenyCode = "no_key"
	// DenyOutOfCenter: the target row belongs to a centre outside the caller's
	// centre set (produced by requireDomain).
	DenyOutOfCenter DenyCode = "out_of_center"
	// DenyOutOfAssignee: an F touched a row assigned to somebody else.
	DenyOutOfAssignee DenyCode = "out_of_assignee"
	// DenyOutOfScanScope: an F opened a device outside "my orders ∪ my scans".
	DenyOutOfScanScope DenyCode = "out_of_scan_scope"
	// DenyRoleUnresolved: no mechops role in any centre, or the policy store
	// could not be read. Also the mandatory fallback — an empty deny_code is
	// forbidden (P0-6.3), because a blank reason is indistinguishable from a
	// missing audit row.
	DenyRoleUnresolved DenyCode = "role_unresolved"
)

// DenyCodes is the closed set, used by the audit gate and by tests that assert
// "every emitted deny_code ∈ closed set".
var DenyCodes = []DenyCode{
	DenyNoKey, DenyOutOfCenter, DenyOutOfAssignee, DenyOutOfScanScope, DenyRoleUnresolved,
}

// IsDenyCode reports whether raw belongs to the closed set.
func IsDenyCode(raw string) bool {
	for _, c := range DenyCodes {
		if string(c) == raw {
			return true
		}
	}
	return false
}

// DenyCodeOrFallback never returns an empty code: an empty one would make the
// audit row look like "not a denial" (P0-6.3). Callers that failed to resolve a
// reason get role_unresolved, which is the honest answer for "we could not tell".
func DenyCodeOrFallback(code DenyCode) DenyCode {
	if code == "" {
		return DenyRoleUnresolved
	}
	return code
}

// ---------------------------------------------------------------------------
// 业务动作闭集（audit payload 的 `action` 字段）
// ---------------------------------------------------------------------------

// 命名口径：`<domain>.<object>.<verb>`，小写点号（设计 §六）。
//
// 为什么需要它：键级拒绝的 action 列就是 obj_act（mechops:orders:list），而
// 行级拒绝要回答的是"他到底想干什么"—— 同一个 orders:list 既可能是"看详情"
// 也可能是"看候选"。业务动作把这件事说清楚，且它只有这一份定义。
const (
	ActionOrderDetailRead        = "order.detail.read"
	// ActionAlertRead 是"看一条告警的详情 / 事件链 / 投递记录"（PRD-001 §2.2.5）。
	// F 在 T-51 拿到了 alerts:list，于是这三条读面也要过行级守卫 —— 拒绝时
	// 审计要能看出拒的是哪一类读（与 order.detail.read 同粒度）。
	ActionAlertRead              = "alert.detail.read"
	ActionOrderCostRead          = "order.cost.read"
	ActionOrderCostWrite         = "order.cost.write"
	ActionOrderCandidatesRead    = "order.candidates.read"
	ActionOrderAssign            = "order.assign.write"
	ActionOrderReviewWrite       = "order.review.write"
	ActionResourceDetailRead     = "resource.detail.read"
	ActionResourceScanRead       = "resource.scan.read"
	ActionResourceStatusRead     = "resource.status.read"
	ActionResourceChangesRead    = "resource.changes.read"
	ActionResourceAuditRead      = "resource.audit.read"
	ActionInspectionRunMerge     = "inspection.run.merge"
	ActionInspectionRunReport    = "inspection.run.report.read"
	ActionStockIssueWrite        = "stock.issue.write"
	ActionInspectionRunSubmit    = "inspection.run.submit"
	ActionTechnicianProfileWrite = "technician.profile.write"

	// ---- T-51 P1：备件线 / 巡检线的中心级拒绝（同样走 `<domain>.<object>.<verb>`）----
	//
	// 为什么 P1 的读侧也要有业务动作名：跨中心详情被拒时 audit_logs 要能回答
	// "他在看哪一类东西"，而 `spare.part.read` / `stocktake.read` 与
	// `order.detail.read` 是同样粒度的词。
	ActionSparePartRead   = "spare.part.read"
	ActionReplenishmentRd = "spare.replenishment.read"
	ActionStocktakeRead   = "stocktake.read"
	ActionStocktakeItemRd = "stocktake.items.read"
	ActionInspectionPlanR = "inspection.plan.read"
	// ActionInspectionOrderWrite 是"巡检失败项转单"这条写路径的中心级拒绝
	// （T-35 的 `POST /inspection/runs/{id}/orders`）。它建的是**工单**，但被拒时
	// 判的是**这条 run 的中心** —— 所以动作名取 inspection.order.write 而不是
	// order.*：审计按 action 分组要能看出"哪条路径上的越界"。
	ActionInspectionOrderWrite = "inspection.order.write"

	// ---- FR-109 编码申请与审批（T-65）的四条业务动作 ----
	//
	// 命名词表与上面同族（`<domain>.<object>.<verb>`）：
	//
	//	code.request.read     看一张申请单（跨中心被拒时落这条）
	//	code.request.write    建/改/提交/取消
	//	code.request.approve  审批/驳回
	//	code.request.export   导出编码查询（P0-3.1 同族：V 不能导出）
	//
	// 为什么写与审批分成两个动作而不是一个 code.request.write：它们被拒的
	// 原因完全不同（前者是"这不在你的中心"，后者是"你没有审批权"），审计里
	// 分成两行才能分别数出"哪个中心的越权最多"与"谁在试图自审"。
	ActionCodeRequestRead    = "code.request.read"
	ActionCodeRequestWrite   = "code.request.write"
	ActionCodeRequestApprove = "code.request.approve"
	ActionCodeRequestExport  = "code.request.export"
)

// 目标对象类型闭集（audit_logs.resource_type 的取值）。
//
// 注意：键级拒绝写的是 auditctx.ResourceMechops（现状不变），只有行级拒绝才
// 写具体类型 —— 这样"按对象查越界"（idx_audit_resource）才有东西可查。
const (
	TargetWorkOrder     = "work_order"
	TargetResource      = "resource"
	TargetInspectionRun = "inspection_run"
	TargetStockLevel    = "stock_level"
	// T-51 P1 的三个新目标类型（跨中心详情被拒时落 audit_logs.resource_type）。
	TargetSparePart      = "spare_part"
	TargetReplenishment  = "replenishment"
	TargetStocktake      = "stocktake"
	TargetInspectionPlan = "inspection_plan"
	// FR-109 编码申请单（mechops_code_requests）作为被拒对象时的类型名。
	TargetCodeRequest = "code_request"
)

// ---------------------------------------------------------------------------
// DenyError
// ---------------------------------------------------------------------------

// DenyInfo is the read-only view of a DenyError, extracted by the HTTP adapter
// with errors.As. It exists so the adapter never touches the error's internals
// and so a future non-DenyError 403 (a bare errs.ErrForbidden) still compiles.
type DenyInfo struct {
	// Code is the closed-set reason; never empty once it leaves the biz layer.
	Code DenyCode
	// ObjAct is the permission key that was being exercised. The guard's
	// objActKey is the fallback when the row-level check left it empty.
	ObjAct string
	// Business is the closed-set business action (order.detail.read / ...).
	Business string
	// Center is the dom of the refused object ("dom:7"). Empty is legal only for
	// key-level refusals (they have no object).
	Center string
	// TargetType / TargetID name the refused row. Empty for key-level refusals.
	TargetType string
	TargetID   string
}

// DenyError is a 403 that carries why and where.
//
// It implements the errs sentinel contract by hand (Is), which is what keeps
// `mapError` and every existing `errors.Is(err, errs.ErrForbidden)` assertion
// working unchanged. Error() is byte-identical to the string this code used to
// produce, so the response body does not change either.
type DenyError struct {
	// Code must be a member of DenyCodes; an empty one is replaced with
	// role_unresolved at the write site (never silently stored empty).
	Code       DenyCode
	ObjAct     string
	Business   string
	Center     string
	TargetType string
	TargetID   string
}

// Error keeps the pre-T-51 wording. Do NOT append the deny code here: the
// response body is a client-facing contract, and the code already travels in
// its own audit column (design §4.6).
func (e *DenyError) Error() string {
	return errs.ErrForbidden.Error() + ": mechops.forbidden"
}

// Unwrap exposes the sentinel so errors.Is/As work for callers that walk the
// chain instead of going through Is.
func (e *DenyError) Unwrap() error { return errs.ErrForbidden }

// Is makes errors.Is(err, errs.ErrForbidden) true without relying on Unwrap
// being consulted (some call sites compare with ==).
func (e *DenyError) Is(target error) bool {
	return target == errs.ErrForbidden || errors.Is(errs.ErrForbidden, target)
}

// Deny returns the transport-agnostic view the HTTP adapter records.
func (e *DenyError) Deny() DenyInfo {
	if e == nil {
		return DenyInfo{Code: DenyRoleUnresolved}
	}
	return DenyInfo{
		Code:       DenyCodeOrFallback(e.Code),
		ObjAct:     e.ObjAct,
		Business:   e.Business,
		Center:     e.Center,
		TargetType: e.TargetType,
		TargetID:   e.TargetID,
	}
}

// newDeny builds a *DenyError with a closed-set code.
func newDeny(code DenyCode, business, center, targetType, targetID string) *DenyError {
	return &DenyError{
		Code:       DenyCodeOrFallback(code),
		Business:   business,
		Center:     center,
		TargetType: targetType,
		TargetID:   targetID,
	}
}

// withTarget attaches the refused object to an existing deny error.
//
// Handler-side call sites cannot always know the id (the use case loads the row),
// and the use case knows the row but not the route's obj:act. Rather than
// threading a context through every use case, the adapter calls this to fill in
// what it knows and leaves the rest to the use case.
//
// A non-deny error passes through untouched: a 400 must never be turned into a
// 403 by bookkeeping.
func withTarget(err error, targetType, targetID string) error {
	var deny *DenyError
	if !errors.As(err, &deny) {
		return err
	}
	if deny.TargetType == "" {
		deny.TargetType = targetType
	}
	if deny.TargetID == "" {
		deny.TargetID = targetID
	}
	return deny
}

// withBusiness attaches (or overrides) the closed-set business action.
func withBusiness(err error, business string) error {
	var deny *DenyError
	if !errors.As(err, &deny) {
		return err
	}
	deny.Business = business
	return deny
}
