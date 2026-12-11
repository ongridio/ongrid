package store

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// TestMembershipRoleAdmitsMechopsSection locks the two places that must agree
// before a section administrator (S 路段管理员) can actually be granted:
//
//  1. model.IsValidMembershipRole must accept mechops_section — otherwise
//     biz/membership.AddOrUpdate rejects the role before it ever reaches the DB
//     and the casbin g row (`g, <uid>, mechops_section, dom:<section>`) is never
//     written;
//  2. the org_memberships.role CHECK constraint must admit the same value —
//     otherwise the INSERT fails and the casbin sync is skipped.
//
// A junk role must still be refused by the CHECK constraint, so widening the
// two lists did not turn the column into a free-text field.
func TestMembershipRoleAdmitsMechopsSection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "iam.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.OrgMembership{}))

	// 1) validation gate
	require.True(t, model.IsValidMembershipRole(model.MembershipRoleMechopsSection))
	require.True(t, model.IsValidMembershipRole(model.MembershipRoleAdmin))
	require.True(t, model.IsValidMembershipRole(model.MembershipRoleMember))
	require.True(t, model.IsValidMembershipRole(model.MembershipRoleViewer))
	require.False(t, model.IsValidMembershipRole("mechops_auditor"),
		"mechops_auditor is not a role of the A/D/S/V set and must stay invalid")
	require.False(t, model.IsValidMembershipRole("nonsense"))

	// 2) persistence gate
	require.NoError(t, db.Create(&model.OrgMembership{
		UserID: 42, OrgID: 7, Role: model.MembershipRoleMechopsSection,
	}).Error, "CHECK constraint must admit mechops_section")

	var got model.OrgMembership
	require.NoError(t, db.Where("user_id = ? AND org_id = ?", 42, 7).First(&got).Error)
	require.Equal(t, model.MembershipRoleMechopsSection, got.Role)

	require.Error(t, db.Create(&model.OrgMembership{
		UserID: 43, OrgID: 7, Role: "nonsense",
	}).Error, "CHECK constraint must still refuse an unknown role")
}
