package mechops

// ---------------------------------------------------------------------------
// T-51 P1 独立验证（QA）—— 分层边界、写侧 dom 规则、F 的中心 ∩ 扫码
//
// 与工程师的 p1_* 用例**不共享替身**：自己的 fake（qaFieldRepo）、自己的
// 中心码（`dom:qa-*`）、自己的断言路径。
//
//	① 两层分离是**类型**约束：Filter 结构体里没有任何中心字段（反射验，不靠人看）
//	② xxxQueryFor 真的把中心注进去了（三态都验：受限 / 超管 / 零中心）
//	③ resolveWriteDom 的 400 / 派生 / 403 三条规则
//	④ requireResourceVisible 的判定顺序：out_of_center 优先于 out_of_scan_scope
//	⑤ 单行判定下推的第三个参数就是授权中心集合（doms=nil 表示不限）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaScope 造一个"per-中心角色"的 Scope（不依赖单值回落）。
func qaP1Scope(userID uint64, doms []string, roles map[string]string) Scope {
	return Scope{UserID: userID, Domains: doms, MechopsRoles: roles}
}

// ---------------------------------------------------------------------------
// ① 两层分离：Filter 结构体不能携带中心（否则 handler 层能伪造中心）
// ---------------------------------------------------------------------------

func TestQAP1FilterStructsCarryNoCentreDimension(t *testing.T) {
	filters := []any{
		SparePartFilter{}, StockLocationFilter{}, StockLevelFilter{},
		ReplenishmentFilter{}, MovementFilter{}, StocktakeFilter{},
		StocktakeSummaryFilter{}, InspectionPlanFilter{}, InspectionRunFilter{},
	}
	// 带上中心维度的字段名（大小写不敏感地扫）：这一个都不许出现在 Filter 上。
	banned := []string{"dom", "center", "centre", "fielduser", "assignee"}

	for _, f := range filters {
		rt := reflect.TypeOf(f)
		for i := 0; i < rt.NumField(); i++ {
			fld := rt.Field(i)
			// 嵌入的 Page / 时间区间等不是中心维度；逐字段名扫。
			name := strings.ToLower(fld.Name)
			for _, b := range banned {
				if strings.Contains(name, b) {
					t.Fatalf("%s.%s 看起来是中心/身份维度：handler 只能传调用方意图，"+
						"隔离维度必须由 xxxQueryFor(sc, …) 注入（设计 §十 11）", rt.Name(), fld.Name)
				}
			}
			if fld.Type == reflect.TypeOf([]string(nil)) {
				t.Fatalf("%s.%s 是 []string：Filter 上不接受字符串切片（那是 Doms 的形状）",
					rt.Name(), fld.Name)
			}
		}
	}
}

// ① 反面：存储查询结构体**必须**有 Doms —— 否则下面的注入断言会假绿。
func TestQAP1QueryStructsDoCarryDoms(t *testing.T) {
	for _, q := range []any{
		SparePartQuery{}, LocationQuery{}, LevelQuery{}, ReplenishmentQuery{},
		MovementQuery{}, StocktakeQuery{}, StocktakeItemQuery{},
		StocktakeSummaryQuery{}, InspectionPlanQuery{}, InspectionRunQuery{},
		ForecastQuery{},
	} {
		rt := reflect.TypeOf(q)
		f, ok := rt.FieldByName("Doms")
		if !ok {
			t.Fatalf("%s 没有 Doms 字段：中心维度没有落点", rt.Name())
		}
		if f.Type != reflect.TypeOf([]string(nil)) {
			t.Fatalf("%s.Doms 类型 = %s, want []string", rt.Name(), f.Type)
		}
	}
}

// ---------------------------------------------------------------------------
// ② 注入：受限 / 超管 / 零中心 三态
// ---------------------------------------------------------------------------

func TestQAP1QueryForInjectsCentreInThreeStates(t *testing.T) {
	restricted := qaP1Scope(9, []string{"dom:qa-a", "dom:qa-b"}, nil)
	super := Scope{UserID: 1, IsSuperuser: true}
	zero := Scope{UserID: 8, Role: RoleViewer} // 非超管、零中心

	type injector struct {
		name string
		get  func(sc Scope) []string
	}
	injectors := []injector{
		{"SparePartQueryFor", func(sc Scope) []string {
			return SparePartQueryFor(sc, SparePartFilter{}).Doms
		}},
		{"StockLocationQueryFor", func(sc Scope) []string {
			return StockLocationQueryFor(sc, StockLocationFilter{}).Doms
		}},
		{"StockLevelQueryFor", func(sc Scope) []string {
			return StockLevelQueryFor(sc, StockLevelFilter{}).Doms
		}},
		{"ReplenishmentQueryFor", func(sc Scope) []string {
			return ReplenishmentQueryFor(sc, ReplenishmentFilter{}).Doms
		}},
		{"MovementQueryFor", func(sc Scope) []string {
			return MovementQueryFor(sc, MovementFilter{}).Doms
		}},
		{"StocktakeQueryFor", func(sc Scope) []string {
			return StocktakeQueryFor(sc, StocktakeFilter{}).Doms
		}},
		{"StocktakeSummaryQueryFor", func(sc Scope) []string {
			return StocktakeSummaryQueryFor(sc, StocktakeSummaryFilter{}).Doms
		}},
		{"InspectionPlanQueryFor", func(sc Scope) []string {
			return InspectionPlanQueryFor(sc, InspectionPlanFilter{}).Doms
		}},
		{"InspectionRunQueryFor", func(sc Scope) []string {
			return InspectionRunQueryFor(sc, InspectionRunFilter{}).Doms
		}},
	}

	for _, inj := range injectors {
		// 受限：等于授权中心集合（排序后逐元素比，不看顺序）。
		got := inj.get(restricted)
		if got == nil {
			t.Fatalf("%s 对受限调用者返回 nil（= 不限中心）= 不隔离", inj.name)
		}
		want := []string{"dom:qa-a", "dom:qa-b"}
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s 注入的 Doms = %v, want %v", inj.name, got, want)
		}
		// 超管：nil = 不限中心。
		if superGot := inj.get(super); superGot != nil {
			t.Fatalf("%s 对超管返回 %v, want nil（不限中心）", inj.name, superGot)
		}
		// 零中心：**非 nil 空切片**（匹配不到任何行，fail-closed）。
		zeroGot := inj.get(zero)
		if zeroGot == nil {
			t.Fatalf("%s 对零中心调用者返回 nil（= 不限中心）：等于放行全部", inj.name)
		}
		if len(zeroGot) != 0 {
			t.Fatalf("%s 对零中心调用者返回 %v, want 空切片", inj.name, zeroGot)
		}
	}
}

// ②-b domPushdown 本身的三态 + 空串中心不是中心。
func TestQAP1DomPushdownTriState(t *testing.T) {
	if got := domPushdown(Scope{IsSuperuser: true}); got != nil {
		t.Fatalf("超管 = %v, want nil", got)
	}
	if got := domPushdown(Scope{Role: "admin"}); got != nil {
		t.Fatalf("无 Domains 的 admin = %v, want nil（AllDomains 的既有语义）", got)
	}
	got := domPushdown(qaP1Scope(3, []string{"", "dom:qa-a"}, nil))
	if len(got) != 1 || got[0] != "dom:qa-a" {
		t.Fatalf("空串中心没被剔掉：%v（`dom IN ('')` 会把未归属行放出来）", got)
	}
	got = domPushdown(qaP1Scope(3, []string{""}, nil))
	if got == nil || len(got) != 0 {
		t.Fatalf("只有空串中心 → %v, want 非 nil 空切片", got)
	}
}

// ---------------------------------------------------------------------------
// ③ resolveWriteDom：三条规则
// ---------------------------------------------------------------------------

func TestQAP1ResolveWriteDomRules(t *testing.T) {
	multi := qaP1Scope(9, []string{"dom:qa-a", "dom:qa-b"},
		map[string]string{"dom:qa-a": RoleSection, "dom:qa-b": RoleSection})
	single := qaP1Scope(9, []string{"dom:qa-a"}, map[string]string{"dom:qa-a": RoleSection})
	super := Scope{UserID: 1, IsSuperuser: true}

	// ① 多中心 + 不传 → 400（派生不出，不猜）
	if _, err := resolveWriteDom(multi, ""); err == nil {
		t.Fatal("多中心不传 dom 必须 400（不能落一条 dom='' 的资产：那对所有人都看不见）")
	} else if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want errs.ErrInvalid", err)
	}

	// ① 多中心 + 传了未授权的中心 → 403 out_of_center
	_, err := resolveWriteDom(multi, "dom:qa-x")
	if err == nil {
		t.Fatal("传未授权的中心必须拒")
	}
	var de *DenyError
	if !errors.As(err, &de) || de.Code != DenyOutOfCenter {
		t.Fatalf("err = %v, want *DenyError{out_of_center}", err)
	}

	// ② 单中心 + 不传 → 派生
	if dom, err := resolveWriteDom(single, ""); err != nil || dom != "dom:qa-a" {
		t.Fatalf("单中心不传 → (%q, %v), want (dom:qa-a, nil)", dom, err)
	}

	// ② 单中心 + 传了自己的中心 → 用传的（同一值）
	if dom, err := resolveWriteDom(single, " dom:qa-a "); err != nil || dom != "dom:qa-a" {
		t.Fatalf("带空白的 dom → (%q, %v), want 去掉空白后的 dom:qa-a", dom, err)
	}

	// ③ 超管 + 不传 → 400；超管 + 传 → 放行
	if _, err := resolveWriteDom(super, ""); err == nil {
		t.Fatal("超管不传 dom 也必须 400（他没有『唯一中心』可派生）")
	}
	if dom, err := resolveWriteDom(super, "dom:qa-x"); err != nil || dom != "dom:qa-x" {
		t.Fatalf("超管显式传中心 → (%q, %v), want 放行", dom, err)
	}
}

// ③-b 单中心派生只认"非超管且恰好一个中心"。
func TestQAP1SingleCentreDerivation(t *testing.T) {
	if got := singleCentre(Scope{IsSuperuser: true, Domains: []string{"dom:qa-a"}}); got != "" {
		t.Fatalf("超管 singleCentre = %q, want 空（超管不能靠 Domains 猜一个中心）", got)
	}
	if got := singleCentre(qaP1Scope(1, []string{"dom:qa-a", "dom:qa-b"}, nil)); got != "" {
		t.Fatalf("多中心 singleCentre = %q, want 空", got)
	}
	if got := singleCentre(qaP1Scope(1, []string{"dom:qa-a"}, nil)); got != "dom:qa-a" {
		t.Fatalf("单中心 singleCentre = %q, want dom:qa-a", got)
	}
}

// ---------------------------------------------------------------------------
// ④ requireResourceVisible：中心级优先于行级
// ---------------------------------------------------------------------------

// qaFieldRepo 是 FieldVisibilityRepo 的最小替身。它**记录**收到的 doms，
// 并按"我扫过的 + doms 内"回答（与 store 的同名实现同语义，但不调用它）。
type qaFieldRepo struct {
	ResourceRepo
	StatusRepo

	rows      map[uint64]*mechops.Resource
	lastDoms  []string
	called    int
	scannedBy string
}

func (f *qaFieldRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.rows[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource %d", errs.ErrNotFound, id)
}

func (f *qaFieldRepo) GetCurrent(context.Context, uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

func (f *qaFieldRepo) FieldVisibleResourceID(_ context.Context, resourceID uint64, userID string, doms []string) (bool, error) {
	f.called++
	f.lastDoms = doms
	r, ok := f.rows[resourceID]
	if !ok || userID == "" {
		return false, nil
	}
	if doms != nil {
		hit := false
		for _, d := range doms {
			if d == r.Dom {
				hit = true
			}
		}
		if !hit {
			return false, nil
		}
	}
	return r.LastScannedBy == userID, nil
}

func qaFieldSvc(rows ...*mechops.Resource) (*Service, *qaFieldRepo) {
	repo := &qaFieldRepo{rows: map[uint64]*mechops.Resource{}}
	for _, r := range rows {
		repo.rows[r.ID] = r
	}
	return New(Options{Config: Config{Enabled: true}, Resources: repo, Status: repo}), repo
}

func qaDenyCode(t *testing.T, err error) DenyCode {
	t.Helper()
	var de *DenyError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v（%T），want *DenyError", err, err)
	}
	return de.Code
}

func TestQAP1ResourceVisibleCentreBeatsScanScope(t *testing.T) {
	ctx := context.Background()
	// 设备在 dom:qa-b；现场用户 42 在 dom:qa-b 扫过它，但只被授权 dom:qa-a。
	resB := &mechops.Resource{ID: 9001, ResourceCode: "QA-B", Dom: "dom:qa-b", LastScannedBy: "42"}
	svc, repo := qaFieldSvc(resB)

	sc := qaP1Scope(42, []string{"dom:qa-a"}, map[string]string{"dom:qa-a": RoleField})

	err := svc.requireResourceVisible(ctx, sc, resB, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("跨中心设备必须被拒")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center（不是 out_of_scan_scope）", code)
	}
	if repo.called != 0 {
		t.Fatalf("中心级就拒了，不该再往 store 问一次行级（called=%d）", repo.called)
	}
}

func TestQAP1ResourceVisibleSameCentreUnscannedIsScanScope(t *testing.T) {
	ctx := context.Background()
	// 同一个中心，但不是我扫的 → 行级判据落 out_of_scan_scope。
	resA := &mechops.Resource{ID: 9002, ResourceCode: "QA-A", Dom: "dom:qa-a", LastScannedBy: "99"}
	svc, repo := qaFieldSvc(resA)

	sc := qaP1Scope(42, []string{"dom:qa-a"}, map[string]string{"dom:qa-a": RoleField})
	err := svc.requireResourceVisible(ctx, sc, resA, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("同中心未扫过的设备必须被拒")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfScanScope {
		t.Fatalf("deny_code = %q, want out_of_scan_scope", code)
	}
	// 单行判定必须拿到**授权中心集合**（doms != nil 且等于 Domains）。
	if repo.called != 1 {
		t.Fatalf("行级判定的调用次数 = %d, want 1", repo.called)
	}
	if !reflect.DeepEqual(repo.lastDoms, []string{"dom:qa-a"}) {
		t.Fatalf("FieldVisibleResourceID 收到的 doms = %v, want [dom:qa-a]", repo.lastDoms)
	}
}

// ④ 混合角色（A 中心 S + B 中心 F）两方向：列表谓词与单行谓词一致。
func TestQAP1MixedRoleBothDirections(t *testing.T) {
	ctx := context.Background()
	aOther := &mechops.Resource{ID: 9101, ResourceCode: "QA-A-OTHER", Dom: "dom:qa-a", LastScannedBy: "99"}
	bMine := &mechops.Resource{ID: 9102, ResourceCode: "QA-B-MINE", Dom: "dom:qa-b", LastScannedBy: "42"}
	bOther := &mechops.Resource{ID: 9103, ResourceCode: "QA-B-OTHER", Dom: "dom:qa-b", LastScannedBy: "99"}
	cScanned := &mechops.Resource{ID: 9104, ResourceCode: "QA-C-SCANNED", Dom: "dom:qa-c", LastScannedBy: "42"}
	svc, _ := qaFieldSvc(aOther, bMine, bOther, cScanned)

	sc := qaP1Scope(42, []string{"dom:qa-a", "dom:qa-b"},
		map[string]string{"dom:qa-a": RoleSection, "dom:qa-b": RoleField})

	// A 中心（我是 S）：别人的设备也能看。
	if err := svc.requireResourceVisible(ctx, sc, aOther, ActionResourceDetailRead); err != nil {
		t.Fatalf("A 中心（S）该放行: %v", err)
	}
	// B 中心（我是 F）：我扫过的能看，别人的 403 out_of_scan_scope。
	if err := svc.requireResourceVisible(ctx, sc, bMine, ActionResourceDetailRead); err != nil {
		t.Fatalf("B 中心我扫过的该放行: %v", err)
	}
	err := svc.requireResourceVisible(ctx, sc, bOther, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("B 中心别人扫的设备必须被拒")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfScanScope {
		t.Fatalf("B 中心 deny_code = %q, want out_of_scan_scope", code)
	}
	// C 中心（不在授权范围）：即使我扫过也必须 out_of_center。
	err = svc.requireResourceVisible(ctx, sc, cScanned, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("C 中心（未授权）的设备必须被拒")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("C 中心 deny_code = %q, want out_of_center", code)
	}
}

// ④ 超管 + F：中心维度回落（doms=nil），不被 dom 谓词误伤（设计 §十 9.3）。
func TestQAP1SuperuserFieldFallsBackToNoCentreLimit(t *testing.T) {
	ctx := context.Background()
	resC := &mechops.Resource{ID: 9201, ResourceCode: "QA-C", Dom: "dom:qa-c", LastScannedBy: "42"}
	svc, repo := qaFieldSvc(resC)

	sc := Scope{UserID: 42, IsSuperuser: true, Role: RoleField}
	if err := svc.requireResourceVisible(ctx, sc, resC, ActionResourceDetailRead); err != nil {
		t.Fatalf("超管 + F 必须放行（回落）: %v", err)
	}
	if repo.lastDoms != nil {
		t.Fatalf("超管下推的 doms = %v, want nil（不限中心）", repo.lastDoms)
	}
}

// ④ 未归属设备（dom=''）：受限调用者必须 out_of_center；超管放行。
//
// 这一条的方向是 **v2**（QA 的 F-1 上报 → 主理人裁定方案 ②，2026-12-14 修）。
// v1 断言的是"超管也必须被拒"，那是把 D-6 的适用范围读宽了：
//
//	D-6 原文（设计 §十四）=「P1 巡检 dom 列的存量数据 … `dom=''` 视为未归属而
//	不是全局可见」，落点是 **P1 新增的两列**（`mechops_stock_locations.dom` /
//	`mechops_inspection_plans.dom`，代码在 requireCentreVisible / applyDomColumn，
//	那些断言在 store 包里一字未动）。`mechops_resources.dom` 是**既有的 NOT NULL
//	无 default 列**，不存在"灰度期老行全是空串"那种形态。
//
// 更要紧的是**两侧必须一致**：超管的 `ListResources(ResourceQuery{})` 根本不下推
// dom 谓词（AllDomains → 无 dom 条件），所以 `dom=''` 的设备对超管**在列表里看得
// 见**。详情再判 403 就是 rowlevel.go 自己开头警告过的那个矛盾（"列表看得到、
// 详情 403"）—— F-1 报的正是它。所以：超管放行、受限调用者 403。
func TestQAP1UnassignedResourceIsOutOfCenterForRestrictedCallers(t *testing.T) {
	ctx := context.Background()
	resNil := &mechops.Resource{ID: 9301, ResourceCode: "QA-NIL", Dom: "", LastScannedBy: "42"}
	svc, _ := qaFieldSvc(resNil)

	// 受限调用者：`domAllowed(sc, "")` 恒 false（Domains 里永远没有空串，见
	// domPushdown）→ fail-closed，落 out_of_center（不是 out_of_scan_scope）。
	restricted := Scope{UserID: 7, Role: RoleSection, Domains: []string{"dom:qa-a"}}
	err := svc.requireResourceVisible(ctx, restricted, resNil, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("dom='' 的设备对受限调用者必须被拒（fail-closed）")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}

	// 超管：列表里能看见它 ⇒ 详情也必须能打开（F-1 的裁定）。
	if err := svc.requireResourceVisible(ctx,
		Scope{UserID: 1, IsSuperuser: true}, resNil, ActionResourceDetailRead); err != nil {
		t.Fatalf("超管应放行（否则就是「列表看得到、详情 403」）: %v", err)
	}
}

// ⑤（收尾轮）巡检转单的中心判据取自 **run 的 plan**，不是锚点设备。
//
// 为什么要有这条：工程师为这条新守卫写的用例把调用方设成 dom:2、设备设成
// dom:1 —— 那种形态下**既有的** `requireDomain(sc, res.Dom)` 本来就会给
// out_of_center，所以把新守卫整个关掉那条例句仍然绿（我用变异验过：`false &&`
// 关掉后 `TestP1CreateOrderFromInspectionRunCrossCentreIsOutOfCenter` 仍 PASS）。
// 能分辨"守卫在不在"的形态是：
//
//	调用方中心 == 锚点设备的中心（旧守卫放行）
//	调用方中心 != run 所属计划的中心（新守卫必须拦）
//
// 少了这条，这个守卫就处在"没有用例能证明它在工作"的状态。
func TestQAP1InspectionOrderCentreIsJudgedByTheRunPlan(t *testing.T) {
	ctx := context.Background()
	h := newInspectOrderHarness(t, sampleRun(mechops.InspectionAbnormal, failedResults()...))
	// 锚点设备仍在 dom:1（夹具），把**计划**搬到 dom:2：于是调用方（只授
	// dom:1）与设备同中心、与 run 不同中心。
	h.insp.plans[1].Dom = "dom:2"

	sc := qaP1Scope(7, []string{"dom:1"}, nil)
	_, _, err := h.svc.CreateOrderFromInspectionRun(ctx, sc, 9,
		&InspectionOrderInput{ResourceID: h.resource.ID})
	if err == nil {
		t.Fatal("run 属于别的中心时必须被拒（否则是「读 403、写 200」的不对称）")
	}
	if code := qaDenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
	if len(h.orders.orders) != 0 {
		t.Fatalf("被拒的转单建出了 %d 张单", len(h.orders.orders))
	}

	// 正对照：把计划搬回调用方的中心 → 同一份入参必须建得出单（防"一刀切 403"）。
	h.insp.plans[1].Dom = "dom:1"
	if order, _, err := h.svc.CreateOrderFromInspectionRun(ctx, sc, 9,
		&InspectionOrderInput{ResourceID: h.resource.ID}); err != nil || order == nil {
		t.Fatalf("同中心的转单应成功：order=%v err=%v", order, err)
	}
}
