package store

import (
	"context"
	"encoding/json"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ---------------------------------------------------------------------------
// Collect profiles
// ---------------------------------------------------------------------------

func (r *Repo) CreateProfile(ctx context.Context, p *mechops.CollectProfile) error {
	return r.createHonoringEnabled(ctx, p, p.Enabled)
}

func (r *Repo) UpdateProfile(ctx context.Context, p *mechops.CollectProfile) error {
	return r.ctx(ctx).Model(&mechops.CollectProfile{}).Where("id = ? AND delete_marker = 0", p.ID).
		Select("name", "interval_seconds", "timeout_ms", "retry_max", "spec_json",
			"credential_ref", "version", "enabled", "updated_at").
		Updates(p).Error
}

func (r *Repo) DeleteProfile(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).Delete(&mechops.CollectProfile{}).Error
}

func (r *Repo) GetProfile(ctx context.Context, id uint64) (*mechops.CollectProfile, error) {
	var out mechops.CollectProfile
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "collect profile")
	}
	return &out, nil
}

func (r *Repo) ListProfiles(ctx context.Context, p biz.Page, resourceType, protocol string) ([]*mechops.CollectProfile, int64, error) {
	q := r.ctx(ctx).Model(&mechops.CollectProfile{}).Where("delete_marker = 0")
	if resourceType != "" {
		q = q.Where("resource_type = ?", resourceType)
	}
	if protocol != "" {
		q = q.Where("protocol = ?", protocol)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.CollectProfile
	if err := q.Order("resource_type asc").Order("id asc").Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// Collect targets
// ---------------------------------------------------------------------------

func (r *Repo) CreateTarget(ctx context.Context, t *mechops.CollectTarget) error {
	return r.createHonoringEnabled(ctx, t, t.Enabled)
}

func (r *Repo) DeleteTarget(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).Delete(&mechops.CollectTarget{}).Error
}

// UpdateTargetEnabled toggles enabled without touching generation / history.
// Disabling also parks state at "stopped" (the Edge will not collect it); the
// last_collect_at / last_error / generation columns are preserved.
func (r *Repo) UpdateTargetEnabled(ctx context.Context, id uint64, enabled bool) error {
	updates := map[string]any{"enabled": enabled}
	if !enabled {
		updates["state"] = "stopped"
	}
	return r.ctx(ctx).Model(&mechops.CollectTarget{}).
		Where("id = ? AND delete_marker = 0", id).Updates(updates).Error
}

// TargetsByResource returns every live target bound to one resource.
func (r *Repo) TargetsByResource(ctx context.Context, resourceID uint64) ([]*mechops.CollectTarget, error) {
	var out []*mechops.CollectTarget
	if err := r.ctx(ctx).Where("resource_id = ? AND delete_marker = 0", resourceID).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// TargetsByResourceIDs is the batch form used by the ledger list enrichment.
func (r *Repo) TargetsByResourceIDs(ctx context.Context, resourceIDs []uint64) ([]*mechops.CollectTarget, error) {
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	var out []*mechops.CollectTarget
	if err := r.ctx(ctx).Where("resource_id IN ? AND delete_marker = 0", resourceIDs).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// DisableTargetsByResource stops every live target of one resource while
// keeping the rows for history (retire / replace side effect).
func (r *Repo) DisableTargetsByResource(ctx context.Context, resourceID uint64) (int64, error) {
	res := r.ctx(ctx).Model(&mechops.CollectTarget{}).
		Where("resource_id = ? AND delete_marker = 0 AND enabled = 1", resourceID).
		Updates(map[string]any{"enabled": false, "state": "stopped"})
	return res.RowsAffected, res.Error
}

func (r *Repo) GetTarget(ctx context.Context, id uint64) (*mechops.CollectTarget, error) {
	var out mechops.CollectTarget
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "collect target")
	}
	return &out, nil
}

func (r *Repo) ListTargets(ctx context.Context, p biz.Page, edgeID *uint64, state string, profileID *uint64, fieldUserID string) ([]*mechops.CollectTarget, int64, error) {
	q := r.ctx(ctx).Model(&mechops.CollectTarget{}).Where("delete_marker = 0")
	if edgeID != nil {
		q = q.Where("edge_id = ?", *edgeID)
	}
	if state != "" {
		q = q.Where("state = ?", state)
	}
	if profileID != nil {
		q = q.Where("profile_id = ?", *profileID)
	}
	// T-51 F 读面行级隔离（PRD-001 §2.2.5）：采集目标行带着 resource_id（哪台
	// 设备在采），所以 F 拿到 collect:list 之后必须与设备列表同一可见集。
	// 空串不拼（非 F 的 SQL 逐字节不变）。
	if fieldUserID != "" {
		q = q.Where("resource_id IN "+biz.FieldScopedResourceIDsSubquery, fieldUserID, fieldUserID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.CollectTarget
	if err := q.Order("id asc").Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) TargetsByEdge(ctx context.Context, edgeID uint64) ([]*mechops.CollectTarget, error) {
	var out []*mechops.CollectTarget
	if err := r.ctx(ctx).Where("edge_id = ? AND delete_marker = 0", edgeID).
		Order("id asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// MarkDispatched stamps the generation on every enabled target of one edge.
// Disabled targets keep their generation (P2-4: 停用保留 generation).
func (r *Repo) MarkDispatched(ctx context.Context, edgeID uint64, generation int64) error {
	return r.ctx(ctx).Model(&mechops.CollectTarget{}).
		Where("edge_id = ? AND delete_marker = 0 AND enabled = ?", edgeID, true).
		Updates(map[string]any{"generation": generation, "applied_at": gorm.Expr("CURRENT_TIMESTAMP")}).Error
}

// ApplyTargetHealth mirrors PluginHealth.Targets back onto the target rows.
func (r *Repo) ApplyTargetHealth(ctx context.Context, edgeID uint64, health []biz.TargetHealth) error {
	if len(health) == 0 {
		return nil
	}
	targets, err := r.TargetsByEdge(ctx, edgeID)
	if err != nil {
		return err
	}
	byKey := make(map[string]*mechops.CollectTarget, len(targets))
	for _, t := range targets {
		byKey[t.TargetKey] = t
	}
	rows := make([]*mechops.CollectTarget, 0, len(health))
	for _, h := range health {
		t, ok := byKey[h.ID]
		if !ok {
			continue
		}
		t.State = h.State
		t.LastError = h.LastError
		t.LastFailureReason = h.FailureReason
		if !h.LastSuccessAt.IsZero() {
			ts := h.LastSuccessAt
			t.LastCollectAt = &ts
		}
		rows = append(rows, t)
	}
	if len(rows) == 0 {
		return nil
	}
	return r.ctx(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"state", "last_error", "last_failure_reason", "last_collect_at"}),
	}).Create(&rows).Error
}

// UpdateTargetTier merges the derived tier + interval into spec_override_json.
//
// 只更新这一列：档位是派生值，既不改 profile_id（那是 uk_target 的一部分，
// 换档就等于换行），也不碰 enabled/state。已有 override 的其他键原样保留。
func (r *Repo) UpdateTargetTier(ctx context.Context, targetID uint64, tier string, intervalSeconds int) error {
	t, err := r.GetTarget(ctx, targetID)
	if err != nil {
		return err
	}
	override := map[string]any{}
	if strings.TrimSpace(t.SpecOverrideJSON) != "" {
		if err := json.Unmarshal([]byte(t.SpecOverrideJSON), &override); err != nil {
			// 坏 JSON 不让整次下发失败：重建一个干净的覆盖对象即可。
			override = map[string]any{}
		}
	}
	override["tier"] = tier
	override["interval_seconds"] = intervalSeconds
	raw, err := json.Marshal(override)
	if err != nil {
		return err
	}
	return r.ctx(ctx).Model(&mechops.CollectTarget{}).
		Where("id = ? AND delete_marker = 0", targetID).
		Update("spec_override_json", string(raw)).Error
}
