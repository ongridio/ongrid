// Package mechops is the service layer of the highway operations domain:
// it validates request parameters, resolves the caller's casbin domain set,
// and renders CSV exports. Business rules live in biz/mechops.
//
// It must never import data/mechops directly (AGENTS.md service layering).
package mechops

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// Service wraps the domain use cases with request-scoped concerns.
type Service struct {
	domain *biz.Service
	iam    biz.IAMDomainPort
}

// New builds the service layer.
func New(domain *biz.Service, iam biz.IAMDomainPort) *Service {
	return &Service{domain: domain, iam: iam}
}

// Domain exposes the domain service for handlers that need read models.
func (s *Service) Domain() *biz.Service { return s.domain }

// Scope resolves the caller's authorization scope. A non-superuser without
// any mechops dom sees nothing (fail-closed, never "all domains").
func (s *Service) Scope(ctx context.Context) (biz.Scope, error) {
	t, ok := tenantctx.From(ctx)
	if !ok {
		return biz.Scope{}, errs.ErrUnauthorized
	}
	sc := biz.Scope{UserID: t.UserID, UserName: t.Email, Role: t.Role, IsSuperuser: t.IsSuperuser}
	if t.IsSuperuser || s.iam == nil {
		return sc, nil
	}
	doms, err := s.iam.DomainsOf(ctx, t.UserID)
	if err != nil {
		return sc, fmt.Errorf("mechops: resolve domains: %w", err)
	}
	for _, d := range doms {
		if strings.HasPrefix(d, "dom:") {
			sc.Domains = append(sc.Domains, d)
		}
	}
	// A role-bound operator with no dom binding falls back to their legacy
	// role: admin sees everything, everyone else sees nothing.
	if len(sc.Domains) == 0 && t.Role == "admin" {
		sc.IsSuperuser = true
	}
	return sc, nil
}

// Page parses page / page_size query values with clamped defaults.
func Page(pageRaw, sizeRaw string) biz.Page {
	p := biz.Page{Page: atoiDefault(pageRaw, 1), PageSize: atoiDefault(sizeRaw, 20)}
	p.Normalize()
	return p
}

// Time parses an RFC3339 or unix-seconds timestamp; empty means nil.
func Time(raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
		t := time.Unix(v, 0)
		return &t, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: time must be RFC3339 or unix seconds", errs.ErrInvalid)
	}
	return &t, nil
}

// CSV writes rows with a header, CRLF line endings and UTF-8 BOM so Excel on
// Windows opens Chinese columns correctly.
func CSV(w io.Writer, header []string, rows [][]string) error {
	if _, err := io.WriteString(w, "\ufeff"); err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	if err := cw.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		if err := cw.Write(r); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// ResourceExportCSV renders the fixed /resources/export column list (11.5).
func (s *Service) ResourceExportCSV(ctx context.Context, sc biz.Scope, q biz.ResourceQuery) ([][]string, error) {
	rows, err := s.domain.ExportResources(ctx, sc, q)
	if err != nil {
		return nil, err
	}
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, []string{
			r.ResourceCode, r.Name, r.ResourceType, r.Subtype, r.Status, r.SiteCode,
			r.SectionCode, r.Dom, r.IP, r.Vendor, r.Model, r.SerialNo, r.CreatedAt,
		})
	}
	return out, nil
}

// ResourceExportHeader is the 13-column header of /resources/export.
var ResourceExportHeader = []string{
	"resource_code", "name", "resource_type", "subtype", "status", "site_code",
	"section_code", "dom", "ip", "vendor", "model", "serial_no", "created_at",
}

// AuditExportHeader is the 9-column header of /audit/export.
var AuditExportHeader = []string{
	"id", "occurred_at", "user_email", "action", "resource_type", "resource_id", "status", "dom", "trace",
}

// AuditExportCSV renders the fixed /audit/export column list.
func (s *Service) AuditExportCSV(ctx context.Context, sc biz.Scope, q biz.AuditQuery) ([][]string, error) {
	rows, _, err := s.domain.AuditList(ctx, sc, q)
	if err != nil {
		return nil, err
	}
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, []string{
			strconv.FormatUint(r.ID, 10), r.OccurredAt.Format(time.RFC3339), r.UserEmail,
			r.Action, r.ResourceType, r.ResourceID, r.Status, r.Dom, r.Trace,
		})
	}
	return out, nil
}

// AvailabilityExportCSV renders the /availability/export column list.
func (s *Service) AvailabilityExportCSV(ctx context.Context, sc biz.Scope, from, to time.Time, granularity, groupBy, sectionCode string) ([][]string, error) {
	points, err := s.domain.Availability(ctx, sc, from, to, granularity, groupBy, sectionCode)
	if err != nil {
		return nil, err
	}
	out := make([][]string, 0, len(points))
	for _, p := range points {
		out = append(out, []string{
			p.Bucket,
			p.Key,
			strconv.FormatFloat(p.AvailabilityPct, 'f', 2, 64),
			strconv.FormatFloat(p.MTBFHours, 'f', 2, 64),
			strconv.FormatFloat(p.MTTRMinutes, 'f', 2, 64),
			strconv.FormatFloat(p.AckP95Seconds, 'f', 2, 64),
		})
	}
	return out, nil
}

// AvailabilityExportHeader is the header of /availability/export.
//
// bucket 是 ISSUE-03 加的第一列：分桶之后一行只代表"某天的某段"，没有时间列
// 的 CSV 会变成一堆同名行（同一条 key 出现 N 次），谁也没法在 Excel 里排序或
// 做透视图。不带 granularity 导出时这一列为空，老看板按列名字取值不会错位。
var AvailabilityExportHeader = []string{"bucket", "key", "availability_pct", "mtbf_hours", "mttr_minutes", "ack_p95_seconds"}

// AtoiDefault parses an int query value with a fallback.
func AtoiDefault(raw string, def int) int { return atoiDefault(raw, def) }

func atoiDefault(raw string, def int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// Bool parses a 0/1 or true/false query value.
func Bool(raw string) *bool {
	if raw == "" {
		return nil
	}
	v := raw == "1" || strings.EqualFold(raw, "true")
	return &v
}

// UintPtr parses an optional uint64 query value.
func UintPtr(raw string) (*uint64, error) {
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid id", errs.ErrInvalid)
	}
	return &v, nil
}

// ObjActs is re-exported for the server layer's route table.
func ObjActs() []string { return biz.AllObjActs() }
