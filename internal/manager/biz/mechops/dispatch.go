package mechops

// T-32 / FR-403：派单候选的**口径与纯函数**（零 IO、零 float64）。
//
// 本文件只有"怎么算"，没有"怎么取数"：取数在 dispatch_uc.go，落库在
// data/mechops/store/technician.go。一条纪律：**这里不允许出现 float64** ——
// 验收的硬约束是"同样数据出同样顺序"，而浮点累加让并列顺序变成概率事件
// （NaN 与精度抖动连 tiebreak 都救不了）。比例一律写成整数乘数。
//
// 三个不变式在这里被**构造**出来（而不是在测试里事后检查）：
//
//	① score ∈ [0, MaxDispatchScore]
//	② Σ factors[i].Value × weight[i] == score
//	③ 排序五维，最后一维 user_id 唯一 → 两次请求逐项相同

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// 一、技能（问题 1）：resource_type 是门槛，fault_family 是精调
// ---------------------------------------------------------------------------

// TechnicianSkills 是 skills_json 的结构（设计 §3.1）。
//
// 两个轴为什么是这两个：
//   - `resource_type`（13 类，T-02 闭集）答"会不会修这类设备"—— **门槛**；
//   - `fault_family`（6 值，T-18 闭集）答"擅长修哪一类原因"—— **精调**。
//
// **不用 `template_code`**：它等同于 T-31 的 `fault_code`，是"根因候选键"而不是
// 人的属性；规则会随 T-19 治理改名/退役（enabled=false、软删），把人的技能声明
// 绑在规则治理上会让"会修摄像机"退化成"会修 camera_offline 这一条规则"。
//
// 与既有的 `SkillPort`（EP-6 的 AI 动作技能 Run/List）**毫无关系** —— 命名上
// 刻意不复用 "Skill" 前缀做类型名，免得下一个人去找 SkillPort 的实现。
type TechnicianSkills struct {
	ResourceTypes []string `json:"resource_types,omitempty"`
	FaultFamilies []string `json:"fault_families,omitempty"`
}

// Empty 报告这份技能声明是否"什么都没写"（= 未登记）。
func (s TechnicianSkills) Empty() bool {
	return len(s.ResourceTypes) == 0 && len(s.FaultFamilies) == 0
}

// NormalizeTechnicianSkills 去重、trim 并保持首次出现顺序。
//
// 保持顺序而不是排序：管理员录入的顺序是他脑子里的顺序，回显时打乱会让人以为
// 系统改了他的输入（与 T-31 候选顺序"不按 map 遍历"同一条纪律）。
func NormalizeTechnicianSkills(s TechnicianSkills) TechnicianSkills {
	out := TechnicianSkills{
		ResourceTypes: dedupeStrings(s.ResourceTypes),
		FaultFamilies: dedupeStrings(s.FaultFamilies),
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// ParseTechnicianSkills 解析 skills_json。
//
// 三个返回值而不是一个 error：**坏 JSON 不是错误，是"未登记"**。一条画像的坏
// 数据不该让整个派单面板打不开（与 T-18 的 evidenceFindings"坏 JSON 降级为空"
// 同一立场）。`invalid=true` 让调用方能在响应里标出来，而不是静默假装他没写。
//
//	raw 为空 / 空对象 / 全部数组为空 → registered=false, invalid=false
//	坏 JSON                        → registered=false, invalid=true
//	正常                           → registered=true
func ParseTechnicianSkills(raw string) (skills TechnicianSkills, registered bool, invalid bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return TechnicianSkills{}, false, false
	}
	var decoded TechnicianSkills
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return TechnicianSkills{}, false, true
	}
	skills = NormalizeTechnicianSkills(decoded)
	return skills, !skills.Empty(), false
}

// MarshalTechnicianSkills 落库前的序列化。未登记写成 "{}"（不是空串）：
// 空串与"这一列没被写过"不可区分，而 "{}" 是一个明确的"登记过，什么都没声明"。
func MarshalTechnicianSkills(s TechnicianSkills) string {
	normalized := NormalizeTechnicianSkills(s)
	if normalized.Empty() {
		return "{}"
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// 技能分（0..100，整数，设计 §3.4）。
const (
	// SkillScoreMax 类型命中 + 族命中：最匹配。
	SkillScoreMax = 100
	// SkillScoreTypeOnly 类型命中、族没说到（未声明或未命中）。
	//
	// 族是**加分项，不是减分项**：声明了族但没命中也给 70。否则"声明得越细
	// 越吃亏"，管理员会干脆不声明族 —— 那不是严谨，那是数据腐化。
	SkillScoreTypeOnly = 70
	// SkillScoreUnregistered 未登记 = 中性 50。
	//
	// **未登记 ≠ 什么都不会**：新库第一天全员未登记，全判 0 会让排序退化成
	// "位置+负荷"，而读者以为那是技能排序的结果。
	SkillScoreUnregistered = 50
	// SkillScoreNone 类型未命中 = 0（类型是门槛，族不越过类型给分）。
	SkillScoreNone = 0
)

// SkillScore 按"类型是门槛、族是精调"算技能分。
//
//	类型命中 + 族命中        → 100
//	类型命中、族未声明/未命中 → 70
//	类型未命中（无论族）      → 0
//	未登记                  → 50（中性，不猜）
//
// needType 为空（工单的主设备查不出来）时返回 50 而不是 0：**不知道需要什么**
// 与**不需要**是两件事，判 0 等于凭空惩罚所有人（与"位置未知=50"同一条口径）。
func SkillScore(skills TechnicianSkills, registered bool, needType, needFamily string) int {
	if !registered {
		return SkillScoreUnregistered
	}
	if needType == "" {
		return SkillScoreUnregistered
	}
	if !containsString(skills.ResourceTypes, needType) {
		return SkillScoreNone
	}
	if needFamily != "" && containsString(skills.FaultFamilies, needFamily) {
		return SkillScoreMax
	}
	return SkillScoreTypeOnly
}

// ---------------------------------------------------------------------------
// 二、位置（问题 4）：站点树 LCA 距离，**不是拓扑跳数**
// ---------------------------------------------------------------------------

// 位置分（整数桶，设计 §5.1）。
const (
	// LocationScoreSameSite 同一站点。
	LocationScoreSameSite = 100
	// LocationScoreParentChild 父子站点（同一个收费站/隧道内部）。
	LocationScoreParentChild = 80
	// LocationScoreSibling 同管理处下不同站点。
	LocationScoreSibling = 60
	// LocationScoreCousin 同路段下不同管理处。
	LocationScoreCousin = 40
	// LocationScoreFar 都在本路段内，但很远（≥4 跳）。
	LocationScoreFar = 20
	// LocationScoreUnknown 技术员或目标站点缺 → 中性 50，**不猜**。
	LocationScoreUnknown = 50
	// DistanceUnknown 是"算不出距离"的哨兵（不是 0：0 的语义是"就在这儿"）。
	DistanceUnknown = -1
)

// LocationScore 把站点树距离映射成整数桶。
func LocationScore(distance int) int {
	switch {
	case distance < 0:
		return LocationScoreUnknown
	case distance == 0:
		return LocationScoreSameSite
	case distance == 1:
		return LocationScoreParentChild
	case distance == 2:
		return LocationScoreSibling
	case distance == 3:
		return LocationScoreCousin
	default:
		return LocationScoreFar
	}
}

// SiteDistance 返回两站点在**站点树**上的跳数距离；算不出返回 DistanceUnknown。
//
// 为什么是站点树而不是拓扑图：拓扑图的节点是**设备**（mechops_resources.node_id
// → ImpactGraph），技术员不在那张图里。用拓扑跳数算"人和故障的距离"是范畴错误
// —— 这也是 T-31 之后最容易顺手写错的一处（T-31 的候选是设备，这里的候选是人）。
//
// parent 来自 SiteRepo.SiteParentIndex（id / parent_id 两列，一次全量查询即可
// 建索引：站点是几十到几百行，端口方法已经存在，不需要新增）。
//
// 距离定义与 LCA 一致：dist(a,b) = depth(a) + depth(b) - 2×depth(lca)。
// 两个站点都必须出现在索引里，否则返回 DistanceUnknown —— "站点行不存在"与
// "站点是根"是两件事，把前者当根会虚构出一个很小的距离。
func SiteDistance(parent map[uint64]*uint64, from, to uint64) int {
	if from == 0 || to == 0 {
		return DistanceUnknown
	}
	if _, ok := parent[from]; !ok {
		return DistanceUnknown
	}
	if _, ok := parent[to]; !ok {
		return DistanceUnknown
	}
	chainFrom, ok := siteAncestorChain(parent, from)
	if !ok {
		return DistanceUnknown
	}
	chainTo, ok := siteAncestorChain(parent, to)
	if !ok {
		return DistanceUnknown
	}
	depthFrom := make(map[uint64]int, len(chainFrom))
	for i, id := range chainFrom {
		depthFrom[id] = i
	}
	for j, id := range chainTo {
		if i, hit := depthFrom[id]; hit {
			return i + j
		}
	}
	return DistanceUnknown
}

// siteAncestorChain 返回 [自己, 父, 祖父, ...]；遇到环返回 ok=false。
//
// 环检测不是防御性编程的洁癖：站点树由人工维护（PATCH /sites/{id} 能改
// parent_id），一次误操作就可能在库里留下环，而这里跑在**派单面板的每次点击**
// 上 —— 死循环的表现是接口挂住而不是报错，最难查。
func siteAncestorChain(parent map[uint64]*uint64, id uint64) ([]uint64, bool) {
	chain := make([]uint64, 0, 8)
	seen := make(map[uint64]struct{}, 8)
	cur := id
	for {
		if _, dup := seen[cur]; dup {
			return nil, false
		}
		seen[cur] = struct{}{}
		chain = append(chain, cur)
		p, ok := parent[cur]
		if !ok || p == nil || *p == 0 {
			return chain, true
		}
		if len(chain) > len(parent) {
			return nil, false
		}
		cur = *p
	}
}

// ---------------------------------------------------------------------------
// 三、负荷（问题 3）：实时 COUNT 在途单，**不落库**
// ---------------------------------------------------------------------------

// LoadScoreMax / LoadScoreStep 定义负荷归一：分 = 100 - min(100, 在途×20)。
const (
	// LoadScoreMax 手上没有在途单。
	LoadScoreMax = 100
	// LoadScoreStep 每多一张在途单扣 20 分。
	LoadScoreStep = 20
	// LoadScoreZeroAt 在途 ≥ 5 张时归零（不再更差：分是排序用的，不是惩罚分）。
	LoadScoreZeroAt = 5
)

// dispatchInFlightStatuses 是**计入负荷**的状态集合。
//
// `resolved` 刻意**不在**里面：resolved 的含义是"现场活干完了，只等关单手续"。
// 一个手上有 5 张待关单、0 张在查的单，派新活给他是合理的；把 resolved 算进
// 负荷会让"勤快的人"（关单慢）永远排最后。
//
// ⚠️ **与 T-29 的判重占位不是同一个集合**（那边**包含** resolved）：占位是为了
// 防重复建单，负荷是为了衡量"还要投入多少时间"。两个集合不同是刻意的，别统一。
var dispatchInFlightStatuses = []string{
	mechops.OrderPending, mechops.OrderAssigned,
	mechops.OrderProcessing, mechops.OrderEscalated,
}

// DispatchInFlightStatuses 返回"计入负荷"的状态集合副本。
//
// 导出是因为它在**两个包**里被需要：biz 的 LoadScore 与 store 的 GROUP BY 谓词。
// 让 store 自己写一份 `status IN ('pending','assigned',...)` 就是第二个真相源 ——
// 两边漂移的表现是"负荷分和实际单数不一致"，而且看不出来。
func DispatchInFlightStatuses() []string {
	out := make([]string, len(dispatchInFlightStatuses))
	copy(out, dispatchInFlightStatuses)
	return out
}

// LoadScore 把在途单数映射成 0..100 的整数分。
func LoadScore(inFlight int) int {
	if inFlight < 0 {
		inFlight = 0
	}
	if inFlight >= LoadScoreZeroAt {
		return 0
	}
	return LoadScoreMax - inFlight*LoadScoreStep
}

// ---------------------------------------------------------------------------
// 四、三维加权（整数，0..MaxDispatchScore）
// ---------------------------------------------------------------------------

// 权重与刻度（设计 §5.3）。
//
// 权重 = 技能 50% / 位置 30% / 负荷 20%，**写成乘数而不是除法**：完全没有除法，
// 也就没有截断误差。改这三个常数就是改口径，不需要动任何算法（Q-1 留给产品）。
const (
	WeightSkill    = 5
	WeightLocation = 3
	WeightLoad     = 2
	// MaxDispatchScore 是刻度上限（= 100×5 + 100×3 + 100×2）。
	MaxDispatchScore = 1000
)

// DispatchScore 是三维加权总分（每项 0..100 → 总分 0..1000）。
func DispatchScore(skill, location, load int) int {
	return skill*WeightSkill + location*WeightLocation + load*WeightLoad
}

// 因子 id（沿用 T-31 的 CandidateFactor 形状，T-49 做绩效时能用同一组因子
// 解释"为什么派给了他"）。
const (
	FactorSkill    = "skill"
	FactorLocation = "location"
	FactorLoad     = "load"
)

// DispatchFactors 产出可复算的因子明细。
//
// 三个因子**恒存在**（不像 T-31 那样按适用性裁剪）：它们是同一把尺子的三个刻度，
// 缺一个读者就无法把 score 拆开，而"为什么他第一"正是这个接口存在的理由。
func DispatchFactors(skill, location, load int) []CandidateFactor {
	return []CandidateFactor{
		{ID: FactorSkill, Value: skill},
		{ID: FactorLocation, Value: location},
		{ID: FactorLoad, Value: load},
	}
}

// FactorWeight 返回因子的权重（供复算断言与 T-49 使用）。
func FactorWeight(id string) int {
	switch id {
	case FactorSkill:
		return WeightSkill
	case FactorLocation:
		return WeightLocation
	case FactorLoad:
		return WeightLoad
	default:
		return 0
	}
}

// RecomputeDispatchScore 按 factors 复算总分（"Σ factors×weight == score" 的唯一
// 实现）。测试与 T-49 的复算校验都调它，不手写算式。
func RecomputeDispatchScore(factors []CandidateFactor) int {
	total := 0
	for _, f := range factors {
		total += f.Value * FactorWeight(f.ID)
	}
	return total
}

// ---------------------------------------------------------------------------
// 五、on_duty 三态（问题 2）
// ---------------------------------------------------------------------------

// 三态取值（设计 §4.2）。**派生值，不落库**。
const (
	// DutyStateOn 当班且 12h 内确认过。
	DutyStateOn = "on"
	// DutyStateOff 不当班 —— **硬过滤**（验收原文），不出现在候选里。
	DutyStateOff = "off"
	// DutyStateStale 声明当班但超过 12h 未确认（或时间戳为空）。
	//
	// **保留在候选里，降权 + 显式标记**，不自动当 off：把 stale 当 off，那么
	// "某天没人点上班按钮"会让整个中心无人可派，面板一片空白，而真相是"人在、
	// 只是没点按钮"；当 on 又等于假装不会过期。第三条路才是对的。
	DutyStateStale = "stale"
)

// DutyStaleAfter 是一个班次的上限：超过一个班次没有确认，默认"可能已经下班"。
//
// 阈值可调（Q-2），但**不做日切**：跨零点判断会让"23:59 点上班、00:01 派单"
// 变成"刚上班就过期"，而班次与自然日没有关系。
const DutyStaleAfter = 12 * time.Hour

// DeriveDutyState 派生三态。
//
// updatedAt 为 nil 且 onDuty=true 也是 stale：**有时间戳才算确认过**。这条
// 分支覆盖"老数据 / 手工改库"两种情形 —— 把它们当 on 会让一个永远不过期的
// 谎言进候选。
func DeriveDutyState(onDuty bool, updatedAt *time.Time, now time.Time) string {
	if !onDuty {
		return DutyStateOff
	}
	if updatedAt == nil {
		return DutyStateStale
	}
	if now.Sub(*updatedAt) > DutyStaleAfter {
		return DutyStateStale
	}
	return DutyStateOn
}

// dutyRank 是排序用的第二维：on 优于 stale。off 根本不会进候选，给 2 只是让
// 比较器在"数据异常混进一行 off"时仍有确定结果。
func dutyRank(state string) int {
	switch state {
	case DutyStateOn:
		return 0
	case DutyStateStale:
		return 1
	default:
		return 2
	}
}

// ---------------------------------------------------------------------------
// 六、候选 / 目标的响应形状与排序
// ---------------------------------------------------------------------------

// 候选为空时的原因（设计 §5.6）。**空列表不是错误**：200 + 空数组 + 原因，
// 404/409 会把正常状态报成故障（与 T-23「空结果不是错误」一致）。
const (
	// DispatchReasonNone 有候选。
	DispatchReasonNone = ""
	// DispatchReasonNoTechnicians 本路段没有登记任何技术员。
	DispatchReasonNoTechnicians = "no_technicians"
	// DispatchReasonNoOnDuty 有技术员，但当班人数为 0。
	DispatchReasonNoOnDuty = "no_on_duty"
	// DispatchReasonAllInactive 当班的人都已停用/删除账号（目录可用时才可能）。
	DispatchReasonAllInactive = "no_active_account"
)

// 候选查询的默认与上限（Q-3，调表只需改这两个常数）。
const (
	// DispatchDefaultLimit 是 limit 缺省值。
	DispatchDefaultLimit = 5
	// DispatchMaxLimit 是 limit 上限：**超过直接 400**，不静默截断（静默截断
	// 会让"我要 50 个"变成一个看起来正常的 20，而调用方以为看全了）。
	DispatchMaxLimit = 20
)

// DispatchTarget 是"系统认为这张单需要什么"的回显。
//
// 它必须在响应里：否则调派人看不到评分依据，也就无法理解为什么某人排第一
// （设计 §8.3）。
type DispatchTarget struct {
	ResourceID uint64 `json:"resource_id"`
	// ResourceType 是工单主设备的类型（13 类闭集）；查不出来时为空串。
	ResourceType string `json:"resource_type"`
	// FaultFamily 是工单自己的 fault_family 列（T-29）；空串 = 未归类。
	FaultFamily string `json:"fault_family"`
	// SiteID 是目标站点（主设备的 site_id），0 = 主设备没挂站点。
	SiteID uint64 `json:"site_id"`
	// SectionCode 是工单的 section_code（跨中心判定的边界）。
	SectionCode string `json:"section_code"`
}

// DispatchCandidate 是候选榜上的一行。
type DispatchCandidate struct {
	TechnicianID uint64 `json:"technician_id"`
	// UserID 是**平台用户 ID**，与工单的 assignee_id 同域（派单时写的就是它）。
	UserID       uint64 `json:"user_id"`
	Name         string `json:"name"`
	TeamCode     string `json:"team_code"`
	HomeSiteID   uint64 `json:"home_site_id"`
	HomeSiteCode string `json:"home_site_code"`
	// Distance 是站点树跳数；DistanceUnknown(-1) = 算不出来（驻地或目标站点缺）。
	Distance int `json:"distance"`
	// DutyState 是 on / stale（off 不进候选，见验收原文的硬过滤）。
	DutyState string `json:"duty_state"`
	// InFlight 是当前在途单数（**不含 resolved**）。
	InFlight int `json:"in_flight"`
	// Score 是三维加权总分 0..MaxScore；MaxScore 恒 MaxDispatchScore。
	Score    int `json:"score"`
	MaxScore int `json:"max_score"`
	// Factors 是可复算的明细：Σ factors[i].Value×weight[i] == Score。
	Factors []CandidateFactor `json:"factors"`
	// SkillsUnregistered 标记"这个人没登记技能"（于是技能分是中性 50）。
	//
	// 必须逐行带：否则"排序看起来是技能排序"而实际是位置+负荷（设计 R-2）。
	SkillsUnregistered bool `json:"skills_unregistered"`
	// SkillsInvalid 标记 skills_json 坏了（按未登记处理，但要让管理员看见）。
	SkillsInvalid bool `json:"skills_invalid"`
	// DutyStale 是 DutyState==stale 的布尔镜像，供前端直接染色（不必解析字符串）。
	DutyStale bool `json:"duty_stale"`
}

// DispatchCandidatesView 是 GET /orders/{id}/assign-candidates 的响应体。
type DispatchCandidatesView struct {
	Items []DispatchCandidate `json:"items"`
	// Total 是 **limit 截断前**的候选数：面板可以显示"共 N 人，前 5 人"。
	Total int `json:"total"`
	// Reason 在 Items 为空时说明原因（见 DispatchReasonXxx）；有候选时为空串。
	Reason string `json:"reason"`
	// DirectoryAvailable 表示账号目录这次是否可用。
	//
	// 前端据此区分"没名字"与"过滤能力暂失"（设计 §8.5 的硬规则 3）。
	DirectoryAvailable bool `json:"directory_available"`
	// ExcludedInactive 是本次因账号停用/已删除被排除的人数。
	//
	// 要计数而不是静默丢：否则"为什么张工不在名单里"永远没有答案（Q-7）。
	ExcludedInactive int `json:"excluded_inactive"`
	// Target 回显"系统认为需要什么技能、目标在哪"。
	Target DispatchTarget `json:"target"`
}

// SortDispatchCandidates 实现五维确定性排序（设计 §5.4）。
//
//	score desc → duty(on 优先于 stale) → in_flight asc → distance asc → user_id asc
//
// 为什么要五维：前三重各自都可能并列（同分、同状态、同负荷），而 `user_id`
// 唯一 —— 有它才谈得上"确定性"。少了最后一维，并列顺序由存储引擎的返回顺序
// 决定，同一份数据两次请求可能不同，测试会偶发红（而且没人能复现）。
//
// distance 的 -1（未知）排在**最后**而不是最前：-1 是"不知道"，把它当 0 会让
// 信息缺失的人永远第一。
func SortDispatchCandidates(items []DispatchCandidate) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if ra, rb := dutyRank(a.DutyState), dutyRank(b.DutyState); ra != rb {
			return ra < rb
		}
		if a.InFlight != b.InFlight {
			return a.InFlight < b.InFlight
		}
		if a.Distance != b.Distance {
			if a.Distance < 0 {
				return false
			}
			if b.Distance < 0 {
				return true
			}
			return a.Distance < b.Distance
		}
		return a.UserID < b.UserID
	})
}
