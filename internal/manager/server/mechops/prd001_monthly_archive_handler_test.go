package mechops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	auditbiz "github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// FR-703 / FR-905 的 HTTP 层验收：handler 的 JSON 契约与错误码。
//
// 路由行由报告给出、由主任务插入 routes.go；这里用同一个 h.r + 同一组权限键
// 手工注册，证明「handler 本身 + 守卫键」的行为（不是测 routes.go 是否已改）。
// ---------------------------------------------------------------------------

type routeMonthlyFA struct {
	biz.FaRepo
	fa      *mechops.FunctionalAsset
	history map[uint64][]*mechops.FaStateHistory

	row *mechops.SAMonthlyClosing
}

func (f *routeMonthlyFA) ListFAs(_ context.Context, _ biz.FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	return []*mechops.FunctionalAsset{f.fa}, 1, nil
}

func (f *routeMonthlyFA) GetSAMonthlyClosing(_ context.Context, month, scopeKey string) (*mechops.SAMonthlyClosing, error) {
	if f.row != nil && f.row.Month == month && f.row.ScopeKey == scopeKey {
		cp := *f.row
		return &cp, nil
	}
	return nil, fmt.Errorf("%w: sa monthly closing", errs.ErrNotFound)
}

func (f *routeMonthlyFA) CreateSAMonthlyClosing(_ context.Context, c *mechops.SAMonthlyClosing) error {
	if f.row != nil && f.row.Month == c.Month && f.row.ScopeKey == c.ScopeKey {
		return fmt.Errorf("%w: duplicate", errs.ErrConflict)
	}
	cp := *c
	cp.ID = 1
	f.row = &cp
	return nil
}

type routeMonthlyHistory struct {
	biz.FAStateHistoryRepo
	rows []*mechops.FaStateHistory
}

func (h *routeMonthlyHistory) ListFAStateHistoryWindow(_ context.Context, faID uint64, from, to time.Time) ([]*mechops.FaStateHistory, error) {
	var out []*mechops.FaStateHistory
	for _, r := range h.rows {
		if r.FunctionalAssetID == faID && !r.OccurredAt.Before(from) && !r.OccurredAt.After(to) {
			out = append(out, r)
		}
	}
	return out, nil
}

type routeArchiveRetention struct {
	rows []*mechops.ArchiveRow
}

func (r *routeArchiveRetention) PruneFAStateHistory(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (r *routeArchiveRetention) PruneAlertLabels(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (r *routeArchiveRetention) CountFAStateHistoryBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (r *routeArchiveRetention) CountAlertLabelsBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (r *routeArchiveRetention) CountStatusHistoryBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (r *routeArchiveRetention) ListArchiveRows(_ context.Context, q biz.ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	if q.SourceTable != "" && !mechops.IsArchiveSourceTable(q.SourceTable) {
		return nil, 0, fmt.Errorf("%w: bad table", errs.ErrInvalid)
	}
	var out []*mechops.ArchiveRow
	for _, row := range r.rows {
		if q.SourceTable != "" && row.SourceTable != q.SourceTable {
			continue
		}
		if q.From != nil && row.ArchivedAt.Before(*q.From) {
			continue
		}
		if q.To != nil && row.ArchivedAt.After(*q.To) {
			continue
		}
		out = append(out, row)
	}
	return out, int64(len(out)), nil
}
func (r *routeArchiveRetention) CountArchiveRows(_ context.Context, q biz.ArchiveQuery) (int64, error) {
	rows, total, err := r.ListArchiveRows(context.Background(), q)
	_ = rows
	return total, err
}

func newPrd001HandlerRouter(t *testing.T, domain *biz.Service, role string) chi.Router {
	t.Helper()
	h := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	r := chi.NewRouter()
	r.Use(auditmw.AuditMiddleware(auditbiz.New(&auditRowRecorder{}, nil)))
	r.Use(withLabelRole(role))
	// 这两组路由行的路径 / 权限键与报告给出的一致（等主任务插进 routes.go）。
	h.r(r, "POST", "/fa/availability/monthly-close", "mechops:fa:list", h.faMonthlyClose)
	h.r(r, "GET", "/fa/availability/monthly-closing", "mechops:fa:list", h.faMonthlyClosing)
	h.r(r, "GET", "/retention/archive", "mechops:settings:write", h.listRetentionArchive)
	return r
}

func prd001Do(t *testing.T, r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestMonthlyCloseHandlersContract(t *testing.T) {
	from := time.Date(2025, 11, 1, 0, 0, 0, 0, time.Local)
	fa := &mechops.FunctionalAsset{
		ID: 7, FaCode: "FA-TUNNEL-01", FaType: "tunnel", Pattern: "group",
		SiteCode: "HF-K12", SectionCode: "G3", Dom: "dom:1", State: mechops.FaStateNormal,
	}
	repo := &routeMonthlyFA{
		fa: fa,
		history: map[uint64][]*mechops.FaStateHistory{
			7: {{ID: 1, FunctionalAssetID: 7, ToState: mechops.FaStateNormal, OccurredAt: from}},
		},
	}
	domain := biz.New(biz.Options{
		FA: repo,
		FAStateHistory: &routeMonthlyHistory{rows: []*mechops.FaStateHistory{
			{ID: 1, FunctionalAssetID: 7, ToState: mechops.FaStateNormal, OccurredAt: from},
		}},
	})
	r := newPrd001HandlerRouter(t, domain, "admin")

	// 1) POST /fa/availability/monthly-close → 200，already_closed=false。
	rec := prd001Do(t, r, http.MethodPost, "/v1/mechops/fa/availability/monthly-close", `{"month":"2025-11"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("monthly-close = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var view biz.SAMonthlyClosingView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode view: %v (body=%s)", err, rec.Body.String())
	}
	if view.Month != "2025-11" || view.ScopeKey != "all" || view.AlreadyClosed {
		t.Fatalf("view = month %q scope %q already %v", view.Month, view.ScopeKey, view.AlreadyClosed)
	}
	if view.Report.Total != 1 || len(view.Report.Ranking) != 1 || view.Report.Ranking[0].FAID != 7 {
		t.Fatalf("report = %+v, want 1 item with ranking [7]", view.Report)
	}
	if view.ClosedBy == "" || view.ClosedAt.IsZero() {
		t.Fatalf("closed_by/at = %q/%v, want non-empty", view.ClosedBy, view.ClosedAt)
	}

	// 2) 幂等：第二次 POST already_closed=true。
	rec2 := prd001Do(t, r, http.MethodPost, "/v1/mechops/fa/availability/monthly-close", `{"month":"2025-11"}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second monthly-close = %d body=%s", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"already_closed":true`) {
		t.Fatalf("second close body missing already_closed=true: %s", rec2.Body.String())
	}

	// 3) GET /fa/availability/monthly-closing?month=2025-11 → 200；未关账月 → 404。
	recGet := prd001Do(t, r, http.MethodGet, "/v1/mechops/fa/availability/monthly-closing?month=2025-11", "")
	if recGet.Code != http.StatusOK {
		t.Fatalf("monthly-closing = %d body=%s, want 200", recGet.Code, recGet.Body.String())
	}
	recMissing := prd001Do(t, r, http.MethodGet, "/v1/mechops/fa/availability/monthly-closing?month=2025-12", "")
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("missing monthly-closing = %d body=%s, want 404", recMissing.Code, recMissing.Body.String())
	}

	// 4) 非法月份 → 400。
	recBad := prd001Do(t, r, http.MethodPost, "/v1/mechops/fa/availability/monthly-close", `{"month":"2025-13"}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid month = %d body=%s, want 400", recBad.Code, recBad.Body.String())
	}
	recBadGet := prd001Do(t, r, http.MethodGet, "/v1/mechops/fa/availability/monthly-closing?month=bad", "")
	if recBadGet.Code != http.StatusBadRequest {
		t.Fatalf("invalid get month = %d body=%s, want 400", recBadGet.Code, recBadGet.Body.String())
	}
}

func TestRetentionArchiveHandlerContractAndGuard(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.Local)
	domain := biz.New(biz.Options{Retention: &routeArchiveRetention{rows: []*mechops.ArchiveRow{
		{ID: 5, SourceTable: mechops.ArchiveSourceFAStateHistory, SourceID: 33,
			Payload: `{"id":33,"to_state":"normal"}`, ArchivedAt: at},
	}}})

	// 管理员：200 + {items,total,page,page_size}，payload 是 JSON 对象。
	r := newPrd001HandlerRouter(t, domain, "admin")
	rec := prd001Do(t, r, http.MethodGet, "/v1/mechops/retention/archive?table=mechops_fa_state_history&page=1&page_size=20", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /retention/archive = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var page struct {
		Items []struct {
			ID          uint64          `json:"id"`
			SourceTable string          `json:"source_table"`
			SourceID    uint64          `json:"source_id"`
			Payload     json.RawMessage `json:"payload"`
			ArchivedAt  time.Time       `json:"archived_at"`
		} `json:"items"`
		Total    int64 `json:"total"`
		Page     int   `json:"page"`
		PageSize int   `json:"page_size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode archive page: %v (body=%s)", err, rec.Body.String())
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Page != 1 || page.PageSize != 20 {
		t.Fatalf("archive page = total %d items %d page %d size %d, want 1/1/1/20",
			page.Total, len(page.Items), page.Page, page.PageSize)
	}
	if page.Items[0].SourceTable != mechops.ArchiveSourceFAStateHistory || page.Items[0].SourceID != 33 {
		t.Fatalf("archive item = %+v", page.Items[0])
	}
	var payload map[string]any
	if err := json.Unmarshal(page.Items[0].Payload, &payload); err != nil {
		t.Fatalf("payload not object: %s (%v)", page.Items[0].Payload, err)
	}
	if payload["id"] != float64(33) || payload["to_state"] != "normal" {
		t.Fatalf("payload = %v, want original row fields", payload)
	}

	// 非法 table → 400。
	recBad := prd001Do(t, r, http.MethodGet, "/v1/mechops/retention/archive?table=mechops_resources", "")
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid table = %d body=%s, want 400", recBad.Code, recBad.Body.String())
	}
	// 非法时间格式 → 400。
	recBadTime := prd001Do(t, r, http.MethodGet, "/v1/mechops/retention/archive?from=not-a-time", "")
	if recBadTime.Code != http.StatusBadRequest {
		t.Fatalf("invalid time = %d body=%s, want 400", recBadTime.Code, recBadTime.Body.String())
	}

	// 普通账号：守卫键 mechops:settings:write → 403。
	rUser := newPrd001HandlerRouter(t, domain, "user")
	recForbidden := prd001Do(t, rUser, http.MethodGet, "/v1/mechops/retention/archive", "")
	if recForbidden.Code != http.StatusForbidden {
		t.Fatalf("non-admin archive = %d body=%s, want 403", recForbidden.Code, recForbidden.Body.String())
	}
}
