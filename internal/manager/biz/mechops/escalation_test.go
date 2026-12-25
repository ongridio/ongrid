package mechops

import (
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestParseEscalationPolicy pins the "cannot escalate" cases so a malformed
// catalog row can never turn into a promotion to an undefined level.
func TestParseEscalationPolicy(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		ok   bool
		want EscalationPolicy
	}{
		{name: "empty object", raw: `{}`, ok: false},
		{name: "blank", raw: "  ", ok: false},
		{name: "malformed", raw: `{"after_minutes":`, ok: false},
		{name: "missing level", raw: `{"after_minutes":15}`, ok: false},
		{name: "unknown level", raw: `{"after_minutes":15,"to_level":"P9"}`, ok: false},
		{name: "zero minutes", raw: `{"after_minutes":0,"to_level":"P1"}`, ok: false},
		{name: "negative minutes", raw: `{"after_minutes":-5,"to_level":"P1"}`, ok: false},
		{name: "valid", raw: `{"after_minutes":15,"to_level":"P1"}`, ok: true,
			want: EscalationPolicy{AfterMinutes: 15, ToLevel: "P1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseEscalationPolicy(tc.raw)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("policy = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestEscalationPoliciesBranches checks the three ways a seeded row drops out
// of the scan: disabled, no policy, and a target that would not raise the
// level. The minimum after_minutes must still come from the surviving rows.
func TestEscalationPoliciesBranches(t *testing.T) {
	levels := []*mechops.AlertLevel{
		{LevelCode: "P1", Enabled: true, EscalationPolicyJSON: `{"after_minutes":15,"to_level":"P1"}`},
		{LevelCode: "P2", Enabled: true, EscalationPolicyJSON: `{"after_minutes":30,"to_level":"P1"}`},
		{LevelCode: "P3", Enabled: true, EscalationPolicyJSON: `{"after_minutes":120,"to_level":"P3"}`},
		{LevelCode: "P4", Enabled: true, EscalationPolicyJSON: `{}`},
	}

	policies, minAfter := escalationPolicies(levels)
	if _, ok := policies["P1"]; ok {
		t.Error("P1 must not escalate: its policy targets P1 itself")
	}
	if _, ok := policies["P3"]; ok {
		t.Error("P3 must not escalate: its policy targets P3 itself")
	}
	if _, ok := policies["P4"]; ok {
		t.Error("P4 must not escalate: policy is {}")
	}
	p2, ok := policies["P2"]
	if !ok {
		t.Fatal("P2 must escalate to P1")
	}
	if p2.ToLevel != "P1" || p2.AfterMinutes != 30 {
		t.Fatalf("P2 policy = %+v, want {30 P1}", p2)
	}
	if minAfter != 30 {
		t.Fatalf("minAfter = %d, want 30 (the smallest surviving policy)", minAfter)
	}

	// A disabled level is skipped even when its policy is valid.
	disabled := []*mechops.AlertLevel{
		{LevelCode: "P2", Enabled: false, EscalationPolicyJSON: `{"after_minutes":30,"to_level":"P1"}`},
	}
	if got, _ := escalationPolicies(disabled); len(got) != 0 {
		t.Fatalf("disabled level produced policies: %+v", got)
	}
}
