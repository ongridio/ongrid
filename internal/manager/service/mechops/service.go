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
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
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
//
// T-51: the scope carries BOTH the platform role (Role, unchanged — the off
// stage's legacy path and the H5 token still use it) and the per-centre mechops
// roles (MechopsRoles), resolved in ONE casbin read. The key-level decision
// walks MechopsRoles; the row-level decision walks the same map. Neither reads
// the platform role.
func (s *Service) Scope(ctx context.Context) (biz.Scope, error) {
	t, ok := tenantctx.From(ctx)
	if !ok {
		return biz.Scope{}, errs.ErrUnauthorized
	}
	sc := biz.Scope{UserID: t.UserID, UserName: t.Email, Role: t.Role, IsSuperuser: t.IsSuperuser}
	sc.RBACMode = string(mechopsperm.CurrentMode())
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
	// Per-centre mechops roles, one round trip (design R-5: /permissions/me asks
	// 44 times, and none of those may hit casbin).
	roles, err := s.iam.MechopsRolesOf(ctx, t.UserID)
	if err != nil {
		// Fail closed: falling back to "no roles" would send the request down the
		// single-value path, which is more permissive than what was configured.
		return sc, fmt.Errorf("mechops: resolve mechops roles: %w", err)
	}
	if len(roles) > 0 {
		sc.MechopsRoles = make(map[string]string, len(roles))
		for centre, role := range roles {
			if centre == "" || role == "" {
				continue
			}
			// The key spelling MUST equal the Domains spelling, because three
			// downstream judgements depend on it:
			//   fieldDoms()    — intersects MechopsRoles with Domains
			//   RoleIn(dom)    — looks a centre up directly
			//   IsFieldScope() — derives from all(fieldDoms())
			// A mismatch there does not fail loud: it silently turns F's row-level
			// isolation into "sees the whole centre" and makes every write gate
			// inert. So the prefix step below is IDEMPOTENT on purpose.
			//
			// Why two spellings have to be accepted: the port contract
			// (biz/mechops/ports.go, IAMDomainPort.MechopsRolesOf) already states
			// that keys come back in the "dom:<orgID>" form — the production
			// adapter (cmd/ongrid/bootstrap_mechops.go) does exactly that. But
			// Scopes are also assembled by hand (tests, fixtures, any future
			// in-process caller), and those naturally key by the bare centre id.
			// Accepting both is what lets the same downstream code serve both
			// without a second normalisation step somewhere else.
			//
			// Do NOT collapse this to "dom:"+centre: that is exactly the bug that
			// produced "dom:dom:7", which intersected with nothing.
			key := centre
			if !strings.HasPrefix(key, "dom:") {
				key = "dom:" + key
			}
			sc.MechopsRoles[key] = role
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

// ---------------------------------------------------------------------------
// T-21 标注评测集导出（FR-305 验收 4）
// ---------------------------------------------------------------------------

// LabelDatasetVersion 是评测集格式版本。
//
// **列集合变更必须改这个值**：T-46 的消费脚本按它校验列，否则一份多了/少了
// 一列的文件会被当成同格式读进来，指标静默错位。
const LabelDatasetVersion = "mechops-eval-v1"

// LabelExportHeader 是评测集的 26 列。
//
// 顺序即 CSV 列序，dataset_version 固定第一列。三列金标（is_true /
// root_cause_confirmed / rework）用封闭枚举字符串而不是 0/1/2：T-46 的
// Pydantic/pandas 脚本拿到 `false` 能直接当标签用；拿到 0 还得先猜"0 是
// false 还是 unknown"、再猜"2 是什么"。
//
// 含 PII 检查：labeled_by 是**内部 user id**，没有姓名/邮箱 —— 导出不含 PII。
var LabelExportHeader = []string{
	"dataset_version", "label_id", "incident_id",
	"is_true", "root_cause_confirmed", "rework", "note",
	"labeled_by", "labeled_at",
	"scope_type", "rule_key", "rule_name", "severity", "level_code",
	"fa_id", "fa_code", "fault_family",
	"section_code", "dom", "primary_resource_id", "resource_code",
	"first_fired_at", "resolved_at", "event_count", "title", "labels_json",
}

// LabelExportCSV renders the evaluation dataset rows.
//
// 四条单元格规则（每一条都有下游后果）：
//   - 空 `fa_id` / 空 `fa_code` 留**空单元格**，样本**保留**：剔除会让评测集
//     系统性偏向已建模设备，而归因率低的设备恰恰是噪声最多的。
//   - 空 `fault_family`（空串）留空，与 `other` **不合并**：空串 = 未归类
//     （存量行），other = 已判定为其他。合并就是"把不知道当成它们一样"。
//   - 空 `note` 留空，**不写 "NULL" 字面量**：写它会让 pandas 读成字符串、
//     让 isna() 失效。
//   - 时间一律 RFC3339（带时区），未恢复的 `resolved_at` 留空。
func (s *Service) LabelExportCSV(ctx context.Context, sc biz.Scope, q biz.LabelExportQuery) ([][]string, error) {
	rows, err := s.domain.ExportLabels(ctx, sc, q)
	if err != nil {
		return nil, err
	}
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, []string{
			LabelDatasetVersion,
			strconv.FormatUint(r.LabelID, 10),
			strconv.FormatUint(r.IncidentID, 10),
			r.IsTrue,
			r.RootCauseConfirmed,
			r.Rework,
			r.Note,
			strconv.FormatUint(r.LabeledBy, 10),
			r.LabeledAt.Format(time.RFC3339),
			r.ScopeType,
			r.RuleKey,
			r.RuleName,
			r.Severity,
			r.LevelCode,
			formatOptionalID(r.FaID),
			r.FaCode,
			r.FaultFamily,
			r.SectionCode,
			r.Dom,
			formatOptionalID(r.PrimaryResourceID),
			r.ResourceCode,
			r.FirstFiredAt.Format(time.RFC3339),
			formatOptionalTime(r.ResolvedAt),
			strconv.FormatUint(r.EventCount, 10),
			r.Title,
			r.LabelsJSON,
		})
	}
	return out, nil
}

// formatOptionalID 把 0 渲染成空单元格（0 不是任何合法主键）。
func formatOptionalID(v uint64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatUint(v, 10)
}

// formatOptionalTime 把 nil 渲染成空单元格。
func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}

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
