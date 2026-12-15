package sqlite

import (
	"context"
	"errors"
	"fmt"

	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/iam/biz/user"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// Repo is the GORM-backed biz/user.Repo. Construct via NewRepo.
type Repo struct {
	db *gorm.DB
}

// NewRepo builds the repo around an opened *gorm.DB.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

// compile-time interface check.
var _ biz.Repo = (*Repo)(nil)

// Create inserts u and writes back the generated ID / timestamps.
func (r *Repo) Create(ctx context.Context, u *model.User) error {
	if u == nil {
		return fmt.Errorf("%w: nil user", errs.ErrInvalid)
	}
	return dbx.WithContext(ctx, r.db).Create(u).Error
}

// GetByEmail returns the user matching email or errs.ErrNotFound.
func (r *Repo) GetByEmail(ctx context.Context, email string) (*model.User, error) {
	var u model.User
	if err := dbx.WithContext(ctx, r.db).Where("email = ?", email).First(&u).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

// GetByID returns the user matching id or errs.ErrNotFound.
func (r *Repo) GetByID(ctx context.Context, id uint64) (*model.User, error) {
	var u model.User
	if err := dbx.WithContext(ctx, r.db).First(&u, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errs.ErrNotFound
		}
		return nil, err
	}
	return &u, nil
}

// List returns every user ordered by id asc.
func (r *Repo) List(ctx context.Context) ([]*model.User, error) {
	var out []*model.User
	if err := dbx.WithContext(ctx, r.db).Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// Count returns the total number of users.
func (r *Repo) Count(ctx context.Context) (int64, error) {
	var n int64
	if err := dbx.WithContext(ctx, r.db).Model(&model.User{}).Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// protectLocalAdmin locks the first two eligible admins in a consistent order
// before locking the target. Concurrent changes cannot each count the other
// admin as the remaining recovery account. An installation with no eligible
// admin can still manage unrelated users and repair its login settings.
func protectLocalAdmin(db *gorm.DB, id uint64) error {
	if db.Dialector.Name() == "sqlite" {
		// SQLite ignores FOR UPDATE. Reserve the writer before reading.
		if err := db.Exec("UPDATE users SET id = id WHERE 0").Error; err != nil {
			return err
		}
	}
	required := db.Model(&model.ExternalIdentity{}).Select("1").
		Where("user_id = users.id AND required = ?", true)
	var ids []uint64
	err := db.Model(&model.User{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("role = ? AND status = ? AND pass_hash <> ? AND NOT EXISTS (?)",
			model.RoleAdmin, model.StatusActive, "", required).
		Order("id").Limit(2).Pluck("id", &ids).Error
	if err != nil {
		return fmt.Errorf("lock local administrators: %w", err)
	}
	if len(ids) == 1 && ids[0] == id {
		return biz.ErrLastLocalAdmin
	}
	return nil
}

// Delete removes a user and their memberships atomically. A missing user maps to errs.ErrNotFound.
func (r *Repo) Delete(ctx context.Context, id uint64) error {
	return dbx.Transaction(ctx, r.db, func(tx context.Context) error {
		db := dbx.WithContext(tx, r.db)
		if err := protectLocalAdmin(db, id); err != nil {
			return err
		}
		res := db.Delete(&model.User{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errs.ErrNotFound
		}
		if err := db.Where("user_id = ?", id).Delete(&model.OrgMembership{}).Error; err != nil {
			return fmt.Errorf("delete user memberships: %w", err)
		}
		if err := db.Where("user_id = ?", id).Delete(&model.ExternalIdentity{}).Error; err != nil {
			return fmt.Errorf("delete user identities: %w", err)
		}
		if err := db.Where("link_user_id = ?", id).Delete(&model.SSOTransaction{}).Error; err != nil {
			return fmt.Errorf("delete pending links: %w", err)
		}
		return db.Where("user_id = ?", id).Delete(&model.LoginSession{}).Error
	})
}

// UpdateRole sets role on the row with id=id. Missing row -> ErrNotFound.
func (r *Repo) UpdateRole(ctx context.Context, id uint64, role string) error {
	return r.updateFields(ctx, id, map[string]any{"role": role, "is_superuser": role == model.RoleAdmin}, true)
}

func (r *Repo) updateFields(ctx context.Context, id uint64, changes map[string]any, revoke bool) error {
	return dbx.Transaction(ctx, r.db, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, r.db)
		role, roleChanged := changes["role"]
		if changes["status"] == model.StatusDisabled || (roleChanged && role != model.RoleAdmin) {
			if err := protectLocalAdmin(db, id); err != nil {
				return err
			}
		}
		res := db.Model(&model.User{}).Where("id = ?", id).Updates(changes)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errs.ErrNotFound
		}
		if changes["role"] == model.RoleAdmin {
			// The update holds the same user lock as SetRequired. Roll it back
			// on conflict without silently lifting a sign-in restriction.
			required := db.Model(&model.ExternalIdentity{}).Select("1").
				Where("user_id = ? AND required = ?", id, true)
			var eligible int64
			if err := db.Model(&model.User{}).
				Where("id = ? AND pass_hash <> ? AND NOT EXISTS (?)", id, "", required).
				Count(&eligible).Error; err != nil {
				return err
			}
			if eligible == 0 {
				return biz.ErrAdminPasswordRequired
			}
		}
		if revoke {
			if err := db.Where("link_user_id = ?", id).Delete(&model.SSOTransaction{}).Error; err != nil {
				return err
			}
			return db.Where("user_id = ?", id).Delete(&model.LoginSession{}).Error
		}
		return nil
	})
}

// UpdateAccount keeps a rejected status change from partially saving a profile.
func (r *Repo) UpdateAccount(ctx context.Context, id uint64, patch biz.AccountPatch) error {
	changes := make(map[string]any, 3)
	if patch.DisplayName != nil {
		changes["display_name"] = *patch.DisplayName
	}
	if patch.Phone != nil {
		changes["phone"] = *patch.Phone
	}
	if patch.Status != nil {
		changes["status"] = *patch.Status
	}
	if len(changes) == 0 {
		return nil
	}
	return r.updateFields(ctx, id, changes, changes["status"] == model.StatusDisabled)
}

// UpdateSuperuser toggles is_superuser. ErrNotFound on missing row.
func (r *Repo) UpdateSuperuser(ctx context.Context, id uint64, isSuperuser bool) error {
	res := dbx.WithContext(ctx, r.db).Model(&model.User{}).Where("id = ?", id).Update("is_superuser", isSuperuser)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errs.ErrNotFound
	}
	return nil
}

// UpdatePassHash sets the argon2id-encoded password hash. ErrNotFound
// on missing row.
func (r *Repo) UpdatePassHash(ctx context.Context, id uint64, passHash string) error {
	return r.updateFields(ctx, id, map[string]any{"pass_hash": passHash}, true)
}
