package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/iam/biz/authz"
	"github.com/ongridio/ongrid/internal/iam/data/iamtest"
	membershipdata "github.com/ongridio/ongrid/internal/iam/data/membership/store"
	orgdata "github.com/ongridio/ongrid/internal/iam/data/org/store"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
)

func TestIAMMemberships(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect+"/InterruptedBackfill", func(t *testing.T) { testInterruptedBackfill(t, dialect) })
		t.Run(dialect+"/ExistingInstall", func(t *testing.T) { testExistingInstall(t, dialect) })
		t.Run(dialect+"/CurrentGrants", func(t *testing.T) { testCurrentGrants(t, dialect) })
	}
}

func testInterruptedBackfill(t *testing.T, dialect string) {
	db := iamtest.Open(t, dialect)
	ctx := t.Context()
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Org{}))
	// More than one batch, including users on both sides of the boundary.
	users := make([]model.User, 103)
	for i := range users {
		users[i] = model.User{Email: fmt.Sprintf("legacy-%d@example.test", i), Role: model.RoleUser}
	}
	users[0].Role, users[100].Role = model.RoleAdmin, model.RoleViewer
	require.NoError(t, db.Create(&users).Error)
	repo := orgdata.NewRepo(db)
	require.NoError(t, membershipdata.Migrate(db))
	require.NoError(t, membershipdata.Migrate(db))
	interrupted := errors.New("aborted before commit")
	err := dbx.Transaction(ctx, db, func(tx context.Context) error {
		if err := repo.SeedLegacyAccounts(tx, "root", ""); err != nil {
			return err
		}
		return interrupted
	})
	require.ErrorIs(t, err, interrupted)
	var count int64
	require.NoError(t, db.Model(&model.Org{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Model(&model.OrgMembership{}).Count(&count).Error)
	require.Zero(t, count)

	require.NoError(t, membershipdata.Migrate(db))
	require.NoError(t, repo.SeedLegacyAccounts(ctx, "root", ""))
	var rows []model.OrgMembership
	require.NoError(t, db.Order("user_id").Find(&rows).Error)
	require.Len(t, rows, len(users))
	for i, row := range rows {
		want := model.MembershipRoleMember
		if i == 0 {
			want = model.MembershipRoleAdmin
		} else if i == 100 {
			want = model.MembershipRoleViewer
		}
		require.Equal(t, want, row.Role)
		require.Equal(t, users[i].ID, row.UserID)
	}
	// Deliberate removal of the last organization must not rearm the seed.
	require.NoError(t, db.Where("org_id = ?", rows[0].OrgID).Delete(&model.OrgMembership{}).Error)
	require.NoError(t, db.Delete(&model.Org{}, rows[0].OrgID).Error)
	require.NoError(t, membershipdata.Migrate(db))
	require.NoError(t, repo.SeedLegacyAccounts(ctx, "root", ""))
	require.NoError(t, db.Model(&model.OrgMembership{}).Count(&count).Error)
	require.Zero(t, count)
}

func testExistingInstall(t *testing.T, dialect string) {
	db := iamtest.Open(t, dialect)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Org{}, &model.OrgMembership{}))
	require.NoError(t, db.Create(&model.User{Email: "unassigned@example.test"}).Error)
	require.NoError(t, membershipdata.Migrate(db))
	require.NoError(t, orgdata.NewRepo(db).SeedLegacyAccounts(t.Context(), "root", ""))
	var count int64
	require.NoError(t, db.Model(&model.OrgMembership{}).Count(&count).Error)
	require.Zero(t, count)
}

func testCurrentGrants(t *testing.T, dialect string) {
	db := iamtest.Open(t, dialect)
	ctx := t.Context()
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Org{}, &model.OrgMembership{}))
	user := model.User{Email: "member@example.test"}
	require.NoError(t, db.Create(&user).Error)
	orgs := []model.Org{{Name: "read-only"}, {Name: "write"}}
	require.NoError(t, db.Create(&orgs).Error)
	read, write := orgs[0].ID, orgs[1].ID
	require.NoError(t, db.Create(&[]model.OrgMembership{
		{UserID: user.ID, OrgID: read, Role: model.MembershipRoleViewer},
		{UserID: user.ID, OrgID: write, Role: model.MembershipRoleMember},
	}).Error)
	enforcer, err := authz.New(db, membershipdata.NewRepo(db), nil)
	require.NoError(t, err)
	require.NoError(t, enforcer.SeedRolePolicies(ctx))
	// A stale grouping rule cannot elevate the role read from the database.
	require.NoError(t, enforcer.SyncMembership(ctx, user.ID, read, model.MembershipRoleAdmin))
	require.False(t, enforcer.Allow(ctx, user.ID, read, "device:shell", "exec"))
	require.True(t, enforcer.Allow(ctx, user.ID, write, "device:shell", "exec"))
	require.True(t, enforcer.AllowAnyOrg(ctx, user.ID, "device:shell", "exec"))
	require.False(t, enforcer.Allow(ctx, user.ID, 0, "device:shell", "exec"))
	require.NoError(t, db.Delete(&model.Org{}, write).Error)
	require.False(t, enforcer.AllowAnyOrg(ctx, user.ID, "device:shell", "exec"))
	ids, err := enforcer.UserOrgs(ctx, user.ID)
	require.NoError(t, err)
	require.Equal(t, []uint64{read}, ids)
	require.NoError(t, db.Model(&user).Update("status", model.StatusDisabled).Error)
	require.False(t, enforcer.AllowAnyOrg(ctx, user.ID, "device:shell", "read"))
	failed, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, enforcer.AllowAnyOrg(failed, user.ID, "device:shell", "read"))
	_, err = enforcer.UserOrgs(failed, user.ID)
	require.ErrorIs(t, err, context.Canceled)
}

// Measure the indexed grant lookup and role decision together, without HTTP
// or JWT/session verification. Each user has one independent membership.
func BenchmarkIAMAuthorization(b *testing.B) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		b.Run(dialect, func(b *testing.B) {
			db := iamtest.Open(b, dialect)
			require.NoError(b, db.AutoMigrate(&model.User{}, &model.Org{}, &model.OrgMembership{}))
			org := model.Org{Name: "benchmark"}
			require.NoError(b, db.Create(&org).Error)
			users := make([]model.User, 1000)
			for i := range users {
				users[i] = model.User{Email: fmt.Sprintf("u%d@example.test", i)}
			}
			require.NoError(b, db.CreateInBatches(&users, 100).Error)
			grants := make([]model.OrgMembership, len(users))
			for i, user := range users {
				grants[i] = model.OrgMembership{UserID: user.ID, OrgID: org.ID, Role: model.MembershipRoleViewer}
			}
			require.NoError(b, db.CreateInBatches(&grants, 100).Error)
			enforcer, err := authz.New(db, membershipdata.NewRepo(db), nil)
			require.NoError(b, err)
			ctx := b.Context()
			require.NoError(b, enforcer.SeedRolePolicies(ctx))
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for i := 0; pb.Next(); i++ {
					if !enforcer.AllowAnyOrg(ctx, users[i%len(users)].ID, "device:shell", "read") {
						b.Error("unexpected denial")
						return
					}
				}
			})
		})
	}
}
