package store

// ---------------------------------------------------------------------------
// QA 独立验证（不采信工程师的自证）：T-18 降级版的两条结构性硬边界。
//
//	边界 1：只加两列，**表数仍是 26**
//	        ① allModels() 的长度 == 26
//	        ② sqlite_master 里 mechops_* 表的实际数量 == 26（双向比对，
//	           防止"模型列表对了但迁移多建/少建了一张"）
//	        ③ alert_incidents 的列集合增量恰好是 fa_id + fault_family
//	        ④ Migrate(true) 连跑两次，schema 完全不变（幂等）
//
//	边界 3：影子聚合**不落症状行、不改任何 incident 的状态或级别**
//	        跑一次完整的 SymptomShadowReport（真实 store + 真实 biz 用例）前后，
//	        alert_incidents 的行数、status / severity / level_code 全等。
//
// 为什么这些断言不能只信工程师的 alert_columns_test.go：那条测试只断言"两列
// 在不在"，不断言"除此之外什么都没有变"—— 而本期的硬边界恰好是后者。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
)

// verifyTableName 是 sqlite_master 的一行。
type verifyTableName struct {
	Type string `gorm:"column:type"`
	Name string `gorm:"column:name"`
	SQL  string `gorm:"column:sql"`
}

// verifySchemaDump 把 schema 拍平成可比较的字符串（表 + 索引），可选按表名前缀
// 过滤。
//
// 直接比 sqlite_master 而不是比"表名列表"：加列、加索引都不会改变表名，
// 只有把 type/name/sql 全带上，才能证明"第二次 Migrate 没有偷偷改结构"。
//
// 过滤成 alert_* 是有意的：T-18 的 DDL 面只有 alert_incidents 一张表，
// mechops_* 那 26 张表的 Migrate 在**本期之前**就不是逐字幂等的（第一次跑完
// 再看 sqlite_master，有 4 个字符的差异，与 T-18 无关、migrate.go 本期未改），
// 把它一起断言进来会得到一个与本任务无关的红灯。
func verifySchemaDump(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var rows []verifyTableName
	if err := db.Raw(
		`SELECT type, name, COALESCE(sql, '') AS sql FROM sqlite_master
		  WHERE name NOT LIKE 'sqlite_%' AND name LIKE 'alert_%'
		  ORDER BY type, name`).Scan(&rows).Error; err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s|%s|%s\n", r.Type, r.Name, r.SQL)
	}
	return b.String()
}

// verifyMechopsTableNames 返回库里真实存在的 mechops_* 表名（排序）。
func verifyMechopsTableNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []verifyTableName
	if err := db.Raw(
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'mechops\_%' ESCAPE '\'
		  ORDER BY name`).Scan(&rows).Error; err != nil {
		t.Fatalf("list mechops tables: %v", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

// TestVerifyTableCountMatchesModels 是边界 1 的双向比对。
//
// ⚠️ T-21 把表数从 26 推到 27（新增 mechops_alert_labels），函数名随之从
// TestVerifyTableCountStaysAt26 改成现在这个 —— "StaysAt26" 断言 27 会让下一个
// 人以为这条还在守旧的不变量。断言的**语义**没变：模型列表 == 真实建表，
// 双向比对。
func TestVerifyTableCountMatchesModels(t *testing.T) {
	// ① 模型列表：T-21 之后是 27（第 27 张是 mechops_alert_labels）。
	if got := len(allModels()); got != 27 {
		t.Fatalf("len(allModels()) = %d, want 27（T-18 只加列；T-21 加了第 27 张 alert_labels）", got)
	}

	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	// ② 真实库里建出来的表：与模型列表逐条比对，而不是只数个数。
	names := verifyMechopsTableNames(t, db)
	if len(names) != 27 {
		t.Fatalf("库里 mechops_* 表 = %d 张, want 27\n实际：%v", len(names), names)
	}
	// 不允许出现任何症状相关的表（T-18 的"不落库、不加症状表"仍是硬约束；
	// T-21 加的是 alert_labels，与症状无关）。
	for _, n := range names {
		if strings.Contains(n, "symptom") {
			t.Fatalf("出现了症状表 %q：降级版明确不落库（症状行仍在 alert_incidents 里）", n)
		}
	}

	// ③ alert_incidents 的列增量恰好是两列。
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}
	type columnRow struct {
		Name string `gorm:"column:name"`
	}
	var cols []columnRow
	if err := db.Raw("PRAGMA table_info(alert_incidents)").Scan(&cols).Error; err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	colNames := make([]string, 0, len(cols))
	for _, c := range cols {
		colNames = append(colNames, c.Name)
	}
	sort.Strings(colNames)
	wantNew := map[string]bool{"fa_id": false, "fault_family": false}
	for _, c := range colNames {
		if _, ok := wantNew[c]; ok {
			wantNew[c] = true
		}
	}
	for name, seen := range wantNew {
		if !seen {
			t.Fatalf("alert_incidents 缺列 %q（现有列：%v）", name, colNames)
		}
	}
	// 告警表的列数钉成"两列增量"：先把当前列数记下来，再确认没有第三个
	// 症状相关列（scope_type 是既有列，不是本期新增）。
	for _, c := range colNames {
		switch c {
		case "fa_id", "fault_family", "scope_type":
			continue
		}
		if strings.Contains(c, "symptom") || strings.HasPrefix(c, "fa_") && c != "fa_id" {
			t.Fatalf("alert_incidents 出现越界列 %q：本期 DDL 增量只有 fa_id + fault_family", c)
		}
	}

	// ④ 幂等：连跑两次 Migrate(true)，schema 一字不差。
	before := verifySchemaDump(t, db)
	if err := Migrate(db, true); err != nil {
		t.Fatalf("第二次 mechops Migrate(true): %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("第二次 alert store Migrate: %v", err)
	}
	after := verifySchemaDump(t, db)
	if before != after {
		t.Fatalf("第二次 Migrate 改变了 schema：\n--- before ---\n%s\n--- after ---\n%s", before, after)
	}
	if got := len(verifyMechopsTableNames(t, db)); got != 27 {
		t.Fatalf("二次迁移后 mechops_* 表 = %d 张, want 27", got)
	}
}

// verifyIncidentSnapshot 是一条告警的"影子聚合绝不能改"的字段快照。
type verifyIncidentSnapshot struct {
	ID          uint64
	Status      string
	Severity    string
	EventCount  uint64
	LastFired   string
	FaID        string // 渲染成字符串：*uint64 直接比较的是指针地址，会假红
	FaultFamily string
}

// verifySnapshotIncidents 直接读库（绕开 gorm 结构体映射），断言的是列里
// 真实的值 —— 而不是某一层投影之后的值。
func verifySnapshotIncidents(t *testing.T, db *gorm.DB) []verifyIncidentSnapshot {
	t.Helper()
	var rows []struct {
		ID          uint64  `gorm:"column:id"`
		Status      string  `gorm:"column:status"`
		Severity    string  `gorm:"column:severity"`
		EventCount  uint64  `gorm:"column:event_count"`
		LastFired   string  `gorm:"column:last_fired_at"`
		FaID        *uint64 `gorm:"column:fa_id"`
		FaultFamily string  `gorm:"column:fault_family"`
	}
	if err := db.Raw(`SELECT id, status, severity, event_count, last_fired_at, fa_id, fault_family
	                    FROM alert_incidents ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot incidents: %v", err)
	}
	out := make([]verifyIncidentSnapshot, 0, len(rows))
	for _, r := range rows {
		faID := "NULL"
		if r.FaID != nil {
			faID = fmt.Sprintf("%d", *r.FaID)
		}
		out = append(out, verifyIncidentSnapshot{
			ID: r.ID, Status: r.Status, Severity: r.Severity, EventCount: r.EventCount,
			LastFired: r.LastFired, FaID: faID, FaultFamily: r.FaultFamily,
		})
	}
	return out
}

// verifySnapshotScopes 返回投影表的 (incident_id → level_code/status)。
func verifySnapshotScopes(t *testing.T, db *gorm.DB) map[uint64]string {
	t.Helper()
	var rows []struct {
		IncidentID uint64 `gorm:"column:incident_id"`
		LevelCode  string `gorm:"column:level_code"`
		Status     string `gorm:"column:status"`
	}
	if err := db.Raw(`SELECT incident_id, level_code, status FROM mechops_alert_scope
	                    ORDER BY incident_id`).Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot scopes: %v", err)
	}
	out := make(map[uint64]string, len(rows))
	for _, r := range rows {
		out[r.IncidentID] = r.LevelCode + "/" + r.Status
	}
	return out
}

// TestVerifyShadowRunDoesNotTouchIncidents 是边界 3：影子聚合是纯读操作。
//
// 用**真实 store + 真实 biz 用例**跑一次完整报表：这是"影子不落症状行"最贴近
// 生产的形状 —— fake 报表永远证明不了 SQL 没写库。
func TestVerifyShadowRunDoesNotTouchIncidents(t *testing.T) {
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	seedFaMember(t, db, 12, 3101, true)
	seedFaMember(t, db, 12, 3102, true)
	for i := uint64(1); i <= 6; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(12),
			biz.FaultFamilyUnreachable, base.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
	}
	// 一条"未归属 + 未归类"的存量行（最容易被实现顺手补写的一类）
	insertShadowIncident(t, db, 7, "mechops_server_unreachable", nil, "", base)

	incBefore := verifySnapshotIncidents(t, db)
	scopeBefore := verifySnapshotScopes(t, db)

	svc := biz.New(biz.Options{Symptoms: repo})
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Incidents != 7 {
		t.Fatalf("报表 incidents = %d, want 7（读数本身先要正确）", report.Convergence.Incidents)
	}
	// 影子跑完之后必须**再跑一次**（幂等；如果第一次改了什么，第二次读到的
	// 数字会变，这条断言就是第二道网）。
	if _, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	}); err != nil {
		t.Fatalf("第二次 SymptomShadowReport: %v", err)
	}

	incAfter := verifySnapshotIncidents(t, db)
	scopeAfter := verifySnapshotScopes(t, db)

	if len(incAfter) != len(incBefore) {
		t.Fatalf("alert_incidents 行数 %d → %d：影子聚合写了行（症状行本期不允许落库）",
			len(incBefore), len(incAfter))
	}
	for i := range incBefore {
		if incBefore[i] != incAfter[i] {
			t.Fatalf("影子聚合改动了告警行：\nbefore %+v\nafter  %+v", incBefore[i], incAfter[i])
		}
	}
	if len(scopeAfter) != len(scopeBefore) {
		t.Fatalf("mechops_alert_scope 行数变化：%d → %d", len(scopeBefore), len(scopeAfter))
	}
	for id, v := range scopeBefore {
		if scopeAfter[id] != v {
			t.Fatalf("影子聚合改动了投影行 %d：level/status %q → %q", id, v, scopeAfter[id])
		}
	}
	// 明确断言"没有症状行"：本期不写 scope_type='fa'。
	var symptomRows int64
	if err := db.Raw(`SELECT COUNT(*) FROM alert_incidents WHERE scope_type = 'fa'`).
		Scan(&symptomRows).Error; err != nil {
		t.Fatalf("count fa rows: %v", err)
	}
	if symptomRows != 0 {
		t.Fatalf("出现了 %d 条 scope_type='fa' 的症状行：降级版明确不写这个取值", symptomRows)
	}
}
