package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/ongridio/ongrid/internal/iam/data/iamtest"
	aiopstools "github.com/ongridio/ongrid/internal/manager/biz/aiops/tools"
	alertbiz "github.com/ongridio/ongrid/internal/manager/biz/alert"
	externalbiz "github.com/ongridio/ongrid/internal/manager/biz/externalmcp"
	imbiz "github.com/ongridio/ongrid/internal/manager/biz/imbridge"
	mcpbiz "github.com/ongridio/ongrid/internal/manager/biz/mcp"
	reportbiz "github.com/ongridio/ongrid/internal/manager/biz/report"
	alertstore "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	flowstore "github.com/ongridio/ongrid/internal/manager/data/flow/store"
	imstore "github.com/ongridio/ongrid/internal/manager/data/imbridge/store"
	mcpstore "github.com/ongridio/ongrid/internal/manager/data/mcp/store"
	reportstore "github.com/ongridio/ongrid/internal/manager/data/report/store"
	flowmodel "github.com/ongridio/ongrid/internal/manager/model/flow"
	alerthttp "github.com/ongridio/ongrid/internal/manager/server/alert"
	imhttp "github.com/ongridio/ongrid/internal/manager/server/imbridge"
	mcphttp "github.com/ongridio/ongrid/internal/manager/server/mcp"
	reporthttp "github.com/ongridio/ongrid/internal/manager/server/report"
	"github.com/ongridio/ongrid/internal/manager/service/aiopsconfig"
	alertsvc "github.com/ongridio/ongrid/internal/manager/service/alert"
	"github.com/ongridio/ongrid/internal/manager/service/externalmcp"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// Exercise real handlers and repositories together. A fake store misses GORM
// replacing false with the column default while constructing the INSERT.
func TestCreateBooleanDefaults(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql"} {
		t.Run(dialect, func(t *testing.T) { testCreateBooleanDefaults(t, dialect) })
	}
}

func testCreateBooleanDefaults(t *testing.T, dialect string) {
	db := iamtest.Open(t, dialect)
	require.NoError(t, alertstore.Migrate(db))
	require.NoError(t, imstore.Migrate(db))
	require.NoError(t, mcpstore.Migrate(db))
	require.NoError(t, reportstore.Migrate(db))
	ctx := tenantctx.With(t.Context(), tenantctx.Tenant{UserID: 1, Role: "admin", IsSuperuser: true})
	router := chi.NewRouter()
	alerts := alertstore.NewRepo(db)
	svc := alertsvc.New(alertbiz.NewUsecase(alerts, nil), alerts, nil, nil)
	alerthttp.NewHandler(svc, svc, svc).Register(router)
	apps := imstore.New(db)
	imhttp.NewHandler(nil, apps, imbiz.NewUC(apps, nil), nil).RegisterProtected(router)
	mcphttp.NewHandler(mcpbiz.NewUsecase(mcpstore.NewRepo(db), nil, nil)).Register(router)
	reporthttp.NewHandler(reportbiz.NewUsecase(reportstore.NewRepo(db), nil, uuid.NewString)).Register(router)

	type response struct {
		ID           uint64
		Enabled      *bool
		InAppVisible *bool `json:"in_app_visible"`
	}
	request := func(t *testing.T, method, path, body string, status int) response {
		t.Helper()
		req := httptest.NewRequestWithContext(auditctx.WithSlot(ctx), method, "/v1/"+path, strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		var out response
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotZero(t, out.ID)
		require.NotNil(t, out.Enabled)
		if method == http.MethodPost && (path == "alert-rules" || path == "notification-channels") {
			event, ok := auditctx.GetAuditEvent(req.Context())
			require.True(t, ok)
			require.Equal(t, *out.Enabled, event.Payload.(map[string]any)["enabled"])
		}
		return out
	}

	cache := alertbiz.NewCachedRulesProvider(alerts, 0, nil)
	checkRule := func(t *testing.T, id uint64, enabled bool) {
		t.Helper()
		stored, err := alerts.GetRuleByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, enabled, stored.Enabled)
		require.NoError(t, cache.Refresh(ctx))
		active := slices.ContainsFunc(cache.MetricRawRules(), func(r alertbiz.MetricRawRule) bool { return r.ID == id })
		require.Equal(t, enabled, active, "evaluator cache")
	}

	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"alert-rules", `{"rule_key":"queue_%s","kind":"metric_raw","name":"Queue","scope_type":"host","severity":"warning","spec":{"expr":"queue_depth > 1000"}%s}`, http.StatusCreated},
		{"notification-channels", `{"name":"hook_%s","type":"webhook","endpoint":"https://example.invalid/hook"%s}`, http.StatusCreated},
		{"mcp/servers", `{"name":"server_%s","endpoint":"https://example.invalid/mcp"%s}`, http.StatusOK},
		{"im/apps", `{"provider":"feishu","name":"bot","app_id":"bot_%s","app_secret":"fixture"%s}`, http.StatusOK},
		{"report-schedules", `{"name":"daily_%s","kind":"daily"%s}`, http.StatusCreated},
	} {
		for _, value := range []string{"false", "true", "omitted"} {
			t.Run(tc.path+"/"+value, func(t *testing.T) {
				key := "enabled"
				if tc.path == "report-schedules" {
					key = "in_app_visible"
				}
				field := ""
				if value != "omitted" {
					field = fmt.Sprintf(`,"%s":%s`, key, value)
				}
				created := request(t, http.MethodPost, tc.path, fmt.Sprintf(tc.body, value, field), tc.status)
				stored := request(t, http.MethodGet, fmt.Sprintf("%s/%d", tc.path, created.ID), "", http.StatusOK)
				require.Equal(t, created, stored)
				want := value != "false"
				if key == "in_app_visible" {
					require.True(t, *stored.Enabled)
					require.NotNil(t, stored.InAppVisible)
					require.Equal(t, want, *stored.InAppVisible)
				} else {
					require.Equal(t, want, *stored.Enabled)
				}
				if tc.path == "alert-rules" {
					checkRule(t, stored.ID, want)
					if !want {
						path := fmt.Sprintf("alert-rules/%d/enabled", stored.ID)
						request(t, http.MethodPost, path, `{"enabled":true}`, http.StatusOK)
						checkRule(t, stored.ID, true)
					}
				}
			})
		}
	}

	// The flow API always creates enabled flows. The repository must still
	// preserve the supplied value and GORM-generated fields on direct inserts.
	t.Run("flow_repository", func(t *testing.T) {
		require.NoError(t, flowstore.Migrate(db))
		repo := flowstore.NewRepo(db)
		flow := &flowmodel.Flow{Name: "paused", GraphJSON: "{}", Enabled: false}
		require.NoError(t, repo.Create(ctx, flow))
		require.NotZero(t, flow.ID)
		require.NotZero(t, flow.CreatedAt)
		stored, err := repo.Get(ctx, flow.ID)
		require.NoError(t, err)
		require.Equal(t, 1, stored.Version)
		require.False(t, stored.Enabled)
	})

	t.Run("manage_alert_rule", func(t *testing.T) {
		catalog, err := externalbiz.NewCatalog((externalmcp.Resources{Alerts: svc}).Tools())
		require.NoError(t, err)
		tool := catalog["manage_alert_rule"]
		args, err := tool.Parse(json.RawMessage(`{
			"action":"create","idempotency_key":"disabled-rule","reason":"keep off","dry_run":true,
			"rule":{"rule_key":"mcp_disabled","name":"MCP","kind":"metric_raw","scope_type":"host",
				"severity":"warning","enabled":false,"spec":{"expr":"queue_depth > 1000"}}
		}`))
		require.NoError(t, err)
		preview, err := tool.Run(ctx, args)
		require.NoError(t, err)
		changes := preview.(map[string]any)["changes"].(externalbiz.Arguments)
		require.Equal(t, false, changes["rule"].(map[string]any)["enabled"])
		delete(args, "dry_run")
		result, err := tool.Run(ctx, args)
		require.NoError(t, err)
		created := result.(map[string]any)["resource"].(*alertsvc.Rule)
		require.False(t, created.Enabled)
		checkRule(t, created.ID, false)
	})

	t.Run("assistant", func(t *testing.T) {
		manager := aiopsconfig.NewAlertRuleManager(svc)
		caller := aiopstools.ConfigCaller{UserID: 1, Role: "admin"}
		enabled := false
		draft, err := manager.DraftAlertRuleConfig(ctx, caller, aiopstools.AlertRuleConfigArgs{
			Action: "create",
			Rule: aiopstools.AlertRuleConfigInput{
				RuleKey: "assistant_disabled", Name: "Queue", Kind: "metric_raw",
				ScopeType: "host", Severity: "warning", Enabled: &enabled,
				Spec: map[string]any{"expr": "queue_depth > 1000"},
			},
		})
		require.NoError(t, err)
		var args aiopstools.AlertRuleApplyArgs
		require.NoError(t, json.Unmarshal(draft.Payload, &args))
		require.NotNil(t, args.Rule.Enabled)
		require.False(t, *args.Rule.Enabled)
		args.DraftHash, args.Confirmed = draft.DraftHash, true
		applied, err := manager.ApplyAlertRuleConfig(ctx, caller, args)
		require.NoError(t, err)
		checkRule(t, applied.ResourceID, false)
	})
}
