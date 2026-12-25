package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestUniqueViolationDoesNotLeakSchemaText(t *testing.T) {
	raw := errors.New("Error 1062 (23000): Duplicate entry 'ACC-0' for key 'mechops_resources.uk_res_code'")
	got := uniqueViolation(raw)
	if !errors.Is(got, errs.ErrConflict) {
		t.Fatalf("uniqueViolation = %v, want errs.ErrConflict", got)
	}
	msg := got.Error()
	for _, leak := range []string{"1062", "uk_res_code", "mechops_resources", "Duplicate entry"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("uniqueViolation message leaks %q: %q", leak, msg)
		}
	}
	if !strings.Contains(msg, "duplicate") {
		t.Fatalf("message = %q, must keep the word duplicate for isDuplicate heuristics", msg)
	}
	// Non-duplicate errors pass through unchanged.
	other := errors.New("connection refused")
	if uniqueViolation(other) != other {
		t.Fatalf("non-duplicate error was altered: %v", uniqueViolation(other))
	}
}

func TestCountFAStatesFiltersByDomain(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	for _, fa := range []*mechops.FunctionalAsset{
		{FaCode: "FA-CNT-1", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, SiteCode: "S1", SectionCode: "SEC-1", Dom: "dom-a", State: mechops.FaStateDown, MinRequired: 1, Enabled: true, RedundancyRulesJSON: "{}"},
		{FaCode: "FA-CNT-2", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, SiteCode: "S1", SectionCode: "SEC-1", Dom: "dom-a", State: mechops.FaStateDown, MinRequired: 1, Enabled: true, RedundancyRulesJSON: "{}"},
		{FaCode: "FA-CNT-3", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, SiteCode: "S1", SectionCode: "SEC-1", Dom: "dom-a", State: mechops.FaStateUnknown, MinRequired: 1, Enabled: true, RedundancyRulesJSON: "{}"},
		{FaCode: "FA-CNT-4", FaType: "lane", Pattern: mechops.FaPatternChannel, SiteID: 1, SiteCode: "S1", SectionCode: "SEC-1", Dom: "dom-b", State: mechops.FaStateDown, MinRequired: 1, Enabled: true, RedundancyRulesJSON: "{}"},
	} {
		if err := repo.CreateFA(ctx, fa); err != nil {
			t.Fatalf("create fa: %v", err)
		}
	}
	states, err := repo.CountFAStates(ctx, biz.FaQuery{Domains: []string{"dom-a"}})
	if err != nil {
		t.Fatalf("CountFAStates: %v", err)
	}
	if states[mechops.FaStateDown] != 2 || states[mechops.FaStateUnknown] != 1 {
		t.Fatalf("states = %v, want down=2 unknown=1 (dom-b excluded)", states)
	}
}

func TestListSummaryForSitesScopesToSubtree(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()
	mk := func(code string, siteID uint64, status string) *mechops.Resource {
		r := &mechops.Resource{
			ResourceCode: code, Name: code, ResourceType: "camera", SiteID: siteID,
			SiteCode: "S" + code, SectionCode: "SEC-1", Dom: "dom-a",
			Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
			Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
			LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		}
		if err := repo.CreateResource(ctx, r); err != nil {
			t.Fatalf("create resource %s: %v", code, err)
		}
		now := time.Now().UTC()
		if _, err := repo.UpsertCurrent(ctx, &mechops.StatusCurrent{
			ResourceID: r.ID, Status: status,
			Reachability: mechops.ReachabilityReachable, Health: mechops.HealthHealthy,
			Availability: mechops.AvailabilityAvailable, Source: mechops.SourceEdgeSample,
			ObservedAt: now, LastChangeAt: now,
		}, 0); err != nil {
			t.Fatalf("upsert current %s: %v", code, err)
		}
		return r
	}
	mk("R10A", 10, mechops.StatusOnline)
	mk("R10B", 10, mechops.StatusOffline)
	mk("R11A", 11, mechops.StatusDegraded)
	mk("R12A", 12, mechops.StatusOnline)

	rows, err := repo.ListSummaryForSites(ctx, nil, "SEC-1", []uint64{10, 11})
	if err != nil {
		t.Fatalf("ListSummaryForSites: %v", err)
	}
	total := 0
	byStatus := map[string]int{}
	for _, r := range rows {
		total += r.ResourceCount
		byStatus[r.Status] += r.ResourceCount
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3 (site 12 excluded)", total)
	}
	if byStatus[mechops.StatusOnline] != 1 || byStatus[mechops.StatusOffline] != 1 || byStatus[mechops.StatusDegraded] != 1 {
		t.Fatalf("byStatus = %v, want online/offline/degraded each 1", byStatus)
	}
	// Other dom must not see the rows.
	rows, err = repo.ListSummaryForSites(ctx, []string{"dom-b"}, "SEC-1", []uint64{10, 11})
	if err != nil {
		t.Fatalf("ListSummaryForSites dom-b: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("foreign domain rows = %d, want 0", len(rows))
	}
}
