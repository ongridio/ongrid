package store

// ---------------------------------------------------------------------------
// T-19 老表升级：已部署的库里 mechops_rule_templates 没有生命周期三列。
//
// 只验"新装有列"是不够的 —— 那种坑（新环境对、老环境错）只有在**手工建一张
// 缺列的老表、再跑 Migrate** 时才现形。ISSUE-05 用的就是这个办法。
//
// 期望：老行还在；三列补上后取默认值（candidate / NULL / ''）；GetRuleStage 对
// 它返回 candidate + 零值 EnteredAt（与 NextStage 的"不推进、等人工"一致）。
// ---------------------------------------------------------------------------

import (
	"context"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// bizNextStageForTest 让断言直接落在判定函数上（而不是复述它的规则）。
func bizNextStageForTest(st biz.RuleStageState, now time.Time) biz.StageVerdict {
	return biz.NextStage(st, now, biz.StageStats{})
}

func TestRuleStageColumnsAreAddedToExistingTable(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("first migrate: %v", err)
	}

	// 1) 拿新 DDL，去掉三列 → 得到"老表"的形状。
	var ddl string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type='table' AND name='mechops_rule_templates'`).
		Scan(&ddl).Error; err != nil {
		t.Fatalf("read ddl: %v", err)
	}
	if !strings.Contains(ddl, "lifecycle_stage") {
		t.Fatalf("新装 DDL 里没有 lifecycle_stage：%s", ddl)
	}
	// GORM 生成的 DDL 是**单行**、列之间用逗号分隔（列定义内部没有逗号），
	// 所以按逗号切分再拼回去是最稳的去掉列的方式。
	parts := strings.Split(ddl, ",")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.Contains(part, "`lifecycle_stage`") ||
			strings.Contains(part, "`stage_entered_at`") ||
			strings.Contains(part, "`stage_reason`") {
			continue
		}
		kept = append(kept, part)
	}
	old := strings.Join(kept, ",")

	// 2) 换成老表，插一行存量规则。
	if err := db.Migrator().DropTable(&mechops.RuleTemplate{}); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if err := db.Exec(old).Error; err != nil {
		t.Fatalf("create legacy table: %v\nDDL=%s", err, old)
	}
	now := time.Now().UTC()
	if err := db.Exec(`INSERT INTO mechops_rule_templates
		(template_code, name_zh, name_en, resource_type, level_code, metric_name, expr_template,
		 condition_json, join_mode, mapped_severity, notify_channel_ids_json, annotations_json,
		 default_actions_json, scope_type, enabled, version, created_by, created_at, updated_at, delete_marker)
		VALUES ('R-LEGACY','老规则','','camera','P2','','up == 0','{}','all','warning','[]','{}','[]','global',1,1,0,?,?,0)`,
		now, now).Error; err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	// 3) 升级：正常启动时执行的同一次迁移。
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate over legacy table: %v", err)
	}

	// 4) 老行还在，三列取默认值。
	row, err := New(db).GetRuleTemplate(context.Background(), 1)
	if err != nil {
		t.Fatalf("get legacy row: %v", err)
	}
	if row.TemplateCode != "R-LEGACY" {
		t.Fatalf("存量行丢了：%+v", row)
	}
	if row.LifecycleStage != "candidate" {
		t.Fatalf("升级后 lifecycle_stage = %q, want candidate（列默认值）", row.LifecycleStage)
	}
	if row.StageEnteredAt != nil {
		t.Fatalf("升级后 stage_entered_at = %v, want NULL（从未进入过任何阶段）", row.StageEnteredAt)
	}
	if row.StageReason != "" {
		t.Fatalf("升级后 stage_reason = %q, want 空串", row.StageReason)
	}

	// 5) GetRuleStage 与 NextStage 的口径一致：candidate + 零值时间 → 不推进。
	st, err := New(db).GetRuleStage(context.Background(), "R-LEGACY")
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if st.Stage != "candidate" || !st.EnteredAt.IsZero() {
		t.Fatalf("GetRuleStage = %s / %v, want candidate / 零值", st.Stage, st.EnteredAt)
	}
	verdict := bizNextStageForTest(*st, now)
	if verdict.Next != "" {
		t.Fatalf("存量规则被自动推进到 %q —— 零值 EnteredAt 必须等人工确认", verdict.Next)
	}
}
