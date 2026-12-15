package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-04「换机后新设备继承 FA 成员关系」在**中途失败**时的数据一致性。
//
// 为什么工程师的测试没覆盖：s0_uc_test.go:451 TestReplaceInheritsFAMembership
// 只测了「1 个 FA、全成功」的幸福路径。inheritFAMembership 是**逐 FA 写**的循环
// （asset_change_uc.go:216-241），AddMember 失败时直接 return err —— 此前已经
// 写进去的成员行不会回滚，而 change 事件行还没创建。这条路径完全没测。
//
// 三个要回答的问题（对应任务书第三节第 3 点）：
//   ① 会不会留下脏数据；
//   ② 重试是否幂等（跳过已存在成员）；
//   ③ 脏数据在界面上是否可见 / 可修。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// flakyFaRepo 在第 N 个 AddMember 调用上注入一次失败，之后恢复正常，
// 用来模拟「继承到第 2 个 FA 时数据库报错」。
type flakyFaRepo struct {
	*fakeFaRepo
	failOnCall int  // 1-based；0 = 永不失败
	failOnce   bool // true = 只失败一次（用于验证重试）
	calls      int
	failed     bool
}

func (f *flakyFaRepo) AddMember(ctx context.Context, m *mechops.FaMember) error {
	f.calls++
	if f.failOnCall > 0 && f.calls == f.failOnCall && !(f.failOnce && f.failed) {
		f.failed = true
		return fmt.Errorf("simulated db failure on AddMember for fa %d", m.FaID)
	}
	return f.fakeFaRepo.AddMember(ctx, m)
}

// replaceFixture 建 3 个 FA，旧设备是全部 3 个 FA 的成员，新设备尚未加入。
type replaceFixture struct {
	h    *s0Service
	repo *flakyFaRepo
	fas  []*mechops.FunctionalAsset
	old  *mechops.Resource
	next *mechops.Resource
}

func newReplaceFixture(t *testing.T) *replaceFixture {
	t.Helper()
	h := newS0Service(t)
	ctx := context.Background()
	repo := &flakyFaRepo{fakeFaRepo: h.fa}
	h.svc.dep.FA = repo

	oldRes := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-OLD", Name: "old", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, mechops.LifecycleInService)
	newRes := h.resources.add(&mechops.Resource{
		ResourceCode: "CAM-NEW", Name: "new", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, mechops.LifecycleInstalled)

	fas := make([]*mechops.FunctionalAsset, 0, 3)
	for _, code := range []string{"FA-A", "FA-B", "FA-C"} {
		fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
			FaCode: code, FaType: "lane", Pattern: mechops.FaPatternChannel,
			SiteID: 1, MinRequired: 1,
		})
		if err != nil {
			t.Fatalf("create %s: %v", code, err)
		}
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{
			ResourceID: oldRes.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
		}); err != nil {
			t.Fatalf("seed member of %s: %v", code, err)
		}
		fas = append(fas, fa)
	}
	// 循环结束：FAsOfResource(old) 的返回顺序 = 成员行插入顺序 = A, B, C。
	repo.calls = 0 // 上面 seed 的 3 次 AddMember 不计入注入计数
	return &replaceFixture{h: h, repo: repo, fas: fas, old: oldRes, next: newRes}
}

// TestReplaceInheritanceLeavesPartialMembersOnFailure 回答①：中途失败会留脏数据。
//
// 让第 2 次 AddMember（FA-B）失败，断言：
//   - FA-A 里已经有新设备（脏数据，旧设备同时还在里面）；
//   - FA-B / FA-C 没有新设备；
//   - **没有任何 asset_change 行落库** —— 失败事件无痕迹，这是比脏成员更难查的部分；
//   - 旧设备没有被 retired（这一点是对的，不冤枉设备）。
func TestReplaceInheritanceLeavesPartialMembersOnFailure(t *testing.T) {
	fx := newReplaceFixture(t)
	ctx := context.Background()
	fx.repo.failOnCall = 2 // FA-B

	_, err := fx.h.svc.CreateAssetChange(ctx, superScope(), fx.old.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &fx.next.ID, Reason: "雷击损坏",
	})
	if err == nil {
		t.Fatal("继承在第 2 个 FA 失败，但 CreateAssetChange 返回了成功")
	}
	t.Logf("失败原样上报：%v", err)

	// ① 脏数据：FA-A 已写入，其余未写入
	if _, err := fx.repo.fakeFaRepo.GetMember(ctx, fx.fas[0].ID, fx.next.ID); err != nil {
		t.Errorf("FA-A 应有新设备的成员行（第 1 个 FA 在失败前已写入），got %v", err)
	}
	for _, fa := range fx.fas[1:] {
		if _, err := fx.repo.fakeFaRepo.GetMember(ctx, fa.ID, fx.next.ID); err == nil {
			t.Errorf("%s 不应有新设备的成员行（写入在失败点之后）", fa.FaCode)
		}
	}
	// 旧设备仍在 FA-A 里 → FA-A 同时挂了新旧两台，且新的还没投运
	oldStill, _ := fx.repo.fakeFaRepo.GetMember(ctx, fx.fas[0].ID, fx.old.ID)
	newDirty, _ := fx.repo.fakeFaRepo.GetMember(ctx, fx.fas[0].ID, fx.next.ID)
	if oldStill != nil && newDirty != nil {
		t.Logf("FA-A 现状：旧设备 %d 与新设备 %d 同时是成员 —— 新设备 lifecycle=%s（尚未投运）,"+
			" 因此 FA-A 的成员数被凭空 +1。T-12 的状态推导会把这台「幽灵成员」算进 n_of_m / required 计数。",
			oldStill.ResourceID, newDirty.ResourceID, fx.next.LifecycleState)
	}

	// 失败事件无痕迹
	if len(fx.h.resources.changes) != 0 {
		t.Errorf("asset_change 行数 = %d, want 0（change 事件在继承之后才创建）", len(fx.h.resources.changes))
	} else {
		t.Logf("确认：继承失败时没有任何 asset_change 行落库 —— 运维看不到「我点过换机但失败了」，" +
			"只能靠成员列表里多出来的那台设备反推")
	}
	// 旧设备未被 retired（这一条行为正确）
	if fx.h.resources.retired[fx.old.ID] {
		t.Error("继承失败时旧设备被 retired 了，会造成服务中断")
	}
}

// TestReplaceInheritanceRetryIsIdempotent 回答②：重试会跳过已存在的成员，
// 最终收敛到正确状态，但**不会清理**上一次留下的成员行（因为它们恰好是正确的那批）。
// 这里同时暴露一个次级问题：重试成功后再点一次，会再生成一条 change 事件。
func TestReplaceInheritanceRetryIsIdempotent(t *testing.T) {
	fx := newReplaceFixture(t)
	ctx := context.Background()
	fx.repo.failOnCall = 2
	fx.repo.failOnce = true

	if _, err := fx.h.svc.CreateAssetChange(ctx, superScope(), fx.old.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &fx.next.ID, Reason: "第一次",
	}); err == nil {
		t.Fatal("第一次调用应失败")
	}

	// 重试
	change, err := fx.h.svc.CreateAssetChange(ctx, superScope(), fx.old.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &fx.next.ID, Reason: "重试",
	})
	if err != nil {
		t.Fatalf("重试仍失败：%v", err)
	}
	for _, fa := range fx.fas {
		if _, err := fx.repo.fakeFaRepo.GetMember(ctx, fa.ID, fx.next.ID); err != nil {
			t.Errorf("重试后 %s 仍缺新设备成员：%v", fa.FaCode, err)
		}
	}
	// 幂等 + D-06：FA-A 不能出现两条成员行；换机完成后旧设备退出成员表，
	// 只剩新设备这一条（重试跳过已存在的新成员，旧成员只删一次）。
	count, _ := fx.repo.fakeFaRepo.CountMembers(ctx, fx.fas[0].ID)
	if count != 1 { // 仅新
		t.Errorf("FA-A 成员数 = %d, want 1（重试幂等且旧设备已退出成员表，D-06）", count)
	}
	if _, err := fx.repo.fakeFaRepo.GetMember(ctx, fx.fas[0].ID, fx.old.ID); err == nil {
		t.Error("FA-A 仍保留已退役的旧设备成员行（D-06 未生效）")
	}
	if !fx.h.resources.retired[fx.old.ID] {
		t.Error("重试成功后旧设备应被 retired")
	}
	if change.Reason == "" || len(fx.h.resources.changes) != 1 {
		t.Fatalf("changes = %d, reason=%q", len(fx.h.resources.changes), change.Reason)
	}

	// 次级问题：第三次（重复提交）会再造一条 change 事件，因为 CreateAssetChange
	// 没有幂等键，也不校验 old 是否已经 retired。
	if _, err := fx.h.svc.CreateAssetChange(ctx, superScope(), fx.old.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &fx.next.ID, Reason: "重复点击",
	}); err != nil {
		t.Logf("第二次重复提交被拒绝：%v", err)
	} else {
		t.Logf("确认：对已 retired 的旧设备再提交一次 replace，仍会成功并新增第 %d 条 asset_change 行 —— "+
			" 接口没有幂等键、也没有「old 已 retired」的 409 守卫（契约 §4.3 给 work_orders/"+
			"inspection_runs 加了 client_op_id，asset_changes 没有）",
			len(fx.h.resources.changes))
	}
}

// TestLeftoverMemberIsVisibleAndRepairable 回答③：脏数据可见、可修。
// GetFA 的 detail 会带出 members，说明它在功能体详情页上可见；
// RemoveFAMember 能删掉它（只要不是最后一个成员），说明可修。
func TestLeftoverMemberIsVisibleAndRepairable(t *testing.T) {
	fx := newReplaceFixture(t)
	ctx := context.Background()
	fx.repo.failOnCall = 2
	_, _ = fx.h.svc.CreateAssetChange(ctx, superScope(), fx.old.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &fx.next.ID,
	})

	detail, err := fx.h.svc.GetFA(ctx, superScope(), fx.fas[0].ID)
	if err != nil {
		t.Fatalf("GetFA: %v", err)
	}
	found := false
	for _, m := range detail.Members {
		if m.ResourceID == fx.next.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("GET /fa/{id} 的 members 里看不到残留成员，说明脏数据不可见")
	}
	t.Logf("可见：GET /fa/%d 返回 %d 个成员，含残留的新设备 %d", fx.fas[0].ID, len(detail.Members), fx.next.ID)

	if err := fx.h.svc.RemoveFAMember(ctx, superScope(), fx.fas[0].ID, fx.next.ID); err != nil {
		t.Fatalf("残留成员无法删除（不可修）：%v", err)
	}
	t.Logf("可修：DELETE /fa/%d/members/%d 成功清理残留成员", fx.fas[0].ID, fx.next.ID)
}
