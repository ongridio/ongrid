package store

import (
	"context"
	"strings"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// Functional assets (FR-104)
// ---------------------------------------------------------------------------

func (r *Repo) CreateFA(ctx context.Context, fa *mechops.FunctionalAsset) error {
	return r.ctx(ctx).Create(fa).Error
}

// UpdateFA writes the operator-editable shape of a functional asset.
// state / computed_at / state_reason belong to the status pipeline (T-12/T-13)
// and are written by it, not by a PATCH — updating them from the modeling form
// would let the UI assert "normal" for a broken service.
func (r *Repo) UpdateFA(ctx context.Context, fa *mechops.FunctionalAsset) error {
	res := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).
		Where("id = ? AND delete_marker = 0", fa.ID).
		Select("fa_type", "template_code", "fa_level", "pattern", "parent_fa_id",
			"site_id", "site_code", "section_code", "dom", "criticality_weight",
			"redundancy_mode", "min_required", "state_mode_override", "confirmed_at",
			"enabled", "updated_at").
		Updates(fa)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
	}
	return nil
}

// ApplyFAStateTransition 原子地写"实体当前状态"与"一行流水"（T-13）。
//
// 为什么不用 UpdateFA：那条路径的列白名单刻意不含 state / state_reason /
// computed_at —— PATCH 建模表单不能写状态，否则 UI 能把一条坏掉的服务写成
// normal（这是对的，不要为了省事放宽它）。
//
// 为什么两件事必须同事务：流水是"变更历史"，实体是"当前状态"，两者描述同一件
// 事。分开写一旦第二步失败，就会出现"流水说变了、实体没变"，而抖动抑制的
// pending 已经推进，下一拍不会重试 → 这条功能体的状态永远补不回来（隧道由子
// FA 组成，子件恒 unknown → 父恒 down）。
func (r *Repo) ApplyFAStateTransition(ctx context.Context, faID uint64, t biz.FAStateTransition) error {
	return r.ctx(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&mechops.FunctionalAsset{}).
			Where("id = ? AND delete_marker = 0", faID).
			Updates(map[string]any{
				"state":        t.State,
				"state_reason": t.StateReason,
				"computed_at":  t.ComputedAt,
				"updated_at":   t.ComputedAt,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
		}
		if t.History != nil {
			if err := tx.Create(t.History).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteFA soft-deletes the FA and every member row it owns. Members are
// children of the FA: leaving them behind would make CountMembers of a
// resurrected fa_code wrong and leak rows nothing can reach.
func (r *Repo) DeleteFA(ctx context.Context, id uint64) error {
	if err := r.ctx(ctx).Where("fa_id = ?", id).Delete(&mechops.FaMember{}).Error; err != nil {
		return err
	}
	res := r.ctx(ctx).Where("id = ?", id).Delete(&mechops.FunctionalAsset{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset")
	}
	return nil
}

func (r *Repo) GetFA(ctx context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	var out mechops.FunctionalAsset
	err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset")
	}
	return &out, nil
}

func (r *Repo) GetFAByCode(ctx context.Context, code string) (*mechops.FunctionalAsset, error) {
	var out mechops.FunctionalAsset
	err := r.ctx(ctx).Where("fa_code = ? AND delete_marker = 0", code).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset "+code)
	}
	return &out, nil
}

func (r *Repo) ListFAs(ctx context.Context, q biz.FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	db := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).Where("delete_marker = 0")
	if len(q.Domains) > 0 {
		db = db.Where("dom IN ?", q.Domains)
	}
	if len(q.SiteIDs) > 0 {
		db = db.Where("site_id IN ?", q.SiteIDs)
	}
	if q.SiteCode != "" {
		db = db.Where("site_code = ?", q.SiteCode)
	}
	if q.SectionCode != "" {
		db = db.Where("section_code = ?", q.SectionCode)
	}
	if q.FaType != "" {
		db = db.Where("fa_type = ?", q.FaType)
	}
	if q.Pattern != "" {
		db = db.Where("pattern = ?", q.Pattern)
	}
	if q.State != "" {
		db = db.Where("state = ?", q.State)
	}
	if q.Level > 0 {
		db = db.Where("fa_level = ?", q.Level)
	}
	if q.ParentFaID != nil {
		db = db.Where("parent_fa_id = ?", *q.ParentFaID)
	}
	if q.Enabled != nil {
		db = db.Where("enabled = ?", *q.Enabled)
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		like := "%" + kw + "%"
		db = db.Where("fa_code LIKE ? OR fa_type LIKE ? OR template_code LIKE ?", like, like, like)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.FunctionalAsset
	if err := db.Order("fa_level asc").Order("fa_code asc").
		Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) CountChildFAs(ctx context.Context, id uint64) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.FunctionalAsset{}).
		Where("parent_fa_id = ? AND delete_marker = 0", id).Count(&n).Error
	return n, err
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

func (r *Repo) AddMember(ctx context.Context, m *mechops.FaMember) error {
	return r.ctx(ctx).Create(m).Error
}

func (r *Repo) GetMember(ctx context.Context, faID, resourceID uint64) (*mechops.FaMember, error) {
	var out mechops.FaMember
	err := r.ctx(ctx).Where("fa_id = ? AND resource_id = ? AND delete_marker = 0", faID, resourceID).
		First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "functional asset member")
	}
	return &out, nil
}

func (r *Repo) DeleteMember(ctx context.Context, faID, resourceID uint64) error {
	res := r.ctx(ctx).Where("fa_id = ? AND resource_id = ?", faID, resourceID).Delete(&mechops.FaMember{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "functional asset member")
	}
	return nil
}

func (r *Repo) ListMembers(ctx context.Context, faID uint64) ([]*mechops.FaMember, error) {
	var out []*mechops.FaMember
	if err := r.ctx(ctx).Where("fa_id = ? AND delete_marker = 0", faID).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ListMembersByFAIDs is the batch form (T-22). One IN query instead of N+1.
func (r *Repo) ListMembersByFAIDs(ctx context.Context, faIDs []uint64) ([]*mechops.FaMember, error) {
	if len(faIDs) == 0 {
		return nil, nil
	}
	var out []*mechops.FaMember
	if err := r.ctx(ctx).Where("fa_id IN ? AND delete_marker = 0", faIDs).
		Order("fa_id asc, id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) CountMembers(ctx context.Context, faID uint64) (int64, error) {	var n int64
	err := r.ctx(ctx).Model(&mechops.FaMember{}).
		Where("fa_id = ? AND delete_marker = 0", faID).Count(&n).Error
	return n, err
}

func (r *Repo) FAsOfResource(ctx context.Context, resourceID uint64) ([]uint64, error) {
	var ids []uint64
	if err := r.ctx(ctx).Model(&mechops.FaMember{}).
		Where("resource_id = ? AND delete_marker = 0", resourceID).
		Pluck("fa_id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}
