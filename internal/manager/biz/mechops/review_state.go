package mechops

// T-33 / FR-405：复盘的两个**派生闭集** + 两个新载荷的结构与校验。
//
// 本文件只有"怎么判"，没有"怎么取数"、"怎么存"：
//   - 取数在 order_uc.go 的 SubmitReview / TransitionOrder；
//   - 存的两列在 model/mechops/order.go（review_due_at / reviewed_at）。
//
// 一条贯穿全文件的纪律：**有副作用才落标记，没有副作用就派生。**
// `review_state` 与 `review_timing` 都没有任何"到点必须发生的动作"（不发通知、
// 不改状态、不写幂等标记、不推外部），所以它们只能是读时计算的结果：
//
//	没有"标"这个动作 → 不存在幂等问题；
//	补了复盘 reviewed_at 一写 → 状态立刻从 overdue 变 done，**没有标记要清**。
//
// 将来要"到点催人复盘"时**不要**在 mechops 里新开 worker 写标记，让通知侧
// （T-52）按 review_due_at 做一次查询即可（设计 §7.3）。

import (
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ReviewWindow 是关单后的复盘时限。
//
// 与 T-30 的 SLA 不同，这一条**没有**按级别分档的需求（验收原文就是"24h"，
// 不分 P1~P4），所以是一个常量而不是一张目录表。改它只影响**今后**关单的行
// —— 已关单的行上冻结着各自的快照（ReviewDueAt），这是刻意的，见该列注释。
const ReviewWindow = 24 * time.Hour

// ---------------------------------------------------------------------------
// 一、review_state：现在要不要催
// ---------------------------------------------------------------------------

// ReviewState 是复盘状态的**派生**闭集（不落库）。
type ReviewState string

const (
	// ReviewStateNotClosed 还没关单：没有截止时刻，谈不上逾期。
	ReviewStateNotClosed ReviewState = "not_closed"
	// ReviewStatePending 已关单、未复盘、还没到截止时刻。
	ReviewStatePending ReviewState = "pending"
	// ReviewStateOverdue 已关单、未复盘、已过截止时刻 —— **验收说的"标逾期"**。
	ReviewStateOverdue ReviewState = "overdue"
	// ReviewStateDone 已复盘（不论是否迟到）。迟到的量由 ReviewLateMinutes 表达。
	ReviewStateDone ReviewState = "done"
)

// allReviewStates 是闭集，顺序即"该催的排前面"的展示顺序。
var allReviewStates = []ReviewState{
	ReviewStateOverdue, ReviewStatePending, ReviewStateNotClosed, ReviewStateDone,
}

// AllReviewStates 返回闭集副本（顺序 = 展示顺序）。
func AllReviewStates() []string {
	out := make([]string, 0, len(allReviewStates))
	for _, s := range allReviewStates {
		out = append(out, string(s))
	}
	return out
}

// IsReviewState 判断 v 是否属于四值闭集（防笔误写出新字符串）。
//
// handler 用它把非法取值挡成 400：**不静默当"不过滤"** —— 那会让一个拼错的
// 参数变成"给你看全部单"，而调用方以为自己在看逾期单（同 optionalUint 的先例）。
func IsReviewState(v string) bool {
	for _, s := range allReviewStates {
		if string(s) == v {
			return true
		}
	}
	return false
}

// ReviewStateOf 是纯函数：同样的输入永远同一个输出，不需要任何查询。
//
// 判定顺序即代码顺序，**`done` 必须排在最前**：
//
//	reviewed_at != nil  → done          ← 先判"做过"，补了就不算逾期
//	review_due_at == nil → not_closed    ← 没关单
//	now > due            → overdue
//	否则                 → pending
//
// `done` 排最前就是"可撤销"的全部实现：补了复盘，状态立刻从 overdue 变 done，
// 没有任何标记需要清理。
func ReviewStateOf(o *mechops.WorkOrder, now time.Time) ReviewState {
	if o == nil {
		return ""
	}
	if o.ReviewedAt != nil {
		return ReviewStateDone
	}
	if o.ReviewDueAt == nil {
		return ReviewStateNotClosed
	}
	if now.After(*o.ReviewDueAt) {
		return ReviewStateOverdue
	}
	return ReviewStatePending
}

// ---------------------------------------------------------------------------
// 二、review_timing：当初做得怎么样
// ---------------------------------------------------------------------------

// ReviewTiming 是"这次复盘算不算按时"的**派生**闭集（不落库）。
//
// 它必须存在，因为 SubmitReview 接受 `processing`（既有能力）：存在
// "边干边写一版复盘 → 几天后才关单"的路径，此时 reviewed_at < closed_at < due，
// 按 ReviewStateOf 得到 `done` —— 技术上没错（复盘确实存在），但它会让
// "按时复盘率"**虚高**，而虚高的方向是"看起来做得更好"，比漏算更危险。
type ReviewTiming string

const (
	// ReviewTimingBeforeClose 关单之前就写了复盘（边干边写的草稿）。
	// **不计入"按时"** —— 它在关单那一刻就已经存在，与"关单后多久补上"是两件事。
	// 若把它算成按时，任何人只要在干活时随手写一句，就永远不逾期。
	ReviewTimingBeforeClose ReviewTiming = "before_close"
	// ReviewTimingOnTime closed_at <= reviewed_at <= review_due_at。
	ReviewTimingOnTime ReviewTiming = "on_time"
	// ReviewTimingLate reviewed_at > review_due_at。
	ReviewTimingLate ReviewTiming = "late"
)

// allReviewTimings 是闭集。**没有零值成员**：未复盘时 Timing 是空串，
// 空串是"还没复盘"，不是第四种"及时性"。
var allReviewTimings = []ReviewTiming{
	ReviewTimingBeforeClose, ReviewTimingOnTime, ReviewTimingLate,
}

// AllReviewTimings 返回闭集副本。
func AllReviewTimings() []string {
	out := make([]string, 0, len(allReviewTimings))
	for _, t := range allReviewTimings {
		out = append(out, string(t))
	}
	return out
}

// IsReviewTiming 判断 v 是否属于三值闭集（空串返回 false）。
func IsReviewTiming(v string) bool {
	for _, t := range allReviewTimings {
		if string(t) == v {
			return true
		}
	}
	return false
}

// ReviewTimingOf 是纯函数（三档 + 空）。
//
//	reviewed_at == nil         → ""（未复盘，没有"及时性"这回事）
//	closed_at   == nil         → before_close（还没关单就写了）
//	reviewed_at <  closed_at   → before_close
//	reviewed_at <= due         → on_time
//	否则                        → late
//
// 边界：`reviewed_at == closed_at` 判 **on_time**（同一秒关单并复盘是按时，
// 不是提前）。用例里钉了这一格。
//
// due == nil 而 closed_at != nil 的组合**在回填之后不可达**（回填的出口条件就是
// "closed 且 due 为 NULL 的行数 = 0"）。真出现说明回填没跑，此时判 on_time：
// **宁可漏判迟到，不可在数据不全时指控别人迟到**。
func ReviewTimingOf(o *mechops.WorkOrder) ReviewTiming {
	if o == nil || o.ReviewedAt == nil {
		return ""
	}
	if o.ClosedAt == nil {
		return ReviewTimingBeforeClose
	}
	if o.ReviewedAt.Before(*o.ClosedAt) {
		return ReviewTimingBeforeClose
	}
	if o.ReviewDueAt == nil {
		return ReviewTimingOnTime
	}
	if o.ReviewedAt.After(*o.ReviewDueAt) {
		return ReviewTimingLate
	}
	return ReviewTimingOnTime
}

// ReviewLateMinutes 是迟到的分钟数，**向上取整**：任何正延迟至少记 1 分钟。
//
// 与 ReviewTimingOf 同源，而且这条不变量是**硬的**（由这里的取整方式保证）：
//
//	LateMinutes > 0  ⟺  Timing == late
//
// 为什么必须向上取整（这不是措辞问题，是契约问题）：用截断时"迟到 30 秒"会得到
// `late_minutes = 0` 而 `timing = late`，于是两件事同时不成立 —— 而 T-49 拿这个
// 数进绩效，任何写 `late_minutes > 0` 的人都会漏掉所有"迟到不到一分钟"的复盘。
// 语义上也更诚实：迟到 30 秒说"迟到 1 分钟"没错，说"迟到 0 分钟"读起来像没迟到。
//
// 全程整数运算（`(d + time.Minute - 1) / time.Minute`），**不碰浮点**：
// `d.Minutes()` 返回 float64，30 秒会被表示成 0.4999…，`math.Ceil` 给 0 还是 1
// 取决于精度 —— 把唯一性押在浮点表示上，正是本域一直在拒绝的做法。
//
// 未复盘 / 未关单 / due 为空一律 0：那是"没有数据"，不是"没有迟到"。
// 判断"是否迟到"请用 Timing（它在没有数据时是空串，与 on_time 可区分）。
func ReviewLateMinutes(o *mechops.WorkOrder) int {
	if o == nil || o.ReviewedAt == nil || o.ReviewDueAt == nil {
		return 0
	}
	d := o.ReviewedAt.Sub(*o.ReviewDueAt)
	if d <= 0 {
		return 0
	}
	return int((d + time.Minute - 1) / time.Minute)
}

// ---------------------------------------------------------------------------
// 二·五、是否返修（FR-405 复盘必填三问之一；P2-6）
// ---------------------------------------------------------------------------

// rework 的两态闭集（与 alert_labels.rework 同词表：yes | no）。
const (
	ReviewReworkYes = "yes"
	ReviewReworkNo  = "no"
)

// AllReviewReworkValues 返回闭集副本。
func AllReviewReworkValues() []string { return []string{ReviewReworkYes, ReviewReworkNo} }

// NormalizeReviewRework 归一化并校验 rework（大小写/空白容忍）。空串返回
// ok=false：复盘写入路径要求必填（FR-405「必填根因、是否返修、是否需备件」）。
func NormalizeReviewRework(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ReviewReworkYes:
		return ReviewReworkYes, true
	case ReviewReworkNo:
		return ReviewReworkNo, true
	default:
		return "", false
	}
}

// ValidateReviewRequired answers the FR-405 required-field contract at the
// review write entry: root cause, rework answer and parts answer are all
// mandatory. It is kept as a pure function so both SubmitReview and its tests
// read the same rules.
func ValidateReviewRequired(rootCauseClass, rework string, parts *PartsUsed) error {
	if strings.TrimSpace(rootCauseClass) == "" {
		return invalid("root_cause_class is required")
	}
	if _, ok := NormalizeReviewRework(rework); !ok {
		return invalid("rework is required and must be one of %v (got %q)", AllReviewReworkValues(), rework)
	}
	if parts == nil {
		return invalid("parts_used is required: answer whether spare parts were needed (status %q or %q)", PartsStatusNone, PartsStatusUsed)
	}
	if parts.Status == PartsStatusUnknown || strings.TrimSpace(parts.Status) == "" {
		return invalid("parts_used.status must be %q or %q (got %q): 是否需备件 is required", PartsStatusNone, PartsStatusUsed, parts.Status)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 三、备件：review_json.parts_used（本期只记录不拒绝）
// ---------------------------------------------------------------------------

// 备件使用情况的三值闭集。
const (
	// PartsStatusNone 这次没换件。
	PartsStatusNone = "none"
	// PartsStatusUsed 换了件，items 必须非空。
	PartsStatusUsed = "used"
	// PartsStatusUnknown **不知道 / 没填**。
	//
	// 它与"缺键"在**判定上是同一件事**（都表示"没有这份信息"），区别只在落库
	// 形状：服务端把缺键补成 unknown，于是 T-44/T-49 读的时候不必区分
	// "键不存在"与"键存在但空"——它们本来也无法区分（同 T-30 的 NULL/0 规则）。
	PartsStatusUnknown = "unknown"
)

// allPartsStatuses 是三值闭集。
var allPartsStatuses = []string{PartsStatusNone, PartsStatusUsed, PartsStatusUnknown}

// AllPartsStatuses 返回闭集副本。
func AllPartsStatuses() []string {
	out := make([]string, len(allPartsStatuses))
	copy(out, allPartsStatuses)
	return out
}

// IsPartsStatus 判断 v 是否属于三值闭集。
func IsPartsStatus(v string) bool {
	for _, s := range allPartsStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// PartItem 是一条备件消耗记录。
//
// **没有 part_code**：T-36 的备件主数据（part_code 唯一）才是权威编码，本期
// 没有它的引用契约。先存自由文本名与数量，T-37 落地后再对齐编码（届时可以用
// part_issued 事件自动填）。qty 本期**不做范围校验**（同一条理由：还没有权威
// 单位与刻度；现在卡一个 >=1 只会在 T-37 对齐时被迫放开）。
type PartItem struct {
	Name string `json:"name"`
	Qty  int    `json:"qty"`
}

// PartsUsed 是 review_json.parts_used 的结构。
type PartsUsed struct {
	Status string     `json:"status"`
	Items  []PartItem `json:"items,omitempty"`
}

// ValidatePartsUsed 校验备件段。**只在给出时校验**（nil = 没给 = 允许）。
//
// 两条规则，与设计 §4.4 的校验分层一致：
//
//	status 不在三值闭集 → 400
//	status == used 但 items 为空 → 400（"换了件"却说不出换了什么，是矛盾）
//
// ⚠️ **缺键不报错**（这里根本收不到错）：缺键由调用方补 unknown。
// 加"不填就 400"会把**现有**复盘入口打成 400 —— 前端（Orders.tsx 的复盘表单）
// 还没这个字段，那正是 T-21/T-29 踩过的"只加门禁没有写入路径 = 停机开关"。
// 收紧点是 T-40 把 parts_used 做进表单之后，改这里的一个 if 即可。
func ValidatePartsUsed(p *PartsUsed) error {
	if p == nil {
		return nil
	}
	if !IsPartsStatus(p.Status) {
		return invalid("parts_used.status must be one of %v (got %q)", AllPartsStatuses(), p.Status)
	}
	if p.Status == PartsStatusUsed && len(p.Items) == 0 {
		return invalid("parts_used.items must not be empty when status is %q", PartsStatusUsed)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 四、知识候选：review_json.knowledge_candidates（本期只到 pending_review）
// ---------------------------------------------------------------------------

// KnowledgeStatusPendingReview 是本期的**唯一**状态值。
//
// 不写 draft / published / archived：那些是 T-44 的状态机，在本期写出来就是
// **没实现的枚举值**（T-21 已明确反对预埋："口径还没定稿就不预埋"）。
// 也不写 reviewed_by / reviewed_at —— 没审核就没有审核人，不预埋空值。
const KnowledgeStatusPendingReview = "pending_review"

// ReviewMaxKnowledgeCandidates 是一张单最多能提的知识候选数。
//
// 上限存在的理由：复盘是"总结一次处置"，不是"写知识库"。没有上限时一次复盘
// 可以塞几十条，T-44 的审核队列会被一个人的批量投稿灌满 —— 审核是人工的。
const ReviewMaxKnowledgeCandidates = 5

// ReviewKnowledgeCandidate 是一条**复盘提交的**知识候选。
//
// ⚠️ 名字带 Review 前缀是必需的：本包已有 `KnowledgeCandidate`（T-31 的
// **检索结果**，字段是 entry_code / score / citation）。两者完全不同：
//   - 那个是"系统从知识库里捞出来推荐给你的"（只读、带打分）；
//   - 这个是"你在复盘里投稿的"（写入、待 T-44 审核）。
//
// 叫同一个名字会让调用方在 root_cause_merge 与 review 两处传错类型 —— 而
// Go 只在字段不兼容时才报错，两个结构体都叫 Candidate 时最容易看混。
type ReviewKnowledgeCandidate struct {
	// Title 必填：没有标题的候选在审核队列里无法被选择（只有正文的一坨文字
	// 谁也不会去读第二遍）。
	Title string   `json:"title"`
	Body  string   `json:"body,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	// Status 本期恒为 pending_review（服务端写死，忽略请求里的值）。
	Status string `json:"status"`
	// SubmittedBy / SubmittedAt 由服务端填（请求里的值被忽略）：
	// 投稿人必须是**当前调用者**，不能由客户端指定（否则可以冒名投稿）。
	SubmittedBy uint64 `json:"submitted_by"`
	SubmittedAt string `json:"submitted_at"`
}

// ValidateKnowledgeCandidates 校验知识候选：数量上限 + title 必填。
//
// title 只判"trim 后非空"：不限制长度会在 T-44 的标题列上炸，但那是 T-44 的
// 列宽问题；这里只挡"空标题"，因为空标题在审核队列里就是一行看不见的空白。
func ValidateReviewKnowledgeCandidates(list []ReviewKnowledgeCandidate) error {
	if len(list) > ReviewMaxKnowledgeCandidates {
		return invalid("at most %d knowledge candidates per review (got %d)",
			ReviewMaxKnowledgeCandidates, len(list))
	}
	for i, c := range list {
		if strings.TrimSpace(c.Title) == "" {
			return invalid("knowledge_candidates[%d].title is required", i)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 五、响应视图（不落库）
// ---------------------------------------------------------------------------

// ReviewView 是 GET /orders/{id} 的 `review` 段（与 T-30 的 cost / sla 同形）。
//
// 七段全部是派生：`Review` 是 review_json 的原文透传（前端与 T-44 直接读它），
// 其余六个是"把 JSON 里的东西翻译成可判断的字段"。**不重复计算**：State /
// Timing / LateMinutes / Incomplete 各由一个纯函数给出。
type ReviewView struct {
	// State 见 ReviewStateOf（not_closed / pending / overdue / done）。
	State string `json:"state"`
	// Timing 未复盘时为空串（见 ReviewTimingOf）。
	Timing string `json:"timing"`
	// DueAt 是行上冻结的截止时刻；未关单为 null。
	DueAt *time.Time `json:"due_at"`
	// ReviewedAt 是**第一次**复盘时刻（列），不是 JSON 里那个"最后一次"。
	ReviewedAt *time.Time `json:"reviewed_at"`
	// LateMinutes 见 ReviewLateMinutes（≤0 记 0）。
	LateMinutes int `json:"late_minutes"`
	// Incomplete 表示这条复盘缺了本期要求的必备信息（见 ReviewIncomplete）。
	Incomplete bool `json:"incomplete"`
	// Review 是 review_json 原文（未复盘时为 {}）。
	Review map[string]any `json:"review"`
}

// ReviewIncomplete 判断一条 review_json 是否"不完整"。
//
// ⚠️ **这里只有备件与知识候选两条判据，不许加"缺返修 / 缺根因"**：
// `labelMissing` 对无 incident 的单一律早退，所以**现场报修单与台账整改单
// 永远没有 label 行**，也就没有 rework / root_cause_confirmed。在这里加那两条，
// 会让所有现场报修单的复盘**永久显示"不完整"**，而人根本没法把它填完整
// （复盘里没有这两个字段）。设计 §4.6.2 把这条写死是有原因的。
//
// 反向禁令：**不要**为了"让判定看起来一致"去 label 侧给无 incident 的单造一条
// 空标注 —— 标注表主键是 incident_id（uk_al_incident），造空行会污染标注率的
// 分母，而 T-21 的误报率就建在那张表上。
//
// 判据细节：`parts_used` 缺键与 `status == unknown` 在这里是**同一件事**
// （都表示"没有这份信息"）。服务端写库时把缺键补成 unknown，所以落库后缺键
// 不再出现，但判定式仍然只认"none / used"两个确定值 —— 这样"以前写进去的
// 老 JSON"与"新写的 JSON"判定一致。
func ReviewIncomplete(review map[string]any) bool {
	// 备件：只有"确实没换"与"确实换了"算填过。
	if !partsUsedAnswered(review) {
		return true
	}
	// 知识候选：给了就必须有标题（写入时已校验，这里兜住手工改库/老数据）。
	for _, raw := range anySlice(review["knowledge_candidates"]) {
		entry, ok := raw.(map[string]any)
		if !ok {
			return true
		}
		if strings.TrimSpace(anyString(entry["title"])) == "" {
			return true
		}
	}
	return false
}

// partsUsedAnswered 报告 parts_used 是否给出了确定答案（none / used）。
func partsUsedAnswered(review map[string]any) bool {
	raw, ok := review["parts_used"]
	if !ok {
		return false
	}
	section, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	status := anyString(section["status"])
	return status == PartsStatusNone || status == PartsStatusUsed
}

// BuildReviewView 是 ReviewView 的唯一构造点（state / timing / late / incomplete
// 各调一个纯函数，不在这里重新推导规则）。
func BuildReviewView(o *mechops.WorkOrder, now time.Time) ReviewView {
	view := ReviewView{Review: map[string]any{}}
	if o == nil {
		return view
	}
	view.State = string(ReviewStateOf(o, now))
	view.Timing = string(ReviewTimingOf(o))
	view.DueAt = o.ReviewDueAt
	view.ReviewedAt = o.ReviewedAt
	view.LateMinutes = ReviewLateMinutes(o)
	review := parseJSONObject(o.ReviewJSON)
	view.Review = review
	view.Incomplete = ReviewIncomplete(review)
	return view
}

// anyString 把 JSON 解出来的 any 安全地读成 string。
func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// anySlice 把 JSON 解出来的 any 安全地读成切片。
func anySlice(v any) []any {
	if list, ok := v.([]any); ok {
		return list
	}
	return nil
}

// reviewEventNote 给复盘事件一个能区分首次 / 修订的文案（**不改事件类型**，
// `note` 已在 11 类闭集里）。历史在事件表里：review_json 每次覆写，只有事件
// 追加 —— 所以"改过几版"要靠事件链看出来。
func reviewEventNote(first bool) string {
	if first {
		return "复盘提交"
	}
	return "复盘修订"
}
