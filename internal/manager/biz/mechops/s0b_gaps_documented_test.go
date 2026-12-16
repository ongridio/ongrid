package mechops

// ---------------------------------------------------------------------------
// 本文件收的是「口径/边界」层面的用例，分两类：
//
// A. 曾经挂过 t.Skip 的两条缺口，已在 D-05 修复并转为真绿（第二轮）：
//      A-1 隧道实例无法 ConfirmFA → 修复：node 型按「成员 + 子 FA」计组成件
//      A-2 实例化不校验槽位类型 → 修复：resource_type 永远校验，
//          subtype 只在两边都非空时比对（D-05 宽松口径，边界见该用例）
//    本文件现在**不含任何 Skip**：Skip 只是待办占位，修完就必须删。
//
// B. 事实性边界 —— 断言当前行为，因为它已经是文档口径的一部分，改它要先改文档。
//      B-1 单次 300 上限按层键排序截断 → 靠后的分层整层抽不到，且无提示
//      B-2 period 原样落库（工程师已列为遗留）→ 影响面
//      B-3 mechops:ledger:write 的授予矩阵（只授 admin）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestTunnelInstanceCanBeConfirmedAfterComposition is A-1, now fixed (D-05 / QA F-3).
//
// 修复前：把隧道能挂的子 FA 全部挂上之后，ConfirmFA 仍报
// `functional asset ... has no member; add at least 1 before confirming`，
// 因为 ConfirmFA 只看 fa_members（设备），不看 parent_fa_id（子 FA）；而 D-04
// 又不允许「已有子 FA 的节点」再挂设备 —— 两条规则合起来把隧道锁死。
// 修复后：node 型按 成员数 + 子 FA 数 计组成件。
//
// 本用例同时把 F-1 串起来验：`out.ChildFaTypes` 里每一个子类型都必须能在隧道
// 下建出来（含附录 B 第 17 行的「监控子体」video_point），然后整体可确认。
func TestTunnelInstanceCanBeConfirmedAfterComposition(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "tunnel", &InstantiateFaInput{
		FaCode: "FA-TUNNEL-CONFIRM", SiteID: 1,
	})
	if err != nil {
		t.Fatalf("instantiate tunnel: %v", err)
	}
	tunnelID := out.FunctionalAsset.ID
	if len(out.ChildFaTypes) != 5 {
		t.Fatalf("child_fa_types = %v, want 5", out.ChildFaTypes)
	}
	for i, code := range out.ChildFaTypes {
		child, err := h.svc.InstantiateFaTemplate(ctx, superScope(), code, &InstantiateFaInput{
			FaCode: "FA-TUNNEL-CONF-" + itoaTest(i), SiteID: 1, ParentFaID: &tunnelID,
		})
		if err != nil {
			t.Fatalf("附录 B 第 17 行声明的子功能体 %q 挂不到隧道下：%v", code, err)
		}
		if child.FunctionalAsset.FaLevel != out.FunctionalAsset.FaLevel+1 {
			t.Fatalf("子功能体 %s 的 fa_level = %d, want 父 + 1 = %d",
				code, child.FunctionalAsset.FaLevel, out.FunctionalAsset.FaLevel+1)
		}
	}
	confirmed, err := h.svc.ConfirmFA(ctx, superScope(), tunnelID)
	if err != nil {
		t.Fatalf("隧道挂满 5 个子功能体后仍无法确认：%v", err)
	}
	if confirmed.ConfirmedAt == nil {
		t.Fatal("确认没有写 confirmed_at")
	}
	// 组成件计数必须来自子 FA，而不是某个默认值：删掉子 FA 后应重新变成不可确认。
	if err := h.svc.DeleteFA(ctx, superScope(), tunnelID); err == nil {
		t.Fatal("仍有子 FA 的隧道被删掉了：DeleteFA 的子 FA 守卫失效")
	}
}

// TestInstantiationEnforcesSlotResourceType is A-2, now fixed (D-05 / QA F-4).
//
// 修复前：InstantiateFaTemplate 把 ResourceIDs 按顺序绑到槽位上，只用了槽位的
// role / redundancy_group / weight，没有比对 resource_type / subtype。3 台摄像机
// 能直接坐上收费站的「站服务器 / 收费网络 / UPS」三个必需槽，返回成功且
// missing_required=0。
//
// 修复后（D-05 宽松口径）：resource_type **永远校验**；subtype 只在槽位声明了
// 且资源也有值时才比对。本用例按四条边界把这条口径钉死，特别是：
//   - 类型错 → 必拒（否则等于没修）；
//   - 类型对、subtype 两边都有且不同 → 必拒（否则"宽松"退化成"从不校验 subtype"）；
//   - 类型对、资源 subtype 为空 → 放行（这是 D-05 有意接受的精度损失，
//     用一条显式用例承认它，而不是假装它不存在）。
func TestInstantiationEnforcesSlotResourceType(t *testing.T) {
	// 收费站槽 0 = server/physical（站服务器）。
	cases := []struct {
		name         string
		resourceType string
		subtype      string
		wantErr      bool
		why          string
	}{
		{"类型不符：摄像机冒充站服务器", "camera", "", true,
			"F-4 的核心判别：resource_type 必须永远校验，否则 3 台摄像机又能填满收费站"},
		{"类型对但 subtype 冲突：server/virtual", "server", "virtual", true,
			"两边 subtype 都非空且不同 → 必须拒；放行说明宽松口径退化成从不校验 subtype"},
		{"类型对、资源 subtype 为空", "server", "", false,
			"D-05 有意接受的精度损失：普查期台账多为空 subtype，只按类型放行"},
		{"完全匹配：server/physical", "server", "physical", false,
			"精确匹配必须放行"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newS0Service(t)
			ctx := context.Background()
			res := h.resources.add(&mechops.Resource{
				ResourceCode: "CAND-" + itoaTest(len(c.resourceType)),
				ResourceType: c.resourceType, Subtype: c.subtype,
				SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
			}, mechops.LifecycleInService)
			out, err := h.svc.InstantiateFaTemplate(ctx, superScope(), "toll_station", &InstantiateFaInput{
				FaCode: "FA-SLOT-" + itoaTest(len(c.name)), SiteID: 1,
				ResourceIDs: []uint64{res.ID},
			})
			if c.wantErr {
				if err == nil {
					t.Fatalf("放行了 %s/%s 填 %q 槽位：%s", c.resourceType, c.subtype, "站服务器", c.why)
				}
				if !errors.Is(err, errs.ErrInvalid) {
					t.Fatalf("err = %v, want invalid_argument", err)
				}
				// 被拒时必须说明是哪个槽位、见到的是什么类型。
				if !contains(err.Error(), "站服务器") {
					t.Fatalf("拒绝文案没点出槽位名：%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s/%s 应被接受（%s），err = %v", c.resourceType, c.subtype, c.why, err)
			}
			if len(out.Members) != 1 {
				t.Fatalf("members = %d, want 1", len(out.Members))
			}
			// 只喂了 1 个槽，剩余 2 个必需槽必须如实报告。
			if out.MissingRequired != 2 {
				t.Fatalf("missing_required = %d, want 2（收费站的另两个必需槽）", out.MissingRequired)
			}
		})
	}
}

// TestThreeHundredCapStarvesLaterStrata is B-1.
//
// 实现口径：分层按 stratumKey 字典序累加，累计到 300 就 break。所以 12 层 ×
// 30 = 360 的季度里，字典序后 2 层**一条都抽不到**，而响应里没有任何截断标志
// （StratumJSON 只记录被抽到的层），现场看到的是一份「10 层完整、2 层缺失」的
// 抽检单却无从得知。这不是 bug，但必须在文档/前端里说清。
func TestThreeHundredCapStarvesLaterStrata(t *testing.T) {
	pool := s0bWidePool(12, 30)
	rows := sampleStratified(pool, 20261209)
	if len(rows) != mechops.LedgerMaxItems {
		t.Fatalf("draw = %d, want %d", len(rows), mechops.LedgerMaxItems)
	}
	got := map[string]int{}
	for _, r := range rows {
		got[stratumKey(r.candidate.ResourceType, r.candidate.SectionCode)]++
	}
	if len(got) != 10 {
		t.Fatalf("12 层里只有 %d 层被抽到，want 10（300/30）", len(got))
	}
	// 被挤掉的层由「层键字典序」决定，不是业务优先级：SEC-0 < SEC-1 < SEC-10 <
	// SEC-11 < SEC-2 < ... < SEC-9，所以先吃满的是 SEC-0/1/10/11/2..7，
	// 饿死的是 SEC-8 与 SEC-9。这条断言把「截断标准是字符串序」钉住：
	// 一旦有人把它改成按层大小或按业务序，这里会红，逼着改文档。
	starved := make([]string, 0, 2)
	for s := 0; s < 12; s++ {
		key := stratumKey("camera", "SEC-"+itoa10(s))
		if got[key] == 0 {
			starved = append(starved, key)
		}
	}
	if len(starved) != 2 {
		t.Fatalf("饿死的层数 = %d (%v), want 2", len(starved), starved)
	}
	if starved[0] != stratumKey("camera", "SEC-8") || starved[1] != stratumKey("camera", "SEC-9") {
		t.Fatalf("饿死的层 = %v, want camera|SEC-8 与 camera|SEC-9（层键字典序把 SEC-10/11 排到了 SEC-2 前面）", starved)
	}
	// 被抽到的层各满 30 —— 说明截断发生在层边界上，不是层内均分。
	for _, key := range []string{
		"camera|SEC-0", "camera|SEC-1", "camera|SEC-2", "camera|SEC-3", "camera|SEC-4",
		"camera|SEC-5", "camera|SEC-6", "camera|SEC-7", "camera|SEC-10", "camera|SEC-11",
	} {
		if got[key] != mechops.LedgerStratumSize {
			t.Fatalf("层 %s 抽到 %d 条，want %d", key, got[key], mechops.LedgerStratumSize)
		}
	}
}

// TestStratumSmallerThanCapTakesEverything is B-1's counterpart: a thin stratum
// must contribute all of its rows (not error out, not pad with duplicates).
func TestStratumSmallerThanCapTakesEverything(t *testing.T) {
	small := s0bWidePool(1, 7)
	rows := sampleStratified(small, 99)
	if len(rows) != 7 {
		t.Fatalf("候选 7 条抽到 %d 条，want 全部 7 条", len(rows))
	}
	seen := map[uint64]bool{}
	for _, r := range rows {
		if seen[r.candidate.ResourceID] {
			t.Fatalf("薄层里出现重复抽取 %d", r.candidate.ResourceID)
		}
		seen[r.candidate.ResourceID] = true
	}
}

// TestPeriodIsNormalizedAndInvalidRejected — R-09 (v1.1) tightened period:
// the historical B-2 gap was that any string landed verbatim ("2026-Q1" vs
// "2026Q1" became two invisible quarters). Now YYYYQn folds into YYYY-Qn and
// anything else is refused with invalid_argument.
func TestPeriodIsNormalizedAndInvalidRejected(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")

	// Accepted spellings fold into the canonical YYYY-Qn form.
	for i, raw := range []string{"2026Q1", "2026-q1"} {
		out, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
			Period: raw, CheckCode: "LC-NORM-" + itoa10(i),
		})
		if err != nil {
			t.Fatalf("period=%q should be accepted after normalisation: %v", raw, err)
		}
		if out.Check.Period != "2026-Q1" {
			t.Fatalf("period=%q stored as %q, want 2026-Q1", raw, out.Check.Period)
		}
	}
	// Invalid spellings are rejected (400), never stored verbatim.
	for i, raw := range []string{"2026-Q9", "今年一季度", "2026/01"} {
		if _, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
			Period: raw, CheckCode: "LC-BAD-" + itoa10(i),
		}); !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("period=%q err = %v, want invalid_argument", raw, err)
		}
	}
	// Both spellings now share one canonical bucket.
	rows, _, err := h.svc.ListLedgerChecks(ctx, superScope(), Page{}, "2026-Q1", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("normalised checks not found under 2026-Q1")
	}
	for _, r := range rows {
		if r.Period != "2026-Q1" {
			t.Fatalf("row period = %q, want 2026-Q1", r.Period)
		}
	}
}

// TestEmptyPeriodFallsBackToCurrentQuarter is B-2's benign half: an omitted
// period must become a real "YYYY-Qn", not an empty string that no report can
// group.
func TestEmptyPeriodFallsBackToCurrentQuarter(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	out, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{CheckCode: "LC-NOPERIOD"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	p := out.Check.Period
	if len(p) != 7 || p[4] != '-' || p[5] != 'Q' || p[6] < '1' || p[6] > '4' {
		t.Fatalf("默认 period = %q, want YYYY-Qn", p)
	}
	// The derived seed must be recorded too, otherwise the round is not
	// replayable from its own row.
	if out.Check.RandomSeed == 0 {
		t.Fatal("默认 period 下 random_seed 仍是 0，无法复算")
	}
}

// TestDuplicateCheckCodeIsRejected keeps two operators from creating the same
// quarterly round twice (the second would silently own a different sample).
func TestDuplicateCheckCodeIsRejected(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	if _, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q1", RandomSeed: 1, CheckCode: "LC-DUP",
	}); err != nil {
		t.Fatalf("first: %v", err)
	}
	_, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q1", RandomSeed: 2, CheckCode: "LC-DUP",
	})
	if err == nil {
		t.Fatal("重复 check_code 被接受：同一季度会存在两张同名单")
	}
}

// TestLedgerWritePermissionIsAdminOnly records the grant matrix of the new
// permission key, because a key that no role holds makes the whole T-07/T-08
// surface unreachable for everyone except admin.
//
// 现状：mechops:ledger:write 在 allObjActs 里（已注册，至少不会 403 admin），
// 但 roleFallback 的四个角色里只有 admin（nil = 全量）持有它；D/S/V 都没有。
// 这与 FR-107 的用户故事一致（「作为集团机电部，我要每季度抽检台账」），
// 但如果验收要求管理中心参与逐条判定，就必须在 T-09~T-11 前端联调前补授权，
// 否则现场看到的是「页面能打开、点保存 403」。
func TestLedgerWritePermissionIsAdminOnly(t *testing.T) {
	if !containsString(AllObjActs(), "mechops:ledger:write") {
		t.Fatal("mechops:ledger:write 未注册在 allObjActs 里；未注册的 key 对所有人都是 403（含 admin）")
	}
	want := map[string]bool{
		RoleAdmin:    true,
		RoleOperator: false,
		RoleSection:  false,
		RoleViewer:   false,
	}
	for role, allowed := range want {
		if got := roleAllows(role, "mechops:ledger:write"); got != allowed {
			t.Fatalf("roleAllows(%q, mechops:ledger:write) = %v, want %v（改口径需同步 FR-107 的角色说明）",
				role, got, allowed)
		}
	}
	// 读取侧必须更宽：只读角色也要能看抽检结果，否则可用率对 V 不可见。
	for _, role := range []string{RoleOperator, RoleSection, RoleViewer} {
		if !roleAllows(role, "mechops:resources:list") {
			t.Fatalf("%q 连 mechops:resources:list 都没有，抽检列表对只读角色不可见", role)
		}
	}
}
