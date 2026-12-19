package mechops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ResourceDetail is the GET /resources/{id} payload: the ledger row plus the
// current status snapshot and the collect binding projection (R-02).
//
// LegacyMatched 只在**扫码按旧码命中**时为 true（FR-108 §3.4 过渡期双码查询）：
// omitempty 让它不出现在普通详情/主码命中的响应里，那些端点的字节与改动前
// 完全一致（局部修复不改响应结构）。
type ResourceDetail struct {
	*mechops.Resource
	Status        *mechops.StatusCurrent `json:"status_detail,omitempty"`
	Collect       *ResourceCollectInfo   `json:"collect,omitempty"`
	LegacyMatched bool                   `json:"legacy_matched,omitempty"`
}

// ResourceCollectInfo is the collect-target projection shown in the ledger
// drawer: state, last collect time and the normalized failure reason.
type ResourceCollectInfo struct {
	TargetID      uint64     `json:"target_id"`
	EdgeID        uint64     `json:"edge_id"`
	ProfileID     uint64     `json:"profile_id,omitempty"`
	State         string     `json:"state"`
	Enabled       bool       `json:"enabled"`
	Endpoint      string     `json:"endpoint,omitempty"`
	LastCollectAt *time.Time `json:"last_collect_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	FailureReason string     `json:"failure_reason,omitempty"`
}

// applyCollectState copies the read-model collect fields onto a ledger row.
func applyCollectState(r *mechops.Resource, t *mechops.CollectTarget) {
	if r == nil || t == nil {
		return
	}
	r.CollectState = t.State
	r.CollectFailureReason = t.LastFailureReason
	r.CollectLastAt = t.LastCollectAt
}

// enrichResourcesCollect batches the collect-state lookup for one ledger page
// (R-02): one query for all resources instead of N+1 per row.
func (s *Service) enrichResourcesCollect(ctx context.Context, rows []*mechops.Resource) {
	if s.dep.Collect == nil || len(rows) == 0 {
		return
	}
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		if r != nil {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	// Batch lookup is an optional capability of the production repo (not part
	// of CollectRepo, so lightweight test fakes without it simply skip
	// enrichment instead of panicking on a promoted nil method).
	batch, ok := s.dep.Collect.(interface {
		TargetsByResourceIDs(ctx context.Context, resourceIDs []uint64) ([]*mechops.CollectTarget, error)
	})
	if !ok {
		return
	}
	targets, err := batch.TargetsByResourceIDs(ctx, ids)
	if err != nil {
		return
	}
	byRes := make(map[uint64][]*mechops.CollectTarget, len(targets))
	for _, t := range targets {
		if t != nil && t.ResourceID != nil {
			byRes[*t.ResourceID] = append(byRes[*t.ResourceID], t)
		}
	}
	for _, r := range rows {
		if r == nil {
			continue
		}
		list := byRes[r.ID]
		if len(list) == 0 {
			continue
		}
		pick := list[0]
		for _, t := range list {
			if t.Enabled {
				pick = t
				break
			}
		}
		applyCollectState(r, pick)
	}
}

// collectInfoFor projects one resource's collect target for the detail payload.
func (s *Service) collectInfoFor(ctx context.Context, resourceID uint64) *ResourceCollectInfo {
	if s.dep.Collect == nil {
		return nil
	}
	targets, err := s.dep.Collect.TargetsByResource(ctx, resourceID)
	if err != nil || len(targets) == 0 {
		return nil
	}
	pick := targets[0]
	for _, t := range targets {
		if t.Enabled {
			pick = t
			break
		}
	}
	return &ResourceCollectInfo{
		TargetID: pick.ID, EdgeID: pick.EdgeID, ProfileID: pick.ProfileID,
		State: pick.State, Enabled: pick.Enabled, Endpoint: pick.Endpoint,
		LastCollectAt: pick.LastCollectAt, LastError: pick.LastError,
		FailureReason: pick.LastFailureReason,
	}
}

// ListResources returns the ledger page.
func (s *Service) ListResources(ctx context.Context, sc Scope, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	q.Page.Normalize()
	q.Domains, _ = domFilter(sc)
	// r44 / §1.3 口径自洽：F 的行级谓词（我名下工单的设备 ∪ 我扫过的设备）
	// 必须与 `ResourceOpsSummary` **同一句、同一顺序**地下推。
	//
	// 为什么现在补：r44 的健康条走 `ResourceQueryForField`，而台账列表一直只带
	// `domFilter` —— 于是 F 在同一个页面上会看到"健康条说 3 台、列表 40 行"。
	// 这既是自洽问题，也是隔离问题：`F` 持有 `resources:list`，列表此前只被中心
	// 维度挡住，行级谓词是单行判定（详情 / 扫码）与 H5 才有的。
	//
	// 非 F 原样返回（`FieldUserID`/`FieldDoms` 都留空 = SQL 与改动前逐字节相同），
	// 所以这条只收紧 F，不动其它四个角色一个字节。
	q = ResourceQueryForField(sc, q)
	switch q.SortBy {
	case "", "created_at", "name", "status", "resource_code", "last_seen_at", "updated_at":
	default:
		return nil, 0, invalid("unsupported sort_by %q", q.SortBy)
	}
	if q.Order != "" && q.Order != "asc" && q.Order != "desc" {
		return nil, 0, invalid("order must be asc or desc")
	}
	if q.Status != "" && !mechops.IsValidStatus(q.Status) {
		return nil, 0, invalid("invalid status")
	}
	if q.LifecycleState != "" {
		q.LifecycleState = strings.ToLower(strings.TrimSpace(q.LifecycleState))
		if !mechops.IsValidLifecycleState(q.LifecycleState) {
			return nil, 0, invalid("invalid lifecycle_state")
		}
	}
	empty, err := s.expandSiteSubtree(ctx, &q)
	if err != nil {
		return nil, 0, err
	}
	if empty {
		// 站点不存在（或不在调用者的域内）：0 条。绝不能退化成「不加条件」
		// —— 那会把整个台账当成「这个隧道里的设备」返回。
		return []*mechops.Resource{}, 0, nil
	}
	rows, total, err := s.dep.Resources.ListResources(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	s.enrichResourcesCollect(ctx, rows)
	// 省标状态是派生只读字段（不落库），在列表出口统一填一次：详情/导出各自
	// 也会填，但列表是最容易被忘记的那一处（而它正是台账页要看的那一列）。
	FillStdStatus(rows...)
	return rows, total, nil
}

// expandSiteSubtree turns q.SiteCode into q.SiteIDs — the site plus every
// descendant — so filtering by a tunnel returns the devices mounted on the
// stakes, lanes and cabinets inside it. `site_code = ?` alone matched only the
// assets whose own site happened to be the tunnel, i.e. almost none of them.
//
// It reports empty=true when the code matched no visible site, which the two
// callers turn into "no rows" rather than into "no filter".
func (s *Service) expandSiteSubtree(ctx context.Context, q *ResourceQuery) (empty bool, err error) {
	if q.SiteCode == "" {
		return false, nil
	}
	ids, found, err := s.siteSubtreeIDs(ctx, q.Domains, q.SiteCode)
	if err != nil {
		return false, err
	}
	if !found {
		return true, nil
	}
	// 拒绝而不是截断：截断会让「这条隧道有 2.5 万台」变成一个看起来很正常的
	// 错误数字，比报错更糟。判断发生在资源查询之前 —— 走到 resources DAO 时
	// 这条 `site_id IN (...)` 才会撞上绑定变量上限，驱动报错原文（含表名/列名）
	// 会经 500 透给前端。注意此时 SiteParentIndex 已经查过了（数量就是它算出来
	// 的），被挡住的是资源查询本身。
	if len(ids) > s.cfg.MaxSiteFilterIDs {
		return false, invalid(
			"site filter %q matches %d sites, above the %d limit; narrow it with section, resource_type or subtype",
			q.SiteCode, len(ids), s.cfg.MaxSiteFilterIDs)
	}
	q.SiteIDs, q.SiteCode = ids, ""
	return false, nil
}

// siteSubtreeIDs resolves one site code to the id set of that site plus all of
// its descendants (breadth-first over parent_id).
//
// It reads the light site projection (SiteRepo.SiteParentIndex — id, parent_id
// and site_code only) instead of the full rows: the ledger resolves one of
// these on every 30s poll while a tunnel filter is active, and the columns it
// does not read are the expensive ones (props_json is text). One scan beats a
// query per tree level, and doing the BFS in memory keeps the store layer free
// of new SQL. `WITH RECURSIVE` would compile on both dialects (SQLite 3.8.3+ and
// MySQL 8 agree on the syntax), so it stays an option if subtrees keep growing:
// it would drop the id list — and with it the bind-variable ceiling that
// expandSiteSubtree guards against.
//
// site_code carries a unique index, so at most one non-deleted row can match
// even when the caller can see several domains.
func (s *Service) siteSubtreeIDs(ctx context.Context, domains []string, siteCode string) ([]uint64, bool, error) {
	ids, _, found, err := s.siteSubtree(ctx, domains, siteCode)
	return ids, found, err
}

// siteSubtree resolves one site code to its subtree's ids AND codes. The codes
// are what the symptom projection (mechops_alert_scope.site_code) can filter
// on, so the big-screen KPI keeps the same subtree semantics as the ledger/FA
// list (D-10).
func (s *Service) siteSubtree(ctx context.Context, domains []string, siteCode string) (ids []uint64, codes []string, found bool, err error) {
	sites, err := s.dep.Sites.SiteParentIndex(ctx, domains)
	if err != nil {
		return nil, nil, false, err
	}
	var rootID uint64
	codeByID := make(map[uint64]string, len(sites))
	children := make(map[uint64][]uint64, len(sites))
	for _, site := range sites {
		codeByID[site.ID] = site.SiteCode
		if site.SiteCode == siteCode && rootID == 0 {
			rootID = site.ID
		}
		if site.ParentID != nil {
			children[*site.ParentID] = append(children[*site.ParentID], site.ID)
		}
	}
	if rootID == 0 {
		return nil, nil, false, nil
	}
	ids = make([]uint64, 0, 16)
	codes = make([]string, 0, 16)
	seen := map[uint64]bool{rootID: true}
	queue := []uint64{rootID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		ids = append(ids, id)
		if code := codeByID[id]; code != "" {
			codes = append(codes, code)
		}
		for _, child := range children[id] {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
		}
	}
	return ids, codes, true, nil
}

// GetResource loads one ledger row with a domain check and (T51-10) a row-level
// field check.
//
// 顺序：中心级 → 行级。跨中心的设备报 403 out_of_center（"你在别的中心"），
// 同中心但不在我名下/没扫过的设备报 403 out_of_scan_scope（"这不是你的活儿"）。
// 两个码必须能分开：前者是派单缺陷，后者是现场越界，处置完全不同。
func (s *Service) GetResource(ctx context.Context, sc Scope, id uint64) (*ResourceDetail, error) {
	r, err := s.dep.Resources.GetResource(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, r.Dom); err != nil {
		return nil, withTarget(err, TargetResource, uitoa(r.ID))
	}
	if err := s.requireResourceVisible(ctx, sc, r, ActionResourceDetailRead); err != nil {
		return nil, err
	}
	detail := &ResourceDetail{Resource: r}
	FillStdStatus(r)
	if s.dep.Status != nil {
		if sc2, err := s.dep.Status.GetCurrent(ctx, id); err == nil {
			detail.Status = sc2
		}
	}
	detail.Collect = s.collectInfoFor(ctx, id)
	if s.dep.Collect != nil {
		if ts, err := s.dep.Collect.TargetsByResource(ctx, id); err == nil && len(ts) > 0 {
			applyCollectState(r, ts[0])
		}
	}
	return detail, nil
}

// GetResourceByCode loads one ledger row by its business code (T-28 扫码).
//
// 用 code 而不是 id：现场标签打印一次要贴很多年，主键换库/重建就废了，
// 而 resource_code 是运营自己定的资产编号。查不到就是 404，不做模糊匹配——
// 扫了一个没登记的码必须一眼看出来，而不是跳到一台相近的设备上。
//
// T51-10：这里也走行级判据，且**不能**把它当成"扫到即授权"：本条是 PC 扫码
// 读面（`GET /scan/{code}`，守卫 resources:list），它**不写** last_scanned_by
// —— 写留痕只在 H5 的 BindH5Device 里（先判定、再 TouchScan，口径 2026-12-12
// 已裁决）。所以 F 在 PC 上扫一台不在自己名下、也没扫过的设备得到 403
// out_of_scan_scope，与现场端**一致**。两边不一致的后果是现场以为"PC 能打开、
// 手机打不开是 App 坏了"。
func (s *Service) GetResourceByCode(ctx context.Context, sc Scope, code string) (*ResourceDetail, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, invalid("resource_code is required")
	}
	r, err := s.dep.Resources.GetResourceByCode(ctx, code)
	legacyMatched := false
	if err != nil {
		// FR-108 §3.4：主码未命中时按 legacy_code 再查一次（过渡期双码查询）。
		//
		// 三个刻意的选择：
		//  ① **先主码、后旧码**：新码必须优先。两处命中不同资源时以主码为准
		//     （一个旧标签被贴到新设备上时，扫出来的是新设备）。
		//  ② 旧码查询是**可选能力**（LegacyResourceLookup 类型断言）：生产仓库
		//     实现它，测试替身不实现时行为与改动前逐字节一致（不 panic）。
		//  ③ 两次都没命中 → 返回**原来的**主码错误（404 的文案是"主码没找到"，
		//     不要去改写它，否则同一次未命中的两种原因会互相覆盖）。
		if lookup, ok := s.dep.Resources.(LegacyResourceLookup); ok {
			if lr, lerr := lookup.GetResourceByLegacyCode(ctx, code); lerr == nil && lr != nil {
				r, legacyMatched, err = lr, true, nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if err := requireDomain(sc, r.Dom); err != nil {
		return nil, withTarget(err, TargetResource, uitoa(r.ID))
	}
	if err := s.requireResourceVisible(ctx, sc, r, ActionResourceScanRead); err != nil {
		return nil, err
	}
	detail := &ResourceDetail{Resource: r, LegacyMatched: legacyMatched}
	FillStdStatus(r)
	if s.dep.Status != nil {
		if st, err := s.dep.Status.GetCurrent(ctx, r.ID); err == nil {
			detail.Status = st
		}
	}
	detail.Collect = s.collectInfoFor(ctx, r.ID)
	return detail, nil
}

// assertDictCodeUsable 拦住"已停用的字典码"写进台账的两列（docs/22 §4.9，Q-A 已定稿）。
//
// 口径三条（**不要放宽也不要收紧**）：
//
//  1. **只判"是否已被停用"**（DictDeprecatedSet = 已生效版本的停用集）——
//     不是完整的可用性判定。形状合法的码即便不在字典里，台账历来也接受
//     （ValidDictCode 只校形状；停用之前的 133 行全是这么进来的）。改成
//     `!DictHasCode` 会把"字典里没有但形状合法"的老用法一起拦掉，超出 Q-A
//     的授权范围。
//  2. 失败**复用** 400 `mechops.code_dict_missing`（codeDictMissingError，带
//     data.missing=[{field,value,candidates}]）—— 前端既有的候选回带与文案
//     （web/src/api/mechops.ts 的 CODE_REQUEST_ERROR_TEXT）直接可用，**不新增
//     错误码**（仍 9 个）。routes.go 的 mapError 已把它映成 400，0 行改动生效。
//  3. 字典**读不到就放行**（fail-open）：ListDictVersions 出错（或编码端口没
//     装配）→ 记一条 warn、返回 nil。台账写入不该被字典读失败拦住 —— 与
//     codeDictName 的既有风格一致。
//
// 明确**不拦**的（Q-A 的红线，逐条有代码事实）：
//
//	· 存量行改其他字段（编码未变）—— UpdateResourceWithClear 的 patch.X != cur.X；
//	· C2 回填/回滚与 CLI 补码（store 直写，不经这两个函数）；
//	· 审批赋码写库（AssignCodesAndApprove，store 直写）；
//	· 主码校验 / 列表 / 导出 / 查询（正则 + 表查询，不查字典）。
//
// CSV 导入**同拦不豁免**：ImportResources 逐行调 CreateResource，没有旁路
// （带停用码的行进 ImportResult.Errors，其余行照常落库，见 §4.9.4）。
func (s *Service) assertDictCodeUsable(ctx context.Context, dictType, field, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil
	}
	repo, err := s.codeRequestRepo()
	if err != nil {
		// 编码端口没装配（dev / 极简装配）：放行 + 留痕（不走 501 —— 台账写入
		// 不该因为字典端口缺失而失败，那会让整条台账路径不可用）。
		s.log.Warn("mechops: dict deprecation check skipped (code request repo not wired)",
			"dict_type", dictType, "field", field, "code", code)
		return nil
	}
	versions, err := repo.ListDictVersions(ctx, dictType)
	if err != nil {
		s.log.Warn("mechops: dict deprecation check skipped (list dict versions failed)",
			"dict_type", dictType, "field", field, "code", code, "err", err)
		return nil
	}
	now := time.Now()
	if _, bad := DictDeprecatedSet(dictType, versions, now)[code]; !bad {
		return nil
	}
	return &codeDictMissingError{Missing: []CodeDictMissing{{
		Field: field, Value: code,
		Candidates: DictCandidates(dictType, versions, now),
	}}}
}

// CreateResource validates the type, subtype, protocol and props schema, then
// denormalises site_code / section_code / dom from the site row.
func (s *Service) CreateResource(ctx context.Context, sc Scope, in *mechops.Resource) (*mechops.Resource, error) {
	if strings.TrimSpace(in.ResourceCode) == "" || strings.TrimSpace(in.Name) == "" {
		return nil, invalid("resource_code and name are required")
	}
	if in.SiteID == 0 {
		return nil, invalid("site_id is required")
	}
	typ, err := s.dep.Types.GetType(ctx, in.ResourceType)
	if err != nil {
		return nil, err
	}
	if !typ.Enabled {
		return nil, invalid("resource type %q is disabled", in.ResourceType)
	}
	if err := validateSubtype(typ, in.Subtype); err != nil {
		return nil, err
	}
	site, err := s.dep.Sites.GetSite(ctx, in.SiteID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, site.Dom); err != nil {
		return nil, err
	}
	in.SiteCode = site.SiteCode
	in.SectionCode = site.SectionCode
	in.Dom = site.Dom
	if in.StakeNumber == "" {
		in.StakeNumber = site.StakeNumber
	}
	if in.Protocol != "" {
		if !mechops.IsValidProtocol(in.Protocol) {
			return nil, invalid("invalid protocol")
		}
		if !mechops.ProtocolAllowed(in.ResourceType, in.Protocol) {
			return nil, invalid("protocol %q is not allowed for type %q", in.Protocol, in.ResourceType)
		}
	}
	if problems := validateAgainstSchema(typ.SpecSchemaJSON, in.PropsJSON); len(problems) > 0 {
		return nil, invalid("props_json invalid: %s", strings.Join(problems, "; "))
	}
	in.ID = 0
	in.LabelsJSON = jsonOrEmpty(in.LabelsJSON)
	in.PropsJSON = jsonOrEmpty(in.PropsJSON)
	// FR-108：三个系统维护字段在**普通新增与导入**里一律忽略：
	//
	//	legacy_code     由迁移回填写（存量主码的退役副本）
	//	code_request_id 由编码申请提交时写（草稿归属）
	//	code_state      由赋码流程写（pending 只能是草稿）
	//
	// 允许客户端写这三个字段等于给"绕过审批直接造一条已赋码的草稿"开一个口
	// —— 而这条口子不会报错，只会让 R-109-4 的守卫静默失效。
	// 空 code_state 归一到 approved（与 DB 默认值一致，让响应回显与实际落库
	// 相同；否则新建响应会带着一个不在库里的空串）。
	in.LegacyCode = ""
	in.CodeRequestID = nil
	in.CodeState = CodeStateApproved
	// 省标元数据的两段码可写，但要合乎字典形状（写进去的码是"这台设备是什么
	// 类型/装在哪儿"的省标口径，脏值会让后续赋码算不出合法主码）。
	if in.EquipNameCode != "" && !ValidDictCode(DictTypeEquName, in.EquipNameCode) {
		return nil, invalid("equip_name_code must look like SB000")
	}
	// 停用码拦截（docs/22 §4.9 / P1）：形状合法还不够，**已生效**的停用码不许
	// 写进台账。空值不判（沿用上面那两处 != "" 的前置）。
	if in.EquipNameCode != "" {
		if err := s.assertDictCodeUsable(ctx, DictTypeEquName, "equip_name_code", in.EquipNameCode); err != nil {
			return nil, err
		}
	}
	if in.EquipPositionCode != "" && !ValidDictCode(DictTypeEquPosition, in.EquipPositionCode) {
		return nil, invalid("equip_position_code must be an installation position code")
	}
	if in.EquipPositionCode != "" {
		if err := s.assertDictCodeUsable(ctx, DictTypeEquPosition, "equip_position_code", in.EquipPositionCode); err != nil {
			return nil, err
		}
	}
	if in.Status == "" {
		in.Status = mechops.StatusUnknown
	}
	// FR-102 lifecycle: an asset created through the API is in service unless
	// the caller says otherwise (a bulk import of "planning" rows does say so).
	// The normalisation also keeps the response honest — without it the row
	// would read back as in_service (the DB default) while the JSON body that
	// created it said "".
	if in.LifecycleState == "" {
		in.LifecycleState = mechops.LifecycleInService
	} else if !mechops.IsValidLifecycleState(in.LifecycleState) {
		return nil, invalid("lifecycle_state must be one of %v", mechops.AllLifecycleStates())
	}
	// D-8: a plain bool cannot distinguish "omitted" from "false", so create
	// always enables the row (import rows included — a CSV column that is
	// absent everywhere must not silently disable the whole batch). Disable
	// after import with PATCH /resources/{id}. The one exception is a row born
	// retired (see below): "enabled" is meaningless for an asset that is not in
	// service, and leaving it true keeps collection and alerting running.
	in.Enabled = true
	in.Reachability = mechops.ReachabilityUnknown
	in.Health = mechops.HealthUnknown
	in.Availability = mechops.AvailabilityUnknown
	if err := s.dep.Resources.CreateResource(ctx, in); err != nil {
		if isDuplicate(err) {
			// D-05: 唯一键冲突翻译成结构化 409，带回既有对象的 id/code，
			// 绝不把驱动原文（表名/索引名/SQL）透给调用方。
			return nil, s.resourceCodeConflict(ctx, in.ResourceCode, err)
		}
		return nil, err
	}
	// A row created straight into retired (bulk import of decommissioned
	// devices) must get the same side effects as PATCH .../lifecycle: without
	// this the asset is excluded from the availability denominator yet keeps
	// enabled=true, so collection and alerting never stop (QA S0-R2).
	if in.LifecycleState == mechops.LifecycleRetired {
		if err := s.dep.Resources.SetResourceRetired(ctx, in.ID); err != nil {
			return nil, err
		}
		in.Status = mechops.StatusRetired
		in.Enabled = false
	}
	return in, nil
}

func validateSubtype(typ *mechops.ResourceType, subtype string) error {
	if subtype == "" {
		return nil
	}
	var defs []string
	if err := jsonUnmarshalStrings(typ.SubtypeDefsJSON, &defs); err != nil {
		return nil
	}
	if len(defs) == 0 {
		return nil
	}
	if !containsString(defs, subtype) {
		return invalid("subtype %q is not declared by type %q", subtype, typ.Name)
	}
	return nil
}

// UpdateResource patches the ledger row.
//
// lifecycle_state is deliberately NOT patchable here: a lifecycle move has its
// own endpoint (PATCH /resources/{id}/lifecycle) which validates the transition
// table and the retire side effects. Accepting it here too would be a second,
// weaker path to the same column.
func (s *Service) UpdateResource(ctx context.Context, sc Scope, id uint64, patch *mechops.Resource) (*mechops.Resource, error) {
	return s.UpdateResourceWithClear(ctx, sc, id, patch, nil)
}

// UpdateResourceWithClear is UpdateResource plus explicit field clearing
// (R-09). The ledger form sends the names of fields the operator emptied in
// clearFields; without this a non-empty value could never be reset to empty
// (PATCH ignores empty strings to protect against partial updates).
func (s *Service) UpdateResourceWithClear(ctx context.Context, sc Scope, id uint64, patch *mechops.Resource, clearFields []string) (*mechops.Resource, error) {
	if patch == nil {
		patch = &mechops.Resource{}
	}
	cur, err := s.dep.Resources.GetResource(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return nil, err
	}
	if patch.Name != "" {
		cur.Name = patch.Name
	}
	if patch.Subtype != "" {
		typ, err := s.dep.Types.GetType(ctx, cur.ResourceType)
		if err != nil {
			return nil, err
		}
		if err := validateSubtype(typ, patch.Subtype); err != nil {
			return nil, err
		}
		cur.Subtype = patch.Subtype
	}
	if patch.SiteID != 0 && patch.SiteID != cur.SiteID {
		site, err := s.dep.Sites.GetSite(ctx, patch.SiteID)
		if err != nil {
			return nil, err
		}
		if err := requireDomain(sc, site.Dom); err != nil {
			return nil, err
		}
		cur.SiteID = site.ID
		cur.SiteCode = site.SiteCode
		cur.SectionCode = site.SectionCode
		cur.Dom = site.Dom
	}
	if patch.IP != "" {
		cur.IP = patch.IP
	}
	if patch.Port != nil {
		cur.Port = patch.Port
	}
	if patch.Protocol != "" {
		if !mechops.ProtocolAllowed(cur.ResourceType, patch.Protocol) {
			return nil, invalid("protocol %q is not allowed for type %q", patch.Protocol, cur.ResourceType)
		}
		cur.Protocol = patch.Protocol
	}
	if patch.CredentialRef != "" {
		cur.CredentialRef = patch.CredentialRef
	}
	if patch.Vendor != "" {
		cur.Vendor = patch.Vendor
	}
	if patch.Model != "" {
		cur.Model = patch.Model
	}
	if patch.SerialNo != "" {
		cur.SerialNo = patch.SerialNo
	}
	if patch.OwnerTeam != "" {
		cur.OwnerTeam = patch.OwnerTeam
	}
	if patch.MaintenanceVendor != "" {
		cur.MaintenanceVendor = patch.MaintenanceVendor
	}
	if patch.Manufacturer != "" {
		cur.Manufacturer = patch.Manufacturer
	}
	// InstallDate / WarrantyUntil are pointers so the form can set them without
	// touching the rest of the row. Clearing them is intentionally not part of
	// this PATCH contract (an empty string cannot be decoded into time.Time);
	// the ledger form shows them as optional after-the-fact annotations.
	if patch.InstallDate != nil {
		cur.InstallDate = patch.InstallDate
	}
	if patch.WarrantyUntil != nil {
		cur.WarrantyUntil = patch.WarrantyUntil
	}
	if patch.StakeNumber != "" {
		cur.StakeNumber = patch.StakeNumber
	}
	if patch.EdgeID != nil {
		cur.EdgeID = patch.EdgeID
	}
	if patch.PropsJSON != "" {
		typ, err := s.dep.Types.GetType(ctx, cur.ResourceType)
		if err != nil {
			return nil, err
		}
		if problems := validateAgainstSchema(typ.SpecSchemaJSON, patch.PropsJSON); len(problems) > 0 {
			return nil, invalid("props_json invalid: %s", strings.Join(problems, "; "))
		}
		cur.PropsJSON = patch.PropsJSON
	}
	if patch.LabelsJSON != "" {
		cur.LabelsJSON = patch.LabelsJSON
	}
	// ---- FR-108 省标元数据（可写的部分）----
	//
	// 可写：equip_name_code / equip_position_code / equip_position / 经纬度
	// （它们是"这台设备是什么、装在哪儿"，是运维填的台账字段）。
	// 不可写：legacy_code / code_state / code_request_id / std_status —— 前三个
	// 是系统维护字段（由迁移回填与赋码流程写），最后一个根本不是列（派生只读）。
	// 这里的白名单式拷贝本身就挡住"PATCH 改 code_state"：patch 里带了也不会被
	// 复制，store 的 UpdateResource 的 Select 列表里也没有那三列 —— 两道。
	if patch.EquipNameCode != "" {
		if !ValidDictCode(DictTypeEquName, patch.EquipNameCode) {
			return nil, invalid("equip_name_code must look like SB000")
		}
		// 只在编码字段**真的被改**时才判停用（docs/22 §4.9 / P2）：存量行的其他
		// 字段编辑（改 ip / owner_team / props…）一律不拦 —— 上面这层的
		// `patch.X != ""` 已经把"没带这个字段"的 PATCH 挡在分支外了，这里再挡
		// "带的值与当前值相同"（整表提交的表单会每次都带上两列）。
		if patch.EquipNameCode != cur.EquipNameCode {
			if err := s.assertDictCodeUsable(ctx, DictTypeEquName, "equip_name_code", patch.EquipNameCode); err != nil {
				return nil, err
			}
		}
		cur.EquipNameCode = patch.EquipNameCode
	}
	if patch.EquipPositionCode != "" {
		if !ValidDictCode(DictTypeEquPosition, patch.EquipPositionCode) {
			return nil, invalid("equip_position_code must be an installation position code")
		}
		if patch.EquipPositionCode != cur.EquipPositionCode {
			if err := s.assertDictCodeUsable(ctx, DictTypeEquPosition, "equip_position_code", patch.EquipPositionCode); err != nil {
				return nil, err
			}
		}
		cur.EquipPositionCode = patch.EquipPositionCode
	}
	if patch.EquipPosition != "" {
		cur.EquipPosition = patch.EquipPosition
	}
	if patch.Longitude != nil {
		cur.Longitude = patch.Longitude
	}
	if patch.Latitude != nil {
		cur.Latitude = patch.Latitude
	}
	if err := applyResourceClears(cur, clearFields); err != nil {
		return nil, err
	}
	if err := s.dep.Resources.UpdateResource(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// applyResourceClears resets the named fields to empty. The whitelist is the
// contract: only fields an operator can reasonably empty are accepted, and
// JSON columns collapse to "{}" so they never become NULL.
func applyResourceClears(cur *mechops.Resource, fields []string) error {
	for _, raw := range fields {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
			continue
		case "subtype":
			cur.Subtype = ""
		case "ip":
			cur.IP = ""
		case "port":
			cur.Port = nil
		case "protocol":
			cur.Protocol = ""
		case "credential_ref":
			cur.CredentialRef = ""
		case "vendor":
			cur.Vendor = ""
		case "model":
			cur.Model = ""
		case "serial_no":
			cur.SerialNo = ""
		case "owner_team":
			cur.OwnerTeam = ""
		case "maintenance_vendor":
			cur.MaintenanceVendor = ""
		case "manufacturer":
			cur.Manufacturer = ""
		case "stake_number":
			cur.StakeNumber = ""
		case "install_date":
			cur.InstallDate = nil
		case "warranty_until":
			cur.WarrantyUntil = nil
		case "props_json":
			cur.PropsJSON = "{}"
		case "labels_json":
			cur.LabelsJSON = "{}"
		default:
			return invalid("field %q cannot be cleared", raw)
		}
	}
	return nil
}

// DeleteResource retires the resource and soft-deletes the row (double write
// per HLD 5.1.3).
func (s *Service) DeleteResource(ctx context.Context, sc Scope, id uint64) error {
	cur, err := s.dep.Resources.GetResource(ctx, id)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return err
	}
	if err := s.assertResourceDeletable(ctx, cur); err != nil {
		return err
	}
	// Hard-delete path also releases collect targets and FA membership so a
	// cleaned-up asset cannot leave live references behind (R-05).
	s.releaseResourceBindings(ctx, cur, true)
	if err := s.dep.Resources.SetResourceRetired(ctx, id); err != nil {
		return err
	}
	return s.dep.Resources.DeleteResource(ctx, id)
}

// assertResourceDeletable refuses DELETE while other modules still reference
// the asset (R-05). Before this guard the API could orphan FA members, collect
// targets, work orders and alerts; the UI hides DELETE but the API stayed open.
func (s *Service) assertResourceDeletable(ctx context.Context, res *mechops.Resource) error {
	if res == nil {
		return nil
	}
	refs := make([]string, 0, 4)
	if s.dep.FA != nil {
		if ids, err := s.dep.FA.FAsOfResource(ctx, res.ID); err == nil && len(ids) > 0 {
			refs = append(refs, fmt.Sprintf("%d functional asset(s)", len(ids)))
		}
	}
	if s.dep.Collect != nil {
		if ts, err := s.dep.Collect.TargetsByResource(ctx, res.ID); err == nil && len(ts) > 0 {
			refs = append(refs, fmt.Sprintf("%d collect target(s)", len(ts)))
		}
	}
	if s.dep.Orders != nil {
		if _, n, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
			Page: Page{Page: 1, PageSize: 1}, PrimaryResourceIDs: []uint64{res.ID},
		}); err == nil && n > 0 {
			refs = append(refs, fmt.Sprintf("%d work order(s)", n))
		}
	}
	if s.dep.Alerts != nil {
		if _, n, err := s.dep.Alerts.ListIncidents(ctx, IncidentQuery{
			Page: Page{Page: 1, PageSize: 1}, ResourceID: res.ID,
		}); err == nil && n > 0 {
			refs = append(refs, fmt.Sprintf("%d alert(s)", n))
		}
	}
	if len(refs) > 0 {
		return conflict("resource %s is still referenced by %s; retire it via lifecycle or remove the references first",
			res.ResourceCode, strings.Join(refs, ", "))
	}
	return nil
}

// CompletenessField is one row of the ledger completeness card (R-09).
type CompletenessField struct {
	Field   string  `json:"field"`
	Missing int64   `json:"missing"`
	Total   int64   `json:"total"`
	Pct     float64 `json:"pct"`
}

// ResourceCompletenessView is GET /resources/completeness.
type ResourceCompletenessView struct {
	Total  int64               `json:"total"`
	Fields []CompletenessField `json:"fields"`
}

var completenessFieldOrder = []string{
	"serial_no", "owner_team", "maintenance_vendor", "manufacturer",
	"install_date", "warranty_until", "ip", "protocol", "vendor", "model",
	"stake_number", "labels_json",
}

// ResourceCompleteness rolls up per-field missing counts over the caller's
// domain (R-09: "台账完整度" card with one-click "show missing").
func (s *Service) ResourceCompleteness(ctx context.Context, sc Scope) (*ResourceCompletenessView, error) {
	domains, _ := domFilter(sc)
	raw, err := s.dep.Resources.ResourceCompleteness(ctx, domains)
	if err != nil {
		return nil, err
	}
	out := &ResourceCompletenessView{Total: raw.Total, Fields: make([]CompletenessField, 0, len(completenessFieldOrder))}
	for _, field := range completenessFieldOrder {
		missing := raw.Missing[field]
		pct := 0.0
		if raw.Total > 0 {
			pct = float64(raw.Total-missing) / float64(raw.Total) * 100
			pct = float64(int(pct*10+0.5)) / 10
		}
		out.Fields = append(out.Fields, CompletenessField{
			Field: field, Missing: missing, Total: raw.Total, Pct: pct,
		})
	}
	return out, nil
}

// ResourceOpsSummary is GET /resources/ops-summary (r44 / P1-02 / D-7): one
// aggregate for the ledger health bar, replacing the three `page_size=1`
// requests the SPA used to fire in parallel.
//
// 形状照 ResourceCompleteness（同一个 domain scope：`domFilter` + F 的行级可见
// 由 ResourceQueryForField 生成）。端口未装配 → **501**（errs.ErrNotWiredYet），
// 绝不是"全 0 的健康条"：一份写着 0 的纳采数字比一个明确的未装配更危险。
func (s *Service) ResourceOpsSummary(ctx context.Context, sc Scope) (*ResourceOpsSummary, error) {
	repo, ok := s.dep.Resources.(ResourceOpsSummaryRepo)
	if !ok {
		return nil, fmt.Errorf("%w: resources ops summary is not wired", errs.ErrNotWiredYet)
	}
	domains, _ := domFilter(sc)
	q := ResourceQueryForField(sc, ResourceQuery{Domains: domains})
	return repo.ResourceOpsSummary(ctx, q)
}

// ImportResult is the per-row回执 of POST /resources/import (FR-104).
type ImportResult struct {
	Created int              `json:"created"`
	Skipped int              `json:"skipped"`
	Errors  []ImportRowError `json:"errors"`
}

// ImportRowError carries the 1-based row number and field-level message.
type ImportRowError struct {
	Row     int    `json:"row"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

// maxImportRows caps one batch at 1,000 rows (FR-104 v0.9).
const maxImportRows = 1000

// ImportResources validates and applies rows one by one; a bad row is
// reported but never rolls back the good ones.
func (s *Service) ImportResources(ctx context.Context, sc Scope, rows []*mechops.Resource) (*ImportResult, error) {
	if len(rows) == 0 {
		return nil, invalid("no rows supplied")
	}
	if len(rows) > maxImportRows {
		return nil, invalid("batch exceeds %d rows; split the file", maxImportRows)
	}
	out := &ImportResult{Errors: []ImportRowError{}}
	for i, row := range rows {
		// Accept the business key `site_code` as well as the numeric site_id:
		// a CSV exported from the ledger (or from the asset system) carries the
		// code, never the internal id, so requiring only site_id made every
		// export→import roundtrip fail with "site_id is required". The code is
		// resolved through the same domain-checked lookup as every other write.
		if row.SiteID == 0 && strings.TrimSpace(row.SiteCode) != "" {
			site, serr := s.dep.Sites.GetSiteByCode(ctx, strings.TrimSpace(row.SiteCode))
			if serr != nil {
				out.Errors = append(out.Errors, ImportRowError{
					Row: i + 1, Field: "site_code",
					Message: fmt.Sprintf("unknown site_code %q", strings.TrimSpace(row.SiteCode)),
				})
				continue
			}
			if derr := requireDomain(sc, site.Dom); derr != nil {
				out.Errors = append(out.Errors, ImportRowError{
					Row: i + 1, Field: "site_code",
					Message: derr.Error(),
				})
				continue
			}
			row.SiteID = site.ID
		}
		created, err := s.CreateResource(ctx, sc, row)
		if err != nil {
			if isDuplicate(err) {
				out.Skipped++
				continue
			}
			out.Errors = append(out.Errors, ImportRowError{Row: i + 1, Field: "row", Message: err.Error()})
			continue
		}
		out.Created++
		_ = created
	}
	return out, nil
}

// ExportRow is one CSV line of GET /resources/export (fixed column order).
//
// The column set mirrors the import template (service.ResourceExportHeader):
// everything an operator needs to take the ledger away for a stocktake or
// warranty review, edit it in a spreadsheet and import it back without losing
// the fields that were shown in the UI. `dom` stays for the cross-domain
// acceptance check; `lifecycle_state` / `site_code` let a roundtrip keep the
// row on the same lifecycle and site rather than silently resetting it.
type ExportRow struct {
	ResourceCode      string
	Name              string
	ResourceType      string
	Subtype           string
	Status            string
	LifecycleState    string
	SiteCode          string
	SectionCode       string
	Dom               string
	IP                string
	Port              string
	Protocol          string
	Vendor            string
	Model             string
	SerialNo          string
	OwnerTeam         string
	StakeNumber       string
	MaintenanceVendor string
	Manufacturer      string
	InstallDate       string
	WarrantyUntil     string
	LabelsJSON        string
	PropsJSON         string
	CreatedAt         string
	LastSeenAt        string
	// ---- FR-108：省标列追加在**末尾**（老脚本按列名解析不受影响，列序不变）----
	LegacyCode        string
	EquipNameCode     string
	EquipPositionCode string
	EquipPosition     string
	StdStatus         string
	CodeState         string
}

// formatDateCell renders an optional date column as RFC3339 so the same CSV
// can be imported back (Go decodes time.Time from RFC3339; a bare yyyy-mm-dd
// would be rejected). Empty pointer → empty cell.
func formatDateCell(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// ExportResources streams at most 50k rows through the caller's writer.
func (s *Service) ExportResources(ctx context.Context, sc Scope, q ResourceQuery) ([]ExportRow, error) {
	q.Page = Page{Page: 1, PageSize: 200}
	q.Domains, _ = domFilter(sc)
	// r44 / D-1：**导出必须与列表同一个作用域** —— 与 ListResources 同句、同位置。
	//
	// 少了这一句，导出的可见集是列表的**超集**：F（现场技师）在页面上只看到
	// 1 台，点导出却拿到 2 行；混合角色（A 中心 S + B 中心 F）更糟 —— 导出的
	// 是整个中心的台账。r44 给 ListResources 补行级谓词时漏了这一处，QA 实测
	// 抓出来了（"导出 2 行 / 列表 1 行"）。
	//
	// 非 F 原样返回（FieldUserID / FieldDoms 恒空），所以这条只收紧 F / 混合角色。
	q = ResourceQueryForField(sc, q)
	out := []ExportRow{}
	// 与列表同一套口径：导出必须按同样的子树过滤，否则导出文件和列表内容
	// 对不上（这个接口和 listResources 读的是同一批 query 参数）。
	empty, err := s.expandSiteSubtree(ctx, &q)
	if err != nil {
		return nil, err
	}
	if empty {
		return out, nil
	}
	for {
		batch, total, err := s.dep.Resources.ListResources(ctx, q)
		if err != nil {
			return nil, err
		}
		for _, r := range batch {
			port := ""
			if r.Port != nil {
				port = fmt.Sprintf("%d", *r.Port)
			}
			lastSeen := ""
			if r.LastSeenAt != nil && !r.LastSeenAt.IsZero() {
				lastSeen = r.LastSeenAt.Format(time.RFC3339)
			}
			out = append(out, ExportRow{
				ResourceCode: r.ResourceCode, Name: r.Name, ResourceType: r.ResourceType,
				Subtype: r.Subtype, Status: r.Status, LifecycleState: r.LifecycleState,
				SiteCode: r.SiteCode, SectionCode: r.SectionCode, Dom: r.Dom,
				IP: r.IP, Port: port, Protocol: r.Protocol, Vendor: r.Vendor, Model: r.Model,
				SerialNo: r.SerialNo, OwnerTeam: r.OwnerTeam, StakeNumber: r.StakeNumber,
				MaintenanceVendor: r.MaintenanceVendor, Manufacturer: r.Manufacturer,
				InstallDate: formatDateCell(r.InstallDate), WarrantyUntil: formatDateCell(r.WarrantyUntil),
				LabelsJSON: r.LabelsJSON, PropsJSON: r.PropsJSON,
				CreatedAt: r.CreatedAt.Format(time.RFC3339), LastSeenAt: lastSeen,
				LegacyCode: r.LegacyCode, EquipNameCode: r.EquipNameCode,
				EquipPositionCode: r.EquipPositionCode, EquipPosition: r.EquipPosition,
				StdStatus: DeriveStdStatus(r.LifecycleState, r.Status), CodeState: r.CodeState,
			})
		}
		if int64(len(out)) >= total || len(batch) == 0 || len(out) >= 50000 {
			break
		}
		q.Page.Page++
	}
	return out, nil
}

// CodeConflictError is the structured 409 for a duplicate business code on
// create (resource_code / site_code). It carries the existing object's id and
// code in details so the UI can jump straight to it (PRD §3.11), and it never
// echoes driver/SQL text.
type CodeConflictError struct {
	// Kind is "resource" or "site".
	Kind       string
	Code       string
	ExistingID uint64
}

func (e *CodeConflictError) Error() string {
	noun := "resource_code"
	if e.Kind == "site" {
		noun = "site_code"
	}
	if e.ExistingID != 0 {
		return fmt.Sprintf("%s %q already exists (id=%d)", noun, e.Code, e.ExistingID)
	}
	return fmt.Sprintf("%s %q already exists", noun, e.Code)
}

func (e *CodeConflictError) Is(target error) bool { return target == errs.ErrConflict }

// ErrorDetail implements detailedError so the HTTP 409 body has `details`.
func (e *CodeConflictError) ErrorDetail() any {
	if e.Kind == "site" {
		d := map[string]any{"site_code": e.Code}
		if e.ExistingID != 0 {
			d["site_id"] = e.ExistingID
			d["id"] = e.ExistingID
		}
		return d
	}
	d := map[string]any{"resource_code": e.Code}
	if e.ExistingID != 0 {
		d["resource_id"] = e.ExistingID
		d["id"] = e.ExistingID
	}
	return d
}

// resourceCodeConflict builds the 409 for a duplicate resource_code, looking up
// the existing row so details can name it. The lookup is best-effort: a failure
// must still yield a clean conflict, never the raw store error.
func (s *Service) resourceCodeConflict(ctx context.Context, code string, cause error) error {
	e := &CodeConflictError{Kind: "resource", Code: code}
	if s.dep.Resources != nil {
		if existing, err := s.dep.Resources.GetResourceByCode(ctx, code); err == nil && existing != nil {
			e.ExistingID = existing.ID
			if existing.ResourceCode != "" {
				e.Code = existing.ResourceCode
			}
		}
	}
	s.log.Warn("mechops: duplicate resource_code on create", "resource_code", code, "err", cause)
	return e
}

// siteCodeConflict is the site counterpart of resourceCodeConflict.
func (s *Service) siteCodeConflict(ctx context.Context, code string, cause error) error {
	e := &CodeConflictError{Kind: "site", Code: code}
	if s.dep.Sites != nil {
		if existing, err := s.dep.Sites.GetSiteByCode(ctx, code); err == nil && existing != nil {
			e.ExistingID = existing.ID
			if existing.SiteCode != "" {
				e.Code = existing.SiteCode
			}
		}
	}
	s.log.Warn("mechops: duplicate site_code on create", "site_code", code, "err", cause)
	return e
}

func isDuplicate(err error) bool {
	if err == nil {
		return false
	}
	var codeConflict *CodeConflictError
	if errors.As(err, &codeConflict) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique constraint")
}
