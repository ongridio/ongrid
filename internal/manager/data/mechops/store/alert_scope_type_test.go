package store

// T-18 正式版：**四条读侧隔离的反证测试**（M1~M4）。
//
// 为什么叫"反证"：这四条过滤任何一条漏掉，都不是"少个功能"，而是**数据被改坏**
// 或**指标自己判自己不达标**。所以每条用例不满足于"症状行没出现"，还要额外证一步：
// **同一组谓词去掉那一条过滤之后，症状行确实会被选中**。没有这一步，用例在"
// 数据根本没造对"的情况下也是绿的（假绿）。
//
//	M1 ActiveIncidentsByPrefix  不清 → 每次重启静默把全场 open 症状置 resolved
//	M2 ListUnackedIncidents     不清 → 症状被自动升级 + escalateIncident 整列覆写 labels
//	M3 noiseRows                不清 → 红黑榜第一名变成一条不存在的规则 mechops_symptom
//	M4 ScanShadow               不清 → 分子分母同时 +1，收敛比 6.4 → 3.7
//
// 共同根因：症状行的 rule='mechops_symptom' 以 `mechops_` 开头（这是**必须**的：
// GetIncident 的前缀校验、投影增量、升级扫描的 LIKE 预筛都靠它），而这四条读路径
// 又都以"mechops 前缀 / scope='mechops'"为前提 —— 于是症状行天然命中它们。
// 判据只能是 scope_type='fa'。

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// insertSymptomRow 造一条症状行（scope_type='fa'，parent_id 为 NULL）。
//
// 刻意用**真实的** rule / rule_name / labels 形状：如果这里用"看起来像症状"的
// 假数据，用例就证明不了"生产上的那一行会被过滤掉"。
func insertSymptomRow(t *testing.T, db *gorm.DB, id, faID uint64, family string, at time.Time, status string) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: status, Title: "symptom " + uitoa(id),
		DedupeKey:  biz.SymptomDedupeKey(faID, family),
		LabelsJSON: biz.SymptomLabels(3100+id, "P1", faID, family, 6),
		EventCount: 6, FirstFiredAt: at, LastFiredAt: at.Add(time.Second),
		FaID: ptrU64(faID), FaultFamily: family, SourceType: "custom",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert symptom row %d: %v", id, err)
	}
}

// countIncidentsWhere 是"控制组"：直接数库，谓词由调用方给。
//
// 它的存在意义是**自证**：只断言"结果里没有症状行"是不够的 —— 万一夹具没造对
// （时间超出窗口、status 不符），用例照样绿。控制组要求"去掉那一条过滤就数得到 1"，
// 于是两条断言合起来才真的证明过滤在起作用。
func countIncidentsWhere(t *testing.T, db *gorm.DB, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.Table("alert_incidents").Where(where, args...).Count(&n).Error; err != nil {
		t.Fatalf("control count: %v", err)
	}
	return n
}

// TestActiveIncidentsByPrefixSkipsSymptoms 是 M1 —— 本次最隐蔽、必踩的一条。
//
// 逐步走一遍代码就能看出后果：seedEvaluatorState 把 `mechops_symptom →
// {症状 key}` 灌进 lastFired；下一拍 EvaluateOnce 的 seen 由模板命中构造，永远
// 没有 `mechops_symptom` 这个 ruleKey；于是 resolveMissing 发现 seen 里缺这些
// key，调 ResolveByDedupeKey(症状 key) → **进程每重启一次，全场 open 症状被静默
// 置 resolved**。日志里只有一条 resolved 事件，两周内几乎发现不了。
func TestActiveIncidentsByPrefixSkipsSymptoms(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12), biz.FaultFamilyUnreachable, at)
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, at, alertmodel.StatusOpen)

	rows, err := repo.ActiveIncidentsByPrefix(ctx)
	if err != nil {
		t.Fatalf("ActiveIncidentsByPrefix: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("种子返回 %d 行, want 1（只有设备级告警）", len(rows))
	}
	if rows[0].ID != 1 {
		t.Fatalf("种子返回 id=%d, want 1（症状行会毒化 lastFired）", rows[0].ID)
	}
	// 控制组：同一组谓词去掉 scope_type 过滤 → 症状行确实在集合里。
	if n := countIncidentsWhere(t, db,
		`rule LIKE ? ESCAPE '!' AND status IN ?`, "mechops!_%",
		[]string{alertmodel.StatusOpen, alertmodel.StatusAcknowledged, alertmodel.StatusSilenced}); n != 2 {
		t.Fatalf("控制组数到 %d 行, want 2（去掉过滤后症状行必须出现，否则本用例是假绿）", n)
	}
}

// TestListUnackedIncidentsSkipsSymptoms 是 M2。
//
// 两重后果：① 症状按 after_minutes 被自动升级 → 与子告警重复升级、重复打扰；
// ② escalateIncident 调 UpdateIncidentLevel(id, level, sev, labelsJSON) **整列
// 覆写 labels_json** → 症状的 resource_id / symptom_* 键消失 → 下一拍 Pass A 又
// 覆写回来 → 每拍一次 UPDATE 抖动，event_count 语义漂移。
func TestListUnackedIncidentsSkipsSymptoms(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	cutoff := at.Add(10 * time.Minute)

	// 设备级：open、未 ack、早于 cutoff → 应该被扫描到（升级的候选）。
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12), biz.FaultFamilyUnreachable, at)
	// 症状行：同样的 status / ack / 时间形状，只是 scope_type='fa'。
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, at, alertmodel.StatusOpen)

	rows, err := repo.ListUnackedIncidents(ctx, cutoff, 100)
	if err != nil {
		t.Fatalf("ListUnackedIncidents: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != 1 {
		t.Fatalf("扫描结果 = %v, want 只有 id=1", incidentIDsOf(rows))
	}
	// 控制组：去掉 scope_type 过滤 → 症状行确实满足其余全部谓词。
	if n := countIncidentsWhere(t, db,
		`rule LIKE ? AND status = ? AND acknowledged_at IS NULL AND first_fired_at <= ? AND deleted_at IS NULL`,
		"mechops%", alertmodel.StatusOpen, cutoff); n != 2 {
		t.Fatalf("控制组数到 %d 行, want 2", n)
	}
}

// TestNoiseRowsSkipsSymptoms 是 M3。
//
// 不排除的后果：红黑榜多出一条**不存在的规则** `mechops_symptom`，条数还不小
// （PRD 量级 300 症状/日，在所有规则里排第一），噪声预算白算一份。噪声治理的对象
// 是**原始告警**，不是聚合结果。
func TestNoiseRowsSkipsSymptoms(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	for i := uint64(1); i <= 3; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(12),
			biz.FaultFamilyUnreachable, at.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
	}
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, at, alertmodel.StatusOpen)
	insertShadowScope(t, db, 900, 3101, "S01", "dom:1", "P1")

	rows, err := repo.NoiseRows(ctx, at.Add(-time.Hour), at.Add(time.Hour), nil)
	if err != nil {
		t.Fatalf("NoiseRows: %v", err)
	}
	for _, row := range rows {
		if row.RuleKey == biz.SymptomRuleKey {
			t.Fatalf("红黑榜出现假规则 %q（%d 条）：噪声治理的对象是原始告警，不是聚合结果",
				row.RuleKey, row.Incidents)
		}
	}
	if len(rows) != 1 || rows[0].RuleKey != "mechops_server_unreachable" || rows[0].Incidents != 3 {
		t.Fatalf("噪声行 = %+v, want 只有 mechops_server_unreachable / 3 条", rows)
	}
	// 控制组：同一组谓词去掉 scope_type 过滤 → 会多出一条 mechops_symptom。
	var n int64
	if err := db.Table("alert_incidents").
		Where("scope = ? AND deleted_at IS NULL", "mechops").
		Where("rule = ?", biz.SymptomRuleKey).Count(&n).Error; err != nil {
		t.Fatalf("control count: %v", err)
	}
	if n != 1 {
		t.Fatalf("控制组数到 %d 条症状行, want 1", n)
	}
}

// TestScanShadowSkipsSymptoms 是 M4。
//
// 与 symptom_test.go 的 TestScanShadowExcludesSymptomRows 互为补强：那条断言
// "症状行不在结果里"，这条再证一步"去掉过滤它就在"。两条合起来才排除了"夹具没
// 造对导致的假绿"。
func TestScanShadowSkipsSymptoms(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12), biz.FaultFamilyUnreachable, at)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, at, alertmodel.StatusOpen)
	insertShadowScope(t, db, 900, 3101, "S01", "dom:1", "P1")

	rows, total, err := repo.ScanShadow(ctx, biz.ShadowQuery{From: at.Add(-time.Hour), To: at.Add(time.Hour)})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(rows) != 1 || total != 1 {
		t.Fatalf("rows=%d total=%d, want 1/1", len(rows), total)
	}
	if rows[0].IncidentID != 1 {
		t.Fatalf("影子扫到 id=%d, want 1", rows[0].IncidentID)
	}
	// 控制组：去掉 scope_type 过滤 → 两条（设备级 + 症状）。
	if n := countIncidentsWhere(t, db,
		`scope = ? AND deleted_at IS NULL AND first_fired_at >= ? AND first_fired_at < ?`,
		"mechops", at.Add(-time.Hour), at.Add(time.Hour)); n != 2 {
		t.Fatalf("控制组数到 %d 行, want 2（去掉过滤后症状行必须出现）", n)
	}
}

// TestSymptomRowsStayVisibleToDetailAndProjection 是"隔离不能过头"的另一面：
// 症状行必须仍然能被 GetIncident 打开、被增量投影捞到。否则症状"建了等于没建"
// （详情 403、/alerts 的 INNER JOIN 直接看不到它）。
func TestSymptomRowsStayVisibleToDetailAndProjection(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	insertSymptomRow(t, db, 900, 12, biz.FaultFamilyUnreachable, at, alertmodel.StatusOpen)

	row, err := repo.GetIncident(ctx, 900)
	if err != nil {
		t.Fatalf("GetIncident(症状) 必须能用（前缀校验靠 mechops_）：%v", err)
	}
	if row.ScopeType != biz.SymptomScopeTypeFA {
		t.Fatalf("ScopeType = %q, want fa（读侧隔离的唯一判据必须能被看到）", row.ScopeType)
	}
	if row.ParentID != nil {
		t.Fatalf("症状行自己的 ParentID 必须是 nil，got %v", *row.ParentID)
	}

	unprojected, err := repo.ListUnprojectedIncidents(ctx, 0, 10)
	if err != nil {
		t.Fatalf("ListUnprojectedIncidents: %v", err)
	}
	found := false
	for _, r := range unprojected {
		if r.ID == 900 {
			found = true
		}
	}
	if !found {
		t.Fatal("症状行必须进增量投影，否则 /alerts 的 INNER JOIN 让它完全不可见")
	}
}

// incidentIDsOf 是 []*biz.IncidentRow → []uint64（断言消息里用）。
func incidentIDsOf(rows []*biz.IncidentRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}
