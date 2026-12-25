package mechops

import (
	"context"
	"fmt"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// S0 test doubles
//
// Each fake embeds the consumer interface it replaces, so the methods a test
// does not exercise stay "inherited" and a call to one of them panics loudly
// instead of silently returning a zero value. Only the methods the S0 use
// cases actually touch are implemented.
// ---------------------------------------------------------------------------

// --- contracts -------------------------------------------------------------

type fakeContractRepo struct {
	ContractRepo
	rows    []*mechops.DataContract
	nextID  uint64
	created []*mechops.DataContract
}

func newFakeContractRepo() *fakeContractRepo {
	return &fakeContractRepo{nextID: 1}
}

func (f *fakeContractRepo) add(c *mechops.DataContract) *mechops.DataContract {
	c.ID = f.nextID
	f.nextID++
	f.rows = append(f.rows, c)
	return c
}

func (f *fakeContractRepo) CreateContract(_ context.Context, c *mechops.DataContract) error {
	for _, row := range f.rows {
		if row.ResourceType == c.ResourceType && row.Vendor == c.Vendor &&
			row.Model == c.Model && row.Version == c.Version {
			return fmt.Errorf("%w: duplicate key", errs.ErrConflict)
		}
	}
	f.add(c)
	f.created = append(f.created, c)
	return nil
}

func (f *fakeContractRepo) UpdateContract(_ context.Context, c *mechops.DataContract) error {
	for _, row := range f.rows {
		if row.ID == c.ID {
			*row = *c
			return nil
		}
	}
	return fmt.Errorf("%w: data contract", errs.ErrNotFound)
}

func (f *fakeContractRepo) GetContract(_ context.Context, id uint64) (*mechops.DataContract, error) {
	for _, row := range f.rows {
		if row.ID == id {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: data contract", errs.ErrNotFound)
}

func (f *fakeContractRepo) GetContractByCode(_ context.Context, code string) (*mechops.DataContract, error) {
	for _, row := range f.rows {
		if row.ContractCode == code {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: data contract %s", errs.ErrNotFound, code)
}

func (f *fakeContractRepo) ListContracts(_ context.Context, q ContractQuery) ([]*mechops.DataContract, int64, error) {
	out := make([]*mechops.DataContract, 0, len(f.rows))
	for _, row := range f.rows {
		if q.ResourceType != "" && row.ResourceType != q.ResourceType {
			continue
		}
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}

func (f *fakeContractRepo) EffectiveContract(_ context.Context, resourceType, vendor, model string) (*mechops.DataContract, error) {
	var best *mechops.DataContract
	for _, row := range f.rows {
		if row.ResourceType != resourceType || row.Status != mechops.ContractActive {
			continue
		}
		exact := row.Vendor == vendor && row.Model == model
		generic := row.Vendor == "" && row.Model == ""
		if !exact && !generic {
			continue
		}
		if best == nil {
			best = row
			continue
		}
		bestExact := best.Vendor == vendor && best.Model == model
		if (exact && !bestExact) || (exact == bestExact && row.Version > best.Version) {
			best = row
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: data contract", errs.ErrNotFound)
	}
	return best, nil
}

// --- functional assets -----------------------------------------------------

type fakeFaRepo struct {
	FaRepo
	fas     map[uint64]*mechops.FunctionalAsset
	members []*mechops.FaMember
	nextID  uint64
	nextMem uint64
}

func newFakeFaRepo() *fakeFaRepo {
	return &fakeFaRepo{fas: map[uint64]*mechops.FunctionalAsset{}, nextID: 1, nextMem: 1}
}

func (f *fakeFaRepo) CreateFA(_ context.Context, fa *mechops.FunctionalAsset) error {
	for _, row := range f.fas {
		if row.FaCode == fa.FaCode {
			return fmt.Errorf("%w: duplicate", errs.ErrConflict)
		}
	}
	fa.ID = f.nextID
	f.nextID++
	f.fas[fa.ID] = fa
	return nil
}

func (f *fakeFaRepo) UpdateFA(_ context.Context, fa *mechops.FunctionalAsset) error {
	if _, ok := f.fas[fa.ID]; !ok {
		return fmt.Errorf("%w: functional asset", errs.ErrNotFound)
	}
	f.fas[fa.ID] = fa
	return nil
}

func (f *fakeFaRepo) DeleteFA(_ context.Context, id uint64) error {
	delete(f.fas, id)
	kept := make([]*mechops.FaMember, 0, len(f.members))
	for _, m := range f.members {
		if m.FaID != id {
			kept = append(kept, m)
		}
	}
	f.members = kept
	return nil
}

func (f *fakeFaRepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if fa, ok := f.fas[id]; ok {
		return fa, nil
	}
	return nil, fmt.Errorf("%w: functional asset", errs.ErrNotFound)
}

func (f *fakeFaRepo) CountChildFAs(_ context.Context, id uint64) (int64, error) {
	var n int64
	for _, fa := range f.fas {
		if fa.ParentFaID != nil && *fa.ParentFaID == id {
			n++
		}
	}
	return n, nil
}

func (f *fakeFaRepo) AddMember(_ context.Context, m *mechops.FaMember) error {
	for _, row := range f.members {
		if row.FaID == m.FaID && row.ResourceID == m.ResourceID {
			return fmt.Errorf("%w: duplicate", errs.ErrConflict)
		}
	}
	m.ID = f.nextMem
	f.nextMem++
	f.members = append(f.members, m)
	return nil
}

func (f *fakeFaRepo) GetMember(_ context.Context, faID, resourceID uint64) (*mechops.FaMember, error) {
	for _, row := range f.members {
		if row.FaID == faID && row.ResourceID == resourceID {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: functional asset member", errs.ErrNotFound)
}

func (f *fakeFaRepo) DeleteMember(_ context.Context, faID, resourceID uint64) error {
	for i, row := range f.members {
		if row.FaID == faID && row.ResourceID == resourceID {
			f.members = append(f.members[:i], f.members[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("%w: functional asset member", errs.ErrNotFound)
}

func (f *fakeFaRepo) ListMembers(_ context.Context, faID uint64) ([]*mechops.FaMember, error) {
	out := []*mechops.FaMember{}
	for _, row := range f.members {
		if row.FaID == faID {
			out = append(out, row)
		}
	}
	return out, nil
}

func (f *fakeFaRepo) CountMembers(_ context.Context, faID uint64) (int64, error) {
	var n int64
	for _, row := range f.members {
		if row.FaID == faID {
			n++
		}
	}
	return n, nil
}

func (f *fakeFaRepo) FAsOfResource(_ context.Context, resourceID uint64) ([]uint64, error) {
	out := []uint64{}
	for _, row := range f.members {
		if row.ResourceID == resourceID {
			out = append(out, row.FaID)
		}
	}
	return out, nil
}

// FaIDsOfResources 是 T-18 的批量反查（FaRepo 加方法会让所有 fake 编译失败，
// 这是接口新增的必然代价）。语义与 store 实现一致：跳过已删除的成员、跳过
// 不存在/停用/已删的 FA、多归属取 MIN(fa_id)、缺 key = 无归属。
//
// ⚠️ 注意：**Enabled=false 的 FA 不产生归属**（与 store 的 f.enabled = 1 同口径）。
// 用例里手工构造 FunctionalAsset 时必须显式写 Enabled: true —— 零值是 false，
// 与线上默认值（DDL default true）相反，漏写会让"有归属"的断言莫名其妙地失败。
func (f *fakeFaRepo) FaIDsOfResources(_ context.Context, resourceIDs []uint64) (map[uint64]uint64, error) {
	out := make(map[uint64]uint64, len(resourceIDs))
	wanted := make(map[uint64]struct{}, len(resourceIDs))
	for _, rid := range resourceIDs {
		wanted[rid] = struct{}{}
	}
	for _, row := range f.members {
		if _, ok := wanted[row.ResourceID]; !ok {
			continue
		}
		if row.DeleteMarker != 0 {
			continue
		}
		fa, ok := f.fas[row.FaID]
		if !ok || !fa.Enabled || fa.DeleteMarker != 0 {
			continue
		}
		if cur, seen := out[row.ResourceID]; !seen || row.FaID < cur {
			out[row.ResourceID] = row.FaID
		}
	}
	return out, nil
}

// --- resources -------------------------------------------------------------

type fakeResourceRepo struct {
	ResourceRepo
	byID      map[uint64]*mechops.Resource
	lifecycle map[uint64]string
	retired   map[uint64]bool
	changes   []*mechops.AssetChange
	nextID    uint64
	// orderResources 是「设备 id → 名下工单的负责人」，用来替真实 SQL 里
	// `id IN (SELECT primary_resource_id FROM mechops_work_orders WHERE assignee_id=?)`
	// 那一半（fake 没有工单表）。留空 = 没有任何"我名下工单的设备"，于是
	// 可见性只剩 last_scanned_by 那一半 —— 正是 T51-10 用例要分别验证的两半。
	orderResources map[uint64]string
}

func newFakeResourceRepo() *fakeResourceRepo {
	return &fakeResourceRepo{
		byID: map[uint64]*mechops.Resource{}, lifecycle: map[uint64]string{},
		retired: map[uint64]bool{}, nextID: 1,
		orderResources: map[uint64]string{},
	}
}

// FieldVisibleResourceID 实现 T51-10 的单行可见性判定，语义与
// biz.FieldVisibleResourceIDsClause 逐条对应：
//
//	设备可见 = 我名下工单的设备 ∪ 我扫过的设备
//
// **故意不是空实现**：空实现（恒 true）会让"未扫过且不在名下 → 403"这条用例
// 假绿，而它正是本任务唯一的验收点。
// doms 是 T-51 P1-4 加的中心维度（nil = 不限中心）。替身按同一语义实现：
// 设备不在授权中心内 → 不可见（与 SQL 里 `dom <> '' AND dom IN (?)` 逐条对应）。
func (f *fakeResourceRepo) FieldVisibleResourceID(_ context.Context, resourceID uint64, userID string, doms []string) (bool, error) {
	r, ok := f.byID[resourceID]
	if !ok {
		return false, nil
	}
	if doms != nil {
		if r.Dom == "" {
			return false, nil
		}
		in := false
		for _, d := range doms {
			if d == r.Dom {
				in = true
				break
			}
		}
		if !in {
			return false, nil
		}
	}
	if userID == "" {
		return false, nil
	}
	if normalizeScannedBy(r.LastScannedBy) == normalizeScannedBy(userID) {
		return true, nil
	}
	return f.orderResources[resourceID] == userID, nil
}

func (f *fakeResourceRepo) add(r *mechops.Resource, lifecycle string) *mechops.Resource {
	r.ID = f.nextID
	f.nextID++
	if lifecycle == "" {
		lifecycle = mechops.LifecycleInService
	}
	r.LifecycleState = lifecycle
	f.byID[r.ID] = r
	f.lifecycle[r.ID] = lifecycle
	return r
}

func (f *fakeResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

func (f *fakeResourceRepo) UpdateResource(_ context.Context, r *mechops.Resource) error {
	f.byID[r.ID] = r
	return nil
}

func (f *fakeResourceRepo) SetLifecycleState(_ context.Context, id uint64, state string) error {
	if _, ok := f.byID[id]; !ok {
		return fmt.Errorf("%w: resource", errs.ErrNotFound)
	}
	f.lifecycle[id] = state
	f.byID[id].LifecycleState = state
	return nil
}

// TouchScan 按真实语义写入两列（T-25）。**故意不做成空实现**：H5 的可见性
// 判定依赖它，空实现会让"扫过就能看见"这条测试假绿。
func (f *fakeResourceRepo) TouchScan(_ context.Context, resourceID uint64, userID string, at time.Time) error {
	r, ok := f.byID[resourceID]
	if !ok {
		return fmt.Errorf("%w: resource", errs.ErrNotFound)
	}
	if userID == "" {
		return fmt.Errorf("%w: scan user id is required", errs.ErrInvalid)
	}
	r.LastScannedBy = userID
	ts := at
	r.LastScannedAt = &ts
	return nil
}

func (f *fakeResourceRepo) SetResourceRetired(_ context.Context, id uint64) error {
	if _, ok := f.byID[id]; !ok {
		return fmt.Errorf("%w: resource", errs.ErrNotFound)
	}
	f.retired[id] = true
	f.byID[id].Status = mechops.StatusRetired
	f.byID[id].Enabled = false
	return nil
}

func (f *fakeResourceRepo) CreateAssetChange(_ context.Context, c *mechops.AssetChange) error {
	f.changes = append(f.changes, c)
	return nil
}

func (f *fakeResourceRepo) UpdateAssetChange(_ context.Context, c *mechops.AssetChange) error {
	for i, row := range f.changes {
		if row.ChangeCode == c.ChangeCode {
			f.changes[i] = c
			return nil
		}
	}
	return fmt.Errorf("%w: asset change", errs.ErrNotFound)
}

func (f *fakeResourceRepo) ListAssetChanges(_ context.Context, _ Page, resourceID uint64, _ string) ([]*mechops.AssetChange, int64, error) {
	out := []*mechops.AssetChange{}
	for _, row := range f.changes {
		if row.OldResourceID != nil && *row.OldResourceID == resourceID {
			out = append(out, row)
			continue
		}
		if row.NewResourceID != nil && *row.NewResourceID == resourceID {
			out = append(out, row)
		}
	}
	return out, int64(len(out)), nil
}

// --- collect / sites / types ----------------------------------------------

type fakeCollectRepo struct {
	CollectRepo
	profiles map[uint64]*mechops.CollectProfile
	targets  map[uint64][]*mechops.CollectTarget
	nextID   uint64
	created  []*mechops.CollectTarget
}

func newFakeCollectRepo() *fakeCollectRepo {
	return &fakeCollectRepo{profiles: map[uint64]*mechops.CollectProfile{}, targets: map[uint64][]*mechops.CollectTarget{}, nextID: 1}
}

func (f *fakeCollectRepo) GetProfile(_ context.Context, id uint64) (*mechops.CollectProfile, error) {
	if p, ok := f.profiles[id]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: profile", errs.ErrNotFound)
}

func (f *fakeCollectRepo) TargetsByEdge(_ context.Context, edgeID uint64) ([]*mechops.CollectTarget, error) {
	return f.targets[edgeID], nil
}

func (f *fakeCollectRepo) CreateTarget(_ context.Context, t *mechops.CollectTarget) error {
	t.ID = f.nextID
	f.nextID++
	f.targets[t.EdgeID] = append(f.targets[t.EdgeID], t)
	f.created = append(f.created, t)
	return nil
}

type fakeSiteRepo struct {
	SiteRepo
	sites map[uint64]*mechops.Site
}

func (f *fakeSiteRepo) GetSite(_ context.Context, id uint64) (*mechops.Site, error) {
	if s, ok := f.sites[id]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("%w: site", errs.ErrNotFound)
}

type fakeTypeRepo struct {
	ResourceTypeRepo
	types map[string]*mechops.ResourceType
	// levels 是 mechops_alert_levels 的替身（T-30 的 SLA 派生要读
	// default_sla_minutes）。为空 = 目录里没有这一级 → sla_* 留 NULL。
	levels []*mechops.AlertLevel
}

func (f *fakeTypeRepo) GetType(_ context.Context, name string) (*mechops.ResourceType, error) {
	if t, ok := f.types[name]; ok {
		return t, nil
	}
	return nil, fmt.Errorf("%w: resource type %s", errs.ErrNotFound, name)
}

// ListAlertLevels 返回预置的级别目录（T-30）。
func (f *fakeTypeRepo) ListAlertLevels(_ context.Context) ([]*mechops.AlertLevel, error) {
	out := make([]*mechops.AlertLevel, len(f.levels))
	copy(out, f.levels)
	return out, nil
}

// ---------------------------------------------------------------------------
// T-30 成本费率端口替身
// ---------------------------------------------------------------------------

// fakeSettings 是 SettingsPort 的替身，刻意把"未配置"与"查不了"做成两个旋钮：
//
//	values 里没有这个 key → found=false（运维该去配置 → 409）
//	err != nil            → 查不了（→ 500，不许伪装成未配置）
//
// 两个旋钮合成一个（"查不到就当没配"）正是 T-30 要防的那个 bug。
type fakeSettings struct {
	values map[string]string
	err    error
	calls  int
	// lastKeys 记下被读过的 key（"第二次补录不再读 settings"靠它断言）。
	lastKeys []string
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{values: map[string]string{}}
}

// setCostRates 配好两个费率（单位：分/小时、分/分钟）。
func (f *fakeSettings) setCostRates(laborCentPerHour, downtimeCentPerMinute int64) {
	f.values["mechops_cost|labor_rate_cent_per_hour"] = fmt.Sprintf("%d", laborCentPerHour)
	f.values["mechops_cost|downtime_loss_cent_per_minute"] = fmt.Sprintf("%d", downtimeCentPerMinute)
}

func (f *fakeSettings) Get(_ context.Context, category, key string) (string, bool, error) {
	f.calls++
	f.lastKeys = append(f.lastKeys, category+"|"+key)
	if f.err != nil {
		return "", false, f.err
	}
	v, ok := f.values[category+"|"+key]
	return v, ok, nil
}

// --- T-21 alert labels -----------------------------------------------------

// fakeLabelRepo 是 mechops_alert_labels 的内存替身。
//
// 口径矩阵（label_rate_test.go）直接喂 rateRows，不走 SQL：那 8 条断言要钉的是
// **biz 层怎么汇总与怎么命名比率**，SQL 的正确性由 store 的集成用例负责。
// 两层各测自己那一半，缝由 e2e 用例（alert_label_e2e_test.go）穿过一次。
//
// err 可注入：门禁的"查不了 ≠ 查不到"必须能被测到 —— 数据库故障时不能变成
// 一条"请先去标注"的业务拒绝。
type fakeLabelRepo struct {
	LabelRepo

	rows     map[uint64]*AlertLabelRow
	nextID   uint64
	upserts  int
	lastUps  *AlertLabelRow
	rateRows []LabelRateRow
	rateErr  error

	exportRows  []LabelExportRow
	exportTotal int64
	exportErr   error
	lastExport  LabelExportQuery

	fp       map[string]FPCounts
	fpErr    error
	fpWindow struct{ from, to time.Time }
}

func newFakeLabelRepo() *fakeLabelRepo {
	return &fakeLabelRepo{rows: map[uint64]*AlertLabelRow{}, nextID: 1, fp: map[string]FPCounts{}}
}

// newLabelsForTests is the wiring helper tests should use instead of leaving
// Options.Labels nil: 一个走关单路径的用例在 Labels==nil 时会得到 501
// not_wired，而那通常不是用例想测的东西。
func newLabelsForTests() *fakeLabelRepo { return newFakeLabelRepo() }

func (f *fakeLabelRepo) UpsertLabel(_ context.Context, l *AlertLabelRow) error {
	f.upserts++
	if existing, ok := f.rows[l.IncidentID]; ok {
		// 真实语义：覆写答案与 labeled_*，**绝不**改 created_at / id。
		existing.IsTrue = l.IsTrue
		existing.RootCauseConfirmed = l.RootCauseConfirmed
		existing.Rework = l.Rework
		existing.Note = l.Note
		existing.LabeledBy = l.LabeledBy
		existing.LabeledAt = l.LabeledAt
		existing.UpdatedAt = l.LabeledAt
		*l = *existing
		f.lastUps = existing
		return nil
	}
	l.ID = f.nextID
	f.nextID++
	if l.CreatedAt.IsZero() {
		l.CreatedAt = l.LabeledAt
	}
	l.UpdatedAt = l.LabeledAt
	copied := *l
	f.rows[l.IncidentID] = &copied
	f.lastUps = &copied
	return nil
}

func (f *fakeLabelRepo) GetLabel(_ context.Context, incidentID uint64) (*AlertLabelRow, error) {
	if f.rateErr != nil {
		// 借用同一个错误注入点表达"查询失败"（测试只关心 err != nil 的分支）。
		return nil, f.rateErr
	}
	row, ok := f.rows[incidentID]
	if !ok {
		return nil, nil // 未标注，不是错误
	}
	copied := *row
	return &copied, nil
}

func (f *fakeLabelRepo) ScanLabelRate(_ context.Context, _ LabelRateQuery) ([]LabelRateRow, error) {
	if f.rateErr != nil {
		return nil, f.rateErr
	}
	if f.rateRows == nil {
		return []LabelRateRow{}, nil
	}
	return f.rateRows, nil
}

func (f *fakeLabelRepo) ListLabelsForExport(_ context.Context, q LabelExportQuery) ([]LabelExportRow, int64, error) {
	f.lastExport = q
	if f.exportErr != nil {
		return nil, 0, f.exportErr
	}
	total := f.exportTotal
	if total == 0 {
		total = int64(len(f.exportRows))
	}
	return f.exportRows, total, nil
}

func (f *fakeLabelRepo) RuleFalsePositive(_ context.Context, ruleKey string, from, to time.Time) (FPCounts, error) {
	f.fpWindow.from, f.fpWindow.to = from, to
	if f.fpErr != nil {
		return FPCounts{}, f.fpErr
	}
	return f.fp[ruleKey], nil
}

// fakeAlertRepo 实现 T-21 的域校验（alertWithDomain → GetIncident）、T-20 的
// 噪声三方法，以及 T-31 根因候选的两条读路径 + 模板目录。
//
// 为什么 T-31 的两条读路径必须在 fake 上**真的实现**（而不是留 nil 让调用处
// panic）：可达性矩阵要求"七个 retrieval_mode 每一个都由 repo 层的真实数据组合
// 触发"。如果 fake 只会返回固定值，矩阵就成了自证自话 —— 测试能过，但它证明的
// 是"我传了参数"，不是"这条分支活着"。
type fakeAlertRepo struct {
	AlertRepo
	byID map[uint64]*IncidentRow
	err  error

	// T-31
	faultHistory []FaultHistoryRow
	activeBriefs []ActiveIncidentBrief
	templates    *fakeRuleTemplateRepo
	lastFaultQ   FaultHistoryQuery
	lastActive   []uint64
	// historyErr / activeErr 用来钉住"存储故障必须往上抛"这条边界。
	historyErr error
	activeErr  error
}

func newFakeAlertRepo() *fakeAlertRepo {
	return &fakeAlertRepo{byID: map[uint64]*IncidentRow{}, templates: newFakeRuleTemplateRepo()}
}

func (f *fakeAlertRepo) add(id, resourceID uint64) *IncidentRow {
	row := &IncidentRow{
		ID: id, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Severity: "critical", Status: "open",
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, resourceID),
	}
	f.byID[id] = row
	return row
}

func (f *fakeAlertRepo) GetIncident(_ context.Context, id uint64) (*IncidentRow, error) {
	if f.err != nil {
		return nil, f.err
	}
	if row, f2 := f.byID[id]; f2 {
		return row, nil
	}
	return nil, fmt.Errorf("%w: incident", errs.ErrNotFound)
}

// EnabledRuleTemplates 是 templateByRuleKey 的唯一数据源（T-31）。**只返回
// enabled=true 且未软删的行** —— 这正是 family_only 那一档的触发条件
// （PATCH enabled=false / DELETE 之后，历史告警立刻走族级兜底）。
func (f *fakeAlertRepo) EnabledRuleTemplates(_ context.Context) ([]*mechops.RuleTemplate, error) {
	if f.templates == nil {
		return nil, nil
	}
	return f.templates.enabled(), nil
}

// FaultHistoryByResources 按 resource 集合 + 轴键过滤假数据。
func (f *fakeAlertRepo) FaultHistoryByResources(_ context.Context, q FaultHistoryQuery) ([]FaultHistoryRow, error) {
	f.lastFaultQ = q
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	wanted := make(map[uint64]struct{}, len(q.ResourceIDs))
	for _, id := range q.ResourceIDs {
		wanted[id] = struct{}{}
	}
	out := make([]FaultHistoryRow, 0, len(f.faultHistory))
	for _, row := range f.faultHistory {
		if _, ok := wanted[row.ResourceID]; !ok {
			continue
		}
		if q.RuleKey != "" && row.RuleKey != q.RuleKey {
			continue
		}
		if q.FaultFamily != "" && row.FaultFamily != q.FaultFamily {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// ActiveIncidentsByResources 按 resource 集合与 limit 过滤假数据。
func (f *fakeAlertRepo) ActiveIncidentsByResources(_ context.Context, resourceIDs []uint64, _ []string, limit int) ([]ActiveIncidentBrief, error) {
	f.lastActive = append([]uint64{}, resourceIDs...)
	if f.activeErr != nil {
		return nil, f.activeErr
	}
	if limit <= 0 {
		limit = RootCauseActiveIncidentLimit
	}
	wanted := make(map[uint64]struct{}, len(resourceIDs))
	for _, id := range resourceIDs {
		wanted[id] = struct{}{}
	}
	out := make([]ActiveIncidentBrief, 0, len(f.activeBriefs))
	for _, brief := range f.activeBriefs {
		if _, ok := wanted[brief.ResourceID]; !ok {
			continue
		}
		out = append(out, brief)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// 噪声三方法：newService 在 dep.Alerts != nil 时会自愈接上 budgetExceededAdapter
// （T-20），而 stageStats 会调它。返回"零条超预算"：本文件只测标注链路，
// 噪声预算不该成为它的干扰项（嵌入的 nil 接口在这里会 panic）。
func (f *fakeAlertRepo) NoiseRows(_ context.Context, _, _ time.Time, _ []string) ([]NoiseRow, error) {
	return nil, nil
}

func (f *fakeAlertRepo) NoiseRowsByRule(_ context.Context, _ string, _, _ time.Time) ([]NoiseRow, error) {
	return nil, nil
}

func (f *fakeAlertRepo) DailyRuleHits(_ context.Context, _ string, _, _ time.Time) (map[string]int, error) {
	return map[string]int{}, nil
}

// fakeRuleTemplateRepo 是规则模板目录的内存替身（T-31）。
//
// 它存在的唯一理由是**要能造出 enabled=false 的行**：模板停用 / 软删是
// `family_only` 与 `unclassified` 两档的真实触发路径（T-19 治理会持续下线噪声
// 规则，所以这不是边角，是上线一个季度后的常态）。用 EnabledRuleTemplates 的
// 真实过滤语义（enabled && !deleted）而不是"把所有行都返回"，否则那两档在测试
// 里永远不可达，可达性矩阵就退化成一句口号。
type fakeRuleTemplateRepo struct {
	rows   []*mechops.RuleTemplate
	nextID uint64
}

func newFakeRuleTemplateRepo() *fakeRuleTemplateRepo {
	return &fakeRuleTemplateRepo{nextID: 1}
}

// seedBuiltin 按 faultFamilyByTemplate 的 13 条 code 造出可用模板。
func (f *fakeRuleTemplateRepo) seedBuiltin(level string) *fakeRuleTemplateRepo {
	for code := range faultFamilyByTemplate {
		f.add(code, level, true)
	}
	// map 遍历顺序不稳定 → 按 id 排一次，让"模板目录的顺序"可复现。
	for i := 1; i < len(f.rows); i++ {
		for j := i; j > 0 && f.rows[j].TemplateCode < f.rows[j-1].TemplateCode; j-- {
			f.rows[j], f.rows[j-1] = f.rows[j-1], f.rows[j]
		}
	}
	return f
}

func (f *fakeRuleTemplateRepo) add(code, level string, enabled bool) *mechops.RuleTemplate {
	row := &mechops.RuleTemplate{
		ID: f.nextID, TemplateCode: code, NameZh: code, NameEn: code,
		ResourceType: "server", LevelCode: level, Enabled: enabled, Version: 1,
	}
	f.nextID++
	f.rows = append(f.rows, row)
	return row
}

// disable 模拟 PATCH /rule-templates/{id} 的 enabled=false（证据①）。
func (f *fakeRuleTemplateRepo) disable(code string) {
	for _, row := range f.rows {
		if row.TemplateCode == code {
			row.Enabled = false
			return
		}
	}
}

// remove 模拟 DELETE /rule-templates/{id} 的软删（证据②）。
func (f *fakeRuleTemplateRepo) remove(code string) {
	kept := make([]*mechops.RuleTemplate, 0, len(f.rows))
	for _, row := range f.rows {
		if row.TemplateCode != code {
			kept = append(kept, row)
		}
	}
	f.rows = kept
}

func (f *fakeRuleTemplateRepo) enabled() []*mechops.RuleTemplate {
	out := make([]*mechops.RuleTemplate, 0, len(f.rows))
	for _, row := range f.rows {
		if row.Enabled && row.DeleteMarker == 0 {
			out = append(out, row)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// T-32 派单候选的测试替身
// ---------------------------------------------------------------------------

// fakeTechnicianRepo 是 TechnicianRepo 的替身。
//
// 刻意复刻 store 的三条**语义**（而不是留空让断言假绿）：
//   - CreateTechnician 撞 user_id 返回 errs.ErrConflict（绝不 upsert）；
//   - ListDispatchCandidates 在"SQL 层"过滤 on_duty 与 section（于是用例里
//     那个 if 被删掉时，硬过滤仍然成立 —— 这条断言测的是**端口契约**，
//     SQL 谓词本身由 store/technician_test.go 单独验证）；
//   - InFlightCounts 只在给定 userIDs 里返回（不返回 0，缺键就是 0）。
type fakeTechnicianRepo struct {
	TechnicianRepo
	rows      []*mechops.Technician
	nextID    uint64
	inFlight  map[uint64]int
	sites     map[uint64]*mechops.Site
	touched   []uint64
	createErr error
}

func newFakeTechnicianRepo(sites map[uint64]*mechops.Site) *fakeTechnicianRepo {
	return &fakeTechnicianRepo{nextID: 1, inFlight: map[uint64]int{}, sites: sites}
}

func (f *fakeTechnicianRepo) add(t *mechops.Technician) *mechops.Technician {
	t.ID = f.nextID
	f.nextID++
	f.rows = append(f.rows, t)
	return t
}

func (f *fakeTechnicianRepo) CreateTechnician(_ context.Context, t *mechops.Technician) error {
	if f.createErr != nil {
		return f.createErr
	}
	for _, row := range f.rows {
		if row.UserID == t.UserID && row.DeleteMarker == 0 {
			return fmt.Errorf("%w: technician user_id %d already exists", errs.ErrConflict, t.UserID)
		}
	}
	t.ID = f.nextID
	f.nextID++
	f.rows = append(f.rows, t)
	return nil
}

func (f *fakeTechnicianRepo) UpdateTechnician(_ context.Context, t *mechops.Technician) error {
	for i, row := range f.rows {
		if row.ID == t.ID {
			f.rows[i] = t
			return nil
		}
	}
	return fmt.Errorf("%w: technician", errs.ErrNotFound)
}

func (f *fakeTechnicianRepo) GetTechnician(_ context.Context, id uint64) (*mechops.Technician, error) {
	for _, row := range f.rows {
		if row.ID == id && row.DeleteMarker == 0 {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: technician", errs.ErrNotFound)
}

func (f *fakeTechnicianRepo) GetTechnicianByUser(_ context.Context, userID uint64) (*mechops.Technician, error) {
	for _, row := range f.rows {
		if row.UserID == userID && row.DeleteMarker == 0 {
			return row, nil
		}
	}
	return nil, fmt.Errorf("%w: technician", errs.ErrNotFound)
}

// technicianRowOf 把一行档案 + 它的驻地站点拼成 TechnicianRow（等价于 store
// 的 JOIN）。
func (f *fakeTechnicianRepo) technicianRowOf(t *mechops.Technician) TechnicianRow {
	row := TechnicianRow{
		ID: t.ID, UserID: t.UserID, Name: t.Name, WeComUserID: t.WeComUserID,
		TeamCode:   t.TeamCode,
		HomeSiteID: t.HomeSiteID, SkillsJSON: t.SkillsJSON, OnDuty: t.OnDuty,
		OnDutyUpdatedAt: t.OnDutyUpdatedAt, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
	if site, ok := f.sites[t.HomeSiteID]; ok && site != nil {
		row.HomeSiteCode = site.SiteCode
		row.SectionCode = site.SectionCode
		row.Dom = site.Dom
	}
	return row
}

func (f *fakeTechnicianRepo) ListTechnicians(_ context.Context, q TechnicianQuery) ([]TechnicianRow, int64, error) {
	out := make([]TechnicianRow, 0, len(f.rows))
	for _, t := range f.rows {
		if t.DeleteMarker != 0 {
			continue
		}
		row := f.technicianRowOf(t)
		if q.SectionCode != "" && row.SectionCode != q.SectionCode {
			continue
		}
		if q.TeamCode != "" && row.TeamCode != q.TeamCode {
			continue
		}
		if q.OnDuty != nil && row.OnDuty != *q.OnDuty {
			continue
		}
		if len(q.Domains) > 0 && !containsString(q.Domains, row.Dom) {
			continue
		}
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}

func (f *fakeTechnicianRepo) ListDispatchCandidates(_ context.Context, q DispatchCandidateQuery) ([]TechnicianRow, int64, error) {
	sectionTotal := 0
	out := make([]TechnicianRow, 0, len(f.rows))
	for _, t := range f.rows {
		if t.DeleteMarker != 0 {
			continue
		}
		row := f.technicianRowOf(t)
		if row.SectionCode != q.SectionCode {
			continue
		}
		if q.Dom != "" && row.Dom != q.Dom {
			continue
		}
		if q.Dom == "" && len(q.Domains) > 0 && !containsString(q.Domains, row.Dom) {
			continue
		}
		sectionTotal++
		// 硬过滤：on_duty=false 的人**不进返回值**（验收原文），但仍计入
		// sectionTotal（"有人，只是没人上班"）。
		if !row.OnDuty {
			continue
		}
		out = append(out, row)
	}
	return out, int64(sectionTotal), nil
}

func (f *fakeTechnicianRepo) InFlightCounts(_ context.Context, userIDs []uint64) (map[uint64]int, error) {
	out := make(map[uint64]int, len(userIDs))
	for _, id := range userIDs {
		if n, ok := f.inFlight[id]; ok {
			out[id] = n
		}
	}
	return out, nil
}

func (f *fakeTechnicianRepo) TouchOnDuty(_ context.Context, userID uint64, at time.Time) error {
	f.touched = append(f.touched, userID)
	for _, row := range f.rows {
		if row.UserID == userID {
			row.OnDutyUpdatedAt = &at
		}
	}
	return nil
}

// fakeUserDirectory 是三态目录替身（正常 / 报错 / nil 由"不装配端口"表达）。
//
// 三个旋钮分开是刻意的：`statuses == nil` 与 `err != nil` 在用例里走的是**两条
// 不同的分支**（未装配不记日志、报错要 Warn），合并成一个旋钮就测不出来了。
type fakeUserDirectory struct {
	statuses map[uint64]string
	err      error
	calls    int
}

func (f *fakeUserDirectory) Statuses(_ context.Context) (map[uint64]string, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.statuses, nil
}

// SiteParentIndex 复刻 store 的三列投影（T-32 的 LCA 距离要用它）。
//
// 只读 f.sites，不按 domains 过滤时也照实返回全部：测试里的域过滤由
// ListTechnicians 的 Domains 谓词覆盖，这里保持"树是完整的"。
func (f *fakeSiteRepo) SiteParentIndex(_ context.Context, _ []string) ([]SiteParentRow, error) {
	out := make([]SiteParentRow, 0, len(f.sites))
	for _, s := range f.sites {
		out = append(out, SiteParentRow{ID: s.ID, ParentID: s.ParentID, SiteCode: s.SiteCode})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// T-34 巡检
// ---------------------------------------------------------------------------

// fakeInspectionRepo 是巡检两张表的替身。
//
// 三件事必须与 store 的实现**逐字一致**，否则测试会在错的地方变绿：
//   - CreateScheduledRun 同时建 run **并推进 last_scheduled_at**（一个事务）；
//   - AdvancePlanSchedule **只增不减**；
//   - ReapStaleRunningRuns 返回**受影响行数**（不是"扫到几行"）。
//
// 三条 fixture 由 addPlan 的 enabled / cron 决定：
//
//	到点    cron "*/1 * * * *" + last_scheduled_at = now-3min（下一跳已过）
//	未到点  cron "*/1 * * * *" + last_scheduled_at = now      （下一跳在将来）
//	invalid cron "0 0 31 2 *"                                 （永不触发）
type fakeInspectionRepo struct {
	InspectionRepo
	plans   map[uint64]*mechops.InspectionPlan
	runs    map[uint64]*mechops.InspectionRun
	nextID  uint64
	nextRun uint64
	// scheduleCalls 记下 CreateScheduledRun 的调用次数：断言"只补一次"时
	// 光看 run 数不够（同一 plan 建两条会被 run_code 唯一键挡住而看起来正常）。
	scheduleCalls int
}

func newFakeInspectionRepo() *fakeInspectionRepo {
	return &fakeInspectionRepo{
		plans:  map[uint64]*mechops.InspectionPlan{},
		runs:   map[uint64]*mechops.InspectionRun{},
		nextID: 1, nextRun: 1,
	}
}

func (f *fakeInspectionRepo) addPlan(p *mechops.InspectionPlan) *mechops.InspectionPlan {
	p.ID = f.nextID
	f.nextID++
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	f.plans[p.ID] = p
	return p
}

func (f *fakeInspectionRepo) CreatePlan(_ context.Context, p *mechops.InspectionPlan) error {
	for _, row := range f.plans {
		if row.PlanCode == p.PlanCode {
			return fmt.Errorf("%w: inspection plan code", errs.ErrConflict)
		}
	}
	p.ID = f.nextID
	f.nextID++
	p.CreatedAt = time.Now()
	f.plans[p.ID] = p
	return nil
}

func (f *fakeInspectionRepo) UpdatePlan(_ context.Context, p *mechops.InspectionPlan) error {
	cur, ok := f.plans[p.ID]
	if !ok {
		return fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
	}
	// last_scheduled_at 不在白名单里（与 store 的 UpdatePlan 一致）。
	cur.Name, cur.CronSpec = p.Name, p.CronSpec
	cur.ScopeJSON, cur.CheckItemsJSON = p.ScopeJSON, p.CheckItemsJSON
	cur.Enabled, cur.WriteVerifyEnabled = p.Enabled, p.WriteVerifyEnabled
	return nil
}

func (f *fakeInspectionRepo) GetPlan(_ context.Context, id uint64) (*mechops.InspectionPlan, error) {
	if p, ok := f.plans[id]; ok {
		// 返回副本：store 是值返回，测试里共享指针会让"写没写进去"看不出来。
		cp := *p
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
}

func (f *fakeInspectionRepo) ListPlans(_ context.Context, q InspectionPlanQuery) ([]*mechops.InspectionPlan, error) {
	out := make([]*mechops.InspectionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if q.Enabled != nil && p.Enabled != *q.Enabled {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeInspectionRepo) ListEnabledPlans(_ context.Context) ([]*mechops.InspectionPlan, error) {
	out := make([]*mechops.InspectionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if p.Enabled {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeInspectionRepo) AdvancePlanSchedule(_ context.Context, planID uint64, at time.Time) error {
	p, ok := f.plans[planID]
	if !ok {
		return fmt.Errorf("%w: inspection plan", errs.ErrNotFound)
	}
	// **只增不减**（与 store 的 WHERE 一致）。
	if p.LastScheduledAt != nil && !p.LastScheduledAt.Before(at) {
		return nil
	}
	stamp := at
	p.LastScheduledAt = &stamp
	return nil
}

func (f *fakeInspectionRepo) CreateRun(_ context.Context, r *mechops.InspectionRun) error {
	for _, row := range f.runs {
		if row.RunCode == r.RunCode {
			return fmt.Errorf("%w: run code", errs.ErrConflict)
		}
		if r.ClientOpID != nil && row.ClientOpID != nil && *row.ClientOpID == *r.ClientOpID {
			return fmt.Errorf("%w: client op id", errs.ErrConflict)
		}
	}
	r.ID = f.nextRun
	f.nextRun++
	f.runs[r.ID] = r
	return nil
}

func (f *fakeInspectionRepo) CreateScheduledRun(_ context.Context, r *mechops.InspectionRun, at time.Time) error {
	f.scheduleCalls++
	if err := f.CreateRun(context.Background(), r); err != nil {
		return err
	}
	return f.AdvancePlanSchedule(context.Background(), r.PlanID, at)
}

func (f *fakeInspectionRepo) GetRun(_ context.Context, id uint64) (*mechops.InspectionRun, error) {
	if r, ok := f.runs[id]; ok {
		cp := *r
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: inspection run", errs.ErrNotFound)
}

func (f *fakeInspectionRepo) GetRunByClientOpID(_ context.Context, opID string) (*mechops.InspectionRun, error) {
	for _, r := range f.runs {
		if r.ClientOpID != nil && *r.ClientOpID == opID {
			cp := *r
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: inspection run", errs.ErrNotFound)
}

func (f *fakeInspectionRepo) ListRuns(_ context.Context, q InspectionRunQuery) ([]*mechops.InspectionRun, int64, error) {
	out := make([]*mechops.InspectionRun, 0, len(f.runs))
	for _, r := range f.runs {
		if q.PlanID > 0 && r.PlanID != q.PlanID {
			continue
		}
		if q.State != "" && r.State != q.State {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

func (f *fakeInspectionRepo) ReapStaleRunningRuns(_ context.Context, cutoff time.Time, reason string) (int64, error) {
	var n int64
	for _, r := range f.runs {
		if r.State != mechops.InspectionRunning || !r.StartedAt.Before(cutoff) {
			continue
		}
		r.State = mechops.InspectionAborted
		r.AbortReason = reason
		now := time.Now()
		r.FinishedAt = &now
		n++
	}
	return n, nil
}

// fakeInspectionAction 是下发端口的**计数器**。
//
// 它是设计 §4.4 ③ 唯一的证据形式："默认关闭"与"没做"的区别，只能在
// "打开之后会发生什么"被观察到时成立。所以这个 fake 存在的全部意义是 calls。
type fakeInspectionAction struct {
	calls  int
	lastID uint64
	last   string
	dryRun bool
	err    error
}

func (f *fakeInspectionAction) Execute(_ context.Context, resourceID uint64, action string, _ map[string]any, dryRun bool) (map[string]any, error) {
	f.calls++
	f.lastID = resourceID
	f.last = action
	f.dryRun = dryRun
	if f.err != nil {
		return nil, f.err
	}
	return map[string]any{"detail": "fake action executed"}, nil
}
