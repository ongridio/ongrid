package mechops

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ListViewTemplates returns the view template list.
func (s *Service) ListViewTemplates(ctx context.Context, scope, resourceType string) ([]*mechops.ViewTemplate, int64, error) {
	if scope != "" && !mechops.IsValidViewScope(scope) {
		return nil, 0, invalid("invalid scope")
	}
	return s.dep.Views.ListViews(ctx, scope, resourceType)
}

// SaveViewTemplate creates one template; changes take effect on the next
// request with no restart (FR-904).
func (s *Service) SaveViewTemplate(ctx context.Context, in *mechops.ViewTemplate) (*mechops.ViewTemplate, error) {
	if in.TemplateCode == "" || in.NameZh == "" {
		return nil, invalid("template_code and name_zh are required")
	}
	if !mechops.IsValidViewScope(in.Scope) {
		return nil, invalid("scope must be screen/overview/resource_type/detail/diagnosis")
	}
	if in.RefreshIntervalSeconds <= 0 {
		in.RefreshIntervalSeconds = s.cfg.ScreenRefreshSeconds
	}
	if in.RefreshIntervalSeconds <= 0 {
		in.RefreshIntervalSeconds = 15
	}
	in.LayoutJSON = jsonOrEmpty(in.LayoutJSON)
	in.PanelDefsJSON = jsonOrEmptyArray(in.PanelDefsJSON)
	in.FilterSchemaJSON = jsonOrEmpty(in.FilterSchemaJSON)
	if in.IconKey == "" {
		in.IconKey = "layout-dashboard"
	}
	in.Enabled = true
	in.Version = 1
	in.ID = 0
	if err := s.dep.Views.CreateView(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// GetViewTemplate returns one view template (D-24 before-state read).
func (s *Service) GetViewTemplate(ctx context.Context, id uint64) (*mechops.ViewTemplate, error) {
	return s.dep.Views.GetView(ctx, id)
}

// UpdateViewTemplate patches a template and bumps its version.
func (s *Service) UpdateViewTemplate(ctx context.Context, id uint64, patch *mechops.ViewTemplate) (*mechops.ViewTemplate, error) {
	cur, err := s.dep.Views.GetView(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.NameZh != "" {
		cur.NameZh = patch.NameZh
	}
	if patch.NameEn != "" {
		cur.NameEn = patch.NameEn
	}
	if patch.LayoutJSON != "" {
		cur.LayoutJSON = patch.LayoutJSON
	}
	if patch.PanelDefsJSON != "" {
		cur.PanelDefsJSON = patch.PanelDefsJSON
	}
	if patch.FilterSchemaJSON != "" {
		cur.FilterSchemaJSON = patch.FilterSchemaJSON
	}
	if patch.RefreshIntervalSeconds > 0 {
		cur.RefreshIntervalSeconds = patch.RefreshIntervalSeconds
	}
	if patch.IconKey != "" {
		cur.IconKey = patch.IconKey
	}
	cur.Enabled = patch.Enabled
	cur.Version++
	if err := s.dep.Views.UpdateView(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// ScreenPayload is the single aggregated response of GET /views/screen.
type ScreenPayload struct {
	KPI        map[string]float64   `json:"kpi"`
	Segments   []TypeCount          `json:"segments"`
	Alerts     []*IncidentRow       `json:"alerts"`
	Orders     []*mechops.WorkOrder `json:"orders"`
	ComputedAt string               `json:"computed_at"`
	Degraded   bool                 `json:"degraded"`
	// Topology is the 路网态势 schematic (FR-802 / HLD 6.1 H 组): one node per
	// site that carries resources, ordered by section + route_seq. The SPA
	// draws it as the compliant-basemap fallback and colours each node by
	// Status. Never null.
	Topology []ScreenSite `json:"topology"`
	// TopologyTotal is the number of matching sites before the node cap, so
	// the fallback can say "showing N of M" instead of silently truncating.
	TopologyTotal int `json:"topology_total"`
	// Sections is layout_json.sections of the screen template currently in
	// force (D-16). The screen is re-rendered from the template on every
	// request, so a PATCH on /views/templates/{id} shows up here on the next
	// poll — that is the server-side observation point for FR-904
	// 「模板变更即时生效」(#61). Empty (never null) when the template is gone.
	Sections        []string `json:"sections"`
	TemplateVersion int      `json:"template_version"`
}

// ScreenSite is one node of the fallback schematic. RouteSeq / LayoutX /
// LayoutY are nullable in the ledger: the SPA sorts by the order the backend
// returns (route_seq, nulls last) and only uses the layout coordinates when
// the operator has actually drawn them.
type ScreenSite struct {
	SiteID      uint64   `json:"site_id"`
	SiteCode    string   `json:"site_code"`
	NameZh      string   `json:"name_zh"`
	NameEn      string   `json:"name_en"`
	SiteType    string   `json:"site_type"`
	SectionCode string   `json:"section_code"`
	RouteSeq    *int     `json:"route_seq,omitempty"`
	LayoutX     *float64 `json:"layout_x,omitempty"`
	LayoutY     *float64 `json:"layout_y,omitempty"`
	Total       int      `json:"total"`
	Online      int      `json:"online"`
	Degraded    int      `json:"degraded"`
	Offline     int      `json:"offline"`
	Unknown     int      `json:"unknown"`
	Maintenance int      `json:"maintenance"`
	// Status is the worst bucket of the site, the value the node is coloured
	// by: offline > degraded > maintenance > unknown > online.
	Status string `json:"status"`
}

// screenSiteLimit caps the schematic. A highway section can carry thousands of
// cabinet/lane sites; an SVG with thousands of nodes is unreadable and stalls
// the browser, and the payload is polled every 15s.
const screenSiteLimit = 120

// screenSiteStatus collapses the buckets into the node colour key.
func screenSiteStatus(r ScreenSiteRow) string {
	switch {
	case r.Offline > 0:
		return mechops.StatusOffline
	case r.Degraded > 0:
		return mechops.StatusDegraded
	case r.Maintenance > 0:
		return mechops.StatusMaintenance
	case r.Unknown > 0:
		return mechops.StatusUnknown
	default:
		return mechops.StatusOnline
	}
}

// screenTopology projects the store rows into the payload nodes.
func screenTopology(rows []ScreenSiteRow) []ScreenSite {
	out := make([]ScreenSite, 0, len(rows))
	for _, r := range rows {
		out = append(out, ScreenSite{
			SiteID: r.SiteID, SiteCode: r.SiteCode, NameZh: r.NameZh, NameEn: r.NameEn,
			SiteType: r.SiteType, SectionCode: r.SectionCode,
			RouteSeq: r.RouteSeq, LayoutX: r.LayoutX, LayoutY: r.LayoutY,
			Total: r.Total, Online: r.Online, Degraded: r.Degraded,
			Offline: r.Offline, Unknown: r.Unknown, Maintenance: r.Maintenance,
			Status: screenSiteStatus(r),
		})
	}
	return out
}

// layoutSections extracts layout_json.sections. A malformed blob degrades to an
// empty list rather than failing the whole screen.
func layoutSections(layoutJSON string) []string {
	var layout struct {
		Sections []string `json:"sections"`
	}
	if err := json.Unmarshal([]byte(layoutJSON), &layout); err != nil || layout.Sections == nil {
		return []string{}
	}
	return layout.Sections
}

// Screen aggregates the big-screen payload in one round-trip. A section_code
// pointing outside the caller's domains is ignored (never leaks counts).
func (s *Service) Screen(ctx context.Context, sc Scope, sectionCode string) (*ScreenPayload, error) {
	return s.ScreenWithSite(ctx, sc, sectionCode, "")
}

// ScreenWithSite is Screen with the optional site_code filter (D-10). The site
// code is resolved to its whole subtree (same rule as the ledger / FA list) so
// the KPI wall and GET /views/screen/fas answer for the same set of assets. An
// unknown or foreign site resolves to "nothing" — never to "no filter".
func (s *Service) ScreenWithSite(ctx context.Context, sc Scope, sectionCode, siteCode string) (*ScreenPayload, error) {
	if sectionCode != "" && !sc.AllDomains() && !containsString(sc.Domains, sectionCode) && !domAllowed(sc, "dom:"+sectionCode) {
		sectionCode = ""
	}
	domains, _ := domFilter(sc)
	var siteIDs []uint64
	var siteCodes []string
	siteResolved := true
	if siteCode != "" {
		ids, codes, found, err := s.siteSubtree(ctx, domains, siteCode)
		if err != nil {
			return nil, err
		}
		siteResolved = found
		if found {
			siteIDs, siteCodes = ids, codes
		}
	}
	var overview *StatusOverview
	var err error
	if siteCode != "" {
		if !siteResolved {
			overview = buildStatusOverview(nil, time.Time{})
		} else {
			overview, err = s.overviewForSites(ctx, sc, sectionCode, siteIDs)
		}
	} else {
		overview, err = s.Overview(ctx, sc, sectionCode)
	}
	if err != nil {
		return nil, err
	}
	// D-10 / PRD §3.10 P1: the screen KPI wall carries the two missing cards —
	// 不可用 FA 数 and 在办症状数 — scoped by the same section/site filters.
	if overview.KPI == nil {
		overview.KPI = map[string]float64{}
	}
	overview.KPI["unavailable_fa_count"] = float64(s.countUnavailableFAs(ctx, sc, sectionCode, siteCode, siteIDs, siteResolved))
	overview.KPI["open_symptom_count"] = float64(s.countOpenSymptomsForScreen(ctx, sc, sectionCode, siteCode, siteCodes, siteResolved))

	model_, _ := s.dep.Views.GetViewByCode(ctx, "screen_default")
	out := &ScreenPayload{
		KPI: overview.KPI, Segments: overview.ByType,
		ComputedAt: overview.ComputedAt.Format("2006-01-02T15:04:05Z07:00"),
		Degraded:   model_ == nil, Sections: []string{},
	}
	if model_ != nil {
		out.Sections = layoutSections(model_.LayoutJSON)
		out.TemplateVersion = model_.Version
	}
	if !siteResolved {
		// Unknown / foreign site: the drill-down is empty; do not fall back to
		// section-wide alerts/orders/topology (that would look like a filter
		// that silently did nothing).
		out.Alerts = []*IncidentRow{}
		out.Orders = []*mechops.WorkOrder{}
		out.Topology = []ScreenSite{}
		return out, nil
	}
	alerts, _, err := s.ListAlerts(ctx, sc, IncidentQuery{Page: Page{Page: 1, PageSize: 20}, Status: "open", SectionCode: sectionCode})
	if err == nil {
		out.Alerts = alerts
	}
	orders, _, err := s.ListOrders(ctx, sc, Page{Page: 1, PageSize: 10}, OrderListFilter{SectionCode: sectionCode})
	if err == nil {
		out.Orders = orders
	}
	// 路网态势 is part of the same single round-trip (HLD 8.2: 左区随 KPI 同轮询).
	// A topology failure must not blank the KPI wall, so it degrades to an
	// empty schematic and is logged.
	sites, total, terr := s.dep.Sites.ListScreenSites(ctx, domains, sectionCode, screenSiteLimit)
	if terr != nil {
		s.log.Warn("mechops: screen topology query failed", "err", terr)
		out.Topology = []ScreenSite{}
	} else {
		out.Topology = screenTopology(sites)
		out.TopologyTotal = int(total)
	}
	if out.Alerts == nil {
		out.Alerts = []*IncidentRow{}
	}
	if out.Orders == nil {
		out.Orders = []*mechops.WorkOrder{}
	}
	return out, nil
}

// countUnavailableFAs counts FAs whose effective state is down/unknown.
// "不可用" follows the same rule as SA: down and unknown (缺数据不等于正常)
// are unavailable; normal/degraded are serving, maintenance is excluded
// (检修不背锅). Returns 0 when the FA repo is not wired.
func (s *Service) countUnavailableFAs(ctx context.Context, sc Scope, sectionCode, siteCode string, siteIDs []uint64, siteResolved bool) int64 {
	if s.dep.FA == nil || (siteCode != "" && !siteResolved) {
		return 0
	}
	domains, _ := domFilter(sc)
	q := FaQuery{Domains: domains, SectionCode: sectionCode}
	if siteCode != "" {
		q.SiteIDs = siteIDs
	}
	states, err := s.dep.FA.CountFAStates(ctx, q)
	if err != nil {
		s.log.Warn("mechops: screen fa state count failed", "err", err)
		return 0
	}
	return states[mechops.FaStateDown] + states[mechops.FaStateUnknown] + states[""]
}

// countOpenSymptomsForScreen counts symptoms that are not yet resolved
// (open + acknowledged + silenced = "在办"), scoped like the KPI. Returns 0 when
// the symptom repo is not wired or the site code matched no visible site.
func (s *Service) countOpenSymptomsForScreen(ctx context.Context, sc Scope, sectionCode, siteCode string, siteCodes []string, siteResolved bool) int64 {
	if s.dep.Symptoms == nil || (siteCode != "" && !siteResolved) {
		return 0
	}
	domains, _ := domFilter(sc)
	q := SymptomQuery{
		Status:      SymptomStatusOpen,
		SectionCode: sectionCode,
		Domains:     domains,
		Page:        Page{Page: 1, PageSize: 1},
	}
	if siteCode != "" {
		q.SiteCodes = siteCodes
	}
	_, total, err := s.dep.Symptoms.ListSymptoms(ctx, q)
	if err != nil {
		s.log.Warn("mechops: screen open symptom count failed", "err", err)
		return 0
	}
	return total
}

// OverviewPayload is GET /views/overview.
type OverviewPayload struct {
	KPI    map[string]float64 `json:"kpi"`
	ByType []TypeCount        `json:"by_type"`
	Alerts []*IncidentRow     `json:"alerts"`
}

// ViewsOverview aggregates KPI + per-type buckets + the latest incidents.
func (s *Service) ViewsOverview(ctx context.Context, sc Scope, sectionCode string) (*OverviewPayload, error) {
	ov, err := s.Overview(ctx, sc, sectionCode)
	if err != nil {
		return nil, err
	}
	alerts, _, err := s.ListAlerts(ctx, sc, IncidentQuery{Page: Page{Page: 1, PageSize: 10}})
	if err != nil {
		alerts = []*IncidentRow{}
	}
	return &OverviewPayload{KPI: ov.KPI, ByType: ov.ByType, Alerts: alerts}, nil
}

// Panels returns the panel definitions of the enabled view templates with
// the requested scope. Panels are stored inside panel_defs_json (EP-4), so
// this is a projection of mechops_view_templates rather than a second table.
func (s *Service) Panels(ctx context.Context, scope string) ([]map[string]any, int64, error) {
	views, _, err := s.ListViewTemplates(ctx, scope, "")
	if err != nil {
		return nil, 0, err
	}
	out := []map[string]any{}
	for _, v := range views {
		if !v.Enabled {
			continue
		}
		var defs []map[string]any
		if err := jsonUnmarshalMaps(v.PanelDefsJSON, &defs); err != nil {
			continue
		}
		for _, d := range defs {
			d["template_code"] = v.TemplateCode
			d["scope"] = v.Scope
			out = append(out, d)
		}
	}
	return out, int64(len(out)), nil
}
