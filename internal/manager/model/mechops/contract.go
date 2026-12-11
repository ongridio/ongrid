package mechops

import (
	"encoding/json"
	"strings"
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// 数据契约（FR-101）
//
// 契约把「一类设备 + 一个厂商型号 + 一个协议」的接入方式固定下来：点表模板、
// 状态映射、3 条冒烟用例、owner、版本、适用固件。模板存在契约里而不是独立的
// point_tables 表（排期文档 Q-03 已定），实例点表存 resources.props_json.point_table。
// ---------------------------------------------------------------------------

const (
	ContractDraft   = "draft"
	ContractActive  = "active"
	ContractRetired = "retired"
)

// allContractStatuses is the closed 3-state contract lifecycle.
var allContractStatuses = []string{ContractDraft, ContractActive, ContractRetired}

// AllContractStatuses returns a copy of the 3-state set.
func AllContractStatuses() []string {
	out := make([]string, len(allContractStatuses))
	copy(out, allContractStatuses)
	return out
}

// IsValidContractStatus reports whether s is draft / active / retired.
func IsValidContractStatus(s string) bool {
	for _, v := range allContractStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// NormalizeContractStatus lowercases and trims s; unknown values collapse to
// draft (the safe default: an unrecognised status never counts as "in use").
func NormalizeContractStatus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if IsValidContractStatus(s) {
		return s
	}
	return ContractDraft
}

// MinContractTestCases is FR-101's "3 条测试用例" floor. A contract with fewer
// cases cannot be activated, so every activate path checks it.
const MinContractTestCases = 3

// ContractTestCase is one smoke case carried by a contract.
type ContractTestCase struct {
	Name     string `json:"name"`
	Input    string `json:"input"`
	Expected string `json:"expected"`
}

// ParseContractTestCases decodes test_cases_json. A malformed value yields an
// error so the caller can refuse to activate the contract instead of silently
// treating it as "no cases".
func ParseContractTestCases(raw string) ([]ContractTestCase, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []ContractTestCase
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// DataContract is one row of mechops_data_contracts.
//
// The business uniqueness of a contract is (resource_type, vendor, model,
// version): a new version is a NEW row, never an in-place edit of a row that
// devices are already bound to (FR-101 "升版需回归"). contract_code stays
// unique on its own so operators can address one row by a stable name.
type DataContract struct {
	ID                     uint64                `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ContractCode           string                `gorm:"column:contract_code;size:64;not null;uniqueIndex:uk_dc_code,priority:1" json:"contract_code"`
	ResourceType           string                `gorm:"column:resource_type;size:64;not null;index:idx_dc_type,priority:1;uniqueIndex:uk_dc_model,priority:1" json:"resource_type"`
	Vendor                 string                `gorm:"column:vendor;size:64;not null;default:'';uniqueIndex:uk_dc_model,priority:2" json:"vendor"`
	Model                  string                `gorm:"column:model;size:64;not null;default:'';uniqueIndex:uk_dc_model,priority:3" json:"model"`
	Protocol               string                `gorm:"column:protocol;size:32;not null" json:"protocol"`
	PointTableTemplateJSON string                `gorm:"column:point_table_template_json;type:text;not null" json:"point_table_template_json"`
	StateMappingJSON       string                `gorm:"column:state_mapping_json;type:text;not null" json:"state_mapping_json"`
	TestCasesJSON          string                `gorm:"column:test_cases_json;type:text;not null" json:"test_cases_json"`
	FirmwareRange          string                `gorm:"column:firmware_range;size:128;not null;default:''" json:"firmware_range"`
	Version                int                   `gorm:"column:version;not null;default:1;uniqueIndex:uk_dc_model,priority:4" json:"version"`
	Owner                  string                `gorm:"column:owner;size:64;not null" json:"owner"`
	Status                 string                `gorm:"column:status;size:16;not null;default:draft;index:idx_dc_status" json:"status"`
	CreatedAt              time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt              time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt              *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker           soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_dc_code,priority:2;uniqueIndex:uk_dc_model,priority:5" json:"-"`
}

func (DataContract) TableName() string { return "mechops_data_contracts" }
