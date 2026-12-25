// Package store implements the biz/mechops consumer interfaces on GORM and
// owns the mechops_* schema (AutoMigrate + idempotent catalog seeding).
package store

import (
	"context"
	"fmt"
	"log"
	"log/slog"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// allModels is the single list auto-migrated at startup (no standalone SQL
// migration files, per AGENTS.md).
//
// **45 tables** = the 15 that shipped before the S0 slice, the 6 the S0 slice
// introduced, fa_state_history (T-13), the 4 spare-part tables of T-55,
// alert_labels (T-21), technicians (T-32), the 2 inspection tables of T-34,
// the 2 spare-relation tables of T-36, the 2 stock tables of T-37, the
// 2 stocktake tables of T-38, knowledge_entries (T-44), performance_snapshots
// (T-49), report_runs (T-50), the 2 anomaly tables of T-46 (anomaly_models
// = 40, anomaly_results = 41), sa_monthly_closings (FR-703 = 42),
// archive_rows (FR-905 = 43), code_requests (FR-109 = 44) and
// code_dict_versions (FR-109 = 45):
//
//	data_contracts        FR-101 接入契约
//	functional_assets     FR-104 功能体
//	fa_members            FR-104 成员关系
//	asset_changes         FR-102 变更事件
//	ledger_checks         FR-107 抽检单
//	ledger_check_items    FR-107 抽检明细
//
// T-55 的 4 张表（备件域）：
//
//	spare_parts           备件主数据（T-36 维护）
//	stock_locations       库位（T-36 维护）
//	spare_stock_levels    分地点库存（T-37 维护）
//	spare_forecasts       消耗基线事实行（T-55 唯一写入方）
//
// T-21 的第 27 张表（标注闭环）：
//
//	alert_labels          FR-305 关单三问（一条 incident 至多一条）
//
// T-32 的第 28 张表（技术人员画像，FR-403）：
//
//	technicians           派单画像：技能 / 驻地 / 当班三态（**没有 load_score 列**，
//	                      负荷实时 COUNT，派生值不落库）
//
// T-34 的第 29、30 张表（巡检计划与执行，FR-501）：
//
//	inspection_plans      一份计划 = cron + scope + check_items（**无 dom / 无
//	                      section_code 列**：计划由它的选择器定义）
//	inspection_runs       一次执行的事实行（append-only，**没有 delete_marker**）
//
// T-36 的第 31、32 张表（备件关系，FR-503）：
//
//	spare_fault_bindings  备件 × (设备类型, 子类型, 故障码) 的单次用量（**四元组
//	                      唯一**，末列 delete_marker）
//	spare_substitutes     有向替代关系 part→alt（**A→B 不自动产生 B→A**；
//	                      同向重复是 409 而不是覆盖）
//
// T-37 的第 33、34 张表（两级库存与补货，FR-504）：
//
//	stock_movements       库存变动事实行（append-only，**没有 delete_marker**）
//	replenishments        补货需求 / 调拨登记（open_key 做"同件同柜最多一条未完成"）
//
// T-38 的第 35、36 张表（盘点与账面变动 409，FR-505）：
//
//	stocktakes            盘点单（book_qty 在建单时**冻结**；scope_all 是 scope.all
//	                      的落库副本，因为 SQL 里不解析 JSON）
//	stocktake_items       盘点明细（actual_qty 可空：NULL=没盘、0=盘出来是 0）
//
// T-44 的第 37 张表（故障处置知识，FR-601/602）：
//
//	knowledge_entries     知识条目（**不分中心**：没有 dom / section_code 列；
//	                      source_order_id 可空并进唯一索引，承载"同一工单最多
//	                      1 条"）
//
// ⚠️ 加表只改三处：本切片在 allModels() 里加一行、把 mechopsTableCount +1、
// 在注释里写清"第 N 张、属哪个任务"。表数量的断言全部引用
// mechopsTableCount（见本文件底部），**不要再在测试里写数字**：T-36 之前有
// 11 处硬编码的 30 散落在 6 个测试文件里，每加一张表都要改 11 个地方，
// 而漏改的那一处会在下一次加表时给出与本次改动无关的红。
//
// fa_state_history is deliberately kept here (T-13 owns the writes): the FA
// status pipeline cannot run without it, so it is part of the schema the
// manager creates at boot.
//
// alert_labels 也属于"关单路径离不开它"的表：门禁 GetLabel 读它，缺表等于
// 所有关单动作 500（设计 R-4），所以它必须随启动建好。
//
// technicians 是**加表**而不是加列：这是唯一对旧库零破坏的 schema 变更 ——
// 旧代码不认识它，不读不写；新代码跑旧库时 AutoMigrate 直接把表建出来
// （加列则会让新代码跑旧库报 1064/1054）。
func allModels() []any {
	return []any{
		&mechops.ResourceType{},
		&mechops.Site{},
		&mechops.Resource{},
		&mechops.MetricDef{},
		&mechops.DataContract{},
		&mechops.FunctionalAsset{},
		&mechops.FaMember{},
		&mechops.FaStateHistory{},
		&mechops.AssetChange{},
		&mechops.LedgerCheck{},
		&mechops.LedgerCheckItem{},
		&mechops.CollectProfile{},
		&mechops.CollectTarget{},
		&mechops.StatusCurrent{},
		&mechops.StatusHistory{},
		&mechops.StatusSummary{},
		&mechops.AlertLevel{},
		&mechops.RuleTemplate{},
		&mechops.AlertScope{},
		&mechops.WorkOrder{},
		&mechops.WorkOrderEvent{},
		&mechops.ViewTemplate{},
		// T-55 备件域 4 张表（22 → 26）。
		&mechops.SparePart{},
		&mechops.StockLocation{},
		&mechops.SpareStockLevel{},
		&mechops.SpareForecast{},
		// T-21 的第 27 张表：告警标注（FR-305 关单三问）。
		// 单独一段而不是并进上面那组：它与备件域没有任何关系，混在一起会让
		// "哪些表属于同一个批次"变得不可读。
		&mechops.AlertLabel{},
		// T-32 的第 28 张表：技术人员画像（FR-403 派单候选）。
		// 同样单独一段。**这张表没有 load_score 列**（负荷实时 COUNT），
		// 加它的人请先读 deliverables/T-32-增量设计-v1.0.md §2.4。
		&mechops.Technician{},
		// T-34 的第 29、30 张表：巡检计划与执行（FR-501）。
		//
		// runs **没有 delete_marker**：run 是"发生过的事"，与
		// mechops_work_order_events 同级，不提供删除（也没有删除端点）。
		// 要重跑就新建一条 —— 这是它们不共用软删基类的唯一理由，
		// 所以别"顺手"给它补上 delete_marker。
		&mechops.InspectionPlan{},
		&mechops.InspectionRun{},
		// T-36 的第 31、32 张表：备件关系（FR-503）。
		//
		// 这两张是**纯关系表**（备件 → 故障码、备件 → 备件），不携带任何库存
		// 数字，也不参与取数报表。它们存在只是为了让"该换什么件"和"没货时能
		// 拿什么顶"变成可查的数据，而不是现场的记忆。
		//
		// 两个唯一键都必须收尾 delete_marker（spare.go:152 的既有裁定）：
		// 撤销过的绑定/替代关系要能重新登记回来，否则"解绑后又想绑回去"只能
		// 改库。
		&mechops.SpareFaultBinding{},
		&mechops.SpareSubstitute{},
		// T-37 的第 33、34 张表：库存流水与补货单（FR-504）。
		//
		// movements **没有 delete_marker**：它是"发生过的事"，与
		// mechops_work_order_events / mechops_inspection_runs 同级，不提供删除，
		// 也没有删除端点。项目铁律「唯一索引收尾 delete_marker」的例外就是
		// append-only 表 —— 它没有唯一索引、也没有删除动作，两件事一起成立才例外。
		// 别"顺手"给它补上软删：补了之后 R-37-10 的流水查询就得开始过滤
		// delete_marker，而"谁把流水删了"这件事无法回答。
		//
		// replenishments 相反：补货单是**当前状态**（一团还在等货的需求），
		// 可以被作废，所以它带软删，两个唯一键都收尾 delete_marker。
		&mechops.StockMovement{},
		&mechops.Replenishment{},
		// T-38 的第 35、36 张表：盘点单与盘点明细（FR-505）。
		//
		// stocktake_items 的 `actual_qty` **必须可空**：NULL 表示"这一行还没盘"，
		// 而 0 表示"盘出来是 0"。合成一个值会让每一张草稿单在提交时凭空多出
		// 一批盘亏行 —— 而盘亏是要追责的（R-38-2）。
		&mechops.Stocktake{},
		&mechops.StocktakeItem{},
		// T-44 的第 37 张表：故障处置知识（FR-601/602）。
		//
		// **一张表，不是两张**：审核队列要标记"这条候选已处理"似乎需要第二张
		// 表，但 uk_kb_source(source_order_id, delete_marker) 已经把"同一工单
		// 最多 1 条"变成索引级不变量 —— **一单一知识**是验收原文，不是简化。
		// 有了它，第二张表能表达的只有"这一单的 5 条候选里哪 3 条被拒了"，而
		// 那些**拒绝事实**已经落在审计（mechops_knowledge_publish 的 payload）里。
		//
		// knowledge_entries **不分中心**（没有 dom / section_code）：知识是"这类
		// 故障怎么修"的组织公共资产，加中心列会让跨中心复用变成复制粘贴。代价
		// 登记在 T-44/45 设计 §10-R4（如实测客户要多租户知识库，属二期）。
		//
		// ⚠️ 它**不是**向量库的替代品：条目本体在这里，Qdrant 只是投影
		// （index_state 三态记录投影是否一致）。所以"向量库挂了"不影响写知识，
		// 只影响能不能按语义搜到它。
		&mechops.KnowledgeEntry{},
		// T-49 的第 38 张表：绩效五维评价（FR-704）。
		//
		// **没有 delete_marker**：快照是"考核结论"，删它等于抹掉历史结论 ——
		// 与「锁定后不可改」直接冲突。表里也没有 UPDATE 路径（端口只有
		// Insert/Get/List）。项目铁律「唯一索引收尾 delete_marker」的例外正是
		// "没有删除动作的表"（同 stock_movements / inspection_runs）。
		//
		// `uk_perf_snapshot(period_key, scope_key, dim, bucket)` 是**幂等锚点**：
		// 两个并发的 lock 请求，一个 INSERT 成功、另一个撞索引 → 409。不靠
		// "先查后写"（那有并发窗口）。
		&mechops.PerformanceSnapshot{},
		// T-50 的第 39 张表：周期报表跑批（FR-705，C-04 要求的薄表）。
		//
		// **只记跑批，不存产物** —— 产物（Markdown / JSON）在平台的 `reports`
		// 表（C-04 冻结：`report_schedules` 与 `reports` 两个实体名在 mechops 再建
		// 一份，MySQL 直接建表失败）。
		//
		// 它存在的**唯一硬理由**：平台 `reports` 的同周期唯一索引是
		// `uniq_report_sched_period(schedule_id, period_start, delete_marker)`，
		// 而 ad_hoc 触发时 `schedule_id` 是 NULL，唯一索引对 NULL 不去重 ——
		// 「同周期不产生第二行」在 ad_hoc 路径上结构上不成立。
		// `uk_mrrun_period(report_type, period_key, scope_key)` 是它的唯一载体。
		//
		// 同样**没有 delete_marker**：跑批行不提供删除（出口是手动重发，而重发
		// 不重算）。
		&mechops.ReportRun{},
		// T-46 的第 40、41 张表：诊断线（AI 线）评测底座（FR-603 / FR-604）。
		//
		// 两张表**都归 T-46**（任务分解 §4.4 已点名），因为 `kind` 闭集同时含
		// `merge`（T-46）与 `rootcause`（T-47）—— 模型注册表与结果表是**两条 AI
		// 线的公共底座**。一次建全，T-47 的行数增量是**零张**（它只用
		// `subject_type='rootcause_quality_day'`）。
		//
		// 两张表都**没有 delete_marker**：
		//   - models 的终态是 `retired`（不是删除），与 report_runs 同一条例外；
		//   - results 是 **append-only**（端口只有 Insert/Get/List，没有 Update、
		//     没有 Delete，写入是 ON CONFLICT DO NOTHING）—— 「指标可复现」的兑现
		//     方式就是这三件事一起成立。
		//
		// ⚠️ `mechops_anomaly_models.stage_entered_at` 是"影子 2 周"的唯一计时
		// 起点，**不可重算**：`ensureAnomalyModels`（本文件 Migrate 里无条件调用）
		// 只在行不存在时写它。别"顺手"把手动执行过的 UPDATE 挪进去。
		&mechops.AnomalyModel{},
		&mechops.AnomalyResult{},
		// FR-703 的第 42 张表：月度关账（SA 快照冻结）。
		//
		// 没有 delete_marker / 没有 UPDATE 路径：关账是「这个月的数字以这份为准」，
		// uk_sa_monthly_closing(month, scope_key) 既是幂等锚点也是并发冲突点。
		&mechops.SAMonthlyClosing{},
		// FR-905 的第 43 张表：归档（清理前写整行 JSON，再删原行）。
		//
		// 同样是 append-only、无 delete_marker：归档行是「曾经存在过」的事实。
		&mechops.ArchiveRow{},
		// FR-109 的第 44、45 张表：编码申请与编码字典版本。
		//
		// 两张表一起进：申请单的提交要校验"这三个码在不在字典里"，而字典的
		// 校验源就是第 45 张。只建其中一张，另一张的功能当场 500。
		//
		// 两张都带 delete_marker，且唯一键都收尾它（项目铁律）：
		//   uk_code_req_no(request_no, delete_marker)    撤销过的单号可以重新发
		//   uk_code_dict_ver(dict_type, version, delete_marker) 同版本可重建
		//
		// ⚠️ 它们**不是** append-only：申请单有状态迁移（UpdateCodeRequest），
		// 字典版本有软删 —— 所以"唯一键不收尾 delete_marker"的例外在这里不成立。
		&mechops.CodeRequest{},
		&mechops.CodeDictVersion{},
	}
}

// mechopsTableCount 是本域 AutoMigrate 的表数（= len(allModels())）。
//
// 为什么要有这个常量：表数量的语义门禁其实由
// TestVerifyAllModelsMatchesRealSchema 承担（allModels() ↔ SQLite 真实表
// **双向集合比对**）—— 它比一个数字强得多。这个常量解决的是另一半问题：
// 数字被抄在 11 处断言里，每加一张表就要改 11 遍，而漏改的那一处会在**下一次**
// 加表时变红，报出一个与当次改动无关的错。
//
// 加表时的顺序：allModels() 加一行 → 这个数字 +1 → 注释写明"第 N 张、属哪个
// 任务"。
//
// 现状：**45**（T-36 = 31/32、T-37 = 33/34、T-38 = 35/36、T-44 = 37、
// T-49 = 38、T-50 = 39、T-46 = 40/41、FR-703 月度关账 = 42、FR-905 归档 = 43、
// FR-109 编码申请 = 44、FR-109 编码字典版本 = 45）。
// S2 备件线三个切片与 S3 的知识线已合入；T-44 的知识条目是第 37 张，它带来
// 两条唯一索引 uk_kb_code(entry_code, delete_marker) 与 uk_kb_source(
// source_order_id, delete_marker) —— 后者承载"同一工单最多 1 条"这条验收。
//
// T-49 的 mechops_performance_snapshots（第 38 张）与 T-50 的 mechops_report_runs
// （第 39 张）都**没有 delete_marker**：前者是"考核结论"，后者是"跑批事实" ——
// 两张表都没有删除端点，所以两件事（无唯一索引收尾、无删除动作）一起例外。
//
// T-46 的 mechops_anomaly_models（第 40 张）与 mechops_anomaly_results（第 41 张）
// 同样**没有 delete_marker**：模型的终态是 `retired`，结果表是 append-only
// （端口只有 Insert/Get/List）。T-47 的行数增量是**零张**（它只用第 41 张表的
// `subject_type='rootcause_quality_day'`）。
//
// ⚠️ 设计文档写的是"37 → 38（T-49）→ 39（T-50）"两个递增步骤；两条切片在同一个
// 提交里落地，所以常量一次到 39。T-46 再把它推到 41（+2 张：40/41），**4 处
// 字面量必须同提交**（本常量 + knowledge_verify_test.go + performance_verify_test.go
// + server 的 qa_knowledge_http_test.go）：分两次改会让中间态的红灯与本次改动无关。
//
// PRD-001 验收收口：第 42 张 mechops_sa_monthly_closings（FR-703 月度关账）、
// 第 43 张 mechops_archive_rows（FR-905 归档可查），常量推到 43。
//
// FR-108 / FR-109：第 44 张 mechops_code_requests（编码申请单）、第 45 张
// mechops_code_dict_versions（编码字典版本），常量推到 45 —— 与上一个切片同样，
// **6 处字面量同提交**（本常量 + ai_eval_verify_test / knowledge_verify_test /
// performance_verify_test / p1_qa_verify_test / qa_s3d_ai_eval_store_test +
// server 的 qa_knowledge_http_test）：只改常量会让那 6 条断言一起变红，而它们的
// 失败与本次改动的关系只写在错误文案里。
const mechopsTableCount = 45

// TableCount exposes mechopsTableCount to callers outside this package.
//
// 为什么需要导出：本域的用例分布在两个包里 —— 本包内的 schema 用例（能直接用
// 常量）与 `tests/mechops/acceptance` 的黑盒用例（只能看到导出符号）。少了这个
// 函数，黑盒那边唯一的选择就是把数字抄进断言，而"抄数字"正是 mechopsTableCount
// 当初要消灭的复发点：T-36 之前有 11 处硬编码的表数散在 6 个文件里，每加一张表
// 都要改 11 遍，漏改的那一处会在**下一次**加表时变红并报出一个与当次改动无关
// 的错。T-51 复核时发现黑盒侧还漏着一处（期望 30、实际 36）。
//
// 只读、无副作用：它的用途就是让两个包从同一个源头取数。
func TableCount() int { return mechopsTableCount }

// Migrate creates / patches the 45 mechops_ tables and (when seed is true)
// upserts the built-in catalogs. It never touches existing ongrid tables.
//
// Every column this slice adds to an existing table is NULL or carries a
// server-side default (resources.data_contract_id NULL,
// resources.lifecycle_state 'in_service', resources.manufacturer ”), which is
// what keeps a rolling release safe: an old process that has not learned the
// column yet keeps writing rows the new one can read.
func Migrate(db *gorm.DB, seed bool) error {
	if db == nil {
		return fmt.Errorf("mechops store: nil db")
	}
	if err := db.AutoMigrate(allModels()...); err != nil {
		return fmt.Errorf("mechops automigrate: %w", err)
	}
	// T-33 存量回填：给"已关单但没有 review_due_at"的行补上 closed_at + 24h。
	//
	// **必须在 `if !seed` 之前**：这是数据修复而不是目录种子 —— 生产部署可以用
	// seed=false 启动（不重置目录），而回填一次都不能省。省掉的后果是一张已经
	// 关掉的单永远显示"还没关单"（派生链第一步是 review_due_at == nil →
	// not_closed），同时从"待复盘/逾期"两个列表里消失。
	//
	// 幂等：谓词带 `review_due_at IS NULL`，重启多少次都只补缺的那些；已经按
	// 旧政策冻结的行不会被改写（政策改了不追溯，同 T-30 费率快照）。
	//
	// 成本：正常启动 0 行 → 一条 SELECT；只有版本升级后的第一次启动才会写。
	// 失败即报错上抛：不吞。吞掉会让运维在日志之外看不到"回填没跑"，
	// 而症状（列表空、详情显示 not_closed）不会指向这里。
	if n, err := New(db).BackfillReviewDueAt(context.Background(), biz.ReviewWindow); err != nil {
		return fmt.Errorf("mechops backfill review_due_at: %w", err)
	} else if n > 0 {
		// 只在真的补了东西时打一行（用 log 包而不是 slog：Migrate 没有 logger，
		// 而给一个 3 行的迁移加参数不值得 —— MigrateFromConfig 会把 error 记进 slog）。
		log.Printf("mechops: backfilled review_due_at for %d closed work orders", n)
	}
	// T-46：种下两条 AI 评测模型行（mechops_anomaly_models）。
	//
	// **必须在 `if !seed` 之前**（与 BackfillReviewDueAt 同一位置）：模型注册表
	// 不是"运维该录的业务目录"（类型/指标/级别），而是**代码自己的运行契约** ——
	// 缺它则 worker 无处写结果、报表读不到 model 行（→ 501 not-seeded）。生产可以
	// 用 seed=false 启动（不重置目录），但这一步一次都不能省。
	//
	// 幂等：按 model_code upsert，冲突走 `DoNothing`，**绝不重置 stage_entered_at**
	// —— 那是"影子 2 周"的唯一计时起点，重启/重部署/迁移都不能把两周清零。
	if err := ensureAnomalyModels(db); err != nil {
		return fmt.Errorf("mechops seed anomaly models: %w", err)
	}
	// FR-109：字典 v1 基线（equ_name 8 条 + equ_position 11 条）。
	//
	// **必须在这里（`if !seed` 之前）**：字典不是"运维该录的业务目录"，而是编码
	// 申请这条链路的**开箱前提** —— 空库 + seed=false 启动时，没有这两版基线
	// 就意味着"第一次提交申请单必然 400 CODE_DICT_MISSING"。幂等：该 dict_type
	// 已存在任何版本就一个字节都不写（不覆盖运维追加过的版本）。
	if err := ensureCodeDictV1(db); err != nil {
		return fmt.Errorf("mechops seed code dict v1: %w", err)
	}
	// FR-108：存量 legacy_code 回填（幂等分批）。
	//
	// 同 BackfillReviewDueAt 的位置与理由：这是**数据修复**而不是目录种子，生产
	// 可以用 seed=false 启动，但回填一次都不能省 —— 省掉的后果是过渡期扫旧标签
	// 全部 404，而设备就在现场贴着那张旧标签。
	//
	// 它**不改 resource_code**（改主码是 PD-02 的独立变更，见设计 §6.2 / T-66b）。
	if n, err := backfillResourceLegacyCode(db, legacyCodeBackfillBatch); err != nil {
		return fmt.Errorf("mechops backfill legacy_code: %w", err)
	} else if n > 0 {
		log.Printf("mechops: backfilled legacy_code for %d resources", n)
	}
	if !seed {
		return nil
	}
	if err := seedResourceTypes(db); err != nil {
		return err
	}
	if err := seedMetricDefs(db); err != nil {
		return err
	}
	if err := seedAlertLevels(db); err != nil {
		return err
	}
	if err := seedRuleTemplates(db); err != nil {
		return err
	}
	if err := seedViewTemplates(db); err != nil {
		return err
	}
	return seedCollectProfiles(db)
}

// MigrateFromConfig adapts Migrate to dbx.RunMigrations' signature.
func MigrateFromConfig(seed bool, log *slog.Logger) func(*gorm.DB) error {
	return func(db *gorm.DB) error {
		if err := Migrate(db, seed); err != nil {
			if log != nil {
				log.Error("mechops migrate failed", slog.Any("err", err))
			}
			return err
		}
		if log != nil {
			log.Info("mechops migrate done", slog.Bool("seed", seed))
		}
		return nil
	}
}

// upsertCatalog performs an idempotent upsert that does NOT overwrite
// operator edits: existing rows keep their mutable columns, only rows absent
// by their business key are inserted.
//
// delete_marker is appended to every conflict target because 5.0 requires the
// business unique index to end with it; SQLite validates the ON CONFLICT
// target against a real unique index and rejects a partial column list.
func upsertCatalog(db *gorm.DB, value any, keys []clause.Column) error {
	target := make([]clause.Column, 0, len(keys)+1)
	target = append(target, keys...)
	target = append(target, clause.Column{Name: "delete_marker"})
	return db.Clauses(clause.OnConflict{
		Columns:   target,
		DoNothing: true,
	}).Create(value).Error
}
