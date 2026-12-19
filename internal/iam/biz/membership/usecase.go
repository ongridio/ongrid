// Package membership is the iam OrgMembership usecase. AddMember /
// ChangeRole / RemoveMember + listing helpers; every mutation also
// syncs the casbin g policies via the injected CasbinHook so the
// truth table and casbin_rule never drift.
package membership

import (
	"context"
	"fmt"

	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// Repo is the narrow data contract.
type Repo interface {
	Upsert(ctx context.Context, userID, orgID uint64, role string) (*model.OrgMembership, error)
	Delete(ctx context.Context, userID, orgID uint64) error
	DeleteByOrg(ctx context.Context, orgID uint64) error
	DeleteByUser(ctx context.Context, userID uint64) error
	ListByOrg(ctx context.Context, orgID uint64) ([]model.MembershipWithUser, error)
	ListByUser(ctx context.Context, userID uint64) ([]model.MembershipWithOrg, error)
	All(ctx context.Context) ([]model.OrgMembership, error)
}

// CasbinHook is the narrow authz contract.
type CasbinHook interface {
	SyncMembership(ctx context.Context, userID, orgID uint64, role string) error
	RevokeMembership(ctx context.Context, userID, orgID uint64) error
	// SetMechopsRole sets (or clears, role=="") the mechops role of ONE
	// (user, org). It strips only that pair's mechops rows, so the platform
	// role row coexists (T-51 §2.1).
	SetMechopsRole(ctx context.Context, userID, orgID uint64, role string) error
}

// Service is the public usecase.
type Service struct {
	repo  Repo
	authz CasbinHook
}

// New wires the service.
func New(repo Repo, authz CasbinHook) *Service {
	return &Service{repo: repo, authz: authz}
}

// AddOrUpdate upserts a membership and syncs casbin. role must be one
// of model.MembershipRole* constants.
func (s *Service) AddOrUpdate(ctx context.Context, userID, orgID uint64, role string) (*model.OrgMembership, error) {
	if !model.IsValidMembershipRole(role) {
		return nil, fmt.Errorf("%w: invalid role %q", errs.ErrInvalid, role)
	}
	row, err := s.repo.Upsert(ctx, userID, orgID, role)
	if err != nil {
		return nil, err
	}
	if s.authz != nil {
		if err := s.authz.SyncMembership(ctx, userID, orgID, role); err != nil {
			return nil, fmt.Errorf("sync casbin: %w", err)
		}
	}
	return row, nil
}

// Remove deletes a membership and revokes casbin.
func (s *Service) Remove(ctx context.Context, userID, orgID uint64) error {
	if err := s.repo.Delete(ctx, userID, orgID); err != nil {
		return err
	}
	if s.authz != nil {
		if err := s.authz.RevokeMembership(ctx, userID, orgID); err != nil {
			return fmt.Errorf("revoke casbin: %w", err)
		}
	}
	return nil
}

// SetMechopsRole sets or clears a user's mechops role in ONE centre
// (role == "" clears it). This is the real grant entry point Q5/Q7 asked for;
// it lives on the member surface because that surface already owns
// "user × org × role" writes and is guarded platform-side.
//
// Validation is exactly three rules (design §2.1 ③):
//  1. role ∈ the five namespaced role names, or "" to clear;
//  2. the target org exists and the user is a member of it — the g row needs a
//     domain to hang on, and a role without a domain grants nothing while
//     looking granted;
//  3. nothing else. Different roles in different centres are LEGAL (D-4);
//     v1.0's `mechops.role_conflict` (409) is deleted with the constraint that
//     produced it.
//
// Idempotent: re-setting the same (user, org, role) is a no-op.
//
// The write is per centre on purpose: with multi-centre roles, "set my role"
// has no single answer, so (user, org, role) is the atomic unit and a bulk
// grant is N calls by the caller.
func (s *Service) SetMechopsRole(ctx context.Context, userID, orgID uint64, role string) error {
	if role != "" && !mechopsperm.IsRole(role) {
		return fmt.Errorf("%w: %q is not a mechops role", errs.ErrInvalid, role)
	}
	if s.authz == nil {
		return fmt.Errorf("%w: authorization policy is not wired", errs.ErrNotWiredYet)
	}
	rows, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return err
	}
	member := false
	for _, m := range rows {
		if m.OrgID == orgID {
			member = true
			break
		}
	}
	if !member {
		// 400 not 404: the caller's request body names an org the user does not
		// belong to, which is a malformed grant, not a missing resource.
		return fmt.Errorf("%w: user %d is not a member of org %d", errs.ErrInvalid, userID, orgID)
	}
	if err := s.authz.SetMechopsRole(ctx, userID, orgID, role); err != nil {
		return fmt.Errorf("set mechops role: %w", err)
	}
	return nil
}

// ListByOrg returns members of an org, joined with user rows.
func (s *Service) ListByOrg(ctx context.Context, orgID uint64) ([]model.MembershipWithUser, error) {
	return s.repo.ListByOrg(ctx, orgID)
}

// ListByUser returns orgs the user belongs to, joined with org rows.
func (s *Service) ListByUser(ctx context.Context, userID uint64) ([]model.MembershipWithOrg, error) {
	return s.repo.ListByUser(ctx, userID)
}

// All returns every membership row (used by Authorizer hydrate).
func (s *Service) All(ctx context.Context) ([]model.OrgMembership, error) {
	return s.repo.All(ctx)
}
