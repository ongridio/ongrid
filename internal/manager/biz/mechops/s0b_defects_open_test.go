package mechops

// ---------------------------------------------------------------------------
// 本文件是**红用例**：断言的是 D-04 与附录 B 第 17 行应当成立的行为，
// 当前实现两条都不成立。未修复前本包 `go test` 会红，这是有意的 ——
// 不要把断言改成「现状」来换取绿色。
//
// 一、附录 B 第 17 行（隧道）的子功能体无法全部挂上去
//     tunnel.ChildFaTypes = {tunnel_lighting_segment, tunnel_ventilation_segment,
//                            tunnel_fire_zone, video_point, ups_system}
//     隧道是 fa_level=1，checkFAParent 要求子节点 fa_level = 父 + 1 = 2。
//     而 InstantiateFaTemplate 用模板自己的 FaLevel 建实例，video_point 的
//     FaLevel 是 1 → 拿模板建出来的「监控子体」永远挂不进隧道。
//     结果：附录 B 第 17 行声明的 5 个组成件里有 1 个（监控）不可达。
//     （model 层的 TestFaTemplateMembersAreModelable 只校验子类型 code 存在，
//       不校验层级，所以这个不自洽没被发现。）
//
// 二、D-04 的「禁止混挂」可以靠改 pattern 绕过
//     checkFAParent 只在 ParentFaID / FaLevel 变化时被调用；UpdateFA 改
//     patch.Pattern 时不复查。于是：
//       节点挂 1 个以上子 FA → PATCH pattern=channel（成功）
//       → 该 FA 变成「非节点型却持有子 FA」的非法树
//       → 再 AddFAMember 挂设备（成功，因为此时 pattern != node）
//     混挂不变量被绕过，FR-104 规则 3「只有节点型可持子 FA」同时被打破。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestTunnelChildFaTypesCanBeInstantiatedUnderTheTunnel walks the tunnel's own
// composition list and demands that each entry can actually be created as its
// child. Today video_point (fa_level=1) cannot.
func TestTunnelChildFaTypesCanBeInstantiatedUnderTheTunnel(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "tunnel", &InstantiateFaInput{
		FaCode: "FA-TUNNEL-COMPOSED", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate tunnel: %v", err)
	}
	tunnelID := out.FunctionalAsset.ID

	for i, code := range out.ChildFaTypes {
		tpl, ok := mechops.FaTemplateByCode(code)
		if !ok {
			t.Fatalf("隧道子类型 %q 在目录里不存在", code)
		}
		_, err := h.svc.InstantiateFaTemplate(ctx, superScope(), code, &InstantiateFaInput{
			FaCode:     "FA-TUNNEL-CHILD-" + itoaTest(i),
			SiteID:     1,
			ParentFaID: &tunnelID,
		})
		if err != nil {
			t.Fatalf("附录 B 第 17 行声明的子功能体 %q（fa_level=%d）无法挂到隧道（fa_level=%d）下：%v\n"+
				"模板声明的组成件必须都能建出来，否则「照明/通风/消防/监控/供配电子体」只是文字，"+
				"隧道永远拼不完整",
				code, tpl.FaLevel, out.FunctionalAsset.FaLevel, err)
		}
	}
}

// TestUpdateFACannotTurnAComposedNodeIntoANonNode closes the D-04 bypass: once a
// node holds child FAs, flipping its pattern must be refused, because a
// non-node FA holding children violates FR-104 rule 3 and re-opens the device
// path on the same node (= mixing).
func TestUpdateFACannotTurnAComposedNodeIntoANonNode(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	node := mustCreateFA(t, h, "FA-BYPASS-NODE", mechops.FaPatternNode, 1)
	if _, err := s0bChildFA(t, h, "FA-BYPASS-KID", node.ID); err != nil {
		t.Fatalf("child FA under the node: %v", err)
	}

	_, err := h.svc.UpdateFA(ctx, superScope(), node.ID, &mechops.FunctionalAsset{
		Pattern: mechops.FaPatternChannel,
	})
	if !errors.Is(err, errs.ErrInvalid) && !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("已由子 FA 组成的节点被改成 channel 型：err = %v, want invalid_argument/conflict。\n"+
			"放行后：(1) 出现「非节点型持有子 FA」的非法树；"+
			"(2) 再 AddFAMember 会因为 pattern!=node 而放行设备，D-04 的禁止混挂被绕过", err)
	}

	// Even if the pattern flip were allowed, the node must never end up holding
	// both kinds. Assert the invariant directly so any future fix that chooses
	// a different mechanism (e.g. rejecting the member add instead) also passes.
	dev := s0bNodeDevice(t, h, "CAM-BYPASS")
	if _, addErr := h.svc.AddFAMember(ctx, superScope(), node.ID, &mechops.FaMember{ResourceID: dev}); addErr == nil {
		members, _ := h.fa.CountMembers(ctx, node.ID)
		children, _ := h.fa.CountChildFAs(ctx, node.ID)
		if members > 0 && children > 0 {
			t.Fatalf("同一节点同时持有 %d 个设备成员与 %d 个子 FA：D-04 的禁止混挂已被绕过", members, children)
		}
	}
}
