package sso

import (
	"github.com/ongridio/ongrid/internal/iam/model"
	"gorm.io/gorm"
)

func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(&model.SSOProvider{}, &model.ExternalIdentity{}, &model.SSOTransaction{}, &model.LoginSession{})
}
