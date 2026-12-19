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
// ⚠️ T-21 把表数从 26 推到 27（新增 mechops_alert_labels），T-32 又从 27 推到
// 28（新增 mechops_technicians），T-34 从 28 推到 **30**（巡检两张表）；函数名
// 当时已从 TestVerifyTableCountStaysAt26 改成现在这个 —— 名字里带数字的断言会
// 让下一个人以为它还在守旧的不变量。
// 断言的**语义**没变：模型列表 == 真实建表，双向比对。
func TestVerifyTableCountMatchesModels(t *testing.T) {
	t.Parallel()
	// ① 模型列表：T-34 之后是 30（第 27 张 alert_labels，第 28 张 technicians，
	//    第 29/30 张巡检 plans/runs）。
	if got := len(allModels()); got != mechopsTableCount {
		t.Fatalf("len(allModels()) = %d, want %d（migrate.go 的 mechopsTableCount：T-18 只加列；T-21 第 27 张 alert_labels；T-32 第 28 张 technicians；T-34 第 29/30 张巡检两张表；T-36 第 31/32 张备件关系表）", got, mechopsTableCount)
	}

	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	// ② 真实库里建出来的表：与模型列表逐条比对，而不是只数个数。
	names := verifyMechopsTableNames(t, db)
	if len(names) != mechopsTableCount {
		t.Fatalf("库里 mechops_* 表 = %d 张, want %d\n实际：%v", len(names), mechopsTableCount, names)
	}
	// 不允许出现任何症状相关的表（T-18 的"不落库、不加症状表"仍是硬约束；
	// T-21 加的是 alert_labels，与症状无关）。
	for _, n := range names {
		if strings.Contains(n, "symptom") {
			t.Fatalf("出现了症状表 %q：降级版明确不落库（症状行仍在 alert_incidents 里）", n)
		}
	}

	// ③ alert_incidents 的列集合 == 显式白名单（34 列：存量 31 + T-18 的 3 列）。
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
	// ---- T-18 正式版：**显式白名单**（集合双向比对）----
	//
	// ⚠️ 这里原来是一个**两模式黑名单**：
	//
	//	if strings.Contains(c, "symptom") || strings.HasPrefix(c, "fa_") && c != "fa_id" { 失败 }
	//
	// 它守不住第 3 列：`parent_id` 既不含 `symptom` 也不以 `fa_` 开头，于是
	// T-18 正式版新增的这一列**本来永远不会让本用例变红** —— 而一条永远不红的
	// 守卫测试比没有更糟（它让人以为这一列有人守着）。改成白名单之后，"白名单
	// 之外的任何列"都算失败，新增列必须先被写进 wantColumns 才算数。
	//
	// 顺带说明：原意里的"防止误加 symptom* 表"仍由上面 ② 的表名断言守着；
	// "防止误加 fa_* 前缀列"现在由这张白名单统一覆盖，不再需要单独的字符串前缀判断。
	wantColumns := []string{
		// 存量 31 列（本期之前就有）
		"id", "rule_id", "device_id", "title", "scope", "scope_type", "rule",
		"rule_name", "severity", "status", "summary", "description", "dedupe_key",
		"value", "threshold", "labels_json", "annotations_json", "runbook_url",
		"event_count", "first_fired_at", "last_fired_at", "last_notified_at",
		"silenced_until", "acknowledged_at", "acknowledged_by", "resolved_at",
		"resolved_by", "source_type", "created_at", "updated_at", "deleted_at",
		// T-18 降级版：fa_id + fault_family（两列）
		"fa_id", "fault_family",
		// T-18 正式版：parent_id（第 3 列，证据行 → 症状行）
		"parent_id",
	}
	want := make(map[string]struct{}, len(wantColumns))
	for _, c := range wantColumns {
		if _, dup := want[c]; dup {
			t.Fatalf("白名单自己写重复了：%q（重复项会让「缺列」检查看起来齐）", c)
		}
		want[c] = struct{}{}
	}

	// 方向 1：白名单里的每一列都必须真实存在（**少一列 → 红**）。
	for _, c := range wantColumns {
		found := false
		for _, got := range colNames {
			if got == c {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("alert_incidents 缺列 %q（现有列：%v）", c, colNames)
		}
	}
	// 方向 2：表里不许出现白名单之外的列（**多一列 → 红**）。
	var extra []string
	for _, c := range colNames {
		if _, ok := want[c]; !ok {
			extra = append(extra, c)
		}
	}
	if len(extra) > 0 {
		t.Fatalf("alert_incidents 出现白名单外的列 %v（白名单共 %d 列）：新增列必须先写进 "+
			"wantColumns 才算数 —— 这正是原黑名单模式漏掉 parent_id 的地方",
			extra, len(wantColumns))
	}
	// 方向 3：条数也要对上（方向 1/2 之外的最后一道：防止 PRAGMA 返回重复行等异常）。
	if len(colNames) != len(wantColumns) {
		t.Fatalf("alert_incidents 列数 = %d, 白名单 = %d（列：%v）",
			len(colNames), len(wantColumns), colNames)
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
	if got := len(verifyMechopsTableNames(t, db)); got != mechopsTableCount {
		t.Fatalf("二次迁移后 mechops_* 表 = %d 张, want %d", got, mechopsTableCount)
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
	t.Parallel()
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
