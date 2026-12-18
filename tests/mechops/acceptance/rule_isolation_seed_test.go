package acceptance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"gorm.io/gorm"

	iamauthz "github.com/ongridio/ongrid/internal/iam/biz/authz"
	iamdatamembership "github.com/ongridio/ongrid/internal/iam/data/membership/store"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #62 — recovery差集 is isolated per rule (invariant #18)
// ---------------------------------------------------------------------------

// metricsOnce guarantees the mechops metric vectors are registered exactly
// once per test binary (they are package globals).
var metricsOnce sync.Once

func registerMechopsMetrics() {
	metricsOnce.Do(func() {
		bizmechops.RegisterMetrics(prometheus.NewRegistry(),
			discardLoggerFor("mechops-metrics"))
	})
}

func discardLoggerFor(comp string) *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})).
		With("comp", comp)
}

// TestSRS81_62_RuleErrorFreezesOnlyThatRule is SRS 8.1 #62 (invariant #18).
//
// 规则 A、B 同时命中资源 R；随后 R 恢复；对 A 的查询器打桩返回 error，B 正常 →
// A 的 incident 不被 resolve（仍 open）；B 的 incident 正常 resolve
// （status=resolved、resolved 事件 =1）；mechops_rule_eval_errors_total
// {rule_key=A} 增量为 1、{rule_key=B} 增量为 0。
func TestSRS81_62_RuleErrorFreezesOnlyThatRule(t *testing.T) {
	registerMechopsMetrics()
	h := newHarnessWith(t, fixtures.SectionABOptions())
	ctx := context.Background()

	// 只留 A / B 两条规则
	if err := h.DB.Model(&mechops.RuleTemplate{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		t.Fatalf("disable seeded templates: %v", err)
	}
	for _, spec := range []struct{ code, metric string }{
		{"fx_rule_a", "mechops_fx_metric_a"},
		{"fx_rule_b", "mechops_fx_metric_b"},
	} {
		tpl := h.createTemplate(t, map[string]any{
			"template_code": spec.code, "name_zh": spec.code, "resource_type": "server",
			"level_code": "P2", "metric_name": spec.metric,
			"expr_template":       spec.metric + `{resource_type="server"} == 0`,
			"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 0,
			"enabled": true,
		})
		if got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super); got.Status != http.StatusOK {
			t.Fatalf("instantiate %s: status = %d", spec.code, got.Status)
		}
	}

	res := h.DS.ResourcesIn(fixtures.DomA)[0]
	keyA := "mechops_fx_rule_a"
	keyB := "mechops_fx_rule_b"

	// 第一轮：两条规则都命中 R
	h.Metrics.SetMatch("")
	h.Metrics.SetFiring(map[uint64]string{res.ID: "server"})
	if err := h.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate (both hit): %v", err)
	}
	incA := h.incidentByRule(t, keyA)
	incB := h.incidentByRule(t, keyB)
	if incA.Status != "open" || incB.Status != "open" {
		t.Fatalf("initial status A=%q B=%q, want both open", incA.Status, incB.Status)
	}

	// 计数器基线
	baseA := testutil.ToFloat64(bizmechops.MechopsRuleEvalErrorsTotal.WithLabelValues(keyA))
	baseB := testutil.ToFloat64(bizmechops.MechopsRuleEvalErrorsTotal.WithLabelValues(keyB))

	// 第二轮：R 恢复（无命中），A 的查询器报错
	h.Metrics.SetFiring(map[uint64]string{})
	h.Metrics.SetExprError("mechops_fx_metric_a", errors.New("prom query failed"))
	if err := h.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate (recovery): %v", err)
	}

	var rowA, rowB alertmodel.Incident
	if err := h.DB.Where("id = ?", incA.ID).First(&rowA).Error; err != nil {
		t.Fatalf("reload A: %v", err)
	}
	if err := h.DB.Where("id = ?", incB.ID).First(&rowB).Error; err != nil {
		t.Fatalf("reload B: %v", err)
	}
	if rowA.Status != "open" {
		t.Errorf("规则 A 的 incident status = %q, want open（查询失败必须冻结恢复，不变量 #18）", rowA.Status)
	}
	if rowB.Status != "resolved" {
		t.Errorf("规则 B 的 incident status = %q, want resolved", rowB.Status)
	}
	if got := h.eventCount(incB.ID, alertmodel.EventTypeResolved); got != 1 {
		t.Errorf("规则 B 的 resolved 事件 = %d, want 1", got)
	}
	if got := h.eventCount(incA.ID, alertmodel.EventTypeResolved); got != 0 {
		t.Errorf("规则 A 的 resolved 事件 = %d, want 0", got)
	}

	deltaA := testutil.ToFloat64(bizmechops.MechopsRuleEvalErrorsTotal.WithLabelValues(keyA)) - baseA
	deltaB := testutil.ToFloat64(bizmechops.MechopsRuleEvalErrorsTotal.WithLabelValues(keyB)) - baseB
	if deltaA != 1 {
		t.Errorf("mechops_rule_eval_errors_total{rule_key=%q} 增量 = %v, want 1", keyA, deltaA)
	}
	if deltaB != 0 {
		t.Errorf("mechops_rule_eval_errors_total{rule_key=%q} 增量 = %v, want 0", keyB, deltaB)
	}
}

// incidentByRule loads the single incident created for one rule key.
func (h *harness) incidentByRule(t *testing.T, ruleKey string) alertmodel.Incident {
	t.Helper()
	var row alertmodel.Incident
	if err := h.DB.Where("rule = ?", ruleKey).First(&row).Error; err != nil {
		t.Fatalf("load incident for %s: %v", ruleKey, err)
	}
	return row
}

// ---------------------------------------------------------------------------
// SRS 8.1 #63 — seeding must not overwrite operator edits (invariant #9)
// ---------------------------------------------------------------------------

// TestSRS81_63_SeedingDoesNotOverwrite is SRS 8.1 #63 (invariant #9, v0.9).
//
// operator 以 PATCH /resource-types/server 把显示名改为「服务器-改」→ 重启
// Manager 1 次（= 重跑 Migrate）→ 重启后 display_name_zh 仍为「服务器-改」；
// mechops_resource_types 行数不变。
func TestSRS81_63_SeedingDoesNotOverwrite(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	patch := h.do(http.MethodPatch, "/v1/mechops/resource-types/server",
		map[string]any{"display_name_zh": "服务器-改"}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("patch display name: status = %d (body %.300s)", patch.Status, patch.Body)
	}
	var rowsBefore int64
	h.DB.Model(&mechops.ResourceType{}).Count(&rowsBefore)

	// 「重启 Manager 1 次」= 重跑迁移与目录播种
	if err := mechopsdata.Migrate(h.DB, true); err != nil {
		t.Fatalf("re-migrate (restart): %v", err)
	}

	var typ mechops.ResourceType
	if err := h.DB.Where("name = ? AND delete_marker = 0", "server").First(&typ).Error; err != nil {
		t.Fatalf("reload server type: %v", err)
	}
	if typ.DisplayNameZh != "服务器-改" {
		t.Fatalf("重启后 display_name_zh = %q, want 服务器-改（播种不得覆盖 operator 手改）", typ.DisplayNameZh)
	}
	var rowsAfter int64
	h.DB.Model(&mechops.ResourceType{}).Count(&rowsAfter)
	if rowsAfter != rowsBefore {
		t.Fatalf("resource type rows %d → %d, want unchanged", rowsBefore, rowsAfter)
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #64 — M1 permission seeding is idempotent
// ---------------------------------------------------------------------------

// TestSRS81_64_PermissionSeedingIsIdempotent is SRS 8.1 #64 (M1 播种, v0.9).
//
// Migrate + SeedRolePolicies 连续执行 2 次 → casbin 策略表中 mechops 前缀行数不变、无重复
// (sub,dom,obj,act)；第 2 次执行未覆盖 operator 手改的策略行。
//
// 注：SRS 原文写「= 28 × 4 = 112（每个 obj:act 恰 4 行）」，实际设计是
// `mechopsPolicies()` 按角色授权位展开。T-51 起是 45 键 × 5 角色；PRD-001 §2.4
// 对齐后是 45 / 27 / 30 / 15 / 13 = **130 行**（改前 45/26/30/15/10 = 126）
// （角色权限不同，不可能每个 obj:act 都 4 行；矩阵本身只有一份，在
// internal/pkg/mechopsperm）。
// 按 team-lead 裁定以实际设计为准，断言「行数稳定 + 无重复 + 每角色计数」。
func TestSRS81_64_PermissionSeedingIsIdempotent(t *testing.T) {
	db := fixtures.OpenSQLiteUnseeded(t)
	// 上游把 authz.New 改成 New(db, memberships, log)：成员关系每次从
	// MembershipSource 读库解析（casbin 的请求第一段从"用户 id + g 行"改成
	// "角色名"）。本用例只验播种幂等与策略行形状，不碰成员，所以给真实的
	// membership repo（空库）即可 —— 它顺带满足"生产装配同形"。
	enf, err := iamauthz.New(db, iamdatamembership.NewRepo(db), discardLoggerFor("authz"))
	if err != nil {
		t.Fatalf("new enforcer: %v", err)
	}
	ctx := context.Background()

	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	first := casdinPolicyCount(t, db)

	// 二次播种前先核对「每角色计数 / 无重复 / 28 个 obj:act」——此时策略表里
	// 只有播种产物，计数不会被测试自己插的手改行污染。
	if err := checkMechopsPolicyShape(t, db); err != nil {
		t.Fatalf("%v", err)
	}

	// operator 手改：插一条自定义策略，第 2 次播种不得覆盖/删除
	if err := db.Exec(
		`INSERT INTO casbin_rule (ptype, v0, v1, v2, v3) VALUES ('p','mechops_admin','*','mechops:custom:op','read')`).
		Error; err != nil {
		t.Fatalf("insert operator policy: %v", err)
	}

	if err := enf.SeedRolePolicies(ctx); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	second := casdinPolicyCount(t, db)
	if second != first+1 {
		t.Fatalf("policy rows %d → %d（含 1 条 operator 手改），want 只 +1：二次播种不得新增或删除", first, second)
	}

	// operator 手改的行仍在，且未被改写
	var custom int64
	db.Raw(`SELECT COUNT(*) FROM casbin_rule
		WHERE ptype = 'p' AND v0 = 'mechops_admin' AND v2 = 'mechops:custom:op' AND v3 = 'read'`).
		Scan(&custom)
	if custom != 1 {
		t.Fatal("operator 手改的策略行被二次播种覆盖或删除")
	}
}

// checkMechopsPolicyShape asserts the per-role counts, the absence of
// duplicates and the full 28-key coverage of the admin role.
func checkMechopsPolicyShape(t *testing.T, db *gorm.DB) error {
	t.Helper()
	var perRole []struct {
		Role string
		N    int64
	}
	if err := db.Raw(`SELECT v0 AS role, COUNT(*) AS n FROM casbin_rule
		WHERE ptype = 'p' AND v0 LIKE 'mechops!_%' ESCAPE '!' GROUP BY v0 ORDER BY v0`).
		Scan(&perRole).Error; err != nil {
		return err
	}
	// PRD-001 §2.4 对齐后：45 / 27 / 30 / 15 / 13 = 130 行。
	want := map[string]int64{
		"mechops_admin":    45,
		"mechops_operator": 27,
		"mechops_section":  30,
		"mechops_viewer":   15,
		"mechops_field":    13,
	}
	got := map[string]int64{}
	for _, r := range perRole {
		got[r.Role] = r.N
	}
	for role, n := range want {
		if got[role] != n {
			t.Errorf("role %s policy rows = %d, want %d", role, got[role], n)
		}
	}
	if len(perRole) != len(want) {
		t.Errorf("roles with mechops policies = %d (%v), want %d", len(perRole), got, len(want))
	}

	var total, distinct int64
	db.Raw(`SELECT COUNT(*) FROM casbin_rule WHERE ptype = 'p' AND v0 LIKE 'mechops!_%' ESCAPE '!'`).Scan(&total)
	db.Raw(`SELECT COUNT(*) FROM (SELECT DISTINCT v0, v1, v2, v3 FROM casbin_rule
		WHERE ptype = 'p' AND v0 LIKE 'mechops!_%' ESCAPE '!')`).Scan(&distinct)
	if total != distinct {
		t.Fatalf("mechops policy rows = %d, distinct = %d → 存在重复 (sub,dom,obj,act)", total, distinct)
	}
	if total != 130 {
		t.Errorf("mechops policy rows = %d, want 130 (45+27+30+15+13；SRS 的 112 与按角色授权的实际设计不符)", total)
	}

	var adminObjs int64
	db.Raw(`SELECT COUNT(DISTINCT v2) FROM casbin_rule
		WHERE ptype = 'p' AND v0 = 'mechops_admin' AND v2 LIKE 'mechops:%'`).Scan(&adminObjs)
	if adminObjs != 45 {
		t.Errorf("admin 覆盖的 obj:act = %d, want 45（T-51 的 45 键闭集）", adminObjs)
	}
	return nil
}

// casdinPolicyCount counts the p rows in casbin_rule.
func casdinPolicyCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM casbin_rule WHERE ptype = 'p'`).Scan(&n).Error; err != nil {
		t.Fatalf("count casbin p rows: %v", err)
	}
	return n
}
