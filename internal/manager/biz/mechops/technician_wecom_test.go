package mechops

// ---------------------------------------------------------------------------
// DT-C-03：`wecom_user_id`（H5 登录映射）在技术员档案用例层的四条不变量
//
// 	① 管理员能配（POST / PATCH），且**归一化后**落库（小写 + 去空白）
// 	② 读面（TechnicianView）能看到它 —— 否则"这个人为什么登不上 H5"只能查库
// 	③ F 不能配：它是"谁能从 H5 登录成这个人"，现场账号必须改不了
// 	④ 传空串 = 解除绑定（不是"忽略"）：指针语义下 `""` 是一个有意义的写入值
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestCreateTechnicianNormalizesWeComUserID(t *testing.T) {
	h := newTechnicianHarness(t)
	in := createInput(2001)
	in.WeComUserID = "  ZhangSan "
	view, err := h.svc.CreateTechnician(context.Background(), superScope(), in)
	if err != nil {
		t.Fatalf("CreateTechnician: %v", err)
	}
	if view.WeComUserID != "zhangsan" {
		t.Fatalf("wecom_user_id = %q, want zhangsan（写侧必须归一化，否则读侧在 SQLite 上查不到）",
			view.WeComUserID)
	}
	row, err := h.techs.GetTechnicianByUser(context.Background(), 2001)
	if err != nil {
		t.Fatalf("GetTechnicianByUser: %v", err)
	}
	if row.WeComUserID != "zhangsan" {
		t.Fatalf("落库值 = %q, want zhangsan", row.WeComUserID)
	}
}

func TestPatchWeComUserIDByAdmin(t *testing.T) {
	h := newTechnicianHarness(t)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)

	bound := "  LiSi  "
	view, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID,
		TechnicianPatch{WeComUserID: &bound})
	if err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	if view.WeComUserID != "lisi" {
		t.Fatalf("wecom_user_id = %q, want lisi（归一化后落库，并在响应里回显）", view.WeComUserID)
	}

	// 空串 = 解除绑定（指针语义下的零值是有意义的写入值，不是"缺键"）。
	unbind := ""
	view, err = h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID,
		TechnicianPatch{WeComUserID: &unbind})
	if err != nil {
		t.Fatalf("UpdateTechnician（解绑）: %v", err)
	}
	if view.WeComUserID != "" {
		t.Fatalf("解绑后 wecom_user_id = %q, want 空串（此人从此不能从 H5 登录）", view.WeComUserID)
	}
	// 解绑不能顺手清掉别的字段。
	if view.UserID != techZhang || view.Name != tech.Name {
		t.Fatalf("解绑改动了别的字段：%+v", view)
	}
}

// TestFieldCannotBindWeComUserID 是这条映射的**越权面**：
//
// F 若能自己写 wecom_user_id，一个现场账号可以把别人的企微 userid 挂到自己档案上
// （对方下次从 H5 登录拿到他的身份），或把自己挂到别人档案上（直接拿到别人的可见
// 范围）。所以它必须落在"on_duty 以外的字段一律 403"那一侧。
func TestFieldCannotBindWeComUserID(t *testing.T) {
	h := newTechnicianHarness(t)
	self, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	before := self.WeComUserID

	wecom := "somebody-else"
	_, err := h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), self.ID,
		TechnicianPatch{WeComUserID: &wecom})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 改自己的 wecom_user_id err = %v, want 403（身份映射只能由管理员配）", err)
	}
	row, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	if row.WeComUserID != before {
		t.Fatalf("403 之后 wecom_user_id 仍被改了：%q → %q", before, row.WeComUserID)
	}

	// 混着带（on_duty + wecom_user_id）同样整体拒绝 —— 不能靠"混着带"绕过。
	onDuty := true
	_, err = h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), self.ID,
		TechnicianPatch{OnDuty: &onDuty, WeComUserID: &wecom})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 同时带 on_duty + wecom_user_id err = %v, want 403", err)
	}
}

// TestPatchWeComUserIDOnlyIsNotEmpty：只有 wecom_user_id 的 PATCH 不能被当成空 body。
func TestPatchWeComUserIDOnlyIsNotEmpty(t *testing.T) {
	h := newTechnicianHarness(t)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	wecom := "zhangsan"
	if _, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID,
		TechnicianPatch{WeComUserID: &wecom}); err != nil {
		t.Fatalf("只带 wecom_user_id 的 PATCH 被当成空 body 拒了：%v", err)
	}
	if (TechnicianPatch{WeComUserID: &wecom}).IsEmpty() {
		t.Fatal("IsEmpty 漏了 WeComUserID：这个字段会被 400 no updatable field 挡在门外")
	}
}
