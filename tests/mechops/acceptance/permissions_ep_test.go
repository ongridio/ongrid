package acceptance

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	edgebiz "github.com/ongridio/ongrid/internal/manager/biz/edge"
	edgestore "github.com/ongridio/ongrid/internal/manager/data/edge/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	edgemodel "github.com/ongridio/ongrid/internal/manager/model/edge"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/passwd"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// SRS 8.1 #37 — VP-7: unregistered Edge identity
// ---------------------------------------------------------------------------

// TestSRS81_37_UnregisteredEdgeIsRejected is SRS 8.1 #37 (FR-703 / VP-7).
//
// 触发面说明（v0.9 传输层现实）：`write_mechops_secrets`（Manager→Edge）与
// `get_plugin_configs`（Edge→Manager）都是 **tunnel RPC**，Manager 侧没有对应
// HTTP 端点；唯一的 Edge 侧 HTTP 边界 `/internal/auth/edge-verify` 返回
// text/plain `unauthorized`，不带 `code` 字段。所以 SRS 原文的
// 「HTTP 401 + code=mechops.unauthenticated」在 v0.9 上不可满足 —— 拒绝发生在
// **拨号期**，不在 HTTP 层。
//
// 真正的门在这里（`frontierbound.Install` 的 GetEdgeID 回调）：
//
//	Meta(access_key, secret) → EdgeAuthenticator.Authenticate → 失败即拒连
//
// 拒连之后任何 RPC handler 都不会被调用，所以「未注册 Edge 拿不到 secrets、
// Manager 侧 secrets 零新增」由这道门保证。本用例断言这道门的三个面：
// ① 未注册 access key → ErrUnauthorized；② 已注册但密钥错 → ErrUnauthorized
// （不得因 access key 存在而放行）；③ 正向对照：正确的凭据必须通过。
func TestSRS81_37_UnregisteredEdgeIsRejected(t *testing.T) {
	ctx := context.Background()

	// ---- 子用例 1：mechops 域自身在无身份时必须回 401 + mechops.unauthenticated ----
	t.Run("mechops auth boundary", func(t *testing.T) {
		h := newHarnessWith(t, fixtures.SectionABOptions())
		got := h.do(http.MethodGet, "/v1/mechops/resources", nil, unauthenticated)
		if got.Status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body %.200s)", got.Status, got.Body)
		}
		var env errorEnvelope
		got.JSON(t, &env)
		if env.Code != "mechops.unauthenticated" {
			t.Fatalf("code = %q, want mechops.unauthenticated", env.Code)
		}
	})

	// ---- 子用例 2：隧道握手期的边缘身份校验（VP-7 的实际拒绝点）----
	t.Run("tunnel handshake rejects unregistered edge", func(t *testing.T) {
		// 空库 + 两套 schema（mechops 用于统计凭据载体，edge 用于注册表）。
		db := fixtures.OpenSQLiteUnseeded(t)
		if err := mechopsdata.Migrate(db, true); err != nil {
			t.Fatalf("migrate mechops: %v", err)
		}
		if err := edgestore.Migrate(db); err != nil {
			t.Fatalf("migrate edge: %v", err)
		}
		repo := edgestore.NewRepo(db)

		const (
			registeredKey    = "fx-ak-registered"
			registeredSecret = "fx-secret-of-registered-edge"
			unknownKey       = "fx-ak-not-in-edges-table"
		)
		hash, err := passwd.Hash(registeredSecret)
		if err != nil {
			t.Fatalf("hash secret: %v", err)
		}
		registered := &edgemodel.Edge{
			Name: registeredKey, AccessKeyID: registeredKey, SecretKeyHash: hash,
		}
		if err := repo.Create(ctx, registered); err != nil {
			t.Fatalf("create registered edge: %v", err)
		}

		authn := edgebiz.NewAccessKeyAuthenticator(repo, nil)

		var targetsBefore int64
		if err := db.Model(&mechops.CollectTarget{}).Count(&targetsBefore).Error; err != nil {
			t.Fatalf("count collect targets: %v", err)
		}

		// ① 未注册的 access key（= 假 Edge 的 AsUnregistered 模式）
		if sess, err := authn.Authenticate(ctx, unknownKey, registeredSecret); !errors.Is(err, errs.ErrUnauthorized) {
			t.Fatalf("未注册 access key 的握手结果 = (%+v, %v)，want errs.ErrUnauthorized", sess, err)
		}
		// ② 已注册但密钥错 —— access key 存在不等于身份成立
		if sess, err := authn.Authenticate(ctx, registeredKey, "wrong-secret"); !errors.Is(err, errs.ErrUnauthorized) {
			t.Fatalf("密钥错误的握手结果 = (%+v, %v)，want errs.ErrUnauthorized", sess, err)
		}
		// ③ 空凭据不得被当成匿名放行
		if sess, err := authn.Authenticate(ctx, "", ""); !errors.Is(err, errs.ErrUnauthorized) {
			t.Fatalf("空凭据的握手结果 = (%+v, %v)，want errs.ErrUnauthorized", sess, err)
		}
		// ④ 正向对照：合法凭据必须通过，否则前三条是「全拒绝」的空断言
		sess, err := authn.Authenticate(ctx, registeredKey, registeredSecret)
		if err != nil {
			t.Fatalf("已注册 Edge 的合法凭据被拒：%v（正向对照失败，前三条断言无意义）", err)
		}
		if sess.EdgeID != registered.ID {
			t.Fatalf("会话 EdgeID = %d, want %d", sess.EdgeID, registered.ID)
		}

		// ⑤ 拒绝发生在拨号期 ⇒ 没有任何 RPC 被分发 ⇒ 凭据载体零新增
		var targetsAfter int64
		if err := db.Model(&mechops.CollectTarget{}).Count(&targetsAfter).Error; err != nil {
			t.Fatalf("count collect targets: %v", err)
		}
		if targetsAfter != targetsBefore {
			t.Fatalf("未注册 Edge 的握手尝试写入了 %d 行 collect target（want 0）",
				targetsAfter-targetsBefore)
		}
	})
}

// ---------------------------------------------------------------------------
// SRS 8.1 #38 — viewer cannot call a mutating endpoint
// ---------------------------------------------------------------------------

// TestSRS81_38_ViewerCannotMutate is SRS 8.1 #38 (FR-702).
//
// 用 viewer token 直调变更端点 POST /resource-types（前端按钮已隐藏）→
// 403 mechops.forbidden（按钮隐藏不替代服务端鉴权）；denied 行 =1。
func TestSRS81_38_ViewerCannotMutate(t *testing.T) {
	h := newHarness(t)

	var before int64
	h.DB.Model(&mechops.ResourceType{}).Count(&before)
	deniedBefore := h.deniedCount()

	got := h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
		"name": "viewer_attempt", "display_name_zh": "越权尝试",
		"display_name_en": "Viewer Attempt", "category": "it_infra",
	}, viewer)

	if got.Status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %.200s)", got.Status, got.Body)
	}
	var env errorEnvelope
	got.JSON(t, &env)
	if env.Code != "mechops.forbidden" {
		t.Fatalf("code = %q, want mechops.forbidden", env.Code)
	}
	var after int64
	h.DB.Model(&mechops.ResourceType{}).Count(&after)
	if after != before {
		t.Fatalf("resource types %d → %d, a refused write must not persist", before, after)
	}
	if got := h.deniedCount() - deniedBefore; got != 1 {
		t.Fatalf("denied audit rows +%d, want +1", got)
	}
}

// TestPermissionsMePayload is an auxiliary assertion (NOT an SRS 8.1 row): the
// SPA menu is gated by /permissions/me, so its shape and per-caller content are
// worth locking down while the permission surface is frozen at 32 obj:acts.
func TestPermissionsMePayload(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())

	type menuItem struct {
		Key      string `json:"key"`
		Path     string `json:"path"`
		ObjAct   string `json:"obj_act"`
		CanRead  bool   `json:"can_read"`
		CanWrite bool   `json:"can_write"`
	}
	type payload struct {
		Doms []string   `json:"doms"`
		Objs []string   `json:"objs"`
		Menu []menuItem `json:"menu"`
	}

	// viewerObjs 是 SRS 5.4 权限矩阵 V 列的全部 ✓ 项（11 个只读 obj:act），
	// 加 S0 的 mechops:fa:list（FR-104：功能体对 A/D/S/V/F 全部可读），
	// 加 T-34 的 mechops:inspection:list（巡检计划与报告对 V 可读）。
	// 注意：`Allowed()` 在 casbin 无策略时走 roleFallback，所以"没有 mechops
	// dom 的 viewer"依然能看到只读菜单 —— 这是 FR-702 的口径，不是越权。
	// T-51 追加 mechops:spare:list 与 mechops:knowledge:list（V 列 +2，零减）。
	// PRD-001 §2.4：V 列去掉 audit:list（M9 平台管理「—」）、加上 h5:use
	// （M8「只读」—— 她因此能进 H5、能扫码看设备卡；写面仍 403，因为
	// orders:write / inspection:write 她都没有）。仍是 15 项，wantObjs 不变。
	viewerObjs := []string{
		"mechops:types:list", "mechops:sites:list", "mechops:resources:list",
		"mechops:collect:list", "mechops:status:list", "mechops:alerts:list",
		"mechops:diagnosis:list", "mechops:orders:list", "mechops:h5:use",
		"mechops:views:list", "mechops:screen:view", "mechops:fa:list",
		"mechops:inspection:list", "mechops:spare:list", "mechops:knowledge:list",
	}

	cases := []struct {
		name    string
		caller  caller
		wantDom []string
		// wantObjs is the expected obj:act count.
		//
		// T-51: the closed surface is 45 keys (44 + alerts:export, which P0-3.1
		// split out of the borrowed alerts:list), so the count is 45 wherever
		// casbin says yes (superuser short-circuit, or the fixture's per-dom
		// grant) and the matrix column size where the role bridge answers (the
		// viewer, who holds no dom). 30 would be the S column, but S never gets
		// there in this fixture.
		wantObjs int
		// readOnlyMeans every menu item must report can_write=false.
		readOnly bool
	}{
		// A caller whose dom resolves through casbin (the fixture's FakeIAM grants
		// every obj:act on a dom the user belongs to) sees the whole 45-key
		// surface; only callers that fall through to the role bridge (the viewer
		// here, who has no dom at all) resolve the matrix column.
		{"superuser", super, []string{fixtures.DomA, fixtures.DomB}, 45, false},
		{"section operator", sectionA, []string{fixtures.DomA}, 45, false},
		{"foreign section", sectionB, []string{fixtures.DomB}, 45, false},
		{"viewer", viewer, nil, len(viewerObjs), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := h.do(http.MethodGet, "/v1/mechops/permissions/me", nil, tc.caller)
			if got.Status != http.StatusOK {
				t.Fatalf("status = %d (body %.200s)", got.Status, got.Body)
			}
			var p payload
			got.JSON(t, &p)
			// 18 entries: the ten original pages, /mechops/sites and /mechops/rules
			// (which the SPA sidebar already linked to while /permissions/me had
			// no entry for them), the T-43 adds (contracts / functional-assets /
			// spare / ledger-checks / types), plus the 2 T-56/T-24 adds — h5
			// (现场端) and inspection (现场巡检). The count is asserted here rather
			// than derived from len(p.Menu) so that "someone added a menu and forgot
			// the client" still fails loudly.
			//
			// T-51 does not add a menu entry: performance/settings have no endpoint
			// yet, and a menu entry on a key with no endpoint is a dead link
			// (design §十 15).
			//
			// T-52 adds the 19th: /mechops/settings. Its key is
			// `mechops:settings:write` — the settings domain has **no read key**
			// (the surface is frozen at 45), and the page's own GET /settings is
			// guarded by that same key. So "entry visible == page opens" still
			// holds literally; what does not hold is the proxy "a menu obj_act is
			// always a read-bucket key", which is why the entry is registered in
			// menuWriteKeyAsReadKey (biz/mechops/permissions_uc.go) with a reason.
			// Only mechops_admin holds the key, so no role loses a readable page.
			//
			// T-45 adds the 20th: /mechops/knowledge. 与备件线"不加菜单"的结论
			// 相反，理由不同 —— 备件线没有页面，加了就是死入口；知识线有最小页
			// （检索框 + 引用 + 拒答态），而 FR-602 的验收项「引用可点击」必须有
			// 一个能点的界面，否则验收人只能自己拼 URL。
			//
			// 门禁键是 mechops:knowledge:list（五角色全给）：D/S/V 直接可见可
			// 打开，A 额外看得到写按钮；F 被侧栏白名单裁掉（现场端在手机上），
			// 但仍能直连该 URL。
			//
			// T-54 adds the 21st and 22nd: /mechops/performance 与 /mechops/reports
			// （绩效评价 + 周期报表）。这两条把计数从 20 抬到 22：本文件是**旧**
			// 计数点，T-54 落地时漏改，网关在 main 上一直红着。计数只说明"数量"，
			// 「多出来的两条恰好是那两条、且 obj_act 都是 mechops:performance:list、
			// can_write 恒 false」由 biz/mechops/qa_t54_menu_test.go 的
			// TestQAT54MenuGrewByExactlyThePerformanceAndReportsPages 钉住。
			// 这里同步成 22，断言强度不变（仍然是"写死的数字，不是 len 派生"）。
			if len(p.Menu) != 22 {
				t.Fatalf("menu items = %d, want 22", len(p.Menu))
			}
			for _, m := range p.Menu {
				if m.Key == "" || m.ObjAct == "" || m.Path == "" {
					t.Fatalf("incomplete menu item: %+v", m)
				}
				if !contains(fixtures.ObjActs, m.ObjAct) {
					t.Fatalf("menu %s gates on unknown obj:act %q", m.Key, m.ObjAct)
				}
			}
			// Every entry that a SPA page navigates to by URL must name the same
			// obj:act its route guard evaluates, otherwise "the menu entry is
			// visible" and "the page can load" become two different questions:
			//   sites          → GET /sites            (routes.go:60)
			//   rules          → GET /rule-templates   (routes.go:101)
			//   overview       → GET /status/overview  (routes.go:94) — the overview
			//                    page never calls a views:* endpoint, so gating it on
			//                    mechops:views:list was wrong. All four built-in
			//                    roles hold both keys, so this is invisible to them
			//                    and only matters for fine-grained casbin grants.
			// A path the payload omits is a menu entry the SPA cannot gate at all.
			for path, wantObjAct := range map[string]string{
				"/mechops/sites":    "mechops:sites:list",
				"/mechops/rules":    "mechops:alerts:list",
				"/mechops/overview": "mechops:status:list",
			} {
				found := false
				for _, m := range p.Menu {
					if m.Path != path {
						continue
					}
					found = true
					if m.ObjAct != wantObjAct {
						t.Fatalf("menu %s gates on %q, want %q", path, m.ObjAct, wantObjAct)
					}
				}
				if !found {
					t.Fatalf("menu is missing %s", path)
				}
			}
			if len(p.Objs) != tc.wantObjs {
				t.Fatalf("objs = %d (%v), want %d", len(p.Objs), p.Objs, tc.wantObjs)
			}
			// The overview entry moved from mechops:views:list to
			// mechops:status:list. Every built-in caller in this table must still
			// see it (operator/section/viewer all hold mechops:status:list in the
			// role bridge, a superuser resolves every key) — the change is only
			// meant to be observable under fine-grained casbin grants.
			overviewReadable := false
			for _, m := range p.Menu {
				if m.Path == "/mechops/overview" && m.CanRead {
					overviewReadable = true
				}
			}
			if !overviewReadable {
				t.Fatalf("%s can no longer read /mechops/overview: the key change must be a no-op for built-in roles", tc.name)
			}
			if tc.wantDom != nil && strings.Join(p.Doms, ",") != strings.Join(tc.wantDom, ",") {
				t.Fatalf("doms = %v, want %v", p.Doms, tc.wantDom)
			}
			if tc.readOnly {
				for _, want := range viewerObjs {
					if !contains(p.Objs, want) {
						t.Fatalf("viewer is missing read obj:act %q (SRS 5.4 V 列)", want)
					}
				}
				for _, m := range p.Menu {
					if m.CanWrite {
						t.Fatalf("viewer menu %s reports can_write=true", m.Key)
					}
				}
			}
		})
	}
}

// TestExtensionPointsCatalogue is an auxiliary assertion (NOT an SRS 8.1 row):
// EP-1..EP-6 is the "zero Go changes" contract the front-end types page renders.
func TestExtensionPointsCatalogue(t *testing.T) {
	h := newHarness(t)

	got := h.do(http.MethodGet, "/v1/mechops/extension-points", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("status = %d (body %.200s)", got.Status, got.Body)
	}
	var payload struct {
		Items []struct {
			Key         string `json:"key"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"items"`
		Total int `json:"total"`
	}
	got.JSON(t, &payload)
	if payload.Total != 6 || len(payload.Items) != 6 {
		t.Fatalf("extension points = %d/%d, want 6", len(payload.Items), payload.Total)
	}
	for i, ep := range payload.Items {
		want := "EP-" + itoaInt(i+1)
		if ep.Key != want {
			t.Fatalf("item %d key = %q, want %q", i, ep.Key, want)
		}
		if ep.Name == "" || ep.Description == "" {
			t.Fatalf("%s incomplete: %+v", ep.Key, ep)
		}
	}

	// PRD-001 §2.3.2：`GET /extension-points/skills` 已删除（FR-404 属二期），
	// 所以这里原本"技能清单 200"的断言改为**反向断言**：端点必须已经不存在
	// （404），否则"删端点"这件事会静默回滚。`GET /extension-points`（FR-906）
	// 上一段刚刚断言过 6 条，仍然在。
	if skills := h.do(http.MethodGet, "/v1/mechops/extension-points/skills", nil, super); skills.Status == http.StatusOK {
		t.Fatalf("GET /extension-points/skills 已按 PRD-001 §2.3.2 下线，仍返回 200（body %.200s）", skills.Body)
	}
}

// ---------------------------------------------------------------------------
// SRS 8.1 #42 — adding a 10th device type is configuration only
// ---------------------------------------------------------------------------

// TestSRS81_42_TenthTypeIsConfigurationOnly is SRS 8.1 #42 (FR-901 / R-09).
//
// 仅配置新增第 10 类设备（目录 + 指标字典 + 规则模板）→ GET /resource-types
// total +1；新类型资源可查（=1）；alert_rules 新增 mechops_ 规则 =1
// （enabled=false）。`.go 文件数 =0` 是提交级断言，单测内不可判定；
// 「采集样本 ≥1」需要 Edge，记未验证。
func TestSRS81_42_TenthTypeIsConfigurationOnly(t *testing.T) {
	h := newHarness(t)

	before := h.do(http.MethodGet, "/v1/mechops/resource-types?page_size=200", nil, super)
	var beforeList resourceTypeList
	before.JSON(t, &beforeList)

	created := h.do(http.MethodPost, "/v1/mechops/resource-types", map[string]any{
		"name":              "ev_charger",
		"display_name_zh":   "充电桩",
		"display_name_en":   "EV Charger",
		"category":          "field_device",
		"icon_key":          "ev-charger",
		"status_source":     "edge_sample",
		"spec_schema_json":  `{"type":"object","properties":{"gun_no":{"type":"integer"}}}`,
		"subtype_defs_json": `["ac","dc"]`,
	}, super)
	if created.Status != http.StatusOK {
		t.Fatalf("create type: status = %d (body %.300s)", created.Status, created.Body)
	}

	after := h.do(http.MethodGet, "/v1/mechops/resource-types?page_size=200", nil, super)
	var afterList resourceTypeList
	after.JSON(t, &afterList)
	if afterList.Total != beforeList.Total+1 {
		t.Fatalf("total %d → %d, want +1", beforeList.Total, afterList.Total)
	}

	// 指标字典（配置驱动）
	metric := h.do(http.MethodPost, "/v1/mechops/metric-defs", map[string]any{
		"resource_type":   "ev_charger",
		"metric_name":     "mechops_ev_charger_gun_online",
		"source_field":    "gun_online",
		"value_type":      "boolean",
		"thresholds_json": `{"crit":0}`,
		"props_json":      "{}",
	}, super)
	if metric.Status != http.StatusOK {
		t.Fatalf("create metric: status = %d (body %.300s)", metric.Status, metric.Body)
	}
	// 指标字典行的 enabled 反映 createHonoringEnabled 的默认值取向（日志留证，
	// SRS #42 本身只要求"配置化新增"，不硬断言该列）。
	var metricEnabled bool
	if err := h.DB.Raw(`SELECT enabled FROM mechops_metric_defs WHERE metric_name = ?`,
		"mechops_ev_charger_gun_online").Scan(&metricEnabled).Error; err != nil {
		t.Fatalf("load metric def: %v", err)
	}
	t.Logf("info: 新建 metric_def.enabled = %v；新建 resource_type.enabled 见下方断言", metricEnabled)

	// 规则模板 + 实例化 → alert_rules 新增 1 条 mechops_ 规则
	tpl := h.createTemplate(t, map[string]any{
		"template_code":       "ev_charger_offline",
		"name_zh":             "充电桩离线",
		"resource_type":       "ev_charger",
		"level_code":          "P2",
		"expr_template":       `mechops_ev_charger_gun_online{resource_type="ev_charger"} == 0`,
		"eval_window_seconds": 300, "for_duration_seconds": 300, "debounce_seconds": 0,
		"enabled": true,
	})
	rulesBefore := h.countMechopsRiverRules("")
	inst := h.do(http.MethodPost, "/v1/mechops/rule-templates/"+uitoa(tpl.ID)+"/instantiate", nil, super)
	if inst.Status != http.StatusOK {
		t.Fatalf("instantiate: status = %d (body %.300s)", inst.Status, inst.Body)
	}
	if got := h.countMechopsRiverRules("") - rulesBefore; got != 1 {
		t.Fatalf("mechops alert_rules +%d, want +1", got)
	}
	var mirror mechopsMirrorRule
	if err := h.DB.Raw(
		`SELECT rule_key, enabled FROM alert_rules WHERE rule_key = ?`, "mechops_ev_charger_offline").
		Scan(&mirror).Error; err != nil {
		t.Fatalf("load mirror: %v", err)
	}
	if mirror.RuleKey != "mechops_ev_charger_offline" {
		t.Fatalf("mirror rule_key = %q", mirror.RuleKey)
	}
	// 影子规则必须 enabled=false（不变量 #16）。D-4 未修前这里会红。
	if mirror.Enabled {
		t.Errorf("mirror rule %s is enabled, want false (invariant #16 / D-4)", mirror.RuleKey)
	}

	// 新类型资源可查（=1）
	createdRes := h.do(http.MethodPost, "/v1/mechops/resources", map[string]any{
		"resource_code": "EV-0001",
		"name":          "1 号充电桩",
		"resource_type": "ev_charger",
		"subtype":       "dc",
		"site_id":       h.DS.DomAStationID,
		"labels_json":   "{}",
		"props_json":    `{"gun_no":1}`,
	}, super)
	if createdRes.Status != http.StatusOK {
		t.Fatalf("create resource of new type: status = %d (body %.300s)", createdRes.Status, createdRes.Body)
	}
	list := h.do(http.MethodGet, "/v1/mechops/resources?resource_type=ev_charger", nil, super)
	var rows resourceList
	list.JSON(t, &rows)
	if rows.Total != 1 {
		t.Fatalf("ev_charger resources = %d, want 1", rows.Total)
	}
	t.Log("未验证：采集样本 ≥1（需要真实 Edge 上报，测试 harness 无 Edge）")
}

type mechopsMirrorRule struct {
	RuleKey string
	Enabled bool
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
