package mechops

// ---------------------------------------------------------------------------
// r3 / QA-1 的**独立**验收（QA）：写路径的"中心 + 该中心写角色"两步判据
//
// docs/15 §2.2 / 主理人裁定：`requireCodeCentre` 从"只判 Domains"收紧为
//
//	① !domAllowed(sc, dom)            → 403 code_dom_forbidden（文案=换一个中心）
//	② 超管豁免；否则 RoleIn(dom) ∈ {A, S} → 否则 403（文案=找该中心管理员要角色）
//
// 四个写路径共用这一处：建单 / 改单 / 提交 / 取消（读、查、审批、导出与字典不动）。
//
// 本文件与工程师的 `TestRequireCodeCentreRoles`（表驱动直调 requireCodeCentre）
// 不共享任何夹具：这里走**真实的用例入口**（Create/Update/Submit/Cancel），
// 用自己的中心码（dom:qa-r3-*）与自己的 Scope 形状，逐路径断言"拒绝方无副作用"
// 与"错误类型/业务码/deny_code/文案/center/target"六件套。
//
// 六组断言：
//
//	① Domains 内但该中心无角色            → 403（无角色文案 + out_of_center）
//	② 该中心是 V（只读）                  → 403（判据是 {A, S}，不是「有角色」）
//	③ 该中心是 A 或 S                     → 通过
//	④ 超管（IsSuperuser）跨中心            → 通过
//	⑤ 越界 dom                            → 403 且**先于**角色判断（越界文案）
//	⑥ MechopsRoles 为空 → 回退 Scope.Role（旧 scope / H5 令牌 / 老夹具兼容）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	qaR3DomA = "dom:qa-r3-1" // 调用者 Domains 内、但可能没有 mechops 角色
	qaR3DomB = "dom:qa-r3-2" // 调用者真正持有 mechops 角色的中心
	qaR3DomX = "dom:qa-r3-9" // 调用者完全无权（越界）
)

// qaR3Roles 是"某中心的 mechops 角色"的形状构造器（平台角色一律给 member：
// 平台角色不参与 mechops 判据，避免把两套口径混在一个断言里）。
func qaR3Scope(memberOf []string, roles map[string]string) Scope {
	return Scope{
		UserID: 920000, UserName: "QA r3", Role: "member",
		Domains: memberOf, MechopsRoles: roles,
	}
}

// qaR3Input 是一份最小合法的建单入参（字段校验全过，只让 dom 与权限说话）。
func qaR3Input(dom string) CodeRequestInput {
	q := 1
	return CodeRequestInput{
		Dom: dom, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "QA r3 中心角色验收",
	}
}

// qaR3Seed 在指定中心建一张草稿（用"该中心是 A"的身份建，建单本人不参与后续断言）。
func qaR3Seed(t *testing.T, h *codeRequestHarness, dom string, qty int) *CodeRequestView {
	t.Helper()
	seeder := qaR3Scope([]string{dom}, map[string]string{dom: RoleAdmin})
	q := qty
	v, err := h.svc.CreateCodeRequest(context.Background(), seeder, CodeRequestInput{
		Dom: dom, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "QA r3 造数据",
	})
	if err != nil {
		t.Fatalf("seed draft in %s: %v", dom, err)
	}
	return v
}

// qaR3WantCentreDeny 断言这个错误就是 QA-1 的 403：业务码 CODE_DOM_FORBIDDEN、
// deny_code 落在闭集里的 out_of_center、center 是目标中心、文案是期望的那一条
// （"越界"与"无角色"必须能分辨 —— 两条的下一步动作不同）。
func qaR3WantCentreDeny(t *testing.T, err error, wantCenter, wantMsgPart, forbidMsgPart, wantTargetID string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want 403 code_dom_forbidden(center=%s)，got nil", wantCenter)
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Errorf("err = %v, want 403（这是权限事实，不是入参问题）", err)
	}
	if !errors.Is(err, errs.ErrForbidden) {
		t.Errorf("err = %v, want errs.ErrForbidden", err)
	}
	if !errors.Is(err, ErrCodeDomForbidden) {
		t.Errorf("err = %v, want ErrCodeDomForbidden（业务码不因收紧而新增）", err)
	}
	var fe *codeForbiddenError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want *codeForbiddenError", err)
	}
	if fe.Sentinel != ErrCodeDomForbidden {
		t.Errorf("Sentinel = %v, want ErrCodeDomForbidden", fe.Sentinel)
	}
	if fe.Code != DenyOutOfCenter {
		t.Errorf("deny_code = %q, want %q（闭集不扩第 6 值）", fe.Code, DenyOutOfCenter)
	}
	if fe.Center != wantCenter {
		t.Errorf("deny center = %q, want %q", fe.Center, wantCenter)
	}
	if fe.TargetType != TargetCodeRequest {
		t.Errorf("target_type = %q, want %q", fe.TargetType, TargetCodeRequest)
	}
	if fe.TargetID != wantTargetID {
		t.Errorf("target_id = %q, want %q", fe.TargetID, wantTargetID)
	}
	if !strings.Contains(fe.Message, wantMsgPart) {
		t.Errorf("message = %q, want 含 %q", fe.Message, wantMsgPart)
	}
	if forbidMsgPart != "" && strings.Contains(fe.Message, forbidMsgPart) {
		t.Errorf("message = %q 混进了 %q（越界与无角色两条文案必须能分辨）", fe.Message, forbidMsgPart)
	}
}

// --- ① 建单路径 -------------------------------------------------------------

// TestQAR3CentreRoleCreatePath 覆盖建单（Create）这一条写路径。
func TestQAR3CentreRoleCreatePath(t *testing.T) {
	ctx := context.Background()

	t.Run("Domains 内但该中心无角色 → 403 且一条都没落库", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomB: RoleSection})
		before := len(h.repo.requests)

		v, err := h.svc.CreateCodeRequest(ctx, sc, qaR3Input(qaR3DomA))
		if v != nil {
			t.Errorf("失败路径不该返回视图：%+v", v)
		}
		qaR3WantCentreDeny(t, err, qaR3DomA, "没有机电运维写角色", "只能操作本中心", "")
		if got := len(h.repo.requests); got != before {
			t.Errorf("失败路径不该落库：requests %d → %d", before, got)
		}
	})

	t.Run("该中心是 V（只读）→ 403（判据是 {A, S}）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := qaR3Scope([]string{qaR3DomA, qaR3DomB},
			map[string]string{qaR3DomA: RoleViewer, qaR3DomB: RoleSection})
		_, err := h.svc.CreateCodeRequest(ctx, sc, qaR3Input(qaR3DomA))
		qaR3WantCentreDeny(t, err, qaR3DomA, "没有机电运维写角色", "只能操作本中心", "")
	})

	t.Run("该中心是 A 或 S → 通过", func(t *testing.T) {
		for name, role := range map[string]string{"该中心是 S": RoleSection, "该中心是 A": RoleAdmin} {
			t.Run(name, func(t *testing.T) {
				h := newCodeRequestHarness(t)
				sc := qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomA: role})
				v, err := h.svc.CreateCodeRequest(ctx, sc, qaR3Input(qaR3DomA))
				if err != nil {
					t.Fatalf("该中心持有 %s 却被拒：%v", role, err)
				}
				if v.Dom != qaR3DomA {
					t.Errorf("dom = %q, want %q", v.Dom, qaR3DomA)
				}
			})
		}
	})

	t.Run("超管跨中心 → 通过（IsSuperuser 豁免）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		// 超管的 Domains 可以为空（AllDomains 由 IsSuperuser 给出），显式传 dom 即可。
		sc := Scope{UserID: 920001, UserName: "QA 超管", Role: RoleAdmin, IsSuperuser: true}
		v, err := h.svc.CreateCodeRequest(ctx, sc, qaR3Input(qaR3DomX))
		if err != nil {
			t.Fatalf("超管跨中心被拒：%v", err)
		}
		if v.Dom != qaR3DomX {
			t.Errorf("dom = %q, want %q", v.Dom, qaR3DomX)
		}
	})

	t.Run("显式越界中心 → 403 且不被角色判据改写", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		// 角色表里甚至有 domX 的角色，但 domX **不在 Domains** —— 越界先于角色。
		sc := qaR3Scope([]string{qaR3DomB},
			map[string]string{qaR3DomB: RoleSection, qaR3DomX: RoleSection})
		before := len(h.repo.requests)

		_, err := h.svc.CreateCodeRequest(ctx, sc, qaR3Input(qaR3DomX))
		if err == nil {
			t.Fatal("越界建单成功了")
		}
		// 建单的越界在 resolveCodeRequestDom → requireDomain（O-10 的既有路径）就被拒，
		// 拿到的是那个 403（*DenyError{out_of_center}，业务码是通用的 mechops.forbidden），
		// **不是** requireCodeCentre 的 code_dom_forbidden —— 两条路径的 403 业务码
		// 不同是既有事实（docs/15 §2.2 的「越界 → code_dom_forbidden」只在
		// 改单/提交/取消这三条路径上成立）。这里断言的是"它仍然是越界拒绝"。
		if !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want errs.ErrForbidden（403）", err)
		}
		var de *DenyError
		if !errors.As(err, &de) {
			t.Fatalf("err = %v, want *DenyError（越界拒绝，不是入参 400）", err)
		}
		if de.Code != DenyOutOfCenter || de.Center != qaR3DomX {
			t.Errorf("deny = {%q, %q}, want {out_of_center, %s}", de.Code, de.Center, qaR3DomX)
		}
		if strings.Contains(err.Error(), "没有机电运维写角色") {
			t.Errorf("err = %v 被改写成了无角色文案（越界必须仍然报越界）", err)
		}
		if got := len(h.repo.requests); got != before {
			t.Errorf("失败路径不该落库：requests %d → %d", before, got)
		}
	})

	t.Run("MechopsRoles 为空 → 回退 Scope.Role（旧 scope 兼容）", func(t *testing.T) {
		// 老夹具 / off 档 / H5 的 mechops_field 令牌都是"只有一份角色信息"的形态。
		cases := map[string]struct {
			sc      Scope
			wantErr bool
		}{
			"Role=mechops_section + 两中心": {
				sc: Scope{UserID: 920010, UserName: "旧 S", Role: RoleSection,
					Domains: []string{qaR3DomA, qaR3DomB}},
				wantErr: false,
			},
			"Role=mechops_admin": {
				sc:      Scope{UserID: 920011, UserName: "旧 A", Role: RoleAdmin, Domains: []string{qaR3DomA}},
				wantErr: false,
			},
			"Role=mechops_viewer（只读，仍不得写）": {
				sc:      Scope{UserID: 920012, UserName: "旧 V", Role: RoleViewer, Domains: []string{qaR3DomA}},
				wantErr: true,
			},
			"Role=mechops_field（现场端，不得写）": {
				sc:      Scope{UserID: 920013, UserName: "旧 F", Role: RoleField, Domains: []string{qaR3DomA}},
				wantErr: true,
			},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				h := newCodeRequestHarness(t)
				v, err := h.svc.CreateCodeRequest(ctx, c.sc, qaR3Input(qaR3DomA))
				if !c.wantErr {
					if err != nil {
						t.Fatalf("单值回退的 %s 被拒（旧 scope 不兼容了）：%v", c.sc.Role, err)
					}
					if v.Dom != qaR3DomA {
						t.Errorf("dom = %q, want %q", v.Dom, qaR3DomA)
					}
					return
				}
				qaR3WantCentreDeny(t, err, qaR3DomA, "没有机电运维写角色", "只能操作本中心", "")
			})
		}
	})
}

// --- ② 改单 / 提交 / 取消三条路径 -------------------------------------------

// TestQAR3CentreRoleUpdateSubmitCancelPaths 把 ① 的判据在另外三个写路径上重跑：
// requireCodeCentre 是同一个函数，但**每条路径都必须走到它**（漏一条就是一个洞）。
func TestQAR3CentreRoleUpdateSubmitCancelPaths(t *testing.T) {
	ctx := context.Background()

	// 三个写路径共用的调用窗口：都返回 (view, err)，成功与否看 err。
	type pathCase struct {
		name string
		call func(t *testing.T, h *codeRequestHarness, sc Scope, id uint64) error
	}
	paths := []pathCase{
		{
			name: "改单",
			call: func(t *testing.T, h *codeRequestHarness, sc Scope, id uint64) error {
				t.Helper()
				_, err := h.svc.UpdateCodeRequest(ctx, sc, id, CodeRequestInput{Purpose: "改用途（QA r3）"})
				return err
			},
		},
		{
			name: "提交",
			call: func(t *testing.T, h *codeRequestHarness, sc Scope, id uint64) error {
				t.Helper()
				_, err := h.svc.SubmitCodeRequest(ctx, sc, id)
				return err
			},
		},
		{
			name: "取消",
			call: func(t *testing.T, h *codeRequestHarness, sc Scope, id uint64) error {
				t.Helper()
				_, err := h.svc.CancelCodeRequest(ctx, sc, id)
				return err
			},
		},
	}

	// 拒绝的情形：每一条都必须 403 + 无副作用。
	denyCases := []struct {
		name       string
		sc         Scope
		wantMsg    string
		forbidMsg  string
		denyCenter string
	}{
		{
			name: "Domains 内但该中心无角色",
			sc:   qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomB: RoleSection}),
			// 无角色文案；绝不能是越界文案（越界先判，能走到这里说明 dom 是允许的）。
			wantMsg: "没有机电运维写角色", forbidMsg: "只能操作本中心", denyCenter: qaR3DomA,
		},
		{
			name: "该中心是 V（只读）",
			sc: qaR3Scope([]string{qaR3DomA, qaR3DomB},
				map[string]string{qaR3DomA: RoleViewer, qaR3DomB: RoleSection}),
			wantMsg: "没有机电运维写角色", forbidMsg: "只能操作本中心", denyCenter: qaR3DomA,
		},
		{
			name:    "越界（Domains 内只有 B，单在 A）→ 越界先于角色",
			sc:      qaR3Scope([]string{qaR3DomB}, map[string]string{qaR3DomB: RoleSection, qaR3DomA: RoleSection}),
			wantMsg: "只能操作本中心", forbidMsg: "没有机电运维写角色", denyCenter: qaR3DomA,
		},
	}

	for _, p := range paths {
		for _, c := range denyCases {
			t.Run(p.name+"/"+c.name+" → 403 无副作用", func(t *testing.T) {
				h := newCodeRequestHarness(t)
				v := qaR3Seed(t, h, qaR3DomA, 1)

				err := p.call(t, h, c.sc, v.ID)
				qaR3WantCentreDeny(t, err, c.denyCenter, c.wantMsg, c.forbidMsg, uitoa(v.ID))

				// 拒绝方无副作用：状态、用途、草稿都没被动过。
				stored := h.repo.requests[v.ID]
				if stored == nil {
					t.Fatalf("库里没有 id=%d 的申请单", v.ID)
				}
				if stored.Status != CodeRequestDraft {
					t.Errorf("status = %q, want draft（被拒的写路径不该改状态）", stored.Status)
				}
				if stored.Purpose != "QA r3 造数据" {
					t.Errorf("purpose = %q, want 原值（被拒的写路径不该改内容）", stored.Purpose)
				}
			})
		}
	}

	// 通过的情形：A / S / 超管 / 单值回退。
	allowCases := []struct {
		name string
		sc   Scope
	}{
		{"该中心是 S", qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomA: RoleSection})},
		{"该中心是 A", qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomA: RoleAdmin})},
		{"超管", Scope{UserID: 920002, UserName: "QA 超管", Role: RoleAdmin, IsSuperuser: true}},
		{"MechopsRoles 为空 → 回退 Scope.Role", Scope{UserID: 920003, UserName: "旧 S", Role: RoleSection,
			Domains: []string{qaR3DomA, qaR3DomB}}},
	}
	for _, p := range paths {
		for _, c := range allowCases {
			t.Run(p.name+"/"+c.name+" → 通过", func(t *testing.T) {
				h := newCodeRequestHarness(t)
				v := qaR3Seed(t, h, qaR3DomA, 1)
				if err := p.call(t, h, c.sc, v.ID); err != nil {
					t.Fatalf("该中心有写角色（%s）却被拒：%v", c.name, err)
				}
			})
		}
	}
}

// TestQAR3CentreRolePrecedence 把"越界先于角色"钉在判据函数本身上：两个分支
// 都是 403 + out_of_center，但文案与触发条件不同，顺序反了就会被这条抓到。
func TestQAR3CentreRolePrecedence(t *testing.T) {
	// 角色表里有 domX 的 S 角色，但 domX 不在 Domains → 必须报越界。
	crossed := qaR3Scope([]string{qaR3DomB},
		map[string]string{qaR3DomB: RoleSection, qaR3DomX: RoleSection})
	err := requireCodeCentre(crossed, qaR3DomX, "7")
	if err == nil {
		t.Fatal("越界被放行")
	}
	qaR3WantCentreDeny(t, err, qaR3DomX, "只能操作本中心", "没有机电运维写角色", "7")

	// 同一个中心、Domains 内有、角色是 V → 必须是"无角色"那条，而不是越界。
	viewer := qaR3Scope([]string{qaR3DomA}, map[string]string{qaR3DomA: RoleViewer})
	err = requireCodeCentre(viewer, qaR3DomA, "8")
	qaR3WantCentreDeny(t, err, qaR3DomA, "没有机电运维写角色", "只能操作本中心", "8")
}

// TestQAR3CentreRoleDoesNotTouchReadPaths：把"不动读路径"钉住。
//
// 收紧只发生在写路径：列表（domAllowed 是**筛选**语义，越界返回空集不是 403）、
// 审批（另有 codeApproverAllowed）、导出与字典都不该被这次收紧波及。这一条
// 用"无角色的 S 仍能列出本中心的单"与"仍能被 A 审批"两个正面证据表达。
func TestQAR3CentreRoleDoesNotTouchReadPaths(t *testing.T) {
	ctx := context.Background()
	h := newCodeRequestHarness(t)
	v := qaR3Seed(t, h, qaR3DomA, 1)

	// 读：无角色中心仍能列出（筛选语义，不是 403）。
	noRole := qaR3Scope([]string{qaR3DomA, qaR3DomB}, map[string]string{qaR3DomB: RoleSection})
	list, total, err := h.svc.ListCodeRequests(ctx, noRole, CodeRequestFilter{Dom: qaR3DomA})
	if err != nil {
		t.Fatalf("ListCodeRequests: %v（读路径不该被 QA-1 收紧）", err)
	}
	if total != 1 || len(list) != 1 {
		t.Fatalf("列表 = %d 条 (total=%d), want 1 条（dom 过滤是筛选语义）", len(list), total)
	}

	// 审批：仍由 codeApproverAllowed（该中心是 A）决定，与写路径判据无关。
	if _, err := h.svc.SubmitCodeRequest(ctx, qaR3Scope([]string{qaR3DomA},
		map[string]string{qaR3DomA: RoleSection}), v.ID); err != nil {
		t.Fatalf("本中心 S 提交失败：%v", err)
	}
	// 审批人换一个 UserID：四眼原则（approver == applicant）会在状态之前拒。
	approver := Scope{UserID: 920099, UserName: "QA r3 审批人", Role: "member",
		Domains: []string{qaR3DomA}, MechopsRoles: map[string]string{qaR3DomA: RoleAdmin}}
	if _, err := h.svc.ApproveCodeRequest(ctx, approver, v.ID); err != nil {
		t.Fatalf("本中心 A 审批失败：%v", err)
	}
}
