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
}

func newFakeResourceRepo() *fakeResourceRepo {
	return &fakeResourceRepo{
		byID: map[uint64]*mechops.Resource{}, lifecycle: map[uint64]string{},
		retired: map[uint64]bool{}, nextID: 1,
	}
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
}

func (f *fakeTypeRepo) GetType(_ context.Context, name string) (*mechops.ResourceType, error) {
	if t, ok := f.types[name]; ok {
		return t, nil
	}
	return nil, fmt.Errorf("%w: resource type %s", errs.ErrNotFound, name)
}
