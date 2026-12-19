package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-03 / FR-101 的「无有效契约不得启用非 icmp 采集」门禁，在
// Options.Contracts 未装配（nil）时**必须 fail-closed**，以及同一份 Options 下
// 三个契约读取方法的「未装配」行为是否一致。
//
// 这两个性质在 S0 第一轮都没有任何用例：
//   - s0_uc_test.go 的 newS0Service 无条件装配 fakeContractRepo，所以
//     TestCreateCollectTargetWithoutContractIsRejected 只证明了「装配后门禁生效」；
//   - 未装配时 RequireActiveContract 曾返回 (nil, nil)（fail-open），
//     ListDataContracts 曾直接解引用 nil 接口（panic）。
//
// 第二轮（S0-R2）源码已改：nil 仓库 → errs.ErrNotWiredYet。本文件的断言因此
// 全部指向「必须拒绝」。
//
// fail-closed 的代价必须一起量出来：换成「必须拒绝」会把**所有**非 icmp 采集
// 都拦在「装配缺陷」上，所以同一个文件里还要证明 icmp 没有被误伤（icmp 本来就
// 不需要契约，见 collect_uc.go 的豁免注释）。只测「拒得对」不测「该放的不误
// 拦」，会把一次 fail-closed 修复变成采集功能整体不可用。
//
// 注意 `mapError`（server/mechops/routes.go）对 errs.ErrNotWiredYet 返回的是
// **501 StatusNotImplemented / mechops.not_wired**，不是 503。503 属于
// errs.ErrEdgeOffline（mechops.dependency_unavailable）。两者混用会把「网关
// 没装配」报成「Edge 掉线」，运维会去查边缘节点。这一层由
// server/mechops/s0_maperror_codes_test.go 的 TestMapErrorNotWiredIs501 钉住。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// newS0ServiceWithoutContracts 照抄 newS0Service，但故意不装配 Contracts，
// 模拟 bootstrap_mechops.go 漏传 Options.Contracts 的现场。
func newS0ServiceWithoutContracts() (*Service, *fakeResourceRepo, *fakeCollectRepo) {
	resources := newFakeResourceRepo()
	collect := newFakeCollectRepo()
	types := &fakeTypeRepo{types: map[string]*mechops.ResourceType{
		"camera": {Name: "camera", Enabled: true},
	}}
	sites := &fakeSiteRepo{sites: map[uint64]*mechops.Site{
		1: {ID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a", SiteType: mechops.SiteTypeTunnel},
	}}
	svc := New(Options{
		Resources: resources,
		Collect:   collect,
		Types:     types,
		Sites:     sites,
	})
	return svc, resources, collect
}

// TestContractGateIsFailClosedWhenContractsRepoIsNotWired 是 fail-closed 的主证据：
// Contracts 为 nil 时，一台没有契约、没有 vendor/model 的摄像机，用 SNMP profile
// 绑定采集目标必须被**拒绝**，且理由必须是 not-wired（"我查不了"）而不是
// no_contract（"确实没有契约"）—— 两者在 HTTP 层分别对应 501 与 409，
// 混用会把装配缺陷报成业务拒绝，运维会去翻契约目录而不是查 bootstrap。
func TestContractGateIsFailClosedWhenContractsRepoIsNotWired(t *testing.T) {
	svc, resources, collect := newS0ServiceWithoutContracts()

	profile := &mechops.CollectProfile{
		ID: 1, ProfileCode: "p-snmp", ResourceType: "camera", Protocol: mechops.ProtocolSNMP,
		AdapterKey: "snmp", IntervalSeconds: 60, TimeoutMS: 3000, RetryMax: 1, Enabled: true,
	}
	collect.profiles[profile.ID] = profile
	res := resources.add(&mechops.Resource{
		ResourceCode: "CAM-NOCONTRACT", Name: "无契约摄像机", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		// 故意留空 Vendor/Model：即便契约仓库装配好了，
		// EffectiveContract("camera", "", "") 也只能命中通用契约，
		// 而这里一条契约都没有。
	}, "")

	target, err := svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 9, ResourceID: &res.ID, Endpoint: "10.0.0.1",
	})
	if err == nil {
		// 门禁回归成 fail-open。这正是本用例存在的理由。
		t.Fatalf("fail-open 复发：Contracts=nil 时无契约的 SNMP 采集目标被创建（target.id=%d, "+
			"edge_id=%d, state=%q, enabled=%v）。期望返回 errs.ErrNotWiredYet。",
			target.ID, target.EdgeID, target.State, target.Enabled)
	}
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("拒绝理由不对：err = %v, want ErrNotWiredYet（fail-closed 的诚实答案）", err)
	}
	// 不得把「装配缺陷」报成「业务拒绝」：no_contract 会让 HTTP 层给 409。
	if errors.Is(err, ErrNoContract) {
		t.Fatalf("未装配仓库不应当被报成「没有契约」：err = %v", err)
	}
	// 拒绝必须是原子的：不能先落 target 行再报错。
	if len(collect.created) != 0 {
		t.Fatalf("被拒后仍落了 %d 条 target —— 拒绝不是原子的", len(collect.created))
	}
	t.Logf("fail-closed 成立：err = %v（经 mapError 即 %d mechops.not_wired）",
		err, http.StatusNotImplemented)
}

// TestFailClosedGateStillLetsICMPThrough 量 fail-closed 的代价：nil 仓库挡住
// 非 icmp 是对的，但如果连 icmp 也一起挡，那么 bootstrap 漏传一个依赖就会让
// 全部可达性探测停摆 —— 那已经从「装配缺陷」升级成「监控全瞎」。
//
// 这条断言不能省：门禁写成「Contracts==nil 一律拒绝」（不区分协议）同样能让
// 上面那条 fail-closed 用例变绿，代价是 icmp 被误伤。两条一起才钉住「拒绝的
// 范围恰好是非 icmp」。
func TestFailClosedGateStillLetsICMPThrough(t *testing.T) {
	svc, resources, collect := newS0ServiceWithoutContracts()

	profile := &mechops.CollectProfile{
		ID: 2, ProfileCode: "p-icmp", ResourceType: "camera", Protocol: mechops.ProtocolICMP,
		AdapterKey: "icmp", IntervalSeconds: 60, TimeoutMS: 3000, RetryMax: 1, Enabled: true,
	}
	collect.profiles[profile.ID] = profile
	res := resources.add(&mechops.Resource{
		ResourceCode: "CAM-ICMP", Name: "仅可达性探测", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, "")

	out, err := svc.CreateCollectTarget(context.Background(), superScope(), &mechops.CollectTarget{
		ProfileID: profile.ID, EdgeID: 9, ResourceID: &res.ID, Endpoint: "10.0.0.2",
	})
	if err != nil {
		t.Fatalf("Contracts=nil 时 icmp 采集被误伤：err = %v。"+
			"回滚了 fail-closed 的同时把「未装配」扩大到了不需要契约的协议上，"+
			"全部可达性探测会一起停摆。", err)
	}
	if out == nil || out.ID == 0 {
		t.Fatalf("icmp 采集目标未落库：%+v", out)
	}
	if len(collect.created) != 1 {
		t.Fatalf("落库条数 = %d, want 1（icmp 豁免路径不该被门禁拦下）", len(collect.created))
	}
}

// TestRequireActiveContractReturnsNotWiredWhenUnwired 把 fail-closed 收敛到最底层
// 那个函数：nil 仓库必须返回 not-wired，否则调用方无法用 err == nil 区分
// 「查到契约」和「压根没查」。
func TestRequireActiveContractReturnsNotWiredWhenUnwired(t *testing.T) {
	svc, resources, _ := newS0ServiceWithoutContracts()
	res := resources.add(&mechops.Resource{
		ResourceCode: "CAM-X", Name: "x", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, "")

	contract, err := svc.RequireActiveContract(context.Background(), res)
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want ErrNotWiredYet（fail-closed）", err)
	}
	if contract != nil {
		t.Fatalf("contract = %+v, want nil", contract)
	}
}

// TestDataContractReadPathsReturnNotWiredWhenUnwired 检查三个契约读取入口在
// 「未装配」时行为一致。第一轮 ListDataContracts 少了守卫，一个 GET 会打穿成
// nil pointer panic（HTTP 500）；同组 Get/Create 一直返回 not-wired。
func TestDataContractReadPathsReturnNotWiredWhenUnwired(t *testing.T) {
	svc, _, _ := newS0ServiceWithoutContracts()
	ctx := context.Background()

	if _, err := svc.GetDataContract(ctx, 1); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("GetDataContract err = %v, want not-wired", err)
	}
	if _, err := svc.CreateDataContract(ctx, &mechops.DataContract{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("CreateDataContract err = %v, want not-wired", err)
	}

	// 曾经 panic 的那条路径：现在必须是 error，且不得 panic。
	var recovered any
	var listErr error
	func() {
		defer func() { recovered = recover() }()
		_, _, listErr = svc.ListDataContracts(ctx, Page{Page: 1, PageSize: 20}, ContractQuery{})
	}()
	if recovered != nil {
		t.Fatalf("ListDataContracts 在 Contracts==nil 时 panic（%v）：一个 GET 不该打穿成进程级 panic/500", recovered)
	}
	if !errors.Is(listErr, errs.ErrNotWiredYet) {
		t.Fatalf("ListDataContracts err = %v, want not-wired（与 Get/Create 一致）", listErr)
	}
}
