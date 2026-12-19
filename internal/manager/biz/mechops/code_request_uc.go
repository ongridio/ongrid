package mechops

// ---------------------------------------------------------------------------
// FR-109 编码申请 / 审批 / 字典版本 / 查询导出的用例层（T-63）
//
// 一条申请单的一生（每个箭头都是一个用例，状态机在 code_request_rule.go）：
//
//	create(draft) → update → submit(submitted) → approve(approved)
//	                          └→ reject(rejected) → update → submit
//	                          └→ cancel(cancelled)
//
// 四件必须一起成立的事（它们决定了下面每一行代码的形状）：
//
//  1. **权限是两层**：路由守卫（resources:write / types:write / resources:export）
//     挡角色，用例里复核**中心**（S 只能动本域的申请单）。只做路由层的话，
//     一个在 A 中心是 S、在 B 中心是 V 的混合角色能用 A 的键去动 B 的单。
//  2. **审批是四眼的**：approver == applicant → 403 CODE_SELF_APPROVAL。
//     顺序是"先角色、再四眼、最后状态"：非 A 无论单在什么状态都该拿到 403，
//     而不是"这张单状态不对"（那会把他引去查状态，而真正的问题是权限）。
//  3. **赋码是原子的**：取号 + 写主码 + 草稿转 approved + 申请单转 approved
//     在同一个事务里（store.AssignCodesAndApprove）。断在中间的形态是"单已
//     通过但设备没有码"，那是最难被发现的一种。
//  4. **读不写审计**：审计在 handler（auditSuccess/auditFailure），与全仓库
//     一致 —— 用例层没有审计端口（dep.Audit 是读端口）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// §一、错误：专属哨兵 + 带 data 的结构
//
// ⚠️ 顺序陷阱（T-21/T-29/T-44 各踩过一次）：server 的 mapError 是顺序 switch，
// 新 code 必须排在它 wrap 的通用哨兵（errs.ErrConflict / errs.ErrInvalid /
// errs.ErrForbidden）**之前**，否则前端永远只看到 mechops.conflict，拿不到
// details 里的下一步动作。本文件的哨兵在 routes.go 的 mapError 里排在最前段。
//
// 响应体沿用 mechops 既有 errorBody（{code,message,data,error,details}）：
// 不发明第二套包装，只把 code 换成业务码、把结构化补充放 data/details。
// ---------------------------------------------------------------------------

var (
	// ErrCodeRequestState 非法状态迁移（409）。detail: {from,to,allowed}。
	ErrCodeRequestState = errors.New("mechops.code_request_state_invalid")
	// ErrCodeDictMissing 提交时三码不在字典（400）。data: {missing:[{field,value,candidates}]}。
	ErrCodeDictMissing = errors.New("mechops.code_dict_missing")
	// ErrCodeDictDuplicate 字典新增条目已存在（409）。
	ErrCodeDictDuplicate = errors.New("mechops.code_dict_duplicate")
	// ErrCodeDictVersionConflict 乐观锁版本不一致（409）。data: {expected,current}。
	ErrCodeDictVersionConflict = errors.New("mechops.code_dict_version_conflict")
	// ErrCodeNotApproved 未审批赋码的草稿资源被要求做"已赋码才能做"的事（409）。
	ErrCodeNotApproved = errors.New("mechops.code_not_approved")
	// ErrCodeApproveForbidden 非 A 调审批/驳回/字典版本新增（403）。
	ErrCodeApproveForbidden = errors.New("mechops.code_approve_forbidden")
	// ErrCodeSelfApproval 审批人 == 申请人（403，四眼原则）。
	ErrCodeSelfApproval = errors.New("mechops.code_self_approval")
	// ErrCodeDomForbidden S 动了非本域的申请单（403）。
	ErrCodeDomForbidden = errors.New("mechops.code_dom_forbidden")
	// ErrCodeExportForbidden 无导出权调导出（403，路由守卫 resources:export 的双保险）。
	ErrCodeExportForbidden = errors.New("mechops.code_export_forbidden")
)

// ErrCodeSeqConflict 是"赋码取号撞了唯一键"的**内部**哨兵（并发重试的谓词）。
//
// 它不是客户端错误码：mapError 不认识它，于是落到通用的 errs.ErrConflict →
// 409 `mechops.conflict`（"不新造错误码"这条纪律：并发失败方拿到的仍是既有的
// 那一个码）。`Is` 同时命中 errs.ErrConflict，所以不管谁拿它去判 409 都判得中。
//
// 为什么需要它：撞 `uk_res_code` 意味着"同前缀的号被并发的另一张单先落了库"，
// 事务已整单回滚 → 重取号再来一次就能成功。而其它 ErrConflict（草稿已不是
// pending、申请单已不是 submitted）是"我输了竞争"，重试没有意义（重试只会
// 反复看到同一个已决状态）。两者必须能分辨，所以 store 侧用 isDuplicateKey 把
// 撞键单独标出来（设计 §5.2）。
type codeSeqConflictError struct{}

func (codeSeqConflictError) Error() string {
	return "mechops.code_seq_conflict: 省标主码的同前缀号段被并发占用（重取号后可重试）"
}

// Is 命中通用 409 哨兵与本哨兵自身。
func (codeSeqConflictError) Is(target error) bool {
	return target == errs.ErrConflict || target == ErrCodeSeqConflict
}

// ErrCodeSeqConflict 见 codeSeqConflictError。
var ErrCodeSeqConflict error = codeSeqConflictError{}

// codeRequestStateError 是"这张单现在不能做这个动作"的 409。
type codeRequestStateError struct {
	RequestID uint64
	From      string
	// To 为空 = 这不是一次迁移，而是"该状态不允许这个动作"（如改一张已通过的单）。
	To string
}

func (e *codeRequestStateError) Error() string {
	if e.To == "" {
		return fmt.Sprintf("%s: 编码申请单 %d 当前状态 %q 不允许该操作（可做的动作：%s）",
			ErrCodeRequestState.Error(), e.RequestID, e.From, strings.Join(CodeRequestNextStates(e.From), "/"))
	}
	return fmt.Sprintf("%s: 编码申请单 %d 不能从 %q 迁移到 %q（可做的动作：%s）",
		ErrCodeRequestState.Error(), e.RequestID, e.From, e.To, strings.Join(CodeRequestNextStates(e.From), "/"))
}

// Is 同时命中专属哨兵与 errs.ErrConflict（409 兜底）。
func (e *codeRequestStateError) Is(target error) bool {
	return target == ErrCodeRequestState || target == errs.ErrConflict
}

// ErrorDetail 进 409 的 details/data：现在是什么状态、能做什么。
func (e *codeRequestStateError) ErrorDetail() any {
	return map[string]any{
		"from": e.From, "to": e.To, "allowed": CodeRequestNextStates(e.From),
	}
}

// CodeDictMissing 是"提交时某个码不在字典"的补充信息。
type CodeDictMissing struct {
	Field      string   `json:"field"`
	Value      string   `json:"value"`
	Candidates []string `json:"candidates"`
}

// codeDictMissingError 是 400 CODE_DICT_MISSING。
type codeDictMissingError struct {
	Missing []CodeDictMissing
}

func (e *codeDictMissingError) Error() string {
	parts := make([]string, 0, len(e.Missing))
	for _, m := range e.Missing {
		parts = append(parts, fmt.Sprintf("%s=%s", m.Field, m.Value))
	}
	return fmt.Sprintf("%s: %s 不在可用字典中（先维护字典版本再提交，或改用候选值）",
		ErrCodeDictMissing.Error(), strings.Join(parts, ", "))
}

// Is 命中专属哨兵与 errs.ErrInvalid（400 兜底）。
func (e *codeDictMissingError) Is(target error) bool {
	return target == ErrCodeDictMissing || target == errs.ErrInvalid
}

func (e *codeDictMissingError) ErrorDetail() any {
	return map[string]any{"missing": e.Missing}
}

// codeDictDuplicateError 是 409 CODE_DICT_DUPLICATE。
type codeDictDuplicateError struct {
	DictType string
	Code     string
}

func (e *codeDictDuplicateError) Error() string {
	return fmt.Sprintf("%s: 字典 %s 已存在条目码 %q（含历史与未生效版本）",
		ErrCodeDictDuplicate.Error(), e.DictType, e.Code)
}

func (e *codeDictDuplicateError) Is(target error) bool {
	return target == ErrCodeDictDuplicate || target == errs.ErrConflict
}

func (e *codeDictDuplicateError) ErrorDetail() any {
	return map[string]any{"dict_type": e.DictType, "code": e.Code}
}

// codeDictVersionConflictError 是 409 CODE_DICT_VERSION_CONFLICT（乐观锁）。
type codeDictVersionConflictError struct {
	DictType string
	Expected string
	Current  string
}

func (e *codeDictVersionConflictError) Error() string {
	return fmt.Sprintf("%s: 字典 %s 的当前最新版本是 %q，与 expected_version %q 不一致（先重新拉最新版本再提交）",
		ErrCodeDictVersionConflict.Error(), e.DictType, codeDictVersionOrDefault(e.Current), e.Expected)
}

func (e *codeDictVersionConflictError) Is(target error) bool {
	return target == ErrCodeDictVersionConflict || target == errs.ErrConflict
}

func (e *codeDictVersionConflictError) ErrorDetail() any {
	return map[string]any{
		"expected": e.Expected,
		"current":  codeDictVersionOrDefault(e.Current),
	}
}

// codeDictVersionOrDefault 把"还没有任何版本"报成 "v0" 而不是空串：空串在
// 响应里看起来像"字段没填"，而 expected/current 的对比是这条错误唯一的出口。
func codeDictVersionOrDefault(v string) string {
	if strings.TrimSpace(v) == "" {
		return "v0"
	}
	return v
}

// codeNotApprovedError 是 409 CODE_NOT_APPROVED（R-109-4）。
//
// 文案固定为「未审批赋码的草稿资源：不得进入在役（in_service）」这一句：
// 三个落点（进在役 / 启采集 / 贴标打印）给的是同一句解释，前端按 code 分支，
// 不按文案 —— 但文案必须能被现场一眼读懂，且不能随落点变。
type codeNotApprovedError struct {
	ResourceID uint64
	RequestID  uint64
	// Action 是"他想做的那件事"（只进日志/审计，不进响应文案）。
	Action string
}

// CodeNotApprovedMessage 是 CODE_NOT_APPROVED 的固定文案（三个落点共用）。
const CodeNotApprovedMessage = "未审批赋码的草稿资源：不得进入在役（in_service）"

func (e *codeNotApprovedError) Error() string {
	return fmt.Sprintf("%s: %s（resource_id=%d, request_id=%d）",
		ErrCodeNotApproved.Error(), CodeNotApprovedMessage, e.ResourceID, e.RequestID)
}

func (e *codeNotApprovedError) Is(target error) bool {
	return target == ErrCodeNotApproved || target == errs.ErrConflict
}

func (e *codeNotApprovedError) ErrorDetail() any {
	return map[string]any{
		"resource_id": e.ResourceID,
		"request_id":  e.RequestID,
		"message":     CodeNotApprovedMessage,
	}
}

// NewCodeNotApprovedError 让 handler 层（贴标打印那条守卫）能抛出同一种错误。
func NewCodeNotApprovedError(resourceID, requestID uint64, action string) error {
	return &codeNotApprovedError{ResourceID: resourceID, RequestID: requestID, Action: action}
}

// codeForbiddenError 是四个 403 共用的形状：业务码不同、审计原因码同族。
//
// Deny() 是为了让 writeErr 的 8 字段审计仍然填得满：DenyCode 是闭集 5 值，
// 这里只映射到最贴切的那一个（中心越界 → out_of_center，其余 → no_key）。
// 响应体的 code 是业务码，审计的 deny_code 是闭集值 —— 两者各答一个问题。
type codeForbiddenError struct {
	Sentinel   error
	Code       DenyCode
	Center     string
	TargetType string
	TargetID   string
	Message    string
}

func (e *codeForbiddenError) Error() string { return e.Sentinel.Error() + ": " + e.Message }

func (e *codeForbiddenError) Is(target error) bool {
	return target == e.Sentinel || errors.Is(errs.ErrForbidden, target) || target == errs.ErrForbidden
}

// Deny 实现 writeErr 的审计提取契约（errors.As 到 Deny() DenyInfo）。
func (e *codeForbiddenError) Deny() DenyInfo {
	return DenyInfo{
		Code:       DenyCodeOrFallback(e.Code),
		Center:     e.Center,
		TargetType: e.TargetType,
		TargetID:   e.TargetID,
	}
}

// ErrorDetail 把业务码也带进 data（响应里 code 已有，这里是冗余但便于前端
// 从 data 里读 target 信息）。
func (e *codeForbiddenError) ErrorDetail() any {
	d := map[string]any{}
	if e.Center != "" {
		d["center"] = e.Center
	}
	if e.TargetID != "" {
		d["target_id"] = e.TargetID
	}
	if len(d) == 0 {
		return nil
	}
	return d
}

// ---------------------------------------------------------------------------
// §二、入参与读模型
// ---------------------------------------------------------------------------

// CodeRequestInput is the create / PATCH body of /code-requests.
//
// 所有字段都是"空 = 不改"（PATCH 语义），唯一例外是 Qty 用指针：0 是非法值，
// 而"没传"必须是可区分的 —— 否则 PATCH 一张 qty=1 的单会把它改成 0 或永远
// 改不了 qty。
type CodeRequestInput struct {
	Dom             string `json:"dom"`
	SysOrg          string `json:"sys_org"`
	SystemCode      string `json:"system_code"`
	EquCode         string `json:"equ_code"`
	EquName         string `json:"equ_name"`
	EquPositionCode string `json:"equ_position_code"`
	Qty             *int   `json:"qty,omitempty"`
	Purpose         string `json:"purpose"`
}

// CodeRequestView 是列表 / 详情 / 状态迁移端点的统一响应形状。
//
// 三个派生字段（overdue / assigned_codes / allowed_next）都**不落库**：
// 前端不必自带一份状态机与超时阈值副本 —— 那份副本一定会和这里漂开。
type CodeRequestView struct {
	*mechops.CodeRequest
	// Overdue 是"待审批超时"（R-109-9，建议稿 Q70）。
	Overdue bool `json:"overdue"`
	// AssignedCodes 是 assigned_codes_json 的数组形态。
	AssignedCodes []string `json:"assigned_codes"`
	// AssignedResourceIDs 是本单的草稿资源 id（详情端点才填：列表填它要 N+1）。
	AssignedResourceIDs []uint64 `json:"assigned_resource_ids,omitempty"`
	// PendingDrafts 是本单仍在 pending 的草稿条数（详情端点才填）。
	PendingDrafts int `json:"pending_drafts,omitempty"`
	// AllowedNext 是当前状态的合法下一态（前端按它决定按钮可不可点）。
	AllowedNext []string `json:"allowed_next"`
}

// CodeRequestFilter is the list query of GET /code-requests.
type CodeRequestFilter struct {
	Page
	Status  string
	Dom     string
	Keyword string
}

// CodeQueryInput is the query / export input of GET /code-query[/export].
type CodeQueryInput struct {
	Keyword string
	Dom     string
	// IncludeLegacy 是否连 legacy_code（旧码）一起匹配（过渡期双码查询）。
	IncludeLegacy bool
}

// CodeQueryRow 是编码查询的一行（也是导出的 CSV 物料）。
//
// 未命中时返回**单行 exists=false**（而不是空列表）：面板直接把这一行渲染成
// "这个码还没赋出去，格式 OK/不 OK"，而空列表在 UI 上无法与"请求失败"分开。
type CodeQueryRow struct {
	Code           string `json:"code"`
	FormatOK       bool   `json:"format_ok"`
	Exists         bool   `json:"exists"`
	LegacyMatched  bool   `json:"legacy_matched"`
	ResourceID     uint64 `json:"resource_id,omitempty"`
	Name           string `json:"name"`
	TypeCode       string `json:"type_code"`
	Dom            string `json:"dom"`
	LifecycleState string `json:"lifecycle_state"`
	CodeState      string `json:"code_state"`
	SiteName       string `json:"site_name"`
	StdStatus      string `json:"std_status"`
	LegacyCode     string `json:"legacy_code,omitempty"`
}

// codeQueryRowLimit 是一次查询/导出最多返回的行数（200）。
const codeQueryRowLimit = 200

// ---------------------------------------------------------------------------
// §三、装配与权限复核
// ---------------------------------------------------------------------------

// codeRequestRepo 是"端口漏装配"的响亮回答（501），绝不是静默的空列表：
// 空列表长得像"还没有任何申请单"，而真相是装配缺陷。
func (s *Service) codeRequestRepo() (CodeRequestRepo, error) {
	if s.dep.CodeRequests == nil {
		return nil, fmt.Errorf("%w: mechops.code_request_not_wired", errs.ErrNotWiredYet)
	}
	return s.dep.CodeRequests, nil
}

// requireCodeCentre 是写路径的中心级复核：中心要对、**该中心里还得有写角色**。
//
// 判两步，顺序不能换：
//
//	① !domAllowed(sc, dom)            → 403 越界（"换一个中心的单子"）
//	② 超管豁免；否则 RoleIn(dom) ∈ {A, S} → 否则 403（"找该中心管理员要角色"）
//
// 为什么要有 ②（QA-1）：只判 ① 的话，组织上属于 dom:1（member）但 mechops 角色
// 只在 dom:2 的账号，显式传 dom=dom:1 也能建单 —— 一个在所有中心都没有写角色的
// 人拿到了写面。② 补的就是这一格。
//
// 判据为什么是 `∈ {A, S}` 而不是 `!= ""`：V（只读）在该中心也算"有角色"，而
// 路由守卫是按并集求值的（混角色账号只要任一中心有 resources:write 就拿到了键），
// 于是"A 中心 S + B 中心 V"的人能用 A 的键去写 B 中心的单。本轮按主理人裁定取
// 更紧的 {A, S}，残余（本中心有角色但不能写）不再留口子。
//
// 兼容性靠 RoleIn 的单一回退：MechopsRoles 为空时它回退 Scope.Role，所以
// 单角色 scope、手工造的测试 scope、H5 的 mechops_field 令牌照旧被正确判。
//
// 错误**不新增码**：两条分支都是业务码 CODE_DOM_FORBIDDEN（403）+ 闭集里的
// out_of_center（deny.go 的 5 值闭集是 T-51 契约，不开第 6 值），只有文案不同 ——
// 两条分支的"下一步动作"不同，文案必须让人一眼看出该做什么。
//
// 四个写路径（建单 / 改单 / 提交 / 取消）共用这一个函数；读、查、审批、导出与
// 字典都不走它（审批另有 codeApproverAllowed，判据是"在该中心是 A"）。
func requireCodeCentre(sc Scope, dom, targetID string) error {
	if !domAllowed(sc, dom) {
		return &codeForbiddenError{
			Sentinel: ErrCodeDomForbidden, Code: DenyOutOfCenter, Center: dom,
			TargetType: TargetCodeRequest, TargetID: targetID,
			Message: "只能操作本中心（dom=" + dom + "）的编码申请单",
		}
	}
	if sc.IsSuperuser {
		return nil
	}
	if role := sc.RoleIn(dom); role == RoleAdmin || role == RoleSection {
		return nil
	}
	return &codeForbiddenError{
		Sentinel: ErrCodeDomForbidden, Code: DenyOutOfCenter, Center: dom,
		TargetType: TargetCodeRequest, TargetID: targetID,
		Message: "你在该中心没有机电运维写角色（dom=" + dom + "），不能操作这里的编码申请单",
	}
}

// codeApproverAllowed 判断调用者能否审批/驳回**这张单**。
//
// 判据是"在这张单的中心上是 A"：审批权是按中心授的，一个在 A 中心是 A、
// 在 B 中心是 V 的账号不该能批 B 中心的单。超管（平台 admin）直通。
//
// 这是路由守卫（types:write，只有 A 持）之外的第二道：守卫答"这个键你有没有"，
// 这里答"在这张单的中心上你有没有"。
func codeApproverAllowed(sc Scope, dom string) bool {
	if sc.IsSuperuser {
		return true
	}
	if dom != "" {
		return sc.RoleIn(dom) == RoleAdmin
	}
	return codeAdminAnywhere(sc)
}

// codeAdminAnywhere 是"在任意一个中心上是 A"（字典版本这类**无中心**对象用它：
// 字典是全域资产，没有"哪个中心的字典"这回事）。
func codeAdminAnywhere(sc Scope) bool {
	if sc.IsSuperuser {
		return true
	}
	if len(sc.MechopsRoles) > 0 {
		for _, r := range sc.MechopsRoles {
			if canonicalMechopsRole(r) == RoleAdmin {
				return true
			}
		}
		return false
	}
	return canonicalMechopsRole(sc.Role) == RoleAdmin
}

// codeExportAllowed 是导出权的业务复核（CODE_EXPORT_FORBIDDEN）。
//
// 路由守卫已经挂了 resources:export（A/D/S 持有，V/F 没有），这里是第二道：
// 用例也可以被非 HTTP 调用方（脚本、未来的批量任务）直接调用，那时没有守卫。
func codeExportAllowed(sc Scope) bool {
	if sc.IsSuperuser {
		return true
	}
	allow := func(role string) bool {
		switch canonicalMechopsRole(role) {
		case RoleAdmin, RoleOperator, RoleSection:
			return true
		}
		return false
	}
	if len(sc.MechopsRoles) > 0 {
		for _, r := range sc.MechopsRoles {
			if allow(r) {
				return true
			}
		}
		return false
	}
	return allow(sc.Role)
}

// errCodeExportForbidden 构造导出越界的 403。
func errCodeExportForbidden() error {
	return &codeForbiddenError{
		Sentinel: ErrCodeExportForbidden, Code: DenyNoKey,
		TargetType: "code_query",
		Message:    "当前角色没有导出编码清单的权限（resources:export）",
	}
}

// ---------------------------------------------------------------------------
// §四、读模型装配
// ---------------------------------------------------------------------------

// codeRequestView 把一行申请单投影成响应形状。withDrafts 只在详情端点开
// （列表开它要对每一行查一次草稿表 = N+1）。
func (s *Service) codeRequestView(ctx context.Context, repo CodeRequestRepo, req *mechops.CodeRequest, now time.Time, withDrafts bool) *CodeRequestView {
	if req == nil {
		return nil
	}
	v := &CodeRequestView{
		CodeRequest:         req,
		AssignedCodes:       ParseStringList(req.AssignedCodesJSON),
		AssignedResourceIDs: ParseUintList(req.AssignedResourceIDsJSON),
		Overdue:             req.Status == CodeRequestSubmitted && IsApprovalOverdue(req.SubmittedAt, now),
		AllowedNext:         CodeRequestNextStates(req.Status),
	}
	if withDrafts && req.ID != 0 && repo != nil {
		// pending 草稿条数是**当下**的事实（审批前 = qty，审批后 = 0），与
		// assigned_resource_ids（审批那一刻的凭据，落库）不是同一件事。
		if drafts, err := repo.ListCodeDrafts(ctx, req.ID); err == nil {
			v.PendingDrafts = len(drafts)
		}
	}
	return v
}

// ---------------------------------------------------------------------------
// §五、用例：建 / 改 / 提交 / 取消
// ---------------------------------------------------------------------------

// resolveCodeRequestDom 解析建单要落库的 dom —— 编码申请**专用**的派生口径。
//
// 为什么不能直接用 resolveWriteDom（UAT-07 B / O-10 的根因）：
//
//	resolveWriteDom 在请求体没带 dom 时只认 singleCentre(sc)（Domains 长度恰好 1），
//	而验收 S `acc.section@ongrid.local` 的平台组织 Domains 含两个中心
//	（dom:1 作为 member、dom:2 作为 mechops 角色），len(Domains)=2 → 派生为空
//	→ 400。于是她**从 Web 页面新建编码申请必败**（页面表单从不传 dom），
//	而 UAT 用 API 显式带 dom 能建单，把这个问题盖住了。
//
// 编码申请比库位/巡检计划多一条信息：它的角色是**按中心**授的
// （Scope.MechopsRoles）。"只在一个中心有 mechops 角色"就是"我属于这个中心"
// 的同等强度证据，所以这里在 singleCentre 之后补一条派生路径：
//
//	① 请求体给了 dom：与 resolveWriteDom 完全一致（requireDomain，越界 403）；
//	② 没给、singleCentre 派生得出：用它（原有行为，一字未改）；
//	③ 没给、singleCentre 派生不出：MechopsRoles 里**非空角色**且调用者确实被
//	   授权的中心恰好 1 个 → 用它；
//	④ 其余（0 个 / 多个 / 超管 / 无角色）：仍然 400，且**沿用 resolveWriteDom
//	   原文案**（不另写一条：前端有几处按文案兜底提示，且 O-10 之外的调用方
//	   看到的字不能变）。
//
// 超管（AllDomains）刻意不走 ③：平台 admin 的"唯一 mechops 角色"不构成中心
// 归属的答案（他是全域身份），多中心时必须显式传 dom——与 47 灰度前一致。
//
// 只改编码申请：resolveWriteDom / singleCentre 本体一字未改，库位与巡检计划
// 的写路径语义完全不变（它们的 dom 直接决定资产在哪些中心的读面上可见，
// 那条"派生不出就 400"的口径是 P1 有意为之）。
func resolveCodeRequestDom(sc Scope, requested string) (string, error) {
	dom, err := resolveWriteDom(sc, requested)
	if err == nil {
		return dom, nil
	}
	// ② 之前失败且是**显式传了 dom** 的那条路（403 out_of_center）：越界就是
	// 越界，不做任何"换个中心试试"的兜底。
	if trimSpaceASCII(requested) != "" {
		return "", err
	}
	// ③ 唯一 mechops 角色中心。派生不出时把 resolveWriteDom 的原错误原样返回，
	// 保证 ④ 的文案与状态码（400）逐字节不变。
	if derived := singleRoleCentre(sc); derived != "" {
		return derived, nil
	}
	return "", err
}

// singleRoleCentre 返回调用者"恰好一个"带 mechops 角色的中心（否则 ""）。
//
// 两个条件都要满足，且都在同一处判：
//
//	role != ""          空角色不是角色（permissionRoles 的同一口径：roles 里
//	                    不会出现空值，但 Scope 是手工可造的，脏数据不能让
//	                    "0 个中心有角色"被读成"1 个中心有角色"）；
//	domAllowed(sc, dom) 必须在调用者的授权中心里。少了这一条，MechopsRoles
//	                    与 Domains 不一致时会派生出一个 requireCodeCentre 必然
//	                    拒绝的中心 —— 400 变成 403，把一个"你没说清哪个中心"
//	                    的输入问题报成"你没权限"。多一行判定，错误语义更准。
//
// 多于一个 → ""（派生不出）：宁可让人显式选，也不替他挑一个——这正是
// resolveWriteDom 里"不猜一个最近的"那条口径。
func singleRoleCentre(sc Scope) string {
	if sc.AllDomains() {
		return ""
	}
	found := ""
	for dom, role := range sc.MechopsRoles {
		if trimSpaceASCII(role) == "" || trimSpaceASCII(dom) == "" {
			continue
		}
		if !domAllowed(sc, dom) {
			continue
		}
		if found != "" {
			// 第二个就够了：不关心是哪两个，答案是"派生不出"。
			return ""
		}
		found = dom
	}
	return found
}

// CreateCodeRequest 建一张草稿申请单。
//
// 单号 CR-YYYYMMDD-000N 由 store 按日取号（单调、不回收）；dom 由调用者的
// 授权中心派生或显式给出（多中心/超管必须显式传，不猜一个"最近的"）。
// 派生口径见 resolveCodeRequestDom（R-109 建单：唯一 mechops 角色中心可派生）。
func (s *Service) CreateCodeRequest(ctx context.Context, sc Scope, in CodeRequestInput) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	dom, err := resolveCodeRequestDom(sc, in.Dom)
	if err != nil {
		return nil, err
	}
	if err := requireCodeCentre(sc, dom, ""); err != nil {
		return nil, err
	}
	qty := 1
	if in.Qty != nil {
		qty = *in.Qty
	}
	systemCode, equCode, posCode, purpose, err := normalizeCodeRequestFields(
		in.SystemCode, in.EquCode, in.EquPositionCode, in.Purpose, qty)
	if err != nil {
		return nil, err
	}
	equName := strings.TrimSpace(in.EquName)
	if equName == "" {
		// 名称码的名称随码联动填充（字典里没有就留空：不编一个假的设备名）。
		equName = s.codeDictName(ctx, repo, DictTypeEquName, equCode)
	}
	if len(equName) > 128 {
		return nil, invalid("equ_name is too long (max 128)")
	}
	sysOrg := strings.TrimSpace(in.SysOrg)
	if sysOrg == "" {
		// 本仓库没有独立的"组织名"列（C-04 不引入 tenant_id），dom 即组织标识。
		sysOrg = dom
	}
	now := time.Now()
	dayPrefix := "CR-" + now.Format("20060102") + "-"
	// 取号与落库之间是一个窗口：`NextCodeRequestSeq` 读的是 `MAX(request_no)+1`
	// （事务外），所以 N 个并发建单会算出同一个单号，只有一个能插进
	// `uk_code_req_no`，其余全撞 409 mechops.conflict「duplicate key」——
	// 47 的 r50 压测 S2（8 并发生成建单）实测 1×201 + 7×409，正是这条。
	//
	// 重试是安全的：撞键的行根本没写进去（INSERT 失败即回滚），下一轮只是换一个
	// 单号再插一次，不会产生半张单。单号也不保证连续（谁先落库谁拿低位），这正是
	// 唯一索引要保证的东西：**唯一**，不是连续。
	//
	// 判据用 `errors.Is(err, errs.ErrConflict)` 已经足够：`mechops_code_requests`
	// 上只有一个唯一索引 `uk_code_req_no (request_no, delete_marker)`（
	// model/mechops/code_request.go:47/94），store 的 CreateCodeRequest 只在
	// uniqueViolation 时给 ErrConflict。哪天加了第二个唯一键，这里就必须换成
	// store 侧的可识别哨兵（同 ErrCodeSeqConflict 的形状），否则会误重试。
	var created *mechops.CodeRequest
	for attempt := 1; attempt <= createRequestNoAttempts; attempt++ {
		seq, serr := repo.NextCodeRequestSeq(ctx, dayPrefix)
		if serr != nil {
			return nil, serr
		}
		req := &mechops.CodeRequest{
			RequestNo:         fmt.Sprintf("%s%04d", dayPrefix, seq),
			ApplicantID:       sc.UserID,
			Applicant:         sc.UserName,
			SysOrg:            sysOrg,
			Dom:               dom,
			SystemCode:        systemCode,
			EquCode:           equCode,
			EquName:           equName,
			EquPositionCode:   posCode,
			Qty:               qty,
			Purpose:           purpose,
			Status:            CodeRequestDraft,
			AssignedCodesJSON: "[]",
		}
		err = repo.CreateCodeRequest(ctx, req)
		if err == nil {
			created = req
			break
		}
		if !errors.Is(err, errs.ErrConflict) || attempt == createRequestNoAttempts {
			// 非撞键的错误（校验/权限/DB 挂了）不重试；重试耗尽也把最后一次的
			// 错误原样上抛（落既有的 409 mechops.conflict，不新造错误码）。
			return nil, err
		}
		s.log.Warn("mechops: code request no collided, retrying",
			slog.String("request_no", req.RequestNo),
			slog.Int("attempt", attempt))
		if werr := s.waitCreateRetry(ctx, attempt-1); werr != nil {
			return nil, werr
		}
	}
	return s.codeRequestView(ctx, repo, created, now, true), nil
}

// 建单取号重试的三个常量。
//
// createRequestNoAttempts = 6（首次 + 5 次重试），比审批的 3 次宽：并发建单是
// "N 个请求抢同一个号段"，每一轮只有落库窗口里错开的那几个能成 —— 8 并发时
// 只有第 1 次能保证 1 个成功，剩下的要靠 jitter 在时间上散开（第 2、3 轮各清掉
// 大部分）。r50 的 S2 是 8 并发：3 次仍可能留下 2~4 个 409，6 次在 jitter 铺开
// 后基本清零。**只有一个常量要改**（压测数据说话）。
//
// 退避 = (10ms + rand(0..40ms)) + retry×20ms：窗口逐轮变宽，避免"同一毫秒醒来
// 又撞一次"。retry 是 0 基的重试序号（0 = 第一次重试）。
const (
	createRequestNoAttempts = 6
	createRetryMinDelay     = 10 * time.Millisecond
	createRetryJitterMillis = 40
	createRetryWidenStep    = 20 * time.Millisecond
)

// waitCreateRetry 睡一段带抖动、逐轮变宽的退避，**尊重 ctx**（超时/断开就立刻
// 返回，不再往库里插第 N 次）。
func (s *Service) waitCreateRetry(ctx context.Context, retry int) error {
	jitter := time.Duration(rand.IntN(createRetryJitterMillis+1)) * time.Millisecond
	timer := time.NewTimer(createRetryMinDelay + jitter + time.Duration(retry)*createRetryWidenStep)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// normalizeCodeRequestFields 做建/改共用的字段校验与归一（大写 + 去空白）。
//
// 校验的形状与字典无关（system_code 闭集、equ 段 SB+3 位、位置段 alnum 短段、
// qty 1~50、purpose ≤512）。**"这个码在不在字典里"留给 submit**：草稿允许先
// 把单记下来再等字典版本生效 —— 那正是"未生效版本不可用"的用法（今天存草稿，
// 明天版本生效再提交）。
func normalizeCodeRequestFields(systemCode, equCode, posCode, purpose string, qty int) (string, string, string, string, error) {
	systemCode = strings.ToUpper(strings.TrimSpace(systemCode))
	equCode = strings.ToUpper(strings.TrimSpace(equCode))
	posCode = strings.ToUpper(strings.TrimSpace(posCode))
	purpose = strings.TrimSpace(purpose)
	if !ValidSystemCode(systemCode) {
		return "", "", "", "", invalid("system_code must be one of %v", SystemCodes())
	}
	if !ValidDictCode(DictTypeEquName, equCode) {
		return "", "", "", "", invalid("equ_code must look like SB000")
	}
	if !ValidDictCode(DictTypeEquPosition, posCode) {
		return "", "", "", "", invalid("equ_position_code must be an installation position code (alnum, optional single dashes, max %d chars)", equPositionMaxL)
	}
	if qty < 1 || qty > MaxRequestQty {
		return "", "", "", "", invalid("qty must be between 1 and %d", MaxRequestQty)
	}
	if len(purpose) > MaxPurposeLen {
		return "", "", "", "", invalid("purpose is too long (max %d)", MaxPurposeLen)
	}
	return systemCode, equCode, posCode, purpose, nil
}

// codeDictName 在字典里找一个码的名称（基础字典优先，其次各版本）。
// 找不到返回 "" —— 调用方决定要不要回落（名称缺失不是错误）。
func (s *Service) codeDictName(ctx context.Context, repo CodeRequestRepo, dictType, code string) string {
	if name := SeededDictName(dictType, code); name != "" {
		return name
	}
	if repo == nil {
		return ""
	}
	versions, err := repo.ListDictVersions(ctx, dictType)
	if err != nil {
		return ""
	}
	for _, v := range versions {
		for _, e := range ParseDictEntries(v.AddedCodesJSON) {
			if e.Code == code {
				return e.Name
			}
		}
	}
	return ""
}

// UpdateCodeRequest 改一张草稿 / 已驳回的申请单。
//
// 只允许 draft / rejected：submitted 的单在被审批，改它等于"审批人批的和申请人
// 说的不是一回事"；approved 的单已赋码，改它要做的是改码，不是改单。
func (s *Service) UpdateCodeRequest(ctx context.Context, sc Scope, id uint64, in CodeRequestInput) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireCodeCentre(sc, req.Dom, uitoa(req.ID)); err != nil {
		return nil, err
	}
	if req.Status != CodeRequestDraft && req.Status != CodeRequestRejected {
		return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status}
	}
	qty := req.Qty
	if in.Qty != nil {
		qty = *in.Qty
	}
	systemCode, equCode, posCode, purpose, err := normalizeCodeRequestFields(
		firstNonEmptyStr(in.SystemCode, req.SystemCode),
		firstNonEmptyStr(in.EquCode, req.EquCode),
		firstNonEmptyStr(in.EquPositionCode, req.EquPositionCode),
		firstNonEmptyStr(in.Purpose, req.Purpose),
		qty)
	if err != nil {
		return nil, err
	}
	equName := strings.TrimSpace(in.EquName)
	if equName == "" && equCode != req.EquCode {
		// 换了名称码而调用方没给名称：按新码重新联动（否则名称与新码对不上，
		// 而名称是审批人第一眼看的东西）。
		equName = s.codeDictName(ctx, repo, DictTypeEquName, equCode)
	}
	if len(equName) > 128 {
		return nil, invalid("equ_name is too long (max 128)")
	}
	req.SystemCode, req.EquCode, req.EquPositionCode = systemCode, equCode, posCode
	req.Purpose, req.Qty = purpose, qty
	if equName != "" {
		req.EquName = equName
	}
	// 编辑也走带谓词的写入：PATCH 只允许 draft/rejected 的单，而上面的判定读的是
	// 快照 —— 并发取消/审批把单改成 cancelled/approved 之后，盲写会把它**写回**
	// draft（把已批准的挂起、把已取消的复活）。谓词不成立 → 重读 → 409 状态错。
	if err := s.writeCodeRequestIfStatus(ctx, repo, req,
		[]string{CodeRequestDraft, CodeRequestRejected}); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil {
				return nil, &codeRequestStateError{RequestID: again.ID, From: again.Status}
			}
		}
		return nil, err
	}
	fresh, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.codeRequestView(ctx, repo, fresh, time.Now(), true), nil
}

// firstNonEmptyStr 是 PATCH 语义的最小助手（空串 = 沿用原值）。
func firstNonEmptyStr(patch, cur string) string {
	if strings.TrimSpace(patch) != "" {
		return patch
	}
	return cur
}

// SubmitCodeRequest 提交一张申请单：三码必须都在**当前可用**的字典里，然后在
// **一个事务**里对齐 qty 条 pending 草稿（占位码 PENDING-…）并把状态改 submitted。
//
// 顺序保持不动：GetCodeRequest → requireCodeCentre → CanTransitionCodeRequest
// （快速失败）→ codeDictMissing（只读，必须在写之前）→ 提交。
//
// 「提交」这一步优先走 store 的原子能力 `CodeRequestSubmitter.SubmitCodeRequestAtomic`
// （r4）：锁申请单行 → 校验状态 ∈ allowedFrom → 对齐草稿 → CAS 改状态，同一个
// 事务。旧的两步（EnsureCodeDrafts + 带谓词的状态写入）作为**降级路径**保留：
// 某些测试替身不实现那个可选能力，走它；真仓库由编译期断言钉住，不会落到这里。
func (s *Service) SubmitCodeRequest(ctx context.Context, sc Scope, id uint64) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireCodeCentre(sc, req.Dom, uitoa(req.ID)); err != nil {
		return nil, err
	}
	if !CanTransitionCodeRequest(req.Status, CodeRequestSubmitted) {
		return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status, To: CodeRequestSubmitted}
	}
	now := time.Now()
	missing, err := s.codeDictMissing(ctx, repo, req, now)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, &codeDictMissingError{Missing: missing}
	}
	allowedFrom := CodeRequestStatusesLeadingTo(CodeRequestSubmitted)
	if sub, ok := repo.(CodeRequestSubmitter); ok {
		if _, serr := sub.SubmitCodeRequestAtomic(ctx, id, allowedFrom); serr != nil {
			// 谓词落空 / 撞键 / 锁竞争都是 errs.ErrConflict → 重读状态，报准确的
			// 409 状态错（不新造错误码）。重读失败就原样上抛。
			if errors.Is(serr, errs.ErrConflict) {
				if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil {
					return nil, &codeRequestStateError{
						RequestID: again.ID, From: again.Status, To: CodeRequestSubmitted,
					}
				}
			}
			return nil, serr
		}
	} else {
		s.log.Warn("mechops: code request repo lacks CodeRequestSubmitter; submitting in two steps (dev only)",
			slog.String("request_no", req.RequestNo))
		// ⚠️ EnsureCodeDrafts 读的是 req.Qty / req.RequestNo，所以必须在改状态之前
		// （草稿条数 = 申请数量，而不是"提交了几次"）。
		//
		// 并发下这条单可能已被别人**取消**掉了（cancel 清掉 pending 草稿并把状态改
		// cancelled）—— EnsureCodeDrafts 的"已结束"守则会拒绝造草稿（否则又造出孤儿，
		// 而且下面的 UpdateCodeRequest 没有状态谓词，会把一张 cancelled 的单写回
		// submitted）。撞上守卫时重读一次状态，报准确的 409 状态错而不是笼统的
		// mechops.conflict。
		if _, _, err := repo.EnsureCodeDrafts(ctx, req); err != nil {
			if errors.Is(err, errs.ErrConflict) {
				if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil && again.Status != req.Status {
					return nil, &codeRequestStateError{
						RequestID: again.ID, From: again.Status, To: CodeRequestSubmitted,
					}
				}
			}
			return nil, err
		}
		req.Status = CodeRequestSubmitted
		req.SubmittedAt = &now
		// 状态写入带谓词（CAS）：`draft/rejected → submitted` 必须由数据库裁决。
		//
		// 盲写（UpdateCodeRequest）会在这两个窗口里出错：并发取消已经把单改成
		// cancelled（并删掉了草稿）之后，盲写把它**复活**成 submitted 而那张单没有
		// 草稿；并发审批已经批完（approved）之后，盲写把 approved 覆盖成 submitted。
		// 谓词不成立 → 重读状态 → 准确的 409 状态错（不新造错误码）。
		if err := s.writeCodeRequestIfStatus(ctx, repo, req, allowedFrom); err != nil {
			if errors.Is(err, errs.ErrConflict) {
				if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil {
					return nil, &codeRequestStateError{
						RequestID: again.ID, From: again.Status, To: CodeRequestSubmitted,
					}
				}
			}
			return nil, err
		}
	}
	// `fresh` 仍重读一次（视图构建不变：状态/时间/赋码清单都以库里的为准）。
	fresh, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.codeRequestView(ctx, repo, fresh, now, true), nil
}

// cancelCodeRequestAtomic 走"单事务 CAS 取消"（store 的 CancelCodeRequestAtomic）。
//
// 走的是 CodeRequestStatusWriter 这个**可选**能力（见 ports.go 的说明）：生产仓库
// 实现它且由编译期断言钉住；只有替身可能不实现，那时退回旧的两步走并记一行 warn
// （= QA-R3-03 里那个有窗口的行为，替身上无所谓，但真仓库若被换掉日志里看得见）。
func (s *Service) cancelCodeRequestAtomic(ctx context.Context, repo CodeRequestRepo, req *mechops.CodeRequest) error {
	allowedFrom := CodeRequestStatusesLeadingTo(CodeRequestCancelled)
	if w, ok := repo.(CodeRequestStatusWriter); ok {
		return w.CancelCodeRequestAtomic(ctx, req.ID, allowedFrom)
	}
	s.log.Warn("mechops: code request repo lacks CodeRequestStatusWriter; cancelling in two steps (dev only)",
		slog.String("request_no", req.RequestNo))
	if _, err := repo.RemovePendingDrafts(ctx, req.ID); err != nil {
		return err
	}
	req.Status = CodeRequestCancelled
	return repo.UpdateCodeRequest(ctx, req)
}

// writeCodeRequestIfStatus 走"带状态谓词的可变列写入"（store 的
// UpdateCodeRequestIfStatus）。降级口径同 cancelCodeRequestAtomic。
func (s *Service) writeCodeRequestIfStatus(ctx context.Context, repo CodeRequestRepo,
	req *mechops.CodeRequest, allowedFrom []string) error {
	if w, ok := repo.(CodeRequestStatusWriter); ok {
		return w.UpdateCodeRequestIfStatus(ctx, req, allowedFrom)
	}
	s.log.Warn("mechops: code request repo lacks CodeRequestStatusWriter; writing status without a predicate (dev only)",
		slog.String("request_no", req.RequestNo))
	return repo.UpdateCodeRequest(ctx, req)
}

// codeDictMissing 校验三码是否都在可用字典里（空切片 = 通过）。
func (s *Service) codeDictMissing(ctx context.Context, repo CodeRequestRepo, req *mechops.CodeRequest, now time.Time) ([]CodeDictMissing, error) {
	out := make([]CodeDictMissing, 0, 3)
	if !ValidSystemCode(req.SystemCode) {
		out = append(out, CodeDictMissing{
			Field: "system_code", Value: req.SystemCode, Candidates: SystemCodes(),
		})
	}
	for _, tc := range []struct {
		field    string
		dictType string
		value    string
	}{
		{"equ_code", DictTypeEquName, req.EquCode},
		{"equ_position_code", DictTypeEquPosition, req.EquPositionCode},
	} {
		versions, err := repo.ListDictVersions(ctx, tc.dictType)
		if err != nil {
			return nil, err
		}
		if !DictHasCode(tc.dictType, tc.value, versions, now) {
			out = append(out, CodeDictMissing{
				Field: tc.field, Value: tc.value,
				Candidates: DictCandidates(tc.dictType, versions, now),
			})
		}
	}
	return out, nil
}

// CancelCodeRequest 取消一张申请单，并移除本单的 pending 草稿。
//
// 为什么删草稿而不是留成孤儿：占位码 PENDING-… 会一直占着 uk_res_code 与
// 台账列表（一条"待赋码草稿"永远不赋码），而申请单已经 cancelled —— 留着的
// 后果是台账里出现谁也删不掉的僵尸行。已 approved 的草稿**不在此列**：取消
// 在状态机里就到不了 approved（CanTransition 会拒），那是另一件事。
func (s *Service) CancelCodeRequest(ctx context.Context, sc Scope, id uint64) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireCodeCentre(sc, req.Dom, uitoa(req.ID)); err != nil {
		return nil, err
	}
	if !CanTransitionCodeRequest(req.Status, CodeRequestCancelled) {
		return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status, To: CodeRequestCancelled}
	}
	// 取消**一步**做完：CAS 改状态 + 同一事务软删 pending 草稿（store 的
	// CancelCodeRequestAtomic）。旧实现是「先删草稿、再盲写 status」两步，中间
	// 那一瞬既没有草稿也没有终态，于是（QA-R3-03）：
	//   · 并发的 EnsureCodeDrafts 看到 status ∈ open → 补回一批草稿 →
	//     cancelled + pending 的孤儿；
	//   · 并发的审批把单批成 approved 之后被盲写**覆盖成 cancelled**（数据丢失）。
	//
	// 谓词由状态机算出来（CodeRequestStatusesLeadingTo），store 不写第二份：
	// draft / submitted / rejected 三个"还活着"的状态可取消，approved / cancelled 不行。
	if err := s.cancelCodeRequestAtomic(ctx, repo, req); err != nil {
		// CAS 落空 = 这张单在读完之后被别人改成了 approved / cancelled（或硬删）。
		// 重读一次状态，回准确的 409 状态错（不新造错误码）。
		if errors.Is(err, errs.ErrConflict) {
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil {
				return nil, &codeRequestStateError{
					RequestID: again.ID, From: again.Status, To: CodeRequestCancelled,
				}
			}
		}
		return nil, err
	}
	fresh, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.codeRequestView(ctx, repo, fresh, time.Now(), true), nil
}

// ---------------------------------------------------------------------------
// §六、用例：审批 / 驳回
// ---------------------------------------------------------------------------

// 赋码重试的三个常量（设计 §5.2 / §8-3）。
//
// approveAssignAttempts = 5（首次 + 4 次重试）—— 47 r51 压测定案（docs/15 §8-3
// 的裁定）：8 并发审批同一张单，**取号在事务外**，所以撞 `uk_res_code` 的不止
// "输掉竞争的那一个"——同一瞬间读同一个 MAX 的请求会算出同一批号。r51 实测
// 5×200 + 3×409（3 个在 approveAssignAttempts=3 时就耗尽了重试）；提到 5 之后
// 这些多出来的重试正好让它们重取号成功。退避 + 抖动不变（更宽只是在同一毫秒
// 醒来的请求之间多铺开一点）。
//
// 再往上加之前先看数据：重试每多一次，失败路径就多睡 10–50ms，而"输掉竞争"
// （单已被别人批过）在下一轮 ① 的重读就收敛了，不消耗重试。
//
// 退避 = approveRetryMinDelay + rand(0..approveRetryJitterMillis) 毫秒：抖动是
// 为了让"同时撞键的两方"下一轮错开（都退避同一个固定值等于换了个时刻再撞一次）。
const (
	approveAssignAttempts    = 5
	approveRetryMinDelay     = 10 * time.Millisecond
	approveRetryJitterMillis = 40
)

// waitApproveRetry 睡一段带抖动的退避，**尊重 ctx**：ctx 取消了就没必要再等
// 这一次重试（也绝不会把"已经被取消的请求"再往库里打一轮）。
func (s *Service) waitApproveRetry(ctx context.Context) error {
	jitter := time.Duration(rand.IntN(approveRetryJitterMillis+1)) * time.Millisecond
	timer := time.NewTimer(approveRetryMinDelay + jitter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ApproveCodeRequest 通过并赋码（R-109-2 / R-109-3）。
//
// 判定顺序（刻意如此，见文件头 §3）：
//
//	① 角色（非 A → 403 CODE_APPROVE_FORBIDDEN）
//	② 四眼（approver == applicant → 403 CODE_SELF_APPROVAL）
//	③ 状态（非 submitted → 409 CODE_REQUEST_STATE_INVALID）
//
// 赋码规则：`{system}-{equ}-{position}-{seq4}`，seq4 = 同前缀既有最大序号 +1
// （4 位零填充）。同前缀的号段用尽（>9999）→ 400，绝不绕回 0001。
//
// ⚠️ **审批不校验字典**（docs/22 §4.3 第 2/5b 行）：本函数不调 DictHasCode、
// 不调 assertDictCodeUsable，赋码是 store 直写（AssignCodesAndApprove）。
// 这是刻意的 —— 字典条目停用（§4.2 D1）之后，停用**之前**已 submitted 的单
// 必须仍能批完；若在这里加字典校验，那些单会永久批不下来。别"顺手"补校验。
func (s *Service) ApproveCodeRequest(ctx context.Context, sc Scope, id uint64) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if !codeApproverAllowed(sc, req.Dom) {
		return nil, &codeForbiddenError{
			Sentinel: ErrCodeApproveForbidden, Code: DenyNoKey, Center: req.Dom,
			TargetType: TargetCodeRequest, TargetID: uitoa(req.ID),
			Message: "只有运维管理员（A）能审批编码申请",
		}
	}
	if req.ApplicantID != 0 && req.ApplicantID == sc.UserID {
		return nil, &codeForbiddenError{
			Sentinel: ErrCodeSelfApproval, Code: DenyNoKey, Center: req.Dom,
			TargetType: TargetCodeRequest, TargetID: uitoa(req.ID),
			Message: "申请人不能审批自己的编码申请（四眼原则）",
		}
	}
	if !CanTransitionCodeRequest(req.Status, CodeRequestApproved) {
		return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status, To: CodeRequestApproved}
	}
	now := time.Now()
	// 取号在**事务外**（MaxResourceCodeSeq 读的是库里的现状），所以两个并发审批
	// 可以算出同一批号 —— 输的一方撞 `uk_res_code`、事务整单回滚。回滚后草稿仍是
	// pending、单仍是 submitted，**重取号重试是安全的**，而且重试必须重新读号
	// （拿同一个号再撞一次只是白跑）。这就是这一层循环的全部内容：
	//
	//	重试谓词只有 ErrCodeSeqConflict（撞键）；输掉竞争（别的 ErrConflict）
	//	不重试 —— 那种情况下重试只会反复看到一个已决状态。
	for attempt := 1; attempt <= approveAssignAttempts; attempt++ {
		// ① 重读：三重作用 —— 读最新状态（别人赢了就是 approved，准确收敛成
		//    409 code_request_state_invalid）、给 EnsureCodeDrafts 最新的 qty、
		//    避免把"我已经被批过了"当成撞键再去重试。
		cur, err := repo.GetCodeRequest(ctx, id)
		if err != nil {
			return nil, err
		}
		req = cur
		// ② 状态已不是 submitted：别人批过/取消/驳回了。直接给准确的 409，
		//    不再多跑一轮。
		if req.Status != CodeRequestSubmitted {
			return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status, To: CodeRequestApproved}
		}
		// ③ 草稿对齐（幂等）：提交后草稿可能被删掉，或字典/数量改过。少补多删，
		//    免得"批了 3 个号但只有 2 条草稿"。
		//
		//    EnsureCodeDrafts 有两种 ErrConflict，必须分开：
		//      ①「这张单已 approved / cancelled」—— store 的新守卫（r52 孤儿草稿的
		//         修复）。这正是"竞争方已经批完了"，要的是**准确的 409 状态错**，
		//         而不是再睡 4 轮退避重试；
		//      ②「PENDING- 占位码被并发的另一单抢了」—— 可重试条件（下一轮就地
		//         复用既有草稿，不会重复建）。
		//    先复查状态把 ① 收敛掉，剩下的按 ② 重试（有界）。
		if _, _, err := repo.EnsureCodeDrafts(ctx, req); err != nil {
			if !errors.Is(err, errs.ErrConflict) {
				return nil, err
			}
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil && again.Status != CodeRequestSubmitted {
				return nil, &codeRequestStateError{RequestID: again.ID, From: again.Status, To: CodeRequestApproved}
			}
			if attempt == approveAssignAttempts {
				return nil, err
			}
			s.log.Warn("mechops: code drafts collided, retrying",
				slog.String("request_no", req.RequestNo), slog.Int("attempt", attempt))
			if werr := s.waitApproveRetry(ctx); werr != nil {
				return nil, werr
			}
			continue
		}
		drafts, err := repo.ListCodeDrafts(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		if len(drafts) == 0 {
			// 草稿清零不一定是数据问题：③ 与 ④ 之间是一个窗口，竞争的另一个请求
			// 正好在这一瞬把这张单批完了（草稿随单一起从 pending 变 approved）。
			// 那种情况下"没有 pending 草稿"是**结果**而不是**原因** —— 报 400
			// 「没有草稿」会同时把两件事说错：状态码（并发失败方该收敛成 409）与
			// 文案（单不是没草稿，是已经被别人批完了）。所以先复查单状态：
			// 已批/已取消 → 准确的 409 状态错；仍是 submitted 才是真数据问题。
			//
			// 这同一形状在下面"撞键以外的 ErrConflict"分支已经用过一次。
			// （QA-R3-01：`TestQAR3ApproveDraftGoneRaceConvergesToStateError` 钉这条。）
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil && again.Status != CodeRequestSubmitted {
				return nil, &codeRequestStateError{RequestID: again.ID, From: again.Status, To: CodeRequestApproved}
			}
			return nil, invalid("code request %s has no pending draft to assign", req.RequestNo)
		}
		prefix := req.SystemCode + "-" + req.EquCode + "-" + req.EquPositionCode + "-"
		maxSeq, err := repo.MaxResourceCodeSeq(ctx, prefix)
		if err != nil {
			return nil, err
		}
		base, err := NextSeq4(maxSeq)
		if err != nil {
			return nil, err
		}
		posName := s.codeDictName(ctx, repo, DictTypeEquPosition, req.EquPositionCode)
		assignments := make([]CodeAssignment, 0, len(drafts))
		codes := make([]string, 0, len(drafts))
		resourceIDs := make([]uint64, 0, len(drafts))
		for i, d := range drafts {
			seq := base + i
			if seq > MaxCodeSeq {
				return nil, invalid("省标主码号段 %s 已用尽（上限 %d），无法为 %d 条草稿全部分配序号",
					prefix, MaxCodeSeq, len(drafts))
			}
			code := fmt.Sprintf("%s%04d", prefix, seq)
			codes = append(codes, code)
			resourceIDs = append(resourceIDs, d.ID)
			assignments = append(assignments, CodeAssignment{
				ResourceID: d.ID, Code: code,
				EquipNameCode: req.EquCode, EquipPositionCode: req.EquPositionCode,
				EquipPosition: posName,
			})
		}
		approverID := sc.UserID
		req.Status = CodeRequestApproved
		req.ApproverID = &approverID
		req.Approver = sc.UserName
		req.ApprovedAt = &now
		req.AssignedCodesJSON = mechops.MarshalStringList(codes)
		req.AssignedResourceIDsJSON = MarshalUintList(resourceIDs)
		// ④ 单事务落库（草稿 CAS + 申请单 CAS）。
		err = repo.AssignCodesAndApprove(ctx, req, assignments)
		if err == nil {
			break
		}
		if errors.Is(err, ErrCodeSeqConflict) {
			if attempt == approveAssignAttempts {
				// 重试耗尽：409 mechops.conflict（不新造错误码）。
				return nil, err
			}
			s.log.Warn("mechops: code seq collided, retrying",
				slog.String("request_no", req.RequestNo),
				slog.Int("attempt", attempt),
				slog.String("prefix", prefix))
			if werr := s.waitApproveRetry(ctx); werr != nil {
				return nil, werr
			}
			continue
		}
		if errors.Is(err, errs.ErrConflict) {
			// 撞键以外的冲突 = 我输了竞争。先复查单状态：已被批过 → 报准确的
			// 409 状态错（code_request_state_invalid）；否则原样返回。
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil && again.Status != CodeRequestSubmitted {
				return nil, &codeRequestStateError{RequestID: again.ID, From: again.Status, To: CodeRequestApproved}
			}
			return nil, err
		}
		return nil, err
	}
	fresh, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.codeRequestView(ctx, repo, fresh, now, true), nil
}

// RejectCodeRequest 驳回一张待审批的申请单。
//
// reason 必填（空 → 400）：驳回是申请人**唯一**能拿到的反馈，没有原因的驳回
// 会让他原样再提一次 —— 那条环路对双方都是纯损耗。草稿保持 pending（不删）：
// 申请人改完重提时 EnsureCodeDrafts 会就地对齐，删了要重建、还可能换号。
func (s *Service) RejectCodeRequest(ctx context.Context, sc Scope, id uint64, reason string) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if !codeApproverAllowed(sc, req.Dom) {
		return nil, &codeForbiddenError{
			Sentinel: ErrCodeApproveForbidden, Code: DenyNoKey, Center: req.Dom,
			TargetType: TargetCodeRequest, TargetID: uitoa(req.ID),
			Message: "只有运维管理员（A）能驳回编码申请",
		}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, invalid("reject_reason is required")
	}
	if len(reason) > MaxRejectReasonLen {
		return nil, invalid("reject_reason is too long (max %d)", MaxRejectReasonLen)
	}
	if !CanTransitionCodeRequest(req.Status, CodeRequestRejected) {
		return nil, &codeRequestStateError{RequestID: req.ID, From: req.Status, To: CodeRequestRejected}
	}
	approverID := sc.UserID
	req.Status = CodeRequestRejected
	req.ApproverID = &approverID
	req.Approver = sc.UserName
	req.RejectReason = reason
	// 状态写入带谓词（submitted → rejected）：并发审批刚批完时，盲写会把 approved
	// 覆盖成 rejected（与取消的 QA-R3-03 形态 B 同一类：**盲写覆盖已决状态**）。
	if err := s.writeCodeRequestIfStatus(ctx, repo, req,
		CodeRequestStatusesLeadingTo(CodeRequestRejected)); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			if again, gerr := repo.GetCodeRequest(ctx, id); gerr == nil {
				return nil, &codeRequestStateError{
					RequestID: again.ID, From: again.Status, To: CodeRequestRejected,
				}
			}
		}
		return nil, err
	}
	fresh, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.codeRequestView(ctx, repo, fresh, time.Now(), true), nil
}

// ---------------------------------------------------------------------------
// §七、用例：列表与详情
// ---------------------------------------------------------------------------

// ListCodeRequests 返回申请单分页（按 Scope 的 dom 过滤）。
func (s *Service) ListCodeRequests(ctx context.Context, sc Scope, f CodeRequestFilter) ([]*CodeRequestView, int64, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, 0, err
	}
	f.Page.Normalize()
	if f.Status != "" && !IsValidCodeRequestStatus(f.Status) {
		return nil, 0, invalid("status must be one of %v", AllCodeRequestStatuses())
	}
	domains, _ := domFilter(sc)
	if f.Dom != "" {
		// dom 是**筛选**不是授权：不在授权中心里 → 空集（不是 403，也不是忽略）。
		if !domAllowed(sc, f.Dom) {
			return []*CodeRequestView{}, 0, nil
		}
		domains = []string{f.Dom}
	}
	rows, total, err := repo.ListCodeRequests(ctx, CodeRequestQuery{
		Page: f.Page, Domains: domains, Status: f.Status, Keyword: strings.TrimSpace(f.Keyword),
	})
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	out := make([]*CodeRequestView, 0, len(rows))
	for _, r := range rows {
		out = append(out, s.codeRequestView(ctx, repo, r, now, false))
	}
	return out, total, nil
}

// GetCodeRequest 返回一张申请单的详情（含草稿 id 与赋码清单）。
func (s *Service) GetCodeRequest(ctx context.Context, sc Scope, id uint64) (*CodeRequestView, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	req, err := repo.GetCodeRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, req.Dom); err != nil {
		return nil, withBusiness(withTarget(err, TargetCodeRequest, uitoa(req.ID)), "codeRequest.read")
	}
	return s.codeRequestView(ctx, repo, req, time.Now(), true), nil
}

// ---------------------------------------------------------------------------
// §八、用例：字典版本
// ---------------------------------------------------------------------------

// CodeDictVersionInput is the body of POST /code-dict/versions.
//
// AddedCodes 与 DeprecatedCodes **至少一个非空**（docs/22 §4.4 的 ②′）：停用一版
// 本来就可以没有新增（`equ_name v3` 就是 added=[] + deprecated=8 条基线）。
// 两列都 ≤200 条；同一个码不能既在 added 又在 deprecated 里（②″）。
type CodeDictVersionInput struct {
	DictType        string      `json:"dict_type"`
	AddedCodes      []DictEntry `json:"added_codes"`
	DeprecatedCodes []DictEntry `json:"deprecated_codes,omitempty"`
	EffectiveAt     *time.Time  `json:"effective_at,omitempty"`
	Remark          string      `json:"remark"`
	ExpectedVersion string      `json:"expected_version"`
}

// ListCodeDictVersions 返回字典版本（dictType 空 = 全部；按 version 倒序）。
func (s *Service) ListCodeDictVersions(ctx context.Context, sc Scope, dictType string) ([]*mechops.CodeDictVersion, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	dictType = strings.TrimSpace(dictType)
	if dictType != "" && !IsValidDictType(dictType) {
		return nil, invalid("dict_type must be one of %v", AllDictTypes())
	}
	return repo.ListDictVersions(ctx, dictType)
}

// AddCodeDictVersion 追加一个字典版本（**仅 A**，R-109-6）。
//
// 校验顺序（docs/22 §4.4，**不要换**）：
//
//	①   闭集 —— dict_type 必须在五值闭集里；
//	②′  两个清单至少一个非空、各自 ≤200（放宽了 R-109-6 那条"added_codes 必须
//	    ≥1"：停用一版可以没有新增）；
//	②″  同一个码不能在同一版里既新增又停用（400，自相矛盾）；
//	③   逐条 added：形状 / name / 批内重复 / 库内重复（**含未生效版本**，见
//	    DictCodeExists）+ ③″ added 的码**不得已停用**（D3：停用不可逆）；
//	③′  逐条 deprecated：形状 / **必须已存在** / **不得已停用**（重复停用 → 409
//	    mechops.code_dict_duplicate，不新增错误码）；
//	④   乐观锁 —— expected_version 与当前最新不一致 → 409（两个 A 同时加版本时，
//	    后到的那个必须知道"已经有人先加了一版"，否则会静默把别人的条目挤到上一版）。
//
// 停用为什么只能"停一次且不可逆"（§4.8）：版本表没有 UPDATE 路径、判定是集合
// 运算、DictCodeExists 又看全历史 —— 一旦允许"停用后再 added"，同一个码就会同时
// 躺在停用集与新增集里，"谁赢"变成一条隐式规则。
func (s *Service) AddCodeDictVersion(ctx context.Context, sc Scope, in CodeDictVersionInput) (*mechops.CodeDictVersion, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	if !codeAdminAnywhere(sc) {
		return nil, &codeForbiddenError{
			Sentinel: ErrCodeApproveForbidden, Code: DenyNoKey,
			TargetType: "code_dict_version",
			Message:    "只有运维管理员（A）能新增编码字典版本",
		}
	}
	dictType := strings.TrimSpace(in.DictType)
	if !IsValidDictType(dictType) {
		return nil, invalid("dict_type must be one of %v", AllDictTypes())
	}
	// ②′ 至少一个非空（放宽原「added_codes 必须 ≥1」）。
	if len(in.AddedCodes) == 0 && len(in.DeprecatedCodes) == 0 {
		return nil, invalid("added_codes or deprecated_codes must contain at least one entry")
	}
	if len(in.AddedCodes) > 200 {
		return nil, invalid("added_codes must not exceed 200 entries in one version")
	}
	if len(in.DeprecatedCodes) > 200 {
		return nil, invalid("deprecated_codes must not exceed 200 entries in one version")
	}
	remark := strings.TrimSpace(in.Remark)
	if len(remark) > MaxRemarkLen {
		return nil, invalid("remark is too long (max %d)", MaxRemarkLen)
	}
	existing, err := repo.ListDictVersions(ctx, dictType)
	if err != nil {
		return nil, err
	}
	// ②″ 同一个码不能既新增又停用（先摊出本次的停用码集合，added 才查得动）。
	deprecatedInPayload := make(map[string]struct{}, len(in.DeprecatedCodes))
	for _, e := range in.DeprecatedCodes {
		if code := strings.TrimSpace(e.Code); code != "" {
			deprecatedInPayload[code] = struct{}{}
		}
	}
	// 库内**已停用**的码（含未生效版本的停用：那一版明天生效，今天也不许 added，
	// 否则明天开始这个码同时"被停用"又"被新增"）。
	alreadyDeprecated := map[string]struct{}{}
	for _, e := range DictDeprecatedAll(dictType, existing) {
		alreadyDeprecated[e.Code] = struct{}{}
	}
	// ③ 重复：先查库内（含未生效版本），再查本次 payload 内部的自重复。
	batch := make([]DictEntry, 0, len(in.AddedCodes))
	seen := map[string]struct{}{}
	for _, e := range in.AddedCodes {
		code := strings.TrimSpace(e.Code)
		name := strings.TrimSpace(e.Name)
		if !ValidDictCode(dictType, code) {
			return nil, invalid("code %q is not a valid %s code", code, dictType)
		}
		if name == "" {
			return nil, invalid("name is required for code %q", code)
		}
		if len(name) > 128 {
			return nil, invalid("name is too long for code %q (max 128)", code)
		}
		if _, both := deprecatedInPayload[code]; both {
			return nil, invalid("code %q cannot be added and deprecated in the same version", code)
		}
		if _, dup := seen[code]; dup {
			return nil, &codeDictDuplicateError{DictType: dictType, Code: code}
		}
		// ③″ D3：停用不可逆 —— 停用过的码不能靠一行新版本"复活"。
		if _, stopped := alreadyDeprecated[code]; stopped {
			return nil, &codeDictDuplicateError{DictType: dictType, Code: code}
		}
		if DictCodeExists(dictType, code, existing) {
			return nil, &codeDictDuplicateError{DictType: dictType, Code: code}
		}
		seen[code] = struct{}{}
		batch = append(batch, DictEntry{Code: code, Name: name})
	}
	// ③′ 逐条 deprecated：形状 / 必须已存在 / 不得已停用。
	deprecated := make([]DictEntry, 0, len(in.DeprecatedCodes))
	stoppedSeen := map[string]struct{}{}
	for _, e := range in.DeprecatedCodes {
		code := strings.TrimSpace(e.Code)
		if !ValidDictCode(dictType, code) {
			return nil, invalid("code %q is not a valid %s code", code, dictType)
		}
		name := strings.TrimSpace(e.Name)
		if name == "" {
			// name 缺省从字典里派生：§4.1 要的"停用当时的名称"就是库里现在的名字
			// （调用方只给 code 时不该因此失败 —— 它必须已存在，名字一定查得到）。
			name = DictEntryNameOf(dictType, code, existing)
		}
		if name == "" {
			return nil, invalid("name is required for code %q", code)
		}
		if len(name) > 128 {
			return nil, invalid("name is too long for code %q (max 128)", code)
		}
		if _, dup := stoppedSeen[code]; dup {
			return nil, &codeDictDuplicateError{DictType: dictType, Code: code}
		}
		if !DictCodeExists(dictType, code, existing) {
			// 停一个字典里没有的码 = 记了一条永远不会生效的停用记录（且它永远
			// 不可逆）→ 当场拒绝，让人回去核对清单。
			return nil, invalid("code %q does not exist in the %s dictionary", code, dictType)
		}
		if _, stopped := alreadyDeprecated[code]; stopped {
			return nil, &codeDictDuplicateError{DictType: dictType, Code: code}
		}
		stoppedSeen[code] = struct{}{}
		deprecated = append(deprecated, DictEntry{Code: code, Name: name})
	}
	// ④ 乐观锁。
	current, err := repo.MaxDictVersion(ctx, dictType)
	if err != nil {
		return nil, err
	}
	expected := strings.TrimSpace(in.ExpectedVersion)
	if expected != "" && expected != current {
		return nil, &codeDictVersionConflictError{DictType: dictType, Expected: expected, Current: current}
	}
	effectiveAt := time.Now()
	if in.EffectiveAt != nil && !in.EffectiveAt.IsZero() {
		effectiveAt = *in.EffectiveAt
	}
	// 停用列写 "[]" 而不是 NULL：写侧一律给确定的空（§4.1 的写侧纪律，旧行才是
	// NULL —— 那是加列之前写进去的行）。
	deprecatedJSON := DictEntriesJSON(deprecated)
	ver := &mechops.CodeDictVersion{
		DictType:            dictType,
		Version:             NextDictVersion(current),
		AddedCodesJSON:      DictEntriesJSON(batch),
		DeprecatedCodesJSON: &deprecatedJSON,
		EffectiveAt:         effectiveAt,
		OwnerID:             sc.UserID,
		Owner:               sc.UserName,
		Remark:              remark,
	}
	if err := repo.CreateDictVersion(ctx, ver); err != nil {
		// 唯一键兜底：两个并发的新增版本都会算出同一个 v{n+1}，后到的那个撞索引
		// → 翻译成版本冲突（而不是 mechops.conflict）：他能做的动作是"重新拉
		// 最新版本再提交"，与乐观锁失败**完全同一件事**。
		if isDuplicate(err) {
			latest, lerr := repo.MaxDictVersion(ctx, dictType)
			if lerr != nil {
				latest = ""
			}
			return nil, &codeDictVersionConflictError{DictType: dictType, Expected: ver.Version, Current: latest}
		}
		return nil, err
	}
	return ver, nil
}

// ---------------------------------------------------------------------------
// §九、用例：编码查询与导出
// ---------------------------------------------------------------------------

// QueryCodes 按 编码 / 名称 / 位置码（可选旧码）查询，带域过滤。**纯读**。
//
// 空关键字返回空列表（不是"全部"）：一个没敲任何字的查询框不该把整张台账
// 拉回来；无命中返回**单行 exists=false**（见 CodeQueryRow 的注释）。
func (s *Service) QueryCodes(ctx context.Context, sc Scope, in CodeQueryInput) ([]CodeQueryRow, error) {
	repo, err := s.codeRequestRepo()
	if err != nil {
		return nil, err
	}
	keyword := strings.TrimSpace(in.Keyword)
	if keyword == "" {
		return []CodeQueryRow{}, nil
	}
	domains, restrict := s.codeQueryDomains(sc, strings.TrimSpace(in.Dom))
	if restrict && len(domains) == 0 {
		// 指定的 dom 不在授权范围 / 调用者没有任何中心 → 空集（fail-closed）。
		return []CodeQueryRow{}, nil
	}
	rows, err := repo.QueryResourcesByCode(ctx, domains, keyword, in.IncludeLegacy, codeQueryRowLimit)
	if err != nil {
		return nil, err
	}
	siteNames := s.codeQuerySiteNames(ctx, domains)
	if len(rows) == 0 {
		return []CodeQueryRow{{
			Code: keyword, FormatOK: ValidateProvinceCode(keyword), Exists: false,
			Name: "—", TypeCode: "—", Dom: dashIfEmpty(strings.TrimSpace(in.Dom)),
			LifecycleState: "", CodeState: "", SiteName: "—",
		}}, nil
	}
	low := strings.ToLower(keyword)
	out := make([]CodeQueryRow, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		FillStdStatus(r)
		codeState := r.CodeState
		if codeState == "" {
			codeState = CodeStateApproved
		}
		out = append(out, CodeQueryRow{
			Code:           r.ResourceCode,
			FormatOK:       ValidateProvinceCode(r.ResourceCode),
			Exists:         true,
			LegacyMatched:  legacyMatched(r, low),
			ResourceID:     r.ID,
			Name:           r.Name,
			TypeCode:       r.ResourceType,
			Dom:            r.Dom,
			LifecycleState: r.LifecycleState,
			CodeState:      codeState,
			SiteName:       dashIfEmpty(siteNames[r.SiteID]),
			StdStatus:      r.StdStatus,
			LegacyCode:     r.LegacyCode,
		})
	}
	return out, nil
}

// legacyMatched 判断这一行是不是"靠旧码命中的"：只有旧码包含关键字、而主码 /
// 名称 / 位置码都不包含时才算 —— 两处都命中时它是"新码命中"，标成旧码命中
// 会让过渡期的提示语误报（"已换码"而其实扫的就是新码）。
func legacyMatched(r *mechops.Resource, lowKeyword string) bool {
	if r.LegacyCode == "" || lowKeyword == "" {
		return false
	}
	hit := func(s string) bool { return s != "" && strings.Contains(strings.ToLower(s), lowKeyword) }
	if hit(r.ResourceCode) || hit(r.Name) || hit(r.EquipPositionCode) {
		return false
	}
	return hit(r.LegacyCode)
}

// dashIfEmpty 把空串渲染成破折号（与演示工程的 CodeQueryRow 一致：
// "—" 表示"这条没有值"，而空串在表格里看起来像"没加载出来"）。
func dashIfEmpty(v string) string {
	if strings.TrimSpace(v) == "" {
		return "—"
	}
	return v
}

// codeQueryDomains 解析编码查询的域范围。
//
// 返回 (domains, restrict)：restrict=true 表示"已经有一个确定的中心集合"
// （可能是空集合 = 匹配不到任何行）。Domains 为 nil 表示不限中心（超管）。
func (s *Service) codeQueryDomains(sc Scope, dom string) ([]string, bool) {
	if dom != "" {
		if !domAllowed(sc, dom) {
			return []string{}, true
		}
		return []string{dom}, true
	}
	domains, limited := domFilter(sc)
	if limited {
		return domains, true
	}
	return nil, false
}

// codeQuerySiteNames 取一次站点名映射（编码查询只回显站点名，不做导航）。
// 站点端口没装配时返回空映射：站点名是展示增强，缺它不该让查询失败。
func (s *Service) codeQuerySiteNames(ctx context.Context, domains []string) map[uint64]string {
	out := map[uint64]string{}
	if s.dep.Sites == nil {
		return out
	}
	sites, err := s.dep.Sites.AllSites(ctx, domains)
	if err != nil {
		return out
	}
	for _, site := range sites {
		if site != nil {
			out[site.ID] = site.NameZh
		}
	}
	return out
}

// ExportCodes 返回要导出的编码查询行（CSV 渲染与审计留痕在 adapter）。
//
// 导出权在用例里复核一次（CODE_EXPORT_FORBIDDEN）：路由守卫（resources:export）
// 挡 HTTP 调用方，但用例也可能被脚本直接调用 —— 那时没有守卫。
func (s *Service) ExportCodes(ctx context.Context, sc Scope, in CodeQueryInput) ([]CodeQueryRow, error) {
	if !codeExportAllowed(sc) {
		return nil, errCodeExportForbidden()
	}
	return s.QueryCodes(ctx, sc, in)
}

// ---------------------------------------------------------------------------
// §十、存量回填的 dry-run 规划（T-66b 的纯逻辑一半）
// ---------------------------------------------------------------------------

// ProvinceCodePlanRow 是一条"旧码 → 新省标主码"的映射（dry-run 输出）。
type ProvinceCodePlanRow struct {
	ResourceID   uint64 `json:"resource_id"`
	Dom          string `json:"dom"`
	Name         string `json:"name"`
	OldCode      string `json:"old_code"`
	NewCode      string `json:"new_code"`
	ConflictNote string `json:"conflict_note,omitempty"`
}

// PlanProvinceCodeAssignments 对一批存量资源 dry-run 出"如果现在按 PD-02 重赋
// 主码，每一台会拿到什么号"。
//
// **不落库、不改任何 resource_code**（T-66 的边界：主码全量重赋是独立变更，
// 先 dry-run 评审再按中心分批执行，见设计 §6.2 / R5）。这里只做纯计算，好让它
// 可以在隔离库上反复跑、也可以在评审会上直接对着输出逐行核。
//
// 规则与 ApproveCodeRequest 完全一致（同前缀取最大序号 +1 顺延），所以
// "dry-run 看到的号 = 真跑时的号"（前提是没有并发的新申请单在插号 —— 这也是
// 重赋要按中心分批、每批一个事务的原因）。
//
// 跳过（不进计划）的行：
//
//	resource_code 已是合法省标主码      → 无需重赋，写进 SkippedExisting
//	缺 system/equ/position 三段之一     → 算不出目标码，写进 SkippedMissing
//	地址/资源类型无法定段（system 闭集外）→ 同上
func PlanProvinceCodeAssignments(rows []*mechops.Resource, systemOf func(r *mechops.Resource) string) (plan []ProvinceCodePlanRow, skippedExisting, skippedMissing int) {
	used := map[string]int{}
	// 先收所有合法省标主码的当前最大序号，避免规划出来的号与既有码撞。
	for _, r := range rows {
		if r == nil {
			continue
		}
		if ValidateProvinceCode(r.ResourceCode) {
			if i := strings.LastIndex(r.ResourceCode, "-"); i > 0 {
				prefix := r.ResourceCode[:i+1]
				if n, ok := CodeSeqOf(prefix, r.ResourceCode); ok && n > used[prefix] {
					used[prefix] = n
				}
			}
		}
	}
	for _, r := range rows {
		if r == nil {
			continue
		}
		if ValidateProvinceCode(r.ResourceCode) {
			skippedExisting++
			continue
		}
		system := ""
		if systemOf != nil {
			system = systemOf(r)
		}
		equ, pos := strings.ToUpper(strings.TrimSpace(r.EquipNameCode)), strings.ToUpper(strings.TrimSpace(r.EquipPositionCode))
		if !ValidSystemCode(system) || !ValidDictCode(DictTypeEquName, equ) || !ValidDictCode(DictTypeEquPosition, pos) {
			skippedMissing++
			continue
		}
		prefix := system + "-" + equ + "-" + pos + "-"
		seq := used[prefix] + 1
		if seq > MaxCodeSeq {
			skippedMissing++
			continue
		}
		used[prefix] = seq
		newCode := fmt.Sprintf("%s%04d", prefix, seq)
		plan = append(plan, ProvinceCodePlanRow{
			ResourceID: r.ID, Dom: r.Dom, Name: r.Name,
			OldCode: r.ResourceCode, NewCode: newCode,
		})
	}
	sort.Slice(plan, func(i, j int) bool { return plan[i].ResourceID < plan[j].ResourceID })
	return plan, skippedExisting, skippedMissing
}
