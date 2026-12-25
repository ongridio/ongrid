package mechops

// ---------------------------------------------------------------------------
// FR-108 / FR-109 用例层的**独立**边界验收（QA）
//
// 这一组只补"工程师用例没点名、但改错一次就会静默坏掉"的边界：
//
//	① qty 的 0 / 51 / 50 三点（0 与 51 是 400，50 是契约上限必须能建）；
//	② 审批的判定顺序：非 A 对**任何状态**都是 403（先角色），A 对 draft 才是
//	   409（再状态），自建自审是 403 CODE_SELF_APPROVAL（四眼在状态之前）；
//	③ code_state 空串 = 已赋码（存量行不能因为加了一列集体变草稿），
//	   而 pending 即使已经 installed 也进不了 in_service；
//	④ 取消真的清掉 pending 草稿；approved 不可取消；他域 S 不可取消；
//	⑤ overdue 只在 submitted 且超过阈值时为 true（边界用常量表达，不写死 2 天）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestQAFR109_QtyAndFieldBoundaries qty 的 0/51/50 与三个文本/码段边界。
func TestQAFR109_QtyAndFieldBoundaries(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	base := func(qty int) CodeRequestInput {
		q := qty
		return CodeRequestInput{
			Dom: crDomA, SystemCode: "XT5", EquCode: "SB010",
			EquPositionCode: "ST-T01", Qty: &q, Purpose: "边界验证",
		}
	}

	// ① 0 / -1 / 51 / 100 都是 400（ErrInvalid → mechops.invalid_argument）。
	for _, bad := range []int{0, -1, 51, 100} {
		if _, err := h.svc.CreateCodeRequest(ctx, h.section, base(bad)); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("qty=%d err = %v, want errs.ErrInvalid（400）", bad, err)
		}
	}
	// ② 50 是上限：必须能建，且建出来就是 50。
	max := 50
	v, err := h.svc.CreateCodeRequest(ctx, h.section, base(max))
	if err != nil {
		t.Fatalf("qty=50 被拒了：%v（50 是契约上限）", err)
	}
	if v.Qty != 50 {
		t.Errorf("qty 落库 = %d, want 50", v.Qty)
	}
	// ③ PATCH 到 51 同样拒（改与建共用同一套校验）。
	q51 := 51
	if _, err := h.svc.UpdateCodeRequest(ctx, h.section, v.ID, CodeRequestInput{Qty: &q51}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("PATCH qty=51 err = %v, want errs.ErrInvalid", err)
	}
	// ④ 三段码的形状：系统码闭集、名称码 SBnnn、位置码形态。
	for _, tc := range []struct {
		name string
		in   CodeRequestInput
	}{
		{"system_code 闭集外", CodeRequestInput{Dom: crDomA, SystemCode: "XT7", EquCode: "SB010", EquPositionCode: "ST-T01"}},
		{"equ_code 不像 SBnnn", CodeRequestInput{Dom: crDomA, SystemCode: "XT5", EquCode: "SB10", EquPositionCode: "ST-T01"}},
		{"equ_position_code 非法", CodeRequestInput{Dom: crDomA, SystemCode: "XT5", EquCode: "SB010", EquPositionCode: "ST T01"}},
		{"purpose 超长", CodeRequestInput{Dom: crDomA, SystemCode: "XT5", EquCode: "SB010",
			EquPositionCode: "ST-T01", Purpose: string(make([]byte, MaxPurposeLen+1))}},
	} {
		if _, err := h.svc.CreateCodeRequest(ctx, h.section, tc.in); !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("%s: err = %v, want errs.ErrInvalid", tc.name, err)
		}
	}
	// ⑤ 小写/带空白的码被归一到大写（同一张单的码段不会因为大小写建出两个号段）。
	lowered, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		Dom: crDomA, SystemCode: " xt5 ", EquCode: " sb010 ", EquPositionCode: " st-t01 ",
	})
	if err != nil {
		t.Fatalf("小写码建单失败：%v", err)
	}
	if lowered.SystemCode != "XT5" || lowered.EquCode != "SB010" || lowered.EquPositionCode != "ST-T01" {
		t.Errorf("归一化后 = (%q,%q,%q)", lowered.SystemCode, lowered.EquCode, lowered.EquPositionCode)
	}
}

// TestQAFR109_SeqExhaustionRefusesWholeBatch 号段只剩 1 个位置而单要 2 个号：
// 必须整单拒绝（400），不能"赋出第一个码、第二个卡住"。
func TestQAFR109_SeqExhaustionRefusesWholeBatch(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.repo.maxSeq["XT5-SB010-ST-T01-"] = MaxCodeSeq - 1 // 只剩 9999 一个位置

	draft := h.newDraft(t, h.section, 2)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	before := map[uint64]string{}
	for id, r := range h.repo.resources {
		before[id] = r.ResourceCode
	}
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("号段不足 err = %v, want errs.ErrInvalid（400，且不绕回 0001）", err)
	}
	// 一个码都没落：草稿还是原来的占位码。
	for id, r := range h.repo.resources {
		if want, ok := before[id]; ok && r.ResourceCode != want {
			t.Errorf("草稿 %d 的主码被改成了 %q（want %q）—— 号段不足时必须整单不动", id, r.ResourceCode, want)
		}
	}
	if got, err := h.svc.GetCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("get: %v", err)
	} else if got.Status != CodeRequestSubmitted {
		t.Errorf("号段不足后申请单状态 = %q, want 仍 submitted", got.Status)
	}

	// 只剩 1 个位置、单要 1 个号 → 正常通过并拿到 9999。
	h.repo.maxSeq["XT5-SB010-ST-T02-"] = MaxCodeSeq - 1
	one := h.newDraftInDom(t, h.section, crDomA, 1)
	// 位置码改成 ST-T02 对应的号段（同一 harness 的草稿默认 ST-T01）。
	if _, err := h.svc.UpdateCodeRequest(ctx, h.section, one.ID, CodeRequestInput{EquPositionCode: "ST-T02"}); err != nil {
		t.Fatalf("update position code: %v", err)
	}
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, one.ID); err != nil {
		t.Fatalf("submit one: %v", err)
	}
	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, one.ID)
	if err != nil {
		t.Fatalf("最后一个号段审批失败：%v", err)
	}
	if len(out.AssignedCodes) != 1 || out.AssignedCodes[0] != "XT5-SB010-ST-T02-9999" {
		t.Errorf("赋码 = %v, want XT5-SB010-ST-T02-9999", out.AssignedCodes)
	}
}

// TestQAFR109_ListRejectsUnknownStatus 非法 status 一律 400（不能静默变成"看全部"）。
func TestQAFR109_ListRejectsUnknownStatus(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	if _, _, err := h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{Status: "reviewing"}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("未知 status err = %v, want errs.ErrInvalid", err)
	}
	// 合法 status 正常过滤。
	h.newDraft(t, h.section, 1)
	items, total, err := h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{Status: CodeRequestDraft})
	if err != nil {
		t.Fatalf("list drafts: %v", err)
	}
	if int(total) != len(items) || len(items) == 0 {
		t.Errorf("按 draft 过滤 = %d 条 (total %d), want 至少 1 条且 total 对齐", len(items), total)
	}
	// 他域 S 看不到本域的单。
	if items, _, err := h.svc.ListCodeRequests(ctx, h.other, CodeRequestFilter{}); err != nil {
		t.Errorf("他域 S 列表出错：%v", err)
	} else if len(items) != 0 {
		t.Errorf("他域 S 看到 %d 条本域的申请单（域过滤失效）", len(items))
	}
}

// TestQAFR109_ApproveDecisionOrder 审批的三段判定顺序：角色 → 四眼 → 状态。
func TestQAFR109_ApproveDecisionOrder(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	// 一张 draft（没提交过）：谁批都不该成功，但**错误码**说明卡在哪一层。
	draft := h.newDraft(t, h.section, 1)

	// ① 非 A 对 draft → 403 CODE_APPROVE_FORBIDDEN（不是 409 状态错）。
	for name, sc := range map[string]Scope{
		"S": h.section, "V": h.viewer, "F": h.field, "他域 S": h.other,
	} {
		if _, err := h.svc.ApproveCodeRequest(ctx, sc, draft.ID); !errors.Is(err, ErrCodeApproveForbidden) {
			t.Errorf("%s 审批 draft err = %v, want ErrCodeApproveForbidden（先判角色）", name, err)
		}
		if _, err := h.svc.RejectCodeRequest(ctx, sc, draft.ID, "越权驳回"); !errors.Is(err, ErrCodeApproveForbidden) {
			t.Errorf("%s 驳回 draft err = %v, want ErrCodeApproveForbidden", name, err)
		}
	}
	// ② A 对 draft → 409 CODE_REQUEST_STATE_INVALID（角色过了，卡在状态）。
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("A 审批 draft err = %v, want ErrCodeRequestState", err)
	}

	// ③ 四眼在状态之前：A 自己建 → 自己批（submitted）→ 403 CODE_SELF_APPROVAL，
	//    而不是"通过"、也不是状态错。
	own := h.newDraftInDom(t, h.admin, crDomA, 1)
	if own.ApplicantID != h.admin.UserID {
		t.Fatalf("夹具申请人 = %d, want %d", own.ApplicantID, h.admin.UserID)
	}
	if _, err := h.svc.SubmitCodeRequest(ctx, h.admin, own.ID); err != nil {
		t.Fatalf("submit own request: %v", err)
	}
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, own.ID); !errors.Is(err, ErrCodeSelfApproval) {
		t.Errorf("自建自审 err = %v, want ErrCodeSelfApproval", err)
	}
	// 换一位 A（另一个 userID）就能批：四眼只挡同一人。
	otherAdmin := Scope{UserID: 101, UserName: "另一位管理员", Role: RoleAdmin, Domains: []string{crDomA, crDomB}}
	if _, err := h.svc.ApproveCodeRequest(ctx, otherAdmin, own.ID); err != nil {
		t.Errorf("另一位 A 审批失败：%v", err)
	}

	// ④ 审批的 403 必须同时命中 errs.ErrForbidden（否则 server 的 403 分支
	//    会把它们渲染成 500）。
	if _, err := h.svc.ApproveCodeRequest(ctx, h.section, draft.ID); !errors.Is(err, errs.ErrForbidden) {
		t.Errorf("ErrCodeApproveForbidden 必须同时命中 errs.ErrForbidden")
	}
}

// TestQAFR109_PendingGuardOnInstalledAsset 守卫按 code_state 判，不是按 lifecycle：
// 一台已经 installed 的草稿也进不了 in_service；而存量行（code_state 空串）可以。
func TestQAFR109_PendingGuardOnInstalledAsset(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	pending := &mechops.Resource{
		ResourceCode: "PENDING-CR-20261218-0007-01", Name: "待赋码已装机", Dom: crDomA,
		LifecycleState: mechops.LifecycleInstalled, CodeState: CodeStatePending,
		Status: mechops.StatusUnknown,
	}
	h.addResource(pending)
	if _, err := h.svc.SetResourceLifecycle(ctx, h.section, pending.ID,
		LifecycleInput{LifecycleState: mechops.LifecycleInService}); !errors.Is(err, ErrCodeNotApproved) {
		t.Errorf("已 installed 的 pending 草稿进在役 err = %v, want ErrCodeNotApproved", err)
	}
	// 同一台：installed → maintenance 不在迁移表里（仍 409 但不是 code_not_approved）。
	if _, err := h.svc.SetResourceLifecycle(ctx, h.section, pending.ID,
		LifecycleInput{LifecycleState: mechops.LifecycleMaintenance}); !errors.Is(err, errs.ErrConflict) {
		t.Errorf("非法迁移 err = %v, want errs.ErrConflict", err)
	}

	// 存量行：code_state 是空串（加列之前写进去的数据）→ 视为已赋码，放行。
	legacy := &mechops.Resource{
		ResourceCode: "LEGACY-ASSET-1", Name: "存量设备", Dom: crDomA,
		LifecycleState: mechops.LifecycleInstalled, Status: mechops.StatusUnknown,
	}
	h.addResource(legacy)
	if _, err := h.svc.SetResourceLifecycle(ctx, h.section, legacy.ID,
		LifecycleInput{LifecycleState: mechops.LifecycleInService}); err != nil {
		t.Errorf("存量行（code_state 空串）进在役被拒：%v（空串必须当 approved）", err)
	}
}

// TestQAFR109_CancelRemovesDraftsAndIsNotForApproved 取消：清草稿、只 A/S 本域、
// 已通过的单不可取消。
func TestQAFR109_CancelRemovesDraftsAndIsNotForApproved(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	draft := h.newDraft(t, h.section, 2)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, _, err := h.repo.EnsureCodeDrafts(ctx, &mechops.CodeRequest{
		ID: draft.ID, RequestNo: draft.RequestNo, Qty: 2, EquCode: "SB010",
		EquPositionCode: "ST-T01", EquName: "射流风机", Dom: crDomA,
	}); err != nil && !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("ensure drafts: %v", err)
	}
	before := 0
	for _, r := range h.repo.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
			before++
		}
	}
	if before != 2 {
		t.Fatalf("取消前 pending 草稿 = %d, want 2", before)
	}

	// 他域 S 不能取消（CODE_DOM_FORBIDDEN）。
	if _, err := h.svc.CancelCodeRequest(ctx, h.other, draft.ID); !errors.Is(err, ErrCodeDomForbidden) {
		t.Errorf("他域 S 取消 err = %v, want ErrCodeDomForbidden", err)
	}

	out, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if out.Status != CodeRequestCancelled {
		t.Errorf("取消后 status = %q, want cancelled", out.Status)
	}
	// 草稿被清掉（取消不能留僵尸行）。
	for _, r := range h.repo.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
			t.Errorf("取消后仍留着 pending 草稿 %d（%s）", r.ID, r.ResourceCode)
		}
	}
	// 已取消的单再取消 → 409（终态无出边）。
	if _, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("重复取消 err = %v, want ErrCodeRequestState", err)
	}

	// 已通过的单不可取消：先把另一张单批掉。
	approved := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, approved.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, approved.ID); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := h.svc.CancelCodeRequest(ctx, h.section, approved.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("取消已通过的单 err = %v, want ErrCodeRequestState", err)
	}
	// 驳回的单可以取消（rejected → cancelled 在迁移表里）。
	rej := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, rej.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := h.svc.RejectCodeRequest(ctx, h.admin, rej.ID, "资料不全"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := h.svc.CancelCodeRequest(ctx, h.section, rej.ID); err != nil {
		t.Errorf("取消被驳回的单失败：%v", err)
	}
}

// TestQAFR108_PlanProvinceCodeAssignmentsIsPureDryRun 主码重赋的 dry-run：算号
// 接着既有最大序号、跳过已是主码/缺省段的行，且**不写回**任何 resource_code。
func TestQAFR108_PlanProvinceCodeAssignmentsIsPureDryRun(t *testing.T) {
	rows := []*mechops.Resource{
		{ID: 1, ResourceCode: "OLD-1", Dom: "dom:1", Name: "甲", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		{ID: 2, ResourceCode: "XT5-SB010-ST-T01-0001", Dom: "dom:1", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		{ID: 3, ResourceCode: "OLD-3", Dom: "dom:1", EquipNameCode: "", EquipPositionCode: ""},
		{ID: 4, ResourceCode: "OLD-4", Dom: "dom:1", Name: "丁", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
	}
	before := []string{rows[0].ResourceCode, rows[3].ResourceCode}

	plan, skippedExisting, skippedMissing := PlanProvinceCodeAssignments(rows, func(*mechops.Resource) string { return "XT5" })
	if skippedExisting != 1 {
		t.Errorf("已是主码被跳过 = %d, want 1", skippedExisting)
	}
	if skippedMissing != 1 {
		t.Errorf("缺省段被跳过 = %d, want 1", skippedMissing)
	}
	if len(plan) != 2 {
		t.Fatalf("计划行数 = %d, want 2：%+v", len(plan), plan)
	}
	if plan[0].ResourceID != 1 || plan[0].NewCode != "XT5-SB010-ST-T01-0002" {
		t.Errorf("第一条计划 = %+v, want id 1 → …-0002（接在既有 0001 之后）", plan[0])
	}
	if plan[1].ResourceID != 4 || plan[1].NewCode != "XT5-SB010-ST-T01-0003" {
		t.Errorf("第二条计划 = %+v, want id 4 → …-0003", plan[1])
	}
	// dry-run 不落库：输入行的 resource_code 一个字节都没动。
	if rows[0].ResourceCode != before[0] || rows[3].ResourceCode != before[1] {
		t.Errorf("dry-run 改了 resource_code：%q / %q", rows[0].ResourceCode, rows[3].ResourceCode)
	}
	// 系统码不可定段（闭集外）→ 整批跳过而不是编一个码。
	if _, _, missing := PlanProvinceCodeAssignments(rows, func(*mechops.Resource) string { return "XT7" }); missing != 3 {
		t.Errorf("系统码非法时跳过 = %d, want 3（2 条缺段 + 1 条原已合规）", missing)
	}
}

// TestQAFR109_ExportPermissionByRole 导出权的角色边：A/D/S 可导，V/F 被业务层挡。
func TestQAFR109_ExportPermissionByRole(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	in := CodeQueryInput{Keyword: "XT5"}

	for name, sc := range map[string]Scope{
		"A": h.admin, "S": h.section,
		"D": {UserID: 250, UserName: "值班员", Role: RoleOperator, Domains: []string{crDomA}},
	} {
		if _, err := h.svc.ExportCodes(ctx, sc, in); err != nil {
			t.Errorf("%s 导出被拒：%v", name, err)
		}
	}
	for name, sc := range map[string]Scope{"V": h.viewer, "F": h.field} {
		if _, err := h.svc.ExportCodes(ctx, sc, in); !errors.Is(err, ErrCodeExportForbidden) {
			t.Errorf("%s 导出 err = %v, want ErrCodeExportForbidden", name, err)
		}
	}
	// 但查询本身 V/F 都能做（读用 resources:list，导出才是 resources:export）。
	for name, sc := range map[string]Scope{"V": h.viewer, "F": h.field} {
		if _, err := h.svc.QueryCodes(ctx, sc, in); err != nil {
			t.Errorf("%s 查询被拒：%v", name, err)
		}
	}
}

// TestQAFR109_OverdueOnlyCountsSubmitted 超时徽标的边界（阈值用常量表达）。
func TestQAFR109_OverdueOnlyCountsSubmitted(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	now := time.Now()

	// 纯函数边界：恰好等于阈值不算超时（严格大于才算），差一秒才算。
	threshold := time.Duration(ApprovalTimeoutWorkdays) * 24 * time.Hour
	at := now.Add(-threshold)
	over := now.Add(-threshold - time.Second)
	if IsApprovalOverdue(&at, now) {
		t.Error("恰好等于阈值就判超时了（应严格大于）")
	}
	if !IsApprovalOverdue(&over, now) {
		t.Error("超过阈值一秒却没判超时")
	}
	if IsApprovalOverdue(nil, now) {
		t.Error("nil submitted_at 不该判超时")
	}

	// 视图层：只有 submitted 才挂 overdue。
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	stored := h.repo.requests[draft.ID]
	old := now.Add(-threshold - time.Hour)
	stored.SubmittedAt = &old

	v, err := h.svc.GetCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !v.Overdue {
		t.Error("submitted 且超过阈值的单没挂 overdue")
	}
	if _, err := h.svc.RejectCodeRequest(ctx, h.admin, draft.ID, "超时提醒后驳回"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	v, err = h.svc.GetCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("get after reject: %v", err)
	}
	if v.Overdue {
		t.Error("已驳回的单不该再挂 overdue（已离开待办队列）")
	}
}
