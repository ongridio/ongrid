package mechops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// P2-2 / FR-204: /collect/health success rate + timeout rate
// ---------------------------------------------------------------------------

type healthCollectRepo struct {
	CollectRepo
	targets []*mechops.CollectTarget
	applied []TargetHealth
}

func (f *healthCollectRepo) TargetsByEdge(_ context.Context, edgeID uint64) ([]*mechops.CollectTarget, error) {
	out := make([]*mechops.CollectTarget, 0, len(f.targets))
	for _, t := range f.targets {
		if t.EdgeID == edgeID {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *healthCollectRepo) ApplyTargetHealth(_ context.Context, _ uint64, health []TargetHealth) error {
	f.applied = append(f.applied, health...)
	for _, h := range health {
		for _, t := range f.targets {
			if t.TargetKey == h.ID {
				t.State = h.State
				t.LastError = h.LastError
				t.LastFailureReason = h.FailureReason
			}
		}
	}
	return nil
}

func TestCollectHealthReportsSuccessAndTimeoutRates(t *testing.T) {
	repo := &healthCollectRepo{targets: []*mechops.CollectTarget{
		{ID: 1, EdgeID: 3, TargetKey: "cam-1", State: "running", Enabled: true},
		{ID: 2, EdgeID: 3, TargetKey: "cam-2", State: "running", Enabled: true},
	}}
	svc := New(Options{Collect: repo})
	fixed := time.Now()
	svc.collectHealth.now = func() time.Time { return fixed }

	// 2 ok, 1 timeout, 1 other failure in the window -> 50% success, 25% timeout.
	err := svc.IngestTargetHealth(context.Background(), 3, []TargetHealth{
		{ID: "cam-1", State: "running"},
		{ID: "cam-1", State: "running"},
		{ID: "cam-1", State: "failed", LastError: "i/o timeout"},
		{ID: "cam-1", State: "failed", LastError: "connection refused"},
	})
	if err != nil {
		t.Fatalf("IngestTargetHealth: %v", err)
	}
	edge := uint64(3)
	items, total, err := svc.CollectHealth(context.Background(), &edge)
	if err != nil {
		t.Fatalf("CollectHealth: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("items=%d total=%d, want 2", len(items), total)
	}
	got := items[0]
	if got.ObservedRounds != 4 {
		t.Fatalf("observed_rounds = %d, want 4", got.ObservedRounds)
	}
	if got.SuccessRatePct == nil || *got.SuccessRatePct != 50 {
		t.Fatalf("success_rate_pct = %v, want 50", got.SuccessRatePct)
	}
	if got.TimeoutRatePct == nil || *got.TimeoutRatePct != 25 {
		t.Fatalf("timeout_rate_pct = %v, want 25", got.TimeoutRatePct)
	}
	if got.LastFailureReason != FailureOffline {
		// FailureReasonForHealth classifies the last report (connection refused -> offline).
		t.Fatalf("last_failure_reason = %q, want %q", got.LastFailureReason, FailureOffline)
	}
	// No observations for cam-2 -> null rates, not 0%.
	if items[1].ObservedRounds != 0 || items[1].SuccessRatePct != nil || items[1].TimeoutRatePct != nil {
		t.Fatalf("no-data target should report nil rates: %+v", items[1])
	}
	// Outside the window -> no observations.
	windowTotal, _, _ := svc.collectHealth.rates(3, "cam-1", fixed.Add(2*CollectHealthWindow))
	if windowTotal != 0 {
		t.Fatalf("outside window observations = %d, want 0", windowTotal)
	}
}

// ---------------------------------------------------------------------------
// P2-4: target enable/disable keeps row, reconciles resource pointers
// ---------------------------------------------------------------------------

func (f *fakeCollectRepo) GetTarget(_ context.Context, id uint64) (*mechops.CollectTarget, error) {
	for _, list := range f.targets {
		for _, t := range list {
			if t.ID == id {
				return t, nil
			}
		}
	}
	return nil, errs.ErrNotFound
}

func (f *fakeCollectRepo) DeleteTarget(_ context.Context, id uint64) error {
	for edge, list := range f.targets {
		kept := make([]*mechops.CollectTarget, 0, len(list))
		for _, t := range list {
			if t.ID != id {
				kept = append(kept, t)
			}
		}
		f.targets[edge] = kept
	}
	return nil
}

func (f *fakeCollectRepo) UpdateTargetEnabled(_ context.Context, id uint64, enabled bool) error {
	for _, list := range f.targets {
		for _, t := range list {
			if t.ID == id {
				t.Enabled = enabled
				if !enabled {
					t.State = "stopped"
				}
				return nil
			}
		}
	}
	return errs.ErrNotFound
}

func (f *fakeCollectRepo) TargetsByResource(_ context.Context, resourceID uint64) ([]*mechops.CollectTarget, error) {
	var out []*mechops.CollectTarget
	for _, list := range f.targets {
		for _, t := range list {
			if t.ResourceID != nil && *t.ResourceID == resourceID {
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func TestTargetDisableAndDeleteReconcileResourcePointer(t *testing.T) {
	resRepo := newFakeResourceRepo()
	res := resRepo.add(&mechops.Resource{ResourceCode: "CAM-1", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	svc := New(Options{Collect: newFakeCollectRepo(), Resources: resRepo})
	repo := svc.dep.Collect.(*fakeCollectRepo)
	t1 := &mechops.CollectTarget{ID: 1, EdgeID: 3, ResourceID: &res.ID, TargetKey: "k1", Enabled: true, Generation: 7}
	t2 := &mechops.CollectTarget{ID: 2, EdgeID: 5, ResourceID: &res.ID, TargetKey: "k2", Enabled: true, Generation: 4}
	repo.targets[3] = []*mechops.CollectTarget{t1}
	repo.targets[5] = []*mechops.CollectTarget{t2}
	res.CollectTargetID = &t2.ID
	edge5 := uint64(5)
	res.EdgeID = &edge5

	ctx := context.Background()
	sc := superScope()

	// Deleting one of two targets keeps the pointer on the remaining live one.
	if err := svc.DeleteCollectTarget(ctx, sc, 2); err != nil {
		t.Fatalf("DeleteCollectTarget: %v", err)
	}
	if res.CollectTargetID == nil || *res.CollectTargetID != 1 || res.EdgeID == nil || *res.EdgeID != 3 {
		t.Fatalf("after delete pointer = (%v,%v), want (1,3)", res.CollectTargetID, res.EdgeID)
	}
	// Disabling the last target clears both pointers but keeps the row/generation.
	out, err := svc.SetCollectTargetEnabled(ctx, sc, 1, false)
	if err != nil {
		t.Fatalf("SetCollectTargetEnabled(false): %v", err)
	}
	if out == nil || out.Enabled || out.State != "stopped" {
		t.Fatalf("disabled target = %+v", out)
	}
	if out.Generation != 7 {
		t.Fatalf("generation = %d, want 7 (must be preserved)", out.Generation)
	}
	if res.CollectTargetID != nil || res.EdgeID != nil {
		t.Fatalf("disabled target still referenced: (%v,%v)", res.CollectTargetID, res.EdgeID)
	}
	// Re-enabling restores the pointer.
	if _, err := svc.SetCollectTargetEnabled(ctx, sc, 1, true); err != nil {
		t.Fatalf("SetCollectTargetEnabled(true): %v", err)
	}
	if res.CollectTargetID == nil || *res.CollectTargetID != 1 || res.EdgeID == nil || *res.EdgeID != 3 {
		t.Fatalf("after re-enable pointer = (%v,%v), want (1,3)", res.CollectTargetID, res.EdgeID)
	}
}

// ---------------------------------------------------------------------------
// P2-3: alert level notify channels
// ---------------------------------------------------------------------------

func TestParseLevelNotifyChannels(t *testing.T) {
	cases := []struct {
		raw     string
		wantAll bool
		wantIDs []uint64
	}{
		{"", true, nil},
		{"[]", true, nil},
		{`["*"]`, true, nil},
		{`["all"]`, true, nil},
		{`[2,5]`, false, []uint64{2, 5}},
		{`["3","7"]`, false, []uint64{3, 7}},
		{`["*",2]`, true, nil},
		{"not-json", true, nil},
	}
	for _, tc := range cases {
		all, ids := ParseLevelNotifyChannels(tc.raw)
		if all != tc.wantAll {
			t.Errorf("%q: all=%v, want %v", tc.raw, all, tc.wantAll)
		}
		if tc.wantAll {
			continue
		}
		if len(ids) != len(tc.wantIDs) {
			t.Errorf("%q: ids=%v, want %v", tc.raw, ids, tc.wantIDs)
			continue
		}
		for i := range ids {
			if ids[i] != tc.wantIDs[i] {
				t.Errorf("%q: ids=%v, want %v", tc.raw, ids, tc.wantIDs)
			}
		}
	}
}

func TestResolveLevelNotifyChannelsFallsBackToEnabled(t *testing.T) {
	types := &fakeTypeRepo{levels: []*mechops.AlertLevel{
		{LevelCode: "P1", NotifyChannelsJSON: `["*"]`, Enabled: true},
		{LevelCode: "P2", NotifyChannelsJSON: `[]`, Enabled: true},
		{LevelCode: "P3", NotifyChannelsJSON: `[9]`, Enabled: true},
		{LevelCode: "P4", NotifyChannelsJSON: `[5]`, Enabled: true},
	}}
	probe := &fakeNotifyProbe{channels: []NotifyChannelRow{
		{ID: 2, Enabled: true}, {ID: 5, Enabled: true},
	}}
	svc := New(Options{Types: types, NotifyProbe: probe})
	ctx := context.Background()

	for _, lv := range []string{"P1", "P2"} {
		got := svc.resolveLevelNotifyChannelIDs(ctx, lv)
		if len(got) != 2 || got[0] != 2 || got[1] != 5 {
			t.Fatalf("%s resolved channels = %v, want [2 5] (all enabled)", lv, got)
		}
	}
	// Explicit pin is intersected with enabled channels.
	if got := svc.resolveLevelNotifyChannelIDs(ctx, "P4"); len(got) != 1 || got[0] != 5 {
		t.Fatalf("P4 resolved channels = %v, want [5]", got)
	}
	// Pinned but disabled -> fall back to all enabled (never drop the alert).
	if got := svc.resolveLevelNotifyChannelIDs(ctx, "P3"); len(got) != 2 {
		t.Fatalf("P3 resolved channels = %v, want all enabled [2 5]", got)
	}
	// Unknown level behaves like an unconfigured level -> all enabled.
	if got := svc.resolveLevelNotifyChannelIDs(ctx, "P9"); len(got) != 2 {
		t.Fatalf("unknown level channels = %v, want all enabled [2 5]", got)
	}
	// No enabled channels at all -> nil (existing resolver decides, never empty pin).
	svc.dep.NotifyProbe = &fakeNotifyProbe{}
	if got := svc.resolveLevelNotifyChannelIDs(ctx, "P1"); got != nil {
		t.Fatalf("no enabled channels = %v, want nil", got)
	}
	svc.dep.NotifyProbe = nil
	if got := svc.resolveLevelNotifyChannelIDs(ctx, "P4"); len(got) != 1 || got[0] != 5 {
		t.Fatalf("explicit pin without probe = %v, want [5]", got)
	}
}

type captureNotify struct {
	calls int
	reqs  []NotifyRequest
}

func (c *captureNotify) Notify(_ context.Context, req NotifyRequest) (NotifyResult, error) {
	c.calls++
	c.reqs = append(c.reqs, req)
	return NotifyResult{Sent: 1}, nil
}

type notifyAlertStub struct {
	AlertRepo
	statePatches []IncidentStatePatch
}

func (s *notifyAlertStub) UpdateIncidentState(_ context.Context, _ uint64, p IncidentStatePatch) error {
	s.statePatches = append(s.statePatches, p)
	return nil
}

func TestNotifyIncidentUsesLevelChannelResolution(t *testing.T) {
	types := &fakeTypeRepo{levels: []*mechops.AlertLevel{
		{LevelCode: "P2", NameZh: "严重", Enabled: true, NotifyChannelsJSON: `["*"]`},
	}}
	probe := &fakeNotifyProbe{channels: []NotifyChannelRow{{ID: 2, Enabled: true}, {ID: 5, Enabled: true}}}
	notify := &captureNotify{}
	alerts := &notifyAlertStub{}
	svc := New(Options{Types: types, NotifyProbe: probe, Notify: notify, Alerts: alerts})
	row := &IncidentRow{
		ID: 10, Rule: "mechops_camera_offline", RuleName: "摄像机离线",
		Severity: "critical", Status: "open", Title: "摄像机离线",
		LabelsJSON: `{"mechops_level":"P2","mechops_template":"camera_offline"}`,
	}
	svc.notifyIncident(context.Background(), row, 0)
	if notify.calls != 1 {
		t.Fatalf("notify calls = %d, want 1", notify.calls)
	}
	got := notify.reqs[0].ChannelIDs
	if len(got) != 2 || got[0] != 2 || got[1] != 5 {
		t.Fatalf("ChannelIDs = %v, want [2 5] resolved from level P2", got)
	}
	if len(alerts.statePatches) != 1 || alerts.statePatches[0].LastNotified == nil {
		t.Fatalf("last_notified_at not stamped: %+v", alerts.statePatches)
	}
}

// ---------------------------------------------------------------------------
// P1 storm shaping regression (FR-306): <= StormMaxPerWindow new per window
// ---------------------------------------------------------------------------

func (f *evalAlertFake) UpdateIncidentState(_ context.Context, _ uint64, _ IncidentStatePatch) error {
	return nil
}

func TestEvaluateOnceStormShapingCapsNewIncidentsPerWindow(t *testing.T) {
	const total = 60
	ids := make([]uint64, 0, total)
	for i := 1; i <= total; i++ {
		ids = append(ids, uint64(i))
	}
	alerts := newEvalAlertFake(unreachableTemplate())
	notify := &captureNotify{}
	svc := New(Options{
		Config:    Config{StormMaxPerWindow: 50, StormWindowSeconds: 60},
		Alerts:    alerts,
		FA:        &evalFaFake{byResource: map[uint64]uint64{}},
		Resources: newFakeResourceRepo(),
		Metrics:   &evalMetricFake{series: seriesFor(ids...)},
		Notify:    notify,
	})
	if err := svc.EvaluateOnce(context.Background()); err != nil {
		t.Fatalf("EvaluateOnce: %v", err)
	}
	stats := svc.EvaluatorStats()
	if stats.Created != 50 {
		t.Fatalf("created = %d, want 50 (storm cap)", stats.Created)
	}
	if stats.StormSuppressed != 10 {
		t.Fatalf("storm_suppressed = %d, want 10", stats.StormSuppressed)
	}
	if got := len(alerts.allUpserts()); got != 50 {
		t.Fatalf("upserted incidents = %d, want 50 (suppressed are not written)", got)
	}
	if notify.calls != 50 {
		t.Fatalf("notifications = %d, want 50 (at most one per created incident)", notify.calls)
	}
}

// ---------------------------------------------------------------------------
// P2-9: level_code on IncidentRow
// ---------------------------------------------------------------------------

func TestIncidentLevelCodeDerivation(t *testing.T) {
	cases := []struct {
		labels, severity, want string
	}{
		{`{"mechops_level":"P1"}`, "critical", "P1"},
		{`{"mechops_priority":"P3"}`, "warning", "P3"},
		{`{}`, "critical", "P2"},
		{`{}`, "warning", "P3"},
		{`{"mechops_level":"bogus"}`, "warning", "P3"},
		{``, "info", "P4"},
	}
	for _, tc := range cases {
		if got := IncidentLevelCode(tc.labels, tc.severity); got != tc.want {
			t.Errorf("IncidentLevelCode(%s,%s) = %s, want %s", tc.labels, tc.severity, got, tc.want)
		}
	}
	row := toIncidentRowForTest(&IncidentRow{LabelsJSON: `{"mechops_level":"P1"}`, Severity: "critical"})
	if row != "P1" {
		t.Fatalf("row level = %q", row)
	}
}

// toIncidentRowForTest mirrors the store projection contract (store sets
// LevelCode from IncidentLevelCode); keeps the biz test independent of store.
func toIncidentRowForTest(r *IncidentRow) string {
	return IncidentLevelCode(r.LabelsJSON, r.Severity)
}

// ---------------------------------------------------------------------------
// P2-10: /diagnosis/impact requires an anchor and supports fa_id
// ---------------------------------------------------------------------------

func TestDiagnosisImpactRequiresAnchor(t *testing.T) {
	svc := newService(Options{Resources: &impactResourceRepo{}, Alerts: newFakeAlertRepo()})
	if _, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "", "", nil); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("no-anchor impact err = %v, want invalid argument", err)
	}
}

func TestDiagnosisImpactByFAExpandsMembers(t *testing.T) {
	res := newFakeResourceRepo()
	r1 := res.add(&mechops.Resource{ResourceCode: "CAM-1", ResourceType: "camera", SiteCode: "S1", SectionCode: "S01", Dom: "dom:1"}, mechops.LifecycleInService)
	r2 := res.add(&mechops.Resource{ResourceCode: "CAM-2", ResourceType: "camera", SiteCode: "S1", SectionCode: "S01", Dom: "dom:1"}, mechops.LifecycleInService)
	_ = res.add(&mechops.Resource{ResourceCode: "OTHER", ResourceType: "camera", SiteCode: "S1", SectionCode: "S01", Dom: "dom:1"}, mechops.LifecycleInService)
	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{FaCode: "FA-1", Dom: "dom:1", SectionCode: "S01", Enabled: true}
	if err := faRepo.CreateFA(context.Background(), fa); err != nil {
		t.Fatalf("CreateFA: %v", err)
	}
	_ = faRepo.AddMember(context.Background(), &mechops.FaMember{FaID: fa.ID, ResourceID: r1.ID, MemberRole: "required"})
	_ = faRepo.AddMember(context.Background(), &mechops.FaMember{FaID: fa.ID, ResourceID: r2.ID, MemberRole: "required"})

	svc := newService(Options{Resources: res, FA: faRepo, Alerts: newFakeAlertRepo()})
	view, err := svc.DiagnosisImpact(context.Background(), Scope{IsSuperuser: true}, "", "", nil, fa.ID)
	if err != nil {
		t.Fatalf("DiagnosisImpact(fa_id): %v", err)
	}
	if len(view.AffectedResources) != 2 {
		t.Fatalf("affected = %d, want 2 members of FA", len(view.AffectedResources))
	}
	if view.Total == nil || *view.Total != 2 {
		t.Fatalf("total = %v, want 2", view.Total)
	}
	found := false
	for _, id := range view.AffectedFAIDs {
		if id == fa.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("affected_fa_ids = %v, want to contain fa %d", view.AffectedFAIDs, fa.ID)
	}
	// Cross-domain fa_id must be refused.
	if _, err := svc.DiagnosisImpact(context.Background(), Scope{Domains: []string{"dom:other"}}, "", "", nil, fa.ID); err == nil {
		t.Fatal("cross-domain fa_id impact accepted")
	}
}

// ---------------------------------------------------------------------------
// P2-11: investigation with no report says no_report, not failed
// ---------------------------------------------------------------------------

type investigationAlertStub struct {
	AlertRepo
	inc *IncidentRow
}

func (s *investigationAlertStub) GetIncident(_ context.Context, _ uint64) (*IncidentRow, error) {
	return s.inc, nil
}
func (s *investigationAlertStub) ListEvents(_ context.Context, _ Page, _ uint64) ([]*AlertEventRow, int64, error) {
	return nil, 0, nil
}

func TestInvestigationNoReportStatus(t *testing.T) {
	res := newFakeResourceRepo()
	r := res.add(&mechops.Resource{ResourceCode: "CAM-1", Dom: "dom:1"}, mechops.LifecycleInService)
	inc := &IncidentRow{
		ID: 5, Rule: "mechops_camera_offline", Severity: "critical", Status: "open",
		LabelsJSON: `{"resource_id":"` + uitoa(r.ID) + `"}`,
	}
	svc := newService(Options{Resources: res, Alerts: &investigationAlertStub{inc: inc}})
	out, err := svc.Investigation(context.Background(), Scope{IsSuperuser: true}, inc.ID)
	if err != nil {
		t.Fatalf("Investigation: %v", err)
	}
	if out.Status != "no_report" {
		t.Fatalf("status = %q, want no_report（没做过 AI 调查不是系统失败）", out.Status)
	}
}

// ---------------------------------------------------------------------------
// P2-13: escalation merges labels instead of dropping mechops_template
// ---------------------------------------------------------------------------

type escalationAlertStub struct {
	AlertRepo
	inc        *IncidentRow
	lastLabels string
}

func (s *escalationAlertStub) GetIncident(_ context.Context, id uint64) (*IncidentRow, error) {
	if s.inc != nil && s.inc.ID == id {
		return s.inc, nil
	}
	return nil, errs.ErrNotFound
}
func (s *escalationAlertStub) UpdateIncidentLevel(_ context.Context, id uint64, _ string, _ string, labelsJSON string) error {
	s.lastLabels = labelsJSON
	if s.inc != nil {
		s.inc.LabelsJSON = labelsJSON
	}
	return nil
}
func (s *escalationAlertStub) AppendEvent(_ context.Context, _ *AlertEventRow) error { return nil }
func (s *escalationAlertStub) UpsertScope(_ context.Context, _ []*mechops.AlertScope) error {
	return nil
}

func TestEscalateIncidentPreservesExistingLabels(t *testing.T) {
	res := newFakeResourceRepo()
	r := res.add(&mechops.Resource{ResourceCode: "CAM-1", Dom: "dom:1"}, mechops.LifecycleInService)
	alerts := &escalationAlertStub{}
	inc := &IncidentRow{
		ID: 9, Rule: "mechops_camera_offline", Severity: "critical", Status: "open", Title: "t",
		LabelsJSON: `{"resource_id":"` + uitoa(r.ID) + `","mechops_level":"P2","mechops_priority":"P2","mechops_template":"camera_offline","custom_key":"keep-me"}`,
	}
	alerts.inc = inc
	svc := newService(Options{Resources: res, Alerts: alerts})
	if _, err := svc.escalateIncident(context.Background(), inc, "P1", "auto", "system", nil); err != nil {
		t.Fatalf("escalateIncident: %v", err)
	}
	labels := LabelsFromJSON(alerts.lastLabels)
	if labels["mechops_level"] != "P1" || labels["mechops_priority"] != "P1" {
		t.Fatalf("level labels not updated: %v", labels)
	}
	if labels["mechops_template"] != "camera_offline" {
		t.Fatalf("mechops_template lost after escalation: %v", labels)
	}
	if labels["custom_key"] != "keep-me" || labels["resource_id"] == "" {
		t.Fatalf("existing labels lost after escalation: %v", labels)
	}
}

// ---------------------------------------------------------------------------
// P2-8: /orders/{id}/assign rejects on_duty=false
// ---------------------------------------------------------------------------

func TestAssignOrderRejectsOffDutyTechnician(t *testing.T) {
	h := newDispatchHarness(t)
	_, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techOff, "")
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("assign off-duty err = %v, want invalid argument (400)", err)
	}
	if !strings.Contains(err.Error(), "off duty") {
		t.Fatalf("error should explain off duty: %v", err)
	}
	if h.order.Status != mechops.OrderPending {
		t.Fatalf("order status = %s, want pending", h.order.Status)
	}
}

// ---------------------------------------------------------------------------
// P2-7: review rate (biz)
// ---------------------------------------------------------------------------

type reviewRateOrderStub struct {
	OrderRepo
	counts bizCounts
	lastQ  ListOrdersQuery
}

type bizCounts = OrderReviewRateCounts

func (s *reviewRateOrderStub) OrderReviewRate(_ context.Context, q ListOrdersQuery, _ time.Time) (OrderReviewRateCounts, error) {
	s.lastQ = q
	return s.counts, nil
}

func TestOrderReviewRateView(t *testing.T) {
	stub := &reviewRateOrderStub{counts: OrderReviewRateCounts{
		Total: 4, Reviewed: 2, OverdueUnreviewed: 1, PendingReview: 1,
	}}
	svc := newService(Options{Orders: stub})
	view, err := svc.OrderReviewRate(context.Background(), Scope{Domains: []string{"dom:1"}}, OrderListFilter{SectionCode: "S01"})
	if err != nil {
		t.Fatalf("OrderReviewRate: %v", err)
	}
	if view.TotalOrders != 4 || view.ReviewedOrders != 2 || view.OverdueUnreviewed != 1 {
		t.Fatalf("view counts = %+v", view)
	}
	if view.ReviewRate == nil || *view.ReviewRate != 0.5 || view.ReviewRatePct == nil || *view.ReviewRatePct != 50 {
		t.Fatalf("rate = %v / %v, want 0.5 / 50", view.ReviewRate, view.ReviewRatePct)
	}
	if len(stub.lastQ.Domains) != 1 || stub.lastQ.Domains[0] != "dom:1" || stub.lastQ.SectionCode != "S01" {
		t.Fatalf("domain/filter not pushed down: %+v", stub.lastQ)
	}
	// Empty domain -> null rate, not 0.
	stub.counts = OrderReviewRateCounts{}
	empty, err := svc.OrderReviewRate(context.Background(), Scope{IsSuperuser: true}, OrderListFilter{})
	if err != nil {
		t.Fatalf("OrderReviewRate empty: %v", err)
	}
	if empty.ReviewRate != nil || empty.ReviewRatePct != nil {
		t.Fatalf("empty domain rate = %v/%v, want nil/nil", empty.ReviewRate, empty.ReviewRatePct)
	}
}
