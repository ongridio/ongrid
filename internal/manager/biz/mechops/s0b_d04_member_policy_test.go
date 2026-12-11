package mechops

// ---------------------------------------------------------------------------
// 验证什么：D-04 收窄后的节点型成员规则，**全部边界与顺序**。
//
// 规则（D-04，2026-12-09）：禁止混挂，不禁止挂设备。
//   ① 已有子 FA 的节点 → 挂设备 400
//   ② 已有设备成员的节点 → 挂子 FA 400
//   ③ 空节点 → 可先选一类，选定后另一类锁死
//   ④ 非节点型 FA 挂子 FA 400（FR-104 规则 3 的原意，必须还在）
//
// 为什么工程师的测试没覆盖：
//   - s0_fa_validation_test.go 的「节点型成员组合互斥」每个方向只挂**一台**
//     设备。「一台」和「多台」是两件事：把 CountChildFAs>0 的反向判断误写成
//     「已有成员就拒设备」，一台设备的用例照样绿，而收费站/视频点这类要挂
//     3~5 台必需设备的模板会当场建不出来。本文件连挂 3 台。
//   - 没有用例验证锁死是**可逆**的（删掉子 FA 后设备路径重新打开）——不可逆
//     意味着一旦建错只能删掉整棵树重来。
//   - 没有用例验证「只有 1 个成员时删不掉」，也就是锁定之后**无法靠删成员
//     退回空状态**；这是 D-04 的真实代价，必须显式钉住而不是留给现场发现。
//   - 非节点型（channel/segment/system）挂子 FA 的 400 一条都没有。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// s0bNodeDevice adds one in-domain device and returns its id.
func s0bNodeDevice(t *testing.T, h *s0Service, code string) uint64 {
	t.Helper()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: code, ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, mechops.LifecycleInService)
	return res.ID
}

// s0bChildFA creates a level-2 child under parent.
func s0bChildFA(t *testing.T, h *s0Service, code string, parentID uint64) (*mechops.FunctionalAsset, error) {
	t.Helper()
	return h.svc.CreateFA(context.Background(), superScope(), &mechops.FunctionalAsset{
		FaCode: code, FaType: "segment", Pattern: mechops.FaPatternSegment,
		FaLevel: 2, ParentFaID: &parentID, SiteID: 1, MinRequired: 1,
	})
}

// TestNodeTakesSeveralDevicesInARow is the case the engineer's test misses: a
// node is allowed to hold 3+ device members (收费站 = 站服务器/收费网络/UPS).
// A mistaken rule of "a node may hold at most one device" would pass their
// one-device test and break 7 of the 18 templates.
func TestNodeTakesSeveralDevicesInARow(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	node := mustCreateFA(t, h, "FA-NODE-MULTI", mechops.FaPatternNode, 3)

	for i := 0; i < 3; i++ {
		id := s0bNodeDevice(t, h, "CAM-MULTI-"+itoaTest(i))
		if _, err := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: id}); err != nil {
			t.Fatalf("节点挂第 %d 台设备被拒：%v（D-04 只禁混挂，不禁多设备）", i+1, err)
		}
	}
	count, err := h.fa.CountMembers(ctx, node.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 3 {
		t.Fatalf("节点成员数 = %d, want 3", count)
	}
	// And now the reverse direction is locked.
	if _, err := s0bChildFA(t, h, "FA-NODE-MULTI-KID", node.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("已挂 3 台设备的节点再挂子 FA：err = %v, want invalid_argument", err)
	}
}

// TestNodeLockIsReversibleByDeletingTheChild proves the D-04 lock is not a
// one-way door: once the child FA is gone the node is empty again and the device
// path reopens. Without this, a modelling mistake forces deleting the whole
// subtree.
func TestNodeLockIsReversibleByDeletingTheChild(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	node := mustCreateFA(t, h, "FA-NODE-REV", mechops.FaPatternNode, 1)

	child, err := s0bChildFA(t, h, "FA-NODE-REV-KID", node.ID)
	if err != nil {
		t.Fatalf("child: %v", err)
	}
	dev := s0bNodeDevice(t, h, "CAM-REV")
	if _, err := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: dev}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("子 FA 组成时挂设备：err = %v, want invalid_argument", err)
	}
	if err := h.svc.DeleteFA(ctx, superScope(), child.ID); err != nil {
		t.Fatalf("delete child: %v", err)
	}
	if _, err := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: dev}); err != nil {
		t.Fatalf("删掉子 FA 后设备路径应重新打开：%v", err)
	}
}

// TestNodeWithASingleDeviceCannotGoBackToEmpty pins the real cost of D-04: the
// global "keep at least 1 member" floor (FR-104) plus the mixing ban means a
// node that took exactly one device can neither drop it nor gain a child FA.
// The only way out is deleting and rebuilding the node — worth knowing before
// the operator discovers it in production.
func TestNodeWithASingleDeviceCannotGoBackToEmpty(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	node := mustCreateFA(t, h, "FA-NODE-DEADLOCK", mechops.FaPatternNode, 1)
	dev := s0bNodeDevice(t, h, "CAM-DEADLOCK")
	if _, err := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: dev}); err != nil {
		t.Fatalf("add device: %v", err)
	}
	// Cannot remove the last member (FR-104 floor).
	if err := h.svc.RemoveFAMember(ctx, superScope(), node.ID, dev); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("删掉唯一成员：err = %v, want conflict（成员下限 1）", err)
	}
	// Cannot add a child FA either (D-04 mixing ban).
	if _, err := s0bChildFA(t, h, "FA-NODE-DEADLOCK-KID", node.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("唯一设备成员的节点挂子 FA：err = %v, want invalid_argument", err)
	}
	count, _ := h.fa.CountMembers(ctx, node.ID)
	if count != 1 {
		t.Fatalf("成员数 = %d, want 1（两条拒绝都必须原子）", count)
	}
}

// TestNonNodePatternRejectsChildFA keeps FR-104 rule 3's original meaning alive
// after D-04: only a node-pattern FA may hold child FAs. Without this, D-04's
// "收窄" would have accidentally deleted the rule instead of narrowing it.
func TestNonNodePatternRejectsChildFA(t *testing.T) {
	h := newS0Service(t)
	for _, pattern := range []string{
		mechops.FaPatternChannel, mechops.FaPatternSegment, mechops.FaPatternSystem,
	} {
		t.Run(pattern, func(t *testing.T) {
			parent := mustCreateFA(t, h, "FA-P-"+pattern, pattern, 1)
			_, err := s0bChildFA(t, h, "FA-P-"+pattern+"-KID", parent.ID)
			if !errors.Is(err, errs.ErrInvalid) {
				t.Fatalf("%s 型 FA 挂子 FA：err = %v, want invalid_argument", pattern, err)
			}
		})
	}
}

// TestNodeRejectionWordingIsStable pins the 400 message the frontend already
// depends on (the batch notes "错误码与文案保持不变"). A rewording is fine only
// if the UI is updated in the same change.
func TestNodeRejectionWordingIsStable(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	node := mustCreateFA(t, h, "FA-NODE-MSG", mechops.FaPatternNode, 1)
	if _, err := s0bChildFA(t, h, "FA-NODE-MSG-KID", node.ID); err != nil {
		t.Fatalf("child: %v", err)
	}
	dev := s0bNodeDevice(t, h, "CAM-MSG")
	_, err := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: dev})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want invalid_argument", err)
	}
	if !contains(err.Error(), "takes child functional assets, not resources") {
		t.Fatalf("400 文案变了（前端依赖）：%v", err)
	}
}

// TestEmptyNodeAcceptsEitherKindOnFirstChoice walks the two legal first moves
// and checks that a *second* node is unaffected by the first one's choice —
// the lock is per-node, not global.
func TestEmptyNodeAcceptsEitherKindOnFirstChoice(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	deviceNode := mustCreateFA(t, h, "FA-FIRST-DEV", mechops.FaPatternNode, 1)
	faNode := mustCreateFA(t, h, "FA-FIRST-FA", mechops.FaPatternNode, 1)

	dev := s0bNodeDevice(t, h, "CAM-FIRST")
	if _, err := h.svc.AddFAMember(ctx, superScope(), deviceNode.ID, &mechops.FaMember{ResourceID: dev}); err != nil {
		t.Fatalf("空节点先挂设备应成功：%v", err)
	}
	if _, err := s0bChildFA(t, h, "FA-FIRST-FA-KID", faNode.ID); err != nil {
		t.Fatalf("另一个空节点先挂子 FA 应成功（锁死是每个节点自己的）：%v", err)
	}
	// Both nodes are now locked in their own direction.
	other := s0bNodeDevice(t, h, "CAM-FIRST-2")
	if _, err := h.svc.AddFAMember(ctx, superScope(), faNode.ID, &mechops.FaMember{ResourceID: other}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("FA 组成的节点挂设备：err = %v, want invalid_argument", err)
	}
	if _, err := s0bChildFA(t, h, "FA-FIRST-DEV-KID", deviceNode.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("设备组成的节点挂子 FA：err = %v, want invalid_argument", err)
	}
}

// TestNodeAcceptsSeveralChildFAs is the second granularity the engineer's test
// misses: a tunnel is composed of 4~5 child FAs, so the reverse guard must
// check "device members == 0", not "children == 0".
func TestNodeAcceptsSeveralChildFAs(t *testing.T) {
	h := newS0Service(t)
	host := mustCreateFA(t, h, "FA-KID-HOST", mechops.FaPatternNode, 1)
	for i := 0; i < 5; i++ {
		if _, err := s0bChildFA(t, h, "FA-KID-"+itoaTest(i), host.ID); err != nil {
			t.Fatalf("第 %d 个子 FA 被拒：%v（隧道需要 4~5 个）", i+1, err)
		}
	}
	children, err := h.fa.CountChildFAs(context.Background(), host.ID)
	if err != nil {
		t.Fatalf("count children: %v", err)
	}
	if children != 5 {
		t.Fatalf("子 FA 数 = %d, want 5", children)
	}
}
