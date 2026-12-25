package mechops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// v1.1 ledger optimisation regressions (R-01/R-02/R-04/R-05/R-09)
// ---------------------------------------------------------------------------

// DeleteCheck is only needed by the v1.1 draft-cleanup path; the original
// fakeLedgerRepo embeds the interface without implementing it.
func (f *fakeLedgerRepo) DeleteCheck(_ context.Context, id uint64) error {
	c, ok := f.checks[id]
	if !ok {
		return fmt.Errorf("%w: check %d", errs.ErrNotFound, id)
	}
	if c.State != mechops.LedgerCheckDraft {
		return fmt.Errorf("%w: check %d is not draft", errs.ErrConflict, id)
	}
	delete(f.checks, id)
	delete(f.items, id)
	return nil
}

// ResourceCompleteness computes missing counts over the fake resource map so
// the use case's percentage math can be asserted without a database.
func (f *fakeResourceRepo) ResourceCompleteness(_ context.Context, _ []string) (*ResourceCompleteness, error) {
	out := &ResourceCompleteness{Total: int64(len(f.byID)), Missing: map[string]int64{}}
	for _, field := range completenessFieldOrder {
		var missing int64
		for _, r := range f.byID {
			empty := false
			switch field {
			case "serial_no":
				empty = strings.TrimSpace(r.SerialNo) == ""
			case "owner_team":
				empty = strings.TrimSpace(r.OwnerTeam) == ""
			case "maintenance_vendor":
				empty = strings.TrimSpace(r.MaintenanceVendor) == ""
			case "manufacturer":
				empty = strings.TrimSpace(r.Manufacturer) == ""
			case "install_date":
				empty = r.InstallDate == nil
			case "warranty_until":
				empty = r.WarrantyUntil == nil
			case "ip":
				empty = strings.TrimSpace(r.IP) == ""
			case "protocol":
				empty = strings.TrimSpace(r.Protocol) == ""
			case "vendor":
				empty = strings.TrimSpace(r.Vendor) == ""
			case "model":
				empty = strings.TrimSpace(r.Model) == ""
			case "stake_number":
				empty = strings.TrimSpace(r.StakeNumber) == ""
			case "labels_json":
				empty = strings.TrimSpace(r.LabelsJSON) == "" || strings.TrimSpace(r.LabelsJSON) == "{}"
			}
			if empty {
				missing++
			}
		}
		out.Missing[field] = missing
	}
	return out, nil
}

func TestLedgerDetailEnrichesResourceIdentity(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	cand := h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q4", RandomSeed: 3, CheckCode: "LC-ENRICH",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := h.svc.GetLedgerCheck(ctx, superScope(), detail.Check.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(got.Items))
	}
	if got.Items[0].ResourceCode != cand.ResourceCode {
		t.Fatalf("resource_code = %q, want %q", got.Items[0].ResourceCode, cand.ResourceCode)
	}
	if got.Items[0].ResourceName == "" {
		t.Fatal("resource_name was not enriched; auditors would still see only an id")
	}
}

func TestLedgerCheckDeleteDraftOnly(t *testing.T) {
	h := newLedgerService(t)
	ctx := context.Background()
	h.addCandidate("dom-a", "camera", "SEC-1")
	detail, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q4", RandomSeed: 5, CheckCode: "LC-DEL",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := h.svc.DeleteLedgerCheck(ctx, superScope(), detail.Check.ID); err != nil {
		t.Fatalf("delete draft: %v", err)
	}
	if _, err := h.svc.GetLedgerCheck(ctx, superScope(), detail.Check.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("get after delete err = %v, want not_found", err)
	}

	h.addCandidate("dom-a", "camera", "SEC-1")
	submitted, err := h.svc.CreateLedgerCheck(ctx, superScope(), &CreateLedgerCheckInput{
		Period: "2026-Q4", RandomSeed: 6, CheckCode: "LC-DEL-SUB",
	})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if _, err := h.svc.SubmitLedgerCheck(ctx, superScope(), submitted.Check.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := h.svc.DeleteLedgerCheck(ctx, superScope(), submitted.Check.ID); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("delete submitted err = %v, want conflict", err)
	}
}

func TestUpdateResourceClearFieldsAndUnknownRejected(t *testing.T) {
	base := newS0Service(t)
	ctx := context.Background()
	model := "M1"
	serial := "SN-1"
	res := base.resources.add(&mechops.Resource{
		ResourceCode: "R-CLEAR", Name: "clear test", ResourceType: "camera",
		SiteID: 1, Dom: "dom-a", Model: model, SerialNo: serial, Vendor: "V1",
	}, mechops.LifecycleInService)

	// A regular PATCH keeps existing values when the field is absent/empty.
	updated, err := base.svc.UpdateResource(ctx, superScope(), res.ID, &mechops.Resource{Name: "renamed"})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Model != "M1" || updated.SerialNo != "SN-1" {
		t.Fatalf("partial update clobbered fields: %+v", updated)
	}

	// Explicit clear empties the named fields.
	cleared, err := base.svc.UpdateResourceWithClear(ctx, superScope(), res.ID, &mechops.Resource{}, []string{"model", "serial_no"})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if cleared.Model != "" || cleared.SerialNo != "" {
		t.Fatalf("fields not cleared: model=%q serial=%q", cleared.Model, cleared.SerialNo)
	}
	if cleared.Vendor != "V1" {
		t.Fatal("clearing unrelated fields must keep the rest of the row")
	}

	// Unknown clearable field is rejected, not silently ignored.
	if _, err := base.svc.UpdateResourceWithClear(ctx, superScope(), res.ID, &mechops.Resource{}, []string{"resource_code"}); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("unknown clear field err = %v, want invalid_argument", err)
	}
}

func TestResourceCompletenessViewPercent(t *testing.T) {
	base := newS0Service(t)
	ctx := context.Background()
	base.resources.add(&mechops.Resource{
		ResourceCode: "C1", Name: "c1", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
		SerialNo: "SN-1", Model: "M", LabelsJSON: "{}",
	}, mechops.LifecycleInService)
	base.resources.add(&mechops.Resource{
		ResourceCode: "C2", Name: "c2", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)

	view, err := base.svc.ResourceCompleteness(ctx, superScope())
	if err != nil {
		t.Fatalf("completeness: %v", err)
	}
	if view.Total != 2 {
		t.Fatalf("total = %d, want 2", view.Total)
	}
	byField := map[string]CompletenessField{}
	for _, f := range view.Fields {
		byField[f.Field] = f
	}
	if got := byField["serial_no"]; got.Missing != 1 || got.Pct != 50 {
		t.Fatalf("serial_no = %+v, want missing 1 / pct 50", got)
	}
	if got := byField["owner_team"]; got.Missing != 2 || got.Pct != 0 {
		t.Fatalf("owner_team = %+v, want missing 2 / pct 0", got)
	}
}

func TestRetireStopsCollectTargetsAndDetachesFA(t *testing.T) {
	base := newS0Service(t)
	ctx := context.Background()
	res := base.resources.add(&mechops.Resource{
		ResourceCode: "R-RETIRE", Name: "retire test", ResourceType: "camera",
		SiteID: 1, Dom: "dom-a", IP: "10.0.0.9",
	}, mechops.LifecycleInService)
	keep := base.resources.add(&mechops.Resource{
		ResourceCode: "R-KEEP", Name: "keep", ResourceType: "camera", SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)

	// Bind one enabled collect target to the asset.
	target := &mechops.CollectTarget{
		ID: 9, ProfileID: 1, ResourceID: &res.ID, EdgeID: 3, TargetKey: "mechops-3-r",
		Enabled: true, State: "running",
	}
	base.collect.targets[3] = []*mechops.CollectTarget{target}

	// Put the asset in an FA with a second member so the floor allows detaching.
	fa := &mechops.FunctionalAsset{FaCode: "FA-RETIRE", FaType: "video_point", Pattern: mechops.FaPatternNode, State: "normal", SiteCode: "SITE-1", SectionCode: "SEC-1", Dom: "dom-a", Enabled: true}
	if err := base.fa.CreateFA(ctx, fa); err != nil {
		t.Fatalf("create fa: %v", err)
	}
	if err := base.fa.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: res.ID, MemberRole: mechops.FaMemberRequired}); err != nil {
		t.Fatalf("add member 1: %v", err)
	}
	if err := base.fa.AddMember(ctx, &mechops.FaMember{FaID: fa.ID, ResourceID: keep.ID, MemberRole: mechops.FaMemberRequired}); err != nil {
		t.Fatalf("add member 2: %v", err)
	}

	impact, err := base.svc.GetResourceLifecycleImpact(ctx, superScope(), res.ID)
	if err != nil {
		t.Fatalf("impact: %v", err)
	}
	if len(impact.CollectTargets) != 1 || len(impact.FAs) != 1 || !impact.FAs[0].WillDetach {
		t.Fatalf("impact = %+v, want 1 target and 1 detachable FA", impact)
	}

	out, err := base.svc.SetResourceLifecycle(ctx, superScope(), res.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleRetired, Reason: "scrapped",
	})
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	if out.DisabledTargets != 1 {
		t.Fatalf("disabled targets = %d, want 1", out.DisabledTargets)
	}
	if target.Enabled {
		t.Fatal("collect target stayed enabled after retire")
	}
	if len(out.DetachedFAs) != 1 || out.DetachedFAs[0] != "FA-RETIRE" {
		t.Fatalf("detached FAs = %v, want [FA-RETIRE]", out.DetachedFAs)
	}
	faIDs, _ := base.fa.FAsOfResource(ctx, res.ID)
	if len(faIDs) != 0 {
		t.Fatalf("retired asset still referenced by FAs %v", faIDs)
	}
}

func TestDeleteResourceRefusesReferencedAsset(t *testing.T) {
	base := newS0Service(t)
	ctx := context.Background()
	res := base.resources.add(&mechops.Resource{
		ResourceCode: "R-DEL", Name: "delete guard", ResourceType: "camera",
		SiteID: 1, Dom: "dom-a",
	}, mechops.LifecycleInService)
	base.collect.targets[4] = []*mechops.CollectTarget{{
		ID: 11, ProfileID: 1, ResourceID: &res.ID, EdgeID: 4, Enabled: true, TargetKey: "t",
	}}
	err := base.svc.DeleteResource(ctx, superScope(), res.ID)
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("delete referenced asset err = %v, want conflict", err)
	}
	if _, ok := base.resources.byID[res.ID]; !ok {
		t.Fatal("referenced asset must not be deleted")
	}
}
