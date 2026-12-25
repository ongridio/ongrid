package store

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// migrateNoise also runs the alert-domain migration: alert_incidents belongs to
// that bounded context, and the noise queries read it through a LEFT JOIN.
func migrateNoise(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate mechops: %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("migrate alert: %v", err)
	}
}

// ---------------------------------------------------------------------------
// T-20：红黑榜的数据源
//
// 这组用例钉的是 SQL：LEFT JOIN 投影表、COUNT(DISTINCT) 设备数、窗口边界。
// biz 层的用例用 fake 喂数，这三件事一件都测不到。
// ---------------------------------------------------------------------------

func seedIncident(t *testing.T, repo *Repo, dedupe, rule, ruleName string, resourceID uint64, firedAt time.Time) uint64 {
	t.Helper()
	writes, err := repo.UpsertIncidents(context.Background(), []*biz.IncidentUpsert{{
		DedupeKey: dedupe, RuleKey: rule, RuleName: ruleName,
		Severity: "warning", LevelCode: "P3", ResourceID: resourceID,
		Title: "t", Summary: "s", LabelsJSON: "{}", Annotations: "{}",
		FiredAt: firedAt,
	}})
	if err != nil || len(writes) == 0 {
		t.Fatalf("upsert incident %s: %v", dedupe, err)
	}
	return writes[0].Row.ID
}

func TestNoiseRowsGroupsByRuleTypeSection(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	migrateNoise(t, db)
	repo := New(db)
	ctx := context.Background()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)

	a := seedQualityResource(t, repo, "CAM-1", "SEC-1", "camera")
	b := seedQualityResource(t, repo, "CAM-2", "SEC-1", "camera")

	// 同一条规则命中两台设备各一次 → 2 条 incident、2 台设备。
	for i, res := range []*mechops.Resource{a, b} {
		id := seedIncident(t, repo, "rule_a|"+res.ResourceCode, "rule_a", "规则 A", res.ID, from.Add(time.Duration(i+1)*time.Hour))
		if err := repo.UpsertScope(ctx, []*mechops.AlertScope{{
			IncidentID: id, Dom: "dom-a", SectionCode: "SEC-1",
			PrimaryResourceID: res.ID, ResourceType: "camera", Status: "open",
		}}); err != nil {
			t.Fatalf("upsert scope: %v", err)
		}
	}

	// 窗口外的一条：first_fired_at 在 from 之前，不能计入。
	out := seedIncident(t, repo, "rule_a|late", "rule_a", "规则 A", a.ID, from.AddDate(0, 0, -1))
	if err := repo.UpsertScope(ctx, []*mechops.AlertScope{{
		IncidentID: out, Dom: "dom-a", SectionCode: "SEC-1",
		PrimaryResourceID: a.ID, ResourceType: "camera", Status: "open",
	}}); err != nil {
		t.Fatalf("upsert scope: %v", err)
	}

	rows, err := repo.NoiseRows(ctx, from, to, nil)
	if err != nil {
		t.Fatalf("NoiseRows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("buckets = %d, want 1: %+v", len(rows), rows)
	}
	r := rows[0]
	if r.RuleKey != "rule_a" || r.RuleName != "规则 A" {
		t.Fatalf("rule identity = %q/%q", r.RuleKey, r.RuleName)
	}
	if r.ResourceType != "camera" || r.SectionCode != "SEC-1" {
		t.Fatalf("axis = %q/%q", r.ResourceType, r.SectionCode)
	}
	if r.Incidents != 2 {
		t.Fatalf("incidents = %d, want 2 (window boundary must exclude the earlier one)", r.Incidents)
	}
	if r.Devices != 2 {
		t.Fatalf("devices = %d, want 2 (distinct resources)", r.Devices)
	}

	byRule, err := repo.NoiseRowsByRule(ctx, "rule_a", from, to)
	if err != nil {
		t.Fatalf("NoiseRowsByRule: %v", err)
	}
	if len(byRule) != 1 || byRule[0].Devices != 2 {
		t.Fatalf("rule-scoped rows = %+v", byRule)
	}
}

func TestNoiseRowsKeepsUnprojectedIncidents(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	migrateNoise(t, db)
	repo := New(db)
	ctx := context.Background()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)

	res := seedQualityResource(t, repo, "PWR-1", "SEC-2", "power_device")
	// 没有投影行：红黑榜必须仍然看得见这条规则，否则它就是"隐形的噪声"。
	// 代价是设备数会记成 1（COALESCE 到 0 再 DISTINCT），比除零好。
	seedIncident(t, repo, "rule_orphan|x", "rule_orphan", "孤儿规则", res.ID, from.Add(time.Hour))

	rows, err := repo.NoiseRows(ctx, from, to, nil)
	if err != nil {
		t.Fatalf("NoiseRows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("buckets = %d, want 1: %+v", len(rows), rows)
	}
	if rows[0].Incidents != 1 || rows[0].Devices != 1 {
		t.Fatalf("orphan row = %+v, want 1 incident / 1 device", rows[0])
	}
}

func TestDailyRuleHitsSplitsByDay(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	migrateNoise(t, db)
	repo := New(db)
	ctx := context.Background()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 3)

	res := seedQualityResource(t, repo, "CAM-D", "SEC-1", "camera")
	seedIncident(t, repo, "d1", "rule_d", "规则 D", res.ID, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	seedIncident(t, repo, "d2", "rule_d", "规则 D", res.ID, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	seedIncident(t, repo, "d3", "rule_d", "规则 D", res.ID, time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC))
	// 另一条规则不计入。
	seedIncident(t, repo, "d4", "rule_other", "别的规则", res.ID, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))

	hits, err := repo.DailyRuleHits(ctx, "rule_d", from, to)
	if err != nil {
		t.Fatalf("DailyRuleHits: %v", err)
	}
	if hits["2026-12-01"] != 2 || hits["2026-12-02"] != 1 {
		t.Fatalf("daily hits = %+v, want 12-01:2 12-02:1", hits)
	}
}
