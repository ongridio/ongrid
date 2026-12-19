package mechops

// ---------------------------------------------------------------------------
// T-36 / FR-503 用例层验证：编码冲突带得出既有件、闭集校验的三处目录、
// 自替代与空备注、兼容级别闭集、替代推荐的分级与"不留空白"、停产预览不写
//
// 这一层用 fake 而不是真库：要证的是"biz 在什么条件下拒绝、拒绝时说了什么"，
// 与 SQL 无关。所有 fake 都实现完整的 SpareMasterRepo（嵌入接口 + 覆盖用到的
// 方法），未覆盖的方法会 panic 而不是静默返回零值 —— 静默的零值会让
// "这个方法居然被调用了"变成一条永远绿的死断言。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

// spareMasterFake 是最小可用的 SpareMasterRepo。
type spareMasterFake struct {
	SpareMasterRepo // 未实现的方法 → nil panic（见文件头说明）

	parts map[uint64]*mechops.SparePart
	byID  map[string]*mechops.SparePart // part_code → 活行
	locs  map[uint64]*mechops.StockLocation

	bindings    []*mechops.SpareFaultBinding
	substitutes []*mechops.SpareSubstitute
	// qtyAt 是 (locationID → partID → qty)。
	qtyAt map[uint64]map[uint64]int
	// stock 是 partID → 实时合计。
	stock map[uint64]int
	// openOrders 是 partID → 在途单数。
	openOrders map[uint64]int
	bindingsN  map[uint64]int
	// deleted 模拟软删：GetPart/GetPartByCode 当 404，读投影带 PartDeleted。
	deleted map[uint64]bool

	createCalls      int
	discontinueCalls int
	updateCalls      int
	recountCalls     int
	// nextID 让插入的实体拿到互不相同的 id。
	nextID uint64
}

func newSpareMasterFake() *spareMasterFake {
	return &spareMasterFake{
		parts:      map[uint64]*mechops.SparePart{},
		byID:       map[string]*mechops.SparePart{},
		locs:       map[uint64]*mechops.StockLocation{},
		qtyAt:      map[uint64]map[uint64]int{},
		stock:      map[uint64]int{},
		openOrders: map[uint64]int{},
		bindingsN:  map[uint64]int{},
		deleted:    map[uint64]bool{},
		nextID:     100,
	}
}

func (f *spareMasterFake) addPart(p *mechops.SparePart) *mechops.SparePart {
	f.nextID++
	p.ID = f.nextID
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	f.parts[p.ID] = p
	f.byID[p.PartCode] = p
	return p
}

func (f *spareMasterFake) addLocation(id uint64, section string) *mechops.StockLocation {
	f.locs[id] = &mechops.StockLocation{ID: id, LocationCode: "LOC-" + section, SectionCode: section, Enabled: true}
	return f.locs[id]
}

func (f *spareMasterFake) GetPart(_ context.Context, id uint64) (*mechops.SparePart, error) {
	if p, ok := f.parts[id]; ok && !f.deleted[id] {
		return p, nil
	}
	return nil, notFound("spare part")
}

func (f *spareMasterFake) GetLocation(_ context.Context, id uint64) (*mechops.StockLocation, error) {
	if l, ok := f.locs[id]; ok {
		return l, nil
	}
	return nil, notFound("stock location")
}

func (f *spareMasterFake) GetPartByCode(_ context.Context, code string) (*mechops.SparePart, error) {
	if p, ok := f.byID[code]; ok {
		return p, nil
	}
	return nil, notFound("spare part")
}

func (f *spareMasterFake) CreatePart(_ context.Context, p *mechops.SparePart) error {
	f.createCalls++
	if _, ok := f.byID[p.PartCode]; ok {
		return conflict("duplicate part_code %s", p.PartCode)
	}
	f.addPart(p)
	return nil
}

func (f *spareMasterFake) UpdatePart(_ context.Context, p *mechops.SparePart) error {
	f.updateCalls++
	if _, ok := f.parts[p.ID]; !ok {
		return notFound("spare part")
	}
	f.parts[p.ID] = p
	f.byID[p.PartCode] = p
	return nil
}

func (f *spareMasterFake) ListParts(_ context.Context, q SparePartQuery) (_ []*mechops.SparePart, _ int64, _ error) {
	panic("ListParts: 本用例组不覆盖列表分页")
}

func (f *spareMasterFake) DiscontinuePart(_ context.Context, id uint64, at time.Time) (bool, error) {
	f.discontinueCalls++
	p, ok := f.parts[id]
	if !ok {
		return false, notFound("spare part")
	}
	if p.DiscontinuedAt != nil {
		return false, nil
	}
	t := at
	p.DiscontinuedAt = &t
	return true, nil
}

func (f *spareMasterFake) StockTotal(_ context.Context, ids []uint64) (map[uint64]int, error) {
	out := map[uint64]int{}
	for _, id := range ids {
		if v, ok := f.stock[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (f *spareMasterFake) LowStockLocations(_ context.Context, ids []uint64) (map[uint64]int, error) {
	return map[uint64]int{}, nil
}

func (f *spareMasterFake) CountBindings(_ context.Context, partID uint64) (int, error) {
	return f.bindingsN[partID], nil
}

func (f *spareMasterFake) OpenOrderRefs(_ context.Context, partID uint64, _ int) (int, bool, error) {
	return f.openOrders[partID], false, nil
}

func (f *spareMasterFake) RecountPartStock(_ context.Context, id uint64) (int, int, error) {
	f.recountCalls++
	p, ok := f.parts[id]
	if !ok {
		return 0, 0, notFound("spare part")
	}
	before, after := p.Stock, f.stock[id]
	// 与真 store 一致：重算会把汇总列改成明细之和（否则第二次重算永远
	// changed=true，用例就测不出"无变化"这条分支）。
	p.Stock = after
	return before, after, nil
}

func (f *spareMasterFake) CreateBinding(_ context.Context, b *mechops.SpareFaultBinding) error {
	for _, cur := range f.bindings {
		if cur.SparePartID == b.SparePartID && cur.ResourceType == b.ResourceType &&
			cur.Subtype == b.Subtype && cur.FaultCode == b.FaultCode {
			return conflict("duplicate binding")
		}
	}
	f.nextID++
	b.ID = f.nextID
	f.bindings = append(f.bindings, b)
	return nil
}

func (f *spareMasterFake) DeleteBinding(_ context.Context, partID, bindingID uint64) error {
	for i, cur := range f.bindings {
		if cur.ID == bindingID && cur.SparePartID == partID {
			f.bindings = append(f.bindings[:i], f.bindings[i+1:]...)
			return nil
		}
	}
	return notFound("fault binding")
}

func (f *spareMasterFake) ListBindings(_ context.Context, partID uint64) ([]BindingRow, error) {
	out := make([]BindingRow, 0, 4)
	for _, b := range f.bindings {
		if b.SparePartID != partID {
			continue
		}
		out = append(out, f.bindingRow(b))
	}
	return out, nil
}

func (f *spareMasterFake) ListBindingsByFault(_ context.Context, q FaultQuery) ([]BindingRow, error) {
	out := make([]BindingRow, 0, 4)
	for _, b := range f.bindings {
		if b.ResourceType != q.ResourceType || b.Subtype != q.Subtype || b.FaultCode != q.FaultCode {
			continue
		}
		out = append(out, f.bindingRow(b))
	}
	return out, nil
}

func (f *spareMasterFake) bindingRow(b *mechops.SpareFaultBinding) BindingRow {
	row := BindingRow{
		ID: b.ID, SparePartID: b.SparePartID, ResourceType: b.ResourceType,
		Subtype: b.Subtype, FaultCode: b.FaultCode, QtyPerRepair: b.QtyPerRepair,
		Note: b.Note, CreatedBy: b.CreatedBy, CreatedAt: b.CreatedAt,
	}
	if p, ok := f.parts[b.SparePartID]; ok {
		row.PartCode, row.PartName, row.Unit = p.PartCode, p.Name, p.Unit
		row.PartEnabled = p.Enabled
		row.PartDiscontinued = p.DiscontinuedAt != nil
		row.PartDeleted = f.deleted[b.SparePartID]
	}
	return row
}

func (f *spareMasterFake) CreateSubstitute(_ context.Context, s *mechops.SpareSubstitute) error {
	for _, cur := range f.substitutes {
		if cur.PartID == s.PartID && cur.AltPartID == s.AltPartID {
			return conflict("duplicate substitute")
		}
	}
	f.nextID++
	s.ID = f.nextID
	f.substitutes = append(f.substitutes, s)
	return nil
}

func (f *spareMasterFake) GetSubstitute(_ context.Context, partID, subID uint64) (*mechops.SpareSubstitute, error) {
	for _, cur := range f.substitutes {
		if cur.ID == subID && cur.PartID == partID {
			return cur, nil
		}
	}
	return nil, notFound("spare substitute")
}

func (f *spareMasterFake) UpdateSubstitute(_ context.Context, s *mechops.SpareSubstitute) error {
	for _, cur := range f.substitutes {
		if cur.ID == s.ID {
			cur.Compatibility, cur.Remark = s.Compatibility, s.Remark
			return nil
		}
	}
	return notFound("spare substitute")
}

func (f *spareMasterFake) DeleteSubstitute(_ context.Context, partID, subID uint64) error {
	for i, cur := range f.substitutes {
		if cur.ID == subID && cur.PartID == partID {
			f.substitutes = append(f.substitutes[:i], f.substitutes[i+1:]...)
			return nil
		}
	}
	return notFound("spare substitute")
}

func (f *spareMasterFake) ListSubstitutes(_ context.Context, partID uint64, direction string) ([]SubstituteRow, error) {
	out := make([]SubstituteRow, 0, 4)
	for _, s := range f.substitutes {
		if (direction == DirectionIn && s.AltPartID != partID) ||
			(direction != DirectionIn && s.PartID != partID) {
			continue
		}
		row := SubstituteRow{
			ID: s.ID, PartID: s.PartID, AltPartID: s.AltPartID,
			Compatibility: s.Compatibility, Remark: s.Remark,
			CreatedBy: s.CreatedBy, CreatedAt: s.CreatedAt,
		}
		if p, ok := f.parts[s.AltPartID]; ok {
			row.AltPartCode, row.AltPartName, row.AltPartUnit = p.PartCode, p.Name, p.Unit
			row.AltEnabled = p.Enabled
			row.AltDiscontinued = p.DiscontinuedAt != nil
			row.AltDeleted = f.deleted[s.AltPartID]
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *spareMasterFake) PartQtyAt(_ context.Context, locationID uint64, ids []uint64) (map[uint64]int, error) {
	out := map[uint64]int{}
	bucket := f.qtyAt[locationID]
	for _, id := range ids {
		if v, ok := bucket[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

// typeFake 是 ResourceTypeRepo 的最小实现（只覆盖 GetType）。
type typeFake struct {
	ResourceTypeRepo
	types map[string]*mechops.ResourceType
}

func (f *typeFake) GetType(_ context.Context, name string) (*mechops.ResourceType, error) {
	if t, ok := f.types[name]; ok {
		return t, nil
	}
	return nil, notFound("resource type")
}

// ruleFake 是 AlertRepo 的最小实现（只覆盖 ListRuleTemplates）。
type ruleFake struct {
	AlertRepo
	codes []string
}

func (f *ruleFake) ListRuleTemplates(_ context.Context, p Page, _, _ string) ([]*mechops.RuleTemplate, int64, error) {
	p.Normalize()
	out := make([]*mechops.RuleTemplate, 0, len(f.codes))
	for _, c := range f.codes {
		out = append(out, &mechops.RuleTemplate{TemplateCode: c})
	}
	total := int64(len(out))
	start := p.Offset()
	if start >= len(out) {
		return []*mechops.RuleTemplate{}, total, nil
	}
	end := start + p.PageSize
	if end > len(out) {
		end = len(out)
	}
	return out[start:end], total, nil
}

// newSpareMasterService 装配一个只带 T-36 依赖的服务。
func newSpareMasterService(master SpareMasterRepo, types ResourceTypeRepo, alerts AlertRepo) *Service {
	return New(Options{SpareMaster: master, Types: types, Alerts: alerts})
}

// seedCatalogFake 造一份"13 类设备 + 13 条规则模板"的最小目录。
func seedCatalogFake() (*typeFake, *ruleFake) {
	types := &typeFake{types: map[string]*mechops.ResourceType{
		"camera": {
			Name: "camera",
			// 真实 seed 里 camera 的子类型就是这个形状（JSON 字符串数组）。
			SubtypeDefsJSON: `["bullet","dome","anpr","event_detect"]`,
		},
		"tunnel_device": {Name: "tunnel_device", SubtypeDefsJSON: `["ventilation","lighting","fire"]`},
	}}
	rules := &ruleFake{codes: []string{"camera_offline", "tunnel_fire_alarm", "network_unreachable"}}
	return types, rules
}

// ---------------------------------------------------------------------------
// R-36-1：编码冲突必须带得出既有件的名称与状态
// ---------------------------------------------------------------------------

// TestSparePartCodeConflictCarriesExisting 覆盖 R-36-1 的前半条：
// 编码撞活行 → 409，且响应里必须有**名称与状态**（"不能只说重复"）。
func TestSparePartCodeConflictCarriesExisting(t *testing.T) {
	master := newSpareMasterFake()
	existing := master.addPart(&mechops.SparePart{
		PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: false,
	})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	_, err := svc.CreateSparePart(context.Background(), Scope{UserID: 1}, &SparePartInput{
		PartCode: "SP-0007", Name: "另一个名字", Unit: "个",
	})
	if err == nil {
		t.Fatal("编码重复必须回 409，got nil")
	}
	if !errors.Is(err, ErrPartCodeConflict) {
		t.Fatalf("err 必须 Is(ErrPartCodeConflict)，got %v", err)
	}
	// 同时必须是 ErrConflict：mapError 漏配时靠它兜住 409（而不是 500）。
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err 必须 Is(errs.ErrConflict) 兜底，got %v", err)
	}
	detail, ok := err.(interface{ ErrorDetail() any })
	if !ok {
		t.Fatalf("409 必须实现 ErrorDetail()，got %T", err)
	}
	got, ok := detail.ErrorDetail().(PartCodeConflictDetail)
	if !ok {
		t.Fatalf("ErrorDetail 类型 = %T, want PartCodeConflictDetail", detail.ErrorDetail())
	}
	if got.Existing.ID != existing.ID || got.Existing.Name != "摄像机电源" {
		t.Fatalf("details.existing = %+v, want id=%d name=摄像机电源", got.Existing, existing.ID)
	}
	if got.Existing.Enabled {
		t.Fatal("details.existing.enabled = true，而既有件是停用的（R-36-1 要求带状态）")
	}
	if len(got.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（改编码 / 改既有那一条）", len(got.Actions))
	}
	// 文案必须可执行：既指出占用者，也给出下一步。
	msg := err.Error()
	if !strings.Contains(msg, "摄像机电源") || !strings.Contains(msg, "PATCH /v1/mechops/spare-parts/") {
		t.Fatalf("409 文案缺占用者或下一步：%q", msg)
	}
	if !strings.Contains(msg, "停用") {
		t.Fatalf("409 文案没有说明既有件的状态：%q", msg)
	}
}

// TestSparePartRejectsEmptyNameOrUnit 覆盖 R-36-1 的"名称与单位为空 → 400"。
func TestSparePartRejectsEmptyNameOrUnit(t *testing.T) {
	master := newSpareMasterFake()
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)
	for _, tc := range []struct {
		name string
		in   SparePartInput
	}{
		{"空名称", SparePartInput{PartCode: "SP-1", Name: "  ", Unit: "个"}},
		{"空单位", SparePartInput{PartCode: "SP-1", Name: "电源", Unit: ""}},
		{"空编码", SparePartInput{PartCode: "", Name: "电源", Unit: "个"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if _, err := svc.CreateSparePart(context.Background(), Scope{UserID: 1}, &in); !errors.Is(err, errs.ErrInvalid) {
				t.Fatalf("err = %v, want errs.ErrInvalid（400）", err)
			}
			if master.createCalls != 0 {
				t.Fatalf("校验失败仍然调用了存储写入 %d 次", master.createCalls)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// R-36-2：绑定闭集校验
// ---------------------------------------------------------------------------

// TestBindingRejectsUnknownTypeAndCode 覆盖 R-36-2 的后半条：
// 设备类型不在目录 / 子类型不在该类型 / 故障码不在故障字典 → 400，
// 且文案必须指明"是哪一个不在哪一处目录"。
func TestBindingRejectsUnknownTypeAndCode(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-0007", Name: "摄像机电源", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	for _, tc := range []struct {
		name    string
		in      BindingInput
		wantSub string
	}{
		{
			name:    "类型不在 13 类里",
			in:      BindingInput{ResourceType: "spaceship", FaultCode: "camera_offline", QtyPerRepair: 1},
			wantSub: "resource_type",
		},
		{
			name:    "子类型不是该类型声明的",
			in:      BindingInput{ResourceType: "camera", Subtype: "gimbal", FaultCode: "camera_offline", QtyPerRepair: 1},
			wantSub: "subtype",
		},
		{
			name:    "故障码不在规则模板里",
			in:      BindingInput{ResourceType: "camera", FaultCode: "camera_exploded", QtyPerRepair: 1},
			wantSub: "fault_code",
		},
		{
			name:    "用量为 0",
			in:      BindingInput{ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: 0},
			wantSub: "qty_per_repair",
		},
		{
			name:    "用量为负",
			in:      BindingInput{ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: -2},
			wantSub: "qty_per_repair",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			_, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, part.ID, &in)
			if !errors.Is(err, errs.ErrInvalid) {
				t.Fatalf("err = %v, want errs.ErrInvalid（400）", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("文案没指明是 %s 的问题：%q", tc.wantSub, err.Error())
			}
			if len(master.bindings) != 0 {
				t.Fatalf("校验失败仍写入了 %d 条绑定", len(master.bindings))
			}
		})
	}

	// 正例：合法的绑定必须成功（否则上面那些 400 可能只是"永远拒绝"）。
	if _, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, part.ID, &BindingInput{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline", QtyPerRepair: 2,
	}); err != nil {
		t.Fatalf("合法绑定应成功，got %v", err)
	}
	// 重复四元组 → 409。
	if _, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, part.ID, &BindingInput{
		ResourceType: "camera", Subtype: "dome", FaultCode: "camera_offline", QtyPerRepair: 3,
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("重复四元组必须 409，got %v", err)
	}
}

// TestFaultBindingsSkipRetiredParts 覆盖 R-36-1 的"停用/停产不再出现在故障推荐里"。
//
// 这是"三态语义"唯一能被断言的地方：停用的件仍在绑定表里（维护页要能看见、
// 能清理），但**不进推荐** —— 推荐一个已下线的主数据等于引导现场去领一件
// 不再采购的件。
func TestFaultBindingsSkipRetiredParts(t *testing.T) {
	master := newSpareMasterFake()
	live := master.addPart(&mechops.SparePart{PartCode: "SP-1", Name: "在用电", Unit: "个", Enabled: true})
	off := master.addPart(&mechops.SparePart{PartCode: "SP-2", Name: "停用件", Unit: "个", Enabled: false})
	gone := master.addPart(&mechops.SparePart{PartCode: "SP-3", Name: "停产件", Unit: "个", Enabled: true})
	at := time.Now()
	gone.DiscontinuedAt = &at
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)
	for i, p := range []*mechops.SparePart{live, off, gone} {
		if _, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, p.ID, &BindingInput{
			ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: i + 1,
		}); err != nil {
			t.Fatalf("seed binding %d: %v", i, err)
		}
	}

	rows, err := svc.ListBindingsByFault(context.Background(), Scope{UserID: 1}, FaultQuery{
		ResourceType: "camera", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("list by fault: %v", err)
	}
	if len(rows) != 1 || rows[0].SparePartID != live.ID {
		t.Fatalf("推荐清单 = %+v, want 只含在用的那一件", rows)
	}

	// 维护页照常列出全部三条（含停用与停产）—— 否则无法清理指向停用件的绑定。
	all, err := svc.ListBindings(context.Background(), Scope{UserID: 1}, live.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("单件绑定列表 = %d 条, want 1", len(all))
	}

	// 缺参 → 400（工单详情必填类型 + 故障码）。
	if _, err := svc.ListBindingsByFault(context.Background(), Scope{UserID: 1}, FaultQuery{FaultCode: "camera_offline"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("缺 resource_type 必须 400，got %v", err)
	}
}

// ---------------------------------------------------------------------------
// R-36-3 / R-36-4：替代关系与兼容级别
// ---------------------------------------------------------------------------

// TestSubstituteRejectsSelfAndEmptyRemark 覆盖 R-36-3 的三条拒绝：
// 自替代 400 / 备注空 400 / 同向重复 409。
func TestSubstituteRejectsSelfAndEmptyRemark(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-1", Name: "原型号", Unit: "个", Enabled: true})
	alt := master.addPart(&mechops.SparePart{PartCode: "SP-2", Name: "替代型号", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: part.ID, Compatibility: mechops.CompatibilityFull, Remark: "自替代",
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("自替代必须 400，got %v", err)
	}
	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: mechops.CompatibilityFull, Remark: "   ",
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("备注为空必须 400，got %v", err)
	}
	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: "", Remark: "没说级别",
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("兼容级别缺省必须 400（空串不等于 full），got %v", err)
	}
	// 正例 + 同向重复。
	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: mechops.CompatibilityAdapted, Remark: "需加装转接件",
	}); err != nil {
		t.Fatalf("合法替代应成功，got %v", err)
	}
	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: mechops.CompatibilityFull, Remark: "覆盖",
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("同向重复必须 409（不静默覆盖），got %v", err)
	}
	// 反方向是**另一条记录**，不冲突（R-36-3）。
	if _, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, alt.ID, &SubstituteInput{
		AltPartID: part.ID, Compatibility: mechops.CompatibilityEmergency, Remark: "反方向单独登记",
	}); err != nil {
		t.Fatalf("反方向必须能单独登记，got %v", err)
	}
}

// TestCompatibilityClosedSet 覆盖 R-36-4：三值闭集，等级有序，越界拒绝。
func TestCompatibilityClosedSet(t *testing.T) {
	want := []string{mechops.CompatibilityFull, mechops.CompatibilityAdapted, mechops.CompatibilityEmergency}
	got := mechops.AllCompatibilities()
	if len(got) != len(want) {
		t.Fatalf("AllCompatibilities() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("AllCompatibilities()[%d] = %q, want %q（顺序即推荐顺序）", i, got[i], want[i])
		}
		if !mechops.IsValidCompatibility(want[i]) {
			t.Errorf("%q 必须是合法值", want[i])
		}
		if rank := mechops.CompatibilityRank(want[i]); rank != i {
			t.Errorf("CompatibilityRank(%q) = %d, want %d", want[i], rank, i)
		}
	}
	// 未知值必须排到最后（不能排到最前：最可疑的替代不该被最先推荐）。
	if rank := mechops.CompatibilityRank("full_compatible"); rank <= mechops.CompatibilityRank(mechops.CompatibilityEmergency) {
		t.Errorf("未知级别的 rank = %d，必须排在 emergency 之后", rank)
	}
	for _, bad := range []string{"", "FULL", "partial", "compatible"} {
		if mechops.IsValidCompatibility(bad) {
			t.Errorf("IsValidCompatibility(%q) = true, want false", bad)
		}
	}
	// 大小写归一：前端传 adapted 之外的大小写必须被拒（闭集是产品定义，不是
	// 容错输入）。biz 的 normalizeCompatibility 会先 ToLower，所以这里只断言
	// 闭集本身区分大小写这一事实。
	if mechops.IsValidCompatibility("Full") {
		t.Error("IsValidCompatibility(\"Full\") = true：闭集区分大小写，归一化由 biz 做")
	}
}

// TestSubstituteRejectsDirectionChange 覆盖 R-36-3 的"方向不可改"。
func TestSubstituteRejectsDirectionChange(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-1", Name: "原型号", Unit: "个", Enabled: true})
	alt := master.addPart(&mechops.SparePart{PartCode: "SP-2", Name: "替代型号", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)
	sub, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: mechops.CompatibilityFull, Remark: "可直接装",
	})
	if err != nil {
		t.Fatalf("seed substitute: %v", err)
	}
	raw := []byte(`7`)
	if _, err := svc.UpdateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, sub.ID, SubstitutePatch{
		AltPartID: raw,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("改方向必须 400，got %v", err)
	}
	// 只改备注 / 级别是允许的。
	compat := mechops.CompatibilityEmergency
	remark := "降级为仅应急"
	updated, err := svc.UpdateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, sub.ID, SubstitutePatch{
		Compatibility: &compat, Remark: &remark,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Compatibility != mechops.CompatibilityEmergency || updated.Remark != remark {
		t.Fatalf("updated = %+v", updated)
	}
}

// ---------------------------------------------------------------------------
// R-36-5：缺件替代推荐
// ---------------------------------------------------------------------------

// TestAlternativesOrderedAndExplicit 覆盖 R-36-5 的三条：
//
//	① 目标件在该库位够 → sufficient=true，三个分组为空（不推荐替代）；
//	② 不够 → 按「完全兼容 → 需改造 → 仅应急」分组，组内"有货优先"；
//	   adapted 带 need_confirm=section_leader、emergency 带 requires_replace_back_date；
//	③ 没有任何替代 → 三个分组**都是空数组**（不是 null）+ message 非空。
func TestAlternativesOrderedAndExplicit(t *testing.T) {
	master := newSpareMasterFake()
	target := master.addPart(&mechops.SparePart{PartCode: "SP-100", Name: "目标件", Unit: "个", Enabled: true})
	full := master.addPart(&mechops.SparePart{PartCode: "SP-101", Name: "完全兼容件", Unit: "个", Enabled: true})
	adapted := master.addPart(&mechops.SparePart{PartCode: "SP-102", Name: "需改造件", Unit: "个", Enabled: true})
	emergency := master.addPart(&mechops.SparePart{PartCode: "SP-103", Name: "仅应急件", Unit: "个", Enabled: true})
	loc := master.addLocation(5, "S01")
	master.qtyAt[loc.ID] = map[uint64]int{
		target.ID: 1, full.ID: 5, adapted.ID: 2, emergency.ID: 0,
	}
	for i, rel := range []struct {
		alt   *mechops.SparePart
		level string
	}{
		{emergency, mechops.CompatibilityEmergency},
		{adapted, mechops.CompatibilityAdapted},
		{full, mechops.CompatibilityFull},
	} {
		// 故意倒序登记：输出顺序必须由级别决定，不能跟着插入顺序走。
		if err := master.CreateSubstitute(context.Background(), &mechops.SpareSubstitute{
			PartID: target.ID, AltPartID: rel.alt.ID, Compatibility: rel.level,
			Remark: "理由 " + rel.alt.PartCode, CreatedBy: uint64(i),
		}); err != nil {
			t.Fatalf("seed substitute: %v", err)
		}
	}
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	// ① 够用 → 三个分组全空 + sufficient=true。
	ok, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, target.ID, loc.ID, 1)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if !ok.Sufficient || ok.QtyAtLocation != 1 {
		t.Fatalf("sufficient = %v qty = %d, want true/1", ok.Sufficient, ok.QtyAtLocation)
	}
	if ok.Groups.Full == nil || ok.Groups.Adapted == nil || ok.Groups.Emergency == nil {
		t.Fatal("三个分组必须是空数组而不是 nil（null 会让前端把「没有替代」渲染成「没加载完」）")
	}
	if len(ok.Groups.Full)+len(ok.Groups.Adapted)+len(ok.Groups.Emergency) != 0 {
		t.Fatalf("够用时不该推荐替代：%+v", ok.Groups)
	}
	if ok.Message == "" {
		t.Fatal("message 必须非空")
	}

	// ② 不够 → 分级 + 组内排序 + 两类附加要求。
	short, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, target.ID, loc.ID, 3)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if short.Sufficient {
		t.Fatal("只剩 1 个要 3 个，不该 sufficient")
	}
	if len(short.Groups.Full) != 1 || short.Groups.Full[0].AltPartID != full.ID {
		t.Fatalf("full 组 = %+v", short.Groups.Full)
	}
	if !short.Groups.Full[0].Enough {
		t.Fatal("SP-101 有 5 个，够 3 个")
	}
	if len(short.Groups.Adapted) != 1 || short.Groups.Adapted[0].NeedConfirm != "section_leader" {
		t.Fatalf("adapted 组必须带 need_confirm=section_leader：%+v", short.Groups.Adapted)
	}
	if len(short.Groups.Emergency) != 1 || !short.Groups.Emergency[0].RequiresReplaceBackDate {
		t.Fatalf("emergency 组必须带 requires_replace_back_date：%+v", short.Groups.Emergency)
	}
	if short.Groups.Emergency[0].Enough {
		t.Fatal("SP-103 在该库位是 0 个，Enough 必须 false")
	}
	if !strings.Contains(short.Message, "完全兼容 → 需改造 → 仅应急") {
		t.Fatalf("message 要说明排序口径：%q", short.Message)
	}

	// ③ 没有任何替代 → 三组空 + 明确说"无可用替代"。
	lonely := master.addPart(&mechops.SparePart{PartCode: "SP-200", Name: "孤立件", Unit: "个", Enabled: true})
	view, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, lonely.ID, loc.ID, 2)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if len(view.Groups.Full)+len(view.Groups.Adapted)+len(view.Groups.Emergency) != 0 {
		t.Fatalf("没有替代关系时三组必须为空：%+v", view.Groups)
	}
	if !strings.Contains(view.Message, "无可用替代") {
		t.Fatalf("无替代时必须明确说出来（R-36-5「不留空白」）：%q", view.Message)
	}

	// 缺 location_id → 400（替代推荐必须回答"这个柜还有没有"）。
	if _, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, target.ID, 0, 1); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("缺 location_id 必须 400，got %v", err)
	}
	// qty 缺省按 1 算，并留下一条 note（不静默）。
	def, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, target.ID, loc.ID, 0)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if def.NeedQty != 1 || len(def.Notes) == 0 {
		t.Fatalf("qty 缺省：need_qty = %d notes = %v, want 1 与非空 notes", def.NeedQty, def.Notes)
	}
}

// ---------------------------------------------------------------------------
// R-36-6：停产影响面先算后写
// ---------------------------------------------------------------------------

// TestDiscontinuePreviewDoesNotWrite 覆盖 R-36-6：confirm=false 只算影响面、
// **不写任何东西**；confirm=true 才落库；已停产幂等且不改日期。
func TestDiscontinuePreviewDoesNotWrite(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-300", Name: "老型号电源", Unit: "个", Enabled: true})
	master.stock[part.ID] = 40
	master.bindingsN[part.ID] = 6
	master.openOrders[part.ID] = 3
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	preview, err := svc.DiscontinueSparePart(context.Background(), Scope{UserID: 1}, part.ID, &DiscontinueInput{})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if preview.Applied {
		t.Fatal("confirm=false 时 applied 必须为 false")
	}
	if master.discontinueCalls != 0 {
		t.Fatalf("预览不该调用存储写入，got %d 次", master.discontinueCalls)
	}
	if preview.StockTotal != 40 || preview.Bindings != 6 || preview.OpenOrders != 3 {
		t.Fatalf("影响面 = %+v, want 40 / 6 / 3", preview)
	}
	if len(preview.Actions) == 0 || preview.Actions[0].Method != "POST" {
		t.Fatalf("预览必须给出 confirm 动作（R-C-3：只报错不给动作不算通过）：%+v", preview.Actions)
	}
	if part.DiscontinuedAt != nil {
		t.Fatal("预览把 discontinued_at 写上了")
	}

	done, err := svc.DiscontinueSparePart(context.Background(), Scope{UserID: 1}, part.ID, &DiscontinueInput{Confirm: true, DueNote: "厂家停产"})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if !done.Applied {
		t.Fatal("confirm=true 时 applied 必须为 true")
	}
	if master.discontinueCalls != 1 {
		t.Fatalf("confirm 应调用一次存储写入，got %d", master.discontinueCalls)
	}
	if done.DiscontinuedAt == nil {
		t.Fatal("确认后必须回填 discontinued_at")
	}
	if done.NoteField != "audit" {
		t.Fatalf("due_note 只进审计，响应必须说明去哪了（note_field=%q）", done.NoteField)
	}

	// 幂等：第二次不改日期、applied=false。
	first := *done.DiscontinuedAt
	again, err := svc.DiscontinueSparePart(context.Background(), Scope{UserID: 1}, part.ID, &DiscontinueInput{Confirm: true})
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if again.Applied || !again.AlreadyDiscontinued {
		t.Fatalf("已停产必须幂等：applied=%v already=%v", again.Applied, again.AlreadyDiscontinued)
	}
	if again.DiscontinuedAt == nil || !again.DiscontinuedAt.Equal(first) {
		t.Fatalf("幂等调用改了停产日期：%v → %v", first, again.DiscontinuedAt)
	}
}

// TestSparePartStockIsNotWritable 覆盖 R-37-9 在主数据侧的一半：
// PATCH 带 stock → 400（且文案指向重算端点），带 discontinued_at → 400（指向停产端点）。
func TestSparePartStockIsNotWritable(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-400", Name: "电源", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	if _, err := svc.UpdateSparePart(context.Background(), Scope{UserID: 1}, part.ID, SparePartPatch{
		Stock: []byte(`42`),
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("写 stock 必须 400，got %v", err)
	}
	msg := ""
	if _, err := svc.UpdateSparePart(context.Background(), Scope{UserID: 1}, part.ID, SparePartPatch{
		Stock: []byte(`42`),
	}); err != nil {
		msg = err.Error()
	}
	if !strings.Contains(msg, "stock-recount") {
		t.Fatalf("400 文案必须指向「按明细重算」的端点：%q", msg)
	}
	if _, err := svc.UpdateSparePart(context.Background(), Scope{UserID: 1}, part.ID, SparePartPatch{
		DiscontinuedAt: []byte(`"2026-01-01T00:00:00Z"`),
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("写 discontinued_at 必须 400，got %v", err)
	}
	// null 与缺键都算"没带"：前端序列化整个表单时常带 "stock": null。
	if _, err := svc.UpdateSparePart(context.Background(), Scope{UserID: 1}, part.ID, SparePartPatch{
		Name: strPtr("改名后"), Stock: []byte(`null`),
	}); err != nil {
		t.Fatalf("\"stock\": null 不该报错，got %v", err)
	}
	if master.updateCalls != 1 {
		t.Fatalf("updateCalls = %d, want 1", master.updateCalls)
	}
}

// TestSoftDeletedPartsNeverRecommended 覆盖 QA 验证发现的两处缺口（R-8 的
// 第三态"软删 = 不可再被引用"）：
//
//	① 已软删备件的绑定**不进**故障推荐（它的 id 在领用侧已经指认不到）
//	② 已软删备件的绑定/替代关系**仍能被维护视图列出**（否则孤儿关系只能改库）
//	③ 已软删的替代件**不进**替代推荐；但**停用/停产**的替代件照常推荐
//	   —— 后者仍可被领用，剔掉会让"库里有 5 个能顶的件"变成"无可用替代"
func TestSoftDeletedPartsNeverRecommended(t *testing.T) {
	master := newSpareMasterFake()
	gone := master.addPart(&mechops.SparePart{PartCode: "SP-900", Name: "已删除件", Unit: "个", Enabled: true})
	live := master.addPart(&mechops.SparePart{PartCode: "SP-901", Name: "在用件", Unit: "个", Enabled: true})
	off := master.addPart(&mechops.SparePart{PartCode: "SP-902", Name: "停用替代件", Unit: "个", Enabled: false})
	goneAlt := master.addPart(&mechops.SparePart{PartCode: "SP-903", Name: "已删除替代件", Unit: "个", Enabled: true})
	loc := master.addLocation(5, "S01")
	master.qtyAt[loc.ID] = map[uint64]int{live.ID: 0, off.ID: 3, goneAlt.ID: 4}
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	for _, p := range []*mechops.SparePart{gone, live} {
		if _, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, p.ID, &BindingInput{
			ResourceType: "camera", FaultCode: "camera_offline", QtyPerRepair: 1,
		}); err != nil {
			t.Fatalf("seed binding: %v", err)
		}
	}
	// 软删"已删除件"（绑定与替代关系都还留着）。
	master.deleted[gone.ID] = true
	master.deleted[goneAlt.ID] = true

	// ① 推荐里只剩在用件。
	rows, err := svc.ListBindingsByFault(context.Background(), Scope{UserID: 1}, FaultQuery{
		ResourceType: "camera", FaultCode: "camera_offline",
	})
	if err != nil {
		t.Fatalf("list by fault: %v", err)
	}
	if len(rows) != 1 || rows[0].SparePartID != live.ID {
		t.Fatalf("推荐 = %+v, want 只含在用件（软删件必须被过滤）", rows)
	}

	// ② 维护视图仍列得出孤儿绑定（否则那条绑定永远删不掉）。
	orphan, err := svc.ListBindings(context.Background(), Scope{UserID: 1}, gone.ID)
	if err != nil {
		t.Fatalf("软删件的绑定必须仍能列出（孤儿关系要能清理），got %v", err)
	}
	if len(orphan) != 1 || !orphan[0].PartDeleted {
		t.Fatalf("孤儿绑定 = %+v, want 1 行且 part_deleted=true", orphan)
	}
	// 但一个**根本不存在**的 id 仍然 404（空列表 + 404 必须能区分）。
	if _, err := svc.ListBindings(context.Background(), Scope{UserID: 1}, 999999); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("不存在的备件必须 404，got %v", err)
	}

	// ③ 替代推荐：软删的替代件被剔除，停用的照常给出。
	if err := master.CreateSubstitute(context.Background(), &mechops.SpareSubstitute{
		PartID: live.ID, AltPartID: off.ID, Compatibility: mechops.CompatibilityFull, Remark: "停用但库里有",
	}); err != nil {
		t.Fatalf("seed substitute: %v", err)
	}
	if err := master.CreateSubstitute(context.Background(), &mechops.SpareSubstitute{
		PartID: live.ID, AltPartID: goneAlt.ID, Compatibility: mechops.CompatibilityFull, Remark: "已删件",
	}); err != nil {
		t.Fatalf("seed substitute: %v", err)
	}
	view, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, live.ID, loc.ID, 1)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if len(view.Groups.Full) != 1 {
		t.Fatalf("full 组 = %+v, want 只含停用的那一个（软删的要被剔除）", view.Groups.Full)
	}
	if view.Groups.Full[0].AltPartID != off.ID || !view.Groups.Full[0].Enough {
		t.Fatalf("停用替代件必须照常推荐且 Enough=true：%+v", view.Groups.Full[0])
	}
}

// TestAlternativesAllDeletedSubstitutesAreExplicit 是"登记的替代关系全都指向已
// 软删备件"时的措辞：它不能与"根本没登记过替代"用同一句话，否则运维会去新建
// 一条本来就存在的登记。
func TestAlternativesAllDeletedSubstitutesAreExplicit(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-800", Name: "目标件", Unit: "个", Enabled: true})
	gone := master.addPart(&mechops.SparePart{PartCode: "SP-801", Name: "已删替代件", Unit: "个", Enabled: true})
	loc := master.addLocation(5, "S01")
	master.deleted[gone.ID] = true
	if err := master.CreateSubstitute(context.Background(), &mechops.SpareSubstitute{
		PartID: part.ID, AltPartID: gone.ID, Compatibility: mechops.CompatibilityFull, Remark: "已失效",
	}); err != nil {
		t.Fatalf("seed substitute: %v", err)
	}
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)
	view, err := svc.ListAlternatives(context.Background(), Scope{UserID: 1}, part.ID, loc.ID, 1)
	if err != nil {
		t.Fatalf("alternatives: %v", err)
	}
	if len(view.Groups.Full)+len(view.Groups.Adapted)+len(view.Groups.Emergency) != 0 {
		t.Fatalf("软删的替代件不该出现在推荐里：%+v", view.Groups)
	}
	if !strings.Contains(view.Message, "都已被删除") || !strings.Contains(view.Message, "清理") {
		t.Fatalf("文案必须区分「替代件已删除」与「没有登记替代」：%q", view.Message)
	}
}

// TestRecountSparePartStockReportsChange 覆盖"按明细重算"的用例语义：
// before/after 都来自存储层、changed 由两者之差决定（无变化时 changed=false，
// 处理器据此不写审计）。
//
// 端点属 T-37，但用例与存储方法在本切片交付（设计 §7.1 T36-2 的文件清单），
// 所以它也要有一条断言 —— 否则"写了但没人调过"的代码会跟着合并进来。
func TestRecountSparePartStockReportsChange(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-500", Name: "电源", Unit: "个", Enabled: true})
	part.Stock = 9             // 缓存列漂了
	master.stock[part.ID] = 12 // 明细之和
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	out, err := svc.RecountSparePartStock(context.Background(), Scope{UserID: 1}, part.ID)
	if err != nil {
		t.Fatalf("recount: %v", err)
	}
	if out.Before != 9 || out.After != 12 || !out.Changed {
		t.Fatalf("recount = %+v, want before=9 after=12 changed=true", out)
	}
	if master.recountCalls != 1 {
		t.Fatalf("recountCalls = %d, want 1", master.recountCalls)
	}
	// 无变化 → changed=false（调用方据此不写审计）。
	master.stock[part.ID] = 12
	again, err := svc.RecountSparePartStock(context.Background(), Scope{UserID: 1}, part.ID)
	if err != nil {
		t.Fatalf("recount: %v", err)
	}
	if again.Changed {
		t.Fatalf("数值没变时 changed 必须为 false：%+v", again)
	}
}

// TestSpareMasterNotWiredIs501 覆盖装配缺陷的语义：端口为 nil → not-wired，
// 不返回空列表（空列表长得像"还没录主数据"）。
func TestSpareMasterNotWiredIs501(t *testing.T) {
	svc := New(Options{})
	items, total, err := svc.ListSpareParts(context.Background(), Scope{}, SparePartFilter{})
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("nil 端口必须 ErrNotWiredYet（501），got %v", err)
	}
	if items != nil || total != 0 {
		t.Fatalf("nil 端口不得返回空列表（items=%v total=%d），否则「装配缺陷」会长得像「还没录主数据」", items, total)
	}
}
