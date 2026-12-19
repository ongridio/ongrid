package mechops

// ---------------------------------------------------------------------------
// PRD-001 v1.1 A 组缺陷修复回归（D-05 / D-06 / D-08 / D-09 / D-10 / D-11 / N-01）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// D-05: duplicate resource_code / site_code → structured 409, no SQL leakage
// ---------------------------------------------------------------------------

type aDupResourceRepo struct {
	*fakeResourceRepo
	createErr error
}

func (f *aDupResourceRepo) CreateResource(_ context.Context, _ *mechops.Resource) error {
	return f.createErr
}

type aDupSiteRepo struct {
	*fakeSiteRepo
	createErr error
}

func (f *aDupSiteRepo) CreateSite(_ context.Context, _ *mechops.Site) error {
	return f.createErr
}

func (f *aDupSiteRepo) GetSiteByCode(_ context.Context, code string) (*mechops.Site, error) {
	for _, s := range f.fakeSiteRepo.sites {
		if s.SiteCode == code {
			return s, nil
		}
	}
	return nil, errs.ErrNotFound
}

func TestD05CreateResourceDuplicateReturnsStructuredConflict(t *testing.T) {
	h := newS0Service(t)
	existing := h.resources.add(&mechops.Resource{
		ResourceCode: "DUP-RES", Name: "existing", ResourceType: "camera",
		SiteID: 1, SectionCode: "SEC-1", Dom: "dom-a",
	}, "")
	repo := &aDupResourceRepo{
		fakeResourceRepo: h.resources,
		// Simulate MySQL 1062 leaking table/index names through the store layer.
		createErr: fmt.Errorf("%w: Error 1062 (23000): Duplicate entry 'DUP-RES-0' for key 'mechops_resources.uk_res_code'", errs.ErrConflict),
	}
	h.svc.dep.Resources = repo

	_, err := h.svc.CreateResource(context.Background(), superScope(), &mechops.Resource{
		ResourceCode: "DUP-RES", Name: "new", ResourceType: "camera", SiteID: 1,
	})
	if err == nil {
		t.Fatal("duplicate resource_code was accepted")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want it to map to errs.ErrConflict (409)", err)
	}
	var cc *CodeConflictError
	if !errors.As(err, &cc) {
		t.Fatalf("err = %T %v, want *CodeConflictError", err, err)
	}
	if cc.Kind != "resource" || cc.ExistingID != existing.ID || cc.Code != "DUP-RES" {
		t.Fatalf("conflict = %+v, want existing id=%d code=DUP-RES", cc, existing.ID)
	}
	if msg := err.Error(); strings.Contains(msg, "1062") || strings.Contains(msg, "uk_res_code") ||
		strings.Contains(msg, "mechops_resources") || strings.Contains(msg, "Duplicate entry") {
		t.Fatalf("conflict message leaks SQL/schema text: %q", msg)
	}
	details, ok := cc.ErrorDetail().(map[string]any)
	if !ok {
		t.Fatalf("ErrorDetail = %T", cc.ErrorDetail())
	}
	if details["resource_id"] != existing.ID || details["resource_code"] != "DUP-RES" {
		t.Fatalf("details = %v, want resource_id/resource_code of the existing row", details)
	}
	// ImportResources keys "skipped" off isDuplicate; the structured error must
	// still be recognised as a duplicate.
	if !isDuplicate(err) {
		t.Fatal("isDuplicate(codeConflict) = false; import skip/retry logic would treat it as a hard failure")
	}
}

func TestD05CreateSiteDuplicateReturnsStructuredConflict(t *testing.T) {
	h := newS0Service(t)
	existing := &mechops.Site{ID: 9, SiteCode: "DUP-SITE", SiteType: mechops.SiteTypeTunnel, Dom: "dom-a", NameZh: "x"}
	h.sites.sites[existing.ID] = existing
	repo := &aDupSiteRepo{
		fakeSiteRepo: h.sites,
		createErr:    fmt.Errorf("%w: Error 1062 (23000): Duplicate entry 'DUP-SITE-0' for key 'mechops_sites.uk_sites_code'", errs.ErrConflict),
	}
	h.svc.dep.Sites = repo

	_, err := h.svc.CreateSite(context.Background(), superScope(), &mechops.Site{
		SiteCode: "DUP-SITE", NameZh: "dup", SiteType: mechops.SiteTypeTunnel,
	})
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want errs.ErrConflict", err)
	}
	var cc *CodeConflictError
	if !errors.As(err, &cc) {
		t.Fatalf("err = %T %v, want *CodeConflictError", err, err)
	}
	if cc.Kind != "site" || cc.ExistingID != existing.ID || cc.Code != "DUP-SITE" {
		t.Fatalf("conflict = %+v, want existing site id=%d", cc, existing.ID)
	}
	if msg := err.Error(); strings.Contains(msg, "1062") || strings.Contains(msg, "uk_sites_code") ||
		strings.Contains(msg, "mechops_sites") || strings.Contains(msg, "Duplicate entry") {
		t.Fatalf("conflict message leaks SQL/schema text: %q", msg)
	}
	details, _ := cc.ErrorDetail().(map[string]any)
	if details["site_id"] != existing.ID || details["site_code"] != "DUP-SITE" {
		t.Fatalf("details = %v, want site_id/site_code", details)
	}
}

// ---------------------------------------------------------------------------
// D-06: replace releases the old device from the FA member table
// ---------------------------------------------------------------------------

func TestD06ReplaceRemovesOldMemberFromFAs(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-D06", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	oldRes := h.resources.add(&mechops.Resource{
		ResourceCode: "D06-OLD", Name: "old", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	newRes := h.resources.add(&mechops.Resource{
		ResourceCode: "D06-NEW", Name: "new", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInstalled)
	if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{
		ResourceID: oldRes.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	}); err != nil {
		t.Fatalf("add old: %v", err)
	}
	change, err := h.svc.CreateAssetChange(ctx, superScope(), oldRes.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &newRes.ID, Reason: "更换",
	})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if _, err := h.fa.GetMember(ctx, fa.ID, oldRes.ID); err == nil {
		t.Fatal("old resource is still a member after replace (D-06)")
	}
	if _, err := h.fa.GetMember(ctx, fa.ID, newRes.ID); err != nil {
		t.Fatalf("new resource did not inherit the membership: %v", err)
	}
	if count, _ := h.fa.CountMembers(ctx, fa.ID); count != 1 {
		t.Fatalf("member count = %d, want 1 (old released, new added)", count)
	}
	if !strings.Contains(change.Reason, "released old memberships") {
		t.Fatalf("change reason = %q, want it to mention released old memberships", change.Reason)
	}
}

func TestD06ReplaceKeepsOldMemberWhenFloorWouldBreak(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-D06-FLOOR", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 2,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	oldRes := h.resources.add(&mechops.Resource{
		ResourceCode: "D06F-OLD", Name: "old", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	newRes := h.resources.add(&mechops.Resource{
		ResourceCode: "D06F-NEW", Name: "new", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInstalled)
	for _, rid := range []uint64{oldRes.ID, newRes.ID} {
		if _, err := h.svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{
			ResourceID: rid, MemberRole: mechops.FaMemberRequired, Weight: 1,
		}); err != nil {
			t.Fatalf("add %d: %v", rid, err)
		}
	}
	change, err := h.svc.CreateAssetChange(ctx, superScope(), oldRes.ID, &AssetChangeInput{
		ChangeType: mechops.AssetChangeReplace, NewResourceID: &newRes.ID, Reason: "更换",
	})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	// Removing old would leave 1 < min_required(2): it must be kept and noted.
	if _, err := h.fa.GetMember(ctx, fa.ID, oldRes.ID); err != nil {
		t.Fatalf("old member was removed below min_required: %v", err)
	}
	if !strings.Contains(change.Reason, "old member kept") {
		t.Fatalf("reason = %q, want skipped note for the kept old member", change.Reason)
	}
}

// ---------------------------------------------------------------------------
// D-09: retiring requires a non-empty (trimmed) reason
// ---------------------------------------------------------------------------

func TestD09RetireRequiresReason(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	res := h.resources.add(&mechops.Resource{
		ResourceCode: "D09-1", Name: "r", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		Status: mechops.StatusOnline, Enabled: true,
	}, mechops.LifecycleInService)
	for _, reason := range []string{"", "   ", "\t\n "} {
		_, err := h.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{
			LifecycleState: mechops.LifecycleRetired, Reason: reason,
		})
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("reason=%q err = %v, want invalid_argument", reason, err)
		}
	}
	if row := h.resources.byID[res.ID]; row.LifecycleState != mechops.LifecycleInService || h.resources.retired[res.ID] {
		t.Fatalf("resource changed despite invalid retire request: %+v retired=%v", row, h.resources.retired[res.ID])
	}
	if _, err := h.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleRetired, Reason: "   ",
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("whitespace reason err = %v, want invalid_argument", err)
	}
	if _, err := h.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleRetired, Reason: "到期报废",
	}); err != nil {
		t.Fatalf("retire with reason: %v", err)
	}
	// Non-retired moves remain reason-optional.
	res2 := h.resources.add(&mechops.Resource{
		ResourceCode: "D09-2", Name: "r2", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	if _, err := h.svc.SetResourceLifecycle(ctx, superScope(), res2.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleMaintenance,
	}); err != nil {
		t.Fatalf("maintenance without reason must stay allowed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// D-08: FA state history read use case
// ---------------------------------------------------------------------------

type aFixHistoryRepo struct {
	FAStateHistoryRepo
	rows       []*mechops.FaStateHistory
	windowRows []*mechops.FaStateHistory
	byFA       map[uint64][]*mechops.FaStateHistory
	gotLimit   int
	gotFaID    uint64
}

func (f *aFixHistoryRepo) ListFAStateHistory(_ context.Context, faID uint64, limit int) ([]*mechops.FaStateHistory, error) {
	f.gotFaID, f.gotLimit = faID, limit
	return f.rows, nil
}

func (f *aFixHistoryRepo) ListFAStateHistoryWindow(_ context.Context, faID uint64, _, _ time.Time) ([]*mechops.FaStateHistory, error) {
	if f.byFA != nil {
		return f.byFA[faID], nil
	}
	return f.windowRows, nil
}

func TestD08ListFAStateHistory(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	fa, err := h.svc.CreateFA(ctx, superScope(), &mechops.FunctionalAsset{
		FaCode: "FA-D08", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, MinRequired: 1,
	})
	if err != nil {
		t.Fatalf("create fa: %v", err)
	}
	hist := &aFixHistoryRepo{rows: []*mechops.FaStateHistory{
		{ID: 2, FunctionalAssetID: fa.ID, FromState: "down", ToState: "normal", Reason: "all_normal"},
		{ID: 1, FunctionalAssetID: fa.ID, FromState: "", ToState: "down", Reason: "required_unavailable"},
	}}
	h.svc.dep.FAStateHistory = hist

	rows, err := h.svc.ListFAStateHistory(ctx, superScope(), fa.ID, 0)
	if err != nil {
		t.Fatalf("ListFAStateHistory: %v", err)
	}
	if len(rows) != 2 || hist.gotFaID != fa.ID || hist.gotLimit != 50 {
		t.Fatalf("rows=%d faID=%d limit=%d, want 2/faID/default 50", len(rows), hist.gotFaID, hist.gotLimit)
	}
	if _, err := h.svc.ListFAStateHistory(ctx, superScope(), fa.ID, 999); err != nil {
		t.Fatalf("limit clamp: %v", err)
	}
	if hist.gotLimit != 200 {
		t.Fatalf("limit = %d, want clamped 200", hist.gotLimit)
	}
	// Domain check same as GET /fa/{id}.
	foreign := Scope{UserID: 3, Role: RoleViewer, Domains: []string{"dom-b"}}
	if _, err := h.svc.ListFAStateHistory(ctx, foreign, fa.ID, 10); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("foreign domain err = %v, want forbidden", err)
	}
	// Empty history returns an empty slice, not nil/error.
	hist.rows = nil
	rows, err = h.svc.ListFAStateHistory(ctx, superScope(), fa.ID, 10)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("empty history = %v err=%v, want []", rows, err)
	}
}

// ---------------------------------------------------------------------------
// D-10: screen KPI additions + site filter + screen/fas validation
// ---------------------------------------------------------------------------

type aFixStatusRepo struct {
	StatusRepo
	rows           []*mechops.StatusSummary
	siteRows       []*mechops.StatusSummary
	gotSiteIDs     []uint64
	gotSectionCode string
	siteCalls      int
}

func (f *aFixStatusRepo) ListSummary(context.Context, []string, string) ([]*mechops.StatusSummary, error) {
	return f.rows, nil
}

func (f *aFixStatusRepo) ListSummaryForSites(_ context.Context, _ []string, sectionCode string, siteIDs []uint64) ([]*mechops.StatusSummary, error) {
	f.siteCalls++
	f.gotSectionCode = sectionCode
	f.gotSiteIDs = append([]uint64(nil), siteIDs...)
	return f.siteRows, nil
}

func (f *aFixStatusRepo) SummaryComputedAt(context.Context) (time.Time, error) {
	return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), nil
}

type aFixFaRepo struct {
	FaRepo
	fas        []*mechops.FunctionalAsset
	states     map[string]int64
	listCalls  int
	countCalls int
	gotListQ   FaQuery
	gotCountQ  FaQuery
}

func (f *aFixFaRepo) ListFAs(_ context.Context, q FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	f.listCalls++
	f.gotListQ = q
	out := make([]*mechops.FunctionalAsset, 0, len(f.fas))
	for _, fa := range f.fas {
		if q.Level > 0 && fa.FaLevel != q.Level {
			continue
		}
		if q.State != "" && fa.State != q.State {
			continue
		}
		if len(q.SiteIDs) > 0 && !containsU64(q.SiteIDs, fa.SiteID) {
			continue
		}
		out = append(out, fa)
	}
	return out, int64(len(out)), nil
}

func (f *aFixFaRepo) ListMembersByFAIDs(context.Context, []uint64) ([]*mechops.FaMember, error) {
	return nil, nil
}

func (f *aFixFaRepo) CountFAStates(_ context.Context, q FaQuery) (map[string]int64, error) {
	f.countCalls++
	f.gotCountQ = q
	return f.states, nil
}

func containsU64(xs []uint64, v uint64) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

type aFixSiteRepo struct {
	SiteRepo
	sites []*mechops.Site
}

func (f *aFixSiteRepo) SiteParentIndex(context.Context, []string) ([]SiteParentRow, error) {
	out := make([]SiteParentRow, 0, len(f.sites))
	for _, s := range f.sites {
		out = append(out, SiteParentRow{ID: s.ID, ParentID: s.ParentID, SiteCode: s.SiteCode})
	}
	return out, nil
}

func (f *aFixSiteRepo) ListScreenSites(context.Context, []string, string, int) ([]ScreenSiteRow, int64, error) {
	return nil, 0, nil
}

type aFixViewRepo struct{ ViewRepo }

func (f *aFixViewRepo) GetViewByCode(context.Context, string) (*mechops.ViewTemplate, error) {
	return nil, errs.ErrNotFound
}

type aFixAlertRepo struct{ AlertRepo }

func (f *aFixAlertRepo) ListIncidents(context.Context, IncidentQuery) ([]*IncidentRow, int64, error) {
	return nil, 0, nil
}

type aFixOrderRepo struct{ OrderRepo }

func (f *aFixOrderRepo) ListOrders(context.Context, ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	return nil, 0, nil
}

type aFixSymptomRepo struct {
	SymptomRepo
	total  int64
	calls  int
	gotQ   SymptomQuery
}

func (f *aFixSymptomRepo) ListSymptoms(_ context.Context, q SymptomQuery) ([]SymptomListRow, int64, error) {
	f.calls++
	f.gotQ = q
	return []SymptomListRow{}, f.total, nil
}

func newD10Service(status *aFixStatusRepo, fa *aFixFaRepo, sites *aFixSiteRepo, symptoms *aFixSymptomRepo) *Service {
	return New(Options{
		Status:    status,
		FA:        fa,
		Sites:     sites,
		Views:     &aFixViewRepo{},
		Alerts:    &aFixAlertRepo{},
		Orders:    &aFixOrderRepo{},
		Symptoms:  symptoms,
	})
}

func TestD10ScreenKPIHasUnavailableFAAndOpenSymptomCounts(t *testing.T) {
	status := &aFixStatusRepo{rows: []*mechops.StatusSummary{
		summaryRow("camera", mechops.StatusOnline, 6),
		summaryRow("camera", mechops.StatusDegraded, 2),
		summaryRow("camera", mechops.StatusOffline, 1),
		summaryRow("camera", mechops.StatusUnknown, 1),
	}}
	fa := &aFixFaRepo{states: map[string]int64{
		mechops.FaStateNormal: 2, mechops.FaStateDegraded: 1,
		mechops.FaStateDown: 2, mechops.FaStateUnknown: 1, mechops.FaStateMaintenance: 1,
	}}
	symptoms := &aFixSymptomRepo{total: 3}
	svc := newD10Service(status, fa, &aFixSiteRepo{}, symptoms)

	out, err := svc.ScreenWithSite(context.Background(), superScope(), "", "")
	if err != nil {
		t.Fatalf("ScreenWithSite: %v", err)
	}
	if got := out.KPI["unavailable_fa_count"]; got != 3 {
		t.Fatalf("unavailable_fa_count = %v, want 3 (down 2 + unknown 1; maintenance/degraded excluded)", got)
	}
	if got := out.KPI["open_symptom_count"]; got != 3 {
		t.Fatalf("open_symptom_count = %v, want 3", got)
	}
	// Existing KPI keys stay intact.
	for _, key := range []string{"total", "online", "degraded", "offline", "unknown", "availability_pct", "data_trust_pct"} {
		if _, ok := out.KPI[key]; !ok {
			t.Fatalf("existing KPI key %q disappeared", key)
		}
	}
	if symptoms.gotQ.Status != SymptomStatusOpen {
		t.Fatalf("symptom query status = %q, want open", symptoms.gotQ.Status)
	}
}

func TestD10ScreenSiteFilterAppliesToKPIAndFA(t *testing.T) {
	parent := uint64(10)
	sites := &aFixSiteRepo{sites: []*mechops.Site{
		{ID: 10, SiteCode: "ROOT", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-1", Dom: "dom-a"},
		{ID: 11, SiteCode: "CHILD", ParentID: &parent, SiteType: mechops.SiteTypeLane, SectionCode: "SEC-1", Dom: "dom-a"},
		{ID: 12, SiteCode: "OTHER", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-1", Dom: "dom-a"},
	}}
	status := &aFixStatusRepo{
		rows:     []*mechops.StatusSummary{summaryRow("camera", mechops.StatusOnline, 99)},
		siteRows: []*mechops.StatusSummary{summaryRow("camera", mechops.StatusOnline, 4)},
	}
	fa := &aFixFaRepo{
		states: map[string]int64{mechops.FaStateDown: 1, mechops.FaStateNormal: 2},
		fas: []*mechops.FunctionalAsset{
			{ID: 1, SiteID: 11, FaLevel: 2, State: mechops.FaStateDown},
		},
	}
	symptoms := &aFixSymptomRepo{total: 2}
	svc := newD10Service(status, fa, sites, symptoms)

	out, err := svc.ScreenWithSite(context.Background(), superScope(), "SEC-1", "ROOT")
	if err != nil {
		t.Fatalf("ScreenWithSite: %v", err)
	}
	if status.siteCalls != 1 || len(status.gotSiteIDs) != 2 || status.gotSiteIDs[0] != 10 || status.gotSiteIDs[1] != 11 {
		t.Fatalf("KPI summary siteIDs = %v (calls=%d), want subtree [10 11]", status.gotSiteIDs, status.siteCalls)
	}
	if out.KPI["total"] != 4 {
		t.Fatalf("kpi.total = %v, want 4 from site-scoped rows (not 99 global)", out.KPI["total"])
	}
	if len(fa.gotCountQ.SiteIDs) != 2 || fa.gotCountQ.SiteIDs[0] != 10 || fa.gotCountQ.SiteIDs[1] != 11 {
		t.Fatalf("FA count siteIDs = %v, want same subtree [10 11]", fa.gotCountQ.SiteIDs)
	}
	if out.KPI["unavailable_fa_count"] != 1 {
		t.Fatalf("unavailable_fa_count = %v, want 1", out.KPI["unavailable_fa_count"])
	}
	if got := symptoms.gotQ.SiteCodes; len(got) != 2 || got[0] != "ROOT" || got[1] != "CHILD" {
		t.Fatalf("symptom SiteCodes = %v, want subtree [ROOT CHILD]", got)
	}
	// screen/fas uses the same subtree and honours level/state filters.
	if _, err := svc.ScreenFAsWithQuery(context.Background(), superScope(), ScreenFAQuery{
		SectionCode: "SEC-1", SiteCode: "ROOT", Level: 2, State: mechops.FaStateDown,
	}); err != nil {
		t.Fatalf("ScreenFAsWithQuery: %v", err)
	}
	if fa.listCalls == 0 || len(fa.gotListQ.SiteIDs) != 2 || fa.gotListQ.SiteIDs[0] != 10 ||
		fa.gotListQ.SiteIDs[1] != 11 || fa.gotListQ.Level != 2 || fa.gotListQ.State != mechops.FaStateDown {
		t.Fatalf("FA list query = %+v, want subtree [10 11] + level=2 + state=down", fa.gotListQ)
	}

	// Unknown site → everything empty; it must NOT degrade to "no filter".
	status2 := &aFixStatusRepo{rows: []*mechops.StatusSummary{summaryRow("camera", mechops.StatusOnline, 99)}}
	fa2 := &aFixFaRepo{states: map[string]int64{mechops.FaStateDown: 7}}
	sym2 := &aFixSymptomRepo{total: 5}
	svc2 := newD10Service(status2, fa2, sites, sym2)
	out2, err := svc2.ScreenWithSite(context.Background(), superScope(), "", "NOPE")
	if err != nil {
		t.Fatalf("ScreenWithSite unknown site: %v", err)
	}
	if out2.KPI["total"] != 0 || out2.KPI["unavailable_fa_count"] != 0 || out2.KPI["open_symptom_count"] != 0 {
		t.Fatalf("unknown site KPI = %v, want all zero", out2.KPI)
	}
	if fa2.countCalls != 0 || sym2.calls != 0 {
		t.Fatalf("unknown site still queried FA/symptoms (fa=%d sym=%d)", fa2.countCalls, sym2.calls)
	}
}

func TestD10ScreenFAsRejectsInvalidLevelAndState(t *testing.T) {
	svc := newD10Service(&aFixStatusRepo{}, &aFixFaRepo{}, &aFixSiteRepo{}, &aFixSymptomRepo{})
	if _, err := svc.ScreenFAsWithQuery(context.Background(), superScope(), ScreenFAQuery{State: "bogus"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("invalid state err = %v, want invalid_argument", err)
	}
	if _, err := svc.ScreenFAsWithQuery(context.Background(), superScope(), ScreenFAQuery{Level: 9}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("invalid level err = %v, want invalid_argument", err)
	}
}

// ---------------------------------------------------------------------------
// D-11: data trust < 95% does not participate in ranking
// ---------------------------------------------------------------------------

func TestD11RankingEligibilityThreshold(t *testing.T) {
	// 100h window: normal 95h + unknown 5h → trust = 95.00 → eligible.
	eligible := ComputeFAAvailability(&mechops.FunctionalAsset{ID: 1, FaCode: "FA-95"},
		[]*mechops.FaStateHistory{
			row("", mechops.FaStateNormal, atHour(0)),
			row(mechops.FaStateNormal, mechops.FaStateUnknown, atHour(95)),
		}, atHour(0), atHour(100))
	if eligible.DataTrustPct == nil || *eligible.DataTrustPct != 95 {
		t.Fatalf("data_trust_pct = %v, want 95", eligible.DataTrustPct)
	}
	if !eligible.RankingEligible || eligible.RankingExcludedReason != "" {
		t.Fatalf("trust=95 eligible=%v reason=%q, want true/empty", eligible.RankingEligible, eligible.RankingExcludedReason)
	}
	// 94.9% → below threshold.
	low := ComputeFAAvailability(&mechops.FunctionalAsset{ID: 2, FaCode: "FA-LOW"},
		[]*mechops.FaStateHistory{
			row("", mechops.FaStateNormal, atHour(0)),
			row(mechops.FaStateNormal, mechops.FaStateUnknown, atHour(94)),
		}, atHour(0), atHour(100))
	if low.RankingEligible || low.RankingExcludedReason != RankingExcludedLowTrust {
		t.Fatalf("trust=%v eligible=%v reason=%q, want excluded low trust", low.DataTrustPct, low.RankingEligible, low.RankingExcludedReason)
	}
	// All-maintenance → trust nil → unavailable, not rankable.
	none := ComputeFAAvailability(&mechops.FunctionalAsset{ID: 3, FaCode: "FA-NONE"},
		[]*mechops.FaStateHistory{
			row("", mechops.FaStateMaintenance, atHour(0)),
		}, atHour(0), atHour(24))
	if none.RankingEligible || none.RankingExcludedReason != RankingExcludedNoTrust {
		t.Fatalf("nil trust eligible=%v reason=%q, want excluded unavailable", none.RankingEligible, none.RankingExcludedReason)
	}
}

func TestD11RankFAAvailabilityFiltersAndOrders(t *testing.T) {
	mk := func(id uint64, trust float64, avail float64) FAAvailability {
		tr, av := trust, avail
		el, reason := RankingEligibility(&tr)
		return FAAvailability{FAID: id, DataTrustPct: &tr, AvailabilityPct: &av, RankingEligible: el, RankingExcludedReason: reason}
	}
	items := []FAAvailability{
		mk(1, 96, 80),
		mk(2, 90, 99), // excluded: <95
		mk(3, 100, 95),
		mk(4, 95, 80), // eligible, tie with id=1 → lower id first
	}
	ranked := RankFAAvailability(items)
	if len(ranked) != 3 {
		t.Fatalf("ranked = %d, want 3 eligible (90%% trust excluded)", len(ranked))
	}
	want := []uint64{3, 1, 4}
	for i, id := range want {
		if ranked[i].FAID != id {
			t.Fatalf("rank[%d] = fa %d, want %d (avail desc, fa_id asc)", i, ranked[i].FAID, id)
		}
	}
	for _, it := range items {
		if it.FAID == 2 && it.RankingExcludedReason != RankingExcludedLowTrust {
			t.Fatalf("excluded item missing reason: %+v", it)
		}
	}
}

func TestD11FAAvailabilityReportCarriesRanking(t *testing.T) {
	h := newS0Service(t)
	ctx := context.Background()
	high := &mechops.FunctionalAsset{
		ID: 1, FaCode: "FA-HIGH", FaType: "lane", Pattern: mechops.FaPatternChannel,
		SiteID: 1, Dom: "dom-a", MinRequired: 1, State: mechops.FaStateNormal,
	}
	low := &mechops.FunctionalAsset{
		ID: 2, FaCode: "FA-LOW", FaType: "lane", Pattern: mechops.FaPatternChannel,
		SiteID: 1, Dom: "dom-a", MinRequired: 1, State: mechops.FaStateNormal,
	}
	h.fa.fas[high.ID] = high
	h.fa.fas[low.ID] = low
	to := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	from := to.Add(-100 * time.Hour)
	hist := &aFixHistoryRepo{byFA: map[uint64][]*mechops.FaStateHistory{
		1: {
			{FunctionalAssetID: 1, ToState: mechops.FaStateNormal, OccurredAt: from},
			{FunctionalAssetID: 1, ToState: mechops.FaStateUnknown, OccurredAt: from.Add(95 * time.Hour)},
		},
		2: {
			{FunctionalAssetID: 2, ToState: mechops.FaStateNormal, OccurredAt: from},
			{FunctionalAssetID: 2, ToState: mechops.FaStateUnknown, OccurredAt: from.Add(90 * time.Hour)},
		},
	}}
	h.svc.dep.FAStateHistory = hist
	rep, err := h.svc.FAAvailability(ctx, superScope(), FaSaQuery{FaID: high.ID, From: from, To: to})
	if err != nil {
		t.Fatalf("FAAvailability: %v", err)
	}
	if len(rep.Items) != 1 || !rep.Items[0].RankingEligible || len(rep.Ranking) != 1 || rep.Ranking[0].FAID != high.ID {
		t.Fatalf("high-trust report items=%+v ranking=%+v", rep.Items, rep.Ranking)
	}
	rep2, err := h.svc.FAAvailability(ctx, superScope(), FaSaQuery{FaID: low.ID, From: from, To: to})
	if err != nil {
		t.Fatalf("FAAvailability low: %v", err)
	}
	if rep2.Items[0].RankingEligible || rep2.Items[0].RankingExcludedReason != RankingExcludedLowTrust {
		t.Fatalf("low-trust item = %+v, want excluded", rep2.Items[0])
	}
	if len(rep2.Ranking) != 0 {
		t.Fatalf("low-trust ranking = %+v, want empty", rep2.Ranking)
	}
}

// ---------------------------------------------------------------------------
// N-01: debounce suppression keeps the committed state_reason
// ---------------------------------------------------------------------------

func TestN01SuppressedCandidateKeepsCommittedReason(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(60, mechops.FaPatternSegment, 1, "{}")
	debounce := FAStateDebounce{Samples: 3, Window: 2 * time.Minute}
	prev := FAStatePending{State: mechops.FaStateNormal, Reason: FaReasonAllNormal}

	// First offline sample: candidate down is suppressed → state & reason stay normal/all_normal.
	d := EvaluateFAState(FAStateEvalInput{
		Fa: fa,
		Live: &FALiveState{Members: []FAMemberSnapshot{
			member(600, mechops.FaMemberRequired, mechops.StatusOffline, now),
		}},
		Prev: prev, Now: now, UnknownTimeout: 10 * time.Minute, Debounce: debounce,
	})
	if d.Changed || d.State != mechops.FaStateNormal {
		t.Fatalf("suppressed decision state=%q changed=%v, want normal/false", d.State, d.Changed)
	}
	if d.Reason != FaReasonAllNormal {
		t.Fatalf("suppressed decision reason = %q, want committed %q (not candidate)", d.Reason, FaReasonAllNormal)
	}
	if d.Next.Reason != FaReasonAllNormal {
		t.Fatalf("pending reason = %q, want %q carried forward", d.Next.Reason, FaReasonAllNormal)
	}

	// The third identical sample commits down with the candidate's own reason.
	prev = FAStatePending{
		State: mechops.FaStateNormal, Reason: FaReasonAllNormal,
		PendingState: mechops.FaStateDown, PendingSince: now.Add(-10 * time.Second), PendingSamples: 2,
	}
	at := now.Add(20 * time.Second)
	d = EvaluateFAState(FAStateEvalInput{
		Fa: fa,
		Live: &FALiveState{Members: []FAMemberSnapshot{
			member(600, mechops.FaMemberRequired, mechops.StatusOffline, at),
		}},
		Prev: prev, Now: at, UnknownTimeout: 10 * time.Minute, Debounce: debounce,
	})
	if !d.Changed || d.State != mechops.FaStateDown {
		t.Fatalf("confirmed decision state=%q changed=%v, want down/true", d.State, d.Changed)
	}
	if d.Reason != FaReasonRequiredUnavailable || d.Next.Reason != d.Reason {
		t.Fatalf("confirmed reason = %q next=%q, want %q", d.Reason, d.Next.Reason, FaReasonRequiredUnavailable)
	}
}

func TestN01LoopPersistsCommittedReasonDuringSuppression(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fa := faOf(61, mechops.FaPatternSegment, 1, "{}")
	fa.State = mechops.FaStateNormal
	fa.StateReason = FaReasonAllNormal
	feed := &fakeFeed{fas: []*mechops.FunctionalAsset{fa}, live: map[uint64]*FALiveState{
		fa.ID: {Members: []FAMemberSnapshot{
			member(610, mechops.FaMemberRequired, mechops.StatusOffline, now),
		}},
	}}
	hist := &fakeHistory{}
	repo := &fakeFA{}
	svc := newStateService(feed, hist, repo)
	pending := map[uint64]FAStatePending{
		fa.ID: {State: mechops.FaStateNormal, Reason: FaReasonAllNormal},
	}
	if err := svc.RunFAStateTick(context.Background(), FAStateLoopConfig{}, pending, now); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(repo.applied) != 1 {
		t.Fatalf("applied = %d, want 1", len(repo.applied))
	}
	tr := repo.applied[0]
	if tr.State != mechops.FaStateNormal || tr.StateReason != FaReasonAllNormal {
		t.Fatalf("persisted state/reason = %q/%q, want normal/%q (N-01)", tr.State, tr.StateReason, FaReasonAllNormal)
	}
	if tr.History != nil || hist.appended != 0 {
		t.Fatalf("suppressed tick wrote history: %+v (appended=%d)", tr.History, hist.appended)
	}
	if fa.StateReason != FaReasonAllNormal || fa.State != mechops.FaStateNormal {
		t.Fatalf("in-memory fa = %q/%q, want normal/%q", fa.State, fa.StateReason, FaReasonAllNormal)
	}
}
