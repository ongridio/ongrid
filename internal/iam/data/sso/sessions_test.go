package sso

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/iam/data/iamtest"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sessionFixture struct {
	user    model.User
	session model.LoginSession
}

// Use the actual WAL and connection pool settings, including multiple writers.
func sessionsForTest(t testing.TB, dialect string, n int) (*Store, []sessionFixture) {
	t.Helper()
	db := iamtest.Open(t, dialect)
	require.NoError(t, db.AutoMigrate(&model.User{}))
	require.NoError(t, Migrate(db))
	p := model.SSOProvider{Name: rand.Text(), Enabled: true, Version: 1}
	require.NoError(t, db.Create(&p).Error)
	store := New(db)
	fixtures := make([]sessionFixture, n)
	for i := range fixtures {
		f := &fixtures[i]
		f.user = model.User{Email: rand.Text() + "@example.test", Role: model.RoleViewer}
		require.NoError(t, db.Create(&f.user).Error)
		binding := model.ExternalIdentity{ProviderID: p.ID, UserID: f.user.ID, SubjectKey: rand.Text()}
		require.NoError(t, db.Create(&binding).Error)
		f.session = model.LoginSession{ID: rand.Text(), UserID: f.user.ID, BindingID: binding.ID, RefreshDigest: rand.Text(), ExpiresAt: time.Now().Add(48 * time.Hour)}
		require.NoError(t, store.Advance(t.Context(), &f.user, &f.session, ""))
	}
	return store, fixtures
}

func (f *sessionFixture) rotate(ctx context.Context, store *Store, digest string) error {
	next := f.session
	next.RefreshDigest = digest
	next.ExpiresAt = time.Now().Add(48 * time.Hour)
	if err := store.Advance(ctx, &f.user, &next, f.session.RefreshDigest); err != nil {
		return err
	}
	f.session = next
	return nil
}

func TestSessionSQLiteCanceledWriter(t *testing.T) {
	store, fixtures := sessionsForTest(t, "sqlite", 1)
	f := fixtures[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, store.lockedWrite(t.Context(), func(context.Context) error {
		cancel()
		returned := f.rotate(ctx, store, rand.Text())
		assert.ErrorIs(t, returned, context.Canceled)
		return nil
	}))
	require.NoError(t, f.rotate(t.Context(), store, rand.Text()))
}

func TestSessionConcurrency(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect+"/SingleUse", func(t *testing.T) { testConcurrentRefresh(t, dialect) })
		t.Run(dialect+"/Revoke", func(t *testing.T) { testRefreshDuringRevocation(t, dialect) })
		t.Run(dialect+"/Disable", func(t *testing.T) { testRefreshDuringProviderDisable(t, dialect) })
	}
}

func testConcurrentRefresh(t *testing.T, dialect string) {
	store, fixtures := sessionsForTest(t, dialect, 1)
	// Independent stores must still coordinate through the database.
	stores := []*Store{store, New(store.db)}
	ctx := t.Context()
	const attempts = 16
	start := make(chan struct{})
	results := make(chan error, attempts)
	for i := range attempts {
		go func(f sessionFixture, writer *Store) {
			<-start
			results <- f.rotate(ctx, writer, rand.Text())
		}(fixtures[0], stores[i%len(stores)])
	}
	close(start)
	var accepted int
	for range attempts {
		if err := <-results; err == nil {
			accepted++
		} else {
			assert.ErrorIs(t, err, errs.ErrUnauthorized)
		}
	}
	require.Equal(t, 1, accepted)
	f := fixtures[0]
	rows, err := store.Sessions(ctx, f.user.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEqual(t, f.session.RefreshDigest, rows[0].RefreshDigest)
	require.WithinDuration(t, *f.session.LimitAt, rows[0].ExpiresAt, time.Millisecond)
}

func testRefreshDuringRevocation(t *testing.T, dialect string) {
	store, fixtures := sessionsForTest(t, dialect, 8)
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, len(fixtures)*2)
	for _, f := range fixtures {
		go func(f sessionFixture) {
			<-start
			err := f.rotate(ctx, store, rand.Text())
			if errors.Is(err, errs.ErrUnauthorized) {
				err = nil // Revocation won.
			}
			results <- err
		}(f)
		go func() {
			<-start
			results <- store.Revoke(ctx, f.user.ID, f.session.ID)
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	for _, f := range fixtures {
		require.ErrorIs(t, store.CheckSession(ctx, f.session.ID, f.user.ID), errs.ErrUnauthorized)
	}
}

func testRefreshDuringProviderDisable(t *testing.T, dialect string) {
	store, fixtures := sessionsForTest(t, dialect, 8)
	ctx := t.Context()
	provider, err := store.Provider(ctx, fixtures[0].session.ProviderID)
	require.NoError(t, err)
	provider.Enabled = false
	start := make(chan struct{})
	results := make(chan error, len(fixtures))
	for _, f := range fixtures {
		go func() {
			<-start
			results <- f.rotate(ctx, store, rand.Text())
		}()
	}
	close(start)
	assert.NoError(t, store.Save(ctx, provider))
	for range fixtures {
		if err := <-results; err != nil {
			assert.ErrorIs(t, err, errs.ErrUnauthorized)
		}
	}
	// Re-enabling the provider must not revive a login, even when rotation
	// committed just before the disable transaction acquired its lock.
	provider.Enabled = true
	require.NoError(t, store.Save(ctx, provider))
	for _, f := range fixtures {
		require.ErrorIs(t, store.CheckSession(ctx, f.session.ID, f.user.ID), errs.ErrUnauthorized)
	}
}

// Independent users share a provider. Each worker rotates only its own session.
func BenchmarkSession(b *testing.B) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		b.Run(dialect, func(b *testing.B) { benchmarkSession(b, dialect) })
	}
}

func benchmarkSession(b *testing.B, dialect string) {
	for _, op := range []string{"Check", "Refresh"} {
		b.Run(op, func(b *testing.B) {
			store, fixtures := sessionsForTest(b, dialect, runtime.GOMAXPROCS(0))
			var worker atomic.Int64
			ctx := b.Context()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				f := fixtures[worker.Add(1)-1]
				for i := 1; pb.Next(); i++ {
					var err error
					if op == "Refresh" {
						err = f.rotate(ctx, store, fmt.Sprintf("%064x", i))
					} else {
						err = store.CheckSession(ctx, f.session.ID, f.user.ID)
					}
					if err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}
