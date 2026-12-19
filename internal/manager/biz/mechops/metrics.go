package mechops

import (
	"errors"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// Mechops evaluator self-observability (#62). Label cardinality is bounded by
// the rule-template set (mechops_rule_templates rows, O(10)), never by
// resource / incident — AGENTS.md high-cardinality red line.
//
// The vectors are package-globals so the hot path (EvaluateOnce, every
// RuleEvalSeconds) does not have to thread a handle through the service
// constructor; RegisterMetrics must be called once at boot
// (cmd/ongrid/bootstrap_mechops.go) with the manager's shared registry.
// Until then the increment helpers are no-ops.
var (
	// MechopsStormSuppressedTotal counts dedupe keys the storm-shaper held
	// back in a window (S-5 / invariant #19). Each key counts at most once
	// per window — the counter therefore measures suppressed *incidents*,
	// not suppressed ticks.
	MechopsStormSuppressedTotal *prometheus.CounterVec

	// MechopsRuleEvalErrorsTotal counts evaluation rounds that failed for one
	// rule (bad template, Prom query error, unparsable resource_id). A rule
	// that keeps incrementing here is also excluded from recovery
	// (invariant #18), so a non-zero rate means "this rule's alerts are
	// frozen, not recovered".
	MechopsRuleEvalErrorsTotal *prometheus.CounterVec

	// MechopsCollectRoundOverrunTotal counts collection rounds that overran
	// their interval (D-1). Label: protocol (8-value closed set) — bounded and
	// free, because the round scan must load the profile anyway to learn the
	// interval. edge_id would be unbounded (fleet size); resource_type would
	// need a second lookup per target.
	MechopsCollectRoundOverrunTotal *prometheus.CounterVec

	// D-4 credential chain. All four are label-light: phase is a closed 2-value
	// set, the rest are label-free, so a 250-target dispatch adds no cardinality.
	MechopsCredentialWriteCallsTotal *prometheus.CounterVec // {phase}
	MechopsCredentialTargetsTotal    prometheus.Counter
	MechopsCredentialApplyTotal      prometheus.Counter
	MechopsCredentialFailedTotal     prometheus.Counter
	// MechopsStatusHistoryPrunedTotal is the #67 retention counter.
	MechopsStatusHistoryPrunedTotal prometheus.Counter

	// T-18 影子统计的两个读数（每小时由 RunSymptomShadowLoop 刷新）。
	//
	// **刻意不带 label**：fa_id / section_code 放进 label 是无界基数（FA 会随
	// 建模增长，路段是运营概念），直接触 AGENTS.md 的高基数红线。要看切片数字
	// 请走 GET /v1/mechops/symptoms/shadow（带 scope 的实时报表）。
	//
	// 只有两个 gauge，fa_scoped 口径不单独出一个：它的分母可能为 0（没有可归因
	// 样本），gauge 上表达"不存在"只能靠 NaN 或哨兵值，两种都会被误读。那个数字
	// 连同"是否存在"一起进结构化日志（ShadowSummaryOnce 的 fa_scoped_ratio=-1
	// 表示 null），需要趋势时查日志。
	MechopsSymptomShadowRatio   prometheus.Gauge
	MechopsSymptomFaIDNullRatio prometheus.Gauge

	// T-18 正式版：症状行的三个读数。
	//
	// 全部 label 都是**闭集**：
	//   - priority_class ∈ {p1, other}（2 值）—— 它就是验收 ③"P1 不延迟"的分母；
	//   - reason ∈ {no_anchor, truncated}（2 值）—— 症状没建出来的两种正当原因。
	// fa_id / fault_family / section_code 一律不进 label：它们是随建模增长的
	// 无界基数，直接触 AGENTS.md 的高基数红线。要看切片数字走
	// GET /v1/mechops/symptoms/shadow（带 scope 的实时报表）。
	MechopsSymptomCreatedTotal *prometheus.CounterVec // {priority_class}
	MechopsSymptomOpenCount    prometheus.Gauge       // 无 label：当前 open 的症状数
	MechopsSymptomSkippedTotal *prometheus.CounterVec // {reason}

	// T-45 知识检索与索引（FR-602）。label 全是闭集，理由见 RegisterMetrics
	// 里注册它们的地方。
	MechopsKnowledgeRetrievalTotal *prometheus.CounterVec // {mode, degraded}
	MechopsKnowledgeIndexState     *prometheus.CounterVec // {state: indexed|failed|purged}

	// T-46 / T-47 诊断线（AI 线）的四个读数。
	//
	// **两个 gauge 刻意不带 label**：fa_id / subject_id 放进 label 是随建模与
	// 自然日增长的无界基数，直接触 AGENTS.md 的高基数红线；要看切片数字请走
	// GET /ai-eval/merge/shadow 与 GET /ai-eval/root-cause/quality（带 scope 的
	// 实时报表）。这与 T-18 的 MechopsSymptomShadowRatio 是同一裁决。
	//
	// **两个 counter 的 label 是 verdict 三态闭集**（pass|fail|unverified）：
	// 它就是本期的验收形状 —— "这个指标能不能被证明"，而不是"它有多好"。
	// verdict 的基数恒为 3，与数据规模无关。
	//
	// 压缩比是 `bp` 而不是 0..1 的小数：本域全链路禁 float（见 ai_eval_uc.go
	// 文件头第 1 条），gauge 的值直接就是 payload 里那个整数。
	MechopsMergeShadowCompressionBP prometheus.Gauge        // 无 label
	MechopsMergeShadowVerdictTotal  *prometheus.CounterVec  // {verdict}
	MechopsRootCauseRecomputeMismatch prometheus.Gauge      // 无 label
	MechopsRootCauseQualityVerdictTotal *prometheus.CounterVec // {verdict}
)

// PromMetricWriter is the production MetricWriterPort: it forwards to the
// package counters registered by RegisterMetrics. Kept in the domain (not in
// cmd) so a binary that forgets to wire an adapter still has *some* writer.
type PromMetricWriter struct{}

// IncCollectRoundOverrun increments the overrun counter.
func (PromMetricWriter) IncCollectRoundOverrun(protocol string) { IncCollectRoundOverrun(protocol) }

// RegisterMetrics wires the mechops evaluator metrics into reg. It is
// idempotent: an already-registered collector (second call, test harness
// reusing a registry) is reused instead of panicking.
func RegisterMetrics(reg *prometheus.Registry, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	var registerer prometheus.Registerer = reg
	if registerer == nil {
		log.Warn("mechops: nil prometheus registry; falling back to the default registerer")
		registerer = prometheus.DefaultRegisterer
	}
	MechopsStormSuppressedTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_storm_suppressed_total",
			Help: "Dedupe keys the mechops storm shaper suppressed, labelled by rule_key (each key counted once per window).",
		},
		[]string{"rule_key"},
	), log)
	MechopsRuleEvalErrorsTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_rule_eval_errors_total",
			Help: "Mechops rule evaluation failures, labelled by rule_key. A non-zero rate means the rule's alerts are frozen (invariant #18 excludes it from recovery).",
		},
		[]string{"rule_key"},
	), log)
	MechopsCollectRoundOverrunTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_collect_round_overrun_total",
			Help: "Collection rounds that overran their configured interval, labelled by protocol (bounded 8-value set).",
		},
		[]string{"protocol"},
	), log)
	MechopsCredentialWriteCallsTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_credential_write_calls_total",
			Help: "Credential tunnel calls to the Edge, labelled by phase (configure|apply).",
		},
		[]string{"phase"},
	), log)
	MechopsCredentialTargetsTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_targets_total",
		Help: "Collection targets that carry a credential slot in a dispatch.",
	}), log)
	MechopsCredentialApplyTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_apply_total",
		Help: "Credential slots the Edge accepted (write_mechops_secrets applied).",
	}), log)
	MechopsCredentialFailedTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_credential_failed_total",
		Help: "Credential slots that failed to resolve or stage.",
	}), log)
	MechopsStatusHistoryPrunedTotal = registerCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mechops_status_history_pruned_total",
		Help: "mechops_status_history rows removed by the retention cleanup.",
	}), log)
	// T-18：两个无 label 的 gauge（口径与基数理由见文件头部的声明）。
	MechopsSymptomShadowRatio = registerGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mechops_symptom_shadow_ratio",
		Help: "Shadow convergence ratio of mechops alerts (incidents / groups, overall). Recomputed hourly over the trailing 24h; not persisted.",
	}), log)
	MechopsSymptomFaIDNullRatio = registerGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mechops_symptom_fa_id_null_ratio",
		Help: "Share of mechops alerts whose fa_id is NULL (not attributable to a functional asset). Low attribution makes the overall convergence ratio look better than the aggregation really is.",
	}), log)
	// T-18 正式版：症状行的三个读数（口径与 label 闭集理由见变量声明处）。
	MechopsSymptomCreatedTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_symptom_created_total",
			Help: "Symptom rows created, labelled by priority_class (p1|other). P1 groups must appear within one 30s tick (no window wait); the rest wait for the 10-minute bucket to close.",
		},
		[]string{"priority_class"},
	), log)
	MechopsSymptomOpenCount = registerGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mechops_symptom_open_count",
		Help: "Symptom rows currently not resolved (open|acknowledged|silenced). Recomputed on every aggregation tick.",
	}), log)
	MechopsSymptomSkippedTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_symptom_skipped_total",
			Help: "Groups that could not become a symptom row, labelled by reason (no_anchor|truncated).",
		},
		[]string{"reason"},
	), log)
	// T-45：知识检索的两个读数（FR-602 的"降级率"与"索引落后量"）。
	//
	// 两个 label 都是**闭集**：retrieval_mode ∈ {vector, keyword}（2 值），
	// degraded ∈ {"", embedder_unconfigured, qdrant_unavailable, index_lagging,
	// index_stale}（4 值 + 空串）。条目编码 / 故障码一律不进 label —— 那是随
	// 知识条数增长的无界基数，直接触 AGENTS.md 的高基数红线。
	MechopsKnowledgeRetrievalTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_knowledge_retrieval_total",
			Help: "Knowledge retrieval requests, labelled by retrieval_mode (vector|keyword) and degraded reason. The degraded series is the only aggregatable source of the degradation rate (acceptance FR-602).",
		},
		[]string{"mode", "degraded"},
	), log)
	MechopsKnowledgeIndexState = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_knowledge_index_state",
			Help: "Knowledge index worker outcomes per pass, labelled by state (indexed|failed|purged). A non-zero failed rate means the vector store is out of sync with the entries table.",
		},
		[]string{"state"},
	), log)
	// T-46 / T-47：诊断线（AI 线）的四个读数（口径与基数理由见变量声明处）。
	MechopsMergeShadowCompressionBP = registerGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mechops_merge_shadow_compression_bp",
		Help: "Alert-merge shadow compression ratio of the last closed day, in per-mille of the fa-scoped acceptance definition. Recomputed hourly; the authoritative number is GET /ai-eval/merge/shadow.",
	}), log)
	MechopsMergeShadowVerdictTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_merge_shadow_verdict_total",
			Help: "Alert-merge shadow day rows written, labelled by verdict (pass|fail|unverified). unverified is a legitimate outcome: the metric cannot be proven yet.",
		},
		[]string{"verdict"},
	), log)
	MechopsRootCauseRecomputeMismatch = registerGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "mechops_root_cause_recompute_mismatch",
		Help: "Candidates whose contribution/raw_score failed the independent recomputation on the last tick. A non-zero value is an invariant violation, not a metric.",
	}), log)
	MechopsRootCauseQualityVerdictTotal = registerCounterVec(registerer, prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mechops_root_cause_quality_verdict_total",
			Help: "Root-cause quality day rows written, labelled by verdict (pass|fail|unverified). Without a golden set the verdict can only be unverified.",
		},
		[]string{"verdict"},
	), log)
}

// registerCounter registers a scalar counter, reusing a live collector of the
// same name (boot-order safety, same rule as registerCounterVec).
func registerCounter(registerer prometheus.Registerer, counter prometheus.Counter, log *slog.Logger) prometheus.Counter {
	if err := registerer.Register(counter); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(prometheus.Counter); ok {
				return existing
			}
		}
		log.Warn("mechops: register metric failed", slog.Any("err", err))
	}
	return counter
}

// registerCounterVec registers vec, reusing the live collector when this
// registry already carries one with the same name (double registration is a
// boot-order accident, not a fatal condition).
func registerCounterVec(registerer prometheus.Registerer, vec *prometheus.CounterVec, log *slog.Logger) *prometheus.CounterVec {
	if err := registerer.Register(vec); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(*prometheus.CounterVec); ok {
				return existing
			}
		}
		log.Warn("mechops: register metric failed", slog.Any("err", err))
	}
	return vec
}

// registerGauge registers a scalar gauge with the same reuse rule as
// registerCounter (T-18 的两个影子读数都是无 label 的 gauge)。
func registerGauge(registerer prometheus.Registerer, gauge prometheus.Gauge, log *slog.Logger) prometheus.Gauge {
	if err := registerer.Register(gauge); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			if existing, ok := already.ExistingCollector.(prometheus.Gauge); ok {
				return existing
			}
		}
		log.Warn("mechops: register metric failed", slog.Any("err", err))
	}
	return gauge
}

// SetSymptomShadowRatio publishes the overall convergence ratio (T-18).
//
// fa_scoped 口径**不**单独出 gauge：它的分母可能为 0（没有可归因样本），gauge 上
// 表达"不存在"只能靠 NaN 或哨兵值，两种都会被误读成"采集失败"或"一条都没并"。
// 那个数字进结构化日志（ShadowSummaryOnce），趋势查日志。
func SetSymptomShadowRatio(overall float64) {
	if MechopsSymptomShadowRatio != nil {
		MechopsSymptomShadowRatio.Set(overall)
	}
}

// SetSymptomFaIDNullRatio publishes the attribution gap (T-18).
func SetSymptomFaIDNullRatio(ratio float64) {
	if MechopsSymptomFaIDNullRatio != nil {
		MechopsSymptomFaIDNullRatio.Set(ratio)
	}
}

// IncSymptomCreated records one created symptom row by priority class.
//
// 只有 **created**（不是每次 upsert）计数：这个 counter 的分母是验收 ③
// "P1 组 T+0 建行"的样本，把 UPDATE 也算进来会让 P1 占比虚高。
func IncSymptomCreated(priorityClass string) {
	if MechopsSymptomCreatedTotal == nil {
		return
	}
	MechopsSymptomCreatedTotal.WithLabelValues(priorityClass).Inc()
}

// SetSymptomOpenCount publishes the number of unresolved symptom rows.
func SetSymptomOpenCount(n int) {
	if MechopsSymptomOpenCount == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	MechopsSymptomOpenCount.Set(float64(n))
}

// IncSymptomSkipped records one group that could not become a symptom row.
func IncSymptomSkipped(reason string) {
	if MechopsSymptomSkippedTotal == nil {
		return
	}
	MechopsSymptomSkippedTotal.WithLabelValues(reason).Inc()
}

// IncStormSuppressed records one storm-suppressed dedupe key.
func IncStormSuppressed(ruleKey string) {
	if MechopsStormSuppressedTotal == nil {
		return
	}
	MechopsStormSuppressedTotal.WithLabelValues(ruleKey).Inc()
}

// IncCredentialWriteCall records one credential tunnel call.
func (w PromMetricWriter) IncCredentialWriteCall(phase string) { IncCredentialWriteCall(phase) }

// IncCredentialTargets records targets carrying a credential slot.
func (w PromMetricWriter) IncCredentialTargets(n int) { IncCredentialTargets(n) }

// IncCredentialApplied records slots the Edge accepted.
func (w PromMetricWriter) IncCredentialApplied(n int) { IncCredentialApplied(n) }

// IncCredentialFailed records one credential failure.
func (w PromMetricWriter) IncCredentialFailed() { IncCredentialFailed() }

// IncHistoryPruned records n pruned status-history rows.
func (w PromMetricWriter) IncHistoryPruned(n int64) { IncHistoryPruned(n) }

// IncHistoryPruned records n pruned status-history rows (#67).
func IncHistoryPruned(n int64) {
	if MechopsStatusHistoryPrunedTotal == nil || n <= 0 {
		return
	}
	MechopsStatusHistoryPrunedTotal.Add(float64(n))
}

// IncCredentialWriteCall records one credential tunnel call by phase.
func IncCredentialWriteCall(phase string) {
	if MechopsCredentialWriteCallsTotal == nil {
		return
	}
	MechopsCredentialWriteCallsTotal.WithLabelValues(phase).Inc()
}

// IncCredentialTargets records n targets carrying a credential slot.
func IncCredentialTargets(n int) {
	if MechopsCredentialTargetsTotal == nil || n <= 0 {
		return
	}
	MechopsCredentialTargetsTotal.Add(float64(n))
}

// IncCredentialApplied records n credentials accepted by the Edge.
func IncCredentialApplied(n int) {
	if MechopsCredentialApplyTotal == nil || n <= 0 {
		return
	}
	MechopsCredentialApplyTotal.Add(float64(n))
}

// IncCredentialFailed records one credential failure.
func IncCredentialFailed() {
	if MechopsCredentialFailedTotal == nil {
		return
	}
	MechopsCredentialFailedTotal.Inc()
}

// IncCollectRoundOverrun records one overrun collection round for a protocol.
func IncCollectRoundOverrun(protocol string) {
	if MechopsCollectRoundOverrunTotal == nil {
		return
	}
	MechopsCollectRoundOverrunTotal.WithLabelValues(protocol).Inc()
}

// IncRuleEvalError records one failed rule evaluation round.
func IncRuleEvalError(ruleKey string) {
	if MechopsRuleEvalErrorsTotal == nil {
		return
	}
	MechopsRuleEvalErrorsTotal.WithLabelValues(ruleKey).Inc()
}

// IncKnowledgeRetrieval records one knowledge retrieval by mode and degraded
// reason. Both values come from closed sets (AllRetrievalModes /
// AllDegradedReasons), so the series count is bounded at 2 × 5.
func IncKnowledgeRetrieval(mode, degraded string) {
	if MechopsKnowledgeRetrievalTotal == nil {
		return
	}
	MechopsKnowledgeRetrievalTotal.WithLabelValues(mode, degraded).Inc()
}

// IncKnowledgeIndexState records one index-worker outcome (indexed / failed /
// purged). It is a counter, not a gauge: the question it answers is "how often
// does indexing fail", and a gauge would only show the last tick.
func IncKnowledgeIndexState(state string) {
	if MechopsKnowledgeIndexState == nil {
		return
	}
	MechopsKnowledgeIndexState.WithLabelValues(state).Inc()
}

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）的四个指标函数
//
// 全部**无 label 或 label 为 verdict 三态闭集**（理由见变量声明处）。
// verdict 的取值只来自 mechops.Verdict*，所以 series 数恒为 3；写错了字符串
// 会多出一条没人查的 series —— 那是"指标错了但没人发现"的经典形状，所以
// 这里加一个闭集守卫（非法值一律计入 unverified，绝不新造 series）。
// ---------------------------------------------------------------------------

// SetMergeShadowCompressionBP 发布最近一个闭合日的 fa_scoped 压缩比（整数 bp）。
//
// fa_scoped 才是验收口径（overall_bp 会因归因率低而看起来刚好达标）。这个
// gauge 只是"趋势"，权威数在 payload 里（带 counts 与 verdict）。
func SetMergeShadowCompressionBP(bp int) {
	if MechopsMergeShadowCompressionBP != nil {
		MechopsMergeShadowCompressionBP.Set(float64(bp))
	}
}

// IncMergeShadowVerdict 记一次归并日行的 verdict。
func IncMergeShadowVerdict(verdict string) {
	if MechopsMergeShadowVerdictTotal == nil {
		return
	}
	MechopsMergeShadowVerdictTotal.WithLabelValues(metricVerdictLabel(verdict)).Inc()
}

// SetRootCauseRecomputeMismatch 发布上一拍的复算失配数。
//
// 它是 gauge 而不是 counter：**同一个 bug 每拍都会重算到**，累加会让一个已经
// 修好的问题永远留在计数里；"现在还有多少条不一致"才是要看的读数。
func SetRootCauseRecomputeMismatch(n int) {
	if MechopsRootCauseRecomputeMismatch != nil {
		MechopsRootCauseRecomputeMismatch.Set(float64(n))
	}
}

// IncRootCauseQualityVerdict 记一次根因质量日行的 verdict。
func IncRootCauseQualityVerdict(verdict string) {
	if MechopsRootCauseQualityVerdictTotal == nil {
		return
	}
	MechopsRootCauseQualityVerdictTotal.WithLabelValues(metricVerdictLabel(verdict)).Inc()
}

// metricVerdictLabel 把 verdict 夹进三态闭集（非法值计入 unverified）。
//
// 不新造 series 是硬要求：一条 `verdict=""` 的 series 会永远为 0，而看板会
// 显示"有一条曲线没数据"，把一次编码缺陷变成一次数据排查。
func metricVerdictLabel(verdict string) string {
	if mechops.IsVerdict(verdict) {
		return verdict
	}
	return mechops.VerdictUnverified
}
