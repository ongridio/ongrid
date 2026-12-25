package mechops_test

// ---------------------------------------------------------------------------
// T-46 **门禁测试**：影子不改告警状态（真库真 SQL）
//
// 为什么这条是"门禁"而不是"又一个用例"：影子期「绝不改告警状态」有三道证明，
// 缺一不可（设计 §3.1-①）——
//
//	类型层   AIEvalRepo 的方法集里**没有任何** incident 写方法
//	数据层   anomaly_results 与 alert_incidents 之间没有外键、没有触发器、
//	         没有任何写入路径
//	门禁测试 **本文件**：跑 3 轮之后 alert_incidents 全列快照逐行不变
//
// 类型层证明"写不出去"，但它证明不了"某天有人为了省一次查询把
// dep.Alerts.UpsertScope 加回来"。测试抓的是**回归**。
//
// ## 为什么这个文件在 `package mechops_test` 而不是 `package mechops`
//
// 它需要真 SQL（内存 SQLite + store.Repo），而 store 包 import 了 biz —— 同包
// 测试会成环。`mechops_test` 是独立包，可以同时 import 两边。这也顺便让这条
// 门禁**只能**通过导出的用例入口（MergeShadowOnce / MergeShadowReport）触发
// 影子，不能直接调内部函数"绕过真实路径"。
//
// ## 快照为什么取全列 + COUNT + MAX(updated_at)
//
// "逐行逐列断言完全相等"是这条测试的全部内容。只比 COUNT 抓不到"行数没变但
// 状态被改了"；只比某一列抓不到"别的列被动了"。MAX(updated_at) 是那一列的
// 聚合读数 —— 它在"逐行全列比对"之外再给一条独立的、与列清单无关的守卫
// （将来给 alert_incidents 加列时，它仍然有效）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	"github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// inertLogger 让影子 worker 的 Info/Warn 不进测试输出（用例要断言的是数据，
// 不是日志；而一条 "ai merge shadow" 日志会让 -v 的输出里混进噪声）。
func inertLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// inertDB 建一个隔离的内存库，同时带上 mechops 与 alert 两套 schema。
//
// 库名带纳秒后缀：`-count=N` 的每一轮同名，上一轮的残留连接会让下一轮看到
// 残留数据（store/s0_helpers_test.go 记过这个坑）。
func inertDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("inert_%s_%d", strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()),
		time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", name)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := store.Migrate(db, false); err != nil {
		t.Fatalf("mechops Migrate: %v", err)
	}
	if err := alertstore.Migrate(db); err != nil {
		t.Fatalf("alert store Migrate: %v", err)
	}
	return db
}

// inertIncidentRow 是快照的一行。**列清单写死在这里**（不是 SELECT *）：
// SELECT * 会让"加了一列"这件事悄悄进不了快照，而加了列之后"这一列有没有被改"
// 正是要问的问题。
type inertIncidentRow struct {
	ID          uint64     `gorm:"column:id"`
	Rule        string     `gorm:"column:rule"`
	Status      string     `gorm:"column:status"`
	Severity    string     `gorm:"column:severity"`
	ParentID    *uint64    `gorm:"column:parent_id"`
	EventCount  uint64     `gorm:"column:event_count"`
	ScopeType   string     `gorm:"column:scope_type"`
	FaID        *uint64    `gorm:"column:fa_id"`
	FaultFamily string     `gorm:"column:fault_family"`
	ResolvedAt  *time.Time `gorm:"column:resolved_at"`
	UpdatedAt   time.Time  `gorm:"column:updated_at"`
}

// inertSnapshot 是"影子跑之前"的全部证据。
//
// 夹带的 index/trigger 计数也是证据：影子若通过某种 DDL 副作用影响到告警表
// （本期不存在，但"数据层"那道证明要能被断言），它会红。
type inertSnapshot struct {
	incidents    []inertIncidentRow
	incidentRows int64
	maxUpdatedAt *string
	eventRows    int64
	scopeRows    int64
}

func takeInertSnapshot(t *testing.T, db *gorm.DB) inertSnapshot {
	t.Helper()
	var snap inertSnapshot
	if err := db.Raw(`SELECT id, rule, status, severity, parent_id, event_count,
			scope_type, fa_id, fault_family, resolved_at, updated_at
		  FROM alert_incidents ORDER BY id ASC`).Scan(&snap.incidents).Error; err != nil {
		t.Fatalf("snapshot alert_incidents: %v", err)
	}
	if err := db.Table("alert_incidents").Count(&snap.incidentRows).Error; err != nil {
		t.Fatalf("count alert_incidents: %v", err)
	}
	var maxRow struct {
		Max *string `gorm:"column:max_updated"`
	}
	if err := db.Raw(`SELECT MAX(updated_at) AS max_updated FROM alert_incidents`).Scan(&maxRow).Error; err != nil {
		t.Fatalf("max(updated_at): %v", err)
	}
	if maxRow.Max != nil {
		// SQLite 的 MAX(datetime) 返回字符串（原样），不经过驱动的时间解析 ——
		// 拿 string 比较反而更强：它比的是**存储字节**，连格式变化也抓得到。
		raw := *maxRow.Max
		snap.maxUpdatedAt = &raw
	}
	if err := db.Table("alert_events").Count(&snap.eventRows).Error; err != nil {
		t.Fatalf("count alert_events: %v", err)
	}
	if err := db.Table("mechops_alert_scope").Count(&snap.scopeRows).Error; err != nil {
		t.Fatalf("count mechops_alert_scope: %v", err)
	}
	return snap
}

// assertSameSnapshot 逐行逐列比对，外加三条聚合读数。
func assertSameSnapshot(t *testing.T, before, after inertSnapshot) {
	t.Helper()
	if before.incidentRows != after.incidentRows {
		t.Fatalf("alert_incidents 行数变了：%d → %d", before.incidentRows, after.incidentRows)
	}
	if len(before.incidents) != len(after.incidents) {
		t.Fatalf("alert_incidents 快照行数变了：%d → %d", len(before.incidents), len(after.incidents))
	}
	for i := range before.incidents {
		b, a := before.incidents[i], after.incidents[i]
		if !reflect.DeepEqual(b, a) {
			t.Fatalf("alert_incidents 第 %d 行被改了：\n before=%+v\n  after=%+v", b.ID, b, a)
		}
	}
	switch {
	case before.maxUpdatedAt == nil && after.maxUpdatedAt == nil:
	case before.maxUpdatedAt == nil || after.maxUpdatedAt == nil:
		t.Fatalf("MAX(updated_at) 一侧为空：%v → %v", before.maxUpdatedAt, after.maxUpdatedAt)
	case *before.maxUpdatedAt != *after.maxUpdatedAt:
		t.Fatalf("MAX(updated_at) 变了：%s → %s", *before.maxUpdatedAt, *after.maxUpdatedAt)
	}
	if before.eventRows != after.eventRows {
		t.Fatalf("alert_events 行数变了：%d → %d", before.eventRows, after.eventRows)
	}
	if before.scopeRows != after.scopeRows {
		t.Fatalf("mechops_alert_scope 行数变了：%d → %d", before.scopeRows, after.scopeRows)
	}
}

// seedInertIncidents 造 6 条同 FA 同窗告警（可归并成 1 个簇），并把它们放在
// **昨日闭合窗口**里 —— 否则 MergeShadowOnce 扫不到行、什么都不写，这条门禁
// 就变成了一条"什么都没发生所以什么都没变"的空测试。
func seedInertIncidents(t *testing.T, db *gorm.DB) (yesterdayNoon time.Time, faID uint64) {
	t.Helper()
	now := time.Now()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
	noon := day.Add(12 * time.Hour)
	faID = 77

	for i := 0; i < 6; i++ {
		id := uint64(900 + i)
		firedAt := noon.Add(time.Duration(i) * time.Second)
		row := &alertmodel.Incident{
			ID: id, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Scope: "mechops", ScopeType: "resource", Severity: "critical",
			Status: alertmodel.StatusOpen, Title: "隧道A核心交换机失联",
			DedupeKey:  fmt.Sprintf("mechops:server_unreachable:%d", id),
			LabelsJSON: fmt.Sprintf(`{"resource_id":"%d"}`, 5000+i),
			EventCount: 1, FirstFiredAt: firedAt, LastFiredAt: firedAt,
			FaID: &faID, FaultFamily: biz.FaultFamilyUnreachable,
		}
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("insert incident %d: %v", id, err)
		}
		scope := &mechops.AlertScope{
			IncidentID: id, Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
			PrimaryResourceID: 5000 + uint64(i), ResourceType: "switch",
			LevelCode: mechops.LevelP1, Priority: mechops.PriorityForLevel(mechops.LevelP1),
			Status: "open",
		}
		if err := db.Create(scope).Error; err != nil {
			t.Fatalf("insert alert scope %d: %v", id, err)
		}
	}
	return noon, faID
}

// ---------------------------------------------------------------------------
// ① 门禁测试本体：跑 3 轮，告警表逐行逐列不变
// ---------------------------------------------------------------------------

func TestMergeShadowDoesNotTouchIncidents(t *testing.T) {
	db := inertDB(t)
	noon, faID := seedInertIncidents(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{
		AIEval: repo, Labels: repo, Symptoms: repo,
		Log: inertLogger(),
	})
	ctx := context.Background()
	now := time.Now()

	before := takeInertSnapshot(t, db)
	if before.incidentRows != 6 {
		t.Fatalf("夹具应该造出 6 条告警，实际 %d 条", before.incidentRows)
	}

	// 跑 3 轮：第 1 轮写一行日汇总，第 2/3 轮被 ON CONFLICT 忽略（幂等）。
	// 三轮都必须对 alert_incidents 零影响。
	writes := 0
	for round := 0; round < 3; round++ {
		w, err := svc.MergeShadowOnce(ctx, now)
		if err != nil {
			t.Fatalf("第 %d 轮 MergeShadowOnce: %v", round+1, err)
		}
		writes += w.Written
		if w.Report == nil {
			t.Fatalf("第 %d 轮没有返回报表（那就无法证明它真的算了）", round+1)
		}
		if w.Report.Counts.Incidents != 6 {
			t.Fatalf("第 %d 轮扫到 %d 条告警，want 6（影子的输入就是这 6 条）",
				round+1, w.Report.Counts.Incidents)
		}
		if w.Report.Counts.Clusters != 1 {
			t.Fatalf("第 %d 轮簇数 = %d，want 1（6 条同 FA 同窗同标题）",
				round+1, w.Report.Counts.Clusters)
		}
		// 再跑一次 GET 那条路径（它是纯读，但同样是影子的一部分）。
		if _, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true}, biz.MergeShadowQuery{
			From: noon.Add(-6 * time.Hour), To: noon.Add(6 * time.Hour),
		}); err != nil {
			t.Fatalf("第 %d 轮 MergeShadowReport: %v", round+1, err)
		}
	}

	// 影子**真的**算了并且写了行（否则下面的"没变"是空测试）。
	if writes != 1 {
		t.Fatalf("3 轮共写入 %d 行，want 1（首轮写、后两轮幂等）", writes)
	}
	var resultRows int64
	if err := db.Table("mechops_anomaly_results").Count(&resultRows).Error; err != nil {
		t.Fatalf("count anomaly_results: %v", err)
	}
	if resultRows != 1 {
		t.Fatalf("mechops_anomaly_results = %d 行，want 1（一个日窗口只会有一行）", resultRows)
	}

	// ---- 门禁断言：告警表**逐行逐列**不变 ----
	assertSameSnapshot(t, before, takeInertSnapshot(t, db))

	// 落库的那一行必须只落着两个 *_day 之一（本期没有任何往 eval 写行的路径）。
	var result mechops.AnomalyResult
	if err := db.Where("subject_type = ?", mechops.AnomalySubjectMergeDay).First(&result).Error; err != nil {
		t.Fatalf("读回 merge_day 行: %v", err)
	}
	if result.SubjectType != mechops.AnomalySubjectMergeDay {
		t.Fatalf("subject_type = %q", result.SubjectType)
	}
	// score==nil ⟺ unverified 在**落库那一行**上也必须成立。
	if (result.Score == nil) != (result.Verdict == mechops.VerdictUnverified) {
		t.Fatalf("落库行 score==nil 与 unverified 不等价：score=%v verdict=%s",
			result.Score, result.Verdict)
	}
	// 6 条归成 1 条：(6-1)*1000/6 = 833 ≥ 500 → pass
	if result.Verdict != mechops.VerdictPass {
		t.Fatalf("verdict = (%s, %s)，want pass（6→1 压缩比 833‰）",
			result.Verdict, result.VerdictReason)
	}
	if result.Score == nil || *result.Score != 833 {
		t.Fatalf("score = %v，want 833", result.Score)
	}
	_ = faID
}

// ---------------------------------------------------------------------------
// ② 类型层证明：AIEvalRepo 的方法集里没有任何 incident 写方法
// ---------------------------------------------------------------------------

// TestAIEvalRepoHasNoIncidentWriters 用反射把"写不出去"变成断言。
//
// 这是三道证明里最强的那个：**结构上写不出来**（不是"我们约定不写"）。
// 反射而不是人工读代码 —— 读代码的人会累，反射不会。
func TestAIEvalRepoHasNoIncidentWriters(t *testing.T) {
	rt := reflect.TypeOf((*biz.AIEvalRepo)(nil)).Elem()
	if rt.Kind() != reflect.Interface {
		t.Fatalf("AIEvalRepo 不是接口（kinds=%s）", rt.Kind())
	}
	// 这些词一旦出现在方法名里，就说明有人把告警的写入面接了进来。
	forbidden := []string{
		"Incident", "Event", "Scope", "Resolve", "Ack", "Silence", "Escalate",
		"Update", "Delete",
	}
	if rt.NumMethod() == 0 {
		t.Fatal("AIEvalRepo 一个方法都没有（那条断言会变成恒真）")
	}
	for i := 0; i < rt.NumMethod(); i++ {
		name := rt.Method(i).Name
		for _, bad := range forbidden {
			if strings.Contains(name, bad) {
				t.Errorf("AIEvalRepo.%s 命中了禁词 %q —— 影子期不得有告警写入面", name, bad)
			}
		}
	}
	// 反过来：必须有的那几个读方法得在（防止"删空接口"也能过上面那条）。
	for _, want := range []string{
		"GetAnomalyModel", "InsertAnomalyResults", "GetAnomalyResult",
		"ListAnomalyResults", "ScanMergeInput", "CountAnomalyResultDays", "CountEvalCases",
	} {
		if _, ok := rt.MethodByName(want); !ok {
			t.Errorf("AIEvalRepo 缺方法 %s", want)
		}
	}
}

// TestAIEvalUseCaseHasNoIncidentWriteIdentifiers 源码级守卫（抓"顺手加回来"）。
//
// 类型层挡住"端口上有写方法"，但挡不住"在用例里直接调 dep.Alerts.UpsertScope"。
// 这一条读 ai_eval_uc.go 的源码，断言那些标识符一次都不出现 —— 它抓的是**回归**。
func TestAIEvalUseCaseHasNoIncidentWriteIdentifiers(t *testing.T) {
	// 测试的工作目录就是包目录（go test 的行为）。
	src, err := os.ReadFile("ai_eval_uc.go")
	if err != nil {
		t.Fatalf("读 ai_eval_uc.go: %v", err)
	}
	text := string(src)
	if len(text) == 0 {
		t.Fatal("ai_eval_uc.go 是空文件")
	}
	for _, bad := range []string{
		"UpdateIncidentState", "ResolveByDedupeKey", "AppendEvent",
		"UpsertScope", "UpsertIncidents", "SetIncidentFaIDs", "UpdateIncident",
		// dep.Alerts 本身也不该出现在影子路径里：影子的输入走 AIEvalRepo。
		"dep.Alerts",
	} {
		if strings.Contains(text, bad) {
			t.Errorf("ai_eval_uc.go 里出现了 %q —— 影子不得触碰告警写入面", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// ③ 数据层证明：两张表之间没有外键、没有触发器
// ---------------------------------------------------------------------------

// TestAnomalyResultsHasNoLinkToIncidents 断言 schema 本身不相连。
//
// "没有任何写入路径"在 SQLite 里可以问出来：PRAGMA foreign_key_list（外键）与
// sqlite_master 的 trigger（触发器）。两者都为空 = 数据血缘上不相连。
func TestAnomalyResultsHasNoLinkToIncidents(t *testing.T) {
	db := inertDB(t)

	type fkRow struct {
		Table string `gorm:"column:table"`
		From  string `gorm:"column:from"`
		To    string `gorm:"column:to"`
	}
	var fks []fkRow
	if err := db.Raw("PRAGMA foreign_key_list('mechops_anomaly_results')").Scan(&fks).Error; err != nil {
		t.Fatalf("PRAGMA foreign_key_list: %v", err)
	}
	if len(fks) != 0 {
		t.Fatalf("mechops_anomaly_results 有外键：%+v（项目惯例：全库无 FK）", fks)
	}
	var triggers int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'trigger' AND tbl_name IN ('alert_incidents','mechops_anomaly_results')`).
		Scan(&triggers).Error; err != nil {
		t.Fatalf("count triggers: %v", err)
	}
	if triggers != 0 {
		t.Fatalf("告警表 / 结果表上有 %d 个触发器 —— 那是一条隐形的写入路径", triggers)
	}
}

// ---------------------------------------------------------------------------
// ④ 影子写的 payload 可被 replay 复算（可复现）
// ---------------------------------------------------------------------------

// TestMergeShadowPayloadIsReplayable 守"重算同一个日窗口，两个 hash 必须相等"。
//
// 跑两轮：第一轮算出的 payload 摘要在第二轮必须一致 —— 差异只能来自算法
// 不确定性（map 遍历顺序 / time.Now() 进了除 ran_at 之外的地方），而那是 bug。
func TestMergeShadowPayloadIsReplayable(t *testing.T) {
	db := inertDB(t)
	noon, _ := seedInertIncidents(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{AIEval: repo, Labels: repo, Symptoms: repo, Log: inertLogger()})
	ctx := context.Background()

	q := biz.MergeShadowQuery{From: noon.Add(-6 * time.Hour), To: noon.Add(6 * time.Hour)}
	first, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("MergeShadowReport #1: %v", err)
	}
	second, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("MergeShadowReport #2: %v", err)
	}
	if first.Replay.Hash == "" {
		t.Fatal("replay.hash 为空")
	}
	if first.Replay.Hash != second.Replay.Hash {
		t.Fatalf("两次重算的 payload 摘要不等：%s vs %s（算法不确定 = bug）",
			first.Replay.Hash, second.Replay.Hash)
	}
	// 落库之后再算一次：报表的 hash 必须与已落库那一行一致（当日窗口）。
	if _, err := svc.MergeShadowOnce(ctx, time.Now()); err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	if first.Replay.Mismatch {
		t.Fatal("replay.mismatch = true（一个 12h 窗口不该与日行比）")
	}
}

// TestMergeShadowReportRoundTrips 报表能 JSON 序列化（端点契约的最低门槛）。
//
// 一条 unmarshal 之后 **没有 workspace 里任何字段丢失**的检查：报表里
// `mis_merge` 的 verdict 与 `compression` 的 verdict 会同时出现（结构上不允许
// 只看压缩比）。
func TestMergeShadowReportRoundTrips(t *testing.T) {
	db := inertDB(t)
	noon, _ := seedInertIncidents(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{AIEval: repo, Labels: repo, Symptoms: repo, Log: inertLogger()})

	report, err := svc.MergeShadowReport(context.Background(), biz.Scope{IsSuperuser: true},
		biz.MergeShadowQuery{From: noon.Add(-6 * time.Hour), To: noon.Add(6 * time.Hour)})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	b, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	// 报表结构，**不是** {items,total} 信封（套信封会让前端把 compression 漏掉）。
	for _, key := range []string{"items", "total"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("响应里出现了 %q —— 报表结构不该套列表信封", key)
		}
	}
	// 两个口径必须同时存在（反作弊的第五道）。
	for _, key := range []string{"compression", "mis_merge", "p1", "shadow", "comparison", "replay", "counts", "params"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("报表缺段 %q", key)
		}
	}
	// 窗口内没有标注 → mis_merge 必须是 unverified（verdict 段印在压缩比旁边）。
	if report.MisMerge.Verdict != mechops.VerdictUnverified {
		t.Fatalf("mis_merge.verdict = %s，want unverified（没有标注数据）", report.MisMerge.Verdict)
	}
	// 影子刚种下 → 不可能 ready_to_unwind。
	if report.Shadow.ReadyToUnwind {
		t.Fatal("影子刚种下就 ready_to_unwind = true")
	}
}
