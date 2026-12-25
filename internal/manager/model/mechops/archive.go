package mechops

import "time"

// ---------------------------------------------------------------------------
// FR-905 归档可查（第 43 张表）
//
// 三张流水/证据表（mechops_status_history / mechops_fa_state_history /
// mechops_alert_labels）超过保留期被清理时，先在同一事务里把整行 JSON 归档到
// 这张表，再删除原行 —— 「清理不是丢数据」的可验证形态：归档表可查，payload
// 能反序列化回原行业务列。
//
// 结构性约定：
//
//  1. **append-only，没有 delete_marker，也没有 UPDATE 路径**：归档行是「曾经
//     存在过这一行」的事实，不提供编辑/删除端点。
//  2. **`payload` 是 `type:text;not null` 且不带 default 字面量**：MySQL 8.0
//     的 TEXT 列不接受 DEFAULT（Error 1101），默认值由写入侧保证（json.Marshal
//     永远产出合法 JSON）。
//  3. **source_table 只允许三张被清理表的物理表名**（闭集，见
//     IsArchiveSourceTable）。写侧由 Prune* 方法传入常量，读侧白名单校验非法
//     表名 → 400，而不是返回空列表（拼错表名不该看起来像「没有归档」）。
//  4. 归档行没有 dom 列：与 GET /retention/status 同权限（settings:write），
//     biz 不做域过滤。
// ---------------------------------------------------------------------------

// 归档来源表的物理表名闭集。
const (
	ArchiveSourceStatusHistory  = "mechops_status_history"
	ArchiveSourceFAStateHistory = "mechops_fa_state_history"
	ArchiveSourceAlertLabels    = "mechops_alert_labels"
)

// IsArchiveSourceTable reports whether t is one of the three archivable tables.
func IsArchiveSourceTable(t string) bool {
	switch t {
	case ArchiveSourceStatusHistory, ArchiveSourceFAStateHistory, ArchiveSourceAlertLabels:
		return true
	default:
		return false
	}
}

// ArchiveRow 是一行被清理前的原始行快照（mechops_archive_rows）。
type ArchiveRow struct {
	ID          uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	SourceTable string    `gorm:"column:source_table;size:64;not null;index:idx_archive_source_time,priority:1" json:"source_table"`
	SourceID    uint64    `gorm:"column:source_id;not null;default:0" json:"source_id"`
	// Payload 是原行的 JSON（含该行全部业务列）。type:text 列不许带 default 标签。
	Payload    string    `gorm:"column:payload;type:text;not null" json:"payload"`
	ArchivedAt time.Time `gorm:"column:archived_at;not null;index:idx_archive_source_time,priority:2;index:idx_archive_archived" json:"archived_at"`
}

// TableName pins the physical name: a rename here would make AutoMigrate
// silently create a second table and leave the first one orphaned.
func (ArchiveRow) TableName() string { return "mechops_archive_rows" }
