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
	// 非 F 的 scope 直接拒：接线错误不该退化成"无隔离地读设备"。
	if _, err := svc.BindH5Device(ctx, Scope{UserID: 42, Role: RoleOperator}, "CAM-MINE"); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("operator 调用 H5 返回 %v, want forbidden", err)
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
	if sc.Role != RoleField || !sc.FieldOnly() || sc.UserID != 7 {
		t.Fatalf("scope = %+v, want F role + FieldOnly", sc)
	}
}
