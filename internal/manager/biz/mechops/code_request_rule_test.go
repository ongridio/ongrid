package mechops

// ---------------------------------------------------------------------------
// FR-108 / FR-109 纯逻辑的表驱动验证（T-62）
//
// 这一组不碰数据库、不碰 HTTP：所有断言都落在 code_request_rule.go 的纯函数上，
// 所以跑得极快（毫秒级）且可以整表驱动 —— 判据是"给同样的输入得同样的答案"，
// 而这类判据最容易在改动中被无声改掉（改一个 case 而不是改逻辑）。
//
// 覆盖的验收：R-108-1（系统码闭集）、Q16（主码正则）、R-109-1（状态机）、
// R-109-2（seq4 取号与越界）、R-109-6（字典可用性看生效时间）、R-109-9（超时，
// 建议稿 Q70）、R-108-7（std_status 派生）、R-109-4（占位码与主码不相交）。
// ---------------------------------------------------------------------------

import (
	"regexp"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestSystemCodeClosedSet(t *testing.T) {
	codes := SystemCodes()
	if len(codes) != 6 {
		t.Fatalf("SystemCodes() = %d 项，want 6（XT1~XT5 + XT9）", len(codes))
	}
	if len(SystemCodeLabels()) != len(codes) {
		t.Fatalf("SystemCodeLabels() = %d 项，与闭集 %d 不一致", len(SystemCodeLabels()), len(codes))
	}
	for _, code := range codes {
		if !ValidSystemCode(code) {
			t.Errorf("ValidSystemCode(%q) = false，闭集里的码必须被接受", code)
		}
		if SystemCodeLabels()[code] == "" {
			t.Errorf("SystemCodeLabels() 缺 %q 的中文名", code)
		}
	}
	for _, bad := range []string{"", "XT", "XT0", "XT6", "XT10", "xt1", "XT-1", "YY1"} {
		if ValidSystemCode(bad) {
			t.Errorf("ValidSystemCode(%q) = true，闭集外的取值必须被拒", bad)
		}
	}
	// 返回副本：改它不能影响下一次调用。
	codes[0] = "XT9"
	if SystemCodes()[0] == "XT9" {
		t.Fatal("SystemCodes() 返回了同一个底层数组：调用方能就地改掉闭集")
	}
}

func TestValidateProvinceCode(t *testing.T) {
	cases := []struct {
		code string
		want bool
	}{
		{"XT5-SB010-ST-T01-0001", true},
		{"XT1-SB002-ST-01L3-0001", true},
		{"XT9-SB050-ST-C01-9999", true},
		// Q16 建议稿的 AZ 形态也在并集里（AZ123456 天然匹配 alnum 分支）。
		{"XT2-SB031-AZ123456-0007", true},
		{"", false},
		{"PENDING-CR-20261217-0001-01", false},
		{"XT6-SB010-ST-T01-0001", false},  // 系统码闭集外
		{"XT1-SB01-ST-T01-0001", false},   // 名称码不足 3 位
		{"XT1-SB010--0001", false},        // 位置段为空
		{"XT1-SB010-ST-T01-00001", false}, // 序号 5 位
		{"XT1-SB010-ST-T01-000A", false},  // 尾部不是数字
		{"CAM-701", false},                // 旧格式
	}
	for _, tc := range cases {
		if got := ValidateProvinceCode(tc.code); got != tc.want {
			t.Errorf("ValidateProvinceCode(%q) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

// TestProvinceCodeAzig6Pattern 钉住"未来收紧目标形态"的位数（2026-12-19 RFC Q-01
// 裁定）：位置段是 `AZ` + **4 位数字**（共 6 字符，含 `AZ`），不是 AZ + 6 位数字。
//
// 为什么不走 ValidateProvinceCode：那条函数按**并集**（ProvinceCodePattern）校验，
// AZ 形态与站点码形态都会被接受；这里断言的是**目标形态常量本身**。它一旦位写成
// 6 位数字，等收紧（切 AZ-only）时合法的 AZ0114 码会全被拒 —— 那是在标签重打之后
// 才发现的错，所以现在就用单测钉死。
func TestProvinceCodeAzig6Pattern(t *testing.T) {
	target := regexp.MustCompile(ProvinceCodeAzig6Pattern)
	cases := []struct {
		name string
		code string
		want bool
	}{
		// 省标原文示例 AZ0114 / AZ0599（AZ + 一级 2 位 + 二级 1 位 + 三级 1 位）。
		{"省标示例 AZ0114", "XT1-SB001-AZ0114-0001", true},
		{"省标示例 AZ0599", "XT9-SB001-AZ0599-0001", true},
		// 6 位数字（8 字符）＝ 旧表述，必须**不**命中（AZ011401 多两位数字）。
		{"旧口径 6 位数字", "XT1-SB001-AZ011401-0001", false},
		// 站点码形态不在目标形态里（过渡期的并集才接受它）。
		{"站点码 ACC 形态", "XT1-SB001-ACC-1216-TUN-0001", false},
		{"站点码 ST-T01 形态", "XT5-SB010-ST-T01-0001", false},
		// seq 必须 4 位。
		{"序号 3 位", "XT1-SB001-AZ0114-001", false},
		// 其余三段的形状（系统码闭集 / 名称码 3 位 / AZ 后必须 4 位数字）。
		{"系统码闭集外", "XT6-SB001-AZ0114-0001", false},
		{"名称码不足 3 位", "XT1-SB01-AZ0114-0001", false},
		{"AZ 后只有 3 位数字", "XT1-SB001-AZ011-0001", false},
		{"位置段不带 AZ 前缀", "XT1-SB001-A0114-0001", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := target.MatchString(tc.code); got != tc.want {
				t.Errorf("ProvinceCodeAzig6Pattern.MatchString(%q) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
	// 并集口径不受本次订正影响：目标形态的码在过渡期校验里同样通过（收紧前后
	// 都不会让已经赋过码的 AZ 码突然变非法）。
	if !regexp.MustCompile(ProvinceCodePattern).MatchString("XT1-SB001-AZ0114-0001") {
		t.Error("ProvinceCodePattern（并集）必须接受目标形态码 XT1-SB001-AZ0114-0001")
	}
	if !ValidateProvinceCode("XT1-SB001-AZ0114-0001") {
		t.Error("ValidateProvinceCode 必须接受目标形态码 XT1-SB001-AZ0114-0001")
	}
}

func TestPendingCodeIsDisjointFromProvinceCode(t *testing.T) {
	// R-109-4 的结构性保证：占位码永远过不了主码校验。
	// 这条一旦破，pending 草稿就会被当成"已赋码"。
	for i := 1; i <= 3; i++ {
		code := PendingCodeOf("CR-20261217-0001", i)
		if !IsPendingCode(code) {
			t.Errorf("IsPendingCode(%q) = false", code)
		}
		if ValidateProvinceCode(code) {
			t.Errorf("占位码 %q 通过了主码校验 —— 草稿会被误判成已赋码", code)
		}
	}
	if got := PendingCodeOf("CR-20261217-0001", 2); got != "PENDING-CR-20261217-0001-02" {
		t.Errorf("PendingCodeOf = %q, want PENDING-CR-20261217-0001-02（两位补零）", got)
	}
	for _, bad := range []string{"", "PENDING", "PENDING-CR-20261217-0001-1", "XT1-SB010-ST-T01-0001"} {
		if IsPendingCode(bad) {
			t.Errorf("IsPendingCode(%q) = true", bad)
		}
	}
}

func TestCanTransitionCodeRequest(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{CodeRequestDraft, CodeRequestSubmitted, true},
		{CodeRequestDraft, CodeRequestCancelled, true},
		{CodeRequestDraft, CodeRequestApproved, false},
		{CodeRequestSubmitted, CodeRequestApproved, true},
		{CodeRequestSubmitted, CodeRequestRejected, true},
		{CodeRequestSubmitted, CodeRequestCancelled, true},
		{CodeRequestSubmitted, CodeRequestSubmitted, false}, // 自环不合法（每个动作都有副作用）
		{CodeRequestRejected, CodeRequestSubmitted, true},
		{CodeRequestRejected, CodeRequestCancelled, true},
		{CodeRequestRejected, CodeRequestApproved, false},
		{CodeRequestApproved, CodeRequestCancelled, false}, // 终态
		{CodeRequestApproved, CodeRequestSubmitted, false},
		{CodeRequestCancelled, CodeRequestSubmitted, false}, // 终态
		{CodeRequestCancelled, CodeRequestApproved, false},
		{"", CodeRequestSubmitted, false},
		{CodeRequestDraft, "reviewing", false},
	}
	for _, tc := range cases {
		if got := CanTransitionCodeRequest(tc.from, tc.to); got != tc.want {
			t.Errorf("CanTransitionCodeRequest(%q → %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
	if got := len(AllCodeRequestStatuses()); got != 5 {
		t.Errorf("五态闭集 = %d 项, want 5", got)
	}
	if len(CodeRequestNextStates(CodeRequestSubmitted)) != 3 {
		t.Errorf("submitted 的下一态 = %v, want 3 项", CodeRequestNextStates(CodeRequestSubmitted))
	}
	if len(CodeRequestNextStates(CodeRequestApproved)) != 0 {
		t.Errorf("approved 是终态，下一态应为空：%v", CodeRequestNextStates(CodeRequestApproved))
	}
	if IsValidCodeRequestStatus("reviewing") || !IsValidCodeRequestStatus(CodeRequestDraft) {
		t.Error("IsValidCodeRequestStatus 判定错：闭集必须恰好是五态")
	}
}

func TestNextSeq4(t *testing.T) {
	cases := []struct {
		max  int
		want int
		ok   bool
	}{
		{0, 1, true},
		{1, 2, true},
		{9998, 9999, true},
		{9999, 0, false}, // 越界 → 拒绝（不绕回 0001）
		{12000, 0, false},
		{-5, 1, true}, // 负值按 0 处理（脏入参不该把序号算成 0）
	}
	for _, tc := range cases {
		got, err := NextSeq4(tc.max)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Errorf("NextSeq4(%d) = (%d, %v), want (%d, nil)", tc.max, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("NextSeq4(%d) = %d, want error（四位定长装不下就拒绝）", tc.max, got)
		}
	}
}

func TestCodeSeqOf(t *testing.T) {
	prefix := "XT5-SB010-ST-T01-"
	cases := []struct {
		code string
		seq  int
		ok   bool
	}{
		{"XT5-SB010-ST-T01-0001", 1, true},
		{"XT5-SB010-ST-T01-9999", 9999, true},
		{"XT5-SB010-ST-T01-0001A", 0, false}, // 非四位定长 → 不认（否则会把序号判小）
		{"XT5-SB010-ST-T01-001", 0, false},
		{"XT5-SB010-ST-T02-0001", 0, false}, // 前缀不同
		{"PENDING-CR-20261217-0001-01", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		seq, ok := CodeSeqOf(prefix, tc.code)
		if ok != tc.ok || seq != tc.seq {
			t.Errorf("CodeSeqOf(%q) = (%d, %v), want (%d, %v)", tc.code, seq, ok, tc.seq, tc.ok)
		}
	}
	if _, ok := CodeSeqOf("", "XT5-SB010-ST-T01-0001"); ok {
		t.Error("空前缀必须返回 false（空前缀会让整张台账都被算进来）")
	}
}

func TestIsApprovalOverdue(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		v := now.Add(-d)
		return &v
	}
	cases := []struct {
		name string
		at   *time.Time
		want bool
	}{
		{"nil", nil, false},
		{"zero", &time.Time{}, false},
		{"1 小时", at(time.Hour), false},
		{"47 小时", at(47 * time.Hour), false},
		{"48 小时整", at(48 * time.Hour), false}, // 严格大于才超时
		{"49 小时", at(49 * time.Hour), true},
		{"4 天", at(96 * time.Hour), true},
	}
	for _, tc := range cases {
		if got := IsApprovalOverdue(tc.at, now); got != tc.want {
			t.Errorf("%s: IsApprovalOverdue = %v, want %v", tc.name, got, tc.want)
		}
	}
	if ApprovalTimeoutWorkdays != 2 {
		t.Errorf("ApprovalTimeoutWorkdays = %d, want 2（建议稿 Q70）", ApprovalTimeoutWorkdays)
	}
}

func TestIsCodeApproved(t *testing.T) {
	cases := []struct {
		state string
		want  bool
	}{
		{"", true}, // 空串 = 存量行 = 已批准（判成草稿会静默回归整张台账）
		{CodeStateApproved, true},
		{CodeStatePending, false},
		{"something-else", false}, // 未知值取严（不是已批准）
	}
	for _, tc := range cases {
		r := &mechops.Resource{CodeState: tc.state}
		if got := IsCodeApproved(r); got != tc.want {
			t.Errorf("IsCodeApproved(code_state=%q) = %v, want %v", tc.state, got, tc.want)
		}
		if got := IsCodeApproved(&mechops.Resource{CodeState: tc.state}); got != tc.want {
			t.Errorf("IsCodeApproved 判定不一致")
		}
	}
	if !IsCodeApproved(nil) {
		t.Error("nil 资源应视为已批准（守卫不该因 nil panic 或误拒）")
	}
}

func TestDeriveStdStatus(t *testing.T) {
	cases := []struct {
		lifecycle, status, want string
	}{
		{mechops.LifecycleRetired, mechops.StatusOnline, StdStatusRetired},
		{mechops.LifecycleRetired, mechops.StatusOffline, StdStatusRetired},
		{mechops.LifecyclePlanning, mechops.StatusUnknown, StdStatusNormal},
		{mechops.LifecyclePurchased, "", StdStatusNormal},
		{mechops.LifecycleInstalled, mechops.StatusOnline, StdStatusNormal},
		{mechops.LifecycleInService, mechops.StatusOnline, StdStatusNormal},
		{mechops.LifecycleInService, mechops.StatusUnknown, StdStatusNormal},
		{mechops.LifecycleInService, mechops.StatusOffline, StdStatusFault},
		{mechops.LifecycleInService, mechops.StatusDegraded, StdStatusFault},
		{mechops.LifecycleInService, "down", StdStatusFault},
		{mechops.LifecycleMaintenance, mechops.StatusOffline, StdStatusFault},
		{mechops.LifecycleMaintenance, mechops.StatusOnline, StdStatusNormal},
		{"", "", StdStatusNormal},
	}
	for _, tc := range cases {
		if got := DeriveStdStatus(tc.lifecycle, tc.status); got != tc.want {
			t.Errorf("DeriveStdStatus(%q, %q) = %q, want %q", tc.lifecycle, tc.status, got, tc.want)
		}
	}
	r := &mechops.Resource{LifecycleState: mechops.LifecycleInService, Status: mechops.StatusOffline}
	FillStdStatus(r, nil)
	if r.StdStatus != StdStatusFault {
		t.Errorf("FillStdStatus → %q, want %q", r.StdStatus, StdStatusFault)
	}
}

func TestSeededDict(t *testing.T) {
	if got := len(SeededDict(DictTypeEquName)); got != 8 {
		t.Errorf("equ_name 基线 = %d 条, want 8（附录 A）", got)
	}
	if got := len(SeededDict(DictTypeEquPosition)); got != 11 {
		t.Errorf("equ_position 基线 = %d 条, want 11（附录 B）", got)
	}
	if got := SeededDict(DictTypeComponent); len(got) != 0 {
		t.Errorf("component 没有内置基线（want 0, got %d）", len(got))
	}
	// 每一条基线自身必须合法（种子不能写出一个自己都校验不过的码）。
	for _, dictType := range []string{DictTypeEquName, DictTypeEquPosition} {
		seen := map[string]struct{}{}
		for _, e := range SeededDict(dictType) {
			if !ValidDictCode(dictType, e.Code) {
				t.Errorf("%s: 基线码 %q 不合形状", dictType, e.Code)
			}
			if e.Name == "" {
				t.Errorf("%s: 基线码 %q 没有名称", dictType, e.Code)
			}
			if _, dup := seen[e.Code]; dup {
				t.Errorf("%s: 基线码 %q 重复", dictType, e.Code)
			}
			seen[e.Code] = struct{}{}
		}
	}
	if got := SeededDictName(DictTypeEquName, "SB010"); got != "射流风机" {
		t.Errorf("SeededDictName(SB010) = %q", got)
	}
	if got := SeededDictName(DictTypeEquName, "SB999"); got != "" {
		t.Errorf("未命中应返回空串，got %q", got)
	}
}

func TestValidDictCode(t *testing.T) {
	cases := []struct {
		dictType, code string
		want           bool
	}{
		{DictTypeEquName, "SB010", true},
		{DictTypeEquName, "SB01", false},
		{DictTypeEquName, "XC010", false},
		{DictTypeEquPosition, "ST-T01", true},
		{DictTypeEquPosition, "AZ123456", true},
		{DictTypeEquPosition, "ST--01", false},
		{DictTypeEquPosition, "ST 01", false},
		{DictTypeEquPosition, "ST-01234567890123456789", false}, // >16
		{DictTypeComponent, "VALVE-01", true},
		{DictTypeAttribute, "attr_1", true},
		{DictTypeCoreParam, "-bad", false},
		{"unknown_type", "SB010", false},
		{DictTypeEquName, "", false},
	}
	for _, tc := range cases {
		if got := ValidDictCode(tc.dictType, tc.code); got != tc.want {
			t.Errorf("ValidDictCode(%q, %q) = %v, want %v", tc.dictType, tc.code, got, tc.want)
		}
	}
}

func TestDictHasCodeRespectsEffectiveAt(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	past := now.Add(-24 * time.Hour)
	future := now.Add(24 * time.Hour)
	versions := []*mechops.CodeDictVersion{
		{DictType: DictTypeEquName, Version: "v2", EffectiveAt: future,
			AddedCodesJSON: `[{"code":"SB900","name":"未来生效的码"}]`},
		{DictType: DictTypeEquName, Version: "v1", EffectiveAt: past,
			AddedCodesJSON: `[{"code":"SB901","name":"已生效的码"}]`},
		// 别的字典类型的版本不该被算进来。
		{DictType: DictTypeEquPosition, Version: "v1", EffectiveAt: past,
			AddedCodesJSON: `[{"code":"SB902","name":"放进错字典"}]`},
	}
	cases := []struct {
		code string
		want bool
	}{
		{"SB010", true},  // 基础字典
		{"SB901", true},  // 已生效版本
		{"SB900", false}, // 未生效（R-109-6：未走流程不可用）
		{"SB902", false}, // 另一类字典的码
		{"SB999", false},
	}
	for _, tc := range cases {
		if got := DictHasCode(DictTypeEquName, tc.code, versions, now); got != tc.want {
			t.Errorf("DictHasCode(%q) = %v, want %v", tc.code, got, tc.want)
		}
	}
	// 查可用性看生效时间，查重复**不看**（两份判定不能合并）。
	if !DictCodeExists(DictTypeEquName, "SB900", versions) {
		t.Error("DictCodeExists 必须连未生效版本一起算（否则同码可以录两次）")
	}
	if DictCodeExists(DictTypeEquName, "SB999", versions) {
		t.Error("DictCodeExists 不该凭空命中")
	}
	candidates := DictCandidates(DictTypeEquName, versions, now)
	if !containsString(candidates, "SB010") {
		t.Errorf("DictCandidates 缺基础字典条目：%v", candidates)
	}
	if containsString(candidates, "SB900") {
		t.Errorf("DictCandidates 不该含未生效版本：%v", candidates)
	}
	if len(candidates) != len(SeededDict(DictTypeEquName))+1 {
		t.Errorf("DictCandidates = %d 项, want %d（8 基线 + 1 已生效版本）",
			len(candidates), len(SeededDict(DictTypeEquName))+1)
	}
}

func TestNextDictVersion(t *testing.T) {
	cases := []struct {
		cur, want string
	}{
		{"", "v1"},
		{"v1", "v2"},
		{"v9", "v10"},
		{"V2", "v3"},
		{"v0", "v1"},
		{"garbage", "v1"},
	}
	for _, tc := range cases {
		if got := NextDictVersion(tc.cur); got != tc.want {
			t.Errorf("NextDictVersion(%q) = %q, want %q", tc.cur, got, tc.want)
		}
	}
}

func TestDictEntriesJSONRoundTrip(t *testing.T) {
	if got := DictEntriesJSON(nil); got != "[]" {
		t.Errorf("DictEntriesJSON(nil) = %q, want []", got)
	}
	entries := SeededDict(DictTypeEquName)
	raw := DictEntriesJSON(entries)
	back := ParseDictEntries(raw)
	if len(back) != len(entries) || back[0] != entries[0] {
		t.Errorf("往返后不一致：%v vs %v", back, entries)
	}
	// 脏文本不 panic、回空数组（这两列人手也能改）。
	for _, bad := range []string{"", "{}", "not json", "null"} {
		if got := ParseDictEntries(bad); len(got) != 0 {
			t.Errorf("ParseDictEntries(%q) = %v, want 空", bad, got)
		}
	}
	if got := ParseStringList(""); len(got) != 0 {
		t.Errorf("ParseStringList(\"\") = %v", got)
	}
	if got := ParseStringList(`["A-1"]`); len(got) != 1 || got[0] != "A-1" {
		t.Errorf("ParseStringList = %v", got)
	}
	if got := ParseStringList("oops"); len(got) != 0 {
		t.Errorf("ParseStringList(脏) = %v, want 空", got)
	}
}

func TestPlanProvinceCodeAssignments(t *testing.T) {
	// dry-run：只算映射，不落库（本函数没有 db 句柄 —— 结构上不可能写库）。
	rows := []*mechops.Resource{
		// 已经是合法省标主码 → 跳过（skippedExisting 计数）。
		{ID: 1, ResourceCode: "XT5-SB010-ST-T01-0003", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		// 旧码 → 从 0004 起顺延。
		{ID: 2, ResourceCode: "CAM-002", Name: "摄像机 2", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		{ID: 3, ResourceCode: "CAM-003", Name: "摄像机 3", EquipNameCode: "SB010", EquipPositionCode: "ST-T01"},
		// 缺位置码 → 算不出目标码，跳过。
		{ID: 4, ResourceCode: "CAM-004", EquipNameCode: "SB010"},
		// 另一段前缀，序号独立。
		{ID: 5, ResourceCode: "FAN-005", Name: "风机", EquipNameCode: "SB010", EquipPositionCode: "ST-T02"},
	}
	systemOf := func(*mechops.Resource) string { return "XT5" }
	plan, skippedExisting, skippedMissing := PlanProvinceCodeAssignments(rows, systemOf)
	if skippedExisting != 1 {
		t.Errorf("skippedExisting = %d, want 1", skippedExisting)
	}
	if skippedMissing != 1 {
		t.Errorf("skippedMissing = %d, want 1", skippedMissing)
	}
	if len(plan) != 3 {
		t.Fatalf("plan = %d 行, want 3：%+v", len(plan), plan)
	}
	want := map[uint64]string{
		2: "XT5-SB010-ST-T01-0004",
		3: "XT5-SB010-ST-T01-0005",
		5: "XT5-SB010-ST-T02-0001",
	}
	for _, p := range plan {
		if want[p.ResourceID] != p.NewCode {
			t.Errorf("resource %d → %q, want %q", p.ResourceID, p.NewCode, want[p.ResourceID])
		}
		if p.OldCode == "" {
			t.Errorf("resource %d 丢了 old_code", p.ResourceID)
		}
	}
	// 入参一行都不能被改（dry-run 的定义）。
	for _, r := range rows {
		if r.ID == 2 && r.ResourceCode != "CAM-002" {
			t.Fatalf("dry-run 改了入参：resource 2 = %q", r.ResourceCode)
		}
	}
	// 系统码算不出来 → 全部算 missing（不是"随便给一个系统码"）。
	plan2, _, missing2 := PlanProvinceCodeAssignments(rows, func(*mechops.Resource) string { return "" })
	if len(plan2) != 0 || missing2 != 4 {
		t.Errorf("无系统码时 plan=%d missing=%d, want 0/4", len(plan2), missing2)
	}
	// nil 映射函数（不传 systemOf）也不 panic。
	if p, _, m := PlanProvinceCodeAssignments(rows, nil); len(p) != 0 || m != 4 {
		t.Errorf("systemOf=nil 时 plan=%d missing=%d, want 0/4", len(p), m)
	}
}
