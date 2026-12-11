package mechops

import (
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 资产变更事件（FR-102）
//
// 换机 / 迁移 / 升级 / 改配置 / 退役 都是「事件」，只追加不修改：一次变更一行，
// 关联新旧设备，并带上变更后的自动验证结果（可达性 / 点表 diff / 冒烟）。
// 设备自身的生命周期状态在 mechops_resources.lifecycle_state 上。
// ---------------------------------------------------------------------------

const (
	// AssetChangeReplace 换机：old/new 两者必填，新设备继承旧设备的 FA 成员关系。
	AssetChangeReplace = "replace"
	// AssetChangeMigrate 迁移：换点位/换中心，设备本身不变。
	AssetChangeMigrate = "migrate"
	// AssetChangeUpgrade 升级：固件/软件升级，通常改 config 与固件区间。
	AssetChangeUpgrade = "upgrade"
	// AssetChangeReconfig 改配置：IP/端口/协议/点表。
	AssetChangeReconfig = "reconfig"
	// AssetChangeRetire 退役：设备退出服务。
	AssetChangeRetire = "retire"
)

// allAssetChangeTypes is the closed 5-type set.
var allAssetChangeTypes = []string{
	AssetChangeReplace, AssetChangeMigrate, AssetChangeUpgrade,
	AssetChangeReconfig, AssetChangeRetire,
}

// AllAssetChangeTypes returns a copy of the 5-type set.
func AllAssetChangeTypes() []string {
	out := make([]string, len(allAssetChangeTypes))
	copy(out, allAssetChangeTypes)
	return out
}

// IsValidAssetChangeType reports whether t is one of the 5 change types.
func IsValidAssetChangeType(t string) bool {
	for _, v := range allAssetChangeTypes {
		if t == v {
			return true
		}
	}
	return false
}

// NormalizeAssetChangeType lowercases and trims t; unknown values are returned
// unchanged so the caller's validation reports the operator's own input.
func NormalizeAssetChangeType(t string) string { return strings.ToLower(strings.TrimSpace(t)) }

// 变更后自动验证的三态（FR-102「变更后 5 分钟内出验证结果」）。
const (
	// AssetVerifyPending 验证尚未出结论：新设备还没有状态快照，或部分检查缺输入。
	AssetVerifyPending = "pending"
	// AssetVerifyPassed 全部检查通过。
	AssetVerifyPassed = "passed"
	// AssetVerifyFailed 任一项检查失败。
	AssetVerifyFailed = "failed"
)

// IsValidAssetVerifyState reports whether s is pending / passed / failed.
func IsValidAssetVerifyState(s string) bool {
	switch s {
	case AssetVerifyPending, AssetVerifyPassed, AssetVerifyFailed:
		return true
	}
	return false
}

// AssetChange is one row of mechops_asset_changes.
//
// It is an append-only event log: no deleted_at / delete_marker, so a change
// can never be withdrawn — a wrong entry is corrected by a second entry.
type AssetChange struct {
	ID                uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ChangeCode        string    `gorm:"column:change_code;size:64;not null;uniqueIndex:uk_ac_code" json:"change_code"`
	ChangeType        string    `gorm:"column:change_type;size:16;not null;index:idx_ac_type" json:"change_type"`
	OldResourceID     *uint64   `gorm:"column:old_resource_id;index:idx_ac_old" json:"old_resource_id,omitempty"`
	NewResourceID     *uint64   `gorm:"column:new_resource_id;index:idx_ac_new" json:"new_resource_id,omitempty"`
	Reason            string    `gorm:"column:reason;size:512;not null;default:''" json:"reason"`
	DowntimeMinutes   *int      `gorm:"column:downtime_minutes" json:"downtime_minutes,omitempty"`
	VerificationState string    `gorm:"column:verification_state;size:16;not null;default:pending;index:idx_ac_verify" json:"verification_state"`
	VerificationJSON  string    `gorm:"column:verification_json;type:text;not null" json:"verification_json"`
	OccurredAt        time.Time `gorm:"column:occurred_at;not null;index:idx_ac_time" json:"occurred_at"`
	CreatedBy         uint64    `gorm:"column:created_by;not null;default:0" json:"created_by"`
	CreatedAt         time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

func (AssetChange) TableName() string { return "mechops_asset_changes" }
