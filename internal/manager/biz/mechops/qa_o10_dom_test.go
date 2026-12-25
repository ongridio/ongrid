package mechops

// ---------------------------------------------------------------------------
// UAT-07 B / O-10 独立验证（QA）—— 编码申请建单的 dom 派生口径
//
// 与工程师的 TestCreateCodeRequestDomResolution **不共享夹具常量**：这里用
// 自己的中心码 dom:qa-1 / dom:qa-2 / dom:qa-3（工程师的是 dom:1 / dom:9），
// 形状与 47 灰度实测一致：
//
//	S：平台组织授权两个中心（dom:qa-1 只是 member），mechops 角色只在 dom:qa-2
//	→ 提交体不带 dom 时必须能建单，且落库 dom == dom:qa-2（O-10 的修复点）。
//
// 同时把三条"不能被这次兜底顺手放宽"的边界单独钉住：
//
//	① 显式传越权中心 → 403 且**不被兜底掩盖**（校验的是 DenyError 而不只是 err != nil）；
//	② resolveWriteDom / singleCentre 本体一字未改（库位 / 巡检计划的写路径）；
//	③ UpdateCodeRequest 不移动中心（PATCH 的 dom 被忽略，不是"改单即搬家"）。
//
// r3 收紧（docs/15 §2.4 / QA-1，2026-12-18）：requireCodeCentre 从"只判 Domains"
// 收紧为「domAllowed 且（超管 或 该中心 RoleIn ∈ {A, S}）」。本文件的两条现状
// 记录用例随之反转/换码：
//
//	· 「S 显式传 Domains 内但无角色的中心」→ 从放行改为 403 code_dom_forbidden；
//	· 「显式 dom 两端带空白」→ 钉子换成有角色的中心，并补一条"去空白后仍 403"；
//	· 另补「该中心是 A / S → 通过」与「该中心只有 V → 403」，使文件自洽。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// QA 自己的中心码（不复用工程师的 crDomA / crDomB）。
	qaO10DomA = "dom:qa-1" // S 只有平台组织关系（member），无 mechops 角色
	qaO10DomB = "dom:qa-2" // S 持有 mechops_section 的唯一中心
	qaO10DomX = "dom:qa-3" // S 完全无权
	qaO10DomZ = "dom:qa-9" // 有角色但不在 Domains 里（脏数据 / 组织已摘）
)

// qaO10SectionScope 是 47 实测的 S 形状：两个授权中心 + 一个 mechops 角色中心。
func qaO10SectionScope() Scope {
	return Scope{
		UserID: 7001, UserName: "验收 S（QA 独立）", Role: "member",
		Domains:      []string{qaO10DomA, qaO10DomB},
		MechopsRoles: map[string]string{qaO10DomB: RoleSection},
	}
}

// qaO10Input 是一份最小合法的建单入参（字段校验全过，只让 dom 说话）。
func qaO10Input(dom string) CodeRequestInput {
	q := 1
	return CodeRequestInput{
		Dom: dom, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "QA 独立验证",
	}
}

// qaO10Fail 断言"这一次建单必须失败、且一条都没落库"。
func qaO10Fail(t *testing.T, h *codeRequestHarness, sc Scope, dom string) error {
	t.Helper()
	before := len(h.repo.requests)
	v, err := h.svc.CreateCodeRequest(context.Background(), sc, qaO10Input(dom))
	if err == nil {
		t.Fatalf("dom=%q 不该建单成功：%+v", dom, v)
	}
	if v != nil {
		t.Errorf("失败路径不该返回视图：%+v", v)
	}
	if got := len(h.repo.requests); got != before {
		t.Errorf("失败路径不该落库：requests %d → %d", before, got)
	}
	return err
}

func TestQAO10CodeRequestDomDerivation(t *testing.T) {
	ctx := context.Background()

	t.Run("S 双中心 + 唯一 mechops 角色中心 → 建单成功且 dom 落在角色中心", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := qaO10SectionScope()
		v, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(""))
		if err != nil {
			t.Fatalf("O-10 未修好：Web 表单（不传 dom）建单仍然失败：%v", err)
		}
		if v.Dom != qaO10DomB {
			t.Fatalf("dom = %q, want %q（唯一 mechops 角色中心）", v.Dom, qaO10DomB)
		}
		// sys_org 缺省跟 dom：派生出的中心必须一路写进单子，否则列表按中心筛不出来。
		if v.SysOrg != qaO10DomB {
			t.Errorf("sys_org = %q, want %q", v.SysOrg, qaO10DomB)
		}
		// 落库的就是返回的那个（不是"响应里补了一个、库里还是空"）。
		stored, ok := h.repo.requests[v.ID]
		if !ok {
			t.Fatalf("库里没有 id=%d 的申请单", v.ID)
		}
		if stored.Dom != qaO10DomB {
			t.Errorf("落库 dom = %q, want %q", stored.Dom, qaO10DomB)
		}
	})

	// r3 收紧（docs/15 §2.4 / QA-1）：显式 dom 走 requireDomain → domAllowed，
	// **然后**还要过"该中心里的写角色"（RoleIn(dom) ∈ {A, S}）。本用例原先钉的
	// 是"只看 Domains"的现状放行，按新口径反转成 403 —— 那条注释当时就写明了
	// "若将来收紧成按角色中心，这里会红 → 应同步设计而不是静默改"。
	t.Run("S 显式传 Domains 内但无角色的中心 → 403 code_dom_forbidden（r3 收紧）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := qaO10SectionScope()
		err := qaO10Fail(t, h, sc, qaO10DomA)
		if errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("无角色中心被报成 400 invalid：%v（这是权限事实，不是入参问题）", err)
		}
		if !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want errs.ErrForbidden（403）", err)
		}
		// 业务码与 deny_code 都不新增：同一个 ErrCodeDomForbidden、同一个闭集值
		// out_of_center（deny.go 的 5 值闭集是 T-51 契约）。
		if !errors.Is(err, ErrCodeDomForbidden) {
			t.Errorf("err = %v, want ErrCodeDomForbidden", err)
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
		if fe.Center != qaO10DomA {
			t.Errorf("deny center = %q, want %q", fe.Center, qaO10DomA)
		}
		if fe.TargetType != TargetCodeRequest {
			t.Errorf("target_type = %q, want %q", fe.TargetType, TargetCodeRequest)
		}
		// 文案必须是"无角色"那条，不是"越界"那条：两条的下一步动作不同
		// （换中心 vs 找该中心管理员要角色）。
		if !strings.Contains(fe.Message, "没有机电运维写角色") {
			t.Errorf("message = %q, want 含「没有机电运维写角色」", fe.Message)
		}
		if strings.Contains(fe.Message, "只能操作本中心") {
			t.Errorf("message = %q 与越界文案混了（两句的下一步动作不同，必须能分辨）", fe.Message)
		}
	})

	t.Run("S 显式传越权中心 → 403 且不被兜底掩盖", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		err := qaO10Fail(t, h, qaO10SectionScope(), qaO10DomX)
		if errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("越界被报成 400 invalid：%v（越界就是 403，不能被「派生不出」的兜底顶掉）", err)
		}
		if !errors.Is(err, errs.ErrForbidden) {
			t.Fatalf("err = %v, want errs.ErrForbidden", err)
		}
		var de *DenyError
		if !errors.As(err, &de) || de.Code != DenyOutOfCenter {
			t.Errorf("err = %v, want *DenyError{out_of_center}（审计按 deny_code 分组）", err)
		}
		if de.Center != qaO10DomX {
			t.Errorf("deny center = %q, want %q", de.Center, qaO10DomX)
		}
	})

	// "显式 dom 两端带空白 → 去空白后按显式中心处理"：钉子换成**有角色**的中心
	// （qaO10DomB，见 docs/15 §2.4 第 3 行）—— 否则 r3 收紧后这里会因为"无角色"
	// 而 403，"去空白"这条就没人钉了。
	t.Run("显式 dom 两端带空白 → 去空白后按显式中心处理", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		v, err := h.svc.CreateCodeRequest(ctx, qaO10SectionScope(), qaO10Input("  "+qaO10DomB+" "))
		if err != nil {
			t.Fatalf("带空白的显式 dom（有角色的中心）被拒：%v", err)
		}
		if v.Dom != qaO10DomB {
			t.Errorf("dom = %q, want %q（去空白后按显式中心处理）", v.Dom, qaO10DomB)
		}
	})

	t.Run("带空白的显式 dom 落在无角色中心 → 403 且 deny 里是去空白后的中心", func(t *testing.T) {
		// 去空白发生在 requireDomain/requireCodeCentre **之前**：所以 deny 的
		// center 必须是不带空格的那个值（否则审计里按中心分组会多出一批脏 key）。
		h := newCodeRequestHarness(t)
		err := qaO10Fail(t, h, qaO10SectionScope(), "  "+qaO10DomA+" ")
		if !errors.Is(err, ErrCodeDomForbidden) {
			t.Fatalf("err = %v, want ErrCodeDomForbidden", err)
		}
		var fe *codeForbiddenError
		if !errors.As(err, &fe) {
			t.Fatalf("err = %v, want *codeForbiddenError", err)
		}
		if fe.Center != qaO10DomA {
			t.Errorf("deny center = %q, want %q（去空白后的值）", fe.Center, qaO10DomA)
		}
		if fe.Code != DenyOutOfCenter {
			t.Errorf("deny_code = %q, want %q", fe.Code, DenyOutOfCenter)
		}
	})

	// 反向的一半：同一形状的 S，把 mechops 角色放到显式传的那个中心上 → 通过。
	// 与上面两条一起才构成"403 是因为没角色，不是因为显式传了 dom"。
	t.Run("该中心持有 A 或 S → 通过（显式 dom 仍原样采用）", func(t *testing.T) {
		roleScopes := map[string]Scope{
			"该中心是 S": {
				UserID: 7011, UserName: "验收 S（显式中心有角色）", Role: "member",
				Domains:      []string{qaO10DomA, qaO10DomB},
				MechopsRoles: map[string]string{qaO10DomA: RoleSection},
			},
			"该中心是 A": {
				UserID: 7012, UserName: "验收 A（显式中心有角色）", Role: "member",
				Domains:      []string{qaO10DomA, qaO10DomB},
				MechopsRoles: map[string]string{qaO10DomA: RoleAdmin},
			},
		}
		for name, sc := range roleScopes {
			t.Run(name, func(t *testing.T) {
				h := newCodeRequestHarness(t)
				v, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(qaO10DomA))
				if err != nil {
					t.Fatalf("该中心有写角色却被拒：%v", err)
				}
				if v.Dom != qaO10DomA {
					t.Errorf("dom = %q, want %q（显式给的必须原样采用）", v.Dom, qaO10DomA)
				}
			})
		}
	})

	// 该中心是 V（只读）：有角色但拿不到写面 → 同样 403（r3 口径是 {A, S}，
	// 不是 `RoleIn(dom) != ""`）。
	t.Run("该中心只有 V（只读）→ 403（判据是 {A, S}，不是「有角色」）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7013, UserName: "混角色（该中心 V）", Role: "member",
			Domains:      []string{qaO10DomA, qaO10DomB},
			MechopsRoles: map[string]string{qaO10DomA: RoleViewer, qaO10DomB: RoleSection},
		}
		err := qaO10Fail(t, h, sc, qaO10DomA)
		if !errors.Is(err, ErrCodeDomForbidden) {
			t.Fatalf("err = %v, want ErrCodeDomForbidden（V 在该中心也算「有角色」，但拿不到写面）", err)
		}
		var fe *codeForbiddenError
		if !errors.As(err, &fe) || fe.Code != DenyOutOfCenter || fe.Center != qaO10DomA {
			t.Errorf("err = %v, want *codeForbiddenError{out_of_center, %s}", err, qaO10DomA)
		}
	})

	t.Run("dom 只有空白 → 视作未传，走派生", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		v, err := h.svc.CreateCodeRequest(ctx, qaO10SectionScope(), qaO10Input("   "))
		if err != nil {
			t.Fatalf("空白 dom 应视作未传：%v", err)
		}
		if v.Dom != qaO10DomB {
			t.Errorf("dom = %q, want %q", v.Dom, qaO10DomB)
		}
	})

	t.Run("超管（IsSuperuser）不参与角色中心派生 → 400", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 1, UserName: "平台 admin", Role: RoleAdmin,
			Domains: []string{qaO10DomA, qaO10DomB}, IsSuperuser: true,
			// 就算超管身上也带了一张"唯一角色"地图，也不能拿它当中心归属的答案。
			MechopsRoles: map[string]string{qaO10DomB: RoleSection},
		}
		err := qaO10Fail(t, h, sc, "")
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want errs.ErrInvalid(400)", err)
		}
		if !strings.Contains(err.Error(), "dom is required") {
			t.Errorf("文案变了：%q（前端按文案兜底提示）", err.Error())
		}
	})

	t.Run("无 Domains 的 admin（AllDomains 第二条）→ 400", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{UserID: 2, UserName: "admin", Role: "admin"}
		if err := qaO10Fail(t, h, sc, ""); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want errs.ErrInvalid", err)
		}
	})

	t.Run("两个中心都有 mechops 角色 → 400（不替人挑一个）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7002, UserName: "双角色", Role: "member",
			Domains:      []string{qaO10DomA, qaO10DomB},
			MechopsRoles: map[string]string{qaO10DomA: RoleSection, qaO10DomB: RoleViewer},
		}
		err := qaO10Fail(t, h, sc, "")
		if !errors.Is(err, errs.ErrInvalid) || !strings.Contains(err.Error(), "dom is required") {
			t.Fatalf("err = %v, want 400 且含 dom is required", err)
		}
	})

	t.Run("唯一角色中心不在 Domains 内 → 400（不是 403）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7003, UserName: "角色中心未授权", Role: "member",
			Domains:      []string{qaO10DomA, qaO10DomB},
			MechopsRoles: map[string]string{qaO10DomZ: RoleSection},
		}
		err := qaO10Fail(t, h, sc, "")
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want errs.ErrInvalid（派生出一个自己无权落单的中心会变成 403）", err)
		}
	})

	t.Run("角色值为空白不算角色 → 400", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7004, UserName: "空角色", Role: "member",
			Domains:      []string{qaO10DomA, qaO10DomB},
			MechopsRoles: map[string]string{qaO10DomB: "   "},
		}
		if err := qaO10Fail(t, h, sc, ""); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want errs.ErrInvalid", err)
		}
	})

	t.Run("两个角色中心但其中一个不在 Domains → 派生 Domains 内那个", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7005, UserName: "角色中心一内一外", Role: "member",
			Domains:      []string{qaO10DomA, qaO10DomB},
			MechopsRoles: map[string]string{qaO10DomB: RoleSection, qaO10DomZ: RoleViewer},
		}
		v, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(""))
		if err != nil {
			t.Fatalf("授权范围内的唯一角色中心应可派生：%v", err)
		}
		if v.Dom != qaO10DomB {
			t.Errorf("dom = %q, want %q", v.Dom, qaO10DomB)
		}
	})

	t.Run("零中心 + 零角色 → 400", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{UserID: 7006, UserName: "无中心", Role: "member"}
		if err := qaO10Fail(t, h, sc, ""); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("err = %v, want errs.ErrInvalid", err)
		}
	})

	t.Run("单中心非超管 → 仍走原 singleCentre 派生（行为一字未变）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := Scope{
			UserID: 7007, UserName: "单中心", Role: RoleSection,
			Domains: []string{qaO10DomA}, MechopsRoles: map[string]string{qaO10DomA: RoleSection},
		}
		v, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(""))
		if err != nil {
			t.Fatalf("单中心派生失败：%v", err)
		}
		if v.Dom != qaO10DomA {
			t.Errorf("dom = %q, want %q", v.Dom, qaO10DomA)
		}
	})
}

// TestQAO10ResolveWriteDomStaysUntouched 是"库位 / 巡检计划的写路径一字未改"的
// 正面证据：同一份 S 形状的 Scope，resolveCodeRequestDom 能派生，而
// resolveWriteDom / singleCentre **必须仍然派生不出**（否则那两张表的 dom
// 会凭空落到某个中心，读面上的可见性跟着变）。
func TestQAO10ResolveWriteDomStaysUntouched(t *testing.T) {
	sc := qaO10SectionScope()

	if der, err := resolveCodeRequestDom(sc, ""); err != nil || der != qaO10DomB {
		t.Fatalf("resolveCodeRequestDom(S, \"\") = (%q, %v), want (%q, nil)", der, err, qaO10DomB)
	}

	if got := singleCentre(sc); got != "" {
		t.Fatalf("singleCentre(S) = %q, want 空（len(Domains)==2）", got)
	}

	dom, err := resolveWriteDom(sc, "")
	if err == nil {
		t.Fatalf("resolveWriteDom(S, \"\") = %q, want 400（库位/巡检计划的写路径不能被 O-10 兜底放宽）", dom)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("resolveWriteDom(S, \"\") err = %v, want errs.ErrInvalid", err)
	}

	// 显式越界仍是 403 out_of_center。
	var de *DenyError
	if _, err := resolveWriteDom(sc, qaO10DomX); !errors.As(err, &de) || de.Code != DenyOutOfCenter {
		t.Fatalf("resolveWriteDom(S, 越界) err = %v, want *DenyError{out_of_center}", err)
	}

	// 单中心派生与超管分支照旧。
	single := Scope{UserID: 9, Domains: []string{qaO10DomA}}
	if d, err := resolveWriteDom(single, ""); err != nil || d != qaO10DomA {
		t.Fatalf("resolveWriteDom(单中心) = (%q, %v), want (%q, nil)", d, err, qaO10DomA)
	}
	if _, err := resolveWriteDom(Scope{UserID: 1, IsSuperuser: true}, ""); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("resolveWriteDom(超管, \"\") err = %v, want errs.ErrInvalid", err)
	}
}

// TestQAO10UpdateCodeRequestKeepsCentre：编辑不改中心。
//
// PATCH 的请求体里即使带了 dom，也只是被忽略（UpdateCodeRequest 不读 in.Dom）；
// 不带 dom 更不该触发任何派生 —— 所以两种 PATCH 之后 dom 都是原值。
func TestQAO10UpdateCodeRequestKeepsCentre(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	sc := qaO10SectionScope()

	draft, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(""))
	if err != nil {
		t.Fatalf("建单失败：%v", err)
	}
	if draft.Dom != qaO10DomB {
		t.Fatalf("建单 dom = %q, want %q", draft.Dom, qaO10DomB)
	}

	// ① PATCH 带另一个（有权的）中心 → 中心不动（想搬家不是改单能做出来的事）。
	out, err := h.svc.UpdateCodeRequest(ctx, sc, draft.ID, CodeRequestInput{Dom: qaO10DomA, Purpose: "改用途 1"})
	if err != nil {
		t.Fatalf("PATCH 带 dom 失败：%v", err)
	}
	if out.Dom != qaO10DomB {
		t.Errorf("带 dom 的 PATCH 后 dom = %q, want %q（中心不随编辑改）", out.Dom, qaO10DomB)
	}
	if out.Purpose != "改用途 1" {
		t.Errorf("purpose = %q, want 改用途 1", out.Purpose)
	}

	// ② PATCH 不带 dom（Web 表单的真实形态）→ 不被 400，中心不动。
	out2, err := h.svc.UpdateCodeRequest(ctx, sc, draft.ID, CodeRequestInput{Purpose: "改用途 2"})
	if err != nil {
		t.Fatalf("不带 dom 的 PATCH 失败（多中心不该拦编辑）：%v", err)
	}
	if out2.Dom != qaO10DomB {
		t.Errorf("不带 dom 的 PATCH 后 dom = %q, want %q", out2.Dom, qaO10DomB)
	}
	if out2.Purpose != "改用途 2" {
		t.Errorf("purpose = %q, want 改用途 2", out2.Purpose)
	}

	// ③ 落库值同样没被改动。
	stored := h.repo.requests[draft.ID]
	if stored == nil {
		t.Fatalf("库里没有 id=%d 的申请单", draft.ID)
	}
	if stored.Dom != qaO10DomB {
		t.Errorf("落库 dom = %q, want %q", stored.Dom, qaO10DomB)
	}

	// ④ 别的中心的人改这张单 → 403 CODE_DOM_FORBIDDEN（中心归属既是读的边界也是写的边界）。
	stranger := Scope{UserID: 7099, UserName: "别的中心", Role: RoleSection, Domains: []string{qaO10DomA}}
	if _, err := h.svc.UpdateCodeRequest(ctx, stranger, draft.ID, CodeRequestInput{Purpose: "越权改"}); !errors.Is(err, ErrCodeDomForbidden) {
		t.Fatalf("跨中心编辑 err = %v, want ErrCodeDomForbidden", err)
	}
}
