package acceptance

import (
	"context"
	"fmt"
	"testing"
	"time"

	edgeplugin "github.com/ongridio/ongrid/internal/edgeagent/plugins/mechops"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #43 — one new protocol adapter = one registration line
// ---------------------------------------------------------------------------

// TestSRS81_43_AdapterRegistryIsTheOnlyExtensionPoint is SRS 8.1 #43
// (FR-902 / R-09).
//
// SRS 断言是**提交级**的：`git diff --name-only` 的变更必须集中在
// `internal/edgeagent/plugins/mechops/`、注册表文件 diff =1 处、Manager 侧与
// DB schema 变更文件数 =0。单测无法判定 git diff，因此本用例只锁住可判定的
// 代码形状（8 个基准协议、每个协议恰好一个 adapter、新增只需一次 Register），
// SRS 的 git 那一半记「未验证」。
func TestSRS81_43_AdapterRegistryIsTheOnlyExtensionPoint(t *testing.T) {
	reg := edgeplugin.DefaultRegistry()

	keys := reg.Keys()
	if len(keys) != 8 {
		t.Fatalf("registered adapters = %d (%v), want 8", len(keys), keys)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("duplicate adapter key %q", k)
		}
		seen[k] = true
	}

	// 8 种基准协议必须各自解析到唯一的 adapter（SRS 3.10.1 冻结集合）
	for _, proto := range []string{
		edgeplugin.ProtocolSNMP, edgeplugin.ProtocolICMP, edgeplugin.ProtocolHTTPProbe,
		edgeplugin.ProtocolONVIF, edgeplugin.ProtocolGB28181, edgeplugin.ProtocolModbusTCP,
		edgeplugin.ProtocolSerialDryContact, edgeplugin.ProtocolAgentProm,
	} {
		a, ok := reg.Lookup("", proto)
		if !ok {
			t.Fatalf("protocol %q has no adapter", proto)
		}
		if a.Key() != proto {
			t.Fatalf("protocol %q resolves to adapter %q", proto, a.Key())
		}
	}

	// 新增一个 adapter 只需一次 Register（EP-2）
	fresh := edgeplugin.NewRegistry()
	if err := fresh.Register(fixtures.NewFakeDevice("fx_proto", []string{"vendor_sdk"}, time.Millisecond)); err != nil {
		t.Fatalf("register new adapter: %v", err)
	}
	if _, ok := fresh.Lookup("fx_proto", "vendor_sdk"); !ok {
		t.Fatal("new adapter not resolvable after a single Register call")
	}
	t.Log("未验证：git diff --name-only 的变更文件归属（提交级断言，单测内不做假通过）")
}

// ---------------------------------------------------------------------------
// SRS 8.1 #44 — dialect equivalence
// ---------------------------------------------------------------------------

// TestSRS81_44_DialectEquivalenceSQLite is SRS 8.1 #44 (NFR-05), SQLite branch.
//
// ① 500 行批量 UPSERT ② `LIKE ? ESCAPE '!'`（绑定 `mechops!_%`）计数
// ③ 迁移连跑两遍 → error =0、行数稳定、无重复 name、计数结果自洽。
// MySQL 支记「未验证」：本机无 MySQL 实例、无 docker/testcontainers 环境。
func TestSRS81_44_DialectEquivalenceSQLite(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// ① 500 行批量 UPSERT（走真实 store 的 UpsertIncidents，一次 500 条）
	const batchSize = 500
	batch := make([]*bizmechops.IncidentUpsert, 0, batchSize)
	now := time.Now().UTC()
	for i := 0; i < batchSize; i++ {
		resourceID := uint64(i + 1)
		batch = append(batch, &bizmechops.IncidentUpsert{
			DedupeKey:   fmt.Sprintf("mechops:fx_upsert_rule:%d", resourceID),
			RuleKey:     "mechops_fx_upsert_rule",
			RuleName:    "夹具 UPSERT",
			Severity:    "warning",
			LevelCode:   "P3",
			ResourceID:  resourceID,
			Title:       "夹具 UPSERT",
			Summary:     "fixture",
			LabelsJSON:  `{}`,
			Annotations: "{}",
			FiredAt:     now,
		})
	}
	repo := mechopsdata.New(h.DB)
	if _, err := repo.UpsertIncidents(ctx, batch); err != nil {
		t.Fatalf("first upsert batch: %v", err)
	}
	if _, err := repo.UpsertIncidents(ctx, batch); err != nil {
		t.Fatalf("second upsert batch (idempotent): %v", err)
	}
	if got := h.countRows("alert_incidents"); got < int64(batchSize) {
		t.Fatalf("alert_incidents rows = %d, want >= %d", got, batchSize)
	}
	var upserted int64
	if err := h.DB.Raw(`SELECT COUNT(*) FROM alert_incidents WHERE rule = ?`, "mechops_fx_upsert_rule").
		Scan(&upserted).Error; err != nil {
		t.Fatalf("count upserted: %v", err)
	}
	if upserted != batchSize {
		t.Fatalf("upserted rows = %d, want %d (UPSERT must not duplicate)", upserted, batchSize)
	}

	// ② LIKE ? ESCAPE '!'（显式转义，否则 '_' 退化为单字符通配）
	// 先建一条不应被匹配的干扰行：rule_key = "mechopsXfx" 会命中没有 ESCAPE
	// 的 'mechops_%' 模式。
	if err := h.DB.Exec(
		`INSERT INTO alert_rules (rule_key, kind, name, source_type, scope_type, join_mode,
			severity, enabled, conditions_json, labels_json, annotations_json,
			notify_channel_ids_json, notify_window_seconds, notify_min_fires, runbook_url)
		 VALUES ('mechopsXdecoy','metric_raw','decoy','custom','global','all','info',0,'{}','{}','{}','[]',0,0,'')`).
		Error; err != nil {
		t.Fatalf("insert decoy rule: %v", err)
	}
	var escaped, unescaped int64
	if err := h.DB.Raw(
		`SELECT COUNT(*) FROM alert_rules WHERE rule_key LIKE 'mechops!_%' ESCAPE '!'`).Scan(&escaped).Error; err != nil {
		t.Fatalf("escaped count: %v", err)
	}
	if err := h.DB.Raw(
		`SELECT COUNT(*) FROM alert_rules WHERE rule_key LIKE 'mechops_%'`).Scan(&unescaped).Error; err != nil {
		t.Fatalf("unescaped count: %v", err)
	}
	if unescaped != escaped+1 {
		t.Fatalf("decoy should make the unescaped count exactly one higher: escaped=%d unescaped=%d", escaped, unescaped)
	}
	// 参数绑定形式（生产 SQL 的写法）结果必须与字面量一致
	var bound int64
	if err := h.DB.Raw(
		`SELECT COUNT(*) FROM alert_rules WHERE rule_key LIKE ? ESCAPE '!'`, `mechops!_%`).Scan(&bound).Error; err != nil {
		t.Fatalf("bound count: %v", err)
	}
	if bound != escaped {
		t.Fatalf("bound count = %d, literal count = %d", bound, escaped)
	}

	// ③ 迁移连跑两遍
	var typesBefore, levelsBefore int64
	h.DB.Model(&mechops.ResourceType{}).Count(&typesBefore)
	h.DB.Model(&mechops.AlertLevel{}).Count(&levelsBefore)
	for i := 0; i < 2; i++ {
		if err := mechopsdata.Migrate(h.DB, true); err != nil {
			t.Fatalf("migrate run %d: %v", i+1, err)
		}
	}
	var typesAfter, levelsAfter int64
	h.DB.Model(&mechops.ResourceType{}).Count(&typesAfter)
	h.DB.Model(&mechops.AlertLevel{}).Count(&levelsAfter)
	if typesAfter != typesBefore {
		t.Fatalf("resource types %d → %d after two migrations", typesBefore, typesAfter)
	}
	if levelsAfter != levelsBefore || levelsAfter != 4 {
		t.Fatalf("alert levels = %d, want %d (and 4)", levelsAfter, levelsBefore)
	}
	var dupNames int64
	if err := h.DB.Raw(
		`SELECT COUNT(*) FROM (SELECT name FROM mechops_resource_types WHERE delete_marker = 0
		 GROUP BY name HAVING COUNT(*) > 1)`).Scan(&dupNames).Error; err != nil {
		t.Fatalf("dup names: %v", err)
	}
	if dupNames != 0 {
		t.Fatalf("duplicate resource type names = %d, want 0", dupNames)
	}

	t.Log("未验证：MySQL 8 方言支（本机无 MySQL 实例、无 docker/testcontainers 环境；SQLite 支已执行）")
}
