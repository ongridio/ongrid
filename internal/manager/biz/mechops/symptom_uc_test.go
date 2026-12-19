package mechops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// T-03 验收（biz 侧）：分组、收敛比、P1 标注、截断透传、not-wired。
//
//	① 6→1 算例：同一 FA 同一族 6 条落在同一 10 分钟窗 → groups==1、ratio==6、
//	   top_groups[0].incident_ids 长度 6
//	② 跨 FA 不合并：两条同族不同 FA → 2 组
//	③ 空 fa_id 逐条成组：3 条 NULL → 3 组且不进 fa_scoped
//	④ 空族逐条成组
//	⑤ 窗口语义：不对齐的时间落进同一个翻滚窗、跨窗就不合并；窗口参数校验
//	⑥ P1 标注：组内一条 P1 → has_p1 / p1.groups_with_p1 / deferred==false
//	⑦ 空表 → 0 条、ratio 0、无错误
//	⑧ truncated 透传
//
// ⑨（派生表兜底）由 store 侧的 TestScanShadowFallsBackToMembership 覆盖：
// 那是 SQL 的属性，fake 里造不出来。

type fakeSymptomRepo struct {
	SymptomRepo
	rows      []ShadowRow
	total     int64
	missing   []ShadowRow
	sets      []IncidentFaIDSet
	updated   int64
	scanErr   error
	backErr   error
	setErr    error
	lastQuery ShadowQuery
	scanCalls int
	// ---- T-18 正式版：正式口径（事实） ----
	convRows     []ConvergenceRow
	convErr      error
	convCalls    int
	lastConvQ    ConvergenceQuery
	openSymptoms int
	openErr      error
}

// ScanSymptomConvergence 返回"真的落库的症状与它们绑定的证据"。
//
// 刻意与 ScanShadow 的 rows 完全分开：正式口径与影子口径**互不为输入**，让
// 两条用例各自控制自己那份数据，才测得出"症状行不进影子分母"。
func (f *fakeSymptomRepo) ScanSymptomConvergence(_ context.Context, q ConvergenceQuery) ([]ConvergenceRow, error) {
	f.convCalls++
	f.lastConvQ = q
	if f.convErr != nil {
		return nil, f.convErr
	}
	return f.convRows, nil
}

func (f *fakeSymptomRepo) CountOpenSymptoms(_ context.Context) (int, error) {
	if f.openErr != nil {
		return 0, f.openErr
	}
	return f.openSymptoms, nil
}

func (f *fakeSymptomRepo) ScanShadow(_ context.Context, q ShadowQuery) ([]ShadowRow, int64, error) {
	f.lastQuery = q
	f.scanCalls++
	if f.scanErr != nil {
		return nil, 0, f.scanErr
	}
	total := f.total
	if total == 0 {
		total = int64(len(f.rows))
	}
	return f.rows, total, nil
}

func (f *fakeSymptomRepo) ListFaIDMissing(_ context.Context, afterID uint64, limit int) ([]ShadowRow, error) {
	if f.backErr != nil {
		return nil, f.backErr
	}
	out := make([]ShadowRow, 0, len(f.missing))
	for _, row := range f.missing {
		if row.IncidentID > afterID {
			out = append(out, row)
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeSymptomRepo) SetIncidentFaIDs(_ context.Context, sets []IncidentFaIDSet) (int64, error) {
	if f.setErr != nil {
		return 0, f.setErr
	}
	f.sets = append(f.sets, sets...)
	return f.updated, nil
}

func newShadowService(repo SymptomRepo) *Service {
	return New(Options{Symptoms: repo})
}

// shadowRow 造一条投影行。faID==0 表示无归属，family=="" 表示未归类。
func shadowRow(id, faID uint64, family string, at time.Time, level string) ShadowRow {
	return ShadowRow{
		IncidentID: id, FaID: faID, FaultFamily: family, FirstFiredAt: at,
		LevelCode: level, SectionCode: "S01", ResourceID: 3000 + id, FaCode: faCodeOf(faID),
	}
}

func faCodeOf(faID uint64) string {
	if faID == 0 {
		return ""
	}
	return "FA-" + uitoa64(faID)
}

var shadowBase = time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

func shadowQuery() ShadowQuery {
	return ShadowQuery{From: shadowBase, To: shadowBase.Add(time.Hour)}
}

// ---------------------------------------------------------------------------
// ① 6 → 1
// ---------------------------------------------------------------------------

func TestShadowReportSixToOne(t *testing.T) {
	rows := make([]ShadowRow, 0, 6)
	// 同一 FA、同一族、同一 10 分钟窗（08:00–08:10）内的 6 条异构设备告警：
	// 控制器 / RSU / 栏杆机 / 费显 / camera / 交换机 —— 这是 UAT-01 的算例。
	for i := uint64(1); i <= 6; i++ {
		rows = append(rows, shadowRow(9000+i, 12, FaultFamilyUnreachable,
			shadowBase.Add(time.Duration(i)*time.Minute), "P2"))
	}
	repo := &fakeSymptomRepo{rows: rows}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Window.ScannedGroups != 1 {
		t.Fatalf("groups = %d, want 1（6 条同 FA 同族同窗必须聚成 1 组）", report.Window.ScannedGroups)
	}
	if report.Convergence.Incidents != 6 || report.Convergence.Groups != 1 {
		t.Fatalf("incidents/groups = %d/%d, want 6/1", report.Convergence.Incidents, report.Convergence.Groups)
	}
	if report.Convergence.OverallRatio != 6 {
		t.Fatalf("overall_ratio = %v, want 6", report.Convergence.OverallRatio)
	}
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 6 {
		t.Fatalf("fa_scoped_ratio = %v, want 6", report.Convergence.FaScopedRatio)
	}
	if !report.Convergence.MeetsTarget {
		t.Fatal("6:1 应达到验收口径 5:1")
	}
	if len(report.TopGroups) != 1 {
		t.Fatalf("top_groups = %d, want 1", len(report.TopGroups))
	}
	top := report.TopGroups[0]
	if len(top.IncidentIDs) != 6 {
		t.Fatalf("top_groups[0].incident_ids 长度 = %d, want 6", len(top.IncidentIDs))
	}
	if top.FaID != 12 || top.FaultFamily != FaultFamilyUnreachable {
		t.Fatalf("top group = %+v, want fa 12 / unreachable", top)
	}
	if top.BucketStart != shadowBase {
		t.Fatalf("bucket_start = %s, want %s（翻滚窗起点）", top.BucketStart, shadowBase)
	}
	if report.Window.BucketSeconds != SymptomWindowSeconds {
		t.Fatalf("bucket_seconds = %d, want %d", report.Window.BucketSeconds, SymptomWindowSeconds)
	}
	// 三视图都要出，且 by_fa / by_family 各一行。
	if len(report.ByWindow) != 1 || len(report.ByFA) != 1 || len(report.ByFamily) != 1 {
		t.Fatalf("by_window/by_fa/by_family = %d/%d/%d, want 1/1/1",
			len(report.ByWindow), len(report.ByFA), len(report.ByFamily))
	}
	if report.ByFA[0].Ratio != 6 || report.ByFamily[0].FaCount != 1 {
		t.Fatalf("by_fa/by_family = %+v / %+v", report.ByFA[0], report.ByFamily[0])
	}
	if report.GoLive.Ready != true || report.GoLive.Reason == "" {
		t.Fatalf("go_live = %+v, want ready 且带理由", report.GoLive)
	}
}

// ---------------------------------------------------------------------------
// ② 跨 FA 不合并
// ---------------------------------------------------------------------------

func TestShadowReportDoesNotMergeAcrossFA(t *testing.T) {
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		shadowRow(1, 12, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"),
		shadowRow(2, 13, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 2 {
		t.Fatalf("groups = %d, want 2（不同 FA 即便同族同时也必须分开）", report.Convergence.Groups)
	}
	if len(report.ByFA) != 2 {
		t.Fatalf("by_fa = %d 行, want 2", len(report.ByFA))
	}
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 1 {
		t.Fatalf("fa_scoped_ratio = %v, want 1", report.Convergence.FaScopedRatio)
	}
}

// ---------------------------------------------------------------------------
// ③ 空 fa_id 逐条成组
// ---------------------------------------------------------------------------

func TestShadowReportPerRowGroupsForNullFa(t *testing.T) {
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		shadowRow(1, 0, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"),
		shadowRow(2, 0, FaultFamilyUnreachable, shadowBase.Add(2*time.Minute), "P2"),
		shadowRow(3, 0, FaultFamilyUnreachable, shadowBase.Add(3*time.Minute), "P1"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 3 {
		t.Fatalf("groups = %d, want 3（空 fa_id 逐条成组，互不合并）", report.Convergence.Groups)
	}
	if report.Convergence.FaAttributed != 0 || report.Convergence.FaUnattributed != 3 {
		t.Fatalf("attributed/unattributed = %d/%d, want 0/3",
			report.Convergence.FaAttributed, report.Convergence.FaUnattributed)
	}
	if report.Convergence.FaIDNullRatio != 1 {
		t.Fatalf("fa_id_null_ratio = %v, want 1", report.Convergence.FaIDNullRatio)
	}
	// 全未归属时 fa_scoped 必须是 null 而不是 0：0 会被读成"一条都没并"。
	if report.Convergence.FaScopedRatio != nil {
		t.Fatalf("fa_scoped_ratio = %v, want null（没有可归因样本）", *report.Convergence.FaScopedRatio)
	}
	if report.Unassigned.Incidents != 3 || report.Unassigned.FaIDNullIncidents != 3 {
		t.Fatalf("unassigned = %+v, want incidents/fa_null = 3/3", report.Unassigned)
	}
	// 未归属的组即便含 P1 也不该被算成"症状能收敛"。
	if report.P1.GroupsWithP1 != 0 {
		t.Fatalf("p1.groups_with_p1 = %d, want 0（未归属组不进 P1 组统计）", report.P1.GroupsWithP1)
	}
	if report.GoLive.Ready {
		t.Fatal("没有可归因样本时 go_live 不能是 ready")
	}
	// 三视图里不该出现无归属的组
	if len(report.ByFA) != 0 || len(report.ByFamily) != 0 {
		t.Fatalf("by_fa/by_family = %d/%d, want 0/0", len(report.ByFA), len(report.ByFamily))
	}
}

// ---------------------------------------------------------------------------
// ④ 空 fault_family 逐条成组
// ---------------------------------------------------------------------------

func TestShadowReportPerRowGroupsForEmptyFamily(t *testing.T) {
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		// 有归属但族未归类（只可能来自降级版上线前的存量行）
		shadowRow(1, 12, "", shadowBase.Add(time.Minute), "P2"),
		shadowRow(2, 12, "", shadowBase.Add(2*time.Minute), "P2"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 2 {
		t.Fatalf("groups = %d, want 2（空族逐条成组：把「不知道」当「一样」就是虚构收敛）", report.Convergence.Groups)
	}
	if report.Unassigned.UnclassifiedIncidents != 2 {
		t.Fatalf("unclassified_incidents = %d, want 2", report.Unassigned.UnclassifiedIncidents)
	}
	// fa_id 有值 → 计入 fa_attributed，但不进 fa_scoped（族未知，无从判定是否同族）
	if report.Convergence.FaAttributed != 2 {
		t.Fatalf("fa_attributed = %d, want 2", report.Convergence.FaAttributed)
	}
	if report.Convergence.FaScopedRatio != nil {
		t.Fatalf("fa_scoped_ratio = %v, want null", *report.Convergence.FaScopedRatio)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 窗口语义
// ---------------------------------------------------------------------------

func TestShadowReportBucketsRollingWindow(t *testing.T) {
	// 08:09:59 与 08:10:00 分属相邻两个翻滚窗；08:00:01 与 08:09:59 同窗。
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		shadowRow(1, 12, FaultFamilyUnreachable, shadowBase.Add(time.Second), "P2"),
		shadowRow(2, 12, FaultFamilyUnreachable, shadowBase.Add(9*time.Minute+59*time.Second), "P2"),
		shadowRow(3, 12, FaultFamilyUnreachable, shadowBase.Add(10*time.Minute), "P2"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 2 {
		t.Fatalf("groups = %d, want 2（08:09:59 与 08:10:00 不在同一窗）", report.Convergence.Groups)
	}
	if len(report.ByWindow) != 2 {
		t.Fatalf("by_window = %d 行, want 2", len(report.ByWindow))
	}
	if report.ByWindow[0].BucketStart != shadowBase {
		t.Fatalf("第一个窗起点 = %s, want %s（by_window 必须按时间升序）",
			report.ByWindow[0].BucketStart, shadowBase)
	}
	if report.ByWindow[0].Incidents != 2 || report.ByWindow[1].Incidents != 1 {
		t.Fatalf("窗内条数 = %d/%d, want 2/1", report.ByWindow[0].Incidents, report.ByWindow[1].Incidents)
	}
}

func TestShadowReportValidatesWindow(t *testing.T) {
	repo := &fakeSymptomRepo{}
	svc := newShadowService(repo)
	// to <= from
	if _, err := svc.SymptomShadowReport(context.Background(), Scope{IsSuperuser: true},
		ShadowQuery{From: shadowBase, To: shadowBase}); err == nil {
		t.Fatal("to == from 必须报错")
	}
	// 超过 7 天
	if _, err := svc.SymptomShadowReport(context.Background(), Scope{IsSuperuser: true},
		ShadowQuery{From: shadowBase, To: shadowBase.Add(ShadowMaxWindow + time.Minute)}); err == nil {
		t.Fatal("窗口 > 7 天必须报错")
	}
	if repo.scanCalls != 0 {
		t.Fatalf("参数非法时不该发起扫描，got %d 次", repo.scanCalls)
	}
	// 默认窗口 24h：不传 from/to 时按 now-24h 到下推。
	if _, err := svc.SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, ShadowQuery{}); err != nil {
		t.Fatalf("默认窗口不该报错: %v", err)
	}
	if got := repo.lastQuery.To.Sub(repo.lastQuery.From); got != ShadowDefaultWindow {
		t.Fatalf("默认窗口 = %s, want %s", got, ShadowDefaultWindow)
	}
	if repo.lastQuery.Limit != ShadowScanLimit {
		t.Fatalf("扫描上限 = %d, want %d", repo.lastQuery.Limit, ShadowScanLimit)
	}
}

// ---------------------------------------------------------------------------
// ⑥ P1 标注
// ---------------------------------------------------------------------------

func TestShadowReportMarksP1WithoutDeferral(t *testing.T) {
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		shadowRow(1, 12, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"),
		shadowRow(2, 12, FaultFamilyUnreachable, shadowBase.Add(2*time.Minute), "P1"),
		shadowRow(3, 12, FaultFamilyUnreachable, shadowBase.Add(3*time.Minute), "P3"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if !report.TopGroups[0].HasP1 {
		t.Fatal("组内有一条 P1，has_p1 必须为 true")
	}
	if report.TopGroups[0].LevelMax != "P1" {
		t.Fatalf("level_max = %q, want P1", report.TopGroups[0].LevelMax)
	}
	if report.P1.GroupsWithP1 != 1 {
		t.Fatalf("p1.groups_with_p1 = %d, want 1", report.P1.GroupsWithP1)
	}
	if report.P1.IncidentsWithP1 != 1 {
		t.Fatalf("p1.incidents_with_p1 = %d, want 1", report.P1.IncidentsWithP1)
	}
	if report.P1.Deferred {
		t.Fatal("影子期不做延迟：deferred 必须是 false（没有症状行可延）")
	}
	if report.P1.FormalBehavior == "" {
		t.Fatal("p1.formal_behavior 必须声明正式版行为，否则影子数字会被当成最终值")
	}
	if report.ByWindow[0].P1Groups != 1 {
		t.Fatalf("by_window[0].p1_groups = %d, want 1", report.ByWindow[0].P1Groups)
	}
}

// TestShadowReportLevelFallsBackToLabels 是 R-10 的回归：未被投影到
// mechops_alert_scope 的 incident 没有 level_code，要从 labels_json 兜底解析；
// 解析不出就计 level_unknown 且**不**判 P1（不猜）。
func TestShadowReportLevelFallsBackToLabels(t *testing.T) {
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		{IncidentID: 1, FaID: 12, FaultFamily: FaultFamilyUnreachable, FirstFiredAt: shadowBase.Add(time.Minute),
			LevelCode: "", LabelsJSON: `{"mechops_level":"P1"}`},
		{IncidentID: 2, FaID: 12, FaultFamily: FaultFamilyUnreachable, FirstFiredAt: shadowBase.Add(2 * time.Minute),
			LevelCode: "", LabelsJSON: `{"mechops_level":"nonsense"}`},
		{IncidentID: 3, FaID: 12, FaultFamily: FaultFamilyUnreachable, FirstFiredAt: shadowBase.Add(3 * time.Minute),
			LevelCode: "", LabelsJSON: ""},
	}}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.P1.LevelUnknown != 2 {
		t.Fatalf("level_unknown = %d, want 2", report.P1.LevelUnknown)
	}
	if report.P1.IncidentsWithP1 != 1 {
		t.Fatalf("incidents_with_p1 = %d, want 1（兜底解析出的那条）", report.P1.IncidentsWithP1)
	}
	if report.TopGroups[0].LevelMax != "P1" {
		t.Fatalf("level_max = %q, want P1", report.TopGroups[0].LevelMax)
	}
}

// TestShadowReportKeepsWindowTimeBasis 是 QA 时区缺陷在 biz 层的回归：
// 窗口与分桶的基准必须与 `first_fired_at` 的写入基准一致（进程本地时区），
// 不许被归一化成 UTC。
//
// 这里用 FixedZone 而不是 time.Local，用例才不受跑测试的机器时区影响；断言的是
// "偏移被原样传递与回显"，不是"某个具体偏移值"。
func TestShadowReportKeepsWindowTimeBasis(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	from := time.Date(2026, 12, 12, 0, 0, 0, 0, cst)
	repo := &fakeSymptomRepo{rows: []ShadowRow{
		shadowRow(1, 12, FaultFamilyUnreachable, from.Add(3*time.Minute), "P2"),
	}}
	report, err := newShadowService(repo).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true},
		ShadowQuery{From: from, To: from.Add(time.Hour)})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	// ① 端口收到的窗口就是调用方给的那个基准（没有被 .UTC() 洗一遍）。
	if !repo.lastQuery.From.Equal(from) {
		t.Fatalf("下推到 store 的 from = %s, want %s（瞬时）", repo.lastQuery.From, from)
	}
	if _, offset := repo.lastQuery.From.Zone(); offset != 8*3600 {
		t.Fatalf("下推窗口的偏移 = %d 秒, want 28800（不许归一化成 UTC）", offset)
	}
	// ② 回显的窗口同基准。
	if got := report.Window.From.Format(time.RFC3339); got != "2026-12-12T00:00:00+08:00" {
		t.Fatalf("window.from = %s, want 2026-12-12T00:00:00+08:00", got)
	}
	// ③ 分桶标签同基准（对齐是纪元整除，与时区无关；标签必须跟着窗口走，
	// 否则报表上同一个瞬时出现两种写法，读的人会以为算错了）。
	bucket := report.TopGroups[0].BucketStart
	if _, offset := bucket.Zone(); offset != 8*3600 {
		t.Fatalf("bucket_start 偏移 = %d 秒, want 28800（标签必须跟随窗口基准）", offset)
	}
	if !bucket.Equal(from) {
		t.Fatalf("bucket_start = %s, want %s（瞬时必须已对齐到窗起点）", bucket, from)
	}
	// ④ 不传窗口时用本地 now：默认窗口 24h 且基准是 time.Local（与 evaluator 的
	// time.Now() 同基准，这是本次缺陷的根因所在）。
	repo2 := &fakeSymptomRepo{}
	if _, err := newShadowService(repo2).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, ShadowQuery{}); err != nil {
		t.Fatalf("默认窗口: %v", err)
	}
	if repo2.lastQuery.To.Location() != time.Local {
		t.Fatalf("默认 to 的基准 = %s, want time.Local（与 evaluator 的 time.Now() 同基准）",
			repo2.lastQuery.To.Location())
	}
	if got := repo2.lastQuery.To.Sub(repo2.lastQuery.From); got != ShadowDefaultWindow {
		t.Fatalf("默认窗口跨度 = %s, want %s", got, ShadowDefaultWindow)
	}
}

// ---------------------------------------------------------------------------
// ⑦ 空表
// ---------------------------------------------------------------------------

func TestShadowReportEmptyWindow(t *testing.T) {
	repo := &fakeSymptomRepo{}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("空表不该报错: %v", err)
	}
	if report.Convergence.Incidents != 0 || report.Convergence.Groups != 0 {
		t.Fatalf("incidents/groups = %d/%d, want 0/0", report.Convergence.Incidents, report.Convergence.Groups)
	}
	if report.Convergence.OverallRatio != 0 {
		t.Fatalf("overall_ratio = %v, want 0", report.Convergence.OverallRatio)
	}
	if report.Convergence.FaScopedRatio != nil {
		t.Fatalf("fa_scoped_ratio = %v, want null", *report.Convergence.FaScopedRatio)
	}
	// 数组必须是 []（不是 null）：前端拿 null 会崩，且 200 是验收要求。
	for name, l := range map[string]int{
		"by_window": len(report.ByWindow), "by_fa": len(report.ByFA),
		"by_family": len(report.ByFamily), "top_groups": len(report.TopGroups),
	} {
		if l != 0 {
			t.Fatalf("%s = %d 行, want 0", name, l)
		}
	}
	if report.Notes == nil || len(report.Notes) == 0 {
		t.Fatal("notes 必须声明口径（导出成 CSV 后它是唯一还在的东西）")
	}
	if report.GoLive.Ready {
		t.Fatal("空窗口不该 go_live ready")
	}
}

// ---------------------------------------------------------------------------
// ⑧ truncated 透传
// ---------------------------------------------------------------------------

func TestShadowReportPassesThroughTruncated(t *testing.T) {
	repo := &fakeSymptomRepo{
		rows:  []ShadowRow{shadowRow(1, 12, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2")},
		total: ShadowScanLimit + 1,
	}
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if !report.Truncated || !report.Window.Truncated {
		t.Fatal("被截断必须透传到 report.truncated 与 window.truncated（截断后的比率有偏）")
	}
	if report.GoLive.Ready {
		t.Fatal("被截断时不该 go_live ready")
	}
}

// TestShadowReportTruncatedReasonUsesEffectiveLimit 钉住"消息里的数字必须是
// 真正生效的那个 limit"：调用方可以显式传比 ShadowScanLimit 更小的 Limit
// （它只是**上限**，不是定值），这时截断理由必须写 100，不能写死成常量 50000。
//
// 这条断言很小，但它守的是排查体验：一条写着"上限 50000 行"的消息会让人去翻
// ShadowScanLimit、去算窗口和数据量，而真实上限是 100 —— 更糟的是他会相信这句
// 话，因为错误消息通常是可信的。
func TestShadowReportTruncatedReasonUsesEffectiveLimit(t *testing.T) {
	const limit = 100
	repo := &fakeSymptomRepo{
		rows: []ShadowRow{shadowRow(1, 12, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2")},
		// 比 rows 多一条 → 截断。这是 store 侧 `LIMIT limit+1` 在 fake 里的等价物。
		total: limit + 1,
	}
	q := shadowQuery()
	q.Limit = limit
	report, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if !report.Truncated {
		t.Fatal("total > len(rows) 必须判截断")
	}
	// 钳制不能把显式的小 limit 顶回 ShadowScanLimit（它只是上限）。
	if repo.lastQuery.Limit != limit {
		t.Fatalf("下发给 store 的扫描上限 = %d, want %d（ShadowScanLimit 只是上限，更小的显式值要原样透传）",
			repo.lastQuery.Limit, limit)
	}
	if report.Window.Limit != limit {
		t.Fatalf("window.limit = %d, want %d", report.Window.Limit, limit)
	}
	if !strings.Contains(report.GoLive.Reason, uitoa64(limit)) {
		t.Fatalf("截断理由没报出生效上限 %d：%q", limit, report.GoLive.Reason)
	}
	if strings.Contains(report.GoLive.Reason, uitoa64(ShadowScanLimit)) {
		t.Fatalf("截断理由里出现了常量 %d（生效上限是 %d，写常量会让人按错误的上限去查数据）：%q",
			ShadowScanLimit, limit, report.GoLive.Reason)
	}
}

// ---------------------------------------------------------------------------
// not-wired / 扫描错误 / 报告条数上限
// ---------------------------------------------------------------------------

func TestShadowReportNotWiredWhenRepoMissing(t *testing.T) {
	svc := New(Options{})
	_, err := svc.SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if !isNotWired(err) {
		t.Fatalf("err = %v, want not-wired（返回空报表会看起来像「一切安静」）", err)
	}
	if _, err := svc.BackfillFaIDOnce(context.Background()); !isNotWired(err) {
		t.Fatalf("BackfillFaIDOnce err = %v, want not-wired", err)
	}
	if err := svc.RunSymptomShadowLoop(context.Background()); !isNotWired(err) {
		t.Fatalf("RunSymptomShadowLoop err = %v, want not-wired（不能空转）", err)
	}
}

func TestShadowReportPropagatesScanError(t *testing.T) {
	repo := &fakeSymptomRepo{scanErr: errors.New("db down")}
	if _, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{IsSuperuser: true}, shadowQuery()); err == nil {
		t.Fatal("扫描失败必须把错误抛出去，不能返回一张空报表")
	}
}

func TestShadowReportPreviewLimits(t *testing.T) {
	rows := make([]ShadowRow, 0, 30)
	for i := uint64(1); i <= 30; i++ {
		// 每条独占一个 FA → 30 组
		rows = append(rows, shadowRow(i, i, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"))
	}
	q := shadowQuery()
	q.PreviewLimit = 5
	report, err := newShadowService(&fakeSymptomRepo{rows: rows}).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if len(report.TopGroups) != 5 {
		t.Fatalf("top_groups = %d, want 5（PreviewLimit）", len(report.TopGroups))
	}
	// 组内 id 超过 10 条时截断并标注
	many := make([]ShadowRow, 0, 15)
	for i := uint64(1); i <= 15; i++ {
		many = append(many, shadowRow(100+i, 7, FaultFamilyUnreachable, shadowBase.Add(time.Minute), "P2"))
	}
	report, err = newShadowService(&fakeSymptomRepo{rows: many}).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if len(report.TopGroups[0].IncidentIDs) != symptomPreviewIDs {
		t.Fatalf("incident_ids 截断到 %d 条, want %d",
			len(report.TopGroups[0].IncidentIDs), symptomPreviewIDs)
	}
	if !report.TopGroups[0].TruncatedIDs {
		t.Fatal("id 列表被截断时必须标注 truncated_ids，否则会被当成「这组只有 10 条」")
	}
	if report.TopGroups[0].Incidents != 15 {
		t.Fatalf("组内条数 = %d, want 15（截断只影响 id 预览，不影响计数）", report.TopGroups[0].Incidents)
	}
}

// TestShadowReportFailsClosedForEmptyScope 钉住 dom 过滤的 fail-closed 语义：
// 非超级用户且没有任何 dom → 一个都看不到（不是"看到全部"）。
func TestShadowReportFailsClosedForEmptyScope(t *testing.T) {
	repo := &fakeSymptomRepo{}
	_, err := newShadowService(repo).SymptomShadowReport(context.Background(), Scope{}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if len(repo.lastQuery.Domains) != 1 || repo.lastQuery.Domains[0] != "" {
		t.Fatalf("domains = %v, want [\"\"]（fail-closed）", repo.lastQuery.Domains)
	}
	// 超级用户不加谓词
	repo2 := &fakeSymptomRepo{}
	if _, err := newShadowService(repo2).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, shadowQuery()); err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if repo2.lastQuery.Domains != nil {
		t.Fatalf("超级用户 domains = %v, want nil", repo2.lastQuery.Domains)
	}
}

// ---------------------------------------------------------------------------
// T-18 正式版：formal 段（正式口径 / 事实口径）
// ---------------------------------------------------------------------------
//
// formal 与 convergence **互不为输入**：前者扫症状行，后者扫设备级行。这两条用例
// 各自控制自己那份数据，就是为了证明"两个数字来自两个数据源"，而不是同一个数字
// 换了名字。

// TestFormalConvergenceEmptyIsNullRatio 钉住"空表 → ratio=null 而不是 0"。
//
// 0 会被读成"一条都没并"，而真相是"窗口内还没有症状行"（正式版刚上线、或开关
// 还没打开）。这与 fa_scoped_ratio 是同一条口径。
func TestFormalConvergenceEmptyIsNullRatio(t *testing.T) {
	repo := &fakeSymptomRepo{}
	report, err := newShadowService(repo).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Formal.Symptoms != 0 || report.Formal.Evidence != 0 {
		t.Fatalf("空 formal = %d/%d, want 0/0", report.Formal.Symptoms, report.Formal.Evidence)
	}
	if report.Formal.Ratio != nil {
		t.Fatalf("空表 ratio = %v, want null（0 会被读成「一条都没并」）", *report.Formal.Ratio)
	}
	if report.Formal.ByFamily == nil {
		t.Fatal("by_family 必须是 []（JSON null 会让前端崩）")
	}
	if report.Formal.Basis == "" {
		t.Fatal("basis 必须写死口径（这是「哪个是事实、哪个是预测」的唯一线索）")
	}
}

// TestFormalConvergenceSixToOne：6 条证据 / 1 条症状 → ratio = 6。
func TestFormalConvergenceSixToOne(t *testing.T) {
	repo := &fakeSymptomRepo{convRows: []ConvergenceRow{{
		FaultFamily: FaultFamilyUnreachable, Symptoms: 1, Evidence: 6,
		OpenSymptoms: 1, P1Symptoms: 1,
	}}}
	report, err := newShadowService(repo).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, shadowQuery())
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Formal.Ratio == nil || *report.Formal.Ratio != 6 {
		t.Fatalf("formal.ratio = %v, want 6", report.Formal.Ratio)
	}
	if report.Formal.OpenSymptoms != 1 || report.Formal.P1Symptoms != 1 {
		t.Fatalf("open/p1 = %d/%d, want 1/1", report.Formal.OpenSymptoms, report.Formal.P1Symptoms)
	}
	if len(report.Formal.ByFamily) != 1 || report.Formal.ByFamily[0].Evidence != 6 {
		t.Fatalf("by_family = %+v, want 1 行含 6 条证据", report.Formal.ByFamily)
	}
	if repo.convCalls != 1 {
		t.Fatalf("ScanSymptomConvergence 调用 %d 次, want 1", repo.convCalls)
	}
	// 窗口与域过滤必须**复用**调用方解析好的那份（两次取 now 会让两个口径落在
	// 不同的窗口上）。
	if !repo.lastConvQ.From.Equal(repo.lastQuery.From) || !repo.lastConvQ.To.Equal(repo.lastQuery.To) {
		t.Fatalf("formal 窗口 = [%s,%s)，影子窗口 = [%s,%s)：必须同一份",
			repo.lastConvQ.From, repo.lastConvQ.To, repo.lastQuery.From, repo.lastQuery.To)
	}
}

// TestFormalConvergenceIgnoresGroupBy：formal 是附加段，group_by 只裁影子视图。
func TestFormalConvergenceIgnoresGroupBy(t *testing.T) {
	repo := &fakeSymptomRepo{convRows: []ConvergenceRow{{
		FaultFamily: FaultFamilyServiceDown, Symptoms: 2, Evidence: 11,
	}}}
	q := shadowQuery()
	q.GroupBy = "fa"
	report, err := newShadowService(repo).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, q)
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if len(report.ByWindow) != 0 || len(report.ByFamily) != 0 {
		t.Fatal("group_by=fa 时另外两个视图应为空")
	}
	if report.Formal.Ratio == nil || *report.Formal.Ratio != 5.5 {
		t.Fatalf("formal.ratio = %v, want 5.5（group_by 不该影响正式口径）", report.Formal.Ratio)
	}
}

// TestShadowNotesExplainFormalAndExclusion：两条口径声明必须是报表的一部分。
func TestShadowNotesExplainFormalAndExclusion(t *testing.T) {
	notes := strings.Join(shadowNotes(false), "\n")
	for _, want := range []string{"formal", "scope_type='fa'"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes 缺口径声明 %q：\n%s", want, notes)
		}
	}
}

// TestFormalConvergenceErrorIsNotSwallowed：查不到就报错，不返回空 formal 段 ——
// 空段看起来像"还没有症状行"。
func TestFormalConvergenceErrorIsNotSwallowed(t *testing.T) {
	repo := &fakeSymptomRepo{convErr: errors.New("db down")}
	if _, err := newShadowService(repo).SymptomShadowReport(
		context.Background(), Scope{IsSuperuser: true}, shadowQuery()); err == nil {
		t.Fatal("formal 查询失败必须上抛，不能吞成空段")
	}
}
