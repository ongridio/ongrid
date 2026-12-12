package mechops

// ---------------------------------------------------------------------------
// 验证什么：T-05 的四个校验**都有反例**，以及它们之外的三处边界。
//
// 为什么工程师的测试没覆盖：
//   - 四个反例本身是齐的（51 个成员 / min_required 缺省 / 节点型挂资源 /
//     同 FA 重复 resource_id），这一点先确认下来、不算缺陷；
//   - 但四个之外的边界一条没有：`min_required` 只有下界没有上界、
//     `member_role` 三态之外的值、`redundant` 不带 redundancy_group、
//     以及「确认之后把成员删到低于 min_required」。
//     最后一条会把一个已确认的功能体变成永远无法达标的服务。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestT05FourAcceptanceReverseCasesExist 是本文件的「确认已覆盖」部分：
// 把 T-05 验收要点里的四条反例各跑一遍，任何一条缺失会让这里红。
func TestT05FourAcceptanceReverseCasesExist(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	t.Run("成员上限 50", func(t *testing.T) {
		fa := mustCreateFA(t, h, "FA-CAP", mechops.FaPatternChannel, 1)
		for i := 0; i < mechops.FaMemberMax; i++ {
			res := h.resources.add(&mechops.Resource{
				ResourceCode: "CAM-CAP-" + itoaTest(i), ResourceType: "camera",
				SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
			}, "")
			if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
				t.Fatalf("第 %d 个成员被拒：%v", i+1, err)
			}
		}
		extra := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-CAP-OVER", ResourceType: "camera",
			SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: extra.ID}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("第 51 个成员 err = %v, want invalid_argument", err)
		}
	})

	t.Run("min_required 缺省", func(t *testing.T) {
		_, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
			FaCode: "FA-NOMIN", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1,
		})
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want invalid_argument", err)
		}
	})

	// D-04 裁决后的口径：**子节点优先是 FA，但同一节点不得既挂子 FA 又挂设备**。
	// 原用例断言「节点型一律拒设备」，那是 T-05 期对 FR-104 规则 3 的过度收窄：
	// PRD 附录 B 有 7 类节点型模板（收费站/视频点/事件检测点/情报板/通信站/
	// 网络节点/变电所）的必需成员本来就是台账设备，一律拒绝会让这些模板无法建模。
	// 规则 3 真正要防的是「隧道直接挂 200 台设备导致权重失真」，所以改成组合互斥：
	// 空节点可先挂设备或先挂子 FA，一旦选了其中一类，另一类就被锁死。
	t.Run("节点型成员组合互斥", func(t *testing.T) {
		// ① 空节点挂 1 台设备 → 成功（附录 B 那 7 类模板的必经路径）
		deviceNode := mustCreateFA(t, h, "FA-NODE-DEV", mechops.FaPatternNode, 1)
		dev := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-NODE-DEV", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), deviceNode.ID, &mechops.FaMember{ResourceID: dev.ID}); err != nil {
			t.Fatalf("空节点挂设备应成功（D-04），got %v", err)
		}
		// ② 该节点再挂子 FA → 400：一个节点不能既是设备组成又是功能体组成
		if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
			FaCode: "FA-NODE-DEV-CHILD", FaType: "segment", Pattern: mechops.FaPatternSegment,
			FaLevel: 2, ParentFaID: &deviceNode.ID, SiteID: 1, MinRequired: 1,
		}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("已有设备成员的节点再挂子 FA：err = %v, want invalid_argument", err)
		}
		// ③ 另起一个节点先挂子 FA → 成功；再挂设备 → 400（规则 3 的原始情形）
		faNode := mustCreateFA(t, h, "FA-NODE-FA", mechops.FaPatternNode, 1)
		if _, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
			FaCode: "FA-NODE-FA-CHILD", FaType: "segment", Pattern: mechops.FaPatternSegment,
			FaLevel: 2, ParentFaID: &faNode.ID, SiteID: 1, MinRequired: 1,
		}); err != nil {
			t.Fatalf("空节点挂子 FA 应成功：%v", err)
		}
		orphan := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-NODE-FA", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), faNode.ID, &mechops.FaMember{ResourceID: orphan.ID}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("已由子 FA 组成的节点再挂设备：err = %v, want invalid_argument", err)
		}
	})

	t.Run("同 FA 内 resource_id 不重复", func(t *testing.T) {
		fa := mustCreateFA(t, h, "FA-DUP", mechops.FaPatternChannel, 1)
		res := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-DUP", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); err != nil {
			t.Fatalf("第一个成员：%v", err)
		}
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: res.ID}); !errors.Is(err, errs.ErrConflict) {
			t.Fatalf("err = %v, want conflict（409）", err)
		}
	})
}

// TestCreateFARejectsUnsatisfiableMinRequired 锁住 min_required 的上界。
//
// 修复前：CreateFA 只校验 >= 1，`min_required=100`（成员上限 50）照收，
// 建出来永远无法 ConfirmFA —— 只能在建模页反复试错。
// 修复后（S0-R2）：> FaMemberMax 直接 400。
//
// 注意这条用例的写法：**不能用「有错就 return（正确）」的双分支容错结构**，
// 那样删掉上界校验它也会绿（回落到描述旧行为的断言）。三个边界值都硬断言，
// 50 必须放行、51 必须拒绝 —— 上界是闭区间还是开区间也能被钉住。
func TestCreateFARejectsUnsatisfiableMinRequired(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	cases := []struct {
		name        string
		minRequired int
		wantInvalid bool
	}{
		{"上界整点 50 放行", mechops.FaMemberMax, false},
		{"上界 +1 拒绝", mechops.FaMemberMax + 1, true},
		{"远超上界 100 拒绝", 100, true},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
				FaCode: "FA-MIN-" + itoaTest(i), FaType: "lane",
				Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: c.minRequired,
			})
			if c.wantInvalid {
				if !errors.Is(err, errs.ErrInvalid) {
					t.Fatalf("min_required=%d err = %v, want invalid_argument（上界校验缺失会建出永远无法确认的功能体）",
						c.minRequired, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("min_required=%d 应当放行（上界是闭区间），err = %v", c.minRequired, err)
			}
			if fa.MinRequired != c.minRequired {
				t.Fatalf("min_required 回显 = %d, want %d", fa.MinRequired, c.minRequired)
			}
		})
	}

	// UpdateFA 走的是另一条分支（patch.MinRequired != 0 才生效），必须同样受限。
	fa := mustCreateFA(t, h, "FA-MIN-UPD", mechops.FaPatternChannel, 1)
	if _, err := h.svc.UpdateFA(ctx, superScope(), fa.ID, &mechops.FunctionalAsset{
		MinRequired: mechops.FaMemberMax + 1,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("UpdateFA min_required=%d err = %v, want invalid_argument", mechops.FaMemberMax+1, err)
	}
	// 改回合法值应当成功，确认上面的拒绝没有污染状态。
	if _, err := h.svc.UpdateFA(ctx, superScope(), fa.ID, &mechops.FunctionalAsset{
		MinRequired: mechops.FaMemberMax,
	}); err != nil {
		t.Fatalf("UpdateFA min_required=%d 应当放行：%v", mechops.FaMemberMax, err)
	}
}

// TestRemoveMemberBelowMinRequiredIsRejected 锁住 RemoveFAMember 的「本实例自己的
// min_required」守卫。
//
// 修复前：只守硬下限 1，已确认的功能体（min_required=3）可以从 3 个成员删到 1，
// 删完永远处于「必需件不足」= permanently down，可用率被永久拉低，且没有任何
// 接口会提示。修复后：count-1 < fa.min_required → 409。
//
// 三条断言同时锁住「拒绝原子性」和「口径由实例自己决定」——只断言 409 是
// 不够的：把守卫写成无条件 409 也能通过。
func TestRemoveMemberBelowMinRequiredIsRejected(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()

	fa := mustCreateFA(t, h, "FA-SHRINK", mechops.FaPatternChannel, 3)
	ids := make([]uint64, 0, 3)
	for i := 0; i < 3; i++ {
		res := h.resources.add(&mechops.Resource{
			ResourceCode: "CAM-SH-" + itoaTest(i), ResourceType: "camera",
			SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
		}, "")
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{
			ResourceID: res.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
		}); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
		ids = append(ids, res.ID)
	}
	if _, err := h.svc.ConfirmFA(ctx, superScope(), fa.ID); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	// ① min_required=3，从 3 删到 2 已不可满足 → 409
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, ids[0]); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("删到低于 min_required: err = %v, want conflict(409)", err)
	}
	count, _ := h.fa.CountMembers(ctx, fa.ID)
	if count != 3 {
		t.Fatalf("被拒后成员数 = %d, want 3（拒绝必须原子：不能先删再报错）", count)
	}

	// ② 把 min_required 下调到 2 之后，同一次删除必须放行 —— 证明守卫读的是
	//    实例自己的 min_required，不是某个写死的常量。
	if _, err := h.svc.UpdateFA(ctx, superScope(), fa.ID, &mechops.FunctionalAsset{MinRequired: 2}); err != nil {
		t.Fatalf("下调 min_required 到 2: %v", err)
	}
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, ids[0]); err != nil {
		t.Fatalf("min_required=2 时删到 2 应当放行：%v", err)
	}

	// ③ 现在 2 个成员、min_required=2，再删到 1 → 又 409
	if err := h.svc.RemoveFAMember(ctx, superScope(), fa.ID, ids[1]); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("min_required=2 时再删到 1: err = %v, want conflict", err)
	}
	count, _ = h.fa.CountMembers(ctx, fa.ID)
	if count != 2 {
		t.Fatalf("被拒后成员数 = %d, want 2", count)
	}
}

// TestFAMemberRoleValidation 是第三处：member_role 的三态闭集与
// redundant 必须带 redundancy_group 这两条业务规则，biz 层实现了但
// 工程师的测试一条都没有（只测了 duplicate / node / 上限）。
func TestFAMemberRoleValidation(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa := mustCreateFA(t, h, "FA-ROLE", mechops.FaPatternChannel, 1)

	cases := []struct {
		name    string
		member  *mechops.FaMember
		wantErr bool
		want    string
	}{
		{"非法角色", &mechops.FaMember{MemberRole: "primary"}, true, "invalid_argument"},
		{"redundant 缺 redundancy_group", &mechops.FaMember{MemberRole: mechops.FaMemberRedundant}, true, "invalid_argument"},
		{"required 带 redundancy_group 会被清空", &mechops.FaMember{MemberRole: mechops.FaMemberRequired, RedundancyGroup: "g1"}, false, ""},
		{"redundant 带 redundancy_group", &mechops.FaMember{MemberRole: mechops.FaMemberRedundant, RedundancyGroup: "g2"}, false, ""},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := h.resources.add(&mechops.Resource{
				ResourceCode: "CAM-ROLE-" + itoaTest(i), ResourceType: "camera",
				SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
			}, "")
			c.member.ResourceID = res.ID
			out, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, c.member)
			if c.wantErr {
				if !errors.Is(err, errs.ErrInvalid) {
					t.Fatalf("err = %v, want invalid_argument", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if out.MemberRole == mechops.FaMemberRequired && out.RedundancyGroup != "" {
				t.Errorf("required 成员不应保留 redundancy_group，got %q", out.RedundancyGroup)
			}
			if out.Weight <= 0 {
				t.Errorf("weight 未取默认值，got %v", out.Weight)
			}
		})
	}
}

func mustCreateFA(t *testing.T, h *s0Service, code, pattern string, minRequired int) *mechops.FunctionalAsset {
	t.Helper()
	fa, err := h.svc.CreateFA(context.Background(), superScope(), &mechops.FunctionalAsset{
		FaCode: code, FaType: "lane", Pattern: pattern, SiteID: 1, MinRequired: minRequired,
	})
	if err != nil {
		t.Fatalf("create fa %s: %v", code, err)
	}
	return fa
}

func itoaTest(v int) string {
	if v == 0 {
		return "0"
	}
	digits := []byte{}
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}
