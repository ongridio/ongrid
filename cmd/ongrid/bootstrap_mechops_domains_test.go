package main

// ---------------------------------------------------------------------------
// O-14 的 adapter 半边：`iamDomainAdapter.Domains()` 从桩改成读 IAM 组织表
//
// 四条断言（docs/15 §1.4）：
//
//	① 3 个 org（id 10/2/1）→ ["dom:1","dom:2","dom:10"]（**数值序**，不是字符串序）
//	② orgLister 返回 error → Domains() 把那个 error 原样透传（**不吞**）
//	③ orgs == nil（未装配）→ nil, nil（不 panic）
//	④ 空表 → nil, nil（PermissionsMe 的 len(all)>0 兜住，不污染 doms）
//
// 只在本机跑不了（cmd/ongrid 含 onnxruntime 的 cgo）：47 上 `go test ./cmd/ongrid/`。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"reflect"
	"testing"

	iambizorg "github.com/ongridio/ongrid/internal/iam/biz/org"
	iammodel "github.com/ongridio/ongrid/internal/iam/model"
)

// fakeOrgLister 是 orgLister 的替身：一个可注入的 org 列表 + error。
type fakeOrgLister struct {
	orgs  []*iammodel.Org
	err   error
	calls int
	// lastCtxDone 记录传入的 ctx 是否有 deadline（证明 Domains() 自带时间预算）。
	hadDeadline bool
}

func (f *fakeOrgLister) List(ctx context.Context) ([]*iammodel.Org, error) {
	f.calls++
	if dl, ok := ctx.Deadline(); ok && !dl.IsZero() {
		f.hadDeadline = true
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.orgs, nil
}

// TestIAMDomainAdapterDomainsSortedNumerically（①）。
func TestIAMDomainAdapterDomainsSortedNumerically(t *testing.T) {
	lister := &fakeOrgLister{orgs: []*iammodel.Org{
		{ID: 10, Name: "路段十"},
		{ID: 2, Name: "路段二"},
		{ID: 1, Name: "默认组织"},
	}}
	a := &iamDomainAdapter{orgs: lister}
	got, err := a.Domains()
	if err != nil {
		t.Fatalf("Domains: %v", err)
	}
	want := []string{"dom:1", "dom:2", "dom:10"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Domains() = %v, want %v（必须按 org id **数值**升序：字符串序会把 dom:10 排到 dom:2 前）",
			got, want)
	}
	if lister.calls != 1 {
		t.Errorf("List 被调 %d 次, want 1", lister.calls)
	}
	// 端口不带 ctx，所以 adapter 必须自带时间预算（否则一次慢查询会拖住页面加载）。
	if !lister.hadDeadline {
		t.Error("orgs.List 的 ctx 没有 deadline：Domains() 必须自带 iamDomainListTimeout 预算")
	}
}

// TestIAMDomainAdapterDomainsPropagatesError（②）。
func TestIAMDomainAdapterDomainsPropagatesError(t *testing.T) {
	boom := errors.New("iam: orgs table is gone")
	a := &iamDomainAdapter{orgs: &fakeOrgLister{err: boom}}
	got, err := a.Domains()
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want 原样透传 %v（把 IAM 故障伪装成「你没有中心」是最坏的假象）", err, boom)
	}
	if got != nil {
		t.Errorf("出错时返回 %v, want nil", got)
	}
}

// TestIAMDomainAdapterDomainsNilSafe（③）。
func TestIAMDomainAdapterDomainsNilSafe(t *testing.T) {
	// orgs 未装配（bootstrap 里 iam.orgSvc 为 nil 时就是这样）。
	a := &iamDomainAdapter{}
	got, err := a.Domains()
	if err != nil || got != nil {
		t.Errorf("未装配 ⇒ (%v, %v), want (nil, nil)", got, err)
	}
	// 连 adapter 本身是 nil 也不能 panic（调用面来自端口，宿主可能没接线）。
	var nilAdapter *iamDomainAdapter
	got, err = nilAdapter.Domains()
	if err != nil || got != nil {
		t.Errorf("nil adapter ⇒ (%v, %v), want (nil, nil)", got, err)
	}
}

// TestIAMDomainAdapterDomainsEmptyTable（④）。
func TestIAMDomainAdapterDomainsEmptyTable(t *testing.T) {
	a := &iamDomainAdapter{orgs: &fakeOrgLister{orgs: nil}}
	got, err := a.Domains()
	if err != nil {
		t.Fatalf("Domains: %v", err)
	}
	if got != nil {
		t.Errorf("空表 ⇒ %v, want nil（空切片不能把 sc.Domains 覆盖成空）", got)
	}
}

// fakeDomainEnf 是 iamAuthzEnforcer 的空实现（这个文件只测 Domains()，
// 其余四个方法的存在只为让构造器愿意返回对象）。
type fakeDomainEnf struct{}

func (fakeDomainEnf) Allow(context.Context, uint64, uint64, string, string) bool { return false }

func (fakeDomainEnf) UserOrgs(context.Context, uint64) ([]uint64, error) { return nil, nil }

func (fakeDomainEnf) MechopsRolesOf(context.Context, uint64) (map[string]string, error) {
	return nil, nil
}

func (fakeDomainEnf) MechopsGrantsOf(context.Context, string) (map[string]struct{}, error) {
	return nil, nil
}

// TestNewIAMDomainAdapterWiresOrgSvc 确认装配：iam.orgSvc 被注进来（O-14 的根因
// 就是那个字段不存在 —— orgSvc 是 bootstrapIAM 的局部变量、带不出来，于是
// adapter 只能给一个 return nil, nil 的桩）。
func TestNewIAMDomainAdapterWiresOrgSvc(t *testing.T) {
	// 没有 authzEnforcer 时构造器返回 nil（装配不完整的显式失败，不是半个对象）。
	if a := newIAMDomainAdapter(&iamModule{orgSvc: &iambizorg.Service{}}); a != nil {
		t.Errorf("authzEnf 为 nil 时 newIAMDomainAdapter = %v, want nil", a)
	}
	if a := newIAMDomainAdapter(nil); a != nil {
		t.Errorf("iam == nil 时 newIAMDomainAdapter = %v, want nil", a)
	}
	a := newIAMDomainAdapter(&iamModule{authzEnf: fakeDomainEnf{}, orgSvc: &iambizorg.Service{}})
	if a == nil {
		t.Fatal("newIAMDomainAdapter 返回 nil（authzEnf 与 orgSvc 都在）")
	}
	if a.orgs == nil {
		t.Error("orgSvc 没有被注入 adapter：Domains() 会退回桩行为，超管 doms 恒为 null（O-14 复发）")
	}
	// orgSvc 为 nil 时不能把 (*Service)(nil) 装进接口（否则 a.orgs != nil 却一调就 panic）。
	bare := newIAMDomainAdapter(&iamModule{authzEnf: fakeDomainEnf{}})
	if bare == nil {
		t.Fatal("orgSvc 缺失时 newIAMDomainAdapter 不该返回 nil（authzEnf 还在）")
	}
	if bare.orgs != nil {
		t.Error("orgSvc 为 nil 时 a.orgs 必须保持 nil（typed-nil 接口会 panic）")
	}
	if got, err := bare.Domains(); err != nil || got != nil {
		t.Errorf("未装配 ⇒ (%v, %v), want (nil, nil)", got, err)
	}
}
