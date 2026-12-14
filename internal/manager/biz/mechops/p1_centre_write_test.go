package mechops

// ---------------------------------------------------------------------------
// T-51 P1：两条中心维度的**写侧**契约（用例层）
//
// 五条，都是设计 §3.4 / §8.2 的验收原文：
//
//	① 建库位不传 dom、调用者多中心 → 400（派生不出中心）
//	② 单中心调用者不传 dom → 自动派生为该中心
//	③ 显式传未授权 dom → 403 out_of_center
//	④ 建计划同样三条 + scope 解析出的设备跨中心 → 409 inspection_cross_section
//	⑤ 跨中心详情 → 403 out_of_center（库位 PATCH / 补货单 / 盘点单 / 备件 / 计划）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// p1DenyCode returns the deny_code of a 403 produced by the row/centre gates.
func p1DenyCode(t *testing.T, err error) DenyCode {
	t.Helper()
	var de *DenyError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want *DenyError（403 + deny_code）", err)
	}
	return de.Code
}

// ①②③ 建库位：dom 的三条规则。
func TestP1CreateStockLocationDomRules(t *testing.T) {
	ctx := context.Background()
	base := &LocationInput{
		LocationCode: "LOC-NEW", LocationType: mechops.LocationTypeCenter,
		SectionCode: "S01", Name: "新中心库",
	}

	t.Run("多中心且不传 dom → 400", func(t *testing.T) {
		h := newStockHarness(t)
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a", "dom:b"}}
		_, err := h.svc.CreateStockLocation(ctx, sc, base)
		if err == nil || !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want invalid（400：多中心派生不出 dom）", err)
		}
		if h.stock.createCalls != 0 {
			t.Fatalf("被拒绝的请求碰到存储 %d 次", h.stock.createCalls)
		}
	})

	t.Run("零中心且不传 dom → 400（不是「全局可见」，D-6）", func(t *testing.T) {
		h := newStockHarness(t)
		sc := Scope{UserID: 7, Role: RoleViewer}
		if _, err := h.svc.CreateStockLocation(ctx, sc, base); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want invalid", err)
		}
	})

	t.Run("单中心且不传 dom → 派生为该中心", func(t *testing.T) {
		h := newStockHarness(t)
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
		out, err := h.svc.CreateStockLocation(ctx, sc, base)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if out.Dom != "dom:a" {
			t.Fatalf("dom = %q, want dom:a（单中心自动派生）", out.Dom)
		}
		// 落库的也必须是同一个值（视图对了但行没写上是这类 bug 的典型形状）。
		var stored *mechops.StockLocation
		for _, l := range h.stock.locs {
			if l.LocationCode == "LOC-NEW" {
				stored = l
			}
		}
		if stored == nil || stored.Dom != "dom:a" {
			t.Fatalf("落库的库位 = %+v, want dom=dom:a", stored)
		}
	})

	t.Run("显式传未授权的 dom → 403 out_of_center", func(t *testing.T) {
		h := newStockHarness(t)
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
		in := *base
		in.Dom = "dom:b"
		_, err := h.svc.CreateStockLocation(ctx, sc, &in)
		if err == nil || !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want forbidden（403）", err)
		}
		if code := p1DenyCode(t, err); code != DenyOutOfCenter {
			t.Fatalf("deny_code = %q, want out_of_center", code)
		}
	})

	t.Run("超管显式传 dom → 通过", func(t *testing.T) {
		h := newStockHarness(t)
		in := *base
		in.Dom = "dom:b"
		out, err := h.svc.CreateStockLocation(ctx, Scope{UserID: 1, IsSuperuser: true}, &in)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if out.Dom != "dom:b" {
			t.Fatalf("dom = %q, want dom:b", out.Dom)
		}
	})
}

// ⑤-1 库位 PATCH：跨中心 → 403；改 dom 要重新过写侧校验。
func TestP1UpdateStockLocationDomRules(t *testing.T) {
	ctx := context.Background()
	h := newStockHarness(t)
	h.stock.locs[3].Dom = "dom:a" // 站级柜在 A 中心

	other := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom:b"}}
	name := "改名"
	if _, err := h.svc.UpdateStockLocation(ctx, other, 3, LocationPatch{Name: &name}); err == nil {
		t.Fatal("跨中心 PATCH 库位必须被拒")
	} else if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}

	// 未归属（dom=''）的库位对**超管**也不可见（D-6）。
	h.stock.locs[3].Dom = ""
	if _, err := h.svc.UpdateStockLocation(ctx, Scope{UserID: 1, IsSuperuser: true}, 3,
		LocationPatch{Name: &name}); err == nil {
		t.Fatal("dom='' 的未归属库位对超管也必须不可见")
	} else if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}

	// 改成未授权的中心 → 403。
	h.stock.locs[3].Dom = "dom:a"
	bad := "dom:c"
	ownA := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom:a"}}
	if _, err := h.svc.UpdateStockLocation(ctx, ownA, 3, LocationPatch{Dom: &bad}); err == nil {
		t.Fatal("把库位改到未授权的中心必须被拒")
	} else if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}

	// 改成自己有权的另一个中心 → 通过，且落库。
	good := "dom:b"
	both := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom:a", "dom:b"}}
	out, err := h.svc.UpdateStockLocation(ctx, both, 3, LocationPatch{Dom: &good})
	if err != nil {
		t.Fatalf("改中心: %v", err)
	}
	if out.Dom != "dom:b" || h.stock.locs[3].Dom != "dom:b" {
		t.Fatalf("dom = %q / 落库 %q, want dom:b", out.Dom, h.stock.locs[3].Dom)
	}
}

// ⑤-2 补货单详情：跨中心 403（去向库位的中心）。
func TestP1GetReplenishmentCrossCentreIs403(t *testing.T) {
	ctx := context.Background()
	h := newStockHarness(t)
	h.stock.locs[3].Dom = "dom:a"
	repl := &mechops.Replenishment{
		ID: 21, ReplCode: "RP-21", PartID: 7, FromLocationID: 2, ToLocationID: 3,
		RequestedQty: 2, State: mechops.ReplenishmentStateOpen, Source: mechops.ReplenishmentSourceManual,
	}
	h.stock.repls = append(h.stock.repls, repl)

	if _, err := h.svc.GetReplenishment(ctx, Scope{UserID: 7, Domains: []string{"dom:a"}}, 21); err != nil {
		t.Fatalf("同中心详情应可见: %v", err)
	}
	_, err := h.svc.GetReplenishment(ctx, Scope{UserID: 8, Domains: []string{"dom:b"}}, 21)
	if err == nil {
		t.Fatal("跨中心详情必须 403")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
}

// ⑤-3 备件详情：跨中心（派生口径：该件在我授权中心没有水位行）→ 403。
func TestP1GetSparePartCrossCentreIs403(t *testing.T) {
	ctx := context.Background()
	h := newStockHarness(t)
	h.stock.locs[3].Dom = "dom:a"
	// 备件 7 在 A 中心（库位 3）有水位。
	h.stock.levels = append(h.stock.levels, &mechops.SpareStockLevel{
		ID: 1, PartID: 7, LocationID: 3, Qty: 2, KanbanState: mechops.KanbanStateFull,
	})

	if _, err := h.svc.GetSparePart(ctx, Scope{UserID: 7, Domains: []string{"dom:a"}}, 7); err != nil {
		t.Fatalf("本中心备件详情应可见: %v", err)
	}
	_, err := h.svc.GetSparePart(ctx, Scope{UserID: 8, Domains: []string{"dom:b"}}, 7)
	if err == nil {
		t.Fatal("跨中心备件详情必须 403")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
	// 超管不受派生中心限制（主数据是全局目录）。
	if _, err := h.svc.GetSparePart(ctx, Scope{UserID: 1, IsSuperuser: true}, 7); err != nil {
		t.Fatalf("超管应能读任意备件详情: %v", err)
	}
}

// p1ResourceRepo 只实现"按 id 批量取"的那一个方法（跨中心校验的唯一输入）。
type p1ResourceRepo struct {
	ResourceRepo
	rows []*mechops.Resource
}

func (f *p1ResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	for _, r := range f.rows {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, errs.ErrNotFound
}

func (f *p1ResourceRepo) ListResources(_ context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	want := map[uint64]bool{}
	for _, id := range q.IDs {
		want[id] = true
	}
	out := make([]*mechops.Resource, 0, len(q.IDs))
	for _, r := range f.rows {
		if len(want) > 0 && !want[r.ID] {
			continue
		}
		if q.SectionCode != "" && r.SectionCode != q.SectionCode {
			continue
		}
		out = append(out, r)
	}
	return out, int64(len(out)), nil
}

// ④ 建计划：dom 的三条规则 + scope 跨中心 409。
func TestP1CreateInspectionPlanDomAndScopeRules(t *testing.T) {
	ctx := context.Background()
	repo := newFakeInspectionRepo()
	resources := &p1ResourceRepo{rows: []*mechops.Resource{
		{ID: 11, ResourceCode: "CAM-11", ResourceType: "camera", Dom: "dom:a", SectionCode: "S01"},
		{ID: 12, ResourceCode: "CAM-12", ResourceType: "camera", Dom: "dom:b", SectionCode: "S01"},
	}}
	svc := newInspectionService(func(o *Options) {
		o.Inspections = repo
		o.Resources = resources
	})
	seq := 0
	in := func(dom string, ids ...uint64) *InspectionPlanCreateInput {
		seq++
		planCode := "P1-" + string(rune('a'+seq))
		return &InspectionPlanCreateInput{
			PlanCode:   planCode,
			Name:       "计划",
			CronSpec:   "0 9 * * *",
			Scope:      &InspectionScope{ResourceIDs: ids},
			CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
			Dom:        dom,
		}
	}

	t.Run("多中心且不传 dom → 400", func(t *testing.T) {
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a", "dom:b"}}
		_, err := svc.CreateInspectionPlan(ctx, sc, in("", 11))
		if err == nil || !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want 400（派生不出 dom）", err)
		}
	})

	t.Run("单中心且不传 dom → 派生为该中心", func(t *testing.T) {
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
		out, err := svc.CreateInspectionPlan(ctx, sc, in("", 11))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if out.Dom != "dom:a" {
			t.Fatalf("dom = %q, want dom:a", out.Dom)
		}
	})

	t.Run("显式传未授权的 dom → 403 out_of_center", func(t *testing.T) {
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
		_, err := svc.CreateInspectionPlan(ctx, sc, in("dom:b", 12))
		if err == nil || !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want 403", err)
		}
		if code := p1DenyCode(t, err); code != DenyOutOfCenter {
			t.Fatalf("deny_code = %q, want out_of_center", code)
		}
	})

	t.Run("scope 解析出的设备跨中心 → 409 inspection_cross_section", func(t *testing.T) {
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a", "dom:b"}}
		_, err := svc.CreateInspectionPlan(ctx, sc, in("dom:a", 11, 12))
		if err == nil {
			t.Fatal("跨中心的计划必须被拒")
		}
		if !errors.Is(err, ErrInspectionCrossSection) {
			t.Fatalf("err = %v, want ErrInspectionCrossSection", err)
		}
		if !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, 必须同时 Is(errs.ErrConflict)（409）", err)
		}
		if code := err.Error(); code == "" {
			t.Fatal("错误正文为空")
		}
	})

	t.Run("设备全在 dom 内 → 通过", func(t *testing.T) {
		sc := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
		if _, err := svc.CreateInspectionPlan(ctx, sc, in("dom:a", 11)); err != nil {
			t.Fatalf("create: %v", err)
		}
	})
}

// ⑤-4 计划 PATCH：跨中心 → 403；把 dom 改到设备所在中心之外 → 409。
func TestP1UpdateInspectionPlanRechecksCentreAndScope(t *testing.T) {
	ctx := context.Background()
	repo := newFakeInspectionRepo()
	resources := &p1ResourceRepo{rows: []*mechops.Resource{
		{ID: 11, ResourceCode: "CAM-11", ResourceType: "camera", Dom: "dom:a"},
	}}
	svc := newInspectionService(func(o *Options) {
		o.Inspections = repo
		o.Resources = resources
	})
	scA := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a"}}
	plan, err := svc.CreateInspectionPlan(ctx, scA, &InspectionPlanCreateInput{
		PlanCode: "P-PATCH", Name: "计划", CronSpec: "0 9 * * *",
		Scope:      &InspectionScope{ResourceIDs: []uint64{11}},
		CheckItems: []CheckItem{{Code: "a", Type: mechops.InspectionItemManual}},
		Dom:        "dom:a",
	})
	if err != nil {
		t.Fatalf("seed plan: %v", err)
	}

	// 跨中心 PATCH → 403。
	other := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom:b"}}
	name := "改名"
	_, err = svc.UpdateInspectionPlan(ctx, other, plan.ID, InspectionPlanPatch{Name: &name})
	if err == nil {
		t.Fatal("跨中心 PATCH 计划必须被拒")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}

	// 只改 dom、不改 scope：既有 scope 里的设备（dom:a）不在新中心（dom:b）内 → 409。
	both := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:a", "dom:b"}}
	newDom := "dom:b"
	_, err = svc.UpdateInspectionPlan(ctx, both, plan.ID, InspectionPlanPatch{Dom: &newDom})
	if err == nil || !errors.Is(err, ErrInspectionCrossSection) {
		t.Fatalf("err = %v, want ErrInspectionCrossSection（改 dom 必须重判既有 scope）", err)
	}
	// 计划没被改坏：dom 仍是 a。
	if got, _ := repo.GetPlan(ctx, plan.ID); got.Dom != "dom:a" {
		t.Fatalf("被拒的 PATCH 改动了计划：dom=%q", got.Dom)
	}
}

// ⑤-5 巡检报告：跨中心的 run → 403 out_of_center（先判中心、再判行级）。
func TestP1InspectionReportCrossCentreIs403(t *testing.T) {
	ctx := context.Background()
	repo := newFakeInspectionRepo()
	p := repo.addPlan(&mechops.InspectionPlan{
		PlanCode: "PLAN-A", Name: "A", CronSpec: "0 9 * * *",
		ScopeJSON: `{"section_code":"S01"}`, CheckItemsJSON: `[]`,
		Enabled: true, Dom: "dom:a",
	})
	run := &mechops.InspectionRun{
		RunCode: "IR-1", PlanID: p.ID, Source: mechops.InspectionSourceManual,
		State: mechops.InspectionCompleted, DryRun: true, ResultsJSON: "[]", ReportMd: "# ok",
	}
	if err := repo.CreateRun(ctx, run); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	svc := newInspectionService(func(o *Options) { o.Inspections = repo })

	if _, err := svc.InspectionReport(ctx, Scope{UserID: 7, Domains: []string{"dom:a"}}, run.ID); err != nil {
		t.Fatalf("同中心报告应可读: %v", err)
	}
	_, err := svc.InspectionReport(ctx, Scope{UserID: 8, Domains: []string{"dom:b"}}, run.ID)
	if err == nil {
		t.Fatal("跨中心报告必须 403")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
}

// 两层分离的**类型**闸（设计 §8.2 P1-2 的验收原文）：
// handler 只能传 `xxxFilter`，`Doms` 由 `xxxQueryFor` 按 Scope 注入。
//
// 用反射钉住"filter 上没有中心/行级维度字段"：加回去会让"handler 传 Doms"
// 重新成为可能，而那种越权不会有编译错误、也只会表现为"列表多几行"。
func TestP1FiltersCarryNoScopeDimension(t *testing.T) {
	filters := []any{
		SparePartFilter{}, StockLocationFilter{}, StockLevelFilter{},
		ReplenishmentFilter{}, MovementFilter{}, StocktakeFilter{},
		StocktakeSummaryFilter{}, InspectionPlanFilter{}, InspectionRunFilter{},
	}
	for _, f := range filters {
		rt := reflect.TypeOf(f)
		for i := 0; i < rt.NumField(); i++ {
			name := rt.Field(i).Name
			lower := strings.ToLower(name)
			if strings.Contains(lower, "dom") || strings.Contains(lower, "field") ||
				strings.HasPrefix(lower, "assignee") {
				t.Errorf("%s.%s：filter 不许带中心/行级维度 —— "+
					"handler 只能传调用方意图，Doms / FieldUserID 由 xxxQueryFor(sc,…) 注入",
					rt.Name(), name)
			}
		}
	}
}

// 收尾（QA 建议，2026-12-14）：巡检 run 的**两条写入口**也要有中心守卫。
//
// 读面（InspectionReport）与建面（CreateInspectionRun）在 P1-3 就判了 plan.Dom，
// 但合并与转单这两条写入口漏了 —— 于是 B 中心的人拿 A 中心 run 的 id 能改结论、
// 能派单，而同一份数据读却是 403。这就是"读 403、写 200"的不对称。
//
// 顺序：中心 → 行级（设计 §十 16：先判"这个对象是不是你的"，再判"你这个动作
// 合不合规"），所以断言不仅要求被拒，还要求 deny_code 是 out_of_center。

func TestP1MergeInspectionRunCrossCentreIsOutOfCenter(t *testing.T) {
	ctx := context.Background()
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true)})
	// 夹具：这份计划属于 B 中心（P1-3 起计划必有 dom）。
	h.plan.Dom = "dom-b"
	in := &InspectionMergeInput{Results: []CheckResult{{Code: "cam_online", State: mechops.InspectionResultOK}}}

	// ① 跨中心：A 中心的人合并 B 中心计划的 run → 403 out_of_center。
	scA := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom-a"}}
	_, err := h.svc.MergeInspectionRunResults(ctx, scA, 9, in)
	if err == nil {
		t.Fatal("跨中心合并必须被拒（读面 403、写面 200 是最糟的不对称）")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
	// 被拒的请求不能改库里的东西。
	if got := h.insp.runs[9]; got != nil && got.State != mechops.InspectionRunning {
		t.Fatalf("被拒的合并改动了 run：state=%q", got.State)
	}

	// ② 正对照：B 中心的人合并它 → 200（防"一刀切 403"的假绿）。
	scB := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom-b"}}
	out, err := h.svc.MergeInspectionRunResults(ctx, scB, 9, in)
	if err != nil {
		t.Fatalf("同中心合并应成功: %v", err)
	}
	if len(out.AppliedCodes) != 1 {
		t.Fatalf("applied = %v, want [cam_online]", out.AppliedCodes)
	}
}

func TestP1CreateOrderFromInspectionRunCrossCentreIsOutOfCenter(t *testing.T) {
	ctx := context.Background()
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))
	// 夹具：计划与锚点设备同中心（设备夹具是 dom:1，见 newInspectOrderHarness）。
	h.insp.plans[1].Dom = "dom:1"

	// ① 跨中心：外中心的人拿这条 run 转单 → 403 out_of_center。
	scA := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:2"}}
	_, _, err := h.svc.CreateOrderFromInspectionRun(ctx, scA, 9, &InspectionOrderInput{ResourceID: h.resource.ID})
	if err == nil {
		t.Fatal("跨中心转单必须被拒")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
	if len(h.orders.orders) != 0 {
		t.Fatalf("被拒的转单建出了 %d 张单", len(h.orders.orders))
	}

	// ② 正对照：本中心的人转单 → 建出单。
	scB := Scope{UserID: 8, Role: RoleSection, Domains: []string{"dom:1"}}
	order, replayed, err := h.svc.CreateOrderFromInspectionRun(ctx, scB, 9, &InspectionOrderInput{ResourceID: h.resource.ID})
	if err != nil {
		t.Fatalf("同中心转单应成功: %v", err)
	}
	if order == nil || replayed {
		t.Fatalf("order=%v replayed=%v, want 新建的一张单", order, replayed)
	}
}
