package mechops

// ---------------------------------------------------------------------------
// T-34 / FR-501 巡检用例：计划 CRUD、run 创建与补传、报告读
//
// 三条纪律（设计 §7）：
//
//  1. **终态由服务端派生**：客户端不传 state（传了也不看）。让客户端决定终态会
//     造出"客户端说是 completed 但其实缺了一半项"的假数据。
//  2. **补传幂等靠 client_op_id 唯一索引**，命中返回**既有 run（200）而不是
//     409** —— 断网补传是本任务要支持的核心场景，拒绝它等于把 H5 的活白干。
//  3. **dry_run=false 必须 400**（`mechops.write_verify_locked`）。这是"代码在
//     但不可达"的第一道锁；第二道是 InjectionActionPort 装配 nil。
// ---------------------------------------------------------------------------

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// inspectionScopePageSize 是 scope 解析时的单页大小。
//
// 200 是 Page.Normalize 的上限：写更大也会被夹到 200，而"我传了 2000 却只拿到
// 200"是最难查的一类错。分页循环在 listScopeResourceIDs 里。
const inspectionScopePageSize = 200

// ErrInspectionCrossSection 是"计划 scope 解析出的设备跨了中心"的 409（T-51 P1-3）。
//
// 为什么是 409 而不是 403：与 T-37 的 ErrStockCrossSection 同一条裁定 ——
// 调用方有权限、能改的是**请求本身**（把 scope 收窄到本中心，或把计划建在
// 设备所在的中心）。它同时 Is(errs.ErrConflict)，所以 mapError 里的分支必须
// 排在 errs.ErrConflict 之前（否则前端只看到通用冲突，拿不到
// mechops.inspection_cross_section 这个可区分的码）。
var ErrInspectionCrossSection = errors.New("mechops.inspection_cross_section")

// requireScopeInsideDom 校验"这份 scope 解析出的设备全部落在 dom 内"。
//
// 为什么必须在写入时校验而不是执行时：执行时才发现跨中心，后果是"一条 B 中心
// 设备的巡检结论被记在 A 中心的计划下"，而 run 与报告是按 plan 继承中心的
// （p1 的读侧隔离建立在 dom 上）—— 数据一旦落库，越权就已经发生了。
//
// 四种边界，逐个说：
//
//	资源端口没装配（单测只装了 Inspections）→ **不拦**。既有的 degraded 语义是
//	  "解析不了就记 degraded 继续跑"，这里若改成 409，会让所有只装 Inspections
//	  的既有用例与部署形态直接建不出计划。
//	scope 解析出 0 台设备 → **放行**（空集合平凡满足 ∀）。
//	设备 dom 为空（未归属）→ **拒**：它不是"属于这个中心"，而是一条谁都不该
//	  被巡检到的设备 —— 与 D-6 同一个方向。
//	设备 dom != 计划的 dom → 拒。
func (s *Service) requireScopeInsideDom(ctx context.Context, scope InspectionScope, dom string) error {
	if s.dep.Resources == nil {
		return nil
	}
	res, err := s.ResolveInspectionScope(ctx, scope)
	if err != nil {
		return err
	}
	if len(res.ResourceIDs) == 0 {
		return nil
	}
	// 按 id 批量取回这几台设备的 dom。**不带中心过滤**（Domains 留空）：我们要
	// 判的正是"有没有别的中心的设备混进来"，带上过滤就永远判不出越界。
	// 分批 200（Page.Normalize 的上限）而不是逐台 GetResource：scope 上限是
	// InspectionScopeMaxResources，逐台查会把一次建计划变成几百次往返。
	domByID := make(map[uint64]string, len(res.ResourceIDs))
	for start := 0; start < len(res.ResourceIDs); start += inspectionScopePageSize {
		end := start + inspectionScopePageSize
		if end > len(res.ResourceIDs) {
			end = len(res.ResourceIDs)
		}
		chunk := res.ResourceIDs[start:end]
		rows, _, lerr := s.dep.Resources.ListResources(ctx, ResourceQuery{
			Page: Page{Page: 1, PageSize: len(chunk)}, IDs: chunk,
		})
		if lerr != nil {
			return lerr
		}
		for _, r := range rows {
			if r != nil {
				domByID[r.ID] = r.Dom
			}
		}
	}
	outside := make([]uint64, 0, 4)
	for _, id := range res.ResourceIDs {
		d, ok := domByID[id]
		if !ok {
			// 解析到却取不到（并发删了）：跳过 —— 它已经不在这份 scope 里了，
			// 不该让一次删除把建计划变成 500。
			continue
		}
		if d == "" || d != dom {
			outside = append(outside, id)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	sort.Slice(outside, func(i, j int) bool { return outside[i] < outside[j] })
	if len(outside) > 20 {
		outside = outside[:20]
	}
	return conflictRule(ErrInspectionCrossSection, map[string]any{
		"dom":          dom,
		"resource_ids": outside,
		"actions": []ErrorAction{{
			Action: "narrow_scope", Label: "把 scope 收窄到本中心的设备",
			Method: "PATCH", Path: "/v1/mechops/inspection/plans/{id}",
		}, {
			Action: "change_centre", Label: "把计划的 dom 改成这些设备所在的中心",
			Method: "PATCH", Path: "/v1/mechops/inspection/plans/{id}",
		}},
	}, "计划 scope 解析出的设备里有 %d 台不在中心 %q 内（如 %v）：一份计划只能覆盖"+
		"一个中心的设备，否则 A 中心的人会看到 B 中心的巡检结论。"+
		"请收窄 scope，或把计划建在设备所在的中心",
		len(outside), dom, outside)
}

// ---------------------------------------------------------------------------
// 入参
// ---------------------------------------------------------------------------

// InspectionPlanCreateInput 是 POST /inspection/plans 的请求体。
//
// 两个开关的默认值由用例给（**不是**由 DTO 的零值给）：`enabled` 缺省 true、
// `write_verify_enabled` 缺省 **false**。默认值写在这里而不是 tag 上，是因为
// 缺省与显式 false 必须可区分（指针）。
type InspectionPlanCreateInput struct {
	PlanCode           string           `json:"plan_code"`
	Name               string           `json:"name"`
	CronSpec           string           `json:"cron_spec"`
	Scope              *InspectionScope `json:"scope"`
	CheckItems         []CheckItem      `json:"check_items"`
	Enabled            *bool            `json:"enabled"`
	WriteVerifyEnabled *bool            `json:"write_verify_enabled"`
	// Dom 是计划的中心归属（T-51 P1-3）。与库位同一条规则（见 resolveWriteDom）：
	// 省略时按"唯一中心"派生，派生不出 → 400；显式传就必须在自己授权范围内。
	// 另外 scope 解析出的设备集合必须**全部**落在这个 dom 内，否则 409
	// mechops.inspection_cross_section（跨中心的计划会把 B 中心的设备巡检结果
	// 写给 A 中心的人看）。
	Dom string `json:"dom,omitempty"`
}

// InspectionPlanPatch 是 PATCH /inspection/plans/{id} 的请求体（指针语义：缺键
// = 不动）。
//
// **`last_scheduled_at` 不接受**：它是调度器自己的状态（§3.3），只增不减。
// 用 RawMessage 接住它而不是靠"结构体里没有所以被静默忽略"—— 静默忽略会让
// 调用方以为自己改成功了。
type InspectionPlanPatch struct {
	Name               *string          `json:"name"`
	CronSpec           *string          `json:"cron_spec"`
	Scope              *InspectionScope `json:"scope"`
	CheckItems         []CheckItem      `json:"check_items"`
	Enabled            *bool            `json:"enabled"`
	WriteVerifyEnabled *bool            `json:"write_verify_enabled"`
	LastScheduledAt    json.RawMessage  `json:"last_scheduled_at"`
	// Dom 缺键 = 不改中心。改了就必须重新做同样的校验（授权范围 + scope 设备
	// 全在新 dom 内），见 UpdateInspectionPlan。
	Dom *string `json:"dom,omitempty"`
}

// InspectionPlanQuery 是 GET /inspection/plans 的白名单过滤。
//
// SectionCode 过滤的是**计划 scope 里的 section_code 选择器**（计划表没有
// section_code 列：一份计划由它的选择器定义，而设备集合在路段的归属会变）。
// 计划是十级，列表不分页，所以在 biz 里过滤是够的。
type InspectionPlanFilter struct {
	Enabled     *bool
	SectionCode string
}

// InspectionPlanQuery 是计划列表的**存储**查询（handler 不能直接构造它：
// Doms 由 InspectionPlanQueryFor 按 Scope 注入，T-51 P1-3 / 设计 §十 11）。
type InspectionPlanQuery struct {
	Enabled     *bool
	SectionCode string
	// Doms 落在 `mechops_inspection_plans.dom` 这一列上（见 dom_scope.go）：
	// nil = 不限中心（超管），非 nil = 只看这些中心；两种形态下 `dom=''`
	// （未归属）的计划都不出现（D-6）。
	Doms []string
}

// InspectionPlanQueryFor 把调用方意图 + Scope 合成存储查询。
func InspectionPlanQueryFor(sc Scope, f InspectionPlanFilter) InspectionPlanQuery {
	return InspectionPlanQuery{
		Enabled: f.Enabled, SectionCode: f.SectionCode, Doms: domPushdown(sc),
	}
}

// InspectionRunFilter 是 GET /inspection/runs 的白名单过滤。
type InspectionRunFilter struct {
	Page
	PlanID uint64
	State  string
	From   *time.Time
	To     *time.Time
}

// InspectionRunQuery 是执行历史的存储查询：比 Filter 多一个 Doms。
//
// run **没有 dom 列**，中心从计划继承（`plan_id` → `mechops_inspection_plans.dom`）。
// 计划被软删不影响：一条 run 是既已发生的事实，历史照样按计划当时的 dom 判。
type InspectionRunQuery struct {
	Page
	PlanID uint64
	State  string
	From   *time.Time
	To     *time.Time
	Doms   []string
}

// InspectionRunQueryFor 把调用方意图 + Scope 合成存储查询。
func InspectionRunQueryFor(sc Scope, f InspectionRunFilter) InspectionRunQuery {
	return InspectionRunQuery{
		Page: f.Page, PlanID: f.PlanID, State: f.State, From: f.From, To: f.To,
		Doms: domPushdown(sc),
	}
}

// InspectionRunInput 是 POST /inspection/runs 的请求体（创建 + 补传同一条）。
//
// 设计 §7.1 ③：**一次提交整条 run**（body 里直接带 results[]），不做"先建 run
// 再逐项 PATCH" —— 离线场景下分多次提交会让半条 run 卡住。
type InspectionRunInput struct {
	PlanID     uint64        `json:"plan_id"`
	Source     string        `json:"source"`
	DryRun     *bool         `json:"dry_run"`
	ClientOpID *string       `json:"client_op_id"`
	StartedAt  *time.Time    `json:"started_at"`
	FinishedAt *time.Time    `json:"finished_at"`
	Results    []CheckResult `json:"results"`
}

// ---------------------------------------------------------------------------
// 出参（视图）
// ---------------------------------------------------------------------------

// InspectionPlanView 是一份计划的可读形态：原始 JSON 列被替换成**解析后**的
// scope / check_items，外加 runnable / reason / next_fire_at 三个派生字段。
//
// 为什么不直接把 model 塞出去：`scope_json` / `check_items_json` 是 TEXT，
// 前端拿到还得自己 JSON.parse 一次，而"解析失败"这件事在客户端没有统一的
// 处置方式（runnable / reason 是服务端的答案）。
type InspectionPlanView struct {
	ID                 uint64          `json:"id"`
	PlanCode           string          `json:"plan_code"`
	Name               string          `json:"name"`
	CronSpec           string          `json:"cron_spec"`
	Scope              InspectionScope `json:"scope"`
	CheckItems         []CheckItem     `json:"check_items"`
	Enabled            bool            `json:"enabled"`
	WriteVerifyEnabled bool            `json:"write_verify_enabled"`
	LastScheduledAt    *time.Time      `json:"last_scheduled_at,omitempty"`
	NextFireAt         *time.Time      `json:"next_fire_at,omitempty"`
	Runnable           bool            `json:"runnable"`
	Reason             string          `json:"reason,omitempty"`
	SectionCode        string          `json:"section_code,omitempty"`
	// Dom 是计划的中心归属（T-51 P1-3）。带出去让前端能解释"这份计划属于哪个
	// 中心"、也让 H5 的任务包能按中心分组。
	Dom                string          `json:"dom,omitempty"`
	CreatedBy          uint64          `json:"created_by"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// InspectionRunView 是一次执行的可读形态。
//
// ⚠️ **没有 report_md**：T-35 的验收原文要求列表不返回它（正文可能很长，
// 列表里带上会让一页 20 条变成几 MB）。正文只有 GET /runs/{id}/report 给。
type InspectionRunView struct {
	ID              uint64        `json:"id"`
	RunCode         string        `json:"run_code"`
	PlanID          uint64        `json:"plan_id"`
	PlanCode        string        `json:"plan_code,omitempty"`
	ExecutorID      *uint64       `json:"executor_id,omitempty"`
	Source          string        `json:"source"`
	State           string        `json:"state"`
	StateReason     string        `json:"state_reason,omitempty"`
	DryRun          bool          `json:"dry_run"`
	ClientOpID      *string       `json:"client_op_id,omitempty"`
	StartedAt       time.Time     `json:"started_at"`
	FinishedAt      *time.Time    `json:"finished_at,omitempty"`
	DurationSeconds int           `json:"duration_seconds,omitempty"`
	Results         []CheckResult `json:"results"`
	Degraded        []string      `json:"degraded,omitempty"`
	AbortReason     string        `json:"abort_reason"`
}

// InspectionReport 是 GET /runs/{id}/report 的响应（T-35 的正文载体）。
type InspectionReport struct {
	ID       uint64 `json:"id"`
	RunCode  string `json:"run_code"`
	PlanID   uint64 `json:"plan_id"`
	State    string `json:"state"`
	ReportMd string `json:"report_md"`
}

// InspectionScopeResolution 是 scope 解析成设备清单的结果（§6.1）。
type InspectionScopeResolution struct {
	ResourceIDs []uint64 `json:"resource_ids"`
	Truncated   bool     `json:"truncated"`
	Degraded    []string `json:"degraded,omitempty"`
}

// ---------------------------------------------------------------------------
// 计划 CRUD
// ---------------------------------------------------------------------------

// requireInspections 是巡检端口的装配断言。
//
// nil 时报 not-wired（501）而不是返回空列表：空列表长得像"还没配任何计划"，
// 装配缺陷会被当成"运维还没开始用"。
func (s *Service) requireInspections() error {
	if s.dep.Inspections == nil {
		return fmt.Errorf("%w: mechops.inspection_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ListInspectionPlans 返回计划列表（**不分页**：计划是十级）。
func (s *Service) ListInspectionPlans(ctx context.Context, sc Scope, f InspectionPlanFilter) ([]InspectionPlanView, int64, error) {
	if err := s.requireInspections(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-3）：Doms 在这里按 Scope 注入，handler 只能传 Filter。
	q := InspectionPlanQueryFor(sc, f)
	plans, err := s.dep.Inspections.ListPlans(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	out := make([]InspectionPlanView, 0, len(plans))
	wanted := strings.TrimSpace(q.SectionCode)
	for _, p := range plans {
		if p == nil {
			continue
		}
		v := s.inspectionPlanView(p, now)
		// 路段过滤在 biz 做：计划表没有 section_code 列（见 InspectionPlanQuery）。
		if wanted != "" && v.SectionCode != wanted {
			continue
		}
		out = append(out, v)
	}
	return out, int64(len(out)), nil
}

// CreateInspectionPlan 建一份计划。
func (s *Service) CreateInspectionPlan(ctx context.Context, sc Scope, in *InspectionPlanCreateInput) (*InspectionPlanView, error) {
	if err := s.requireInspections(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	planCode := strings.TrimSpace(in.PlanCode)
	name := strings.TrimSpace(in.Name)
	if planCode == "" {
		return nil, invalid("plan_code is required")
	}
	if len(planCode) > 64 {
		return nil, invalid("plan_code exceeds 64 characters")
	}
	if name == "" {
		return nil, invalid("name is required")
	}
	if len(name) > 128 {
		return nil, invalid("name exceeds 128 characters")
	}
	if err := ValidateInspectionCron(in.CronSpec); err != nil {
		return nil, err
	}
	if in.Scope == nil {
		// 缺 scope 与空 scope 是同一件事：都会扫全网。
		return nil, invalid("mechops.empty_scope: scope is required")
	}
	scope, err := ValidateInspectionScope(*in.Scope)
	if err != nil {
		return nil, err
	}
	items, err := ValidateCheckItems(in.CheckItems)
	if err != nil {
		return nil, err
	}
	// T-51 P1-3 ①：中心归属必填（或由唯一中心派生），并在落库之前校验
	// "scope 解析出的设备全部在这个中心内"（否则 409 inspection_cross_section）。
	dom, err := resolveWriteDom(sc, in.Dom)
	if err != nil {
		return nil, err
	}
	if err := s.requireScopeInsideDom(ctx, scope, dom); err != nil {
		return nil, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	// 默认 **false**：这是"允许写验证"的能力开关，默认关。
	writeVerify := false
	if in.WriteVerifyEnabled != nil {
		writeVerify = *in.WriteVerifyEnabled
	}
	plan := &mechops.InspectionPlan{
		PlanCode:           planCode,
		Name:               name,
		CronSpec:           strings.TrimSpace(in.CronSpec),
		ScopeJSON:          marshalJSON(scope),
		Dom:                dom,
		CheckItemsJSON:     marshalJSON(items),
		Enabled:            enabled,
		WriteVerifyEnabled: writeVerify,
		CreatedBy:          sc.UserID,
	}
	if err := s.dep.Inspections.CreatePlan(ctx, plan); err != nil {
		return nil, err
	}
	v := s.inspectionPlanView(plan, time.Now())
	return &v, nil
}

// UpdateInspectionPlan 改一份计划（指针语义）。
func (s *Service) UpdateInspectionPlan(ctx context.Context, sc Scope, id uint64, patch InspectionPlanPatch) (*InspectionPlanView, error) {
	if err := s.requireInspections(); err != nil {
		return nil, err
	}
	if len(patch.LastScheduledAt) > 0 && string(patch.LastScheduledAt) != "null" {
		// 它是调度器自己的状态（§3.3）。人工改它会让"最多补一次"失效：
		// 往前改 → 立刻补一次；往后改 → 静默跳过一整个周期。
		return nil, invalid("last_scheduled_at is owned by the scheduler and cannot be patched")
	}
	plan, err := s.dep.Inspections.GetPlan(ctx, id)
	if err != nil {
		return nil, err
	}
	// T-51 P1-3：先判中心（跨中心 403 out_of_center；`dom=''` 的未归属计划对
	// **任何人**不可见，含超管 —— 与 D-6 同一条口径）。
	if err := requireCentreVisible(sc, plan.Dom, ActionInspectionPlanR, TargetInspectionPlan, uitoa(plan.ID)); err != nil {
		return nil, err
	}
	// 本次改完后计划属于哪个中心：改 dom 要重新过一遍写侧校验（权限范围 +
	// scope 设备全在新 dom 内），不传 dom 就沿用既有值。
	newDom := plan.Dom
	if patch.Dom != nil {
		dom, derr := resolveWriteDom(sc, *patch.Dom)
		if derr != nil {
			return nil, derr
		}
		newDom = dom
	}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, invalid("name cannot be empty")
		}
		if len(name) > 128 {
			return nil, invalid("name exceeds 128 characters")
		}
		plan.Name = name
	}
	cronChanged := false
	if patch.CronSpec != nil {
		if err := ValidateInspectionCron(*patch.CronSpec); err != nil {
			return nil, err
		}
		cronChanged = !InspectionCronSpecsEqual(plan.CronSpec, *patch.CronSpec)
		plan.CronSpec = strings.TrimSpace(*patch.CronSpec)
	}
	if patch.Scope != nil {
		scope, err := ValidateInspectionScope(*patch.Scope)
		if err != nil {
			return nil, err
		}
		// 新的 scope 也要过"全部落在（本次生效的）中心内"这一关。
		if err := s.requireScopeInsideDom(ctx, scope, newDom); err != nil {
			return nil, err
		}
		plan.ScopeJSON = marshalJSON(scope)
	}
	// 只改 dom 不改 scope 时，同样要把**既有** scope 重判一次：否则"把计划搬到
	// 另一个中心"就成了绕过跨中心校验的后门（建计划时校验过，改 dom 后不校验）。
	if patch.Dom != nil && patch.Scope == nil && newDom != plan.Dom {
		if scope, perr := ParseInspectionScope(plan.ScopeJSON); perr == nil {
			if err := s.requireScopeInsideDom(ctx, scope, newDom); err != nil {
				return nil, err
			}
		}
	}
	plan.Dom = newDom
	if patch.CheckItems != nil {
		items, err := ValidateCheckItems(patch.CheckItems)
		if err != nil {
			return nil, err
		}
		plan.CheckItemsJSON = marshalJSON(items)
	}
	if patch.Enabled != nil {
		plan.Enabled = *patch.Enabled
	}
	if patch.WriteVerifyEnabled != nil {
		plan.WriteVerifyEnabled = *patch.WriteVerifyEnabled
	}
	if err := s.dep.Inspections.UpdatePlan(ctx, plan); err != nil {
		return nil, err
	}
	if cronChanged {
		// 换 cron 语义时把调度基线推到 now：否则新表达式可能立刻算出"已到点"
		// 而触发一次补跑（用户只是改了时间，不是要求立刻跑）。
		//
		// **只在语义真的变了的时候推**：字符串不同但语义相同（多一个空格）
		// 也重置一次，会让"已经补过的那次"再补一次。
		if err := s.dep.Inspections.AdvancePlanSchedule(ctx, plan.ID, time.Now()); err != nil {
			s.log.Warn("mechops: inspection plan schedule baseline not advanced",
				"plan", plan.ID, "err", err)
		}
		if refreshed, gerr := s.dep.Inspections.GetPlan(ctx, plan.ID); gerr == nil {
			plan = refreshed
		}
	}
	v := s.inspectionPlanView(plan, time.Now())
	return &v, nil
}

// inspectionPlanView 把一行计划渲染成视图（含 runnable / reason / next_fire_at）。
func (s *Service) inspectionPlanView(plan *mechops.InspectionPlan, now time.Time) InspectionPlanView {
	v := InspectionPlanView{
		ID:                 plan.ID,
		PlanCode:           plan.PlanCode,
		Name:               plan.Name,
		CronSpec:           plan.CronSpec,
		CheckItems:         []CheckItem{},
		Enabled:            plan.Enabled,
		WriteVerifyEnabled: plan.WriteVerifyEnabled,
		Dom:                plan.Dom,
		LastScheduledAt:    plan.LastScheduledAt,
		CreatedBy:          plan.CreatedBy,
		CreatedAt:          plan.CreatedAt,
		UpdatedAt:          plan.UpdatedAt,
	}
	if scope, err := ParseInspectionScope(plan.ScopeJSON); err == nil {
		v.Scope = scope
		v.SectionCode = scope.SectionCode
	}
	if items, err := ParseCheckItems(plan.CheckItemsJSON); err == nil {
		v.CheckItems = items
	}
	v.Runnable, v.Reason = InspectionPlanRunnable(plan, now)
	// ⚠️ `runnable` 与 `enabled` 是**两个正交的问题**，不要合并：
	//   - runnable = "这份配置本身能不能跑"（cron 可解析且会触发 / scope 非空 /
	//     check_items 可解析）。停用的计划**仍然是 runnable=true** —— 它只是被
	//     关掉了，配置没坏。把它判成 runnable=false 会把"坏了"和"关着"混成一个
	//     信号，于是"某人停用期间配置被改坏了"这件事永远看不出来。
	//   - enabled  = "现在开不开"。
	// 前端应当把两者分开显示（"已停用" 徽标 + "配置可用"）。
	if plan.Enabled {
		// next_fire_at 是**下一次实际触发**的时刻。停用的计划不会触发，所以它
		// 为 nil —— 否则前端会在一个永不触发的计划上显示"下次 09:00 跑"，
		// 这正是 QA 报的那个误读。
		if next, ok := s.inspectionNextFire(plan, now); ok {
			v.NextFireAt = &next
		}
	}
	return v
}

// ---------------------------------------------------------------------------
// run 创建 / 补传 / 报告
// ---------------------------------------------------------------------------

// ListInspectionRuns 返回执行历史（列表**不含 report_md**）。
func (s *Service) ListInspectionRuns(ctx context.Context, sc Scope, f InspectionRunFilter) ([]InspectionRunView, int64, error) {
	if err := s.requireInspections(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-3）：Doms 在这里注入（run 没有 dom 列，中心经
	// plan_id 继承 —— 见 InspectionRunQuery）。
	q := InspectionRunQueryFor(sc, f)
	q.Page.Normalize()
	if q.State != "" && !isKnownRunState(q.State) {
		return nil, 0, invalid("state %q is not one of running/completed/abnormal/failed/aborted", q.State)
	}
	runs, total, err := s.dep.Inspections.ListRuns(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	planCodes := make(map[uint64]string, len(runs))
	out := make([]InspectionRunView, 0, len(runs))
	for _, r := range runs {
		if r == nil {
			continue
		}
		code, ok := planCodes[r.PlanID]
		if !ok {
			if plan, perr := s.dep.Inspections.GetPlan(ctx, r.PlanID); perr == nil && plan != nil {
				code = plan.PlanCode
			}
			planCodes[r.PlanID] = code
		}
		out = append(out, inspectionRunView(r, code))
	}
	return out, total, nil
}

// CreateInspectionRun 创建一条 run（同时也是 T-39 的补传入口）。
//
// 第二个返回值 `replayed` 为 true 表示命中 client_op_id 幂等键并返回了既有
// run —— 这种情况仍然回 **200**（不是 409）：断网补传被拒等于把 H5 的活白干。
func (s *Service) CreateInspectionRun(ctx context.Context, sc Scope, in *InspectionRunInput) (*InspectionRunView, bool, error) {
	if err := s.requireInspections(); err != nil {
		return nil, false, err
	}
	if in == nil || in.PlanID == 0 {
		return nil, false, invalid("plan_id is required")
	}
	// ① dry_run=false → 400。第一道锁（第二道是 InspectionActionPort 装配 nil）。
	dryRun := true
	if in.DryRun != nil {
		if !*in.DryRun {
			return nil, false, invalid("mechops.write_verify_locked: dry_run=false is not available in this release")
		}
		dryRun = *in.DryRun
	}
	// ② source 闭集。默认 manual。
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = mechops.InspectionSourceManual
	}
	if !IsKnownInspectionSource(source) {
		return nil, false, invalid("source %q is not one of scheduler/manual/h5_offline", source)
	}
	if source == mechops.InspectionSourceScheduler {
		// 调度产生的 run 只由 RunInspectionLoop 建。允许客户端声明 scheduler
		// 等于给它一个伪造"系统巡检过"的口子（会污染完成率与断档判定）。
		return nil, false, invalid("source=scheduler is reserved for the inspection worker")
	}
	// ③ 幂等：命中返回既有 run（200），不新建、不 409。
	var opID *string
	if in.ClientOpID != nil {
		trimmed := strings.TrimSpace(*in.ClientOpID)
		if trimmed != "" {
			if len(trimmed) > 64 {
				return nil, false, invalid("client_op_id exceeds 64 characters")
			}
			opID = &trimmed
			existing, err := s.dep.Inspections.GetRunByClientOpID(ctx, trimmed)
			switch {
			case err == nil && existing != nil:
				view := inspectionRunView(existing, s.planCodeOf(ctx, existing.PlanID))
				return &view, true, nil
			case err != nil && !errors.Is(err, errs.ErrNotFound):
				return nil, false, err
			}
		}
	}
	plan, err := s.dep.Inspections.GetPlan(ctx, in.PlanID)
	if err != nil {
		return nil, false, err
	}
	// T-51 P1-3：不能给一张自己看不见的计划开 run（跨中心 403 out_of_center）。
	// 用 requireDomain 而不是 requireCentreVisible：run 的中心是从计划继承的
	// 派生值，超管对 `dom=''` 的历史计划仍可执行（与列表侧派生谓词同一口径）。
	if err := requireDerivedCentreVisible(sc, plan.Dom, ActionInspectionRunSubmit, TargetInspectionRun, uitoa(plan.ID)); err != nil {
		return nil, false, err
	}
	items, err := ParseCheckItems(plan.CheckItemsJSON)
	if err != nil {
		// 计划坏了 → 这次补传无法校验。**不静默接受**（缺一半项被判 completed
		// 会让完成率变假）。
		return nil, false, fmt.Errorf("%w: plan %d has unreadable check_items_json", errs.ErrConflict, plan.ID)
	}
	results, err := ValidateCheckResults(in.Results)
	if err != nil {
		return nil, false, err
	}
	now := time.Now()
	finished := now
	if in.FinishedAt != nil {
		finished = *in.FinishedAt
	}
	if finished.After(now.Add(inspectionRunFinishedTolerance)) {
		return nil, false, invalid("finished_at is more than 5 minutes in the future")
	}
	started := finished
	if in.StartedAt != nil {
		started = *in.StartedAt
	}
	if started.After(finished) {
		return nil, false, invalid("started_at must not be after finished_at")
	}
	scope, err := ParseInspectionScope(plan.ScopeJSON)
	if err != nil {
		return nil, false, fmt.Errorf("%w: plan %d has unreadable scope_json", errs.ErrConflict, plan.ID)
	}
	resolved, err := s.ResolveInspectionScope(ctx, scope)
	if err != nil {
		return nil, false, err
	}
	outcome := s.deriveInspectionOutcome(ctx, plan, items, dryRun, resolved.ResourceIDs, results,
		source, started, finished)

	// D1（T-39）：h5_offline 的**首批**提交，缺必填项不等于失败。
	//
	// 现场是"走一段交一段"：一台柜子里十项，先交五项是常态。而这里原来恒写
	// `FailedAt`（终态），于是首批一交完这张单就死了 —— 再补录撞 409 终态，
	// 现场只能回列表新开一条，旧的那条以「执行失败」进报表。
	//
	// 处置与合并用例**完全一致**（同一判据 isMissingRequiredOutcome、同一套
	// 三件事）：保持 running、不写 finished_at、只落**真实上报**的结果 ——
	// 不落 deriveInspectionOutcome 补出来的 `skipped(not_reported)`，那是
	// "这次没交"的结论，提前落库会让"还差哪几项"变成假的。
	//
	// **只对 h5_offline 开**：PC 手工录入是"一次交完"的形态，缺项就该是 failed
	// （报表要看得见）；而 source 是报表区分这两种形态的唯一依据。
	//
	// ⚠️ **已知未收口（T-43）**：`source` 仍由客户端在请求体里声明，用例只拒了
	// `scheduler`。所以 PC 客户端今天可以自称 `h5_offline` 来换取"部分提交保持
	// running"。要堵这条路得在 **handler 层**给 source 定白名单（PC 组只允许
	// manual、H5 组强制 h5_offline），而它会牵到 T-34 的建单语义与既有 PC 用例，
	// 所以留到 T-43 一起处理 —— **别以为这里已经堵上了**。
	state, reportMd, finishedAt := outcome.State, outcome.ReportMd, &finished
	resultsJSON := marshalJSON(outcome.Results)
	if source == mechops.InspectionSourceH5Offline && isMissingRequiredOutcome(outcome) {
		state, reportMd, finishedAt = mechops.InspectionRunning, "", nil
		resultsJSON = marshalJSON(results)
	}

	run := &mechops.InspectionRun{
		RunCode:     newInspectionRunCode(plan.ID, now),
		PlanID:      plan.ID,
		Source:      source,
		State:       state,
		DryRun:      dryRun,
		ClientOpID:  opID,
		StartedAt:   started,
		FinishedAt:  finishedAt,
		ResultsJSON: resultsJSON,
		ReportMd:    reportMd,
	}
	if sc.UserID != 0 {
		uid := sc.UserID
		run.ExecutorID = &uid
	}
	if err := s.dep.Inspections.CreateRun(ctx, run); err != nil {
		// 并发补传撞 uk_insp_run_client_op：不是失败，回既有 run（200）。
		if opID != nil && errors.Is(err, errs.ErrConflict) {
			if existing, gerr := s.dep.Inspections.GetRunByClientOpID(ctx, *opID); gerr == nil && existing != nil {
				view := inspectionRunView(existing, plan.PlanCode)
				return &view, true, nil
			}
		}
		return nil, false, err
	}
	view := inspectionRunView(run, plan.PlanCode)
	return &view, false, nil
}

// InspectionReport 返回一条 run 的报告正文（T-35 的接口先立住）。
//
// T51-11：报告是 run 的读面，所以与合并同一条行级判据（executor_id）。
// 少了它 F 能读别人的巡检报告 —— 报告里有逐项结论与设备清单，那比"看到一条
// run"信息量大得多。
func (s *Service) InspectionReport(ctx context.Context, sc Scope, id uint64) (*InspectionReport, error) {
	if err := s.requireInspections(); err != nil {
		return nil, err
	}
	run, err := s.dep.Inspections.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	// T-51 P1-3：中心从计划继承 —— 跨中心的报告 403 out_of_center（报告里有
	// 逐项结论与设备清单，比"看到一条 run"信息量大得多）。先判中心、再判行级
	// （与 T-51 §十 16 的同一条通用规则：先"这个对象是不是你的"，再"这个动作
	// 合不合规"）。
	if plan, perr := s.dep.Inspections.GetPlan(ctx, run.PlanID); perr == nil && plan != nil {
		if err := requireDerivedCentreVisible(sc, plan.Dom, ActionInspectionRunReport, TargetInspectionRun, uitoa(run.ID)); err != nil {
			return nil, err
		}
	}
	if err := requireInspectionRunAccess(sc, run, ActionInspectionRunReport); err != nil {
		return nil, err
	}
	return &InspectionReport{
		ID: run.ID, RunCode: run.RunCode, PlanID: run.PlanID,
		State: run.State, ReportMd: run.ReportMd,
	}, nil
}

// inspectionRunView 把一行 run 渲染成视图（派生 state_reason / degraded）。
func inspectionRunView(run *mechops.InspectionRun, planCode string) InspectionRunView {
	results := ParseResults(run.ResultsJSON)
	degraded := make([]string, 0, 1)
	for _, r := range results {
		if r.UnknownItem {
			degraded = append(degraded, mechops.InspectionDegradedUnknownItem)
			break
		}
	}
	v := InspectionRunView{
		ID:          run.ID,
		RunCode:     run.RunCode,
		PlanID:      run.PlanID,
		PlanCode:    planCode,
		ExecutorID:  run.ExecutorID,
		Source:      run.Source,
		State:       run.State,
		StateReason: deriveInspectionStateReason(run, results),
		DryRun:      run.DryRun,
		ClientOpID:  run.ClientOpID,
		StartedAt:   run.StartedAt,
		FinishedAt:  run.FinishedAt,
		Results:     results,
		AbortReason: run.AbortReason,
	}
	if len(degraded) > 0 {
		v.Degraded = degraded
	}
	if run.FinishedAt != nil {
		v.DurationSeconds = int(run.FinishedAt.Sub(run.StartedAt) / time.Second)
	}
	return v
}

// planCodeOf 读一个计划的 plan_code（读不到就空串，列表里不显示）。
func (s *Service) planCodeOf(ctx context.Context, planID uint64) string {
	if planID == 0 {
		return ""
	}
	plan, err := s.dep.Inspections.GetPlan(ctx, planID)
	if err != nil || plan == nil {
		return ""
	}
	return plan.PlanCode
}

// newInspectionRunCode 生成 run_code：`IR-<plan>-<14 位时间>-<12 hex 随机>`。
//
// ⚠️ **唯一性必须由随机后缀给，不能从时钟取**。这一点很反直觉：
// `now.Format("...000000000")` 看起来精确到纳秒，但真实墙钟有量化台阶
// （Windows 实测约 512µs，QA 采样 20 万次里 199998 次相邻结果相同）。实测缺陷：
// 同一个计划连续两次补传（不同 client_op_id）拿到**同一个** run_code，第二条撞
// uk_insp_run_code 变成 409 —— 而"断网合并补传"正是本任务的核心场景，设计 §7.2
// 也明确要求「同计划同时段两条 run 允许并存」。
//
// 选第 2 条路（见 NewOrderNo 上方"编号唯一性有两条路"）：run_code **不需要顺序**，
// 只需要唯一 —— 随机后缀与时钟精度无关、也不依赖进程状态（不必处理
// "容器里 PID 恒为 1"那类退化）。48 bit = 2^48，同一秒内两条 run 的碰撞概率
// 约 2^-48，比"纳秒时间戳"强得多，而后者根本不是概率问题，是**必然碰撞**。
//
// **不检查 rand.Read 的 error**：Go 1.24+ 的 crypto/rand.Read 不返回错误
// （失败直接 panic），所以 `if err != nil` 是**不可达分支**。曾经在这里写过一个
// "失败时退回 now.UnixNano()" 的 fallback —— 那是把已证伪的做法留在一条永远
// 进不去的路径上，比没有更糟。同 helpers.go 的 orderProcTag。
//
// 时间前缀保留：运维排查时要能从 run_code 一眼看出是哪天哪一秒。
// 长度：`IR-`(3) + plan_id(≤20) + `-` + 15 + `-` + 12 = ≤52，列宽 80 有余。
//
// `now` 由调用方传入（而不是内部调 time.Now）：调度与补传的时间基准已经由调用方
// 取好了，两处各取一次会让"run_code 里的时间"与"started_at"对不上。
func newInspectionRunCode(planID uint64, now time.Time) string {
	var b [6]byte
	cryptorand.Read(b[:]) //nolint:errcheck // crypto/rand.Read 不返回错误（Go 1.24+ 失败即 panic）
	return fmt.Sprintf("IR-%d-%s-%s", planID, now.Format("20060102T150405"), hex.EncodeToString(b[:]))
}

// isKnownRunState 报告一个 state 是否在 5 值闭集内（列表过滤用）。
func isKnownRunState(state string) bool {
	return state == mechops.InspectionRunning || mechops.IsTerminalInspectionState(state)
}

// ---------------------------------------------------------------------------
// scope 解析（执行时，不在写入时）
// ---------------------------------------------------------------------------

// ResolveInspectionScope 把 5 个选择器解析成去重后的设备 id 清单（**并集**）。
//
// 四条纪律：
//   - **执行时解析**：设备会增删，写入时固化的清单会立刻过期（§6.1）。
//   - 上限 InspectionScopeMaxResources，超出**截断** + degraded（不报错：运维
//     配了一个大范围不该让整个计划失败）。
//   - 选择器指向不存在的设备 → 跳过 + degraded=resource_missing，其余照跑。
//   - 端口缺失（单元测试只装了 Inspections）→ 跳过该选择器并记 degraded，
//     **不 panic**：一次 panic 会让整个调度循环停摆。
func (s *Service) ResolveInspectionScope(ctx context.Context, scope InspectionScope) (InspectionScopeResolution, error) {
	out := InspectionScopeResolution{ResourceIDs: []uint64{}}
	seen := make(map[uint64]struct{}, 64)
	degraded := map[string]bool{}
	truncated := false
	add := func(ids []uint64) {
		for _, id := range ids {
			if id == 0 {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			if len(seen) >= InspectionScopeMaxResources {
				truncated = true
				return
			}
			seen[id] = struct{}{}
			out.ResourceIDs = append(out.ResourceIDs, id)
		}
	}

	// ① resource_ids：直指设备。
	if len(scope.ResourceIDs) > 0 {
		if s.dep.Resources == nil {
			degraded["resources_not_wired"] = true
		} else {
			ids, trunc, err := s.listScopeResourceIDs(ctx, ResourceQuery{IDs: scope.ResourceIDs})
			if err != nil {
				return out, err
			}
			truncated = truncated || trunc
			add(ids)
			if len(ids) < len(scope.ResourceIDs) {
				// 选择器里写死了不存在（或已退役）的设备。
				degraded[mechops.InspectionDegradedResourceMissing] = true
			}
		}
	}
	// ② resource_types
	if len(scope.ResourceTypes) > 0 {
		if s.dep.Resources == nil {
			degraded["resources_not_wired"] = true
		} else {
			for _, t := range scope.ResourceTypes {
				if len(seen) >= InspectionScopeMaxResources {
					truncated = true
					break
				}
				ids, trunc, err := s.listScopeResourceIDs(ctx, ResourceQuery{ResourceType: t})
				if err != nil {
					return out, err
				}
				truncated = truncated || trunc
				add(ids)
			}
		}
	}
	// ③ section_code
	if strings.TrimSpace(scope.SectionCode) != "" {
		if s.dep.Resources == nil {
			degraded["resources_not_wired"] = true
		} else {
			ids, trunc, err := s.listScopeResourceIDs(ctx, ResourceQuery{SectionCode: scope.SectionCode})
			if err != nil {
				return out, err
			}
			truncated = truncated || trunc
			add(ids)
		}
	}
	// ④ site_ids（**子树**：站点自己 + 全部后代）
	if len(scope.SiteIDs) > 0 {
		if s.dep.Sites == nil || s.dep.Resources == nil {
			degraded["sites_not_wired"] = true
		} else {
			subtree, err := s.siteSubtreeIDsByID(ctx, scope.SiteIDs)
			if err != nil {
				return out, err
			}
			if len(subtree) == 0 {
				degraded[mechops.InspectionDegradedResourceMissing] = true
			}
			ids, trunc, err := s.listScopeResourceIDs(ctx, ResourceQuery{SiteIDs: subtree})
			if err != nil {
				return out, err
			}
			truncated = truncated || trunc
			add(ids)
		}
	}
	// ⑤ fa_ids（成员展开）
	if len(scope.FaIDs) > 0 {
		if s.dep.FA == nil {
			degraded["fa_not_wired"] = true
		} else {
			members, err := s.dep.FA.ListMembersByFAIDs(ctx, scope.FaIDs)
			if err != nil {
				return out, err
			}
			ids := make([]uint64, 0, len(members))
			for _, m := range members {
				if m != nil {
					ids = append(ids, m.ResourceID)
				}
			}
			add(ids)
		}
	}

	if truncated {
		// 必须同时置到这个字段上：只有 degraded 字符串的话，调用方要读报告
		// 文本才知道自己被截断了。
		out.Truncated = true
		degraded[mechops.InspectionDegradedScopeTruncated] = true
	}
	if len(degraded) > 0 {
		out.Degraded = make([]string, 0, len(degraded))
		for k := range degraded {
			out.Degraded = append(out.Degraded, k)
		}
		sort.Strings(out.Degraded)
	}
	if out.ResourceIDs == nil {
		out.ResourceIDs = []uint64{}
	}
	return out, nil
}

// listScopeResourceIDs 分页取满足条件的设备 id（第二返回值 = 是否撞了上限）。
//
// 必须分页：Page.Normalize 把 page_size 夹到 200，而 scope 上限是 2000 ——
// 不分页的话"我配了 500 台，实际只巡检了 200 台"会静默发生。
func (s *Service) listScopeResourceIDs(ctx context.Context, q ResourceQuery) ([]uint64, bool, error) {
	ids := make([]uint64, 0, 64)
	for page := 1; ; page++ {
		q.Page = Page{Page: page, PageSize: inspectionScopePageSize}
		rows, total, err := s.dep.Resources.ListResources(ctx, q)
		if err != nil {
			return nil, false, err
		}
		for _, r := range rows {
			if r != nil {
				ids = append(ids, r.ID)
			}
		}
		if len(ids) >= InspectionScopeMaxResources {
			return ids, true, nil
		}
		if len(rows) == 0 || int64(len(ids)) >= total {
			break
		}
		if page > 200 {
			// 兜底：total 与实际不一致时不死循环。
			break
		}
	}
	return ids, false, nil
}

// siteSubtreeIDsByID 把一组站点 id 展开成"自己 + 全部后代"。
//
// 与 resource_uc.go 的 siteSubtreeIDs 同一套 BFS，只是入口从 site_code 换成
// id 集合 —— scope 的 site_ids 选择器写的是 id（前端从站点树里多选）。
func (s *Service) siteSubtreeIDsByID(ctx context.Context, roots []uint64) ([]uint64, error) {
	sites, err := s.dep.Sites.SiteParentIndex(ctx, nil)
	if err != nil {
		return nil, err
	}
	children := make(map[uint64][]uint64, len(sites))
	existing := make(map[uint64]bool, len(sites))
	for _, site := range sites {
		existing[site.ID] = true
		if site.ParentID != nil {
			children[*site.ParentID] = append(children[*site.ParentID], site.ID)
		}
	}
	ids := make([]uint64, 0, 16)
	visited := make(map[uint64]bool, 16)
	queue := make([]uint64, 0, len(roots))
	for _, r := range roots {
		if existing[r] && !visited[r] {
			visited[r] = true
			queue = append(queue, r)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		ids = append(ids, id)
		for _, child := range children[id] {
			if visited[child] {
				continue
			}
			visited[child] = true
			queue = append(queue, child)
		}
	}
	return ids, nil
}
