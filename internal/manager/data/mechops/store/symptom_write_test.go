package store

// T-18 正式版 T02 验收（store 侧）：症状行的写入与双向追溯。
//
// 用**真实 SQLite + 真实 store**跑，不用 fake：这一层的价值全在 SQL 的形状上
// （parent_id 只写 NULL、event_count 累加、labels 不被设备告警覆写、唯一键兜底），
// fake 一条都证明不了。
//
// 覆盖：
//	① 首次建行 Created=true，六个必要字段（scope/scope_type/rule/fa_id/family/
//	   parent_id）一次到位
//	② 二次调用同一 key → Created=false 且行数不增
//	③ 6 条证据全部绑上 parent_id
//	④ 已绑定的证据不被重绑（同一条证据第二次被放进 batch 时 Bound=0）
//	⑤ **labels 不被设备告警的每拍覆写擦掉**（这是 parent_id 必须是一列而不是
//	   label 里一个键的全部理由）
//	⑥ event_count 累加（症状语义是"累计绑定的证据条数"）
//	⑦ level 只升不降
//	⑧ 唯一索引在数据库层挡住第二条同 key 的行
//	⑨ ListSymptomEvidence / GetSymptomOfEvidence 双向可查
//	⑩ CountOpenSymptoms

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// symptomFixture 是一次"6 条同 FA 同族证据"的夹具。
type symptomFixture struct {
	db     *gorm.DB
	repo   *Repo
	ctx    context.Context
	at     time.Time
	faID   uint64
	family string
	key    string
	ids    []uint64
}

// severityOfForTest 是 model/mechops 的映射，包一层只是让构造行读得顺。
func severityOfForTest(level string) string { return mechops.SeverityForLevel(level) }

// readSymptomRow 直接读库并投影成 alertmodel.Incident（断言列里真实的值，而不是
// 某一层投影后的值）。
func readSymptomRow(t *testing.T, db *gorm.DB, dedupeKey string) *alertmodel.Incident {
	t.Helper()
	var row alertmodel.Incident
	res := db.Where("dedupe_key = ?", dedupeKey).First(&row)
	if res.Error != nil {
		t.Fatalf("读症状行 %q: %v", dedupeKey, res.Error)
	}
	return &row
}

// countBoundEvidence 数有多少条证据指向该症状。
func countBoundEvidence(t *testing.T, db *gorm.DB, symptomID uint64) int64 {
	t.Helper()
	var n int64
	if err := db.Table("alert_incidents").Where("parent_id = ?", symptomID).Count(&n).Error; err != nil {
		t.Fatalf("count bound evidence: %v", err)
	}
	return n
}

// labelMap 把 labels_json 解成 map（断言键与值）。
func labelMap(t *testing.T, labelsJSON string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := json.Unmarshal([]byte(labelsJSON), &out); err != nil {
		t.Fatalf("labels_json 不是合法 JSON 对象：%v（%s）", err, labelsJSON)
	}
	return out
}

// newSymptomFixture 建一个"6 条未绑定证据 + 对应投影行"的库。
func newSymptomFixture(t *testing.T) *symptomFixture {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	f := &symptomFixture{
		db: db, repo: repo, ctx: context.Background(), at: at,
		faID: 12, family: biz.FaultFamilyUnreachable,
		key: biz.SymptomDedupeKey(12, biz.FaultFamilyUnreachable),
	}
	for i := uint64(1); i <= 6; i++ {
		insertShadowIncident(t, db, i, "mechops_server_unreachable", ptrU64(f.faID),
			f.family, at.Add(time.Duration(i)*time.Second))
		insertShadowScope(t, db, i, 3100+i, "S01", "dom:1", "P2")
		f.ids = append(f.ids, i)
	}
	return f
}

// upsert 是一次 SymptomUpsert 的最小构造（字段与 biz 侧构造的一致）。
func (f *symptomFixture) upsert(ids []uint64, level string, anchor uint64) biz.SymptomUpsert {
	return biz.SymptomUpsert{
		DedupeKey: f.key, FaID: f.faID, FaultFamily: f.family,
		LevelCode: level, Severity: severityOfForTest(level),
		AnchorResourceID: anchor,
		Title:            biz.SymptomTitle(f.faID, "FA-12", f.family, len(ids)),
		Summary:          "summary",
		LabelsJSON:       biz.SymptomLabels(anchor, level, f.faID, f.family, len(ids)),
		FirstFiredAt:     f.at.Add(time.Second),
		LastFiredAt:      f.at.Add(time.Duration(len(ids)) * time.Second),
		EventCount:       uint64(len(ids)),
		EvidenceIDs:      ids,
	}
}

func TestUpsertSymptomsCreatesAndBinds(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	writes, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)})
	if err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	if len(writes) != 1 || !writes[0].Created {
		t.Fatalf("writes = %+v, want 1 created", writes)
	}
	if writes[0].Bound != 6 {
		t.Fatalf("bound = %d, want 6（六条证据必须全部绑上）", writes[0].Bound)
	}
	row := readSymptomRow(t, f.db, f.key)
	if row.Scope != "mechops" || row.ScopeType != biz.SymptomScopeTypeFA {
		t.Fatalf("scope/scope_type = %q/%q, want mechops/fa", row.Scope, row.ScopeType)
	}
	if row.Rule != biz.SymptomRuleKey || row.RuleName != biz.SymptomRuleName {
		t.Fatalf("rule/rule_name = %q/%q", row.Rule, row.RuleName)
	}
	if row.Status != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open", row.Status)
	}
	if row.FaID == nil || *row.FaID != 12 || row.FaultFamily != biz.FaultFamilyUnreachable {
		t.Fatalf("fa_id/family = %v/%q", row.FaID, row.FaultFamily)
	}
	if row.ParentID != nil {
		t.Fatalf("症状行的 parent_id 必须是 NULL（症状是父，不是证据），got %v", *row.ParentID)
	}
	if row.EventCount != 6 {
		t.Fatalf("event_count = %d, want 6", row.EventCount)
	}
	// 6 条证据都指向症状
	if n := countBoundEvidence(t, f.db, row.ID); n != 6 {
		t.Fatalf("绑定到症状的证据 = %d 条, want 6", n)
	}
}

// TestUpsertSymptomsSecondCallUpdates 覆盖 ②⑤⑥⑦：二次调用是 UPDATE。
func TestUpsertSymptomsSecondCallUpdates(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P3", 3101)}); err != nil {
		t.Fatalf("第一拍: %v", err)
	}
	first := readSymptomRow(t, f.db, f.key)

	// 第二拍：又来两条新证据，级别更高（P3 → P1）。
	// 用 101/102 而不是 7/8：症状行自己也占自增 id，小号会和它撞主键。
	extra := []uint64{101, 102}
	for _, id := range extra {
		insertShadowIncident(t, f.db, id, "mechops_server_unreachable", ptrU64(f.faID),
			f.family, f.at.Add(time.Duration(id)*time.Second))
		insertShadowScope(t, f.db, id, 3100+id, "S01", "dom:1", "P1")
	}
	writes, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(extra, "P1", 3101)})
	if err != nil {
		t.Fatalf("第二拍: %v", err)
	}
	if writes[0].Created {
		t.Fatal("第二次同 key 必须是 UPDATE，不能新建（否则跨窗会产生第二条症状）")
	}
	if writes[0].Bound != 2 {
		t.Fatalf("bound = %d, want 2", writes[0].Bound)
	}
	var symptoms int64
	if err := f.db.Table("alert_incidents").Where("dedupe_key = ?", f.key).Count(&symptoms).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if symptoms != 1 {
		t.Fatalf("同 key 的症状行 = %d, want 1", symptoms)
	}
	second := readSymptomRow(t, f.db, f.key)
	if second.ID != first.ID {
		t.Fatalf("症状行 id 变了：%d → %d（同一故障必须是同一行）", first.ID, second.ID)
	}
	if second.EventCount != 8 {
		t.Fatalf("event_count = %d, want 8（累计绑定的证据条数）", second.EventCount)
	}
	// ⑦ level 只升不降：第二拍给的是 P1，落库必须是 P1。
	labels := labelMap(t, second.LabelsJSON)
	if labels["mechops_level"] != "P1" {
		t.Fatalf("labels.mechops_level = %q, want P1", labels["mechops_level"])
	}
	if second.Severity != "critical" {
		t.Fatalf("severity = %q, want critical（P1 → critical）", second.Severity)
	}
	// ⑤ status 由 Pass B/C 管：Pass A 的第二次调用不许把它改回去。
	if second.Status != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open（Pass A 不写 status）", second.Status)
	}
}

// TestUpsertSymptomsKeepsAcknowledgedStatus 覆盖"ack 不被聚合覆盖"：
// 用户 ack 过症状之后，下一拍的 Pass A 绝不能把它打回 open。
func TestUpsertSymptomsKeepsAcknowledgedStatus(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)}); err != nil {
		t.Fatalf("第一拍: %v", err)
	}
	row := readSymptomRow(t, f.db, f.key)
	if err := f.db.Table("alert_incidents").Where("id = ?", row.ID).
		Update("status", alertmodel.StatusAcknowledged).Error; err != nil {
		t.Fatalf("ack: %v", err)
	}
	extra := []uint64{101}
	insertShadowIncident(t, f.db, 101, "mechops_server_unreachable", ptrU64(f.faID), f.family, f.at.Add(9*time.Second))
	insertShadowScope(t, f.db, 101, 3201, "S01", "dom:1", "P2")
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(extra, "P2", 3101)}); err != nil {
		t.Fatalf("第二拍: %v", err)
	}
	if got := readSymptomRow(t, f.db, f.key).Status; got != alertmodel.StatusAcknowledged {
		t.Fatalf("status = %q, want acknowledged（Pass A 绝不写 status）", got)
	}
}

// TestUpsertSymptomsDoesNotRebindEvidence 覆盖 ④：一条证据一旦归属就不再改写。
func TestUpsertSymptomsDoesNotRebindEvidence(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)}); err != nil {
		t.Fatalf("第一拍: %v", err)
	}
	row := readSymptomRow(t, f.db, f.key)
	// 把同一批证据再塞一次（模拟重试 / 重复读取）。
	writes, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)})
	if err != nil {
		t.Fatalf("重试: %v", err)
	}
	if writes[0].Bound != 0 {
		t.Fatalf("bound = %d, want 0（WHERE parent_id IS NULL 必须挡住重绑）", writes[0].Bound)
	}
	if n := countBoundEvidence(t, f.db, row.ID); n != 6 {
		t.Fatalf("绑定数 = %d, want 6", n)
	}
	// event_count 仍然累加（这次是调用方重复计数，属调用方的责任）——
	// 断言它的语义是"累计"而不是"当前活跃数"。
	if got := readSymptomRow(t, f.db, f.key).EventCount; got != 12 {
		t.Fatalf("event_count = %d, want 12（累计语义；当前活跃数由 formal 口径现算）", got)
	}
}

// TestSymptomLabelsSurviveDeviceAlertUpsert 是 **parent_id 必须是一列** 的全部理由。
//
// UpsertIncidents 的更新分支每拍无条件写 `updates["labels_json"] = b.LabelsJSON`
// （store/alert.go），而 evaluator 每 10s 拍一次。任何写在 label 里的关联生命周期
// 不超过一个评估拍 —— 这条用例把"跑过一拍之后关联还在"钉死。
func TestSymptomLabelsSurviveDeviceAlertUpsert(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertIncidents(f.ctx, []*biz.IncidentUpsert{{
		DedupeKey: biz.DedupeKey("server_unreachable", 3101),
		RuleKey:   "mechops_server_unreachable", RuleName: "服务器不可达", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "服务器不可达", Summary: "probe failed",
		LabelsJSON: `{"resource_id":"3101","mechops_priority":"P2","mechops_level":"P2"}`,
		FiredAt:    f.at,
		FaScope:    biz.FaAttribution{Resolved: true, FaID: ptrU64(f.faID), Family: f.family},
	}}); err != nil {
		t.Fatalf("UpsertIncidents: %v", err)
	}
	var evidenceID uint64
	if err := f.db.Table("alert_incidents").
		Where("dedupe_key = ?", biz.DedupeKey("server_unreachable", 3101)).
		Pluck("id", &evidenceID).Error; err != nil {
		t.Fatalf("取证据 id: %v", err)
	}
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert([]uint64{evidenceID}, "P2", 3101)}); err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	symptom := readSymptomRow(t, f.db, f.key)
	before := symptom.LabelsJSON

	// 再跑一拍设备告警的 upsert（labels 会被整列覆写）。
	if _, err := f.repo.UpsertIncidents(f.ctx, []*biz.IncidentUpsert{{
		DedupeKey: biz.DedupeKey("server_unreachable", 3101),
		RuleKey:   "mechops_server_unreachable", RuleName: "服务器不可达", Severity: "warning",
		LevelCode: "P2", ResourceID: 3101, Title: "服务器不可达", Summary: "probe failed again",
		LabelsJSON: `{"resource_id":"3101","mechops_priority":"P2","mechops_level":"P2"}`,
		FiredAt:    f.at.Add(time.Minute),
		FaScope:    biz.FaAttribution{Resolved: true, FaID: ptrU64(f.faID), Family: f.family},
	}}); err != nil {
		t.Fatalf("第二拍 UpsertIncidents: %v", err)
	}

	after := readSymptomRow(t, f.db, f.key)
	if after.LabelsJSON != before {
		t.Fatalf("症状 labels 被设备告警的写路径改动了：\n前：%s\n后：%s", before, after.LabelsJSON)
	}
	labels := labelMap(t, after.LabelsJSON)
	for _, key := range []string{"resource_id", "mechops_level", "symptom_fa_id", "symptom_fault_family"} {
		if labels[key] == "" {
			t.Fatalf("症状 labels 丢键 %q（症状会打不开、也不会再被投影）", key)
		}
	}
	// 证据行仍然指向症状（关联活过了评估拍）。
	var parent *uint64
	if err := f.db.Raw("SELECT parent_id FROM alert_incidents WHERE id = ?", evidenceID).Scan(&parent).Error; err != nil {
		t.Fatalf("读 parent_id: %v", err)
	}
	if parent == nil || *parent != symptom.ID {
		t.Fatalf("证据 parent_id = %v, want %d", parent, symptom.ID)
	}
}

// TestSymptomDedupeKeyIsUniqueInDatabase 覆盖 ⑧：唯一索引兜底，不是君子协定。
func TestSymptomDedupeKeyIsUniqueInDatabase(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)}); err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	dup := &alertmodel.Incident{
		Rule: biz.SymptomRuleKey, Scope: "mechops", ScopeType: biz.SymptomScopeTypeFA,
		Status: alertmodel.StatusOpen, DedupeKey: f.key, LabelsJSON: "{}",
		FirstFiredAt: f.at, LastFiredAt: f.at,
	}
	err := f.db.Create(dup).Error
	if err == nil {
		t.Fatal("同 dedupe_key 的第二次 INSERT 必须被唯一索引挡住（否则「一个 (FA,族) 至多一条症状」只是君子协定）")
	}
	if !errors.Is(uniqueViolation(err), errs.ErrConflict) {
		t.Fatalf("唯一键冲突必须被 uniqueViolation 识别（UpsertSymptoms 靠它重试），got %v", err)
	}
}

// TestUpsertSymptomsRejectsMissingGroupKeys：缺 fa_id / fault_family 直接报错。
func TestUpsertSymptomsRejectsMissingGroupKeys(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	up := f.upsert(f.ids, "P2", 3101)
	up.FaID = 0
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{up}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（症状必须有 FA 与族）", err)
	}
	up = f.upsert(f.ids, "P2", 3101)
	up.DedupeKey = ""
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{up}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid（缺 dedupe_key）", err)
	}
	// 空批次不是错误。
	if writes, err := f.repo.UpsertSymptoms(f.ctx, nil); err != nil || writes != nil {
		t.Fatalf("空批次 = (%v, %v), want (nil, nil)", writes, err)
	}
}

// TestListUnboundEvidenceFilters 逐条钉住 Pass A 的输入谓词。
func TestListUnboundEvidenceFilters(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	ctx := f.ctx

	// 已 resolved 的证据
	if err := f.db.Table("alert_incidents").Where("id = ?", 1).
		Update("status", alertmodel.StatusResolved).Error; err != nil {
		t.Fatalf("resolve: %v", err)
	}
	// 没有 FA 的证据
	insertShadowIncident(t, f.db, 20, "mechops_server_unreachable", nil, f.family, f.at)
	// 未归类（空族）的证据
	insertShadowIncident(t, f.db, 21, "mechops_server_unreachable", ptrU64(f.faID), "", f.at)
	// 症状行自己（scope_type='fa'）
	insertSymptomRow(t, f.db, 900, f.faID, f.family, f.at, alertmodel.StatusOpen)

	rows, err := f.repo.ListUnboundEvidence(ctx, 100)
	if err != nil {
		t.Fatalf("ListUnboundEvidence: %v", err)
	}
	got := map[uint64]bool{}
	for _, r := range rows {
		got[r.IncidentID] = true
	}
	for _, id := range []uint64{2, 3, 4, 5, 6} {
		if !got[id] {
			t.Fatalf("证据 %d 应出现在未绑定集合里（现有：%v）", id, got)
		}
	}
	for _, id := range []uint64{1, 20, 21, 900} {
		if got[id] {
			t.Fatalf("id=%d 不该出现在未绑定集合里（resolved / 无 FA / 空族 / 症状行）", id)
		}
	}
	// 排序：first_fired_at, id 升序（截断时可复现）
	for i := 1; i < len(rows); i++ {
		if rows[i].FirstFiredAt.Before(rows[i-1].FirstFiredAt) {
			t.Fatal("ListUnboundEvidence 必须按 first_fired_at 升序返回")
		}
	}
}

// TestSymptomEvidenceRoundTrip 覆盖 ⑨：双向可查。
func TestSymptomEvidenceRoundTrip(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)}); err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	symptom := readSymptomRow(t, f.db, f.key)

	// ① 症状 → 全部成员
	evidence, err := f.repo.ListSymptomEvidence(f.ctx, symptom.ID, 200)
	if err != nil {
		t.Fatalf("ListSymptomEvidence: %v", err)
	}
	if len(evidence) != 6 {
		t.Fatalf("证据 = %d 条, want 6", len(evidence))
	}
	// ② 成员 → 所属症状
	parent, err := f.repo.GetSymptomOfEvidence(f.ctx, evidence[0].IncidentID)
	if err != nil {
		t.Fatalf("GetSymptomOfEvidence: %v", err)
	}
	if parent == nil || parent.ID != symptom.ID {
		t.Fatalf("成员 %d 的所属症状 = %+v, want id=%d", evidence[0].IncidentID, parent, symptom.ID)
	}
	if parent.FaID != f.faID || parent.FaultFamily != f.family {
		t.Fatalf("所属症状 fa/family = %d/%q", parent.FaID, parent.FaultFamily)
	}
	// ③ 普通设备告警 → (nil, nil) 而不是错误
	insertShadowIncident(t, f.db, 50, "mechops_camera_offline", ptrU64(f.faID), f.family, f.at)
	if got, err := f.repo.GetSymptomOfEvidence(f.ctx, 50); err != nil || got != nil {
		t.Fatalf("无父的证据 = (%v, %v), want (nil, nil)", got, err)
	}
	// ④ 不存在的 id 也不报错
	if got, err := f.repo.GetSymptomOfEvidence(f.ctx, 99999); err != nil || got != nil {
		t.Fatalf("不存在的 id = (%v, %v), want (nil, nil)", got, err)
	}
}

// TestCountOpenSymptoms 覆盖 ⑩。
func TestCountOpenSymptoms(t *testing.T) {
	t.Parallel()
	f := newSymptomFixture(t)
	if n, err := f.repo.CountOpenSymptoms(f.ctx); err != nil || n != 0 {
		t.Fatalf("空表 = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := f.repo.UpsertSymptoms(f.ctx, []biz.SymptomUpsert{f.upsert(f.ids, "P2", 3101)}); err != nil {
		t.Fatalf("UpsertSymptoms: %v", err)
	}
	if n, err := f.repo.CountOpenSymptoms(f.ctx); err != nil || n != 1 {
		t.Fatalf("= (%d, %v), want (1, nil)", n, err)
	}
	// 设备级告警不算症状
	insertShadowIncident(t, f.db, 50, "mechops_camera_offline", ptrU64(f.faID), f.family, f.at)
	if n, _ := f.repo.CountOpenSymptoms(f.ctx); n != 1 {
		t.Fatalf("= %d, want 1（设备级告警不是症状）", n)
	}
	// resolved 后归零
	row := readSymptomRow(t, f.db, f.key)
	if err := f.db.Table("alert_incidents").Where("id = ?", row.ID).
		Update("status", alertmodel.StatusResolved).Error; err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if n, _ := f.repo.CountOpenSymptoms(f.ctx); n != 0 {
		t.Fatalf("= %d, want 0", n)
	}
}
