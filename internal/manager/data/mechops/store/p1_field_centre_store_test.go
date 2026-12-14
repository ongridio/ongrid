package store

// ---------------------------------------------------------------------------
// T-51 P1-4：F 的扫码 ∩ 中心 —— **真库上**的两条谓词
//
// 用例层（biz/mechops/p1_field_centre_test.go）验的是判定顺序与 deny_code；
// 这里验的是 SQL 本身：
//
//	① FieldVisibleResourceID 把授权中心集合下推到单行判定
//	   （`last_scanned_by` 是跨中心的列 —— 只靠"我扫过"就能打开别的中心的设备卡）
//	② 混合角色的复合谓词在真数据上给出正确集合
//	   （A 中心 S：全可见；B 中心 F：只有我的；C 中心：看不见）
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// p1ResourceFixture 铺四台设备：A 中心两台、B 中心两台、C 中心一台。
func p1SeedResources(t *testing.T, repo *Repo) map[string]uint64 {
	t.Helper()
	ctx := context.Background()
	out := map[string]uint64{}
	seed := func(code, dom, scannedBy string) {
		r := &mechops.Resource{
			ResourceCode: code, Name: code, ResourceType: "camera", Status: mechops.StatusOnline,
			Dom: dom, SectionCode: "SEC-1", SiteCode: "SITE-1", LastScannedBy: scannedBy,
			LifecycleState: mechops.LifecycleInService,
		}
		if err := repo.CreateResource(ctx, r); err != nil {
			t.Fatalf("seed resource %s: %v", code, err)
		}
		out[code] = r.ID
	}
	seed("CAM-A-MINE", "dom-a", "42")
	seed("CAM-A-OTHER", "dom-a", "99")
	seed("CAM-B-MINE", "dom-b", "42")
	seed("CAM-B-OTHER", "dom-b", "99")
	seed("CAM-C-MINE", "dom-c", "42") // 我扫过，但 C 不在授权范围
	return out
}

// ① 单行判定把中心集合下推进 SQL。
func TestP1FieldVisibleResourceIDIsCentreBounded(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ids := p1SeedResources(t, repo)
	ctx := context.Background()

	// A 中心的设备：授权集含 dom-a → 我扫过 → 可见。
	ok, err := repo.FieldVisibleResourceID(ctx, ids["CAM-A-MINE"], "42", []string{"dom-a"})
	if err != nil {
		t.Fatalf("FieldVisibleResourceID: %v", err)
	}
	if !ok {
		t.Fatal("同中心、我扫过的设备应可见")
	}

	// C 中心的设备：我扫过，但不在授权集 → **不可见**（P1-4 的第一条验收）。
	ok, err = repo.FieldVisibleResourceID(ctx, ids["CAM-C-MINE"], "42", []string{"dom-a", "dom-b"})
	if err != nil {
		t.Fatalf("FieldVisibleResourceID: %v", err)
	}
	if ok {
		t.Fatal("F 在非授权中心扫过的设备不可见：中心维度没有下推到单行判定")
	}

	// 对照：doms == nil（超管 + F，AllDomains）→ 不限中心，行为与 P1 之前一致。
	ok, err = repo.FieldVisibleResourceID(ctx, ids["CAM-C-MINE"], "42", nil)
	if err != nil {
		t.Fatalf("FieldVisibleResourceID: %v", err)
	}
	if !ok {
		t.Fatal("超管 + F 的回落路径不该被中心维度限制（设计 §十 9.3）")
	}

	// 零中心（非 nil 的空切片）→ 匹配不到任何行，含"我扫过"的那台。
	ok, err = repo.FieldVisibleResourceID(ctx, ids["CAM-A-MINE"], "42", []string{})
	if err != nil {
		t.Fatalf("FieldVisibleResourceID: %v", err)
	}
	if ok {
		t.Fatal("零中心调用者在单行判定里也不该看到任何设备（fail-closed）")
	}
}

// ② 混合角色（A 中心 S + B 中心 F）在真数据上的集合。
func TestP1MixedRoleResourceListMergesPredicates(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ids := p1SeedResources(t, repo)
	ctx := context.Background()

	sc := biz.Scope{
		UserID: 42, Domains: []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": biz.RoleSection, "dom-b": biz.RoleField},
	}
	rows, total, err := repo.ListResources(ctx, biz.ResourceQueryForField(sc, biz.ResourceQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: sc.Domains,
	}))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[uint64]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	// 期望：A 中心两台（S 无行级）+ B 中心我扫过的那台 = 3。
	if total != 3 || len(rows) != 3 {
		t.Fatalf("混合角色设备列表 = %d 条（total=%d）, want 3（A 中心 2 + B 中心我的 1）", len(rows), total)
	}
	if !got[ids["CAM-A-MINE"]] || !got[ids["CAM-A-OTHER"]] || !got[ids["CAM-B-MINE"]] {
		t.Fatalf("集合不对：%v", got)
	}
	if got[ids["CAM-B-OTHER"]] {
		t.Fatal("看到了 B 中心别人扫的设备：F 的行级隔离失效")
	}
	if got[ids["CAM-C-MINE"]] {
		t.Fatal("看到了 C 中心的设备（不在授权范围，即使我扫过）")
	}
}
