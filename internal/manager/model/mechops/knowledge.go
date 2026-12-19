package mechops

// ---------------------------------------------------------------------------
// T-44 / T-45 知识条目（第 37 张表 mechops_knowledge_entries）
//
// 一张表、一个状态机、四组闭集。本文件只有"结构与判定"，没有取数、没有存取：
//
//	存取         data/mechops/store/knowledge.go
//	用例与状态机 biz/mechops/knowledge_uc.go
//	索引 worker  biz/mechops/knowledge_index.go
//	向量投影     cmd/ongrid/mechops_knowledge.go（唯一允许 import qdrantx/embedding 的
//	             mechops 相关文件）
//
// 四条写在这里因为它们决定了下面每一行的形状：
//
//  1. **知识不分中心**（没有 dom / section_code 列）。知识是"这类故障怎么修"的
//     组织公共资产，加中心列会把"跨中心复用同一条经验"变成需要复制粘贴的运维
//     动作 —— 而那正是知识库存在的意义（T-44/45 设计 §2.2 / R-4）。
//  2. **`source_order_id` 可空且进唯一索引**。这是"同一工单最多 1 条"这条验收
//     的承重点：手工条目为 NULL ⇒ 天然不受限（MySQL 与 SQLite 的唯一索引都允许
//     多个 NULL），与 mechops_replenishments.open_key 完全同一手法。
//  3. **`status='published'` ⇒ 审核证据三列非空**（I1）。不变量落在 store 的一次
//     UPDATE 里，并由 TestPublishedImpliesReviewed 扫全表断言。
//  4. **`published` 条目改正文 ⇒ 自动退回 draft 并清空审核证据**。否则"已发布的
//     内容都经过审核"这句话就是假的：reviewed_by 还挂在行上，而它审的不是这一版。
//
// 跨方言：本文件没有任何 SQL；`actions_json` / `conditions_json` 只在 Go 侧解析
// （AGENTS.md 的"SQL 里不解析 JSON"）。`fault_family` 相反，它必须能进 WHERE，
// 所以落列。同一张表里两种处理并存不是不一致，是"查询谓词落列、展示结构留 JSON"
// 的分界。
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"strings"
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 一、闭集（status / index_state / anchor / retrieval_mode / degraded）
// ---------------------------------------------------------------------------

// 条目状态闭集（三态）。
//
// 只有三个值是因为流程只有三段：**写 → 审 → 下线**。没有 "reviewing"：审核是
// 一次原子动作（approve 或 reject），中间态落在谁手里都说不清，而它一旦存在
// 就会有人去查"谁审了三天还没结论"。
const (
	// KnowledgeStatusDraft 草稿：可编辑、不可检索。
	KnowledgeStatusDraft = "draft"
	// KnowledgeStatusPublished 已发布：经审核、可被检索到。
	KnowledgeStatusPublished = "published"
	// KnowledgeStatusArchived 已归档：曾经发布过、现已下架，不可检索。
	// 它与 draft 的区别是"存在过且被撤下"，而 draft 是"还没上线"。
	KnowledgeStatusArchived = "archived"
)

// allKnowledgeStatuses 是状态闭集。
var allKnowledgeStatuses = []string{
	KnowledgeStatusDraft, KnowledgeStatusPublished, KnowledgeStatusArchived,
}

// AllKnowledgeStatuses 返回闭集副本。
func AllKnowledgeStatuses() []string {
	out := make([]string, len(allKnowledgeStatuses))
	copy(out, allKnowledgeStatuses)
	return out
}

// IsKnowledgeStatus 判断 v 是否属于三值闭集。
//
// handler 用它把非法取值挡成 400：**不静默当"不过滤"** —— 那会让一个拼错的
// status 变成"给你看全部条目"，而调用方以为自己在看草稿箱（与 IsReviewState
// 同一理由）。
func IsKnowledgeStatus(v string) bool {
	for _, s := range allKnowledgeStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// 索引状态闭集（三态，验收原文）。
//
// **没有 "deleting" / "deleted"**：索引只是条目在向量库里的投影，它与真值
// 只有两种关系 —— 一致或不一致。"已删除"用不一致表达（status≠published 且
// index_state='pending' 意味着"等下一次对齐时把 point 删掉"），多一个值就多
// 一个必须收敛的状态。
const (
	// KnowledgeIndexPending 待索引：内容已变或还没索引过。
	KnowledgeIndexPending = "pending"
	// KnowledgeIndexIndexed 已索引：向量库与这一版内容一致。
	KnowledgeIndexIndexed = "indexed"
	// KnowledgeIndexFailed 索引失败：等退避后重试（next_index_at）。
	KnowledgeIndexFailed = "failed"
)

// allKnowledgeIndexStates 是索引状态闭集。
var allKnowledgeIndexStates = []string{
	KnowledgeIndexPending, KnowledgeIndexIndexed, KnowledgeIndexFailed,
}

// AllKnowledgeIndexStates 返回闭集副本。
func AllKnowledgeIndexStates() []string {
	out := make([]string, len(allKnowledgeIndexStates))
	copy(out, allKnowledgeIndexStates)
	return out
}

// IsKnowledgeIndexState 判断 v 是否属于三值闭集。
func IsKnowledgeIndexState(v string) bool {
	for _, s := range allKnowledgeIndexStates {
		if s == v {
			return true
		}
	}
	return false
}

// 段落锚点闭集（四段）。
//
// 引用必须精确到"哪一段"（验收"引用可点击"），所以正文按四个固定锚点切段：
// 切分规则是**列的边界**，不是文本解析 —— 这也是 actions 存 JSON 数组而不是
// 自由文本的原因（处置步骤的顺序是知识的一半价值，混成一段就丢了顺序）。
const (
	// KnowledgeAnchorSymptom 「典型症状」
	KnowledgeAnchorSymptom = "symptom"
	// KnowledgeAnchorCause 「原因判断」
	KnowledgeAnchorCause = "cause"
	// KnowledgeAnchorActions 「处置步骤」
	KnowledgeAnchorActions = "actions"
	// KnowledgeAnchorConditions 「适用条件」
	KnowledgeAnchorConditions = "conditions"
)

// allKnowledgeAnchors 是锚点闭集，顺序即正文展示顺序。
var allKnowledgeAnchors = []string{
	KnowledgeAnchorSymptom, KnowledgeAnchorCause,
	KnowledgeAnchorActions, KnowledgeAnchorConditions,
}

// AllKnowledgeAnchors 返回闭集副本（顺序 = 展示顺序）。
func AllKnowledgeAnchors() []string {
	out := make([]string, len(allKnowledgeAnchors))
	copy(out, allKnowledgeAnchors)
	return out
}

// IsKnowledgeAnchor 判断 v 是否属于四值闭集。
func IsKnowledgeAnchor(v string) bool {
	for _, a := range allKnowledgeAnchors {
		if a == v {
			return true
		}
	}
	return false
}

// KnowledgeAnchorHeading 是锚点的中文小标题（引用与答案段落共用）。
//
// 一处定义、两处使用（BuildAnswer 的 heading 与详情页的分段标题）：抄两份
// 必然漂，而漂了之后同一个锚点在答案里叫"处置步骤"、在详情页叫"处理方法"。
func KnowledgeAnchorHeading(anchor string) string {
	switch anchor {
	case KnowledgeAnchorSymptom:
		return "典型症状"
	case KnowledgeAnchorCause:
		return "原因判断"
	case KnowledgeAnchorActions:
		return "处置步骤"
	case KnowledgeAnchorConditions:
		return "适用条件"
	default:
		return ""
	}
}

// 检索模式闭集（**2 值**）。
//
// ⚠️ **不预埋 `hybrid`**。项目既有纪律："口径还没定稿就不预埋"
// （review_state.go 拒绝写 draft/published 的理由）。将来真做混合检索时再加
// 第三个值，届时同步 T-48 的评测口径 —— 那时才有人能回答"hybrid 的分数
// 阈值是多少"，现在写出来只会让阈值判定分支里多一个永远没人测的口。
const (
	// RetrievalModeVector 向量检索（正常路径）。
	RetrievalModeVector = "vector"
	// RetrievalModeKeyword 关键词检索（降级路径，或 embedder 从未配置）。
	RetrievalModeKeyword = "keyword"
)

// allRetrievalModes 是检索模式闭集。
var allRetrievalModes = []string{RetrievalModeVector, RetrievalModeKeyword}

// AllRetrievalModes 返回闭集副本。
func AllRetrievalModes() []string {
	out := make([]string, len(allRetrievalModes))
	copy(out, allRetrievalModes)
	return out
}

// IsRetrievalMode 判断 v 是否属于二值闭集。
func IsRetrievalMode(v string) bool {
	for _, m := range allRetrievalModes {
		if m == v {
			return true
		}
	}
	return false
}

// 降级原因闭集（4 值，空串 = 未降级）。
//
// `embedder_unconfigured` 与 `qdrant_unavailable` **必须分开**：前者是"没配
// 密钥"（运维去配 ONGRID_EMBEDDING_API_KEY），后者是"依赖挂了"（运维去查
// Qdrant）。合成一个值会让值班在错的方向上排查一小时。
//
// `index_lagging` 不是可选项：发布后最多 30s（worker tick）才进向量库，没有
// 它，"刚发一条再去搜"必现假拒答 —— 而那正是验收现场的第一件事。
const (
	// DegradedNone 未降级（空串，不是第四种"降级"）。
	DegradedNone = ""
	// DegradedEmbedderUnconfigured embedder 未装配（没配密钥 / provider 起不来）。
	DegradedEmbedderUnconfigured = "embedder_unconfigured"
	// DegradedQdrantUnavailable Qdrant 超时 / 连不上 / 非 2xx / 熔断中。
	DegradedQdrantUnavailable = "qdrant_unavailable"
	// DegradedIndexLagging 向量 0 命中，但库里存在未索引的已发布条目。
	DegradedIndexLagging = "index_lagging"
	// DegradedIndexStale 向量命中，但回查 DB 发现这些条目已不是 published。
	DegradedIndexStale = "index_stale"
)

// allDegradedReasons 是降级闭集（不含空串：空串是"未降级"，不是一种原因）。
var allDegradedReasons = []string{
	DegradedEmbedderUnconfigured, DegradedQdrantUnavailable,
	DegradedIndexLagging, DegradedIndexStale,
}

// AllDegradedReasons 返回闭集副本。
func AllDegradedReasons() []string {
	out := make([]string, len(allDegradedReasons))
	copy(out, allDegradedReasons)
	return out
}

// IsDegradedReason 判断 v 是否属于四值闭集或空串。
func IsDegradedReason(v string) bool {
	if v == DegradedNone {
		return true
	}
	for _, d := range allDegradedReasons {
		if d == v {
			return true
		}
	}
	return false
}

// 拒答原因闭集（空串 = 未拒答）。
const (
	// RefusalNone 未拒答（空串）。
	RefusalNone = ""
	// RefusalNoEvidence 两种检索都没捞到。
	RefusalNoEvidence = "no_evidence"
	// RefusalBelowThreshold 捞到了但不够像（仅向量模式，top1 < KnowledgeMinScore）。
	RefusalBelowThreshold = "below_threshold"
)

// allRefusalReasons 是拒答闭集。
var allRefusalReasons = []string{RefusalNoEvidence, RefusalBelowThreshold}

// AllRefusalReasons 返回闭集副本。
func AllRefusalReasons() []string {
	out := make([]string, len(allRefusalReasons))
	copy(out, allRefusalReasons)
	return out
}

// IsRefusalReason 判断 v 是否属于二值闭集或空串。
func IsRefusalReason(v string) bool {
	if v == RefusalNone {
		return true
	}
	for _, r := range allRefusalReasons {
		if r == v {
			return true
		}
	}
	return false
}

// AnswerModeExtractive 是本期**唯一**的答案形态（裁决 R-1）。
//
// 答案 = 可点击的原文段落 + 引用，**不做生成式合成**。这不是"预算不够"的
// 妥协，是结构性的：抽取式的引用准确率 = 100%，而生成式要靠 T-48 的评测台
// 去逼近 90%。「不做生成」这一条封死了"检索没结果但模型编一段"的路径 ——
// 它在该形态下**不可能发生**，不需要靠提示词或后处理去兜。
//
// 升级路径（不改契约）：T-48 评测通过后加 `mode: "generated"`（sections 保留
// 为证据），前端无需改结构。写在这里是为了让下一个人知道"不做生成"是**当期
// 裁决**，不是遗漏。
const AnswerModeExtractive = "extractive"

// ---------------------------------------------------------------------------
// 二、阈值与上限（单一常量，改口径只改这里）
// ---------------------------------------------------------------------------

const (
	// KnowledgeMinScore 是向量模式的拒答阈值。
	//
	// **不是拍脑袋，也不是设计稿里的数字**：它是一个保守初值，唯一用途是
	// "在 T-48 用 300 条金标问答校准之前，不要用 0.5 这种宽松值把假答案放
	// 出来"。校准后只改这一处，而响应里回显 `min_score` —— 所以口径变化对
	// 评测可见（不用去 diff 代码）。
	KnowledgeMinScore = 0.62

	// KnowledgeSearchTimeout 是单次向量检索的超时。
	//
	// 3s 而不是 5s/10s：一个页面上 5 个检索请求，5s 超时会变成 25s 的等待，
	// 用户会以为整个系统挂了。降级到关键词是**更好**的结果，不是更差。
	KnowledgeSearchTimeout = 3 * time.Second

	// KnowledgeBreakerWindow 是熔断窗口。
	//
	// 没有熔断时，Qdrant 挂掉的每一次检索都要等满 3s；有了它，第一次失败
	// 之后的 30s 内所有检索直接走关键词，用户感知是"稍慢但可用"。
	KnowledgeBreakerWindow = 30 * time.Second

	// KeywordScanLimit 是关键词检索的扫描上限（SQL LIKE 三字段）。
	//
	// 200 而不是全表：LIKE 命中集与结果集是两件事，最终只取 top3，扫描上限
	// 只决定"最多看多少候选"。200 条足够覆盖一个路段的全部同族知识，而它把
	// "一条宽泛查询把全库读进内存"这条路径封死。
	KeywordScanLimit = 200

	// KnowledgeSearchLimit 是向量检索的 top-K（也是关键词模式的候选上限口径）。
	//
	// 10 而不是 5：Top-5 是**根因面板**的展示上限（RootCauseMaxN），检索要
	// 留余量给"二次回查把非 published 的行滤掉"这一步 —— 恰好 5 条命中里
	// 有 3 条已归档时，limit=5 会让这次检索白白降级。
	KnowledgeSearchLimit = 10

	// KnowledgeAnswerLimit 是一份答案最多带的段落数（抽取式答案的长度上限）。
	KnowledgeAnswerLimit = 3

	// KnowledgeIndexBatch 是索引 worker 每拍处理的条目数。
	KnowledgeIndexBatch = 20

	// KnowledgeIndexTick 是索引 worker 的周期（发布后最长 30s 才可向量检索）。
	KnowledgeIndexTick = 30 * time.Second

	// KnowledgeCandidateWindow 是审核队列的默认时间窗（裁决 R-3）。
	//
	// 候选**不落库**：A 不想采纳某单的候选时，让它按 review 时刻自动出队。
	// 30 天是"一个复盘周期内该看的都看到了"的经验值，`?since=` 可调。
	// 不建第二张 dismissals 表：那张表能表达的只有"这一单的 5 条候选里哪 3 条
	// 被拒了"，而拒绝事实已经落在审计（mechops_knowledge_publish 的 payload）。
	KnowledgeCandidateWindow = 30 * 24 * time.Hour

	// KnowledgeCandidateOrderLimit 是审核队列一次最多读的工单数。
	//
	// 候选**不是行**，是 mechops_work_orders.review_json 里的数组元素，而
	// 跨方言铁律禁止在 SQL 里解析 JSON（AGENTS.md）。所以队列只能"用
	// reviewed_at 索引窗口 + LIMIT 收窄扫描，再在 Go 侧解析"。200 是这个
	// 策略的上限 —— 超过它就该按中心/日期缩小窗口，而不是继续拉全表。
	KnowledgeCandidateOrderLimit = 200

	// KnowledgeTitleMax 与 mechops_knowledge_entries.title 的 size:256 对齐。
	KnowledgeTitleMax = 256
	// KnowledgeMaxActions 是一次最多录的处置步骤数。
	KnowledgeMaxActions = 20
	// KnowledgeMinNoteLen 是审核/归档意见的最小长度。
	//
	// 5 个字挡的不是"敷衍"，是"空"：自审留痕（裁决 R-2）的全部价值在于那句
	// 话写了什么，一个 "." 或 "ok" 让留痕变成形式。
	KnowledgeMinNoteLen = 5
	// KnowledgeIndexErrorMax 与 index_error 的 size:512 对齐。
	KnowledgeIndexErrorMax = 512
)

// knowledgeIndexBackoff 是索引失败的退避表（秒）。
//
// 30s, 2m, 10m, 1h, 6h 而后恒 6h。**不设上限次数**：一次长时间不可用之后，
// 运维修好 Qdrant，条目会在 6 小时内自动补上，不需要人工重发全部条目。
// `POST .../reindex` 是"我马上要"的逃生门（next_index_at = NULL）。
var knowledgeIndexBackoff = []time.Duration{
	30 * time.Second,
	2 * time.Minute,
	10 * time.Minute,
	time.Hour,
	6 * time.Hour,
}

// IndexBackoff 返回第 attempts 次失败后的等待时长。
//
// attempts 是**自增之后**的 index_attempts（store 在同一个 UPDATE 里写它），
// 所以 attempts=1 ⇒ 30s。attempts<=0 按 1 处理：0 只可能来自手改库，而"0 次
// 失败"没有"等多久"这回事，退到最短档比退到最长档安全（前者最多多试几次）。
func IndexBackoff(attempts int) time.Duration {
	if attempts <= 0 {
		attempts = 1
	}
	if attempts > len(knowledgeIndexBackoff) {
		return knowledgeIndexBackoff[len(knowledgeIndexBackoff)-1]
	}
	return knowledgeIndexBackoff[attempts-1]
}

// ---------------------------------------------------------------------------
// 三、状态机（可断言，不必靠 code review）
// ---------------------------------------------------------------------------

// CanTransition 判断 from → to 是否是合法迁移。
//
// 六条合法迁移（含"原地"）：
//
//	draft     → published   发布通过（写 reviewed_*/published_at，version+1）
//	published → draft       正文变更（隐式下架，清审核证据）
//	published → archived    归档（reason 必填）
//	archived  → draft       恢复（**不允许 archived → published**：否则审核
//	                        可被绕过 —— 先归档再恢复就等于免审核上线）
//	draft     → draft       原地（编辑草稿 / 发布被拒）
//	published → published   原地（只改元数据：resource_type / fault_family / tags）
//
// 三条非法组合：draft → archived（没上线过的东西谈不上"下架"，先删掉再重来）、
// archived → published（见上）、archived → archived（重复归档没有新信息）。
func CanTransition(from, to string) bool {
	if !IsKnowledgeStatus(from) || !IsKnowledgeStatus(to) {
		return false
	}
	if from == to {
		// 原地合法只对 draft / published 成立：重复归档（archived → archived）
		// 没有新信息，而它会让"已归档"这个终态看起来可以再被"归档一次"，
		// 于是 archived_at / archive_reason 会被反复覆写、历史丢失。
		return from != KnowledgeStatusArchived
	}
	switch from {
	case KnowledgeStatusDraft:
		return to == KnowledgeStatusPublished
	case KnowledgeStatusPublished:
		return to == KnowledgeStatusDraft || to == KnowledgeStatusArchived
	case KnowledgeStatusArchived:
		return to == KnowledgeStatusDraft
	}
	return false
}

// knowledgeContentFields 是"改了就退回 draft"的字段（正文级）。
//
// **`fault_code` 在这里**：它不改变"怎么修"，但它决定**检索命中面** ——
// 一条知识从"栏杆机不落杆"改成"摄像机离线"，等于换了一条知识，而审核证据
// 还挂在行上。
//
// **`title` 也在这里**：审核队列靠 title 对齐复盘候选（候选没有 ID），
// 改了标题之后"这条是审过的那个标题吗"就没有答案了。
var knowledgeContentFields = map[string]struct{}{
	"title": {}, "symptom": {}, "cause": {}, "actions": {},
	"conditions": {}, "fault_code": {},
}

// IsContentField 报告 name 是否是正文级字段（改它 ⇒ 退回 draft）。
//
// 元数据字段（`resource_type` / `fault_family` / `tags`）不在此列：它们不改
// 变"怎么修"，只改变"能不能被检索到"，所以 published 时可以直接改。
func IsContentField(name string) bool {
	_, ok := knowledgeContentFields[name]
	return ok
}

// AllContentFields 返回正文级字段清单（顺序固定，供测试与文档使用）。
func AllContentFields() []string {
	return []string{"title", "symptom", "cause", "actions", "conditions", "fault_code"}
}

// ---------------------------------------------------------------------------
// 四、表 37：mechops_knowledge_entries
// ---------------------------------------------------------------------------

// KnowledgeEntry 是一条故障处置知识。
//
// 索引的列序全部显式写 priority（见 migrate_indexes_test.go 的断言）：
// 列序写反仍然是"同一个唯一约束"，功能上看不出差别，而 delete_marker 一旦
// 不落在唯一索引末列，"软删一条知识后同编码建不回来"会以 409 的形式出现，
// 错误信息只会说"重复"。
type KnowledgeEntry struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`

	// EntryCode 是人可读编码 KB-YYYYMM-####，由 store 在事务内取号
	// （与 order_no / take_code 同法）。
	EntryCode string `gorm:"column:entry_code;size:64;not null;uniqueIndex:uk_kb_code,priority:1" json:"entry_code"`

	Title string `gorm:"column:title;size:256;not null" json:"title"`

	// FaultCode 空串 = 通用条目；非空时必须是 mechops_rule_templates.template_code
	// 之一（T-36 已裁定的闭集：故障码**就是**规则模板 code，root_cause.go:45）。
	FaultCode string `gorm:"column:fault_code;size:64;not null;default:'';index:idx_kb_fault,priority:1" json:"fault_code"`

	// FaultFamily 是 6 值闭集（FaultFamilyOfTemplate 的输出）或空串。
	//
	// **冗余而非派生**：检索过滤要在 SQL 里等值匹配，不能在 Go 侧现算全库的族。
	FaultFamily string `gorm:"column:fault_family;size:32;not null;default:''" json:"fault_family"`

	// ResourceType 空串 = 适用所有类型；非空时打 mechops_resource_types.name。
	ResourceType string `gorm:"column:resource_type;size:64;not null;default:'';index:idx_kb_type,priority:1" json:"resource_type"`

	// Symptom / Cause 是正文的前两段（锚点 symptom / cause）。
	Symptom string `gorm:"column:symptom;type:text;not null" json:"symptom"`
	Cause   string `gorm:"column:cause;type:text;not null" json:"cause"`

	// ActionsJSON 是**有序字符串数组** `["1. …","2. …"]`，不是自由文本：
	// 处置步骤的顺序是知识的一半价值（锚点 actions）。
	ActionsJSON string `gorm:"column:actions_json;type:text;not null" json:"actions_json"`
	// ConditionsJSON 是「适用条件 / 不适用条件」的字符串数组（锚点 conditions）。
	ConditionsJSON string `gorm:"column:conditions_json;type:text;not null" json:"conditions_json"`

	// TagsJSON 是自由标签数组（复盘候选的 tags 落这里）。
	//
	// ⚠️ **设计 §2.2 的列清单里没有这一列**，但 §4 的 PATCH 白名单与 §5 的
	// POST body 都带 `tags[]`，候选本身也带 tags。要同时满足两者只有两条路：
	// ① 加这一列；② 接受 tags 然后丢掉（= 静默数据丢失，且在 PATCH 白名单里
	// 留一个写不进去的字段 = 死字段）。
	//
	// 选 ①，形状与 actions_json / conditions_json 一致（JSON 列，只在 Go 侧
	// 解析，不进 WHERE），`size` 不设上限是因为它是 TEXT。**不进检索**：
	// 关键词检索刻意只看 title / symptom / cause 三字段（设计 §6.1），把用户
	// 可编辑的 tags 放进匹配面等于给"给自己上传的内容打标污染检索"开一个口
	// （这正是 §3.1 拒绝复用平台 knowledge.Search 的障碍 ②）。
	//
	// ⚠️ 与 actions_json / conditions_json 同形：**不写 DB 默认值**。MySQL 8.0
	// 的 TEXT 列不接受字面量 DEFAULT（GORM 会直出 `DEFAULT '[]'` → Error 1101，
	// AutoMigrate 直接失败）。默认值由写入侧给（knowledge_uc 一律走
	// MarshalStringList，nil → "[]"），而 Tags() 的 parseStringList 对 '' 与
	// `[]` 都返回空数组，语义不退化。
	TagsJSON string `gorm:"column:tags_json;type:text;not null" json:"tags_json"`

	Status string `gorm:"column:status;size:16;not null;default:draft;index:idx_kb_status,priority:1;index:idx_kb_fault,priority:2;index:idx_kb_type,priority:2" json:"status"`

	IndexState    string     `gorm:"column:index_state;size:16;not null;default:pending;index:idx_kb_index,priority:1" json:"index_state"`
	IndexAttempts int        `gorm:"column:index_attempts;not null;default:0" json:"index_attempts"`
	IndexError    string     `gorm:"column:index_error;size:512;not null;default:''" json:"index_error"`
	IndexedAt     *time.Time `gorm:"column:indexed_at" json:"indexed_at"`
	// NextIndexAt NULL = 立即可做（手动 reindex 把它置 NULL）。
	NextIndexAt *time.Time `gorm:"column:next_index_at;index:idx_kb_index,priority:2" json:"next_index_at"`

	// SourceOrderID 是"同一工单最多 1 条"的承重点（可空 + 进唯一索引）。
	// 手工条目为 NULL ⇒ 天然不受限。
	SourceOrderID *uint64 `gorm:"column:source_order_id;uniqueIndex:uk_kb_source,priority:1" json:"source_order_id,omitempty"`
	// SourceReviewedAt 是复盘时刻的**快照**：证明"该单在投稿时已复盘"，
	// 不随复盘修订漂移。
	SourceReviewedAt *time.Time `gorm:"column:source_reviewed_at" json:"source_reviewed_at,omitempty"`

	// CreatedBy 是投稿人。复盘路径取 review_json 里的 submitted_by，
	// **不信任当前调用者**（否则可以冒名投稿）。
	CreatedBy     uint64 `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedByName string `gorm:"column:created_by_name;size:64;not null;default:''" json:"created_by_name"`

	// ReviewedBy 在 published 时必填（不变量 I1）。
	ReviewedBy     *uint64    `gorm:"column:reviewed_by" json:"reviewed_by,omitempty"`
	ReviewedByName string     `gorm:"column:reviewed_by_name;size:64;not null;default:''" json:"reviewed_by_name"`
	ReviewedAt     *time.Time `gorm:"column:reviewed_at" json:"reviewed_at,omitempty"`
	PublishedAt    *time.Time `gorm:"column:published_at" json:"published_at,omitempty"`

	// SelfReviewed 在 reviewed_by == created_by 时为 true（裁决 R-2）。
	//
	// 单管理员部署的现实：`knowledge:write` 只给 A（键面冻结 45），于是
	// "一个路段只有一个管理员"时没人能审他的稿。硬性四眼原则会让发布功能
	// 直接不可用，所以走**自审留痕**：事实在库里、在审计里、在列表响应里，
	// 只是审核人与创建人相同。配合 `?self_reviewed=true` 可随时筛出来。
	SelfReviewed bool `gorm:"column:self_reviewed;not null;default:false" json:"self_reviewed"`

	// Version 是**发布次数**（不是内容修订次数）。引用带它 = "你看到的是第 N 版"。
	Version int `gorm:"column:version;not null;default:0" json:"version"`

	ArchivedAt    *time.Time `gorm:"column:archived_at" json:"archived_at,omitempty"`
	ArchivedBy    *uint64    `gorm:"column:archived_by" json:"archived_by,omitempty"`
	ArchiveReason string     `gorm:"column:archive_reason;size:256;not null;default:''" json:"archive_reason"`

	// HitCount / AdoptCount 只在 `POST .../hits` 里累加，**不在检索路径上写**
	// （读端点写库会让一条热门知识变成写放大热点）。
	HitCount   int `gorm:"column:hit_count;not null;default:0" json:"hit_count"`
	AdoptCount int `gorm:"column:adopt_count;not null;default:0" json:"adopt_count"`

	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime;index:idx_kb_status,priority:2" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_kb_code,priority:2;uniqueIndex:uk_kb_source,priority:2" json:"-"`
}

// TableName is the physical table name (第 37 张表 / T-44).
func (KnowledgeEntry) TableName() string { return "mechops_knowledge_entries" }

// ---------------------------------------------------------------------------
// 五、正文的小工具（只在这里解析 JSON）
// ---------------------------------------------------------------------------

// Actions 解析 actions_json 成字符串数组。
//
// 坏 JSON 返回**空数组**而不是报错：一条读不出来的正文不该让整页 500，
// 而空数组会如实地表现为"这一段没有内容"（索引侧同样跳过空段）。
func (e *KnowledgeEntry) Actions() []string {
	return parseStringList(e.ActionsJSON)
}

// Conditions 解析 conditions_json 成字符串数组（坏 JSON → 空数组）。
func (e *KnowledgeEntry) Conditions() []string {
	return parseStringList(e.ConditionsJSON)
}

// Tags 解析 tags_json 成字符串数组（坏 JSON → 空数组）。
func (e *KnowledgeEntry) Tags() []string {
	return parseStringList(e.TagsJSON)
}

// parseStringList 是一个"永不失败"的字符串数组解析器。
func parseStringList(raw string) []string {
	if raw == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// MarshalStringList 把字符串数组编码成 JSON；nil 编码成 `[]` 而不是 `null`
// （`null` 在前端是"字段缺失"，`[]` 是"这一段为空"，两者必须可区分）。
func MarshalStringList(list []string) string {
	if list == nil {
		list = []string{}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// AnchorText 返回某个锚点的可读文本（空段返回空串）。
//
// actions / conditions 用换行连接数组：索引与答案段落都需要"一段连续文本"，
// 而 JSON 数组在向量模型眼里只是噪声。顺序保留（`1. …\n2. …`），因为顺序
// 就是知识的一半价值。
func (e *KnowledgeEntry) AnchorText(anchor string) string {
	if e == nil {
		return ""
	}
	switch anchor {
	case KnowledgeAnchorSymptom:
		return e.Symptom
	case KnowledgeAnchorCause:
		return e.Cause
	case KnowledgeAnchorActions:
		return joinLines(e.Actions())
	case KnowledgeAnchorConditions:
		return joinLines(e.Conditions())
	default:
		return ""
	}
}

// joinLines 把字符串数组拼成多行文本（跳过空行）。
func joinLines(list []string) string {
	lines := make([]string, 0, len(list))
	for _, line := range list {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}
