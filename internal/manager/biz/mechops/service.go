package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	setting "github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// Config carries the 19 ONGRID_MECHOPS_* startup settings that biz needs, plus
// capacity guards that ship with a fixed default of their own (MaxSiteFilterIDs).
// It is a plain value type so biz never imports internal/pkg/config.
type Config struct {
	Enabled                bool
	DefaultIntervalSeconds int
	MinIntervalSeconds     int
	StatusEvalSeconds      int
	RuleEvalSeconds        int
	OfflineTimeoutSeconds  int
	DegradedFailures       int
	StateDebounceSeconds   int
	HistoryRetentionDays   int
	StormWindowSeconds     int
	StormMaxPerWindow      int
	MaxTargetsPerEdge      int
	WorkerConcurrency      int
	ScreenRefreshSeconds   int
	ScreenRoute            string
	ImpactMaxDepth         int
	MaxSiteFilterIDs       int // 0 → defaultMaxSiteFilterIDs; see that constant
	MetricLabelAllowlist   []string
	SeedCatalogs           bool
	FeatureFlags           []string
	// SymptomWrite gates T-18 正式版的 Pass A（建/更新症状行 + 绑定证据）。
	//
	// env: ONGRID_MECHOPS_SYMPTOM_WRITE；默认 **true**（FR-303 验收要求症状
	// 默认落库；显式设 false 可回滚/灰度）。
	//
	// ⚠️ **开关只 gate Pass A，不 gate Pass B/C**（设计 §12-9）。停掉 B/C 之后
	// 残留的 open 症状永远不收敛 —— 那会让"回滚"这件事本身制造一批挂死的行。
	SymptomWrite bool
}

// TuningConfig carries the time-compression knobs SRS 8.3 allows a test or a
// benchmark deployment to override without touching an env var (S-12).
//
// Zero values mean "use the production default"; StateDebounceSecs is a pointer
// because 0 is a *meaningful* value there (no debounce at all), distinct from
// "not set".
type TuningConfig struct {
	// ProjectionTick is how often RunProjectionLoop projects alert_incidents
	// into mechops_alert_scope. 0 → 2s.
	ProjectionTick time.Duration
	// StateDebounceSecs overrides Config.StateDebounceSeconds. nil → use the
	// value from Config (which pkg/config defaults to 60); explicit 0 → no
	// debounce on the return-to-online edge.
	StateDebounceSecs *int
	// EscalationTick is how often RunEscalationLoop promotes unacknowledged
	// incidents per mechops_alert_levels.escalation_policy_json. 0 → 60s,
	// i.e. the finest granularity the policies themselves express.
	EscalationTick time.Duration
	// OrderSLATick is how often RunOrderSLALoop scans overdue work orders
	// (T-30). 0 → 60s.
	//
	// 用 TuningConfig 而不是加一个 ONGRID_MECHOPS_* 环境变量：这是测试与基准
	// 部署的"时间压缩"旋钮，不是运维参数（沿用 S-12 对 ProjectionTick /
	// EscalationTick 的做法）。
	OrderSLATick time.Duration
	// InspectionTick is how often RunInspectionLoop 的 Pass A/B 跑（T-34）。0 → 30s。
	//
	// 30s 而不是 60s：巡检的最小粒度是"每 5 分钟一次"这种班次级计划，30s 的
	// 扫描误差（相对 5min）是 10%；60s 就到 20% 了，而一次扫描只是"列几个
	// enabled 计划 + 算 next-fire"，几乎不花钱。
	InspectionTick time.Duration
	// OpsSettingsTTL 覆盖运行开关快照的存活时间（T-52）。0 → 30s。
	//
	// 它存在只是为了**测试**能证明"改了配置在 TTL 之内生效、TTL 之外才刷新"，
	// 不需要真的等 30 秒（与 S-12 的 ProjectionTick / EscalationTick 同一手法：
	// 时间压缩旋钮走 Tuning，不新增环境变量）。生产恒为 0。
	//
	// ⚠️ 把它调大 = 直接违反 T-52 的"功能开关 30s 生效"验收。只有测试会调。
	OpsSettingsTTL time.Duration
}

// Options are all collaborators of the domain service.
type Options struct {
	Config    Config
	Types     ResourceTypeRepo
	Sites     SiteRepo
	Resources ResourceRepo
	// CodeRequests 拥有 FR-109 的两张表（mechops_code_requests 第 44 张、
	// mechops_code_dict_versions 第 45 张）以及 FR-108 的赋码落库（T-63）。
	//
	// nil = 编码申请 / 字典 / 编码查询端点报 not-wired（501 mechops.not_wired），
	// **不返回空列表**：空列表长得像"还没有任何申请单"，而真相是装配缺陷
	// （同 Inspections / AIEval / Performance 的 nil 语义）。
	CodeRequests CodeRequestRepo
	Collect      CollectRepo
	Status       StatusRepo
	Alerts       AlertRepo
	Orders       OrderRepo
	Views        ViewRepo
	// Contracts owns mechops_data_contracts (FR-101). nil = the FR-101 collection
	// gate is skipped; production always wires it.
	Contracts ContractRepo
	// FA owns mechops_functional_assets / mechops_fa_members (FR-104). nil = the
	// FA use cases report not-wired; the ledger paths keep working.
	FA FaRepo
	// Ledger owns mechops_ledger_checks / mechops_ledger_check_items (FR-107).
	// nil = the ledger use cases report not-wired.
	// FAState is the live feed of the functional-asset state loop (T-13).
	// nil = RunFAStateLoop reports not-wired instead of busy-looping on a nil port.
	FAState FAStateFeed
	// FAStateHistory owns mechops_fa_state_history (append-only, 180d retention).
	FAStateHistory FAStateHistoryRepo
	// H5Identity exchanges WeCom OAuth codes for platform identities (T-24).
	// nil = the H5 login endpoint reports not-wired (and the routes are not
	// registered at all when the WeCom config is incomplete).
	H5Identity H5IdentityPort
	// H5Issuer signs the 8h H5 session token.
	H5Issuer H5SessionIssuerPort
	// RuleStages persists the alert-rule lifecycle stage (T-19). nil = the
	// governance use cases report not-wired. 存储缺口见 governance_uc.go 的说明。
	RuleStages RuleStageRepo
	// Labels owns mechops_alert_labels (T-21 告警标注闭环 / FR-305).
	//
	// nil 是**装配缺陷**而不是"功能未开启"：关单门禁要靠它区分"没标注 → 409"
	// 与"查不了 → 500"，所以 nil 时 requireAlertLabel 返回 ErrNotWiredYet
	// （501），而不是放行、更不是 409。代价必须一起量出来：漏装配会让**所有
	// 关闭工单的动作 501**（设计 R-3）。缓解：装配在同一个 PR 内完成
	// （bootstrap_mechops.go 一行）、表由启动时 Migrate 建、501 的 message 明确
	// 写 "alert labels are not wired"，与 409 的 mechops.label_required 一眼可分。
	Labels LabelRepo
	// FalsePositive comes from T-21's annotation loop; nil = "no data yet"
	// (which blocks canary on purpose, never treated as 0%). T-21 之后
	// newService 会在 Labels 已装配时把它接到 falsePositiveAdapter 上。
	FalsePositive FalsePositiveRatePort
	// NoiseBudget comes from T-20; nil = 0 exceeded days.
	NoiseBudget NoiseBudgetPort
	// Spares owns the four spare-part tables (T-55). nil = the spare use cases
	// (report / monthly compute / part issue) report not-wired instead of
	// returning an empty report that looks like "nothing was ever consumed".
	Spares SpareRepo
	// SpareMaster 拥有 T-36 的两张关系表 + 备件主数据的写入面（FR-503）。
	//
	// 与 Spares 分开而不是合并：Spares 是 T-55 的**只读**取数端口，而 T-36 要写
	// 主数据、要维护绑定与替代关系。分开之后"T-55 的读路径一行不改"这条约束在
	// 类型系统里看得见 —— 谁想在 Spares 上找到写方法，会立刻发现那里没有。
	//
	// nil = T-36 的全部端点报 not-wired（501），**不返回空列表**：空列表长得像
	// "主数据还没录"，而真正的装配缺陷会被当成"运维还没开始用"。
	SpareMaster SpareMasterRepo
	// SpareStock 拥有 T-37 的物账：库位 / 水位 / 领用扣减 / 补货出入 / 流水 /
	// 待换回（FR-504，第 33/34 张表）。
	//
	// 与 SpareMaster 分开：前者管"这是什么件、能顶谁"（台账），后者管"某件在
	// 某库位有多少、被谁拿走"（物账）。T-51 要做 44 键行级过滤时必须能把两者
	// 分开授，合并之后"只让他管台账、不让他动库存"就表达不出来了。
	//
	// nil = T-37 的库存端点报 not-wired（501）；工单关单路径上的「待换回」
	// 门禁**跳过**（不是 501）—— 见 order_guards.go 的说明。
	SpareStock SpareStockRepo
	// Stocktakes 拥有 T-38 的盘点两表（FR-505，第 35/36 张表）。
	//
	// 与 SpareStock 分开：盘点的**写权限面**与日常领用/补货不同（R-38-10 只有
	// 库管角色能建单与提交），而 T-51 的 44 键要能把两者分开授 —— 合并之后
	// "只让他盘、不让他领"这件事就表达不出来了。
	//
	// nil = 盘点端点报 not-wired（501）。**领用不受影响**：领用的"盘点进行中
	// 不可领件"门禁走 SpareStockRepo.HasOpenStocktake（理由见那条的注释）。
	Stocktakes StocktakeRepo
	Ledger     LedgerRepo
	Audit      AuditPort
	IAM        IAMDomainPort
	Metrics    MetricPort
	Notify     NotifyPort
	EdgeConfig EdgeConfigPort
	Topology   TopologyPort
	Skills     SkillPort
	// Symptoms 是 T-18 症状聚合的存储端口（影子扫描 / 存量补写 / 症状行写入与
	// 状态收敛 / 正式收敛比）。
	//
	// nil = 用例报 not-wired（→ 501 mechops.not_wired），**不返回空报表**：
	// 空报表长得像"一切安静"，会让影子期两周的结论变成"没有收敛问题"。
	Symptoms SymptomRepo
	// Edges gates collection dispatch on host-bound edges (S-9). nil = the
	// gate is skipped (unit tests / binaries without the devices module).
	Edges EdgeDevicePort
	// EdgeHealth surfaces the edge plugin health (S-14 buffer counters). nil =
	// /collect/health leaves the buffer fields at their zero values.
	EdgeHealth EdgeHealthPort
	// Investigator exposes the alert AI investigation report (D-14). nil =
	// /diagnosis/investigation falls back to the timeline messages only.
	Investigator InvestigatorPort
	// Knowledge 是 T-44/T-45 知识库的**消费方**端口（T-31 定义契约，已冻结）。
	//
	// T-45 起由 cmd/ongrid 通过 SetKnowledgePort 在构造后挂载（mechops 先于
	// knowledge 模块装配，见 main.go 的顺序）。nil 的语义仍是"未装配"，
	// **不是故障** —— 因此 nil 时根因算法走下一级，且 degraded **不记**
	// knowledge_unavailable；只有"装配了但返回 error"才记（查不了 ≠ 没命中）。
	Knowledge RootCauseKnowledgePort
	// KnowledgeRepo 拥有 mechops_knowledge_entries（T-44，第 37 张表）。
	//
	// nil = T-44/T-45 的全部知识端点报 not-wired（501 mechops.not_wired），
	// **不返回空列表**：空列表长得像"还没录知识"，而真正的装配缺陷会被当成
	// "运维还没开始用"。
	KnowledgeRepo KnowledgeRepo
	// KnowledgeIndex 是向量索引端口（T-45）：**只被索引 worker 与检索调用**。
	//
	// 写路径（publish / archive / PATCH）永不碰它 —— 否则"Qdrant 抖动"会变成
	// "管理员发不出去知识"。装配点是 SetKnowledgeIndex（构造后挂载），
	// nil = 没配 embedding 密钥 = 固定走 keyword + embedder_unconfigured。
	KnowledgeIndex KnowledgeIndex
	// Credential seals one credential_ref for delivery to the Edge (D-4). nil =
	// dispatch ships the spec without credentials (development / test).
	Credential CredentialPort
	// MetricWriter publishes the domain's own counters (D-1). nil = counters
	// are dropped; production wires the prometheus-backed adapter.
	MetricWriter MetricWriterPort
	// Settings 是 system_settings 的只读端口（T-30 成本费率）。
	//
	// nil = 成本用例报 not-wired（→ 501）：费率读不到就写不了成本，而"写一个
	// 0 元人工"比写不进去糟得多（R-2）。GET 详情**不依赖它** —— 派生只用行上
	// 的快照（"可复算 = 不读 settings"），所以端口漏装配不会让详情页 500。
	//
	// T-52 起它也承担**运行开关**的读（功能开关 / 通知开关 / 三个保留期）与
	// 写（Settings 页的保存）。两件事共用端口但**不共用语义**：
	//   - 成本费率：write-once 快照，冻结在工单行上，改配置不影响历史单；
	//   - 运行开关：30s TTL 热更新，改了就该按新值跑。
	// 边界写在 model/setting 的 CategoryMechopsOps 注释里，改之前先读那段。
	//
	// nil 时运行开关一律返回**默认值**（不是 501）：开关读不到就"整块功能
	// 报错"会让漏装配的后果比"按默认值跑"严重得多（保留期默认 180 天，正确）。
	Settings SettingsPort
	// SAMonthly 是 FR-703 月度关账的存储端口（mechops_sa_monthly_closings）。
	//
	// 可以不显式装配：newService 会在它为空时尝试从 FA 做类型断言（生产的
	// *store.Repo 同时实现 FaRepo 与 SAMonthlyRepo）。两者都没有时，关账端点
	// 报 not-wired（501），而不是把「没存下来」伪装成已关账。
	SAMonthly SAMonthlyRepo
	// Retention 是 T-53 数据保留的写侧（两张表的硬删 + 过期行计数）。
	//
	// nil = 清理循环**跳过**这两张表（不是报错、更不是"删 0 行"），
	// RetentionStatus 如实报 wired=false。
	Retention RetentionRepo
	// NotifyProbe 读启用的通知渠道清单 + 发一条测试消息（T-52「通知可达」）。
	//
	// nil = 清单返回空 + wired=false，测试发送报 501 —— "发不出去"不能报成
	// sent=0（那看起来像"渠道都失败了"）。
	NotifyProbe NotifyProbePort
	// Scopes is the injectable scope resolver (#62). nil = handlers keep
	// resolving through service/mechops (production behaviour).
	Scopes ScopePort
	// Technicians 拥有 mechops_technicians（T-32 的技术员画像 / 第 28 张表）。
	//
	// nil = 派单与档案用例报 not-wired（→ 501 mechops.not_wired），**不返回空
	// 候选**：空候选长得像"这个路段没人"，会让调度去改排班而真正的问题是装配。
	Technicians TechnicianRepo
	// Users 只解决"这个账号还能不能用"（T-32 问题 8）。
	//
	// nil 与"装配了但报错"**必须可区分**（同 T-31 的 knowledge 口径）：
	//   - nil（未装配）→ 候选照常返回，不做停用过滤，**不记 degraded**；
	//   - 报错 → 候选照常返回，不做停用过滤，记 `directory_available=false` + log.Warn。
	// 两条都不许让接口 5xx，也不许让列表变空。
	Users UserDirectoryPort
	// Inspections 拥有巡检两张表（T-34 / FR-501，第 29/30 张表）。
	//
	// nil = 巡检用例与 RunInspectionLoop 报 not-wired（→ 501），**不返回空列表**：
	// 空列表长得像"还没配任何计划"，装配缺陷会被当成"运维还没开始用"。
	Inspections InspectionRepo
	// InspectionActions 是"向设备下发一次写操作"的端口（T-34 §4.5）。
	//
	// **本期恒为 nil**（bootstrap_mechops.go 显式写 nil）：dry-run 路径不碰它，
	// 而非 dry-run 路径本期被 HTTP 400 挡住 —— 两道锁，去掉任何一道都等于把真
	// 下发打开了。nil 时非 dry-run 路径 failed(action_not_wired)，绝不静默成功。
	InspectionActions InspectionActionPort
	// Performance 拥有 mechops_performance_snapshots（T-49 / FR-704，第 38 张表）。
	//
	// nil = 绩效四个端点报 not-wired（→ 501 mechops.not_wired），**不返回空
	// 视图**：空视图长得像"这个周期没有工单"，而真相是装配缺陷 —— 而这四个
	// 端点里有一个是**锁定**，空视图会让"锁了但没数据"和"没锁"无法区分。
	//
	// 端口只有 Insert/Get/List，**没有 Update、没有 Delete** —— 那是「锁定后
	// 不可改」在类型系统上的兑现（不是约定）。
	Performance PerformanceRepo
	// ReportRuns 拥有 mechops_report_runs（T-50 / FR-705，第 39 张表）。
	//
	// nil = 报表端点报 not-wired（501）。注意**它 not-wired 时不影响平台报表**
	// （平台 `biz/report` 一行不改）：机电报表只是少了一个域，而不是把平台的
	// 报表功能一起关掉。
	ReportRuns ReportRunRepo
	// AIEval 拥有 mechops_anomaly_models / mechops_anomaly_results（T-46/T-47，
	// 第 40/41 张表）。两条 AI 线的公共底座：模型注册表 + append-only 结果表。
	//
	// nil = 两条 /ai-eval/* 端点报 not-wired（501），**不返回空报表** —— 空报表
	// 长得像"一切安静"，会让两周影子的结论变成"没有收敛问题"；两个 loop 也报
	// not-wired 而不是空转（空转会让"从来没算过"看起来像"算出来没问题"）。
	//
	// 方法集里**没有任何 incident 写方法**：影子期"绝不改告警状态"的类型层证明。
	AIEval AIEvalRepo
	// PeriodReport 是**平台 report 域**的窄缝（排期 CRUD / 立即生成 / 重发）。
	//
	// nil = 报表的 9 个端点报 not-wired（501），**不返回空列表**：空列表长得像
	// "还没配任何排期"，而装配缺陷会被当成"运维还没开始用"（同 Inspections
	// 的 nil 语义）。
	//
	// 实现只在 cmd/ongrid/mechops_report.go —— biz/mechops 至今 0 个跨 biz
	// import，本期不破例（S-8）。
	PeriodReport PeriodReportPort
	// Tuning injects the S-12 time knobs. Zero value = production defaults.
	Tuning TuningConfig
	Log    *slog.Logger
}

// Service is the mechops domain use-case entry point. One instance is wired
// per Manager process.
type Service struct {
	cfg Config
	dep Options
	log *slog.Logger

	// evalMu guards the evaluator bookkeeping (process-local, single
	// instance enforced by the advisory lock).
	evalMu sync.Mutex
	eval   *evaluatorState

	// ProjectionTick is a package-level knob so tests can shrink the shadow
	// table projection period without adding an env var (HLD 5.1.14 S-12).
	projectionTick time.Duration
	// escalationTick is the same kind of knob for the FR-405 timeout scan.
	escalationTick time.Duration
	// orderSLATick is the same kind of knob for the T-30 work-order SLA scan.
	orderSLATick time.Duration
	// inspectionTick is the same kind of knob for the T-34 inspection loop
	// (Pass A 调度 / Pass B 超时回收).
	inspectionTick time.Duration
	// t2 holds the on-demand deep-dive sessions (T-15). Process-local by design:
	// S1 runs one manager, and a restart is allowed to drop deep-dive sessions.
	t2 *T2SessionStore
	// quality is the FR-206 rolling meter (T-17): per-resource rounds, clock
	// skew and dropped spikes. Process-local; the report states that.
	quality *qualityMeter
	// collectHealth is the per-target rolling success/timeout meter feeding
	// GET /collect/health (FR-204 P2-2). Process-local, window-bounded.
	collectHealth *collectHealthMeter

	// spareMu guards lastSparePeriod (T-55). The monthly consumption worker is
	// single-instance via the advisory lock, but the field is read from the
	// log/metrics path too, so it gets the same treatment as the evaluator
	// bookkeeping above.
	spareMu         sync.Mutex
	lastSparePeriod string

	// opsMu guards the hot-reloaded runtime switches (T-52). Everything that
	// runs per sample (the notify gate) reads through OpsSettings, so this lock
	// is on a hot path: it is held for a struct copy, never across I/O.
	opsMu  sync.Mutex
	ops    *opsSnapshot
	opsTTL time.Duration

	// retMu guards the last-sweep bookkeeping (T-53). The cleanup loop is the
	// only writer; RetentionStatus is the reader (Settings page).
	retMu sync.Mutex
	ret   *retentionState

	// knMu guards the vector-search circuit breaker (T-45). 状态是进程内存
	// （不是 DB）：单实例语义与既有 worker 一致（S-8 已裁定 mechops 是单实例
	// worker 集），而"哪个实例的熔断开着"不需要跨实例一致 —— 每个实例各自
	// 扛住自己的 3s 超时才是有意义的。
	knMu       sync.Mutex
	knOpenTill time.Time
	knWarnAt   time.Time

	// staleMu guards staleLast：每个资源上一次被 ScanStaleResources 处理（
	// ApplyFailure）的时刻。它是 B5-Q4 高频拍的节流阀（见 workers.go 的
	// staleReapplyInterval）：offline 之后资源每拍都还是 stale，不节流的话
	// consecutive_failures 会按 1/s 增长、每个离线资源每秒一条 UPDATE。
	// 进程内状态（节流不是事实，重启清零只会多写一条）。
	staleMu   sync.Mutex
	staleLast map[uint64]time.Time
}

// SetH5Ports wires the field (H5) identity chain after construction.
//
// 为什么需要 setter：企微配置在启动时才确定，而 Options 是构造时传入的值。
// 传 nil 的 identity/issuer 会让 CreateH5Session 报 not-wired（而不是拿空身份
// 继续），所以"没配"和"配错了"都能立刻看出来。
func (s *Service) SetH5Ports(identity H5IdentityPort, issuer H5SessionIssuerPort) {
	s.dep.H5Identity = identity
	s.dep.H5Issuer = issuer
}

// SetInvestigatorPort wires the alert AI-report port after construction
// (tests; production passes it through Options).
func (s *Service) SetInvestigatorPort(p InvestigatorPort) {
	s.dep.Investigator = p
}

// SetCredentialPort wires the credential-sealing port after construction
// (tests; production passes it through Options).
func (s *Service) SetCredentialPort(p CredentialPort) {
	s.dep.Credential = p
}

// SetMetricWriter wires the metric-publishing port after construction (#62 /
// D-1 tests inject a recording fake here instead of a real registry).
func (s *Service) SetMetricWriter(w MetricWriterPort) {
	s.dep.MetricWriter = w
}

// SetEdgeDevicePort wires the S-9 host-binding gate after construction. nil
// disables the gate (unit tests, binaries without the devices module).
func (s *Service) SetEdgeDevicePort(p EdgeDevicePort) {
	s.dep.Edges = p
}

// SetSkillPort wires the EP-6 action-skill port after construction.
//
// It is a setter rather than an Options field because of boot order: the skill
// service belongs to the aiops module, which itself depends on the tunnel
// module, which depends on this domain. Same shape as
// biz/alert.Usecase.SetInvestigator.
func (s *Service) SetSkillPort(p SkillPort) {
	s.dep.Skills = p
}

// SetKnowledgeIndex wires the vector-index port after construction (T-45).
//
// 与 SetSkillPort 同一形状、同一理由：embedding 与 qdrant 客户端由
// knowledge 模块拥有，而 knowledge 在 mechops **之后**装配（mechops 是 tunnel
// 的前置）。让 mechops 自己 embedding.New 会加载第二份 ONNX 模型（local
// provider 每实例一份），两处读同一组 env 也必然漂 —— 所以端口在这里挂。
//
// **nil 是有意义的**：它表示"没配 embedding 密钥"。此时检索固定走 keyword
// 且 degraded=embedder_unconfigured —— 复用既有 nil 语义，不新增标志位。
func (s *Service) SetKnowledgeIndex(p KnowledgeIndex) {
	s.dep.KnowledgeIndex = p
}

// SetKnowledgePort wires the frozen root-cause knowledge port (T-45).
//
// Options.Knowledge 的契约由 T-31 冻结（ports.go:1394-1443），实现方就是本域
// 的 KnowledgeUsecase —— 所以生产装配是 `SetKnowledgePort(domainSvc)`：
// **同一个对象既是提供者也是持有者**，没有额外的适配器要维护，
// root_cause_uc.go 一个字符不用改。
func (s *Service) SetKnowledgePort(p RootCauseKnowledgePort) {
	s.dep.Knowledge = p
}

// SetPeriodReportPort wires the platform report adapter after construction (T-50).
//
// 为什么是 setter 而不是只在 Options 里给：适配器要回调本域用例
// （ClaimReportRun / BuildPeriodReport），而它自己也必须在平台 report.Usecase
// **构造之前**就位（Usecase 持有的 generator 就是这个适配器）。于是两边的装配
// 有一个环，只能在构造之后挂 —— 与 SetKnowledgePort / SetKnowledgeIndex 同一
// 形状、同一理由。
//
// nil 的语义不变：报表端点报 501 mechops.not_wired（不是空列表）。
func (s *Service) SetPeriodReportPort(p PeriodReportPort) {
	s.dep.PeriodReport = p
}

// defaultMaxSiteFilterIDs bounds a site_code filter's subtree expansion.
//
// The resolved ids travel as bind variables (`site_id IN (...)`), and the
// drivers cap how many a statement may carry: SQLite refuses above
// SQLITE_MAX_VARIABLE_NUMBER = 32766 (modernc/go-sqlite, 3.4x) and MySQL above
// 65535. 20000 stays clear of both, of the packet size a `%d,%d,...` list
// implies, and of anything this deployment has today — the whole mechops_sites
// table is 万级 rows, so a single subtree is far below it. A filter that does
// cross it is refused (see expandSiteSubtree); it is never truncated, because a
// truncated id set would return a plausible number that is simply wrong.
const defaultMaxSiteFilterIDs = 20000

// New builds the domain service and applies defensive defaults.
func New(opts Options) *Service {
	s := newService(opts)
	s.t2 = NewT2SessionStore(nil)
	return s
}

func newService(opts Options) *Service {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	cfg := opts.Config
	if opts.Tuning.StateDebounceSecs != nil {
		// S-12: an explicit 0 means "no debounce", so it must not be coerced.
		cfg.StateDebounceSeconds = *opts.Tuning.StateDebounceSecs
	}
	if cfg.DefaultIntervalSeconds <= 0 {
		cfg.DefaultIntervalSeconds = 60
	}
	if cfg.MinIntervalSeconds <= 0 {
		cfg.MinIntervalSeconds = 15
	}
	if cfg.StatusEvalSeconds <= 0 {
		// B5-Q4：默认 1s。offline 判据是 `now - 上次成功样本 >= OfflineTimeout`
		// （默认 120s），而判据只在一拍扫描里被兑现 —— 扫描粒度直接叠加在发现
		// 延迟上。30s 的粒度让实测变成 147.2s（超「2 分钟」），1s 之后最坏 121s。
		// 慢活（超期扫描 / 质量计量清理）不受影响：RunStatusLoop 按经过时间每
		// 30s 跑一次（statusHousekeepingInterval），不跟着这一拍走。
		cfg.StatusEvalSeconds = 1
	}
	if cfg.RuleEvalSeconds <= 0 {
		cfg.RuleEvalSeconds = 10
	}
	if cfg.OfflineTimeoutSeconds <= 0 {
		cfg.OfflineTimeoutSeconds = 120
	}
	if cfg.DegradedFailures <= 0 {
		cfg.DegradedFailures = 1
	}
	// StateDebounceSeconds is deliberately NOT coerced: SRS 8.3 lets a test /
	// benchmark run compress the return-to-online window to 0, and 0 is also a
	// legitimate operator choice ("return to online on the first good sample").
	// The production default comes from ONGRID_MECHOPS_STATE_DEBOUNCE_SECONDS
	// (internal/pkg/config defaults it to 120), so removing the coercion here
	// does not change shipped behaviour — it only removes the silent override
	// that made the injection point unreachable (#12).
	if cfg.HistoryRetentionDays <= 0 {
		cfg.HistoryRetentionDays = StatusHistoryRetentionDefaultDays
	}
	if cfg.StormWindowSeconds <= 0 {
		cfg.StormWindowSeconds = 60
	}
	if cfg.StormMaxPerWindow <= 0 {
		cfg.StormMaxPerWindow = 50
	}
	if cfg.MaxTargetsPerEdge <= 0 {
		cfg.MaxTargetsPerEdge = 250
	}
	if cfg.WorkerConcurrency <= 0 {
		cfg.WorkerConcurrency = 4
	}
	if cfg.ImpactMaxDepth <= 0 {
		cfg.ImpactMaxDepth = 6
	}
	if cfg.MaxSiteFilterIDs <= 0 {
		cfg.MaxSiteFilterIDs = defaultMaxSiteFilterIDs
	}
	projectionTick := opts.Tuning.ProjectionTick
	if projectionTick <= 0 {
		projectionTick = 2 * time.Second
	}
	escalationTick := opts.Tuning.EscalationTick
	if escalationTick <= 0 {
		escalationTick = time.Minute
	}
	orderSLATick := opts.Tuning.OrderSLATick
	if orderSLATick <= 0 {
		orderSLATick = time.Minute
	}
	inspectionTick := opts.Tuning.InspectionTick
	if inspectionTick <= 0 {
		inspectionTick = 30 * time.Second
	}
	opsTTL := opts.Tuning.OpsSettingsTTL
	if opsTTL <= 0 {
		opsTTL = DefaultOpsSettingsTTL
	}
	// FR-703：生产的 *store.Repo 同时实现 FaRepo 与 SAMonthlyRepo，但 bootstrap
	// 只把同一个 repo 交给 FA（一行都不改）—— 这里做一次类型断言自动接上。
	// 测试里的 FA 替身若没实现关账端口，SAMonthly 保持 nil → 关账端点 501。
	if opts.SAMonthly == nil {
		if sm, ok := opts.FA.(SAMonthlyRepo); ok {
			opts.SAMonthly = sm
		}
	}
	// FR-109：同一个 *store.Repo 同时实现 ResourceRepo 与 CodeRequestRepo，
	// 漏写装配时这里自动接上（同 FR-703 的 SAMonthly）。测试里的资源替身只嵌
	// ResourceRepo 接口、没有 CodeRequestRepo 的方法，断言不成立 → 保持 nil
	// → 编码申请端点 501 not-wired（而不是空列表）。
	if opts.CodeRequests == nil {
		if cr, ok := opts.Resources.(CodeRequestRepo); ok {
			opts.CodeRequests = cr
		}
	}
	s := &Service{cfg: cfg, dep: opts, log: opts.Log.With(slog.String("comp", "mechops")), projectionTick: projectionTick, escalationTick: escalationTick, orderSLATick: orderSLATick, inspectionTick: inspectionTick, opsTTL: opsTTL, eval: newEvaluatorState(), quality: newQualityMeter(), collectHealth: newCollectHealthMeter()}
	// T-20：没有外部注入时把噪声预算接到自身实现上。T-19 的「连续 7 天超
	// 预算自动降级」依赖这个端口，不接的话那条规则永远不会触发。
	if s.dep.NoiseBudget == nil && s.dep.Alerts != nil {
		s.dep.NoiseBudget = budgetExceededAdapter{svc: s}
	}
	// T-21：同理把误报率接到自身实现上。不接的话 governance_uc.go 的裁决
	// 永远是 no_false_positive_data —— 所有规则卡在影子期，T-19 的准入闸门
	// 永远打不开。装配条件只看 Labels（不要求 Alerts）：误报率只读标注表，
	// 与告警读模型无关，这样只装标注的测试也能走通那条链路。
	if s.dep.FalsePositive == nil && s.dep.Labels != nil {
		s.dep.FalsePositive = falsePositiveAdapter{svc: s}
	}
	return s
}

// Config exposes the resolved startup config (read-only).
func (s *Service) Config() Config { return s.cfg }

// ProjectionTick returns the shadow-table projection period.
func (s *Service) ProjectionTick() time.Duration { return s.projectionTick }

// EscalationTick returns the FR-405 timeout scan period.
func (s *Service) EscalationTick() time.Duration { return s.escalationTick }

// OrderSLATick returns the T-30 work-order SLA scan period.
func (s *Service) OrderSLATick() time.Duration { return s.orderSLATick }

// InspectionTick returns the T-34 inspection loop period.
func (s *Service) InspectionTick() time.Duration { return s.inspectionTick }

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// domFilter returns the dom list to push down, plus a flag telling the data
// layer whether filtering applies at all.
func domFilter(sc Scope) ([]string, bool) {
	if sc.AllDomains() {
		return nil, false
	}
	if len(sc.Domains) == 0 {
		return []string{""}, true // fail-closed: match nothing
	}
	return sc.Domains, true
}

func domAllowed(sc Scope, dom string) bool {
	if sc.AllDomains() {
		return true
	}
	for _, d := range sc.Domains {
		if d == dom {
			return true
		}
	}
	return false
}

// requireDomain rejects cross-section access with mechops.forbidden semantics.
//
// T-51 §4.3：返回值改成 *DenyError（Code=out_of_center，Center=目标中心，
// Business=调用方事后用 withBusiness 补）。这样两件事同时成立：
//
//	① 100+ 个既有调用点零改动 —— DenyError 实现了 errs 哨兵语义，
//	   `errors.Is(err, errs.ErrForbidden)` 与 mapError 的判定一个字节都没变；
//	② 跨中心这次越界立刻带上了 deny_code 与中心，audit_logs 里能按中心数出来。
//
// 为什么错误文案也必须逐字节相同：`errorBody.Error` 就是 err.Error()，改一个
// 字符就等于改响应契约（前端有几处按文案匹配兜底提示）。
func requireDomain(sc Scope, dom string) error {
	if domAllowed(sc, dom) {
		return nil
	}
	return newDeny(DenyOutOfCenter, "", dom, "", "")
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errs.ErrInvalid, fmt.Sprintf(format, args...))
}

// requireSymptomWrite 是 T-18 正式版 worker 的装配断言。
//
// 端口没接上时报 not-wired 而不是挂一个空转的循环：后者会让"症状数一直是 0"
// 看起来像"没有需要聚合的告警"。注意它**不**看 Config.SymptomWrite ——
// 开关关掉时 loop 仍然要跑（Pass B/C 必须继续收敛既有症状），只是 Pass A
// 不写库（见 symptom_loop.go）。
func (s *Service) requireSymptomWrite() error {
	if s.dep.Symptoms == nil {
		return fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errs.ErrConflict, fmt.Sprintf(format, args...))
}

func notFound(what string) error {
	return fmt.Errorf("%w: %s", errs.ErrNotFound, what)
}

func jsonOrEmpty(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "{}"
	}
	return raw
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func parseJSONObject(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func intPtr(v int) *int { return &v }

func strPtr(v string) *string { return &v }

func uint64Ptr(v uint64) *uint64 { return &v }

func timePtr(v time.Time) *time.Time { return &v }

// ---------------------------------------------------------------------------
// T-52：运行开关的热更新（FR-904）
//
// ## 为什么是"带 TTL 的进程内快照"，不是"每次读 DB"，也不是"启动时读一次"
//
// 三个方案各自的失败方式：
//
//	每次读 DB     告警分发的每个 incident 都要打一次 system_settings。这条路
//	             是样本热路径（evaluator → notifyIncident），一次 DB 往返会
//	             把告警投递的 p99 直接绑在 settings 表上。否决。
//	启动时读一次  运维改开关必须重启 manager。验收原文是"30s 生效"，否决。
//	TTL 快照      最多落后 TTL。TTL = 30s 就是验收值本身：改完之后**任何**
//	             一条样本最多在 30s 后按新值走。
//
// ## 与 T-30 成本费率的边界（**最容易搞混的一处**）
//
// 成本费率是 write-once 快照（`labor_rate_cent` 等四列抄在工单行上），所以它
// 走的**不是**这里，而是 order_cost_uc.go 里的直接 Settings 读 + 抄快照。
// 那条路径一旦改成热更新，"半年后复算历史单"就会得出与当时不同的数字，而且
// 快照已经被覆写、无法回滚。**不要把 retention / 开关塞进那条路径。**
//
// 反过来：保留期如果做成快照，改了不生效 —— 运维把 180 天改成 90 天，看到的
// 是"改了没用"，于是去改环境变量重启。这正是本任务要消灭的动作。
// ---------------------------------------------------------------------------

// DefaultOpsSettingsTTL is the hard ceiling on how stale a runtime switch may
// be. It is 30s because that is the acceptance criterion of T-52 ("功能开关
// 30s 生效") — not a tuning guess. Lowering it only costs settings lookups;
// raising it breaks the acceptance.
const DefaultOpsSettingsTTL = 30 * time.Second

// OpsSettings 是一次快照读的结果。它是**值类型**：拿到手之后不会再被后台
// 刷新改掉，调用方在一次决策里看到的是同一份配置（不会出现"读到一半开关变了"
// 把一次投递判成两种结果）。
type OpsSettings struct {
	// NotificationsEnabled gates the whole notify chain (T-52).
	NotificationsEnabled bool
	// NotifyMinSeverity is the severity floor for notification ("" = no floor).
	NotifyMinSeverity string
	// Retention holds the three per-table retention periods (T-53).
	Retention RetentionPolicy
	// Sources maps a setting key to where its value came from:
	// "db" / "default" / "stale"（读失败，沿用上一份快照）。
	Sources map[string]string
	// Degraded is true when at least one key could not be read. It is surfaced
	// on the Settings page so "改了不生效"的第一个问题（读不到库）能当场看到。
	Degraded bool
	// LoadedAt is when this snapshot was read from the store.
	LoadedAt time.Time
}

// opsSnapshot pairs a value with its load time.
type opsSnapshot struct {
	cfg OpsSettings
	at  time.Time
}

// OpsSettings returns the runtime switches, refreshing the snapshot when it is
// older than the TTL.
//
// Never returns an error: every caller is on a path that must keep working
// (alarm dispatch, the cleanup loop). A settings outage degrades to the last
// good snapshot, then to the code defaults, and says so in `Degraded`/`Sources`
// instead of failing the caller.
func (s *Service) OpsSettings(ctx context.Context) OpsSettings {
	now := time.Now()
	s.opsMu.Lock()
	if s.ops != nil && now.Sub(s.ops.at) < s.opsTTL {
		snap := *s.ops
		s.opsMu.Unlock()
		return copyOpsSettings(snap.cfg)
	}
	prev := OpsSettings{}
	if s.ops != nil {
		prev = copyOpsSettings(s.ops.cfg)
	}
	s.opsMu.Unlock()

	loaded := s.loadOpsSettings(ctx, prev)

	s.opsMu.Lock()
	s.ops = &opsSnapshot{cfg: loaded, at: now}
	s.opsMu.Unlock()
	return copyOpsSettings(loaded)
}

// InvalidateOpsSettings drops the cached snapshot so the next read goes to the
// store. The write path calls it after a successful save, which is what makes
// "保存后立刻生效" true instead of "保存后 30s 才生效".
func (s *Service) InvalidateOpsSettings() {
	s.opsMu.Lock()
	s.ops = nil
	s.opsMu.Unlock()
}

// copyOpsSettings deep-copies the Sources map so a caller cannot mutate the
// cached snapshot through the map it received.
func copyOpsSettings(in OpsSettings) OpsSettings {
	out := in
	if in.Sources != nil {
		out.Sources = make(map[string]string, len(in.Sources))
		for k, v := range in.Sources {
			out.Sources[k] = v
		}
	}
	return out
}

// loadOpsSettings reads every runtime switch once.
//
// Per-key failure policy: keep the previous value (the snapshot we are about to
// replace), mark it "stale", and set Degraded. Falling back to the **default**
// on a read error would silently flip a switch the operator explicitly set
// (e.g. re-enable notifications after they turned them off for an incident).
func (s *Service) loadOpsSettings(ctx context.Context, prev OpsSettings) OpsSettings {
	out := OpsSettings{
		NotificationsEnabled: DefaultNotificationsEnabled,
		NotifyMinSeverity:    "",
		Retention:            DefaultRetentionPolicy(),
		Sources:              map[string]string{},
		LoadedAt:             time.Now(),
	}
	if s.dep.Settings == nil {
		// Port not wired (tests / binaries without the settings module). Every
		// key reports "default" so the Settings page can say "no store" instead
		// of pretending the operator configured these values.
		out.Sources[setting.KeyMechopsNotificationsEnabled] = opsSourceDefault
		out.Sources[setting.KeyMechopsNotifyMinSeverity] = opsSourceDefault
		out.Sources[setting.KeyMechopsRetentionStatusHistoryDays] = opsSourceDefault
		out.Sources[setting.KeyMechopsRetentionFAStateHistoryDays] = opsSourceDefault
		out.Sources[setting.KeyMechopsRetentionAlertLabelsDays] = opsSourceDefault
		return out
	}

	// read returns (value, found, ok). ok=false means the row could not be read
	// at all (as opposed to "not configured"), and the caller then keeps prev.
	read := func(key string) (string, bool, bool) {
		v, found, err := s.dep.Settings.Get(ctx, setting.CategoryMechopsOps, key)
		if err != nil {
			out.Degraded = true
			s.log.Warn("mechops: ops setting read failed", "key", key, "err", err)
			return "", false, false
		}
		return v, found, true
	}

	// keep reports the fallback for one key after a failed read.
	keep := func(key string, prevVal string) string {
		out.Sources[key] = opsSourceStale
		return prevVal
	}

	// ① 通知总开关。未配置 = 开（合并前的行为就是"有渠道就发"）。
	if v, found, ok := read(setting.KeyMechopsNotificationsEnabled); !ok {
		out.NotificationsEnabled = prev.NotificationsEnabled
		_ = keep(setting.KeyMechopsNotificationsEnabled, "")
	} else if !found || strings.TrimSpace(v) == "" {
		out.NotificationsEnabled = DefaultNotificationsEnabled
		out.Sources[setting.KeyMechopsNotificationsEnabled] = opsSourceDefault
	} else if b, valid := parseOpsBool(v); valid {
		out.NotificationsEnabled = b
		out.Sources[setting.KeyMechopsNotificationsEnabled] = opsSourceDB
	} else {
		// 手改库写成了 "yes"/"on"：不是致命错误，但必须留痕并退回默认值。
		// 静默当成 true 会让"运维以为关掉了"变成一次半夜的电话。
		s.log.Warn("mechops: ops setting is not a bool, using default",
			"key", setting.KeyMechopsNotificationsEnabled, "value", v)
		out.NotificationsEnabled = DefaultNotificationsEnabled
		out.Sources[setting.KeyMechopsNotificationsEnabled] = opsSourceInvalid
	}

	// ② 通知级别下限。非法级别同样退回"不限"并留痕。
	if v, found, ok := read(setting.KeyMechopsNotifyMinSeverity); !ok {
		out.NotifyMinSeverity = prev.NotifyMinSeverity
		_ = keep(setting.KeyMechopsNotifyMinSeverity, "")
	} else if !found || strings.TrimSpace(v) == "" {
		out.NotifyMinSeverity = ""
		out.Sources[setting.KeyMechopsNotifyMinSeverity] = opsSourceDefault
	} else if sev, valid := normalizeSeverityFloor(v); valid {
		out.NotifyMinSeverity = sev
		out.Sources[setting.KeyMechopsNotifyMinSeverity] = opsSourceDB
	} else {
		s.log.Warn("mechops: notify_min_severity is not a known level, treating as unset",
			"value", v)
		out.NotifyMinSeverity = ""
		out.Sources[setting.KeyMechopsNotifyMinSeverity] = opsSourceInvalid
	}

	// ③ 三个保留期。`<= 0` 是**有意义的取值**（完全禁用清理，运维可能用外部
	// 归档代替），所以这里不能像别处那样"<=0 就退回默认值" —— 那会让
	// "禁用清理"这个动作在下一拍被悄悄改回启用。
	out.Retention.StatusHistoryDays = s.readRetentionDays(ctx, setting.KeyMechopsRetentionStatusHistoryDays,
		prev.Retention.StatusHistoryDays, s.cfg.HistoryRetentionDays, &out)
	out.Retention.FAStateHistoryDays = s.readRetentionDays(ctx, setting.KeyMechopsRetentionFAStateHistoryDays,
		prev.Retention.FAStateHistoryDays, DefaultRetentionPolicy().FAStateHistoryDays, &out)
	out.Retention.AlertLabelsDays = s.readRetentionDays(ctx, setting.KeyMechopsRetentionAlertLabelsDays,
		prev.Retention.AlertLabelsDays, DefaultRetentionPolicy().AlertLabelsDays, &out)
	return out
}

// readRetentionDays reads one retention key.
//
// `prev` is the value from the snapshot being replaced (used when the read
// fails); `fallback` is the code default (used when the row is absent).
func (s *Service) readRetentionDays(ctx context.Context, key string, prev, fallback int, out *OpsSettings) int {
	v, found, err := s.dep.Settings.Get(ctx, setting.CategoryMechopsOps, key)
	if err != nil {
		out.Degraded = true
		out.Sources[key] = opsSourceStale
		s.log.Warn("mechops: retention setting read failed", "key", key, "err", err)
		if prev != 0 {
			return prev
		}
		return fallback
	}
	if !found || strings.TrimSpace(v) == "" {
		out.Sources[key] = opsSourceDefault
		return fallback
	}
	n, valid := parseOpsInt(v)
	if !valid || n > maxRetentionDays {
		// 负数、非数字、以及"一万年"都按非法处理：非法值的后果是"清理永不停"
		// 或"永远不清理"，两者都不该因为一条手改的脏数据而发生。
		s.log.Warn("mechops: retention setting is out of range, using default",
			"key", key, "value", v)
		out.Sources[key] = opsSourceInvalid
		return fallback
	}
	out.Sources[key] = opsSourceDB
	return n
}

// Setting source markers surfaced on the Settings page.
const (
	opsSourceDB      = "db"
	opsSourceDefault = "default"
	opsSourceStale   = "stale"
	opsSourceInvalid = "invalid"
)

// maxRetentionDays bounds a retention period. 20 years: past the point where
// "keep forever" is expressed by 0 (disabled), and small enough that the
// cutoff computation cannot overflow a time.Time.
const maxRetentionDays = 365 * 20

// parseOpsBool accepts the forms the UI and a hand-edited row can produce.
//
// Unknown strings are reported as invalid rather than coerced: "yes"/"on" is a
// typo in this deployment's vocabulary, and a typo must leave a trace.
func parseOpsBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

// parseOpsInt parses a non-negative integer. Negative numbers are rejected
// here (never "accepted as 0") so the "0 = disabled" state stays explicit.
func parseOpsInt(raw string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, false
	}
	if n < 0 {
		return 0, false
	}
	return n, true
}
