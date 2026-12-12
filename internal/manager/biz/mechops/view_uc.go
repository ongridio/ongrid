package mechops

import (
	"context"
	"encoding/json"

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
	if sectionCode != "" && !sc.AllDomains() && !containsString(sc.Domains, sectionCode) && !domAllowed(sc, "dom:"+sectionCode) {
		sectionCode = ""
	}
	overview, err := s.Overview(ctx, sc, sectionCode)
	if err != nil {
		return nil, err
	}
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
	domains, _ := domFilter(sc)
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
