package store

import (
	"testing"

	"gorm.io/gorm"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// indexSpec is one composite index declared by HLD 5.1 (表定义「索引」列) and
// the exact left-to-right column order the document states. A column-swapped
// index (priority:N missing or in the wrong order) still "exists" under the
// right name, so the assertion below reads the real column order back from
// SQLite instead of just asking whether the name exists.
type indexSpec struct {
	Table   string
	Index   string
	Columns []string
}

// documentedIndexes is every composite index the design documents spell out
// (HLD 5.1.2 / 5.1.3 / 5.1.6 / 5.1.7 / 5.1.9 / 5.1.12, the T-55 spare tables
// and T-29's dedupe key).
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
	// T-29 判重键。列序即查询谓词顺序（fa_id 等值 → fault_family 等值）。
	//
	// 这条必须钉住：判重是**硬 409**，列序写反（fault_family 在前）会让
	// `WHERE fa_id=? AND fault_family=?` 退化成"扫全部同族的单再回表过滤"
	// —— 索引看起来还在，`PRAGMA index_info` 也只有名字对不对，不看顺序就
	// 发现不了。
	{"mechops_work_orders", "idx_order_fa", []string{"fa_id", "fault_family"}},
	// T-30 超时扫描（`WHERE sla_escalated_at IS NULL AND status IN (...) AND
	// sla_due_at < now`）。列序同样钉住：等值谓词 sla_escalated_at 在前、
	// 范围谓词 sla_due_at 在后，反过来会让范围列吃掉索引、等值列退化成过滤。
	{"mechops_work_orders", "idx_order_sla", []string{"sla_escalated_at", "sla_due_at"}},
	// T-33 复盘（`WHERE reviewed_at IS NULL AND review_due_at < now`）。
	//
	// 单列而不是 (review_due_at, status)：status='closed' 的选择性不足以当
	// 索引前缀（关单后的行数与全表同量级），而 review_due_at 是范围谓词、
	// 也是排序键 —— 复合索引反而会让优化器多一次 prefix 判断。
	// 也**不给 closed_at 加索引**：它只在关单那一刻写一次，之后的查询全部走
	// review_due_at；两个等价索引会让优化器选错。
	{"mechops_work_orders", "idx_order_review", []string{"review_due_at"}},
	// T-49 绩效同期群（`WHERE created_at >= ? AND created_at < ?`）。
	//
	// 单列：它是纯范围谓词，也是这条查询的唯一过滤列（软删 delete_marker 的
	// 选择性太低，当不了前缀）。没有它，每次读绩效 / 锁绩效 / 生成月报都是
	// mechops_work_orders 的全表扫 —— 而那张表是万级、且是本域最宽的一张表。
	//
	// 这是本期**唯一一处对既有表的 schema 变更**（其余是两张新表），且是纯增量
	// 索引（两种方言都是 CREATE INDEX，无数据改写）。
	{"mechops_work_orders", "idx_order_created", []string{"created_at"}},
	// T-55 备件域（§4.2 / §4.4.1）。
	//
	// uk_forecast 的四列顺序是全项目最关键的一条断言：业务键
	// (spare_part_id, section_code, period_month) 后面必须跟 delete_marker，
	// 因为 upsert 的
	// `ON CONFLICT(spare_part_id,section_code,period_month,delete_marker)`
	// 在 SQLite 上会与真实唯一索引逐列比对，少一列直接报错。
	//
	// ⚠️ 更正（QA 变异验证结论）：曾有一条注释说"漏掉 priority:4 会让 GORM
	// 静默降级成同名四份单列索引，唯一性丢失"。**这是错的**。实测删掉
	// delete_marker 的 priority:4 后，PRAGMA index_info(uk_forecast) 仍是四列
	// 且顺序正确 —— GORM 收集同名索引列的顺序来自字段注册顺序，再按 priority
	// 升序排序，priority 缺省只是让该列落在"未显式声明"的默认位置。
	//
	// 那为什么还要显式写 priority:N：它**锁住列序**。字段声明顺序一旦调整
	// （比如把 delete_marker 挪到结构体中间），没有 priority 的索引列序会跟着
	// 漂移，而 upsert 的 ON CONFLICT 目标写死四列，漂移后冲突目标与唯一索引
	// 不再一一对应。本测试断言的是**列序**，不是"有没有降级"。
	{"mechops_spare_forecasts", "uk_forecast", []string{"spare_part_id", "section_code", "period_month", "delete_marker"}},
	// uk_ssl 同理：§4.2 原文只有 (part_id, location_id)，按项目铁律补 delete_marker。
	{"mechops_spare_stock_levels", "uk_ssl", []string{"part_id", "location_id", "delete_marker"}},
	// ---- T-36 的两条关系表唯一键（设计 §2.2 的第 31、32 张）----
	//
	// uk_spare_binding 的五列顺序就是 R-36-2 的重复判定键：四元组 + delete_marker。
	// 列序钉住的理由是"重复登记必须 409"这条验收：谓词恒为四列等值，列序写反
	// 仍然是同一个唯一约束，功能上看不出差别 —— 但 delete_marker 一旦不落在末列
	// （比如被挪到 spare_part_id 后面），"软删一条绑定后同一四元组建不回来"这条
	// 缺陷就会以 409 的形式出现，而错误信息只会说"重复"。
	//
	// 顺带钉住 subtype 的 not-null-default-''：**空串是合法值**（该类型所有
	// 子类型通用），它进唯一索引意味着"通用绑定"也只能有一条。
	{"mechops_spare_fault_bindings", "uk_spare_binding", []string{"spare_part_id", "resource_type", "subtype", "fault_code", "delete_marker"}},
	// uk_spare_sub 是**有向**边 (part_id → alt_part_id) + delete_marker。
	// 断言它而不是 (alt_part_id, part_id)：列序反过来等于把边当成无向，
	// 于是 A→B 与 B→A 会互撞 —— R-36-3 明确要求它们各自独立。
	{"mechops_spare_substitutes", "uk_spare_sub", []string{"part_id", "alt_part_id", "delete_marker"}},
	// idx_sub_alt 是**反向**查询的那条（`WHERE alt_part_id = ?`：这件备件能顶
	// 哪些件的缺）。唯一键首列是 part_id，反向用不上它。
	{"mechops_spare_substitutes", "idx_sub_alt", []string{"alt_part_id"}},
	// idx_fb_lookup 是工单详情的反查方向（类型 + 子类型 + 故障码 → 该换哪些件）。
	// 列序与谓词顺序一致：三个等值条件，选择性从低到高（类型 → 子类型 → 故障码）。
	{"mechops_spare_fault_bindings", "idx_fb_lookup", []string{"resource_type", "subtype", "fault_code"}},
	// idx_sl_section 用 (section_code, location_type)：库位树/领用下拉的
	// 真实谓词是 `section_code=? AND location_type IN (...)`。
	{"mechops_stock_locations", "idx_sl_section", []string{"section_code", "location_type"}},
	// idx_sl_dom 是 T-51 P1-1 加的中心列索引（`AND dom <> '' AND dom IN (...)`）。
	// 单列：dom 是唯一的等值谓词列，其余（section_code / location_type）在
	// 列表接口上才出现，而那张列表本来就要按中心先收窄。
	{"mechops_stock_locations", "idx_sl_dom", []string{"dom"}},
	// idx_insp_plan_dom 是 T-51 P1-3 的中心列索引（计划列表 / runs 的 plan_id
	// 子查询都靠它）。同样是单列：dom 等值 + 计划表十级，不需要复合前缀。
	{"mechops_inspection_plans", "idx_insp_plan_dom", []string{"dom"}},
	// ---- T-37：库存流水与补货单（FR-504）----
	//
	// uk_repl_open 是本切片最容易做错的一条索引，列序与末列都必须钉住：
	// (part_id, to_location_id, open_key, delete_marker)
	//
	//   - open_key 必须是**第三列**：前两列是"同件同柜"，第三列承载"未完成"
	//     的开区间语义（open → 常量 "open"，关闭 → NULL）。把它挪到前面会让
	//     `WHERE part_id=? AND to_location_id=?` 用不上索引前缀。
	//   - 它必须是**指针列**：MySQL/SQLite 的唯一索引允许多个 NULL，这正是
	//     "同件同柜最多一条未完成需求 + 多条已完成单共存"的实现方式。改成
	//     not null（关闭时写 "closed"）会让第二次补货永久建不出来。
	//   - delete_marker 在末列是项目铁律（作废的补货单要能重新建回来）。
	{"mechops_replenishments", "uk_repl_open", []string{"part_id", "to_location_id", "open_key", "delete_marker"}},
	{"mechops_replenishments", "uk_repl_code", []string{"repl_code", "delete_marker"}},
	// idx_repl_to 是补货建议列表的形状（part + 去向库位 + 状态）。
	{"mechops_replenishments", "idx_repl_to", []string{"part_id", "to_location_id", "state"}},
	// idx_mv_part_loc_time 是 R-37-10 的主查询（备件 + 库位 + 时间段）：
	// 两个等值列在前、时间范围列在后 —— 列序反过来会让范围列吃掉索引。
	{"mechops_stock_movements", "idx_mv_part_loc_time", []string{"part_id", "location_id", "created_at"}},
	// idx_mv_worep 是 Q-9「未扣减」标注的承重点（`WHERE work_order_event_id = ?`）。
	// 没有它，工单详情每显示一条领件记录都要全表扫流水。
	{"mechops_stock_movements", "idx_mv_worep", []string{"work_order_event_id"}},
	// idx_mv_source 是"追来源单据"（`source_type=? AND source_id=?`）。
	{"mechops_stock_movements", "idx_mv_source", []string{"source_type", "source_id"}},
	// idx_mv_replace 是"待换回"扫描（`replace_back_due_at IS NOT NULL AND
	// replaced_back_at IS NULL`）。单列：范围谓词 + 排序键都在这一列上。
	{"mechops_stock_movements", "idx_mv_replace", []string{"replace_back_due_at"}},
	// ---- T-38：盘点单与盘点明细（FR-505）----
	//
	// uk_take_item 的四列顺序钉住：(stocktake_id, part_id, location_id,
	// delete_marker)。前三列是"一张单内同一 (件, 库位) 只能一行"的业务键 ——
	// 盘盈行的 book_qty=0 也走同一键，所以"同件同柜盘两次"会被它挡住；末列是
	// 项目铁律（作废过的行要能重新建回来）。
	{"mechops_stocktake_items", "uk_take_item", []string{"stocktake_id", "part_id", "location_id", "delete_marker"}},
	// idx_ti_take_state 是明细列表的形状（按单 + 状态筛"还有哪些没盘"）。
	{"mechops_stocktake_items", "idx_ti_take_state", []string{"stocktake_id", "state"}},
	{"mechops_stocktakes", "uk_take_code", []string{"take_code", "delete_marker"}},
	// idx_take_section 是列表与台账的形状（按中心 + 状态）。
	{"mechops_stocktakes", "idx_take_section", []string{"section_code", "state"}},
	// idx_take_open 是**领用门禁**的形状（G-1）：
	// `WHERE state='draft' AND superseded_by IS NULL AND delete_marker=0
	//   AND (scope_all=1 OR section_code IN (...))`。
	//
	// 列序钉住 state 在前、scope_all 在后：state 是唯一的高选择性等值谓词
	// （draft 的行永远只有个位数），scope_all 是布尔（选择性≈1），反过来的话
	// 索引前缀会退化成"扫全部全库单再过滤 state"。领用是每次扫码都走的热路径，
	// 而它会在**每个**中心、**每一件**的扣减前跑一次。
	{"mechops_stocktakes", "idx_take_open", []string{"state", "scope_all"}},
	// ---- T-44：知识条目（第 37 张表，FR-601/602）----
	//
	// uk_kb_code 是"entry_code 唯一"这条验收的承重点，末列 delete_marker 是项目
	// 铁律 —— 否则软删一条知识之后，同一个编码**永久建不回来**（唯一索引里还
	// 留着那条已删的行），而错误只会说"重复"。
	{"mechops_knowledge_entries", "uk_kb_code", []string{"entry_code", "delete_marker"}},
	// uk_kb_source 是全项目第二条"靠 NULL 让唯一索引只约束一部分行"的索引
	// （第一条是 mechops_replenishments.uk_repl_open 的 open_key）。
	//
	// 列序必须钉住 (source_order_id, delete_marker)：
	//   - 首列是业务键"同一张工单"；
	//   - 它必须**可空**：手工条目 source_order_id=NULL，而 MySQL 与 SQLite 的
	//     唯一索引都允许多个 NULL —— 这正是"复盘产出的一单一知识"与"手工可以
	//     录任意多条"共存而不互相挤占的实现方式。改成 not null（0 表示手工）
	//     会让**第二条手工条目**永久建不出来（两条 0 撞同一个唯一键）；
	//   - delete_marker 末列同样是铁律：删掉一条复盘知识后，同一张工单要能重新
	//     投稿。
	//
	// 断言它而不是 (delete_marker, source_order_id)：列序反过来等于把"一单一
	// 知识"变成"按删除标记分组"，唯一性约束还在、语义全错。
	{"mechops_knowledge_entries", "uk_kb_source", []string{"source_order_id", "delete_marker"}},
	// ---- T-31 依赖的两条**既有**索引（不新增、不加列，只把"依赖"变成断言）----
	//
	// 为什么要把它们登记进来：根因候选的两条读路径（FaultHistoryByResources /
	// ActiveIncidentsByResources）和生产环境的每一拍都靠它们，而它们是 alert 域
	// 与 T-18 早先建的。没有任何断言的话，"改一个 gorm tag 让索引搬家"不会让
	// 任何测试变红，只会在千万行表上表现为一次慢查询。
	//
	//	idx_alert_incidents_rule  同码历史的 `rule = ?`（单列，alert 域建的）
	//	idx_scope_res             设备集合的 `primary_resource_id IN (...)`（单列，T-18 建的）
	//
	// alert_incidents 属于 alert 域，由 alert 模块自己的 migrator 建；本测试因此
	// 在下面 AutoMigrate 一次 alert schema（与 alert_test.go 的既有做法一致）。
	{"alert_incidents", "idx_alert_incidents_rule", []string{"rule"}},
	{"mechops_alert_scope", "idx_scope_res", []string{"primary_resource_id"}},
}

// TestMigrateCreatesDocumentedCompositeIndexes is the guard for HLD 5.1: every
// multi-column index must exist after AutoMigrate AND carry the documented
// column order.
//
// What this test protects: **列序**. priority:N 缺省时 GORM 既不会拆成单列索引，
// 也不会丢掉该列（本版本实测：删掉 priority:4 后 PRAGMA index_info 仍返回四列
// 且顺序正确）；缺的是"这个列序是被显式锁住的"这条保证。字段声明顺序一变，
// 无 priority 的索引列序就会跟着漂移，而 `ON CONFLICT(...)` 的列清单是写死的，
// 漂移后两边的列不再一一对应。所以断言读的是真实列序，不是索引名是否存在。
func TestMigrateCreatesDocumentedCompositeIndexes(t *testing.T) {
	t.Parallel()
	// 直接用 newIsolatedDB(t) 而不是 testDB(t)：本用例要 AutoMigrate alert 表，
	// 而 testDB 的语义在 T-51 P1 那一轮之后**也是**每测试一个独立库（dd368763：
	// 并行化之前它是包级共享的 `file::memory:?cache=shared`，靠每测试 DropTable
	// 清理 —— 把 alert_incidents 建进共享库会让同包其它用例看见一张它们没打算
	// 建的表）。这一句以前是"共享库 vs 隔离库"的分界，现在两者隔离性相同，
	// 保留 newIsolatedDB 只是因为这条用例从不依赖 testDB 的"同一测试取多次句柄
	// 同库"那层语义。索引断言本身与库从哪来无关。
	db := newIsolatedDB(t)
	// alert_incidents 由 alert 模块自己的 migrator 建（本域不拥有它），
	// 但 T-31 的两条读路径依赖它的 idx_alert_incidents_rule —— 所以这里先把
	// alert schema 建出来，再断言索引。
	if err := db.AutoMigrate(&alertmodel.Incident{}); err != nil {
		t.Fatalf("alert schema: %v", err)
	}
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
	t.Parallel()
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
