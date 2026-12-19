package store

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// Data contracts (FR-101)
// ---------------------------------------------------------------------------

func (r *Repo) CreateContract(ctx context.Context, c *mechops.DataContract) error {
	return r.ctx(ctx).Create(c).Error
}

// UpdateContract writes only the fields a contract may change in place. The
// definitional tuple (resource_type, vendor, model, version) is deliberately
// absent: changing any of them makes it a different contract and must be a new
// row, so devices bound to the old one keep a stable reference (FR-101 升版需回归).
func (r *Repo) UpdateContract(ctx context.Context, c *mechops.DataContract) error {
	res := r.ctx(ctx).Model(&mechops.DataContract{}).
		Where("id = ? AND delete_marker = 0", c.ID).
		Select("protocol", "point_table_template_json", "state_mapping_json",
			"test_cases_json", "firmware_range", "owner", "status", "updated_at").
		Updates(c)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "data contract")
	}
	return nil
}

func (r *Repo) GetContract(ctx context.Context, id uint64) (*mechops.DataContract, error) {
	var out mechops.DataContract
	err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "data contract")
	}
	return &out, nil
}

func (r *Repo) GetContractByCode(ctx context.Context, code string) (*mechops.DataContract, error) {
	var out mechops.DataContract
	err := r.ctx(ctx).Where("contract_code = ? AND delete_marker = 0", code).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "data contract "+code)
	}
	return &out, nil
}

func (r *Repo) ListContracts(ctx context.Context, q biz.ContractQuery) ([]*mechops.DataContract, int64, error) {
	db := r.ctx(ctx).Model(&mechops.DataContract{}).Where("delete_marker = 0")
	if q.ResourceType != "" {
		db = db.Where("resource_type = ?", q.ResourceType)
	}
	if q.Protocol != "" {
		db = db.Where("protocol = ?", q.Protocol)
	}
	if q.Status != "" {
		db = db.Where("status = ?", q.Status)
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		like := "%" + kw + "%"
		db = db.Where(
			"contract_code LIKE ? OR resource_type LIKE ? OR vendor LIKE ? OR model LIKE ? OR owner LIKE ?",
			like, like, like, like, like)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.DataContract
	if err := db.Order("resource_type asc").Order("vendor asc").Order("model asc").
		Order("version desc").Order("id asc").
		Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// EffectiveContract resolves "which contract governs this asset today".
//
// Matching order: exact (vendor, model) → generic (empty vendor/model) → none.
// Version is the tiebreaker, newest wins. Retired/draft rows never match: a
// contract that is not active is exactly what FR-101's 409 is about.
func (r *Repo) EffectiveContract(ctx context.Context, resourceType, vendor, model string) (*mechops.DataContract, error) {
	if strings.TrimSpace(resourceType) == "" {
		return nil, notFoundOr(gorm.ErrRecordNotFound, "data contract")
	}
	base := r.ctx(ctx).Model(&mechops.DataContract{}).
		Where("delete_marker = 0 AND status = ? AND resource_type = ?", mechops.ContractActive, resourceType)
	var out mechops.DataContract
	// 1. exact model match.
	if vendor != "" || model != "" {
		err := base.Session(&gorm.Session{}).
			Where("vendor = ? AND model = ?", vendor, model).
			Order("version desc").Order("id desc").First(&out).Error
		if err == nil {
			return &out, nil
		}
		if !isRecordNotFound(err) {
			return nil, err
		}
		// 2. generic contract (no vendor / model), e.g. a whole-type baseline.
		err = base.Session(&gorm.Session{}).
			Where("vendor = '' AND model = ''").
			Order("version desc").Order("id desc").First(&out).Error
		if err == nil {
			return &out, nil
		}
		if !isRecordNotFound(err) {
			return nil, err
		}
		return nil, notFoundOr(gorm.ErrRecordNotFound, "data contract")
	}
	// 3. no vendor/model on the asset: newest active contract of the type.
	if err := base.Order("version desc").Order("id desc").First(&out).Error; err != nil {
		return nil, notFoundOr(err, "data contract")
	}
	return &out, nil
}

func isRecordNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, errs.ErrNotFound)
}
