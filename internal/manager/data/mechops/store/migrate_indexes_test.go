package store

import (
	"testing"

	"gorm.io/gorm"
)

// indexSpec is one composite index declared by HLD 5.1 (表定义「索引」列) and
// the exact left-to-right column order the document states. A degraded
// single-column index (missing priority:N on the trailing columns) or a
// column-swapped index still "exists", so the assertion below reads the real
// column order back from SQLite instead of just asking whether the name exists.
type indexSpec struct {
	Table   string
	Index   string
	Columns []string
}

// documentedIndexes is the 13 composite indexes of HLD 5.1.2 / 5.1.3 / 5.1.6 /
// 5.1.7 / 5.1.9 / 5.1.12 plus the 3 of the T-55 spare tables (the ones the
// design doc spells out as multi-column).
var documentedIndexes = []indexSpec{
	// mechops_sites (5.1.2)
	{"mechops_sites", "idx_sites_stake", []string{"section_code", "stake_number"}},
	{"mechops_sites", "idx_sites_route", []string{"section_code", "route_seq"}},
	// mechops_resources (5.1.3)
	{"mechops_resources", "idx_res_subtype", []string{"resource_type", "subtype", "status"}},
	{"mechops_resources", "idx_res_section", []string{"section_code", "status"}},
	{"mechops_resources", "idx_res_stake", []string{"section_code", "stake_number"}},
	// mechops_collect_targets (5.1.6 field table)
	//
	// idx_target_edge deliberately carries (edge_id, enabled), not the
	// (edge_id, state) of the 5.1.6 field table: the index has to serve the
	// dispatch query documented in HLD 5.4
	// (`WHERE edge_id=? AND enabled=1 AND generation>?`). Where 5.1.6 and 5.4
	// contradict each other, the query pattern wins.
	{"mechops_collect_targets", "idx_target_edge", []string{"edge_id", "enabled"}},
	{"mechops_collect_targets", "idx_target_gen", []string{"edge_id", "generation"}},
	// mechops_status_history (5.1.9)
	{"mechops_status_history", "idx_sh_res_time", []string{"resource_id", "observed_at"}},
	// mechops_work_orders (5.1.12)
	{"mechops_work_orders", "idx_order_dom", []string{"dom", "section_code"}},
	{"mechops_work_orders", "idx_order_assignee", []string{"assignee_id", "status"}},
	// T-55 备件域（§4.2 / §4.4.1）。
	//
	// uk_forecast 的四列顺序是全项目最关键的一条断言：业务键
	// (spare_part_id, section_code, period_month) 后面必须跟 delete_marker。
	// 少了 priority:4，GORM 会静默退化成"同名四份单列索引"——索引还在，
	// 唯一性没了，软删后同键重建也不再被挡住，而 upsert 的
	// `ON CONFLICT(spare_part_id,section_code,period_month,delete_marker)`
	// 在 SQLite 上会直接报错（SQLite 校验冲突目标必须是真实唯一索引）。
	{"mechops_spare_forecasts", "uk_forecast", []string{"spare_part_id", "section_code", "period_month", "delete_marker"}},
	// uk_ssl 同理：§4.2 原文只有 (part_id, location_id)，按项目铁律补 delete_marker。
	{"mechops_spare_stock_levels", "uk_ssl", []string{"part_id", "location_id", "delete_marker"}},
	// idx_sl_section 用 (section_code, location_type)：库位树/领用下拉的
	// 真实谓词是 `section_code=? AND location_type IN (...)`。
	{"mechops_stock_locations", "idx_sl_section", []string{"section_code", "location_type"}},
}

// TestMigrateCreatesDocumentedCompositeIndexes is the guard for HLD 5.1: every
// multi-column index must exist after AutoMigrate AND carry the documented
// column order. Without the priority:N settings GORM silently emits one
// single-column index per column under the same name, which is exactly the
// regression this test catches (SQLite would then report a one-entry
// index_info for the last declared column).
func TestMigrateCreatesDocumentedCompositeIndexes(t *testing.T) {
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, spec := range documentedIndexes {
		t.Run(spec.Table+"/"+spec.Index, func(t *testing.T) {
			got, err := indexColumns(db, spec.Index)
			if err != nil {
				t.Fatalf("PRAGMA index_info(%s): %v", spec.Index, err)
			}
			if len(got) == 0 {
				t.Fatalf("index %s on %s is missing", spec.Index, spec.Table)
			}
			if len(got) != len(spec.Columns) {
				t.Fatalf("index %s columns = %v, want %v (degraded to %d column(s))",
					spec.Index, got, spec.Columns, len(got))
			}
			for i, want := range spec.Columns {
				if got[i] != want {
					t.Fatalf("index %s column %d = %q, want %q (full order %v)",
						spec.Index, i, got[i], want, got)
				}
			}
			// The index must be attached to the documented table, not merely
			// exist somewhere in the schema.
			name, err := indexTable(db, spec.Index)
			if err != nil {
				t.Fatalf("sqlite_master lookup for %s: %v", spec.Index, err)
			}
			if name != spec.Table {
				t.Fatalf("index %s belongs to table %q, want %q", spec.Index, name, spec.Table)
			}
		})
	}
}

// TestMigrateDoesNotIndexRetiredColumns is the negative half of the same
// guard: the two columns that used to be mis-indexed under idx_target_edge /
// idx_sh_res_time must no longer appear in those indexes, and the columns the
// documented query patterns require must.
func TestMigrateDoesNotIndexRetiredColumns(t *testing.T) {
	db := testDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	for _, tc := range []struct {
		index   string
		retired string
	}{
		// idx_target_edge serves `WHERE edge_id=? AND enabled=1`, so `state`
		// must not be part of it (5.1.6 filed it there by mistake).
		{"idx_target_edge", "state"},
		{"idx_sh_res_time", "to_status"},
	} {
		cols, err := indexColumns(db, tc.index)
		if err != nil {
			t.Fatalf("PRAGMA index_info(%s): %v", tc.index, err)
		}
		for _, c := range cols {
			if c == tc.retired {
				t.Fatalf("index %s still covers the retired column %q (columns %v)",
					tc.index, tc.retired, cols)
			}
		}
	}
}

// indexColumns returns the indexed column names of one index in declaration
// order (PRAGMA index_info orders by seqno).
func indexColumns(db *gorm.DB, index string) ([]string, error) {
	var rows []struct {
		Seqno int
		Cid   int
		Name  string
	}
	if err := db.Raw(`SELECT seqno, cid, name FROM pragma_index_info(?) ORDER BY seqno`, index).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out, nil
}

// indexTable returns the table an index is attached to.
func indexTable(db *gorm.DB, index string) (string, error) {
	var tbl string
	err := db.Raw(`SELECT tbl_name FROM sqlite_master WHERE type = 'index' AND name = ?`, index).
		Scan(&tbl).Error
	return tbl, err
}
