package store

// P1 回归：`PATCH /fa/{id}` 的 `collect_tier_override` 不落库。
//
// 根因不在 biz（fa_uc.go:288 已经做了 NormalizeCollectTier 并写进内存里的 cur），
// 而在 store.UpdateFA 的 `Select(白名单)` —— GORM 的 Select 白名单是"只有列在这里的
// 列才会出现在 UPDATE 的 SET 里"，缺一列就是**静默丢弃**：接口 200、库里没变。
// 三档遥测的人工覆盖（FR-102 / T-15）因此完全不可用，只能改库。
//
// 这条用例同时钉住"白名单与 biz 可改字段一一对应"这件事：下面的字段列表就是
// biz/mechops/fa_uc.go 的 UpdateFA 能改的全部列（逐一核对过）。漏任何一列，
// 对应的 PATCH 字段就会变成"200 但不落库"。

import (
	"context"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestUpdateFAPersistsEveryPatchableColumn 逐列改写再读回。
func TestUpdateFAPersistsEveryPatchableColumn(t *testing.T) {
	t.Parallel()
	db, cap := captureDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// 先建两个站点/父 FA，好让 site_* / parent_fa_id / fa_level 都能换值。
	siteA := &mechops.Site{
		SiteCode: "D-FA-SITE-A", NameZh: "A", SiteType: mechops.SiteTypeTollStation,
		SectionCode: "SEC-A", Dom: "dom-a", Enabled: true,
	}
	siteB := &mechops.Site{
		SiteCode: "D-FA-SITE-B", NameZh: "B", SiteType: mechops.SiteTypeTollStation,
		SectionCode: "SEC-B", Dom: "dom-b", Enabled: true,
	}
	for _, s := range []*mechops.Site{siteA, siteB} {
		if err := repo.CreateSite(ctx, s); err != nil {
			t.Fatalf("seed site %s: %v", s.SiteCode, err)
		}
	}

	fa := seedFA(t, repo, "D-FA-TIER-1", mechops.FaPatternChannel, "dom-a")
	parent := seedFA(t, repo, "D-FA-PARENT-1", mechops.FaPatternNode, "dom-a")
	// 父 FA 必须是 node pattern 才能当 parent（checkFAParent 的口径），seedFA 已按
	// 传入的 pattern 建好。

	// 全部可 PATCH 字段一次性改成与初始值不同的值，再逐列核对读回。
	newParent := parent.ID
	patch := &mechops.FunctionalAsset{
		ID: fa.ID,
		// fa_type / template_code / fa_level / pattern
		FaType: "tunnel", TemplateCode: "d-fa-tpl", FaLevel: 2, Pattern: mechops.FaPatternSegment,
		// parent_fa_id / site_*
		ParentFaID: &newParent, SiteID: siteB.ID, SiteCode: siteB.SiteCode,
		SectionCode: siteB.SectionCode, Dom: siteB.Dom,
		// criticality_weight / redundancy_mode / min_required
		CriticalityWeight: 5, RedundancyMode: mechops.FaRedundancyNOfM, MinRequired: 2,
		// state_mode_override / collect_tier_override（本缺陷的那一列）
		StateModeOverride: mechops.FaPatternSystem, CollectTierOverride: biz.TierT0,
		ConfirmedAt: func() *time.Time { t := time.Now().Truncate(time.Second); return &t }(),
		Enabled:     true,
	}
	if err := repo.UpdateFA(ctx, patch); err != nil {
		t.Fatalf("UpdateFA: %v", err)
	}

	got, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("GetFA: %v", err)
	}
	if got.CollectTierOverride != biz.TierT0 {
		t.Fatalf("collect_tier_override = %q, want %q —— 这一列漏在 UpdateFA 的 Select 白名单外，PATCH 200 但不落库",
			got.CollectTierOverride, biz.TierT0)
	}
	if got.FaType != "tunnel" || got.TemplateCode != "d-fa-tpl" || got.FaLevel != 2 || got.Pattern != mechops.FaPatternSegment {
		t.Fatalf("fa_type/template_code/fa_level/pattern 没写进去：%+v", got)
	}
	if got.ParentFaID == nil || *got.ParentFaID != parent.ID {
		t.Fatalf("parent_fa_id = %v, want %d", got.ParentFaID, parent.ID)
	}
	if got.SiteID != siteB.ID || got.SiteCode != siteB.SiteCode || got.SectionCode != siteB.SectionCode || got.Dom != siteB.Dom {
		t.Fatalf("site 四列没写进去：site_id=%d site_code=%q section=%q dom=%q",
			got.SiteID, got.SiteCode, got.SectionCode, got.Dom)
	}
	if got.CriticalityWeight != 5 || got.RedundancyMode != mechops.FaRedundancyNOfM || got.MinRequired != 2 {
		t.Fatalf("criticality_weight/redundancy_mode/min_required 没写进去：%+v", got)
	}
	if got.StateModeOverride != mechops.FaPatternSystem {
		t.Fatalf("state_mode_override = %q, want %q", got.StateModeOverride, mechops.FaPatternSystem)
	}
	if got.ConfirmedAt == nil {
		t.Fatal("confirmed_at 没写进去（ConfirmFA 走的是同一个方法，它必须留在白名单里）")
	}
	if !got.Enabled {
		t.Fatal("enabled 被写成 false 了（load-modify-write 必须原样写回）")
	}

	// 状态列必须**仍然不可**由 UpdateFA 写：这是这条路径刻意保留的边界（UI 不许
	// 把一条坏掉的服务写成 normal）。谁为了"省事"放开它，这里会红。
	if err := repo.UpdateFA(ctx, &mechops.FunctionalAsset{
		ID: fa.ID, FaType: got.FaType, State: mechops.FaStateNormal, StateReason: "asserted",
	}); err != nil {
		t.Fatalf("UpdateFA(带状态列): %v", err)
	}
	after, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("GetFA(2): %v", err)
	}
	if after.State == mechops.FaStateNormal || after.StateReason == "asserted" {
		t.Fatalf("UpdateFA 写进了状态列（state=%q reason=%q）—— state/computed_at/state_reason 只能由状态流水写",
			after.State, after.StateReason)
	}

	// 形状断言：UPDATE 的 SET 里必须出现 collect_tier_override。
	cap.reset()
	if err := repo.UpdateFA(ctx, got); err != nil {
		t.Fatalf("UpdateFA(shape): %v", err)
	}
	sql := cap.mustFind(t, "UPDATE `mechops_functional_assets`")
	if !strings.Contains(sql, "collect_tier_override") {
		t.Fatalf("UPDATE 的 SET 里没有 collect_tier_override：\n%s", sql)
	}
}
