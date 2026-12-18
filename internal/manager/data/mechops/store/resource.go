package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// Repo is the single GORM implementation behind every biz/mechops consumer
// interface. Splitting it per entity would multiply constructors without
// adding testability (the biz layer already tests against interfaces).
type Repo struct {
	db *gorm.DB
}

// Compile-time proof that one repository still satisfies every consumer
// interface. cmd/ongrid/bootstrap_mechops.go hands the same *Repo to all of
// them, so a missing method would only surface when the binary is built —
// and the manager binary cannot be built on every developer machine (the
// embedding package needs cgo). These assertions keep the guarantee local.
var (
	_ biz.ResourceRepo = (*Repo)(nil)
	_ biz.ContractRepo = (*Repo)(nil)
	_ biz.FaRepo       = (*Repo)(nil)
	// r44：两个**可选能力**接口（不在 ResourceRepo 上，见 ports.go 的说明）。
	// 断言写在这里是因为"可选"只是对测试替身说的 —— 生产仓库必须实现它们，
	// 否则健康条会静默回落到 501、抽检列表会静默回落成 N+1。
	_ biz.ResourceOpsSummaryRepo = (*Repo)(nil)
	_ biz.LedgerItemStatsRepo    = (*Repo)(nil)
)

// New builds the repository.
func New(db *gorm.DB) *Repo { return &Repo{db: db} }

func (r *Repo) ctx(ctx context.Context) *gorm.DB { return dbx.WithContext(ctx, r.db) }

func notFoundOr(err error, what string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("%w: %s", errs.ErrNotFound, what)
	}
	return err
}

// ---------------------------------------------------------------------------
// Resource types
// ---------------------------------------------------------------------------

func (r *Repo) CreateType(ctx context.Context, t *mechops.ResourceType) error {
	return r.createHonoringEnabled(ctx, t, t.Enabled)
}

func (r *Repo) UpdateType(ctx context.Context, t *mechops.ResourceType) error {
	return r.ctx(ctx).Model(&mechops.ResourceType{}).Where("id = ?", t.ID).
		Select("display_name_zh", "display_name_en", "icon_key", "spec_schema_json",
			"subtype_defs_json", "status_source", "sort_order", "enabled", "updated_at").
		Updates(t).Error
}

func (r *Repo) GetType(ctx context.Context, name string) (*mechops.ResourceType, error) {
	var out mechops.ResourceType
	err := r.ctx(ctx).Where("name = ? AND delete_marker = 0", name).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "resource type "+name)
	}
	return &out, nil
}

func (r *Repo) ListTypes(ctx context.Context, p biz.Page, category string, enabled *bool) ([]*mechops.ResourceType, int64, error) {
	q := r.ctx(ctx).Model(&mechops.ResourceType{}).Where("delete_marker = 0")
	if category != "" {
		q = q.Where("category = ?", category)
	}
	if enabled != nil {
		q = q.Where("enabled = ?", *enabled)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.ResourceType
	if err := q.Order("sort_order asc").Order("id asc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) CreateMetricDef(ctx context.Context, m *mechops.MetricDef) error {
	return r.createHonoringEnabled(ctx, m, m.Enabled)
}

func (r *Repo) ListMetricDefs(ctx context.Context, p biz.Page, resourceType string) ([]*mechops.MetricDef, int64, error) {
	q := r.ctx(ctx).Model(&mechops.MetricDef{}).Where("delete_marker = 0")
	if resourceType != "" {
		q = q.Where("resource_type = ?", resourceType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.MetricDef
	if err := q.Order("resource_type asc").Order("sort_order asc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) ListAlertLevels(ctx context.Context) ([]*mechops.AlertLevel, error) {
	var out []*mechops.AlertLevel
	if err := r.ctx(ctx).Where("delete_marker = 0").Order("priority asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Sites
// ---------------------------------------------------------------------------

func (r *Repo) CreateSite(ctx context.Context, s *mechops.Site) error {
	return r.createHonoringEnabled(ctx, s, s.Enabled)
}

func (r *Repo) UpdateSite(ctx context.Context, s *mechops.Site) error {
	return r.ctx(ctx).Model(&mechops.Site{}).Where("id = ? AND delete_marker = 0", s.ID).
		Select("name_zh", "name_en", "site_type", "stake_number", "route_seq",
			"layout_x", "layout_y", "geo_json", "props_json", "sort_order", "enabled", "updated_at").
		Updates(s).Error
}

func (r *Repo) DeleteSite(ctx context.Context, id uint64) error {
	res := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).
		Delete(&mechops.Site{})
	return res.Error
}

func (r *Repo) GetSite(ctx context.Context, id uint64) (*mechops.Site, error) {
	var out mechops.Site
	err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "site")
	}
	return &out, nil
}

// GetSiteByCode looks one live site up by its business code (D-05).
func (r *Repo) GetSiteByCode(ctx context.Context, code string) (*mechops.Site, error) {
	var out mechops.Site
	err := r.ctx(ctx).Where("site_code = ? AND delete_marker = 0", code).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "site code "+code)
	}
	return &out, nil
}

func (r *Repo) ListSites(ctx context.Context, p biz.Page, siteType, sectionCode string, parentID *uint64, domains []string) ([]*mechops.Site, int64, error) {
	q := r.ctx(ctx).Model(&mechops.Site{}).Where("delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("dom IN ?", domains)
	}
	if siteType != "" {
		q = q.Where("site_type = ?", siteType)
	}
	if sectionCode != "" {
		q = q.Where("section_code = ?", sectionCode)
	}
	if parentID != nil {
		q = q.Where("parent_id = ?", *parentID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.Site
	if err := q.Order("section_code asc").Order("sort_order asc").Order("id asc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ListScreenSites projects mechops_sites ⨝ mechops_resources ⨝
// mechops_status_current into the big-screen schematic rows (FR-802).
//
// Only sites that actually carry resources are returned: an empty site is not
// a node on 路网态势, and joining status_current means "unknown" is a real
// status bucket rather than "no row". Ordering is the contract the SPA relies
// on for the degraded SVG — section, then route_seq (NULLs last), then the
// manual sort_order, then id — so two managers render the same line.
func (r *Repo) ListScreenSites(ctx context.Context, domains []string, sectionCode string, limit int) ([]biz.ScreenSiteRow, int64, error) {
	if limit <= 0 {
		limit = 120
	}
	scope := func() *gorm.DB {
		q := r.ctx(ctx).Table("mechops_sites s").
			Joins("JOIN mechops_resources r ON r.site_id = s.id AND r.delete_marker = 0 AND r.enabled = 1").
			Joins("JOIN mechops_status_current sc ON sc.resource_id = r.id").
			Where("s.delete_marker = 0 AND s.enabled = 1")
		if len(domains) > 0 {
			q = q.Where("s.dom IN ?", domains)
		}
		if sectionCode != "" {
			q = q.Where("s.section_code = ?", sectionCode)
		}
		return q
	}

	var total int64
	if err := scope().Distinct("s.id").Count(&total).Error; err != nil {
		return nil, 0, err
	}

	q := scope().
		Select(`s.id AS site_id, s.site_code, s.name_zh, s.name_en, s.site_type, s.section_code,
			s.route_seq, s.layout_x, s.layout_y,
			COUNT(sc.resource_id) AS total,
			COALESCE(SUM(CASE WHEN sc.status = 'online' THEN 1 ELSE 0 END), 0) AS online,
			COALESCE(SUM(CASE WHEN sc.status = 'degraded' THEN 1 ELSE 0 END), 0) AS degraded,
			COALESCE(SUM(CASE WHEN sc.status = 'offline' THEN 1 ELSE 0 END), 0) AS offline,
			COALESCE(SUM(CASE WHEN sc.status = 'unknown' THEN 1 ELSE 0 END), 0) AS unknown,
			COALESCE(SUM(CASE WHEN sc.status = 'maintenance' THEN 1 ELSE 0 END), 0) AS maintenance`).
		Group("s.id").
		Order("s.section_code ASC").
		Order("CASE WHEN s.route_seq IS NULL THEN 1 ELSE 0 END ASC").
		Order("s.route_seq ASC").
		Order("s.sort_order ASC").
		Order("s.id ASC").
		Limit(limit)
	var rows []biz.ScreenSiteRow
	if err := q.Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

func (r *Repo) AllSites(ctx context.Context, domains []string) ([]*mechops.Site, error) {
	q := r.ctx(ctx).Where("delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("dom IN ?", domains)
	}
	var out []*mechops.Site
	if err := q.Order("section_code asc").Order("sort_order asc").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// SiteParentIndex is the three-column projection used by subtree resolution
// (see biz SiteRepo.SiteParentIndex). It exists as a separate method rather
// than a flag on AllSites because the two callers want different things:
// SiteTree renders every field of every node, while the ledger's site filter
// only walks parent_id and matches site_code — and the ledger pays this cost
// on every poll of every online operator that has a tunnel filter set, so the
// text columns (props_json, name_zh, geo_json) must stay in the database.
func (r *Repo) SiteParentIndex(ctx context.Context, domains []string) ([]biz.SiteParentRow, error) {
	q := r.ctx(ctx).Table("mechops_sites").Select("id", "parent_id", "site_code").Where("delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("dom IN ?", domains)
	}
	var out []biz.SiteParentRow
	if err := q.Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repo) CountSiteChildren(ctx context.Context, id uint64) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.Site{}).Where("parent_id = ? AND delete_marker = 0", id).Count(&n).Error
	return n, err
}

// ---------------------------------------------------------------------------
// Resources
// ---------------------------------------------------------------------------

func (r *Repo) CreateResource(ctx context.Context, res *mechops.Resource) error {
	// createHonoringEnabled already maps a UNIQUE violation (resource_code) onto
	// errs.ErrConflict → 409 mechops.conflict (D-1).
	return r.createHonoringEnabled(ctx, res, res.Enabled)
}

func (r *Repo) UpdateResource(ctx context.Context, res *mechops.Resource) error {
	// FR-108：白名单追加省标元数据五列（equip_name_code / equip_position_code /
	// equip_position / longitude / latitude）—— 它们是台账表单可写的字段。
	//
	// **不含** legacy_code / code_state / code_request_id：那三列是系统维护字段
	// （迁移回填与赋码流程的唯一写面）。把它们放进这个 Select 就等于让任何一次
	// 整行 PATCH 都能把 code_state 从 pending 改成 approved —— R-109-4 的守卫
	// 会当场失效，而且不会报错。
	return r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ? AND delete_marker = 0", res.ID).
		Select("name", "subtype", "site_id", "site_code", "section_code", "dom", "edge_id",
			"device_id", "node_id", "collect_target_id", "ip", "port", "protocol",
			"credential_ref", "vendor", "model", "serial_no", "owner_team",
			"maintenance_vendor", "manufacturer", "install_date", "warranty_until",
			"stake_number", "props_json", "labels_json",
			"equip_name_code", "equip_position_code", "equip_position",
			"longitude", "latitude",
			"enabled", "updated_at").
		Updates(res).Error
}

func (r *Repo) DeleteResource(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).Delete(&mechops.Resource{}).Error
}

// applyResourceScope pushes the caller's centre set and (for an F) the
// visibility clause down into one statement.
func applyResourceScope(db *gorm.DB, q biz.ResourceQuery) *gorm.DB {
	for _, c := range resourceScopeClauses(q) {
		db = db.Where(c.SQL, c.Args...)
	}
	return db
}

// resourceScopeClauses builds the centre + visibility predicates of the ledger.
//
// Same three shapes as the order list (see orderScopeClauses), and the first two
// MUST stay byte-for-byte what shipped before T-51:
//
//	no FieldUserID, or no FieldDoms → dom IN ? [+ FieldVisibleResourceIDsClause]  (today)
//	FieldDoms == Domains (pure F)   → same as today's F shape
//	mixed                          → (dom IN (nonField) OR (dom IN (field) AND <clause>))
//
// The visibility clause text itself is unchanged; it just moves inside an OR
// branch. Domains empty (superuser) → FieldDoms ignored, only the visibility
// clause applies, exactly like today's superuser + field combination.
func resourceScopeClauses(q biz.ResourceQuery) []whereClause {
	var out []whereClause
	if len(q.Domains) > 0 {
		if len(q.FieldDoms) == 0 || q.FieldUserID == "" {
			out = append(out, whereClause{SQL: "dom IN ?", Args: []any{q.Domains}})
		} else {
			nonField := domsExcept(q.Domains, q.FieldDoms)
			if len(nonField) == 0 {
				out = append(out, whereClause{SQL: "dom IN ?", Args: []any{q.Domains}})
			} else {
				return append(out, whereClause{
					SQL: "(dom IN ? OR (dom IN ? AND " + biz.FieldVisibleResourceIDsClause + "))",
					Args: []any{
						nonField, q.FieldDoms,
						q.FieldUserID, q.FieldUserID,
					},
				})
			}
		}
	}
	// F 的行级隔离（T-56）：只看"我名下工单的设备 ∪ 我扫过的设备"。
	// 单语句谓词，不走"先查后过滤"——分页下那会少页。
	if q.FieldUserID != "" {
		out = append(out, whereClause{
			SQL:  biz.FieldVisibleResourceIDsClause,
			Args: biz.FieldVisibleResourceArgs(q.FieldUserID),
		})
	}
	return out
}

func (r *Repo) GetResource(ctx context.Context, id uint64) (*mechops.Resource, error) {

	var out mechops.Resource
	err := r.ctx(ctx).Where("id = ? AND delete_marker = 0", id).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "resource")
	}
	return &out, nil
}

func (r *Repo) GetResourceByCode(ctx context.Context, code string) (*mechops.Resource, error) {
	var out mechops.Resource
	err := r.ctx(ctx).Where("resource_code = ? AND delete_marker = 0", code).First(&out).Error
	if err != nil {
		return nil, notFoundOr(err, "resource code "+code)
	}
	return &out, nil
}

// resourceFilters applies the **vertical** (operator-facing) filters of the
// ledger — everything except the scope predicates (applyResourceScope).
//
// r44 / P1-02 / D-7：抽出来是为了让列表与 `ResourceOpsSummary` 共用同一套谓词。
// 健康条的 12 个计数与列表的 total 必须逐条相等（store 层单测
// TestOpsSummaryMatchesListCounts 就是这条的机器证明）—— 谓词散在两处写，
// 迟早会出现"健康条说 24、列表说 21"这类事故（r43 上真的发生过）。
//
// ⚠️ 两个调用方都是**同一个**函数，新增筛选条件只改这里，不要在别处再拼一次。
//
// 口径（r44 / §2.3，D-r44-2 / D-r44-3）：
//
//	collect_state 的**五个取值**都默认排除 retired（!q.IncludeRetired 时）
//	in_fa=0（清理清单）排除 retired；in_fa=1 **保持含退役**（D-r44-3：
//	  P1-03 的 COUNT=0 断言要靠 in_fa=1 看得见问题）
//	不传 collect_state / in_fa → 不加在役谓词（total 仍是 161，含 5 台退役）
//
// HasOpenOrder / HasOpenAlert / WarrantyExpired / Missing **本轮不动**：它们
// 属 Out of 本轮口径裁定（`has_open_order=1 → 8` 已含退役设备的单）。这不是
// 漏改，下一位不要顺手"补齐"。
func resourceFilters(db *gorm.DB, q biz.ResourceQuery) *gorm.DB {
	if q.ResourceType != "" {
		db = db.Where("resource_type = ?", q.ResourceType)
	}
	if q.Subtype != "" {
		db = db.Where("subtype = ?", q.Subtype)
	}
	if q.Status != "" {
		db = db.Where("status = ?", q.Status)
	}
	if q.LifecycleState != "" {
		db = db.Where("lifecycle_state = ?", q.LifecycleState)
	}
	// SiteIDs is the resolved form of a site filter: the site plus every
	// descendant (see biz ResourceQuery). The exact-match branch below stays as
	// the fallback for callers that hand a raw code straight to the repo.
	if len(q.SiteIDs) > 0 {
		db = db.Where("site_id IN ?", q.SiteIDs)
	} else if q.SiteCode != "" {
		db = db.Where("site_code = ?", q.SiteCode)
	}
	if q.SectionCode != "" {
		db = db.Where("section_code = ?", q.SectionCode)
	}
	if len(q.IDs) > 0 {
		db = db.Where("id IN ?", q.IDs)
	}
	// ---- v1.1 operational filters (see biz.ResourceQuery) ----
	if q.CollectState != "" {
		// 在役谓词**先于**取值分支，且覆盖全部五个取值（D-r44-2）：只改
		// unbound 的话，一台"退役但仍挂着 running 目标"的设备会让健康条四段
		// 算式当场破（正常分支为空，退役时目标已停用，属防御）。
		if !q.IncludeRetired {
			db = db.Where("lifecycle_state <> ?", mechops.LifecycleRetired)
		}
		switch q.CollectState {
		case "bound":
			db = db.Where("collect_target_id IS NOT NULL")
		case "unbound":
			db = db.Where("collect_target_id IS NULL")
		case "failed", "running", "stopped":
			db = db.Where("id IN (SELECT resource_id FROM mechops_collect_targets WHERE delete_marker = 0 AND state = ?)", q.CollectState)
		}
	}
	if q.InFA != nil {
		sub := "id IN (SELECT resource_id FROM mechops_fa_members WHERE delete_marker = 0)"
		if !*q.InFA {
			sub = "id NOT IN (SELECT resource_id FROM mechops_fa_members WHERE delete_marker = 0)"
			// D-r44-3：只有"未入功能体"（清理清单）排除退役。in_fa=1 保持含
			// 退役成员，否则 P1-03 修复前后都看不到问题，COUNT=0 变成自证。
			if !q.IncludeRetired {
				db = db.Where("lifecycle_state <> ?", mechops.LifecycleRetired)
			}
		}
		db = db.Where(sub)
	}
	if q.HasOpenOrder {
		db = db.Where("id IN (SELECT primary_resource_id FROM mechops_work_orders WHERE delete_marker = 0 AND status NOT IN (?, ?))",
			mechops.OrderClosed, mechops.OrderCancelled)
	}
	if q.HasOpenAlert {
		db = db.Where("id IN (SELECT s.primary_resource_id FROM mechops_alert_scope s JOIN alert_incidents i ON i.id = s.incident_id WHERE i.status <> ?)", "resolved")
	}
	if q.WarrantyExpired {
		db = db.Where("warranty_until IS NOT NULL AND warranty_until < ?", time.Now())
	}
	if col, ok := missingFieldColumn(q.Missing); ok {
		db = db.Where(col)
	}
	if q.Keyword != "" {
		like := "%" + q.Keyword + "%"
		// 台账关键字覆盖现场找设备的四个真实入口：名称、资产编号、IP，以及
		// 换机核对用的序列号 / 厂商 / 型号 / 桩号 / 点位编码。现场手里拿的
		// 可能是任意一项，只搜三列会让「按序列号找设备」「按桩号找摄像机」
		// 全部落空。整组 OR 必须包在括号里，避免逃逸成全表返回。
		db = db.Where(
			"(name LIKE ? OR resource_code LIKE ? OR ip LIKE ? OR serial_no LIKE ? OR vendor LIKE ? OR model LIKE ? OR stake_number LIKE ? OR site_code LIKE ?)",
			like, like, like, like, like, like, like, like,
		)
	}
	return db
}

func (r *Repo) ListResources(ctx context.Context, q biz.ResourceQuery) ([]*mechops.Resource, int64, error) {
	db := r.ctx(ctx).Model(&mechops.Resource{}).Where("delete_marker = 0")
	db = applyResourceScope(db, q)
	db = resourceFilters(db, q)
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "id desc"
	if q.SortBy != "" {
		dir := "asc"
		if q.Order == "desc" {
			dir = "desc"
		}
		order = q.SortBy + " " + dir
	}
	var out []*mechops.Resource
	if err := db.Order(order).Limit(q.PageSize).Offset(q.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func (r *Repo) CountResourcesBySite(ctx context.Context, siteID uint64) (int64, error) {
	var n int64
	err := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("site_id = ? AND delete_marker = 0", siteID).Count(&n).Error
	return n, err
}

// missingFieldColumn maps the whitelisted completeness filter keys to SQL
// predicates. Keys are never interpolated from caller input — only the fixed
// strings in this table reach the query.
func missingFieldColumn(key string) (string, bool) {
	switch key {
	case "serial_no":
		return "(serial_no IS NULL OR serial_no = '')", true
	case "owner_team":
		return "(owner_team IS NULL OR owner_team = '')", true
	case "maintenance_vendor":
		return "(maintenance_vendor IS NULL OR maintenance_vendor = '')", true
	case "manufacturer":
		return "(manufacturer IS NULL OR manufacturer = '')", true
	case "ip":
		return "(ip IS NULL OR ip = '')", true
	case "protocol":
		return "(protocol IS NULL OR protocol = '')", true
	case "vendor":
		return "(vendor IS NULL OR vendor = '')", true
	case "model":
		return "(model IS NULL OR model = '')", true
	case "stake_number":
		return "(stake_number IS NULL OR stake_number = '')", true
	case "install_date":
		return "install_date IS NULL", true
	case "warranty_until":
		return "warranty_until IS NULL", true
	case "labels_json":
		return "(labels_json IS NULL OR labels_json = '' OR labels_json = '{}')", true
	}
	return "", false
}

// ResourceCompleteness computes per-field missing counts in one round trip so
// the ledger header can show completeness without pulling 73k rows.
func (r *Repo) ResourceCompleteness(ctx context.Context, domains []string) (*biz.ResourceCompleteness, error) {
	type row struct {
		Total             int64 `gorm:"column:total"`
		SerialNo          int64 `gorm:"column:m_serial_no"`
		OwnerTeam         int64 `gorm:"column:m_owner_team"`
		MaintenanceVendor int64 `gorm:"column:m_maintenance_vendor"`
		Manufacturer      int64 `gorm:"column:m_manufacturer"`
		IP                int64 `gorm:"column:m_ip"`
		Protocol          int64 `gorm:"column:m_protocol"`
		Vendor            int64 `gorm:"column:m_vendor"`
		Model             int64 `gorm:"column:m_model"`
		StakeNumber       int64 `gorm:"column:m_stake_number"`
		InstallDate       int64 `gorm:"column:m_install_date"`
		WarrantyUntil     int64 `gorm:"column:m_warranty_until"`
		LabelsJSON        int64 `gorm:"column:m_labels_json"`
	}
	q := r.ctx(ctx).Table("mechops_resources").Where("delete_marker = 0")
	if len(domains) > 0 {
		q = q.Where("dom IN ?", domains)
	}
	var out row
	err := q.Select(`COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN serial_no IS NULL OR serial_no = '' THEN 1 ELSE 0 END), 0) AS m_serial_no,
		COALESCE(SUM(CASE WHEN owner_team IS NULL OR owner_team = '' THEN 1 ELSE 0 END), 0) AS m_owner_team,
		COALESCE(SUM(CASE WHEN maintenance_vendor IS NULL OR maintenance_vendor = '' THEN 1 ELSE 0 END), 0) AS m_maintenance_vendor,
		COALESCE(SUM(CASE WHEN manufacturer IS NULL OR manufacturer = '' THEN 1 ELSE 0 END), 0) AS m_manufacturer,
		COALESCE(SUM(CASE WHEN ip IS NULL OR ip = '' THEN 1 ELSE 0 END), 0) AS m_ip,
		COALESCE(SUM(CASE WHEN protocol IS NULL OR protocol = '' THEN 1 ELSE 0 END), 0) AS m_protocol,
		COALESCE(SUM(CASE WHEN vendor IS NULL OR vendor = '' THEN 1 ELSE 0 END), 0) AS m_vendor,
		COALESCE(SUM(CASE WHEN model IS NULL OR model = '' THEN 1 ELSE 0 END), 0) AS m_model,
		COALESCE(SUM(CASE WHEN stake_number IS NULL OR stake_number = '' THEN 1 ELSE 0 END), 0) AS m_stake_number,
		COALESCE(SUM(CASE WHEN install_date IS NULL THEN 1 ELSE 0 END), 0) AS m_install_date,
		COALESCE(SUM(CASE WHEN warranty_until IS NULL THEN 1 ELSE 0 END), 0) AS m_warranty_until,
		COALESCE(SUM(CASE WHEN labels_json IS NULL OR labels_json = '' OR labels_json = '{}' THEN 1 ELSE 0 END), 0) AS m_labels_json`).
		Scan(&out).Error
	if err != nil {
		return nil, err
	}
	return &biz.ResourceCompleteness{
		Total: out.Total,
		Missing: map[string]int64{
			"serial_no":          out.SerialNo,
			"owner_team":         out.OwnerTeam,
			"maintenance_vendor": out.MaintenanceVendor,
			"manufacturer":       out.Manufacturer,
			"ip":                 out.IP,
			"protocol":           out.Protocol,
			"vendor":             out.Vendor,
			"model":              out.Model,
			"stake_number":       out.StakeNumber,
			"install_date":       out.InstallDate,
			"warranty_until":     out.WarrantyUntil,
			"labels_json":        out.LabelsJSON,
		},
	}, nil
}

// ResourceOpsSummary is the ledger health bar in ONE round trip (r44 / P1-02 / D-7).
//
// 一次聚合取代前端原来并发发出的 3 个 `page_size=1` 请求：12 个数字出自同一次
// SUM(CASE) 扫描、同一个快照，于是
// `collecting + failed + stopped + unbound + retired == total` 与
// `collect_bound == collecting + failed + stopped` 恒成立。
//
// 作用域用 applyResourceScope（dom + F 的行级可见），**不吃** q 的纵向筛选
// （原因见 biz.ResourceOpsSummaryRepo 的注释：带上类型/点位筛选，四段算式就失效）。
//
// 方言中立（R-7）：整条 Select 里**只有一个 `?`**（warranty_until < ?），
// 时间戳由 Go 传入；状态常量按闭集字面量内联，避免参数位置与 Where 的参数交错。
// 不用 NOW()/CURRENT_TIMESTAMP —— store 层单测跑 SQLite，那里没有这些函数。
func (r *Repo) ResourceOpsSummary(ctx context.Context, q biz.ResourceQuery) (*biz.ResourceOpsSummary, error) {
	db := r.ctx(ctx).Table("mechops_resources").Where("delete_marker = 0")
	db = applyResourceScope(db, q)
	type row struct {
		Total           int64 `gorm:"column:total"`
		Retired         int64 `gorm:"column:retired"`
		RetiredBound    int64 `gorm:"column:retired_bound"`
		Collecting      int64 `gorm:"column:collecting"`
		CollectFailed   int64 `gorm:"column:collect_failed"`
		CollectStopped  int64 `gorm:"column:collect_stopped"`
		CollectBound    int64 `gorm:"column:collect_bound"`
		CollectUnbound  int64 `gorm:"column:collect_unbound"`
		NotInFA         int64 `gorm:"column:not_in_fa"`
		HasOpenOrder    int64 `gorm:"column:has_open_order"`
		HasOpenAlert    int64 `gorm:"column:has_open_alert"`
		WarrantyExpired int64 `gorm:"column:warranty_expired"`
	}
	var out row
	err := db.Select(`COUNT(*) AS total,
		COALESCE(SUM(CASE WHEN lifecycle_state = 'retired' THEN 1 ELSE 0 END), 0) AS retired,
		COALESCE(SUM(CASE WHEN lifecycle_state = 'retired' AND collect_target_id IS NOT NULL THEN 1 ELSE 0 END), 0) AS retired_bound,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND collect_target_id IS NOT NULL THEN 1 ELSE 0 END), 0) AS collect_bound,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND collect_target_id IS NULL THEN 1 ELSE 0 END), 0) AS collect_unbound,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND id IN (SELECT resource_id FROM mechops_collect_targets WHERE delete_marker = 0 AND state = 'running') THEN 1 ELSE 0 END), 0) AS collecting,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND id IN (SELECT resource_id FROM mechops_collect_targets WHERE delete_marker = 0 AND state = 'failed') THEN 1 ELSE 0 END), 0) AS collect_failed,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND id IN (SELECT resource_id FROM mechops_collect_targets WHERE delete_marker = 0 AND state = 'stopped') THEN 1 ELSE 0 END), 0) AS collect_stopped,
		COALESCE(SUM(CASE WHEN lifecycle_state <> 'retired' AND id NOT IN (SELECT resource_id FROM mechops_fa_members WHERE delete_marker = 0) THEN 1 ELSE 0 END), 0) AS not_in_fa,
		COALESCE(SUM(CASE WHEN id IN (SELECT primary_resource_id FROM mechops_work_orders WHERE delete_marker = 0 AND status NOT IN ('closed', 'cancelled')) THEN 1 ELSE 0 END), 0) AS has_open_order,
		COALESCE(SUM(CASE WHEN id IN (SELECT s.primary_resource_id FROM mechops_alert_scope s JOIN alert_incidents i ON i.id = s.incident_id WHERE i.status <> 'resolved') THEN 1 ELSE 0 END), 0) AS has_open_alert,
		COALESCE(SUM(CASE WHEN warranty_until IS NOT NULL AND warranty_until < ? THEN 1 ELSE 0 END), 0) AS warranty_expired`,
		time.Now()).Scan(&out).Error
	if err != nil {
		return nil, err
	}
	return &biz.ResourceOpsSummary{
		Total:           out.Total,
		Retired:         out.Retired,
		RetiredBound:    out.RetiredBound,
		Collecting:      out.Collecting,
		CollectFailed:   out.CollectFailed,
		CollectStopped:  out.CollectStopped,
		CollectBound:    out.CollectBound,
		CollectUnbound:  out.CollectUnbound,
		NotInFA:         out.NotInFA,
		HasOpenOrder:    out.HasOpenOrder,
		HasOpenAlert:    out.HasOpenAlert,
		WarrantyExpired: out.WarrantyExpired,
	}, nil
}

func (r *Repo) SetResourceRetired(ctx context.Context, id uint64) error {
	return r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{"status": mechops.StatusRetired, "enabled": false}).Error
}

func (r *Repo) UpdateStatusSnapshot(ctx context.Context, resourceID uint64, status, reachability, health, availability string, seenAt *time.Time) error {
	updates := map[string]any{
		"status": status, "reachability": reachability,
		"health": health, "availability": availability,
	}
	if seenAt != nil {
		updates["last_seen_at"] = *seenAt
	}
	// A retired asset is terminal: collection targets should already be
	// disabled by the retire side effect, but a late sample must never flip
	// status back from retired (R-05 guard).
	return r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ? AND delete_marker = 0", resourceID).
		Where("lifecycle_state <> ?", mechops.LifecycleRetired).
		Updates(updates).Error
}

// ---------------------------------------------------------------------------
// Lifecycle & asset changes (FR-102)
// ---------------------------------------------------------------------------

// SetLifecycleState writes mechops_resources.lifecycle_state only.
//
// It is a dedicated UPDATE rather than a full-row UpdateResource because a
// lifecycle move (retire a device) races with unrelated ledger edits (rename,
// new IP); a full-row write would resurrect the stale values it read before.
func (r *Repo) SetLifecycleState(ctx context.Context, id uint64, state string) error {
	res := r.ctx(ctx).Model(&mechops.Resource{}).Where("id = ? AND delete_marker = 0", id).
		Updates(map[string]any{"lifecycle_state": state})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "resource")
	}
	return nil
}

func (r *Repo) CreateAssetChange(ctx context.Context, c *mechops.AssetChange) error {
	return r.ctx(ctx).Create(c).Error
}

// TouchScan 写扫码留痕（T-25 / FR-106）。
//
// 只更新两列，不读-改-写整行：现场端是高频扫码，而 `UpdateResource` 会把调用方
// 手上那份旧快照整行覆盖回去 —— 一个技师扫码的瞬间，另一个人正在改的
// owner_team 就被抹掉了。这类"看不见的覆盖"在联调时不会复现。
//
// 写 `last_scanned_by` 用调用方给的字符串（biz.FieldUserID 的十进制串），
// 这里不做任何格式化：写侧与读侧一旦各自格式化一次，就会出现"扫了却看不见、
// 也不报错"的情况。
func (r *Repo) TouchScan(ctx context.Context, resourceID uint64, userID string, at time.Time) error {
	if resourceID == 0 {
		return fmt.Errorf("%w: resource_id is required", errs.ErrInvalid)
	}
	if strings.TrimSpace(userID) == "" {
		// 空标识等于"扫了但不知道是谁"，写进去会让 last_scanned_by='' 与
		// "从没扫过" 无法区分，可见性判定也就失去意义。
		return fmt.Errorf("%w: scan user id is required", errs.ErrInvalid)
	}
	res := r.ctx(ctx).Model(&mechops.Resource{}).
		Where("id = ? AND delete_marker = 0", resourceID).
		Updates(map[string]any{"last_scanned_by": userID, "last_scanned_at": at.UTC()})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "resource")
	}
	return nil
}

// UpdateAssetChange rewrites only the verification outcome of one event. The
// rest of the row is immutable: an asset change is a historical fact.
func (r *Repo) UpdateAssetChange(ctx context.Context, c *mechops.AssetChange) error {
	res := r.ctx(ctx).Model(&mechops.AssetChange{}).Where("id = ?", c.ID).
		Select("verification_state", "verification_json").Updates(c)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return notFoundOr(gorm.ErrRecordNotFound, "asset change")
	}
	return nil
}

// FieldVisibleResourceID is the single-row form of F's device visibility
// (T51-10): "may this caller see THIS device?".
//
// It runs the very same predicate the list uses — biz.FieldVisibleResourceIDsClause
// (我名下工单的设备 ∪ 我扫过的设备) — as a `SELECT 1 ... LIMIT 1`, not a second
// implementation. That is the whole point: if detail and list disagreed, the
// field crew would see a device in the list and get a 403 on its card, which is
// indistinguishable from a bug in the card.
//
// Three details that matter:
//
//	① `delete_marker = 0` 必须在这里也判：可见谓词只谈"谁的东西"，不谈
//	   "还在不在"。少了它，一台已软删但 last_scanned_by 是我的设备会返回
//	   "可见"，然后调用方拿一个空行去渲染详情。
//	② 用 `Select("1")` + `Limit(1)` 而不是 Count：Count 会走全表扫描的次优
//	   计划（MySQL 对子查询 OR 的 Count 优化很差），而我们只要一个布尔。
//	③ userID 是 biz.FieldUserID 的十进制串，写侧读侧同一个写法（见 TouchScan）。
func (r *Repo) FieldVisibleResourceID(ctx context.Context, resourceID uint64, userID string, doms []string) (bool, error) {
	if resourceID == 0 {
		return false, nil
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		// 没有身份就没有可见范围 —— 取严。返回 (false, nil) 而不是 errs.ErrInvalid：
		// 调用方（biz.requireResourceVisible）已经把"没有身份"单独判掉了，走到
		// 这里只可能是空串兜底，不该因此回 400。
		return false, nil
	}
	db := r.ctx(ctx).Model(&mechops.Resource{}).
		Select("1").
		Where("id = ? AND delete_marker = 0", resourceID).
		Where(biz.FieldVisibleResourceIDsClause, biz.FieldVisibleResourceArgs(userID)...)
	// T-51 P1-4 ①：授权中心集合下推到单行判定。
	//
	// 为什么列表有、单行也必须补：`last_scanned_by` 是**跨中心**的列 —— 一个
	// 在 A 中心是 F 的人，只要曾在 C 中心扫过一台设备，"我扫过"这一条就能让
	// 单行判定返回 true，于是 C 中心的设备卡/状态/变更历史全部可读。列表被
	// `dom IN Domains` 挡住了，单行没挡 —— 那正是"列表看不到、详情能打开"。
	//
	// 三态（与 resourceScopeClauses 同一个口径）：
	//   doms == nil（超管 + F）→ 不加谓词（P1 之前的行为）
	//   doms 非 nil 为空         → 匹配不到任何行
	//   doms 非 nil 有元素       → `dom <> '' AND dom IN (?)`
	db = applyDomColumn(db, "dom", doms)
	var one []int
	err := db.Limit(1).Find(&one).Error
	if err != nil {
		return false, err
	}
	return len(one) > 0, nil
}

// ListAssetChanges returns the change events that touch one resource, either
// as the old or as the new side — "旧设备历史可查" means both directions.
func (r *Repo) ListAssetChanges(ctx context.Context, p biz.Page, resourceID uint64, changeType string) ([]*mechops.AssetChange, int64, error) {
	db := r.ctx(ctx).Model(&mechops.AssetChange{})
	if resourceID != 0 {
		db = db.Where("old_resource_id = ? OR new_resource_id = ?", resourceID, resourceID)
	}
	if changeType != "" {
		db = db.Where("change_type = ?", changeType)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var out []*mechops.AssetChange
	if err := db.Order("occurred_at desc").Order("id desc").
		Limit(p.PageSize).Offset(p.Offset()).Find(&out).Error; err != nil {
		return nil, 0, err
	}
	return out, total, nil
}
