package store

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// enabledZeroDB opens an isolated sqlite database with the mechops schema plus
// the alert tables (mirror rules live in alert_rules).
func enabledZeroDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:enabled_zero_" + t.Name() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := db.AutoMigrate(&alertmodel.Rule{}); err != nil {
		t.Fatalf("alert schema: %v", err)
	}
	if err := Migrate(db, false); err != nil {
		t.Fatalf("mechops migrate: %v", err)
	}
	return db
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// TestCreateHonorsEnabledFalse is the GORM bool zero-value regression (D-4):
// every `enabled` column carries `default:true`, and GORM drops a zero-valued
// field from the INSERT unless the store forces it, so `Enabled: false` used to
// land as 1. One row per affected model.
func TestCreateHonorsEnabledFalse(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	t.Run("resource_type", func(t *testing.T) {
		row := &mechops.ResourceType{Name: "zt_type", DisplayNameZh: "自检类型", Category: "server", Enabled: false}
		if err := repo.CreateType(ctx, row); err != nil {
			t.Fatalf("CreateType: %v", err)
		}
		assertEnabled(t, db, &mechops.ResourceType{}, row.ID, false)
	})

	t.Run("metric_def", func(t *testing.T) {
		row := &mechops.MetricDef{
			ResourceType: "server", MetricName: "mechops_server_zt", SourceField: "zt",
			ValueType: "gauge", ThresholdsJSON: "{}", Enabled: false,
		}
		if err := repo.CreateMetricDef(ctx, row); err != nil {
			t.Fatalf("CreateMetricDef: %v", err)
		}
		assertEnabled(t, db, &mechops.MetricDef{}, row.ID, false)
	})

	t.Run("site", func(t *testing.T) {
		row := &mechops.Site{SiteCode: "ZT-S1", NameZh: "自检站点", SiteType: "station", Enabled: false}
		if err := repo.CreateSite(ctx, row); err != nil {
			t.Fatalf("CreateSite: %v", err)
		}
		assertEnabled(t, db, &mechops.Site{}, row.ID, false)
	})

	t.Run("resource", func(t *testing.T) {
		row := &mechops.Resource{
			ResourceCode: "ZT-R1", Name: "自检资源", ResourceType: "server", Subtype: "physical",
			Status: mechops.StatusUnknown, Dom: "dom:1", Enabled: false,
		}
		if err := repo.CreateResource(ctx, row); err != nil {
			t.Fatalf("CreateResource: %v", err)
		}
		assertEnabled(t, db, &mechops.Resource{}, row.ID, false)
	})

	t.Run("collect_profile", func(t *testing.T) {
		row := &mechops.CollectProfile{
			ProfileCode: "ZT-P1", Name: "自检模板", ResourceType: "server",
			Protocol: "snmp", IntervalSeconds: 60, SpecJSON: "{}", Enabled: false,
		}
		if err := repo.CreateProfile(ctx, row); err != nil {
			t.Fatalf("CreateProfile: %v", err)
		}
		assertEnabled(t, db, &mechops.CollectProfile{}, row.ID, false)
	})

	t.Run("collect_target", func(t *testing.T) {
		resourceID := uint64(1)
		row := &mechops.CollectTarget{
			EdgeID: 1, ProfileID: 1, ResourceID: &resourceID,
			TargetKey: "zt-target", Endpoint: "10.0.0.1:161",
			SpecOverrideJSON: "{}", State: "stopped", Enabled: false,
		}
		if err := repo.CreateTarget(ctx, row); err != nil {
			t.Fatalf("CreateTarget: %v", err)
		}
		assertEnabled(t, db, &mechops.CollectTarget{}, row.ID, false)
	})

	t.Run("view_template", func(t *testing.T) {
		row := &mechops.ViewTemplate{
			TemplateCode: "zt_view", NameZh: "自检视图", NameEn: "self check", Scope: "screen",
			LayoutJSON: "{}", PanelDefsJSON: "[]", FilterSchemaJSON: "{}", Enabled: false,
		}
		if err := repo.CreateView(ctx, row); err != nil {
			t.Fatalf("CreateView: %v", err)
		}
		assertEnabled(t, db, &mechops.ViewTemplate{}, row.ID, false)
	})

	t.Run("rule_template", func(t *testing.T) {
		row := &mechops.RuleTemplate{
			TemplateCode: "zt_rule", NameZh: "自检规则", NameEn: "self check", ResourceType: "server",
			LevelCode: "P3", MetricName: "mechops_server_cpu_usage_pct",
			ExprTemplate: `mechops_server_cpu_usage_pct > 1`, ConditionJSON: "{}",
			JoinMode: "all", SuppressKey: "server:zt_rule", MappedSeverity: "warning",
			NotifyChannelIDsJSON: "[]", AnnotationsJSON: "{}", DefaultActionsJSON: "[]",
			ScopeType: "global", Enabled: false,
		}
		if err := repo.CreateRuleTemplate(ctx, row); err != nil {
			t.Fatalf("CreateRuleTemplate: %v", err)
		}
		assertEnabled(t, db, &mechops.RuleTemplate{}, row.ID, false)
	})
}

// TestUpdateHonorsEnabledFalse covers the UPDATE half: a struct-based Updates
// only writes a zero-valued column when it is explicitly Selected.
func TestUpdateHonorsEnabledFalse(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	t.Run("site", func(t *testing.T) {
		row := &mechops.Site{SiteCode: "ZT-S2", NameZh: "站点二", SiteType: "station", Enabled: true}
		if err := repo.CreateSite(ctx, row); err != nil {
			t.Fatalf("CreateSite: %v", err)
		}
		row.Enabled = false
		if err := repo.UpdateSite(ctx, row); err != nil {
			t.Fatalf("UpdateSite: %v", err)
		}
		assertEnabled(t, db, &mechops.Site{}, row.ID, false)
	})

	t.Run("resource_type", func(t *testing.T) {
		row := &mechops.ResourceType{Name: "zt_type2", DisplayNameZh: "类型二", Category: "server", Enabled: true}
		if err := repo.CreateType(ctx, row); err != nil {
			t.Fatalf("CreateType: %v", err)
		}
		row.Enabled = false
		if err := repo.UpdateType(ctx, row); err != nil {
			t.Fatalf("UpdateType: %v", err)
		}
		assertEnabled(t, db, &mechops.ResourceType{}, row.ID, false)
	})

	t.Run("resource", func(t *testing.T) {
		row := &mechops.Resource{
			ResourceCode: "ZT-R2", Name: "资源二", ResourceType: "server", Subtype: "physical",
			Status: mechops.StatusUnknown, Dom: "dom:1", Enabled: true,
		}
		if err := repo.CreateResource(ctx, row); err != nil {
			t.Fatalf("CreateResource: %v", err)
		}
		row.Enabled = false
		if err := repo.UpdateResource(ctx, row); err != nil {
			t.Fatalf("UpdateResource: %v", err)
		}
		assertEnabled(t, db, &mechops.Resource{}, row.ID, false)
	})
}

// TestUpsertMirrorRuleStaysDisabled is the P0 alert-side regression: the
// mechops mirror of an alert rule MUST be enabled=false on both the insert and
// the conflict path, otherwise the alert ticker double-evaluates it (F-01).
func TestUpsertMirrorRuleStaysDisabled(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	compiled := &mechops.CompiledRule{
		RuleKey: "mechops_zt_mirror", Kind: "metric_raw", Name: "自检镜像",
		Expr: `mechops_server_cpu_usage_pct > 99`, ConditionsJSON: `{"expr":"x"}`,
		Severity: "warning", LabelsJSON: "{}", AnnotationsJSON: "{}",
		NotifyChannelIDsJSON: "[]", SourceType: "custom",
	}

	first, err := repo.UpsertMirrorRule(ctx, "mechops_zt_mirror", compiled)
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	assertRuleDisabled(t, db, "mechops_zt_mirror")

	// Re-upsert (instantiate twice / template edit) must keep it disabled.
	second, err := repo.UpsertMirrorRule(ctx, "mechops_zt_mirror", compiled)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	assertRuleDisabled(t, db, "mechops_zt_mirror")
	if first != second {
		t.Fatalf("upsert changed row id: %d → %d", first, second)
	}

	// An operator enabling it by hand is still corrected on the next upsert.
	if err := db.Model(&alertmodel.Rule{}).Where("rule_key = ?", "mechops_zt_mirror").
		Update("enabled", true).Error; err != nil {
		t.Fatalf("manual enable: %v", err)
	}
	if _, err := repo.UpsertMirrorRule(ctx, "mechops_zt_mirror", compiled); err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	assertRuleDisabled(t, db, "mechops_zt_mirror")
}

// TestCreateResourceDuplicateIsConflict covers D-1: a UNIQUE violation on
// resource_code must surface as errs.ErrConflict (→ 409), not a 500.
func TestCreateResourceDuplicateIsConflict(t *testing.T) {
	t.Parallel()
	db := enabledZeroDB(t)
	repo := New(db)
	ctx := context.Background()

	row := &mechops.Resource{
		ResourceCode: "ZT-DUP", Name: "重复资源", ResourceType: "server", Subtype: "physical",
		Status: mechops.StatusUnknown, Dom: "dom:1", Enabled: true,
	}
	if err := repo.CreateResource(ctx, row); err != nil {
		t.Fatalf("first create: %v", err)
	}
	dup := &mechops.Resource{
		ResourceCode: "ZT-DUP", Name: "重复资源二", ResourceType: "server", Subtype: "physical",
		Status: mechops.StatusUnknown, Dom: "dom:1", Enabled: true,
	}
	err := repo.CreateResource(ctx, dup)
	if err == nil {
		t.Fatal("duplicate resource_code accepted")
	}
	if !isConflict(err) {
		t.Fatalf("duplicate error = %v, want errs.ErrConflict", err)
	}
}

func assertEnabled(t *testing.T, db *gorm.DB, model any, id uint64, want bool) {
	t.Helper()
	var enabled bool
	if err := db.Model(model).Where("id = ?", id).Select("enabled").Scan(&enabled).Error; err != nil {
		t.Fatalf("read enabled: %v", err)
	}
	if enabled != want {
		t.Fatalf("enabled = %v, want %v (id=%d)", enabled, want, id)
	}
}

func assertRuleDisabled(t *testing.T, db *gorm.DB, ruleKey string) {
	t.Helper()
	var rule alertmodel.Rule
	if err := db.Where("rule_key = ?", ruleKey).First(&rule).Error; err != nil {
		t.Fatalf("load mirror rule: %v", err)
	}
	if rule.Enabled {
		t.Fatalf("mirror rule %s is enabled, want disabled (alert ticker would double-evaluate)", ruleKey)
	}
}

func isConflict(err error) bool { return errors.Is(err, errs.ErrConflict) }
