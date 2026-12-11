package mechops

// D-24 / FR-602 — configuration-change audit carries a before/after summary.
//
// Every update handler records {"before": {...}, "after": {...}} instead of a
// flat snapshot of the new row, so an auditor can answer "what changed" from
// the audit row alone. Three rules:
//
//  1. ONLY changed fields appear in both maps (diff, not the whole row). A
//     PATCH that flips one boolean must not copy 15 unchanged keys into a
//     long-lived table.
//  2. Large JSON blobs are reduced to "<len=NN sha256=xxxxxxxx>" — enough to
//     prove the value changed and to correlate two audit rows, without turning
//     audit_logs into a second copy of the config.
//  3. Credential material never enters the payload: credential_ref / any
//     secret slot is excluded at the call site (FR-602 "只存变更形状").

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// auditChange returns {"before": {changed keys → old value}, "after": {changed
// keys → new value}}. Unchanged keys are omitted from both maps; when nothing
// changed both maps are empty (a no-op PATCH still records that it happened).
func auditChange(before, after map[string]any) map[string]any {
	oldValues := make(map[string]any, len(after))
	newValues := make(map[string]any, len(after))
	for key, newValue := range after {
		oldValue, hadBefore := before[key]
		if hadBefore && reflect.DeepEqual(oldValue, newValue) {
			continue
		}
		if hadBefore {
			oldValues[key] = oldValue
		}
		newValues[key] = newValue
	}
	return map[string]any{"before": oldValues, "after": newValues}
}

// digest reduces a large text/JSON field to a fixed-size fingerprint.
func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("len=%d sha256=%s", len(value), hex.EncodeToString(sum[:8]))
}

// --- per-kind summaries -------------------------------------------------------
//
// Mutable, operator-meaningful fields only. Large JSON blobs are digested;
// credential-bearing fields (credential_ref, secret slots) are absent by
// design — FR-602 forbids recording anything that could reconstruct a secret.

func resourceTypeAuditView(t *mechops.ResourceType) map[string]any {
	if t == nil {
		return map[string]any{}
	}
	return map[string]any{
		"display_name_zh": t.DisplayNameZh,
		"display_name_en": t.DisplayNameEn,
		"icon_key":        t.IconKey,
		"status_source":   t.StatusSource,
		"sort_order":      t.SortOrder,
		"enabled":         t.Enabled,
		"spec_schema":     digest(t.SpecSchemaJSON),
		"subtype_defs":    digest(t.SubtypeDefsJSON),
	}
}

func siteAuditView(site *mechops.Site) map[string]any {
	if site == nil {
		return map[string]any{}
	}
	return map[string]any{
		"name_zh":      site.NameZh,
		"name_en":      site.NameEn,
		"site_type":    site.SiteType,
		"stake_number": site.StakeNumber,
		"route_seq":    site.RouteSeq,
		"sort_order":   site.SortOrder,
		"enabled":      site.Enabled,
		"layout_x":     site.LayoutX,
		"layout_y":     site.LayoutY,
		"geo":          digest(site.GeoJSON),
	}
}

func resourceAuditView(res *mechops.Resource) map[string]any {
	if res == nil {
		return map[string]any{}
	}
	return map[string]any{
		"name":               res.Name,
		"subtype":            res.Subtype,
		"site_id":            res.SiteID,
		"section_code":       res.SectionCode,
		"dom":                res.Dom,
		"ip":                 res.IP,
		"port":               res.Port,
		"protocol":           res.Protocol,
		"vendor":             res.Vendor,
		"model":              res.Model,
		"serial_no":          res.SerialNo,
		"owner_team":         res.OwnerTeam,
		"maintenance_vendor": res.MaintenanceVendor,
		"manufacturer":       res.Manufacturer,
		"stake_number":       res.StakeNumber,
		"lifecycle_state":    res.LifecycleState,
		"data_contract_id":   res.DataContractID,
		"enabled":            res.Enabled,
		"props":              digest(res.PropsJSON),
		"labels":             digest(res.LabelsJSON),
		// credential_ref deliberately omitted (FR-602).
	}
}

func profileAuditView(p *mechops.CollectProfile) map[string]any {
	if p == nil {
		return map[string]any{}
	}
	return map[string]any{
		"name":             p.Name,
		"protocol":         p.Protocol,
		"adapter_key":      p.AdapterKey,
		"interval_seconds": p.IntervalSeconds,
		"timeout_ms":       p.TimeoutMS,
		"retry_max":        p.RetryMax,
		"version":          p.Version,
		"enabled":          p.Enabled,
		"spec":             digest(p.SpecJSON),
		// credential_ref deliberately omitted (FR-602).
	}
}

func viewAuditView(v *mechops.ViewTemplate) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	return map[string]any{
		"name_zh":                  v.NameZh,
		"name_en":                  v.NameEn,
		"scope":                    v.Scope,
		"resource_type":            v.ResourceType,
		"refresh_interval_seconds": v.RefreshIntervalSeconds,
		"icon_key":                 v.IconKey,
		"enabled":                  v.Enabled,
		"version":                  v.Version,
		"layout":                   digest(v.LayoutJSON),
		"panel_defs":               digest(v.PanelDefsJSON),
	}
}

func ruleTemplateAuditView(t *mechops.RuleTemplate) map[string]any {
	if t == nil {
		return map[string]any{}
	}
	return map[string]any{
		"name_zh":              t.NameZh,
		"name_en":              t.NameEn,
		"level_code":           t.LevelCode,
		"metric_name":          t.MetricName,
		"debounce_seconds":     t.DebounceSeconds,
		"for_duration_seconds": t.ForDurationSeconds,
		"enabled":              t.Enabled,
		"version":              t.Version,
		"expr":                 digest(t.ExprTemplate),
		"annotations":          digest(t.AnnotationsJSON),
	}
}
