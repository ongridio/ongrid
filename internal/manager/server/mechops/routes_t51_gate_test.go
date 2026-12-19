package mechops

// ---------------------------------------------------------------------------
// T51-08：键面 × 路由表 × 菜单 的三向对测
//
// 这里的三条断言都必须看到**真实路由表**，所以它们住在 server 包：`h.r` 是
// 路由表的唯一入口，注册期把每个守卫键记进 RouteKeys()，本包可以当场调
// Register/RegisterH5 拿到那份集合再注入 mechopsperm。
//
// 为什么不写在 biz 包：biz 不能 import server（依赖方向），而"把路由表抄成
// 一份常量"是第三份定义 —— 那正是 T-51 要消灭的东西。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// injectRouteTable walks the real route table and hands the guard keys to
// mechopsperm. It is the test-side twin of cmd/ongrid's assembly step
// (bootstrap_mechops.go), and it must stay the twin: if the adapter stops
// recording keys, these assertions must go red rather than silently pass.
func injectRouteTable(t *testing.T) []string {
	t.Helper()
	h := New(nil) // 注册期不碰 svc：guard 只做闭包包装，nil 是安全的
	r := chi.NewRouter()
	h.Register(r)
	h.RegisterH5(r)
	keys := RouteKeys()
	// SetRouteKeys 是覆盖写，重复注入是幂等的；这里不做 cleanup 是因为
	// 本包内只有这三条断言读这份集合，而"注入一次、三条共用"比"每条各注入
	// 一份、还各自清一次"更难写出假绿。
	mechopsperm.SetRouteKeys(keys)
	return keys
}

// TestRouteKeysInjectedAndSettled 是 §3.3.1 ③ + T51-07 的验收：
//
//	① 注入不能是空集（空集会让人把断言写成"永远绿"）；
//	② 覆盖的键数 == 45 键面 − 2 欠账 == 43（写死这个数**不**是重复定义：
//	   它同时钉住键面 45 与欠账 2，任何一个漂了都会红）。
//
// T-52 把欠账从 5 降到 4（settings:write 落了端点）；T-44/T-45 再把它从 4 降到
// 2：`mechops:knowledge:list` 与 `mechops:knowledge:write` 落了 12 条知识路由，
// 因此它们既不在 PendingEndpoints 里，也必须出现在 RouteKeys 里。
func TestRouteKeysInjectedAndSettled(t *testing.T) {
	injectRouteTable(t)

	got := mechopsperm.RouteKeySet()
	if len(got) == 0 {
		t.Fatal("RouteKeys 未注入：装配期/测试必须调 mechopsperm.SetRouteKeys，否则本条断言是空转")
	}
	// 45 − 2：45 个键里有 2 个的端点由后续任务/二期交付（D-2 记账），其余 43 个
	// 必须各有一条路由在用。少一个 = 有人删了守卫或改了键名（那个端点从此
	// 对所有人 403），多一个 = 键面漏登记。
	if want := mechopsperm.KeyCount - len(mechopsperm.PendingEndpoints); len(got) != want {
		t.Fatalf("RouteKeys 覆盖 %d 个键, want %d（45 − %d 欠账）",
			len(got), want, len(mechopsperm.PendingEndpoints))
	}
	// 再独立钉一次字面量：KeyCount 与 PendingEndpoints 一起被人改动时，
	// 上面那条仍然自洽，这一条不会。T-51 的验收原文是「45 − 5 = 40」，
	// T-52 结算一条欠账后是「45 − 4 = 41」，T-44/T-45 再结算两条后是
	// 「45 − 2 = 43」，T-49/T-50 结算 performance:list 后是「45 − 1 = 44」，
	// PRD-001 §2.3.2 删掉 `POST /orders/{id}/actions` 后 orders:action 进欠账表，
	// 于是回到「45 − 2 = 43」（RouteKeys 只看守卫键集合，6 条新 H5 路由零新键）。
	if len(got) != 43 {
		t.Fatalf("RouteKeys 覆盖 %d 个键, want the frozen 43", len(got))
	}
}

// TestPendingEndpointsAreHonest 是 §3.3.1 ①：欠账账目与实际路由必须**双向为空**。
//
//	Keys − RouteKeys − Pending ≠ ∅ → 出现了"借键"（有键、没路由、也没记账）
//	RouteKeys ∩ Pending ≠ ∅       → owner 任务已交付却没划账
func TestPendingEndpointsAreHonest(t *testing.T) {
	injectRouteTable(t)

	routeKeys := mechopsperm.RouteKeySet()
	if len(routeKeys) == 0 {
		t.Fatal("RouteKeys 未注入（空集会按「每个键都缺路由」报错，但先在这里说清楚）")
	}
	set := mechopsperm.KeySet()
	pending := make(map[string]string, len(mechopsperm.PendingEndpoints))
	for key, owner := range mechopsperm.PendingEndpoints {
		if _, ok := set[key]; !ok {
			t.Errorf("PendingEndpoints 里的键 %q 不在 %d 键闭集内", key, mechopsperm.KeyCount)
		}
		if owner == "" {
			t.Errorf("PendingEndpoints[%q] 没有 owner 任务号：欠账必须记名", key)
		}
		pending[key] = owner
	}
	if len(mechopsperm.PendingEndpoints) != mechopsperm.PendingEndpointsMax {
		t.Fatalf("欠账数 = %d, want %d（D-2 拍板值）",
			len(mechopsperm.PendingEndpoints), mechopsperm.PendingEndpointsMax)
	}

	for _, key := range mechopsperm.Keys {
		_, hasRoute := routeKeys[key]
		owner, isPending := pending[key]
		switch {
		case !hasRoute && !isPending:
			t.Errorf("键 %q 既无路由也未登记欠账（这就是借键）", key)
		case hasRoute && isPending:
			t.Errorf("键 %q 已挂路由但仍在欠账表里（owner 任务 %q 已交付，请划账）", key, owner)
		}
	}
	// 反向：路由表里不许出现闭集外的键（拼错的键会让那条端点对所有人 403）。
	for key := range routeKeys {
		if !mechopsperm.Has(key) {
			t.Errorf("路由守卫用了闭集外的键 %q", key)
		}
	}
}

// TestRouteKeysCoverEveryMenuObjAct 是"入口可见 == 页面打得开"的路由侧一半。
//
// 菜单项的 obj_act 必须是**某个路由真的在用**的键。菜单指向一个没人挂的键
// 有两种后果，都是静默的：有该键的人点进去 403（页面没挂守卫 → 404/405），
// 没该键的人看不到入口。两种都不会在任何单点测试里红。
func TestRouteKeysCoverEveryMenuObjAct(t *testing.T) {
	injectRouteTable(t)

	svc := biz.New(biz.Options{})
	view, err := svc.PermissionsMe(context.Background(), biz.Scope{UserID: 1, IsSuperuser: true})
	if err != nil {
		t.Fatalf("permissions me: %v", err)
	}
	if len(view.Menu) == 0 {
		t.Fatal("菜单是空的：这条断言会空转")
	}
	routeKeys := mechopsperm.RouteKeySet()
	for _, item := range view.Menu {
		if _, ok := routeKeys[item.ObjAct]; !ok {
			t.Errorf("菜单 %q 的 obj_act %q 没有任何路由在用（入口可见但页面打不开）",
				item.Key, item.ObjAct)
		}
	}
}
