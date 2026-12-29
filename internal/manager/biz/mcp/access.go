package mcp

import (
	"context"
	"fmt"
	"slices"

	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
	model "github.com/ongridio/ongrid/internal/manager/model/mcp"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// AccountDirectory bridges IAM at startup. A single lookup handles bulk
// validation when editing grants, or just the initiator when invoking.
type AccountDirectory func(context.Context, []uint64) (bool, error)

func (u *Usecase) SetAccountDirectory(accounts AccountDirectory) { u.accounts = accounts }

func (u *Usecase) normalizeAccess(ctx context.Context, s *model.Server, create bool) error {
	if create && s.AccessMode == "" {
		s.AccessMode = model.AccessAll
	}
	switch s.AccessMode {
	case "", model.AccessAll:
		if len(s.AllowedUserIDs) > 0 {
			return fmt.Errorf("%w: selected accounts require selected access mode", errs.ErrInvalid)
		}
	case model.AccessSelected:
		// An empty selection intentionally grants nobody access.
		if len(s.AllowedUserIDs) == 0 {
			return nil
		}
		slices.Sort(s.AllowedUserIDs)
		s.AllowedUserIDs = slices.Compact(s.AllowedUserIDs)
		if s.AllowedUserIDs[0] == 0 {
			return fmt.Errorf("%w: invalid account ID", errs.ErrInvalid)
		}
		if u.accounts == nil {
			return errs.ErrNotWiredYet
		}
		ok, err := u.accounts(ctx, s.AllowedUserIDs)
		if err != nil {
			return fmt.Errorf("validate MCP accounts: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w: select active accounts", errs.ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: unknown MCP access mode", errs.ErrInvalid)
	}
	return nil
}

func eligible(s *model.Server, id uint64) bool {
	if !s.Enabled {
		return false
	}
	switch s.AccessMode {
	case "", model.AccessAll:
		return true
	case model.AccessSelected:
		return id != 0 && slices.Contains(s.AllowedUserIDs, id)
	default:
		return false
	}
}

func (u *Usecase) active(ctx context.Context, id uint64) bool {
	if u.accounts == nil || id == 0 || tenantctx.SharedAccount(ctx) {
		return false
	}
	ok, err := u.accounts(ctx, []uint64{id})
	return err == nil && ok
}

func (u *Usecase) allowed(ctx context.Context, s *model.Server, id uint64) bool {
	return eligible(s, id) && (s.AccessMode != model.AccessSelected || u.active(ctx, id))
}

// ListCallable is the user-facing catalog. Background discovery must still
// probe all enabled registrations without granting any user the same access.
func (u *Usecase) ListCallable(ctx context.Context) ([]*model.Server, error) {
	id, _ := artifact.Caller(ctx)
	rows, err := u.ListEnabled(ctx)
	if err != nil {
		return nil, err
	}
	return u.filter(ctx, id, rows), nil
}

// VisibleServers re-reads policy once per chat turn and worker.
func (u *Usecase) VisibleServers(ctx context.Context, id uint64) (map[uint64]bool, error) {
	rows, err := u.repo.ListAccess(ctx, id)
	if err != nil {
		return nil, err
	}
	ids := make(map[uint64]bool, len(rows))
	for _, s := range u.filter(ctx, id, rows) {
		ids[s.ID] = true
	}
	return ids, nil
}

func (u *Usecase) filter(ctx context.Context, id uint64, rows []*model.Server) []*model.Server {
	var checked, active bool
	out := rows[:0]
	for _, s := range rows {
		if !eligible(s, id) {
			continue
		}
		if s.AccessMode == model.AccessSelected {
			if !checked {
				active = u.active(ctx, id)
				checked = true
			}
			if !active {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// ProposalRevision checks access before touching credentials or creating
// an approval. Execution checks the persisted proposer again.
func (u *Usecase) ProposalRevision(ctx context.Context, name string, actor uint64) (string, error) {
	s, err := u.repo.GetByName(ctx, name)
	if err != nil {
		return "", err
	}
	if !u.allowed(ctx, s, actor) {
		return "", errs.ErrForbidden
	}
	return u.serverRevision(ctx, s)
}
