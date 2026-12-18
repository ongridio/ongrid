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

	t.Run("S 显式传 Domains 内但无角色的中心 → 现状记录：放行（requireCodeCentre 只看 Domains）", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		sc := qaO10SectionScope()
		v, err := h.svc.CreateCodeRequest(ctx, sc, qaO10Input(qaO10DomA))
		if err != nil {
			// 这条断言记录的是**既有**语义（未改动）：显式 dom 走 requireDomain
			// → domAllowed，判据是 Domains 而不是 MechopsRoles。若将来收紧成
			// "按角色中心"，这里会红 —— 那时应该同步 PRD / 设计，而不是静默改。
			t.Fatalf("显式 dom=本组织中心被拒：%v（若有意收紧，请更新本用例与设计）", err)
		}
		if v.Dom != qaO10DomA {
			t.Errorf("dom = %q, want %q（显式给的必须原样采用）", v.Dom, qaO10DomA)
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

	t.Run("显式 dom 两端带空白 → 去空白后按显式中心处理", func(t *testing.T) {
		h := newCodeRequestHarness(t)
		v, err := h.svc.CreateCodeRequest(ctx, qaO10SectionScope(), qaO10Input("  "+qaO10DomA+" "))
		if err != nil {
			t.Fatalf("带空白的显式 dom 被拒：%v", err)
		}
		if v.Dom != qaO10DomA {
			t.Errorf("dom = %q, want %q", v.Dom, qaO10DomA)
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
