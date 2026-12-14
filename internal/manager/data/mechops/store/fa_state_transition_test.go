package store

// ---------------------------------------------------------------------------
// T-13 的 P1 修复（状态回写是空操作）在 store 侧的验收。
//
// 修法不是放宽 UpdateFA 的白名单（PATCH 表单不该能写 state），而是新增
// ApplyFAStateTransition：实体状态与流水**同事务**写入。
//
// 一条与 QA 探针的分工：QA 的两个探针断言的是"调 UpdateFA 也能写 state"（那是
// 修复前的另一种方案），与"保持白名单不变"互斥；这里验的是实际采用的方案。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// faTransition 是 ApplyFAStateTransition 入参的简写。
func faTransition(state, reason string, at time.Time, h *mechops.FaStateHistory) biz.FAStateTransition {
	return biz.FAStateTransition{State: state, StateReason: reason, ComputedAt: at, History: h}
}

func TestApplyFAStateTransitionPersistsStateAndHistory(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-APPLY-1")
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	row := &mechops.FaStateHistory{
		FunctionalAssetID: fa.ID, FaCode: fa.FaCode,
		FromState: mechops.FaStateUnknown, ToState: mechops.FaStateDegraded,
		Reason: "redundancy_impaired", Score: 2.0 / 3.0, OccurredAt: now,
	}
	if err := repo.ApplyFAStateTransition(ctx, fa.ID, faTransition("degraded", "redundancy_impaired", now, row)); err != nil {
		t.Fatalf("apply: %v", err)
	}

	got, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa: %v", err)
	}
	if got.State != mechops.FaStateDegraded || got.StateReason != "redundancy_impaired" {
		t.Fatalf("实体 = %s/%s, want degraded/redundancy_impaired", got.State, got.StateReason)
	}
	if got.ComputedAt == nil || !got.ComputedAt.Equal(now) {
		t.Fatalf("computed_at = %v, want %v", got.ComputedAt, now)
	}
	rows, err := repo.ListFAStateHistory(ctx, fa.ID, 10)
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if len(rows) != 1 || rows[0].ToState != mechops.FaStateDegraded {
		t.Fatalf("流水 = %+v, want 一行 degraded", rows)
	}
}

// 没有状态变化时：computed_at 仍要刷新，但不写流水。
// computed_at 是"上次评估时刻"，子功能体的 unknown 超时靠它判断"还在被算吗"。
func TestApplyFAStateTransitionRefreshesComputedAtWithoutHistory(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-APPLY-2")
	now := time.Date(2026, 3, 1, 10, 5, 0, 0, time.UTC)

	if err := repo.ApplyFAStateTransition(ctx, fa.ID, faTransition("normal", "all_normal", now, nil)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	got, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa: %v", err)
	}
	if got.ComputedAt == nil || !got.ComputedAt.Equal(now) {
		t.Fatalf("computed_at = %v, want %v（无变化也要刷新）", got.ComputedAt, now)
	}
	rows, err := repo.ListFAStateHistory(ctx, fa.ID, 10)
	if err != nil {
		t.Fatalf("list history: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("无变化却写了 %d 行流水", len(rows))
	}
}

// 原子性：流水写入失败时，实体更新必须一起回滚。
//
// 构造方式：先插一行 id=1 的流水，再让本次的 History 也带 id=1（主键冲突）→
// 事务里的 Create 失败 → 实体更新回滚。
func TestApplyFAStateTransitionIsAtomic(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-APPLY-ATOMIC")
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	first := &mechops.FaStateHistory{
		FunctionalAssetID: fa.ID, ToState: mechops.FaStateNormal, OccurredAt: now,
	}
	if err := repo.AppendFAStateHistory(ctx, first); err != nil {
		t.Fatalf("seed history: %v", err)
	}

	clash := &mechops.FaStateHistory{
		ID:                first.ID, // 主键冲突，Create 必失败
		FunctionalAssetID: fa.ID, ToState: mechops.FaStateDown, OccurredAt: now,
	}
	err := repo.ApplyFAStateTransition(ctx, fa.ID, faTransition("down", "required_unavailable", now, clash))
	if err == nil {
		t.Fatal("流水主键冲突却返回成功")
	}

	got, gerr := repo.GetFA(ctx, fa.ID)
	if gerr != nil {
		t.Fatalf("get fa: %v", gerr)
	}
	if got.State == mechops.FaStateDown {
		t.Fatal("流水写失败但实体被改成了 down —— 事务没生效")
	}
	if got.ComputedAt != nil {
		t.Fatalf("流水写失败但 computed_at 被写了：%v", got.ComputedAt)
	}
}

// 白名单不变量：UpdateFA（建模表单路径）写 state 必须无效。
func TestUpdateFACannotWriteRuntimeState(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	fa := s1f13FA(t, repo, "FA-UPDATEFA-GUARD")
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.ApplyFAStateTransition(ctx, fa.ID, faTransition("degraded", "redundancy_impaired", now, nil)); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// 建模表单把状态写成 normal（模拟一个恶意/误用的 PATCH）。
	loaded, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa: %v", err)
	}
	loaded.State = mechops.FaStateNormal
	loaded.StateReason = "all_normal"
	loaded.ComputedAt = nil
	loaded.MinRequired = 3 // 顺便改一个真正可编辑的字段
	if err := repo.UpdateFA(ctx, loaded); err != nil {
		t.Fatalf("update fa: %v", err)
	}

	got, err := repo.GetFA(ctx, fa.ID)
	if err != nil {
		t.Fatalf("get fa again: %v", err)
	}
	if got.State != mechops.FaStateDegraded {
		t.Fatalf("UpdateFA 把 state 改成了 %q, want 保持 degraded（白名单必须不变）", got.State)
	}
	if got.ComputedAt == nil {
		t.Fatal("UpdateFA 清掉了 computed_at —— 白名单里的列没有它，不该被写")
	}
	if got.MinRequired != 3 {
		t.Fatalf("min_required = %d, want 3（可编辑字段必须照常生效）", got.MinRequired)
	}
}
