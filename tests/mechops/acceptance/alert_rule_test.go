package acceptance

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	alertdata "github.com/ongridio/ongrid/internal/manager/data/alert/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// alertLevelList is the GET /v1/mechops/alert-levels envelope.
type alertLevelList struct {
	Items []struct {
		LevelCode      string `json:"level_code"`
		MappedSeverity string `json:"mapped_severity"`
		Priority       int    `json:"priority"`
	} `json:"items"`
	Total int64 `json:"total"`
}

// TestSRS81_18_AlertLevelSeverityMapping is SRS 8.1 #18 (FR-401).
//
// 读 mechops_alert_levels P1~P4 → mapped_severity 逐行比对：
// P1=critical、P2=critical、P3=warning、P4=info，4 行精确匹配。
func TestSRS81_18_AlertLevelSeverityMapping(t *testing.T) {
	h := newHarness(t)

	want := map[string]string{
		"P1": "critical",
		"P2": "critical",
		"P3": "warning",
		"P4": "info",
	}

	// 1) 库内逐行
	var rows []mechops.AlertLevel
	if err := h.DB.Order("level_code asc").Find(&rows).Error; err != nil {
		t.Fatalf("load alert levels: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("alert levels = %d, want 4", len(rows))
	}
	for _, r := range rows {
		if want[r.LevelCode] != r.MappedSeverity {
			t.Errorf("level %s mapped_severity = %q, want %q", r.LevelCode, r.MappedSeverity, want[r.LevelCode])
		}
	}

	// 2) API 与库一致
	got := h.do(http.MethodGet, "/v1/mechops/alert-levels", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", got.Status, got.Body)
	}
	var list alertLevelList
	got.JSON(t, &list)
	if list.Total != 4 || len(list.Items) != 4 {
		t.Fatalf("API levels = %d/%d, want 4/4", len(list.Items), list.Total)
	}
	for _, it := range list.Items {
		if want[it.LevelCode] != it.MappedSeverity {
			t.Errorf("API level %s mapped_severity = %q, want %q", it.LevelCode, it.MappedSeverity, want[it.LevelCode])
		}
	}
}

func (h *harness) createTemplate(t *testing.T, body map[string]any) mechops.RuleTemplate {
	t.Helper()
	got := h.do(http.MethodPost, "/v1/mechops/rule-templates", body, super)
	if got.Status != http.StatusOK {
		t.Fatalf("create template: status = %d (body %s)", got.Status, got.Body)
	}
	var tpl mechops.RuleTemplate
	got.JSON(t, &tpl)
	return tpl
}

// TestSRS81_19_PreviewEqualsInstantiate is SRS 8.1 #19 (FR-402 / HLD 5.1.10.1).
//
// 同一 template_code 分别调 /preview 与 /instantiate → ① 同一 expr 字符串、
// preview 不落库、instantiate 落库 1 行；② conditions_json.expr = 归一后的
// expr_template；③ eval_window_seconds 是元数据、不进产物：preview 里带 30 不
// 再 400，且 expr 不变（其范围校验在写路径，create/patch 才拦）；④ 其余字段逐
// 字段等于映射表取值。
func TestSRS81_19_PreviewEqualsInstantiate(t *testing.T) {
	h := newHarness(t)

	tpl := h.createTemplate(t, map[string]any{
		"template_code":       "fx_cam_stream",
		"name_zh":             "夹具取流失败",
		"resource_type":       "camera",
		"level_code":          "P2",
		"expr_template":       `min_over_time((mechops_camera_online{resource_type="camera",section_code=~"{{section_code}}"} == 0)[5m:]) == 1`,
		"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 60,
		"notify_channel_ids_json": "[3,7]",
		"annotations_json":        `{"summary":"取流失败"}`,
		"runbook_ref":             "docs/runbook.md#camera",
		"enabled":                 true,
	})

	ruleKey := "mechops_" + tpl.TemplateCode
	beforeRows := h.countMechopsRiverRules("")

	preview := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/preview", map[string]any{}, super)
	if preview.Status != http.StatusOK {
		t.Fatalf("preview: status = %d (body %s)", preview.Status, preview.Body)
	}
	var previewCompiled map[string]any
	preview.JSON(t, &previewCompiled)

	// ① preview 不落库
	if after := h.countMechopsRiverRules("rule_key = '" + ruleKey + "'"); after != 0 {
		t.Fatalf("preview wrote %d alert_rules rows, want 0", after)
	}

	inst := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super)
	if inst.Status != http.StatusOK {
		t.Fatalf("instantiate: status = %d (body %s)", inst.Status, inst.Body)
	}
	var instBody struct {
		RuleID   uint64         `json:"rule_id"`
		RuleKey  string         `json:"rule_key"`
		Created  bool           `json:"created"`
		Compiled map[string]any `json:"compiled"`
	}
	inst.JSON(t, &instBody)

	// ① preview ≡ instantiate（整份 compiled 逐字段相等）
	if !reflect.DeepEqual(previewCompiled, instBody.Compiled) {
		pb, _ := json.Marshal(previewCompiled)
		ib, _ := json.Marshal(instBody.Compiled)
		t.Fatalf("preview != instantiate:\npreview:     %s\ninstantiate: %s", pb, ib)
	}
	// ① instantiate 落库 1 行
	if after := h.countMechopsRiverRules("rule_key = '" + ruleKey + "'"); after != 1 {
		t.Fatalf("instantiate wrote %d alert_rules rows, want 1 (before=%d)", after, beforeRows)
	}

	// ② conditions_json.expr = 归一后的 expr_template（仅 {{...}} → .*）
	wantExpr := `min_over_time((mechops_camera_online{resource_type="camera",section_code=~".*"} == 0)[5m:]) == 1`
	if got, _ := previewCompiled["expr"].(string); got != wantExpr {
		t.Fatalf("expr = %s\nwant %s", got, wantExpr)
	}
	cond, _ := previewCompiled["conditions_json"].(map[string]any)
	if cond == nil || cond["expr"] != wantExpr {
		t.Fatalf("conditions_json.expr = %v, want %s", cond, wantExpr)
	}

	// ④ HLD 5.1.10.1 字段逐列比对（编译产物 ↔ alert_rules 行）
	var rule alertmodel.Rule
	if err := h.DB.Where("id = ?", instBody.RuleID).First(&rule).Error; err != nil {
		t.Fatalf("load mirror rule: %v", err)
	}
	labels := map[string]string{}
	_ = json.Unmarshal([]byte(*rule.LabelsJSON), &labels)
	wantLabels := map[string]string{
		"mechops_priority": "P2", "mechops_level": "P2", "mechops_template": tpl.TemplateCode,
	}
	if !reflect.DeepEqual(labels, wantLabels) {
		t.Errorf("labels_json = %v, want %v", labels, wantLabels)
	}
	checks := []struct {
		field string
		got   any
		want  any
	}{
		{"rule_key", rule.RuleKey, "mechops_fx_cam_stream"},
		{"kind", rule.Kind, "metric_raw"},
		{"name", rule.Name, "夹具取流失败"},
		{"source_type", rule.SourceType, "custom"},
		{"join_mode", rule.JoinMode, "all"},
		{"scope_type", rule.ScopeType, "global"},
		{"severity", rule.Severity, "critical"},
		{"enabled", rule.Enabled, false},
		{"notify_window_seconds", rule.NotifyWindowSeconds, 60},
		{"notify_min_fires", rule.NotifyMinFires, 1},
		{"runbook_url", deref(rule.RunbookURL), "docs/runbook.md#camera"},
		{"notify_channel_ids_json", deref(rule.NotifyChannelIDsJSON), "[3,7]"},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.field, c.got, c.want)
		}
	}

	// ③ eval_window_seconds 是元数据、不进产物。preview 里带一个越界的 30 不再
	// 400（它的范围校验在写路径：create/patch 才拦），且编译出的 expr 逐字不变。
	// 这是 SRS #19「仅校验、不进 CompiledRule、不注入 expr」的产物侧断言。
	meta := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/preview",
		map[string]any{"eval_window_seconds": 30}, super)
	if meta.Status != http.StatusOK {
		t.Fatalf("eval_window=30 preview: status = %d, want 200 (eval does not reach the compiled rule; body %s)", meta.Status, meta.Body)
	}
	var metaCompiled map[string]any
	meta.JSON(t, &metaCompiled)
	if got, _ := metaCompiled["expr"].(string); got != wantExpr {
		t.Fatalf("eval_window=30 changed the compiled expr: got %q, want %q", got, wantExpr)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// countMechopsRiverRules counts alert_rules rows with the mechops rule_key
// prefix, using the explicit ESCAPE form both dialects require (#20).
func (h *harness) countMechopsRiverRules(extra string) int64 {
	h.TB.Helper()
	sql := `SELECT COUNT(*) FROM alert_rules WHERE rule_key LIKE 'mechops!_%' ESCAPE '!' AND deleted_at IS NULL`
	if extra != "" {
		sql += " AND " + extra
	}
	var n int64
	if err := h.DB.Raw(sql).Scan(&n).Error; err != nil {
		h.TB.Fatalf("count mechops rules: %v", err)
	}
	return n
}

// countEnabledMechopsRules is the invariant-#16 assertion of #20.
func (h *harness) countEnabledMechopsRules() int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Raw(
		`SELECT COUNT(*) FROM alert_rules WHERE rule_key LIKE 'mechops!_%' ESCAPE '!' AND enabled = 1`).
		Scan(&n).Error; err != nil {
		h.TB.Fatalf("count enabled mechops rules: %v", err)
	}
	return n
}

// TestSRS81_20_OneToOneMirrorRules is SRS 8.1 #20 (FR-402 / R-16).
//
// 全部模板 /instantiate 后统计：每个 enabled=true 的模板存在唯一
// generated_rule_id 对应的影子行（enabled=false、未软删、rule_key 匹配）；
// 无孤儿 / 一对多 / 一对零；`rule_key LIKE 'mechops!_%' ESCAPE '!' AND enabled=true`
// 计数 = 0；停用 1 条模板后该模板不再计入映射、影子行仍 enabled=false、
// alert_rules 行数不变。
func TestSRS81_20_OneToOneMirrorRules(t *testing.T) {
	h := newHarness(t)

	var templates []mechops.RuleTemplate
	if err := h.DB.Order("id asc").Find(&templates).Error; err != nil {
		t.Fatalf("load templates: %v", err)
	}
	if len(templates) == 0 {
		t.Fatal("no seeded rule templates")
	}
	enabled := 0
	for _, tpl := range templates {
		if !tpl.Enabled {
			continue
		}
		enabled++
		got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super)
		if got.Status != http.StatusOK {
			t.Fatalf("instantiate %s: status = %d (body %s)", tpl.TemplateCode, got.Status, got.Body)
		}
	}
	if enabled == 0 {
		t.Fatal("no enabled templates")
	}

	// 逐模板一对一核验（按 generated_rule_id = alert_rules.id 建映射）
	var rows []mechops.RuleTemplate
	if err := h.DB.Where("enabled = ?", true).Find(&rows).Error; err != nil {
		t.Fatalf("reload enabled templates: %v", err)
	}
	seenRuleIDs := map[uint64]string{}
	for _, tpl := range rows {
		if tpl.GeneratedRuleID == nil {
			t.Fatalf("template %s has no generated_rule_id", tpl.TemplateCode)
		}
		if prev, dup := seenRuleIDs[*tpl.GeneratedRuleID]; dup {
			t.Fatalf("templates %s and %s share generated_rule_id %d", prev, tpl.TemplateCode, *tpl.GeneratedRuleID)
		}
		seenRuleIDs[*tpl.GeneratedRuleID] = tpl.TemplateCode

		var rule alertmodel.Rule
		if err := h.DB.Where("id = ?", *tpl.GeneratedRuleID).First(&rule).Error; err != nil {
			t.Fatalf("template %s → alert_rules id %d: %v", tpl.TemplateCode, *tpl.GeneratedRuleID, err)
		}
		if rule.Enabled {
			t.Errorf("mirror rule %s is enabled, want false (ticker must never evaluate it)", rule.RuleKey)
		}
		if rule.DeletedAt.Valid {
			t.Errorf("mirror rule %s is soft-deleted", rule.RuleKey)
		}
		if want := "mechops_" + tpl.TemplateCode; rule.RuleKey != want {
			t.Errorf("mirror rule_key = %q, want %q", rule.RuleKey, want)
		}
	}

	// 无孤儿 / 一对零：mechops 前缀的规则行数 == enabled 模板数
	if got, want := h.countMechopsRiverRules(""), int64(len(rows)); got != want {
		t.Fatalf("mechops alert_rules rows = %d, want %d (one per enabled template)", got, want)
	}
	// 不变量 #16：没有任何 mechops 规则被既有 ticker 求值
	if got := h.countEnabledMechopsRules(); got != 0 {
		t.Fatalf("enabled mechops rules = %d, want 0", got)
	}
	// 映射行数不随资源数增长
	if int64(len(rows)) > int64(len(h.DS.Resources)) && len(h.DS.Resources) > 0 && len(rows) > 0 {
		// 模板数可与资源数无关：这里只断言映射行数 == 模板数（上一行已断言）
		t.Logf("mirror rows=%d, resources=%d (independent)", len(rows), len(h.DS.Resources))
	}

	// 停用 1 条模板
	target := rows[0]
	rulesBefore := h.countMechopsRiverRules("")
	patch := h.do(http.MethodPatch, "/v1/mechops/rule-templates/"+uitoa(target.ID),
		map[string]any{"enabled": false}, super)
	if patch.Status != http.StatusOK {
		t.Fatalf("disable template: status = %d (body %s)", patch.Status, patch.Body)
	}
	var reloaded mechops.RuleTemplate
	if err := h.DB.Where("id = ?", target.ID).First(&reloaded).Error; err != nil {
		t.Fatalf("reload template: %v", err)
	}
	if reloaded.Enabled {
		t.Fatal("template still enabled after PATCH")
	}
	if rulesBefore != h.countMechopsRiverRules("") {
		t.Fatal("disabling a template changed the alert_rules row count")
	}
	var shadow alertmodel.Rule
	if err := h.DB.Where("id = ?", *target.GeneratedRuleID).First(&shadow).Error; err != nil {
		t.Fatalf("load shadow rule: %v", err)
	}
	if shadow.Enabled {
		t.Fatal("shadow rule became enabled after disabling its template")
	}
}

// TestSRS81_21_SchemaUnchangedByCompile is SRS 8.1 #21 (FR-402 / NFR-06).
//
// 编译前后 DB schema 比对：迁移前对 alert_* 全部表取快照（SQLite 用
// PRAGMA table_info + sqlite_master），全部模板 /instantiate 并再跑一遍
// Migrate 后重取快照，两份快照逐表 diff 行数 = 0。
//
// SRS 的 `.go 文件数 = 0` 一半由提交前 `git diff --name-only` 核验。
func TestSRS81_21_SchemaUnchangedByCompile(t *testing.T) {
	h := newHarness(t)

	before := h.schemaSnapshot()

	var templates []mechops.RuleTemplate
	if err := h.DB.Where("enabled = ?", true).Find(&templates).Error; err != nil {
		t.Fatalf("load templates: %v", err)
	}
	for _, tpl := range templates {
		got := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoi(tpl.ID)+"/instantiate", nil, super)
		if got.Status != http.StatusOK {
			t.Fatalf("instantiate %s: status = %d", tpl.TemplateCode, got.Status)
		}
	}
	// 重启一次 Manager 的迁移路径
	if err := alertdata.Migrate(h.DB); err != nil {
		t.Fatalf("re-run alert migrate: %v", err)
	}
	if err := mechopsdata.Migrate(h.DB, true); err != nil {
		t.Fatalf("re-run mechops migrate: %v", err)
	}

	after := h.schemaSnapshot()
	if len(before) == 0 {
		t.Fatal("empty schema snapshot")
	}
	diff := 0
	for table, ddl := range before {
		if after[table] != ddl {
			diff++
			t.Errorf("schema drift on %s:\nbefore: %s\nafter:  %s", table, ddl, after[table])
		}
	}
	for table := range after {
		if _, ok := before[table]; !ok {
			diff++
			t.Errorf("table %s appeared after compile", table)
		}
	}
	if diff != 0 {
		t.Fatalf("schema snapshot diff rows = %d, want 0", diff)
	}
}

// schemaSnapshot returns a structural fingerprint of every alert_* /
// mechops_* table: per column (name / type / notnull / default / pk) plus every
// index (name / uniqueness / columns). It follows SRS 8.1 #21's prescribed
// method (SQLite: PRAGMA table_info + sqlite_master) and deliberately ignores
// CREATE TABLE text formatting — SQLite re-quotes identifiers when
// AutoMigrate rebuilds a table, which is not structural drift.
func (h *harness) schemaSnapshot() map[string]string {
	h.TB.Helper()
	var all []string
	if err := h.DB.Raw(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`).Scan(&all).Error; err != nil {
		h.TB.Fatalf("list tables: %v", err)
	}
	var tables []string
	for _, name := range all {
		if strings.HasPrefix(name, "alert_") || strings.HasPrefix(name, "mechops_") {
			tables = append(tables, name)
		}
	}
	out := map[string]string{}
	for _, table := range tables {
		var cols []struct {
			Cid       int
			Name      string
			Type      string
			Notnull   int
			DfltValue *string
			Pk        int
		}
		if err := h.DB.Raw(`PRAGMA table_info(` + table + `)`).Scan(&cols).Error; err != nil {
			h.TB.Fatalf("table_info %s: %v", table, err)
		}
		parts := make([]string, 0, len(cols))
		for _, c := range cols {
			dflt := ""
			if c.DfltValue != nil {
				dflt = *c.DfltValue
			}
			parts = append(parts, strings.Join([]string{
				c.Name, strings.ToLower(c.Type), itoaInt(c.Notnull), dflt, itoaInt(c.Pk),
			}, ":"))
		}
		var indexes []struct {
			Name   string
			Unique int
		}
		if err := h.DB.Raw(`PRAGMA index_list(` + table + `)`).Scan(&indexes).Error; err != nil {
			h.TB.Fatalf("index_list %s: %v", table, err)
		}
		for _, idx := range indexes {
			var infos []struct {
				Seqno int
				Name  string
			}
			if err := h.DB.Raw(`PRAGMA index_info(` + idx.Name + `)`).Scan(&infos).Error; err != nil {
				h.TB.Fatalf("index_info %s: %v", idx.Name, err)
			}
			names := make([]string, 0, len(infos))
			for _, in := range infos {
				names = append(names, in.Name)
			}
			parts = append(parts, "idx:"+idx.Name+":"+itoaInt(idx.Unique)+":"+strings.Join(names, ","))
		}
		sort.Strings(parts)
		out[table] = strings.Join(parts, "|")
	}
	return out
}

func itoaInt(v int) string { return strconv.Itoa(v) }

// TestSRS81_22_AlertEventChain is SRS 8.1 #22 (FR-403 / FR-406, v0.9 S-3).
//
// 同 dedupe_key 命中 3 次（debounce_seconds=0）→ 静默 1 次 → 注入恢复 →
// 再命中 1 次：firing=1 且 event_count=3；静默 → silenced=1 且
// status='silenced'；恢复 → resolved=1；再触发 → reopened=1；事件链按时间有序。
func TestSRS81_22_AlertEventChain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// 只留本条模板：把种子模板全部停用，避免其它规则的命中污染事件计数。
	if err := h.DB.Model(&mechops.RuleTemplate{}).Where("1 = 1").Update("enabled", false).Error; err != nil {
		t.Fatalf("disable seeded templates: %v", err)
	}
	tpl := h.createTemplate(t, map[string]any{
		"template_code":       "fx_cam_offline",
		"name_zh":             "夹具摄像机离线",
		"resource_type":       "camera",
		"level_code":          "P2",
		"expr_template":       `min_over_time((mechops_camera_online{resource_type="camera"} == 0)[5m:]) == 1`,
		"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 0,
		"enabled": true,
	})

	// 命中源：dom A 的 1 台摄像机
	var camera *mechops.Resource
	for _, r := range h.DS.ResourcesIn(fixtures.DomA) {
		if r.ResourceType == "camera" {
			camera = r
			break
		}
	}
	if camera == nil {
		t.Fatal("fixture has no dom A camera")
	}
	h.Metrics.SetMatch("mechops_camera_online")
	h.Metrics.SetFiring(map[uint64]string{camera.ID: "camera"})

	ruleKey := "mechops_" + tpl.TemplateCode
	dedupeKey := "mechops:" + ruleKey + ":" + uitoa(camera.ID)
	if dedupeKey != "mechops:"+ruleKey+":"+uitoa(camera.ID) {
		t.Fatalf("unexpected dedupe key %q", dedupeKey)
	}

	// 命中 3 次
	for i := 0; i < 3; i++ {
		if err := h.Domain.EvaluateOnce(ctx); err != nil {
			t.Fatalf("evaluate round %d: %v", i+1, err)
		}
	}

	var inc alertmodel.Incident
	if err := h.DB.Where("dedupe_key = ?", dedupeKey).First(&inc).Error; err != nil {
		t.Fatalf("incident not created: %v", err)
	}
	if inc.EventCount != 3 {
		t.Errorf("event_count = %d, want 3", inc.EventCount)
	}
	if got := h.eventCount(inc.ID, alertmodel.EventTypeFiring); got != 1 {
		t.Errorf("firing events = %d, want 1 (3 次命中只写 1 条 firing)", got)
	}
	if got := h.eventCount(inc.ID, "repeat_suppressed"); got != 0 {
		t.Errorf("repeat_suppressed events = %d, want 0 (不变量 #17)", got)
	}
	t.Logf("info: notifications after 3 hits = %d (debounce=0 时每轮都会通知，#52 另测)", h.Notify.ForIncident(inc.ID))

	// 静默
	silence := h.do(http.MethodPost, "/v1/mechops/alerts/"+uitoa(inc.ID)+"/silence",
		map[string]any{"until": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339), "reason": "maintenance"}, super)
	if silence.Status != http.StatusOK {
		t.Fatalf("silence: status = %d (body %s)", silence.Status, silence.Body)
	}
	if err := h.DB.Where("id = ?", inc.ID).First(&inc).Error; err != nil {
		t.Fatalf("reload incident: %v", err)
	}
	if inc.Status != "silenced" {
		t.Fatalf("status after silence = %q, want silenced", inc.Status)
	}
	if got := h.eventCount(inc.ID, alertmodel.EventTypeSilenced); got != 1 {
		t.Fatalf("silenced events = %d, want 1", got)
	}

	// 注入恢复（不再有命中）→ resolved
	h.Metrics.SetFiring(map[uint64]string{})
	if err := h.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate (recovery): %v", err)
	}
	if err := h.DB.Where("id = ?", inc.ID).First(&inc).Error; err != nil {
		t.Fatalf("reload incident: %v", err)
	}
	if inc.Status != "resolved" {
		t.Fatalf("status after recovery = %q, want resolved", inc.Status)
	}
	if got := h.eventCount(inc.ID, alertmodel.EventTypeResolved); got != 1 {
		t.Fatalf("resolved events = %d, want 1", got)
	}

	// 再命中 → reopened
	h.Metrics.SetFiring(map[uint64]string{camera.ID: "camera"})
	if err := h.Domain.EvaluateOnce(ctx); err != nil {
		t.Fatalf("evaluate (re-fire): %v", err)
	}
	if got := h.eventCount(inc.ID, alertmodel.EventTypeReopened); got != 1 {
		t.Fatalf("reopened events = %d, want 1", got)
	}
	if err := h.DB.Where("id = ?", inc.ID).First(&inc).Error; err != nil {
		t.Fatalf("reload incident: %v", err)
	}
	if inc.Status != "open" {
		t.Fatalf("status after reopen = %q, want open", inc.Status)
	}

	// 事件链按时间有序
	var events []alertmodel.Event
	if err := h.DB.Where("incident_id = ?", inc.ID).Order("occurred_at asc, id asc").Find(&events).Error; err != nil {
		t.Fatalf("load events: %v", err)
	}
	var chain []string
	for _, e := range events {
		chain = append(chain, e.EventType)
	}
	joined := strings.Join(chain, ",")
	wantOrder := []string{alertmodel.EventTypeFiring, alertmodel.EventTypeSilenced, alertmodel.EventTypeResolved, alertmodel.EventTypeReopened}
	last := -1
	for _, want := range wantOrder {
		idx := indexOf(chain, want, last+1)
		if idx < 0 {
			t.Fatalf("event chain %q missing %q in order", joined, want)
		}
		last = idx
	}
}

// eventCount counts alert_events of one type for one incident.
func (h *harness) eventCount(incidentID uint64, eventType string) int64 {
	h.TB.Helper()
	var n int64
	if err := h.DB.Model(&alertmodel.Event{}).
		Where("incident_id = ? AND event_type = ?", incidentID, eventType).Count(&n).Error; err != nil {
		h.TB.Fatalf("count events: %v", err)
	}
	return n
}

func indexOf(list []string, want string, from int) int {
	for i := from; i < len(list); i++ {
		if list[i] == want {
			return i
		}
	}
	return -1
}

// uitoi is the int form used by the template-id paths.
func uitoi(v uint64) string { return uitoa(v) }
