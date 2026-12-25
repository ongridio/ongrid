package mechops

// ---------------------------------------------------------------------------
// PRD-001 §2.4（说明书 §2.4 权限矩阵）—— 把 9×5 矩阵写成字面量表，对测 KeysOf
//
// 为什么需要这一条：键面（45 键）已经有三处门禁，但**矩阵本身**没有一处
// "与说明书逐格对齐"的断言。§2.4 是九模块 × 五角色的一张表，每一格是一句
// 中文（"读写" / "域内读" / "执行" / "回填" / "只读" / "—"）。中文没法直接测，
// 所以这里把它翻译成**可执行的两种断言**：
//
//	need  该格必须含有的键（"读"至少要有读键、"读写"要读写都有）
//	nope  该格必须没有的键（"—" 与"只读"的边界靠它表达）
//
// 说明书改版时（比如某格从"读"变"读写"）这条会红 —— **那正是想要的摩擦**：
// 矩阵改动必须同时改代码与这张表，而不是改完代码没人知道说明书对不上了。
//
// 映射口径（哪一模块管哪些键）写在本文件里，因为它就是"模块"这个词在代码里的
// 唯一解释；§2.4 没有给键名，只给了模块名。
// ---------------------------------------------------------------------------

import (
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// prdSpecModules 把 45 个键分进 §2.4 的九个模块。
//
// 分配原则：**按"这个键的端点属于说明书哪一章"**，而不是按路由前缀。所以
// `contracts:write`（数据契约）与 `ledger:write`（台账抽检）都在 M1（资产），
// `governance:write` 在 M6（知识/AI 的发布评审），`symptoms:write` 在 M3（告警）。
//
// 每个键恰好出现一次 —— 有断言守着（见 TestPRDSpecMatrixCoversEveryKeyOnce）。
var prdSpecModules = []struct {
	Code string
	Name string
	Keys []string
}{
	{
		Code: "M1", Name: "资产与功能体",
		Keys: []string{
			"mechops:types:list", "mechops:types:write",
			"mechops:sites:list", "mechops:sites:write",
			"mechops:resources:list", "mechops:resources:write", "mechops:resources:export",
			"mechops:fa:list", "mechops:fa:write",
			"mechops:ledger:write", "mechops:contracts:write",
		},
	},
	{
		Code: "M2", Name: "遥测",
		Keys: []string{
			"mechops:collect:list", "mechops:collect:write",
			"mechops:collect:dispatch", "mechops:collect:test",
			"mechops:status:list", "mechops:status:export", "mechops:status:manual",
		},
	},
	{
		Code: "M3", Name: "告警",
		Keys: []string{
			"mechops:alerts:list", "mechops:alerts:write", "mechops:alerts:ack",
			"mechops:alerts:escalate", "mechops:alerts:export",
			"mechops:diagnosis:list", "mechops:symptoms:write",
		},
	},
	{
		Code: "M4", Name: "工单",
		Keys: []string{
			"mechops:orders:list", "mechops:orders:write", "mechops:orders:action",
		},
	},
	{
		Code: "M5", Name: "巡检备件",
		Keys: []string{
			"mechops:inspection:list", "mechops:inspection:write", "mechops:inspection:plan",
			"mechops:spare:list", "mechops:stock:write",
		},
	},
	{
		Code: "M6", Name: "知识 AI",
		Keys: []string{
			"mechops:knowledge:list", "mechops:knowledge:write", "mechops:governance:write",
		},
	},
	{
		Code: "M7", Name: "视图经营",
		Keys: []string{
			"mechops:views:list", "mechops:views:write", "mechops:screen:view",
			"mechops:performance:list",
		},
	},
	{
		Code: "M8", Name: "现场端 H5",
		Keys: []string{"mechops:h5:use"},
	},
	{
		Code: "M9", Name: "平台管理",
		Keys: []string{
			"mechops:audit:list", "mechops:audit:export",
			"mechops:iam:list", "mechops:settings:write",
		},
	},
}

// prdSpecCells 是 §2.4 那张表的逐格翻译（9 模块 × 5 角色 = 45 格）。
//
//	need  必含（"读"→读键；"读写"→读写都有；"执行/回填"→那个写键）
//	nope  必不含（"—" 与"只读"的边界）
type prdSpecCell struct {
	Module string
	Role   string
	Spec   string // 说明书原文，供人对照
	Need   []string
	Nope   []string
}

var prdSpecCells = []prdSpecCell{
	// ---- M1 资产与功能体：A 读写 / D 读 / S 域内读写 / V 读 / F 读（仅设备卡）----
	{"M1", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:resources:list", "mechops:resources:write", "mechops:fa:write"}, nil},
	{"M1", mechopsperm.RoleOperator, "读",
		[]string{"mechops:types:list", "mechops:sites:list", "mechops:resources:list", "mechops:fa:list"},
		[]string{"mechops:resources:write", "mechops:fa:write", "mechops:types:write",
			"mechops:ledger:write", "mechops:contracts:write"}},
	{"M1", mechopsperm.RoleSection, "域内读写",
		[]string{"mechops:resources:write", "mechops:sites:write", "mechops:fa:write"},
		[]string{"mechops:types:write", "mechops:ledger:write", "mechops:contracts:write"}},
	{"M1", mechopsperm.RoleViewer, "读",
		[]string{"mechops:types:list", "mechops:sites:list", "mechops:resources:list", "mechops:fa:list"},
		[]string{"mechops:resources:write", "mechops:fa:write", "mechops:resources:export"}},
	{"M1", mechopsperm.RoleField, "读（仅设备卡）",
		[]string{"mechops:resources:list", "mechops:fa:list"},
		[]string{"mechops:resources:write", "mechops:types:write", "mechops:fa:write"}},

	// ---- M2 遥测：A 读写 / D 读 + 测试 / S 域内读 / V 读 / F 读 ----
	{"M2", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:collect:write", "mechops:collect:dispatch", "mechops:status:manual"}, nil},
	{"M2", mechopsperm.RoleOperator, "读 + 测试",
		[]string{"mechops:collect:list", "mechops:collect:test", "mechops:status:list"},
		[]string{"mechops:collect:write", "mechops:collect:dispatch"}},
	{"M2", mechopsperm.RoleSection, "域内读",
		[]string{"mechops:collect:list", "mechops:status:list"},
		[]string{"mechops:collect:write", "mechops:collect:dispatch", "mechops:collect:test",
			"mechops:status:manual"}},
	{"M2", mechopsperm.RoleViewer, "读",
		[]string{"mechops:collect:list", "mechops:status:list"},
		[]string{"mechops:collect:write", "mechops:status:manual", "mechops:status:export"}},
	// PRD-001 §2.4 M2：F 列是「读」—— 本轮补的 collect:list / status:list 就是这一格。
	{"M2", mechopsperm.RoleField, "读",
		[]string{"mechops:collect:list", "mechops:status:list"},
		[]string{"mechops:collect:write", "mechops:collect:dispatch", "mechops:status:manual"}},

	// ---- M3 告警：A 读写 / D 确认静默 / S 域内确认 / V 读 / F 读（本 FA）----
	{"M3", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:alerts:write", "mechops:alerts:ack", "mechops:alerts:escalate"}, nil},
	{"M3", mechopsperm.RoleOperator, "确认/静默",
		[]string{"mechops:alerts:list", "mechops:alerts:ack", "mechops:alerts:escalate"},
		[]string{"mechops:alerts:write"}},
	{"M3", mechopsperm.RoleSection, "域内确认",
		[]string{"mechops:alerts:ack", "mechops:alerts:escalate"},
		[]string{"mechops:alerts:write"}},
	{"M3", mechopsperm.RoleViewer, "读",
		[]string{"mechops:alerts:list", "mechops:diagnosis:list"},
		[]string{"mechops:alerts:write", "mechops:alerts:ack", "mechops:alerts:escalate"}},
	// PRD-001 §2.4 M3：F 列是「读（本 FA）」—— 本轮补的 alerts:list 就是这一格，
	// 同时 three 个读面各补了行级谓词（§2.2.5）才敢授。
	{"M3", mechopsperm.RoleField, "读（本 FA）",
		[]string{"mechops:alerts:list"},
		[]string{"mechops:alerts:write", "mechops:alerts:ack", "mechops:alerts:escalate"}},

	// ---- M4 工单：A 读写 / D 读写 / S 域内读写 / V 读 / F 建单填结果 ----
	{"M4", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:orders:list", "mechops:orders:write", "mechops:orders:action"}, nil},
	{"M4", mechopsperm.RoleOperator, "读写",
		[]string{"mechops:orders:list", "mechops:orders:write", "mechops:orders:action"}, nil},
	// PRD-001 §2.4 M4：S「域内读写」⇒ orders:action（本轮净增之一）。
	{"M4", mechopsperm.RoleSection, "域内读写",
		[]string{"mechops:orders:list", "mechops:orders:write", "mechops:orders:action"}, nil},
	{"M4", mechopsperm.RoleViewer, "读",
		[]string{"mechops:orders:list"},
		[]string{"mechops:orders:write", "mechops:orders:action"}},
	{"M4", mechopsperm.RoleField, "建单 / 填结果",
		[]string{"mechops:orders:list", "mechops:orders:write"},
		[]string{"mechops:orders:action"}},

	// ---- M5 巡检备件：A 读写 / D 执行 / S 域内读写 / V 读 / F 执行领件 ----
	{"M5", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:inspection:plan", "mechops:inspection:write", "mechops:stock:write"}, nil},
	// PRD-001 §2.4 M5：D「执行」⇒ inspection:write（本轮净增之一）。
	{"M5", mechopsperm.RoleOperator, "执行",
		[]string{"mechops:inspection:list", "mechops:inspection:write", "mechops:spare:list"},
		[]string{"mechops:inspection:plan", "mechops:stock:write"}},
	{"M5", mechopsperm.RoleSection, "域内读写",
		[]string{"mechops:inspection:plan", "mechops:inspection:write", "mechops:stock:write"}, nil},
	{"M5", mechopsperm.RoleViewer, "读",
		[]string{"mechops:inspection:list", "mechops:spare:list"},
		[]string{"mechops:inspection:write", "mechops:inspection:plan", "mechops:stock:write"}},
	{"M5", mechopsperm.RoleField, "执行 / 领件",
		[]string{"mechops:inspection:list", "mechops:inspection:write", "mechops:spare:list"},
		[]string{"mechops:inspection:plan", "mechops:stock:write"}},

	// ---- M6 知识 AI：A 读写 / D 回填 / S 读 / V 读 / F 检索 ----
	{"M6", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:knowledge:list", "mechops:knowledge:write", "mechops:governance:write"}, nil},
	// PRD-001 §2.4 M6：D「回填」⇒ knowledge:write（本轮净增之一）。
	{"M6", mechopsperm.RoleOperator, "回填",
		[]string{"mechops:knowledge:list", "mechops:knowledge:write"},
		[]string{"mechops:governance:write"}},
	{"M6", mechopsperm.RoleSection, "读",
		[]string{"mechops:knowledge:list"},
		[]string{"mechops:knowledge:write", "mechops:governance:write"}},
	{"M6", mechopsperm.RoleViewer, "读",
		[]string{"mechops:knowledge:list"},
		[]string{"mechops:knowledge:write", "mechops:governance:write"}},
	{"M6", mechopsperm.RoleField, "检索",
		[]string{"mechops:knowledge:list"},
		[]string{"mechops:knowledge:write", "mechops:governance:write"}},

	// ---- M7 视图经营：A 读写 / D 读 / S 域内读 / V 读（不含绩效）/ F ——
	{"M7", mechopsperm.RoleAdmin, "读写",
		[]string{"mechops:views:write", "mechops:screen:view", "mechops:performance:list"}, nil},
	{"M7", mechopsperm.RoleOperator, "读",
		[]string{"mechops:views:list", "mechops:screen:view"},
		[]string{"mechops:views:write", "mechops:performance:list"}},
	{"M7", mechopsperm.RoleSection, "域内读",
		[]string{"mechops:views:list", "mechops:screen:view", "mechops:performance:list"},
		[]string{"mechops:views:write"}},
	{"M7", mechopsperm.RoleViewer, "读（不含绩效）",
		[]string{"mechops:views:list", "mechops:screen:view"},
		[]string{"mechops:views:write", "mechops:performance:list"}},
	{"M7", mechopsperm.RoleField, "—",
		nil, []string{"mechops:views:list", "mechops:screen:view", "mechops:performance:list"}},

	// ---- M8 现场端 H5：A 使用 / D 使用 / S 使用 / V 只读 / F 主用 ----
	//
	// §2.2.3 之后 h5:use 是**入口/只读面**键，五个角色全部持有；"V 只读"由
	// **写键缺失**表达（H5 的写路由挂 orders:write / inspection:write）。
	{"M8", mechopsperm.RoleAdmin, "使用", []string{"mechops:h5:use"}, nil},
	{"M8", mechopsperm.RoleOperator, "使用", []string{"mechops:h5:use"}, nil},
	{"M8", mechopsperm.RoleSection, "使用", []string{"mechops:h5:use"}, nil},
	{"M8", mechopsperm.RoleViewer, "只读",
		[]string{"mechops:h5:use"},
		[]string{"mechops:orders:write", "mechops:inspection:write"}},
	{"M8", mechopsperm.RoleField, "主用",
		[]string{"mechops:h5:use", "mechops:orders:write", "mechops:inspection:write"}, nil},

	// ---- M9 平台管理：A 全权 / D·S·V·F 全部「—」----
	{"M9", mechopsperm.RoleAdmin, "全权",
		[]string{"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write"}, nil},
	{"M9", mechopsperm.RoleOperator, "—", nil,
		[]string{"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write"}},
	{"M9", mechopsperm.RoleSection, "—", nil,
		[]string{"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write"}},
	{"M9", mechopsperm.RoleViewer, "—", nil,
		[]string{"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write"}},
	{"M9", mechopsperm.RoleField, "—", nil,
		[]string{"mechops:audit:list", "mechops:audit:export", "mechops:iam:list",
			"mechops:settings:write"}},
}

// TestPRDSpecMatrixCoversEveryKeyOnce 是这张表自己的地基：45 个键必须**恰好**
// 各出现一次，否则"某格漏了"会被"某格重复了"抵消，矩阵对测就变成空转。
func TestPRDSpecMatrixCoversEveryKeyOnce(t *testing.T) {
	seen := map[string]string{}
	for _, m := range prdSpecModules {
		if len(m.Keys) == 0 {
			t.Errorf("%s %s 没有键：模块与键的映射漏了", m.Code, m.Name)
		}
		for _, k := range m.Keys {
			if prev, dup := seen[k]; dup {
				t.Errorf("键 %q 同时出现在 %s 与 %s（每个键只能属于一个模块）", k, prev, m.Code)
			}
			seen[k] = m.Code
			if !mechopsperm.Has(k) {
				t.Errorf("%s 里的 %q 不在 45 键闭集内（键名写错了？）", m.Code, k)
			}
		}
	}
	if len(seen) != mechopsperm.KeyCount {
		t.Fatalf("矩阵覆盖 %d 个键，want %d（有键没被分配进任何模块）", len(seen), mechopsperm.KeyCount)
	}
	for _, k := range mechopsperm.Keys {
		if _, ok := seen[k]; !ok {
			t.Errorf("键 %q 没有归入任何模块", k)
		}
	}
}

// TestPRDSpecModulesKeysMatchMatrix 反向：模块里列的每个键，该模块的**适用角色**
// 至少要有人持有（否则那是"分配错了模块"或"这个键是死的"）。
func TestPRDSpecModulesKeysMatchMatrix(t *testing.T) {
	for _, m := range prdSpecModules {
		for _, k := range m.Keys {
			held := false
			for _, role := range mechopsperm.Roles {
				for _, got := range mechopsperm.KeysOf(role) {
					if got == k {
						held = true
					}
				}
			}
			if !held {
				t.Errorf("%s 的键 %q 没有任何角色持有（死键）", m.Code, k)
			}
		}
	}
}

// TestPRDSpecCellsAgainstKeysOf 是核心：§2.4 的每一格都要能与代码对上。
//
// 45 格必须齐（9 模块 × 5 角色）—— 少一格就是"说明书里那一格没人管"。
func TestPRDSpecCellsAgainstKeysOf(t *testing.T) {
	// ① 覆盖面：45 格、每 (模块, 角色) 唯一。
	type cellKey struct{ module, role string }
	got := map[cellKey]prdSpecCell{}
	for _, c := range prdSpecCells {
		k := cellKey{c.Module, c.Role}
		if _, dup := got[k]; dup {
			t.Errorf("(%s, %s) 出现了两次", c.Module, c.Role)
		}
		got[k] = c
	}
	for _, m := range prdSpecModules {
		for _, role := range mechopsperm.Roles {
			if _, ok := got[cellKey{m.Code, role}]; !ok {
				t.Errorf("§2.4 缺一格：%s %s × %s", m.Code, m.Name, role)
			}
		}
	}
	if want := len(prdSpecModules) * len(mechopsperm.Roles); len(got) != want {
		t.Fatalf("矩阵格数 = %d，want %d（9 模块 × 5 角色）", len(got), want)
	}

	// ② 逐格断言。
	holds := func(role, key string) bool {
		for _, k := range mechopsperm.KeysOf(role) {
			if k == key {
				return true
			}
		}
		return false
	}
	for _, c := range prdSpecCells {
		for _, key := range c.Need {
			// "mechops:resources:read" 这种是笔误保护：不存在该键时直接红，
			// 而不是静默通过（一个不存在的键永远"不持有"，nope 会假绿）。
			if !mechopsperm.Has(key) {
				t.Errorf("§2.4 %s×%s（%s）的 need 里写了不存在的键 %q", c.Module, c.Role, c.Spec, key)
				continue
			}
			if !holds(c.Role, key) {
				t.Errorf("§2.4 %s（%s）× %s 写的是「%s」，但代码里缺 %q",
					c.Module, moduleName(c.Module), c.Role, c.Spec, key)
			}
		}
		for _, key := range c.Nope {
			if !mechopsperm.Has(key) {
				t.Errorf("§2.4 %s×%s 的 nope 里写了不存在的键 %q", c.Module, c.Role, key)
				continue
			}
			if holds(c.Role, key) {
				t.Errorf("§2.4 %s（%s）× %s 写的是「%s」，但代码里持有 %q",
					c.Module, moduleName(c.Module), c.Role, c.Spec, key)
			}
		}
	}
}

// TestPRDSpecM9IsAdminOnly 是 §2.4 里最硬的一格（M9 平台管理）：
// 四个非 A 角色在 M9 上是「—」，一个键都不能有。
//
// 单独再写一条是因为它是本轮**唯一一处收授权**（D/S/V 失去两个审计键）：
// 只要有人的矩阵把它加回去，这条会单独报出"M9 不再是 A 专属"。
func TestPRDSpecM9IsAdminOnly(t *testing.T) {
	for _, role := range []string{
		mechopsperm.RoleOperator, mechopsperm.RoleSection,
		mechopsperm.RoleViewer, mechopsperm.RoleField,
	} {
		for _, key := range prdSpecModules[len(prdSpecModules)-1].Keys {
			for _, got := range mechopsperm.KeysOf(role) {
				if got == key {
					t.Errorf("§2.4 M9「平台管理」对 %s 是「—」，但代码里持有 %q", role, key)
				}
			}
		}
	}
}

func moduleName(code string) string {
	for _, m := range prdSpecModules {
		if m.Code == code {
			return m.Name
		}
	}
	return code
}
