// Package store is the GORM-backed data layer for org memberships.
package store

import (
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ongridio/ongrid/internal/iam/model"
)

// Migrate brings the org_memberships schema up to date.
//
// 三步顺序（合并 upstream 时两边各加了一步，这里都保留）：
//
//  1. CHECK-constraint 升级先跑：它要看**建表时那条** constraint（AutoMigrate
//     既不做 diff 也不重写 CHECK）。全新库上它是 no-op（HasTable 为假直接返回），
//     建表交给 AutoMigrate —— 所以它不会抢在 bootstrap 记录之前把表建出来。
//  2. 记录 MembershipBootstrap 初始态（upstream）：必须在建 org_memberships
//     表**之前**写，否则"DDL 与 bootstrap 之间重启"会丢掉 pending 的 backfill 标记
//     （那时 HasTable 已经为真，会被误判成"老库、不需要回填"）。
//  3. AutoMigrate 建/补 org_memberships（模型 tag 就是最新的 CHECK）。
func Migrate(db *gorm.DB) error {
	if err := upgradeRoleCheckConstraint(db); err != nil {
		return err
	}
	if err := db.AutoMigrate(&model.MembershipBootstrap{}); err != nil {
		return err
	}
	// HasTable returns false on metadata errors. Abort instead of treating
	// an unreadable database as a new installation.
	tables, err := db.Migrator().GetTables()
	if err != nil {
		return err
	}
	state := model.MembershipBootstrap{
		ID:      1,
		Pending: !slices.Contains(tables, (model.OrgMembership{}).TableName()),
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&state).Error; err != nil {
		return err
	}
	return db.AutoMigrate(&model.OrgMembership{})
}
