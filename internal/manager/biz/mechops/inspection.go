package mechops

// ---------------------------------------------------------------------------
// T-34 / FR-501 巡检：scope 与 check_items 的解析、终态派生、write_verify 矩阵
//
// 这个文件只放**纯逻辑**：JSON 结构、闭集、派生规则、报告生成。读写库在
// inspection_uc.go，调度在 inspection_loop.go，存储实现在 store/inspection.go。
//
// 六条最容易写错的边界，逐条写在这里（改之前先读
// deliverables/T-34-增量设计-v1.0.md）：
//
//  1. **scope 全空 = 400，不许"善意地"退化成扫全部设备**。空 scope 是最危险的
//     一种"看起来合法"的输入（一次巡检扫全网设备）。
//  2. **scope 是 5 个选择器的并集**，写入时只存选择器，**执行时**才解析成设备
//     清单（设备会增删，写入时固化的清单会立刻过期）。
//  3. **坏 JSON 只废掉那个计划/那一项，绝不 panic**。调度器是"一个计划坏了就
//     跳过它"的循环，一次 panic 会让**所有计划**停摆。
//  4. **abnormal ≠ failed**。找到了问题是巡检成功。
//  5. **write_verify 是项类型，不是独立流程**；dry-run 路径**连下发端口都不碰**。
//  6. **终态由服务端派生**，客户端传的 state 一律不信（它在补传时手里没有最新
//     的计划）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// InspectionRunTimeout 是"卡在 running"的回收阈值（§5.3）。
	//
	// 2h = "一个班次内完成一次巡查"的最长合理时长。超时被推到
	// aborted(timeout_reaped)，**不加第五个终态**。
	InspectionRunTimeout = 2 * time.Hour

	// InspectionScopeMaxResources 是单次执行解析出的设备上限（§6.1）。
	//
	// 超出 → **截断**并置 degraded=scope_truncated，不报错：运维配了一个大范围
	// 不该让整个计划失败。
	InspectionScopeMaxResources = 2000

	// InspectionCheckItemsMax 是一份计划的检查项上限（§6.2）。
	InspectionCheckItemsMax = 100

	// inspectionRunFinishedTolerance 是 finished_at 允许超前 now 的容差（§7.1 ②）。
	// 现场手机时钟可能快几分钟，直接拒收会让补传永远失败。
	inspectionRunFinishedTolerance = 5 * time.Minute
)

// ---------------------------------------------------------------------------
// scope_json
// ---------------------------------------------------------------------------

// InspectionScope 是 scope_json 的 5 个选择器。**语义是并集**（去重后取并），
// 任一选择器命中即纳入。
type InspectionScope struct {
	// ResourceIDs 直指设备。
	ResourceIDs []uint64 `json:"resource_ids,omitempty"`
	// ResourceTypes 按类型（13 类 resource_type 的闭集，写入时校验）。
	ResourceTypes []string `json:"resource_types,omitempty"`
	// SectionCode 按路段。
	SectionCode string `json:"section_code,omitempty"`
	// SiteIDs 按站点**子树**（含自己与全部后代）。
	SiteIDs []uint64 `json:"site_ids,omitempty"`
	// FaIDs 按功能体（成员展开）。
	FaIDs []uint64 `json:"fa_ids,omitempty"`
}

// IsEmpty 报告 5 个选择器是否**全空**。
//
// 全空即非法：空 scope 等于"扫全网设备"。禁止"空 = 全量"的默认语义 ——
// 那是运维事故的经典形状。
func (s InspectionScope) IsEmpty() bool {
	return len(s.ResourceIDs) == 0 && len(s.ResourceTypes) == 0 &&
		strings.TrimSpace(s.SectionCode) == "" && len(s.SiteIDs) == 0 && len(s.FaIDs) == 0
}

// normalize 去空白、去重、排序（写入前的规范化，让落库的 JSON 可比较）。
func (s InspectionScope) normalize() InspectionScope {
	out := InspectionScope{
		SectionCode: strings.TrimSpace(s.SectionCode),
	}
	out.ResourceIDs = dedupeSortedIDs(s.ResourceIDs)
	out.SiteIDs = dedupeSortedIDs(s.SiteIDs)
	out.FaIDs = dedupeSortedIDs(s.FaIDs)
	seen := map[string]bool{}
	for _, t := range s.ResourceTypes {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out.ResourceTypes = append(out.ResourceTypes, t)
	}
	sort.Strings(out.ResourceTypes)
	return out
}

// dedupeSortedIDs 去重 + 升序（0 不是合法主键，直接丢掉）。
func dedupeSortedIDs(in []uint64) []uint64 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[uint64]bool, len(in))
	out := make([]uint64, 0, len(in))
	for _, id := range in {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ParseInspectionScope 解析落库的 scope_json。
//
// **不 panic**：坏 JSON 返回 errs.ErrInvalid，调用方（Pass A / 用例）据此把该
// 计划标成 runnable=false 并 Warn，然后继续处理下一个计划。
func ParseInspectionScope(raw string) (InspectionScope, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return InspectionScope{}, fmt.Errorf("%w: scope_json is empty", errs.ErrInvalid)
	}
	// 解到指针：`null` 不是"空对象"，它是"没有 scope"。两者都会扫全网，
	// 都必须被拒 —— 用指针才分得出来（结构体上 null 是静默 no-op）。
	var parsed *InspectionScope
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return InspectionScope{}, fmt.Errorf("%w: scope_json: %w", errs.ErrInvalid, err)
	}
	if parsed == nil {
		return InspectionScope{}, fmt.Errorf("%w: scope_json is null", errs.ErrInvalid)
	}
	return parsed.normalize(), nil
}

// ValidateInspectionScope 是写入时的校验（POST/PATCH → 400）。
func ValidateInspectionScope(s InspectionScope) (InspectionScope, error) {
	out := s.normalize()
	if out.IsEmpty() {
		// 前端按 `mechops.empty_scope` 给出"至少选一个范围"的提示。
		return InspectionScope{}, fmt.Errorf("%w: mechops.empty_scope", errs.ErrInvalid)
	}
	for _, t := range out.ResourceTypes {
		if len(t) > 64 {
			return InspectionScope{}, fmt.Errorf("%w: resource_types entry %q exceeds 64 characters", errs.ErrInvalid, t)
		}
	}
	if len(out.ResourceIDs) > InspectionScopeMaxResources ||
		len(out.SiteIDs) > InspectionScopeMaxResources || len(out.FaIDs) > InspectionScopeMaxResources {
		return InspectionScope{}, fmt.Errorf(
			"%w: scope selector exceeds %d ids; use section_code or resource_types instead",
			errs.ErrInvalid, InspectionScopeMaxResources)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// check_items_json
// ---------------------------------------------------------------------------

// CheckTarget 是 type=metric 项的引用：指向 mechops_metric_defs 的**自然键**
// （resource_type + metric_name），**不存 id**：id 会随重建漂移。
type CheckTarget struct {
	ResourceType string `json:"resource_type,omitempty"`
	MetricName   string `json:"metric_name,omitempty"`
}

// CheckItem 是一个检查项（闭集 4 型）。
type CheckItem struct {
	// Code 是计划内唯一的稳定标识，补传的 results 靠它对齐。
	Code  string `json:"code"`
	Title string `json:"title,omitempty"`
	// Type ∈ {metric, photo, manual, write_verify}。
	Type   string       `json:"type"`
	Target *CheckTarget `json:"target,omitempty"`
	// Expect 是期望值（自由文本，由执行者对照）。**本期不自动判定**
	// （自动判定需要阈值方向/窗口/聚合语义，那会造第二套判定引擎）。
	Expect string `json:"expect,omitempty"`
	// Required=false 表示该项可跳过而不影响 completed。
	Required bool `json:"required"`
}

// CheckResult 是一项的结论（补传的 results[] 与落库的 results_json 同形）。
type CheckResult struct {
	Code string `json:"code"`
	// State ∈ {ok, abnormal, skipped, dry_run, failed}。
	State string `json:"state"`
	// Detail 是给人看的说明（演练时写"将对 X 执行 Y"）。
	Detail string `json:"detail,omitempty"`
	// AttachmentRef 是照片引用（照片本体走 T-39 的离线队列，本期只存引用）。
	AttachmentRef string `json:"attachment_ref,omitempty"`
	// UnknownItem 标记"补传里出现了计划里没有的 code"。
	//
	// 保留但标出来，**不静默接受**：断网执行时客户端手里没有最新计划，
	// 计划可能被改过（设计 §7.1 ⑤）。这一位由服务端置，客户端传什么都不看。
	UnknownItem bool `json:"unknown_item,omitempty"`
}

// IsKnownInspectionItemType 报告一个 type 是否在闭集内。
func IsKnownInspectionItemType(t string) bool {
	switch t {
	case mechops.InspectionItemMetric, mechops.InspectionItemPhoto,
		mechops.InspectionItemManual, mechops.InspectionItemWriteVerify:
		return true
	default:
		return false
	}
}

// IsKnownCheckResultState 报告一个单项结论是否在闭集内。
func IsKnownCheckResultState(s string) bool {
	switch s {
	case mechops.InspectionResultOK, mechops.InspectionResultAbnormal,
		mechops.InspectionResultSkipped, mechops.InspectionResultDryRun,
		mechops.InspectionResultFailed:
		return true
	default:
		return false
	}
}

// IsKnownInspectionSource 报告一个 source 是否在闭集内。
func IsKnownInspectionSource(s string) bool {
	switch s {
	case mechops.InspectionSourceScheduler, mechops.InspectionSourceManual,
		mechops.InspectionSourceH5Offline:
		return true
	default:
		return false
	}
}

// ParseCheckItems 解析落库的 check_items_json。**不 panic**。
func ParseCheckItems(raw string) ([]CheckItem, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: check_items_json is empty", errs.ErrInvalid)
	}
	var out []CheckItem
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, fmt.Errorf("%w: check_items_json: %w", errs.ErrInvalid, err)
	}
	return out, nil
}

// ValidateCheckItems 是写入时的校验（POST/PATCH → 400）。
//
// 4 条硬约束：至少 1 项、至多 100 项、code 计划内唯一、type 在闭集内；
// `type=metric` 必须带 target（缺 target 的 metric 项没有引用对象，执行时
// 无从对照）。
func ValidateCheckItems(items []CheckItem) ([]CheckItem, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: check_items must contain at least one item", errs.ErrInvalid)
	}
	if len(items) > InspectionCheckItemsMax {
		return nil, fmt.Errorf("%w: check_items exceeds %d items", errs.ErrInvalid, InspectionCheckItemsMax)
	}
	seen := make(map[string]bool, len(items))
	out := make([]CheckItem, 0, len(items))
	for i, raw := range items {
		it := raw
		it.Code = strings.TrimSpace(it.Code)
		it.Type = strings.TrimSpace(it.Type)
		it.Title = strings.TrimSpace(it.Title)
		if it.Code == "" {
			return nil, fmt.Errorf("%w: check_items[%d].code is required", errs.ErrInvalid, i)
		}
		if len(it.Code) > 64 {
			// 必须与 results_json 里的 code 同一个上限：列在结果里是 TEXT，
			// 但 code 会被当键比对，两处长度不一致时"看起来对得上却匹配不到"。
			return nil, fmt.Errorf("%w: check_items[%d].code exceeds 64 characters", errs.ErrInvalid, i)
		}
		if seen[it.Code] {
			return nil, fmt.Errorf("%w: duplicate check item code %q", errs.ErrInvalid, it.Code)
		}
		seen[it.Code] = true
		if !IsKnownInspectionItemType(it.Type) {
			return nil, fmt.Errorf("%w: check_items[%d].type %q is not one of metric/photo/manual/write_verify",
				errs.ErrInvalid, i, it.Type)
		}
		if it.Type == mechops.InspectionItemMetric {
			if it.Target == nil || strings.TrimSpace(it.Target.ResourceType) == "" {
				return nil, fmt.Errorf("%w: check_items[%d] is type=metric but has no target.resource_type",
					errs.ErrInvalid, i)
			}
			t := *it.Target
			t.ResourceType = strings.TrimSpace(t.ResourceType)
			t.MetricName = strings.TrimSpace(t.MetricName)
			it.Target = &t
		}
		out = append(out, it)
	}
	return out, nil
}

// ValidateCheckResults 校验补传的 results[]：code 必填、state 在闭集内。
//
// **不校验 code 是否在计划里** —— 那正是"额外 code 保留但标 unknown_item"要
// 处理的情形（断网执行时客户端手里没有最新计划）。
func ValidateCheckResults(results []CheckResult) ([]CheckResult, error) {
	out := make([]CheckResult, 0, len(results))
	for i, r := range results {
		r.Code = strings.TrimSpace(r.Code)
		r.State = strings.TrimSpace(r.State)
		if r.Code == "" {
			return nil, fmt.Errorf("%w: results[%d].code is required", errs.ErrInvalid, i)
		}
		if !IsKnownCheckResultState(r.State) {
			return nil, fmt.Errorf("%w: results[%d].state %q is not one of ok/abnormal/skipped/dry_run/failed",
				errs.ErrInvalid, i, r.State)
		}
		// UnknownItem 由服务端判定，客户端传什么都不信。
		r.UnknownItem = false
		out = append(out, r)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 状态机（§5.2）
// ---------------------------------------------------------------------------

// inspectionRunTransitions 是 run 状态机的**唯一闭集**。
//
// 与 orderTransitions 同形：**没有出边的状态即终态**。四个终态显式声明空切片
// 而不是省略 —— 省略会让"忘了写"与"到此为止"看起来一样。
var inspectionRunTransitions = map[string][]string{
	mechops.InspectionRunning: {
		mechops.InspectionCompleted, mechops.InspectionAbnormal,
		mechops.InspectionFailed, mechops.InspectionAborted,
	},
	mechops.InspectionCompleted: {},
	mechops.InspectionAbnormal:  {},
	mechops.InspectionFailed:    {},
	mechops.InspectionAborted:   {},
}

// CanTransitionInspectionRun 报告 from → to 是否是一条合法边。
//
// 终态无出边：要重跑就**新建一条 run**（run 是事实，不是可编辑对象）。
func CanTransitionInspectionRun(from, to string) bool {
	targets, ok := inspectionRunTransitions[from]
	if !ok {
		return false
	}
	for _, t := range targets {
		if t == to {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 终态派生（§7.1 ⑤）
// ---------------------------------------------------------------------------

// InspectionOutcome 是一次巡检的派生结果。**只有 State 落库**，其余三项是
// 同一份输入的纯函数输出（report_md 落库是 T-35 的正文载体）。
type InspectionOutcome struct {
	State       string
	StateReason string
	Results     []CheckResult
	ReportMd    string
}

// inspectionBaselineInFuture 报告"调度基线落在未来"（时钟回拨 / 手改 DB）。
//
// ⚠️ **这是该判据的唯一实现**。两个地方都调它：
//   - `InspectionPlanRunnable` → 列表里的 `runnable=false` + `reason=last_scheduled_at_in_future`；
//   - `scheduleInspectionRun` → 每拍一条 `log.Warn`。
//
// 为什么不各写一份：两处各写一套的下场是**分叉**，而分叉的表现极隐蔽 ——
// 列表说"基线在未来"，日志里却什么都没有（或者反过来，日志在喊、列表显示正常）。
// 那时排查的人会先怀疑时钟，再怀疑数据库，最后才发现是两个判据略有不同。
func inspectionBaselineInFuture(plan *mechops.InspectionPlan, now time.Time) bool {
	if plan == nil || plan.LastScheduledAt == nil {
		return false
	}
	return plan.LastScheduledAt.After(now)
}

// InspectionPlanRunnable 报告一份落库的计划当前能不能跑，以及原因。
//
// `GET /plans` 的 `runnable=false + reason` 用它：坏 JSON 的计划必须能一眼
// 看出来，而不是"看起来一切正常但就是不触发"。
func InspectionPlanRunnable(plan *mechops.InspectionPlan, now time.Time) (bool, string) {
	if plan == nil {
		return false, "plan_missing"
	}
	if err := ValidateInspectionCron(plan.CronSpec); err != nil {
		return false, "invalid_cron"
	}
	scope, err := ParseInspectionScope(plan.ScopeJSON)
	if err != nil {
		return false, "bad_scope"
	}
	// 解析成功但**一个选择器都没选**也是不可跑的：空 scope 会扫全网。
	// ParseInspectionScope 只管语法，这一条是语义。
	if scope.IsEmpty() {
		return false, "empty_scope"
	}
	if _, err := ParseCheckItems(plan.CheckItemsJSON); err != nil {
		return false, "bad_check_items"
	}
	if inspectionBaselineInFuture(plan, now) {
		return false, "last_scheduled_at_in_future"
	}
	return true, ""
}

// deriveInspectionOutcome 用**当时的计划**校验补传结果并派生终态。
//
// 六步，顺序即代码顺序：
//
//	① 计划项按计划顺序逐项对齐 results（保留计划顺序 = 报告顺序）
//	② write_verify 项**完全由系统判定**，客户端传什么都丢掉
//	③ 必填项缺失 → failed(missing_required_items)；非必填缺失 → skipped
//	④ results 里计划外的 code → 保留 + UnknownItem=true
//	⑤ 终态：任一 failed → failed；任一 abnormal → abnormal；否则 completed
//	⑥ 生成最小 report_md（T-35 会重写版式，本期只保证逐项结论都在）
func (s *Service) deriveInspectionOutcome(
	ctx context.Context,
	plan *mechops.InspectionPlan,
	items []CheckItem,
	dryRun bool,
	resources []uint64,
	reported []CheckResult,
	source string,
	startedAt time.Time,
	finishedAt time.Time,
) InspectionOutcome {
	byCode := make(map[string]CheckResult, len(reported))
	for _, r := range reported {
		if _, dup := byCode[r.Code]; dup {
			continue // 重复 code 取第一条（ValidateCheckResults 不禁止，容忍客户端重试）
		}
		byCode[r.Code] = r
	}

	known := make(map[string]bool, len(items))
	out := make([]CheckResult, 0, len(items)+len(reported))
	missingRequired := ""
	firstFailed := ""
	anyAbnormal := false

	for _, item := range items {
		known[item.Code] = true
		var res CheckResult
		switch item.Type {
		case mechops.InspectionItemWriteVerify:
			// ② write_verify 由系统判定。
			res = s.writeVerifyResult(ctx, plan, item, dryRun, resources)
		default:
			r, ok := byCode[item.Code]
			if !ok {
				if item.Required {
					if missingRequired == "" {
						missingRequired = item.Code
					}
					// 逐项也要留痕：报告里"缺了哪一项"必须看得见，否则
					// "failed(missing_required_items)" 是个查不下去的结论。
					out = append(out, CheckResult{
						Code: item.Code, State: mechops.InspectionResultSkipped,
						Detail: mechops.InspectionReasonMissingRequiredItems,
					})
					continue
				}
				res = CheckResult{Code: item.Code, State: mechops.InspectionResultSkipped,
					Detail: mechops.InspectionReasonNotReported}
				break
			}
			res = r
		}
		switch res.State {
		case mechops.InspectionResultFailed:
			if firstFailed == "" {
				firstFailed = res.Code
			}
		case mechops.InspectionResultAbnormal:
			anyAbnormal = true
		}
		out = append(out, res)
	}

	// ④ 计划外的 code：保留但标出来。
	extra := make([]string, 0)
	for code, r := range byCode {
		if known[code] {
			continue
		}
		r.UnknownItem = true
		if r.Detail == "" {
			r.Detail = mechops.InspectionDegradedUnknownItem
		}
		out = append(out, r)
		extra = append(extra, code)
	}
	sort.Strings(extra)

	// ⑤ 终态。
	state, reason := mechops.InspectionCompleted, ""
	switch {
	case missingRequired != "":
		// 缺必填项 = 这次没做完。**不许静默接受**：缺了一半项的 run 若被
		// 当成 completed，巡检完成率就是假的。
		state = mechops.InspectionFailed
		reason = mechops.InspectionReasonMissingRequiredItems
	case firstFailed != "":
		state = mechops.InspectionFailed
		reason = "item_failed:" + firstFailed
	case anyAbnormal:
		state = mechops.InspectionAbnormal
	}

	return InspectionOutcome{
		State:       state,
		StateReason: reason,
		Results:     out,
		ReportMd:    renderInspectionReport(plan, items, out, state, reason, dryRun, source, startedAt, finishedAt, len(resources), extra),
	}
}

// writeVerifyResult 是 write_verify 项的三条分支（§4.3 矩阵）。
//
//	plan.write_verify_enabled == false  → skipped(write_verify_disabled)（**不是 failed**）
//	dryRun == true                      → dry_run（**连端口都不碰**）
//	dryRun == false                     → 调端口；端口 nil → failed(action_not_wired)
//
// 第三条本期**不可达**（HTTP 传 dry_run=false 直接 400），但代码必须在：
// 它 + "端口装配 nil" 是两道锁，也是"功能在、被关着"唯一的证明方式 ——
// 去掉任何一道都等于把真下发打开了。
func (s *Service) writeVerifyResult(ctx context.Context, plan *mechops.InspectionPlan, item CheckItem, dryRun bool, resources []uint64) CheckResult {
	if plan == nil || !plan.WriteVerifyEnabled {
		return CheckResult{Code: item.Code, State: mechops.InspectionResultSkipped,
			Detail: mechops.InspectionReasonWriteVerifyDisabled}
	}
	action := writeVerifyAction(item)
	if len(resources) == 0 {
		// scope 解析成 0 台设备：没有可下发的对象。**不写成 ok**。
		return CheckResult{Code: item.Code, State: mechops.InspectionResultSkipped,
			Detail: "scope resolved to 0 resources"}
	}
	target := resources[0]
	if dryRun {
		// **不调用 s.dep.InspectionActions**：dry-run 只在报告里写明意图。
		return CheckResult{Code: item.Code, State: mechops.InspectionResultDryRun,
			Detail: fmt.Sprintf("将对 resource_id=%d 执行 %s（演练，未下发），共 %d 台待验证",
				target, action, len(resources))}
	}
	if s.dep.InspectionActions == nil {
		// 绝不静默成功：静默成功会让"演练"变成"以为做过"。
		return CheckResult{Code: item.Code, State: mechops.InspectionResultFailed,
			Detail: mechops.InspectionReasonActionNotWired}
	}
	res, err := s.dep.InspectionActions.Execute(ctx, target, action,
		map[string]any{"check_item": item.Code, "expect": item.Expect}, false)
	if err != nil {
		return CheckResult{Code: item.Code, State: mechops.InspectionResultFailed,
			Detail: "action_failed: " + err.Error()}
	}
	detail := "已下发并通过验证"
	if v, ok := res["detail"]; ok {
		if str, ok := v.(string); ok && str != "" {
			detail = str
		}
	}
	return CheckResult{Code: item.Code, State: mechops.InspectionResultOK, Detail: detail}
}

// writeVerifyAction 是写验证的动作名（落进 dry-run 的说明文字）。
//
// 用 target 的自然键而不是 id：说明文字是给人读的，id 换库就废了。
func writeVerifyAction(item CheckItem) string {
	if item.Target != nil && strings.TrimSpace(item.Target.ResourceType) != "" {
		if name := strings.TrimSpace(item.Target.MetricName); name != "" {
			return "write_verify:" + item.Target.ResourceType + "/" + name
		}
		return "write_verify:" + item.Target.ResourceType
	}
	return "write_verify"
}

// renderInspectionReport 生成最小 markdown（T-35 重写版式）。
//
// 三条纪律：
//   - 每一项结论都出现（含 skipped），否则"没做"在报告里看不见；
//   - dry-run 写清"将对 X 执行 Y（未下发）"，与"做过"可区分；
//   - 计划外的 code 单列出来，不混进逐项结论。
func renderInspectionReport(
	plan *mechops.InspectionPlan,
	items []CheckItem,
	results []CheckResult,
	state, reason string,
	dryRun bool,
	source string,
	startedAt, finishedAt time.Time,
	resourceCount int,
	extra []string,
) string {
	var b strings.Builder
	name, code := "", ""
	if plan != nil {
		name, code = plan.Name, plan.PlanCode
	}
	mode := "实际执行"
	if dryRun {
		mode = "演练（dry_run=true，未向设备下发任何写操作）"
	}
	fmt.Fprintf(&b, "# 巡检报告：%s（%s）\n\n", name, code)
	fmt.Fprintf(&b, "- 执行方式：%s\n", mode)
	fmt.Fprintf(&b, "- 来源：%s\n", source)
	fmt.Fprintf(&b, "- 开始：%s\n", startedAt.Format(time.RFC3339))
	if !finishedAt.IsZero() {
		fmt.Fprintf(&b, "- 结束：%s\n", finishedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "- 覆盖设备：%d 台\n", resourceCount)
	fmt.Fprintf(&b, "- 结论：%s", state)
	if reason != "" {
		fmt.Fprintf(&b, "（%s）", reason)
	}
	b.WriteString("\n\n## 逐项结论\n\n")
	b.WriteString("| 检查项 | 标题 | 类型 | 结论 | 说明 |\n| --- | --- | --- | --- | --- |\n")
	types := make(map[string]string, len(items))
	titles := make(map[string]string, len(items))
	for _, it := range items {
		types[it.Code] = it.Type
		titles[it.Code] = it.Title
	}
	for _, r := range results {
		if r.UnknownItem {
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
			r.Code, mdCell(titles[r.Code]), mdCell(types[r.Code]), r.State, mdCell(r.Detail))
	}
	if len(extra) > 0 {
		b.WriteString("\n## 计划外的检查项（补传里出现，计划里没有）\n\n")
		for _, code := range extra {
			fmt.Fprintf(&b, "- %s\n", code)
		}
		b.WriteString("\n这些项**保留但未计入结论**：断网执行时客户端手里可能是旧版计划。\n")
	}
	// 写验证演练单独一段：这是"功能在、被关着"在报告里的可见证据。
	if dryRun && hasWriteVerify(items) {
		b.WriteString("\n## 写验证演练\n\n")
		for _, r := range results {
			if types[r.Code] != mechops.InspectionItemWriteVerify {
				continue
			}
			fmt.Fprintf(&b, "- %s：%s\n", r.Code, r.Detail)
		}
		b.WriteString("\n演练不会向任何设备下发写操作。\n")
	}
	return b.String()
}

func hasWriteVerify(items []CheckItem) bool {
	for _, it := range items {
		if it.Type == mechops.InspectionItemWriteVerify {
			return true
		}
	}
	return false
}

// mdCell 让表格单元格里不出现裸竖线与换行（否则整张表错位）。
func mdCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "\n", " ")
}

// deriveInspectionStateReason 从落库的 run 派生 `state_reason`（**不落库**）。
//
// 只对 aborted / failed 有值：
//   - aborted → abort_reason（timeout_reaped / manual）
//   - failed  → 有 failed 项就是 item_failed:<code>，否则只可能是缺必填项
//
// 之所以能这样派生：failed 只有两条来路（deriveInspectionOutcome 的 ⑤），
// 两条在 results 里可分辨。
func deriveInspectionStateReason(run *mechops.InspectionRun, results []CheckResult) string {
	if run == nil {
		return ""
	}
	switch run.State {
	case mechops.InspectionAborted:
		return run.AbortReason
	case mechops.InspectionFailed:
		for _, r := range results {
			if r.State == mechops.InspectionResultFailed {
				return "item_failed:" + r.Code
			}
		}
		return mechops.InspectionReasonMissingRequiredItems
	default:
		return ""
	}
}

// ParseResults 解析落库的 results_json；坏 JSON 返回空切片（读路径不许 500）。
func ParseResults(raw string) []CheckResult {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []CheckResult{}
	}
	var out []CheckResult
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return []CheckResult{}
	}
	if out == nil {
		return []CheckResult{}
	}
	return out
}
