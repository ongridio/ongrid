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
	//
	// H5 现场令牌（role=mechops_field）也必须解析 MechopsRoles：键级守卫在
	// enforce 档只认这张表，清空它会让所有带键的 H5 路由 403（DenyRoleUnresolved）。
	// 「H5 是纯现场会话」的判定放在 Scope.IsFieldScope()（见 field_scope.go）。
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
			r.ResourceCode, r.Name, r.ResourceType, r.Subtype, r.Status, r.LifecycleState,
			r.SiteCode, r.SectionCode, r.Dom, r.IP, r.Port, r.Protocol, r.Vendor, r.Model,
			r.SerialNo, r.OwnerTeam, r.StakeNumber, r.MaintenanceVendor, r.Manufacturer,
			r.InstallDate, r.WarrantyUntil, r.LabelsJSON, r.PropsJSON, r.CreatedAt, r.LastSeenAt,
			// FR-108 省标列：追加在末尾，既有 25 列的名字与位置都不动。
			r.LegacyCode, r.EquipNameCode, r.EquipPositionCode, r.EquipPosition,
			r.StdStatus, r.CodeState,
		})
	}
	return out, nil
}

// ResourceExportHeader is the 25-column header of /resources/export.
//
// It is the same vocabulary as the import template (web IMPORT_COLUMNS plus the
// read-only section/dom/created_at/last_seen_at columns): a ledger CSV can be
// edited and imported back without hand-mapping site_id or dropping warranty /
// lifecycle fields. Keep this list and the frontend IMPORT_COLUMNS in sync.
//
// FR-108 追加 6 列（31 列）：legacy_code / equip_name_code / equip_position_code
// / equip_position / std_status（派生）/ code_state。**追加在末尾**是契约：
// 既有 25 列的名字与位置一个都没动，老脚本按列名或按序号读前 25 列都还对。
var ResourceExportHeader = []string{
	"resource_code", "name", "resource_type", "subtype", "status", "lifecycle_state",
	"site_code", "section_code", "dom", "ip", "port", "protocol", "vendor", "model",
	"serial_no", "owner_team", "stake_number", "maintenance_vendor", "manufacturer",
	"install_date", "warranty_until", "labels_json", "props_json", "created_at", "last_seen_at",
	"legacy_code", "equip_name_code", "equip_position_code", "equip_position",
	"std_status", "code_state",
}

// CodeQueryExportHeader is the 13-column header of /code-query/export (FR-109).
//
// 与 biz.CodeQueryRow 的字段一一对应（顺序即 JSON 字段顺序），列名用 snake_case
// 与其它导出（resources / audit / availability）一致。
var CodeQueryExportHeader = []string{
	"code", "format_ok", "exists", "legacy_matched", "resource_id", "name",
	"type_code", "dom", "lifecycle_state", "code_state", "site_name", "std_status", "legacy_code",
}

// CodeQueryExportCSV renders /code-query/export's rows.
//
// 第二个返回值是**条数**：导出留痕（FR-109 验收原文「导出留痕」）的审计要记
// 导出了多少行 —— 只写"谁导了"而不写"导走多少"，等于没记录影响面。
func (s *Service) CodeQueryExportCSV(ctx context.Context, sc biz.Scope, in biz.CodeQueryInput) ([][]string, int, error) {
	rows, err := s.domain.ExportCodes(ctx, sc, in)
	if err != nil {
		return nil, 0, err
	}
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		id := ""
		if r.ResourceID != 0 {
			id = strconv.FormatUint(r.ResourceID, 10)
		}
		out = append(out, []string{
			r.Code, strconv.FormatBool(r.FormatOK), strconv.FormatBool(r.Exists),
			strconv.FormatBool(r.LegacyMatched), id, r.Name, r.TypeCode, r.Dom,
			r.LifecycleState, r.CodeState, r.SiteName, r.StdStatus, r.LegacyCode,
		})
	}
	return out, len(rows), nil
}

// AuditExportHeader is the 9-column header of /audit/export.
var AuditExportHeader = []string{
	"id", "occurred_at", "user_email", "action", "resource_type", "resource_id", "status", "dom", "trace",
}

// AuditExportCSV renders the fixed /audit/export column list.
//
// 第二个返回值是匹配筛选条件的总行数（不受本页 200 条上限影响）：导出是
// 分页的（page/page_size），调用方需要知道"这份 CSV 是不是全量"——否则
// total=958 时默认导出静默只覆盖 200 行，取证会被误读成全部（DT-C2-09）。
func (s *Service) AuditExportCSV(ctx context.Context, sc biz.Scope, q biz.AuditQuery) ([][]string, int64, error) {
	rows, total, err := s.domain.AuditList(ctx, sc, q)
	if err != nil {
		return nil, 0, err
	}
	out := make([][]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, []string{
			strconv.FormatUint(r.ID, 10), r.OccurredAt.Format(time.RFC3339), r.UserEmail,
			r.Action, r.ResourceType, r.ResourceID, r.Status, r.Dom, r.Trace,
		})
	}
	return out, total, nil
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

// ---------------------------------------------------------------------------
// T-49 绩效五维导出（FR-704 验收「导出留痕」）
// ---------------------------------------------------------------------------

// PerformanceExportHeader 是绩效导出的固定表头。
//
// 列序：标识 3 列 + **14 个可加基数** + 5 个派生指标。三条理由：
//
//  1. **可加列全出、一个不少**：一份 CSV 如果不带基数，收件人就没法复算比率，
//     而"可复算"是本域对外的唯一承诺（同 T-30 的成本快照）。
//  2. **`bucket` 这一列不能省**：`bucket_label` 是中文展示名，哨兵桶的
//     label（未登记供应商）与真实桶的 label（桶值本身）不在一个词表里 ——
//     没有原始桶键，这份 CSV 没法与接口响应 join 回去。
//  3. **比率的空值留空单元格，不写 0**：0 会被读成"0%"，而真相是没有样本
//     （同 LabelExportCSV 的四条单元格规则）。
var PerformanceExportHeader = []string{
	"dim", "bucket", "bucket_label",
	"received", "cancelled", "resolved", "sla_judgeable", "sla_met",
	"labeled", "rework_yes", "repair_minutes_sum", "avail_up_cnt", "avail_total_cnt",
	"cost_complete_n", "cost_complete_cent", "cost_closed_n", "cost_known_cent",
	"timeliness_rate_bp", "repair_rate_bp", "rework_rate_bp",
	"avg_handle_minutes", "availability_rate_bp",
}

// PerformanceExportCSV 渲染绩效导出行（一个桶一行）。
//
// 只做渲染：取数与口径全在 biz（ExportPerformance → AssemblePerformance），
// 所以这份 CSV 与 `GET /performance` 是同一份数 —— 导出不带"第二套算法"。
func (s *Service) PerformanceExportCSV(ctx context.Context, sc biz.Scope, q biz.PerformanceQuery) (biz.PerformanceExport, [][]string, error) {
	exp, err := s.domain.ExportPerformance(ctx, sc, q)
	if err != nil {
		return biz.PerformanceExport{}, nil, err
	}
	out := make([][]string, 0, len(exp.Rows))
	for _, r := range exp.Rows {
		a := r.Additive
		out = append(out, []string{
			r.Dim, r.Bucket, r.Label,
			strconv.Itoa(a.Received),
			strconv.Itoa(a.Cancelled),
			strconv.Itoa(a.Resolved),
			strconv.Itoa(a.SLAJudgeable),
			strconv.Itoa(a.SLAMet),
			strconv.Itoa(a.Labeled),
			strconv.Itoa(a.ReworkYes),
			strconv.FormatInt(a.RepairMinutesSum, 10),
			strconv.FormatInt(a.AvailUpCnt, 10),
			strconv.FormatInt(a.AvailTotalCnt, 10),
			strconv.Itoa(a.CostCompleteN),
			strconv.FormatInt(a.CostCompleteCent, 10),
			strconv.Itoa(a.CostClosedN),
			strconv.FormatInt(a.CostKnownCent, 10),
			formatRateBp(r.Metrics.Timeliness.RateBp),
			formatRateBp(r.Metrics.Repair.RateBp),
			formatRateBp(r.Metrics.Rework.RateBp),
			formatOptionalInt64(r.Metrics.Handle.Minutes),
			formatRateBp(r.Metrics.Availability.RateBp),
		})
	}
	return exp, out, nil
}

// formatRateBp 把万分比渲染成整数，**nil → 空单元格**（不是 0）。
func formatRateBp(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// formatOptionalInt64 把 nil 渲染成空单元格（同 formatOptionalTime）。
func formatOptionalInt64(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}
