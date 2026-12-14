package mechops

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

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
	// env: ONGRID_MECHOPS_SYMPTOM_WRITE；默认 **false**（发布顺序第 3 步：
	// 新代码先完全惰性上线，第 4 步才打开开关）。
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
}

// Options are all collaborators of the domain service.
type Options struct {
	Config    Config
	Types     ResourceTypeRepo
	Sites     SiteRepo
	Resources ResourceRepo
	Collect   CollectRepo
	Status    StatusRepo
	Alerts    AlertRepo
	Orders    OrderRepo
	Views     ViewRepo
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
	// Knowledge 是 T-44/T-45 知识库的消费方端口（T-31 定义契约）。
	//
	// **本期恒为 nil**：mechops_knowledge_* 表在 S3 才落地，此刻建表会破坏
	// "表数 27 不变"。nil 的语义是"未装配"，**不是故障** —— 因此 nil 时
	// retrieval_mode 走下一级，且 degraded **不记** knowledge_unavailable；
	// 只有"装配了但返回 error"才记（查不了 ≠ 没命中，两者必须可区分）。
	Knowledge RootCauseKnowledgePort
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
	Settings SettingsPort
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

	// spareMu guards lastSparePeriod (T-55). The monthly consumption worker is
	// single-instance via the advisory lock, but the field is read from the
	// log/metrics path too, so it gets the same treatment as the evaluator
	// bookkeeping above.
	spareMu         sync.Mutex
	lastSparePeriod string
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
		cfg.StatusEvalSeconds = 30
	}
	if cfg.RuleEvalSeconds <= 0 {
		cfg.RuleEvalSeconds = 10
	}
	if cfg.OfflineTimeoutSeconds <= 0 {
		cfg.OfflineTimeoutSeconds = 180
	}
	if cfg.DegradedFailures <= 0 {
		cfg.DegradedFailures = 3
	}
	// StateDebounceSeconds is deliberately NOT coerced: SRS 8.3 lets a test /
	// benchmark run compress the return-to-online window to 0, and 0 is also a
	// legitimate operator choice ("return to online on the first good sample").
	// The production default comes from ONGRID_MECHOPS_STATE_DEBOUNCE_SECONDS
	// (internal/pkg/config defaults it to 60), so removing the coercion here
	// does not change shipped behaviour — it only removes the silent override
	// that made the injection point unreachable (#12).
	if cfg.HistoryRetentionDays <= 0 {
		cfg.HistoryRetentionDays = 90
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
	s := &Service{cfg: cfg, dep: opts, log: opts.Log.With(slog.String("comp", "mechops")), projectionTick: projectionTick, escalationTick: escalationTick, orderSLATick: orderSLATick, inspectionTick: inspectionTick, eval: newEvaluatorState(), quality: newQualityMeter()}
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
