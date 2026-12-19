package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	bizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	auditbiz "github.com/ongridio/ongrid/internal/manager/biz/audit"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	auditstore "github.com/ongridio/ongrid/internal/manager/data/audit/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	alertserver "github.com/ongridio/ongrid/internal/manager/server/alert"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	alertsvc "github.com/ongridio/ongrid/internal/manager/service/alert"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// callerSelector is the header the harness uses to pick the request identity.
// It mirrors what the real auth middleware does from JWT claims, minus the
// signing: tenantctx is already the contract the service layer reads.
const callerSelector = "X-Test-Caller"

// caller describes one scripted identity. SRS 8.1 #54 needs six of them
// (A / D / S / V / admin / superuser) to prove the refusal is role-blind.
type caller struct {
	// Name is the callerSelector header value.
	Name string
	// Tenant is what the auth middleware would have attached. Zero value
	// means "unauthenticated" (no tenantctx entry at all).
	Tenant *tenantctx.Tenant
}

// callers are the identities used by the acceptance suite.
var (
	// unauthenticated has no tenant in context → 401 mechops.unauthenticated.
	unauthenticated = caller{Name: "anonymous"}
	// super is a system admin → all domains.
	super = caller{Name: "super", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserAdminA, Email: "admin@example.test", Role: "admin", IsSuperuser: true,
	}}
	// orgAdmin is an in-org administrator (not the system superuser).
	orgAdmin = caller{Name: "org-admin", Tenant: &tenantctx.Tenant{
		UserID: 2101, Email: "org-admin@example.test", Role: "admin",
	}}
	// sectionA is a single-section operator bound to dom A only.
	sectionA = caller{Name: "section-a", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserSectionA, Email: "section-a@example.test", Role: "user",
	}}
	// sectionB is the foreign-domain single-section operator.
	sectionB = caller{Name: "section-b", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserSectionB, Email: "section-b@example.test", Role: "user",
	}}
	// viewer has no mechops dom and the read-only legacy role.
	viewer = caller{Name: "viewer", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserViewer, Email: "viewer@example.test", Role: "viewer",
	}}
	// sectionAdmin is the S 路段管理员 (mechops_section) bound to dom A only.
	// It carries the namespaced role so the caller-side bridge resolves the
	// S column of HLD 11.2.1 instead of the legacy "user" → operator mapping.
	sectionAdmin = caller{Name: "section-admin", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserSectionA, Email: "section-admin@example.test", Role: "mechops_section",
	}}
	// dispatcher is the D 组调度 operator, bound to dom A.
	dispatcher = caller{Name: "dispatcher", Tenant: &tenantctx.Tenant{
		UserID: fixtures.UserDispatcher, Email: "dispatcher@example.test", Role: "user",
	}}
)

// harness is the real server → service → biz → store stack over SQLite.
// Nothing is mocked except IAM (scripted dom set), the Edge side, the metric
// reader and the notification port.
type harness struct {
	TB     testing.TB
	DB     *gorm.DB
	DS     *fixtures.Dataset
	IAM    *fixtures.FakeIAM
	Domain *bizmechops.Service
	Svc    *mechopssvc.Service
	Server *httptest.Server
	Audit  *auditbiz.Usecase

	Metrics    *fakeMetricPort
	Notify     *fakeNotifyPort
	EdgeConfig *fakeEdgeConfigPort
	Skills     *fakeSkillPort
	Edges      *fakeEdgeDevicePort
}

// newHarness builds the stack with the default fixture set.
func newHarness(tb testing.TB) *harness { return newHarnessWith(tb, fixtures.DefaultOptions()) }

// newHarnessWith builds the stack with explicit fixture options.
func newHarnessWith(tb testing.TB, opts fixtures.Options) *harness {
	tb.Helper()
	return newHarnessWithConfig(tb, opts, bizmechops.Config{Enabled: true, SeedCatalogs: true})
}

// newHarnessWithConfig builds the stack with explicit fixture options AND an
// explicit domain config, so the state-machine assertions can pin
// offline_timeout / degraded_failures / state_debounce (#12 / #13).
func newHarnessWithConfig(tb testing.TB, opts fixtures.Options, cfg bizmechops.Config) *harness {
	tb.Helper()

	db, ds := fixtures.SeededDBWith(tb, opts)
	iam := fixtures.NewFakeIAM()
	repo := mechopsdata.New(db)
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	metrics := newFakeMetricPort()
	notify := &fakeNotifyPort{}
	edgeCfg := &fakeEdgeConfigPort{}
	skills := &fakeSkillPort{}
	// S-9 gate: the fixture edge is host-bound by default so dispatch works;
	// a dedicated test flips it off to assert the 409 (#70).
	edges := newFakeEdgeDevicePort(fixtures.DefaultOptions().EdgeID)

	domain := bizmechops.New(bizmechops.Options{
		Config:    cfg,
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		// S0: FR-101 契约（采集准入门禁）与 FR-104 功能体也走同一个 store.Repo。
		// 不接的话 /fa/* 与契约门禁在验收栈里是"未装配"，断言会静默跳过。
		Contracts: repo,
		FA:        repo,
		// S0b / FR-107: the ledger sampling endpoints go through the same repo.
		Ledger:     repo,
		Audit:      repo,
		IAM:        iam,
		Metrics:    metrics,
		Notify:     notify,
		EdgeConfig: edgeCfg,
		Skills:     skills,
		Edges:      edges,
		// T-21：告警标注（mechops_alert_labels）。**必须装配**：关单门禁是
		// fail-closed 的，缺这个端口会让所有 resolved→closed 变成 501，验收栈
		// 里"关单"这条链就永远跑不到。生产上 bootstrap_mechops.go 用的是同
		// 一个 *store.Repo，这里保持同形。
		Labels: repo,
		Log:    log,
	})
	svc := mechopssvc.New(domain, iam)
	auditUC := auditbiz.New(auditstore.New(db), log)

	h := &harness{
		TB: tb, DB: db, DS: ds, IAM: iam, Domain: domain, Svc: svc,
		Audit: auditUC, Metrics: metrics, Notify: notify, EdgeConfig: edgeCfg,
		Skills: skills, Edges: edges,
	}

	router := chi.NewRouter()
	// Production chain order (cmd/ongrid/http.go): the audit middleware is the
	// OUTERMOST layer so the audit slot exists before auth / authz run, and so
	// a short-circuit 403 still lands in audit_logs.
	router.Use(auditmw.AuditMiddleware(auditUC))
	router.Use(h.identityMiddleware)
	// /readyz is mounted here too: SRS #49 uses "the first 200 from /readyz" as
	// the restart-timing origin.
	router.Get("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ready"))
	})
	mechopsserver.New(svc).Register(router)

	h.Server = httptest.NewServer(router)
	tb.Cleanup(h.Server.Close)
	return h
}

// newDomainOnSameDB builds a FRESH domain service over the harness database.
// It is the in-process equivalent of "restart the Manager, keep the DB": every
// piece of in-memory state (evaluator bookkeeping, caches) is gone, and the
// worker must rebuild from the tables.
func (h *harness) newDomainOnSameDB(cfg bizmechops.Config) *bizmechops.Service {
	h.TB.Helper()
	repo := mechopsdata.New(h.DB)
	return bizmechops.New(bizmechops.Options{
		Config:    cfg,
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		// S0: the restarted domain must carry the same FR-101 / FR-104 ports as
		// the first one. Without them a "restart then re-check the gate" case
		// would pass for the wrong reason (the gate would be unwired, and the
		// gate is now fail-closed).
		Contracts: repo,
		FA:        repo,
		// S0b / FR-107: the ledger sampling endpoints go through the same repo.
		Ledger:     repo,
		Audit:      repo,
		IAM:        h.IAM,
		Metrics:    h.Metrics,
		Notify:     h.Notify,
		EdgeConfig: h.EdgeConfig,
		Skills:     h.Skills,
		Edges:      h.Edges,
		// T-21：restart 之后同样要带标注端口，否则关单在重启后的 domain 上会
		// 变成 501（与 S0 的"restart 必须带同样的 port"同一条纪律）。
		Labels: repo,
		Log:    slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
	})
}

// identityMiddleware injects the tenant the auth middleware would have set.
//
// It mirrors internal/pkg/auth: the claims are written into the context AND
// into the mutable slot that AuditMiddleware installed, because the audit
// middleware sits OUTSIDE auth and can only see the slot (tenantctx.From
// prefers a populated slot over the plain value).
func (h *harness) identityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t, ok := tenantFor(r.Header.Get(callerSelector)); ok {
			tenantctx.SetOnSlot(r.Context(), t)
			r = r.WithContext(tenantctx.With(r.Context(), t))
		}
		next.ServeHTTP(w, r)
	})
}

// tenantFor returns the scripted tenant of a caller name.
func tenantFor(name string) (tenantctx.Tenant, bool) {
	switch name {
	case super.Name:
		return *super.Tenant, true
	case orgAdmin.Name:
		return *orgAdmin.Tenant, true
	case sectionA.Name:
		return *sectionA.Tenant, true
	case sectionB.Name:
		return *sectionB.Tenant, true
	case viewer.Name:
		return *viewer.Tenant, true
	case sectionAdmin.Name:
		return *sectionAdmin.Tenant, true
	case dispatcher.Name:
		return *dispatcher.Tenant, true
	default:
		return tenantctx.Tenant{}, false
	}
}

// response is one HTTP round trip.
type response struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON decodes the body into dst.
func (r response) JSON(tb testing.TB, dst any) {
	tb.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		tb.Fatalf("decode response %q: %v", string(r.Body), err)
	}
}

// do issues one request as the given caller.
func (h *harness) do(method, path string, body any, as caller) response {
	h.TB.Helper()
	return h.doRaw(method, path, marshalBody(h.TB, body), as, nil)
}

// doRaw issues one request with a pre-encoded body.
func (h *harness) doRaw(method, path string, body []byte, as caller, mutate func(*http.Request)) response {
	h.TB.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, reader)
	if err != nil {
		h.TB.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if as.Name != "" {
		req.Header.Set(callerSelector, as.Name)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := h.Server.Client().Do(req)
	if err != nil {
		h.TB.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.TB.Fatalf("read body: %v", err)
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: raw}
}

func marshalBody(tb testing.TB, body any) []byte {
	tb.Helper()
	if body == nil {
		return nil
	}
	if raw, ok := body.([]byte); ok {
		return raw
	}
	b, err := json.Marshal(body)
	if err != nil {
		tb.Fatalf("marshal body: %v", err)
	}
	return b
}

// putAlertLabel writes one incident's annotation through the real endpoint.
//
// T-21 之后 resolved→closed 要求先标注（PRD 5.4「工单关闭时强制回答三问」），
// 所以任何走到 closed 的验收用例都必须先过这一步。放在 harness 里而不是每个
// 用例抄一遍：口径统一（三问都答、合法枚举），免得某个用例用空串写出一个
// "看起来标了但实际没标"的谎。
func (h *harness) putAlertLabel(incidentID uint64, as caller) {
	h.TB.Helper()
	resp := h.do(http.MethodPost, "/v1/mechops/alerts/"+uitoa(incidentID)+"/label",
		map[string]any{
			"is_true":              "true",
			"root_cause_confirmed": "confirmed",
			"rework":               "no",
			"note":                 "验收夹具",
		}, as)
	if resp.Status != http.StatusOK {
		h.TB.Fatalf("put alert label on incident %d: status = %d (body %.300s)",
			incidentID, resp.Status, resp.Body)
	}
}

// ---------------------------------------------------------------------------
// audit_logs assertions (S-18 / #4 / #31 / #32 / #54)
// ---------------------------------------------------------------------------

// auditRows returns the audit rows of one status, oldest first.
func (h *harness) auditRows(status string) []auditmodel.Log {
	h.TB.Helper()
	var rows []auditmodel.Log
	q := h.DB.Order("id asc")
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if err := q.Find(&rows).Error; err != nil {
		h.TB.Fatalf("query audit_logs: %v", err)
	}
	return rows
}

// auditCount counts audit rows by status ("" = all).
func (h *harness) auditCount(status string) int64 {
	h.TB.Helper()
	var n int64
	q := h.DB.Model(&auditmodel.Log{})
	if status != "" {
		q = q.Where("status = ?", status)
	}
	if err := q.Count(&n).Error; err != nil {
		h.TB.Fatalf("count audit_logs: %v", err)
	}
	return n
}

// deniedCount is the S-18 counter: audit_logs rows with Status=denied.
func (h *harness) deniedCount() int64 { return h.auditCount(auditmodel.StatusDenied) }

// ---------------------------------------------------------------------------
// alert-domain harness (VP-8 / S-10 → #54)
// ---------------------------------------------------------------------------

// alertHarness mounts the EXISTING /v1/alerts/incidents/{id}/{ack,resolve,silence} endpoints on the same SQLite database, behind the same audit middleware
// chain, so the cross-domain refusal can be asserted down to the row.
type alertHarness struct {
	*harness
	UC     *bizalert.Usecase
	Server *httptest.Server
}

// newAlertHarness builds the alert server on top of an existing mechops
// harness (same DB, same fixtures, same audit wiring).
func (h *harness) newAlertHarness() *alertHarness {
	h.TB.Helper()
	repo := alertstore.NewBizRepo(h.DB)
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	uc := bizalert.NewUsecase(repo, log)
	svc := alertsvc.New(uc, repo, nil, log)

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(h.Audit))
	router.Use(h.identityMiddleware)
	alertserver.NewHandler(svc, svc, nil).Register(router)

	srv := httptest.NewServer(router)
	h.TB.Cleanup(srv.Close)
	return &alertHarness{harness: h, UC: uc, Server: srv}
}

// do issues one request against the alert server.
func (a *alertHarness) do(method, path string, body any, as caller) response {
	a.TB.Helper()
	raw := marshalBody(a.TB, body)
	var reader io.Reader
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, a.Server.URL+path, reader)
	if err != nil {
		a.TB.Fatalf("new request: %v", err)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if as.Name != "" {
		req.Header.Set(callerSelector, as.Name)
	}
	resp, err := a.Server.Client().Do(req)
	if err != nil {
		a.TB.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		a.TB.Fatalf("read body: %v", err)
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: buf}
}

// ---------------------------------------------------------------------------
// fake cross-domain ports
// ---------------------------------------------------------------------------

// fakeMetricPort is the scripted MetricPort the evaluator queries in #22.
// It serves one series per "firing" resource id, and only for expressions
// containing matchExpr so unrelated seeded templates stay silent.
type fakeMetricPort struct {
	mu        sync.Mutex
	matchExpr string
	firing    map[uint64]string // resource id -> resource type
	err       error
	// errFor makes only matching expressions fail (#62: rule A's query errors
	// while rule B still queries fine). First matching key wins.
	errFor map[string]error
	// rangeMatch/rangePoints serve GET /status/metrics (#56).
	rangeMatch  string
	rangePoints []bizmechops.MetricPoint
	queries     int
}

func newFakeMetricPort() *fakeMetricPort {
	return &fakeMetricPort{firing: map[uint64]string{}}
}

// SetMatch narrows which expressions the port answers.
func (f *fakeMetricPort) SetMatch(expr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.matchExpr = expr
}

// SetFiring replaces the firing resource set.
func (f *fakeMetricPort) SetFiring(ids map[uint64]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.firing = map[uint64]string{}
	for k, v := range ids {
		f.firing[k] = v
	}
}

// SetExprError makes only expressions containing frag fail (#62).
func (f *fakeMetricPort) SetExprError(frag string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errFor == nil {
		f.errFor = map[string]error{}
	}
	if err == nil {
		delete(f.errFor, frag)
		return
	}
	f.errFor[frag] = err
}

// SetRangeSeries serves GET /status/metrics (#56).
func (f *fakeMetricPort) SetRangeSeries(match string, points []bizmechops.MetricPoint) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rangeMatch = match
	f.rangePoints = points
}

// SetError makes every query return err (invariant #18 negative path).
func (f *fakeMetricPort) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Queries returns how many times the evaluator queried the port.
func (f *fakeMetricPort) Queries() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries
}

func (f *fakeMetricPort) Query(_ context.Context, expr string) ([]bizmechops.MetricSeries, error) {
	return f.series(expr)
}

func (f *fakeMetricPort) QueryRange(_ context.Context, expr string, _, _ time.Time, _ time.Duration) ([]bizmechops.MetricSeries, error) {
	f.mu.Lock()
	match := f.rangeMatch
	points := f.rangePoints
	errFor := f.errFor
	errGlobal := f.err
	f.queries++
	f.mu.Unlock()

	if errGlobal != nil {
		return nil, errGlobal
	}
	for frag, err := range errFor {
		if strings.Contains(expr, frag) {
			return nil, err
		}
	}
	if match != "" && strings.Contains(expr, match) {
		return []bizmechops.MetricSeries{{Values: points}}, nil
	}
	return f.series(expr)
}

func (f *fakeMetricPort) series(expr string) ([]bizmechops.MetricSeries, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
	if f.err != nil {
		return nil, f.err
	}
	for frag, err := range f.errFor {
		if strings.Contains(expr, frag) {
			return nil, err
		}
	}
	if f.matchExpr != "" && !strings.Contains(expr, f.matchExpr) {
		return nil, nil
	}
	out := make([]bizmechops.MetricSeries, 0, len(f.firing))
	for id, typ := range f.firing {
		out = append(out, bizmechops.MetricSeries{
			Labels: map[string]string{
				"resource_id":   uitoa(id),
				"resource_type": typ,
			},
			Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 1}},
		})
	}
	return out, nil
}

// fakeNotifyPort counts deliveries instead of touching a channel.
type fakeNotifyPort struct {
	mu    sync.Mutex
	reqs  []bizmechops.NotifyRequest
	times []time.Time
	// delay simulates the fixed channel response time (SRS #47: FakeSlack /
	// FakeTelegram 固定响应时延 100ms).
	delay time.Duration
}

func (f *fakeNotifyPort) Notify(_ context.Context, req bizmechops.NotifyRequest) (bizmechops.NotifyResult, error) {
	f.mu.Lock()
	delay := f.delay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	f.times = append(f.times, time.Now())
	return bizmechops.NotifyResult{Sent: 1}, nil
}

// SetDelay sets the simulated channel latency.
func (f *fakeNotifyPort) SetDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
}

// Times returns the completion instant of every notification, in order.
func (f *fakeNotifyPort) Times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.times...)
}

// Count returns how many notifications were requested.
func (f *fakeNotifyPort) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

// ForIncident counts notifications of one incident.
func (f *fakeNotifyPort) ForIncident(id uint64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if r.IncidentID == id {
			n++
		}
	}
	return n
}

// fakeEdgeConfigPort records dispatches and can be scripted to fail.
type fakeEdgeConfigPort struct {
	mu         sync.Mutex
	err        error
	dispatched []dispatchRecord
	staged     []stagedRecord
}

type dispatchRecord struct {
	EdgeID     uint64
	Generation int64
	SpecJSON   string
}

// stagedRecord captures one write_mechops_secrets push (#9 / #11). The map is
// the sealed material exactly as the Edge would receive it.
type stagedRecord struct {
	EdgeID     uint64
	Generation int64
	Secrets    map[string]string
}

func (f *fakeEdgeConfigPort) Dispatch(_ context.Context, edgeID uint64, generation int64, specJSON string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.dispatched = append(f.dispatched, dispatchRecord{EdgeID: edgeID, Generation: generation, SpecJSON: specJSON})
	return nil
}

func (f *fakeEdgeConfigPort) StageCredentials(_ context.Context, edgeID uint64, generation int64, secrets map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	copied := make(map[string]string, len(secrets))
	for k, v := range secrets {
		copied[k] = v
	}
	f.staged = append(f.staged, stagedRecord{EdgeID: edgeID, Generation: generation, Secrets: copied})
	return nil
}

// Count returns how many dispatches reached the port.
func (f *fakeEdgeConfigPort) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.dispatched)
}

// StagedCalls returns the credential pushes in call order.
func (f *fakeEdgeConfigPort) StagedCalls() []stagedRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]stagedRecord, len(f.staged))
	copy(out, f.staged)
	return out
}

// fakeEdgeDevicePort is the scripted S-9 host-binding gate (#70).
type fakeEdgeDevicePort struct {
	mu        sync.Mutex
	hostBound map[uint64]bool
	err       error
}

func newFakeEdgeDevicePort(hostBound ...uint64) *fakeEdgeDevicePort {
	m := map[uint64]bool{}
	for _, id := range hostBound {
		m[id] = true
	}
	return &fakeEdgeDevicePort{hostBound: m}
}

func (f *fakeEdgeDevicePort) IsHostBound(_ context.Context, edgeID uint64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	return f.hostBound[edgeID], nil
}

// SetHostBound flips one edge's binding.
func (f *fakeEdgeDevicePort) SetHostBound(edgeID uint64, bound bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostBound[edgeID] = bound
}

// fakeSkillPort is the scripted EP-6 action port (#59).
type fakeSkillPort struct {
	mu      sync.Mutex
	err     error
	result  map[string]any
	calls   int
	lastKey string
}

func (f *fakeSkillPort) Run(_ context.Context, skillKey string, _ map[string]any, _ uint64) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastKey = skillKey
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]any{"ok": true}
	for k, v := range f.result {
		out[k] = v
	}
	return out, nil
}

func (f *fakeSkillPort) List(context.Context) ([]bizmechops.SkillInfo, error) {
	return []bizmechops.SkillInfo{
		{Key: "fx_restart", Title: "重启服务", DangerLevel: "medium", Description: "fixture skill"},
	}, nil
}

// SetErr scripts the next Run calls to fail.
func (f *fakeSkillPort) SetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Calls reports how many times the skill was invoked.
func (f *fakeSkillPort) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// auditSlotOf exposes the request audit slot (used by the smoke test).
func auditSlotOf(ctx context.Context) (auditctx.Event, bool) { return auditctx.GetAuditEvent(ctx) }
