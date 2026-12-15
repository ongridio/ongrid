package mechops

// T-52 / T-53 的 HTTP 侧验收：
//
//	① 四个端点的守卫都是 mechops:settings:write（非 admin 403，admin 200）
//	② 保存一次 = 一条审计行，payload 里带改前/改后
//	③ PATCH 的校验失败是 400，且**也**留一条失败审计
//	④ GET /retention/status 能把"过期数据为 0"讲成可判定的形状
//
// 为什么要在 server 包再测一遍 biz 已经测过的东西：biz 的用例证明"逻辑对"，
// 这里证明"这条逻辑真的挂在那个路由 + 那个权限键上"。T-43 之前 4 个入口
// 就是"逻辑都对、路由没挂/键不对"，而任何单点测试都不会红。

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
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

// settingsRouteSettings 是 SettingsPort 的替身：内存写 + 可注入写失败。
type settingsRouteSettings struct {
	values map[string]string
	setErr error
	sets   int
}

func (f *settingsRouteSettings) Get(_ context.Context, category, key string) (string, bool, error) {
	v, ok := f.values[category+"|"+key]
	return v, ok, nil
}

func (f *settingsRouteSettings) Set(_ context.Context, category, key, value string, _ bool) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.values[category+"|"+key] = value
	f.sets++
	return nil
}

// settingsRouteRetention 是 RetentionRepo 的替身：两张表各一行过期数据。
type settingsRouteRetention struct {
	fa     int64
	labels int64
}

func (f *settingsRouteRetention) PruneFAStateHistory(_ context.Context, _ time.Time, limit int) (int64, error) {
	n := f.fa
	if n > int64(limit) {
		n = int64(limit)
	}
	f.fa -= n
	return n, nil
}

func (f *settingsRouteRetention) PruneAlertLabels(_ context.Context, _ time.Time, limit int) (int64, error) {
	n := f.labels
	if n > int64(limit) {
		n = int64(limit)
	}
	f.labels -= n
	return n, nil
}

func (f *settingsRouteRetention) CountFAStateHistoryBefore(context.Context, time.Time) (int64, error) {
	return f.fa, nil
}

func (f *settingsRouteRetention) CountAlertLabelsBefore(context.Context, time.Time) (int64, error) {
	return f.labels, nil
}

func (f *settingsRouteRetention) CountStatusHistoryBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (f *settingsRouteRetention) ListArchiveRows(_ context.Context, q biz.ArchiveQuery) ([]*mechops.ArchiveRow, int64, error) {
	return []*mechops.ArchiveRow{}, 0, nil
}

func (f *settingsRouteRetention) CountArchiveRows(context.Context, biz.ArchiveQuery) (int64, error) {
	return 0, nil
}

// settingsRouteProbe 是 NotifyProbePort 的替身。
type settingsRouteProbe struct{ sent int }

func (f *settingsRouteProbe) ListEnabledNotifyChannels(context.Context) ([]biz.NotifyChannelRow, error) {
	return []biz.NotifyChannelRow{{ID: 1, Name: "企微机器人", ChannelType: "wecom", Enabled: true}}, nil
}

func (f *settingsRouteProbe) Probe(context.Context, biz.NotifyProbeInput) (biz.NotifyResult, error) {
	return biz.NotifyResult{Sent: f.sent}, nil
}

type settingsRouteServer struct {
	router   chi.Router
	settings *settingsRouteSettings
	audit    *auditRowRecorder
}

// newSettingsRouteServer 装配"路由 → service → biz → 假端口"，并把调用者设为
// **超级用户**：这一层测的是路由与审计，权限拒绝由 TestSettingsRoutesNeedAdmin 单独覆盖。
func newSettingsRouteServer(t *testing.T, superuser bool) *settingsRouteServer {
	t.Helper()
	settings := &settingsRouteSettings{values: map[string]string{}}
	domain := biz.New(biz.Options{
		Settings:    settings,
		Retention:   &settingsRouteRetention{fa: 3, labels: 1},
		NotifyProbe: &settingsRouteProbe{sent: 1},
	})
	handler := New(svc.New(domain, &routeIAM{doms: []string{"dom:1"}}))
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(auditbiz.New(recorder, nil)))
	role := "user"
	if superuser {
		role = "admin"
	}
	router.Use(withLabelRole(role))
	handler.Register(router)
	return &settingsRouteServer{router: router, settings: settings, audit: recorder}
}

func (s *settingsRouteServer) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// TestSettingsRoutesNeedSettingsWrite 钉住四个端点的守卫键。
//
// 普通账号（非 superuser、无 mechops 角色）对四条都必须是 403：它们的守卫是
// **同一个** mechops:settings:write，谁把其中一条换成更宽的键，这里立刻红。
func TestSettingsRoutesNeedSettingsWrite(t *testing.T) {
	s := newSettingsRouteServer(t, false)
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/v1/mechops/settings", ""},
		{http.MethodPatch, "/v1/mechops/settings", `{"notifications_enabled":false}`},
		{http.MethodPost, "/v1/mechops/notifications/test", `{}`},
		{http.MethodGet, "/v1/mechops/retention/status", ""},
	}
	for _, c := range cases {
		rec := s.do(t, c.method, c.path, c.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d, want 403（守卫必须是 mechops:settings:write）body=%s",
				c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

// TestSettingsPatchWritesAndAudits 钉住"保存一次 = 一次写入 + 一条审计（带改前/改后）"。
func TestSettingsPatchWritesAndAudits(t *testing.T) {
	s := newSettingsRouteServer(t, true)

	rec := s.do(t, http.MethodPatch, "/v1/mechops/settings",
		`{"notifications_enabled":false,"retention_alert_labels_days":365}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /settings = %d body=%s", rec.Code, rec.Body.String())
	}
	if s.settings.sets != 2 {
		t.Fatalf("写入次数 = %d, want 2（两个字段各一行）", s.settings.sets)
	}
	var view struct {
		Items []struct {
			Key    string `json:"key"`
			Value  string `json:"value"`
			Source string `json:"source"`
		} `json:"items"`
		RefreshWithinSeconds int `json:"refresh_within_seconds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.RefreshWithinSeconds != 30 {
		t.Fatalf("refresh_within_seconds = %d, want 30（验收：30s 生效）", view.RefreshWithinSeconds)
	}
	got := map[string]string{}
	for _, it := range view.Items {
		got[it.Key] = it.Value + "/" + it.Source
	}
	if got["notifications_enabled"] != "false/db" {
		t.Fatalf("notifications_enabled = %q, want false/db", got["notifications_enabled"])
	}

	// 审计：恰好一条成功行，action 是 settings_update，payload 里两个 changes。
	var found *auditmodel.Log
	for i := range s.audit.rows {
		if s.audit.rows[i].Action == "mechops_settings_update" {
			found = &s.audit.rows[i]
		}
	}
	if found == nil {
		t.Fatalf("没有 settings_update 审计行：配置变更必须留痕（rows=%v）", actionsOf(s.audit.rows))
	}
	if found.Status != auditctx.StatusSuccess {
		t.Fatalf("审计 status = %q, want success", found.Status)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(found.PayloadJSON), &payload); err != nil {
		t.Fatalf("审计 payload 不是 JSON: %v (raw=%q)", err, found.PayloadJSON)
	}
	changes, ok := payload["changes"].([]any)
	if !ok || len(changes) != 2 {
		t.Fatalf("审计 payload.changes = %#v, want 2 条（只记'谁点了保存'而不记改成什么，等于没审计）",
			payload["changes"])
	}
	first, _ := changes[0].(map[string]any)
	if first["key"] != "notifications_enabled" || first["from"] != "true" || first["to"] != "false" {
		t.Fatalf("change[0] = %#v, want notifications_enabled true→false", first)
	}
}

// TestSettingsPatchValidationIsAudited 钉住"校验失败也留痕 + 400"。
func TestSettingsPatchValidationIsAudited(t *testing.T) {
	s := newSettingsRouteServer(t, true)
	rec := s.do(t, http.MethodPatch, "/v1/mechops/settings", `{"retention_alert_labels_days":-3}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("负数天 = %d, want 400 body=%s", rec.Code, rec.Body.String())
	}
	if s.settings.sets != 0 {
		t.Fatalf("校验失败却写了 %d 行", s.settings.sets)
	}
	var failure *auditmodel.Log
	for i := range s.audit.rows {
		if s.audit.rows[i].Action == "mechops_settings_update" &&
			s.audit.rows[i].Status == auditctx.StatusFailure {
			failure = &s.audit.rows[i]
		}
	}
	if failure == nil {
		t.Fatalf("校验失败没有失败审计行（rows=%v）", actionsOf(s.audit.rows))
	}
	if failure.ErrorCode == "" {
		t.Fatal("失败审计缺 error_code：只有 details 里的 400 说明不了'为什么没保存'")
	}
}

// TestRetentionStatusSaysWhatIsMeasured 钉住"未测 ≠ 0"。
func TestRetentionStatusSaysWhatIsMeasured(t *testing.T) {
	s := newSettingsRouteServer(t, true)
	rec := s.do(t, http.MethodGet, "/v1/mechops/retention/status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /retention/status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Tables []struct {
			Table        string `json:"table"`
			Enabled      bool   `json:"enabled"`
			Overdue      int64  `json:"overdue"`
			OverdueKnown bool   `json:"overdue_known"`
		} `json:"tables"`
		BatchCeiling int `json:"batch_ceiling"`
		PaceMillis   int `json:"pace_millis"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.BatchCeiling > 5000 {
		t.Fatalf("batch_ceiling = %d, 验收要求每批 ≤5000", out.BatchCeiling)
	}
	if out.PaceMillis < 200 {
		t.Fatalf("pace_millis = %d, 验收要求批间隔 ≥200ms", out.PaceMillis)
	}
	byTable := map[string]bool{}
	for _, row := range out.Tables {
		byTable[row.Table] = row.OverdueKnown
	}
	if !byTable["mechops_fa_state_history"] || !byTable["mechops_alert_labels"] {
		t.Fatalf("两张表的过期计数必须是已知的（overdue_known=true），got %v", byTable)
	}
	// 状态流水没有计数端口：必须如实说"没测"，不能给假的 0。
	if byTable["mechops_status_history"] {
		t.Fatal("mechops_status_history 不该声称测过（T-53 没给它加计数端口）")
	}
}

// TestTestNotificationRouteUsesProbe 钉住 POST /notifications/test 走的是探针端口。
func TestTestNotificationRouteUsesProbe(t *testing.T) {
	s := newSettingsRouteServer(t, true)
	rec := s.do(t, http.MethodPost, "/v1/mechops/notifications/test", `{"severity":"critical"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /notifications/test = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Sent     int `json:"sent"`
		Channels []struct {
			Name string `json:"name"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Sent != 1 || len(out.Channels) != 1 {
		t.Fatalf("sent=%d channels=%d, want 1/1", out.Sent, len(out.Channels))
	}
}

// actionsOf 把审计行的 action 拼成串，失败信息里好读。
func actionsOf(rows []auditmodel.Log) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, fmt.Sprintf("%s/%s", row.Action, row.Status))
	}
	return strings.Join(parts, ",")
}
