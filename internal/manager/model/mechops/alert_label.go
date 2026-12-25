package mechops

import "time"

// ---------------------------------------------------------------------------
// T-21 告警标注闭环（FR-305 / PRD 5.4「关单三问」）
//
// 一条 incident 至多一条标注（uk_al_incident）。三条不可动摇的语义，改之前
// 先看增量设计 §1.1 / §2.1：
//
//  1. **三列都是封闭枚举字符串，全部 NOT NULL**。`is_true` 与
//     `root_cause_confirmed` 在 PRD 原文里就是三态（真故障/误报/**无法判断**、
//     确认/疑似/**未知**），`TINYINT(1)` 表达不了。可空 bool 会让"无法判断"
//     和"半写"混成一件事，且 NULL 在三值逻辑下被 `WHERE is_true = 0` 这类查询
//     静默漏掉。**空串不是取值集合的成员**，biz 层的封闭校验直接拒。
//  2. **没有 delete_marker，也不提供删除接口**。标注是"事实"而不是"实体"：
//     允许软删等于允许"标注→关单→删标注"，门禁就成了摆设；且标注率的分母/
//     分子会被删除标记切成四份语义。与 mechops_alert_scope 同形（1:1 投影
//     表、无软删）。
//  3. **改标注 = UPDATE（幂等 upsert），历史由审计承担**。`labeled_by` /
//     `labeled_at` 每次覆写；谁在什么时候把它从 false 改成 true，看 audit_logs
//     的 mechops_alert_label 行 —— 这是误报率唯一防篡改线（设计 R-2）。
//
// ⚠️ `note` 将来是 T-44 knowledge_candidates 的候选正文（PRD 5.4「标注进入
// 两张表」的第二张表本期不存在）。不预埋字段：T-44 的口径还没定稿。
// ---------------------------------------------------------------------------

// is_true 的取值（PRD 5.4 第一问：这条告警是真的吗）。
const (
	// IsTrueTrue 真故障。
	IsTrueTrue = "true"
	// IsTrueFalse 误报。
	IsTrueFalse = "false"
	// IsTrueUnknown 无法判断 —— **是答案，不是缺失**。
	// 它不进误报率的分母（设计 §1.3）：既不是误报也不是真故障。
	IsTrueUnknown = "unknown"
)

// root_cause_confirmed 的取值（第二问：根因是否已确认）。
const (
	RootCauseConfirmed = "confirmed"
	RootCauseSuspected = "suspected"
	RootCauseUnknown   = "unknown"
)

// rework 的取值（第三问：是否返修）。
const (
	ReworkYes = "yes"
	ReworkNo  = "no"
)

// AlertLabel 是 PRD 5.4 的「关单三问」落点：一条 incident 至多一条标注。
//
// 表名 mechops_alert_labels 是 mechops 域的第 27 张表（T-01）。`incident_id`
// 指向 alert_incidents.id 但**不建真实外键**（项目惯例：全库无 FK，
// mechops_alert_scope 同理）。
type AlertLabel struct {
	ID                 uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	IncidentID         uint64    `gorm:"column:incident_id;not null;uniqueIndex:uk_al_incident" json:"incident_id"`
	IsTrue             string    `gorm:"column:is_true;size:16;not null" json:"is_true"`
	RootCauseConfirmed string    `gorm:"column:root_cause_confirmed;size:16;not null" json:"root_cause_confirmed"`
	Rework             string    `gorm:"column:rework;size:8;not null" json:"rework"`
	Note               string    `gorm:"column:note;size:512;not null;default:''" json:"note"`
	LabeledBy          uint64    `gorm:"column:labeled_by;not null" json:"labeled_by"`
	LabeledAt          time.Time `gorm:"column:labeled_at;not null;index:idx_al_time" json:"labeled_at"`
	CreatedAt          time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt          time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName pins the physical name: a rename here would make AutoMigrate
// silently create a second table and leave the first one orphaned.
func (AlertLabel) TableName() string { return "mechops_alert_labels" }

// AlertLabelRetentionDays 是标注行的保留期（T-53 验收定「1 年」）。
//
// 1 年而不是与功能体流水一样的 180 天：标注是**评测集**的原料（T-48 的金标集
// 从这里导出，T-19 的误报率用它算规则准入）。半年就删会让"去年同期误报率"
// 这类问题永远答不出来，而一张标注一天最多几十行 —— 一年的量是万级，
// 与流水表（分钟级）不是一个量级，留长了不心疼。
//
// ⚠️ 它是**默认值**，不是硬事实：运维可以在 system_settings 的
// `mechops_ops/retention_alert_labels_days` 上改（T-53 要求三个保留期各自可配），
// 改 0 = 完全禁用清理。这个常量只在"未配置"时生效，所以它出现在这里而不是
// 散落在 biz 层，是为了让"表定义"和"它的默认保留期"放在一起看得见。
const AlertLabelRetentionDays = 365

// IsValidIsTrue reports whether v is one of the three is_true answers.
//
// "" / "1" / "TRUE" / "null" are all rejected: the empty string is what gorm
// writes when a caller omits the field, and treating it as a default would
// turn "the client forgot a column" into a plausible-looking answer.
func IsValidIsTrue(v string) bool {
	switch v {
	case IsTrueTrue, IsTrueFalse, IsTrueUnknown:
		return true
	default:
		return false
	}
}

// IsValidRootCause reports whether v is one of the three root-cause answers.
func IsValidRootCause(v string) bool {
	switch v {
	case RootCauseConfirmed, RootCauseSuspected, RootCauseUnknown:
		return true
	default:
		return false
	}
}

// IsValidRework reports whether v is one of the two rework answers.
func IsValidRework(v string) bool {
	switch v {
	case ReworkYes, ReworkNo:
		return true
	default:
		return false
	}
}

// IsValidLabelAnswer reports whether all three questions were answered with a
// member of their own closed set.
//
// **不允许部分作答**：一条只答了"是否返修"的标注在评测集里是废数据，而且会让
// 误报率的分母出现"有标注但没答案"的第三种状态。三个值缺一即 false。
func IsValidLabelAnswer(isTrue, rootCauseConfirmed, rework string) bool {
	return IsValidIsTrue(isTrue) && IsValidRootCause(rootCauseConfirmed) && IsValidRework(rework)
}
