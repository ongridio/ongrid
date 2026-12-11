package acceptance

// Notification delivery chain acceptance tests (v0.9 S-4 / D-3).
//
// These exercise the REAL stack: mechops evaluator → service/mechops
// NotifyChain → biz/alert (resolver / inhibitor / RecordDelivery +
// FinishDelivery) → data/alert store → notification_deliveries +
// alert_events, over one SQLite database. Only two seams are faked: the
// Prometheus query (no Prom in CI) and the outbound sender (no network).

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	bizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertdata "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/notify"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// fakeMetrics replays one hit series for every rule expression.
type fakeMetrics struct {
	series []bizmechops.MetricSeries
	err    error
}

func (f *fakeMetrics) Query(context.Context, string) ([]bizmechops.MetricSeries, error) {
	return f.series, f.err
}

func (f *fakeMetrics) QueryRange(context.Context, string, time.Time, time.Time, time.Duration) ([]bizmechops.MetricSeries, error) {
	return f.series, f.err
}

// recordingSender is the Sender port: it counts SendVia calls and keeps the
// messages so a test can assert the rendered content.
type recordingSender struct {
	msgs  []notify.Message
	failN int // fail the first N sends when > 0
}

func (s *recordingSender) SendVia(_ context.Context, msg notify.Message, _ notify.Sender) error {
	if s.failN > 0 {
		s.failN--
		return io.ErrUnexpectedEOF
	}
	s.msgs = append(s.msgs, msg)
	return nil
}

// stubSender satisfies notify.Sender for the BuildSender seam.
type stubSender struct{ name string }

func (s *stubSender) Name() string                               { return s.name }
func (s *stubSender) Send(context.Context, notify.Message) error { return nil }

// notifyStack bundles everything the delivery assertions need.
type notifyStack struct {
	DB       *gorm.DB
	Domain   *bizmechops.Service
	AlertUC  *bizalert.Usecase
	Metrics  *fakeMetrics
	Sender   *recordingSender
	Server   *httptest.Server
	Resource uint64
}

// newNotifyStack wires the real evaluator + delivery chain over SQLite.
func newNotifyStack(tb testing.TB, debounce int) *notifyStack {
	tb.Helper()
	db, ds := fixtures.SeededDB(tb)
	alertRepo := alertdata.NewRepo(db)
	alertUC := bizalert.NewUsecase(alertRepo, discardLogger())
	sender := &recordingSender{}
	chain := mechopssvc.NewNotifyChain(mechopssvc.NotifyChainOptions{
		Incidents:   alertRepo,
		Channels:    bizalert.NewDBChannelResolver(alertRepo, nil),
		Inhibitor:   bizalert.NewBuiltinInhibitor(alertRepo),
		Deliveries:  alertUC,
		Sender:      sender,
		BuildSender: func(*alertmodel.Channel) (notify.Sender, error) { return &stubSender{name: "stub"}, nil },
		Log:         discardLogger(),
	})

	// One enabled channel row so delivery rows have a real channel_id.
	if err := db.Create(&alertmodel.Channel{
		Name: "acceptance-hook", ChannelType: "webhook", Enabled: true,
		ConfigJSON: `{"url":"http://127.0.0.1:1/hook"}`,
	}).Error; err != nil {
		tb.Fatalf("seed channel: %v", err)
	}

	// Only the rule under test is enabled; the seeded catalog stays off so the
	// fake metric hit cannot fan out into a dozen unrelated incidents.
	if err := db.Model(&mechops.RuleTemplate{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		tb.Fatalf("disable templates: %v", err)
	}
	tpl := &mechops.RuleTemplate{
		TemplateCode: "acceptance_unreachable", NameZh: "验收-资源不可达", NameEn: "acceptance unreachable",
		ResourceType: "server", LevelCode: "P2",
		MetricName:    "mechops_server_reachable",
		ExprTemplate:  `mechops_server_reachable{resource_type="server"} == 0`,
		ConditionJSON: "{}", DebounceSeconds: debounce, JoinMode: "all",
		SuppressKey: "server:acceptance_unreachable", MappedSeverity: mechops.SeverityForLevel("P2"),
		NotifyChannelIDsJSON: "[]", AnnotationsJSON: "{}", DefaultActionsJSON: "[]",
		ScopeType: "global", Enabled: true, Version: 1,
	}
	if err := db.Create(tpl).Error; err != nil {
		tb.Fatalf("seed template: %v", err)
	}

	resourceID := ds.Resources[0].ID
	metrics := &fakeMetrics{series: []bizmechops.MetricSeries{{
		Labels: map[string]string{"resource_id": itoa(resourceID), "resource_type": "server"},
		Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 0}},
	}}}
	iam := fixtures.NewFakeIAM()
	repo := mechopsdata.New(db)
	domain := bizmechops.New(bizmechops.Options{
		Config:    bizmechops.Config{Enabled: true},
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		Audit:     repo,
		IAM:       iam,
		Metrics:   metrics,
		Notify:    chain,
		Log:       discardLogger(),
	})

	// HTTP surface for the /notifications/deliveries assertion.
	svc := mechopssvc.New(domain, iam)
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(tenantctx.With(r.Context(), tenantctx.Tenant{
				UserID: fixtures.UserAdminA, Email: "admin@example.test", Role: "admin", IsSuperuser: true,
			})))
		})
	})
	mechopsserver.New(svc).Register(router)
	srv := httptest.NewServer(router)
	tb.Cleanup(srv.Close)

	return &notifyStack{
		DB: db, Domain: domain, AlertUC: alertUC, Metrics: metrics,
		Sender: sender, Server: srv, Resource: resourceID,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

// deliveryRows counts notification_deliveries rows for one incident.
func deliveryRows(tb testing.TB, db *gorm.DB, incidentID uint64) []alertmodel.Delivery {
	tb.Helper()
	var rows []alertmodel.Delivery
	if err := db.Where("incident_id = ?", incidentID).Find(&rows).Error; err != nil {
		tb.Fatalf("list deliveries: %v", err)
	}
	return rows
}

// incidentEvents returns the event types written for one incident.
func incidentEvents(tb testing.TB, db *gorm.DB, incidentID uint64) []string {
	tb.Helper()
	var rows []alertmodel.Event
	if err := db.Where("incident_id = ?", incidentID).Order("id asc").Find(&rows).Error; err != nil {
		tb.Fatalf("list events: %v", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.EventType)
	}
	return out
}

// acceptanceRuleKey is the mirrored alert_rules key of the test template.
const acceptanceRuleKey = "mechops_acceptance_unreachable"

// mechopsIncidentID returns the single incident the evaluator created for the
// rule under test (the fixture dataset ships unrelated mechops incidents).
func mechopsIncidentID(tb testing.TB, db *gorm.DB) uint64 {
	tb.Helper()
	var rows []alertmodel.Incident
	if err := db.Where("rule = ?", acceptanceRuleKey).Find(&rows).Error; err != nil {
		tb.Fatalf("list incidents: %v", err)
	}
	if len(rows) != 1 {
		tb.Fatalf("incidents for %s = %d, want 1", acceptanceRuleKey, len(rows))
	}
	return rows[0].ID
}

// backdateFirstFired shifts first_fired_at into the past so the debounce
// window elapses without the test sleeping.
func backdateFirstFired(tb testing.TB, db *gorm.DB, incidentID uint64, age time.Duration) {
	tb.Helper()
	first := time.Now().Add(-age)
	if err := db.Model(&alertmodel.Incident{}).Where("id = ?", incidentID).
		Update("first_fired_at", first).Error; err != nil {
		tb.Fatalf("backdate first_fired_at: %v", err)
	}
}

// TestDebounceSendsExactlyOneNotification is #52: with debounce_seconds=60 the
// rule notifies zero times before the window elapses and exactly once after.
func TestDebounceSendsExactlyOneNotification(t *testing.T) {
	stack := newNotifyStack(t, 60)
	ctx := context.Background()

	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("first evaluate: %v", err)
	}
	incidentID := mechopsIncidentID(t, stack.DB)

	if rows := deliveryRows(t, stack.DB, incidentID); len(rows) != 0 {
		t.Fatalf("deliveries before debounce = %d, want 0", len(rows))
	}
	if got := stack.Sender.msgs; len(got) != 0 {
		t.Fatalf("messages before debounce = %d, want 0", len(got))
	}

	// Elapse the 60s window, then let the evaluator tick again.
	backdateFirstFired(t, stack.DB, incidentID, 61*time.Second)
	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("second evaluate: %v", err)
	}

	rows := deliveryRows(t, stack.DB, incidentID)
	if len(rows) != 1 {
		t.Fatalf("deliveries after debounce = %d, want exactly 1", len(rows))
	}
	if rows[0].Status != alertmodel.DeliveryStatusSuccess {
		t.Fatalf("delivery status = %q, want success", rows[0].Status)
	}
	if len(stack.Sender.msgs) != 1 {
		t.Fatalf("messages after debounce = %d, want 1", len(stack.Sender.msgs))
	}
	if got := incidentEvents(t, stack.DB, incidentID); !containsStr(got, alertmodel.EventTypeNotificationSent) {
		t.Fatalf("events = %v, want a %s event", got, alertmodel.EventTypeNotificationSent)
	}
}

// TestNotificationDeliveriesVisibleOverHTTP is #47: a persisted delivery row
// must also show up through GET /notifications/deliveries.
func TestNotificationDeliveriesVisibleOverHTTP(t *testing.T) {
	stack := newNotifyStack(t, 0)
	ctx := context.Background()

	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	incidentID := mechopsIncidentID(t, stack.DB)
	if rows := deliveryRows(t, stack.DB, incidentID); len(rows) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(rows))
	}

	resp, err := http.Get(stack.Server.URL + "/v1/mechops/notifications/deliveries?incident_id=" + itoa(incidentID))
	if err != nil {
		t.Fatalf("get deliveries: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, string(raw))
	}
	var body struct {
		Items []struct {
			IncidentID *uint64 `json:"incident_id"`
			Status     string  `json:"status"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Total < 1 || len(body.Items) < 1 {
		t.Fatalf("/notifications/deliveries empty: %s", string(raw))
	}
	if body.Items[0].Status != alertmodel.DeliveryStatusSuccess {
		t.Fatalf("delivery status over HTTP = %q, want success", body.Items[0].Status)
	}
}

// TestRepeatedHitsDoNotResendNotification is the duplicate-delivery regression:
// three consecutive hits of the same incident must leave exactly one row.
func TestRepeatedHitsDoNotResendNotification(t *testing.T) {
	stack := newNotifyStack(t, 0)
	ctx := context.Background()

	for tick := 0; tick < 3; tick++ {
		if err := stack.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
	}
	incidentID := mechopsIncidentID(t, stack.DB)
	if rows := deliveryRows(t, stack.DB, incidentID); len(rows) != 1 {
		t.Fatalf("deliveries after 3 ticks = %d, want 1", len(rows))
	}
	if len(stack.Sender.msgs) != 1 {
		t.Fatalf("messages after 3 ticks = %d, want 1", len(stack.Sender.msgs))
	}
	evTypes := incidentEvents(t, stack.DB, incidentID)
	if n := countStr(evTypes, alertmodel.EventTypeNotificationSent); n != 1 {
		t.Fatalf("notification_sent events = %d, want 1 (events: %v)", n, evTypes)
	}
}

// TestFailedSendRecordsFailedDelivery pins the failure half of S-4: a channel
// error still leaves a delivery row (status=failed) plus a
// notification_failed event, and does not block the incident.
func TestFailedSendRecordsFailedDelivery(t *testing.T) {
	stack := newNotifyStack(t, 0)
	stack.Sender.failN = 1
	ctx := context.Background()

	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	incidentID := mechopsIncidentID(t, stack.DB)
	rows := deliveryRows(t, stack.DB, incidentID)
	if len(rows) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(rows))
	}
	if rows[0].Status != alertmodel.DeliveryStatusFailed {
		t.Fatalf("delivery status = %q, want failed", rows[0].Status)
	}
	if got := incidentEvents(t, stack.DB, incidentID); !containsStr(got, alertmodel.EventTypeNotificationFailed) {
		t.Fatalf("events = %v, want a %s event", got, alertmodel.EventTypeNotificationFailed)
	}
}

func containsStr(list []string, want string) bool { return countStr(list, want) > 0 }

func countStr(list []string, want string) int {
	n := 0
	for _, v := range list {
		if v == want {
			n++
		}
	}
	return n
}

// TestAcknowledgedIncidentIsNotRenotified pins the store-level half of D-3:
// upserting a still-holding condition must not force an acknowledged incident
// back to open, otherwise the next tick pages the operator about an incident
// they already own.
func TestAcknowledgedIncidentIsNotRenotified(t *testing.T) {
	stack := newNotifyStack(t, 0)
	ctx := context.Background()

	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("first evaluate: %v", err)
	}
	incidentID := mechopsIncidentID(t, stack.DB)
	if rows := deliveryRows(t, stack.DB, incidentID); len(rows) != 1 {
		t.Fatalf("deliveries after first tick = %d, want 1", len(rows))
	}

	// Operator acknowledges before the notification gate could fire again:
	// clear last_notified_at so only the status can suppress a re-notify.
	if err := stack.DB.Model(&alertmodel.Incident{}).Where("id = ?", incidentID).
		Update("last_notified_at", nil).Error; err != nil {
		t.Fatalf("clear last_notified_at: %v", err)
	}
	sc := bizmechops.Scope{UserID: fixtures.UserAdminA, IsSuperuser: true, Role: "admin"}
	if _, err := stack.Domain.AckAlert(ctx, sc, incidentID, "on it"); err != nil {
		t.Fatalf("ack: %v", err)
	}

	// The condition keeps holding: the evaluator upserts the same dedupe key.
	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("second evaluate: %v", err)
	}

	var row alertmodel.Incident
	if err := stack.DB.First(&row, incidentID).Error; err != nil {
		t.Fatalf("load incident: %v", err)
	}
	if row.Status != alertmodel.StatusAcknowledged {
		t.Fatalf("status after re-hit = %q, want %q", row.Status, alertmodel.StatusAcknowledged)
	}
	if rows := deliveryRows(t, stack.DB, incidentID); len(rows) != 1 {
		t.Fatalf("deliveries after re-hit = %d, want 1 (no re-notify)", len(rows))
	}
}
