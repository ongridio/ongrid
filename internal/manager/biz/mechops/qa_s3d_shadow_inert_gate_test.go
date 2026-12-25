package mechops_test

// ---------------------------------------------------------------------------
// QA 独立门禁测试：**影子 2 周不改告警状态**（真库、真 SQL、真 store）
//
// 这条是派工单里最重要的一条，所以它必须由 QA 自己构造，且必须**反向确认
// 影子真的算了** —— 否则"告警表没变"可能只是"影子什么都没做"，那是一条空测试。
//
// 三条独立证据（本文件是第三道，前两道在 biz 单测与 store 单测里）：
//
//	类型层  AIEvalRepo 方法集里没有 incident 写方法（qa_s3d_diag_independent_test.go）
//	数据层  两表之间无外键、无触发器（下面 TestQAS3DAnomalySchemaHasNoLinkToAlerts）
//	门禁    **本文件**：跑 3 轮之后 alert_incidents **全列**快照逐行不变
//
// 与工程师的 ai_eval_shadow_inert_test.go 互不共享断言：这里的快照是**动态全列**
// （`SELECT *` 进 map，将来加一列自动进快照，不依赖谁记得改列清单），并且额外
// 断言「影子没有伪造症状行（scope_type='fa' 新增 0 行）」。
//
// 另有一条端到端的**误合并判据**：210 条同簇告警 + 210 条真实标注（105 true /
// 105 false，落在 T-21 的 mechops_alert_labels 表里）→ 必须算成冲突簇并判 fail。
// 这是 D-2 判据在**真 SQL**上的验证（不是纯函数上的）。
// ---------------------------------------------------------------------------

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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

// qaS3DQuietLogger 让 worker 的日志不进测试输出。
func qaS3DQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// qaS3DDB 建一个隔离内存库，带 mechops + alert 两套 schema。
func qaS3DDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("qa_s3d_%s_%d",
		strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()), time.Now().UnixNano())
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
		t.Fatalf("alert Migrate: %v", err)
	}
	return db
}

// qaS3DSnapshot 是告警侧的全部证据（动态全列 + 四条聚合读数）。
type qaS3DSnapshot struct {
	incidents   []map[string]any
	incidentCnt int64
	symptomCnt  int64
	eventCnt    int64
	scopeCnt    int64
	maxUpdated  string
	digest      string
}

// qaS3DScan 取快照。`SELECT *` 进 map：加列会自动进快照，不依赖谁记得改清单。
func qaS3DScan(t *testing.T, db *gorm.DB) qaS3DSnapshot {
	t.Helper()
	var snap qaS3DSnapshot
	if err := db.Raw(`SELECT * FROM alert_incidents ORDER BY id ASC`).Scan(&snap.incidents).Error; err != nil {
		t.Fatalf("snapshot alert_incidents: %v", err)
	}
	if err := db.Table("alert_incidents").Count(&snap.incidentCnt).Error; err != nil {
		t.Fatalf("count alert_incidents: %v", err)
	}
	if err := db.Table("alert_incidents").Where("scope_type = ?", biz.SymptomScopeTypeFA).
		Count(&snap.symptomCnt).Error; err != nil {
		t.Fatalf("count symptom rows: %v", err)
	}
	if err := db.Table("alert_events").Count(&snap.eventCnt).Error; err != nil {
		t.Fatalf("count alert_events: %v", err)
	}
	if err := db.Table("mechops_alert_scope").Count(&snap.scopeCnt).Error; err != nil {
		t.Fatalf("count mechops_alert_scope: %v", err)
	}
	var maxRow struct {
		Max *string `gorm:"column:max_updated"`
	}
	if err := db.Raw(`SELECT MAX(updated_at) AS max_updated FROM alert_incidents`).Scan(&maxRow).Error; err != nil {
		t.Fatalf("max(updated_at): %v", err)
	}
	if maxRow.Max != nil {
		snap.maxUpdated = *maxRow.Max
	}
	// 全文摘要：全列快照的机器可读读数（与逐行比较互为双保险）。
	b, err := json.Marshal(snap.incidents)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	sum := sha256.Sum256(b)
	snap.digest = hex.EncodeToString(sum[:16])
	return snap
}

func qaS3DAssertSame(t *testing.T, before, after qaS3DSnapshot) {
	t.Helper()
	if before.incidentCnt != after.incidentCnt || len(before.incidents) != len(after.incidents) {
		t.Fatalf("alert_incidents 行数变了：%d → %d（快照 %d → %d）",
			before.incidentCnt, after.incidentCnt, len(before.incidents), len(after.incidents))
	}
	for i := range before.incidents {
		if !reflect.DeepEqual(before.incidents[i], after.incidents[i]) {
			t.Fatalf("alert_incidents 第 %d 行（id=%v）被改了：\n before=%v\n after=%v",
				i, before.incidents[i]["id"], before.incidents[i], after.incidents[i])
		}
	}
	if before.digest != after.digest {
		t.Fatalf("全列摘要变了：%s → %s", before.digest, after.digest)
	}
	if before.maxUpdated != after.maxUpdated {
		t.Fatalf("MAX(updated_at) 变了：%q → %q", before.maxUpdated, after.maxUpdated)
	}
	if before.eventCnt != after.eventCnt {
		t.Fatalf("alert_events 行数变了：%d → %d", before.eventCnt, after.eventCnt)
	}
	if before.scopeCnt != after.scopeCnt {
		t.Fatalf("mechops_alert_scope 行数变了：%d → %d", before.scopeCnt, after.scopeCnt)
	}
	if before.symptomCnt != after.symptomCnt {
		t.Fatalf("症状行（scope_type='fa'）数变了：%d → %d —— 影子不产出症状行，也不收敛",
			before.symptomCnt, after.symptomCnt)
	}
}

// qaS3DSeedWindow 造 yesterday 的闭合窗口 + 210 条同簇告警 + 210 条标注。
//
// 210 而不是 6：误合并的证明门槛是「≥200 条**非 unknown** 标注」，用同一条夹具
// 同时验门禁与 D-2 判据，避免"门禁用 6 条、判据用另 200 条"这种两套数据。
func qaS3DSeedWindow(t *testing.T, db *gorm.DB) (dayStart, dayEnd time.Time) {
	t.Helper()
	now := time.Now()
	dayStart = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, -1)
	dayEnd = dayStart.AddDate(0, 0, 1)
	base := dayStart.Add(12 * time.Hour)
	faID := uint64(77)

	for i := 0; i < 210; i++ {
		id := uint64(5000 + i)
		firedAt := base.Add(time.Duration(i) * time.Second)
		labels := map[string]any{"resource_id": fmt.Sprintf("%d", 7000+i)}
		// 前两条是 P1（让 p1 段有东西可算），其余 P3。
		level := mechops.LevelP3
		if i < 2 {
			level = mechops.LevelP1
			labels["mechops_level"] = mechops.LevelP1
		}
		lb, _ := json.Marshal(labels)
		incident := &alertmodel.Incident{
			ID: id, Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Scope: "mechops", ScopeType: "resource", Severity: "critical",
			Status: alertmodel.StatusOpen, Title: "隧道A核心交换机失联",
			DedupeKey:  fmt.Sprintf("mechops:qa:%d", id),
			LabelsJSON: string(lb), EventCount: 1,
			FirstFiredAt: firedAt, LastFiredAt: firedAt,
			FaID: &faID, FaultFamily: biz.FaultFamilyUnreachable,
		}
		if err := db.Create(incident).Error; err != nil {
			t.Fatalf("insert incident %d: %v", id, err)
		}
		scope := &mechops.AlertScope{
			IncidentID: id, Dom: "dom:1", SectionCode: "S01", SiteCode: "SITE-1",
			PrimaryResourceID: 7000 + uint64(i), ResourceType: "switch",
			LevelCode: level, Priority: mechops.PriorityForLevel(level), Status: "open",
		}
		if err := db.Create(scope).Error; err != nil {
			t.Fatalf("insert scope %d: %v", id, err)
		}
		// 标注：前 105 条 is_true=true，后 105 条 is_true=false（同一簇内冲突）。
		isTrue := mechops.IsTrueTrue
		if i >= 105 {
			isTrue = mechops.IsTrueFalse
		}
		label := &mechops.AlertLabel{
			IncidentID: id, IsTrue: isTrue,
			RootCauseConfirmed: mechops.RootCauseConfirmed, Rework: mechops.ReworkNo,
			LabeledBy: 4242, LabeledAt: base.Add(time.Duration(i) * time.Second),
		}
		if err := db.Create(label).Error; err != nil {
			t.Fatalf("insert label %d: %v", id, err)
		}
	}
	return dayStart, dayEnd
}

// ---------------------------------------------------------------------------
// ① 门禁：跑 3 轮，告警表逐行逐列不变（且影子真的算了）
// ---------------------------------------------------------------------------

func TestQAS3DShadowNeverTouchesAlertState(t *testing.T) {
	db := qaS3DDB(t)
	dayStart, dayEnd := qaS3DSeedWindow(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{AIEval: repo, Labels: repo, Symptoms: repo, Log: qaS3DQuietLogger()})
	ctx := context.Background()
	now := time.Now()

	before := qaS3DScan(t, db)
	if before.incidentCnt != 210 {
		t.Fatalf("夹具应造出 210 条告警，实际 %d", before.incidentCnt)
	}
	if before.symptomCnt != 0 {
		t.Fatalf("夹具开始时不该有症状行，实际 %d", before.symptomCnt)
	}

	writes := 0
	for round := 0; round < 3; round++ {
		w, err := svc.MergeShadowOnce(ctx, now)
		if err != nil {
			t.Fatalf("第 %d 轮 MergeShadowOnce: %v", round+1, err)
		}
		writes += w.Written
		if w.Report == nil {
			t.Fatalf("第 %d 轮没有报表（无法证明它真的算了）", round+1)
		}
		// **反向确认**：影子真的算到了这 210 条，且把它们合成 1 簇。
		if w.Report.Counts.Incidents != 210 {
			t.Fatalf("第 %d 轮扫到 %d 条，want 210", round+1, w.Report.Counts.Incidents)
		}
		if w.Report.Counts.Clusters != 1 {
			t.Fatalf("第 %d 轮簇数 = %d，want 1（210 条同 FA 同窗同标题）",
				round+1, w.Report.Counts.Clusters)
		}
		if w.Report.P1.IncidentsWithP1 != 2 || w.Report.P1.P1Hidden != 0 {
			t.Fatalf("第 %d 轮 p1 段 = %+v，want 2 条 P1 / 漏报 0", round+1, w.Report.P1)
		}
		// 读路径也跑一遍（同一批数据的第二条入口）。
		if _, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true},
			biz.MergeShadowQuery{From: dayStart, To: dayEnd}); err != nil {
			t.Fatalf("第 %d 轮 MergeShadowReport: %v", round+1, err)
		}
	}

	// 影子真的写了行（首轮 1 行，后两轮幂等 0 行）。
	if writes != 1 {
		t.Fatalf("3 轮共写入 %d 行，want 1", writes)
	}
	var resultRows, evalRows int64
	if err := db.Table("mechops_anomaly_results").Count(&resultRows).Error; err != nil {
		t.Fatalf("count results: %v", err)
	}
	if resultRows != 1 {
		t.Fatalf("mechops_anomaly_results = %d 行，want 1", resultRows)
	}
	if err := db.Table("mechops_anomaly_results").
		Where("subject_type = ?", mechops.AnomalySubjectEval).Count(&evalRows).Error; err != nil {
		t.Fatalf("count eval rows: %v", err)
	}
	if evalRows != 0 {
		t.Fatalf("出现了 %d 行 subject_type='eval' —— 本期没有任何往 eval 写行的路径", evalRows)
	}

	// ---- 门禁断言：告警侧逐行逐列不变 ----
	after := qaS3DScan(t, db)
	qaS3DAssertSame(t, before, after)

	// 落库行自身的形状：只写 merge_day，verdict 与 score 自洽。
	var row mechops.AnomalyResult
	if err := db.Where("subject_type = ?", mechops.AnomalySubjectMergeDay).First(&row).Error; err != nil {
		t.Fatalf("读回 merge_day 行: %v", err)
	}
	if row.SubjectType != mechops.AnomalySubjectMergeDay {
		t.Fatalf("subject_type = %q", row.SubjectType)
	}
	if (row.Score == nil) != (row.Verdict == mechops.VerdictUnverified) {
		t.Fatalf("落库行 score==nil 与 unverified 不等价：score=%v verdict=%s", row.Score, row.Verdict)
	}
	// 210 → 1：压缩比 = (210-1)*1000/210 = 995‰ ≥ 500 → pass。
	if row.Verdict != mechops.VerdictPass {
		t.Fatalf("落库行 verdict = (%s, %s)，want pass（995‰）", row.Verdict, row.VerdictReason)
	}
	if row.Score == nil || *row.Score != 995 {
		t.Fatalf("落库行 score = %v，want 995", row.Score)
	}
	// payload 里必须带 counts（可复算的计数集，不是只有结论）。
	if !strings.Contains(row.PayloadJSON, `"clusters"`) || !strings.Contains(row.PayloadJSON, `"fa_attributed"`) {
		t.Fatalf("payload 里没有 counts 计数集：%s", row.PayloadJSON)
	}
	if !strings.Contains(row.PayloadJSON, `"verdict"`) {
		t.Fatalf("payload 里没有 verdict 段：%s", row.PayloadJSON)
	}
}

// ---------------------------------------------------------------------------
// ② 端到端误合并判据（真 SQL 上的 D-2）
// ---------------------------------------------------------------------------

// TestQAS3DMisMergeThroughRealLabels 用真实的 mechops_alert_labels 验 D-2：
//
//	210 条标注（105 true / 105 false）落在一个簇里 → conflicting=1/1 → 1000‰ → fail
//
// 同一批数据换一个**窗口**（标注不在窗口内）→ 0 条标注 → unverified，
// **不是 0%**（"没有标注"与"没有误合并"是两句话）。
func TestQAS3DMisMergeThroughRealLabels(t *testing.T) {
	db := qaS3DDB(t)
	dayStart, dayEnd := qaS3DSeedWindow(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{AIEval: repo, Labels: repo, Symptoms: repo, Log: qaS3DQuietLogger()})
	ctx := context.Background()

	report, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true},
		biz.MergeShadowQuery{From: dayStart, To: dayEnd})
	if err != nil {
		t.Fatalf("MergeShadowReport: %v", err)
	}
	m := report.MisMerge
	if m.LabeledIncidents != 210 {
		t.Fatalf("labeled_incidents = %d，want 210（标注在窗口内且都在簇里）", m.LabeledIncidents)
	}
	if m.LabeledClusters != 1 || m.Conflicting != 1 {
		t.Fatalf("labeled_clusters=%d conflicting=%d，want 1/1（同一簇里既有真故障也有误报）",
			m.LabeledClusters, m.Conflicting)
	}
	if m.RatioBP == nil || *m.RatioBP != 1000 {
		t.Fatalf("ratio_bp = %v，want 1000", m.RatioBP)
	}
	if m.Verdict != mechops.VerdictFail || m.VerdictReason != mechops.VerdictReasonMetricBelowTarget {
		t.Fatalf("verdict = (%s, %s)，want fail/metric_below_target", m.Verdict, m.VerdictReason)
	}
	if m.MinLabels != 200 || m.TargetBP != 50 {
		t.Fatalf("门槛 = min_labels %d / target_bp %d，want 200/50", m.MinLabels, m.TargetBP)
	}
	// compression 与 mis_merge 同现，且各有独立的 verdict（不能只看一个）。
	if report.Compression.Verdict != mechops.VerdictPass {
		t.Fatalf("compression.verdict = %s，want pass（995‰）", report.Compression.Verdict)
	}

	// 换一个没有标注的窗口（前一天）→ 标注数 0 → unverified，ratio 必须为 null。
	empty, err := svc.MergeShadowReport(ctx, biz.Scope{IsSuperuser: true},
		biz.MergeShadowQuery{From: dayStart.AddDate(0, 0, -1), To: dayStart})
	if err != nil {
		t.Fatalf("MergeShadowReport(空窗口): %v", err)
	}
	if empty.MisMerge.LabeledIncidents != 0 {
		t.Fatalf("空窗口的 labeled_incidents = %d，want 0", empty.MisMerge.LabeledIncidents)
	}
	if empty.MisMerge.Verdict != mechops.VerdictUnverified ||
		empty.MisMerge.VerdictReason != mechops.VerdictReasonInsufficientLabels {
		t.Fatalf("空窗口 mis_merge = (%s, %s)，want unverified/insufficient_labels",
			empty.MisMerge.Verdict, empty.MisMerge.VerdictReason)
	}
	if empty.MisMerge.RatioBP != nil {
		t.Fatalf("没有标注时 ratio_bp = %d，want null（0 会被读成「没有误合并」）", *empty.MisMerge.RatioBP)
	}
	// 空窗口的压缩比也是 unverified/no_samples（不是 0）。
	if empty.Compression.Verdict != mechops.VerdictUnverified ||
		empty.Compression.FaScopedBP != nil {
		t.Fatalf("空窗口 compression = (%s, %v)，want unverified/null",
			empty.Compression.Verdict, empty.Compression.FaScopedBP)
	}
}

// ---------------------------------------------------------------------------
// ③ 数据层：两张新表与告警表之间没有外键、没有触发器
// ---------------------------------------------------------------------------

func TestQAS3DAnomalySchemaHasNoLinkToAlerts(t *testing.T) {
	db := qaS3DDB(t)
	for _, table := range []string{"mechops_anomaly_models", "mechops_anomaly_results"} {
		type fkRow struct {
			Table string `gorm:"column:table"`
			From  string `gorm:"column:from"`
			To    string `gorm:"column:to"`
		}
		var fks []fkRow
		if err := db.Raw("PRAGMA foreign_key_list('" + table + "')").Scan(&fks).Error; err != nil {
			t.Fatalf("PRAGMA foreign_key_list(%s): %v", table, err)
		}
		if len(fks) != 0 {
			t.Fatalf("%s 有外键 %+v（项目惯例：全库无 FK）", table, fks)
		}
	}
	var triggers int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'`).
		Scan(&triggers).Error; err != nil {
		t.Fatalf("count triggers: %v", err)
	}
	if triggers != 0 {
		t.Fatalf("库里有 %d 个触发器 —— 那可能是隐形的写入路径", triggers)
	}
}

// ---------------------------------------------------------------------------
// ④ 影子只写 anomaly_* 表（一条都不许落到别处）
// ---------------------------------------------------------------------------

// TestQAS3DShadowWritesOnlyAnomalyTables 守「影子真的只写 anomaly_*」。
//
// 做法：跑一轮前后对**全库所有表**取行数指纹，只有 anomaly_results（+1 行）与
// 可能被 ON CONFLICT/自增影响的表允许变化 —— 其余一律不变。
func TestQAS3DShadowWritesOnlyAnomalyTables(t *testing.T) {
	db := qaS3DDB(t)
	_, dayEnd := qaS3DSeedWindow(t, db)
	repo := store.New(db)
	svc := biz.New(biz.Options{AIEval: repo, Labels: repo, Symptoms: repo, Log: qaS3DQuietLogger()})

	counts := func() map[string]int64 {
		var tables []string
		if err := db.Raw(`SELECT name FROM sqlite_master
			WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables).Error; err != nil {
			t.Fatalf("list tables: %v", err)
		}
		out := make(map[string]int64, len(tables))
		for _, tbl := range tables {
			var n int64
			if err := db.Table(tbl).Count(&n).Error; err != nil {
				t.Fatalf("count %s: %v", tbl, err)
			}
			out[tbl] = n
		}
		return out
	}

	before := counts()
	if _, err := svc.MergeShadowOnce(context.Background(), dayEnd); err != nil {
		t.Fatalf("MergeShadowOnce: %v", err)
	}
	after := counts()

	for tbl, n := range after {
		if n == before[tbl] {
			continue
		}
		if tbl != "mechops_anomaly_results" {
			t.Errorf("影子改动了 %s 的行数：%d → %d（影子只能写 anomaly_*）", tbl, before[tbl], n)
		}
	}
	if after["mechops_anomaly_results"] != before["mechops_anomaly_results"]+1 {
		t.Fatalf("mechops_anomaly_results 行数 %d → %d，want +1（影子必须真的写一行）",
			before["mechops_anomaly_results"], after["mechops_anomaly_results"])
	}
}
