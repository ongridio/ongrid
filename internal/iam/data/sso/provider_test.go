package sso

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/stretchr/testify/require"
)

func TestDeleteProvider(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect, func(t *testing.T) {
			store, fixtures := sessionsForTest(t, dialect, 1)
			ctx, db := t.Context(), store.db
			other := fixtures[0]
			p := model.SSOProvider{Name: "Retired"}
			require.NoError(t, store.Save(ctx, &p))
			start := func(providerID uint64) *model.SSOTransaction {
				return &model.SSOTransaction{StateHash: rand.Text(), ProviderID: providerID, ProviderVersion: 1, ExpiresAt: time.Now().Add(time.Minute)}
			}
			pending, unrelated := start(p.ID), start(other.session.ProviderID)
			require.NoError(t, store.Start(ctx, pending))
			require.NoError(t, store.Start(ctx, unrelated))
			residual := model.LoginSession{ID: rand.Text(), ProviderID: p.ID, UserID: other.user.ID, ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, db.Create(&residual).Error)

			if dialect == "sqlite" {
				// A failed final delete must roll back both cleanup steps.
				require.NoError(t, db.Exec("CREATE TRIGGER block_delete BEFORE DELETE ON iam_sso_providers BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error)
				require.ErrorContains(t, store.DeleteProvider(ctx, p.ID, p.Version), "blocked")
				require.NoError(t, db.Where("state_hash = ?", pending.StateHash).Take(&model.SSOTransaction{}).Error)
				require.NoError(t, store.CheckSession(ctx, residual.ID, other.user.ID))
				require.NoError(t, db.Exec("DROP TRIGGER block_delete").Error)
			}

			// A test may finish discovery on another Manager during deletion.
			peer := New(db)
			started := make(chan error, 1)
			go func() { started <- peer.Start(ctx, start(p.ID)) }()
			require.NoError(t, store.DeleteProvider(ctx, p.ID, p.Version))
			if err := <-started; err != nil {
				require.ErrorIs(t, err, errs.ErrForbidden)
			}
			require.ErrorIs(t, peer.Start(ctx, start(p.ID)), errs.ErrForbidden)
			require.ErrorIs(t, store.CheckSession(ctx, residual.ID, other.user.ID), errs.ErrUnauthorized)
			var remaining []model.SSOTransaction
			require.NoError(t, db.Find(&remaining).Error)
			require.Len(t, remaining, 1)
			require.Equal(t, unrelated.StateHash, remaining[0].StateHash)
			require.NoError(t, store.CheckSession(ctx, other.session.ID, other.user.ID))
			require.NoError(t, other.rotate(ctx, peer, rand.Text()))
		})
	}
}
