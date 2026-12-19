package mechops

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 功能体加权可用率（SA / FR-105 / T-14）
//
// SA = Σ(某状态持续时长 × 该状态系数) / Σ(计入分母的时长)
//
// 三个必须钉死的口径（PRD FR-105 + S1 方案 §2.4）：
//
//	normal      1.0
//	degraded    0.5   —— "服务可用但冗余受损"
//	down        0
//	unknown     0     —— **但计入分母**：没采到数不等于没坏，缺数据一律按不可用
//	maintenance 剔除  —— 分子分母都不进，检修期间不背锅
//
// ⚠️ 不要把这里换成 faConditionOf / factor()：那套是**成员级**条件的映射，
// 它把 maintenance 归成 faCondDown（在状态推导里是对的：检修的成员不算可用），
// 但拿它算 SA 会让"整月计划检修"变成 0 分，正是 FR-105 要避免的算法。
//
// 第二个容易错的地方：mechops_fa_state_history 存的是**状态迁移事件**（from→to），
// 不是周期采样。所以每条记录的"持续时长"= 下一条的 occurred_at − 这一条的
// occurred_at，窗口末尾那一段要延续到 to。直接把行数当样本数会得到完全不同的
// 数（事件多 ≠ 状态差），这是本文件用「时间轴重放」而不是「计数」的原因。
// ---------------------------------------------------------------------------

// FaStateAvailabilityFactor returns (weight, countedInDenominator).
//
// counted=false 表示这个状态整体剔出分母（只有 maintenance 与空串走这里）。
// 未识别的状态按 unknown 处理（0 分但计入分母）——与 faConditionOf 的取向一致：
// 不认识的状态绝不能变成"一切正常"。
func FaStateAvailabilityFactor(state string) (float64, bool) {
	switch state {
	case mechops.FaStateNormal:
		return 1, true
	case mechops.FaStateDegraded:
		return 0.5, true
	case mechops.FaStateMaintenance:
		return 0, false
	case mechops.FaStateDown, mechops.FaStateUnknown, "":
		return 0, true
	default:
		return 0, true
	}
}

// FAStateSeconds is the per-state residence time inside the window.
type FAStateSeconds map[string]float64

// FAAvailability is one functional asset's weighted availability over a window.
type FAAvailability struct {
	FAID        uint64    `json:"fa_id"`
	FaCode      string    `json:"fa_code"`
	FaType      string    `json:"fa_type"`
	SiteCode    string    `json:"site_code"`
	SectionCode string    `json:"section_code"`
	WindowFrom  time.Time `json:"window_from"`
	WindowTo    time.Time `json:"window_to"`
	// EffectiveFrom 是"真正参与计算的起点" = max(window_from, fa.created_at)
	// （r44 / P2-09 / D-r44-5）。
	//
	// 为什么**不改** window_from 的语义：它是"用户要的窗口"，月报/大屏都在读它。
	// 把 window_from 改成 created_at，"我查了 30 天，为什么只给我算了 1 天"
	// 就没有解释了。多给一个字段 = 两者的差值自己会说话。
	//
	// 一台 12-15 16:09 才建档的功能体，在 12-16 16:54 的 30 天窗口里应知时长是
	// ≈24.8h 而不是 720h —— 否则"新装设备 29 天没有数据"会把可信度拉到 3.44%，
	// 而那不是"数据不可信"，是"这台设备还没出生"。
	EffectiveFrom time.Time `json:"effective_from"`
	// Accumulating：**这台设备建档不到 24 小时**（r44 修复轮 D-2 修正判据）。
	// 前端据此渲染「数据积累中」占位（P2-09 ②），而不是把 availability_pct = 0
	// 显示成一个坏掉的功能体。
	//
	// 判据是「to − created_at < 24h」（to 即调用窗口的右端，生产上就是 now），
	// **不是**「to − effective_from < 24h」：后者会把"一台在役三个月、只是这次
	// 查了 1 小时"的老设备也标成数据积累中 —— 那台设备的 1 小时窗口是完整的，
	// 它的 0% 是真的不可用。
	Accumulating bool    `json:"accumulating"`
	CountedSec   float64 `json:"counted_seconds"`
	AvailSec     float64 `json:"available_seconds"`
	// AvailabilityPct 是 0~100 的百分数，保留两位小数。
	// CountedSec == 0（整窗都在检修，或窗口为空）时返回 nil 而不是 0 ——
	// "没有可算的时间"与"可用率为 0"是两件事，前端要能分别显示。
	AvailabilityPct *float64       `json:"availability_pct"`
	StateSeconds    FAStateSeconds `json:"state_seconds"`

	// ---- PRD-001 §2.6.2（FR-105 / FR-703）新增的五个字段，**只加不改** ----
	//
	// DataTrustPct 是「数据可信度 = 状态已知时长 ÷ 应知时长」，0~100 保留两位。
	// CountedSec == 0（整窗都在检修 / 窗口为空）时是 **null**，与
	// AvailabilityPct 同一个缺值约定 —— 不在一个响应里出现两种"没有数"的写法。
	//
	// 为什么必须与 availability_pct 分成两个数：availability_pct 现在**不含**
	// unknown（`AvailabilityRate(online, degraded, offline)`，见 §2.6.4 的裁决），
	// 而 FR-105 要求"缺数据不等于正常"。两个数并排放在同一屏上，
	// 「可用率 99%、可信度 60%」自己就能解释清楚，不必改那个已经在验收留痕里的数。
	DataTrustPct *float64 `json:"data_trust_pct"`
	// ImpactMinutes 是「等效不可用分钟」= (应知秒 − 可用秒) ÷ 60，即
	// down×1.0 + degraded×0.5 + unknown×1.0。与 SA 的系数表逐字同源
	// （FaStateAvailabilityFactor），所以 SA = 1 − impact/(应知秒/60) 可手工复算
	// —— 这正是 FR-105「月度 SA 手工复算误差 ≤0.1pp」的前提。
	ImpactMinutes float64 `json:"impact_minutes"`
	// DownMinutes / DegradedMinutes 是**原始驻留分钟**（不加权），供 FR-406 的
	// 「停机损失 = FA 不可用分钟 × 影响系数」直接取用（down_minutes 即不可用分钟）。
	DownMinutes     float64 `json:"down_minutes"`
	DegradedMinutes float64 `json:"degraded_minutes"`
	// ShouldKnowSeconds 是上面的分母，给出来是为了让人能手工复算（它就是
	// CountedSec 的别名，两者恒等；加这个名字是因为前端不该理解 "counted"）。
	ShouldKnowSeconds float64 `json:"should_know_seconds"`

	// ---- FR-703「可信度 <95% 不参与排名」（D-11）----
	//
	// RankingEligible 表示这条功能体可用率是否可以进入排名/榜单：
	// data_trust_pct >= 95 才可排名；缺值（整窗检修/空窗，null）不可排名。
	// RankingExcludedReason 给出被剔除的原因（可排名时为空并 omitempty）：
	//
	//	data_trust_below_threshold  可信度有值但 < 95
	//	data_trust_unavailable      可信度不可计算（CountedSec == 0）
	//
	// 判定是纯函数 RankingEligibility，排名过滤/排序是 RankFAAvailability。
	RankingEligible       bool   `json:"ranking_eligible"`
	RankingExcludedReason string `json:"ranking_excluded_reason,omitempty"`
}

// FaSaQuery is the input of Service.FAAvailability.
type FaSaQuery struct {
	// FaID 为 0 表示按 section/site 批量出（报表用）。
	FaID        uint64
	From, To    time.Time
	SectionCode string
	SiteCode    string
	// Limit 是批量模式的 FA 上限（默认 200，硬上限 500）。
	Limit int
}

// FaSaReport is the batch result.
type FaSaReport struct {
	WindowFrom time.Time        `json:"window_from"`
	WindowTo   time.Time        `json:"window_to"`
	Items      []FAAvailability `json:"items"`
	Total      int              `json:"total"`
	// Truncated 表示还有 FA 没算进来（超过 Limit）。不静默截断：
	// 报表少几台功能体而没有任何提示，比报错更难查。
	Truncated bool `json:"truncated"`

	// ---- PRD-001 §2.6.2 的汇总字段（按时长加权，不是把 pct 求平均）----
	//
	// DataTrustPct = Σknown / ΣshouldKnow。**不能**写成"各 item 的 pct 算术平均"：
	// 一台只采了 1 小时的功能体与一台采了 30 天的权重必须不同，否则数据中心
	// 的可信度会被几台"刚开始采"的设备拉到地板上。
	DataTrustPct      *float64 `json:"data_trust_pct"`
	ShouldKnowSeconds float64  `json:"should_know_seconds"`
	// ImpactMinutes 是 Σ items（等效不可用分钟可加）。
	ImpactMinutes float64 `json:"impact_minutes"`
	// Ranking 是符合 FR-703 门槛（data_trust_pct >= 95）的条目按可用率降序、
	// fa_id 升序的排名列表；可信度不足的条目不出现（它们仍在 Items 里，
	// 各自带 ranking_eligible=false 与原因）。
	Ranking []FAAvailability `json:"ranking"`
}

// RankingMinDataTrustPct is FR-703's 「可信度 <95% 不参与排名」 threshold.
const RankingMinDataTrustPct = 95.0

// RankingExcludedReason values for FAAvailability.RankingExcludedReason.
const (
	RankingExcludedLowTrust  = "data_trust_below_threshold"
	RankingExcludedNoTrust   = "data_trust_unavailable"
)

// RankingEligibility decides whether an entity with the given data trust may
// participate in a ranking (FR-703 / D-11). nil = no countable time → not
// eligible (缺数据不等于可信).
func RankingEligibility(dataTrustPct *float64) (eligible bool, reason string) {
	if dataTrustPct == nil {
		return false, RankingExcludedNoTrust
	}
	if *dataTrustPct < RankingMinDataTrustPct {
		return false, RankingExcludedLowTrust
	}
	return true, ""
}

// RankFAAvailability filters out ineligible FAs (data_trust_pct < 95 or
// unavailable trust) and orders the rest by availability_pct descending, then
// fa_id ascending for a deterministic tie-break.
func RankFAAvailability(items []FAAvailability) []FAAvailability {
	out := make([]FAAvailability, 0, len(items))
	for _, it := range items {
		if !it.RankingEligible {
			continue
		}
		out = append(out, it)
	}
	pctOf := func(v FAAvailability) float64 {
		if v.AvailabilityPct == nil {
			return -1
		}
		return *v.AvailabilityPct
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := pctOf(out[i]), pctOf(out[j])
		if ai != aj {
			return ai > aj
		}
		return out[i].FAID < out[j].FAID
	})
	return out
}

// faAccumulatingWindow 是「数据积累中」的时长门槛（r44 / P2-09 / D-2）：
// 建档不足 24h 的功能体，其可用率还不具备月度 / 排名意义。
const faAccumulatingWindow = 24 * time.Hour

// clampWindowStart 返回"可用率真正能算的起点"（r44 / P2-09 / D-r44-5）。
//
//	窗起点 = max(window_from, fa.created_at)
//
// 三条边界：
//
//	created_at 零值      → from（不裁剪）。测试替身与"迁移前的老行"构造的
//	                       FunctionalAsset 没有 created_at，裁剪它们会把
//	                       原本正确的数值改坏 —— 兼容优先。
//	created_at 早于 from → from（长期在役的设备，数值与改动前**逐字节相同**，
//	                       P2-09 ③ 就是这一条）
//	created_at 晚于 to   → to（极端情况：窗口整个落在建档之前，有效时长为 0）
//
// 纯函数、无副作用，所以"取历史"和"算时间轴"能用**同一个起点"。
func clampWindowStart(from, to, createdAt time.Time) time.Time {
	if createdAt.IsZero() {
		return from
	}
	if createdAt.Before(from) {
		return from
	}
	if createdAt.After(to) {
		return to
	}
	return createdAt
}

// ComputeFAAvailability replays the state timeline of one FA over [from, to].
//
// history 可以是 ListFAStateHistoryWindow 的返回（含窗口起点之前最后一条），
// 也可以是乱序的 —— 函数内部自己排序，调用方不必保证顺序。**但必须包含**
// 窗口起点（effective_from）之前最后一条迁移，否则窗口开头的状态会被当成
// unknown。历史不完整时结果偏保守（偏低），不会偏高。
//
// r44：重放的起点从 `from` 换成 `effective_from = clampWindowStart(from, to,
// fa.created_at)`。WindowFrom 仍填调用方传的 from（那是"用户要的窗口"），
// EffectiveFrom 填真正用的起点 —— 两个字段并排放在响应里，差值自己会说话。
func ComputeFAAvailability(fa *mechops.FunctionalAsset, history []*mechops.FaStateHistory, from, to time.Time) FAAvailability {
	out := FAAvailability{
		WindowFrom:   from,
		WindowTo:     to,
		StateSeconds: FAStateSeconds{},
	}
	var createdAt time.Time
	if fa != nil {
		out.FAID = fa.ID
		out.FaCode = fa.FaCode
		out.FaType = fa.FaType
		out.SiteCode = fa.SiteCode
		out.SectionCode = fa.SectionCode
		createdAt = fa.CreatedAt
	}
	// effective_from 在**返回前**就定下来（包括空窗这种退化情形）：响应里
	// "我按哪个起点算的"必须永远有答案，哪怕答案是"这个窗是空的"。
	out.EffectiveFrom = clampWindowStart(from, to, createdAt)
	// D-2：判据 = "建档不到 24h"，且 created_at 必须真实存在并早于窗口右端
	// （零值 = 老数据 / 测试替身 → 不当成新装；未来的 created_at 是脏数据 →
	// 同样不标）。老设备查短窗口因此不再误判。
	if !createdAt.IsZero() && createdAt.Before(to) {
		out.Accumulating = to.Sub(createdAt) < faAccumulatingWindow
	}
	if !to.After(out.EffectiveFrom) {
		return out
	}

	rows := make([]*mechops.FaStateHistory, 0, len(history))
	for _, h := range history {
		if h != nil {
			rows = append(rows, h)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].OccurredAt.Equal(rows[j].OccurredAt) {
			// 同一毫秒的多条：按 id 定序，保证同一份数据算出同一个数。
			return rows[i].ID < rows[j].ID
		}
		return rows[i].OccurredAt.Before(rows[j].OccurredAt)
	})

	// 先把 effective_from 及之前的迁移全部吃掉，得到窗口起点时的状态。
	effFrom := out.EffectiveFrom
	current := mechops.FaStateUnknown
	cursor := effFrom
	idx := 0
	for idx < len(rows) && !rows[idx].OccurredAt.After(effFrom) {
		if st := rows[idx].ToState; st != "" {
			current = st
		}
		idx++
	}
	for ; idx < len(rows); idx++ {
		h := rows[idx]
		if h.OccurredAt.After(to) {
			break
		}
		if h.OccurredAt.After(cursor) {
			addStateSeconds(out.StateSeconds, current, h.OccurredAt.Sub(cursor))
		}
		cursor = h.OccurredAt
		if h.ToState != "" {
			current = h.ToState
		}
	}
	if to.After(cursor) {
		addStateSeconds(out.StateSeconds, current, to.Sub(cursor))
	}

	for state, sec := range out.StateSeconds {
		factor, counted := FaStateAvailabilityFactor(state)
		if !counted {
			continue
		}
		out.CountedSec += sec
		out.AvailSec += sec * factor
	}
	if out.CountedSec > 0 {
		pct := roundSa(out.AvailSec / out.CountedSec * 100)
		out.AvailabilityPct = &pct
	}
	// PRD-001 §2.6.2：两个纯函数填五个新字段。走纯函数（而不是在这里再算一遍）
	// 是为了让"可信度/影响分钟"有唯一公式、可单测、可被前端与报表复算。
	out.DataTrustPct, _, out.ShouldKnowSeconds = ComputeDataTrust(out.StateSeconds)
	out.RankingEligible, out.RankingExcludedReason = RankingEligibility(out.DataTrustPct)
	out.ImpactMinutes, out.DownMinutes, out.DegradedMinutes = ComputeImpactMinutes(out.StateSeconds)
	out.ImpactMinutes = roundSa(out.ImpactMinutes)
	out.DownMinutes = roundSa(out.DownMinutes)
	out.DegradedMinutes = roundSa(out.DegradedMinutes)
	out.ShouldKnowSeconds = roundSa(out.ShouldKnowSeconds)
	return out
}

// ComputeDataTrust 返回 (trust_pct, known_seconds, should_know_seconds)。
//
//	可信度 = 状态已知时长 ÷ 应知时长 × 100
//	应知 = known + unknown；**maintenance 分子分母都不进**（"检修不背锅"，与 SA 同一
//	条边界，判据复用 FaStateAvailabilityFactor 的 counted 位而不是再写一遍状态表）
//	known = normal + degraded + down
//	shouldKnow == 0 → trust 为 nil
//
// 为什么 trust 是 `*float64` 而不是返回 0：**"没有可算的时间"与"可信度 0%"是两件
// 事**，同 availability_pct 的约定（整窗检修必须是 null 而不是 0）。
//
// unknown 只进分母 → 缺数据必然拉低可信度。这是 FR-105 边界第 1 条"缺数据不等于
// 正常"唯一可被算出来的形态。
func ComputeDataTrust(stateSec FAStateSeconds) (trust *float64, known, shouldKnow float64) {
	for state, sec := range stateSec {
		_, counted := FaStateAvailabilityFactor(state)
		if !counted {
			continue
		}
		shouldKnow += sec
		switch state {
		case mechops.FaStateNormal, mechops.FaStateDegraded, mechops.FaStateDown:
			known += sec
		}
	}
	if shouldKnow <= 0 {
		return nil, known, 0
	}
	pct := roundSa(known / shouldKnow * 100)
	return &pct, known, shouldKnow
}

// ComputeImpactMinutes 返回 (impact, downMinutes, degradedMinutes)。
//
//	影响分钟数（等效不可用分钟）= (应知秒 − 可用秒) ÷ 60
//
// 可用秒用 FaStateAvailabilityFactor 的系数（normal 1 / degraded 0.5 / down 0 /
// unknown 0），所以展开就是 `down×1.0 + degraded×0.5 + unknown×1.0`（无 unknown
// 时正是设计 §2.6.1 写的那两条）。**必须用同一个系数表**：用它才能保证
// `SA = 1 − impact/(应知秒/60)` 手工可复算（FR-105 的 ≤0.1pp）。
//
// downMinutes / degradedMinutes 是**原始驻留分钟**（不加权），给 FR-406 的
// 「停机损失 = FA 不可用分钟 × 影响系数」直接取用。
func ComputeImpactMinutes(stateSec FAStateSeconds) (impact, downMin, degradedMin float64) {
	shouldKnow, avail := 0.0, 0.0
	for state, sec := range stateSec {
		factor, counted := FaStateAvailabilityFactor(state)
		if !counted {
			continue
		}
		shouldKnow += sec
		avail += sec * factor
	}
	impact = (shouldKnow - avail) / 60
	if impact < 0 {
		// 浮点累加的极小负值（-1e-13）不该变成"负的不可用分钟"。
		impact = 0
	}
	downMin = stateSec[mechops.FaStateDown] / 60
	degradedMin = stateSec[mechops.FaStateDegraded] / 60
	return impact, downMin, degradedMin
}

func addStateSeconds(dst FAStateSeconds, state string, d time.Duration) {
	if d <= 0 {
		return
	}
	if state == "" {
		state = mechops.FaStateUnknown
	}
	dst[state] += d.Seconds()
}

// roundSa keeps two decimals without importing a decimal library.
func roundSa(v float64) float64 {
	return math.Round(v*100) / 100
}

// FAAvailability computes SA for one FA, or for every FA in a section/site.
//
// 单条模式要求 fa_id；批量模式按 section_code / site_code 收窄，并受 Limit 约束。
// 两种模式都走同一个 ComputeFAAvailability，避免"单条报表和汇总报表口径不同"。
func (s *Service) FAAvailability(ctx context.Context, sc Scope, q FaSaQuery) (FaSaReport, error) {
	rep := FaSaReport{WindowFrom: q.From, WindowTo: q.To, Items: []FAAvailability{}}
	if err := s.requireFA(); err != nil {
		return rep, err
	}
	if s.dep.FAStateHistory == nil {
		return rep, fmt.Errorf("%w: fa state history is not wired", errs.ErrNotWiredYet)
	}
	if !q.To.After(q.From) {
		return rep, invalid("to must be after from")
	}
	// 366 天上限：历史保留期是 180 天（FaStateHistoryRetentionDays），但月报要
	// 能算"近一年"这种跨期同比。再长就没有数据可算，只会返回一堆 unknown。
	if q.To.Sub(q.From) > 366*24*time.Hour {
		return rep, invalid("window must not exceed 366 days")
	}

	domains, _ := domFilter(sc)
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}

	// 选出要算的 FA。单条模式直接 GetFA（顺带做存在性校验）；批量模式复用
	// ListFAs 的过滤，保证与列表页看到的是同一批功能体。
	var fas []*mechops.FunctionalAsset
	if q.FaID != 0 {
		fa, err := s.dep.FA.GetFA(ctx, q.FaID)
		if err != nil {
			return rep, err
		}
		if !domAllowed(sc, fa.Dom) {
			return rep, errs.ErrForbidden
		}
		fas = []*mechops.FunctionalAsset{fa}
	} else {
		rows, _, err := s.dep.FA.ListFAs(ctx, FaQuery{
			Page:        Page{Page: 1, PageSize: limit + 1},
			Domains:     domains,
			SectionCode: q.SectionCode,
			SiteCode:    q.SiteCode,
		})
		if err != nil {
			return rep, err
		}
		if len(rows) > limit {
			rep.Truncated = true
			rows = rows[:limit]
		}
		fas = rows
	}

	// 汇总口径（PRD-001 §2.6.2）：可信度按时长加权、影响分钟可加。
	// 单条模式（q.FaID != 0）也走这一段 —— 于是"单条与汇总口径相同"这条
	// 既有纪律（sa_uc.go 的 FAAvailability 注释）对新字段同样成立：单条时
	// 汇总值恰好等于那一条的值。
	knownTotal, shouldTotal := 0.0, 0.0
	impactTotal := 0.0
	for _, fa := range fas {
		// r44 / P2-09：**取历史**与**算时间轴**必须用同一个起点，否则会出现
		// "重放从 created_at 开始，但历史从 window_from 取" —— 窗口开头那段会被
		// 当成 unknown（可信度白白被拉低），而这正是本轮要消除的现象。
		histFrom := clampWindowStart(q.From, q.To, fa.CreatedAt)
		history, err := s.dep.FAStateHistory.ListFAStateHistoryWindow(ctx, fa.ID, histFrom, q.To)
		if err != nil {
			return rep, err
		}
		item := ComputeFAAvailability(fa, history, q.From, q.To)
		rep.Items = append(rep.Items, item)
		if _, known, should := ComputeDataTrust(item.StateSeconds); should > 0 {
			knownTotal += known
			shouldTotal += should
		}
		if impact, _, _ := ComputeImpactMinutes(item.StateSeconds); impact > 0 {
			impactTotal += impact
		}
	}
	rep.Total = len(rep.Items)
	rep.Ranking = RankFAAvailability(rep.Items)
	rep.ShouldKnowSeconds = roundSa(shouldTotal)
	rep.ImpactMinutes = roundSa(impactTotal)
	if shouldTotal > 0 {
		pct := roundSa(knownTotal / shouldTotal * 100)
		rep.DataTrustPct = &pct
	}
	return rep, nil
}
