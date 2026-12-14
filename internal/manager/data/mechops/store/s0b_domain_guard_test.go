package store

// ---------------------------------------------------------------------------
// 验证什么：Repo.CountItemsInDomains —— 跨域读/提交护栏唯一的数据库实现。
//
// 为什么工程师的测试没覆盖：
//   全仓没有任何一条用例跑过这条 SQL（只有 biz 层的 fake 实现被间接调用）。
//   而它是「抽检单详情 / 提交」的 fail-closed 守卫：biz 层拿到 0 就返回 403。
//   一条双向 JOIN + 两个 delete_marker 条件的语句，写错了（例如漏掉
//   res.delete_marker、或把 IN 写成 =）在 fake 上是完全看不出来的。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestCountItemsInDomainsIsScopedAndFailClosed pins the four outcomes the biz
// layer relies on: mine / theirs / nobody's / unfiltered.
func TestCountItemsInDomainsIsScopedAndFailClosed(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	mine := seedResource(t, repo, "CAM-A", "dom-a", mechops.LifecycleInService)
	theirs := seedResource(t, repo, "CAM-B", "dom-b", mechops.LifecycleInService)
	check := seedLedgerCheck(t, repo, "LC-DOM", []uint64{mine.ID, theirs.ID})

	cases := []struct {
		name    string
		domains []string
		want    int64
	}{
		{"本域 1 条", []string{"dom-a"}, 1},
		{"对方域 1 条", []string{"dom-b"}, 1},
		{"两个域都算", []string{"dom-a", "dom-b"}, 2},
		{"无关域 0 条（biz 层据此 403）", []string{"dom-c"}, 0},
		{"空域 = 不过滤", nil, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := repo.CountItemsInDomains(ctx, check.ID, c.domains)
			if err != nil {
				t.Fatalf("count: %v", err)
			}
			if got != c.want {
				t.Fatalf("CountItemsInDomains(%v) = %d, want %d", c.domains, got, c.want)
			}
		})
	}
	// Another check's items must never be counted into this one.
	other := seedLedgerCheck(t, repo, "LC-DOM-2", []uint64{mine.ID})
	got, err := repo.CountItemsInDomains(ctx, other.ID, []string{"dom-a"})
	if err != nil {
		t.Fatalf("count other: %v", err)
	}
	if got != 1 {
		t.Fatalf("另一张单的计数 = %d, want 1", got)
	}
}

// TestCountItemsInDomainsIgnoresSoftDeletedResources documents the fail-closed
// edge: the JOIN carries res.delete_marker = 0, so a soft-deleted sampled asset
// drops out of the count. If it was the only in-domain item, the scoped
// operator's own check becomes 403 — including its submit.
//
// 这是 fail-closed 的正确方向（宁可看不见也不跨域泄漏），但后果要写进文档：
// 抽检期间删设备可能让抽检单无法提交。用例把它钉住。
func TestCountItemsInDomainsIgnoresSoftDeletedResources(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	res := seedResource(t, repo, "CAM-DEL", "dom-a", mechops.LifecycleInService)
	check := seedLedgerCheck(t, repo, "LC-DEL", []uint64{res.ID})

	before, err := repo.CountItemsInDomains(ctx, check.ID, []string{"dom-a"})
	if err != nil {
		t.Fatalf("count before: %v", err)
	}
	if before != 1 {
		t.Fatalf("删除前计数 = %d, want 1", before)
	}
	if err := repo.DeleteResource(ctx, res.ID); err != nil {
		t.Fatalf("soft delete resource: %v", err)
	}
	after, err := repo.CountItemsInDomains(ctx, check.ID, []string{"dom-a"})
	if err != nil {
		t.Fatalf("count after: %v", err)
	}
	if after != 0 {
		t.Fatalf("软删设备后计数 = %d, want 0（JOIN 上的 res.delete_marker 条件失效）", after)
	}
	// The item row itself stays (账实留痕), only the guard's visibility changed.
	items, err := repo.ListItems(ctx, check.ID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1（抽检明细不能被连带删除）", len(items))
	}
}
