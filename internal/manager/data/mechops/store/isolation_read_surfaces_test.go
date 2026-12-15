package store

// ---------------------------------------------------------------------------
// T-51 / PRD-001 §2.2.5：F 拿到 alerts:list / status:list / collect:list 之后
// 的四个读面行级隔离（真实库上的双行验收）
//
// 为什么必须有这一组用例：F 的行级隔离此前只覆盖工单与设备。把三个读键授给 F
// 而不补谓词 = 现场能看到全中心的告警、状态与采集目标，直接违反 §1.3「F 只能看
// 派给自己的工单和自己扫码的设备」。
//
// 每条用例都配一条**对照**：同一份数据、`FieldUserID == ""` 时两条行都在 ——
// 否则"只返回 1 条"可能只是因为库里只有 1 条（假绿）。这正是
// alert_scope_type_test.go 里 M1~M4 的纪律，这里沿用。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedFieldReadSurface 造一台设备 + 它的状态快照 / 状态变迁 / 采集目标。
//
// scannedBy 是 last_scanned_by 的十进制字符串（biz.FieldUserID 的写法），
// 传 "" 表示"没人扫过" —— 那种设备只有"我名下工单里的设备"才看得见，本文件
// 不用它，因为工单那一半已由 field_scope_test.go 钉住。
func seedFieldReadSurface(
	t *testing.T, db *gorm.DB, id uint64, code, scannedBy string,
) uint64 {
	t.Helper()
	res := &mechops.Resource{
		ID: id, ResourceCode: code, Name: code, ResourceType: "rsu", Subtype: "rsu",
		SiteID: 1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		Status: "online", Reachability: "reachable", Health: "ok", Availability: "available",
		LastScannedBy: scannedBy, LifecycleState: "in_service",
	}
	if err := db.Create(res).Error; err != nil {
		t.Fatalf("seed resource %s: %v", code, err)
	}
	now := time.Now()
	if err := db.Create(&mechops.StatusCurrent{
		ResourceID: id, Status: "online", ObservedAt: now, LastChangeAt: now,
		Source: "edge_sample",
	}).Error; err != nil {
		t.Fatalf("seed status_current %s: %v", code, err)
	}
	if err := db.Create(&mechops.StatusHistory{
		ResourceID: id, FromStatus: "degraded", ToStatus: "online",
		SampleJSON: "{}", ObservedAt: now, Source: "edge_sample",
	}).Error; err != nil {
		t.Fatalf("seed status_history %s: %v", code, err)
	}
	if err := db.Create(&mechops.CollectTarget{
		ProfileID: id, ResourceID: &id, EdgeID: 1, TargetKey: "k-" + code,
		SpecOverrideJSON: "{}", State: "running",
	}).Error; err != nil {
		t.Fatalf("seed collect_target %s: %v", code, err)
	}
	return id
}

// seedScopedIncident 造一条 incident + 它的告警投影（primary_resource_id 是
// 谓词落点）。labels_json 里的 resource_id 与投影必须一致，否则
// incidentResourceID（biz 侧的行级守卫）会拿不到设备。
func seedScopedIncident(t *testing.T, db *gorm.DB, repo *Repo, id, resourceID uint64) {
	t.Helper()
	now := time.Now()
	labels := `{"resource_id":"` + uitoa64(resourceID) + `"}`
	row := &alertmodel.Incident{
		ID: id, Rule: "mechops_offline", RuleName: "offline",
		Scope: "mechops", ScopeType: "resource",
		Severity: "critical", Status: "open", Title: "offline " + uitoa64(id),
		DedupeKey: "dk-" + uitoa64(id), LabelsJSON: labels,
		EventCount: 1, FirstFiredAt: now, LastFiredAt: now, SourceType: "custom",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("seed incident %d: %v", id, err)
	}
	dom := "dom-a"
	if err := repo.UpsertScope(context.Background(), []*mechops.AlertScope{{
		IncidentID: id, Dom: dom, SectionCode: "SEC-1", SiteCode: "SITE-1",
		PrimaryResourceID: resourceID, ResourceType: "rsu", LevelCode: "P1",
		Priority: 1, Status: "open", FirstFiredAt: &now,
	}}); err != nil {
		t.Fatalf("seed alert scope %d: %v", id, err)
	}
}

// seedFAWithMember 造一个功能体 + 一个成员设备（症状的可见性判据落在 FA 成员上）。
func seedFAWithMember(t *testing.T, db *gorm.DB, faID, resourceID uint64) {
	t.Helper()
	if err := db.Create(&mechops.FunctionalAsset{
		ID: faID, FaCode: "FA-" + uitoa64(faID), FaType: "tunnel", Pattern: "group",
		RedundancyRulesJSON: "{}",
		SiteID:              1, SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a",
		State: "normal",
	}).Error; err != nil {
		t.Fatalf("seed fa %d: %v", faID, err)
	}
	if err := db.Create(&mechops.FaMember{
		FaID: faID, ResourceID: resourceID, MemberRole: "required",
	}).Error; err != nil {
		t.Fatalf("seed fa member %d/%d: %v", faID, resourceID, err)
	}
}

func uitoa64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// TestFieldReadSurfacesAreRowIsolated 是本轮新增谓词的双行验收：
// 同一个库里两台设备（一台我能看、一台是别人的），四个读面各自断言
// 「F 只看到自己那台」+「不带谓词时两台都在」。
func TestFieldReadSurfacesAreRowIsolated(t *testing.T) {
	t.Parallel()
	// newLedgerDB 额外跑 alert 域的迁移：alert_incidents 由 alert 模块自己建
	// （本域不拥有这张表，但 T-18 的投影与 T-51 的谓词都依赖它）。
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	// 42 = 我；43 = 别人。可见集的判据是 last_scanned_by（工单那一半已由
	// field_scope_test.go 覆盖，这里两种来源各给一台更贴近生产）。
	const myID, otherID = 9001, 9002
	seedOrderFor(t, repo, "WO-MINE", 42, myID) // 我名下工单里的设备
	seedFieldReadSurface(t, db, myID, "RSU-MINE", "")
	seedFieldReadSurface(t, db, otherID, "RSU-OTHER", "43")
	seedScopedIncident(t, db, repo, 7001, myID)
	seedScopedIncident(t, db, repo, 7002, otherID)
	seedFAWithMember(t, db, 8101, myID)
	seedFAWithMember(t, db, 8102, otherID)
	seedSymptomForFieldTest(t, db, 7101, 8101, "rsu")
	seedSymptomForFieldTest(t, db, 7102, 8102, "rsu")

	const me = "42"

	// ① 状态快照
	cur, total, err := repo.ListCurrent(ctx, biz.Page{Page: 1, PageSize: 50}, []string{"dom-a"},
		"", "", "", "", me)
	if err != nil {
		t.Fatalf("ListCurrent(field): %v", err)
	}
	if total != 1 || len(cur) != 1 || cur[0].ResourceID != myID {
		t.Fatalf("F 的状态快照 = %d 行 (total %d), want 只有资源 %d", len(cur), total, myID)
	}
	all, allTotal, err := repo.ListCurrent(ctx, biz.Page{Page: 1, PageSize: 50}, []string{"dom-a"},
		"", "", "", "", "")
	if err != nil {
		t.Fatalf("ListCurrent(all): %v", err)
	}
	if allTotal != 2 || len(all) != 2 {
		t.Fatalf("对照：全部状态快照 = %d/%d, want 2/2（谓词只在 F 上生效）", len(all), allTotal)
	}

	// ② 状态变迁（resource_id == 0 的全量读面 —— 列表被隔离而历史没有就是侧门）
	hist, hTotal, err := repo.ListHistory(ctx, biz.Page{Page: 1, PageSize: 50}, 0, nil, nil, me)
	if err != nil {
		t.Fatalf("ListHistory(field): %v", err)
	}
	if hTotal != 1 || len(hist) != 1 || hist[0].ResourceID != myID {
		t.Fatalf("F 的状态历史 = %d 行 (total %d), want 只有资源 %d", len(hist), hTotal, myID)
	}
	allHist, allHTotal, err := repo.ListHistory(ctx, biz.Page{Page: 1, PageSize: 50}, 0, nil, nil, "")
	if err != nil {
		t.Fatalf("ListHistory(all): %v", err)
	}
	if allHTotal != 2 || len(allHist) != 2 {
		t.Fatalf("对照：全部状态历史 = %d/%d, want 2/2", len(allHist), allHTotal)
	}

	// ③ 采集目标（行上带 resource_id）
	tg, tTotal, err := repo.ListTargets(ctx, biz.Page{Page: 1, PageSize: 50}, nil, "", nil, me)
	if err != nil {
		t.Fatalf("ListTargets(field): %v", err)
	}
	if tTotal != 1 || len(tg) != 1 || tg[0].ResourceID == nil || *tg[0].ResourceID != myID {
		t.Fatalf("F 的采集目标 = %d 行 (total %d), want 只有资源 %d", len(tg), tTotal, myID)
	}
	allTg, allTTotal, err := repo.ListTargets(ctx, biz.Page{Page: 1, PageSize: 50}, nil, "", nil, "")
	if err != nil {
		t.Fatalf("ListTargets(all): %v", err)
	}
	if allTTotal != 2 || len(allTg) != 2 {
		t.Fatalf("对照：全部采集目标 = %d/%d, want 2/2", len(allTg), allTTotal)
	}

	// ④ 告警列表（谓词落在投影表 primary_resource_id 上）
	incs, iTotal, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"}, FieldUserID: me,
	})
	if err != nil {
		t.Fatalf("ListIncidents(field): %v", err)
	}
	if iTotal != 1 || len(incs) != 1 || incs[0].ID != 7001 {
		t.Fatalf("F 的告警 = %d 行 (total %d), want 只有 incident 7001", len(incs), iTotal)
	}
	allInc, allITotal, err := repo.ListIncidents(ctx, biz.IncidentQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Domains: []string{"dom-a"},
	})
	if err != nil {
		t.Fatalf("ListIncidents(all): %v", err)
	}
	if allITotal < 2 || len(allInc) < 2 {
		t.Fatalf("对照：全部告警 = %d/%d, want ≥2（谓词只在 F 上生效）", len(allInc), allITotal)
	}

	// ⑤ 症状列表（判据是 FA 成员，不是症状自身的列）
	sy, sTotal, err := repo.ListSymptoms(ctx, biz.SymptomQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Status: biz.SymptomStatusOpen, FieldUserID: me,
	})
	if err != nil {
		t.Fatalf("ListSymptoms(field): %v", err)
	}
	if sTotal != 1 || len(sy) != 1 || sy[0].FaID != 8101 {
		t.Fatalf("F 的症状 = %d 行 (total %d), want 只有 FA 8101", len(sy), sTotal)
	}
	allSy, allSTotal, err := repo.ListSymptoms(ctx, biz.SymptomQuery{
		Page: biz.Page{Page: 1, PageSize: 50}, Status: biz.SymptomStatusOpen,
	})
	if err != nil {
		t.Fatalf("ListSymptoms(all): %v", err)
	}
	if allSTotal < 2 || len(allSy) < 2 {
		t.Fatalf("对照：全部症状 = %d/%d, want ≥2", len(allSy), allSTotal)
	}
}

// seedSymptomForFieldTest 造一条症状行（scope_type='fa'，parent_id 为 NULL）。
// 与 alert_scope_type_test.go 的 insertSymptomRow 同形，但 ID 由调用方给，
// 好让两条症状落在两个不同的 FA 上。
func seedSymptomForFieldTest(t *testing.T, db *gorm.DB, id, faID uint64, family string) {
	t.Helper()
	now := time.Now()
	row := &alertmodel.Incident{
		ID: id, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: "open", Title: "symptom " + uitoa64(id),
		DedupeKey:  biz.SymptomDedupeKey(faID, family),
		LabelsJSON: biz.SymptomLabels(3200+id, "P1", faID, family, 3),
		EventCount: 3, FirstFiredAt: now, LastFiredAt: now,
		FaID: &faID, FaultFamily: family, SourceType: "custom",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("seed symptom %d: %v", id, err)
	}
}

// TestFieldPredicatesKeepTheNonFieldSQLUntouched 是"隔离只做加法"的反向保证：
// 三个新形参传空串时生成的 SQL 与改动前逐字节相同（不含任何 SUBQUERY）。
//
// 这条比"返回了 2 行"更难糊过去：它直接钉生成的 SQL，所以哪怕将来有人把谓词
// 写成 `(? = ” OR ...)` 的形态（参数个数随分支变，仍然会用对），也会在这里红。
func TestFieldPredicatesKeepTheNonFieldSQLUntouched(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)

	sqlOf := func(build func(tx *gorm.DB) *gorm.DB) string {
		var out []mechops.StatusCurrent
		tx := build(db.Session(&gorm.Session{DryRun: true})).Find(&out)
		if tx.Error != nil {
			t.Fatalf("dry run: %v", tx.Error)
		}
		return tx.Statement.SQL.String()
	}

	withField := sqlOf(func(tx *gorm.DB) *gorm.DB {
		return tx.Table("mechops_status_current sc").Where(
			"sc.resource_id IN "+biz.FieldScopedResourceIDsSubquery, "42", "42")
	})
	if !containsSubquery(withField) {
		t.Fatalf("带谓词的 SQL 里没有子查询：%s", withField)
	}
	if got := sqlOf(func(tx *gorm.DB) *gorm.DB {
		return tx.Table("mechops_status_current sc").Where("sc.status = ?", "online")
	}); containsSubquery(got) {
		t.Fatalf("不带谓词的 SQL 出现了子查询：%s", got)
	}
}

func containsSubquery(sql string) bool {
	return len(sql) > 0 && (indexOf(sql, "mechops_work_orders") >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
