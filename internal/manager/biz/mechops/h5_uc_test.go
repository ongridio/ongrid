package mechops

// ---------------------------------------------------------------------------
// T-24：设备绑定的 403 device_unbound 与 H5 会话的失败分流。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestBindH5DeviceRejectsUnbound(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	visible := res.add(&mechops.Resource{ResourceCode: "CAM-MINE", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	foreign := res.add(&mechops.Resource{ResourceCode: "CAM-OTHER", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	_ = visible

	fa := newFakeFaRepo()
	collect := &tierFakeCollect{profiles: map[uint64]*mechops.CollectProfile{}}
	svc := New(Options{Resources: res, FA: fa, Collect: collect})
	// 只让 CAM-MINE 落进"我名下工单里的设备"：用扫描列模拟可见来源。
	res.byID[visible.ID].LastScannedBy = FieldUserID(Scope{UserID: 42, Role: RoleField})
	_ = foreign

	sc := Scope{UserID: 42, Role: RoleField}

	if _, err := svc.BindH5Device(ctx, sc, "CAM-MINE"); err != nil {
		t.Fatalf("可见设备被拒：%v", err)
	}
	_, err := svc.BindH5Device(ctx, sc, "CAM-OTHER")
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("别人的设备返回 %v, want conflict（403 device_unbound）", err)
	}
	// 台账里没有的 code 也是同一个 403（现场看到的应该是同一件事）。
	if _, err := svc.BindH5Device(ctx, sc, "CAM-NOT-EXIST"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("未入账设备返回 %v, want conflict", err)
	}
	// PRD-001 §2.2.3（§2.4 M8）：非 F **不再**被身份守卫拒 —— D/S/V/A 也要能扫码看
	// 设备卡（V 只看，写面由键挡住）。所以这一句从"非 F 一律 403"变成**双分支**：
	//
	//	有该设备的中心 → 读得到（走 GetResourceByCode + requireDomain，等同
	//	                  GET /scan/{code} 的读法）
	//	没有中心        → 403（res.Domain 不在 Domains 里 = out_of_center，
	//	                  不是原来的"身份不对"）
	//
	// 无中心的 scope（Domains 为空、非超管）在 domAllowed 里恒 false，所以这条
	// 断言仍然成立 —— 但它证明的已经不是"非 F 被拒"，而是"域校验照旧"。
	if _, err := svc.BindH5Device(ctx, Scope{UserID: 42, Role: RoleOperator}, "CAM-MINE"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("无中心的 operator 调用 H5 返回 %v, want forbidden（out_of_center）", err)
	}
	// 反向：给了中心的非 F 必须读得到（否则就是 §2.4 M8 只写在纸上）。
	withDom := Scope{UserID: 42, Role: RoleOperator, Domains: []string{"dom-a"}}
	if _, err := svc.BindH5Device(ctx, withDom, "CAM-MINE"); err != nil {
		t.Fatalf("有中心的 operator 读设备卡被拒：%v（§2.2.3 的双分支没生效）", err)
	}
	// 非 F 读**别人的**设备也读得到：他没有行级隔离（行级只约束 F），但他也没有
	// 写面 —— 这是 §2.4 的授权边界，不是漏洞。
	if _, err := svc.BindH5Device(ctx, withDom, "CAM-OTHER"); err != nil {
		t.Fatalf("有中心的 operator 读他人设备被拒：%v（行级隔离只约束 F）", err)
	}
	// 台账里没有的 code → 404 mechops.not_found（PC 读面的既有契约），不是 F 的
	// 409 device_unbound。
	if _, err := svc.BindH5Device(ctx, withDom, "CAM-NOT-EXIST"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("非 F 读未入账设备返回 %v, want not_found（与 GET /scan/{code} 一致）", err)
	}
}

type fakeH5Identity struct {
	id  *H5Identity
	err error
}

func (f fakeH5Identity) ExchangeCode(context.Context, string) (*H5Identity, error) {
	return f.id, f.err
}

type fakeH5Issuer struct {
	tokens   []string
	lastTTL  int
	lastUser uint64
}

func (f *fakeH5Issuer) IssueH5Token(_ context.Context, id *H5Identity, ttlSeconds int) (string, error) {
	f.tokens = append(f.tokens, "tok")
	f.lastTTL, f.lastUser = ttlSeconds, id.UserID
	return "tok", nil
}

func TestCreateH5Session(t *testing.T) {
	ctx := context.Background()
	issuer := &fakeH5Issuer{}

	t.Run("issues_an_8h_field_token", func(t *testing.T) {
		svc := New(Options{
			H5Identity: fakeH5Identity{id: &H5Identity{UserID: 42, UserName: "张三"}},
			H5Issuer:   issuer,
		})
		out, err := svc.CreateH5Session(ctx, "code-1")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if out.Token == "" || out.Identity.UserID != 42 {
			t.Fatalf("session = %+v", out)
		}
		if issuer.lastTTL != 8*60*60 {
			t.Fatalf("TTL = %d, want 8 小时（一个班次）", issuer.lastTTL)
		}
		if issuer.lastUser != 42 {
			t.Fatalf("签发的 user = %d, want 42", issuer.lastUser)
		}
	})

	t.Run("identity_failure_propagates", func(t *testing.T) {
		svc := New(Options{
			H5Identity: fakeH5Identity{err: errs.ErrUnauthorized},
			H5Issuer:   issuer,
		})
		if _, err := svc.CreateH5Session(ctx, "bad"); !errors.Is(err, errs.ErrUnauthorized) {
			t.Fatalf("err = %v, want errs.ErrUnauthorized", err)
		}
	})

	t.Run("not_wired", func(t *testing.T) {
		if _, err := New(Options{}).CreateH5Session(ctx, "c"); !errors.Is(err, errs.ErrNotWiredYet) {
			t.Fatalf("err = %v, want ErrNotWiredYet", err)
		}
	})
}

func TestFieldScopeForIsAlwaysFieldRole(t *testing.T) {
	sc := FieldScopeFor(&H5Identity{UserID: 7, UserName: "李四"})
	if sc.Role != RoleField || sc.UserID != 7 {
		t.Fatalf("scope = %+v, want F role + user 7", sc)
	}
	// T-51：H5 的 Scope 刻意不填 MechopsRoles，所以两个判据都走**单值回落**。
	// 断言两条都成立，是因为它们服务两件不同的事：IsFieldScope 是身份守卫，
	// fieldDoms().all 是行级谓词的"不需要 dom 谓词"标记。少一条就有一半失效。
	if !sc.IsFieldScope() {
		t.Fatalf("scope = %+v, want IsFieldScope()（单值回落）", sc)
	}
	if doms, all := sc.fieldDoms(); !all || len(doms) != 0 {
		t.Fatalf("fieldDoms() = (%v,%v), want ([],true)（单值回落）", doms, all)
	}
	if len(sc.MechopsRoles) != 0 {
		t.Fatalf("H5 scope 不该带 MechopsRoles，got %v", sc.MechopsRoles)
	}
}

// T-25 的写侧：设备卡打开成功之后必须把扫码人与时间写回去。
//
// 在此之前 last_scanned_by 只有读谓词（T-56 的 field_scope）而没有任何写入口 ——
// 读的那一半永远匹配不到，F 只能靠工单看到设备。这类"只做了一半的链路"测试
// 全绿也说明不了任何事，所以这里直接断言列被写出来了。
func TestBindH5DeviceWritesScanTrace(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	mine := res.add(&mechops.Resource{ResourceCode: "CAM-MINE", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	svc := New(Options{Resources: res, FA: newFakeFaRepo(), Collect: &tierFakeCollect{profiles: map[uint64]*mechops.CollectProfile{}}})
	sc := Scope{UserID: 42, Role: RoleField}

	// 此前扫过（所以可见），但时间戳还是空的 —— 用来证明这次扫码真的写了。
	res.byID[mine.ID].LastScannedBy = FieldUserID(sc)

	if _, err := svc.BindH5Device(ctx, sc, "CAM-MINE"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	got := res.byID[mine.ID]
	if got.LastScannedBy != FieldUserID(sc) {
		t.Fatalf("last_scanned_by = %q, want %q", got.LastScannedBy, FieldUserID(sc))
	}
	if got.LastScannedAt == nil || got.LastScannedAt.IsZero() {
		t.Fatalf("扫码通过后 last_scanned_at 仍为空：写侧没接上")
	}
}

// 被拒的扫码不能留痕：留痕本身就是可见性来源，403 还写等于把拒绝变成了授权。
func TestBindH5DeviceDoesNotTouchOnRejection(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	foreign := res.add(&mechops.Resource{ResourceCode: "CAM-OTHER", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	svc := New(Options{Resources: res, FA: newFakeFaRepo(), Collect: &tierFakeCollect{profiles: map[uint64]*mechops.CollectProfile{}}})
	sc := Scope{UserID: 42, Role: RoleField}

	if _, err := svc.BindH5Device(ctx, sc, "CAM-OTHER"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want conflict", err)
	}
	got := res.byID[foreign.ID]
	if got.LastScannedBy != "" || got.LastScannedAt != nil {
		t.Fatalf("被拒的扫码写入了留痕：by=%q at=%v", got.LastScannedBy, got.LastScannedAt)
	}
}
