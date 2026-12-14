// Package setting holds the persistence entity for the system_settings
// key/value store. The table backs DB-driven runtime configuration that
// admins can edit through the UI without restarting the manager (e.g.
// LLM credentials, model, base URL).
//
// Scope: flat / single-tenant. When multi-tenancy lands the
// uniqueness should expand to (org_id, category, key); the current shape
// stays forward-compatible because Category lets us namespace by feature
// area (llm, notification, ...).
package setting

import "time"

// Setting is one (category, key) -> value row.
//
// Sensitive=true marks rows whose Value should never be returned in the
// clear by list endpoints; the service layer is responsible for masking
// before sending to the client.
type Setting struct {
	ID       uint64 `gorm:"primaryKey;autoIncrement"`
	Category string `gorm:"size:32;not null;uniqueIndex:idx_settings_cat_key,priority:1"`
	Key      string `gorm:"size:128;not null;uniqueIndex:idx_settings_cat_key,priority:2"`
	// MySQL 拒绝 TEXT 列的 DEFAULT 值；Go 零值已经是 ""，业务层 Set 总是
	// 显式写入，schema 不必声明默认。
	Value     string    `gorm:"type:text;not null"`
	Sensitive bool      `gorm:"not null;default:false"`
	UpdatedAt time.Time `gorm:"autoUpdateTime"`
	CreatedAt time.Time `gorm:"autoCreateTime"`
}

// TableName pins the table name so future package renames don't accidentally
// create a new schema.
func (Setting) TableName() string { return "system_settings" }

// Categories used today. Add to this list as new feature areas adopt
// DB-backed config.
const (
	CategoryLLM       = "llm"
	CategoryProm      = "prom"      // external Prometheus / VictoriaMetrics / Mimir / Thanos
	CategoryGrafana   = "grafana"   // external Grafana root URL + service-account token
	CategoryLoki      = "loki"      // external Loki / VictoriaLogs URL + auth
	CategoryTempo     = "tempo"     // external Tempo OTLP HTTP endpoint + auth
	CategoryWebSearch = "websearch" // built-in web_search skill: Tavily key + future provider knobs
	CategoryAgent     = "agent"     // AI agent behaviour toggles (write-action gate, …)
	CategoryPlatform  = "platform"  // platform-wide infrastructure behaviour toggles
	// CategoryMechopsCost 是机电运维的成本口径（T-30 / FR-406）。
	//
	// 为什么放在 system_settings 而不是 mechops 自己的表：这是**运维可改的运营
	// 参数**（不同路段的人工单价差一倍以上），不是领域主数据；而"改参数不发版"
	// 正是 system_settings 存在的理由。加类目不建表（mechops 表数 27 不变）。
	CategoryMechopsCost = "mechops_cost"
)

// Well-known keys under CategoryMechopsCost.
//
// **不 seed、不硬编码默认值**：编造一个人工单价会让全国所有路段用同一个错数
// 算成本，错的数字进报表、进绩效，半年后才在成本分析会上被发现，而且无法回滚
// （历史单已按错费率冻了快照）。缺配置的正确定义是"不算"，不是"按默认值算"。
//
// 金额一律**整数分**：全链路整数，避开 DECIMAL / float 的方言差异。
const (
	// KeyMechopsLaborRateCentPerHour 人工费率，单位**分/小时**（整数）。
	KeyMechopsLaborRateCentPerHour = "labor_rate_cent_per_hour"
	// KeyMechopsDowntimeLossCentPerMinute 停机损失费率，单位**分/分钟**。
	//
	// 与人工费率分开两个键：一个是人力的钱，一个是"设施停着不挣钱"的钱；
	// 混成一个会在"外委维修期间人工为 0 但停机损失很大"时算错。
	KeyMechopsDowntimeLossCentPerMinute = "downtime_loss_cent_per_minute"
)

// CategoryMechopsOps 是机电运维的**运行开关与数据保留期**（T-52 / T-53，
// FR-904 / FR-905）。
//
// ⚠️ 它与 CategoryMechopsCost 的**语义截然不同，两者不可混用** —— 这条边界是
// 本类目存在的全部理由，改代码前先读这一段：
//
//	mechops_cost（T-30 费率）  **write-once 快照**：工单首次写成本时把费率抄到
//	                          行上（`labor_rate_cent` 等四列），此后改配置
//	                          **不影响历史单**。理由：成本要"可复算"——半年后
//	                          回头看那张单，必须能用**当时的**费率重算出同一个
//	                          数字。费率热更新会让历史报表集体变形，而且无法
//	                          回滚（快照已被覆写）。所以那边**故意不**做热更新。
//
//	mechops_ops（本类目）      **热更新开关**：功能开关、通知开关、数据保留期
//	                          这类参数"改了就该立刻按新值跑"，不存在"历史快照"
//	                          的问题——保留期变短，下一轮清理就该按新值删。
//	                          读端带 30s TTL 的快照缓存（见 biz/mechops 的
//	                          opsSettingsTTL），不是每次读 DB，也绝不冻结在行上。
//
// 一句话：**要冻结的走 mechops_cost，要生效的走 mechops_ops。** 把某个保留期
// 塞进 mechops_cost 不会让它"更稳"，只会让它改了不生效。
const CategoryMechopsOps = "mechops_ops"

// Well-known keys under CategoryMechopsOps.
//
// 全部**不 seed**：未配置 = 用代码里的默认值（Default* 常量），而"未配置"与
// "显式配成默认值"在审计里必须可区分 —— 所以这里只放键名，不放默认值，
// 默认值只在 biz/mechops 里出现一次。
const (
	// KeyMechopsNotificationsEnabled 是**通知总开关**（"true" / "false"）。
	//
	// 未配置 = 开（保持合并前的行为：告警照常投递）。只有显式写 "false" 才
	// 停发，停发时 evaluator 仍会写 incident 与事件，只是不调通知链 ——
	// "不发消息"绝不等于"不产生告警"。
	KeyMechopsNotificationsEnabled = "notifications_enabled"
	// KeyMechopsNotifyMinSeverity 是**通知级别下限**（info / warning / critical）。
	//
	// 未配置 / 空串 = 不限（渠道自身还有 match_severity_min，两层是"与"关系）。
	// 它解决的是"凌晨三点被 warning 吵醒"这类投诉，而不是替代渠道配置。
	KeyMechopsNotifyMinSeverity = "notify_min_severity"
	// KeyMechopsRetentionFAStateHistoryDays 功能体状态流水保留天数（PRD 定 180）。
	//
	// 默认值**不在这里重复写**：它的唯一来源是 model/mechops 的
	// FaStateHistoryRetentionDays 常量（T-13 已用它算流水清理）。两处各写一个
	// 180 迟早会漂，而漂了之后"报表说保留 180 天、实际只留 90 天"没有任何
	// 测试会红。
	KeyMechopsRetentionFAStateHistoryDays = "retention_fa_state_history_days"
	// KeyMechopsRetentionAlertLabelsDays 告警标注保留天数（验收定 1 年）。
	KeyMechopsRetentionAlertLabelsDays = "retention_alert_labels_days"
	// KeyMechopsRetentionStatusHistoryDays 资源状态流水保留天数。
	//
	// 它替代 ONGRID_MECHOPS_HISTORY_RETENTION_DAYS（T-52 的"不新增环境变量"
	// 同样的理由）：运维改保留期不该发版重启。环境变量的值仍然是**首次启动
	// 的默认值**（未配置本键时用它），所以老部署的行为一个字节没变。
	KeyMechopsRetentionStatusHistoryDays = "retention_status_history_days"
)

const CategoryObservability = "observability"

// Well-known keys under CategoryObservability. The integration cards persist
// these values before an explicitly enabled test-environment applicator updates
// the matching ONGRID_* variables and recreates the selected built-in service.
const (
	KeyPrometheusRetentionTime = "prometheus_retention_time"
	KeyPrometheusRetentionSize = "prometheus_retention_size"
	KeyLokiRetentionPeriod     = "loki_retention_period"
	KeyTempoBlockRetention     = "tempo_block_retention"
)

// Well-known keys under CategoryPlatform.
const (
	// KeyNetworkDiscoveryEnabled controls whether the manager accepts passive
	// network-discovery reports from Edges. Unset defaults to enabled so a new
	// installation discovers candidates without an additional configuration step.
	KeyNetworkDiscoveryEnabled = "network_discovery_enabled"
	// KeyAutoAPMEnabled is a legacy setting, retained for API compatibility only.
	KeyAutoAPMEnabled = "auto_apm_enabled"
)

// Well-known keys under CategoryAgent.
const (
	// KeyAgentWriteEnabled gates whether the chat agent may use write/mutating
	// tools. Only "true" enables write tools; unset / any other value keeps the
	// agent read-only (only Class=="read" tools exposed to the LLM).
	KeyAgentWriteEnabled = "write_enabled"
	// KeyAgentCommandPolicyApprovalEnabled allows policy-denied host commands
	// to request human approval. Unset defaults to disabled.
	KeyAgentCommandPolicyApprovalEnabled = "command_policy_approval_enabled"
	KeyAgentToolResultStorageEnabled     = "tool_result_storage_enabled"
	// KeyAgentRuntimeVersion selects the runtime for new sessions only.
	KeyAgentRuntimeVersion = "runtime_version"
	// KeyAgentLLMTimeoutSeconds bounds assistant/workflow LLM requests and report
	// generation in seconds. The typed setting accessor owns its default and
	// range validation so callers cannot accidentally accept an unbounded value.
	KeyAgentLLMTimeoutSeconds = "llm_timeout_seconds"
	// KeyAgentOutputLocale controls the language used by headless Agent work
	// that has no browser locale, starting with automatic RCA investigations.
	// Empty/unset keeps the caller-specific fallback; supported values are
	// "zh" and "en".
	KeyAgentOutputLocale = "output_locale"
)

// (CategoryGit + KeyGitGitHubToken removed HTTPS git
// auth will return via the credential.helper-backed table in P3;
// SSH lives in ssh_identities. Any pre-existing `git.github_token`
// row in system_settings is now dead data — safe to leave or DELETE
// out-of-band; nothing reads it.)

// Well-known keys under CategoryLLM. The Resolver in pkg/llm reads exactly
// these names; keep the strings stable across releases.
//
// Per-provider keys carry api_key + base_url + JSON-encoded models list +
// default_model. The legacy openai_* triple is still honoured (the
// LLMSettingsResolver in biz/setting/llm.go falls back to the legacy
// openai_model field when openai_default_model is empty), so existing
// deployments survive migration cleanly.
//
// Naming pattern: <provider>_<field>. The provider id is the same one
// the SPA's model dropdown sends,
// keeping the wire shape symmetric with the catalog endpoint.
const (
	KeyOpenAIAPIKey  = "openai_api_key"
	KeyOpenAIModel   = "openai_model"
	KeyOpenAIBaseURL = "openai_base_url"

	KeyOpenAIModels       = "openai_models"        // JSON array of model slugs
	KeyOpenAIDefaultModel = "openai_default_model" // single slug

	KeyAnthropicAPIKey       = "anthropic_api_key" // sensitive
	KeyAnthropicBaseURL      = "anthropic_base_url"
	KeyAnthropicModels       = "anthropic_models"
	KeyAnthropicDefaultModel = "anthropic_default_model"

	KeyZhipuAPIKey       = "zhipu_api_key" // sensitive
	KeyZhipuBaseURL      = "zhipu_base_url"
	KeyZhipuModels       = "zhipu_models"
	KeyZhipuDefaultModel = "zhipu_default_model"

	KeyGeminiAPIKey       = "gemini_api_key" // sensitive
	KeyGeminiBaseURL      = "gemini_base_url"
	KeyGeminiModels       = "gemini_models"
	KeyGeminiDefaultModel = "gemini_default_model"

	KeyDeepSeekAPIKey       = "deepseek_api_key" // sensitive
	KeyDeepSeekBaseURL      = "deepseek_base_url"
	KeyDeepSeekModels       = "deepseek_models"
	KeyDeepSeekDefaultModel = "deepseek_default_model"

	KeyKimiAPIKey       = "kimi_api_key" // sensitive
	KeyKimiBaseURL      = "kimi_base_url"
	KeyKimiModels       = "kimi_models"
	KeyKimiDefaultModel = "kimi_default_model"

	KeyMiniMaxAPIKey       = "minimax_api_key" // sensitive
	KeyMiniMaxBaseURL      = "minimax_base_url"
	KeyMiniMaxModels       = "minimax_models"
	KeyMiniMaxDefaultModel = "minimax_default_model"

	KeyXiaomiAPIKey       = "xiaomi_api_key" // sensitive
	KeyXiaomiBaseURL      = "xiaomi_base_url"
	KeyXiaomiModels       = "xiaomi_models"
	KeyXiaomiDefaultModel = "xiaomi_default_model"

	// Custom = a generic OpenAI-compatible endpoint (Ollama / vLLM /
	// OpenRouter / LM Studio / Together / Groq / any self-hosted gateway).
	// Unlike the named providers it has no default endpoint, so base_url is
	// required — the resolver skips it until one is supplied.
	KeyCustomAPIKey       = "custom_api_key" // sensitive
	KeyCustomBaseURL      = "custom_base_url"
	KeyCustomTLSInsecure  = "custom_tls_insecure"
	KeyCustomModels       = "custom_models"
	KeyCustomDefaultModel = "custom_default_model"

	// KeyLLMDefaultProvider stores the cluster-wide default provider id.
	// Empty → first provider (alphabetical) is used.
	KeyLLMDefaultProvider = "default_provider"
)

// LLMProviderID enumerates the providers the multi-provider router
// understands. Keep the strings stable; they are the public wire ids.
const (
	LLMProviderOpenAI    = "openai"
	LLMProviderAnthropic = "anthropic"
	LLMProviderZhipu     = "zhipu"
	LLMProviderGemini    = "gemini"
	LLMProviderDeepSeek  = "deepseek"
	LLMProviderKimi      = "kimi"
	LLMProviderMiniMax   = "minimax"
	LLMProviderXiaomi    = "xiaomi"
	LLMProviderCustom    = "custom"
)

// Well-known keys under CategoryProm. Manager-side clients resolve these
// settings at request time so UI edits do not require a restart.
const (
	KeyPromQueryURL       = "query_url"
	KeyPromRemoteWriteURL = "remote_write_url"
	KeyPromBearerToken    = "bearer_token" // sensitive
	KeyPromBasicUser      = "basic_user"
	KeyPromBasicPassword  = "basic_password" // sensitive
	KeyPromTLSInsecure    = "tls_insecure"   // "true" / "false"
	KeyPromTLSCAPEM       = "tls_ca_pem"     // PEM text
)

// Well-known keys under CategoryGrafana. PR-2 wires these into a Grafana
// API client; today only RootURL drives the UI's "open in Grafana" links.
//
// SAToken is the bearer credential we mint at bootstrap for the embedded
// Grafana. APIKey is the operator-pasted equivalent for an external
// Grafana — semantically identical (both feed the Authorization: Bearer
// header), exposed as a separate UI field because customers who run their
// own Grafana usually don't have admin access to mint a fresh SA token,
// and pasting an existing API key is the path of least resistance.
//
// OrgID mirrors the per-browser observability store value into the
// backend so the dashboard-fetch proxy can default it without making the
// SPA pass it on every call.
const (
	KeyGrafanaRootURL     = "root_url"
	KeyGrafanaSAToken     = "sa_token" // sensitive — Grafana service-account token
	KeyGrafanaAPIKey      = "api_key"  // sensitive — alternative bearer for external Grafana
	KeyGrafanaOrgID       = "org_id"
	KeyGrafanaTLSInsecure = "tls_insecure"
)

// Well-known keys under CategoryLoki. The PluginConfigUC reads these on
// every FetchForEdge call so a UI edit takes effect on the edge's next
// reload (push or 60s safety-net poll). When the URL is empty the
// manager falls back to its env-seeded default (ONGRID_LOG_URL), which
// in built-in deployments points at the docker-internal loki:3100 (the
// edge then pushes to manager nginx /loki/api/v1/push, which proxies on).
const (
	KeyLokiURL           = "url" // e.g. https://loki.customer.com or http://loki:3100 (default)
	KeyLokiBasicUser     = "basic_user"
	KeyLokiBasicPassword = "basic_password" // sensitive
	KeyLokiTLSInsecure   = "tls_insecure"   // "true" / "false"
)

// Well-known keys under CategoryTempo. Mirrors CategoryLoki; URL is the
// OTLP HTTP push endpoint (e.g. https://tempo.customer.com/v1/traces).
const (
	KeyTempoURL           = "url"
	KeyTempoBasicUser     = "basic_user"
	KeyTempoBasicPassword = "basic_password" // sensitive
	KeyTempoTLSInsecure   = "tls_insecure"
)

// Well-known keys under CategoryWebSearch. Read by the manager-scoped
// `web_search` skill (internal/skill/builtin/web_search.go) every time
// the AI agent decides to look something up on the public web.
//
// Provider selection (KeyWebSearchProvider): which backend to dispatch to.
//
//   - "searxng" (default): self-hosted meta-search aggregator running in
//     ongrid's docker-compose alongside Loki/Tempo/Prom. Zero key,
//     zero quota; reachable at http://searxng:8080.
//   - "tavily": commercial search API with 1000 free calls/month;
//     requires KeyTavilyAPIKey.
//   - "brave": commercial search API with 2000 free calls/month;
//     requires KeyBraveAPIKey.
//
// Empty / unset provider falls through to "searxng" (the zero-config
// baseline). Tavily / Brave are opt-in via UI.
const (
	KeyWebSearchFallbackProvider = "fallback_provider"
	KeySearxngEngines            = "searxng_engines"
	KeyWebSearchRequestTimeout   = "request_timeout_seconds"
	KeyWebSearchTotalTimeout     = "total_timeout_seconds"
	KeyWebSearchProvider         = "provider"       // "searxng" | "tavily" | "brave"
	KeySearxngURL                = "searxng_url"    // e.g. http://searxng:8080 (default)
	KeyTavilyAPIKey              = "tavily_api_key" // sensitive — Tavily Search API key
	KeyBraveAPIKey               = "brave_api_key"  // sensitive — Brave Search API key
)

// WebSearch provider names, exported as constants so callers don't pass
// raw strings. Comparisons inside the skill are case-insensitive but the
// canonical wire form is lowercase.
const (
	ProviderSearxng = "searxng"
	ProviderTavily  = "tavily"
	ProviderBrave   = "brave"
)

// DefaultSearxngURL is the docker-internal URL the embedded SearXNG
// service answers on. Used as a fallback when the operator hasn't
// pointed at an external instance.
const DefaultSearxngURL = "http://searxng:8080"

// Note: server/setting/http.go's default-mask policy treats any *_api_key,
// *_secret, *_token, *_password suffix as sensitive — bearer_token /
// basic_password / sa_token all match automatically, no allowlist needed.
