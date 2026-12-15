package acceptance

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	bizalert "github.com/ongridio/ongrid/internal/manager/biz/alert"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	alertdata "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/notify"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #23 — per-rule channel pinning + delivery rows
// ---------------------------------------------------------------------------

// channelStack wires the real evaluator + delivery chain with per-rule pinned
// channels (reusing the notification-stack seams from notify_delivery_test.go).
type channelStack struct {
	DB      *gorm.DB
	Domain  *bizmechops.Service
	AlertUC *bizalert.Usecase
	Sender  *recordingSender
	Metrics *fakeMetrics
	DS      *fixtures.Dataset
}

// newChannelStack builds the stack with two pinned channels FX_CH_P1 / FX_CH_P2.
func newChannelStack(tb testing.TB) *channelStack {
	tb.Helper()
	db, ds := fixtures.SeededDB(tb)
	alertRepo := alertdata.NewRepo(db)
	alertUC := bizalert.NewUsecase(alertRepo, discardLogger())
	sender := &recordingSender{}

	resolver := bizalert.NewDBChannelResolver(alertRepo, nil)
	// Per-rule pinning needs the rule lookup; the mirror rule rows carry
	// notify_channel_ids_json once the template is instantiated.
	resolver.SetRuleLookup(func(ctx context.Context, key string) (*alertmodel.Rule, error) {
		var row alertmodel.Rule
		if err := db.Where("rule_key = ?", key).First(&row).Error; err != nil {
			return nil, err
		}
		return &row, nil
	})

	chain := mechopssvc.NewNotifyChain(mechopssvc.NotifyChainOptions{
		Incidents:   alertRepo,
		Channels:    resolver,
		Inhibitor:   bizalert.NewBuiltinInhibitor(alertRepo),
		Deliveries:  alertUC,
		Sender:      sender,
		BuildSender: func(*alertmodel.Channel) (notify.Sender, error) { return &stubSender{name: "stub"}, nil },
		Log:         discardLogger(),
	})

	// 两个钉死的渠道（ID 与夹具常量 FX_CH_P1 / FX_CH_P2 一致）
	for _, ch := range []*alertmodel.Channel{
		{ID: fxChannelP1, Name: "FX_CH_P1", ChannelType: "webhook", Enabled: true,
			ConfigJSON: `{"url":"http://127.0.0.1:1/p1"}`},
		{ID: fxChannelP2, Name: "FX_CH_P2", ChannelType: "webhook", Enabled: true,
			ConfigJSON: `{"url":"http://127.0.0.1:1/p2"}`},
	} {
		if err := db.Create(ch).Error; err != nil {
			tb.Fatalf("seed channel %s: %v", ch.Name, err)
		}
	}

	// 只留这两条规则在跑，避免种子模板的命中污染投递计数
	if err := db.Model(&mechops.RuleTemplate{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		tb.Fatalf("disable templates: %v", err)
	}
	metrics := &fakeMetrics{}
	iam := fixtures.NewFakeIAM()
	repo := mechopsdata.New(db)
	domain := bizmechops.New(bizmechops.Options{
		Config: bizmechops.Config{Enabled: true},
		Types:  repo, Sites: repo, Resources: repo, Collect: repo, Status: repo,
		Alerts: repo, Orders: repo, Views: repo, Audit: repo,
		IAM: iam, Metrics: metrics, Notify: chain, Log: discardLogger(),
	})
	return &channelStack{DB: db, Domain: domain, AlertUC: alertUC, Sender: sender, Metrics: metrics, DS: ds}
}

// FX channel ids, the fixture constants SRS 8.1 #23 pins.
const (
	fxChannelP1 uint64 = 3
	fxChannelP2 uint64 = 7
)

// TestSRS81_23_PerRuleChannelPinning is SRS 8.1 #23 (FR-405 / Q-7).
//
// 分别触发 P1 与 P2 规则各 1 次（夹具：P1 模板钉 FX_CH_P1、P2 钉 FX_CH_P2，
// debounce_seconds=0）→ P1 规则 notify_channel_ids_json = [3]、P2 = [7] 且
// 两集合不相交；notification_deliveries 新增 =2，channel_id 分别 = 3 / 7，
// 每条含 attempt / response。
func TestSRS81_23_PerRuleChannelPinning(t *testing.T) {
	stack := newChannelStack(t)
	ctx := context.Background()

	// 两条规则：P1 钉渠道 3，P2 钉渠道 7
	p1 := &mechops.RuleTemplate{
		TemplateCode: "fx_p1_rule", NameZh: "夹具 P1", NameEn: "fixture P1",
		ResourceType: "server", LevelCode: "P1",
		MetricName:    "mechops_server_reachable",
		ExprTemplate:  `mechops_server_reachable{resource_type="server"} == 0`,
		ConditionJSON: "{}", DebounceSeconds: 0, JoinMode: "all",
		SuppressKey: "server:fx_p1_rule", MappedSeverity: mechops.SeverityForLevel("P1"),
		NotifyChannelIDsJSON: "[" + uitoa(fxChannelP1) + "]", AnnotationsJSON: "{}",
		DefaultActionsJSON: "[]", ScopeType: "global", Enabled: true, Version: 1,
	}
	p2 := &mechops.RuleTemplate{
		TemplateCode: "fx_p2_rule", NameZh: "夹具 P2", NameEn: "fixture P2",
		ResourceType: "server", LevelCode: "P2",
		MetricName:    "mechops_server_up",
		ExprTemplate:  `mechops_server_up{resource_type="server"} == 0`,
		ConditionJSON: "{}", DebounceSeconds: 0, JoinMode: "all",
		SuppressKey: "server:fx_p2_rule", MappedSeverity: mechops.SeverityForLevel("P2"),
		NotifyChannelIDsJSON: "[" + uitoa(fxChannelP2) + "]", AnnotationsJSON: "{}",
		DefaultActionsJSON: "[]", ScopeType: "global", Enabled: true, Version: 1,
	}
	for _, tpl := range []*mechops.RuleTemplate{p1, p2} {
		if err := stack.DB.Create(tpl).Error; err != nil {
			t.Fatalf("seed template %s: %v", tpl.TemplateCode, err)
		}
		if _, err := stack.Domain.InstantiateRuleTemplate(ctx, tpl.ID); err != nil {
			t.Fatalf("instantiate %s: %v", tpl.TemplateCode, err)
		}
	}

	// 同一条 hit 序列让两条规则各命中 1 次
	server := stack.DS.ResourcesIn(fixtures.DomA)[0]
	stack.Metrics.series = []bizmechops.MetricSeries{{
		Labels: map[string]string{"resource_id": itoa(server.ID), "resource_type": "server"},
		Values: []bizmechops.MetricPoint{{Ts: time.Now(), Value: 0}},
	}}

	deliveriesBefore := stack.countDeliveries()
	if err := stack.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate: %v", err)
	}

	// ① 规则的 notify_channel_ids_json 各自钉死、两集合不相交
	var rules []alertmodel.Rule
	if err := stack.DB.Where("rule_key IN ?", []string{"mechops_fx_p1_rule", "mechops_fx_p2_rule"}).
		Find(&rules).Error; err != nil {
		t.Fatalf("load rules: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("mirror rules = %d, want 2", len(rules))
	}
	byKey := map[string]string{}
	for _, r := range rules {
		byKey[r.RuleKey] = deref(r.NotifyChannelIDsJSON)
	}
	if got := byKey["mechops_fx_p1_rule"]; got != "[3]" {
		t.Fatalf("P1 notify_channel_ids_json = %q, want [3]", got)
	}
	if got := byKey["mechops_fx_p2_rule"]; got != "[7]" {
		t.Fatalf("P2 notify_channel_ids_json = %q, want [7]", got)
	}

	// ② notification_deliveries 新增 =2，channel_id 分别 3 / 7
	var rows []alertmodel.Delivery
	if err := stack.DB.Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	if got := int64(len(rows)) - deliveriesBefore; got != 2 {
		t.Fatalf("notification_deliveries +%d, want +2 (rows=%d)", got, len(rows))
	}
	channels := map[uint64]bool{}
	for _, r := range rows {
		channels[r.ChannelID] = true
		if r.AttemptCount == 0 {
			t.Errorf("delivery %d has attempt_count=0, want ≥1", r.ID)
		}
		if r.Status == "" {
			t.Errorf("delivery %d has empty status (response), want pending/sent/failed", r.ID)
		}
	}
	if !channels[fxChannelP1] || !channels[fxChannelP2] {
		t.Fatalf("delivery channel ids = %v, want both %d and %d", channels, fxChannelP1, fxChannelP2)
	}
	// 每条规则只走自己钉的渠道：行数与规则数相等、且一规则一渠道
	if len(rows) == 2 {
		perIncident := map[uint64]uint64{}
		for _, r := range rows {
			if r.IncidentID != nil {
				perIncident[*r.IncidentID] = r.ChannelID
			}
		}
		if len(perIncident) != 2 {
			t.Fatalf("deliveries cover %d incidents, want 2", len(perIncident))
		}
	}
	if got := stack.Sender.calls(); got != 2 {
		t.Fatalf("sender calls = %d, want 2", got)
	}
}

// countDeliveries counts notification_deliveries rows.
func (s *channelStack) countDeliveries() int64 {
	var n int64
	if err := s.DB.Model(&alertmodel.Delivery{}).Count(&n).Error; err != nil {
		return 0
	}
	return n
}

// calls counts recorded sends.
func (s *recordingSender) calls() int { return len(s.msgs) }

// ---------------------------------------------------------------------------
// SRS 8.1 #24 — investigation three-key payload
// ---------------------------------------------------------------------------

// TestSRS81_24_InvestigationThreeKeys is SRS 8.1 #24 (FR-501).
//
// 对 1 个 incident 调 GET /diagnosis/investigation/{id} → 返回 JSON 三键
// code_findings / root_cause_hypothesis / field_evidence 的存在性与类型：
// 存在性均为 true，类型分别为 array / string / array；正常态 status=ok 且
// code_findings 非空数组；failed 状态下三键存在性仍为 true（可为空数组/空串）。
func TestSRS81_24_InvestigationThreeKeys(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]

	// failed 态：没有任何诊断/记录事件
	got := h.do(http.MethodGet, "/v1/mechops/diagnosis/investigation/"+uitoa(inc.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.300s)", got.Status, got.Body)
	}
	failed := h.decodeInvestigation(t, got.Body)
	// P2-11：无诊断记录时返回 no_report（与系统失败 failed 区分开）。
	if failed["status"] != "no_report" {
		t.Fatalf("no-report case status = %v, want no_report", failed["status"])
	}
	assertInvestigationKeys(t, failed, false)

	// 正常态：注入 investigator 的初始诊断（stub 固定 JSON）
	msg := `{"summary":"链路中断","root_cause":"光模块告警","confidence":0.82}`
	if err := h.DB.Create(&alertmodel.Event{
		IncidentID: inc.ID, EventType: alertmodel.EventTypeAIInitialDiagnosis,
		StatusAfter: "open", Severity: inc.Severity, Title: inc.RuleName,
		Message: &msg, ActorType: "system", SnapshotJSON: "{}", Reason: "stub",
		OccurredAt: time.Now(),
	}).Error; err != nil {
		t.Fatalf("seed diagnosis event: %v", err)
	}
	got = h.do(http.MethodGet, "/v1/mechops/diagnosis/investigation/"+uitoa(inc.ID), nil, super)
	okBody := h.decodeInvestigation(t, got.Body)
	if okBody["status"] != "ok" {
		t.Fatalf("normal case status = %v, want ok", okBody["status"])
	}
	assertInvestigationKeys(t, okBody, true)

	// 正常态要求 code_findings 非空（来自 investigator 报告的 tool 条目）
	findings, _ := okBody["code_findings"].([]any)
	if len(findings) == 0 {
		t.Errorf("正常态 code_findings 为空数组 —— Investigation() 只读 alert_events 的 message，"+
			"从不读取 investigator 报告（evidence_json / root_cause），三键结构存在但内容恒空"+
			"（body=%s）", got.Body)
	}
	root, _ := okBody["root_cause_hypothesis"].(string)
	if root == "" {
		t.Errorf("正常态 root_cause_hypothesis 为空串，应来自 report.root_cause（body=%s）", got.Body)
	}
}

// decodeInvestigation decodes the raw payload without assuming the struct.
func (h *harness) decodeInvestigation(t *testing.T, body []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode investigation: %v", err)
	}
	return out
}

// assertInvestigationKeys checks existence + JSON type of the three keys.
func assertInvestigationKeys(t *testing.T, body map[string]any, wantNonEmptyShape bool) {
	t.Helper()
	for key, typeName := range map[string]string{
		"code_findings":         "array",
		"root_cause_hypothesis": "string",
		"field_evidence":        "array",
	} {
		v, ok := body[key]
		if !ok {
			t.Fatalf("missing key %q", key)
		}
		switch typeName {
		case "array":
			if _, isArr := v.([]any); !isArr && v != nil {
				t.Fatalf("%q type = %T, want array", key, v)
			}
			if v == nil {
				t.Fatalf("%q is null, want array (empty array is fine)", key)
			}
		case "string":
			if _, isStr := v.(string); !isStr {
				t.Fatalf("%q type = %T, want string", key, v)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #25 — work-order state machine
// ---------------------------------------------------------------------------

// TestSRS81_25_OrderStateMachine is SRS 8.1 #25 (FR-502 / R-19).
//
// 建单后依次 assign→acknowledge→resolve→close，并尝试非法边 pending→closed；
// 夹具级别 level_code=P3（P3 不强制复盘，close 可直通）→
// 合法边 4 次均 200；status 序列 pending→assigned→processing→resolved→closed；
// 非法边 409 mechops.conflict；事件行总量 =5（created + 4），流转新增 =4。
func TestSRS81_25_OrderStateMachine(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]

	created := h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
		"incident_id": inc.ID, "level_code": "P3", "title": "夹具工单",
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create order: status = %d (body %.300s)", created.Status, created.Body)
	}
	var order mechops.WorkOrder
	created.JSON(t, &order)
	if order.Status != "pending" {
		t.Fatalf("initial status = %q, want pending", order.Status)
	}
	if got := h.orderEventCount(order.ID); got != 1 {
		t.Fatalf("events after create = %d, want 1 (created)", got)
	}

	// 非法边：pending → closed
	illegal := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
		map[string]any{"to_status": "closed", "note": "skip"}, super)
	if illegal.Status != http.StatusConflict {
		t.Fatalf("illegal edge pending→closed: status = %d, want 409 (body %.300s)", illegal.Status, illegal.Body)
	}
	var env errorEnvelope
	illegal.JSON(t, &env)
	if env.Code != "mechops.conflict" {
		t.Fatalf("illegal edge: code = %q, want mechops.conflict", env.Code)
	}
	if got := h.orderEventCount(order.ID); got != 1 {
		t.Fatalf("events after illegal edge = %d, want 1 (no write on 409)", got)
	}

	// 合法边 4 次。T-21 之后 resolved→closed 要求先标注这条 incident（PRD 5.4），
	// 标注是"关闭前"的独立动作，所以放在循环之前。
	h.putAlertLabel(inc.ID, super)
	path := []string{"assigned", "processing", "resolved", "closed"}
	var statuses []string
	for _, to := range path {
		// T-29：`resolved→closed` 的第一道门禁是"处置措施未填"，补偿动作是
		// 在同一个流转请求里带 `resolution`（handler 先写这一列、再走状态机）。
		body := map[string]any{"to_status": to, "note": "fixture " + to}
		if to == "closed" {
			body["resolution"] = "已更换电源模块并复测"
		}
		got := h.do(http.MethodPost, "/v1/mechops/orders/"+uitoa(order.ID)+"/events",
			body, super)
		if got.Status != http.StatusOK {
			t.Fatalf("transition → %s: status = %d (body %.300s)", to, got.Status, got.Body)
		}
		var detail struct {
			Order struct {
				Status string `json:"status"`
			} `json:"order"`
		}
		got.JSON(t, &detail)
		statuses = append(statuses, detail.Order.Status)
	}

	want := []string{"pending", "assigned", "processing", "resolved", "closed"}
	got := append([]string{"pending"}, statuses...)
	if strings.Join(got, "→") != strings.Join(want, "→") {
		t.Fatalf("status sequence = %v, want %v", got, want)
	}
	if n := h.orderEventCount(order.ID); n != 5 {
		t.Fatalf("order events total = %d, want 5 (created + 4 transitions)", n)
	}
	// 事件行类型与顺序
	var rows []mechops.WorkOrderEvent
	if err := h.DB.Where("order_id = ?", order.ID).Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("load order events: %v", err)
	}
	var types []string
	for _, r := range rows {
		types = append(types, r.EventType)
	}
	wantTypes := []string{"created", "assigned", "acknowledged", "resolved", "closed"}
	if strings.Join(types, ",") != strings.Join(wantTypes, ",") {
		t.Fatalf("event types = %v, want %v", types, wantTypes)
	}
}

// orderEventCount counts the event rows of one order.
func (h *harness) orderEventCount(orderID uint64) int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Model(&mechops.WorkOrderEvent{}).Where("order_id = ?", orderID).Count(&n).Error; err != nil {
		h.TB.Fatalf("count order events: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// SRS 8.1 #26 — order carries primary + multi-resource scope
// ---------------------------------------------------------------------------

// TestSRS81_26_OrderResourceScope is SRS 8.1 #26 (FR-502).
//
// 建单带 primary_resource_id + resource_ids_json（≥2 个）→ 读回两字段：
// primary_resource_id 精确相等；resource_ids_json 数组长度 ≥2 且与入参相等。
func TestSRS81_26_OrderResourceScope(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	inc := h.DS.IncidentsIn(fixtures.DomA)[0]
	resources := h.DS.ResourcesIn(fixtures.DomA)
	primary := resources[0].ID
	multi := []uint64{resources[0].ID, resources[1].ID, resources[2].ID}
	resourceIDsJSON := "[" + uitoa(multi[0]) + "," + uitoa(multi[1]) + "," + uitoa(multi[2]) + "]"

	created := h.do(http.MethodPost, "/v1/mechops/orders", map[string]any{
		"incident_id": inc.ID, "level_code": "P3", "title": "夹具多资源工单",
		"primary_resource_id": primary, "resource_ids_json": resourceIDsJSON,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create: status = %d (body %.300s)", created.Status, created.Body)
	}
	var order mechops.WorkOrder
	created.JSON(t, &order)

	// 读回（走 HTTP 详情，确保落库而不是只回显入参）
	got := h.do(http.MethodGet, "/v1/mechops/orders/"+uitoa(order.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("get order: status = %d (body %.300s)", got.Status, got.Body)
	}
	var detail struct {
		Order struct {
			PrimaryResourceID uint64 `json:"primary_resource_id"`
			ResourceIDsJSON   string `json:"resource_ids_json"`
		} `json:"order"`
		Events []map[string]any `json:"events"`
	}
	got.JSON(t, &detail)

	if detail.Order.PrimaryResourceID != primary {
		t.Fatalf("primary_resource_id = %d, want %d", detail.Order.PrimaryResourceID, primary)
	}
	var ids []uint64
	if err := json.Unmarshal([]byte(detail.Order.ResourceIDsJSON), &ids); err != nil {
		t.Fatalf("decode resource_ids_json %q: %v", detail.Order.ResourceIDsJSON, err)
	}
	if len(ids) < 2 {
		t.Fatalf("resource_ids_json length = %d, want ≥2", len(ids))
	}
	if len(ids) != len(multi) {
		t.Fatalf("resource_ids_json length = %d, want %d (与入参相等)", len(ids), len(multi))
	}
	for i := range multi {
		if ids[i] != multi[i] {
			t.Fatalf("resource_ids_json[%d] = %d, want %d", i, ids[i], multi[i])
		}
	}
	if len(detail.Events) != 1 {
		t.Fatalf("events = %d, want 1 (created)", len(detail.Events))
	}
}
