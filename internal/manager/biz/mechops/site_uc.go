package mechops

import (
	"context"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// SiteNode is one tree node returned by GET /sites/tree.
type SiteNode struct {
	*mechops.Site
	ResourceCount int64       `json:"resource_count"`
	Children      []*SiteNode `json:"children,omitempty"`
}

// ListSites returns the flat site page filtered by the caller's domains.
func (s *Service) ListSites(ctx context.Context, sc Scope, p Page, siteType, sectionCode string, parentID *uint64) ([]*mechops.Site, int64, error) {
	p.Normalize()
	domains, _ := domFilter(sc)
	return s.dep.Sites.ListSites(ctx, p, siteType, sectionCode, parentID, domains)
}

// SiteTree builds the parent/child tree, optionally with subtree resource
// counts. Orphans are attached to the root so nothing silently disappears.
func (s *Service) SiteTree(ctx context.Context, sc Scope, rootID *uint64, includeCounts bool) ([]*SiteNode, error) {
	domains, _ := domFilter(sc)
	rows, err := s.dep.Sites.AllSites(ctx, domains)
	if err != nil {
		return nil, err
	}
	byID := make(map[uint64]*SiteNode, len(rows))
	for _, r := range rows {
		byID[r.ID] = &SiteNode{Site: r}
	}
	roots := []*SiteNode{}
	for _, r := range rows {
		node := byID[r.ID]
		if r.ParentID != nil {
			if parent, ok := byID[*r.ParentID]; ok {
				parent.Children = append(parent.Children, node)
				continue
			}
		}
		roots = append(roots, node)
	}
	if rootID != nil {
		if n, ok := byID[*rootID]; ok {
			roots = []*SiteNode{n}
		} else {
			roots = nil
		}
	}
	if includeCounts {
		var count func(n *SiteNode) int64
		count = func(n *SiteNode) int64 {
			c, err := s.dep.Resources.CountResourcesBySite(ctx, n.ID)
			if err != nil {
				c = 0
			}
			for _, ch := range n.Children {
				c += count(ch)
			}
			n.ResourceCount = c
			return c
		}
		for _, r := range roots {
			count(r)
		}
	}
	return roots, nil
}

// CreateSite adds one site row; dom is derived from the parent section so a
// child can never escape its parent's authorization domain.
func (s *Service) CreateSite(ctx context.Context, sc Scope, in *mechops.Site) (*mechops.Site, error) {
	if strings.TrimSpace(in.SiteCode) == "" || strings.TrimSpace(in.NameZh) == "" {
		return nil, invalid("site_code and name_zh are required")
	}
	if !mechops.IsValidSiteType(in.SiteType) {
		return nil, invalid("invalid site_type")
	}
	if in.ParentID != nil {
		parent, err := s.dep.Sites.GetSite(ctx, *in.ParentID)
		if err != nil {
			return nil, err
		}
		if in.SectionCode == "" {
			in.SectionCode = parent.SectionCode
		}
		if in.Dom == "" {
			in.Dom = parent.Dom
		}
	}
	if in.SectionCode == "" {
		in.SectionCode = in.SiteCode
	}
	if in.Dom == "" && in.SiteType == mechops.SiteTypeSection {
		in.Dom = "dom:" + in.SectionCode
	}
	if err := requireDomain(sc, in.Dom); err != nil {
		return nil, err
	}
	in.ID = 0
	in.PropsJSON = jsonOrEmpty(in.PropsJSON)
	in.Enabled = true // D-8: bool zero value == "omitted"; create enables.
	if err := s.dep.Sites.CreateSite(ctx, in); err != nil {
		if isDuplicate(err) {
			// D-05: 同 resource_code —— 结构化 409 带既有 site_id/site_code。
			return nil, s.siteCodeConflict(ctx, in.SiteCode, err)
		}
		return nil, err
	}
	return in, nil
}

// GetSite returns one site, domain-checked. Used by the PATCH handler to
// capture the audit "before" summary (D-24).
func (s *Service) GetSite(ctx context.Context, sc Scope, id uint64) (*mechops.Site, error) {
	site, err := s.dep.Sites.GetSite(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, site.Dom); err != nil {
		return nil, err
	}
	return site, nil
}

// UpdateSite patches editable fields with a domain guard.
func (s *Service) UpdateSite(ctx context.Context, sc Scope, id uint64, patch *mechops.Site) (*mechops.Site, error) {
	cur, err := s.dep.Sites.GetSite(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return nil, err
	}
	if patch.NameZh != "" {
		cur.NameZh = patch.NameZh
	}
	if patch.NameEn != "" {
		cur.NameEn = patch.NameEn
	}
	if patch.SiteType != "" {
		if !mechops.IsValidSiteType(patch.SiteType) {
			return nil, invalid("invalid site_type")
		}
		cur.SiteType = patch.SiteType
	}
	if patch.StakeNumber != "" {
		cur.StakeNumber = patch.StakeNumber
	}
	if patch.RouteSeq != nil {
		cur.RouteSeq = patch.RouteSeq
	}
	if patch.LayoutX != nil {
		cur.LayoutX = patch.LayoutX
	}
	if patch.LayoutY != nil {
		cur.LayoutY = patch.LayoutY
	}
	if patch.GeoJSON != "" {
		cur.GeoJSON = patch.GeoJSON
	}
	if patch.PropsJSON != "" {
		cur.PropsJSON = patch.PropsJSON
	}
	if patch.SortOrder != 0 {
		cur.SortOrder = patch.SortOrder
	}
	if err := s.dep.Sites.UpdateSite(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// DeleteSite refuses to delete a site that still has children or resources
// (409 mechops.conflict).
func (s *Service) DeleteSite(ctx context.Context, sc Scope, id uint64) error {
	cur, err := s.dep.Sites.GetSite(ctx, id)
	if err != nil {
		return err
	}
	if err := requireDomain(sc, cur.Dom); err != nil {
		return err
	}
	children, err := s.dep.Sites.CountSiteChildren(ctx, id)
	if err != nil {
		return err
	}
	resources, err := s.dep.Resources.CountResourcesBySite(ctx, id)
	if err != nil {
		return err
	}
	if children > 0 || resources > 0 {
		return conflict("site has %d children and %d resources", children, resources)
	}
	return s.dep.Sites.DeleteSite(ctx, id)
}
