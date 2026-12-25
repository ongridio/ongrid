package store

// T-18 正式版：**三层贯通**验收（真 SQLite + 真 store + 真 biz）。
//
// 为什么必须有一份不带 fake 的用例：T-55 的教训是"各层各用一份 fake，缝从来没被
// 同时穿过"。本文件的每一行都是
//
//	真实 SQLite（newLedgerDB：mechops Migrate + alert Migrate）
//	  → 真实 store.Repo（UpsertIncidents / UpsertSymptoms / ReconcileSymptoms /
//	    ScanSymptomConvergence / ScanShadow）
//	    → 真实 biz.Service（AggregateSymptomsOnce / ReconcileSymptomsOnce /
//	      SymptomShadowReport）
//
// 覆盖：
//	验收 ①  6 条设备告警 → **1 条** scope_type='fa' 的症状行 + 6 条 parent_id 指向它
//	验收 ④  正式口径 formal.ratio ≈ 6，且影子口径不被症状行污染
//	状态收敛 全部恢复 → resolved；同一设备再坏 → reopen 复用同一行
//	双向追溯 症状 → 6 条证据；任取一条证据 → 能找回所属症状

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// formalFixture 是一次完整的三层贯通夹具。
type formalFixture struct {
	db          *gorm.DB
	repo        *Repo
	svc         *biz.Service
	ctx         context.Context
	at          time.Time
	faID        uint64
	family      string
	keys        []string
	incidentIDs []uint64
}

// newFormalFixture 用**真实的写入口**（UpsertIncidents）造 6 条设备级告警，
// 并补上投影行（生产上由 projection loop 每 2s 做一次）。
func newFormalFixture(t *testing.T) *formalFixture {
	t.Helper()
	db := newLedgerDB(t)
	repo := New(db)
	ctx := context.Background()
	at := time.Now().Truncate(time.Second)
	f := &formalFixture{
		db: db, repo: repo, ctx: ctx, at: at,
		faID: 12, family: biz.FaultFamilyUnreachable,
	}
	faID := f.faID
	batch := make([]*biz.IncidentUpsert, 0, 6)
	for i := uint64(1); i <= 6; i++ {
		resourceID := 3100 + i
		key := biz.DedupeKey("server_unreachable", resourceID)
		f.keys = append(f.keys, key)
		batch = append(batch, &biz.IncidentUpsert{
			DedupeKey: key, RuleKey: "mechops_server_unreachable", RuleName: "服务器不可达",
			Severity: "critical", LevelCode: "P1", ResourceID: resourceID,
			Title: "服务器不可达", Summary: "probe failed",
			LabelsJSON: `{"resource_id":"` + uitoa(resourceID) + `","mechops_priority":"P1","mechops_level":"P1"}`,
			FiredAt:    at.Add(time.Duration(i) * time.Second),
			FaScope:    biz.FaAttribution{Resolved: true, FaID: &faID, Family: f.family},
		})
	}
	writes, err := repo.UpsertIncidents(ctx, batch)
	if err != nil {
		t.Fatalf("UpsertIncidents: %v", err)
	}
	for _, w := range writes {
		f.incidentIDs = append(f.incidentIDs, w.Row.ID)
	}
	// 投影行（ScanShadow 是 INNER JOIN mechops_alert_scope，没有它影子报表看不见）
	for i, id := range f.incidentIDs {
		insertShadowScope(t, db, id, uint64(3101+i), "S01", "dom:1", "P1")
	}
	f.svc = biz.New(biz.Options{
		Config:   biz.Config{SymptomWrite: true},
		Symptoms: repo,
	})
	return f
}

// symptomIDs 返回库里全部症状行的 id。
func (f *formalFixture) symptomIDs(t *testing.T) []uint64 {
	t.Helper()
	var ids []uint64
	if err := f.db.Table("alert_incidents").
		Where("scope_type = ?", biz.SymptomScopeTypeFA).
		Order("id ASC").Pluck("id", &ids).Error; err != nil {
		t.Fatalf("pluck symptom ids: %v", err)
	}
	return ids
}

// TestFormalEndToEndSixToOne 是验收 ① + ④ 的贯通断言。
func TestFormalEndToEndSixToOne(t *testing.T) {
	t.Parallel()
	f := newFormalFixture(t)

	// ---- Pass A：6 条 → 1 条 ----
	res, err := f.svc.AggregateSymptomsOnce(f.ctx, f.at.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Groups != 1 || res.Created != 1 {
		t.Fatalf("groups=%d created=%d, want 1/1", res.Groups, res.Created)
	}
	ids := f.symptomIDs(t)
	if len(ids) != 1 {
		t.Fatalf("scope_type='fa' 的行 = %d 条, want 1（6 条设备告警必须聚成 1 条症状）", len(ids))
	}
	symptomID := ids[0]

	// 6 条证据都指向它
	var bound int64
	if err := f.db.Table("alert_incidents").Where("parent_id = ?", symptomID).Count(&bound).Error; err != nil {
		t.Fatalf("count bound: %v", err)
	}
	if bound != 6 {
		t.Fatalf("证据 = %d 条, want 6", bound)
	}
	// 症状行自身的形状
	var symptom alertmodel.Incident
	if err := f.db.Where("id = ?", symptomID).First(&symptom).Error; err != nil {
		t.Fatalf("读症状: %v", err)
	}
	if symptom.Rule != biz.SymptomRuleKey || symptom.ScopeType != biz.SymptomScopeTypeFA {
		t.Fatalf("rule/scope_type = %q/%q", symptom.Rule, symptom.ScopeType)
	}
	if symptom.ParentID != nil {
		t.Fatal("症状行的 parent_id 必须是 NULL")
	}
	if symptom.FaID == nil || *symptom.FaID != f.faID {
		t.Fatalf("fa_id = %v, want %d", symptom.FaID, f.faID)
	}

	// ---- 双向追溯 ----
	evidence, err := f.repo.ListSymptomEvidence(f.ctx, symptomID, 100)
	if err != nil {
		t.Fatalf("ListSymptomEvidence: %v", err)
	}
	if len(evidence) != 6 {
		t.Fatalf("症状 → 证据 = %d 条, want 6", len(evidence))
	}
	back, err := f.repo.GetSymptomOfEvidence(f.ctx, evidence[0].IncidentID)
	if err != nil || back == nil || back.ID != symptomID {
		t.Fatalf("证据 → 症状 = (%v, %v), want id=%d", back, err, symptomID)
	}

	// ---- formal（事实口径）与 convergence（影子口径）并列 ----
	report, err := f.svc.SymptomShadowReport(f.ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: f.at.Add(-time.Hour), To: f.at.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Formal.Symptoms != 1 || report.Formal.Evidence != 6 {
		t.Fatalf("formal = %d 症状 / %d 证据, want 1/6", report.Formal.Symptoms, report.Formal.Evidence)
	}
	if report.Formal.Ratio == nil || *report.Formal.Ratio != 6 {
		t.Fatalf("formal.ratio = %v, want 6", report.Formal.Ratio)
	}
	if len(report.Formal.ByFamily) != 1 || report.Formal.ByFamily[0].FaultFamily != f.family {
		t.Fatalf("formal.by_family = %+v, want 1 行 %q", report.Formal.ByFamily, f.family)
	}
	if report.Formal.P1Symptoms != 1 {
		t.Fatalf("formal.p1_symptoms = %d, want 1", report.Formal.P1Symptoms)
	}
	// 影子口径**不被症状行污染**：incidents 仍是 6（不是 7），groups 仍是 1。
	if report.Convergence.Incidents != 6 {
		t.Fatalf("影子 incidents = %d, want 6（症状行不得进影子分子分母）",
			report.Convergence.Incidents)
	}
	if report.Convergence.Groups != 1 {
		t.Fatalf("影子 groups = %d, want 1", report.Convergence.Groups)
	}
	if report.Convergence.FaScopedRatio == nil || *report.Convergence.FaScopedRatio != 6 {
		t.Fatalf("影子 fa_scoped_ratio = %v, want 6（症状行若被数进去会掉到 3.x）",
			report.Convergence.FaScopedRatio)
	}
}

// TestFormalEndToEndResolveAndReopen 走完"全部恢复 → resolved → 再坏 → reopen"。
func TestFormalEndToEndResolveAndReopen(t *testing.T) {
	t.Parallel()
	f := newFormalFixture(t)
	if _, err := f.svc.AggregateSymptomsOnce(f.ctx, f.at.Add(time.Minute)); err != nil {
		t.Fatalf("Pass A: %v", err)
	}
	ids := f.symptomIDs(t)
	if len(ids) != 1 {
		t.Fatalf("症状行 = %d, want 1", len(ids))
	}
	symptomID := ids[0]

	// ---- 子告警全部恢复（走 evaluator 的真实入口 ResolveByDedupeKey）----
	for _, key := range f.keys {
		if _, err := f.repo.ResolveByDedupeKey(f.ctx, key, f.at.Add(2*time.Minute)); err != nil {
			t.Fatalf("ResolveByDedupeKey(%q): %v", key, err)
		}
	}
	recon, err := f.svc.ReconcileSymptomsOnce(f.ctx)
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if recon.Resolved != 1 {
		t.Fatalf("resolved = %d, want 1（全部证据恢复后症状必须收敛）", recon.Resolved)
	}
	var symptom alertmodel.Incident
	if err := f.db.Where("id = ?", symptomID).First(&symptom).Error; err != nil {
		t.Fatalf("读症状: %v", err)
	}
	if symptom.Status != alertmodel.StatusResolved {
		t.Fatalf("status = %q, want resolved", symptom.Status)
	}

	// ---- 同一台设备重新坏：走真实的 UpsertIncidents reopen 分支 ----
	faID := f.faID
	refireAt := symptom.ResolvedAt.Add(5 * time.Minute)
	if _, err := f.repo.UpsertIncidents(f.ctx, []*biz.IncidentUpsert{{
		DedupeKey: f.keys[0], RuleKey: "mechops_server_unreachable", RuleName: "服务器不可达",
		Severity: "critical", LevelCode: "P1", ResourceID: 3101,
		Title: "服务器不可达", Summary: "probe failed again",
		LabelsJSON: `{"resource_id":"3101","mechops_priority":"P1","mechops_level":"P1"}`,
		FiredAt:    refireAt,
		FaScope:    biz.FaAttribution{Resolved: true, FaID: &faID, Family: f.family},
	}}); err != nil {
		t.Fatalf("再次 UpsertIncidents: %v", err)
	}
	if _, err := f.svc.ReconcileSymptomsOnce(f.ctx); err != nil {
		t.Fatalf("ReconcileSymptomsOnce(重开): %v", err)
	}
	var reopened alertmodel.Incident
	if err := f.db.Where("id = ?", symptomID).First(&reopened).Error; err != nil {
		t.Fatalf("读症状: %v", err)
	}
	if reopened.Status != alertmodel.StatusOpen {
		t.Fatalf("status = %q, want open（新证据必须重开）", reopened.Status)
	}
	if reopened.ResolvedAt != nil {
		t.Fatal("重开后 resolved_at 必须清空")
	}
	if !reopened.FirstFiredAt.Equal(refireAt) {
		t.Fatalf("first_fired_at = %s, want %s（重置为新证据的时间）", reopened.FirstFiredAt, refireAt)
	}
	// 行数不变：重开复用同一行，不新建。
	if got := f.symptomIDs(t); len(got) != 1 || got[0] != symptomID {
		t.Fatalf("症状行 = %v, want 只有 [%d]（重开不新建）", got, symptomID)
	}
}

// TestFormalEndToEndSwitchOffStaysEmpty：开关关掉时 Pass A 一条都不建，但报表
// 仍然能出（formal.symptoms=0、ratio=null）—— 空报表不等于"接口不可用"。
func TestFormalEndToEndSwitchOffStaysEmpty(t *testing.T) {
	t.Parallel()
	f := newFormalFixture(t)
	svc := biz.New(biz.Options{Symptoms: f.repo}) // SymptomWrite 默认 false
	res, err := svc.AggregateSymptomsOnce(f.ctx, f.at.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Created != 0 || len(f.symptomIDs(t)) != 0 {
		t.Fatal("开关关掉时不该建症状行")
	}
	report, err := svc.SymptomShadowReport(f.ctx, biz.Scope{IsSuperuser: true}, biz.ShadowQuery{
		From: f.at.Add(-time.Hour), To: f.at.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("SymptomShadowReport: %v", err)
	}
	if report.Formal.Symptoms != 0 {
		t.Fatalf("formal.symptoms = %d, want 0", report.Formal.Symptoms)
	}
	if report.Formal.Ratio != nil {
		t.Fatalf("空 formal.ratio = %v, want null", *report.Formal.Ratio)
	}
	// 影子口径仍然看到 6 条设备告警（症状没建不影响预测口径）。
	if report.Convergence.Incidents != 6 {
		t.Fatalf("影子 incidents = %d, want 6", report.Convergence.Incidents)
	}
}
