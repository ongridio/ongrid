package membership

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fakeRepo is the narrow Repo: only ListByUser matters for the grant entry
// point (it is what proves "the user is a member of the org").
type fakeRepo struct {
	rows []model.MembershipWithOrg
}

func (f *fakeRepo) Upsert(context.Context, uint64, uint64, string) (*model.OrgMembership, error) {
	return &model.OrgMembership{}, nil
}
func (f *fakeRepo) Delete(context.Context, uint64, uint64) error    { return nil }
func (f *fakeRepo) DeleteByOrg(context.Context, uint64) error       { return nil }
func (f *fakeRepo) DeleteByUser(context.Context, uint64) error      { return nil }
func (f *fakeRepo) ListByOrg(context.Context, uint64) ([]model.MembershipWithUser, error) {
	return nil, nil
}
func (f *fakeRepo) ListByUser(context.Context, uint64) ([]model.MembershipWithOrg, error) {
	return f.rows, nil
}
func (f *fakeRepo) All(context.Context) ([]model.OrgMembership, error) { return nil, nil }

// fakeHook records every mechops grant and can be made to fail.
type fakeHook struct {
	grants  []string // "org:role"
	err     error
	revoked int
}

func (h *fakeHook) SyncMembership(context.Context, uint64, uint64, string) error { return nil }
func (h *fakeHook) RevokeMembership(context.Context, uint64, uint64) error {
	h.revoked++
	return nil
}
func (h *fakeHook) SetMechopsRole(_ context.Context, _ uint64, orgID uint64, role string) error {
	if h.err != nil {
		return h.err
	}
	h.grants = append(h.grants, itoa(orgID)+":"+role)
	return nil
}

func itoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

// TestSetMechopsRoleValidation pins the three rules of design §2.1 ③ — and, just
// as important, pins that there is NO fourth rule: different roles in different
// centres are legal after D-4, and v1.0's role_conflict 409 must never come back.
func TestSetMechopsRoleValidation(t *testing.T) {
	ctx := context.Background()
	repo := &fakeRepo{rows: []model.MembershipWithOrg{
		{OrgMembership: model.OrgMembership{OrgID: 7}},
		{OrgMembership: model.OrgMembership{OrgID: 9}},
	}}
	hook := &fakeHook{}
	svc := New(repo, hook)

	// ①：五个标准名都收；非 mechops 名一律 400。
	for _, role := range []string{
		"mechops_admin", "mechops_operator", "mechops_section", "mechops_viewer", "mechops_field", "",
	} {
		if err := svc.SetMechopsRole(ctx, 42, 7, role); err != nil {
			t.Fatalf("SetMechopsRole(%q) = %v, want nil", role, err)
		}
	}
	for _, bad := range []string{"mechops_auditor", "admin", "member", "field"} {
		err := svc.SetMechopsRole(ctx, 42, 7, bad)
		if !errors.Is(err, errs.ErrInvalid) {
			t.Fatalf("SetMechopsRole(%q) = %v, want errs.ErrInvalid", bad, err)
		}
	}

	// ②：不是该 org 的成员 → 400（g 行没有域可挂）。
	if err := svc.SetMechopsRole(ctx, 42, 99, "mechops_field"); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("非成员的 org = %v, want errs.ErrInvalid", err)
	}

	// ③：**没有第四条规则**。同一个人在不同中心拿不同角色必须放行，
	// 且必须是两次独立调用（(user, org, role) 才是原子单位）。
	hook.grants = nil
	if err := svc.SetMechopsRole(ctx, 42, 7, "mechops_section"); err != nil {
		t.Fatalf("A 中心 S: %v", err)
	}
	if err := svc.SetMechopsRole(ctx, 42, 9, "mechops_field"); err != nil {
		t.Fatalf("B 中心 F（D-4 后合法）: %v", err)
	}
	if len(hook.grants) != 2 || hook.grants[0] != "7:mechops_section" || hook.grants[1] != "9:mechops_field" {
		t.Fatalf("grants = %v, want [7:mechops_section 9:mechops_field]", hook.grants)
	}

	// 端口未接 → 501 语义（不是静默成功）。
	if err := New(repo, nil).SetMechopsRole(ctx, 42, 7, "mechops_viewer"); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("nil hook = %v, want errs.ErrNotWiredYet", err)
	}

	// hook 报错必须冒泡（授予失败不能回 204）。
	hook.err = errs.ErrConflict
	if err := svc.SetMechopsRole(ctx, 42, 7, "mechops_admin"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("hook error = %v, want wrapped errs.ErrConflict", err)
	}
}
