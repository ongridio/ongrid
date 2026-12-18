// Package mechops implements the highway mechanical/electrical operations
// use cases: resource catalog, asset ledger, collection config, unified
// status machine, four-level alerting, diagnosis and work orders.
//
// Dependency direction is strictly server → service → biz → data → model.
// Cross-BC capabilities (IAM domains, Prom queries, notification delivery,
// edge config push, topology, skill actions) are consumer-defined Ports here
// and implemented by adapters wired in cmd/ongrid/bootstrap_mechops.go.
package mechops

import (
	"context"
	"strconv"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// Scope is the caller's data-level authorization context. Domains empty +
// IsSuperuser means "all domains" (superuser short-circuit); an empty
// non-superuser set means "nothing visible" (fail-closed).
type Scope struct {
	UserID      uint64
	UserName    string
	Domains     []string
	IsSuperuser bool

	// MechopsRoles maps centre → mechops role ("dom:7" → "mechops_section"),
	// resolved once per request from the casbin g rows (T-51 §2.2 / R-5).
	//
	// A user may hold a DIFFERENT role per centre (D-4): the same person can be
	// S in centre A and F in centre B, so "what is my role" is a map, not a
	// field. Missing key = no mechops role in that centre = nothing granted
	// there (fail-closed).
	//
	// An EMPTY map does NOT mean "no permissions": it means "only the single
	// Role value is known", and fieldDoms() then falls back to it. Reading an
	// empty map as "no role" would 403 the whole H5 field app and every off-mode
	// caller (see field_scope.go's 9.2 note).
	MechopsRoles map[string]string

	// RBACMode is the rollout stage this scope was resolved under ("off",
	// "shadow", "enforce"). Empty = resolve from the environment at decision
	// time; the service layer always fills it, so a decision made from a scope
	// that travelled (background job, cached) cannot silently use a newer stage.
	RBACMode string

	// Role is the caller's PLATFORM role (admin / org_admin / member / viewer,
	// or "mechops_field" for an H5 session built by FieldScopeFor).
	//
	// T-51 narrows its meaning to two uses, and nothing else:
	//   ① the off stage's legacy path (legacyMechopsRole(sc.Role) + the JWT
	//      platform role that casbin already knows about);
	//   ② IsFieldScope()'s single-value fallback (when MechopsRoles is empty).
	// It is NOT the key-level answer (that loop walks MechopsRoles) and NOT the
	// row-level predicate (that is fieldDoms()/RoleIn(dom)). Using it for either
	// is the bug this whole increment exists to remove.
	Role string
}

// AllDomains reports whether the scope bypasses dom filtering.
func (s Scope) AllDomains() bool { return s.IsSuperuser || len(s.Domains) == 0 && s.Role == "admin" }

// Page is the shared pagination envelope.
type Page struct {
	Page     int
	PageSize int
}

// Normalize clamps pagination into the supported 1..200 window.
func (p *Page) Normalize() {
	if p.Page <= 0 {
		p.Page = 1
	}
	if p.PageSize <= 0 {
		p.PageSize = 20
	}
	if p.PageSize > 200 {
		p.PageSize = 200
	}
}

// Offset is the SQL offset for the current page.
func (p Page) Offset() int { return (p.Page - 1) * p.PageSize }

// ---------------------------------------------------------------------------
// Repositories implemented by data/mechops/store
// ---------------------------------------------------------------------------

// ResourceTypeRepo owns mechops_resource_types and mechops_metric_defs.
type ResourceTypeRepo interface {
	CreateType(ctx context.Context, t *mechops.ResourceType) error
	UpdateType(ctx context.Context, t *mechops.ResourceType) error
	GetType(ctx context.Context, name string) (*mechops.ResourceType, error)
	ListTypes(ctx context.Context, p Page, category string, enabled *bool) ([]*mechops.ResourceType, int64, error)
	CreateMetricDef(ctx context.Context, m *mechops.MetricDef) error
	ListMetricDefs(ctx context.Context, p Page, resourceType string) ([]*mechops.MetricDef, int64, error)
	ListAlertLevels(ctx context.Context) ([]*mechops.AlertLevel, error)
}

// SiteRepo owns mechops_sites.
type SiteRepo interface {
	CreateSite(ctx context.Context, s *mechops.Site) error
	UpdateSite(ctx context.Context, s *mechops.Site) error
	DeleteSite(ctx context.Context, id uint64) error
	GetSite(ctx context.Context, id uint64) (*mechops.Site, error)
	// GetSiteByCode 按业务编码找点位（D-05：创建撞 uk_sites_code 时回带既有
	// 对象的 id/site_code，而不是把 MySQL 1062 原文甩给前端）。
	GetSiteByCode(ctx context.Context, code string) (*mechops.Site, error)
	ListSites(ctx context.Context, p Page, siteType, sectionCode string, parentID *uint64, domains []string) ([]*mechops.Site, int64, error)
	AllSites(ctx context.Context, domains []string) ([]*mechops.Site, error)
	// SiteParentIndex is the light projection of AllSites: id, parent_id and
	// site_code only. Subtree resolution needs nothing but the shape of the
	// tree, and the ledger's list endpoint resolves one on every poll while a
	// tunnel filter is active (GET /resources + usePoll 30s, per user), so
	// reading the full row — props_json is text, and the tree pages do not pay
	// this cost — is not acceptable there. AllSites stays as it is for SiteTree,
	// which renders every field.
	SiteParentIndex(ctx context.Context, domains []string) ([]SiteParentRow, error)
	CountSiteChildren(ctx context.Context, id uint64) (int64, error)
	// ListScreenSites is the big-screen 路网态势 projection: one row per site
	// that carries resources, ordered by section + route_seq, with the status
	// buckets the fallback schematic colours its nodes by (FR-802 / Q-14).
	// total is the number of matching sites before limit, so the SPA can say
	// "showing 120 of N" instead of silently dropping nodes.
	ListScreenSites(ctx context.Context, domains []string, sectionCode string, limit int) ([]ScreenSiteRow, int64, error)
}

// ScreenSiteRow is one site of the fallback schematic. route_seq / layout_x /
// layout_y are nullable in the ledger, so the projection keeps them pointers:
// a site without route_seq sorts last inside its section, and the SPA falls
// back to even spacing when no site has layout coordinates.
type ScreenSiteRow struct {
	SiteID      uint64
	SiteCode    string
	NameZh      string
	NameEn      string
	SiteType    string
	SectionCode string
	RouteSeq    *int
	LayoutX     *float64
	LayoutY     *float64
	Total       int
	Online      int
	Degraded    int
	Offline     int
	Unknown     int
	Maintenance int
}

// SiteParentRow is one row of SiteRepo.SiteParentIndex. Field names follow the
// column names so the store can scan straight into it without a second struct.
type SiteParentRow struct {
	ID       uint64
	ParentID *uint64
	SiteCode string
}

// ResourceRepo owns mechops_resources.
type ResourceRepo interface {
	CreateResource(ctx context.Context, r *mechops.Resource) error
	UpdateResource(ctx context.Context, r *mechops.Resource) error
	DeleteResource(ctx context.Context, id uint64) error
	GetResource(ctx context.Context, id uint64) (*mechops.Resource, error)
	GetResourceByCode(ctx context.Context, code string) (*mechops.Resource, error)
	ListResources(ctx context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error)
	CountResourcesBySite(ctx context.Context, siteID uint64) (int64, error)
	// ResourceCompleteness returns the total and per-field missing counts over
	// non-deleted resources in the caller's domains (R-09 completeness card).
	ResourceCompleteness(ctx context.Context, domains []string) (*ResourceCompleteness, error)
	SetResourceRetired(ctx context.Context, id uint64) error
	UpdateStatusSnapshot(ctx context.Context, resourceID uint64, status, reachability, health, availability string, seenAt *time.Time) error
	// SetLifecycleState writes mechops_resources.lifecycle_state only (FR-102).
	// It is a narrow update on purpose: a lifecycle move must never clobber
	// concurrent edits to the rest of the ledger row.
	SetLifecycleState(ctx context.Context, id uint64, state string) error
	// TouchScan 写扫码留痕（T-25）：把 last_scanned_by / last_scanned_at 更新为
	// 本次扫码。这是 T-56 可见性判定的**唯一写入口** —— field_scope 的
	// 「我扫过的设备」那一半全靠它，没有它，F 只能靠工单看到设备。
	//
	// userID 必须是 biz.FieldUserID(sc) 的十进制字符串，与读侧同一个函数：
	// 写侧存企微 userid、读侧比对用户 ID 会让 F 永远看不到自己扫的设备，
	// 而且不报错。
	TouchScan(ctx context.Context, resourceID uint64, userID string, at time.Time) error
	// FR-102 asset-change event log (append-only).
	CreateAssetChange(ctx context.Context, c *mechops.AssetChange) error
	UpdateAssetChange(ctx context.Context, c *mechops.AssetChange) error
	ListAssetChanges(ctx context.Context, p Page, resourceID uint64, changeType string) ([]*mechops.AssetChange, int64, error)
	// PRD-001 §2.3.1（裁决③）：discovery candidates 的三个端口方法
	// （ListCandidates / GetCandidate / MarkCandidatePromoted）与 `DiscoveryCandidate`
	// 读模型随「发现候选转台账」全链路一起删除 —— 说明书全文没有 discovery 概念。
	// 平台侧的网络发现（model.NetworkDiscoveryCandidate / device 域的用例与路由）
	// 一行没动。
}

// FieldVisibilityRepo is the one-row form of F's device visibility (T51-10).
//
// It lives in its own interface instead of on ResourceRepo for one reason: the
// **semantics must be the same predicate as the list**, and tying it to a named
// interface makes "which repo implements the single-row check" answerable by
// grep. The production repo (`data/mechops/store.Repo`) implements it with
// `biz.FieldVisibleResourceIDsClause` + `SELECT 1`, so list and detail cannot
// disagree about whether a device is inside the field scope.
//
//	设备可见 = 我名下工单的设备 ∪ 我扫过的设备
//
// A caller that does not implement it gets a loud 501 (not_wired) from
// biz.requireResourceVisible, never a silent pass: a missing port must not
// become an isolation hole.
type FieldVisibilityRepo interface {
	// FieldVisibleResourceID reports whether ONE resource is inside the field
	// scope of userID. userID is biz.FieldUserID(sc)'s decimal string — the
	// same spelling the write side stores.
	//
	// doms 是 T-51 P1-4 加的**中心维度**（与列表同一个第三个参数）：
	//
	//	nil        → 不限中心（AllDomains：超管 + F，行为与今天一致）
	//	非 nil     → 只在这些中心里判可见（**含空切片**：匹配不到任何行）
	//
	// 为什么单行判定也必须带中心：`last_scanned_by` 是**跨中心**的 —— 一个
	// 在 A 中心是 F 的人，如果曾在 C 中心扫过一台设备，单靠"我扫过"这一条
	// 就能打开 C 中心的设备卡。列表早就被 `dom IN Domains` 挡住了，单行却
	// 没挡住，那正是"列表看不到、详情能打开"的越权形态（P1-4 第一条验收）。
	//
	// 调用点已经把中心级判定放在前面（biz.requireResourceVisible 先判
	// domAllowed → out_of_center），所以这里的 doms 是**第二道**保险；
	// 写在同一句 SQL 里是为了让"两个入口同一个谓词"这条约束不靠纪律。
	FieldVisibleResourceID(ctx context.Context, resourceID uint64, userID string, doms []string) (bool, error)
}

// ContractRepo owns mechops_data_contracts (FR-101).
//
// A contract is addressed three ways: by id (CRUD), by code (operator-facing
// stable name) and by "which contract applies to this asset" — the third is
// EffectiveContract and it is what the collection gate uses.
type ContractRepo interface {
	CreateContract(ctx context.Context, c *mechops.DataContract) error
	UpdateContract(ctx context.Context, c *mechops.DataContract) error
	GetContract(ctx context.Context, id uint64) (*mechops.DataContract, error)
	GetContractByCode(ctx context.Context, code string) (*mechops.DataContract, error)
	ListContracts(ctx context.Context, q ContractQuery) ([]*mechops.DataContract, int64, error)
	// EffectiveContract returns the newest active contract for
	// (resourceType, vendor, model). A contract with an empty vendor/model is a
	// generic contract for the whole type and is preferred over nothing but
	// loses to an exact model match; no match → errs.ErrNotFound.
	EffectiveContract(ctx context.Context, resourceType, vendor, model string) (*mechops.DataContract, error)
}

// ContractQuery is the whitelisted filter set of GET /data-contracts.
type ContractQuery struct {
	Page
	ResourceType string
	Protocol     string
	Status       string
	Keyword      string
}

// FaRepo owns mechops_functional_assets / mechops_fa_members (FR-104).
// FAStateTransition 是一次状态推导要落库的全部内容。
type FAStateTransition struct {
	State       string
	StateReason string
	ComputedAt  time.Time
	// History 为 nil 表示本次没有状态变化：仍然要更新 computed_at（否则
	// "多久没算过"看不出来，子功能体的 unknown 超时会误判），但不写流水。
	History *mechops.FaStateHistory
}

type FaRepo interface {
	CreateFA(ctx context.Context, fa *mechops.FunctionalAsset) error
	UpdateFA(ctx context.Context, fa *mechops.FunctionalAsset) error
	DeleteFA(ctx context.Context, id uint64) error
	GetFA(ctx context.Context, id uint64) (*mechops.FunctionalAsset, error)
	GetFAByCode(ctx context.Context, code string) (*mechops.FunctionalAsset, error)
	ListFAs(ctx context.Context, q FaQuery) ([]*mechops.FunctionalAsset, int64, error)
	// CountFAStates returns state → count for the FAs matching q (D-10 big
	// screen "不可用 FA 数" KPI; same domain/section/site-subtree filters as
	// ListFAs, ignoring pagination).
	CountFAStates(ctx context.Context, q FaQuery) (map[string]int64, error)
	CountChildFAs(ctx context.Context, id uint64) (int64, error)

	AddMember(ctx context.Context, m *mechops.FaMember) error
	GetMember(ctx context.Context, faID, resourceID uint64) (*mechops.FaMember, error)
	DeleteMember(ctx context.Context, faID, resourceID uint64) error
	ListMembers(ctx context.Context, faID uint64) ([]*mechops.FaMember, error)
	// ListMembersByFAIDs is the batch form used by the screen (T-22). Calling
	// ListMembers per FA would be N+1 on a page that must answer in one round
	// trip — a tunnel alone can carry six FAs with dozens of members each.
	ListMembersByFAIDs(ctx context.Context, faIDs []uint64) ([]*mechops.FaMember, error)
	CountMembers(ctx context.Context, faID uint64) (int64, error)
	// FAsOfResource returns the functional assets one resource is a member of.
	// The 换机 flow uses it to copy the membership onto the replacement device.
	FAsOfResource(ctx context.Context, resourceID uint64) ([]uint64, error)

	// FaIDsOfResources 批量反查「资源 → 归属功能体」（T-18 写入侧回填）。
	//
	// 返回的 map 里**缺 key = 该资源不属于任何活跃功能体**，调用方据此写 NULL，
	// 不许猜。同一资源属于多个 FA 时取 MIN(fa_id)：确定性（与插入顺序、成员数、
	// 查询计划都无关）、可解释（id 最小 = 最早建模的那个 FA）。
	//
	// 过滤条件（f.enabled = 1 AND f.delete_marker = 0 AND m.delete_marker = 0）
	// 必须与 SymptomRepo.ScanShadow 的兜底派生表**逐字一致**，否则写侧回填数与
	// 报表归因数会对不上，排查时会先怀疑代码再怀疑数据，浪费两天。
	//
	// 为什么不做缓存：evaluator 10s 一拍、每拍最多一次批量查询（500 个
	// distinct resource 分一块），日上限 ≤8640 次索引 range scan；而 fa_id 是
	// 「写一次就固化在告警行上」的值，缓存陈旧会写错数据，且最常见的路径恰恰
	// 是"查不到"（设备还没建模进 FA），空结果缓存最容易被下一次 AddMember 推翻。
	// 引入缓存的触发条件写在 store/fa.go 的实现注释里。
	FaIDsOfResources(ctx context.Context, resourceIDs []uint64) (map[uint64]uint64, error)

	// ApplyFAStateTransition 原子地写流水并更新实体的当前状态（T-13）。
	//
	// 为什么必须是一个方法、一个事务：状态推导一拍里要做两件事——推进
	// functional_assets 的 state/state_reason/computed_at，以及（有变化时）追加
	// 一行流水。分开写会出现"流水说变了、实体没变"（或者反过来），而抖动抑制的
	// pending 已经在内存里推进，下一拍不会重试，这条功能体的状态就**永远补不回来**。
	ApplyFAStateTransition(ctx context.Context, faID uint64, t FAStateTransition) error
}

// LedgerRepo owns mechops_ledger_checks / mechops_ledger_check_items (FR-107).
//
// Sampling is computed in the use case (it needs the deterministic seed
// algorithm in one testable place); the repo only supplies the candidate rows
// and stores the result.
type LedgerRepo interface {
	// SamplingCandidates returns every asset eligible for sampling: not
	// deleted, not retired, inside the caller's domains. Ordered by id so the
	// use case's seeded shuffle is the only source of randomness.
	SamplingCandidates(ctx context.Context, domains []string) ([]SamplingCandidate, error)
	CreateCheck(ctx context.Context, c *mechops.LedgerCheck, items []*mechops.LedgerCheckItem) error
	GetCheck(ctx context.Context, id uint64) (*mechops.LedgerCheck, error)
	GetCheckByCode(ctx context.Context, code string) (*mechops.LedgerCheck, error)
	ListChecks(ctx context.Context, p Page, period, state string, domains []string) ([]*mechops.LedgerCheck, int64, error)
	ListItems(ctx context.Context, checkID uint64) ([]*mechops.LedgerCheckItem, error)
	GetItem(ctx context.Context, checkID, itemID uint64) (*mechops.LedgerCheckItem, error)
	UpdateItem(ctx context.Context, item *mechops.LedgerCheckItem) error
	// SubmitCheck is the lock: it refuses to rewrite a row that is already
	// submitted (the WHERE clause carries state='draft'), so two concurrent
	// submits cannot both "win".
	SubmitCheck(ctx context.Context, c *mechops.LedgerCheck) error
	// CountItemsByResult returns (result → count) for one check; the accuracy
	// denominator is derived from it (correct + wrong, pending excluded).
	CountItemsByResult(ctx context.Context, checkID uint64) (map[string]int64, error)
	// CountItemsInDomains counts a check's items whose resource sits inside the
	// given domains — one query instead of a per-item lookup.
	CountItemsInDomains(ctx context.Context, checkID uint64, domains []string) (int64, error)
	// DeleteCheck soft-deletes one draft check and its items (R-09 cleanup).
	// The caller must verify state == draft first.
	DeleteCheck(ctx context.Context, id uint64) error
}

// SamplingCandidate is the slim projection the sampler needs. It carries the
// stratum keys (resource_type × section_code) and nothing else heavy.
type SamplingCandidate struct {
	ResourceID   uint64
	ResourceCode string
	ResourceType string
	SectionCode  string
	SiteCode     string
	Dom          string
}

// LedgerQuery is the whitelisted filter set of GET /ledger-checks.
type LedgerQuery struct {
	Page
	Domains []string
	Period  string
	State   string
}

// FaQuery is the whitelisted filter set of GET /fa.
type FaQuery struct {
	Page
	Domains []string
	// SiteIDs is the resolved form of a site_code filter (same subtree rule as
	// the ledger: a tunnel returns the FAs mounted on its stakes/lanes).
	SiteIDs     []uint64
	SiteCode    string
	SectionCode string
	FaType      string
	Pattern     string
	State       string
	Keyword     string
	Level       int
	ParentFaID  *uint64
	Enabled     *bool
}

// ResourceQuery is the whitelisted filter set of GET /resources.
type ResourceQuery struct {
	Page
	Domains []string
	// FieldUserID 非空时只返回"我名下工单的设备 ∪ 我扫过的设备"（F 的行级隔离，
	// 见 field_scope.go）。空串 = 不加谓词，其它角色的行为一个字不变。
	FieldUserID string
	// FieldDoms 是 Domains 里"我是 F"的那些中心（T-51 / D-4）。
	//
	// 空 = 不做行级隔离（非 F、无角色，或"全部中心都是 F"的单值形态 ——
	// 后者走 FieldUserID 的旧单谓词，好让 SQL 与今天逐字节相同）。
	// 非空且 Domains 另有非 F 中心时，store 拼复合谓词：
	//	(dom IN (非F) OR (dom IN (FieldDoms) AND <隔离谓词>))
	FieldDoms    []string
	ResourceType string
	Subtype      string
	Status       string
	// LifecycleState filters on the FR-102 six-state ledger lifecycle
	// (planning / purchased / installed / in_service / maintenance / retired).
	// It is a different axis from Status (the runtime reachability state): an
	// in_service asset can be offline, and a retired asset keeps its old
	// status row until the retire side effects land.
	LifecycleState string
	// SiteCode is the caller-facing filter: a site code from GET /sites/tree.
	// It means "this site and everything under it" — tunnel devices hang off
	// the stakes / lanes / cabinets inside the tunnel, not off the tunnel row —
	// so the use case resolves it into SiteIDs before the query reaches a repo.
	SiteCode string
	// SiteIDs is the resolved form of SiteCode: the site itself plus every
	// descendant. Repos filter `site_id IN (...)`. Leave it empty and set
	// SiteCode instead when constructing a query by hand; the repo falls back
	// to an exact site_code match for that case.
	SiteIDs     []uint64
	SectionCode string
	Keyword     string
	// IDs narrows the query to an explicit set. T-17 uses it to resolve
	// section/type for the resources a collect target points at, without
	// paging the whole ledger.
	IDs    []uint64
	SortBy string
	Order  string
	// ---- v1.1 operational filters (all optional) ----
	//
	// CollectState filters by collection binding: "bound" (has a live target),
	// "unbound" (no target), "failed" (bound to a target whose state is failed),
	// "running" / "stopped" (target state).
	CollectState string
	// InFA true → member of at least one functional asset; false → not a member.
	InFA *bool
	// HasOpenOrder → at least one non-closed, non-cancelled work order on it.
	HasOpenOrder bool
	// HasOpenAlert → at least one non-resolved alert scope row pointing at it.
	HasOpenAlert bool
	// WarrantyExpired → warranty_until is set and earlier than now.
	WarrantyExpired bool
	// Missing filters assets where the named field is empty; the key set is a
	// whitelist in the store layer (unknown keys are ignored, never SQL).
	Missing string
	// IncludeRetired 关掉"默认在役"口径（r44 / P1-02 / D-r44-2）。
	//
	// 默认（false）= **在役**：`collect_state` 的五个取值与 `in_fa=0` 都只数
	// 非退役设备。健康条的算式 `采集中 + 采集失败 + 已停用 + 未纳采 + 退役 = total`
	// 只有在"默认在役"下才恒成立 —— 退役设备本该由「生命周期 = 已退役」这一维
	// 单独回答，混进纳采口径会让四个数字与 total 对不上。
	//
	// true = 把退役设备也算进来（`?include_retired=1`）。**仅内部/运维用**：
	// 台账 UI 不暴露这个开关，它只服务"对账 / 导出全量"这类离线动作。`in_fa=1`
	// 不受影响（永远含退役成员，见 D-r44-3：P1-03 的 COUNT=0 断言要靠它看见问题）。
	IncludeRetired bool
}

// ResourceCompleteness is the ledger field-completeness roll-up (R-09).
type ResourceCompleteness struct {
	Total   int64            `json:"total"`
	Missing map[string]int64 `json:"missing"`
}

// ResourceOpsSummary is the ledger health-bar roll-up (r44 / P1-02 / D-7).
//
// 它取代的是前端原来并发发出的 3 个 `page_size=1` 请求 —— 那 3 个请求天然
// 不同时点（r43 上健康条显示 24、直接查 API 是 21 就是这么来的）。这里的 12 个
// 数字出自**同一条 SQL 的同一次快照**，并且与列表用同一套谓词（store 侧的
// `resourceFilters`），因此不可能漂。
//
// 恒等式（store 层单测钉住）：
//
//	collecting + collect_failed + collect_stopped + collect_unbound + retired == total
//	collect_bound == collecting + collect_failed + collect_stopped
//
// `retired_bound` 是当前数据的性质（退役时采集目标已被停用）而**不是**不变量：
// 非 0 时前端要显式多渲染一段「已停用退役 N」。
//
// 与既有口径的分工（不重复造口径）：
//
//	`/resources?collect_state=…`  同一个谓词，逐条等价（含"默认在役"）
//	`/resources/completeness`     不合并：那算的是 12 个字段的缺失数（数据完整度）
//	`/status/overview`            不合并：那读 mechops_status_current 派生表
//	                              （在线/离线分布），本结构读 mechops_resources
//	                              （纳采与归属）。健康条只用后者，避免"状态分布
//	                              刷新了、纳采数字没刷新"的错位。
type ResourceOpsSummary struct {
	Total           int64 `json:"total"`
	Retired         int64 `json:"retired"`
	RetiredBound    int64 `json:"retired_bound"`
	Collecting      int64 `json:"collecting"`
	CollectFailed   int64 `json:"collect_failed"`
	CollectStopped  int64 `json:"collect_stopped"`
	CollectBound    int64 `json:"collect_bound"`
	CollectUnbound  int64 `json:"collect_unbound"`
	NotInFA         int64 `json:"not_in_fa"`
	HasOpenOrder    int64 `json:"has_open_order"`
	HasOpenAlert    int64 `json:"has_open_alert"`
	WarrantyExpired int64 `json:"warranty_expired"`
}

// ResourceOpsSummaryRepo is the health-bar aggregate (r44 / A1).
//
// 为什么单独一个接口而不是往 ResourceRepo 上加方法：`ResourceRepo` 已被 8 个
// 测试替身实现（inspection / p1_centre / qa_h5 / quality_uc / root_cause_uc /
// tier_uc / p1_centre_routes / routes_h5_spec62），加方法 = 8 处编译失败。
// 独立接口 + **响亮的 501**（不是静默通过）是 FieldVisibilityRepo 的既有先例：
// 端口没装好必须让调用方看见，而不是收到一份全 0 的健康条。
//
// 它只吃**作用域**（`Domains` / `FieldUserID` / `FieldDoms`，由
// applyResourceScope 下推），**不吃** q 里的纵向筛选：健康条回答的是"我这个域
// 里一共多少台"，带上类型/点位筛选会让 `13+21+122+5=161` 这条算式当场失效。
type ResourceOpsSummaryRepo interface {
	ResourceOpsSummary(ctx context.Context, q ResourceQuery) (*ResourceOpsSummary, error)
}

// LedgerItemStatsRepo is the batch form of LedgerRepo.CountItemsByResult
// (r44 / P1-05 / A10).
//
// 抽检列表一次要 20 张单的判定率：逐条 COUNT 是 20 次往返。独立接口 + 没实现
// 就**回落**到逐条路径，是 `CollectRepo.TargetsByResourceIDs` 的既有先例 ——
// 列表补判定率是展示增强，不该让老替身编译失败、也不该让列表 501。
type LedgerItemStatsRepo interface {
	CountItemsByResultFor(ctx context.Context, checkIDs []uint64) (map[uint64]map[string]int64, error)
}

// CollectRepo owns mechops_collect_profiles / mechops_collect_targets.
type CollectRepo interface {
	CreateProfile(ctx context.Context, p *mechops.CollectProfile) error
	UpdateProfile(ctx context.Context, p *mechops.CollectProfile) error
	DeleteProfile(ctx context.Context, id uint64) error
	GetProfile(ctx context.Context, id uint64) (*mechops.CollectProfile, error)
	ListProfiles(ctx context.Context, p Page, resourceType, protocol string) ([]*mechops.CollectProfile, int64, error)
	CreateTarget(ctx context.Context, t *mechops.CollectTarget) error
	DeleteTarget(ctx context.Context, id uint64) error
	// UpdateTargetEnabled toggles the enabled flag without deleting the row
	// (P2-4: 停用保留历史与 generation).
	UpdateTargetEnabled(ctx context.Context, id uint64, enabled bool) error
	GetTarget(ctx context.Context, id uint64) (*mechops.CollectTarget, error)
	// fieldUserID 非空时只返回"我名下工单的设备 ∪ 我扫过的设备"上的采集目标
	// （F 的行级隔离：F 在 T-51 拿到了 collect:list，见 FieldScopedResourceIDsSubquery）。
	// 空串 = 不加谓词 —— 非 F 的 SQL 与改动前逐字节相同。
	ListTargets(ctx context.Context, p Page, edgeID *uint64, state string, profileID *uint64, fieldUserID string) ([]*mechops.CollectTarget, int64, error)
	TargetsByEdge(ctx context.Context, edgeID uint64) ([]*mechops.CollectTarget, error)
	// TargetsByResource returns every live target of one resource across edges
	// (P2-4 pointer reconciliation).
	TargetsByResource(ctx context.Context, resourceID uint64) ([]*mechops.CollectTarget, error)
	MarkDispatched(ctx context.Context, edgeID uint64, generation int64) error
	// UpdateTargetTier writes the derived tier + interval into the target's
	// spec_override_json (T-15). It is a narrow column update: a tier pass must
	// not clobber the rest of the target row, and it must never insert rows —
	// "重复下发 generation+1 不新增行" depends on targets staying put.
	UpdateTargetTier(ctx context.Context, targetID uint64, tier string, intervalSeconds int) error
	ApplyTargetHealth(ctx context.Context, edgeID uint64, health []TargetHealth) error
}

// TargetHealth mirrors plugins.TargetHealth without importing the edge BC.
type TargetHealth struct {
	ID            string    `json:"id"`
	Name          string    `json:"name,omitempty"`
	Kind          string    `json:"kind,omitempty"`
	State         string    `json:"state"`
	LastError     string    `json:"last_error,omitempty"`
	Samples       int       `json:"samples,omitempty"`
	LastSuccessAt time.Time `json:"last_success_at,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
	// FailureReason is the normalized four-value code (T-17) written next to
	// the raw LastError. Empty means "this round did not fail".
	FailureReason string `json:"-"`
}

// QualitySnapshotRow is one (section_code, resource_type) bucket of FR-206.
//
// 四值计数器来自 status_current.reason_code，互斥：一个资源只可能处于其中
// 之一（或四个都为 0）。不在这里做加总，让调用方看得见原始分布。
type QualitySnapshotRow struct {
	SectionCode  string
	ResourceType string

	Resources    int
	Degraded     int
	Offline      int
	UnknownCount int
	// 注意：这里曾经有四个 Reason* 计数（按 status_current.reason_code 分桶）。
	// 那两个词表永不相交，计数恒为 0（B5-Q2）。失败原因现在由
	// CollectQuality 从 collect_targets 按**资源**归约（产品裁定 v1.2 §11.1.5.1），
	// 因此结构体里不再有它们 —— 免得有人又把它接回报表。
}

// StatusRepo owns the three status tables.
type StatusRepo interface {
	GetCurrent(ctx context.Context, resourceID uint64) (*mechops.StatusCurrent, error)
	// fieldUserID 非空时只返回"我名下工单的设备 ∪ 我扫过的设备"上的快照
	// （F 的行级隔离：T-51 把 status:list 授给 F，见 FieldScopedResourceIDsSubquery）。
	// 空串 = 不加谓词 —— 非 F 的 SQL 与改动前逐字节相同。
	ListCurrent(ctx context.Context, p Page, domains []string, status, sectionCode, resourceType, subtype, fieldUserID string) ([]*mechops.StatusCurrent, int64, error)
	UpsertCurrent(ctx context.Context, sc *mechops.StatusCurrent, expectedGeneration int64) (bool, error)
	AppendHistory(ctx context.Context, h *mechops.StatusHistory) error
	// ApplyManualStatus 把"当前快照 CAS 写 + 一行流水"放进**同一笔事务**
	// （D-01）。两个动作描述同一件事，只写一半会留下"流水说有、当前说没有"
	// 的历史 —— 47 验收的 10 行脏流水就是这么来的。history 为 nil 表示这次
	// 手工置状态没改变状态值（prev.Status == 目标状态），只需写快照。
	// 返回 false = CAS 没抢到，整笔回滚（含流水）。
	ApplyManualStatus(ctx context.Context, next *mechops.StatusCurrent, expectedGeneration int64, history *mechops.StatusHistory) (bool, error)
	// fieldUserID 同上：非空时只返回可见设备上的状态变迁（resourceID == 0 的
	// "全量历史"读面必须收窄，否则列表被隔离而历史没有）。
	ListHistory(ctx context.Context, p Page, resourceID uint64, from, to *time.Time, fieldUserID string) ([]*mechops.StatusHistory, int64, error)
	ReplaceSummary(ctx context.Context, rows []*mechops.StatusSummary) error
	ListSummary(ctx context.Context, domains []string, sectionCode string) ([]*mechops.StatusSummary, error)
	// ListSummaryForSites is the big-screen KPI aggregation when a site_code
	// filter is active (D-10). The rollup table is keyed by section only, so a
	// site subtree has to be counted from resources ⨝ status_current directly.
	ListSummaryForSites(ctx context.Context, domains []string, sectionCode string, siteIDs []uint64) ([]*mechops.StatusSummary, error)
	SummaryComputedAt(ctx context.Context) (time.Time, error)
	// PruneHistory deletes at most `limit` rows older than `before` and
	// returns how many it removed. Implementations MUST honour the cap — the
	// cleanup loop relies on it for batching (SRS 8.1 #67).
	PruneHistory(ctx context.Context, before time.Time, limit int) (int64, error)
	ListStaleCurrent(ctx context.Context, olderThan time.Time, limit int) ([]*mechops.StatusCurrent, error)
	Availability(ctx context.Context, q AvailabilityQuery) ([]mechops.AvailabilityPoint, error)
	// QualitySnapshot aggregates the current snapshot by (section_code,
	// resource_type) for FR-206. Empty filters mean "all".
	QualitySnapshot(ctx context.Context, sectionCode, resourceType string) ([]QualitySnapshotRow, error)
}

// AvailabilityQuery is the filter set of GET /availability.
type AvailabilityQuery struct {
	Domains     []string
	From        time.Time
	To          time.Time
	Granularity string // day | week | month
	GroupBy     string // section | type | vendor
	SectionCode string
}

// AlertRepo owns rule templates, the alert-scope shadow table and the
// read/write paths onto the existing alert_* tables.
type AlertRepo interface {
	// rule templates
	CreateRuleTemplate(ctx context.Context, t *mechops.RuleTemplate) error
	UpdateRuleTemplate(ctx context.Context, t *mechops.RuleTemplate) error
	GetRuleTemplate(ctx context.Context, id uint64) (*mechops.RuleTemplate, error)
	ListRuleTemplates(ctx context.Context, p Page, resourceType, levelCode string) ([]*mechops.RuleTemplate, int64, error)
	EnabledRuleTemplates(ctx context.Context) ([]*mechops.RuleTemplate, error)
	DeleteRuleTemplate(ctx context.Context, id uint64) error
	// alert_rules mirror (existing table, enabled=false rows)
	UpsertMirrorRule(ctx context.Context, ruleKey string, c *mechops.CompiledRule) (uint64, error)
	DisableMirrorRule(ctx context.Context, ruleID uint64) error
	// alert_incidents / alert_events / alert_silences
	UpsertIncidents(ctx context.Context, batch []*IncidentUpsert) ([]*IncidentWrite, error)
	ActiveIncidentsByPrefix(ctx context.Context) ([]*IncidentRow, error)
	GetIncident(ctx context.Context, id uint64) (*IncidentRow, error)
	ListIncidents(ctx context.Context, q IncidentQuery) ([]*IncidentRow, int64, error)
	// ListUnackedIncidents returns mechops incidents that are still open and
	// were never acknowledged, oldest first. The escalation scan feeds it a
	// cutoff so the query stays on idx_incident_status instead of scanning
	// every open incident every tick (FR-405 / HLD 5.1.10.2).
	ListUnackedIncidents(ctx context.Context, firedBefore time.Time, limit int) ([]*IncidentRow, error)
	ListEvents(ctx context.Context, p Page, incidentID uint64) ([]*AlertEventRow, int64, error)
	AppendEvent(ctx context.Context, e *AlertEventRow) error
	UpdateIncidentState(ctx context.Context, id uint64, fields IncidentStatePatch) error
	UpdateIncidentLevel(ctx context.Context, id uint64, levelCode, severity, labelsJSON string) error
	ResolveByDedupeKey(ctx context.Context, dedupeKey string, at time.Time) (*IncidentRow, error)
	CreateSilence(ctx context.Context, s *SilenceRow) error
	ListActiveSilences(ctx context.Context) ([]*SilenceRow, error)
	// shadow table
	UpsertScope(ctx context.Context, rows []*mechops.AlertScope) error
	ListUnprojectedIncidents(ctx context.Context, afterID uint64, limit int) ([]*IncidentRow, error)
	ReconcileScopes(ctx context.Context) ([]*IncidentRow, error)
	DeleteOrphanScopes(ctx context.Context, limit int) (int64, error)
	MaxProjectedIncidentID(ctx context.Context) (uint64, error)
	ListDeliveries(ctx context.Context, p Page, incidentID uint64) ([]*DeliveryRow, int64, error)
	// NoiseRows is the FR-304 data source: incidents grouped by
	// (rule, resource_type, section) over a window. domains empty = all.
	NoiseRows(ctx context.Context, from, to time.Time, domains []string) ([]NoiseRow, error)
	// NoiseRowsByRule narrows the same aggregation to one rule; the budget
	// adapter needs the rule's device footprint.
	NoiseRowsByRule(ctx context.Context, ruleKey string, from, to time.Time) ([]NoiseRow, error)
	// DailyRuleHits returns per-UTC-day incident counts for one rule, keyed
	// YYYY-MM-DD. It is what "consecutive days over budget" is counted on.
	DailyRuleHits(ctx context.Context, ruleKey string, from, to time.Time) (map[string]int, error)

	// ---- T-31 根因候选的两条读路径 ----

	// FaultHistoryByResources 是**同轴历史**：给定一批设备，按 (设备) 聚合窗口
	// 内的同码 / 同族告警（总次数、已恢复数、当前活跃数、最近一次、最大
	// event_count）。
	//
	// 谓词集合写死在实现里，少一条就会把不该数的东西数进来：
	//
	//	scope='mechops' AND deleted_at IS NULL
	//	AND COALESCE(scope_type,'') <> 'fa'   ← 症状行永远不是设备级证据
	//	AND first_fired_at >= now-window
	//	AND (rule = RuleKey 或 COALESCE(fault_family,'') = FaultFamily)
	//	AND primary_resource_id IN (ResourceIDs)
	//	AND dom IN (Domains)                  ← Domains 为 nil 才不加谓词
	//
	// **不要**在这里做 LIMIT 截断：Top-5 需要的是"每台设备的完整次数"，被
	// 截断的次数会让 history_volume 因子偏小而没有任何报错。设备数由调用方用
	// RootCauseMaxDevices 控制。
	FaultHistoryByResources(ctx context.Context, q FaultHistoryQuery) ([]FaultHistoryRow, error)

	// ActiveIncidentsByResources 是"这些设备上现在响的是哪几条"（status <>
	// resolved，上限 limit）。
	//
	// 一份 SQL、**两个消费者**：影响面的 ImpactView.ActiveIncidents 与根因候选
	// 的 active_same 因子 / active_incident 出处。做成一个窄方法、两个调用点，
	// 比让两个用例各自写一遍更安全 —— `scope='mechops'`、
	// `COALESCE(scope_type,'') <> 'fa'`、`deleted_at IS NULL` 这三条谓词漏一条
	// 就会把症状行或软删行数进"活跃告警"，而两条路径里只会有一条错。
	ActiveIncidentsByResources(ctx context.Context, resourceIDs []uint64, domains []string, limit int) ([]ActiveIncidentBrief, error)
}

// NoiseRow is one (rule, resource_type, section) bucket over a window.
//
// 字段名用 Incidents 而不是 Symptoms：T-18 的症状聚合还没上线，这里数的是
// 去重后的 incident。改名要等数据源真的换掉，否则报表文字会和数字对不上。
type NoiseRow struct {
	RuleKey      string
	RuleName     string
	ResourceType string
	SectionCode  string
	Incidents    int
	// Devices is the distinct primary_resource_id count in this bucket.
	Devices int
	// Budget is filled by the biz layer from the PRD 5.3 table.
	Budget float64
}

// SymptomRepo 是 T-18 症状聚合的存储端口。
//
// 降级版只有影子期要用的三个方法；正式版在这里加上了症状行的写入、状态收敛、
// 双向追溯与正式收敛比。症状行仍是 alert_incidents 的**一行**（写
// scope_type='fa'），不是第 28 张表。
type SymptomRepo interface {
	// ScanShadow 按 UTC 半开窗口 [From, To) 取可参与聚合的告警投影。
	//
	// 返回 (rows, total, err)：rows 最多 Limit 行（按 first_fired_at, id 升序），
	// total 是本次扫到的行数上界（实现取 Limit+1 行，取到 Limit+1 即说明被截断；
	// 调用方必须把 total > len(rows) 透出成 truncated，并如实标注）。
	// 空表返回 (nil, 0, nil)，**不报错**。
	ScanShadow(ctx context.Context, q ShadowQuery) ([]ShadowRow, int64, error)
	// ListFaIDMissing 按 id 游标取 fa_id 仍为 NULL 的 mechops 告警，用于存量补写。
	// 只返回能定位到 resource_id 的行（拿不到 resource_id 的行补不出来，跳过）。
	ListFaIDMissing(ctx context.Context, afterID uint64, limit int) ([]ShadowRow, error)
	// SetIncidentFaIDs 批量补写 fa_id。实现必须只更新 `WHERE fa_id IS NULL` 的行，
	// 绝不覆盖已有值 —— 否则一轮补写会把写入侧刚算出的新值改回旧值。
	SetIncidentFaIDs(ctx context.Context, sets []IncidentFaIDSet) (int64, error)

	// ---- T-18 正式版：症状行的写入与收敛 ----

	// ListUnboundEvidence 取"还没被任何症状认领"的设备级证据行（Pass A 的输入）。
	//
	// 谓词集合写死在实现里（顺序即索引友好顺序）：
	//
	//	scope='mechops' AND deleted_at IS NULL
	//	AND COALESCE(scope_type,'') <> 'fa'      ← 症状行永远不是证据
	//	AND parent_id IS NULL                    ← 已归属的证据不重复参与
	//	AND status <> 'resolved'                 ← 恢复的证据不该再拉出症状
	//	AND fa_id IS NOT NULL                    ← 没有 FA 就没有"同一设施"的立足点
	//	AND COALESCE(fault_family,'') <> ''      ← 空串是"未归类"，聚合它就是虚构收敛
	//
	// 按 (first_fired_at, id) 升序 + LIMIT，让"哪一拍的哪 2000 条"可复现。
	ListUnboundEvidence(ctx context.Context, limit int) ([]EvidenceRow, error)
	// ListSymptomsByKeys 按 dedupe_key 批量取既有症状行（Pass A 用它判定
	// INSERT 还是 UPDATE，以及"级别只升不降"的基线）。返回的 map 缺 key = 该
	// key 还没有症状行。
	ListSymptomsByKeys(ctx context.Context, keys []string) (map[string]SymptomRow, error)
	// UpsertSymptoms 在一个事务里完成两件事：
	//
	//	① 按 dedupe_key 建或更新症状行（**绝不改 status**：用户 ack/silence 过的
	//	   症状不能被下一拍打回 open；status 只由 ReconcileSymptoms 改）；
	//	② 把本批证据的 parent_id 指向对应症状，且**只在 parent_id IS NULL 时**写
	//	   （一条证据一旦归属就不被改写 —— 第二道保险）。
	//
	// 并发插入撞唯一键（多实例/重试）时实现必须捕获 uniqueViolation → 重读 →
	// 走 UPDATE 分支，最终仍是一行。
	UpsertSymptoms(ctx context.Context, batch []SymptomUpsert) ([]SymptomWrite, error)
	// ReconcileSymptoms 跑状态收敛的两个 pass（实现在一个事务里按 A 不涉及的
	// 方向推进）：
	//
	//	B 空症状收敛：没有任何"活跃子行"的症状 → status='resolved' + resolved_at
	//	C 证据增量重开：已 resolved 且存在 first_fired_at > resolved_at 的活跃
	//	  子行 → status='open'、first_fired_at=MIN(新证据)、resolved_at=NULL
	//
	// ⚠️ 两个 pass 都必须"先 SELECT id 再 `WHERE id IN (...)`"：MySQL 不允许
	// `UPDATE t ... WHERE id IN (SELECT ... FROM t)`（错误 1093），而 SQLite 允许
	// —— 这条差异在 SQLite 测试里永远跑不出来（设计 §12-7 / R-13）。
	ReconcileSymptoms(ctx context.Context, limit int) (SymptomReconcile, error)
	// ListSymptomEvidence 是"症状 → 全部成员"（T-23 的下钻入口）：
	// `WHERE parent_id = ?`，走 idx_alert_incidents_parent_id。
	// 按 (first_fired_at, id) 升序 —— 证据链的时间顺序就是排障顺序。
	ListSymptomEvidence(ctx context.Context, symptomID uint64, limit int) ([]EvidenceRow, error)
	// GetSymptomOfEvidence 是"成员 → 所属症状"（运营最常见的问法：
	// "这台设备的这条告警被并到哪去了"）。证据行没有父 → (nil, nil)。
	//
	// (nil, nil) 是**正常状态**而不是错误：普通设备告警本来就没有症状。
	GetSymptomOfEvidence(ctx context.Context, incidentID uint64) (*SymptomRow, error)
	// ScanSymptomConvergence 是**正式口径**的收敛比原料：窗口内的症状行，
	// 每个症状带上它绑定的证据条数（按族/路段聚合在实现里做）。
	//
	// 与 ScanShadow 的区别必须说清：ScanShadow 是"如果聚合会怎样"（预测），
	// 本方法是"真的聚合成了什么样"（事实）。两者**互不为输入**。
	ScanSymptomConvergence(ctx context.Context, q ConvergenceQuery) ([]ConvergenceRow, error)
	// ListSymptoms 是 T-23「点 FA 出症状列表」的读取入口：按功能体（可再按
	// 站点 / 状态）分页列出症状行，每条带上**它聚到的证据条数**。
	//
	// 为什么不能由设计 §3.5 的 8 个方法代劳：
	//   - ListSymptomsByKeys 的键是 dedupe_key，调用方得先知道 key 才用得上，
	//     而 FA 下钻是反过来的（只知道 fa_id）；
	//   - ListSymptomEvidence 是"症状 → 证据"（父查子），这里要的是"功能体 →
	//     症状"（跨一层维度），方向与键都不同；
	//   - ScanSymptomConvergence 切的是时间窗并**按族折叠**，它刻意不保留单条
	//     症状的身份，拿它做列表会丢掉 id / 标题 / 时间。
	//
	// 实现只读 alert_incidents（scope='mechops' + scope_type='fa'），不新建表
	// 或视图；证据条数必须用**一条聚合查询**批量取（GROUP BY parent_id
	// WHERE parent_id IN (...)），不是逐条 COUNT —— 20 行就是 20 次 round-trip。
	//
	// 返回 (rows, total, err)：rows 是本页，total 是**过滤后**的总数（分页器
	// 要用它）；空结果返回 ([], 0, nil) 而不是错误 —— 没有症状是正常状态。
	ListSymptoms(ctx context.Context, q SymptomQuery) ([]SymptomListRow, int64, error)
	// CountOpenSymptoms 数当前未 resolved 的症状行数，只用于
	// MechopsSymptomOpenCount 这个无 label 的 gauge。
	//
	// 为什么单独一个方法而不是"从本拍的 upsert 结果推"：那一推只覆盖**本拍
	// 涉及**的症状，gauge 会变成"这 30 秒动过几条"，而它的名字说的是"当前
	// 有几条未恢复的症状"。一个会误导排障的 gauge 比没有 gauge 更糟。
	// 实现是一条 COUNT(*)（走 idx_alert_incidents_status + scope_type 过滤）。
	CountOpenSymptoms(ctx context.Context) (int, error)

	// GetSymptomForOrder 是"症状 → 工单"的一次性读模型（T-29）：症状行本身 +
	// 锚点设备 + 证据设备集合，一次给全。
	//
	// 三条都要，少一条就得在 biz 里再补一次查询，而 biz 不该知道
	// alert_incidents 与 mechops_alert_scope 怎么 join。
	//
	// 判据：scope='mechops' AND scope_type='fa' AND parent_id IS NULL AND
	// deleted_at IS NULL（与 ListSymptoms 逐字一致）。**不是症状行 →
	// errs.ErrNotFound**（调用方拿 symptom id 打进来，找不到就该 404，不能当成
	// "普通告警"继续 —— 拿一条证据行去转单会建出一张指向错对象的单）。
	GetSymptomForOrder(ctx context.Context, symptomID uint64) (*SymptomOrderSource, error)
}

// SymptomOrderSource 是症状转单的输入投影（T-29）。字段名即用途，不再二次推导。
//
// FaID / FaultFamily 由 T-18 在建行时就保证非空（聚合的立足点就是这两维）；
// 真的为 0 / 空串时用例层拒转（`ResourceID` 同理）——那是数据缺口，不是
// "可以不判重"的信号。
type SymptomOrderSource struct {
	ID uint64
	// FaID 是症状行 fa_id（> 0）。
	FaID uint64
	// FaCode 仅用于工单标题（为空时用例层兜底成 "fa#<id>"）。
	FaCode string
	// FaultFamily 是故障族闭集取值（非空串）。
	FaultFamily string
	// Status 是 alert_incidents.status：open / acknowledged / silenced / resolved。
	Status string
	// LevelCode 是投影表优先、labels_json 兜底的结果；解析不出时为空串
	// （用例层落到 P3，**不猜 P1**）。
	LevelCode string
	Title     string
	// FirstFiredAt 是这个故障"从什么时候开始"的唯一已知事实，直接作为工单的
	// fault_started_at（**不用 time.Now()**：那会让 MTTR 从转单时刻起算，
	// 一条挂了两天的症状转出来的单永远显示 0 分钟）。
	FirstFiredAt time.Time
	// AnchorResourceID 来自 mechops_alert_scope.primary_resource_id，
	// 0 = 未投影 → 实现已用 labels.resource_id 兜底（与 SymptomResourceIDOf
	// 同口径）。仍为 0 → 转单失败（定位不到设备就没有主设备、没有 dom，
	// 工单建不出来）。
	AnchorResourceID uint64
	// EvidenceResourceIDs 是证据行的 distinct 资源 id，升序，上限
	// SymptomOrderMaxEvidence。上限不是性能考虑而是**响应体**考虑：一条症状
	// 绑 2000 条证据时 resource_ids_json 会有几十 KB，而它每次列表查询都会被
	// 搬出来。
	EvidenceResourceIDs []uint64
	// EvidenceCount 是证据行的**总条数**（不受上面那个上限影响）。
	EvidenceCount int
}

// ShadowQuery 是影子扫描的过滤集。
//
// Domains 为空表示"不限"（fail-closed 由 biz 层用 domFilter 给出 [""] 表达，
// 与 NoiseRows 同口径）。
type ShadowQuery struct {
	From        time.Time
	To          time.Time
	FaID        uint64 // 0 = 不限
	SectionCode string // "" = 不限
	Domains     []string
	// Limit 是**扫描**行数上限（0 → ShadowScanLimit = 50000）。它不是
	// top_groups 的条数，后者是 PreviewLimit。
	Limit int
	// GroupBy 是报表视图选择：window（默认）/ fa / family / all。只影响返回
	// 哪些数组，不影响分组与收敛比的计算。
	GroupBy string
	// PreviewLimit 是 top_groups 的条数（0 → symptomPreviewGroups = 20）。
	PreviewLimit int
}

// ShadowRow 是影子扫描的一行投影。字段名即列名，store 直接 Scan 进来。
//
// FaID 是**COALESCE 过**的 uint64：0 = 无归属（i.fa_id 为 NULL 且派生表也查不到），
// 因为报表要拿它当分组键（指针当 map 键既不能比较也不好读）。真正写库的那两列
// 仍然用指针表达 NULL，两处语义不同，别互相套用。
type ShadowRow struct {
	IncidentID   uint64    `json:"incident_id"`
	FaID         uint64    `json:"fa_id"`
	FaultFamily  string    `json:"fault_family"`
	FirstFiredAt time.Time `json:"first_fired_at"`
	// LevelCode 来自 mechops_alert_scope；空串表示这条 incident 还没被投影到。
	LevelCode   string `json:"level_code"`
	LabelsJSON  string `json:"labels_json"`
	SectionCode string `json:"section_code"`
	ResourceID  uint64 `json:"resource_id"`
	FaCode      string `json:"fa_code"`
}

// IncidentFaIDSet 是存量补写的一行写入意图（incident → fa_id）。
type IncidentFaIDSet struct {
	IncidentID uint64
	FaID       uint64
}

// ---------------------------------------------------------------------------
// T-18 正式版：症状行的 DTO
// ---------------------------------------------------------------------------

// EvidenceRow 是"一条设备级证据行"的投影（Pass A 的输入，也是症状成员列表
// 的输出）。
//
// FaID / FaultFamily 是**目标组的键**（不可能为空：ListUnboundEvidence 已经
// 把空值过滤掉了）；LabelsJSON 只在投影表没有 level_code 时才带内容（
// 省一次 TEXT 列的搬运），用来兜底解析 level 与 resource_id。
type EvidenceRow struct {
	IncidentID uint64
	// ResourceID 来自 mechops_alert_scope.primary_resource_id，0 = 未投影；
	// 调用方应再用 SymptomResourceIDOf(labels) 兜底（投影积压不该让锚点丢失）。
	ResourceID uint64
	// ResourceCode 是锚点设备的台账编码，只用于 summary 文案（可为空）。
	ResourceCode string
	FaID         uint64
	FaultFamily  string
	LevelCode    string
	LabelsJSON   string
	SectionCode  string
	FaCode       string
	FirstFiredAt time.Time
	LastFiredAt  time.Time
	// ParentID 非 0 = 这条证据已经被某个症状认领。
	ParentID uint64
}

// SymptomRow 是既有症状行的投影（Pass A 读基线、Pass C 判重开的输入）。
//
// LevelCode 由实现从 labels_json 的 mechops_level 解析出来（症状的级别只写在
// label 里，没有独立的 level 列 —— alert_incidents 的 level 在投影表上）。
type SymptomRow struct {
	ID           uint64
	DedupeKey    string
	Status       string
	LevelCode    string
	Severity     string
	EventCount   uint64
	FirstFiredAt time.Time
	LastFiredAt  time.Time
	ResolvedAt   *time.Time
	FaID         uint64
	FaultFamily  string
	LabelsJSON   string
}

// SymptomQuery 是 GET /symptoms（T-23 下钻）的过滤集。
//
// 全部字段可选，但 FaID 是这张列表的**唯一真实入口**：大屏点开一个功能体时
// 带的是它。不带 FaID 时列出的是"调用方可见域内的全部症状"，用于排障核对。
type SymptomQuery struct {
	// FaID 0 = 不限。
	FaID uint64
	// SiteCode 走投影表 mechops_alert_scope.site_code（症状自身没有站点列）。
	// "" = 不限。
	SiteCode string
	// SiteCodes is the expanded subtree form of SiteCode (D-10: the big-screen
	// KPI counts open symptoms with the same site-subtree semantics as FA/KPI).
	SiteCodes []string
	// SectionCode restricts to alert scope section_code (D-10 screen filter).
	SectionCode string
	// Status 是两态投影，不是 status 列的字面量：
	//
	//	"open"     → status <> 'resolved'（**含 ack / silenced**）
	//	"resolved" → status = 'resolved'
	//
	// 症状可以被用户 ack / silence（status 变成 ack/silenced）却仍然没有恢复；
	// 把 "open" 当字面量等值会把"我已经确认过、但还没好"的症状从 FA 下钻里
	// 藏起来 —— 那恰好是最需要看的那几条。
	Status string
	Page   Page
	// Domains 由 biz 层用 domFilter 填：非超级用户且域集合为空时是 [""]，
	// 表达"什么都看不见"（fail-closed，与 ScanShadow / NoiseRows 同口径）。
	Domains []string
	// FieldUserID 非空时只返回"我的设备"上的症状（F 的行级隔离，PRD-001 §2.2.5）。
	//
	// 判据是 **fa 成员** 而不是症状自身的 resource 列 —— 症状挂在功能体上
	// （fa_id），"这台 FA 里有没有一台设备是我能看的"只能查 mechops_fa_members。
	// 语义与设备列表同一个可见集（见 FieldScopedResourceIDsSubquery）。
	// 空串 = 不加谓词（非 F 的 SQL 与改动前逐字节相同）。
	FieldUserID string
}

// SymptomListRow 是 store 层返回的一行：症状行的投影 + 证据条数。
//
// LabelsJSON 与 LevelCode 同时带：级别口径是 **投影表优先、labels 兜底**
// （与 shadowRowLevel / SymptomLevelOf 一致），解析放在 biz 层，store 只搬列。
type SymptomListRow struct {
	ID           uint64
	FaID         uint64
	FaultFamily  string
	Status       string
	LevelCode    string
	Title        string
	LabelsJSON   string
	FirstFiredAt time.Time
	LastFiredAt  time.Time
	EventCount   uint64
	ResolvedAt   *time.Time
	// EvidenceCount 是 parent_id 指向本行的证据条数（实现用一条 GROUP BY 批量取）。
	EvidenceCount int
}

// SymptomUpsert 是一次"建或更新症状行 + 绑定证据"的写入意图。
//
// 所有文本字段都必须**确定性**（同一组证据永远产出同一串字节）：非确定性会让
// "未变化则不写"失效，6 条长挂告警会让症状每拍写一次（R-10）。
type SymptomUpsert struct {
	DedupeKey   string
	FaID        uint64
	FaultFamily string
	// LevelCode 是 biz 侧算好的最终级别（已合并"只升不降"），实现不再判断。
	LevelCode string
	// Severity 是 SeverityForLevel(LevelCode)。
	Severity string
	// AnchorResourceID 是症状的锚点设备（labels 的 resource_id）。
	// 0 = 整组定位不到 → **调用方不该把它放进 batch**。
	AnchorResourceID uint64
	Title            string
	Summary          string
	LabelsJSON       string
	// FirstFiredAt 是本批证据里最早的 first_fired_at。
	// ⚠️ 直接**拷贝证据行的值**，不重新 time.Now()：否则症状与证据会分属两个桶。
	FirstFiredAt time.Time
	LastFiredAt  time.Time
	// EventCount 是本批**新绑定**的证据条数（不是累计值：累计由实现加上既有
	// event_count，这样并发重试不会把累计值写小）。
	EventCount uint64
	// EvidenceIDs 是本批要绑定的证据 id（实现只在 parent_id IS NULL 时写）。
	EvidenceIDs []uint64
}

// SymptomWrite 是一次 upsert 的结果。Created / Reopened 互斥，Bound 是本批
// **实际**绑定的证据条数（来自 RowsAffected，不是"打算绑定"的条数）。
type SymptomWrite struct {
	ID       uint64
	Created  bool
	Reopened bool
	Bound    int
}

// SymptomReconcile 是 Pass B / Pass C 一轮的结果。计数是实际发生的事
// （Resolved/Reopened 来自 RowsAffected）。
type SymptomReconcile struct {
	Resolved  int
	Reopened  int
	Truncated bool
}

// ConvergenceRow 是正式口径（事实口径）的一行：按族或按路段聚合的症状与证据。
//
//	Ratio 由 biz 层算（Evidence / Symptoms），因为"分母为 0"要表达成 null 而
//	不是 0，那是响应结构的事，不是 SQL 的事。
type ConvergenceRow struct {
	FaultFamily  string `json:"fault_family"`
	SectionCode  string `json:"section_code,omitempty"`
	Symptoms     int    `json:"symptoms"`
	Evidence     int    `json:"evidence"`
	OpenSymptoms int    `json:"open_symptoms"`
	P1Symptoms   int    `json:"p1_symptoms"`
}

// ConvergenceQuery 是正式口径的过滤集。窗口语义与 ShadowQuery 一致：半开
// [From, To)、基准由调用方决定（默认进程本地时区）、切在**症状行的
// first_fired_at** 上（否则"证据在窗内、症状在窗外"会让分子分母对不上）。
type ConvergenceQuery struct {
	From        time.Time
	To          time.Time
	FaID        uint64 // 0 = 不限
	SectionCode string // "" = 不限
	FaultFamily string // "" = 不限
	Domains     []string
	// GroupBy 决定聚合维度："family"（默认）/ "section"。
	GroupBy string
	Limit   int
}

// ---------------------------------------------------------------------------
// T-21 告警标注闭环（FR-305）
// ---------------------------------------------------------------------------

// LabelRepo 拥有 mechops_alert_labels（第 27 张表；T-32 之后是 28 张，T-34 之后
// 全库共 **30** 张 —— 第 28 张是 mechops_technicians（TechnicianRepo），
// 第 29/30 张是巡检两张表（InspectionRepo））。
//
// 为什么它不挂在 AlertRepo 下：AlertRepo 是"读告警 / 写告警状态"的端口，
// 而标注是 mechops 域自己的表（alert 域不认识它）。分开也让"alert 域零改动"
// 这条会签边界在类型系统里可见 —— 任何人想在 alert 域写标注都得先加一个
// 跨域 import，arch-lint 会拦。
type LabelRepo interface {
	// UpsertLabel 幂等写入：同一 incident 第二次调用是 UPDATE，绝不新增行
	// （uk_al_incident 是硬约束；实现用 ON CONFLICT DO UPDATE 而不是"先查后
	// 写"，两者并发下结果不同 —— 先查后写会撞唯一键）。
	//
	// 实现必须覆写 is_true / root_cause_confirmed / rework / note /
	// labeled_by / labeled_at / updated_at，且**绝不**改 created_at。
	// 返回时 l 被回读后的行覆盖（id / created_at 由库填）。
	UpsertLabel(ctx context.Context, l *AlertLabelRow) error

	// GetLabel 按 incident_id 点查（走 uk_al_incident）。
	//
	// **`(nil, nil)` = 这条告警还没有标注，不是错误** —— 关单门禁要靠它区分
	// "没标注"（→ 409）与"查不了"（→ 500）。把错误吞成 nil 会让数据库故障
	// 变成"请先去标注"，把 nil 当错误会让正常关单 500。
	GetLabel(ctx context.Context, incidentID uint64) (*AlertLabelRow, error)

	// ScanLabelRate 按 (scope_type) 分组算标注率与答案分布。
	//
	// ⚠️ 窗口切在 i.resolved_at 上，**不是** labeled_at：分子分母必须同一切窗
	// 维度，否则比率可以 >100%（设计 §1.3 约束 1）。
	// ⚠️ 域过滤必须用 LEFT JOIN mechops_alert_scope（INNER JOIN 会静默丢掉
	// 未投影的 incident，分母变小、标注率虚高）。
	// 空表返回空切片 + nil，不报错（空窗口是正常状态）。
	ScanLabelRate(ctx context.Context, q LabelRateQuery) ([]LabelRateRow, error)

	// ListLabelsForExport 按 labeled_at 半开窗口 [From, To) 取评测集行。
	//
	// 与 ScanLabelRate 的切窗维度**故意不同**（导出问"最近标了什么"，比率问
	// "最近关闭的那些标了没有"）。返回 (rows, total, err)：rows 最多 Limit 行，
	// total 是本次实际扫到的行数上界（实现取 Limit+1，取到 Limit+1 即说明被
	// 截断）。**total > len(rows) 时调用方必须拒绝导出而不是部分导出**
	// （设计 §1.4：数据集宁可不给，不可给一半）。
	ListLabelsForExport(ctx context.Context, q LabelExportQuery) ([]LabelExportRow, int64, error)

	// RuleFalsePositive 数一个规则在窗口内的三态分布，供 T-19 的
	// FalsePositiveRatePort 用。窗口同样按 resolved_at 切（与 ScanLabelRate
	// 同口径，否则规则准入用的误报率与报表上的误报率会对不上）。
	RuleFalsePositive(ctx context.Context, ruleKey string, from, to time.Time) (FPCounts, error)

	// CountAlertLabels 数"500 条告警（真/假）"这份金标集的**实测条数**（T-48）。
	//
	// 只数 `is_true ∈ {true,false}` 的行：§7.2 的原话是"500 条告警（真/假）"，
	// `unknown` 是"还没答"，不是金标；把 unknown 算进来会让门槛靠"没答"达标
	// （与 T-46 的 evaluateMisMerge 同一个口径：unknown 不进任何一边）。
	//
	// from / to 是 `labeled_at` 半开窗口 `[from, to)`；两者都零值 = **全量**（评测
	// 台要的是"攒到今天一共多少条"，不是"最近 24h 多少条"）。软删的告警不计
	// （与 ListLabelsForExport 的 JOIN 谓词逐字相同：删掉的告警上的标注不是标注）。
	CountAlertLabels(ctx context.Context, from, to time.Time) (int, error)
}

// AlertLabelRow 是一条标注的读写投影。字段名即列名，store 直接映射。
//
// 没有删除标记、没有 Dom/SectionCode/fa_id 冗余列：域与切片维度经
// mechops_alert_scope 得到，冗余会让"资源改域后两边不一致"成为新 bug。
type AlertLabelRow struct {
	ID                 uint64    `json:"id"`
	IncidentID         uint64    `json:"incident_id"`
	IsTrue             string    `json:"is_true"`
	RootCauseConfirmed string    `json:"root_cause_confirmed"`
	Rework             string    `json:"rework"`
	Note               string    `json:"note"`
	LabeledBy          uint64    `json:"labeled_by"`
	LabeledAt          time.Time `json:"labeled_at"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// LabelAnswer 是关单三问的作答。三问都必须有值：**不允许部分作答** ——
// 一条只答了"是否返修"的标注在评测集里是废数据，而且会让误报率的分母出现
// "有标注但没答案"的第三种状态。
type LabelAnswer struct {
	IsTrue             string `json:"is_true"`              // true | false | unknown
	RootCauseConfirmed string `json:"root_cause_confirmed"` // confirmed | suspected | unknown
	Rework             string `json:"rework"`               // yes | no
	Note               string `json:"note"`
}

// LabelRateQuery 是标注率的过滤集。Domains 为空 = 不限（fail-closed 由 biz 层
// 的 domFilter 给出 [""] 表达，与 ScanShadow / NoiseRows 同口径）。
type LabelRateQuery struct {
	From        time.Time
	To          time.Time
	Domains     []string
	SectionCode string // "" = 不限
	ScopeType   string // "" = 全部；resource / fa / unknown
}

// LabelRateRow 是一个 scope_type 的统计行。
//
// 答案用 SUM(CASE WHEN ...) 一次出：分两次查询（分母一次、分布一次）会给出
// 可以互相矛盾的快照，一条 SQL 不会。
//
// 四个"诚实披露"计数与分母同源（同一条 SQL、同一个快照），理由见设计 §1.3：
//   - Gated / GatedLabeled：门禁真的会拦的那部分（有 closed 工单）
//   - Unprojected：没有 mechops_alert_scope 行的已关闭 incident（PROJECT 积压）
//   - DataGap：status='resolved' 但 resolved_at IS NULL（恢复路径漏写时间，
//     这些行**永远进不了分母**，所以必须单独报；=0 才说明分母可信）
type LabelRateRow struct {
	ScopeType     string // COALESCE(NULLIF(i.scope_type,''),'unknown')
	Resolved      int    // 分母（窗口内已关闭）
	Labeled       int    // 分子
	Gated         int    // 其中"有 closed 工单"的
	GatedLabeled  int    // 其中"有 closed 工单且已标注"的
	IsTrueTrue    int
	IsTrueFalse   int
	IsTrueUnknown int
	RootConfirmed int
	RootSuspected int
	RootUnknown   int
	ReworkYes     int
	ReworkNo      int
	Unprojected   int
	DataGap       int
}

// Rate 返回这一行的标注率；resolved == 0 时返回 nil（**不是 0**）。
func (r LabelRateRow) Rate() *float64 { return labelRatio(r.Labeled, r.Resolved) }

// LabelExportQuery 是评测集导出的过滤集。窗口按 labeled_at。
type LabelExportQuery struct {
	From        time.Time
	To          time.Time
	Domains     []string
	SectionCode string
	FaID        uint64 // 0 = 不限
	ScopeType   string // "" = 全部
	Limit       int    // 0 → LabelExportMaxRows
}

// LabelExportRow 是评测集的一行（一条标注一行，26 列取自它）。
//
// ResolvedAt / FaID 用零值表达"没有"：fa_id 的 0 与自增 id 不冲突（0 从不是
// 合法主键），而导出单元格留空即可 —— 写 "NULL" 字面量会让 pandas 读成字符串、
// 让 isna() 失效。
type LabelExportRow struct {
	LabelID            uint64
	IncidentID         uint64
	IsTrue             string
	RootCauseConfirmed string
	Rework             string
	Note               string
	LabeledBy          uint64
	LabeledAt          time.Time
	ScopeType          string
	RuleKey            string
	RuleName           string
	Severity           string
	LevelCode          string
	FaID               uint64
	FaCode             string
	FaultFamily        string
	SectionCode        string
	Dom                string
	PrimaryResourceID  uint64
	ResourceCode       string
	FirstFiredAt       time.Time
	// ResolvedAt 是指针：**告警可以没恢复就被标注**（标完再去关单是正常流程），
	// 此时 resolved_at 是 NULL。用 time.Time 接 NULL 会让整份导出报
	// "converting NULL to time.Time is unsupported"。
	ResolvedAt *time.Time
	EventCount uint64
	Title      string
	LabelsJSON string
}

// FPCounts 是一个规则的三态计数。分母 = TrueCount + FalseCount，
// **UnknownCount 不进分母**（设计 §1.3）：无法判断既不是误报也不是真故障。
type FPCounts struct {
	TrueCount    int
	FalseCount   int
	UnknownCount int
}

// labelRatio 是"有空样本 → nil，否则 n/d"的唯一实现。
//
// 返回 nil 而不是 0：0 会被读成"一条都没标"，而真相是"没有样本"（同 T-18
// 对 fa_scoped_ratio 的处理）。
func labelRatio(n, d int) *float64 {
	if d <= 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

// BackfillResult 是一轮存量补写的计数（T-04 验收 ②：补写批次的计数要能看见）。
type BackfillResult struct {
	// Scanned 是本轮扫到的 fa_id IS NULL 行数。
	Scanned int
	// Attributed 是反查命中、准备写入的行数。
	Attributed int
	// Unattributed 是反查没命中的行数（**不写 NULL**：它们本来就是 NULL，
	// 再写一次是无意义的写放大，且会抹掉将来可能算出的归属）。
	Unattributed int
	// Updated 是实际被 UPDATE 命中的行数（WHERE fa_id IS NULL 的行数）。
	Updated int
}

// IncidentUpsert is one hit of the evaluator for a single dedupe_key.
type IncidentUpsert struct {
	DedupeKey   string
	RuleKey     string
	RuleName    string
	Severity    string
	LevelCode   string
	ResourceID  uint64
	Title       string
	Summary     string
	LabelsJSON  string
	Annotations string
	RunbookURL  string
	FiredAt     time.Time
	// FaScope 是「这条告警归属哪个功能体、哪种故障族」的写入意图（T-18）。
	FaScope FaAttribution
}

// FaAttribution 是 fa_id / fault_family 两列的写入意图，三态而不是两个字段。
//
// 为什么不用 (*uint64 + string) 两个平铺字段：它们无法区分
//
//	① 归属 = NULL（设备不属于任何活跃 FA，要让"移出 FA"能自愈回 NULL）
//	② 本拍不知道（反查失败，必须**保留旧值**）
//
// 把 ① 当 ② 会让"移出 FA"的设备永远留着旧 fa_id；把 ② 当 ① 会把好数据洗成
// NULL（一次 fa_members 抖动就抹掉一批正确归属）。
type FaAttribution struct {
	// Resolved 为 false 表示本拍反查失败：两列都**不写**，保留旧值。
	// 告警照常写入 —— 一次 fa_members 抖动不该让 50 条真告警消失。
	Resolved bool
	// FaID 为 nil（且 Resolved）表示该资源不属于任何活跃功能体 → 写 NULL。
	FaID *uint64
	// Family 在 Resolved 时必写；未命中映射写 "other"，**绝不写空串**
	// （空串的语义是"未归类"，只允许由 DDL 默认值产生）。
	Family string
}

// IncidentWrite is the post-upsert state of one dedupe_key, telling the
// evaluator whether a firing / reopened event must be written.
type IncidentWrite struct {
	Row      *IncidentRow
	Created  bool
	Reopened bool
}

// IncidentRow is the read/write projection of alert_incidents that the
// mechops domain cares about.
type IncidentRow struct {
	ID       uint64  `json:"id"`
	RuleID   *uint64 `json:"rule_id,omitempty"`
	Title    string  `json:"title"`
	Rule     string  `json:"rule"`
	RuleName string  `json:"rule_name"`
	Severity string  `json:"severity"`
	// LevelCode is the P1..P4 ops level derived from labels_json.mechops_level
	// (fallback: severity → LevelForSeverity). Added for P2-9 / FR-301 so the
	// alert list/detail can render the level badge without re-reading scope.
	LevelCode       string     `json:"level_code"`
	Status          string     `json:"status"`
	Summary         string     `json:"summary"`
	Description     string     `json:"description"`
	DedupeKey       string     `json:"dedupe_key"`
	LabelsJSON      string     `json:"labels_json"`
	AnnotationsJSON string     `json:"annotations_json"`
	RunbookURL      string     `json:"runbook_url"`
	EventCount      uint64     `json:"event_count"`
	FirstFiredAt    time.Time  `json:"first_fired_at"`
	LastFiredAt     time.Time  `json:"last_fired_at"`
	LastNotifiedAt  *time.Time `json:"last_notified_at,omitempty"`
	SilencedUntil   *time.Time `json:"silenced_until,omitempty"`
	AckAt           *time.Time `json:"acknowledged_at,omitempty"`
	AckBy           *uint64    `json:"acknowledged_by,omitempty"`
	ResolvedAt      *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy      *uint64    `json:"resolved_by,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	// FaID 是 alert_incidents.fa_id 的投影（T-18）。**nil = 无法归属到功能体**，
	// 与 0 不是一回事：0 是合法自增 id。注意与 ShadowRow.FaID 的区别 —— 后者是
	// SQL 里 COALESCE 过的 uint64（0 = 无归属），因为报表要拿它当分组键。
	FaID *uint64 `json:"fa_id,omitempty"`
	// FaultFamily 是故障族的投影（T-18）。空串 = 未归类（存量行），新代码
	// 永不写空串；取值集合见 fault_family.go。
	FaultFamily string `json:"fault_family,omitempty"`
	// ScopeType 是 alert_incidents.scope_type 的投影（T-18 正式版）。
	// "fa" = 本行是一条**症状**（功能体级聚合），其余取值（"resource" / ""）
	// = 设备级告警。它是读侧隔离的唯一判据，所以必须能被调用方看到：任何
	// 以 scope='mechops' 为前提的统计都要据此排除症状。
	ScopeType string `json:"scope_type,omitempty"`
	// ParentID 是 alert_incidents.parent_id 的投影（T-18 正式版的第 3 列）。
	// 非 nil = 本行是一条**证据行**，指向它被并进的症状；nil = 普通设备告警
	// 或症状行自己。
	//
	// ⚠️ 这个字段进了 `/alerts` 的响应体，是**只增字段**（向后兼容），但要在
	// PR 描述里点名：前端若按"未知字段报错"解析会挂（现有前端不会）。
	ParentID *uint64 `json:"parent_id,omitempty"`
}

// IncidentQuery is the whitelisted filter set of GET /alerts. Domain
// filtering is an INNER JOIN on mechops_alert_scope (fail-closed).
type IncidentQuery struct {
	Page
	Domains      []string
	LevelCode    string
	Status       string
	SectionCode  string
	ResourceType string
	From         *time.Time
	To           *time.Time
	// ParentID 是可选的"只看某个症状的证据行"过滤（T-18 正式版）。
	// 0 = 不加谓词 —— **列表默认行为与改动前完全一致**（决策 D-2：默认隐藏证据
	// 行会让子告警在 UI 里彻底不可达，因为本期不改前端、没有"展开证据"的入口）。
	ParentID uint64
	// ResourceID 是可选的"只看这台设备上的告警"过滤（T-31）。
	//
	// 0 = 不加谓词（列表默认行为一字不变）。它走 mechops_alert_scope 的
	// primary_resource_id（idx_scope_res），**不是** labels_json 里的
	// resource_id：labels 是 text 列，拿它做谓词等于全表扫 + 每行反序列化。
	//
	// 为什么必须加这个字段（而不是让调用方先取全表再过滤）：影响面/根因要问的
	// "这些设备上现在响的是哪几条"是一个**按 id 集合**的问题，取回全路段再在
	// Go 里过滤会把一条本该 1 次索引查询的路径变成 N 行搬运。
	ResourceID uint64
	// FieldUserID 非空时只返回"我的设备"上的告警（F 的行级隔离，PRD-001 §2.2.5）。
	//
	// 谓词落在投影表 mechops_alert_scope.primary_resource_id 上（与 ResourceID
	// 同一列、同一个索引），不是 labels_json —— 那是 text 列。
	// 空串 = 不加谓词（非 F 的 SQL 与改动前逐字节相同）。
	FieldUserID string
}

// IncidentStatePatch carries the mutable incident columns for ack / silence /
// resolve / escalate.
type IncidentStatePatch struct {
	Status        *string
	AckAt         *time.Time
	AckBy         *uint64
	ResolvedAt    *time.Time
	ResolvedBy    *uint64
	SilencedUntil *time.Time
	LastNotified  *time.Time
}

// AlertEventRow projects the alert_events columns used by the mechops UI.
type AlertEventRow struct {
	ID          uint64    `json:"id"`
	IncidentID  uint64    `json:"incident_id"`
	EventType   string    `json:"event_type"`
	StatusAfter string    `json:"status_after"`
	Severity    string    `json:"severity"`
	Title       string    `json:"title"`
	Message     string    `json:"message"`
	ActorType   string    `json:"actor_type"`
	ActorID     *uint64   `json:"actor_id,omitempty"`
	Reason      string    `json:"reason"`
	OccurredAt  time.Time `json:"occurred_at"`
	CreatedAt   time.Time `json:"created_at"`
}

// SilenceRow projects alert_silences. DeviceID is always nil for mechops:
// matching is by rule + matchers_json.resource_id.
type SilenceRow struct {
	ID           uint64    `json:"id"`
	Name         string    `json:"name"`
	Rule         string    `json:"rule"`
	Status       string    `json:"status"`
	MatchersJSON string    `json:"matchers_json"`
	Reason       string    `json:"reason"`
	CreatedBy    *uint64   `json:"created_by,omitempty"`
	StartsAt     time.Time `json:"starts_at"`
	EndsAt       time.Time `json:"ends_at"`
}

// DeliveryRow projects notification_deliveries for the alert detail drawer.
type DeliveryRow struct {
	ID           uint64     `json:"id"`
	IncidentID   *uint64    `json:"incident_id,omitempty"`
	ChannelID    uint64     `json:"channel_id"`
	Status       string     `json:"status"`
	AttemptCount uint32     `json:"attempt_count"`
	ErrorMessage string     `json:"error_message"`
	SentAt       *time.Time `json:"sent_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

// ---------------------------------------------------------------------------
// T-31 根因候选 Top-5（FR-402）：读模型与知识端口
// ---------------------------------------------------------------------------

// FaultHistoryQuery 是"同轴历史"的过滤集。
//
// RuleKey 与 FaultFamily **互斥**（二选一，由调用方按锚点形态决定）：设备告警
// 锚点查同码，症状锚点查同族。两个都填只有一种合法语义（"同码且同族"），本域
// 从不这么用，实现也不必特判。
type FaultHistoryQuery struct {
	// ResourceIDs 是参与聚合的设备集合（非空；空集合实现直接返回空）。
	ResourceIDs []uint64
	// RuleKey 是 alert_incidents.rule 的**原值**（含 mechops_ 前缀）。
	RuleKey string
	// FaultFamily 是 6 值闭集之一（族轴时用）。
	FaultFamily string
	// Domains 由 biz 层用 domFilter 填：空集合的非超管是 [""]，表达
	// "什么都看不见"（fail-closed，与 NoiseRows / ScanShadow 同口径）。
	// nil 才表示"不限"。
	Domains []string
	// Window 是回望时长（now-window 为下界）。**时长**而不是日期：不做日切。
	Window time.Duration
}

// FaultHistoryRow 是一台设备的同轴历史聚合（一行一台设备）。
//
// Active 与 ActiveIncidentBrief 的关系必须说清：两者都表达"还在响"，但
// Active 是**窗口内**的计数（用于 active_same 因子与标题文案），Briefs 是
// **当前列表**（用于出处与 topology_only 判定）。它们是两个不同的问题
// （"这台设备这段时间响过几次" vs "现在响的是哪几条"），不要互相替代。
type FaultHistoryRow struct {
	ResourceID uint64
	// RuleKey / FaultFamily 是这一组证据的键：码轴下等价于查询的 RuleKey，
	// 族轴下是该族内出现过的 rule 的字典序最大值（只用于展示，不用于匹配）。
	RuleKey       string
	FaultFamily   string
	Total         int
	Resolved      int
	Active        int
	MaxEventCount uint64
	// LastFiredAt 是窗口内最近一次触发时间；零值 = 没有记录（Total 必为 0）。
	LastFiredAt time.Time
}

// ActiveIncidentBrief 是一条**当前未恢复**的告警简报（上限见调用方）。
//
// FaultCode 不在这里填：store 只搬 rule 原文，归一留给 biz 的 FaultCodeOfRule
// —— 一个方向一个函数，避免两处各自 TrimPrefix 拼出两套 code。
type ActiveIncidentBrief struct {
	ID           uint64
	ResourceID   uint64
	Rule         string
	LevelCode    string
	Status       string
	FaultFamily  string
	Title        string
	FirstFiredAt time.Time
}

// RootCauseKnowledgePort 是 T-44/T-45 知识库的消费方端口。
//
// 本期**恒为 nil**：mechops_knowledge_* 表在 S3（T-44）才落地，此刻建表会
// 破坏"表数 27 不变"。nil 不是"没做完"，是"实现后置"——契约已经在这里，
// T-44 落地时只需要在 cmd/ongrid/bootstrap_mechops.go 里把 Options.Knowledge
// 接到真实实现上（一行），root_cause_uc.go 一个字符不用改。
//
// 为什么不像 InvestigatorPort 那样直接复用：Investigator 回答的是"这条告警
// **已经**被 AI 调查成了什么"（一条既成事实的字符串），本端口回答的是
// "这类故障**可能**有哪些原因"（一组带相关性的候选）。两者的返回形状、缓存
// 生命周期与失败语义都不同（前者 ErrNotFound 表示"还没调查"，后者空列表表示
// "知识库没命中"，都不是错误）。
type RootCauseKnowledgePort interface {
	// SuggestRootCauses 返回与本次故障相关的知识候选。空切片 + nil error
	// 表示"没有命中"，**不是错误**；返回 error 只表示"查不了"（此时用例
	// 降级到下一级并记 degraded 原因，绝不因此中断整个诊断）。
	SuggestRootCauses(ctx context.Context, q RootCauseKnowledgeQuery) ([]KnowledgeCandidate, error)
}

// RootCauseKnowledgeQuery 是检索意图。字段故意全部是"已有的事实"：
// 知识侧不需要回查任何表就能检索。
type RootCauseKnowledgeQuery struct {
	IncidentID uint64
	// FaultCode 可能为空（症状锚点 / 码解析失败）。
	FaultCode string
	// FaultFamily 可能为空（存量行）；非空时由 FaultFamilyOfTemplate 保证是
	// 6 值之一。
	FaultFamily  string
	ResourceType string
	// Keyword 是 incident.title 的**原文**，不做分词、不做同义扩展
	// （那些属于 T-45 的实现自由）。传原文而不是空串，是为了让 T-44 落地时
	// 不必回头改本域的用例（设计与"root_cause_uc.go 一个字符不用改"配套）。
	Keyword string
	Limit   int
}

// KnowledgeCandidate 是知识侧的一条候选。
//
// ResourceID 为 0 表示"这条知识不绑定具体设备"（绝大多数条目都是这样），
// 此时用例层为它单独占一行，Title 里带上适用资源类型。为 0 **不是缺陷**：
// 知识条目天然是"类型级"的，而 Top-5 允许一行"类型级建议"。
type KnowledgeCandidate struct {
	EntryCode    string // mechops_knowledge_entries.entry_code（T-44）
	Title        string
	FaultCode    string
	FaultFamily  string
	ResourceType string
	// Score 是检索侧的相关性，**整数 0..100**（不用 float：贡献值必须严格
	// 可加，浮点累加不可能保证 Σ == score）。
	Score int
	// Citation 是可点击引用（T-45 的 entry_code + 段落锚）。
	Citation string
	// ResourceID 非 0 时与该设备的既有候选**合并**成一行（见 mergeKnowledge）。
	ResourceID uint64
}

// OrderRepo owns mechops_work_orders / mechops_work_order_events.
// OrderReviewRateCounts is the raw count set returned by OrderRepo.OrderReviewRate.
type OrderReviewRateCounts struct {
	Total             int
	Reviewed          int
	OverdueUnreviewed int
	PendingReview     int
	NotClosed         int
}

type OrderRepo interface {
	CreateOrder(ctx context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error
	GetOrder(ctx context.Context, id uint64) (*mechops.WorkOrder, error)
	// GetOrderByClientOpID 按现场端幂等键取单（T-27）。找不到返回 not-found，
	// 调用方据此决定"新建"还是"重放"。
	GetOrderByClientOpID(ctx context.Context, opID string) (*mechops.WorkOrder, error)
	// GetOrderByInspectionRun 按来源巡检取单（T-35）。一次巡检最多转出一张单，
	// 唯一索引 uk_order_inspection_run 是最终保证；这个方法只是"先查"那一层，
	// 让重复点击拿到既有单号而不是一个 500（并发兜底仍是唯一冲突后再查）。
	GetOrderByInspectionRun(ctx context.Context, runID uint64) (*mechops.WorkOrder, error)
	// AppendOrderEvent 只追加一条事件，不碰工单行。离线补传命中一张已关闭的
	// 单时用它留补充记录——用 UpdateOrder 会把整行重写一遍，可能覆盖别人
	// 在这期间改过的状态。
	AppendOrderEvent(ctx context.Context, ev *mechops.WorkOrderEvent) error
	// ListOrders 用结构化查询而不是六个位置参数：F 的 assignee 谓词是**可选**的，
	// 位置参数里塞一个"0 表示不过滤"的 uint64 比名字更难读（也更容易传错位）。
	ListOrders(ctx context.Context, q ListOrdersQuery) ([]*mechops.WorkOrder, int64, error)
	// OrderReviewRate aggregates review coverage for the same scope/filter set
	// as ListOrders (P2-7 / FR-405). Counts are disjoint: Reviewed +
	// OverdueUnreviewed + PendingReview + NotClosed == Total.
	OrderReviewRate(ctx context.Context, q ListOrdersQuery, now time.Time) (OrderReviewRateCounts, error)
	UpdateOrder(ctx context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error
	ListOrderEvents(ctx context.Context, orderID uint64) ([]*mechops.WorkOrderEvent, error)

	// ---- T-30 四列成本与 SLA 派生 ----

	// UpdateOrderCost 写一次成本补录：三列输入 +（首次写入时）两列费率快照，
	// 并把留痕事件放在**同一个事务**里。
	//
	// ⚠️ 它必须与 UpdateOrder 分开，**绝不能**把成本列塞进 UpdateOrder 的
	// Select 白名单：状态流转是"读整行 → 改状态 → 写回"，若成本列也在白名单
	// 里，一次并发的状态流转就会用内存里的旧值覆盖刚写入的成本，而且不报错
	// （T-18 §2.3 拒绝"把症状关联写进 labels_json"是同一类坑）。
	UpdateOrderCost(ctx context.Context, w OrderCostWrite, ev *mechops.WorkOrderEvent) error

	// ListOrdersForSLAScan 取"已被承诺过时限、尚未升级、仍在途、且已超时"
	// 的工单，按 sla_due_at 升序（最老的先处理）。
	//
	// 谓词集合写死在实现里，三道闸缺一不可：
	//
	//	sla_escalated_at IS NULL                          ← 幂等主闸
	//	status IN (pending, assigned, processing)          ← 仍在途
	//	sla_due_at IS NOT NULL AND sla_due_at < now        ← 确已超时
	//
	// 第二道闸是"推回 processing 后不二次升级"之外的另一半保证：已经
	// resolved / closed / cancelled 的单即使超时也不该升级（违规要记，升级
	// 不必）。第一条谓词走 idx_order_sla。
	ListOrdersForSLAScan(ctx context.Context, now time.Time, limit int) ([]*SLAHistoryRow, error)

	// CostSummary 按 level_code 分组返回窗口内的聚合原料（计数 + 四列分项之和）。
	//
	// 返回的是**可加的原料**而不是已经算好的平均值：合并与除法在 biz 侧做
	// （mergeCostSummaryRows / costAverage），这样"分母为 0 → null"这条规则
	// 只有一处实现，且不需要第二次 SQL。
	//
	// 乘法（labor_minutes × labor_rate_cent）**必须在 SQL 里做**，乘的是行上的
	// 快照费率 —— 这正是"成本不能塞 props_json"的第一条理由：JSON 里的值进
	// 不了 SUM。
	CostSummary(ctx context.Context, q CostSummaryQuery) ([]CostSummaryAggRow, error)
}

// OrderCostWrite 是一次成本补录的写入意图。
//
// 三个成本字段用指针表达"本次不动这一列"；两列费率快照用**值**表达，因为它们
// 不是"改不改"，而是"要不要在快照为空时冻结成这个值"（write-once，由
// `COALESCE(col, ?)` 保证，不用"先读再判断"——那有并发窗口）。
//
// 快照为 nil 表示"本次不需要冻结"（行上已有快照，或费率读取失败且调用方已经
// 决定不写）。
type OrderCostWrite struct {
	OrderID              uint64
	LaborMinutes         *int
	PartsCostCent        *int64
	ContractorCostCent   *int64
	LaborRateCent        *int64
	DowntimeLossRateCent *int64
}

// SLAHistoryRow 是 SLA 扫描的一行投影（字段名即用途）。
//
// 只带扫描与事件留痕需要的列：worker 拿到 id 之后会**重新读整行**再升级，
// 因为"扫描到写库之间"状态可能已经变了，用扫描时的快照写回会覆盖别人的改动。
type SLAHistoryRow struct {
	ID         uint64     `json:"id"`
	LevelCode  string     `json:"level_code"`
	Status     string     `json:"status"`
	SLAMinutes *int       `json:"sla_minutes"`
	SLADueAt   *time.Time `json:"sla_due_at"`
}

// CostSummaryQuery 是 GET /orders/cost-summary 的过滤集。
//
// 窗口按 `closed_at` 半开 [From, To)，默认近 30 天。**不做日切**：域内既有
// 时间比较一律用瞬时时刻，引入第五种时间口径会让"这个 30 天到底是哪 30 天"
// 变成需要争论的问题。
type CostSummaryQuery struct {
	From time.Time
	To   time.Time
	// Domains 为 nil 表示不限。**空切片不等于不限**：fail-closed 由 biz 层用
	// domFilter 给出 `[""]` 表达（与 NoiseRows / ScanShadow 同口径）。
	Domains []string
}

// CostSummaryAggRow 是 store 层的一行聚合结果（SQL 已算完 SUM）。
//
// 与 biz 的 CostSummaryRow 分开是刻意的：这一层只有"可加的原料"，没有平均值；
// 平均值是"最后一步才能算"的东西，把它漏到 store 会让"分母为 0 → null"这条
// 规则出现第二处实现。
type CostSummaryAggRow struct {
	LevelCode          string
	OrdersTotal        int
	OrdersClosed       int
	OrdersCostComplete int
	OrdersCostPending  int
	OrdersRateMissing  int
	SumCompleteCent    int64
	SumKnownCent       int64
	LaborCent          int64
	PartsCent          int64
	ContractorCent     int64
	DowntimeCent       int64
}

// SpareRepo owns the four spare-part tables (T-55 reads; T-36/T-37 write the
// master data and the per-location quantities).
//
// 为什么 report 的读模型也定义在消费方（这里）而不是从 model 包 import：
// 报表行是 (备件 × 中心 × 月份) 的**连接结果**，它同时携带领用汇总和备件
// 主数据的展示列（part_code / name / unit）。把它建模成 mechops.SpareForecast
// 会逼着 store 再查一次主数据，或者让 biz 自己拼两次；一个专用的只读结构
// 是这类"报表投影"的既有做法（见 QualitySnapshotRow / IncidentRow）。
type SpareRepo interface {
	// GetPart 校验备件存在（RecordPartIssue）。缺失 → errs.ErrNotFound。
	GetPart(ctx context.Context, id uint64) (*mechops.SparePart, error)
	// GetLocation 校验库位存在。缺失 → errs.ErrNotFound。
	GetLocation(ctx context.Context, id uint64) (*mechops.StockLocation, error)
	// ListPartIssuedEvents 按 id 游标取一个 UTC 半开区间内的 part_issued 事件。
	//
	// section_code 来自 LEFT JOIN mechops_work_orders：领用发生在某张工单上，
	// 工单已有该列且由派单侧维护，事件 payload 只带 {spare_part_id, qty,
	// location_id}。**不从 stock_locations.section_code 取** —— 跨库位调拨会让
	// 同一笔领用出现两个中心口径。**不排除软删工单**：领用是已发生的事实，
	// 工单事后被删不该让上个月的数字自己变小。
	ListPartIssuedEvents(ctx context.Context, from, to time.Time, afterID uint64, limit int) ([]PartIssueEvent, error)
	// ForecastHistory 返回滚动窗口内每个 key 已有的 period_month → samples_months。
	// period_month 是 CHAR(7)，字符串比较即时间序，不用任何方言日期函数。
	ForecastHistory(ctx context.Context, partIDs []uint64, windowStart string) (ForecastHistoryMap, error)
	// UpsertForecasts 按 (spare_part_id, section_code, period_month, delete_marker)
	// 批量 upsert。**DoUpdates 白名单刻意不含 forecast_qty / method / confidence**：
	// 本期它们恒 NULL，但二期 FR-606 回填之后，月度聚合重跑若把那三列一起写进
	// ON DUPLICATE KEY UPDATE，会把已经算好的预测值抹回 NULL，而且不报错。
	UpsertForecasts(ctx context.Context, rows []*mechops.SpareForecast) error
	// ListForecasts 返回基线报表行 + 命中总数（总数用来算 truncated，
	// 不静默丢数据，做法同 ListScreenSites 的 "showing N of M"）。
	ListForecasts(ctx context.Context, q ForecastQuery) ([]SpareForecastRow, int64, error)
	// CountForecastMonths 是「第 N/12 月」里的 N：COUNT(DISTINCT period_month)。
	// 空表返回 0 且 err == nil（这是验收要求）。
	CountForecastMonths(ctx context.Context, sectionCode string) (int, error)
}

// PartIssueEvent is the projection of one part_issued work-order event.
//
// 只搬消费方真正要的五个字段：payload_json 保持原样（解析在 Go 侧做，
// 见 spare_uc.go 的说明），section_code 是工单的（不是 payload 里的）。
type PartIssueEvent struct {
	EventID     uint64    `gorm:"column:event_id" json:"event_id"`
	OrderID     uint64    `gorm:"column:order_id" json:"order_id"`
	SectionCode string    `gorm:"column:section_code" json:"section_code"`
	PayloadJSON string    `gorm:"column:payload_json" json:"payload_json"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// ForecastKey is the business key of one consumption series: (备件, 中心).
// 两个基础字段，天然可比较，可以直接当 map 键。
//
// SectionCode 为空串是**一个事实**（这批领用无法归属到中心），不是"synthetic
// 全域行"。全域数字由读侧对事实行求和得到，表里任何一行都是事实行，
// 因此任何 SUM 都不可能重复计数。
type ForecastKey struct {
	SparePartID uint64
	SectionCode string
}

// ForecastHistoryMap is ForecastKey → (period_month → samples_months)。
type ForecastHistoryMap map[ForecastKey]map[string]int

// SpareForecastRow is one report row: 备件 × 中心 × 月份 + 备件展示列。
type SpareForecastRow struct {
	SparePartID   uint64    `json:"spare_part_id"`
	PartCode      string    `json:"part_code"`
	PartName      string    `json:"part_name"`
	Unit          string    `json:"unit"`
	SectionCode   string    `json:"section_code"`
	PeriodMonth   string    `json:"period_month"`
	ActualQty     int       `json:"actual_qty"`
	ForecastQty   *int      `json:"forecast_qty"`
	Method        string    `json:"method"`
	Confidence    *float64  `json:"confidence"`
	SamplesMonths uint8     `json:"samples_months"`
	ComputedAt    time.Time `json:"computed_at"`
}

// ForecastQuery is the whitelisted filter set of the spare-consumption report.
//
// PRD-001 §2.3.3 之后它没有 HTTP 入口了（`GET /spare-forecasts` 已下线，FR-606
// 属二期），但 store 的累积 worker 与二期报表共用同一个 repo，所以端口方法保留。
//
// SectionCode 空 = 全域（所有中心行 + 未归属行一起返回）；它不是"取那条空串
// 行"，读侧没有任何派生行可取。
type ForecastQuery struct {
	SectionCode string
	PartID      uint64
	FromPeriod  string // YYYY-MM，含；空 = 不限
	ToPeriod    string // YYYY-MM，含；空 = 不限
	Limit       int    // 0 → 2000
	// Doms 是 T-51 P1-2 给聚合报表加的最后一个维度。
	//
	// 事实行 `mechops_spare_forecasts` 只有 (备件, section_code, 月份)，没有 dom
	// 列 —— 而 section_code 与 dom 之间没有函数依赖（§3.4 第一行）。所以这里
	// 与备件主数据同一个思路：用库位表当"路段 → 中心"的映射来源，
	//
	//	可见的事实行 = section_code IN (SELECT DISTINCT section_code
	//	                               FROM mechops_stock_locations
	//	                               WHERE dom <> '' [AND dom IN (?)])
	//
	// 取舍说清：**没有库位的路段**对受限调用者不可见（它在库位表里映射不到
	// 任何中心）。这是 fail-closed：宁可让 S 少看一个没有库位的路段，也不能
	// 把别中心的路段消耗聚合给他。超管（Doms==nil）不加这个谓词。
	Doms []string
}

// ---------------------------------------------------------------------------
// T-36 / FR-503 备件主数据、故障绑定与替代（mechops_spare_fault_bindings /
// mechops_spare_substitutes，第 31、32 张表）
// ---------------------------------------------------------------------------

// SpareMasterRepo 拥有 T-36 的两张关系表，以及主数据的写入面（R-36 的全部用例）。
//
// 为什么不并进 SpareRepo：SpareRepo 是 T-55 的**只读**取数端口（报表 + 月度
// 聚合 + 两个"存在性校验"）。把写方法塞进去会让 T-55 的 fake 必须实现一堆它
// 永远不调用的方法（见 routes_spare_test.go 里那些嵌入 nil 接口的 fake），
// 而"T-55 的读路径一行不改"这条约束在类型系统里就看不见了。
//
// 为什么 GetPart / GetLocation 在这里重复声明一次：T-36 的每个用例都要"先确认
// 这件备件/库位存在"。重复声明让 T-36 的用例只依赖**一个**端口，装配时少一个
// "忘了接 Spares"的陷阱；*store.Repo 同时实现两个接口，重复声明不产生第二份实现。
type SpareMasterRepo interface {
	// GetPart 按主键点查（只取未软删的行）。不存在 → errs.ErrNotFound。
	GetPart(ctx context.Context, id uint64) (*mechops.SparePart, error)
	// GetLocation 按主键点查（只取未软删的行）。不存在 → errs.ErrNotFound。
	GetLocation(ctx context.Context, id uint64) (*mechops.StockLocation, error)

	// CreatePart 插入主数据。**enabled=false 必须真的落库为 false**
	// （走 createHonoringEnabled，见 store/write_guards.go）。
	//
	// part_code 撞 uk_part_code（且命中的是活行）→ errs.ErrConflict；调用方据此
	// 回查既有行，拼出带"名称 + 状态"的 409。**绝不 upsert**：静默覆盖别人的
	// 名称与单位，会让历史领用记录指向一件"名字对不上的"备件。
	CreatePart(ctx context.Context, p *mechops.SparePart) error
	// UpdatePart 改白名单列（part_code / name / vendor / model / unit / enabled）。
	//
	// **不带 stock**：汇总列只读（R-37-9），它只能由"按明细重算"改变。
	// 行不存在 → errs.ErrNotFound；改了 part_code 且撞活行 → errs.ErrConflict。
	UpdatePart(ctx context.Context, p *mechops.SparePart) error
	// GetPartByCode 按业务键取**活行**（未软删）。不存在 → errs.ErrNotFound。
	//
	// 只返回活行是有意的：软删的行在 409 文案里没有意义（R-36-1 允许同编码
	// 重建），而把它一起返回会让调用方不得不自己判 delete_marker。
	GetPartByCode(ctx context.Context, code string) (*mechops.SparePart, error)
	// ListParts 是 GET /spare-parts 的分页读。
	ListParts(ctx context.Context, q SparePartQuery) ([]*mechops.SparePart, int64, error)

	// DiscontinuePart 写 discontinued_at（**幂等**：已停产的返回 false 且不改行）。
	// 第一返回值 = 本次是否真的写了。
	DiscontinuePart(ctx context.Context, id uint64, at time.Time) (bool, error)

	// StockTotal 返回每个备件的**实时**库存合计（SUM 分地点明细，不含软删行）。
	// 缺键 = 该备件在所有库位都没有行（= 0），不是错误。
	StockTotal(ctx context.Context, partIDs []uint64) (map[uint64]int, error)
	// LowStockLocations 数"低于下限的库位数"（min_qty > 0 且 qty < min_qty）。
	//
	// min_qty=0 的行不计入：0 表示"这个库位没设下限"，不是"下限为 0 所以永远
	// 不低"。把它算进去会让每个没配水位的库位都变成告警。
	LowStockLocations(ctx context.Context, partIDs []uint64) (map[uint64]int, error)
	// CountBindings 数一件备件绑了多少个故障（停产影响面用）。
	CountBindings(ctx context.Context, partID uint64) (int, error)
	// OpenOrderRefs 数"被多少**未完成**工单引用过"（停产影响面用）。
	//
	// 第二返回值 truncated：实现按 limit 扫描事件，扫满即无法给出准确数 ——
	// 这时必须如实上报而不是报一个偏小的数字（"被 3 张在途单引用"和"至少 3 张"
	// 是两句不同的话）。
	OpenOrderRefs(ctx context.Context, partID uint64, limit int) (int, bool, error)
	// RecountPartStock 按明细重算汇总列，返回 (before, after)。
	//
	// 端点属 T-37（设计 §3.2 的 RecountStock），但**存储方法属本切片**（§7.1
	// T36-2 的文件清单）：事务只在 store 层，而"读汇总 + 算明细 + 写汇总"必须
	// 是一个复合方法，否则两条语句之间会被别人的领用插进来。
	RecountPartStock(ctx context.Context, id uint64) (int, int, error)

	// CreateBinding 插入一条故障绑定。撞 uk_spare_binding → errs.ErrConflict。
	CreateBinding(ctx context.Context, b *mechops.SpareFaultBinding) error
	// DeleteBinding 软删一条绑定，**WHERE 带 spare_part_id**：归属校验与删除是
	// 同一条语句（分成"先查归属再删"会多一个 TOCTOU 窗口，而 404 与 204 的
	// 区别正是靠 RowsAffected）。不属于该备件 / 不存在 → errs.ErrNotFound。
	DeleteBinding(ctx context.Context, partID, bindingID uint64) error
	// ListBindings 是 GET /spare-parts/{id}/bindings（一场件备件的全部绑定）。
	ListBindings(ctx context.Context, partID uint64) ([]BindingRow, error)
	// ListBindingsByFault 是工单详情的反查：按 (类型, 子类型, 故障码) 取该换的件
	// 与单次用量（走 idx_fb_lookup）。Subtype 为空 = 只取"通用绑定"，不取所有
	// 子类型 —— 见 FaultQuery 的说明。
	ListBindingsByFault(ctx context.Context, q FaultQuery) ([]BindingRow, error)

	// CreateSubstitute 插入一条**有向**替代关系。撞 uk_spare_sub → errs.ErrConflict。
	// 实现**不**自动补反向关系（R-36-3）。
	CreateSubstitute(ctx context.Context, s *mechops.SpareSubstitute) error
	// GetSubstitute 点查（带 part_id 归属）。不存在 / 不属于该备件 → errs.ErrNotFound。
	GetSubstitute(ctx context.Context, partID, subID uint64) (*mechops.SpareSubstitute, error)
	// GetSubstituteEdge 按**边的两端**点查"partID 缺件时能不能用 altPartID 顶"。
	//
	// 领用路径要它（T-37）：`spare_part_id` 是实际拿走的件，`substitute_for_part_id`
	// 是本该用的件，于是这条边是 (本该用的 → 实际拿的)。按边点查而不是按 id：
	// 领用请求里只有两个备件 id，没有替代关系自己的 id。
	//
	// 不存在 → errs.ErrNotFound。领用侧把它翻成 400（"这两个件之间没有登记替代
	// 关系"）—— 不允许"自称替代"，否则任何件都能被声明成任何件的替代。
	GetSubstituteEdge(ctx context.Context, partID, altPartID uint64) (*mechops.SpareSubstitute, error)
	// UpdateSubstitute 改 compatibility / remark 两列（方向不可改）。
	UpdateSubstitute(ctx context.Context, s *mechops.SpareSubstitute) error
	// DeleteSubstitute 软删（带 part_id 归属校验，理由同 DeleteBinding）。
	DeleteSubstitute(ctx context.Context, partID, subID uint64) error
	// ListSubstitutes 按方向取关系：DirectionOut → part_id = 给定件；
	// DirectionIn → alt_part_id = 给定件。行里带替代件的展示列与状态。
	ListSubstitutes(ctx context.Context, partID uint64, direction string) ([]SubstituteRow, error)
	// PartQtyAt 返回一批备件在**某个库位**的数量（缺键 = 该库位没有这一行 = 0）。
	//
	// 不是 StockTotal 的变体：替代推荐问的是"这个柜还有没有"，跨库位求和会把
	// 另一个站点的库存算成本站有货，于是"缺件建议"给出一个走过去也拿不到的答案。
	PartQtyAt(ctx context.Context, locationID uint64, partIDs []uint64) (map[uint64]int, error)
}

// 替代关系的查询方向（GET /spare-parts/{id}/substitutes?direction=）。
//
// 两条边各有自己的索引：out 走 uk_spare_sub 的首列 part_id，in 走 idx_sub_alt。
// 用字符串而不是 bool：URL 上 ?direction=in 比 ?incoming=1 好读，而闭集校验
// 必须显式拒绝第三种取值（拼错的 "incoming" 若被当成 out，答案正好是反的）。
const (
	DirectionOut = "out"
	DirectionIn  = "in"
)

// IsValidDirection reports whether v is one of the 2 substitute query directions.
func IsValidDirection(v string) bool {
	return v == DirectionOut || v == DirectionIn
}

// SparePartQuery is the whitelisted filter set of GET /spare-parts.
//
// Q 同时匹配 part_code 与 name（含子串）：运维手上有的是"某个编码"或"某个
// 叫法"，让他先猜字段会多一次往返。Discontinued / Enabled 用指针：
// false 是**有意义的过滤值**（"只看停用的"），不能用零值表达"不过滤"。
type SparePartQuery struct {
	Page         Page
	Q            string
	Discontinued *bool
	Enabled      *bool
	// Doms 是 T-51 P1-2 的**存储侧**中心维度（见 dom_scope.go）：
	//   nil        → 不限中心（超管）
	//   非 nil     → 只看这些中心（空切片 = 匹配不到任何行）
	//
	// 备件主数据**没有 dom 列**（它是全局目录），所以这个维度是派生的：
	// "这件备件在我授权中心（库位 dom）里有水位行" —— 见 store.ListParts。
	Doms []string
}

// SparePartFilter 是 GET /spare-parts 的**调用方意图**（handler 只能传它）。
//
// 与 SparePartQuery 分开是为了让"handler 不能传 Doms"成为**类型**约束而不是
// 纪律（设计 §8.2 P1-2 的验收原文、§十 11）。同 OrderListFilter/OrderListQuery 先例。
type SparePartFilter struct {
	Page         Page
	Q            string
	Discontinued *bool
	Enabled      *bool
}

// SparePartQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func SparePartQueryFor(sc Scope, f SparePartFilter) SparePartQuery {
	return SparePartQuery{
		Page: f.Page, Q: f.Q, Discontinued: f.Discontinued, Enabled: f.Enabled,
		Doms: domPushdown(sc),
	}
}

// FaultQuery 是 GET /fault-bindings 的过滤集。
//
// Subtype 空串的含义与存储层一致：**不过滤**（DT-C-05）。接口文档与 400 文案
// 都只说 resource_type 与 fault_code 必填，subtype 可选 —— 所以"可选"必须
// 意味着"不填就不收窄"，否则 47 上 camera + camera_offline 不带 subtype 会得到
// 空集（带 subtype=dome 才有 1 条），现场读到的结论是"这台设备没有可换件"。
//
// 这里曾经是**刻意选的窄语义**（空串 = 只匹配 subtype=” 的"通用绑定"），
// 理由是宽匹配会把只有球机才用的件推荐给枪机工单。改宽的理由：那要求调用方
// **总是**带 subtype，而工单详情的设备子类型是可缺省的；缺省时回空集是最坏的
// 一种"我不知道"（它看起来像"查过了，没有"）。宽匹配的每一行都带着自己的
// subtype（BindingRow.Subtype），要收窄的调用方/前端自己筛即可。
type FaultQuery struct {
	ResourceType string
	Subtype      string
	FaultCode    string
}

// BindingRow 是一条故障绑定的读投影（含备件的展示列与三层状态）。
//
// 为什么要带上备件的 enabled / discontinued / deleted：R-36-1 的验收原文是
// "停用/停产的备件不再出现在故障推荐里"，而**软删**是第三种状态（"不可再被
// 引用"）。过滤在 biz 做（一处），但前端要能解释"为什么这条备件没推荐出来"，
// 所以三个标志必须都能读出来。
//
// PartDeleted 是 QA 验证发现的缺口补上的：投影里的 enabled / discontinued 来自
// LEFT JOIN 的备件行，而软删的行**仍然 join 得上**（SELECT 不过滤 delete_marker，
// 为了让维护视图看见孤儿绑定），于是不额外取这个标志时，一件已软删的备件在
// 投影里长得和"完全在用"一模一样。
type BindingRow struct {
	ID               uint64    `json:"id"`
	SparePartID      uint64    `json:"spare_part_id"`
	PartCode         string    `json:"part_code"`
	PartName         string    `json:"part_name"`
	Unit             string    `json:"unit"`
	PartEnabled      bool      `json:"part_enabled"`
	PartDiscontinued bool      `json:"part_discontinued"`
	PartDeleted      bool      `json:"part_deleted"`
	ResourceType     string    `json:"resource_type"`
	Subtype          string    `json:"subtype"`
	FaultCode        string    `json:"fault_code"`
	QtyPerRepair     int       `json:"qty_per_repair"`
	Note             string    `json:"note"`
	CreatedBy        uint64    `json:"created_by"`
	CreatedAt        time.Time `json:"created_at"`
}

// SubstituteRow 是一条替代关系的读投影。
//
// PartID/AltPartID 是**边的两端**（不是"这件备件"）：DirectionIn 查询时
// 给定件出现在 AltPartID 上，所以读方不能假设 PartID == 请求的那件备件。
//
// AltDeleted 与 BindingRow.PartDeleted 同一理由（QA 验证发现的缺口）。
type SubstituteRow struct {
	ID              uint64    `json:"id"`
	PartID          uint64    `json:"part_id"`
	AltPartID       uint64    `json:"alt_part_id"`
	AltPartCode     string    `json:"alt_part_code"`
	AltPartName     string    `json:"alt_part_name"`
	AltPartUnit     string    `json:"alt_part_unit"`
	AltEnabled      bool      `json:"alt_enabled"`
	AltDiscontinued bool      `json:"alt_discontinued"`
	AltDeleted      bool      `json:"alt_deleted"`
	Compatibility   string    `json:"compatibility"`
	Remark          string    `json:"remark"`
	CreatedBy       uint64    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
}

// ---------------------------------------------------------------------------
// T-37 / FR-504 两级库存、看板与领用（mechops_stock_movements /
// mechops_replenishments，第 33、34 张表）
// ---------------------------------------------------------------------------

// SpareStockRepo 是 T-37 的库存写入面 + 库位/水位/补货/流水的读面。
//
// 为什么又开一个端口（而不是并进 SpareMasterRepo 或 SpareRepo）：
//
//	SpareRepo（T-55）  只读取数：报表与月度聚合。它必须看不见任何写方法，
//	                   否则"T-55 的读路径一行不改"在类型系统里就没有保证了。
//	SpareMaster（T-36） 主数据与两张关系表：它管"这是什么件、能顶谁"。
//	SpareStock（T-37）  物账：某件在某库位有多少、被谁拿走、还欠多少。
//
// 三者的授权面也不同（T-51 要做 44 键行级过滤）：台账 / 物账 / 报表必须能
// 分开授，合并之后"只让他管台账、不让他动库存"这件事就表达不出来。
//
// **所有事务在本端口的实现里**（store 层），biz 只做校验与组装 —— 本接口
// 没有一处会暴露 gorm 或 Transaction，这也是分层的可检查之处。
type SpareStockRepo interface {
	// ---- 库位（R-37-1） ----
	//
	// CreateLocation 插入一个库位。**enabled=false 必须真的落库为 false**
	// （走 createHonoringEnabled，见 store/write_guards.go）：
	// location_code 撞 uk_sl_code（命中活行）→ errs.ErrConflict。
	CreateLocation(ctx context.Context, l *mechops.StockLocation) error
	// UpdateLocation 改白名单列（location_code / name / section_code /
	// location_type / site_id / enabled）。行不存在 → errs.ErrNotFound。
	UpdateLocation(ctx context.Context, l *mechops.StockLocation) error
	// ListLocations 是 GET /stock-locations 的分页读。
	ListLocations(ctx context.Context, q LocationQuery) ([]*mechops.StockLocation, int64, error)
	// ActiveStationAtSite 数"同一点位上还有几个在用的站级柜"（excludeID 排除
	// 自己，供 PATCH 用）。R-37-1 的"同一点位只能有一个在用的站级柜"本期**只有
	// biz 校验**（site_id 上没有唯一索引：存量可能已重复，加唯一索引会让滚动
	// 发布失败）。并发窗口的后果是歧义而不是错账，登记为设计 R-3。
	ActiveStationAtSite(ctx context.Context, siteID, excludeID uint64) (int, error)
	// UpstreamLocation 按 R-37-2 的边表取**一个**上级库位：
	//
	//	station / vehicle → 同中心的 center
	//	center            → group（集团库是全域的，不受 section 限制）
	//	group             → 没有上级（返回 errs.ErrNotFound）
	//
	// 多个候选时按 id ASC 取第一个（可复现），并把选中的库位原样返回 ——
	// 响应里带 from_location_id，选了哪一个用户看得见，不是隐式推断。
	UpstreamLocation(ctx context.Context, sectionCode, parentType string) (*mechops.StockLocation, error)

	// ---- 分地点水位（R-37-3） ----
	CreateLevel(ctx context.Context, l *mechops.SpareStockLevel) error
	UpdateLevel(ctx context.Context, l *mechops.SpareStockLevel) error
	GetLevel(ctx context.Context, id uint64) (*mechops.SpareStockLevel, error)
	ListLevels(ctx context.Context, q LevelQuery) ([]LevelRow, int64, error)
	SetKanban(ctx context.Context, id uint64, state string) error

	// ---- 领用（R-37-4 / R-37-5 / R-37-6） ----
	//
	// LoadIssueContext 一次取回一批备件与库位（两条 IN 查询，不是每行两次
	// 点查）：≤20 行 × 2 次往返在领用这条热路径上是 40 次 RTT，而领用的
	// 验收要求是"3 秒内知道扣成功了没有"。
	LoadIssueContext(ctx context.Context, partIDs, locationIDs []uint64) (*IssueContext, error)
	// IssueParts 是**唯一的事务复合方法**：一个事务里逐行条件扣减 → 写流水
	// → 写 part_issued 事件 → 回填 event_id → 同步汇总列。任一库位不足即整单
	// 失败（返回 *ShortageError，五维回滚见设计 §5.1）。
	IssueParts(ctx context.Context, w IssueWrite) (*IssueResult, error)

	// ---- 补货（R-37-7 / R-37-8） ----
	//
	// OpenReplenishment 是扫码空箱：已有未完成需求时**返回既有那一条**
	// （existing=true，200 幂等），否则建一条并把 kanban 置 empty。
	// 一个事务：`uk_repl_open` 兜并发，冲突后回查既有行。
	OpenReplenishment(ctx context.Context, w OpenReplenishmentWrite) (*ReplenishmentRow, bool, error)
	// CreateTransfer 是人工调拨/入库登记：一次成交（state=fulfilled），
	// 出库侧扣减与入库侧增加在**同一事务**内，任一侧不足整单失败。
	CreateTransfer(ctx context.Context, w TransferWrite) (*ReplenishmentRow, error)
	// ReceiveReplenishment 登记到货：received_qty 累加，达到需求量即
	// state=fulfilled + open_key=NULL + fulfilled_at；部分入库保留 open。
	ReceiveReplenishment(ctx context.Context, w ReceiveWrite) (*ReplenishmentRow, error)
	GetReplenishment(ctx context.Context, id uint64) (*ReplenishmentRow, error)
	ListReplenishments(ctx context.Context, q ReplenishmentQuery) ([]ReplenishmentRow, int64, error)

	// ---- 流水（R-37-10）与待换回（R-36-4） ----
	ListStockMovements(ctx context.Context, q MovementQuery) ([]MovementRow, int64, error)
	// HasUnreplacedEmergency 取这张工单上"领了应急替代件但还没换回"的流水。
	// 空切片 = 可以关单；非空 = 关单门禁拦下（设计 §9 R-2）。
	HasUnreplacedEmergency(ctx context.Context, orderID uint64) ([]UnreplacedEmergency, error)
	// Movement 点查**一条**库存流水（含备件/库位展示列）。不存在 → errs.ErrNotFound。
	//
	// 为什么值得为"一次读"开一个端口方法：`replace-back` 必须在**写之前**知道
	// 这条流水属于哪张工单，才能做 dom 校验（D-6：它是关单门禁的唯一出口，
	// 不能"任何持 orders:write 的人都能替别的中心销账"）。靠列表接口 + 过滤
	// 字段去凑这件事，会让"点查一条"变成"取回一页再筛"—— 归属校验的输入
	// 不该是一条**可能被分页截断**的查询结果。
	Movement(ctx context.Context, id uint64) (*MovementRow, error)

	// HasOpenStocktake 报告"这次领用会不会撞上一张进行中的盘点"（设计 §5.4④）。
	//
	// 为什么这件事必须由库存端口回答（而不是 StocktakeRepo）：问它的人是
	// `IssueParts` —— 领用路径。给领用再挂第二个端口，会让"库存端口装了、
	// 盘点端口没装"的部署在领用上前提校验静默缺失。返回 nil = 没有。
	//
	// `sectionCodes` 是本次领用**所有明细行库位**所属的中心（去重、已剔除空串）。
	// 判据是
	//
	//	state=draft AND superseded_by IS NULL AND delete_marker=0
	//	AND (scope_all=1 OR section_code IN (?))
	//
	// **这是对设计 §5.4④ 的一次刻意收窄（G-1）**：设计只写了"全库盘点期间禁止
	// 领件"，字面实现成 `scope_all=1` 会漏掉两种真实损失 —— ①局部盘点冻结的
	// book_qty 在录入期间被领用，提交必然 409，用户白盘一遍；②`excluded` 行与
	// 盘盈行的库存变动连 409 都发现不了（它们不参与对账），盘点结论会与实物不符
	// 且无任何告警。收窄的方向是"同中心内可能多封一点"，代价明确（等人提交或
	// 让库管放弃那张单，错误里给了两个动作），而漏封的代价是一次静默的错账。
	// 完整推理见 store 側的实现注释。
	HasOpenStocktake(ctx context.Context, sectionCodes []string) (*OpenStocktakeRef, error)

	// MarkReplacedBack 写 replaced_back_at（"我已经把它换回原型号了"）。
	//
	// 为什么必须有这个出口：R-36-4 要求"未换回不允许关单"，而没有写入口的
	// 门禁等于把工单永久锁死 —— 那是比不做门禁更糟的结果（既有代码在
	// DedupeBypass 的注释里已经裁定过同一条：无出口的硬拒绝会把用户卡死）。
	//
	// 幂等：已经换回过的再调一次返回现状（不是 409），见实现注释。
	MarkReplacedBack(ctx context.Context, movementID uint64, at time.Time) (*MovementRow, error)
}

// LocationQuery 是 GET /stock-locations 的过滤集。
//
// Enabled 用指针：false 是**有意义的过滤值**（"只看停用的"），零值表达不了
// "不过滤"（同 SparePartQuery 的既定做法）。
type LocationQuery struct {
	Page
	SectionCode string
	Type        string
	Enabled     *bool
	// Doms 是 T-51 P1-1/P1-2 的中心维度（直接落在 `mechops_stock_locations.dom`
	// 这一列上，见 dom_scope.go）。nil = 不限（超管），非 nil = 只看这些中心；
	// 两种形态下 `dom=''` 的行都不出现。
	//
	// ⚠️ 内部调用（locationParents）也要传：父节点索引漏了它就是"父节点在别的
	// 中心"这种半截不一致。
	Doms []string
}

// StockLocationFilter 是 GET /stock-locations 的调用方意图（不含 Doms）。
type StockLocationFilter struct {
	Page
	SectionCode string
	Type        string
	Enabled     *bool
}

// StockLocationQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func StockLocationQueryFor(sc Scope, f StockLocationFilter) LocationQuery {
	return LocationQuery{
		Page: f.Page, SectionCode: f.SectionCode, Type: f.Type, Enabled: f.Enabled,
		Doms: domPushdown(sc),
	}
}

// LevelQuery 是 GET /stock-levels 的过滤集。
//
// BelowMin 也是指针：`below_min=false` 是"只看不缺的"，与"不过滤"不同。
type LevelQuery struct {
	Page
	PartID      uint64
	LocationID  uint64
	SectionCode string
	BelowMin    *bool
	// Doms 走"备件→库位 (location_id)"下推（设计 §3.4）：store.ListLevels 已有
	// `LEFT JOIN mechops_stock_locations AS s`，谓词落在 s.dom 上。
	Doms []string
}

// StockLevelFilter 是 GET /stock-levels 的调用方意图（不含 Doms）。
type StockLevelFilter struct {
	Page
	PartID      uint64
	LocationID  uint64
	SectionCode string
	BelowMin    *bool
}

// StockLevelQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func StockLevelQueryFor(sc Scope, f StockLevelFilter) LevelQuery {
	return LevelQuery{
		Page: f.Page, PartID: f.PartID, LocationID: f.LocationID,
		SectionCode: f.SectionCode, BelowMin: f.BelowMin,
		Doms: domPushdown(sc),
	}
}

// LevelRow 是一条分地点水位的读投影（含备件与库位的展示列）。
//
// Low 在 SQL 里算不出来（要 `min_qty > 0 AND qty < min_qty` 两个条件，
// 而 Go 侧反正要渲染这一行），所以由 biz 用 Qty/MinQty 派生 —— 派生规则
// 只写一处（LevelRow.Low()），避免列表、详情、看板各写一遍而其中一处漏掉
// `min_qty > 0`（min_qty=0 表示"没设下限"，不是"下限为 0 所以永远不低"）。
type LevelRow struct {
	ID           uint64 `json:"id"`
	PartID       uint64 `json:"part_id"`
	PartCode     string `json:"part_code"`
	PartName     string `json:"part_name"`
	Unit         string `json:"unit"`
	PartEnabled  bool   `json:"part_enabled"`
	Discontinued bool   `json:"discontinued"`
	// PartDeleted = 主数据已被软删/物理删除。它与 Discontinued 是**三件不同的
	// 事**（R-8 的三态）：停产 = 不再采购、停用 = 不再是有效主数据、删除 =
	// 不可再被引用。水位行照常返回（它携带的是真实库存，藏起来只会造出无法
	// 解释的账实差异），但前端要能把"这件备件已经没有了"与"还在、只是停产/
	// 停用"分开画（D-5：投影不许把缺失的主数据兜成"启用"）。
	PartDeleted   bool   `json:"part_deleted"`
	LocationID    uint64 `json:"location_id"`
	LocationCode  string `json:"location_code"`
	LocationType  string `json:"location_type"`
	SectionCode   string `json:"section_code"`
	LocationAlive bool   `json:"location_enabled"`
	Qty           int    `json:"qty"`
	MinQty        int    `json:"min_qty"`
	MaxQty        int    `json:"max_qty"`
	ReorderPoint  int    `json:"reorder_point"`
	KanbanState   string `json:"kanban_state"`
	// Low 是 R-37-3 的"低于下限"标志（页面上的黄标）。派生值、不落库：
	// 落一列的话它与 qty/min_qty 就有机会不一致，而不一致时没人知道该信哪个。
	Low       bool      `json:"low"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ComputeLow 是 Low 的**唯一**判定：`min_qty > 0 && qty < min_qty`。
//
// `MinQty > 0` 是必要条件：min_qty=0 表示"这个库位没设下限"，不是"下限是 0
// 所以永远不低"。不排除它的后果是每个没配水位的库位都进告警，于是这个数字
// 在页面上一律等于"库位数"，没人会再看它。
func (r LevelRow) ComputeLow() bool { return r.MinQty > 0 && r.Qty < r.MinQty }

// IssueContext 是领用前置校验用的一次性取数（备件 + 库位）。
//
// 缺键 = 不存在（或已软删）。**不用 ErrNotFound 表达**：调用方要一次性把
// "哪几行的备件不存在、哪几行的库位不存在"一起报出来 —— 一行一个 404 会让
// 用户改一条提交一次，而 20 行的单子最坏要来回 20 趟。
type IssueContext struct {
	Parts     map[uint64]*mechops.SparePart
	Locations map[uint64]*mechops.StockLocation
}

// IssueLine 是一条已经过 biz 校验、可以交给存储层的领用行。
//
// PartCode / LocationCode / SectionCode 在这里冗余带上：不足时拼 409 的
// details 要用它们，而那时事务已经在回滚路径上 —— 再回查一次主数据既慢
// 又可能查不到（并发软删）。
type IssueLine struct {
	LineNo              int
	PartID              uint64
	PartCode            string
	LocationID          uint64
	LocationCode        string
	Qty                 int
	SubstituteForPartID uint64
	ReplaceBackDueAt    *time.Time
	// ConfirmAdapted 表示这一行的「需改造」替代件已经过班组长确认（R-36-5）。
	//
	// 它必须一路传到存储层，因为 PRD 的验收原文是"工单内须留改造记录"：只有
	// biz 知道"确认过了"，而**留痕的落点是事件 Note**（不新增列 —— 一列
	// `confirmed_by` 会造出"谁确认的"的第二份事实，而事件链本来就是这件事的
	// 唯一时间线）。
	ConfirmAdapted bool
	Note           string
}

// IssueWrite 是一次领用的全部写入参数（一个事务的入参）。
type IssueWrite struct {
	OrderID     uint64
	OrderNo     string
	OrderStatus string
	ActorID     uint64
	ActorName   string
	Note        string
	Lines       []IssueLine
}

// IssueLineResult 是一行领用的结果（扣减后的库位数量 + 落下的流水 id）。
type IssueLineResult struct {
	LineNo     int    `json:"line_no"`
	PartID     uint64 `json:"spare_part_id"`
	LocationID uint64 `json:"location_id"`
	Qty        int    `json:"qty"`
	QtyAfter   int    `json:"qty_after"`
	MovementID uint64 `json:"movement_id"`
	EventID    uint64 `json:"event_id"`
	// ConfirmAdapted 回显"这一行的改造替代是经确认的"（R-36-5 的留痕要求）。
	// 回显而不是只写进事件 Note：审计与响应都要能回答"这次领用里哪一行是
	// 需要改造的替代件、有没有人点头"。
	ConfirmAdapted bool `json:"confirm_adapted,omitempty"`
}

// IssueResult 是成功领用的结果。
//
// Events 与 Lines 一一对应且**顺序即请求序**：每行一条 part_issued 事件是
// R-37-6 的硬要求（T-55 的月度聚合按事件累加，多行合并成一条会少算消耗）。
type IssueResult struct {
	Events []*mechops.WorkOrderEvent `json:"-"`
	Lines  []IssueLineResult         `json:"lines"`
	// StockMismatch 是本次涉及的各备件"汇总列 − 明细之和"，在同一事务内算出。
	// 成功路径上它必须恒为 0（R-37-6 的可断言项）；非 0 说明有人绕过写路径
	// 改过 stock（诊断信息，不是本次领用失败的原因）。
	StockMismatch map[uint64]int `json:"stock_mismatch,omitempty"`
}

// OpenReplenishmentWrite 是扫码空箱的入参。
type OpenReplenishmentWrite struct {
	// ReplCode 由 biz 生成（调用方给不出唯一单号）。
	ReplCode       string
	PartID         uint64
	PartCode       string
	ToLocationID   uint64
	FromLocationID uint64
	RequestedQty   int
	LevelID        uint64
	Source         string
	Note           string
	CreatedBy      uint64
	ActorName      string
}

// TransferWrite 是人工调拨/入库登记的入参（一次成交）。
type TransferWrite struct {
	PartID         uint64
	PartCode       string
	FromLocationID uint64
	FromCode       string
	ToLocationID   uint64
	ToCode         string
	Qty            int
	Note           string
	CreatedBy      uint64
	ActorName      string
	// ReplCode 由 biz 生成（调用方给不出唯一单号），store 原样写库。
	ReplCode string
}

// ReceiveWrite 是到货登记的入参。
type ReceiveWrite struct {
	ReplenishmentID uint64
	Qty             int
	ActorName       string
	Note            string
}

// ReplenishmentQuery 是 GET /replenishments 的过滤集。
//
// ExcludeRetiredParts 由 biz 在"只看 open"时置位（D-3 口径）：补货**建议**里
// 不能出现停用 / 停产的件（那两类的语义都是"不再是有效主数据 / 不再采购"），
// 但历史单据必须照常可见 —— 所以它不是无条件过滤，而是"看建议时"才过滤。
type ReplenishmentQuery struct {
	Page
	State               string
	PartID              uint64
	ToLocationID        uint64
	ExcludeRetiredParts bool
	// Doms 走**去向库位**（`to_location_id`）下推：一条补货单属于"货要去的那
	// 个柜子"所在中心。来源库位（集团库是全域的）不参与判定 —— 用 from 判的话，
	// 从集团库发往 A 中心的单会因为"集团库属于谁"而反复横跳。
	Doms []string
}

// ReplenishmentFilter 是 GET /replenishments 的调用方意图（不含 Doms）。
type ReplenishmentFilter struct {
	Page
	State        string
	PartID       uint64
	ToLocationID uint64
}

// ReplenishmentQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
//
// ExcludeRetiredParts 不在这里设：它是"只看 open"时由用例推导出来的**业务**
// 条件（D-3），与中心维度无关。
func ReplenishmentQueryFor(sc Scope, f ReplenishmentFilter) ReplenishmentQuery {
	return ReplenishmentQuery{
		Page: f.Page, State: f.State, PartID: f.PartID, ToLocationID: f.ToLocationID,
		Doms: domPushdown(sc),
	}
}

// ReplenishmentRow 是补货单的读投影。
type ReplenishmentRow struct {
	ID               uint64     `json:"id"`
	ReplCode         string     `json:"repl_code"`
	PartID           uint64     `json:"part_id"`
	PartCode         string     `json:"part_code"`
	PartName         string     `json:"part_name"`
	Unit             string     `json:"unit"`
	PartDiscontinued bool       `json:"part_discontinued"`
	FromLocationID   uint64     `json:"from_location_id"`
	FromLocationCode string     `json:"from_location_code"`
	ToLocationID     uint64     `json:"to_location_id"`
	ToLocationCode   string     `json:"to_location_code"`
	RequestedQty     int        `json:"requested_qty"`
	ReceivedQty      int        `json:"received_qty"`
	State            string     `json:"state"`
	Source           string     `json:"source"`
	Note             string     `json:"note"`
	CreatedBy        uint64     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	FulfilledAt      *time.Time `json:"fulfilled_at,omitempty"`
}

// Progress 是 R-37-8 的"已到 N/M"（部分入库时需求保留并显示进度）。
func (r ReplenishmentRow) Progress() string {
	return strconv.Itoa(r.ReceivedQty) + "/" + strconv.Itoa(r.RequestedQty)
}

// MovementQuery 是 GET /stock-movements 的过滤集。
//
// Unreplaced 也是指针：`unreplaced=true` 就是"待换回清单"（R-36-4 的待办），
// 而 false 是"只看已换回的"，与"不过滤"三者互不相同。
type MovementQuery struct {
	Page
	PartID       uint64
	LocationID   uint64
	MovementType string
	SourceNo     string
	Unreplaced   *bool
	From         *time.Time
	To           *time.Time
	// Doms 走流水的库位（`location_id` → `mechops_stock_locations.dom`）。
	// 流水是 append-only 的事实行，没有软删、也没有自己的中心列。
	Doms []string
}

// MovementFilter 是 GET /stock-movements 的调用方意图（不含 Doms）。
type MovementFilter struct {
	Page
	PartID       uint64
	LocationID   uint64
	MovementType string
	SourceNo     string
	Unreplaced   *bool
	From         *time.Time
	To           *time.Time
}

// MovementQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func MovementQueryFor(sc Scope, f MovementFilter) MovementQuery {
	return MovementQuery{
		Page: f.Page, PartID: f.PartID, LocationID: f.LocationID,
		MovementType: f.MovementType, SourceNo: f.SourceNo, Unreplaced: f.Unreplaced,
		From: f.From, To: f.To,
		Doms: domPushdown(sc),
	}
}

// MovementRow 是一条库存流水的读投影（含备件与库位的展示列）。
type MovementRow struct {
	ID                  uint64     `json:"id"`
	PartID              uint64     `json:"part_id"`
	PartCode            string     `json:"part_code"`
	PartName            string     `json:"part_name"`
	LocationID          uint64     `json:"location_id"`
	LocationCode        string     `json:"location_code"`
	DeltaQty            int        `json:"delta_qty"`
	QtyAfter            int        `json:"qty_after"`
	MovementType        string     `json:"movement_type"`
	SourceType          string     `json:"source_type"`
	SourceID            uint64     `json:"source_id"`
	SourceNo            string     `json:"source_no"`
	WorkOrderEventID    *uint64    `json:"work_order_event_id,omitempty"`
	SubstituteForPartID *uint64    `json:"substitute_for_part_id,omitempty"`
	ReplaceBackDueAt    *time.Time `json:"replace_back_due_at,omitempty"`
	ReplacedBackAt      *time.Time `json:"replaced_back_at,omitempty"`
	ActorID             *uint64    `json:"actor_id,omitempty"`
	ActorName           string     `json:"actor_name"`
	CreatedAt           time.Time  `json:"created_at"`
}

// Unreplaced 报告这一行是否仍是一条未换回的应急替代领用。
func (r MovementRow) Unreplaced() bool {
	return r.ReplaceBackDueAt != nil && r.ReplacedBackAt == nil
}

// UnreplacedEmergency 是一条"待换回"事实（关单门禁与待办列表共用）。
type UnreplacedEmergency struct {
	MovementID uint64    `json:"movement_id"`
	OrderID    uint64    `json:"order_id"`
	PartID     uint64    `json:"spare_part_id"`
	PartCode   string    `json:"part_code"`
	PartName   string    `json:"part_name"`
	Qty        int       `json:"qty"`
	LocationID uint64    `json:"location_id"`
	DueAt      time.Time `json:"replace_back_due_at"`
	Overdue    bool      `json:"overdue"`
}

// ---------------------------------------------------------------------------
// T-38 / FR-505 盘点与账面变动 409（mechops_stocktakes /
// mechops_stocktake_items，第 35、36 张表）
// ---------------------------------------------------------------------------

// StocktakeRepo 是 T-38 的盘点面：建单冻结、分批录入、提交对账、重开、台账。
//
// 与 SpareStockRepo 分开的理由同前两个端口：盘点的**写权限面**与日常领用/补货
// 不同（R-38-10 只有库管角色能建单与提交），而 T-51 的 44 键要能把它们分开授。
//
// **事务只在本端口的实现里**（store 层）：建单（建单 + 冻结明细）、提交
// （对账 + 调库存 + 置状态）、重开（建新单 + 标记旧单）各是一个复合方法。
type StocktakeRepo interface {
	// CountStocktakeRows 数"这个范围会生成多少行"（R-6 的规模闸）。
	//
	// 只读、与 CreateStocktakeTx 用**同一条**范围解析（同一个函数），否则
	// 预览说 120 行、建单选 1200 行，而用户正是靠那个数字决定要不要二次确认。
	CountStocktakeRows(ctx context.Context, spec StocktakeScope) (int, error)

	// CreateStocktakeTx 建单并**冻结**每一个 (件, 库位) 的账面数（R-38-1）。
	//
	// 一个事务：建单头 + 分批插入明细（单批 stocktakeInsertBatch 行，仍在同一
	// 事务内）。范围解析出 0 行 → errs.ErrInvalid（一张空单没有任何意义，而
	// "建成功但没行"会让人以为盘完了）。
	CreateStocktakeTx(ctx context.Context, w CreateStocktakeWrite) (*StocktakeDetail, error)

	ListStocktakes(ctx context.Context, q StocktakeQuery) ([]StocktakeRow, int64, error)
	GetStocktake(ctx context.Context, id uint64) (*StocktakeDetail, error)
	// ListStocktakeItems 是明细列表（带备件/库位的**fail-closed** 三态投影）。
	ListStocktakeItems(ctx context.Context, q StocktakeItemQuery) ([]StocktakeItemRow, int64, error)

	// PatchItems 批量保存草稿（R-38-2 的"可反复保存"）。
	//
	// **不动任何库存数字**（R-38-7 的可断言项）：只有 actual_qty / state /
	// diff_reason / note 四列会变。
	PatchItems(ctx context.Context, w PatchItemsWrite) (*StocktakeDetail, error)
	// CreateItem 建盘盈行（R-38-3：账面 0、实盘 > 0）。
	//
	// 它是"历史账实不符"与"退料无门"的**唯一纠正入口**，不许删掉。
	CreateItem(ctx context.Context, w CreateItemWrite) (*StocktakeDetail, error)
	// SetItemState 把一行置为 excluded（R-38-4 的"标记未盘并排除"）。
	SetItemState(ctx context.Context, w ItemStateWrite) (*StocktakeDetail, error)

	// SubmitStocktakeTx 是提交：对账 + 调库存，一个事务（设计 §5.2）。
	//
	// 两条拒绝语义由返回的错误类型区分：
	//	*UnenteredError   有未盘行       → 400 mechops.stocktake_unentered
	//	*BookChangedError 账面已变动     → 409 mechops.stocktake_book_changed
	// 后者必须**整单**失败（不是逐行接受），且原单一个字段都不改。
	SubmitStocktakeTx(ctx context.Context, w SubmitStocktakeWrite) (*StocktakeDetail, error)

	// ReopenStocktakeTx 是 409 之后的动作①：按当前账面重开一张新单，
	// **继承原单已录的实盘数**（R-38-6），并把原单标记 superseded_by。
	//
	// 保留实盘数是这个动作存在的全部意义 —— 不保留就退化成"重新盘一次"，
	// 用户半天的录入白做。
	ReopenStocktakeTx(ctx context.Context, w ReopenStocktakeWrite) (*StocktakeDetail, error)

	// DeleteStocktake 软删一张草稿（409 之后的动作②）。已提交 → errs.ErrConflict。
	DeleteStocktake(ctx context.Context, id uint64) error

	// StocktakeSummary 是差异台账（R-38-9）：按中心 + 时间段 + 原因聚合。
	StocktakeSummary(ctx context.Context, q StocktakeSummaryQuery) ([]StocktakeSummaryRow, error)
}

// StocktakeScope 是盘点范围（Q-6 的三选一，本期"库位 + 备件分类"降级为
// part_ids 显式清单 —— mechops_spare_parts 没有 category 列，登记 R-8）。
//
// 四个字段是**与**关系：同时给 location_ids 与 part_ids 就是"这些库位里的这些件"。
// All=true 时忽略其余三个（全库），并要求 confirm_all。
type StocktakeScope struct {
	LocationIDs []uint64
	PartIDs     []uint64
	All         bool
	// SectionCode 是额外的中心过滤（空串 = 不限）。它不进 scope_json 的语义
	// 定义，但落在 stocktakes.section_code 列上供列表/台账按中心筛。
	SectionCode string
}

// IsEmpty 报告范围是否为空（全空 → 400：一张什么都不盘的单没有意义）。
func (s StocktakeScope) IsEmpty() bool {
	return !s.All && len(s.LocationIDs) == 0 && len(s.PartIDs) == 0 && s.SectionCode == ""
}

// CreateStocktakeWrite 是建单的入参（事务内完成"建单 + 冻结明细"）。
type CreateStocktakeWrite struct {
	TakeCode  string
	Scope     StocktakeScope
	ScopeJSON string
	CreatedBy uint64
}

// StocktakeQuery 是 GET /stocktakes 的过滤集。
type StocktakeQuery struct {
	Page
	SectionCode string
	State       string
	From        *time.Time
	To          *time.Time
	// Doms 是派生的中心维度：盘点单**没有 dom 列**（只有 section_code，而与
	// dom 之间没有函数依赖）。派生口径（写死在这里，实现与测试都照它）：
	//
	//	一张盘点单属于哪些中心 = 它的**明细行所在库位**（`mechops_stocktake_items.
	//	location_id` → `mechops_stock_locations.dom`）的集合。
	//
	// 为什么是明细而不是建单时的 section_code：明细才是"这次盘了哪几个柜子"的
	// 事实，而 section_code 是路段码（一个路段可能跨中心、也可能没有中心）。
	// 代价：**还没有明细的草稿单**对受限调用者不可见（它还没有任何库位）——
	// 这是 fail-closed 的那个方向，且新建草稿单的响应来自 CreateStocktake 的
	// 返回值（不走列表），所以不影响"建完就看得见"。
	Doms []string
}

// StocktakeFilter 是 GET /stocktakes 的调用方意图（不含 Doms）。
//
// 原名 StocktakeQueryInput：T-51 P1-2 把它改成 Filter，与库存/流水同一套两层
// 分离（handler 只能传 Filter，Doms 由 StocktakeQueryFor 注入）。
type StocktakeFilter struct {
	Page
	SectionCode string
	State       string
	From        *time.Time
	To          *time.Time
}

// StocktakeQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func StocktakeQueryFor(sc Scope, f StocktakeFilter) StocktakeQuery {
	return StocktakeQuery{
		Page: f.Page, SectionCode: f.SectionCode, State: f.State, From: f.From, To: f.To,
		Doms: domPushdown(sc),
	}
}

// StocktakeRow 是盘点单的列表投影。
type StocktakeRow struct {
	ID             uint64     `json:"id"`
	TakeCode       string     `json:"take_code"`
	SectionCode    string     `json:"section_code"`
	ScopeAll       bool       `json:"scope_all"`
	State          string     `json:"state"`
	LineCount      int        `json:"line_count"`
	CountedCount   int        `json:"counted_count"`
	UnenteredCount int        `json:"unentered_count"`
	ExcludedCount  int        `json:"excluded_count"`
	CreatedBy      uint64     `json:"created_by"`
	SubmittedBy    *uint64    `json:"submitted_by,omitempty"`
	SubmittedAt    *time.Time `json:"submitted_at,omitempty"`
	SupersededBy   *uint64    `json:"superseded_by,omitempty"`
	// ElapsedSpan 是"建单到提交的跨度"，**不是人工工时**（R-10 的产品口径）。
	// 字段名刻意不叫 duration：它含分批录入的自然间隔，读成工时会低估效率。
	ElapsedSpanSeconds *int64    `json:"elapsed_span_seconds,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

// StocktakeDetail 是单据详情（头 + 统计 + 相符率）。
//
// 相符率**不落库**、每次由明细现算（R-38-8）：同一张已提交单据任何时候重算都
// 得同一数字。DenominatorNote 随响应返回，页面照抄，避免两端各写一遍口径。
type StocktakeDetail struct {
	StocktakeRow
	// Rate 是百分比（保留 1 位小数）。分母 = counted 行数（含盘盈行），
	// 不含 excluded —— 见 StocktakeRateDenominatorNote。
	Rate            float64 `json:"rate"`
	DenominatorNote string  `json:"rate_denominator_note"`
	// DiffLines 是"有差异的行数"（counted 且 actual != book），供页面直接显示。
	DiffLines int `json:"diff_lines"`
}

// StocktakeItemQuery 是 GET /stocktakes/{id}/items 的过滤集。
type StocktakeItemQuery struct {
	Page
	StocktakeID uint64
	State       string
	// Doms 与 StocktakeQuery 同一个派生口径（明细行的库位 dom）。它有两个用处：
	//   ① 列表侧（`GET /stocktakes/{id}/items`）与单据详情同一条判据；
	//   ② biz.requireStocktakeInCentre 用 `PageSize:1` 的 total 回答"这张单
	//      有没有一条明细落在我的中心里"—— 单行判定与列表共用同一句 SQL。
	Doms []string
}

// StocktakeItemRow 是明细的读投影。
//
// 备件与库位的三个状态标志**全部 fail-closed**（D-5 的口径）：主数据缺失时
// `part_enabled=false` / `part_deleted=true`，绝不把一件查不到的件投影成"在用在
// 启用"。盘点明细尤其不能藏行 —— 它携带的是实物账，藏起来会让"账上有、系统
// 没有这一行"变成不可解释的差异。
type StocktakeItemRow struct {
	ID               uint64 `json:"id"`
	StocktakeID      uint64 `json:"stocktake_id"`
	PartID           uint64 `json:"part_id"`
	PartCode         string `json:"part_code"`
	PartName         string `json:"part_name"`
	Unit             string `json:"unit"`
	PartEnabled      bool   `json:"part_enabled"`
	PartDiscontinued bool   `json:"part_discontinued"`
	PartDeleted      bool   `json:"part_deleted"`
	LocationID       uint64 `json:"location_id"`
	LocationCode     string `json:"location_code"`
	LocationEnabled  bool   `json:"location_enabled"`
	LocationDeleted  bool   `json:"location_deleted"`
	BookQty          int    `json:"book_qty"`
	ActualQty        *int   `json:"actual_qty"`
	State            string `json:"state"`
	DiffReason       string `json:"diff_reason"`
	Note             string `json:"note"`
	// DiffQty 只在 counted 行上有意义（未录入与排除行都是 nil）。
	DiffQty *int `json:"diff_qty"`
	// Direction 是 shortage / surplus / ""（无差异）。
	Direction string    `json:"direction"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PatchItemsWrite 是批量保存草稿的入参。
type PatchItemsWrite struct {
	StocktakeID uint64
	Items       []StocktakeItemPatch
	ActorID     uint64
}

// StocktakeItemPatch 是一行的草稿修改（指针语义：nil = 不动）。
type StocktakeItemPatch struct {
	ItemID     uint64
	ActualQty  *int
	DiffReason *string
	Note       *string
}

// CreateItemWrite 是建盘盈行的入参（book_qty 取当下真实账面，通常是 0）。
//
// DiffReason 与 Note **至少一个非空**（ISSUE-T38-04 的规则在 biz 里判）：
// 盘盈行凭空给账面加量，一行没有归因的加量事后无法解释。这里不重复校验 ——
// store 只负责落库，规则只有一处实现才不会两边打架。
type CreateItemWrite struct {
	StocktakeID uint64
	PartID      uint64
	LocationID  uint64
	ActualQty   int
	DiffReason  string
	Note        string
}

// ItemStateWrite 是"标记未盘并排除"的入参。
type ItemStateWrite struct {
	StocktakeID uint64
	ItemID      uint64
	State       string
}

// SubmitStocktakeWrite 是提交的入参。
type SubmitStocktakeWrite struct {
	StocktakeID uint64
	SubmittedBy uint64
	Now         time.Time
}

// ReopenStocktakeWrite 是重开的入参（原单 + 新单号 + 操作人）。
type ReopenStocktakeWrite struct {
	StocktakeID uint64
	TakeCode    string
	CreatedBy   uint64
	Now         time.Time
}

// StocktakeSummaryQuery 是差异台账的过滤集。
type StocktakeSummaryQuery struct {
	SectionCode string
	From        *time.Time
	To          *time.Time
	Reason      string
	// Doms 与 StocktakeQuery 同一个派生口径（按明细行的库位 dom 判）：
	// 差异台账是同一批盘点单的另一种投影，两处口径不同就等于"列表看不见的
	// 单据在台账里能查到"。
	Doms []string
}

// StocktakeSummaryFilter 是 GET /stocktakes/summary 的调用方意图（不含 Doms）。
type StocktakeSummaryFilter struct {
	SectionCode string
	Reason      string
	From        *time.Time
	To          *time.Time
}

// StocktakeSummaryQueryFor 把 handler 的过滤意图 + Scope 合成存储查询。
func StocktakeSummaryQueryFor(sc Scope, f StocktakeSummaryFilter) StocktakeSummaryQuery {
	return StocktakeSummaryQuery{
		SectionCode: f.SectionCode, Reason: f.Reason, From: f.From, To: f.To,
		Doms: domPushdown(sc),
	}
}

// StocktakeSummaryRow 是一行台账（按盘点单聚合，附差异原因分布）。
type StocktakeSummaryRow struct {
	StocktakeID        uint64     `json:"stocktake_id"`
	TakeCode           string     `json:"take_code"`
	SectionCode        string     `json:"section_code"`
	SubmittedAt        *time.Time `json:"submitted_at,omitempty"`
	CreatedBy          uint64     `json:"created_by"`
	SubmittedBy        *uint64    `json:"submitted_by,omitempty"`
	SubmittedLines     int        `json:"submitted_lines"`
	NoDiffLines        int        `json:"no_diff_lines"`
	SurplusLines       int        `json:"surplus_lines"`
	SurplusQty         int        `json:"surplus_qty"`
	ShortageLines      int        `json:"shortage_lines"`
	ShortageQty        int        `json:"shortage_qty"`
	Rate               float64    `json:"rate"`
	ElapsedSpanSeconds *int64     `json:"elapsed_span_seconds,omitempty"`
}

// OpenStocktakeRef 是"有一张进行中的盘点"的最小投影（领用门禁 §5.4④）。
//
// 只带 id / take_code / created_at 三列：409 的文案要说清"哪张单在盘、谁什么时候
// 发起的"，用户才知道该找谁。多带范围或行数没有用 —— 他改不了那张单。
//
// 只要 take_code 与 id：门禁的 409 文案要说出"哪张单在盘"，否则用户只知道
// "暂不可领件"，不知道该去找谁。
type OpenStocktakeRef struct {
	ID        uint64    `json:"id"`
	TakeCode  string    `json:"take_code"`
	CreatedAt time.Time `json:"created_at"`
}

// ViewRepo owns mechops_view_templates.
type ViewRepo interface {
	CreateView(ctx context.Context, v *mechops.ViewTemplate) error
	UpdateView(ctx context.Context, v *mechops.ViewTemplate) error
	GetView(ctx context.Context, id uint64) (*mechops.ViewTemplate, error)
	GetViewByCode(ctx context.Context, code string) (*mechops.ViewTemplate, error)
	ListViews(ctx context.Context, scope, resourceType string) ([]*mechops.ViewTemplate, int64, error)
}

// AuditRow is the read model of mechops-related audit entries.
type AuditRow struct {
	ID           uint64    `json:"id"`
	OccurredAt   time.Time `json:"occurred_at"`
	UserEmail    string    `json:"user_email"`
	Action       string    `json:"action"`
	ResourceType string    `json:"resource_type"`
	ResourceID   string    `json:"resource_id"`
	Status       string    `json:"status"`
	Dom          string    `json:"dom"`
	Trace        string    `json:"trace"`
}

// AuditQuery is the filter set of GET /audit.
type AuditQuery struct {
	Page
	Domains []string
	ActorID *uint64
	Obj     string
	From    *time.Time
	To      *time.Time
}

// AuditPort is a mechops-owned read-only query over audit_logs. The existing
// audit module is not modified (HLD 11.2).
type AuditPort interface {
	ListInDomain(ctx context.Context, q AuditQuery) ([]*AuditRow, int64, error)
	ListByResource(ctx context.Context, resourceID uint64, domains []string, from, to *time.Time) ([]*AuditRow, int64, error)
}

// ---------------------------------------------------------------------------
// Cross-BC ports (adapters in cmd/ongrid/bootstrap_mechops.go)
// ---------------------------------------------------------------------------

// IAMDomainPort resolves the casbin dom set visible to a subject, plus the two
// READ-ONLY mechops queries the decision path needs (T-51 §2.1).
//
// Both mechops queries are reads: no policy is written and no model is touched,
// so every other BC's authorisation behaviour is unchanged by them (§1.4).
type IAMDomainPort interface {
	DomainsOf(ctx context.Context, userID uint64) ([]string, error)
	Allow(ctx context.Context, userID uint64, dom, obj, act string) (bool, error)
	Domains() ([]string, error)
	// MechopsRolesOf returns centre → mechops role of a user in ONE round trip.
	// Keys are centre ids in the "dom:<orgID>" form the Scope uses. Not cached:
	// a grant takes effect on the next request (P2-2).
	MechopsRolesOf(ctx context.Context, userID uint64) (map[string]string, error)
	// MechopsGrantsOf returns the expanded key set of one mechops role. Cached
	// process-wide and invalidated when the matrix is seeded at boot; an error
	// must fail closed (never "continue with the remaining centres").
	MechopsGrantsOf(ctx context.Context, role string) (map[string]struct{}, error)
}

// EdgeDevicePort answers whether an edge is a host-bound agent (S-9). A
// collection spec may only be dispatched to a host-bound edge: gateway / tunnel
// edges have no collector runtime, so a dispatch there silently never collects.
// Implemented by the devices module in cmd/ongrid/bootstrap_mechops.go.
type EdgeDevicePort interface {
	IsHostBound(ctx context.Context, edgeID uint64) (bool, error)
}

// CredentialPort resolves one credential_ref into the sealed payload that is
// shipped to the Edge (D-4 凭据链路). The implementation seals with the
// manager's at-rest key, so what crosses the tunnel — and what the Edge writes
// under /var/lib/ongrid-edge/secrets/mechops — is never plaintext.
//
// The domain only ever passes the returned string through; it never logs or
// echoes it (凭据不明文).
type CredentialPort interface {
	Seal(ctx context.Context, ref string) (payload string, err error)
}

// InvestigatorPort exposes the alert domain's AI investigation report for one
// incident (D-14). Implemented by data/alert/store.InvestigationRepo in cmd.
//
// The three-key investigation payload of GET /diagnosis/investigation/{id} is
// defined here rather than imported from biz/alert so the two domains stay
// decoupled (consumer-defined interface).
type InvestigatorPort interface {
	Report(ctx context.Context, incidentID uint64) (*InvestigationReport, error)
}

// InvestigationReport is the subset of the alert investigation report the
// mechops diagnosis view needs. Missing report → (nil, errs.ErrNotFound).
type InvestigationReport struct {
	Status       string
	RootCause    string
	EvidenceJSON string
	FindingsMD   string
	Confidence   float64
}

// EdgeHealthPort reads the last-reported runtime health of one edge's plugins
// (S-14). Implemented by biz/edge.Usecase in cmd/ongrid/bootstrap_mechops.go.
type EdgeHealthPort interface {
	// BufferHealth returns the mechops plugin's ring-buffer depth and whether
	// it has ever evicted samples. ok=false means "edge has not reported yet".
	BufferHealth(ctx context.Context, edgeID uint64) (depth int, overflow bool, ok bool, err error)
}

// SettingsPort 是 system_settings 的消费方端口（T-30 成本费率）。
//
// 形状刻意与 biz/setting.Service.Get 一致：`found=false` 表示"没有这一行"，
// 而 `err != nil` 表示"查不了"。**两者必须分开**：前者该让运维去配置
// （409 mechops.cost_rate_missing），后者必须原样上抛成 500 —— 把数据库故障
// 伪装成"未配置"会让运维改一遍配置而问题仍在（与 T-31「查不了 ≠ 没命中」
// 同一条纪律）。
//
// 为什么成本用例只经由这个端口读配置，而不是直接读整张 system_settings：
// 本域只需要两个标量，两个标量不值得一个通用 KV 依赖。
type SettingsPort interface {
	Get(ctx context.Context, category, key string) (value string, found bool, err error)
	// Set upserts one (category, key) row. Added by T-52: the ops switches and
	// the three retention periods are edited from the Settings page, and the
	// only honest way to write them is through the settings domain (its cache
	// invalidation and its validation live there).
	//
	// **它不写 mechops_cost**：成本费率是 write-once 快照（见
	// model/setting 的 CategoryMechopsOps 注释），本域没有任何代码路径会
	// 用 Set 改费率 —— 费率由运维在通用设置页改，改完只影响**之后**新建的成本
	// 快照，不会回头改历史单。
	Set(ctx context.Context, category, key, value string, sensitive bool) error
}

// MetricWriterPort is the metric-writing seam (D-1). Today the only writer is
// the self-observability counter for collection-round overruns; it exists as a
// port rather than a direct prometheus import so tests (#36 / #62) can assert
// what production would publish without a real registry.
type MetricWriterPort interface {
	IncCollectRoundOverrun(protocol string)
	// D-4 credential chain counters (all bounded: no per-target labels).
	IncCredentialWriteCall(phase string) // phase = configure|apply
	IncCredentialTargets(n int)          // targets carrying a credential slot
	IncCredentialApplied(n int)          // slots the Edge accepted
	IncCredentialFailed()                // resolve / staging failures
	// IncHistoryPruned records status-history rows removed by one retention
	// batch (#67). Exactly one cleanup metric — batch duration is derivable
	// from the log line, a second counter would be redundant.
	IncHistoryPruned(n int64)
}

// ScopePort resolves the caller's authorization scope. Production wires the
// service layer's tenantctx-based resolver; tests inject a scripted one (#62).
type ScopePort interface {
	Scope(ctx context.Context) (Scope, error)
}

// MetricPort issues PromQL range / instant queries against the cloud Prom.
type MetricPort interface {
	QueryRange(ctx context.Context, expr string, from, to time.Time, step time.Duration) ([]MetricSeries, error)
	Query(ctx context.Context, expr string) ([]MetricSeries, error)
}

// MetricSeries is a minimal PromQL series projection.
type MetricSeries struct {
	Labels map[string]string
	Values []MetricPoint
}

// MetricPoint is one timestamp/value pair.
type MetricPoint struct {
	Ts    time.Time
	Value float64
}

// NotifyPort delivers one incident through the existing notification stack.
// The adapter composes biz/alert's Inhibitor / Resolver / delivery symbols.
type NotifyPort interface {
	Notify(ctx context.Context, n NotifyRequest) (NotifyResult, error)
}

// NotifyRequest is the rendered message plus routing hints.
type NotifyRequest struct {
	IncidentID   uint64
	RuleKey      string
	RuleName     string
	Severity     string
	LevelCode    string
	ResourceID   uint64
	ResourceName string
	Summary      string
	Body         string
	ChannelIDs   []uint64
	Labels       map[string]string
}

// NotifyResult reports how many channels accepted the message.
type NotifyResult struct {
	Sent          int
	Failed        int
	Inhibited     bool
	InhibitReason string
}

// EdgeConfigPort pushes collection config / credentials down to one edge.
type EdgeConfigPort interface {
	Dispatch(ctx context.Context, edgeID uint64, generation int64, specJSON string) error
	StageCredentials(ctx context.Context, edgeID uint64, generation int64, secrets map[string]string) error
}

// TopologyPort walks the existing nodes/relations graph for impact analysis.
type TopologyPort interface {
	Impact(ctx context.Context, nodeID uint64, maxDepth int) ([]ImpactNode, error)
}

// ImpactNode is one affected topology node.
type ImpactNode struct {
	NodeID      uint64 `json:"node_id"`
	NodeType    string `json:"node_type"`
	Name        string `json:"name"`
	ResourceID  uint64 `json:"resource_id,omitempty"`
	SectionCode string `json:"section_code,omitempty"`
	StakeNumber string `json:"stake_number,omitempty"`
	Distance    int    `json:"distance"`
}

// SkillPort executes an EP-6 action skill by key.
//
// PRD-001 §2.3.2：`List(ctx)` 已删除 —— 它唯一的调用方是
// `Service.ListSkills`，而后者只服务 `GET /extension-points/skills`（FR-404，
// 标 P2/二期，端点已下线）。
//
// `Run` **保留且仍然装配**：它唯一的调用方 `RunOrderAction` 也随
// `POST /orders/{id}/actions` 下线了，但端口本身是 cmd/ongrid 与
// tests/mechops/acceptance 的接线点（`SetSkillPort` + `newSkillAdapter`）——
// 删端口会牵动装配层两处而零收益（"宁少删不多删"）。二期把用例加回来即可用。
// `SkillInfo` 同样保留（cmd/ongrid 的适配器仍在构造它）。
type SkillPort interface {
	Run(ctx context.Context, skillKey string, params map[string]any, actorID uint64) (map[string]any, error)
}

// SkillInfo is one registered action skill.
type SkillInfo struct {
	Key         string `json:"key"`
	Title       string `json:"title"`
	DangerLevel string `json:"danger_level"`
	Description string `json:"description"`
}

// ---------------------------------------------------------------------------
// T-32 / FR-403 技术人员画像与派单候选（mechops_technicians，第 28 张表）
// ---------------------------------------------------------------------------

// TechnicianRepo 拥有 mechops_technicians（第 28 张表）。
//
// 为什么它不挂在 OrderRepo 下：工单是"要做的事"，技术员画像是"谁能做"，两者
// 的生命周期与写入方都不同（画像是管理员维护的静态档案，工单是每天上千行的
// 事实）。分开也让"派单不污染工单端口的职责"在类型系统里可见。
//
// ⚠️ **没有 `load_score` 相关的方法，也不许加**：负荷是"此刻在途单数"，实时
// COUNT（InFlightCounts）。派生值落库必然过期，而且过期了看不出来（设计 §2.4）。
type TechnicianRepo interface {
	// CreateTechnician 插入一行。`user_id` 撞 uk_tech_user 时返回
	// errs.ErrConflict —— **绝不 upsert**：upsert 会用新人的技能覆盖老人的，
	// 而技能是手工录的、没有历史版本，不可撤销（设计 §8.7 第 2 条）。
	CreateTechnician(ctx context.Context, t *mechops.Technician) error

	// UpdateTechnician 整行改写白名单列（name / team_code / home_site_id /
	// skills_json / on_duty / on_duty_updated_at）。
	//
	// `on_duty` 与 `on_duty_updated_at` **必须在同一条 UPDATE 里**：只改布尔不写
	// 时间戳，`stale` 会读到一个几周前的时间，刚点的"上班"立刻被判过期。
	UpdateTechnician(ctx context.Context, t *mechops.Technician) error

	// GetTechnician 按主键点查；不存在返回 errs.ErrNotFound。
	GetTechnician(ctx context.Context, id uint64) (*mechops.Technician, error)

	// GetTechnicianByUser 按平台用户 ID 点查（uk_tech_user）。
	//
	// 派单入口用它：**请求里带的是 user_id**（与 assignee_id 同域），不是本表
	// 自增主键 —— 客户端不该知道技术员表的内部 id。
	GetTechnicianByUser(ctx context.Context, userID uint64) (*mechops.Technician, error)

	// ListTechnicians 是花名册：JOIN 站点取 section_code / dom / site_code，
	// 支持 section / team / on_duty 过滤。
	//
	// **必须支持 section 过滤**，否则调度会看到全域的人（设计 §8.7 第 1 条）。
	ListTechnicians(ctx context.Context, q TechnicianQuery) ([]TechnicianRow, int64, error)

	// ListDispatchCandidates 返回一个中心内**当班**的技术员（`on_duty = true`
	// 在 SQL 里硬过滤），外加该中心**登记在册**的技术员总数（不看待班状态）。
	//
	// 第二个返回值存在的唯一理由：区分 `no_technicians`（这个路段根本没人）
	// 与 `no_on_duty`（有人，但当班为 0）。两种空态给运维的下一步动作完全不同，
	// 合成一个 "empty" 会让"先去登记人员"的提示出现在一个已经登记了 10 个人的
	// 路段上。
	ListDispatchCandidates(ctx context.Context, q DispatchCandidateQuery) ([]TechnicianRow, int64, error)

	// InFlightCounts 返回 user_id → 在途单数。
	//
	// 在途 = status IN (pending, assigned, processing, escalated)。**resolved 不
	// 计入**：它是"活干完了等关单"，把它算进负荷会让关单慢的人永远排最后。
	// （与 T-29 判重占位包含 resolved 不同 —— 两个集合不同是刻意的，别统一。）
	InFlightCounts(ctx context.Context, userIDs []uint64) (map[uint64]int, error)

	// TouchOnDuty 只刷新 on_duty_updated_at（接活自愈，设计 §4.4）。
	//
	// 找不到该 user_id 的行是**正常情况**（技术员未登记），不是错误：派单画像
	// 不该阻断工单流转。调用方据此吞掉错误。
	TouchOnDuty(ctx context.Context, userID uint64, at time.Time) error
}

// TechnicianRow 是花名册 / 候选查询的一行投影。
//
// 为什么是**扁平投影**而不是内嵌 mechops.Technician：JOIN 出来的三列
// （home_site_code / section_code / dom）不属于表结构，内嵌会让"这一列是表里的
// 还是 JOIN 出来的"在读取处变得模糊。
type TechnicianRow struct {
	ID              uint64     `gorm:"column:id"`
	UserID          uint64     `gorm:"column:user_id"`
	Name            string     `gorm:"column:name"`
	TeamCode        string     `gorm:"column:team_code"`
	HomeSiteID      uint64     `gorm:"column:home_site_id"`
	WeComUserID     string     `gorm:"column:wecom_user_id"`
	SkillsJSON      string     `gorm:"column:skills_json"`
	OnDuty          bool       `gorm:"column:on_duty"`
	OnDutyUpdatedAt *time.Time `gorm:"column:on_duty_updated_at"`
	CreatedAt       time.Time  `gorm:"column:created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at"`
	// 以下三列来自 JOIN mechops_sites（站点行不存在时为空串）。
	HomeSiteCode string `gorm:"column:home_site_code"`
	SectionCode  string `gorm:"column:section_code"`
	Dom          string `gorm:"column:dom"`
}

// TechnicianQuery 是花名册的存储查询。
//
// Domains 由用例按 Scope 补上（`domFilter(sc)` 的产物），handler 不能传 ——
// 与 OrderListQuery 的 Domains 同一条纪律：域过滤是授权，不是过滤条件。
type TechnicianQuery struct {
	Page        Page
	Domains     []string
	SectionCode string
	TeamCode    string
	// OnDuty 为 nil = 不过滤；显式 true/false 才加谓词（指针而不是 bool：
	// false 是**有意义**的过滤值 —— "只看下班的人"是管理员核对排班的真实需求）。
	OnDuty *bool
}

// DispatchCandidateQuery 是候选查询的存储查询。
//
// 为什么 Dom 与 Domains 并存：
//   - `Dom` 是**工单自己的** dom（已过 requireDomain，最精确）；
//   - `Domains` 只在工单行的 dom 为空（存量行）时兜底，用 Scope 的域集合。
//
// 两者只填空一个：`Dom` 非空时用 `Dom`，否则用 `Domains`。两个都填会让"这张单
// 属于哪个域"出现两个答案。
type DispatchCandidateQuery struct {
	SectionCode string
	Dom         string
	Domains     []string
}

// UserDirectoryPort 回答"这个账号还能不能用"（T-32 问题 8）。
//
// **不管姓名**：档案名在 mechops_technicians.name（设计 §8.4.3）。一个端口只
// 解决一件事，免得下一个人以为 name 有两条写入路径。
//
// 形状跟着 IAM 的实际能力走：internal/iam/biz/user 只有 GetByID（单查，N 次
// 往返）与 List（全量、无分页，一次）。百级用户选后者，由适配器加 60s TTL 缓存。
//
// 与 RootCauseKnowledgePort（T-31）同一形状：消费者定义、cmd 侧装配、nil = 未
// 接入。**区别**：知识端口 nil 时功能降级；本端口 nil 时**候选照常返回**，只是
// 不做"停用账号"过滤 —— 过滤依据缺失不能变成 5xx，更不能变成空列表。
type UserDirectoryPort interface {
	// Statuses 返回 user_id → 账号状态（active / disabled）。
	//
	// 实现方负责短 TTL 缓存（60s）且**错误不缓存**（IAM 抖一下不该让后面 60 秒
	// 全丢过滤能力）；调用方把它当只读数据、**不得修改返回的 map**。
	Statuses(ctx context.Context) (map[uint64]string, error)
}

// UserStatusActive 是账号"还能用"的唯一取值（其余一律视为不可派）。
//
// 用白名单而不是黑名单 disabled：IAM 将来加 pending / locked 时，黑名单会
// 静默放行 —— 而"放行一个不能登录的账号"等于把工单扔进黑洞。
const UserStatusActive = "active"

// ---------------------------------------------------------------------------
// T-34 / FR-501 巡检（mechops_inspection_plans / mechops_inspection_runs，
// 第 29、30 张表；T-32 之后全库共 30 张）
// ---------------------------------------------------------------------------

// InspectionRepo 拥有巡检的两张表。
//
// 为什么不挂在 OrderRepo 下：巡检是"按计划主动看一遍"，工单是"出问题之后去做"。
// 两者的写入方（一个 ticker、一个人）、生命周期与保留策略都不同，混在一个端口
// 里会让"调度器只写巡检表"这条争表分析（设计 §8.3）在类型系统里看不见。
//
// ⚠️ 调度 pass 只用到四个方法（ListEnabledPlans / CreateScheduledRun /
// AdvancePlanSchedule / ReapStaleRunningRuns）。多出来的计划 CRUD 是为了让同一
// 个 *store.Repo 一次交付（与 TechnicianRepo 的既有形状一致）。
type InspectionRepo interface {
	// CreatePlan 插入一份计划。plan_code 撞 uk_insp_plan_code 时返回
	// errs.ErrConflict（**绝不 upsert**：换掉别人的 cron 与 scope 是不可撤销的）。
	CreatePlan(ctx context.Context, p *mechops.InspectionPlan) error
	// UpdatePlan 整行改写白名单列（name / cron_spec / scope_json /
	// check_items_json / enabled / write_verify_enabled）。
	//
	// **last_scheduled_at 不在白名单里**：它是调度器自己的状态（设计 §3.3），
	// 只增不减、人工不可改。写进去会让"最多补一次"失效（往前改立刻补一次，
	// 往后改静默跳过一整个周期）。
	UpdatePlan(ctx context.Context, p *mechops.InspectionPlan) error
	// GetPlan 按主键点查；不存在返回 errs.ErrNotFound。
	GetPlan(ctx context.Context, id uint64) (*mechops.InspectionPlan, error)
	// ListPlans 是计划列表（只按 enabled 过滤；section_code 在 biz 里过滤 ——
	// 计划表没有 section_code 列，见 InspectionPlanQuery 的说明）。
	ListPlans(ctx context.Context, q InspectionPlanQuery) ([]*mechops.InspectionPlan, error)
	// ListEnabledPlans 是调度 pass 的入口：enabled=1 且未软删。
	ListEnabledPlans(ctx context.Context) ([]*mechops.InspectionPlan, error)
	// MaxPlanUpdatedAt 是**全部计划**（含停用、含软删）的 max(updated_at)，空表返回零值。
	//
	// 为什么取全集而不是"下发的那批"（T-39 P2-1）：H5 的计划缓存在本地留 7 天，
	// 它靠这个集合级信号决定要不要整批重拉。取子集时，"把**最新的**那份计划
	// 停用"不会改变信号 → 现场继续按一张已停用的计划执行，直到 7 天后 TTL 到期。
	// 版本号取全集、下发取启用子集，这个**不对称是有意的**：代价只是多一次
	// 整批重拉，收益是"停用立刻生效"。
	//
	// ⚠️ 它发现不了"计划被软删"：软删不一定推 updated_at，那条靠**集合差**
	// （设计 §16.3）。别把这里的信号当成删除通知。
	MaxPlanUpdatedAt(ctx context.Context) (time.Time, error)
	// AdvancePlanSchedule 把 last_scheduled_at 推到 at（**只增不减**）。
	AdvancePlanSchedule(ctx context.Context, planID uint64, at time.Time) error

	// CreateRun 插入一条 run。撞 uk_insp_run_code / uk_insp_run_client_op 时
	// 返回 errs.ErrConflict —— 调用方据此区分"并发补传"（回既有 run）与真失败。
	CreateRun(ctx context.Context, r *mechops.InspectionRun) error
	// CreateScheduledRun 在**一个事务**里建 run 并推进 last_scheduled_at。
	//
	// 为什么必须合成一个方法：决策与状态不能分家。分开写时"建了 run 但没推进
	// 基线"会让下一拍再建一条（同一时间点补 N 次），而"推进了基线但没建 run"
	// 会让这个周期**永远没有报告**。
	CreateScheduledRun(ctx context.Context, r *mechops.InspectionRun, at time.Time) error
	// GetRun 按主键点查；不存在返回 errs.ErrNotFound。
	GetRun(ctx context.Context, id uint64) (*mechops.InspectionRun, error)
	// GetRunByClientOpID 解析现场端的幂等键（T-27 同款）。不存在返回
	// errs.ErrNotFound —— **不是错误**，调用方据此走"新建"分支。
	GetRunByClientOpID(ctx context.Context, opID string) (*mechops.InspectionRun, error)
	// ListRuns 是执行历史（**不返回 report_md**：正文只在报告端点给）。
	ListRuns(ctx context.Context, q InspectionRunQuery) ([]*mechops.InspectionRun, int64, error)
	// ReapStaleRunningRuns 把 `started_at < cutoff AND state='running'` 的 run
	// 推到 aborted，abort_reason 写 reason，并盖上 finished_at。
	//
	// 第二返回值是**被更新的行数**：只返回 error 的话"扫到了但一行都没动"与
	// "根本没扫到"无法区分。
	ReapStaleRunningRuns(ctx context.Context, cutoff time.Time, reason string) (int64, error)
	// MergeRunResults 把合并后的结果**条件写回** run（T-39 的 CAS）。
	//
	// 第二返回值是受影响行数：0 表示"读到之后有人先写了"（或行已不存在），
	// 调用方据此重读-重合并-重写一次。
	//
	// 为什么是一条带 `AND results_json = ?` 的 UPDATE 而不是"事务里读-改-写"：
	//   - 本项目必须跨方言，而 SQLite 没有 `SELECT ... FOR UPDATE`（写了是语法错）；
	//   - 行锁在 commit 前**不阻止**对方读到旧值，CAS 才真正把"读到的是哪一版"
	//     写进了条件里 —— 它比行锁严格，而且两个方言上是同一条 SQL。
	MergeRunResults(ctx context.Context, w MergeRunResultsWrite) (int64, error)
}

// MergeRunResultsWrite 是"把合并后的结果写回 run"的入参（T-39）。
//
// ExpectResultsJSON 是 CAS 的比较值，用**读到的原文**而不是解析后的结构：
// 结构比较会漏掉"别人写入了同一批 code 但 detail 不同"这种变化，而 detail 是
// 报告正文的唯一来源。用原文比较还顺带保证"没变就不写"。
type MergeRunResultsWrite struct {
	RunID             uint64
	ExpectResultsJSON string
	ResultsJSON       string
	State             string
	ReportMd          string
	// FinishedAt 为 nil = 这次合并之后 run 仍在进行（分批提交的中间批）。
	// 指针而不是零值：`finished_at IS NULL` 是"还没结束"的**事实**，用零时间
	// 表达会让"1970 年结束的一次巡检"与"还没结束"看起来一样。
	FinishedAt *time.Time
}

// InspectionActionPort 是巡检项里"向设备下发一次写操作"的消费方端口。
//
// 本期**只有 dry-run 路径**不被调用 —— 准确地说：`write_verify_enabled=true` +
// `dry_run=true` 时也**不调用**它（dry-run 连端口都不碰，只在报告里写明意图）。
// 之所以现在就把端口定义出来：没有端口，`write_verify` 的分支后面就是空的，
// 也就无法证明"功能在、被关着"（设计 §4.4 ③）。
//
// nil = 未装配：此时 dry_run 之外的路径一律 `failed(action_not_wired)`，
// 绝不静默成功 —— 静默成功会让"演练"变成"以为做过"。
//
// **bootstrap_mechops.go 里本期恒为 nil**（第二道锁）。
type InspectionActionPort interface {
	Execute(ctx context.Context, resourceID uint64, action string, params map[string]any, dryRun bool) (map[string]any, error)
}

// ---------------------------------------------------------------------------
// T-52 通知渠道可达性（FR-904）与 T-53 数据保留（FR-905）
// ---------------------------------------------------------------------------

// NotifyChannelRow 是一个通知渠道的只读投影（notification_channels）。
//
// 只出这五列：**config_json 一个字节都不出**。那张表里的 config_json 存的是
// webhook URL / 企微 secret / SMTP 口令，"配置页能看渠道"不等于"配置页能读
// 凭据"。要改凭据走 alert 域自己的渠道管理页（它的 GET 已经做了脱敏）。
type NotifyChannelRow struct {
	ID               uint64 `json:"id"`
	Name             string `json:"name"`
	ChannelType      string `json:"channel_type"`
	Enabled          bool   `json:"enabled"`
	MatchSeverityMin string `json:"match_severity_min"`
}

// NotifyProbePort 是 T-52「通知可达」的端口：读启用的渠道清单 + 发一条**不
// 属于任何 incident** 的测试消息。
//
// 为什么测试发送必须是一个独立的方法，而不是 `Notify` 带一个假 incident：
// NotifyChain.Notify 的第一句就是 `req.IncidentID == 0 → 返回空`（它要按
// incident 解析渠道/抑制/投递行）。伪造一条 incident 去测通知，会在
// alert_incidents 里留垃圾行 —— 而"清理过期数据"正是同一批验收的另一条。
// 所以测试发送走渠道层：列出 enabled 渠道 → 逐个 build sender → 发送 →
// 计数，**一行业务表都不写**。
//
// nil = 未装配 → 清单返回空 + wired=false，测试发送报 501 not_wired
// （"发不出去"绝不能报成 sent=0 —— 那看起来像"渠道都失败了"）。
type NotifyProbePort interface {
	ListEnabledNotifyChannels(ctx context.Context) ([]NotifyChannelRow, error)
	Probe(ctx context.Context, in NotifyProbeInput) (NotifyResult, error)
}

// NotifyProbeInput is one test message.
type NotifyProbeInput struct {
	// ChannelIDs pins the send to specific channels. Empty = every enabled
	// channel (that is the useful default: "我配的那几个到底通不通").
	ChannelIDs []uint64
	// Severity of the probe message; "" → warning.
	Severity string
	Subject  string
	Body     string
}

// RetentionRepo 是 T-53 数据保留的**写侧**端口：两张表的硬删 + 过期行计数。
//
// 为什么是一个**独立的小端口**而不是挂进 LabelRepo / FaStateHistoryRepo：
//   - LabelRepo 是"标注 CRUD + 标注率 + 评测集导出"，它的每个方法都在读/写
//     **一条**标注；清理是跨租户的批量硬删，混进去会让那个端口的语义变宽；
//   - FaStateHistoryRepo 已经有 PruneFAStateHistory（T-13 的流水循环在用），
//     这里只是复用同一个方法名，不重复实现；
//   - 测试替身：既有 20+ 个 fake 实现了那两个端口，往它们身上加方法等于让
//     每个 fake 都写一遍清理逻辑。新端口 = 新的一行装配，旧 fake 零改动。
//
// nil = 未装配 → CLEANUP 里这两张表**跳过**（不是 501，也不是"删 0 行"）：
// 清理循环是后台任务，没有 HTTP 调用方可以收 501；跳过之后
// RetentionStatus 会如实报 `wired=false`，而不是假装"过期数据为 0"。
type RetentionRepo interface {
	// PruneFAStateHistory 删 occurred_at < before 的行，**单次最多 limit 行**，
	// 返回实际删除行数。实现必须遵守上限 —— 分批是清理循环的骨架。
	//
	// FR-905：删除前先把本批整行归档到 mechops_archive_rows（同事务）；归档
	// 失败则回滚、不删除、返回错误。
	PruneFAStateHistory(ctx context.Context, before time.Time, limit int) (int64, error)
	// PruneAlertLabels 删 labeled_at < before 的标注，单次最多 limit 行。
	//
	// 切 labeled_at 而不是 updated_at：标注是"某个时刻做出的判断"，改一次备注
	// 不该让它再活一年。风险与取舍写在 store/alert_label.go 的实现注释里。
	PruneAlertLabels(ctx context.Context, before time.Time, limit int) (int64, error)
	// CountFAStateHistoryBefore / CountAlertLabelsBefore 数还剩多少**过期**行。
	//
	// 它们是验收原文"清理后过期数据为 0"的唯一可观测证据：没有这两个计数，
	// "清理跑过了"只能靠日志里的行数自证，而"跑过但没删干净"（比如某一批被
	// 别的条件挡住）看起来一模一样。
	CountFAStateHistoryBefore(ctx context.Context, before time.Time) (int64, error)
	CountAlertLabelsBefore(ctx context.Context, before time.Time) (int64, error)
	// CountStatusHistoryBefore 数 mechops_status_history 中 observed_at < before
	// 的过期行（P2-9：让 status_history 这一行也能报 overdue_known=true）。
	//
	// 切 observed_at 而不是 occurred_at：状态流水的列就是 observed_at，且必须与
	// PruneHistory 的删除谓词逐字一致（否则"数出来的过期行"和"会删掉的行"不是
	// 同一批）。
	CountStatusHistoryBefore(ctx context.Context, before time.Time) (int64, error)
	// ListArchiveRows / CountArchiveRows 查询归档行（FR-905 归档可查）。
	//
	// 过滤：source_table（可选，白名单三张被清理表）、archived_at 的 from/to
	// （可选）、分页（默认 1/20，上限 100）；排序 archived_at desc, id desc。
	ListArchiveRows(ctx context.Context, q ArchiveQuery) ([]*mechops.ArchiveRow, int64, error)
	CountArchiveRows(ctx context.Context, q ArchiveQuery) (int64, error)
}

// ArchiveQuery 是归档行查询的过滤集（FR-905）。
type ArchiveQuery struct {
	// SourceTable 可选；非空时必须是三张被清理表之一，否则 400 invalid。
	SourceTable string
	// From / To 按 archived_at 过滤（nil = 不限）。
	From *time.Time
	To   *time.Time
	Page Page
}

// SAMonthlyRepo 是 FR-703 月度关账的存储端口（mechops_sa_monthly_closings）。
//
// 只有点查与插入：关账快照不可改（没有 Update / Delete），唯一索引
// (month, scope_key) 是幂等锚点与并发冲突点。生产由 *store.Repo 同时实现
// FaRepo 与它；Service.newService 会在 Options.SAMonthly 为空时从 Options.FA
// 做类型断言自动接上，因此 bootstrap 不需要额外传参。
type SAMonthlyRepo interface {
	GetSAMonthlyClosing(ctx context.Context, month, scopeKey string) (*mechops.SAMonthlyClosing, error)
	CreateSAMonthlyClosing(ctx context.Context, c *mechops.SAMonthlyClosing) error
}

// ---------------------------------------------------------------------------
// T-44 / T-45 知识库（FR-601/602，mechops_knowledge_entries 是第 37 张表）
// ---------------------------------------------------------------------------

// KnowledgeRepo 拥有 mechops_knowledge_entries 的全部读写。
//
// 六个约定，每一个都在下游有个具体后果：
//
//  1. **事务只在本端口背后**（CreateEntryTx / UpdateEntryTx / PublishEntryTx /
//     ArchiveEntryTx / RestoreEntryTx）。biz 里出现 `db.Transaction` 就是分层
//     违规（AGENTS.md + .go-arch-lint.yml），一个用例对应**一个** store 复合方法。
//  2. **写路径永不碰 Qdrant**。publish / archive / PATCH 只改 DB 的 index_state
//     与 next_index_at；一切外部调用在索引 worker（runKnowledgeIndexLoop）里。
//     这不是性能考虑，是结构性的：否则"向量库抖动"会变成"管理员发不出去知识"。
//  3. **`status='published'` ⇒ reviewed_by/reviewed_at/published_at 三列非空**
//     （不变量 I1），由 PublishEntryTx 的一次 UPDATE 保证。
//  4. **正文变更（IsContentField）连带清空审核证据并退回 draft**（不变量 I1 的
//     另一面：审核证据必须与"被审的那一版"绑定）。
//  5. **"同一工单最多 1 条"靠唯一索引 uk_kb_source 兜底**，不靠"先查后建"。
//     并发下两道请求同时查"没有"、同时建，只有一个会成功，另一个拿到
//     errs.ErrConflict —— 调用方据此回查既有行拼 409 的 details。
//  6. **检索路径的 DB 写 = 0**。hit_count 由独立端点 IncHitCount 累加；
//     不要为了"统计方便"在 SearchPublishedKeyword 里加 UPDATE。
//
// nil = 未装配 → 全部知识端点报 501 mechops.not_wired，**不返回空列表**：
// 空列表长得像"还没录知识"，而真正的装配缺陷会被当成"运维还没开始用"。
type KnowledgeRepo interface {
	// CreateEntryTx 在一个事务里取号（KB-YYYYMM-####）并建行。
	//
	// 唯一冲突（uk_kb_code 或 uk_kb_source）以 errs.ErrConflict 向上抛，
	// 调用方据此区分"编码撞了"与"这张工单已经有知识了"——后者要回查既有行
	// 把 entry_code 告诉用户，否则他只知道"重复"。
	CreateEntryTx(ctx context.Context, in KnowledgeCreate) (*mechops.KnowledgeEntry, error)

	// GetEntryByCode 按业务键取**活行**（未软删）。
	GetEntryByCode(ctx context.Context, code string) (*mechops.KnowledgeEntry, error)

	// ListEntries 是 GET /knowledge/entries 的分页读。
	ListEntries(ctx context.Context, q KnowledgeQuery) ([]*mechops.KnowledgeEntry, int64, error)

	// UpdateEntryTx 改白名单列；p.ContentChanged=true 时**同一个事务**里顺带
	// 把 reviewed_by / reviewed_by_name / reviewed_at / published_at /
	// self_reviewed 清空、status 退回 draft、index_state=pending。
	//
	// 为什么这三件事必须在一个事务里：分两步（先改内容、再清审核）中间那一瞬
	// 行是"published 且正文已变"，而并发的归档/检索会读到它并当真。
	UpdateEntryTx(ctx context.Context, code string, p KnowledgePatch) (*mechops.KnowledgeEntry, error)

	// PublishEntryTx 发布：reviewed_*/published_at 一次写三列、version+1、
	// index_state=pending、next_index_at=now。
	//
	// **不写 reviewed_by = 调用者之外的东西**：审核人就是调用者（单管理员部署下
	// created_by 可能与它相同，那正是 self_reviewed 要记录的事实）。
	PublishEntryTx(ctx context.Context, code string, in KnowledgePublish) (*mechops.KnowledgeEntry, error)

	// ArchiveEntryTx 归档（reason 必填，在 biz 校验）：status=archived、
	// archived_at/by/archive_reason、index_state=pending（worker 会删 point）。
	ArchiveEntryTx(ctx context.Context, code string, in KnowledgeArchive) (*mechops.KnowledgeEntry, error)

	// RestoreEntryTx 恢复：archived → draft，清 archived_*/archive_reason，
	// index_state=pending。**绝不恢复成 published**（那等于免审核上线）。
	RestoreEntryTx(ctx context.Context, code string) (*mechops.KnowledgeEntry, error)

	// SoftDeleteEntry 软删（只允许 draft / archived，判定在 biz）。
	SoftDeleteEntry(ctx context.Context, code string) error

	// MarkIndexPending 手动重建索引：index_state=pending、next_index_at=NULL
	// （"我马上要"的语义 —— 退避表管不着它）。
	MarkIndexPending(ctx context.Context, code string) (*mechops.KnowledgeEntry, error)

	// ListIndexWork 扫待索引条目：
	// `status='published' AND index_state IN ('pending','failed')
	//  AND (next_index_at IS NULL OR next_index_at <= now) AND delete_marker=0
	//  ORDER BY next_index_at LIMIT ?`
	ListIndexWork(ctx context.Context, now time.Time, limit int) ([]*mechops.KnowledgeEntry, error)

	// ListPurgeWork 扫待清理条目：
	// `status IN ('draft','archived') AND indexed_at IS NOT NULL AND delete_marker=0`
	//
	// ⚠️ 判据是 **indexed_at IS NOT NULL**（"曾经写进过向量库"），不是设计 §6.2
	// 字面写的 `index_state='indexed'`。这两个说法在文档内部互相矛盾，而且字面
	// 写法会漏掉一整类泄露：
	//
	//	条目 发布 → archived：archive 把 index_state 置 pending（§6.2 的上半句），
	//	于是 purge 的 `='indexed'` 谓词永远匹配不到它 —— **point 永久留在向量库**。
	//	而"发布 → 改正文（pending）→ 归档"泄露得更彻底，因为它在归档前就已经
	//	不是 indexed 了。
	//
	// 用 indexed_at 同时满足两个诉求：① 非 published 且曾经索引过的条目**
	// 一定会**被清一次；② 从没索引过的草稿永远不会进清理轮（否则每 30s 有
	// 20 条草稿被反复"删除"空 point，永远清不完）。
	//
	// 清理完成后由 MarkPurged 把 indexed_at 置回 NULL —— 那是"这次已经对齐过了"
	// 的标记，三态闭集里没有第四个"已删除"，而 pending 正是"与索引不一致、
	// 等下一次对齐"。
	ListPurgeWork(ctx context.Context, limit int) ([]*mechops.KnowledgeEntry, error)

	// MarkPurged 清理完成：index_state=pending、indexed_at=NULL、index_error=''。
	//
	// indexed_at 置 NULL 是"这次已经对齐过了"的标记（见 ListPurgeWork 的说明）。
	MarkPurged(ctx context.Context, id uint64) error

	// MarkIndexed 索引成功：index_state=indexed、indexed_at、index_error=''。
	MarkIndexed(ctx context.Context, id uint64, at time.Time) error

	// MarkIndexFailed 索引失败：index_state=failed、index_attempts=attempts、
	// index_error=<截断 512>、next_index_at=next。
	MarkIndexFailed(ctx context.Context, id uint64, msg string, attempts int, next time.Time) error

	// SearchPublishedKeyword 是关键词档的候选读：SQL LIKE 命中
	// title / symptom / cause 三字段之一，且只取 published。
	//
	// 它返回**候选**而不是结果：打分（标题命中 / 正文命中词数）在 Go 侧做，
	// 因为"至少 1 个词命中标题，或 ≥2 个词命中正文"这条替换条件是语义判断，
	// 写进 SQL 会变成跨方言的字符串函数拼盘。
	SearchPublishedKeyword(ctx context.Context, terms []string, q KnowledgeQuery, limit int) ([]*mechops.KnowledgeEntry, error)

	// GetPublishedByCodes 是检索侧的**二次回查**（不变量 I3 的唯一实现）：
	// 归档之后 30s 内索引里还有 point，只靠 worker 清理会给出一个已下架的答案
	// —— "知识库里有一条已经不用的处置办法"比不回答危险。
	GetPublishedByCodes(ctx context.Context, codes []string) ([]*mechops.KnowledgeEntry, error)

	// CountUnindexedPublished 数"已发布但索引还没跟上"的条目。
	//
	// 它是 `degraded=index_lagging` 的判据，**不是可选项**：没有它，
	// "发布后 30s 内检索"必现假拒答 —— 而验收现场的第一件事就是发一条再去搜。
	// 一次计数查询比"等 worker 跑一轮"便宜得多。
	CountUnindexedPublished(ctx context.Context) (int64, error)

	// IncHitCount 累加被点开次数，返回累加后的值。
	IncHitCount(ctx context.Context, code string) (int, error)

	// ListReviewCandidates 读**工单的 review_json** 拼审核队列。
	//
	// ⚠️ 候选不是行：它们是 `mechops_work_orders.review_json.knowledge_candidates[]`
	// 的数组元素（≤5 条、**没有 ID**）。跨方言铁律禁止在 SQL 里解析 JSON，
	// 所以这里"用 reviewed_at 索引窗口 + LIMIT 收窄扫描，再在 Go 侧解析"。
	//
	// 幂等锚点只能是**工单 ID**（候选没有 ID）：与验收"同一工单最多 1 条"
	// 天然同构，落点就是 uk_kb_source。
	ListReviewCandidates(ctx context.Context, q CandidateQuery) ([]*CandidateGroup, int64, error)
}

// KnowledgeCreate 是 CreateEntryTx 的落库入参（白名单列一次给全）。
//
// **没有 Status / ReviewedBy / Version**：状态由用例决定（建 = draft，或
// 带头 review 则同一事务里发布），审核人只能是调用者。把它们放进入参等于允许
// 调用方直接指定"这条已审核"，那是 I1 的缺口。
type KnowledgeCreate struct {
	Title          string
	FaultCode      string
	FaultFamily    string
	ResourceType   string
	Symptom        string
	Cause          string
	ActionsJSON    string
	ConditionsJSON string
	TagsJSON       string
	CreatedBy      uint64
	CreatedByName  string
	// SourceOrderID 为 nil = 手工条目（不受"一单一知识"限制）。
	SourceOrderID    *uint64
	SourceReviewedAt *time.Time
	// SelfReviewed 只在 Published 为 true 时有意义：审核人 == 创建人（裁决 R-2）。
	SelfReviewed bool
	// Published 为 true 时在**同一个事务**里发布（POST 带 review 的路径）：
	// 建行 + 写审核证据 + version=1 + index_state=pending。
	//
	// 为什么必须同事务："建了一条已发布的"与"建了一条草稿再发"对用户是同一件
	// 事，但分两步会留下一个"草稿存在但没发出去"的中间态 —— 而那个中间态在
	// 前端看起来就是"我提交了但没生效"。
	Published      bool
	ReviewedBy     uint64
	ReviewedByName string
}

// KnowledgePatch 是"要改哪些列"的落库形状。
//
// 用指针而不是值：nil = 这次不改这一列。值语义会把"没提到"与"改成空"混成
// 一件事，于是一次只改标签的 PATCH 会顺手清空正文。
//
// 白名单两组（判定在 biz，落库按 IsContentField 分流）：
//
//	元数据 resource_type / fault_family / tags
//	正文   title / symptom / cause / actions / conditions / fault_code
type KnowledgePatch struct {
	Title          *string
	FaultCode      *string
	FaultFamily    *string
	ResourceType   *string
	Symptom        *string
	Cause          *string
	ActionsJSON    *string
	ConditionsJSON *string
	TagsJSON       *string
	// ContentChanged 由 biz 按 IsContentField 判出来：true ⇒ 同一事务里退回
	// draft 并清空审核证据。**故意不在 store 里重算**：白名单只有一处定义
	// （model 的 IsContentField），重算等于给它开第二份定义。
	ContentChanged bool
}

// KnowledgePublish 是发布的审核证据（decision 已在 biz 分流：reject 不进
// store，只有 approve 会调用 PublishEntryTx）。
type KnowledgePublish struct {
	ReviewedBy     uint64
	ReviewedByName string
	// SelfReviewed = reviewed_by == created_by（单管理员部署的现实，裁决 R-2）。
	SelfReviewed bool
}

// KnowledgeArchive 是归档入参。
type KnowledgeArchive struct {
	ArchivedBy    uint64
	ArchiveReason string
}

// KnowledgeQuery 是条目列表与检索共用的过滤集。
//
// 字段全部"零值 = 不过滤"，只有 Status **例外**：空串 = 不过滤，非空且不在
// 闭集里 → 400（不静默当"不过滤"，那会让一个拼错的参数变成"给你看全部"）。
type KnowledgeQuery struct {
	Page Page
	// Status / FaultCode / ResourceType 是等值过滤（空串 = 不过滤）。
	Status       string
	FaultCode    string
	ResourceType string
	// Q 是关键词（LIKE 命中 title / symptom / cause 三字段）。
	Q string
	// SelfReviewed 为 nil = 不过滤（给审计用：`?self_reviewed=true` 筛出
	// "自审上线的知识"，不需要新端点也不需要翻日志）。
	SelfReviewed *bool
}

// CandidateQuery 是审核队列的入参。
type CandidateQuery struct {
	// Since 是 review 时刻的下界（缺省 = 30 天前，裁决 R-3：候选**不落库**，
	// 用时间窗自动出队，不建第二张表）。
	Since time.Time
	// Dom 空串 = 不限（知识不分中心，但队列按工单的 dom 过滤是合理的：
	// 路段管理员只想看自己路段的复盘）。
	Dom   string
	Limit int
}

// CandidateGroup 是一张工单的候选组（审核队列的一行）。
type CandidateGroup struct {
	OrderID    uint64
	OrderNo    string
	OrderTitle string
	ReviewedAt *time.Time
	Candidates []CandidateItem
	// PromotedEntryCode 非空 = 这张单已经产出过知识（uk_kb_source 命中）。
	//
	// 它是"同一工单最多 1 条"在**读侧**的答案：前端据此把该行标成"已采纳"
	// 并禁用采纳按钮，而真正的并发保证在唯一索引上。
	PromotedEntryCode  string
	PromotedEntryTitle string
	// BlockedReason 说明为什么这一行暂时不能采纳（空串 = 可以）。
	BlockedReason string
}

// CandidateItem 是 review_json 里的一条候选（解析后的形状）。
//
// **没有 ID**：候选是数组元素，位置就是它的身份。所以接口用 index 定位，
// 且必须比对 title —— 复盘被修订过之后，同一个 index 可能已经是另一条候选
// （那是 409 mechops.knowledge_candidate_stale，不是一个静默采纳）。
type CandidateItem struct {
	Index       int
	Title       string
	Body        string
	Tags        []string
	SubmittedBy uint64
	SubmittedAt string
}

// KnowledgeIndex 是向量索引的端口（**只被索引 worker 与检索调用**）。
//
// 三条纪律：
//
//  1. **写路径永不调用它**。发布/归档/改正文只改 DB 的 index_state；否则
//     "Qdrant 抖动"会变成"管理员发不出去知识"。
//  2. **它是投影，不是真值**。条目本体在 MySQL；索引失败只影响"能不能按语义
//     搜到它"，不影响它存在、也不影响关键词模式搜到它。
//  3. **nil = 未装配**（= 没配 embedding 密钥）。此时检索固定走 keyword 且
//     `degraded=embedder_unconfigured` —— 复用既有 nil 语义，不新增标志位
//     （与 Options.Knowledge 的 nil 语义同一口径）。
type KnowledgeIndex interface {
	// Ensure 建集合与载荷索引（幂等；装配期与每次 worker 启动各调一次）。
	Ensure(ctx context.Context) error
	// Embed 把文本转成向量（复用平台同一个 embedder 实例，不新建)。
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Upsert 批量写 point（调用方保证"先删后写"，见 worker 的 ④）。
	Upsert(ctx context.Context, docs []KnowledgeIndexDoc) error
	// DeleteByEntry 删掉某个 entry_code 的全部 point（含历史版本）。
	DeleteByEntry(ctx context.Context, entryCode string) error
	// Search 是 top-K 向量检索，带故障码/设备类型的载荷过滤。
	Search(ctx context.Context, vector []float32, q KnowledgeIndexQuery) ([]KnowledgeIndexHit, error)
}

// KnowledgeIndexDoc 是一个待索引的段落（一条条目最多 4 段）。
//
// Text 是**待向量化**的文本（标题 + 段落），Vector 是向量化之后回填的结果。
// 两者都在这个结构里，是因为切段规则属于本域（biz），而向量化属于装配层
// （cmd 的适配器）：适配器不该知道"一条知识有四段"。
type KnowledgeIndexDoc struct {
	EntryCode string
	Anchor    string
	Version   int
	Title     string
	Text      string
	Vector    []float32
	FaultCode string
	// FaultFamily / ResourceType 进 payload 是为了将来能在向量侧过滤；
	// 本期的过滤条件只有故障码与设备类型（与 KeywordScanLimit 同口径）。
	FaultFamily  string
	ResourceType string
}

// KnowledgeIndexQuery 是向量检索的过滤集。
type KnowledgeIndexQuery struct {
	FaultCode    string
	ResourceType string
	Limit        int
}

// KnowledgeIndexHit 是一条命中的段落。
//
// **带 anchor 与 version**：没有它们，"引用可点击"就退化成"给你一条知识的名字"
// —— 而段落级引用正是本期不复用平台 knowledge.Search 的理由之一（那边
// SearchHit 连"命中的是哪一段"都不携带）。
type KnowledgeIndexHit struct {
	EntryCode string
	Anchor    string
	Version   int
	Score     float64
}

// ---------------------------------------------------------------------------
// T-45：检索结果的响应结构（§6.1）
// ---------------------------------------------------------------------------

// KnowledgeSearchResult 是 GET /knowledge/search 的响应体。
//
// `answer` 与 `citations` 的对应关系是**强约束**：citations[k] 的
// (entry_code, anchor) 必等于 answer.sections 里某一项的 (entry_code, anchor)，
// 不多不少。这条由 BuildAnswer 一个函数保证（两段从同一个切片派生）。
type KnowledgeSearchResult struct {
	RetrievalMode string `json:"retrieval_mode"`
	Degraded      string `json:"degraded"`
	// MinScore 回显当前阈值（口径变化对评测可见，不用 diff 代码）。
	MinScore float64 `json:"min_score"`
	Refusal  Refusal `json:"refusal"`
	// Answer 拒答时为 null（`refused ⇒ answer == nil`）。
	Answer *KnowledgeAnswer `json:"answer"`
	// Citations 拒答时可能非空但每条都标 weak（"拒答不等于隐瞒线索，
	// 但绝不能被当成答案"）。
	Citations []KnowledgeCitation `json:"citations"`
	TookMS    int                 `json:"took_ms"`
	// Total 是去重后的命中条目数（前端用来显示"命中 N 条"）。
	Total int `json:"total"`
}

// Refusal 是拒答段。
type Refusal struct {
	Refused bool   `json:"refused"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// KnowledgeAnswer 是抽取式答案（本期唯一形态）。
type KnowledgeAnswer struct {
	Mode     string             `json:"mode"`
	Sections []KnowledgeSection `json:"sections"`
}

// KnowledgeSection 是一段原文证据。
type KnowledgeSection struct {
	EntryCode string `json:"entry_code"`
	Anchor    string `json:"anchor"`
	Heading   string `json:"heading"`
	Text      string `json:"text"`
}

// KnowledgeCitation 是一条可点击引用。
type KnowledgeCitation struct {
	EntryCode string `json:"entry_code"`
	Title     string `json:"title"`
	Version   int    `json:"version"`
	Anchor    string `json:"anchor"`
	Heading   string `json:"heading"`
	Snippet   string `json:"snippet"`
	// URL 是前端可直接跳的深链接（带锚点，落到详情页的对应段落）。
	URL string `json:"url"`
	// Weak 为 true 表示"相关度不足，仅供参考"（below_threshold 的拒答里
	// 仍然返回线索，但每条都标 weak）。
	Weak bool `json:"weak"`
}

// ---------------------------------------------------------------------------
// T-49：绩效五维评价的端口与读模型（FR-704）
// ---------------------------------------------------------------------------

// PerformanceRepo 是绩效的唯一存储端口。
//
// ⚠️ **它没有 Update、没有 Delete** —— 这不是漏了，是「锁定后不可改」的兑现
// 方式：快照一旦写入就没有改写路径（表里也没有 delete_marker）。谁想在端口上
// 加 UpdateSnapshot，先读 model/mechops/performance.go 那三条结构性决定。
//
// nil = 装配缺陷（→ 501 mechops.not_wired），**不是"这个周期没有数据"**
// （空视图会让人以为考核期是空的，而真相是端口没接上）。
type PerformanceRepo interface {
	// ListCohortOrders 取窗口内的**整批工单**（一次查询，连三个 LEFT JOIN）。
	//
	// 为什么是"取回行"而不是 5 条 GROUP BY：
	//  ① SLA 判定要读 props_json（跨方言铁律禁止在 SQL 里解析 JSON）与
	//     `TIMESTAMPDIFF` / `julianday` 两套写法 —— 下推等于两处各写一遍判定；
	//  ② 5 条查询是 5 个快照，期间有人改一张单，"中心维总量"与"班组维总量"
	//     就会不等 —— 而那正是我们要防的现象。
	// 取回一份切片后五个维度是**同一份切片的五次分组**（GroupByDims），
	// 「五个维度总量逐列相等」因此在结构上不可能不成立。
	ListCohortOrders(ctx context.Context, q PerfCohortQuery) ([]PerfOrderRow, error)

	// CohortTotal 是"另一条算法路径"的独立总量（不带 GROUP BY 的 COUNT/SUM）。
	//
	// 存在的唯一理由是**对账**：A 路径（GroupByDims 的 Go 分组求和）与 B 路径
	// （这一条 SQL）算法不同，相等才有信息量 —— 它证明"SQL 的 WHERE 与 Go 的
	// 分组没有漏行"。如果总量也从 A 的桶求和来，对账就是同义反复。
	//
	// 只能算 SQL 可表达的列（received / cancelled / resolved / labeled /
	// rework_yes）：sla_* 与 repair_minutes_sum 需要 props_json 与跨方言时间差，
	// 下推违反 §4.1；它们由"五维逐列相等"那条更强的断言覆盖。
	CohortTotal(ctx context.Context, q PerfCohortQuery) (PerfCohortTotal, error)

	// AggregateAvailabilityByDim 返回可用率样本的分组计数。
	//
	// **一条 SQL 按五个列分组**（不是 5 条 GROUP BY）：五条查询是五个快照，
	// 期间写入一条样本就会让两个维度的总量不等，于是不变量会随机报 500。
	// 一条 cube 查询 + Go 侧按维度累加 → 五个维度的总量结构上必然相等。
	//
	// 分母谓词与 `Availability`（store/status.go）**共用同一个常量**
	// `availBaseWhere` —— 不新写一套谓词（两套写法必然漂）。
	AggregateAvailabilityByDim(ctx context.Context, q PerfAvailQuery) ([]PerfAvailRow, error)

	// InsertSnapshot 把一个 `(period, scope)` 的全部桶行**在一个事务里**写入。
	//
	// 撞 `uk_perf_snapshot` → errs.ErrConflict（调用方据此转 409 并回读既有锁
	// 信息）。**先查后写挡不住并发**：两个 lock 请求都查到 0 行，然后都 INSERT。
	InsertSnapshot(ctx context.Context, rows []mechops.PerformanceSnapshot) error

	// GetSnapshot 读一个 `(period, scope)` 的快照行；**0 行 = 未锁**（(nil,nil)，
	// 不是 not-found）。
	GetSnapshot(ctx context.Context, periodKey, scopeKey string) ([]mechops.PerformanceSnapshot, error)

	// ListLockedPeriods 列已锁的 `(period, scope)`。scopeKeys 为 nil = 不限
	// （超管）；空切片不等于不限（fail-closed 见 domFilter）。
	ListLockedPeriods(ctx context.Context, scopeKeys []string, p Page) ([]PerfLockRow, int64, error)

	// CountDrift 数"窗口内 updated_at > asOf 的工单"。
	//
	// 这是「不可改」与「事实还在变」并存的那一半：D-2 的裁决是**锁后补录落已锁
	// 窗口的单算下一期**（不重开锁、不重算），但必须看得见 —— 否则"月报说 92%"
	// 与"工单列表里多出 3 张单"之间没有任何解释。
	CountDrift(ctx context.Context, q PerfDriftQuery) (int64, error)

	// GroupClosedOrderCosts 按一个口径（FA / 中心 / 供应商）返回**已关单的成本
	// 聚合原料**（T-50 单均成本三张表）。
	//
	// 它落在**报表读端口**上而不是 OrderRepo 上：这是一个报表读模型（与
	// PerfOrderRow 同类），而 OrderRepo 是工单的写入面 —— 往那边加方法会让每个
	// 实现 OrderRepo 的测试替身都要改（本域有 5 个）。
	//
	// 返回 `CostSummaryAggRow` 而不是新造一个结构：那 17 个字段必须与
	// `OrderRepo.CostSummary` 的**逐字相同**，否则两张报表的单均成本会差几分钱。
	// `LevelCode` 在这里承载的是分组键（由调用方按 GroupBy 解释）。
	GroupClosedOrderCosts(ctx context.Context, q PerfCostQuery) ([]CostSummaryAggRow, error)
}

// 成本分析的分组口径闭集（FR-705 原文「成本分析按 FA/中心/供应商」）。
const (
	// CostGroupByFA 按功能体（`mechops_work_orders.fa_id`）。NULL 进「未关联功能体」。
	CostGroupByFA = "fa"
	// CostGroupByDom 按中心（`dom`）。空进「未归中心」。
	CostGroupByDom = "dom"
	// CostGroupByVendor 按供应商（`mechops_resources.vendor`）。空进「未登记供应商」。
	CostGroupByVendor = "vendor"
)

// CostGroupBys 返回三个分组口径的副本（顺序即报表里的三张表顺序）。
func CostGroupBys() []string { return []string{CostGroupByFA, CostGroupByDom, CostGroupByVendor} }

// IsCostGroupBy 报告 raw 是否属于三个口径之一（拼错的 400，不静默当 fa）。
func IsCostGroupBy(raw string) bool {
	return raw == CostGroupByFA || raw == CostGroupByDom || raw == CostGroupByVendor
}

// PerfCostQuery 是成本分组聚合的入参。
//
// 窗口在 `closed_at` 上（半开 [From, To)），与 T-30 的 `/orders/cost-summary`
// **同一切窗维度** —— 分母必须同源，否则"两个页面的单均成本相等"这条验收
// 在结构上不成立。
type PerfCostQuery struct {
	From    time.Time
	To      time.Time
	GroupBy string
	// Domains 为 nil 表示不限；空切片 ≠ 不限（fail-closed 见 domFilter）。
	Domains []string
}

// PerfCohortQuery 是同期群（cohort）的窗口与范围。
//
// **所有六指标共用同一批工单** = 窗口内 `created_at ∈ [From, To)` 的单。
// 不是"接报按 created、修复按 resolved"两套窗口 —— 那样会出现"上月创建的单
// 本月修复"，修复数能超过接报数，而"总量"必须是唯一的（否则「之和 = 总量」
// 没有意义）。代价是右删失，用 `as_of` + `resolved < received` 的差额显性化。
type PerfCohortQuery struct {
	From time.Time
	To   time.Time
	// Domains 为 nil 表示不限；**空切片不等于不限**：fail-closed 由 biz 层用
	// 固定谓词表达（与 CostSummaryQuery 同口径）。
	Domains []string
}

// PerfOrderRow 是一张工单 + 三个 LEFT JOIN 的读模型（工单侧唯一的一条查询）。
//
// 三个 LEFT JOIN 的结果全部用**零值**表达"没连上"（`COALESCE(...,”)` /
// `COALESCE(...,0)`），因为拿 NULL 进 Go 的 string 字段会在某些驱动上报错，
// 而"空串进哨兵桶"是 biz 纯函数的职责（BucketKey）。
//
// `LabelID == 0` 是"这条 incident 没有标注行"的标记（自增主键从 1 开始，0 不
// 可能是真实 id）；`incident_id IS NULL` 的单（现场报修 / 台账整改）永远没有
// 标注行 —— 所以返修率的分母必然小于总单数。
type PerfOrderRow struct {
	ID           uint64
	OrderNo      string
	Dom          string
	AssigneeTeam string
	Status       string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	ResolvedAt   *time.Time
	ClosedAt     *time.Time
	IncidentID   *uint64
	FaID         *uint64

	// ---- 派生的输入（T-30 的两套快照）----
	FaultStartedAt       *time.Time
	PropsJSON            string
	SLAMinutes           *int
	SLADueAt             *time.Time
	SLAEscalatedAt       *time.Time
	LaborMinutes         *int
	LaborRateCent        *int64
	PartsCostCent        *int64
	ContractorCostCent   *int64
	DowntimeMinutes      *int
	DowntimeLossRateCent *int64

	// ---- LEFT JOIN mechops_resources（缺行时全为空串 → 哨兵桶）----
	Vendor            string
	Manufacturer      string
	MaintenanceVendor string
	OwnerTeam         string
	RDom              string

	// ---- LEFT JOIN mechops_alert_labels ----
	Rework  string
	LabelID uint64
}

// PerfCohortTotal 是 B 路径（独立 SQL）算出来的总量。
//
// 只含 SQL 可表达的列，理由见 PerformanceRepo.CohortTotal。字段全是整数。
type PerfCohortTotal struct {
	Received  int
	Cancelled int
	Resolved  int
	Labeled   int
	ReworkYes int
}

// PerfAvailQuery 是可用率侧聚合的窗口与范围。
type PerfAvailQuery struct {
	From    time.Time
	To      time.Time
	Domains []string
}

// PerfAvailRow 是可用率侧的一个 (维度, 桶) 计数。
//
// 不复用 `mechops.AvailabilityPoint`：它的 `AvailabilityPct` 是 float64 且
// **不可加**（model/mechops/status.go）。比率只能由分子分母现算，而"把一堆
// 四舍五入过的百分比加权平均"会引入取整残留 —— 那正是我们全链路禁 float 的
// 理由。这里只出分子分母两个整数。
type PerfAvailRow struct {
	Dim      string
	Bucket   string
	UpCnt    int64
	TotalCnt int64
}

// PerfDriftQuery 是 drift 计数的入参。
type PerfDriftQuery struct {
	From    time.Time
	To      time.Time
	Domains []string
	// AsOf 是快照的数据口径时刻：数 `updated_at > AsOf` 的工单。
	AsOf time.Time
}

// PerfLockRow 是"已锁周期"列表的一行（一个 `(period, scope)` 一行）。
type PerfLockRow struct {
	PeriodKey  string     `json:"period_key"`
	PeriodFrom time.Time  `json:"period_from"`
	PeriodTo   time.Time  `json:"period_to"`
	ScopeKey   string     `json:"scope_key"`
	LockedAt   *time.Time `json:"locked_at"`
	LockedBy   uint64     `json:"locked_by"`
	AsOf       *time.Time `json:"as_of"`
	// Buckets 是这个锁写下的快照行数（5 维 × 桶数）。
	Buckets int `json:"buckets"`
}

// PerfAdditive 是 **14 个可加基数** 的固定集合（全部整数，零 float）。
//
// 「五维之和 = 总量」**只在这个结构上成立**：比率不参与求和（总量比率是
// `Σnum / Σden`（加权），不是 `Σrate`）。所以响应里同时给 num / den / rate_bp，
// 而**绝不返回"五维比率之和"这种字段**（那不是不变量，是错的数学）。
//
// 计数器用 int、金额用 int64 分、时长用 int64 分钟 —— 与 order_cost.go 的
// 口径 1/2 逐字一致。
type PerfAdditive struct {
	Received         int   `json:"received"`
	Cancelled        int   `json:"cancelled"`
	Resolved         int   `json:"resolved"`
	SLAJudgeable     int   `json:"sla_judgeable"`
	SLAMet           int   `json:"sla_met"`
	Labeled          int   `json:"labeled"`
	ReworkYes        int   `json:"rework_yes"`
	RepairMinutesSum int64 `json:"repair_minutes_sum"`
	AvailUpCnt       int64 `json:"avail_up_cnt"`
	AvailTotalCnt    int64 `json:"avail_total_cnt"`
	CostCompleteN    int   `json:"cost_complete_n"`
	CostCompleteCent int64 `json:"cost_complete_cent"`
	CostClosedN      int   `json:"cost_closed_n"`
	CostKnownCent    int64 `json:"cost_known_cent"`
}

// PerfAdditiveFields 是 14 个可加列的名字（顺序即 CSV 列序 / 断言顺序）。
var PerfAdditiveFields = []string{
	"received", "cancelled", "resolved", "sla_judgeable", "sla_met", "labeled",
	"rework_yes", "repair_minutes_sum", "avail_up_cnt", "avail_total_cnt",
	"cost_complete_n", "cost_complete_cent", "cost_closed_n", "cost_known_cent",
}

// Field 按名字取一列的值（未知列名返回 0, false —— 调用方必须当闭集违例）。
//
// 为什么需要"按名字取值"：不变量断言的报错要能说出"是哪一列对不上"，
// 而 `foreach field in additive_fields` 这种写法必然要按名字索引。
func (a PerfAdditive) Field(name string) (int64, bool) {
	switch name {
	case "received":
		return int64(a.Received), true
	case "cancelled":
		return int64(a.Cancelled), true
	case "resolved":
		return int64(a.Resolved), true
	case "sla_judgeable":
		return int64(a.SLAJudgeable), true
	case "sla_met":
		return int64(a.SLAMet), true
	case "labeled":
		return int64(a.Labeled), true
	case "rework_yes":
		return int64(a.ReworkYes), true
	case "repair_minutes_sum":
		return a.RepairMinutesSum, true
	case "avail_up_cnt":
		return a.AvailUpCnt, true
	case "avail_total_cnt":
		return a.AvailTotalCnt, true
	case "cost_complete_n":
		return int64(a.CostCompleteN), true
	case "cost_complete_cent":
		return a.CostCompleteCent, true
	case "cost_closed_n":
		return int64(a.CostClosedN), true
	case "cost_known_cent":
		return a.CostKnownCent, true
	default:
		return 0, false
	}
}

// Add 把 other 累加进自己（逐列整数加法 —— 结合律在 Go 与 SQL 两侧一致，
// 所以"数据库算一遍、Go 再算一遍"的对账是有意义的）。
func (a *PerfAdditive) Add(other PerfAdditive) {
	a.Received += other.Received
	a.Cancelled += other.Cancelled
	a.Resolved += other.Resolved
	a.SLAJudgeable += other.SLAJudgeable
	a.SLAMet += other.SLAMet
	a.Labeled += other.Labeled
	a.ReworkYes += other.ReworkYes
	a.RepairMinutesSum += other.RepairMinutesSum
	a.AvailUpCnt += other.AvailUpCnt
	a.AvailTotalCnt += other.AvailTotalCnt
	a.CostCompleteN += other.CostCompleteN
	a.CostCompleteCent += other.CostCompleteCent
	a.CostClosedN += other.CostClosedN
	a.CostKnownCent += other.CostKnownCent
}

// PerfRate 是一个比率的三件套（分子 / 分母 / 万分比）。
//
// `rate_bp` 是 `*int`：**分母为 0 → null 而不是 0**。0 会被读成"0%"，而真相
// 是"没有样本"（同 costAverage 的 nil）。任何人可用响应里的 num/den 复算
// rate_bp（`(num*10000 + den/2) / den`）。
type PerfRate struct {
	Num    int64 `json:"num"`
	Den    int64 `json:"den"`
	RateBp *int  `json:"rate_bp"`
}

// PerfHandle 是 ⑤ 平均处置时长：`num` 是分钟之和、`den` 是已处置单数。
//
// `minutes` 与 `rate_bp` 一样在 0 分母时为 null。**不做花式取整**：整数除法
// 向下取整，Go 与 SQL 两侧行为一致。
type PerfHandle struct {
	Num     int64  `json:"num"`
	Den     int64  `json:"den"`
	Minutes *int64 `json:"minutes"`
}

// PerfAvail 是 ⑥ 可用率（分子/分母/万分比 + 是否被保留期截断）。
type PerfAvail struct {
	Num     int64 `json:"num"`
	Den     int64 `json:"den"`
	RateBp  *int  `json:"rate_bp"`
	Clipped bool  `json:"clipped"`
}

// PerfMetrics 是六指标的响应形状（PRD FR-704 原文那六个）。
type PerfMetrics struct {
	Received     int64      `json:"received"`
	Timeliness   PerfRate   `json:"timeliness"`
	Repair       PerfRate   `json:"repair"`
	Rework       PerfRate   `json:"rework"`
	Handle       PerfHandle `json:"handle"`
	Availability PerfAvail  `json:"availability"`
}

// PerfBucket 是一个桶的冻结基数 + 派生指标。
type PerfBucket struct {
	Bucket   string       `json:"bucket"`
	Label    string       `json:"label"`
	Additive PerfAdditive `json:"additive"`
	Metrics  PerfMetrics  `json:"metrics"`
}

// PerfTotal 是一个维度的合计 —— **它就是该维度五个桶之和，不单独落库、
// 不单独计算**（所以「之和 = 总量」在数据层是恒等式）。
type PerfTotal struct {
	Additive PerfAdditive `json:"additive"`
	Metrics  PerfMetrics  `json:"metrics"`
}

// PerfDimension 是一个维度的完整切片（桶 + 合计）。
type PerfDimension struct {
	Dim     string       `json:"dim"`
	Label   string       `json:"label"`
	Buckets []PerfBucket `json:"buckets"`
	Total   PerfTotal    `json:"total"`
}

// PerfCohort 是同期群的三件套（接报 / 取消 / 有效）。
//
// `effective = received - cancelled` 是"有效总量"：`received` 含取消单
// （"接报过"是事实），但**所有比率的分母剔除取消单**。
type PerfCohort struct {
	Received  int64 `json:"received"`
	Cancelled int64 `json:"cancelled"`
	Effective int64 `json:"effective"`
}

// PerfDrift 是"锁后窗口内又被改动的工单"。
//
// `Since` 为 nil = 还没锁（没有口径时刻可对），此时 `Orders = 0, Stale = false`。
type PerfDrift struct {
	Since  *time.Time `json:"since"`
	Orders int64      `json:"orders"`
	Stale  bool       `json:"stale"`
}

// PerformanceView 是 GET /v1/mechops/performance 的响应体。
//
// **不返回"总量"的单独副本**（总量 = 五个桶之和）；`Metrics` 这一层是六指标
// 的读面，它的数取自"五个维度逐列相等"之后的公共总量 —— 只有五维真的相等，
// 它才有定义。
type PerformanceView struct {
	PeriodKey  string    `json:"period_key"`
	PeriodFrom time.Time `json:"period_from"`
	PeriodTo   time.Time `json:"period_to"`
	ScopeKey   string    `json:"scope_key"`

	// Source 是 `snapshot`（已锁 → 读快照）或 `live`（未锁 → 实时聚合）。
	// 绩效页与报表**同源**（都走 AssemblePerformance），否则"报表说 92%、
	// 绩效页说 91%"就会成为可能。
	Source   string     `json:"source"`
	Locked   bool       `json:"locked"`
	LockedAt *time.Time `json:"locked_at"`
	LockedBy *uint64    `json:"locked_by"`
	AsOf     time.Time  `json:"as_of"`

	Cohort     PerfCohort      `json:"cohort"`
	Metrics    PerfMetrics     `json:"metrics"`
	Dimensions []PerfDimension `json:"dimensions"`

	// LabeledRatio 是"有标注的单 / 有效单"（返修率的分母覆盖率）。
	//
	// 必须一起返回：没有告警的单永远没有标注行 → 返修率分母必然小于总单数，
	// 且遗漏**集中在"无告警的现场报修"**。所以"返修率变好"可能是"现场报修
	// 变多"，读者要能看出分母覆盖率（登记 R-3）。
	LabeledRatio PerfRate `json:"labeled_ratio"`

	Drift               PerfDrift `json:"drift"`
	AvailabilityClipped bool      `json:"availability_clipped"`
}

// PerformanceQuery 是 GET /performance 与 /performance/export 的入参。
type PerformanceQuery struct {
	// Period 是日历格子：`2026-11`（月）/ `2026-W46`（周）/ `2026-11-10`（日）。
	Period string
	// Scope 是 `all`（缺省）或 `dom:G3`。
	Scope string
	// Dims 为空 = 五维全给；非空时每一项必须在五维闭集内（拼错的 400）。
	Dims []string
}

// PerformanceLocksQuery 是 GET /performance/locks 的入参。
type PerformanceLocksQuery struct {
	Page Page
}

// LockPerformanceInput 是 POST /performance/locks 的入参。
type LockPerformanceInput struct {
	Period string
	Scope  string
	// Note 是可选备注（进审计 payload，不落快照：快照只存数）。
	Note string
}

// LockResult 是 POST /performance/locks 的响应。
type LockResult struct {
	PeriodKey string    `json:"period_key"`
	ScopeKey  string    `json:"scope_key"`
	Locked    bool      `json:"locked"`
	LockedAt  time.Time `json:"locked_at"`
	LockedBy  uint64    `json:"locked_by"`
	AsOf      time.Time `json:"as_of"`
	// Buckets 是这次锁写下的快照行数（5 维 × 桶数）。
	Buckets int `json:"buckets"`
}

// PerformanceExport 是导出用例的结果（CSV 渲染在 service 层）。
//
// `Source` 与 `Rows` 一起给：**未锁也允许导出**（那是最容易被当成"正式结论"
// 带走的一份数，最该留痕），所以文件里必须能看出它是实时数还是快照数。
type PerformanceExport struct {
	PeriodKey string
	ScopeKey  string
	Source    string
	AsOf      time.Time
	Dims      []string
	Rows      []PerfExportRow
}

// PerfExportRow 是导出的一行（维度 × 桶）。
type PerfExportRow struct {
	Dim      string
	Bucket   string
	Label    string
	Additive PerfAdditive
	Metrics  PerfMetrics
}

// ---------------------------------------------------------------------------
// T-50：周期报表与成本分析（FR-705）的端口与读模型
// ---------------------------------------------------------------------------

// ReportRunRepo 是跑批行（第 39 张表）的唯一存储端口。
//
// ⚠️ **它没有 Delete** —— 跑批行不提供删除（"重来一次"的出口是手动重发，
// 而重发不重算）。
//
// nil = 装配缺陷（→ 501 mechops.not_wired）。
type ReportRunRepo interface {
	// InsertRun 插入一条跑批行。**撞 uk_mrrun_period → errs.ErrConflict** ——
	// 这条唯一索引是「同周期不产生第二行」的幂等锚点，调用方靠"插入失败再回读"
	// 判定幂等，**不靠先查后写**（后者有并发窗口）。
	InsertReportRun(ctx context.Context, run *mechops.ReportRun) error
	// UpdateRun 回填状态 / 产物 id / 投递结果（唯一有 UPDATE 路径的报表表 ——
	// 跑批是一次**过程**，状态会前进；快照表相反，它是结论）。
	UpdateReportRun(ctx context.Context, run *mechops.ReportRun) error
	// GetRun 点查。找不到 → errs.ErrNotFound。
	GetReportRun(ctx context.Context, id uint64) (*mechops.ReportRun, error)
	// ListRuns 分页列表（过滤见 ReportRunQuery）。
	ListReportRuns(ctx context.Context, q ReportRunQuery) ([]*mechops.ReportRun, int64, error)
	// LatestRun 按唯一键点查。**没找到返回 (nil, nil)** —— 调用方在
	// "插入撞唯一"之后回读它来回答"那一条是谁"，把 not-found 当错误会把幂等
	// 分支变成 500。
	LatestReportRun(ctx context.Context, reportType, periodKey, scopeKey string) (*mechops.ReportRun, error)
}

// ReportRunQuery 是跑批列表的过滤集（零值 = 不过滤）。
type ReportRunQuery struct {
	ReportType string
	PeriodKey  string
	Status     string
	// ScopeKeys 为 nil = 不限（超管）；空切片 = match nothing（fail-closed）。
	ScopeKeys []string
	Page      Page
}

// PeriodReportPort 是**平台 report 域**在本域的窄缝（唯一允许碰平台排期器的地方）。
//
// 三条纪律：
//
//  1. **实现只在 cmd/ongrid/mechops_report.go**。`biz/mechops` 至今 0 个跨
//     biz import（`.go-arch-lint.yml` 允许但项目惯例不允许），本期不破例 ——
//     沿用 `cmd/ongrid/mechops_knowledge.go` 的先例。
//  2. **排期复用平台的 `report_schedules`**（C-04 冻结）：本域写的每一行都带
//     `scope_json.kind="mechops"`，那是**唯一的域标记**。读列表时在 Go 侧过滤
//     （跨方言铁律：SQL 里不解析 JSON）。
//  3. **`scope_json` 不能落进平台采集器**：平台的 `FactsCollector` 的 Scope 只有
//     fleet_tags / edge_ids / severity_min 三个字段，`ParseScope` 对未知键**静默
//     忽略** —— 于是它会把 mechops 的范围读成零值（= 全域）并生成一份**平台
//     车队报告**。所以生成端必须按 `scope_json.kind` 分流（`mechopsReportRouter`），
//     不是"顺手复用平台生成器"。
//
// nil = 装配缺陷（→ 501 mechops.not_wired）。
type PeriodReportPort interface {
	// CreateSchedule 建一条平台排期行（kind=type、scope_json 写 kind=mechops）。
	CreateSchedule(ctx context.Context, in ReportScheduleCreate) (ReportScheduleView, error)
	// UpdateSchedule 启停 / 改渠道 / 改时区。**只允许改本域排期**：不是本域的行
	// 一律 not-found（不许改到平台排期上 —— 那是跨域写）。
	UpdateSchedule(ctx context.Context, in ReportSchedulePatch) (ReportScheduleView, error)
	// GetSchedule 按 id 取一条（同样只认本域行）。
	GetSchedule(ctx context.Context, id uint64) (ReportScheduleView, error)
	// ListSchedules 列本域的全部排期。
	//
	// **adapter 不做范围过滤**：哪些中心可见是 biz 的行级逻辑（sc.Domains），
	// 放在适配器里会让同一份规则出现两个实现。
	ListSchedules(ctx context.Context) ([]ReportScheduleView, error)
	// SchedulePeriod 算一个排期"当期"的窗口。
	//
	// 为什么要过端口：窗口必须由**平台那个 `PeriodFor`** 算（daily/weekly/
	// monthly 的边界定义只有一处），本域再写一遍就是第二份口径 —— 于是"排期
	// 说这是上周、报表说这是前 7 天"迟早发生。
	SchedulePeriod(ctx context.Context, scheduleID uint64, fireAt time.Time) (ReportPeriod, error)
	// TriggerNow 让平台为 (窗口, scope) 建一份 `reports` 行并异步生成。
	TriggerNow(ctx context.Context, in ReportTrigger) (ReportTriggerResult, error)
	// GetReport 读平台产物（标题 / 状态 / 内容）。
	GetReport(ctx context.Context, reportID string) (ReportArtifact, error)
	// Redeliver 用**同一批渠道**重发一份已生成的内容。
	//
	// **不重新生成内容**：重发 ≠ 重算。快照语义下重算会改数，而这条 run 已经是
	// "发出去过"的事实。
	Redeliver(ctx context.Context, reportID string, channelIDs []uint64) ([]DeliveryOutcome, error)
}

// ReportScheduleView 是一条本域报表排期的对外形状。
type ReportScheduleView struct {
	ID         uint64     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	CronSpec   string     `json:"cron_spec"`
	Timezone   string     `json:"timezone"`
	ScopeKey   string     `json:"scope_key"`
	ChannelIDs []uint64   `json:"channel_ids"`
	Enabled    bool       `json:"enabled"`
	NextFireAt *time.Time `json:"next_fire_at"`
	LastFireAt *time.Time `json:"last_fire_at"`
	LastReport string     `json:"last_report_id"`
	CreatedBy  uint64     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
}

// ReportScheduleCreate 是建排期的入参。
//
// `Type` 只允许 daily/weekly/monthly —— **ad_hoc 不是排期**（它没有 cron，
// 也没有"下一次"）。handler 用它挡 400。
type ReportScheduleCreate struct {
	Name string
	Kind string
	// CronSpec 为空 = 按 kind 取平台默认 cron（平台 CreateSchedule 会补齐）。
	CronSpec   string
	Timezone   string
	ScopeKey   string
	ChannelIDs []uint64
	CreatedBy  uint64
}

// ReportSchedulePatch 是改排期的入参（指针 = "这次不改这一列"）。
type ReportSchedulePatch struct {
	ID         uint64
	Name       *string
	Timezone   *string
	ChannelIDs []uint64
	Enabled    *bool
}

// ReportPeriod 是一段 `[Start, End)` 窗口（平台 Period 的过端口形状）。
type ReportPeriod struct {
	Start time.Time
	End   time.Time
}

// ReportTrigger 是"让平台生成一份报表"的入参。
type ReportTrigger struct {
	// Kind 是**平台**的 reports.kind：daily / weekly / monthly / custom。
	// 注意与四类报表名的差别：ad_hoc 在平台侧是 custom。
	Kind       string
	ScheduleID *uint64
	CreatedBy  uint64
	Timezone   string
	ScopeKey   string
	PeriodFrom time.Time
	PeriodTo   time.Time
	TaskRef    string
	Locale     string
}

// ReportTriggerResult 是 TriggerNow 的返回（平台刚建出来的那一行）。
type ReportTriggerResult struct {
	ReportID    string
	Title       string
	PeriodStart time.Time
	PeriodEnd   time.Time
}

// ReportArtifact 是平台 `reports` 行在本域的只读投影。
type ReportArtifact struct {
	ID           string
	Title        string
	Kind         string
	Status       string
	ErrorMsg     string
	ContentMD    string
	ContentJSON  string
	SummaryText  string
	PeriodStart  time.Time
	PeriodEnd    time.Time
	GeneratedAt  *time.Time
	DeliveryJSON string
}

// DeliveryOutcome 是一个渠道的投递结果（与平台 DeliveryRecord 同构）。
type DeliveryOutcome struct {
	ChannelID   uint64    `json:"channel_id"`
	ChannelType string    `json:"channel_type,omitempty"`
	Status      string    `json:"status"`
	SentAt      time.Time `json:"sent_at"`
	Error       string    `json:"error,omitempty"`
}

// ReportRunClaim 是幂等锚点（ClaimReportRun）的入参。
//
// `ReportID` 的两种取值决定语义：
//   - 空（ad_hoc 事先插 run 的那一步：产物还不存在）→ 插入成功即"我拿到了"；
//   - 非空（平台排期器 / 路由器的生成入口：产物已建好）→ 插入成功即"我拿到了"，
//     而撞唯一时**只有当既有行的 report_id 等于它**才算"我自己那一行"（采纳），
//     否则是真重复（不生成，落一条 failed(duplicate_period) 可见行）。
type ReportRunClaim struct {
	ReportType string
	PeriodKey  string
	PeriodFrom time.Time
	PeriodTo   time.Time
	ScopeKey   string
	ScheduleID *uint64
	ReportID   string
	CreatedBy  uint64
}

// ReportRunView 是跑批的对外形状（列表 / 详情 / 触发响应共用）。
type ReportRunView struct {
	ID             uint64     `json:"id"`
	ReportType     string     `json:"report_type"`
	PeriodKey      string     `json:"period_key"`
	PeriodFrom     time.Time  `json:"period_from"`
	PeriodTo       time.Time  `json:"period_to"`
	ScopeKey       string     `json:"scope_key"`
	ScheduleID     *uint64    `json:"schedule_id,omitempty"`
	ReportID       string     `json:"report_id"`
	Status         string     `json:"status"`
	ErrorMsg       string     `json:"error_msg"`
	DeliveryState  string     `json:"delivery_state"`
	DeliveryJSON   string     `json:"delivery_json"`
	RedeliverCount int        `json:"redeliver_count"`
	GeneratedAt    *time.Time `json:"generated_at,omitempty"`
	PerfLocked     bool       `json:"perf_locked"`
	AvailClipped   bool       `json:"avail_clipped"`
	CreatedBy      uint64     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	// Existing 只在"幂等命中"的响应里为 true（同一窗口已经跑过、本次没有再生成）。
	Existing bool `json:"existing,omitempty"`
	// Retried 只在「上一跑失败（status=failed）、这次重新生成」时为 true。
	//
	// 为什么与 Existing 成对：`existing=true` 承诺"什么都没发生"，而重跑那次
	// **确实又生成了一次**（只是仍写在同一行上）——所以重跑回 `existing=false`
	// + `retried=true`。两个布尔一起读才不歧义：
	//
	//	existing=false retried=false  首次触发
	//	existing=true  retried=false  幂等命中（ready / pending / generating）
	//	existing=false retried=true   failed 之后的重跑（同一行）
	//
	// 为什么必须能区分：失败后重跑要能在审计里数出"重试了几次"，而 run 行上
	// **没有** retry_count 列（不为一个数得出来的东西加列 —— 每跑一条
	// `mechops_report_trigger` 审计，payload.retry_of_failed 就是那个标记）。
	Retried bool `json:"retried,omitempty"`
}

// ReportTriggerInput 是 POST /reports/runs 与 POST /reports/schedules/{id}/run-now
// 的公共入参。
//
// 两条路径共用一个用例，靠 **ScheduleID 是否为 nil** 分流：
//   - ScheduleID == nil → ad_hoc（必须给 From/To）；
//   - ScheduleID != nil → run-now（窗口由平台的 PeriodFor 算，忽略 From/To）。
type ReportTriggerInput struct {
	Type       string
	From       time.Time
	To         time.Time
	Scope      string
	ScheduleID *uint64
}

// PeriodReportContent 是 BuildPeriodReport 的产物（**纯计算 + 纯渲染，不写库**）。
type PeriodReportContent struct {
	// Markdown 是渲染结果（写平台 reports.content_md）。
	Markdown string
	// JSON 是同一份结构化的数（写 reports.content_json，供 T-54 渲染）。
	// 两者由同一个纯渲染函数产出 —— 同 content.go 的 MustJSON + RenderMarkdown
	// 双出模式，所以不可能出现"页面上是 92%、Markdown 里是 91%"。
	JSON string
	// Facts 是渲染用的事实（六指标 + 五维 + 成本 + 口径与缺口）。
	Facts PeriodReportFacts
	// PerfLocked / AvailClipped 会被写进跑批行（决定报表的口径脚注）。
	PerfLocked   bool
	AvailClipped bool
}

// PeriodReportFacts 是报表渲染用的事实集合。
type PeriodReportFacts struct {
	Title               string          `json:"title"`
	ReportType          string          `json:"report_type"`
	PeriodKey           string          `json:"period_key"`
	PeriodFrom          time.Time       `json:"period_from"`
	PeriodTo            time.Time       `json:"period_to"`
	ScopeKey            string          `json:"scope_key"`
	Source              string          `json:"source"`
	LockedAt            *time.Time      `json:"locked_at,omitempty"`
	AsOf                time.Time       `json:"as_of"`
	Cohort              PerfCohort      `json:"cohort"`
	Metrics             PerfMetrics     `json:"metrics"`
	Dimensions          []PerfDimension `json:"dimensions"`
	LabeledRatio        PerfRate        `json:"labeled_ratio"`
	Drift               PerfDrift       `json:"drift"`
	AvailabilityClipped bool            `json:"availability_clipped"`
	// Costs 是三张成本表（fa / dom / vendor）。
	Costs []CostGroupTable `json:"costs"`
}

// CostGroupTable 是一张成本分组表（一个 group_by 口径）。
//
// `Rows` 是 Top N（默认 10）+ 一行「其余 N 项合并」，所以 **Σ Rows 仍然等于
// Overall**（截断之后不变量还成立 —— 这是"Top N"能进报表而不破坏可复算的前提）。
type CostGroupTable struct {
	GroupBy string         `json:"group_by"`
	Label   string         `json:"label"`
	Rows    []CostGroupRow `json:"rows"`
	Overall CostSummaryRow `json:"overall"`
}

// CostGroupRow 是分组表的一行（分组键 + 成本汇总行）。
type CostGroupRow struct {
	Key  string `json:"key"`
	Note string `json:"note,omitempty"`
	CostSummaryRow
}

// CostAnalysisView 是 GET /v1/mechops/reports/cost-analysis 的响应体。
//
// `Overall` 是**窗口全域**的一行（与 `GET /orders/cost-summary` 的 overall
// **逐字段相等**）—— 这是 FR-705 验收「单均成本可复算」的直接判据。
type CostAnalysisView struct {
	From              time.Time      `json:"from"`
	To                time.Time      `json:"to"`
	GroupBy           string         `json:"group_by"`
	RateConfigured    bool           `json:"rate_configured"`
	OrdersRateMissing int            `json:"orders_rate_missing"`
	Overall           CostSummaryRow `json:"overall"`
	Rows              []CostGroupRow `json:"rows"`
}

// CostAnalysisQuery 是成本分析的入参。
type CostAnalysisQuery struct {
	From    time.Time
	To      time.Time
	GroupBy string // fa | dom | vendor
	Domains []string
	TopN    int
}

// RedeliverResult 是手动重发的响应。
type RedeliverResult struct {
	RunID         uint64            `json:"run_id"`
	Attempt       int               `json:"attempt"`
	DeliveryState string            `json:"delivery_state"`
	DeliveryJSON  string            `json:"delivery_json"`
	Outcomes      []DeliveryOutcome `json:"outcomes"`
}

// ---------------------------------------------------------------------------
// T-46 / T-47 诊断线（AI 线）：评测底座端口（FR-603 / FR-604）
// ---------------------------------------------------------------------------

// AIEvalRepo 是 AI 评测底座（两张表）的唯一存储端口。
//
// ⚠️ **方法集里没有任何对 alert_incidents 的写方法** —— 这不是"我们约定不写"，
// 是"写操作在这里根本调不出来"。影子期「绝不改告警状态」的第一道证明就是它
// （第二道是门禁测试，第三道是数据层：anomaly_results 与 alert_incidents 之间
// 没有外键、没有触发器、没有任何写入路径）。谁想在这里加一个
// UpdateIncidentState，先读 deliverables/T-46-47-诊断线-增量设计-v1.0.md §3.1-①。
//
// ⚠️ **它也没有 Update / Delete** —— `mechops_anomaly_results` 是 append-only
// （写入是 INSERT ... ON CONFLICT DO NOTHING）。想"改一个数"只有一条路：
// 确认是 bug，然后发版让算法给出正确的数（新的一天新的一行）。
//
// nil = 装配缺陷（→ 501 mechops.not_wired），**不是"没有评测数据"**：空报表
// 长得像"一切安静"，会让两周影子的结论变成"没有收敛问题"。
type AIEvalRepo interface {
	// GetAnomalyModel 按 model_code 读一个模型；**不存在 → (nil, nil)**。
	//
	// 不存在不是错误：首次部署时 `Migrate` 会种两行，但"种子的写入点是迁移"
	// 这件事要在调用的地方看得出来 —— 调用方据此报 not-seeded 而不是 500。
	GetAnomalyModel(ctx context.Context, modelCode string) (*mechops.AnomalyModel, error)

	// ListAnomalyModels 按 kind 列模型（kind == "" 表示不限）。
	ListAnomalyModels(ctx context.Context, kind string) ([]mechops.AnomalyModel, error)

	// InsertAnomalyResults 批量写入结果行，**幂等**：撞
	// `uk_anomaly_result(model_id, subject_type, subject_id)` 的行被忽略
	// （ON CONFLICT DO NOTHING），返回值是**实际写入的行数**。
	//
	// 为什么不是"先查后写"：两个并发的 worker 都会查到"没有"，然后都 INSERT。
	// 撞键走 ON CONFLICT 而不是 uniqueViolation→409 —— 这里没有"用户请求冲突"
	// 的概念，重算是幂等的，忽略才是对的语义。
	InsertAnomalyResults(ctx context.Context, rows []mechops.AnomalyResult) (int, error)

	// GetAnomalyResult 读一行；**不存在 → (nil, nil)**。
	GetAnomalyResult(ctx context.Context, modelID uint64, subjectType string, subjectID uint64) (*mechops.AnomalyResult, error)

	// ListAnomalyResults 按过滤集列结果行，返回 (rows, total)。
	//
	// `ModelVersion` 非 0 时按它分批（"改阈值 = model_version + 1，旧结果按版本
	// 分批不混算"这条口径的落地点）。`Kind` 非空时要连 models 表过滤（不改结果
	// 表的形状：kind 是模型属性，冗余进结果是第二个可能不一致的副本）。
	ListAnomalyResults(ctx context.Context, q AnomalyResultQuery) ([]mechops.AnomalyResult, int64, error)

	// ScanMergeInput 按设备级告警谓词取窗口内的行（归并输入 + 质量样本共用）。
	//
	// **三条谓词不在这里写**：它们在 `store.applyDeviceIncidentScope`，与 T-18
	// 的 `ScanShadow` 共用同一个函数。漏掉 `COALESCE(scope_type,'') <> 'fa'` 会让
	// 症状行（T-18 的**产出**）进分子分母 —— 实测后果见 store/symptom.go 文件头。
	//
	// 窗口 `[From, To)` 半开、**时区基准完全由调用方给**（first_fired_at 由
	// evaluator 用 time.Now() 写入，SQLite 下绑定 UTC 区间会扫到 0 行）。
	// 返回 (rows, total)：total 是本次扫到的行数上界（实现取 Limit+1 识别截断），
	// total > len(rows) → truncated。
	ScanMergeInput(ctx context.Context, q MergeScanQuery) ([]MergeRow, int64, error)

	// CountAnomalyResultDays 数窗口内某 subject_type 的日行数，并给出首尾日。
	//
	// "days_with_data" 因此可以用 COUNT 在 SQL 里答 —— **不在 SQL 里解析 JSON**
	// （AGENTS.md 硬约束）。返回的 span 带 FirstDay/LastDay（subject_id 的
	// MIN/MAX），所以报表不必再打一次库。
	//
	// ⚠️ 与设计文档的签名差异：设计写的是返回 int，这里返回 AnomalyDaySpan
	// （days + 首尾 subject_id）。多出来的两个值不是新口径，是同一个 COUNT 顺带
	// 得到的 —— 拆成第二个方法会让"行数与首尾日"来自两个快照。
	CountAnomalyResultDays(ctx context.Context, modelID uint64, subjectType string, from, to time.Time) (AnomalyDaySpan, error)

	// CountEvalCases 数金标集规模（`subject_type='eval'` 的行数，按 kind 过滤）。
	//
	// 0 → "没有金标集"（verdict_reason=no_golden_set）。
	// **这是本期唯一一个读 `eval` 行的地方**：T-46/T-47 没有任何路径能往 eval
	// 写行（写入只发生在 MergeShadowOnce / RootCauseQualityOnce，写的是两个
	// `*_day`）—— 这就是"绝不用自造样本宣称达标"的第一道护栏。
	CountEvalCases(ctx context.Context, kind string) (int, error)

	// -----------------------------------------------------------------------
	// T-48（评测台 / 证据卡 / 一键回退）新增的三个方法
	//
	// 三个方法的加入**不破上面任何一条纪律**：
	//   · `SetAnomalyModelStage` 写的是**模型表**（stage / enabled /
	//     stage_entered_at），不是结果表 —— 结果表仍然只有 INSERT / SELECT
	//     （`store/ai_eval_gate.go` 里没有一行 Update / Delete 落到
	//     mechops_anomaly_results 上）。
	//   · 另外两个是**读**方法，不改变写面。
	// -----------------------------------------------------------------------

	// SetAnomalyModelStage 是**唯一**写 `stage` / `enabled` 的地方（一条 UPDATE）。
	//
	// 返回值是回读所需的字段（调用方随后自己再 `GetAnomalyModel` 回读一次 ——
	// "回退 ≤30s 生效"的证明面是 read-after-write，不是内存里的变量）。
	// `reason` 只进审计：模型表没有 reason 列，本期**零新列**（冻结裁决）。
	SetAnomalyModelStage(ctx context.Context, modelCode, stage string, enabled bool, reason string, now time.Time) (ModelStageWrite, error)

	// CountUnattributedEvalCases 数 `model_id = 0` 的金标行（300 条知识问答）。
	//
	// 必须单独一个方法：`CountEvalCases` 走 `JOIN mechops_anomaly_models
	// ON m.id = r.model_id`，`model_id=0` 匹配不到任何行 —— 那个 INNER JOIN 是
	// 故意的（问答金标**不该**被任何 kind 的分母算进去），所以问答面只能自己数。
	CountUnattributedEvalCases(ctx context.Context, subjectType string) (int, error)

	// ListAnomalyResultsByModel 是一个模型 + 一个 subject_type 的行（按 subject_id 升序）。
	//
	// 与 `ListAnomalyResults` 的区别只有一处：**不做 total 计数**（调用方要的是
	// "这几行"，不是"一共多少行"）。评测台按 subject_type **分别读**，不许一次
	// 全读：`AnomalyResultListLimit=1000` 会被 300 问答 + 200 根因 + 卡行挤爆，
	// 混读会让总数被截断而"看起来刚好 200 条"。
	ListAnomalyResultsByModel(ctx context.Context, modelID uint64, subjectType string, limit int) ([]mechops.AnomalyResult, error)
}

// ModelStageWrite 是 SetAnomalyModelStage 的回执（一条 UPDATE 的结果）。
type ModelStageWrite struct {
	ModelCode      string
	Stage          string
	Enabled        bool
	StageEnteredAt time.Time
	// RowsAffected 0 = 这个 model_code 不存在（调用方据此报 404 而不是假装成功）。
	RowsAffected int64
}

// MergeRow 是归并/质量样本的读模型（一行 = 一条设备级告警）。
//
// 比设计类图**多一个 `LabelsJSON`**：级别的权威投影（mechops_alert_scope.level_code）
// 对尚未投影的存量行为空，`shadowRowLevel` 的兜底要读 labels_json。不带它，
// 存量行的级别会全部落成"未知"，`level_unknown` 虚高而 P1 漏报判不出来。
type MergeRow struct {
	IncidentID   uint64
	FaID         uint64
	FaCode       string
	RuleKey      string
	FaultFamily  string
	Title        string
	LevelCode    string
	LabelsJSON   string
	FirstFiredAt time.Time
}

// MergeScanQuery 是 ScanMergeInput 的入参。
type MergeScanQuery struct {
	From time.Time
	To   time.Time
	// Limit 是单次扫描的行数上限；0 → ShadowScanLimit（50000）。
	Limit int
	// NewestFirst=true 时按 first_fired_at **降序**取（T-47 的 samples 要"最近
	// 的 N 条"）；false（默认）时升序 —— 归并要的是一份**确定性**的行序，升序
	// 截断意味着"丢的是晚段"，与 T-18 的截断立场一致。
	NewestFirst bool
	// FaID / SectionCode / Domains 是可选过滤（0/""/nil = 不限）。
	FaID        uint64
	SectionCode string
	Domains     []string
}

// AnomalyResultQuery 是 ListAnomalyResults 的过滤集。
type AnomalyResultQuery struct {
	// ModelID 0 = 不限。
	ModelID uint64
	// Kind 非空时连 models 表按 kind 过滤（"" = 不限）。
	Kind string
	// ModelVersion 0 = 不限；非 0 时按版本分批（不混算）。
	ModelVersion int
	// SubjectType "" = 不限。
	SubjectType string
	// From / To 是 subject_id 的闭区间；0 表示该侧不限。
	From uint64
	To   uint64
	// Limit 0 → AnomalyResultListLimit。
	Limit int
}

// AnomalyResultListLimit 是 ListAnomalyResults 的默认页大小。
//
// 1000 而不是 50000：这张表的正常量级是"每模型每自然日 1 行"（年增 ~730 行），
// 1000 已经是两个模型十几年的量。金标集（T-48）的 200/300 条也远低于它。
const AnomalyResultListLimit = 1000

// AnomalyDaySpan 是"窗口内有数据的天数 + 首尾日"（一次 COUNT/MIN/MAX 的结果）。
//
// FirstDay/LastDay 是 subject_id（日窗口起点的 unix 秒），0 = 还没有行。
// 用 uint64 而不是 time.Time：这一层不做时区换算，打标签是 biz 的事。
type AnomalyDaySpan struct {
	Days     int
	FirstDay uint64
	LastDay  uint64
}

// ---------------------------------------------------------------------------
// FR-108 / FR-109：省标编码与编码申请审批（T-61 ~ T-65）
// ---------------------------------------------------------------------------

// CodeRequestQuery is the storage query of GET /code-requests.
//
// Domains 由用例层按 Scope 填（dom 过滤是唯一的数据级隔离维度），handler
// 不能直接传 —— 与 ResourceQuery 的分层同一条规矩。
type CodeRequestQuery struct {
	Page
	Domains []string
	Status  string
	Keyword string
}

// ProvinceFields is the FR-108 province-standard metadata of one resource.
//
// 只含**省标元数据**五列：resource_code / code_state / code_request_id /
// legacy_code 都**不在**这里 —— 它们是系统维护字段（赋码与回填是唯一写入口），
// 页面 PATCH 改不到，所以不该出现在一个"页面可写"的窄更新结构里。
type ProvinceFields struct {
	EquipNameCode     string
	EquipPositionCode string
	EquipPosition     string
	Longitude         *float64
	Latitude          *float64
}

// CodeAssignment is one "这张草稿资源 = 这个省标主码" pair computed by
// ApproveCodeRequest and applied inside one transaction.
type CodeAssignment struct {
	ResourceID        uint64
	Code              string
	EquipNameCode     string
	EquipPositionCode string
	EquipPosition     string
}

// CodeRequestRepo owns mechops_code_requests / mechops_code_dict_versions
// plus the FR-108 writes on mechops_resources that only this workflow performs
// (draft alignment + code assignment).
//
// 为什么后两组方法（草稿对齐 / 赋码落库）在这一张端口上而不是 ResourceRepo：
// 它们**必须与申请单的状态迁移在同一个事务里**（提交时建草稿、审批时赋码）。
// 拆到两个端口意味着"两步之间可能断"，而断在中间的症状是"单已通过但设备没有
// 码"—— 那是最难被发现的形态。同一个端口、同一段事务，断不了。
type CodeRequestRepo interface {
	CreateCodeRequest(ctx context.Context, r *mechops.CodeRequest) error
	UpdateCodeRequest(ctx context.Context, r *mechops.CodeRequest) error
	GetCodeRequest(ctx context.Context, id uint64) (*mechops.CodeRequest, error)
	ListCodeRequests(ctx context.Context, q CodeRequestQuery) ([]*mechops.CodeRequest, int64, error)
	// NextCodeRequestSeq 返回当日单号的下一个序号（CR-YYYYMMDD-000N 的 N）。
	NextCodeRequestSeq(ctx context.Context, dayPrefix string) (int, error)

	ListDictVersions(ctx context.Context, dictType string) ([]*mechops.CodeDictVersion, error)
	CreateDictVersion(ctx context.Context, v *mechops.CodeDictVersion) error
	// MaxDictVersion 返回该 dict_type 的最新版本号（"" = 还没有版本）。
	MaxDictVersion(ctx context.Context, dictType string) (string, error)

	// SetResourceProvinceFields 是省标元数据的窄更新（不覆盖并发编辑的整行）。
	SetResourceProvinceFields(ctx context.Context, id uint64, f ProvinceFields) error
	// AssignCodesAndApprove 是审批的原子落库：草稿转 approved + 写主码 +
	// 回填省标字段 + 申请单转 approved（单事务，任一步失败整单回滚）。
	AssignCodesAndApprove(ctx context.Context, req *mechops.CodeRequest, assignments []CodeAssignment) error
	// EnsureCodeDrafts 幂等对齐本单 qty 条 pending 草稿，返回草稿 id 与占位码。
	EnsureCodeDrafts(ctx context.Context, req *mechops.CodeRequest) (ids []uint64, codes []string, err error)
	// ListCodeDrafts 返回本单的 pending 草稿（id 升序 = 赋码顺序）。
	ListCodeDrafts(ctx context.Context, reqID uint64) ([]*mechops.Resource, error)
	// RemovePendingDrafts 移除本单的 pending 草稿，返回删除条数。
	//
	// ⚠️ 取消**不再**用它 + UpdateCodeRequest 两步走（QA-R3-03：两步之间是一个
	// 窗口，会造出 cancelled+pending 的孤儿、或把 approved 覆盖成 cancelled）。
	// 取消一律走 CodeRequestStatusWriter.CancelCodeRequestAtomic（见下）。
	RemovePendingDrafts(ctx context.Context, reqID uint64) (int, error)
	// MaxResourceCodeSeq 扫描同前缀既有主码，返回最大 seq4（无命中返回 0）。
	MaxResourceCodeSeq(ctx context.Context, prefix string) (int, error)
	// QueryResourcesByCode 是编码查询的取数面：按 主码/名称/位置码 模糊匹配，
	// includeLegacy=true 时连 legacy_code（旧码）一起匹配；domains 为空表示
	// 不限中心（超管）。
	QueryResourcesByCode(ctx context.Context, domains []string, keyword string, includeLegacy bool, limit int) ([]*mechops.Resource, error)
}

// CodeRequestStatusWriter 是"带状态谓词的写"的**可选**能力（QA-R3-03）。
//
// 为什么是可选接口而不是并进 CodeRequestRepo：这个仓库里有 4 个 CodeRequestRepo 的
// 测试替身（本人 1 个、QA 2 个、HTTP 层 1 个），并进主接口会让它们一起编译失败；
// 与 LegacyResourceLookup / FieldVisibilityRepo 同一手法。**生产仓库（*store.Repo）
// 实现它，并在 store 里用编译期断言钉住**（`var _ biz.CodeRequestStatusWriter = …`），
// 所以漏实现会在打包前就红，不会退化成"线上跑了降级路径"。
//
// 没实现时的降级：调用方退回盲写/两步走（即 QA-R3-03 里那个有窗口的旧行为），并
// 记一行 slog.Warn —— 替身无所谓，但真仓库若哪天被换成不实现它的实现，日志里看得见。
type CodeRequestStatusWriter interface {
	// CancelCodeRequestAtomic 在**一个事务**里把申请单转 cancelled 并软删它的
	// pending 草稿。
	//
	// allowedFrom 是"允许从哪些状态取消"（由 biz 用状态机算出来传进来，store 不
	// 写第二份状态机）。返回 `errs.ErrConflict` = CAS 落空（这行已经不在
	// allowedFrom 里了）—— 调用方据此重读状态、回准确的 409 状态错。
	//
	// 为什么必须是一步：旧实现是「先 RemovePendingDrafts、再盲写 status=cancelled」，
	// 中间那一瞬既没有草稿也没有终态 —— 并发的 EnsureCodeDrafts 会照常补草稿
	// （造出 cancelled + pending 的孤儿），并发的审批还能把单批成 approved 之后被
	// 盲写覆盖回 cancelled。
	CancelCodeRequestAtomic(ctx context.Context, id uint64, allowedFrom []string) error
	// UpdateCodeRequestIfStatus 是"带状态谓词的可变列写入"（CAS）。
	//
	// 列的写入集合与 UpdateCodeRequest 完全一致，只是多一条 `AND status IN (...)`
	// 谓词；返回 `errs.ErrConflict` = 谓词不成立（单在两次读之间被别人改了）。
	// 提交（draft/rejected → submitted）用它：盲写会把并发取消掉的单又"复活"
	// 成 submitted、把并发批完的单覆盖回 submitted。
	UpdateCodeRequestIfStatus(ctx context.Context, r *mechops.CodeRequest, allowedFrom []string) error
}

// CodeRequestSubmitter 是"提交一步做完"的**可选**能力（r4 / Submit 原子化）。
//
// 与 CodeRequestStatusWriter 同一手法，也同一理由：
//
//   - **不并进 CodeRequestRepo**：该接口已有 4 个测试替身（工程师 1 + QA 2 +
//     HTTP 层 1，见上面 CodeRequestStatusWriter 的说明），并进去会让它们一起
//     编译失败。
//   - **不往 CodeRequestStatusWriter 里加方法**：r3 引入它之后那批替身**已经**
//     实现了它（3 处 `var _`/fake），往上加第 3 个方法等于让它们编译失败 ——
//     与并进主接口同一后果，只是晚一步暴露。
//
// 生产仓库（*store.Repo）实现它，并用编译期断言钉住
// （`var _ biz.CodeRequestSubmitter = (*Repo)(nil)`）。
//
// 没实现时调用方退回旧的两步（EnsureCodeDrafts → 带谓词的状态写入）并记一行
// slog.Warn：替身无所谓，但真仓库若哪天被换成不实现它的实现，日志里看得见。
type CodeRequestSubmitter interface {
	// SubmitCodeRequestAtomic 在**一个事务**里：锁申请单行 → 校验状态 ∈
	// allowedFrom → 对齐 qty 条 pending 草稿 → CAS 改状态 submitted。返回事务内
	// 的最新行（status / submitted_at 已就位）。
	//
	// allowedFrom 是"允许从哪些状态提交"（由 biz 用状态机算出来传进来，store 不
	// 写第二份状态机）。返回 `errs.ErrConflict` = 状态不符 / CAS 落空 / 草稿撞键
	// —— 调用方据此重读状态、回准确的 409 状态错（不新造错误码）。
	//
	// 为什么必须是一步：旧实现是两个事务，中间那一瞬「草稿已建、状态还是
	// draft/rejected」既可能被并发取消清掉（造出 cancelled + pending 的孤儿），
	// 也可能撞上 qty 被改过（按旧 qty 建草稿 → 单说 3 个号、台账只有 2 条）。
	SubmitCodeRequestAtomic(ctx context.Context, id uint64, allowedFrom []string) (*mechops.CodeRequest, error)
}

// LegacyResourceLookup 是"按旧码反查"的**可选**能力（FR-108 §3.4）。
//
// 与 FieldVisibilityRepo / ResourceOpsSummaryRepo 同一手法：不并进
// ResourceRepo 是因为那会让 8 个测试替身一起编译失败，而这是一条"过渡期才有
// 意义"的读路径（旧标签扫不动的那天它就下线了）。**没实现时回落成"只查主码"**
// —— 生产仓库实现它，替身不实现时旧码行为与今天一致。
type LegacyResourceLookup interface {
	GetResourceByLegacyCode(ctx context.Context, code string) (*mechops.Resource, error)
}
