package fixtures

import (
	"context"
	"sync"
)

// AllowCall is one recorded IAM.Allow evaluation.
type AllowCall struct {
	UserID  uint64
	Dom     string
	Obj     string
	Act     string
	Allowed bool
}

// FakeIAM is a scripted biz.IAMDomainPort. The real adapter is wired in
// cmd/ongrid/bootstrap_mechops.go on top of casbin; the acceptance tests need
// the dom set and the (dom, obj, act) decisions to be exactly what the fixture
// says, so the caller's visible doms never depend on the code under test.
type FakeIAM struct {
	// DomainsByUser is returned by DomainsOf.
	DomainsByUser map[uint64][]string
	// DomainsAll is returned by Domains().
	DomainsAll []string
	// AllowFunc, when set, fully overrides Allow (used by the casbin-denied
	// paths of VP-3..VP-8).
	AllowFunc func(ctx context.Context, userID uint64, dom, obj, act string) (bool, error)
	// MechopsRolesByUser is returned by MechopsRolesOf (T-51 D-4): the per-centre
	// mechops roles of each user, keyed by the "dom:<orgID>" spelling. Empty =
	// no mechops role anywhere (pre-backfill behaviour).
	MechopsRolesByUser map[uint64]map[string]string

	mu    sync.Mutex
	calls []AllowCall
}

// FakeUserIDs are the three scripted callers.
const (
	// UserAdminA is a superuser bound to dom A.
	UserAdminA uint64 = 1001
	// UserSectionA is a section operator with a single mechops dom (dom A).
	UserSectionA uint64 = 1002
	// UserSectionB is the foreign-domain operator (dom B).
	UserSectionB uint64 = 1003
	// UserViewer has no mechops dom at all (fail-closed caller).
	UserViewer uint64 = 1004
	// UserDispatcher is the D 组调度 role inside dom A (#27: A/D/S 均可复盘).
	UserDispatcher uint64 = 1005
)

// NewFakeIAM returns the default scripted mapping:
// user 1001 → A, 1002 → A, 1003 → B, 1004 → nothing.
func NewFakeIAM() *FakeIAM {
	return &FakeIAM{
		DomainsByUser: map[uint64][]string{
			UserAdminA:     {DomA},
			UserSectionA:   {DomA},
			UserSectionB:   {DomB},
			UserViewer:     nil,
			UserDispatcher: {DomA},
		},
		DomainsAll: []string{DomA, DomB},
	}
}

var _ interface {
	DomainsOf(context.Context, uint64) ([]string, error)
	Allow(context.Context, uint64, string, string, string) (bool, error)
	Domains() ([]string, error)
	MechopsRolesOf(context.Context, uint64) (map[string]string, error)
	MechopsGrantsOf(context.Context, string) (map[string]struct{}, error)
} = (*FakeIAM)(nil)

// DomainsOf implements biz.IAMDomainPort.
func (f *FakeIAM) DomainsOf(_ context.Context, userID uint64) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.DomainsByUser[userID]...), nil
}

// Allow implements biz.IAMDomainPort. The default grants every obj:act on a
// dom the user is bound to and denies everything else, which is exactly the
// "casbin has a policy" shape the service layer consumes.
func (f *FakeIAM) Allow(ctx context.Context, userID uint64, dom, obj, act string) (bool, error) {
	allowed := false
	if f.AllowFunc != nil {
		ok, err := f.AllowFunc(ctx, userID, dom, obj, act)
		allowed = ok
		f.record(AllowCall{userID, dom, obj, act, ok})
		return ok, err
	}
	for _, d := range f.DomainsByUser[userID] {
		if d == dom {
			allowed = true
			break
		}
	}
	f.record(AllowCall{userID, dom, obj, act, allowed})
	return allowed, nil
}

// Domains implements biz.IAMDomainPort.
func (f *FakeIAM) Domains() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.DomainsAll...), nil
}

// MechopsRolesOf implements biz.IAMDomainPort (T-51). The default is "no mechops
// role in any centre", i.e. the pre-backfill state: the decision then falls back
// to the single platform role through the legacy bridge, which is exactly the
// behaviour these acceptance tests were written against. Tests that need
// per-centre roles set MechopsRolesByUser.
func (f *FakeIAM) MechopsRolesOf(_ context.Context, userID uint64) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.MechopsRolesByUser[userID]))
	for dom, role := range f.MechopsRolesByUser[userID] {
		out[dom] = role
	}
	return out, nil
}

// MechopsGrantsOf implements biz.IAMDomainPort (T-51). The empty set means "the
// policy store has nothing for this role", which the domain turns into "use the
// matrix bridge" — the same degradation path a fresh install takes.
func (f *FakeIAM) MechopsGrantsOf(context.Context, string) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}

// Calls returns a copy of the recorded Allow evaluations.
func (f *FakeIAM) Calls() []AllowCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AllowCall(nil), f.calls...)
}

// Reset clears the recorded calls.
func (f *FakeIAM) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *FakeIAM) record(c AllowCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}
