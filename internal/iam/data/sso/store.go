package sso

import (
	"context"
	"errors"
	"time"

	biz "github.com/ongridio/ongrid/internal/iam/biz/sso"
	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store struct {
	db           *gorm.DB
	sqliteWriter chan struct{}
}

func New(db *gorm.DB) *Store {
	s := &Store{db: db}
	if db.Dialector.Name() == "sqlite" {
		s.sqliteWriter = make(chan struct{}, 1)
	}
	return s
}

// lockedWrite is for decisions that read policy before modifying IAM rows.
// SQLite ignores FOR UPDATE. Reserve its writer before the first read so
// competing writers wait under busy_timeout instead of upgrading a stale
// WAL snapshot (SQLITE_BUSY_SNAPSHOT). No rows are modified by this statement.
func (s *Store) lockedWrite(ctx context.Context, fn func(context.Context) error) error {
	// Queue local SQLite writers before taking a pooled connection. SQLite's
	// busy handler can otherwise starve individual requests under steady load.
	if s.sqliteWriter != nil {
		select {
		case s.sqliteWriter <- struct{}{}:
			defer func() { <-s.sqliteWriter }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return dbx.Transaction(ctx, s.db, func(tx context.Context) error {
		if s.sqliteWriter != nil {
			if err := dbx.WithContext(tx, s.db).Exec("UPDATE iam_login_sessions SET expires_at = expires_at WHERE 0").Error; err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

func (s *Store) Providers(ctx context.Context, enabledOnly bool) ([]model.SSOProvider, error) {
	q := dbx.WithContext(ctx, s.db).Order("id")
	if enabledOnly {
		q = q.Where("enabled = ?", true)
	}
	out := []model.SSOProvider{}
	err := q.Find(&out).Error
	return out, err
}

func (s *Store) Provider(ctx context.Context, id uint64) (*model.SSOProvider, error) {
	var p model.SSOProvider
	err := dbx.WithContext(ctx, s.db).First(&p, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.ErrNotFound
	}
	return &p, err
}

func (s *Store) Save(ctx context.Context, p *model.SSOProvider) error {
	db := dbx.WithContext(ctx, s.db)
	var duplicate int64
	if err := db.Model(&model.SSOProvider{}).Where("name = ? AND id <> ?", p.Name, p.ID).Count(&duplicate).Error; err != nil {
		return err
	}
	if duplicate > 0 {
		return errs.ErrConflict
	}
	if p.ID == 0 {
		p.Version = 1
		return db.Create(p).Error
	}
	previous := p.Version
	p.Version++
	return dbx.Transaction(ctx, s.db, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		res := db.Model(p).Where("version = ?", previous).
			Select("Name", "ClientSecret", "RedirectURL", "OrgID", "AutoRegister", "Enabled", "Policy", "Version", "UpdatedAt").Updates(p)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errs.ErrConflict
		}
		if !p.Enabled {
			return db.Where("provider_id = ?", p.ID).Delete(&model.LoginSession{}).Error
		}
		return nil
	})
}

// Resolve takes the same provider lock before creating a binding. Never
// implicitly unlink an account, even if the provider is already disabled.
func (s *Store) DeleteProvider(ctx context.Context, id, version uint64) error {
	return s.lockedWrite(ctx, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		var p model.SSOProvider
		err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "enabled", "version").Take(&p, id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.ErrNotFound
		}
		if err != nil {
			return err
		}
		if p.Enabled {
			return biz.ErrProviderEnabled
		}
		if p.Version != version {
			return errs.ErrConflict
		}
		var linked int64
		if err := db.Model(&model.ExternalIdentity{}).Where("provider_id = ?", id).Count(&linked).Error; err != nil {
			return err
		}
		if linked != 0 {
			return biz.ErrProviderLinked
		}
		if err := db.Where("provider_id = ?", id).Delete(&model.SSOTransaction{}).Error; err != nil {
			return err
		}
		if err := db.Where("provider_id = ?", id).Delete(&model.LoginSession{}).Error; err != nil {
			return err
		}
		return db.Delete(&p).Error
	})
}

func (s *Store) Start(ctx context.Context, tx *model.SSOTransaction) error {
	db := dbx.WithContext(ctx, s.db)
	if err := db.Where("expires_at <= ?", time.Now()).Delete(&model.SSOTransaction{}).Error; err != nil {
		return err
	}
	// Discovery or a link preview can outlive a provider. Serialize the
	// insert with deletion, including tests of disabled providers.
	return s.lockedWrite(ctx, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		err := db.Clauses(clause.Locking{Strength: "SHARE"}).Select("id").
			Where("id = ? AND version = ?", tx.ProviderID, tx.ProviderVersion).Take(&model.SSOProvider{}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.ErrForbidden
		}
		if err != nil {
			return err
		}
		return db.Create(tx).Error
	})
}

func (s *Store) Consume(ctx context.Context, stateHash, verifierHash string, linkUserID uint64) (*model.SSOTransaction, error) {
	db := dbx.WithContext(ctx, s.db)
	var tx model.SSOTransaction
	err := db.Where("state_hash = ? AND verifier_hash = ? AND link_user_id = ? AND expires_at > ?", stateHash, verifierHash, linkUserID, time.Now()).First(&tx).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	res := db.Where("state_hash = ? AND expires_at > ?", stateHash, time.Now()).Delete(&model.SSOTransaction{})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, errs.ErrUnauthorized
	}
	return &tx, nil
}

func (s *Store) Bindings(ctx context.Context, userID uint64) ([]model.ExternalIdentity, error) {
	var rows []model.ExternalIdentity
	err := dbx.WithContext(ctx, s.db).Select("provider_id", "required").Where("user_id = ?", userID).Find(&rows).Error
	return rows, err
}

// Lock the owning user first. A pending link or unlink may race a new
// single-provider requirement set after the user's password was verified.
func checkBindingEdit(db *gorm.DB, userID uint64) error {
	var required []model.ExternalIdentity
	if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
		Where("user_id = ? AND required = ?", userID, true).Limit(1).Find(&required).Error; err != nil {
		return err
	}
	if len(required) != 0 {
		return errs.ErrForbidden
	}
	return nil
}

func (s *Store) Unlink(ctx context.Context, userID, providerID uint64) error {
	return s.lockedWrite(ctx, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		var owner model.User
		if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).First(&owner, userID).Error; err != nil {
			return err
		}
		if owner.Status != model.StatusActive || owner.PassHash == "" {
			return errs.ErrForbidden
		}
		var binding model.ExternalIdentity
		if err := db.Where("user_id = ? AND provider_id = ?", userID, providerID).First(&binding).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrNotFound
			}
			return err
		}
		if err := checkBindingEdit(db, owner.ID); err != nil {
			return err
		}
		if err := db.Where("link_user_id = ? AND provider_id = ?", userID, providerID).Delete(&model.SSOTransaction{}).Error; err != nil {
			return err
		}
		if err := db.Where("binding_id = ?", binding.ID).Delete(&model.LoginSession{}).Error; err != nil {
			return err
		}
		return db.Where("user_id = ? AND provider_id = ?", userID, providerID).Delete(&model.ExternalIdentity{}).Error
	})
}

// RegistrationOrgsExist takes distinct target IDs. During provisioning the
// shared locks keep every selected organization alive through commit.
func (s *Store) RegistrationOrgsExist(ctx context.Context, ids []uint64) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	var found []uint64
	err := dbx.WithContext(ctx, s.db).Model(&model.Org{}).
		Clauses(clause.Locking{Strength: "SHARE"}).Where("id IN ?", ids).Pluck("id", &found).Error
	return len(found) == len(ids), err
}

// Resolve serializes provisioning per provider, then rechecks its version.
// The account, viewer membership and identity either commit together or roll back.
func (s *Store) Resolve(ctx context.Context, tx *model.SSOTransaction, subjectKey string, registration *model.OIDCRegistration) (model.OIDCResolution, error) {
	var result model.OIDCResolution
	err := s.lockedWrite(ctx, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		var p model.SSOProvider
		err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND version = ? AND enabled = ?", tx.ProviderID, tx.ProviderVersion, true).First(&p).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.ErrForbidden
		}
		if err != nil {
			return err
		}
		var identity model.ExternalIdentity
		err = db.Where("provider_id = ? AND subject_key = ?", p.ID, subjectKey).First(&identity).Error
		if err == nil {
			if tx.LinkUserID != 0 && tx.LinkUserID != identity.UserID {
				return errs.ErrConflict
			}
			result.UserID, result.BindingID = identity.UserID, identity.ID
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if tx.LinkUserID != 0 {
			var owner model.User
			if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).First(&owner, tx.LinkUserID).Error; err != nil {
				return errs.ErrForbidden
			}
			if owner.Status != model.StatusActive || owner.PassHash == "" {
				return errs.ErrForbidden
			}
			if err := checkBindingEdit(db, owner.ID); err != nil {
				return err
			}
			var count int64
			if err := db.Model(&model.ExternalIdentity{}).Where("user_id = ? AND provider_id = ?", owner.ID, p.ID).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return errs.ErrConflict
			}
			result.UserID = owner.ID
		} else {
			if !p.AutoRegister {
				return errs.ErrForbidden
			}
			if registration == nil {
				return errs.ErrNotFound
			}
			candidate := registration.Account
			if candidate == nil || len(registration.OrgIDs) == 0 {
				return errs.ErrForbidden
			}
			ok, err := s.RegistrationOrgsExist(ctx, registration.OrgIDs)
			if err != nil {
				return err
			}
			if !ok {
				return errs.ErrForbidden
			}
			var count int64
			if err := db.Model(&model.User{}).Where("email = ?", candidate.Email).Count(&count).Error; err != nil {
				return err
			}
			if count != 0 {
				return errs.ErrConflict
			}
			if err := db.Create(candidate).Error; err != nil {
				return err
			}
			result.UserID = candidate.ID
			grants := make([]model.OrgMembership, 0, len(registration.OrgIDs))
			for _, orgID := range registration.OrgIDs {
				grants = append(grants, model.OrgMembership{OrgID: orgID, UserID: result.UserID, Role: model.MembershipRoleViewer})
			}
			if err := db.Create(&grants).Error; err != nil {
				return err
			}
			result.Created = true
		}
		row := model.ExternalIdentity{ProviderID: p.ID, SubjectKey: subjectKey, UserID: result.UserID}
		res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errs.ErrConflict
		}
		result.BindingID = row.ID
		return nil
	})
	return result, err
}

// AuthorizeSession checks the exact binding on sign-in and every refresh.
// Zero bindingID denotes a password session.
func (s *Store) AuthorizeSession(ctx context.Context, userID, bindingID uint64) error {
	var rows []struct {
		ID       uint64
		Required bool
		Enabled  bool
	}
	err := dbx.WithContext(ctx, s.db).Table("iam_external_identities AS i").
		Select("i.id, i.required, p.enabled").
		Joins("LEFT JOIN iam_sso_providers AS p ON p.id = i.provider_id").
		Where("i.user_id = ? AND (i.required = ? OR i.id = ?)", userID, true, bindingID).Scan(&rows).Error
	if err != nil {
		return err
	}
	allowed := bindingID == 0
	for _, row := range rows {
		if row.Required && row.ID != bindingID {
			return errs.ErrForbidden
		}
		if row.ID == bindingID {
			allowed = row.Enabled
		}
	}
	if !allowed {
		return errs.ErrForbidden
	}
	return nil
}

func (s *Store) Members(ctx context.Context, providerID uint64) ([]model.OIDCMember, error) {
	rows := []model.OIDCMember{}
	err := dbx.WithContext(ctx, s.db).Table("iam_external_identities AS i").
		Select("i.user_id, u.email, i.required, (u.role = ?) AS admin", model.RoleAdmin).
		Joins("JOIN users AS u ON i.user_id = u.id").
		Where("i.provider_id = ?", providerID).Order("u.email").Scan(&rows).Error
	return rows, err
}

// SetRequired serializes policy changes and unlink on the same user. An
// administrator can always release a restriction, even on a disabled provider.
func (s *Store) SetRequired(ctx context.Context, providerID, userID uint64, required bool) error {
	return s.lockedWrite(ctx, func(ctx context.Context) error {
		db := dbx.WithContext(ctx, s.db)
		var p model.SSOProvider
		lock := clause.Locking{Strength: "UPDATE"}
		if err := db.Clauses(lock).First(&p, providerID).Error; err != nil {
			return errs.ErrNotFound
		}
		var account model.User
		if err := db.Clauses(lock).First(&account, userID).Error; err != nil {
			return errs.ErrNotFound
		}
		if required && (!p.Enabled || account.Role == model.RoleAdmin || account.Status != model.StatusActive) {
			return errs.ErrForbidden
		}
		var binding model.ExternalIdentity
		if err := db.Where("provider_id = ? AND user_id = ?", providerID, userID).First(&binding).Error; err != nil {
			return errs.ErrNotFound
		}
		if required {
			var count int64
			if err := db.Model(&model.ExternalIdentity{}).Where("user_id = ? AND required = ? AND id <> ?", userID, true, binding.ID).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return errs.ErrConflict
			}
			if err := db.Where("user_id = ? AND binding_id <> ?", userID, binding.ID).Delete(&model.LoginSession{}).Error; err != nil {
				return err
			}
		}
		return db.Model(&binding).Update("required", required).Error
	})
}
