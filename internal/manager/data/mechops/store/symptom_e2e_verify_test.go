package store

// ---------------------------------------------------------------------------
// QA 独立验证：T-18 降级版 T-18 五条验收 + 五个边界，**三层贯通**跑。
//
// 这里刻意不用 fake：上一轮 T-55 的教训是"工程师各层各用一份 fake，缝从来没被
// 同时穿过"。本文件里的每一条用例都是
//
//	真实 SQLite（newLedgerDB：mechops Migrate + alert Migrate）
//	  → 真实 store.Repo（UpsertIncidents / FaIDsOfResources / ScanShadow）
//	    → 真实 biz.Service（EvaluateOnce / SymptomShadowReport）
//
// 覆盖：
//	验收 ①  6 条同 FA 同族同窗的设备告警 → 1 组、ratio=6、能列出 6 个 id
//	验收 ②  跨 FA 不合并（6 条 FA12 + 2 条 FA13 → 2 组）
//	验收 ③  P1 只标注不延迟（组上 has_p1，窗口未关闭就出现在报表里）
//	验收 ④  overall / fa_scoped / fa_id_null_ratio 三个数字同时可算
//	验收 ⑤  fa_id 回填（写侧反查；NULL 是"无法归属"而不是 0）
//	边界 1  fa_id 为 NULL 的告警不与有值的合并，也不与彼此合并
//	边界 2  反查失败 → 告警仍写入、两列保留旧值（真 store 报错，不是 fake）
//	边界 3  多归属取 MIN(fa_id)（写侧与读侧兜底两条路径都要是 5）
//	边界 4  10 分钟窗的半开区间：+599s 与 +600s 分属两组
//	边界 5  坏数据 fault_family='' 不与 'other' 混组
//	边界 6  截断标记：读到 limit+1 条必须自报 truncated（判据与 limit 绝对值无关，
//	        故用小 limit 而非 50000；"默认 limit = 50000" 由 biz 层 fake repo 覆盖）
// ---------------------------------------------------------------------------

import (
	"context"
	"sort"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// --- 测试用的最小 MetricPort：一次评估只要"某些资源命中了某个模板" ----------

type verifyMetric struct {
	biz.MetricPort
	// byExpr 按编译后的表达式（= 模板的 ExprTemplate）给命中集合。
	byExpr map[string][]uint64
	// all 是兜底：查询的表达式不在 byExpr 里时返回它。
	all []uint64
}

func (m *verifyMetric) Query(_ context.Context, expr string) ([]biz.MetricSeries, error) {
	ids, ok := m.byExpr[expr]
	if !ok {
		ids = m.all
	}
	out := make([]biz.MetricSeries, 0, len(ids))
	for _, rid := range ids {
		out = append(out, biz.MetricSeries{
			Labels: map[string]string{"resource_id": verifyUitoa(rid)},
			Values: []biz.MetricPoint{{Ts: time.Now(), Value: 1}},
		})
	}
	return out, nil
}

func verifyUitoa(v uint64) string {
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

// verifySeedTemplate 建一条规则模板（EvaluatorOnce 从库里读 EnabledRuleTemplates）。
func verifySeedTemplate(t *testing.T, db *gorm.DB, code, level string) {
	t.Helper()
	verifySeedTemplateExpr(t, db, code, level, `mechops_server_reachable{resource_type="server"} == 0`)
}

// verifySeedTemplateExpr 是带表达式的版本：表达式就是 metric 端口的分派键，
// 用它可以让"不同模板命中不同设备"（UAT-01 的异构设备算例）。
func verifySeedTemplateExpr(t *testing.T, db *gorm.DB, code, level, expr string) {
	t.Helper()
	tpl := &mechops.RuleTemplate{
		TemplateCode: code, NameZh: code, ResourceType: "server", LevelCode: level,
		ExprTemplate:       expr,
		JoinMode:           "all",
		MappedSeverity:     "critical",
		AnnotationsJSON:    "{}",
		DefaultActionsJSON: "[]",
		Enabled:            true,
		Version:            1,
	}
	if err := db.Create(tpl).Error; err != nil {
		t.Fatalf("seed template %s: %v", code, err)
	}
}

// verifyEvalService 是三层贯通的装配：同一个 *Repo 同时充当 Alerts / FA /
// Symptoms（生产上 bootstrap 就是这么接的）。
func verifyEvalService(repo *Repo, resourceIDs ...uint64) *biz.Service {
	return biz.New(biz.Options{
		Alerts:   repo,
		FA:       repo,
		Symptoms: repo,
		Metrics:  &verifyMetric{all: resourceIDs},
	})
}

// verifyEvalServiceByExpr 让每个模板命中各自的设备集合。
func verifyEvalServiceByExpr(repo *Repo, byExpr map[string][]uint64) *biz.Service {
	return biz.New(biz.Options{
		Alerts:   repo,
		FA:       repo,
		Symptoms: repo,
		Metrics:  &verifyMetric{byExpr: byExpr},
	})
}

// verifyWrittenIncident 是从库里读出来的一行（断言用投影）。
type verifyWrittenIncident struct {
	ID           uint64    `gorm:"column:id"`
	DedupeKey    string    `gorm:"column:dedupe_key"`
	FaID         *uint64   `gorm:"column:fa_id"`
	FaultFamily  string    `gorm:"column:fault_family"`
	FirstFiredAt time.Time `gorm:"column:first_fired_at"`
	EventCount   uint64    `gorm:"column:event_count"`
	Status       string    `gorm:"column:status"`
	LevelCode    string    `gorm:"column:level_code"`
}

func verifyReadIncidents(t *testing.T, db *gorm.DB) []verifyWrittenIncident {
	t.Helper()
	var rows []verifyWrittenIncident
	if err := db.Raw(`SELECT i.id, i.dedupe_key, i.fa_id, COALESCE(i.fault_family, '') AS fault_family,
	                         i.first_fired_at, i.event_count, i.status,
	                         COALESCE(s.level_code, '') AS level_code
	                    FROM alert_incidents i
	                    LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id
	                   ORDER BY i.id`).Scan(&rows).Error; err != nil {
		t.Fatalf("read incidents: %v", err)
	}
	return rows
}

func verifyIDs(rows []verifyWrittenIncident) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// verifyReportWindow 给足 ±12h 的宽窗口，而不是紧贴 first_fired_at。
//
// 原因是一处**跨域口径问题**（见 QA 报告的「时区口径」发现，不是 T-18 引入的）：
// 写侧 evaluator 用 time.Now()（= 进程本地时区，生产镜像是 TZ=Asia/Shanghai）
// 落 first_fired_at，而报表按设计把 from/to 一律 .UTC() 解释。SQLite 把 datetime
// 存成带偏移的文本（实测 "2026-12-12 13:43:18+08:00"），字符串比较下 UTC 参数与
// 本地时间戳会整体错开 8 小时，紧贴的窗口会一条也扫不到。
//
// 分组/收敛比这些**本期要做对的东西**不该被这个既有口径问题干扰，所以窗口放宽；
// 口径问题本身在报告里单独给证据，不在这里用宽窗口掩盖掉。
func verifyReportWindow(rows []verifyWrittenIncident) biz.ShadowQuery {
	return biz.ShadowQuery{
		From: rows[0].FirstFiredAt.Add(-12 * time.Hour),
		To:   rows[len(rows)-1].FirstFiredAt.Add(12 * time.Hour),
	}
}

// ===========================================================================
// 验收 ① 6 → 1（真实写入链路 + 真实扫描 + 真实分组）
// ===========================================================================

func TestVerifyE2ESixToOne(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	// UAT-01 的算例：控制器 / RSU / 栏杆机 / 费显 / camera / 交换机，6 台设备
	// 同属一个功能体（3 号车道）。
	for i := uint64(0); i < 6; i++ {
		seedFaMember(t, db, 12, 3101+i, true)
	}
	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101, 3102, 3103, 3104, 3105, 3106)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 6 {
		t.Fatalf("写入 %d 条告警, want 6", len(written))
	}
	// 验收 ⑤：fa_id 必须被回填成 12，族必须是 unreachable（不是空串）。
	for _, w := range written {
		if w.FaID == nil || *w.FaID != 12 {
			t.Fatalf("incident %d 的 fa_id = %v, want 12（写侧反查没落地）", w.ID, w.FaID)
		}
		if w.FaultFamily != biz.FaultFamilyUnreachable {
			t.Fatalf("incident %d 的 fault_family = %q, want %q", w.ID, w.FaultFamily, biz.FaultFamilyUnreachable)
		}
	}

	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, verifyReportWindow(written))
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	// 验收 ①：1 组、ratio 6、组里能列出这 6 个 id。
	if report.Convergence.Groups != 1 {
		t.Fatalf("groups = %d, want 1（6 条同 FA 同族同窗必须聚成 1 组）", report.Convergence.Groups)
	}
	if report.Convergence.Incidents != 6 || report.Convergence.OverallRatio != 6 {
		t.Fatalf("incidents/overall = %d/%v, want 6/6",
			report.Convergence.Incidents, report.Convergence.OverallRatio)
	}
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 6 {
		t.Fatalf("fa_scoped_ratio = %v, want 6", report.Convergence.FaScopedRatio)
	}
	if len(report.TopGroups) != 1 {
		t.Fatalf("top_groups = %d 组, want 1", len(report.TopGroups))
	}
	gotIDs := append([]uint64(nil), report.TopGroups[0].IncidentIDs...)
	sort.Slice(gotIDs, func(i, j int) bool { return gotIDs[i] < gotIDs[j] })
	wantIDs := verifyIDs(written)
	if len(gotIDs) != 6 {
		t.Fatalf("组内 incident_ids = %v, want 6 个", gotIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("组内 id = %v, want %v（必须列出真实落库的这 6 条）", gotIDs, wantIDs)
		}
	}
	if !report.Convergence.MeetsTarget {
		t.Fatal("6:1 应达到验收口径 5:1")
	}

	// 边界 4（DedupeKey 语义未变）：**自己手算**期望值，而不是调 DedupeKey 再比。
	// 实现是 `"mechops:" + ruleKey + ":" + 十进制 resourceID`（evaluator.go 的
	// DedupeKey），ruleKey = "mechops_" + template_code。这里直接用字面量钉住
	// 真实落库的字符串 —— T-18 之后若有人给症状加 fa/family 前缀，这条会先红。
	wantKeys := []string{
		"mechops:mechops_server_unreachable:3101",
		"mechops:mechops_server_unreachable:3102",
		"mechops:mechops_server_unreachable:3103",
		"mechops:mechops_server_unreachable:3104",
		"mechops:mechops_server_unreachable:3105",
		"mechops:mechops_server_unreachable:3106",
	}
	gotKeys := make([]string, 0, len(written))
	for _, w := range written {
		gotKeys = append(gotKeys, w.DedupeKey)
	}
	sort.Strings(gotKeys)
	for i := range wantKeys {
		if gotKeys[i] != wantKeys[i] {
			t.Fatalf("dedupe_key[%d] = %q, want %q（去重语义被改动过）", i, gotKeys[i], wantKeys[i])
		}
	}
}

// TestVerifyE2EUAT01HeterogeneousDevices 是验收 ① 的**原始算例**：PRD 的 UAT-01
// 「控制器离线、RSU 离线、栏杆机离线、费显离线、camera 离线、交换机端口 down
// → 1 条症状」。6 条告警来自 5 种不同的故障模板、6 台不同设备，但都属同一个
// 功能体、都是「失联」这一根轴 → 必须聚成 1 组。
//
// 这一条是"族按性质分而不是按设备类型分"的实证：按设备类型分族的话这里会得到
// 6 组、收敛比 1:1，影子期两周的结论会变成"不达标"，而错的不是聚合算法。
func TestVerifyE2EUAT01HeterogeneousDevices(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	for i := uint64(0); i < 6; i++ {
		seedFaMember(t, db, 12, 3101+i, true)
	}
	// 5 个失联类模板，各命中各自的设备（camera 命中两台）。
	cases := []struct {
		code string
		expr string
		ids  []uint64
	}{
		{"server_unreachable", `probe_server{kind="controller"} == 0`, []uint64{3101}},
		{"camera_offline", `probe_camera{kind="camera"} == 0`, []uint64{3102, 3106}},
		{"vms_comm_lost", `probe_vms{kind="rsu_vms"} == 0`, []uint64{3103}},
		{"tunnel_plc_offline", `probe_plc{kind="barrier"} == 0`, []uint64{3104}},
		{"network_unreachable", `probe_snmp{kind="switch"} == 0`, []uint64{3105}},
	}
	byExpr := map[string][]uint64{}
	for _, c := range cases {
		verifySeedTemplateExpr(t, db, c.code, "P2", c.expr)
		byExpr[c.expr] = c.ids
	}
	svc := verifyEvalServiceByExpr(repo, byExpr)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 6 {
		t.Fatalf("写入 %d 条告警, want 6（5 个模板 / 6 台设备）", len(written))
	}
	// 5 种模板都必须落到同一个族（unreachable），一个落 other 就会裂成两组。
	seenRule := map[string]bool{}
	for _, w := range written {
		if w.FaultFamily != biz.FaultFamilyUnreachable {
			t.Fatalf("incident %d（%s）的 fault_family = %q, want %q",
				w.ID, w.DedupeKey, w.FaultFamily, biz.FaultFamilyUnreachable)
		}
		seenRule[w.DedupeKey] = true
	}
	if len(seenRule) != 6 {
		t.Fatalf("去重键只有 %d 个, want 6（6 条告警不能互相覆盖）", len(seenRule))
	}

	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, verifyReportWindow(written))
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 1 {
		t.Fatalf("groups = %d, want 1（UAT-01：6 条异构设备告警 → 1 条症状）", report.Convergence.Groups)
	}
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 6 {
		t.Fatalf("fa_scoped_ratio = %v, want 6", report.Convergence.FaScopedRatio)
	}
	if len(report.TopGroups) != 1 || len(report.TopGroups[0].IncidentIDs) != 6 {
		t.Fatalf("top_groups = %+v, want 1 组含 6 个 id", report.TopGroups)
	}
}

// ===========================================================================
// 验收 ② 跨 FA 不合并
// ===========================================================================

func TestVerifyE2ECrossFADoesNotMerge(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	for i := uint64(0); i < 6; i++ {
		seedFaMember(t, db, 12, 3101+i, true)
	}
	seedFaMember(t, db, 13, 3201, true)
	seedFaMember(t, db, 13, 3202, true)
	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101, 3102, 3103, 3104, 3105, 3106, 3201, 3202)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 8 {
		t.Fatalf("写入 %d 条, want 8", len(written))
	}
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, verifyReportWindow(written))
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 2 {
		t.Fatalf("groups = %d, want 2（6 条 FA12 + 2 条 FA13，跨 FA 绝不合并）", report.Convergence.Groups)
	}
	if len(report.ByFA) != 2 {
		t.Fatalf("by_fa = %d 行, want 2（12 与 13 各一行）", len(report.ByFA))
	}
	byFa := map[uint64]int{}
	for _, row := range report.ByFA {
		byFa[row.FaID] = row.Incidents
	}
	if byFa[12] != 6 || byFa[13] != 2 {
		t.Fatalf("by_fa 条数 = %v, want 12→6 / 13→2", byFa)
	}
}

// ===========================================================================
// 边界 1：fa_id 为 NULL 的告警逐条成组，绝不与有值的（或彼此）合并
// ===========================================================================

func TestVerifyE2ENullFaNeverMerges(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	// 3104/3105 是 FA12 的成员；3101/3102/3103 没有建模（反查查不到 → NULL）。
	seedFaMember(t, db, 12, 3104, true)
	seedFaMember(t, db, 12, 3105, true)
	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101, 3102, 3103, 3104, 3105)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 5 {
		t.Fatalf("写入 %d 条, want 5", len(written))
	}
	nullCount := 0
	for _, w := range written {
		if w.FaID == nil {
			nullCount++
			// 反查成功但查不到归属：族仍然要写（族与归属是两件事）。
			if w.FaultFamily != biz.FaultFamilyUnreachable {
				t.Fatalf("无归属行的 fault_family = %q, want unreachable", w.FaultFamily)
			}
		} else if *w.FaID != 12 {
			t.Fatalf("fa_id = %d, want 12 或 NULL（0 不是合法归属）", *w.FaID)
		}
	}
	if nullCount != 3 {
		t.Fatalf("fa_id 为 NULL 的行 = %d, want 3", nullCount)
	}

	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, verifyReportWindow(written))
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	// 设计 1.4.3：3 条 NULL 各自成组（3 组）+ 2 条有值合并成 1 组 = 4 组。
	if report.Convergence.Groups != 4 {
		t.Fatalf("groups = %d, want 4（3 条 NULL 逐条成组 + 1 个 FA 组）", report.Convergence.Groups)
	}
	if report.Convergence.FaAttributed != 2 || report.Convergence.FaUnattributed != 3 {
		t.Fatalf("attributed/unattributed = %d/%d, want 2/3",
			report.Convergence.FaAttributed, report.Convergence.FaUnattributed)
	}
	if report.Unassigned.Groups != 3 || report.Unassigned.Incidents != 3 {
		t.Fatalf("unassigned = %+v, want groups/incidents = 3/3", report.Unassigned)
	}
	for _, g := range report.TopGroups {
		if g.GroupKind == "unassigned_fa" && g.Incidents != 1 {
			t.Fatalf("无归属组含 %d 条：NULL 的告警不允许彼此合并（group=%+v）", g.Incidents, g)
		}
	}
	// NULL 组不进 fa_scoped 分母：fa_scoped = 2/1 = 2。
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 2 {
		t.Fatalf("fa_scoped_ratio = %v, want 2（只算可归属的 2 条 / 1 组）", report.Convergence.FaScopedRatio)
	}
	wantNullRatio := 3.0 / 5.0
	if diff := report.Convergence.FaIDNullRatio - wantNullRatio; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("fa_id_null_ratio = %v, want %v", report.Convergence.FaIDNullRatio, wantNullRatio)
	}
}

// ===========================================================================
// 验收 ③ P1 只标注、不延迟
// ===========================================================================

func TestVerifyE2EP1IsMarkedNotDelayed(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	for i := uint64(0); i < 6; i++ {
		seedFaMember(t, db, 12, 3101+i, true)
	}
	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101, 3102, 3103, 3104, 3105, 3106)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 6 {
		t.Fatalf("写入 %d 条, want 6", len(written))
	}
	// 生产上 P1 是通过投影表体现的（mechops_alert_scope.level_code）：
	// 升级/判定把一个 incident 抬到 P1。
	insertShadowScope(t, db, written[0].ID, 3101, "S01", "dom:1", "P1")

	// 关键：窗口的右边界取"现在 + 1h"（窗口还开着）。如果实现里存在任何
	// "等窗口关闭才出数"的延迟逻辑，这一组就不会出现在报表里。
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, verifyReportWindow(written))
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if len(report.TopGroups) != 1 {
		t.Fatalf("top_groups = %d, want 1（窗口未关闭也必须出数：影子不做延迟）", len(report.TopGroups))
	}
	g := report.TopGroups[0]
	if !g.HasP1 {
		t.Fatal("组内含 P1，has_p1 必须为 true")
	}
	if g.LevelMax != "P1" {
		t.Fatalf("level_max = %q, want P1", g.LevelMax)
	}
	if report.P1.GroupsWithP1 != 1 || report.P1.IncidentsWithP1 != 1 {
		t.Fatalf("p1 = %+v, want groups_with_p1=1 / incidents_with_p1=1", report.P1)
	}
	if report.P1.Deferred {
		t.Fatal("影子期 deferred 必须为 false（本期没有可延迟的症状行）")
	}
	if report.P1.FormalBehavior == "" {
		t.Fatal("必须声明正式版行为，否则影子数字会被当成最终值")
	}
	if g.Incidents != 6 {
		t.Fatalf("P1 组内条数 = %d, want 6（标注不影响分组）", g.Incidents)
	}
	if report.ByWindow[0].P1Groups != 1 {
		t.Fatalf("by_window[0].p1_groups = %d, want 1", report.ByWindow[0].P1Groups)
	}
}

// ===========================================================================
// 边界 2：反查失败 → 告警照写、两列保留旧值（用真实 SQL 报错，不是 fake）
// ===========================================================================

func TestVerifyE2EAttributionFailureKeepsOldValues(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	seedFaMember(t, db, 12, 3101, true)
	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101)

	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("第一拍 EvaluateOnce: %v", err)
	}
	first := verifyReadIncidents(t, db)
	if len(first) != 1 || first[0].FaID == nil || *first[0].FaID != 12 {
		t.Fatalf("第一拍应该写入 fa_id=12，got %+v", first)
	}

	// 让反查真的报错：把成员表拆掉（SQL 层错误，走的是 store 的 err 分支，
	// 不是某个 fake 的 err 字段）。
	if err := db.Exec("DROP TABLE mechops_fa_members").Error; err != nil {
		t.Fatalf("drop members: %v", err)
	}
	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("反查失败不该让整轮评估报错: %v", err)
	}
	second := verifyReadIncidents(t, db)
	if len(second) != 1 {
		t.Fatalf("告警行数 %d, want 1（反查抖动不能丢真告警）", len(second))
	}
	// 告警本身必须照常更新（同一行，不是新开一条）。
	if second[0].ID != first[0].ID {
		t.Fatalf("第二拍换了 id：%d → %d（dedupe_key 语义被改了？）", first[0].ID, second[0].ID)
	}
	if second[0].EventCount < 2 {
		t.Fatalf("event_count = %d, want ≥2（告警必须照常写入）", second[0].EventCount)
	}
	if !second[0].FirstFiredAt.Equal(first[0].FirstFiredAt) || second[0].Status != first[0].Status {
		t.Fatalf("状态/首触时间被反查失败影响：%+v → %+v", first[0], second[0])
	}
	// 两列保留旧值 —— 这是"一次抖动不该把好数据洗成 NULL"的核心断言。
	if second[0].FaID == nil || *second[0].FaID != 12 {
		t.Fatalf("反查失败后 fa_id = %v, want 保留 12", second[0].FaID)
	}
	if second[0].FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("反查失败后 fault_family = %q, want 保留 %q",
			second[0].FaultFamily, biz.FaultFamilyUnreachable)
	}
}

// ===========================================================================
// 边界 3：多归属取 MIN(fa_id)（写侧 + 读侧兜底两条路径）
// ===========================================================================

func TestVerifyE2EMultiMembershipTakesMinFaID(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()

	// 同一台设备同时是 FA 5 与 FA 9 的成员（一台 UPS 既是"3 号车道"又是
	// "收费站供电"，这是真实建模）。先建 9 再建 5，验证取 MIN 与插入顺序无关。
	seedFaMember(t, db, 9, 3101, true)
	seedFaMember(t, db, 5, 3101, true)

	verifySeedTemplate(t, db, "server_unreachable", "P2")
	svc := verifyEvalService(repo, 3101)
	if err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	written := verifyReadIncidents(t, db)
	if len(written) != 1 {
		t.Fatalf("写入 %d 条, want 1", len(written))
	}
	// 写侧：FaIDsOfResources 的 MIN(fa_id)
	if written[0].FaID == nil || *written[0].FaID != 5 {
		t.Fatalf("写侧 fa_id = %v, want 5（多归属取 MIN，与插入顺序无关）", written[0].FaID)
	}

	// 读侧兜底：存量行 fa_id 为 NULL，ScanShadow 的派生表也必须取 5。
	insertShadowIncident(t, db, 900, "mechops_server_unreachable", nil, "", time.Now().UTC())
	insertShadowScope(t, db, 900, 3101, "S01", "dom:1", "P2")
	rows, _, err := repo.ScanShadow(ctx, biz.ShadowQuery{
		From: time.Now().UTC().Add(-time.Hour), To: time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ScanShadow: %v", err)
	}
	var fallback uint64
	for _, r := range rows {
		if r.IncidentID == 900 {
			fallback = r.FaID
		}
	}
	if fallback != 5 {
		t.Fatalf("读侧兜底 fa_id = %d, want 5（读写两侧必须同口径，否则回填数与报表数对不上）", fallback)
	}
}

// ===========================================================================
// 边界 4：10 分钟翻滚窗是半开区间 [bucket, bucket+600s)
// ===========================================================================

func TestVerifyBucketIsHalfOpenAt600s(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC) // 600s 对齐
	if base.Unix()%600 != 0 {
		t.Fatalf("测试基准 %s 不是 600s 对齐", base)
	}

	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, base.Add(599*time.Second))
	insertShadowIncident(t, db, 2, "mechops_server_unreachable", ptrU64(12),
		biz.FaultFamilyUnreachable, base.Add(600*time.Second))

	svc := biz.New(biz.Options{Symptoms: repo})
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: base, To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Convergence.Groups != 2 {
		t.Fatalf("groups = %d, want 2（+599s 与 +600s 分属相邻两窗，半开区间）", report.Convergence.Groups)
	}
	if len(report.ByWindow) != 2 {
		t.Fatalf("by_window = %d 行, want 2", len(report.ByWindow))
	}
	if !report.ByWindow[0].BucketStart.Equal(base) {
		t.Fatalf("第一个窗起点 = %s, want %s", report.ByWindow[0].BucketStart, base)
	}
	if !report.ByWindow[1].BucketStart.Equal(base.Add(600 * time.Second)) {
		t.Fatalf("第二个窗起点 = %s, want %s（+600s 必须归到下一窗，不是上一窗）",
			report.ByWindow[1].BucketStart, base.Add(600*time.Second))
	}
}

// ===========================================================================
// 边界 5：坏数据 fault_family='' 不与 'other' 混组
// ===========================================================================

func TestVerifyEmptyFamilyDoesNotMergeWithOther(t *testing.T) {
	t.Parallel()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	// 存量行：DDL 默认值 ''（未归类），有归属
	insertShadowIncident(t, db, 1, "mechops_server_unreachable", ptrU64(12), "", base)
	insertShadowIncident(t, db, 2, "mechops_camera_offline", ptrU64(12), "", base)
	// 新代码判定为 other 的行（例如用户自建模板）
	insertShadowIncident(t, db, 3, "mechops_custom_a", ptrU64(12), biz.FaultFamilyOther, base)
	insertShadowIncident(t, db, 4, "mechops_custom_b", ptrU64(12), biz.FaultFamilyOther, base)
	// 正常行
	insertShadowIncident(t, db, 5, "mechops_vms_comm_lost", ptrU64(12),
		biz.FaultFamilyUnreachable, base)
	insertShadowIncident(t, db, 6, "mechops_tunnel_plc_offline", ptrU64(12),
		biz.FaultFamilyUnreachable, base)

	svc := biz.New(biz.Options{Symptoms: repo})
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: base.Add(-time.Minute), To: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	// 2 条 '' 各自成组（2）+ 1 组 other（2 条）+ 1 组 unreachable（2 条）= 4 组
	if report.Convergence.Groups != 4 {
		t.Fatalf("groups = %d, want 4（空族逐条成组，other 正常成组）", report.Convergence.Groups)
	}
	if report.Unassigned.UnclassifiedIncidents != 2 {
		t.Fatalf("unclassified_incidents = %d, want 2", report.Unassigned.UnclassifiedIncidents)
	}
	familySizes := map[string]int{}
	for _, f := range report.ByFamily {
		familySizes[f.FaultFamily] = f.Incidents
	}
	if familySizes[biz.FaultFamilyOther] != 2 {
		t.Fatalf("by_family[other] = %d, want 2", familySizes[biz.FaultFamilyOther])
	}
	if familySizes[biz.FaultFamilyUnreachable] != 2 {
		t.Fatalf("by_family[unreachable] = %d, want 2", familySizes[biz.FaultFamilyUnreachable])
	}
	// 空族绝对不能出现在 by_family 里（它逐条成组，不是一个"族"）。
	if _, ok := familySizes[""]; ok {
		t.Fatalf("by_family 出现了空串族：坏数据被当成一个族参与分组，虚构成组 = 虚构收敛")
	}
	for _, g := range report.TopGroups {
		if g.FaultFamily == "" && g.GroupKind != "unclassified_family" {
			t.Fatalf("空族组没有标注 group_kind：%+v", g)
		}
	}
}

// ===========================================================================
// 边界 6：取到 limit+1 行时的截断标记（小样本即可，不必真造 5 万行）
// ===========================================================================

func TestVerifyScanTruncatesAtHardLimit(t *testing.T) {
	t.Parallel()
	// 用 100 而不是 ShadowScanLimit（50000）：截断判据只看"是否取到第 limit+1 行"，
	// 与 limit 的绝对值无关。此前真的插 5 万行，一条用例占掉整包 96% 的时间
	// （131s 里的 127s），而且它对编译形态异常敏感（加一行 t.Logf 就从 127s 变 13s），
	// 属于把钱花在测量工具本身而不是被测逻辑上。
	// "默认 limit = ShadowScanLimit" 由 symptom_uc_test.go 用 fake repo 断言，不在这里重复。
	const (
		// limit 是本用例显式传给 biz 的扫描上限。biz 只把 ShadowScanLimit 当**上限**
		// （symptom_uc.go：Limit <= 0 或 > ShadowScanLimit 时才回落到 50000），
		// 更小的显式值原样透传到 store，所以能从外部把"截断点"搬到任意位置。
		limit = 100
		// rows 比 limit 多一行：store 侧 `LIMIT limit+1` 靠"多出来的第 limit+1 行"
		// 判断是否被截断，所以必须真的多插一行，否则测的是"刚好填满"。
		rows = limit + 1
		// batchSize 让批量写与尾批两条路径都被走到（50 → 50 + 1）。
		batchSize = 50
	)
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	batch := make([]*alertmodel.Incident, 0, batchSize)
	written := 0
	for i := 0; i < rows; i++ {
		batch = append(batch, &alertmodel.Incident{
			Rule: "mechops_server_unreachable", RuleName: "bulk", Scope: "mechops",
			ScopeType: "resource", Severity: "critical", Status: alertmodel.StatusOpen,
			Title: "bulk", DedupeKey: "mechops:bulk:" + verifyUitoa(uint64(i)),
			LabelsJSON: `{"mechops_level":"P2"}`, EventCount: 1,
			FirstFiredAt: base, LastFiredAt: base,
			FaID: ptrU64(12), FaultFamily: biz.FaultFamilyUnreachable,
		})
		if len(batch) == batchSize {
			if err := db.CreateInBatches(batch, batchSize).Error; err != nil {
				t.Fatalf("bulk insert: %v", err)
			}
			written += len(batch)
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := db.CreateInBatches(batch, batchSize).Error; err != nil {
			t.Fatalf("bulk insert tail: %v", err)
		}
		written += len(batch)
	}
	if written != rows {
		t.Fatalf("插入 %d 行, want %d", written, rows)
	}

	svc := biz.New(biz.Options{Symptoms: repo})
	// 同一个 query 用两次（biz 收的是值拷贝，不会被上一次调用改脏）。
	query := biz.ShadowQuery{
		From: base.Add(-time.Minute), To: base.Add(time.Hour), Limit: limit,
	}
	report, err := svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, query)
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if !report.Truncated || !report.Window.Truncated {
		t.Fatalf("扫到 %d 行（上限 %d）却自报 truncated=false：截断后的比率有偏，必须如实透出",
			rows, limit)
	}
	if report.Window.ScannedIncidents != limit {
		t.Fatalf("scanned_incidents = %d, want %d（截断后只算前 limit 行）",
			report.Window.ScannedIncidents, limit)
	}
	if report.Window.Limit != limit {
		t.Fatalf("window.limit = %d, want %d", report.Window.Limit, limit)
	}
	if report.GoLive.Ready {
		t.Fatal("被截断时不该 go_live ready")
	}
	if report.GoLive.Reason == "" {
		t.Fatal("截断时必须给出可读理由")
	}

	// 刚好 limit 行（未截断）不能误报：这是 limit+1 写法最容易写错的一格。
	// 删最后一行（id 最大、排序最末），剩下的正好填满 limit。
	lastKey := "mechops:bulk:" + verifyUitoa(uint64(rows-1))
	if err := db.Table("alert_incidents").Where("dedupe_key = ?", lastKey).
		Delete(nil).Error; err != nil {
		t.Fatalf("delete one row: %v", err)
	}
	report, err = svc.SymptomShadowReport(ctx, biz.Scope{IsSuperuser: true}, query)
	if err != nil {
		t.Fatalf("SymptomShadowReport (=limit): %v", err)
	}
	if report.Truncated {
		t.Fatal("刚好 limit 行不该被判为截断")
	}
}
