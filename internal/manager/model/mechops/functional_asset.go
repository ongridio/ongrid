package mechops

import (
	"strings"
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 功能体（FR-104）
//
// 功能体是「资源之上的聚合视图」，不是第 14 类资源（排期文档 D-2）：一条车道、
// 一座隧道、一个收费站由若干台账设备按角色组合而成，状态由成员状态推导，成员
// 关系单独落在 mechops_fa_members。功能体本身没有采集通道、没有协议。
// ---------------------------------------------------------------------------

// 4 种建模模式（FR-104「先定模式，再定成员」）。模式决定状态算法，成员只填
// 角色与最小可用数，不允许自定义公式。
const (
	// FaPatternChannel 通道型：一条通道/车道，成员串行可用才算正常。
	FaPatternChannel = "channel"
	// FaPatternSegment 区段型：一段区段（隧道照明段、通风段）。
	FaPatternSegment = "segment"
	// FaPatternNode 节点型：层级节点（隧道 → 照明段/通风段）。子节点优先是 FA；
	// 同一节点不得既挂子 FA 又挂设备（D-04）—— 空节点可先挂设备或先挂子 FA，
	// 选定一类后另一类即锁死。
	FaPatternNode = "node"
	// FaPatternSystem 系统型：一组对等服务（双 RSU、双中心服务器）。
	FaPatternSystem = "system"
)

// allFaPatterns is the closed 4-pattern set.
var allFaPatterns = []string{FaPatternChannel, FaPatternSegment, FaPatternNode, FaPatternSystem}

// AllFaPatterns returns a copy of the 4-pattern set.
func AllFaPatterns() []string {
	out := make([]string, len(allFaPatterns))
	copy(out, allFaPatterns)
	return out
}

// IsValidFaPattern reports whether p is one of the 4 patterns.
func IsValidFaPattern(p string) bool {
	for _, v := range allFaPatterns {
		if p == v {
			return true
		}
	}
	return false
}

// NormalizeFaPattern lowercases and trims p; unknown values collapse to
// segment (the most restrictive pattern).
func NormalizeFaPattern(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if IsValidFaPattern(p) {
		return p
	}
	return FaPatternSegment
}

// 5 状态字典（PRD 3.1「状态字典（功能体）」）。可用率贡献见
// biz/mechops 的 FaStateAvailabilityFactor。
const (
	FaStateNormal      = "normal"
	FaStateDegraded    = "degraded"
	FaStateDown        = "down"
	FaStateMaintenance = "maintenance"
	FaStateUnknown     = "unknown"
)

// allFaStates is the closed 5-state FA dictionary.
var allFaStates = []string{FaStateNormal, FaStateDegraded, FaStateDown, FaStateMaintenance, FaStateUnknown}

// AllFaStates returns a copy of the 5-state dictionary.
func AllFaStates() []string {
	out := make([]string, len(allFaStates))
	copy(out, allFaStates)
	return out
}

// IsValidFaState reports whether s is one of the 5 FA states.
func IsValidFaState(s string) bool {
	for _, v := range allFaStates {
		if s == v {
			return true
		}
	}
	return false
}

// 成员角色三态（FR-104 硬规则 2）：required「少了就不算服务」、redundant
// 「按组算 n_of_m」、optional「坏了只降级」。
const (
	FaMemberRequired  = "required"
	FaMemberOptional  = "optional"
	FaMemberRedundant = "redundant"
)

// allFaMemberRoles is the closed 3-role set.
var allFaMemberRoles = []string{FaMemberRequired, FaMemberOptional, FaMemberRedundant}

// AllFaMemberRoles returns a copy of the 3-role set.
func AllFaMemberRoles() []string {
	out := make([]string, len(allFaMemberRoles))
	copy(out, allFaMemberRoles)
	return out
}

// IsValidFaMemberRole reports whether r is required / optional / redundant.
func IsValidFaMemberRole(r string) bool {
	for _, v := range allFaMemberRoles {
		if r == v {
			return true
		}
	}
	return false
}

// 冗余模式（mechops_functional_assets.redundancy_mode）。
const (
	FaRedundancyNone  = "none"
	FaRedundancyNOfM  = "n_of_m"
	FaRedundancyGroup = "group"
)

// IsValidFaRedundancy reports whether m is none / n_of_m / group.
func IsValidFaRedundancy(m string) bool {
	switch m {
	case FaRedundancyNone, FaRedundancyNOfM, FaRedundancyGroup:
		return true
	}
	return false
}

// FA 层级与成员数量的边界（FR-104「单 FA 成员 1~50 个」「L1~L3 层级」）。
const (
	// FaLevelMin / FaLevelMax bound fa_level.
	FaLevelMin = 1
	FaLevelMax = 3
	// FaMemberMin / FaMemberMax bound the member count of one functional asset.
	FaMemberMin = 1
	FaMemberMax = 50
	// FaCriticalityMin / FaCriticalityMax bound criticality_weight (SA 权重 1~5).
	FaCriticalityMin = 1
	FaCriticalityMax = 5
)

// FunctionalAsset is one row of mechops_functional_assets.
//
// site_code / section_code / dom are denormalised from the site row exactly like
// mechops_resources, so a FA list filtered by section or domain never joins.
type FunctionalAsset struct {
	ID                uint64  `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	FaCode            string  `gorm:"column:fa_code;size:64;not null;uniqueIndex:uk_fa_code,priority:1" json:"fa_code"`
	FaType            string  `gorm:"column:fa_type;size:64;not null;index:idx_fa_type,priority:1" json:"fa_type"`
	TemplateCode      string  `gorm:"column:template_code;size:64;not null;default:''" json:"template_code"`
	FaLevel           int     `gorm:"column:fa_level;not null;default:1" json:"fa_level"`
	Pattern           string  `gorm:"column:pattern;size:16;not null" json:"pattern"`
	ParentFaID        *uint64 `gorm:"column:parent_fa_id;index:idx_fa_parent" json:"parent_fa_id,omitempty"`
	SiteID            uint64  `gorm:"column:site_id;not null;index:idx_fa_site" json:"site_id"`
	SiteCode          string  `gorm:"column:site_code;size:64;not null;default:''" json:"site_code"`
	SectionCode       string  `gorm:"column:section_code;size:64;not null;default:'';index:idx_fa_section" json:"section_code"`
	Dom               string  `gorm:"column:dom;size:64;not null;default:'';index:idx_fa_dom,priority:1" json:"dom"`
	CriticalityWeight int     `gorm:"column:criticality_weight;not null;default:3" json:"criticality_weight"`
	RedundancyMode    string  `gorm:"column:redundancy_mode;size:16;not null;default:none" json:"redundancy_mode"`
	// RedundancyRulesJSON 是实例化时从模板快照下来的「组名 → 组内最小可用数」，
	// 形如 {"rsu":1}（D-06）。空对象表示"没有组规则，用 n=1 兜底"。
	//
	// 为什么快照而不是运行时读模板：PRD FR-104 规则 4「模板变更不自动改已确认
	// 实例」。模板是代码资产，随版本发布就会变；实例必须留住它被建模那天的口径，
	// 否则一次发版会悄悄改掉全场功能体的判定标准，而且没人能从数据上发现。
	//
	// ⚠️ **不许给这一列加 `default:`**：MySQL 8.0 的 TEXT / BLOB / JSON 列
	// 不接受字面量 DEFAULT（只接受 `DEFAULT (expr)`，8.0.13+），GORM 会把
	// `default:'{}'` 直出成 `DEFAULT '{}'` → AutoMigrate 报
	// `Error 1101 (42000): BLOB, TEXT, GEOMETRY or JSON column ... can't have
	// a default value`，manager 启动即崩（生产上就是这条把 r15 打回 r14 的）。
	// 默认值只在 Go 侧由 SnapshotRedundancyRules 给出（空规则就是 "{}"）；
	// 去掉 DB 默认后落库的是 ''，解析侧（ParseFAStateGroups）同样接受。
	// 守卫见 data/mechops/store/migrate_text_default_test.go。
	RedundancyRulesJSON string `gorm:"column:redundancy_rules_json;type:text;not null" json:"redundancy_rules_json"`
	// CollectTierOverride 是这个功能体对三档遥测的人工覆盖（T-15）。
	// 取值 ''（不覆盖）/ T0 / T1 / T2；非法值在写入口就被归一成 ''（配置类的
	// 脏值不能让采集停摆，也不该让一个拼错的档位把设备推成 5 秒深采）。
	// 存在功能体上而不是设备上：运营是按"这条服务有多重要"来调档的，不是逐台调。
	CollectTierOverride string                `gorm:"column:collect_tier_override;size:8;not null;default:''" json:"collect_tier_override"`
	MinRequired         int                   `gorm:"column:min_required;not null;default:1" json:"min_required"`
	State               string                `gorm:"column:state;size:16;not null;default:unknown;index:idx_fa_dom,priority:2" json:"state"`
	StateReason         string                `gorm:"column:state_reason;size:255;not null;default:''" json:"state_reason"`
	StateModeOverride   string                `gorm:"column:state_mode_override;size:16;not null;default:''" json:"state_mode_override"`
	ConfirmedAt         *time.Time            `gorm:"column:confirmed_at" json:"confirmed_at,omitempty"`
	Enabled             bool                  `gorm:"column:enabled;not null;default:true;index:idx_fa_type,priority:2" json:"enabled"`
	ComputedAt          *time.Time            `gorm:"column:computed_at;index:idx_fa_computed" json:"computed_at,omitempty"`
	CreatedAt           time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt           time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt           *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker        soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_fa_code,priority:2" json:"-"`
}

func (FunctionalAsset) TableName() string { return "mechops_functional_assets" }

// FaMember is one resource inside a functional asset.
//
// uk_fa_member(fa_id, resource_id, delete_marker) is what makes "同一 FA 内
// resource_id 不重复" a database invariant, not just a pre-flight check.
type FaMember struct {
	ID         uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	FaID       uint64 `gorm:"column:fa_id;not null;uniqueIndex:uk_fa_member,priority:1;index:idx_fam_fa" json:"fa_id"`
	ResourceID uint64 `gorm:"column:resource_id;not null;uniqueIndex:uk_fa_member,priority:2;index:idx_fam_res" json:"resource_id"`
	// MemberRole carries a database-level CHECK on top of the biz-layer guard.
	//
	// 为什么不能只靠 biz：AddFAMember 会拒非法角色，但 store 是任何脚本、导入
	// 任务、修复脚本都能到达的最后一层。种进 'primary' 这种值的行不会报错，
	// 状态推导（biz.DeriveFAState）把它当 unknown 处理 —— 静默错算，比报错难查
	// 得多。T-12 的三种角色语义（required 每个都必需 / redundant 组内 n 台 /
	// optional 只降级）也是靠这个封闭集合才成立的。
	//
	// 两个部署前提：
	//   - SQLite：AutoMigrate 加 CHECK 要**重建表**（rename → create → copy →
	//     drop），行数据保留，但迁移期间该表不可写；已验证重复执行幂等。
	//   - MySQL：CHECK 只有 8.0.16+ 才真正强制，低版本会解析后静默忽略。
	//     也就是说这个约束在低版本 MySQL 上退化成注释 —— biz 层的校验仍是必须的。
	MemberRole      string                `gorm:"column:member_role;size:16;not null;check:chk_fa_member_role,member_role IN ('required','optional','redundant')" json:"member_role"`
	RedundancyGroup string                `gorm:"column:redundancy_group;size:32;not null;default:''" json:"redundancy_group"`
	Weight          float64               `gorm:"column:weight;type:decimal(4,2);not null;default:1.00" json:"weight"`
	CreatedAt       time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt       time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt       *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker    soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_fa_member,priority:3" json:"-"`
}

func (FaMember) TableName() string { return "mechops_fa_members" }
