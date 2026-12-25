package mechopsperm

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：PRD-001 §2.4 权限矩阵
//
// 这个文件**不读工程师的测试**，也不引用 grants 的内部结构做自证：它把
// 说明书 §2.4 的九行矩阵逐格抄成"必须成立/必须不成立"两组断言，再拿
// KeysOf / ExpectedPolicies 当被测对象。
//
// 为什么值得再写一遍：工程师的用例全部派生自同一个 grants 表。若有人把矩阵
// 改错**并且**把期望值也一起改错（同一张表里两处同时改），那种用例全绿。
// 这里的每一格都来自 spec.txt:126-128，与代码无关。
// ---------------------------------------------------------------------------

import "testing"

// qaMustHave / qaMustNotHave 是 §2.4 的逐格判定。
//
// 依据（spec.txt:126-128）：
//
//	M8 现场端 H5：A 使用 / D 使用 / S 使用 / V 只读 / F 主用  → 五角色都有 h5:use
//	M9 平台管理  ：A 全权 / D — / S — / V — / F —            → 只有 A 有 audit:*
//	M2 遥测      ：D 读+测试 / F 读                            → D:collect:list+test, F:collect:list
//	M3 告警      ：F 读（本 FA）                               → F:alerts:list
//	M4 工单      ：S 域内读写 / F 建单+填结果                  → S:orders:action, F:orders:write
//	M5 巡检备件  ：D 执行 / F 执行+领件                        → D:inspection:write
//	M6 知识 AI   ：D 回填 / F 检索                             → D:knowledge:write
//	M7 视图经营  ：V 读（不含绩效）/ F —                       → V 无 performance:list, F 无 views/screen
var qaMatrix = []struct {
	role string
	want []string
	deny []string
}{
	{
		// A 全权：45 键一个不少（用 nil 行展开，这里只抽查跨模块的锚点键）。
		role: RoleAdmin,
		want: []string{
			"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write", "mechops:governance:write", "mechops:h5:use",
			"mechops:inspection:plan", "mechops:alerts:export", "mechops:performance:list",
		},
		deny: nil,
	},
	{
		// D 值班员：M9「—」→ 两个审计键都必须不在；M8「使用」→ h5:use 在。
		role: RoleOperator,
		want: []string{
			"mechops:inspection:write", "mechops:knowledge:write", "mechops:h5:use",
			"mechops:collect:test", "mechops:alerts:ack", "mechops:orders:write",
		},
		deny: []string{
			"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write", "mechops:governance:write", "mechops:inspection:plan",
			"mechops:contracts:write", "mechops:ledger:write", "mechops:performance:list",
			"mechops:stock:write", "mechops:fa:write",
		},
	},
	{
		// S 路段管理员：M4「域内读写」→ orders:action；M9「—」→ 无审计。
		role: RoleSection,
		want: []string{
			"mechops:orders:action", "mechops:h5:use", "mechops:inspection:plan",
			"mechops:stock:write", "mechops:fa:write", "mechops:sites:write",
		},
		deny: []string{
			"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write", "mechops:governance:write", "mechops:alerts:write",
			"mechops:collect:write", "mechops:collect:dispatch", "mechops:collect:test",
			"mechops:status:manual", "mechops:contracts:write", "mechops:ledger:write",
			"mechops:types:write", "mechops:views:write",
		},
	},
	{
		// V 只读：M8「只读」→ 有 h5:use；M9/绩效/导出 → 全无；写键一个都不能有。
		role: RoleViewer,
		want: []string{
			"mechops:h5:use", "mechops:resources:list", "mechops:fa:list",
			"mechops:orders:list", "mechops:inspection:list", "mechops:spare:list",
			"mechops:knowledge:list", "mechops:collect:list", "mechops:status:list",
			"mechops:alerts:list",
		},
		deny: []string{
			"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:performance:list", "mechops:resources:export", "mechops:status:export",
			"mechops:alerts:export", "mechops:orders:write", "mechops:inspection:write",
			"mechops:knowledge:write", "mechops:symptoms:write", "mechops:fa:write",
			"mechops:stock:write", "mechops:inspection:plan",
		},
	},
	{
		// F 现场技师：M2/M3 读 + M4 建单填结果 + M5 执行领件 + M8 主用；无 M7/M9，
		// 且**永不**持 inspection:plan（P0-1.2 的 plan/write 分野）。
		role: RoleField,
		want: []string{
			"mechops:collect:list", "mechops:status:list", "mechops:alerts:list",
			"mechops:orders:write", "mechops:inspection:write", "mechops:h5:use",
			"mechops:spare:list", "mechops:resources:list", "mechops:fa:list",
		},
		deny: []string{
			"mechops:inspection:plan", "mechops:audit:list", "mechops:audit:export",
			"mechops:views:list", "mechops:screen:view", "mechops:performance:list",
			"mechops:resources:write", "mechops:fa:write", "mechops:stock:write",
			"mechops:alerts:write", "mechops:alerts:ack", "mechops:contracts:write",
			"mechops:ledger:write", "mechops:orders:action",
		},
	},
}

// TestQAPRD001MatrixCells 逐格检查 §2.4。
func TestQAPRD001MatrixCells(t *testing.T) {
	total := 0
	for _, row := range qaMatrix {
		total += len(row.want) + len(row.deny)
	}
	if total < 90 {
		t.Fatalf("断言格数 = %d，太少了（这份复核至少要覆盖 90 格）", total)
	}
	for _, row := range qaMatrix {
		got := map[string]bool{}
		for _, k := range KeysOf(row.role) {
			got[k] = true
		}
		for _, k := range row.want {
			if !got[k] {
				t.Errorf("%s 缺少 %s（§2.4 要求持有）", row.role, k)
			}
		}
		for _, k := range row.deny {
			if got[k] {
				t.Errorf("%s 持有 %s（§2.4 要求不持有）", row.role, k)
			}
		}
	}
}

// TestQAPRD001RoleSizesAndPolicyCount：四个受限角色的键数 + 130 条 p 行。
//
// A 用 nil 行展开成 45 键，所以 45 + 27 + 30 + 15 + 13 = 130。四个数字直接
// 来自 §2.4 的对齐结果（设计 §3.2），写成字面量是**故意的**：本用例的目的
// 就是让"矩阵又多了/少了一个键"必须有人来改这两个数字，并顺手看一眼设计。
func TestQAPRD001RoleSizesAndPolicyCount(t *testing.T) {
	want := map[string]int{
		RoleAdmin:    45,
		RoleOperator: 27,
		RoleSection:  30,
		RoleViewer:   15,
		RoleField:    13,
	}
	for role, n := range want {
		if got := len(KeysOf(role)); got != n {
			t.Errorf("%s 键数 = %d，want %d（PRD-001 §2.4 对齐后的冻结值）", role, got, n)
		}
	}
	if got := len(ExpectedPolicies()); got != 130 {
		t.Fatalf("ExpectedPolicies() = %d 行，want 130（45+27+30+15+13）", got)
	}
	// 每一行的 domain 必须是 "*"、act 必须等于 ActOf(key) —— 这两条是"播种出来
	// 的 p 行能被 authorize 命中"的前提，没有它们 130 这个数字毫无意义。
	for _, p := range ExpectedPolicies() {
		if p[1] != "*" {
			t.Fatalf("p 行 %v 的 domain 不是 *", p)
		}
		if p[3] != ActOf(p[2]) {
			t.Fatalf("p 行 %v 的 act 与 ActOf 不一致", p)
		}
		if !Has(p[2]) {
			t.Fatalf("p 行 %v 的 obj 不在闭集内", p)
		}
	}
}

// TestQAPRD001NoRoleOwnsAnUnregisteredKey 反向：矩阵里不能出现闭集外的键
// （拼错一个字符就会静默变成"永远不授权"）。
func TestQAPRD001NoRoleOwnsAnUnregisteredKey(t *testing.T) {
	for _, role := range Roles {
		for _, k := range KeysOf(role) {
			if !Has(k) {
				t.Errorf("%s 的矩阵里有闭集外的键 %q", role, k)
			}
		}
	}
	// 且 A 必须拥有闭集里每一个键（nil 行展开 —— 一处漏展开就是生产事故）。
	admin := map[string]bool{}
	for _, k := range KeysOf(RoleAdmin) {
		admin[k] = true
	}
	for _, k := range Keys {
		if !admin[k] {
			t.Errorf("A 没有 %s —— admin 的 nil 行没有展开完整", k)
		}
	}
}

// TestQAPRD001PendingEndpointsIsTwo：欠账表恰为 2 条且与上限相等。
func TestQAPRD001PendingEndpointsIsTwo(t *testing.T) {
	if len(PendingEndpoints) != 2 {
		t.Fatalf("怠账表 %d 条，want 2：%v", len(PendingEndpoints), PendingEndpoints)
	}
	if len(PendingEndpoints) != PendingEndpointsMax {
		t.Fatalf("欠账 %d 条 != 上限 %d", len(PendingEndpoints), PendingEndpointsMax)
	}
	for _, k := range []string{"mechops:symptoms:write", "mechops:orders:action"} {
		if _, ok := PendingEndpoints[k]; !ok {
			t.Errorf("欠账表缺 %s", k)
		}
	}
	// 欠账表里的键必须在闭集里（不然它就是一条拼错的记录，永远也结不掉）。
	for k := range PendingEndpoints {
		if !Has(k) {
			t.Errorf("欠账表里的 %q 不在闭集内", k)
		}
	}
}
