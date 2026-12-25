package mechops

// ---------------------------------------------------------------------------
// QA 独立验证补充（T-36 备件主线复核）：闭集校验的两个边界
//
//	① 故障码字典是**分页扫**的（规则模板目录），所以"这个码不在字典里"这句
//	   话只有在**扫完**之后才允许说。既有用例的 ruleFake 只有 3 条码（一页
//	   装得下），于是"只扫第一页就下结论"这个缺陷在测试里完全不可见，而它的
//	   后果是所有落在第二页及以后的合法故障码全部被判 400 —— 现场直接登记
//	   不了绑定。这里用 201 条码（跨页）把那条分支逼出来。
//	② 替代关系的 remark 是「必填」，**编辑也不能改成空**（R-36-3 的"备注必填"
//	   在 PATCH 路径上的那一半；既有用例只覆盖了 POST）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// pagedRuleFake 造一个"条数可配置"的规则模板目录（分页由 ruleFake 负责）。
func pagedRuleFake(n int) *ruleFake {
	codes := make([]string, 0, n)
	for i := 0; i < n; i++ {
		codes = append(codes, fmt.Sprintf("template_%03d", i))
	}
	return &ruleFake{codes: codes}
}

// TestVerifyFaultCodeCatalogScansAllPages 覆盖 R-36-2 的"故障码不在字典内 →
// 400"这一条在**分页目录**上的正确性：
//
//	落在第二页的合法码 → 必须放行（扫完再下结论，不是只扫第一页）
//	真的不存在的码     → 400，且文案给出条数与可用清单
//
// 反过来说：如果实现把"没找到"当成"不存在"而不看是否扫完，201 条目录里的
// 第 201 个码会被判 400 —— 而 13 条内置模板换成运维自建模板后就很容易破 200。
func TestVerifyFaultCodeCatalogScansAllPages(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-0500", Name: "摄像机电源", Unit: "个", Enabled: true})
	types, _ := seedCatalogFake() // camera + 子类型目录
	rules := pagedRuleFake(faultCodePageSize + 1)
	svc := newSpareMasterService(master, types, rules)

	// 第一页装的是 template_000..template_199，最后一个码落在第二页。
	farCode := fmt.Sprintf("template_%03d", faultCodePageSize)
	if _, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, part.ID, &BindingInput{
		ResourceType: "camera", FaultCode: farCode, QtyPerRepair: 1,
	}); err != nil {
		t.Fatalf("落在第二页的合法故障码 %q 必须放行（扫描必须跨页），got %v", farCode, err)
	}

	// 真的不存在的码 → 400，且文案要给出"字典里有多少条"这一句（可行动）。
	_, err := svc.CreateFaultBinding(context.Background(), Scope{UserID: 1}, part.ID, &BindingInput{
		ResourceType: "camera", FaultCode: "camera_exploded", QtyPerRepair: 1,
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("不存在的故障码必须 400，got %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("共 %d 条", faultCodePageSize+1)) {
		t.Fatalf("400 文案必须给出字典条数（说明扫的是全表而不是首页）：%q", err.Error())
	}
	if !strings.Contains(err.Error(), "rule-templates") {
		t.Fatalf("400 文案必须指出去哪儿查可用故障码：%q", err.Error())
	}
}

// TestVerifyUpdateSubstituteRejectsEmptyRemark 覆盖 R-36-3「备注必填」在
// **编辑**路径上的那一半：PATCH 把 remark 改成空串必须 400。
//
// 为什么单列一条：remark 是"现场敢不敢装"的唯一依据，而 POST 校验住、PATCH
// 放过的话，一条合理的替代关系可以被事后清空理由，且不报错。
func TestVerifyUpdateSubstituteRejectsEmptyRemark(t *testing.T) {
	master := newSpareMasterFake()
	part := master.addPart(&mechops.SparePart{PartCode: "SP-0600", Name: "原型号", Unit: "个", Enabled: true})
	alt := master.addPart(&mechops.SparePart{PartCode: "SP-0601", Name: "替代型号", Unit: "个", Enabled: true})
	types, rules := seedCatalogFake()
	svc := newSpareMasterService(master, types, rules)

	sub, err := svc.CreateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, &SubstituteInput{
		AltPartID: alt.ID, Compatibility: mechops.CompatibilityFull, Remark: "同厂 12V/2A，接头一致",
	})
	if err != nil {
		t.Fatalf("seed substitute: %v", err)
	}

	blank := "   "
	if _, err := svc.UpdateSubstitute(context.Background(), Scope{UserID: 1}, part.ID, sub.ID, SubstitutePatch{
		Remark: &blank,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("remark 改成空白必须 400，got %v", err)
	}
	// 库里那条理由不能被清空。
	if got, err := master.GetSubstitute(context.Background(), part.ID, sub.ID); err != nil {
		t.Fatalf("GetSubstitute: %v", err)
	} else if strings.TrimSpace(got.Remark) == "" {
		t.Fatal("被拒绝的 PATCH 仍然清空了 remark")
	}
}
