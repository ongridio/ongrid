package store

// ---------------------------------------------------------------------------
// T-29 T05 验收：24h 判重的**真库真 SQL** 闭环
//
// 一条链走完验收原文的四格：
//
//	① 第一次建单（fa_id / fault_family 从 incident 继承）→ 成功，两列落库；
//	② 同 FA 同族再建 → 409 mechops.order_duplicate（**真实 SQL 谓词**，不是
//	   fake 里手写的过滤）；
//	③ 关掉第一张 → **立刻**再建就放行（S-01：closed 永不占位，闭环即让位）；
//	④ 把 closed_at 回写到 25 小时前 → 同样放行（占位与 closed_at 无关）。
//
// ③ 曾断言"冷却期内仍然 409"：那是 S-01 之前的口径（closed 自 closed_at 冷却
// 24h），已被用户严格验收推翻，r4 按 S-02b 翻转到与 Go 侧 `orderOccupiesDedupeSlot`
// 同一口径。
//
// ④ **不 sleep**：24h 冷却用"回写 closed_at"模拟。sleep 24 小时的测试等于
// 没有测试 —— 它永远不会在 CI 里跑第二遍，而这条规则恰恰是最该被反复验证的。
//
// 为什么不用 fake：判重的两个落点是 SQL 谓词（LiveSince）与 Go 侧复判
// （orderOccupiesDedupeSlot）。只测其中一层，让两层漂移（比如 SQL 漏掉
// `status <> cancelled`）时测试仍然全绿 —— T-55 的教训就是"各层各用一份
// fake，缝从来没被同时穿过"。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type dedupeE2EFixture struct {
	repo   *Repo
	svc    *biz.Service
	db     *gorm.DB
	incID  uint64
	faID   uint64
	resID  uint64
	baseAt time.Time
}

// newDedupeE2EFixture 建好 resource + incident（带判重键）+ 投影行。
//
// incident 停在 open：真实链路是"告警在响 → 建单 → 修好 → 关单"。
func newDedupeE2EFixture(t *testing.T) *dedupeE2EFixture {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	base := time.Now().Truncate(time.Second)

	res := &mechops.Resource{
		ResourceCode: "CAM-3101", Name: "3号车道摄像机", ResourceType: "camera",
		SiteID: 1, SectionCode: "S01", Dom: "dom:1", Enabled: true,
	}
	if err := db.Create(res).Error; err != nil {
		t.Fatalf("create resource: %v", err)
	}
	faID := uint64(77)
	inc := &alertmodel.Incident{
		ID: 9001, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
		Scope: "mechops", ScopeType: "fa", Severity: "critical",
		Status: alertmodel.StatusOpen, Title: "隧道 K12 照明回路失联",
		DedupeKey:  biz.DedupeKey("mechops_server_unreachable", res.ID),
		LabelsJSON: fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, res.ID),
		EventCount: 3, FirstFiredAt: base.Add(-2 * time.Hour), LastFiredAt: base,
		FaID:        &faID,
		FaultFamily: "unreachable",
	}
	if err := db.Create(inc).Error; err != nil {
		t.Fatalf("create incident: %v", err)
	}
	insertShadowScope(t, db, inc.ID, res.ID, "S01", "dom:1", "P2")

	svc := biz.New(biz.Options{Labels: repo, Alerts: repo, Resources: repo, Orders: repo})
	return &dedupeE2EFixture{
		repo: repo, svc: svc, db: db, incID: inc.ID, faID: faID,
		resID: res.ID, baseAt: base,
	}
}

// backdateClosedAt 把 closed_at 回写到指定时刻（**代替 sleep 24 小时**）。
func (f *dedupeE2EFixture) backdateClosedAt(orderID uint64, at time.Time) error {
	return f.db.Model(&mechops.WorkOrder{}).Where("id = ?", orderID).
		UpdateColumn("closed_at", at).Error
}

func (f *dedupeE2EFixture) scope() biz.Scope {
	return biz.Scope{UserID: 4242, UserName: "dispatcher", Role: biz.RoleAdmin, IsSuperuser: true}
}

func (f *dedupeE2EFixture) createOrder(t *testing.T, bypass biz.DedupeBypass) (*mechops.WorkOrder, error) {
	t.Helper()
	incID := f.incID
	return f.svc.CreateOrder(context.Background(), f.scope(), &mechops.WorkOrder{
		// P3：这条用例量的是判重冷却，不该同时被 P1/P2 的复盘门禁干扰
		// （复盘门禁在 order_gate_matrix_test.go 里单独量）。
		IncidentID: &incID, Title: "隧道 K12 照明回路失联", LevelCode: mechops.LevelP3,
	}, bypass)
}

// TestE2EDedupeCooldownLoop 是判重冷却的真库闭环。
func TestE2EDedupeCooldownLoop(t *testing.T) {
	t.Parallel()
	f := newDedupeE2EFixture(t)
	ctx := context.Background()

	// ① 第一次建单：判重键从 incident 继承并落库。
	first, err := f.createOrder(t, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("第一次建单：%v", err)
	}
	stored, err := f.repo.GetOrder(ctx, first.ID)
	if err != nil {
		t.Fatalf("GetOrder: %v", err)
	}
	if stored.FaID == nil || *stored.FaID != f.faID || stored.FaultFamily != "unreachable" {
		t.Fatalf("落库的判重键 = (%v, %q), want (%d, unreachable)",
			stored.FaID, stored.FaultFamily, f.faID)
	}

	// ② 同 FA 同族再建 → 409（真 SQL 谓词命中）。
	_, err = f.createOrder(t, biz.DedupeBypass{})
	if !errors.Is(err, biz.ErrOrderDuplicate) {
		t.Fatalf("err = %v, want ErrOrderDuplicate", err)
	}
	var conflictErr *biz.OrderConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("err = %T, want *biz.OrderConflictError", err)
	}
	if conflictErr.Existing.ID != first.ID {
		t.Fatalf("existing = %d, want %d", conflictErr.Existing.ID, first.ID)
	}

	// ③ 推进到 resolved 并关单（处置措施 + 三问标注都要先给）。
	if _, err := f.svc.TransitionOrder(ctx, f.scope(), first.ID, mechops.OrderAssigned, ""); err != nil {
		t.Fatalf("assign: %v", err)
	}
	if _, err := f.svc.TransitionOrder(ctx, f.scope(), first.ID, mechops.OrderProcessing, ""); err != nil {
		t.Fatalf("processing: %v", err)
	}
	if _, err := f.svc.TransitionOrder(ctx, f.scope(), first.ID, mechops.OrderResolved, "已更换电源模块"); err != nil {
		t.Fatalf("resolved: %v", err)
	}
	if _, err := f.svc.PutAlertLabel(ctx, f.scope(), f.incID, biz.LabelAnswer{
		IsTrue: mechops.IsTrueTrue, RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkNo,
	}); err != nil {
		t.Fatalf("PutAlertLabel: %v", err)
	}
	// 处置措施随关单流转一起写入（resolution 门禁的补偿动作）。
	if _, err := f.svc.TransitionOrder(ctx, f.scope(), first.ID, mechops.OrderClosed, "关单", "已更换电源模块"); err != nil {
		t.Fatalf("close: %v", err)
	}

	// 关单后**立刻**再建 → 放行（closed 永不占位，闭环即让位）。
	//
	// ⚠️ 口径 = 2026-12-16 PRD-001 严格验收 S-01（r4 S-02b 收敛）：PRD FR-401 的
	// 原文是「同 FA + 同故障族 24 小时内**未闭环** → 409」，所以"刚关的单还在冷却
	// 期里"这条旧断言被推翻了 —— 旧口径不仅与 PRD 冲突，还与 Go 侧
	// `orderOccupiesDedupeSlot`（closed 不占位）不一致：SQL 说占位、Go 说放行。
	second, err := f.createOrder(t, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("关单后立刻再建：err = %v, want 放行（closed 永不占位）", err)
	}
	if second.ID == first.ID {
		t.Fatal("第二张单复用了第一张的 id")
	}

	// ④ 回写 closed_at 到 25 小时前 → 仍然放行（占位与否与 closed_at 无关；
	//    不 sleep：旧口径的 24h 冷却用"回写 closed_at"模拟）。
	if err := f.backdateClosedAt(first.ID, time.Now().Add(-25*time.Hour)); err != nil {
		t.Fatalf("backdate closed_at: %v", err)
	}
	third, err := f.createOrder(t, biz.DedupeBypass{Force: true, Reason: "回写 closed_at 之后的再建验证"})
	if err != nil {
		t.Fatalf("closed_at 回写后建不出单：%v（反复发作的故障不该被堵死）", err)
	}
	if third.ID == second.ID {
		t.Fatal("新单复用了上一张的 id")
	}
}

// force 在真库上放行，并且创建事件的 payload 带 duplicate_of。
func TestE2EDedupeForceLeavesTrail(t *testing.T) {
	t.Parallel()
	f := newDedupeE2EFixture(t)
	ctx := context.Background()

	first, err := f.createOrder(t, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("第一次建单：%v", err)
	}
	second, err := f.createOrder(t, biz.DedupeBypass{Force: true, Reason: "换班交接，两个班组各留一张单"})
	if err != nil {
		t.Fatalf("force 建单失败：%v", err)
	}
	if second.ID == first.ID {
		t.Fatal("force 之后仍然是同一张单")
	}
	events, err := f.repo.ListOrderEvents(ctx, second.ID)
	if err != nil {
		t.Fatalf("ListOrderEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("事件 %d 条, want 1（created）", len(events))
	}
	for _, want := range []string{`"force":true`, `"duplicate_of":`, `"bypass_reason":"换班交接`} {
		if !strings.Contains(events[0].PayloadJSON, want) {
			t.Fatalf("创建事件 payload = %q, want 含 %s", events[0].PayloadJSON, want)
		}
	}
}

// 取消的单不占位（真库上跑一遍 SQL 谓词里的 status <> cancelled）。
func TestE2ECancelledOrderDoesNotBlock(t *testing.T) {
	t.Parallel()
	f := newDedupeE2EFixture(t)
	ctx := context.Background()

	first, err := f.createOrder(t, biz.DedupeBypass{})
	if err != nil {
		t.Fatalf("第一次建单：%v", err)
	}
	if _, err := f.svc.TransitionOrder(ctx, f.scope(), first.ID, mechops.OrderCancelled, "误报，作废"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := f.createOrder(t, biz.DedupeBypass{}); err != nil {
		t.Fatalf("作废单拦住了真单：%v（取消的常见原因就是误报本身）", err)
	}
}
