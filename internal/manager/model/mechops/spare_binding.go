package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 备件与"故障"、"备件与备件"的两张关系表（T-36 / FR-503，第 31、32 张）
//
// 为什么这两件事各占一张表而不是合成一张"备件关系"表：它们的核对键、唯一
// 冲突的业务含义、以及"重复登记"的处理方式完全不同 ——
//
//	故障绑定  四元组 (备件, 设备类型, 子类型, 故障码)。重复登记 = 同一处维修
//	          被写了两条用量，答案有歧义 → 409 并让人去改那一条。
//	替代关系  有向二边 (part_id → alt_part_id)。A→B 与 B→A 是两条**各自独立**
//	          的登记（R-36-3 原文），备注与兼容级别各写各的。
//
// 合成一张表就只能用一个联合唯一键，而上面两种唯一的语义根本不同：一个是
// "同一个问题只能有一个答案"，一个是"有向边不能重边"。合并的代价是让两者都
// 变成"看起来对但语义错"的唯一约束。
//
// 为什么关系表也带 delete_marker：解除绑定/撤销替代是真实业务（型号停用、
// 登记错了）。软删之后实体行的历史（谁在什么时候登记的）还要留着 —— 与
// mechops_inspection_runs 那种"发生过的事"不同，关系是**当前状态**，
// 可以被撤销。
// ---------------------------------------------------------------------------

// SpareFaultBinding 把一件备件绑到「设备类型 + 子类型 + 故障码」并给定单次用量。
//
// uk_spare_binding 的五列顺序写死并带 priority：四元组是 R-36-2 的重复判定键，
// 末列 delete_marker 是项目铁律（spare.go:152 的既有裁定）—— 否则软删一条绑定
// 之后，同一四元组**永久建不回来**（唯一索引里还留着那条已删的行）。
//
// idx_fb_lookup 是**反查**方向（工单详情按「类型 + 子类型 + 故障码」问"该换哪些
// 件"）。唯一键首列是 spare_part_id，反查用不上它；没有这条索引就是全表扫，
// 而这张表的行数随"备件数 × 故障码数"增长，是备件域里最容易变大的关系表。
type SpareFaultBinding struct {
	ID          uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SparePartID uint64 `gorm:"column:spare_part_id;not null;uniqueIndex:uk_spare_binding,priority:1" json:"spare_part_id"`
	// ResourceType 取值来自 mechops_resource_types.name（13 类目录，不是枚举常量）：
	// 目录可运维新增，而把 13 个字面量写进 CHECK/闭集会让"新加一类设备"变成一次
	// 发版。校验打目录见 biz/mechops/spare_binding_uc.go。
	ResourceType string `gorm:"column:resource_type;size:64;not null;uniqueIndex:uk_spare_binding,priority:2;index:idx_fb_lookup,priority:1" json:"resource_type"`
	// Subtype 允许空串 = 该类型下所有子类型通用（"摄像机离线"不分枪机/球机）。
	// 空串进唯一索引是有意的：它让"通用绑定"也只能有一条。
	Subtype   string `gorm:"column:subtype;size:64;not null;default:'';uniqueIndex:uk_spare_binding,priority:3;index:idx_fb_lookup,priority:2" json:"subtype"`
	FaultCode string `gorm:"column:fault_code;size:64;not null;uniqueIndex:uk_spare_binding,priority:4;index:idx_fb_lookup,priority:3" json:"fault_code"`
	// QtyPerRepair 是单次维修的预填用量。必须 >0（0 与负数是录错，不是"不用件"）；
	// 上限挡的是"多打两个零"—— 它会被原样预填进领用单，多一个零就是多领 9 倍的件。
	QtyPerRepair int    `gorm:"column:qty_per_repair;not null;default:1" json:"qty_per_repair"`
	Note         string `gorm:"column:note;size:255;not null;default:''" json:"note"`
	// CreatedBy 是"谁登记的这条用量"。故障推荐靠它决定预填几个，追责要能追到人。
	CreatedBy    uint64                `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_spare_binding,priority:5" json:"-"`
}

func (SpareFaultBinding) TableName() string { return "mechops_spare_fault_bindings" }

// SpareSubstitute 是"备件 A 可由备件 B 替代"这条**有向**登记。
//
// 方向只在一个地方定义：PartID 缺件时看 AltPartID。反向（B 缺件时能不能用 A）
// 是**另一条记录**，不会因为这条存在而出现（R-36-3）。这条纪律必须落在存储层，
// 因为最容易犯的错是"登记的时候顺手补一条反向，反正对称" —— 而兼容级别往往
// 不对称（大功率电源能顶小功率，反过来会烧）。
//
// uk_spare_sub 三列：(part_id, alt_part_id, delete_marker)。末列理由同
// SpareFaultBinding —— 撤销过的替代关系要能重新登记回来。
type SpareSubstitute struct {
	ID        uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	PartID    uint64 `gorm:"column:part_id;not null;uniqueIndex:uk_spare_sub,priority:1" json:"part_id"`
	AltPartID uint64 `gorm:"column:alt_part_id;not null;uniqueIndex:uk_spare_sub,priority:2;index:idx_sub_alt" json:"alt_part_id"`
	// Compatibility 取值见 spare.go 的三值闭集（full / adapted / emergency）。
	// 存字符串而不是 tinyint：告警与报表要直接输出它，枚举数字每次都得反查一遍表。
	Compatibility string `gorm:"column:compatibility;size:16;not null;default:full" json:"compatibility"`
	// Remark 是**必填**（R-36-3 原文）：替代关系是"现场敢不敢装"的依据，
	// 一条没有理由的"可以替代"在事后追责时等于没登记。校验在 biz。
	Remark       string                `gorm:"column:remark;size:255;not null;default:''" json:"remark"`
	CreatedBy    uint64                `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_spare_sub,priority:3" json:"-"`
}

func (SpareSubstitute) TableName() string { return "mechops_spare_substitutes" }
