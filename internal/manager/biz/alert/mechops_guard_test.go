package alert

import (
	"context"
	"errors"
	"testing"
	"time"

	model "github.com/ongridio/ongrid/internal/manager/model/alert"
)

// newMechopsIncidentRepo seeds one incident whose dedupe_key is prefixed
// with "mechops:" — i.e. a row mirrored into alert_incidents by the
// highway-ops domain (v0.9 S-10 / VP-8).
func newMechopsIncidentRepo() *fakeRepo {
	repo := newFakeRepo()
	inc := &model.Incident{
		ID:        77,
		Title:     "收费站 03 供电中断",
		Rule:      "mechops:power_loss",
		RuleName:  "P1 供电中断",
		ScopeType: model.RuleScopeGlobal,
		Severity:  "critical",
		Status:    model.IncidentStatusOpen,
		DedupeKey: "mechops:power_loss:3101",
	}
	repo.incidents[inc.ID] = inc
	repo.byDedupe[inc.DedupeKey] = inc
	return repo
}

// TestMechopsOwnedIncidentRejectsExternalMutations locks the S-10 / VP-8
// guard: ack / resolve / silence must all refuse a mechops-owned incident
// before touching state, and must leave no event row behind.
func TestMechopsOwnedIncidentRejectsExternalMutations(t *testing.T) {
	cases := []struct {
		name string
		call func(uc *Usecase) error
	}{
		{
			name: "ack",
			call: func(uc *Usecase) error {
				return uc.AckIncident(context.Background(), 77, 9, "on it")
			},
		},
		{
			name: "resolve",
			call: func(uc *Usecase) error {
				return uc.ResolveIncident(context.Background(), 77, 9, "fixed")
			},
		},
		{
			name: "silence",
			call: func(uc *Usecase) error {
				return uc.SilenceIncident(context.Background(), 77, 9, "30m", "maintenance")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMechopsIncidentRepo()
			uc := NewUsecase(repo, nil)
			err := tc.call(uc)
			if !errors.Is(err, ErrMechopsOwned) {
				t.Fatalf("%s err = %v, want ErrMechopsOwned", tc.name, err)
			}
			if got := repo.incidents[77].Status; got != model.IncidentStatusOpen {
				t.Fatalf("%s changed status to %q, want %q", tc.name, got, model.IncidentStatusOpen)
			}
			if len(repo.events) != 0 {
				t.Fatalf("%s wrote %d event rows, want 0", tc.name, len(repo.events))
			}
			if len(repo.silences) != 0 {
				t.Fatalf("%s created %d silence rows, want 0", tc.name, len(repo.silences))
			}
		})
	}
}

// TestSystemResolveIncidentStillResolvesMechopsOwned pins the carve-out:
// the recovery path the mechops evaluator drives must keep working on the
// very rows the external guard rejects (guards against over-blocking).
func TestSystemResolveIncidentStillResolvesMechopsOwned(t *testing.T) {
	repo := newMechopsIncidentRepo()
	uc := NewUsecase(repo, nil)

	ok, err := uc.SystemResolveIncident(context.Background(), "mechops:power_loss:3101",
		"condition recovered", time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("SystemResolveIncident() error = %v, want nil", err)
	}
	if !ok {
		t.Fatal("SystemResolveIncident() = false, want true")
	}
	if got := repo.incidents[77].Status; got != model.IncidentStatusResolved {
		t.Fatalf("status = %q, want %q", got, model.IncidentStatusResolved)
	}
	if len(repo.events) != 1 || repo.events[0].EventType != model.EventTypeResolved {
		t.Fatalf("events = %d, want 1 resolved event", len(repo.events))
	}
}

// TestNonMechopsIncidentStillMutable guards against the prefix check
// leaking onto ordinary device/pipeline incidents.
func TestNonMechopsIncidentStillMutable(t *testing.T) {
	repo := newFakeRepo()
	repo.incidents[5] = &model.Incident{
		ID:        5,
		Title:     "host down",
		Rule:      "edge_offline",
		Severity:  "warning",
		Status:    model.IncidentStatusOpen,
		DedupeKey: "host:5:edge_offline",
	}
	uc := NewUsecase(repo, nil)
	if err := uc.AckIncident(context.Background(), 5, 9, "looking"); err != nil {
		t.Fatalf("AckIncident() error = %v, want nil", err)
	}
	if got := repo.incidents[5].Status; got != model.IncidentStatusAcknowledged {
		t.Fatalf("status = %q, want %q", got, model.IncidentStatusAcknowledged)
	}
}
