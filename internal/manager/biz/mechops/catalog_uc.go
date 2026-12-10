package mechops

import (
	"context"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ListResourceTypes returns the catalog page. Enabled is tri-state.
func (s *Service) ListResourceTypes(ctx context.Context, p Page, category string, enabled *bool) ([]*mechops.ResourceType, int64, error) {
	p.Normalize()
	if category != "" {
		switch category {
		case mechops.CategoryITInfra, mechops.CategoryFieldDevice, mechops.CategoryFacility:
		default:
			return nil, 0, invalid("unknown category %q", category)
		}
	}
	return s.dep.Types.ListTypes(ctx, p, category, enabled)
}

// GetResourceType loads one catalog row by business key.
func (s *Service) GetResourceType(ctx context.Context, name string) (*mechops.ResourceType, error) {
	if strings.TrimSpace(name) == "" {
		return nil, invalid("name is required")
	}
	return s.dep.Types.GetType(ctx, name)
}

// CreateResourceType registers a new resource type (EP-1, zero Go changes).
func (s *Service) CreateResourceType(ctx context.Context, in *mechops.ResourceType) (*mechops.ResourceType, error) {
	if err := validateResourceType(in); err != nil {
		return nil, err
	}
	in.ID = 0
	in.Builtin = false
	// D-8: `Enabled` is a plain bool, so an omitted field is indistinguishable
	// from an explicit false. Create therefore always enables the row; an
	// operator who wants a disabled object creates it and PATCHes enabled=false
	// (every Update path supports that). Without this, POST /resource-types
	// produced a disabled type and every resource of it was rejected with
	// "resource type is disabled".
	in.Enabled = true
	in.SpecSchemaJSON = jsonOrEmpty(in.SpecSchemaJSON)
	in.SubtypeDefsJSON = jsonOrEmpty(in.SubtypeDefsJSON)
	if err := s.dep.Types.CreateType(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// UpdateResourceTypeInput is the PATCH payload; nil fields are left untouched.
type UpdateResourceTypeInput struct {
	DisplayNameZh   *string `json:"display_name_zh"`
	DisplayNameEn   *string `json:"display_name_en"`
	IconKey         *string `json:"icon_key"`
	SpecSchemaJSON  *string `json:"spec_schema_json"`
	SubtypeDefsJSON *string `json:"subtype_defs_json"`
	StatusSource    *string `json:"status_source"`
	SortOrder       *int    `json:"sort_order"`
	Enabled         *bool   `json:"enabled"`
}

// UpdateResourceType patches mutable fields. A builtin type can be disabled
// but never deleted (FR-101).
func (s *Service) UpdateResourceType(ctx context.Context, name string, in UpdateResourceTypeInput) (*mechops.ResourceType, error) {
	cur, err := s.dep.Types.GetType(ctx, name)
	if err != nil {
		return nil, err
	}
	if in.DisplayNameZh != nil {
		cur.DisplayNameZh = *in.DisplayNameZh
	}
	if in.DisplayNameEn != nil {
		cur.DisplayNameEn = *in.DisplayNameEn
	}
	if in.IconKey != nil {
		cur.IconKey = *in.IconKey
	}
	if in.SpecSchemaJSON != nil {
		cur.SpecSchemaJSON = *in.SpecSchemaJSON
	}
	if in.SubtypeDefsJSON != nil {
		cur.SubtypeDefsJSON = *in.SubtypeDefsJSON
	}
	if in.StatusSource != nil {
		if !mechops.IsValidStatusSource(*in.StatusSource) {
			return nil, invalid("invalid status_source")
		}
		cur.StatusSource = *in.StatusSource
	}
	if in.SortOrder != nil {
		cur.SortOrder = *in.SortOrder
	}
	if in.Enabled != nil {
		cur.Enabled = *in.Enabled
	}
	if err := s.dep.Types.UpdateType(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

func validateResourceType(t *mechops.ResourceType) error {
	if strings.TrimSpace(t.Name) == "" {
		return invalid("name is required")
	}
	for _, r := range t.Name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return invalid("name must match [a-z0-9_]+")
	}
	if t.DisplayNameZh == "" {
		return invalid("display_name_zh is required")
	}
	if !mechops.IsValidStatusSource(t.StatusSource) {
		return invalid("status_source must be one of edge_sample/snmp/http_probe/manual/derived")
	}
	switch t.Category {
	case mechops.CategoryITInfra, mechops.CategoryFieldDevice, mechops.CategoryFacility:
	default:
		return invalid("category must be it_infra/field_device/facility")
	}
	return nil
}

// ValidateTypeSpec checks one props_json payload against a type's spec schema.
// The subset implemented here covers the constraints used by the built-in
// catalogs (required keys + primitive type checks); unknown keywords are
// ignored rather than silently rejecting valid payloads.
func (s *Service) ValidateTypeSpec(ctx context.Context, typeName, sampleJSON string) (bool, []string, error) {
	t, err := s.dep.Types.GetType(ctx, typeName)
	if err != nil {
		return false, nil, err
	}
	errsList := validateAgainstSchema(t.SpecSchemaJSON, sampleJSON)
	return len(errsList) == 0, errsList, nil
}

// ListMetricDefs returns the metric dictionary page.
func (s *Service) ListMetricDefs(ctx context.Context, p Page, resourceType string) ([]*mechops.MetricDef, int64, error) {
	p.Normalize()
	return s.dep.Types.ListMetricDefs(ctx, p, resourceType)
}

// CreateMetricDef registers one metric; metric_name must be the full name.
func (s *Service) CreateMetricDef(ctx context.Context, m *mechops.MetricDef) (*mechops.MetricDef, error) {
	if m.ResourceType == "" || m.MetricName == "" || m.SourceField == "" {
		return nil, invalid("resource_type, metric_name and source_field are required")
	}
	if !strings.HasPrefix(m.MetricName, "mechops_"+m.ResourceType+"_") {
		return nil, invalid("metric_name must be mechops_<type>_<metric>")
	}
	if m.ValueType == "" {
		m.ValueType = "gauge"
	}
	if m.Direction == "" {
		m.Direction = "higher_better"
	}
	m.ThresholdsJSON = jsonOrEmpty(m.ThresholdsJSON)
	m.PropsJSON = jsonOrEmpty(m.PropsJSON)
	if m.PromSelector == "" {
		m.PromSelector = m.MetricName + `{resource_type="` + m.ResourceType + `"}`
	}
	m.ID = 0
	m.Enabled = true // D-8: same bool-zero-value rationale as CreateResourceType.
	if err := s.dep.Types.CreateMetricDef(ctx, m); err != nil {
		return nil, err
	}
	return m, nil
}

// requireDomainOrAdmin is the guard used by single-object mutations.
func (s *Service) requireWrite(scope Scope) error {
	if scope.Role == "" {
		return fmtForbidden()
	}
	if scope.AllDomains() {
		return nil
	}
	if scope.Role == "viewer" {
		return fmtForbidden()
	}
	return nil
}

func fmtForbidden() error { return fmtErrorf(errs.ErrForbidden, "mechops.forbidden") }
