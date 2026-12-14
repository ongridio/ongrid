package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// T-03 验收（store 侧）：影子扫描的口径。
//
//	① 派生表兜底：i.fa_id 为 NULL 但 fa_members 有归属 → 归到该 FA
//	② 半开区间：first_fired_at == to 不计入
//	③ fa_id 过滤正确
//	④ LIMIT 截断置 total > len(rows)（调用方据此透出 truncated）
//	⑤ 空表返回 0 行不报错
//	⑦ 存量补写：幂等、不覆盖非空、游标无重无漏

// insertShadowIncident 直接建一行 alert_incidents（绕开 UpsertIncidents：
// 这里要造的是"降级版上线前的存量行"，它们的 fa_id 就是 NULL）。
func insertShadowIncident(t *testing.T, db *gorm.DB, id uint64, rule string, faID *uint64, family string, firedAt time.Time) {
	t.Helper()
	row := &alertmodel.Incident{
		ID: id, Rule: rule, RuleName: rule, Scope: "mechops", ScopeType: "resource",
		Severity: "critical", Status: alertmodel.StatusOpen, Title: rule,
		DedupeKey: biz.DedupeKey(rule, id), LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, id),
		EventCount: 1, FirstFiredAt: firedAt, LastFiredAt: firedAt,
		FaID: faID, FaultFamily: family,
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert incident %d: %v", id, err)
	}
}

// insertShadowScope 建投影行（ScanShadow 的 section/dom/level/resource 都来自它）。
func insertShadowScope(t *testing.T, db *gorm.DB, incidentID, resourceID uint64, section, dom, level string) {
	t.Helper()
	row := &mechops.AlertScope{
		IncidentID: incidentID, Dom: dom, SectionCode: section, SiteCode: "SITE-1",
		PrimaryResourceID: resourceID, ResourceType: "network_device",
		LevelCode: level, Priority: mechops.PriorityForLevel(level), Status: "open",
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("insert scope %d: %v", incidentID, err)
	}
}

func ptrU64(v uint64) *uint64 { return &v }

// TestScanShadowFallsBackToMembership 覆盖 ①：存量行（fa_id NULL）靠派生表兜底。
func TestScanShadowFallsBackToMembership(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	seedFaMember(t, db, 12, 3101, true)
	// 存量行：fa_id 为 NULL，但设备 3101 是 12 号 FA 的成员
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", nil, "", base)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	// 已写入的新行：fa_id 有值
	insertShadowIncident(t, db, 2, "mechops_camera_offline", ptrU64(12), biz.FaultFamilyUnreachable, base)
	insertShadowScope(t, db, 2, 3101, "S01", "dom:1", "P2")
	// 查不到归属的行：fa_id NULL，设备不属于任何 FA
	insertShadowIncident(t, db, 3, "mechops_vms_comm_lost", nil, "", base)
	insertShadowScope(t, db, 3, 9999, "S01", "dom:1", "P2")

	rows, total, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: base.Add(-time.Hour), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(rows) != 3 || total != 3 {
		t.Fatalf("rows=%d total=%d, want 3/3", len(rows), total)
	}
	byID := map[uint64]biz.ShadowRow{}
	for _, r := range rows {
		byID[r.IncidentID] = r
	}
	if got := byID[1]; got.FaID != 12 || got.FaCode != "FA-12" {
		t.Fatalf("存量行 fa_id=%d fa_code=%q, want 12/FA-12（派生表兜底失效）", got.FaID, got.FaCode)
	}
	if got := byID[2]; got.FaID != 12 || got.FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("新行 fa_id=%d family=%q, want 12/unreachable", got.FaID, got.FaultFamily)
	}
	if got := byID[3]; got.FaID != 0 {
		t.Fatalf("无归属行 fa_id=%d, want 0（COALESCE 后无归属用 0 表达）", got.FaID)
	}
	// 排序必须是 first_fired_at, id 升序（截断时要可复现）
	for i := 1; i < len(rows); i++ {
		if rows[i-1].FirstFiredAt.After(rows[i].FirstFiredAt) {
			t.Fatal("ScanShadow 必须按 first_fired_at 升序返回")
		}
	}
}

// TestScanShadowHalfOpenWindow 覆盖 ②：右边界不计入。
func TestScanShadowHalfOpenWindow(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	from := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)

	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(5), biz.FaultFamilyUnreachable, from)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	// 恰好落在右边界：不属于 [from, to)
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", ptrU64(5), biz.FaultFamilyUnreachable, to)
	insertShadowScope(t, db, 2, 3101, "S01", "dom:1", "P2")
	// 恰好落在左边界：属于 [from, to)
	insertShadowIncident(t, db, 3, "mechops_server_unreachable", ptrU64(5), biz.FaultFamilyUnreachable, to.Add(-time.Second))
	insertShadowScope(t, db, 3, 3101, "S01", "dom:1", "P2")

	rows, _, err := repo.ScanShadow(ctx, biz.ShadowQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2（右边界必须排除，否则相邻窗口重复计数）", len(rows))
	}
	for _, r := range rows {
		if !r.FirstFiredAt.Before(to) {
			t.Fatalf("incident %d 落在右边界上却被计入：%s", r.IncidentID, r.FirstFiredAt)
		}
	}
}

// TestScanShadowFilters 覆盖 ③：fa_id / section_code / domains 过滤。
func TestScanShadowFilters(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	q := biz.ShadowQuery{From: at.Add(-time.Hour), To: at.Add(time.Hour)}

	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12), biz.FaultFamilyUnreachable, at)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", ptrU64(13), biz.FaultFamilyUnreachable, at)
	insertShadowScope(t, db, 2, 3200, "S02", "dom:2", "P2")
	insertShadowIncident(t, db, 3, "mechops_server_unreachable", nil, biz.FaultFamilyUnreachable, at)
	insertShadowScope(t, db, 3, 3300, "S01", "dom:1", "P2")

	byFa := q
	byFa.FaID = 12
	rows, _, err := repo.ScanShadow(ctx, byFa)
	if err != nil {
		t.Fatalf("ScanShadow(fa_id): %v", err)
	}
	if len(rows) != 1 || rows[0].IncidentID != 1 {
		t.Fatalf("fa_id=12 → %v, want [1]", incidentIDs(rows))
	}

	bySection := q
	bySection.SectionCode = "S01"
	rows, _, err = repo.ScanShadow(ctx, bySection)
	if err != nil {
		t.Fatalf("ScanShadow(section): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("section=S01 → %v, want 2 条", incidentIDs(rows))
	}

	byDom := q
	byDom.Domains = []string{"dom:2"}
	rows, _, err = repo.ScanShadow(ctx, byDom)
	if err != nil {
		t.Fatalf("ScanShadow(domains): %v", err)
	}
	if len(rows) != 1 || rows[0].IncidentID != 2 {
		t.Fatalf("dom:2 → %v, want [2]", incidentIDs(rows))
	}

	// fail-closed：dom 集合为空串时什么都看不见（与 NoiseRows 同口径）。
	failClosed := q
	failClosed.Domains = []string{""}
	rows, _, err = repo.ScanShadow(ctx, failClosed)
	if err != nil {
		t.Fatalf("ScanShadow(fail-closed): %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("fail-closed 应返回 0 行，got %v", incidentIDs(rows))
	}
}

func incidentIDs(rows []biz.ShadowRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.IncidentID)
	}
	return out
}

// TestScanShadowTruncates 覆盖 ④：LIMIT 用 limit+1 识别截断。
func TestScanShadowTruncates(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	for i := uint64(1); i <= 3; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(12), biz.FaultFamilyUnreachable,
			at.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
	}

	rows, total, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: at.Add(-time.Hour), To: at.Add(time.Hour), Limit: 2,
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2（Limit=2）", len(rows))
	}
	if total <= int64(len(rows)) {
		t.Fatalf("total=%d 必须 > len(rows)=%d，否则调用方无法区分「刚好 2 行」与「被截断」", total, len(rows))
	}
	// 截断按 first_fired_at 升序，保留最早的那两条。
	if rows[0].IncidentID != 1 || rows[1].IncidentID != 2 {
		t.Fatalf("截断保留 %v, want [1 2]", incidentIDs(rows))
	}

	// 刚好等于 limit 时 total == len(rows)，不能误报截断。
	rows, total, err = repo.ScanShadow(ctx, biz.ShadowQuery{
		From: at.Add(-time.Hour), To: at.Add(time.Hour), Limit: 3,
	})
	if err != nil {
		t.Fatalf("ScanShadow(=limit): %v", err)
	}
	if len(rows) != 3 || total != 3 {
		t.Fatalf("rows=%d total=%d, want 3/3（刚好 3 行不该算截断）", len(rows), total)
	}
}

// TestScanShadowWindowKeepsStoreTimeBasis 是 QA 报的时区基准缺陷的回归。
//
// 事实链：
//   - evaluator 用 `time.Now()` 写 first_fired_at（evaluator.go 的 EvaluateOnce），
//     是**进程本地时区**，不是 UTC；
//   - SQLite 把 time 存成带偏移的字符串（实测 `2026-12-12T12:48:00.4872585+08:00`），
//     列是 NUMERIC affinity，非数字文本按**字典序**比较；
//   - 于是"存储 +08:00、绑定参数 +00:00"两侧失配：同一份数据本地区间扫到行，
//     UTC 区间扫到 0 行。
//
// 用户可见的后果：影子报表窗口整体偏移 8 小时，影子期第一天的报表少最近 8 小时。
// 修法是让窗口沿用调用方基准（不是改写入侧 —— 那属 alert 域行为）。
//
// 用例用 FixedZone 而不是 time.Local：机器本身就是 UTC 时（CI 常见），
// "本地写入 + UTC 窗口"两侧恰好相等，对照就失去意义。FixedZone(+08:00) 显式给出
// 偏移，driver 按它格式化字符串，因此本用例在任何机器时区下都成立。
func TestScanShadowWindowKeepsStoreTimeBasis(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	cst := time.FixedZone("CST", 8*3600)
	// 与 evaluator 同构：写入时刻来自"当前时间的本地表示"。
	now := time.Now().In(cst)
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, now.Add(-time.Hour))
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")

	// 存储形态自证：偏移被原样落库（这条断了，下面的对照就没有意义）。
	var stored string
	if err := db.Raw("SELECT first_fired_at FROM alert_incidents WHERE id = 1").Scan(&stored).Error; err != nil {
		t.Fatalf("read raw first_fired_at: %v", err)
	}
	if !strings.HasSuffix(stored, "+08:00") {
		t.Fatalf("first_fired_at 落库形态 = %q, 期望带 +08:00 偏移（驱动按时间自带的时区格式化）", stored)
	}

	// ① 主断言：窗口与写入同基准 → 必须扫到。这是验收的那一条。
	rows, _, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: now.Add(-24 * time.Hour), To: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow(同基准): %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("同基准窗口扫到 %d 行, want 1（窗口基准必须与 first_fired_at 的写入基准一致）", len(rows))
	}

	// ② 对照组：同一批数据换成 UTC 写法 → 应扫不到，证明"强制 UTC"就是那个缺陷。
	// 若将来驱动改成入库前归一化（部分实现会），这条会变红 —— 那时应当删掉对照组
	// 并重估本缺陷，而不是反过来改主断言。
	rowsUTC, _, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: now.Add(-24 * time.Hour).UTC(), To: now.Add(time.Hour).UTC(),
	})
	if err != nil {
		t.Fatalf("ScanShadow(UTC 对照): %v", err)
	}
	if len(rowsUTC) != 0 {
		t.Fatalf("UTC 对照扫到 %d 行, want 0（驱动未归一化偏移；若已归一化请重估本用例）", len(rowsUTC))
	}
}

// TestScanShadowEmptyTable 覆盖 ⑤：空表不报错。
func TestScanShadowEmptyTable(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	rows, total, err := repo.ScanShadow(context.Background(), biz.ShadowQuery{
		From: time.Now().Add(-time.Hour), To: time.Now(),
	})
	if err != nil {
		t.Fatalf("空表不该报错: %v", err)
	}
	if len(rows) != 0 || total != 0 {
		t.Fatalf("rows=%d total=%d, want 0/0", len(rows), total)
	}
}

// TestBackfillIsIdempotentAndCursorSafe 覆盖 ⑦。
func TestBackfillIsIdempotentAndCursorSafe(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	seedFaMember(t, db, 12, 3101, true)
	seedFaMember(t, db, 12, 3200, true)

	// 4 条待补写的存量行（其中 2 条能归属），外加 1 条已有 fa_id 的行
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", nil, "", at)
	insertShadowScope(t, db, 1, 3101, "S01", "dom:1", "P2")
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", nil, "", at)
	insertShadowScope(t, db, 2, 3200, "S01", "dom:1", "P2")
	insertShadowIncident(t, db, 3, "mechops_server_unreachable", nil, "", at)
	insertShadowScope(t, db, 3, 9999, "S01", "dom:1", "P2")
	insertShadowIncident(t, db, 4, "mechops_server_unreachable", ptrU64(99), biz.FaultFamilyUnreachable, at)
	insertShadowScope(t, db, 4, 3101, "S01", "dom:1", "P2")

	rows, err := repo.ListFaIDMissing(ctx, 0, 500)
	if err != nil {
		t.Fatalf("ListFaIDMissing: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("待补写行 = %d, want 3（已有 fa_id 的行不该出现在待补写集合里）", len(rows))
	}
	// 游标无重无漏：从 0 开始按 id 递增
	for i := 1; i < len(rows); i++ {
		if rows[i].IncidentID <= rows[i-1].IncidentID {
			t.Fatalf("游标必须按 id 严格递增：%v", incidentIDs(rows))
		}
	}
	// 第二批：从最大 id 往后应该没有行了
	if next, err := repo.ListFaIDMissing(ctx, rows[len(rows)-1].IncidentID, 500); err != nil || len(next) != 0 {
		t.Fatalf("游标推进后不应再有行，got %v err=%v", incidentIDs(next), err)
	}

	n, err := repo.SetIncidentFaIDs(ctx, []biz.IncidentFaIDSet{
		{IncidentID: 1, FaID: 12},
		{IncidentID: 2, FaID: 12},
		{IncidentID: 4, FaID: 12}, // 已有 99，必须不被覆盖
	})
	if err != nil {
		t.Fatalf("SetIncidentFaIDs: %v", err)
	}
	if n != 2 {
		t.Fatalf("更新 %d 行, want 2（已有值的行不该被覆盖）", n)
	}
	if got, _ := readIncidentFa(t, db, biz.DedupeKey("mechops_server_unreachable", 4)); got == nil || *got != 99 {
		t.Fatalf("已有 fa_id 被覆盖成 %v, want 99", got)
	}

	// 幂等：第二次同一批写入命中 0 行（WHERE fa_id IS NULL）。
	n, err = repo.SetIncidentFaIDs(ctx, []biz.IncidentFaIDSet{{IncidentID: 1, FaID: 12}})
	if err != nil {
		t.Fatalf("第二次 SetIncidentFaIDs: %v", err)
	}
	if n != 0 {
		t.Fatalf("第二次更新 %d 行, want 0（幂等）", n)
	}
	// 补完之后 3 号仍然待补（它查不到归属，本来就该是 NULL）
	rows, err = repo.ListFaIDMissing(ctx, 0, 500)
	if err != nil {
		t.Fatalf("ListFaIDMissing #2: %v", err)
	}
	if len(rows) != 1 || rows[0].IncidentID != 3 {
		t.Fatalf("剩余待补写 = %v, want [3]", incidentIDs(rows))
	}
}

// TestScanShadowExcludesSymptomRows 是 T-18 正式版 M4 的正向断言：
// 症状行（scope_type='fa'）**不进影子扫描**。
//
// 后果说明（写在这里，因为它不报错、只是数字变小）：症状行进来之后分子分母同时
// +1 —— 24h 窗口内 incidents=1800、groups=187+300，overall_ratio 从 ~6.4 掉到
// ~3.7、meets_target=false。**上线当天验收指标自己判自己不达标**，而真相是把
// 聚合的产出数进了它的输入。
func TestScanShadowExcludesSymptomRows(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// 6 条设备级证据（同一 FA 同族）
	for i := uint64(1); i <= 6; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(12),
			biz.FaultFamilyUnreachable, at.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
	}
	// 1 条症状行：scope_type='fa'，fa_id 与族都有值（不排除的话它会被当一条"设备
	// 级告警"并进同一组，分子分母同时 +1）
	if err := db.Create(&alertmodel.Incident{
		ID: 900, Rule: biz.SymptomRuleKey, RuleName: biz.SymptomRuleName,
		Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Severity: "critical", Status: alertmodel.StatusOpen, Title: "symptom",
		DedupeKey:  biz.SymptomDedupeKey(12, biz.FaultFamilyUnreachable),
		LabelsJSON: `{"resource_id":"3101","mechops_level":"P2"}`, EventCount: 6,
		FirstFiredAt: at, LastFiredAt: at.Add(6 * time.Second),
		FaID: ptrU64(12), FaultFamily: biz.FaultFamilyUnreachable,
	}).Error; err != nil {
		t.Fatalf("insert symptom row: %v", err)
	}
	insertShadowScope(t, db, 900, 3101, "S01", "dom:1", "P2")

	rows, total, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: at.Add(-time.Hour), To: at.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	if len(rows) != 6 || total != 6 {
		t.Fatalf("rows=%d total=%d, want 6/6（症状行不得进影子扫描）", len(rows), total)
	}
	for _, r := range rows {
		if r.IncidentID == 900 {
			t.Fatal("症状行 900 出现在影子扫描结果里：分子分母会同时 +1，收敛比自己判自己不达标")
		}
	}
}
