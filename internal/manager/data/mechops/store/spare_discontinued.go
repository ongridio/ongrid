package store

import (
	"context"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// spareDiscontinuedSeriesLimit 是单次查询的硬上限（与 biz 采集器输出上限一致）。
// 正常规模远小于它；上限只是抓取路径上的基数保护，超限由调用方/日志体现。
const spareDiscontinuedSeriesLimit = 5000

// SpareDiscontinuedSeries 返回「停产备件 × 受影响在役资源」的当前快照（FR-506）。
//
// 口径（写死，避免半年后被当成 bug）：
//
//	停产备件    mechops_spare_parts.discontinued_at IS NOT NULL
//	            AND enabled = true AND delete_marker = 0
//	            （enabled=false 表示主数据停用，不再是有效备件；软删更不可引用）
//	故障绑定    mechops_spare_fault_bindings.delete_marker = 0；
//	            binding.resource_type 必须与资源类型一致；
//	            binding.subtype 非空时还要求资源的 subtype 相等（空串 = 该类型通用）
//	受影响在役资源 mechops_resources.delete_marker = 0
//	            AND lifecycle_state <> 'retired'（retired 是终态，不再算在役）
//
// 输出每个 (停产备件, 受影响资源) 一条 —— 同一备件对同一资源登记了多个故障码
// 绑定（camera_offline + camera_power 等）时只出一条，SQL 里的 DISTINCT 负责
// 去重。排序 (part_id, resource_id) 稳定；无受影响资源的备件不出现在结果里。
func (r *Repo) SpareDiscontinuedSeries(ctx context.Context) ([]bizmechops.SpareDiscontinuedSeries, error) {
	type row struct {
		ResourceID   uint64 `gorm:"column:resource_id"`
		ResourceType string `gorm:"column:resource_type"`
		SiteCode     string `gorm:"column:site_code"`
		SectionCode  string `gorm:"column:section_code"`
		PartID       uint64 `gorm:"column:part_id"`
		PartCode     string `gorm:"column:part_code"`
	}
	var rows []row
	err := r.ctx(ctx).
		Table("mechops_spare_parts AS p").
		Select("DISTINCT p.id AS part_id, p.part_code AS part_code, "+
			"r.id AS resource_id, r.resource_type AS resource_type, "+
			"r.site_code AS site_code, r.section_code AS section_code").
		Joins("JOIN mechops_spare_fault_bindings AS b ON b.spare_part_id = p.id AND b.delete_marker = 0").
		Joins("JOIN mechops_resources AS r ON r.delete_marker = 0 "+
			"AND COALESCE(r.lifecycle_state, '') <> ? "+
			"AND r.resource_type = b.resource_type "+
			"AND (b.subtype = '' OR r.subtype = b.subtype)", mechops.LifecycleRetired).
		Where("p.delete_marker = 0 AND p.enabled = ? AND p.discontinued_at IS NOT NULL", true).
		Order("part_id ASC").
		Order("resource_id ASC").
		Limit(spareDiscontinuedSeriesLimit).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]bizmechops.SpareDiscontinuedSeries, 0, len(rows))
	for _, rr := range rows {
		out = append(out, bizmechops.SpareDiscontinuedSeries{
			ResourceID:   rr.ResourceID,
			ResourceType: rr.ResourceType,
			SiteCode:     rr.SiteCode,
			SectionCode:  rr.SectionCode,
			PartID:       rr.PartID,
			PartCode:     rr.PartCode,
		})
	}
	return out, nil
}
