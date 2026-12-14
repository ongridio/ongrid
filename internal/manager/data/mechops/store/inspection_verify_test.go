package store

// ---------------------------------------------------------------------------
// T-34 独立验证（二）：存储层"零值 + 数据库默认值"那处坑，以及表数
//
// 只验三件能在这里一眼看穿的事：
//
//	① allModels() 恰好 mechopsTableCount 张，且 SQLite 里建的表数一致
//	② `enabled` 列的 DDL 默认值确实是 true（坑的前提），而 CreatePlan(false)
//	   落库后真的是 false（补写那一条是 load-bearing 的，不是防御性冗余）
//	③ `dry_run` 同理：DDL 默认 true，但 CreateRun(dry_run=false) 落库是 false
//
// 全部用 **raw SQL 读** 断言，不用 ORM 回读：ORM 会被 RETURNING 回写的结构体
// 字段误导，而"库里到底是什么"才是这里唯一有意义的问题。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestVerifyInspectionTableCountIs30(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	if n := len(allModels()); n != mechopsTableCount {
		t.Fatalf("allModels() = %d，want %d（migrate.go 的 mechopsTableCount）", n, mechopsTableCount)
	}

	var tables []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'mechops\_%' ESCAPE '\' ORDER BY name`).
		Scan(&tables).Error; err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	if len(tables) != mechopsTableCount {
		t.Fatalf("SQLite 里实际建了 %d 张 mechops_ 表，want %d：%v", len(tables), mechopsTableCount, tables)
	}
	for _, want := range []string{"mechops_inspection_plans", "mechops_inspection_runs"} {
		found := false
		for _, got := range tables {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("缺表 %s（现有 %v）", want, tables)
		}
	}
}

// TestVerifyInspectionEnabledDefaultIsTrueAndExplicitFalseSticks 是第 8 条的核心。
//
// 三段，缺一不可：
//
//	① DDL 默认值确实是 true（不写这一列 → 1）：证明"补写"这件事有意义；
//	② CreatePlan(Enabled=false) 之后 raw 读出来是 0：证明补写真的发生了；
//	③ CreatePlan(Enabled=true) 之后 raw 读出来是 1：证明补写没有把正常路径写坏。
func TestVerifyInspectionEnabledDefaultIsTrueAndExplicitFalseSticks(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()

	// ① 不写 enabled 列，让 DDL 默认值生效。
	if err := db.Exec(`INSERT INTO mechops_inspection_plans
		(plan_code, name, cron_spec, scope_json, check_items_json, created_by, created_at, updated_at, delete_marker)
		VALUES ('PLAN-DDL','默认值探针','0 9 * * *','{"section_code":"G3"}','[{"code":"a","type":"manual"}]',0,?,?,0)`,
		time.Now(), time.Now()).Error; err != nil {
		t.Fatalf("raw insert: %v", err)
	}
	if got := verifyReadEnabled(t, db, "PLAN-DDL"); got != 1 {
		t.Fatalf("`enabled` 的 DDL 默认值 = %d，want 1（若默认值不是 true，本任务第 8 条的前提就不成立）", got)
	}

	// ② 显式 false。
	off := newTestPlan("PLAN-OFF")
	off.Enabled = false
	if err := repo.CreatePlan(ctx, off); err != nil {
		t.Fatalf("create off: %v", err)
	}
	if got := verifyReadEnabled(t, db, "PLAN-OFF"); got != 0 {
		t.Fatalf("enabled=false 落库成 %d，want 0 —— GORM 省略零值 + DDL 默认 true 会让它静默变启用", got)
	}

	// ③ 显式 true 仍然正常。
	on := newTestPlan("PLAN-ON")
	if err := repo.CreatePlan(ctx, on); err != nil {
		t.Fatalf("create on: %v", err)
	}
	if got := verifyReadEnabled(t, db, "PLAN-ON"); got != 1 {
		t.Fatalf("enabled=true 落库成 %d，want 1", got)
	}
}

// verifyReadEnabled 用 raw SQL 读一行计划的 enabled（0/1）。
func verifyReadEnabled(t *testing.T, db *gorm.DB, planCode string) int {
	t.Helper()
	var v int
	if err := db.Raw(`SELECT enabled FROM mechops_inspection_plans WHERE plan_code = ?`, planCode).
		Scan(&v).Error; err != nil {
		t.Fatalf("read enabled(%s): %v", planCode, err)
	}
	return v
}

// TestVerifyInspectionDryRunDefaultIsTrueAndExplicitFalseSticks 验 §9.1 的
// `dry_run default:true` 同一处坑：本期 dry_run 只能为 true，但测试要能造
// dry_run=false 的 fixture，而 GORM 会把 false 省略掉。少一次补写，一条
// "真下发过"的记录在库里就会显示成"演练"。
func TestVerifyInspectionDryRunDefaultIsTrueAndExplicitFalseSticks(t *testing.T) {
	t.Parallel()
	repo, db := inspectionDB(t)
	ctx := context.Background()
	if err := repo.CreatePlan(ctx, newTestPlan("PLAN-1")); err != nil {
		t.Fatalf("plan: %v", err)
	}
	plan, err := repo.GetPlan(ctx, 1)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}

	// ① 不写 dry_run 列 → DDL 默认值 1。
	if err := db.Exec(`INSERT INTO mechops_inspection_runs
		(run_code, plan_id, source, state, started_at, results_json, report_md, abort_reason, created_at, updated_at)
		VALUES ('IR-DDL',?,'manual','running',?,'[]','#','',?,?)`,
		plan.ID, time.Now(), time.Now(), time.Now()).Error; err != nil {
		t.Fatalf("raw insert run: %v", err)
	}
	if got := verifyReadDryRun(t, db, "IR-DDL"); got != 1 {
		t.Fatalf("`dry_run` 的 DDL 默认值 = %d，want 1", got)
	}

	// ② 显式 false → 落库必须是 0。
	run := newTestRun("IR-REAL", plan.ID, mechops.InspectionCompleted)
	run.DryRun = false
	if err := repo.CreateRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if got := verifyReadDryRun(t, db, "IR-REAL"); got != 0 {
		t.Fatalf("dry_run=false 落库成 %d，want 0 —— 真下发的记录会被写成演练", got)
	}
}

func verifyReadDryRun(t *testing.T, db *gorm.DB, runCode string) int {
	t.Helper()
	var v int
	if err := db.Raw(`SELECT dry_run FROM mechops_inspection_runs WHERE run_code = ?`, runCode).
		Scan(&v).Error; err != nil {
		t.Fatalf("read dry_run(%s): %v", runCode, err)
	}
	return v
}
