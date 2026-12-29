package sso

import (
	"context"
	"errors"
	"time"

	"github.com/ongridio/ongrid/internal/iam/model"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CheckSession is the hot path. Revocation and policy changes remove affected
// rows transactionally, so all managers see revocations without local caches.
func (s *Store) CheckSession(ctx context.Context, id string, userID uint64) error {
	var count int64
	err := dbx.WithContext(ctx, s.db).Model(&model.LoginSession{}).
		Where("id = ? AND user_id = ? AND expires_at > ?", id, userID, time.Now()).Count(&count).Error
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.ErrUnauthorized
	}
	return nil
}

func (s *Store) Sessions(ctx context.Context, userID uint64) ([]model.LoginSession, error) {
	rows := []model.LoginSession{}
	err := dbx.WithContext(ctx, s.db).Where("user_id = ? AND expires_at > ?", userID, time.Now()).Order("created_at DESC").Find(&rows).Error
	return rows, err
}

func (s *Store) Revoke(ctx context.Context, userID uint64, id string) error {
	q := dbx.WithContext(ctx, s.db).Where("user_id = ?", userID)
	if id != "" {
		q = q.Where("id = ?", id)
	}
	res := q.Delete(&model.LoginSession{})
	if res.Error != nil {
		return res.Error
	}
	if id != "" && res.RowsAffected == 0 {
		return errs.ErrNotFound
	}
	return nil
}

// Advance creates a new login or atomically consumes the previous refresh ID.
// Lock in provider then user order, like SetRequired. A refresh cannot recreate
// a deleted session or extend the original OIDC deadline.
func (s *Store) Advance(ctx context.Context, account *model.User, next *model.LoginSession, previous string) error {
	return s.lockedWrite(ctx, func(tx context.Context) error {
		db := dbx.WithContext(tx, s.db)
		lock := clause.Locking{Strength: "UPDATE"}
		var provider model.SSOProvider
		if next.BindingID != 0 {
			// Share the provider lock across users, but exclude disablement.
			// Do not lock the binding before its owner. AuthorizeSession reads
			// it again under the user lock in case an unlink won the race.
			providerID := db.Model(&model.ExternalIdentity{}).Select("provider_id").
				Where("id = ? AND user_id = ?", next.BindingID, account.ID)
			err := db.Clauses(clause.Locking{Strength: "SHARE"}).Select("id", "name", "policy").
				Where("id = (?) AND enabled = ?", providerID, true).Take(&provider).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrUnauthorized
			}
			if err != nil {
				return err
			}
			next.ProviderID, next.Provider = provider.ID, provider.Name
		}
		var current model.User
		err := db.Clauses(lock).First(&current, account.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errs.ErrUnauthorized
		}
		if err != nil {
			return err
		}
		if current.Status != model.StatusActive || current.Role != account.Role || current.PassHash != account.PassHash || current.IsSuperuser != account.IsSuperuser {
			return errs.ErrUnauthorized
		}
		if err := s.AuthorizeSession(tx, account.ID, next.BindingID); err != nil {
			return err
		}
		now := time.Now()
		if previous == "" {
			if next.BindingID != 0 {
				hours := model.DefaultOIDCSessionHours
				if provider.Policy != nil && provider.Policy.SessionHours > 0 {
					hours = provider.Policy.SessionHours
				}
				limit := now.Add(time.Duration(hours) * time.Hour)
				next.LimitAt = &limit
			}
			if err := db.Where("expires_at <= ?", now).Delete(&model.LoginSession{}).Error; err != nil {
				return err
			}
		} else {
			var existing model.LoginSession
			err := db.Clauses(lock).Where("id = ? AND user_id = ? AND binding_id = ? AND refresh_digest = ? AND expires_at > ?", next.ID, account.ID, next.BindingID, previous, now).Take(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errs.ErrUnauthorized
			}
			if err != nil {
				return err
			}
			next.LimitAt = existing.LimitAt
		}
		if next.LimitAt != nil && next.LimitAt.Before(next.ExpiresAt) {
			next.ExpiresAt = *next.LimitAt
		}
		if !next.ExpiresAt.After(now) {
			return errs.ErrUnauthorized
		}
		if previous == "" {
			return db.Create(next).Error
		}
		res := db.Model(&model.LoginSession{}).Where("id = ? AND user_id = ? AND refresh_digest = ? AND expires_at > ?", next.ID, account.ID, previous, now).
			Updates(map[string]any{"refresh_digest": next.RefreshDigest, "expires_at": next.ExpiresAt, "provider": next.Provider})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errs.ErrUnauthorized
		}
		return nil
	})
}
