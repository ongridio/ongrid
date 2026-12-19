package mechops

// ---------------------------------------------------------------------------
// T-39 / FR-501 巡检结果合并（H5 分批 / 多人提交）
//
// 这条用例存在的理由是一句验收原文：「巡检项已被他人完成则跳过不覆盖」。
// 在它之前，这句话**没有落点**：
//
//   - `CreateInspectionRun` 每次都新建一条 run（`client_op_id` 的幂等语义是
//     "整条提交重放 → 返回既有 run"），所以"两个人对同一次巡检各交一部分"
//     根本表达不出来；
//   - 调度器建的 `running` run（`results_json='[]'`）没有任何端点能写进结果，
//     它只会被 reaper 在 2 小时后推到 `aborted`。
//
// 于是这里造的是"往**既有** run 里合并一项或几项结论"的能力。三条口径：
//
//  1. **`skipped` 不是结论**。`ok / abnormal / failed / dry_run` 才是"有人做过
//     并有答案"；`skipped` 表示"这项没做"（写验证没开、非必填没报、坏项），
//     必须允许被后来的真实结论覆盖。写成"code 存在就算有人做过"，则第一批
//     提交里的 `skipped` 会永久挡住第二个人交上来的 `ok` —— 分批提交永远交
//     不完整，而界面每一批都显示成功。
//  2. **不覆盖别人的结论，但要把这件事告诉调用方**。被跳过的 code 必须回给
//     H5（`skipped_codes[]`）：否则现场以为整批都成了，把项从待办里划掉，
//     漏检无人知道。
//  3. **并发用 CAS，不用行锁**。见 store.MergeRunResults 的注释：SQLite 没有
//     `SELECT ... FOR UPDATE`，而 CAS 在两个方言上是同一条 SQL。
//
// ⚠️ 与 `CreateInspectionRun` 的一处**刻意的行为差异**（第 4 步）：那边是
// "客户端说这次交完了"，缺必填项 ⇒ `failed(missing_required_items)`；这边是
// "客户端只交了这一批"，缺必填项 ⇒ **仍是 running**，不写 `finished_at`。
// 判据仍然只有一处实现：先照原样调 `deriveInspectionOutcome`，只在它答出
// `failed(missing_required_items)` 时把结论改回 running —— 也就是说"缺哪些项
// 算没交完"这条规则**一行都没有重写**，这里只改了对那个答案的处置。
// 不这样做的话，第一批提交就会把 run 打成 failed，第二批再也写不进去（终态）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// inspectionMergeAttempts 是合并的总尝试次数（首次 + 一次重试）。
	//
	// 重试一次足够：冲突窗口只有"读完之后、写之前"那几毫秒，而在这个窗口里
	// 撞车的概率与"同一张单同一时刻有两个人在交结果"同阶。再多几次也不会让
	// 一次真正的双击变得更好，反而把 409 推到用户更晚才看到。
	inspectionMergeAttempts = 2
	// inspectionH5TaskRunLimit 是 H5 任务包里"今日进行中"的 run 上限。
	//
	// H5 的离线缓存是整包落盘的，所以上限定得保守：一个路段一天同时开着的
	// 巡检单不会超过几十条，100 已经覆盖"分批提交期间跨天补交"的余量。
	inspectionH5TaskRunLimit = 100
)

// ErrInspectionConcurrentSubmit 合并时连续两次 CAS 都落空（409）。
//
// 与"run 已是终态"的 409 区分开，因为前端要做的**处置完全不同**：
//
//	终态（mechops.conflict）                  → 这条 run 交不进去了，改为新建一条（端点 #2）
//	并发冲突（mechops.inspection_concurrent_submit） → 同一刻另一个提交赢了，等一下重试即可
//
// 合成一个 409 的话，H5 只能二选一：要么误建一条重复 run，要么让用户白等。
var ErrInspectionConcurrentSubmit = errors.New("mechops.inspection_concurrent_submit")

// InspectionMergeInput 是 POST /h5/inspection/runs/{id}/results 的请求体。
//
// 只有 results：run 的身份在路径里，终态/报告/finished_at 全由服务端派生
// （与 T-34 同一条纪律 —— 客户端说"我完成了"不算证据）。
type InspectionMergeInput struct {
	Results []CheckResult `json:"results"`
}

// InspectionMergeResult 是合并的响应。
//
// **必须同时给 applied_codes 与 skipped_codes**：只给"成功"的话，H5 会把别人
// 做过的项当成自己做的划掉；只给 skipped 的话，又看不出哪些落库了。
type InspectionMergeResult struct {
	RunID uint64 `json:"run_id"`
	// State 是合并之后的**当前**状态：分批中间批仍是 running。
	State string `json:"state"`
	// AppliedCodes / SkippedCodes 都按合并时的处理顺序给出，前端可逐条提示。
	AppliedCodes []string `json:"applied_codes"`
	SkippedCodes []string `json:"skipped_codes"`
	// FinishedAt 只在这一次合并让 run 进入终态时非空。
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// concurrentSubmitError 是"连续两次 CAS 落空"的 409。
type concurrentSubmitError struct {
	RunID uint64
}

func (e *concurrentSubmitError) Error() string {
	id := uint64(0)
	if e != nil {
		id = e.RunID
	}
	return fmt.Sprintf("%s: 巡检单 #%d 在被别人同时提交，两次尝试都没写进去。"+
		"下一步：等一两秒重试即可（这次提交的内容没有丢，重试时会重新合并）",
		ErrInspectionConcurrentSubmit.Error(), id)
}

func (e *concurrentSubmitError) Is(target error) bool {
	return target == ErrInspectionConcurrentSubmit || target == errs.ErrConflict
}

func (e *concurrentSubmitError) ErrorDetail() any {
	if e == nil {
		return nil
	}
	return map[string]any{"run_id": e.RunID, "retryable": true}
}

// isConclusiveCheckState 是「这一项算不算已经有人做过并给了答案」的**唯一**判据。
//
// `skipped` 刻意不在里面：它表示"没做"，不是"做完了并得出一个结论"。把它算成
// 结论的后果见文件头 ①（分批永远交不完整）。
func isConclusiveCheckState(state string) bool {
	switch state {
	case mechops.InspectionResultOK, mechops.InspectionResultAbnormal,
		mechops.InspectionResultFailed, mechops.InspectionResultDryRun:
		return true
	}
	return false
}

// isMissingRequiredOutcome 报告"派生结论是缺必填项"，也就是"这一批还没交完"。
//
// **判定只有这一处**，两个调用点对它的**处置**也完全一致（保持 running、
// 不写 finished_at、只落真实上报的结果）；差别只在"谁来用它"：
//
//   - 合并（run 已经在跑）：无条件用 —— 那条 run 本来就在 running，缺必填项
//     就是还没交完，判成 failed 会让第二批再也写不进去（终态）。
//   - h5_offline 的**首次建 run**（D1）：只对这一种 source 用。PC 手工录入是
//     "一次交完"的会话形态，缺项就是真的失败，报表必须看得见；而现场是
//     "走一段交一段"，首批只录了一半是**常态**。
//
// 为什么把这条偏差限定在 source 上、而不是"前端提交前先确认"：那只是把系统的
// 缺陷变成用户的选择题，现场照样会点。两个 session 形态不同，就由 source 表达。
func isMissingRequiredOutcome(outcome InspectionOutcome) bool {
	return outcome.State == mechops.InspectionFailed &&
		outcome.StateReason == mechops.InspectionReasonMissingRequiredItems
}

// IsMergeableInspectionSource 报告一条 run 能不能被合并写入。
//
// 只有两种来源可合并：
//
//	scheduler   调度器建的空壳 run（这次巡检正在进行，等现场往上写结果）
//	h5_offline  现场端新建的 run（可能还有后续批次要补）
//
// `manual` 刻意排除：PC 手工发起的 run 在 `CreateInspectionRun` 里**一次就交完**
// （整条 run 带 results 建出来），它没有"进行中"的阶段，允许合并等于给了一个
// 事后改写别人结论的口子。
func IsMergeableInspectionSource(source string) bool {
	switch source {
	case mechops.InspectionSourceScheduler, mechops.InspectionSourceH5Offline:
		return true
	}
	return false
}

// mergeCheckResults 是合并的纯函数：把 incoming 合进 existing。
//
// 返回值三件：合并后的全集（existing 顺序在前，本次写入的按上报顺序追加）、
// 本次真正写入的 code、以及被跳过的 code（别人的结论优先）。
//
// 为什么"已有 skipped 就覆盖、已有其它结论就跳过"写在一处纯函数里：这条判据是
// 整片验收的判据，它一旦散落到调用点，某一天就会有一个分支写成"code 存在就跳过"，
// 而那正是验收会静默失效的地方。
func mergeCheckResults(existing, incoming []CheckResult) (merged []CheckResult, applied, skipped []string) {
	// 同一批里重复的 code 取**第一条**（与 deriveInspectionOutcome 的容忍口径一致：
	// 客户端重试会把同一项再报一次，没必要因此 400）。
	byCode := make(map[string]CheckResult, len(incoming))
	order := make([]string, 0, len(incoming))
	for _, r := range incoming {
		if _, dup := byCode[r.Code]; dup {
			continue
		}
		byCode[r.Code] = r
		order = append(order, r.Code)
	}

	// existing 里同一个 code 可能已经出现多次（历史数据），以**第一条**为准：
	// 后面的覆盖前面的会让"谁先做的"取决于 JSON 里的顺序。
	current := make(map[string]CheckResult, len(existing))
	for _, r := range existing {
		if _, dup := current[r.Code]; dup {
			continue
		}
		current[r.Code] = r
	}

	// 落点是"就地替换"而不是"追加"，这一步是 `skipped` 能被覆盖的关键：
	// 追加会留下两条同 code 的结果，而 `deriveInspectionOutcome` 对重复 code
	// 取**第一条**（它容忍客户端重试），于是旧的 `skipped` 会赢 —— 覆盖看起来
	// 发生了（applied_codes 里有它），落库的却还是"没做"。
	merged = make([]CheckResult, 0, len(existing)+len(incoming))
	at := make(map[string]int, len(existing)+len(incoming))
	for _, r := range existing {
		if _, dup := at[r.Code]; dup {
			// 历史数据里同一个 code 可能有多条：只留第一条，顺手把它清干净。
			// （否则下一次合并又要面对同一个"谁赢"的问题，而答案取决于 JSON 顺序。）
			continue
		}
		at[r.Code] = len(merged)
		merged = append(merged, r)
	}
	applied = make([]string, 0, len(incoming))
	skipped = make([]string, 0)
	for _, code := range order {
		res := byCode[code]
		if prev, ok := current[code]; ok && isConclusiveCheckState(prev.State) {
			skipped = append(skipped, code)
			continue
		}
		if pos, ok := at[code]; ok {
			merged[pos] = res // 覆盖掉那条 skipped，位置不变（报告顺序稳定）。
		} else {
			at[code] = len(merged)
			merged = append(merged, res)
		}
		applied = append(applied, code)
	}
	return merged, applied, skipped
}

// MergeInspectionRunResults 把一批检查结果合并进一条**进行中**的 run。
//
// 六步（设计 §16.2）：读 run → 校验上报项 → 逐项合并 → 用当时的计划重算终态 →
// CAS 写回 → 落空则重试一次，仍落空 409。
func (s *Service) MergeInspectionRunResults(
	ctx context.Context, sc Scope, runID uint64, in *InspectionMergeInput,
) (*InspectionMergeResult, error) {
	if err := s.requireInspections(); err != nil {
		return nil, err
	}
	if runID == 0 {
		return nil, invalid("inspection run id is required")
	}
	if in == nil || len(in.Results) == 0 {
		return nil, invalid("results is required: 一次合并至少要带一项结论（空提交会让 run 一直停在 running）")
	}
	// 形状先判（code 非空 / state 在闭集内）：这是 400，与"run 能不能写"无关 ——
	// 让用户先看到"你填错了"，而不是先看到"这条单不能交了"。
	incoming, err := ValidateCheckResults(in.Results)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < inspectionMergeAttempts; attempt++ {
		run, err := s.dep.Inspections.GetRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		// T-51 P1-3（收尾）：**中心守卫也要在写路径上**。
		//
		// run 的中心是从 plan_id 继承的。读面（`InspectionReport`）与建面
		// （`CreateInspectionRun`）都判了，合并却没判 —— 那句"B 中心的人拿 A 中心
		// run 的 id 能合并结果"就是"读 403、写 200"最糟的那一半，而合并会**改
		// 结论**（谁能把 abnormal 改成 ok，谁就能把巡检报表做平）。
		//
		// 顺序：中心 → 行级（设计 §十 16 的通用规则，先判"这个对象是不是你的"，
		// 再判"你这个动作合不合规"）。中心更特异、也更要紧，所以放在
		// requireInspectionRunAccess 之前。
		//
		// 计划取不到时**不在这里报错**：下面还会严格取一次（`plan, err :=`），
		// 让那句报错保持原来的位置与顺序（先 409 状态冲突、后 plan not found 的
		// 既有次序不翻过来）。这里只是"能判就判"。
		if plan, perr := s.dep.Inspections.GetPlan(ctx, run.PlanID); perr == nil && plan != nil {
			if err := requireDerivedCentreVisible(sc, plan.Dom,
				ActionInspectionRunMerge, TargetInspectionRun, uitoa(run.ID)); err != nil {
				return nil, err
			}
		}
		// T51-11：**合并路径的越界**。合并会改结论（谁能把 abnormal 改成 ok，
		// 谁就能把巡检报表做平），所以它比读更严：只要调用者在任何中心是 F，
		// 就只能合并自己执行的那条 run。
		//
		// 为什么这条判在循环里而不是循环外：CAS 落空会重读重合并，而重读到的
		// run 可能已经换了一条（run 不会被换 id，但重试是免费的一致性点 ——
		// 判据和它判的那份数据取自同一个快照，比"先判后读"少一个时间窗）。
		// 代价是零：判据是纯内存比较，没有额外 IO。
		if err := requireInspectionRunAccess(sc, run, ActionInspectionRunMerge); err != nil {
			return nil, err
		}
		if run.State != mechops.InspectionRunning {
			// 终态不可写入：run 是事实，不是可编辑对象（T-34 §5.2）。要补结论
			// 只能新建一条 —— 这也是 H5 拿到这个 409 之后该做的事。
			return nil, conflict("inspection run %s is %s, not running: results can no longer be merged",
				run.RunCode, run.State)
		}
		if !IsMergeableInspectionSource(run.Source) {
			return nil, conflict("inspection run %s has source %q: only scheduler / h5_offline runs accept incremental results",
				run.RunCode, run.Source)
		}

		existing := ParseResults(run.ResultsJSON)
		merged, applied, skipped := mergeCheckResults(existing, incoming)
		result := &InspectionMergeResult{
			RunID:        run.ID,
			State:        run.State,
			AppliedCodes: applied,
			SkippedCodes: skipped,
			FinishedAt:   run.FinishedAt,
		}
		if len(applied) == 0 {
			// 整批都已被别人做过：**不写库、不算失败**。回 200 + 全量 skipped_codes，
			// 让 H5 把每一项都提示成"已由他人完成"。写库只会把一个没有任何变化的
			// 版本号推高，让别人的 CAS 白落空一次。
			return result, nil
		}

		plan, err := s.dep.Inspections.GetPlan(ctx, run.PlanID)
		if err != nil {
			return nil, err
		}
		items, err := ParseCheckItems(plan.CheckItemsJSON)
		if err != nil {
			// 计划坏了 → 无法判断"缺不缺必填项"。不静默接受（同 CreateInspectionRun）。
			return nil, fmt.Errorf("%w: plan %d has unreadable check_items_json", errs.ErrConflict, plan.ID)
		}
		scope, err := ParseInspectionScope(plan.ScopeJSON)
		if err != nil {
			return nil, fmt.Errorf("%w: plan %d has unreadable scope_json", errs.ErrConflict, plan.ID)
		}
		// scope 每次合并都重解析：write_verify 项的结论是**服务端据当时设备集算的**，
		// 而设备集在两次提交之间可能变了。用缓存的旧集合会让最后一批的结论与当时
		// 的设备对不上。
		resolved, err := s.ResolveInspectionScope(ctx, scope)
		if err != nil {
			return nil, err
		}

		now := time.Now()
		outcome := s.deriveInspectionOutcome(ctx, plan, items, run.DryRun, resolved.ResourceIDs,
			merged, run.Source, run.StartedAt, now)
		nextState, nextReport, nextFinished := outcome.State, outcome.ReportMd, &now
		persist := outcome.Results
		if isMissingRequiredOutcome(outcome) {
			// 还没交完（见文件头的行为差异说明）：保持 running、不写 finished_at，
			// 只落**真实上报**的那部分结论。
			//
			// 为什么这里不落 outcome.Results：它为每个未上报的必填项补了一条
			// `skipped(not_reported)`，那是"这次没交"的结论，而不是"这项没做"的
			// 事实。提前落库会让下一批的合并看到一批假的"没做"，也会让中途来读
			// 报告的人以为这些项已经被人处理过。
			nextState = mechops.InspectionRunning
			nextReport = run.ReportMd
			nextFinished = nil
			persist = merged
		}

		// P3-1：合并后的 JSON 与库里**逐字节相同**时直接返回，不写库。
		//
		// 出现的场景是"把同一批 skipped 再交一次"：按判据 skipped 不是结论所以要写，
		// 但写进去的内容一个字都没变，`Updates` 里唯一变化的是 updated_at。而 MySQL
		// 默认不开 `CLIENT_FOUND_ROWS`，`RowsAffected` 数的是**实际改变的行** → 0 →
		// 触发重试 → 再 0 → 报一个假的 409「被并发提交」，而根本没人并发。
		//
		// 顺带去掉对"updated_at 一定变化"的隐式依赖（它的精度取决于列定义与方言），
		// 也正是设计里"整批都被人做过时不写库、别把版本号推高"那条的原意。
		//
		// ⚠️ SQLite 上数的是匹配行，所以本机测不出这个 bug —— 这正是要在代码里
		// 加固而不是靠用例发现的原因。
		persistJSON := marshalJSON(persist)
		if persistJSON == run.ResultsJSON {
			return result, nil
		}

		rows, err := s.dep.Inspections.MergeRunResults(ctx, MergeRunResultsWrite{
			RunID:             run.ID,
			ExpectResultsJSON: run.ResultsJSON,
			ResultsJSON:       persistJSON,
			State:             nextState,
			ReportMd:          nextReport,
			FinishedAt:        nextFinished,
		})
		if err != nil {
			return nil, err
		}
		if rows > 0 {
			result.State = nextState
			result.FinishedAt = nextFinished
			return result, nil
		}
		// rows == 0：读到之后有人先写了（或行在此期间不存在）。下一轮重读重合并 ——
		// 这正是"两个人的结论都不丢"的地方：赢家的结果已经落库，我们这一轮读到的
		// 就是它，于是只把剩下的项合并进去。
	}

	return nil, &concurrentSubmitError{RunID: runID}
}

// ---------------------------------------------------------------------------
// H5 任务包（离线缓存的唯一数据源）
// ---------------------------------------------------------------------------

// H5InspectionTasks 是 GET /h5/inspection/tasks 的响应。
//
// 一次往返同时给"计划"和"今天的进行中执行"：H5 的离线缓存是整包落盘的，
// 分两个端点意味着断网前那一次刷新可能只成功一半（拿到计划、没拿到 run），
// 于是现场会为一次已经在进行的巡检重复建一条新 run。
type H5InspectionTasks struct {
	// Plans 只含**启用**的计划：停用的计划不下发，否则现场会按它去执行。
	Plans []InspectionPlanView `json:"plans"`
	// Runs 是今日 started 且仍在 running 的执行（含已有的 results）。
	//
	// ⚠️ 不做中心隔离：`mechops_inspection_runs` 没有 assignee_id，计划表也没有
	// section_code 列（section 藏在 scope_json 里）。这是既有缺口（`inspection:list`
	// 本来就给 F 看全部计划），登记在 T-51 的行级隔离里，不在本片偷偷补一层
	// 半吊子的过滤 —— 那种过滤会让"我该做的巡检变少了"变成不可解释的现象。
	Runs []InspectionRunView `json:"runs"`
	// PlansVersion 是**全部计划**（含停用、含软删）的 max(updated_at)，
	// **取值范围与 plans[] 不同** —— 这个不对称是有意的，别"顺手对齐"。
	//
	// 版本号取全集：把最新那份计划**停用**时，max 必须变，H5 才会整批重拉；
	// 下发取子集：停用的计划不该被现场执行。两者取同一个集合就会让"停用"静默
	// 失效 —— 现场继续按一张已停用的计划执行，最长到本地 7 天 TTL 到期，而这
	// 正是"plans[] 只下发启用计划"想防的事。
	//
	// ⚠️ 前端不要自己写 `max(plans[].updated_at)`：那个子集算出来的值与本字段
	// 不相等，结果是"每次刷新都判定没变"或"永远重拉"。也正因为它是服务端算的，
	// 时区解析只有一处。
	//
	// 已知残留：**软删**不一定推 updated_at，所以"删掉一张计划"可能不改变版本号，
	// 那条只能靠 plans[] 的集合差发现。别把本字段当删除通知用。
	PlansVersion *time.Time `json:"plans_version,omitempty"`
	GeneratedAt  time.Time  `json:"generated_at"`
}

// ListH5InspectionTasks 组装 H5 的任务包。
func (s *Service) ListH5InspectionTasks(ctx context.Context, sc Scope) (*H5InspectionTasks, error) {
	if err := s.requireInspections(); err != nil {
		return nil, err
	}
	enabled := true
	plans, _, err := s.ListInspectionPlans(ctx, sc, InspectionPlanFilter{Enabled: &enabled})
	if err != nil {
		return nil, err
	}
	out := &H5InspectionTasks{Plans: plans, Runs: []InspectionRunView{}, GeneratedAt: time.Now()}
	// 版本号取**全部计划**（含停用、含软删）的 max(updated_at)，而 plans[] 只下发
	// 启用的那批 —— 这个**不对称是有意的**（P2-1）：
	//
	//   只在"下发的子集"上取 max 时，"把**最新的**那份计划停用"不会改变信号，
	//   于是 H5 的整批重拉判据不触发，现场会继续按一张已停用的计划执行 ——
	//   最长到本地 7 天 TTL 到期。而"计划停用后不再执行"正是 plans[] 只下发
	//   启用计划的全部目的，版本号把它漏回去了。
	//
	// 代价是停用/改计划各引起一次整批重拉（计划是十级，重拉一次是几十 KB）；
	// 收益是"停用立刻生效"。这个方向的取舍比反过来明确。
	version, err := s.dep.Inspections.MaxPlanUpdatedAt(ctx)
	if err != nil {
		return nil, err
	}
	if !version.IsZero() {
		v := version
		out.PlansVersion = &v
	}

	// "今日" 用**服务器本地时区**的当日 0 点：跨方言的日期截断（DATE_FORMAT /
	// strftime）是三禁之一，而边界在 Go 侧算好再作为参数传下去，两种库同一条 SQL。
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	page := Page{Page: 1, PageSize: inspectionH5TaskRunLimit}
	page.Normalize()
	runs, _, err := s.ListInspectionRuns(ctx, sc, InspectionRunFilter{
		Page: page, State: mechops.InspectionRunning, From: &dayStart,
	})
	if err != nil {
		return nil, err
	}
	if runs != nil {
		out.Runs = runs
	}
	// 顺序稳定：按 started_at 升序（H5 按这个顺序列出"今天在跑的"，两次刷新
	// 之间不会因为 map 顺序而跳动）。
	sort.SliceStable(out.Runs, func(i, j int) bool {
		if out.Runs[i].StartedAt.Equal(out.Runs[j].StartedAt) {
			return out.Runs[i].ID < out.Runs[j].ID
		}
		return out.Runs[i].StartedAt.Before(out.Runs[j].StartedAt)
	})
	return out, nil
}
