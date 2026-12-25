package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 台账质量抽检（FR-107）
//
// 抽检单按「类型 × 管理中心」分层抽样，存随机种子以便复现；每条明细判定
// 正确/错误，错误归入 6 类，可转整改工单。未判定的明细不计入准确率分母，
// 提交后整单锁定（再抽检另开一单）。
// ---------------------------------------------------------------------------

const (
	// LedgerCheckDraft 抽检进行中：明细可改。
	LedgerCheckDraft = "draft"
	// LedgerCheckSubmitted 已提交：整单只读。
	LedgerCheckSubmitted = "submitted"
)

// IsValidLedgerCheckState reports whether s is draft / submitted.
func IsValidLedgerCheckState(s string) bool {
	switch s {
	case LedgerCheckDraft, LedgerCheckSubmitted:
		return true
	}
	return false
}

// 6 类台账错误（FR-107「错误选 6 类」）。
const (
	// LedgerErrorMissing 台账缺失：现场有设备，台账没有。
	LedgerErrorMissing = "missing"
	// LedgerErrorExtra 台账多余：台账有，现场不存在。
	LedgerErrorExtra = "extra"
	// LedgerErrorFieldWrong 字段错误：IP / 序列号 / 厂商型号等填错。
	LedgerErrorFieldWrong = "field_wrong"
	// LedgerErrorLocationWrong 位置错误：点位 / 桩号 / 车道与现场不符。
	LedgerErrorLocationWrong = "location_wrong"
	// LedgerErrorTypeWrong 类型错误：resource_type / subtype 归错。
	LedgerErrorTypeWrong = "type_wrong"
	// LedgerErrorRetiredPresent 退役未销账：设备已拆但台账仍在役。
	LedgerErrorRetiredPresent = "retired_present"
)

// allLedgerErrorTypes is the closed 6-type set.
var allLedgerErrorTypes = []string{
	LedgerErrorMissing, LedgerErrorExtra, LedgerErrorFieldWrong,
	LedgerErrorLocationWrong, LedgerErrorTypeWrong, LedgerErrorRetiredPresent,
}

// AllLedgerErrorTypes returns a copy of the 6-type set.
func AllLedgerErrorTypes() []string {
	out := make([]string, len(allLedgerErrorTypes))
	copy(out, allLedgerErrorTypes)
	return out
}

// IsValidLedgerErrorType reports whether t is one of the 6 error classes.
func IsValidLedgerErrorType(t string) bool {
	for _, v := range allLedgerErrorTypes {
		if t == v {
			return true
		}
	}
	return false
}

// 明细判定三态（result）。pending 只表示「还没判定」，永不进分母。
const (
	LedgerItemPending = "pending"
	LedgerItemCorrect = "correct"
	LedgerItemWrong   = "wrong"
)

// IsValidLedgerItemResult reports whether r is pending / correct / wrong.
func IsValidLedgerItemResult(r string) bool {
	switch r {
	case LedgerItemPending, LedgerItemCorrect, LedgerItemWrong:
		return true
	}
	return false
}

// 抽样规模（FR-107）：每层 30 条，单次 ≤300。
const (
	LedgerStratumSize = 30
	LedgerMaxItems    = 300
)

// LedgerCheck is one抽样单 of mechops_ledger_checks.
type LedgerCheck struct {
	ID           uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	CheckCode    string                `gorm:"column:check_code;size:64;not null;uniqueIndex:uk_lc_code,priority:1" json:"check_code"`
	Period       string                `gorm:"column:period;size:16;not null;default:'';index:idx_lc_period" json:"period"`
	RandomSeed   int64                 `gorm:"column:random_seed;not null" json:"random_seed"`
	StratumJSON  string                `gorm:"column:stratum_json;type:text;not null" json:"stratum_json"`
	State        string                `gorm:"column:state;size:16;not null;default:draft;index:idx_lc_state" json:"state"`
	Accuracy     *float64              `gorm:"column:accuracy;type:decimal(5,2)" json:"accuracy,omitempty"`
	SubmittedAt  *time.Time            `gorm:"column:submitted_at" json:"submitted_at,omitempty"`
	CreatedBy    uint64                `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_lc_code,priority:2" json:"-"`
}

func (LedgerCheck) TableName() string { return "mechops_ledger_checks" }

// LedgerCheckItem is one sampled asset of a check.
type LedgerCheckItem struct {
	ID         uint64  `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	CheckID    uint64  `gorm:"column:check_id;not null;index:idx_lci_check,priority:1;uniqueIndex:uk_lci,priority:1" json:"check_id"`
	ResourceID uint64  `gorm:"column:resource_id;not null;uniqueIndex:uk_lci,priority:2;index:idx_lci_res" json:"resource_id"`
	Stratum    string  `gorm:"column:stratum;size:128;not null;default:''" json:"stratum"`
	Result     string  `gorm:"column:result;size:16;not null;default:pending" json:"result"`
	ErrorType  string  `gorm:"column:error_type;size:32;not null;default:''" json:"error_type"`
	Note       string  `gorm:"column:note;size:512;not null;default:''" json:"note"`
	OrderID    *uint64 `gorm:"column:order_id;index:idx_lci_order" json:"order_id,omitempty"`
	// Read-model projection joined from mechops_resources by GetLedgerCheck so
	// the auditor sees "which asset" instead of a bare numeric id. Never stored.
	ResourceCode string                `gorm:"-" json:"resource_code,omitempty"`
	ResourceName string                `gorm:"-" json:"resource_name,omitempty"`
	SiteCode     string                `gorm:"-" json:"site_code,omitempty"`
	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_lci,priority:3" json:"-"`
}

func (LedgerCheckItem) TableName() string { return "mechops_ledger_check_items" }
