package acceptance

// ---------------------------------------------------------------------------
// 验证什么：T-02 与 T-03 的**验收要点原文**，走完整 HTTP 栈（chi → obj:act 守卫
// → service → biz → store → SQLite），而不是 biz 层单点。
//
// 为什么工程师的测试没覆盖：
//   - T-02 的验收要点是「PRD 3.1 的 13 类全部可建；新 4 类可绑定协议；
//     ProtocolAllowed 对 13 类均返回非空」。工程师只加了
//     store/seed_catalog_s0_test.go（断言 seedTypes 的长度和 4 个新类型的协议
//     集合），没有任何一条用例真的**建出 13 个资源**。seed 表里写着 13 行，
//     不等于 POST /resources 能建出 13 类。
//   - T-03 的验收要点是「无有效契约时 POST /collect/targets（非 icmp）返回
//     409 mechops.no_contract」。工程师只在 biz 层断言了 error sentinel，
//     没有断言 HTTP 状态码与 code 字段——而 mapError 的分支顺序恰恰是这一层
//     才看得见的（ErrNoContract 必须排在 ErrConflict 之前，否则会被吞成
//     mechops.conflict）。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// requiredPropsJSON returns a props_json that satisfies the type's spec schema.
//
// Only business_app declares `required` fields in store/seed_catalog.go
// (system_code); every other type's schema is open. Supplying it here keeps the
// test honest: a 400 for a missing required field is the schema validator
// working, not the create path being broken.
func requiredPropsJSON(resourceType string) string {
	if resourceType == "business_app" {
		return `{"system_code":"T02"}`
	}
	return "{}"
}

// TestAllThirteenResourceTypesAreCreatable 是 T-02 验收要点的端到端版本：
// 13 类内置资源**逐类**经 POST /resources 建出来，每类都带上自己声明的
// subtype 与白名单内的协议。
func TestAllThirteenResourceTypesAreCreatable(t *testing.T) {
	h := newHarness(t)

	// 先证明目录本身是 13 类（不是 9 类，也不是 12 类）。
	got := h.do(http.MethodGet, "/v1/mechops/resource-types?page_size=100", nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("GET /resource-types: %d %s", got.Status, got.Body)
	}
	var list resourceTypeList
	got.JSON(t, &list)
	names := make([]string, 0, len(list.Items))
	for _, it := range list.Items {
		if it.Builtin {
			names = append(names, it.Name)
			if !it.Enabled {
				t.Errorf("内置类型 %q 未启用，无法建资源", it.Name)
			}
		}
	}
	sort.Strings(names)
	want := append([]string(nil), fixtures.ResourceTypeNames...)
	sort.Strings(want)
	if len(names) != len(want) {
		t.Fatalf("内置类型数 = %d (%v), want %d", len(names), names, len(want))
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("内置类型集合不符：\n got %v\nwant %v", names, want)
		}
	}
	t.Logf("目录侧确认：%d 类内置类型全部 builtin+enabled", len(names))

	// 再逐类真的建一个资源，并绑定该类型的默认协议。
	for _, typ := range fixtures.ResourceTypeNames {
		t.Run(typ, func(t *testing.T) {
			subtype := fixtures.SubtypeOf(typ, 0)
			protocol := fixtures.ProtocolByType[typ]
			body := map[string]any{
				"resource_code": "T02-" + typ,
				"name":          "T02 " + typ,
				"resource_type": typ,
				"subtype":       subtype,
				"site_id":       h.DS.DomAStationID,
				"protocol":      protocol,
				"props_json":    requiredPropsJSON(typ),
			}
			res := h.do(http.MethodPost, "/v1/mechops/resources", body, super)
			if res.Status != http.StatusOK {
				t.Fatalf("POST /resources (%s): %d %s", typ, res.Status, res.Body)
			}
			var created struct {
				ID             uint64 `json:"id"`
				ResourceType   string `json:"resource_type"`
				Subtype        string `json:"subtype"`
				Protocol       string `json:"protocol"`
				LifecycleState string `json:"lifecycle_state"`
				SiteCode       string `json:"site_code"`
			}
			res.JSON(t, &created)
			if created.ID == 0 {
				t.Fatal("创建成功但 id = 0")
			}
			if created.ResourceType != typ || created.Subtype != subtype || created.Protocol != protocol {
				t.Fatalf("回显不一致：type=%q subtype=%q protocol=%q", created.ResourceType, created.Subtype, created.Protocol)
			}
			// FR-102 新列的默认值必须对旧调用方安全（滚动发布）。
			if created.LifecycleState != "in_service" {
				t.Fatalf("lifecycle_state = %q, want in_service（FR-102 的加列默认值）", created.LifecycleState)
			}
			if created.SiteCode == "" {
				t.Fatal("site_code 未从站点反范式化")
			}
		})
	}
}

// TestContractGateReturns409OnCollectTarget 逐字复现 T-03 的验收要点：
// 「无有效契约时 POST /collect/targets（非 icmp）返回 409 mechops.no_contract」。
//
// 三步：
//  1. 建一个 lane_device 的 SNMP profile（该类型与协议在白名单内）；
//  2. 建一台 lane_device 资源，库里没有任何契约 → POST /collect/targets 必须 409 no_contract；
//  3. 登记一份 active 契约（3 条用例）后重试 → 200，并且 target 落库。
//
// 第 2 步是核心：它同时验证了 mapError 的分支顺序（ErrNoContract 必须排在
// 泛化的 ErrConflict 之前，否则 code 会退化成 mechops.conflict）。
func TestContractGateReturns409OnCollectTarget(t *testing.T) {
	h := newHarness(t)

	// 1) profile
	profBody := map[string]any{
		"profile_code":     "T03-LANE-SNMP",
		"name":             "T03 lane snmp",
		"resource_type":    "lane_device",
		"protocol":         "snmp",
		"adapter_key":      "snmp",
		"interval_seconds": 60,
		"timeout_ms":       3000,
		"retry_max":        1,
	}
	got := h.do(http.MethodPost, "/v1/mechops/collect/profiles", profBody, super)
	if got.Status != http.StatusOK {
		t.Fatalf("建 profile: %d %s", got.Status, got.Body)
	}
	var profile struct {
		ID uint64 `json:"id"`
	}
	got.JSON(t, &profile)

	// 2) 一台没有契约的设备
	resBody := map[string]any{
		"resource_code": "T03-LANE-1",
		"name":          "T03 车道控制器",
		"resource_type": "lane_device",
		"subtype":       "lane_controller",
		"site_id":       h.DS.DomAStationID,
		"protocol":      "snmp",
		"ip":            "10.20.30.40",
		"vendor":        "hw",
		"model":         "lane-x1",
		"props_json":    "{}",
	}
	got = h.do(http.MethodPost, "/v1/mechops/resources", resBody, super)
	if got.Status != http.StatusOK {
		t.Fatalf("建资源: %d %s", got.Status, got.Body)
	}
	var res struct {
		ID uint64 `json:"id"`
	}
	got.JSON(t, &res)

	targetBody := map[string]any{
		"edge_id":     h.DS.EdgeID,
		"profile_id":  profile.ID,
		"resource_id": res.ID,
	}
	got = h.do(http.MethodPost, "/v1/mechops/collect/targets", targetBody, super)
	if got.Status != http.StatusConflict {
		t.Fatalf("无契约时 POST /collect/targets = %d, want 409 (body %s)", got.Status, got.Body)
	}
	var env errorEnvelope
	got.JSON(t, &env)
	if env.Code != "mechops.no_contract" {
		t.Fatalf("code = %q, want mechops.no_contract（若为 mechops.conflict 说明 "+
			"mapError 的分支顺序把 FR-101 的专用码吞掉了）", env.Code)
	}
	t.Logf("T-03 验收要点满足：409 %s / %s", env.Code, env.Error)

	// 3) 登记契约后重试
	contractBody := map[string]any{
		"contract_code":             "DC-T03-LANE",
		"resource_type":             "lane_device",
		"vendor":                    "hw",
		"model":                     "lane-x1",
		"protocol":                  "snmp",
		"owner":                     "ops",
		"status":                    "active",
		"point_table_template_json": `{"points":[{"key":"antenna_read_rate"}]}`,
		"state_mapping_json":        `{"online":"online"}`,
		"test_cases_json": `[{"name":"a","input":"1","expected":"2"},` +
			`{"name":"b","input":"1","expected":"2"},{"name":"c","input":"1","expected":"2"}]`,
	}
	got = h.do(http.MethodPost, "/v1/mechops/data-contracts", contractBody, super)
	if got.Status != http.StatusOK {
		t.Fatalf("建契约: %d %s", got.Status, got.Body)
	}
	var contract struct {
		ID      uint64 `json:"id"`
		Version int    `json:"version"`
		Status  string `json:"status"`
	}
	got.JSON(t, &contract)
	if contract.Version != 1 || contract.Status != "active" {
		t.Fatalf("契约回显 version=%d status=%q, want 1/active", contract.Version, contract.Status)
	}

	got = h.do(http.MethodPost, "/v1/mechops/collect/targets", targetBody, super)
	if got.Status != http.StatusOK {
		t.Fatalf("有生效契约后 POST /collect/targets = %d, want 200 (body %s)", got.Status, got.Body)
	}

	// 4) 契约唯一键：同 (type,vendor,model,version) 再来一次 → 409 contract_conflict
	dupBody := map[string]any{}
	for k, v := range contractBody {
		dupBody[k] = v
	}
	dupBody["contract_code"] = "DC-T03-LANE-DUP"
	dupBody["version"] = 1
	got = h.do(http.MethodPost, "/v1/mechops/data-contracts", dupBody, super)
	if got.Status != http.StatusConflict {
		t.Fatalf("重复 (type,vendor,model,version) = %d, want 409 (body %s)", got.Status, got.Body)
	}
	got.JSON(t, &env)
	if env.Code != "mechops.contract_conflict" {
		t.Fatalf("code = %q, want mechops.contract_conflict", env.Code)
	}
	t.Logf("契约唯一键 409 满足：%s / %s", env.Code, env.Error)
}

// TestImportedRetiredAssetIsDisabled 是 T-04 retired 副作用闭环的端到端证据。
//
// 场景来自现场：批量补录已拆机设备时，CSV 里就是 lifecycle_state=retired。
// 这类行必须「生下来就是死的」—— 如果它 enabled 仍为 true，就会被采集与评估
// 循环继续采样、继续产生告警，而它同时已被排除在可用率分母之外：一台设备
// 看不见（不算进可用率）却一直在叫（仍然告警），且没有任何接口会提示。
//
// 为什么既要 POST 又要 PATCH：POST 覆盖「新建即退役」，PATCH 覆盖「幂等自环」
// (retired → retired)。修复前副作用只在 from != next 的分支里施加，于是两条
// 路径都漏 —— 补录进来的行带着 enabled=true，而运维唯一会做的纠正动作
// （再 PATCH 一次 retired）因为 from == next 直接返回 200，一次都不施加。
// 现在按**结果态**施加，两条路径都必须落到 enabled=false / status=retired。
//
// 三个断言分别在三个位置：POST 的响应体（前端渲染）、PATCH 后的 GET 回读
// （采样与告警只看库里的 enabled）。只断响应体不断库内，会把「响应改了、
// 库没改」漏过去；只断库内不断响应体，会把「库里对了、卡片仍显示启用中」漏过去。
func TestImportedRetiredAssetIsDisabled(t *testing.T) {
	h := newHarness(t)

	body := map[string]any{
		"resource_code":   "T04-RETIRED-IMPORT",
		"name":            "补录的退役摄像机",
		"resource_type":   "camera",
		"subtype":         "bullet",
		"site_id":         h.DS.DomAStationID,
		"protocol":        "onvif",
		"lifecycle_state": "retired",
		"props_json":      "{}",
	}
	got := h.do(http.MethodPost, "/v1/mechops/resources", body, super)
	if got.Status != http.StatusOK {
		t.Fatalf("导入 retired 资源: %d %s", got.Status, got.Body)
	}
	var res struct {
		ID      uint64 `json:"id"`
		Enabled bool   `json:"enabled"`
		Status  string `json:"status"`
	}
	got.JSON(t, &res)
	if res.ID == 0 {
		t.Fatal("id = 0")
	}
	// ① 创建响应本身就必须诚实：一个生下来就退役的设备不能回显 enabled=true，
	//    否则前端会渲染出「已退役但启用中」的自相矛盾卡片。
	if res.Enabled {
		t.Errorf("POST /resources 的响应 enabled=true（生下来就是 retired 的设备）。"+
			" 期望 false —— 响应必须与落库值一致。id=%d", res.ID)
	}
	if res.Status != "retired" {
		t.Errorf("POST /resources 的响应 status=%q, want retired", res.Status)
	}

	// ② 幂等自环 PATCH（from == to）也必须施加副作用 —— 这是运维唯一会做的
	//    「把这种行纠正过来」的动作。
	got = h.do(http.MethodPatch, "/v1/mechops/resources/"+itoa(res.ID)+"/lifecycle",
		map[string]any{"lifecycle_state": "retired", "reason": "补录退役"}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("PATCH lifecycle retired: %d %s", got.Status, got.Body)
	}

	// ③ 重新读回：库里的行必须 enabled=false / status=retired。采样与告警
	//    只看 enabled，所以这条决定了退役设备会不会继续被采集、继续叫。
	got = h.do(http.MethodGet, "/v1/mechops/resources/"+itoa(res.ID), nil, super)
	if got.Status != http.StatusOK {
		t.Fatalf("GET resource: %d %s", got.Status, got.Body)
	}
	var after struct {
		Enabled        bool   `json:"enabled"`
		Status         string `json:"status"`
		LifecycleState string `json:"lifecycle_state"`
	}
	got.JSON(t, &after)
	if after.Enabled || after.Status != "retired" {
		t.Errorf("退役设备仍可被采集/告警：enabled=%v status=%q lifecycle_state=%q。"+
			" 期望 enabled=false 且 status=retired。"+
			" 根因：retired 的副作用必须在**结果态**是 retired 时施加（含导入路径与幂等自环），"+
			" 而不是只在 from != next 时施加。",
			after.Enabled, after.Status, after.LifecycleState)
	}
}

// TestBulkImportOfRetiredRowsIsDisabled 覆盖 retired 副作用闭环的第三个入口：
// POST /resources/import。它和 POST /resources 是两个 handler，只测后者证明
// 不了前者 —— 而批量补录恰恰是 retired 脏行的主要来源（拆机设备整批回填），
// 也是「看不见但一直在叫」最典型的现场。
//
// 关键断言是「同一批里退役行被 disable、在役行不受影响」：只在批量场景才会
// 出现的错误是「整批被 disable」或「整批被跳过」，单条 POST 一条都测不出来。
func TestBulkImportOfRetiredRowsIsDisabled(t *testing.T) {
	h := newHarness(t)

	rows := []map[string]any{
		{
			"resource_code":   "T04-IMP-RET",
			"name":            "批量补录：已拆机",
			"resource_type":   "camera",
			"subtype":         "bullet",
			"site_id":         h.DS.DomAStationID,
			"protocol":        "onvif",
			"lifecycle_state": "retired",
			"props_json":      "{}",
		},
		{
			"resource_code":   "T04-IMP-LIVE",
			"name":            "批量补录：在役",
			"resource_type":   "camera",
			"subtype":         "bullet",
			"site_id":         h.DS.DomAStationID,
			"protocol":        "onvif",
			"lifecycle_state": "in_service",
			"props_json":      "{}",
		},
	}
	got := h.do(http.MethodPost, "/v1/mechops/resources/import", map[string]any{"rows": rows}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("POST /resources/import: %d %s", got.Status, got.Body)
	}
	var imported struct {
		Created int `json:"created"`
		Skipped int `json:"skipped"`
		Errors  []struct {
			Row     int    `json:"row"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	got.JSON(t, &imported)
	if imported.Created != len(rows) || len(imported.Errors) != 0 {
		t.Fatalf("导入结果 created=%d errors=%+v, want created=%d 且无错误",
			imported.Created, imported.Errors, len(rows))
	}

	read := func(code string) (enabled bool, status, lifecycle string) {
		t.Helper()
		res := h.do(http.MethodGet, "/v1/mechops/resources?q="+code, nil, super)
		if res.Status != http.StatusOK {
			t.Fatalf("GET /resources?q=%s: %d %s", code, res.Status, res.Body)
		}
		var list struct {
			Items []struct {
				ResourceCode   string `json:"resource_code"`
				Enabled        bool   `json:"enabled"`
				Status         string `json:"status"`
				LifecycleState string `json:"lifecycle_state"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		res.JSON(t, &list)
		if list.Total != 1 || len(list.Items) != 1 {
			t.Fatalf("按 q=%s 查出 %d 条（total=%d），want 1", code, len(list.Items), list.Total)
		}
		return list.Items[0].Enabled, list.Items[0].Status, list.Items[0].LifecycleState
	}

	retiredEnabled, retiredStatus, retiredLifecycle := read("T04-IMP-RET")
	if retiredEnabled || retiredStatus != "retired" {
		t.Errorf("导入的退役行 enabled=%v status=%q lifecycle_state=%q，"+
			"want enabled=false / status=retired。"+
			"这条行会被采集与告警继续处理，却已被排除在可用率分母之外 —— "+
			"「看不见但一直在叫」。CreateResource 的 retired 副作用"+
			"（SetResourceRetired）必须对导入路径同样生效。",
			retiredEnabled, retiredStatus, retiredLifecycle)
	}

	// 同批的在役行不能被连带 disable：副作用是逐行按结果态施加，不是整批开关。
	liveEnabled, _, liveLifecycle := read("T04-IMP-LIVE")
	if !liveEnabled {
		t.Errorf("同批在役行 enabled=false —— 退役副作用被施加到了整批"+
			"（lifecycle_state=%q）。批量补录会把整批设备变成不采集状态。", liveLifecycle)
	}
}

// TestDuplicateContractCodeIsPreciseConflict （T-03 次级缺口，S0-R2 已修）
//
// contract_code 自己也是唯一键（§4.2 / uk_dc_code）。修复前 biz 层只预检查
// (type,vendor,model,version)，code 的唯一性全靠数据库，而 isDuplicate() 把
// 两个索引翻译成同一条消息——运维看到「(network_device,hw,m-network_device,v1)
// 已存在」会去改 vendor/model，真正冲突的其实是 contract_code。
//
// 现在 CreateDataContract 有 code 预检查。这里同时锁住**状态码**和**文案指向的字段**：
// 只断言 409 是不够的，因为退回到 tuple 文案也仍然是 409。
func TestDuplicateContractCodeIsPreciseConflict(t *testing.T) {
	h := newHarness(t)

	base := func(rt, code string) map[string]any {
		return map[string]any{
			"contract_code":             code,
			"resource_type":             rt,
			"vendor":                    "hw",
			"model":                     "m-" + rt,
			"protocol":                  "snmp",
			"owner":                     "ops",
			"point_table_template_json": `{"points":[{"key":"online"}]}`,
			"state_mapping_json":        `{"1":"online"}`,
			"test_cases_json":           `[{"name":"a"},{"name":"b"},{"name":"c"}]`,
		}
	}

	got := h.do(http.MethodPost, "/v1/mechops/data-contracts", base("network_device", "DC-SHARED"), super)
	if got.Status != http.StatusOK {
		t.Fatalf("第一份契约: %d %s", got.Status, got.Body)
	}
	// 换类型但沿用同一个 contract_code → 撞 uk_dc_code
	got = h.do(http.MethodPost, "/v1/mechops/data-contracts", base("power_device", "DC-SHARED"), super)
	if got.Status != http.StatusConflict {
		t.Fatalf("重复 contract_code 返回 %d, want 409 (body %s)", got.Status, got.Body)
	}
	var env errorEnvelope
	got.JSON(t, &env)
	if env.Code != "mechops.contract_conflict" {
		t.Fatalf("code = %q, want mechops.contract_conflict", env.Code)
	}
	// 文案必须指向 contract_code，而不是 tuple。退回 tuple 文案说明预检查被删了。
	if !strings.Contains(env.Error, "contract_code") {
		t.Fatalf("文案没有指向 contract_code，运维会被误导去改 vendor/model：%q", env.Error)
	}
	t.Logf("重复 contract_code → 409 %s，文案准确：%s", env.Code, env.Error)
}
