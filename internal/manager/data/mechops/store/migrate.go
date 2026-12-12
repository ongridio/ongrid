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
// **30 tables** = the 15 that shipped before the S0 slice, the 6 the S0 slice
// introduced, fa_state_history (T-13), the 4 spare-part tables of T-55,
// alert_labels (T-21), technicians (T-32) and the 2 inspection tables of T-34:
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
	}
}

// Migrate creates / patches the 30 mechops_ tables and (when seed is true)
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
