package store

import (
	"context"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

func (r *Repo) CreateView(ctx context.Context, v *mechops.ViewTemplate) error {
	return r.createHonoringEnabled(ctx, v, v.Enabled)
}

func (r *Repo) UpdateView(ctx context.Context, v *mechops.ViewTemplate) error {
	return r.ctx(ctx).Model(&mechops.ViewTemplate{}).Where("id = ? AND delete_marker = 0", v.ID).
		Select("name_zh", "name_en", "layout_json", "panel_defs_json", "filter_schema_json",
			"refresh_interval_seconds", "icon_key", "enabled", "version", "updated_at").
		Updates(v).Error
}

func (r *Repo) GetView(ctx context.Context, id uint64) (*mechops.ViewTemplate, error) {
	var out mechops.ViewTemplate
	if err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "view template")
	}
	return &out, nil
}

func (r *Repo) GetViewByCode(ctx context.Context, code string) (*mechops.ViewTemplate, error) {
	var out mechops.ViewTemplate
	if err := r.ctx(ctx).Where("template_code = ? AND delete_marker = 0", code).First(&out).Error; err != nil {
		return nil, notFoundOr(err, "view template "+code)
	}
	return &out, nil
}

func (r *Repo) ListViews(ctx context.Context, scope, resourceType string) ([]*mechops.ViewTemplate, int64, error) {
	q := r.ctx(ctx).Model(&mechops.ViewTemplate{}).Where("delete_marker = 0")
	if scope != "" {
		q = q.Where("scope = ?", scope)
	}
	if resourceType != "" {
		q = q.Where("(resource_type = ? OR resource_type = '')", resourceType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.ViewTemplate
	if err := q.Order("scope asc").Order("id asc").Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ---------------------------------------------------------------------------
// Audit (read-only, mechops-owned query; the audit module is untouched)
// ---------------------------------------------------------------------------

// auditResourceType is the resource_type every mechops audit row carries. It is
// read from the writer's own constant instead of a local literal: the two used
// to be spelled differently ("mechops_resource" here, "mechops" in
// internal/pkg/auditctx/event.go), so this query matched nothing and
// /mechops/audit plus /audit/resource/{id} returned 0 rows for every write the
// API had ever recorded (D-7).
const auditResourceType = auditctx.ResourceMechops

func (r *Repo) ListInDomain(ctx context.Context, q biz.AuditQuery) ([]*biz.AuditRow, int64, error) {
	db := r.ctx(ctx).Table("audit_logs a").
		Joins("JOIN mechops_resources res ON a.resource_id = CAST(res.id AS CHAR)").
		Where("res.delete_marker = 0 AND a.resource_type = ?", auditResourceType)
	if len(q.Domains) > 0 {
		db = db.Where("res.dom IN ?", q.Domains)
	}
	if q.ActorID != nil {
		db = db.Where("a.user_id = ?", *q.ActorID)
	}
	if q.Obj != "" {
		db = db.Where("a.action LIKE ?", q.Obj+"%")
	}
	if q.From != nil {
		db = db.Where("a.occurred_at >= ?", *q.From)
	}
	if q.To != nil {
		db = db.Where("a.occurred_at <= ?", *q.To)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		// A deployment without audit_logs must not break the page.
		return []*biz.AuditRow{}, 0, nil
	}
	var rows []*biz.AuditRow
	if err := db.Select("a.id, a.occurred_at, a.user_email, a.action, a.resource_type, a.resource_id, a.status, res.dom AS dom, a.request_id AS trace").
		Order("a.occurred_at desc").Limit(q.PageSize).Offset(q.Offset()).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

func (r *Repo) ListByResource(ctx context.Context, resourceID uint64, domains []string, from, to *time.Time) ([]*biz.AuditRow, int64, error) {
	db := r.ctx(ctx).Table("audit_logs a").
		Joins("JOIN mechops_resources res ON a.resource_id = CAST(res.id AS CHAR)").
		Where("res.delete_marker = 0 AND a.resource_type = ? AND a.resource_id = ?",
			auditResourceType, uitoa(resourceID))
	if len(domains) > 0 {
		db = db.Where("res.dom IN ?", domains)
	}
	if from != nil {
		db = db.Where("a.occurred_at >= ?", *from)
	}
	if to != nil {
		db = db.Where("a.occurred_at <= ?", *to)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return []*biz.AuditRow{}, 0, nil
	}
	var rows []*biz.AuditRow
	if err := db.Select("a.id, a.occurred_at, a.user_email, a.action, a.resource_type, a.resource_id, a.status, res.dom AS dom, a.request_id AS trace").
		Order("a.occurred_at desc").Limit(200).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	buf := [20]byte{}
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
