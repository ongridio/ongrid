package mechops

// T-31 根因候选：**打分与贡献值分配**（纯函数，零 IO、零 float64）。
//
// 本文件只有算术，没有口径：权重与预算在 root_cause.go 的常量块里（T-47 调表
// 不必读本文件）。一条纪律：**这里不允许出现 float64**（code review 卡）——
// 验收的硬约束是"贡献值之和 = 总分"，而浮点累加不可能保证严格相等
// （0.1+0.2 != 0.3）。比例一律写成 `x*a/b`。
//
// 三个不变式在这里被**构造**出来（而不是在测试里事后检查）：
//
//	① Σ Factors[i].Value == RawScore     —— rawScore() 就是把 factors 加起来
//	② Σ Contribution == Score            —— allocateContributions 末尾的守卫
//	③ Contribution >= 1                  —— 每行先保底 1，余额再按比例分

import (
	"fmt"
	"sort"
	"time"
)

// candidateMetrics 是七个整数因子的原始输入。
//
// 字段全部是"可核查的事实"，没有一个是推断出来的：有没有活跃、历史上几次、
// 几跳、级别对不对得上、多久以前、知识相关性多少、几条入链。
type candidateMetrics struct {
	// ActiveSame 是该设备上同轴告警当前仍未恢复（status <> resolved）。
	ActiveSame bool
	// HistoryTotal 是窗口内同轴历史次数（**含**当前活跃的那几条，与
	// FaultHistoryRow.Total 同口径）。
	HistoryTotal int
	// Distance 是到锚点的跳数：0 = 锚点，>0 = 邻居，
	// **-1 = 未知**（该设备不在本次拓扑集合里）→ 不产生邻近因子。
	Distance int
	// LevelMatch 是模板的 level_code 与本次 incident 的级别一致。
	LevelMatch bool
	// LastFiredAt 是该设备上同轴故障的最近一次触发时间；零值 = 没有记录。
	LastFiredAt time.Time
	// KnowledgeScore 是知识侧相关性 0..100（0 = 没有知识命中）。
	KnowledgeScore int
	// InLinks 是症状锚点下"指向本设备"的入链数（0 = 不产生中心度因子）。
	InLinks int
	// Now 是打分基准时刻（由用例传入一次，避免同一份响应里出现两个 now）。
	Now time.Time
}

// rootCauseFactors 产出该候选的因子明细。
//
// 只产出**结构上适用**的因子：距离未知时不产出 topology_proximity，没有知识
// 命中时不产出 knowledge，没有入链时不产出 evidence_centrality。这样"Σ 因子 =
// raw_score"既可复算，也不会让每行都拖着四个恒为 0 的因子。
//
// recency 例外，**恒存在**：它是"这条候选有多新"，0 也是一个有意义的读数
// （自证候选就只有它，值为 0）。
func rootCauseFactors(m candidateMetrics) []CandidateFactor {
	out := make([]CandidateFactor, 0, 7)
	out = append(out, CandidateFactor{ID: FactorActiveSame, Value: boolScore(m.ActiveSame, WActiveSame)})
	out = append(out, CandidateFactor{ID: FactorHistoryVolume, Value: rootCauseHistoryVolume(m.HistoryTotal)})
	if m.Distance >= 0 {
		out = append(out, CandidateFactor{ID: FactorTopologyProximity, Value: rootCauseProximity(m.Distance)})
	}
	out = append(out, CandidateFactor{ID: FactorLevelMatch, Value: boolScore(m.LevelMatch, WLevelMatch)})
	out = append(out, CandidateFactor{ID: FactorRecency, Value: rootCauseRecency(m.Now, m.LastFiredAt)})
	if m.KnowledgeScore > 0 {
		out = append(out, CandidateFactor{ID: FactorKnowledge, Value: rootCauseKnowledgeValue(m.KnowledgeScore)})
	}
	if m.InLinks > 0 {
		out = append(out, CandidateFactor{ID: FactorEvidenceCentrality, Value: rootCauseCentrality(m.InLinks)})
	}
	return out
}

// rootCauseRawScore 是"因子之和"，**唯一**的 raw_score 来源。
//
// 不允许任何地方手写 raw_score：一旦有一处手算，`Σ factors == raw_score` 就
// 从构造保证退化成"碰巧成立"，T-47 的复算校验会时红时绿。
func rootCauseRawScore(factors []CandidateFactor) int {
	total := 0
	for _, f := range factors {
		total += f.Value
	}
	return total
}

// setFactor 在候选上写入（或替换）一个因子并重算 raw_score。
//
// 合并知识候选时需要"把 knowledge 因子加到既有行上"，走这个函数就自动保证
// Σ factors == raw_score 不会被破坏。
func setFactor(c *RootCauseCandidate, id string, value int) {
	for i := range c.Factors {
		if c.Factors[i].ID == id {
			c.Factors[i].Value = value
			c.RawScore = rootCauseRawScore(c.Factors)
			return
		}
	}
	c.Factors = append(c.Factors, CandidateFactor{ID: id, Value: value})
	c.RawScore = rootCauseRawScore(c.Factors)
}

// boolScore 把布尔因子映射成权重分（true 拿满，false 拿 0）。
func boolScore(ok bool, weight int) int {
	if ok {
		return weight
	}
	return 0
}

// rootCauseHistoryVolume 是 min(WHistoryCap, WHistoryPerHit × total)。
// 有上限，否则"跑了三年的老设备"永远排第一，而它与"今天刚坏的那台"不是
// 同一个量级的问题。
func rootCauseHistoryVolume(total int) int {
	if total <= 0 {
		return 0
	}
	v := total * WHistoryPerHit
	if v > WHistoryCap {
		return WHistoryCap
	}
	return v
}

// rootCauseProximity 是邻近衰减。distance < 0 表示未知 —— 返回 0 且调用方
// （rootCauseFactors）根本不会产出这个因子。
func rootCauseProximity(distance int) int {
	if distance < 0 {
		return 0
	}
	if w, ok := rootCauseProximityWeights[distance]; ok {
		return w
	}
	return WProximityFar
}

// rootCauseRecency 是"最近一次同轴故障距今多久"。
//
// **时长算术**，与时区、日切、任何日期函数都无关：90 天窗口和 24h 衰减在
// 停机窗口、跨零点、DST 切换时都必须给出同一个数。
//
// 未来时间（时钟偏移）落在第一个分支，按"刚刚发生过"处理 —— 那是偏差，不是
// 反向证据，给 0 分会让一台时钟快了两分钟的设备莫名掉出候选。
func rootCauseRecency(now, last time.Time) int {
	if last.IsZero() {
		return 0
	}
	age := now.Sub(last)
	switch {
	case age <= 24*time.Hour:
		return WRecency24h
	case age <= 7*24*time.Hour:
		return WRecency7d
	case age <= 30*24*time.Hour:
		return WRecency30d
	default:
		return 0
	}
}

// rootCauseKnowledgeValue 是 25 × score / 100（整数截断，不放 float）。
func rootCauseKnowledgeValue(score int) int {
	if score <= 0 {
		return 0
	}
	if score > 100 {
		score = 100 // 防御：知识侧给了个越界相关性，按满分算而不是放大权重
	}
	return WKnowledge * score / 100
}

// rootCauseCentrality 是 min(WCentralityCap, 8 × 入链数/2)。
func rootCauseCentrality(inLinks int) int {
	if inLinks <= 0 {
		return 0
	}
	v := WCentralityPerLink * (inLinks / 2)
	if v > WCentralityCap {
		return WCentralityCap
	}
	return v
}

// sortRootCauseCandidates 按**确定性三重键**排序：
//
//	① raw_score 降序      —— 谁更可能是根因
//	② resource_id 升序    —— 同分时"哪台设备"是稳定键（不随插入顺序变）
//	③ axis / fault_code 升序 —— 同设备同分时按口径与码字典序
//
// 任何 map 遍历的结果都不允许直接决定顺序：Top-5 每请求重算，顺序抖动会让
// "金标集里标准答案排第几"变成一个随机数。
func sortRootCauseCandidates(list []*RootCauseCandidate) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.RawScore != b.RawScore {
			return a.RawScore > b.RawScore
		}
		if a.ResourceID != b.ResourceID {
			return a.ResourceID < b.ResourceID
		}
		if a.Axis != b.Axis {
			return a.Axis < b.Axis
		}
		return a.FaultCode < b.FaultCode
	})
}

// truncateRootCauseCandidates 在**分配之前**截断（设计 §4.4）。
//
// 顺序不是排版，是正确性：若先分配再截断，被砍掉的那几条的份额会凭空消失，
// `Σ contribution < score`，而 score 是预算表给的固定值 —— 验收的"之和 = 总分"
// 立刻破。
func truncateRootCauseCandidates(list []*RootCauseCandidate, limit int) []*RootCauseCandidate {
	if limit <= 0 || limit > RootCauseMaxN {
		limit = RootCauseMaxN
	}
	if len(list) <= limit {
		return list
	}
	return list[:limit]
}

// allocateContributions 把 budget 分给 n 条候选，**保证 Σ == budget 且每行 >= 1**。
//
// 算法：整数最大余数法（Hamilton）+ 每行保底 1。
//
//	remaining := budget - n           先给每行留 1，余下的才是"按比例"的部分
//	q[i] = raw[i]*remaining/sum       整数除法求商（不放任何 float）
//	r[i] = raw[i]*remaining%sum       余数
//	deficit = remaining - Σq          0 <= deficit < n
//	余数最大者依序 +1                  平手：余数大 → raw 大 → 下标小
//
// 第三个平手键是"下标小"，而下标顺序**就是**排好序的候选顺序
// （raw 降序 → resource_id 升序 → axis/code 升序），所以它等价于设计里的
// "候选键字典序"。这样本函数只依赖整数切片，不依赖候选结构，可单测。
//
// panic 而不是返回 error：这两个前置条件是**程序不变式**，不是用户输入。
// 静默返回 0 会让"Σ == score"变成假命题（而它是本域唯一可被机器判定的硬约束）。
func allocateContributions(raws []int, budget int) []int {
	n := len(raws)
	if n == 0 {
		panic("mechops: allocateContributions needs at least one candidate")
	}
	if budget < n {
		// 预算表最小是 10（unclassified），n 最大是 5，恒有 budget >= n。
		// 走到这里说明权重表或 RootCauseMaxN 被改坏了 —— 那是编码错误。
		panic(fmt.Sprintf("mechops: budget %d cannot cover %d candidates (each needs >= 1)", budget, n))
	}

	remaining := budget - n
	weights := make([]int, n)
	sum := 0
	for i, raw := range raws {
		if raw < 0 {
			raw = 0 // 负因子不存在；防御成 0，避免"负权重"把别人抬上去
		}
		weights[i] = raw
		sum += raw
	}
	if sum <= 0 {
		// raw 全零（自证候选 / 全是兜底行）：等分。不与 0 相除，也不把
		// "没有证据"表达成"全 0 分但不满足 Σ == budget"。
		for i := range weights {
			weights[i] = 1
		}
		sum = n
	}

	quotient := make([]int, n)
	remainder := make([]int, n)
	allocated := 0
	for i := range weights {
		quotient[i] = weights[i] * remaining / sum
		remainder[i] = weights[i] * remaining % sum
		allocated += quotient[i]
	}
	deficit := remaining - allocated
	if deficit < 0 || deficit > n {
		panic(fmt.Sprintf("mechops: largest-remainder deficit out of range: %d (n=%d)", deficit, n))
	}

	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := order[a], order[b]
		if remainder[ia] != remainder[ib] {
			return remainder[ia] > remainder[ib]
		}
		if weights[ia] != weights[ib] {
			return weights[ia] > weights[ib]
		}
		return ia < ib
	})
	for k := 0; k < deficit; k++ {
		quotient[order[k]]++
	}

	out := make([]int, n)
	total := 0
	for i := range out {
		out[i] = 1 + quotient[i] // 保底 1
		total += out[i]
	}
	// ← 把"验收硬约束"变成函数自身的守卫（不是测试里的事后检查）。
	if total != budget {
		panic(fmt.Sprintf("mechops: contributions sum %d != budget %d", total, budget))
	}
	return out
}
