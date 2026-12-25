package mechops

// ---------------------------------------------------------------------------
// QA 独立验证补充（T-36 备件主线复核）：R-C-2 / R-C-3 的**全端点**扫查
//
// 既有 routes_spare_master_test.go 只对 4 条路径做了状态码断言，而 R-C-2 与
// R-C-3 是**逐端点**的承诺："每个写端点各留一条审计"、"所有 409/400 都带
// 发生了什么 + 下一步"。抽样通过不等于全通过 —— 本文件把 8 个写端点与 22 条
// 拒绝路径全部走一遍，逐条断言：
//
//	R-C-2  8 个写端点 = 8 条审计，每条带 action / 资源 id / 操作人 / 时间 / payload
//	R-C-3  每条 409/400 的文案必须点名"是哪个字段错了"或"下一步去哪儿做什么"
//
// 另外补一条既有用例没有的 409：PATCH 改 part_code 撞在用行（R-36-1 在编辑
// 路径上的那一半；设计 §3.1 UpdateSparePart「同 409」）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// R-C-2：8 个写端点，8 条审计
// ---------------------------------------------------------------------------

// TestVerifyEverySpareWriteLeavesOneAuditRow 逐端点验证 R-C-2。
//
// 断言的不只是"有审计"，而是那条审计能回答 PRD 要求的三个问题
// ——「谁、何时、改了什么」：
//
//	谁      UserID 来自 tenant 槽（4242），Role 一并落库
//	何时    OccurredAt 非零
//	改了什么 Action 与资源 id 对得上，且 PayloadJSON 里带得出改动的形状
//
// 同时验证**没有被重复记**：8 次写必须正好 8 行。中间多加一次审计（例如
// handler 与 biz 各记一条）会让人再也无法从审计表里数清"改了几次"。
func TestVerifyEverySpareWriteLeavesOneAuditRow(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	alt := s.master.seed(&mechops.SparePart{PartCode: "SP-ALT", Name: "替代件", Unit: "个", Enabled: true})

	type writeCase struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}
	cases := make([]writeCase, 0, 8)

	// ① POST /spare-parts（需要读响应体拿 id，先单独执行）
	rec := s.do(t, http.MethodPost, "/v1/mechops/spare-parts",
		`{"part_code":"SP-0700","name":"摄像机电源","unit":"个"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var part biz.SparePartView
	if err := json.Unmarshal(rec.Body.Bytes(), &part); err != nil {
		t.Fatalf("decode part: %v", err)
	}

	// ② PATCH /spare-parts/{id}
	cases = append(cases, writeCase{"update_part", http.MethodPatch,
		fmt.Sprintf("/v1/mechops/spare-parts/%d", part.ID), `{"name":"摄像机电源（改名）"}`,
		http.StatusOK})

	// ③ POST /spare-parts/{id}/discontinue（confirm=true 才写，才记审计）
	cases = append(cases, writeCase{"discontinue", http.MethodPost,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/discontinue", part.ID),
		`{"confirm":true,"due_note":"厂家停产"}`, http.StatusOK})

	// ④ POST /spare-parts/{id}/bindings（需要读响应体拿 binding id）
	rec = s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", part.ID),
		`{"resource_type":"camera","subtype":"dome","fault_code":"camera_offline","qty_per_repair":2}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create binding status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var binding mechops.SpareFaultBinding
	if err := json.Unmarshal(rec.Body.Bytes(), &binding); err != nil {
		t.Fatalf("decode binding: %v", err)
	}

	// ⑤ DELETE /spare-parts/{id}/bindings/{bid}
	cases = append(cases, writeCase{"delete_binding", http.MethodDelete,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings/%d", part.ID, binding.ID), "",
		http.StatusOK})

	// ⑥ POST /spare-parts/{id}/substitutes（需要读响应体拿 substitute id）
	rec = s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes", part.ID),
		fmt.Sprintf(`{"alt_part_id":%d,"compatibility":"full","remark":"同型号同厂"}`, alt.ID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create substitute status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var sub mechops.SpareSubstitute
	if err := json.Unmarshal(rec.Body.Bytes(), &sub); err != nil {
		t.Fatalf("decode substitute: %v", err)
	}

	// ⑦ PATCH /spare-parts/{id}/substitutes/{sid}
	cases = append(cases, writeCase{"update_substitute", http.MethodPatch,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes/%d", part.ID, sub.ID),
		`{"compatibility":"adapted","remark":"需加装转接件"}`, http.StatusOK})

	// ⑧ DELETE /spare-parts/{id}/substitutes/{sid}
	cases = append(cases, writeCase{"delete_substitute", http.MethodDelete,
		fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes/%d", part.ID, sub.ID), "",
		http.StatusOK})

	// ①②④⑥ 已经执行（要读响应体），③⑤⑦⑧ 走表驱动。
	for _, tc := range cases {
		rec := s.do(t, tc.method, tc.path, tc.body)
		if rec.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d（body=%s）", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
		}
	}

	if len(s.audit.rows) != 8 {
		names := make([]string, 0, len(s.audit.rows))
		for _, r := range s.audit.rows {
			names = append(names, r.Action)
		}
		t.Fatalf("写端点 8 个，审计行 = %d（%v）：R-C-2 要求每个写入各留一条，且不能重复记",
			len(s.audit.rows), names)
	}
	// 逐行核对「谁 / 何时 / 改了什么」。
	for i, row := range s.audit.rows {
		if row.UserID == nil || *row.UserID != 4242 {
			t.Fatalf("第 %d 条审计没有记下操作人（user_id=%v）", i, row.UserID)
		}
		if row.Role != "mechops_admin" {
			t.Fatalf("第 %d 条审计的角色 = %q, want mechops_admin", i, row.Role)
		}
		if row.OccurredAt.IsZero() {
			t.Fatalf("第 %d 条审计没有时间戳（审计要能回答「何时」）", i)
		}
		if row.Action == "" || row.ResourceID == "" {
			t.Fatalf("第 %d 条审计缺 action 或资源 id：%+v", i, row)
		}
		if row.Status != auditmodel.StatusSuccess {
			t.Fatalf("第 %d 条审计 status = %q, want success", i, row.Status)
		}
		if row.PayloadJSON == "" {
			t.Fatalf("第 %d 条审计 payload 为空（审计要能回答「改了什么」）", i)
		}
	}
	// 三个动作都被用到（折叠规则：create / update / relation）。
	used := map[string]int{}
	for _, row := range s.audit.rows {
		used[row.Action]++
	}
	for _, want := range []string{
		auditmodel.ActionMechopsSparePartCreate,
		auditmodel.ActionMechopsSparePartUpdate,
		auditmodel.ActionMechopsSpareRelation,
	} {
		if used[want] == 0 {
			t.Fatalf("审计动作 %s 一次都没用到（实际：%v）", want, used)
		}
	}
}

// ---------------------------------------------------------------------------
// R-C-3：所有 400 / 409 都必须可行动
// ---------------------------------------------------------------------------

// TestVerifySpareRejectionsAreActionable 把 T-36 的 22 条拒绝路径全走一遍。
//
// 判定规则（与 R-C-3 原文一一对应）：
//
//	400：文案必须点名**是哪个字段**错了（"发生了什么"），否则现场只能把整个
//	     表单重填一遍去猜；
//	409：文案必须给出**下一步去哪儿做什么**（含端点或方法），因为冲突是唯一
//	     一类"D 自己修不了、必须换个动作"的错误。
//
// 只断言"状态码是 409"是最容易写出假绿的形态：body 里只有
// `{"code":"mechops.conflict"}` 的 409 在这个断言下照样通过，而它正是
// R-C-3 明文判为"未完成"的那种响应。
func TestVerifySpareRejectionsAreActionable(t *testing.T) {
	s := newSpareMasterServer(t, "mechops_admin")
	part := s.master.seed(&mechops.SparePart{PartCode: "SP-1000", Name: "摄像机电源", Unit: "个", Enabled: true})
	alt := s.master.seed(&mechops.SparePart{PartCode: "SP-1001", Name: "通用电源", Unit: "个", Enabled: true})
	sub := &mechops.SpareSubstitute{
		ID: 910, PartID: part.ID, AltPartID: alt.ID,
		Compatibility: mechops.CompatibilityFull, Remark: "同型号",
	}
	s.master.substitutes = append(s.master.substitutes, sub)
	s.master.bindings = append(s.master.bindings, &mechops.SpareFaultBinding{
		ID: 911, SparePartID: part.ID, ResourceType: "camera", Subtype: "dome",
		FaultCode: "camera_offline", QtyPerRepair: 1,
	})
	longNote := strings.Repeat("停", 300)

	for _, tc := range []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		wantCode   string
		mustSay    []string
	}{
		// ---- POST /spare-parts ----
		{"建件缺编码", http.MethodPost, "/v1/mechops/spare-parts",
			`{"part_code":"","name":"电源","unit":"个"}`, 400, "mechops.invalid_argument",
			[]string{"part_code"}},
		{"建件缺名称", http.MethodPost, "/v1/mechops/spare-parts",
			`{"part_code":"SP-X","name":"   ","unit":"个"}`, 400, "mechops.invalid_argument",
			[]string{"name"}},
		{"建件缺单位", http.MethodPost, "/v1/mechops/spare-parts",
			`{"part_code":"SP-X","name":"电源","unit":""}`, 400, "mechops.invalid_argument",
			[]string{"unit"}},
		{"建件编码冲突", http.MethodPost, "/v1/mechops/spare-parts",
			`{"part_code":"SP-1000","name":"另一个名字","unit":"个"}`, 409, "mechops.part_code_conflict",
			[]string{"摄像机电源", "/v1/mechops"}},

		// ---- PATCH /spare-parts/{id} ----
		{"改汇总库存", http.MethodPatch, fmt.Sprintf("/v1/mechops/spare-parts/%d", alt.ID),
			`{"stock":42}`, 400, "mechops.invalid_argument",
			[]string{"stock", "stock-recount"}},
		{"直接改停产标记", http.MethodPatch, fmt.Sprintf("/v1/mechops/spare-parts/%d", alt.ID),
			`{"discontinued_at":"2026-01-01T00:00:00Z"}`, 400, "mechops.invalid_argument",
			[]string{"discontinued_at", "/discontinue"}},
		{"改名成空", http.MethodPatch, fmt.Sprintf("/v1/mechops/spare-parts/%d", alt.ID),
			`{"name":""}`, 400, "mechops.invalid_argument", []string{"name"}},

		// ---- POST /spare-parts/{id}/discontinue ----
		{"停产说明超长", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/discontinue", alt.ID),
			fmt.Sprintf(`{"confirm":false,"due_note":%q}`, longNote), 400, "mechops.invalid_argument",
			[]string{"due_note"}},

		// ---- POST /spare-parts/{id}/bindings ----
		{"绑定用量为 0", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", alt.ID),
			`{"resource_type":"camera","fault_code":"camera_offline","qty_per_repair":0}`,
			400, "mechops.invalid_argument", []string{"qty_per_repair"}},
		{"绑定设备类型越界", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", alt.ID),
			`{"resource_type":"spaceship","fault_code":"camera_offline","qty_per_repair":1}`,
			400, "mechops.invalid_argument", []string{"resource_type", "resource-types"}},
		{"绑定子类型越界", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", alt.ID),
			`{"resource_type":"camera","subtype":"gimbal","fault_code":"camera_offline","qty_per_repair":1}`,
			400, "mechops.invalid_argument", []string{"subtype"}},
		{"绑定故障码越界", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", alt.ID),
			`{"resource_type":"camera","fault_code":"camera_exploded","qty_per_repair":1}`,
			400, "mechops.invalid_argument", []string{"fault_code", "rule-templates"}},
		{"绑定四元组重复", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/bindings", part.ID),
			`{"resource_type":"camera","subtype":"dome","fault_code":"camera_offline","qty_per_repair":3}`,
			409, "mechops.conflict", []string{"/v1/mechops"}},

		// ---- GET /fault-bindings ----
		{"推荐缺类型", http.MethodGet,
			"/v1/mechops/fault-bindings?fault_code=camera_offline", "", 400, "mechops.invalid_argument",
			[]string{"resource_type"}},

		// ---- 替代关系 ----
		{"替代方向越界", http.MethodGet,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes?direction=incoming", part.ID), "",
			400, "mechops.invalid_argument", []string{"direction", "out"}},
		{"自替代", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes", part.ID),
			fmt.Sprintf(`{"alt_part_id":%d,"compatibility":"full","remark":"自己"}`, part.ID),
			400, "mechops.invalid_argument", []string{"alt_part_id"}},
		{"替代缺备注", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes", part.ID),
			fmt.Sprintf(`{"alt_part_id":%d,"compatibility":"full","remark":"  "}`, alt.ID),
			400, "mechops.invalid_argument", []string{"remark"}},
		{"替代缺级别", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes", alt.ID),
			fmt.Sprintf(`{"alt_part_id":%d,"compatibility":"","remark":"没说级别"}`, part.ID),
			400, "mechops.invalid_argument", []string{"compatibility"}},
		{"替代件不存在", http.MethodPost,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes", part.ID),
			`{"alt_part_id":999999,"compatibility":"full","remark":"指向不存在的件"}`,
			400, "mechops.invalid_argument", []string{"alt_part_id"}},
		{"改替代方向", http.MethodPatch,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes/910", part.ID),
			`{"alt_part_id":7}`, 400, "mechops.invalid_argument", []string{"alt_part_id"}},
		{"备注改成空", http.MethodPatch,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/substitutes/910", part.ID),
			`{"remark":"   "}`, 400, "mechops.invalid_argument", []string{"remark"}},

		// ---- GET /alternatives ----
		{"替代推荐缺库位", http.MethodGet,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/alternatives?qty=2", part.ID), "",
			400, "mechops.invalid_argument", []string{"location_id"}},
		{"替代推荐 qty 非数字", http.MethodGet,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/alternatives?location_id=3&qty=abc", part.ID), "",
			400, "mechops.invalid_argument", []string{"qty"}},
		{"替代推荐库位不存在", http.MethodGet,
			fmt.Sprintf("/v1/mechops/spare-parts/%d/alternatives?location_id=999", part.ID), "",
			400, "mechops.invalid_argument", []string{"location_id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.do(t, tc.method, tc.path, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, tc.wantStatus, rec.Body.String())
			}
			code, _ := decodeErr(t, rec)
			if code != tc.wantCode {
				t.Fatalf("code = %q, want %q（body=%s）", code, tc.wantCode, rec.Body.String())
			}
			body := rec.Body.String()
			for _, must := range tc.mustSay {
				if !strings.Contains(body, must) {
					t.Fatalf("响应体缺 %q —— R-C-3 要求带「发生了什么 + 下一步」；body=%s", must, body)
				}
			}
			// 文案不能只有一句码风味的空话。
			var envelope struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if len([]rune(envelope.Error)) < 8 {
				t.Fatalf("错误文案太短，写不出「发生了什么」：%q", envelope.Error)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// R-36-1 的编辑路径 409
// ---------------------------------------------------------------------------

// qaConflictingUpdateRepo 让 UpdatePart 表现出**真实库 uk_part_code**的行为：
// 编码被另一件活占用时回冲突。既有 routeSpareMasterRepo 的 UpdatePart 不查
// 重（fake 比真实实现松），所以"PATCH 改编码撞车 → 409"这条路径在它的世界
// 里永远绿 —— 正是那种"真库上才会出错的路径在测试里绿着"。
type qaConflictingUpdateRepo struct {
	*routeSpareMasterRepo
}

func (f *qaConflictingUpdateRepo) UpdatePart(ctx context.Context, p *mechops.SparePart) error {
	for _, cur := range f.parts {
		if cur.ID != p.ID && cur.PartCode == p.PartCode {
			return fmt.Errorf("%w: duplicate part_code %s", errs.ErrConflict, p.PartCode)
		}
	}
	return f.routeSpareMasterRepo.UpdatePart(ctx, p)
}

// TestVerifyPartCodeConflictOnPatchHTTP 覆盖 R-36-1 在 PATCH 上的 409：
// 把一件备件的编码改成另一件在用的编码，必须回 409 `mechops.part_code_conflict`，
// 且 details 里带得出占用者的名称与状态 + 两个可执行动作（与 POST 同形）。
//
// 为什么单列：设计 §3.1 的 UpdateSparePart 写明"改 part_code 撞在用行 → 同
// 409"，但既有 HTTP 用例只覆盖了 POST。改成同一份 409 文案是有意的
// —— 前端只写一处冲突渲染，不该因为"新建撞"与"编辑撞"分成两种 body。
func TestVerifyPartCodeConflictOnPatchHTTP(t *testing.T) {
	base := newRouteSpareMasterRepo()
	owner := base.seed(&mechops.SparePart{PartCode: "SP-2000", Name: "原有的电源", Unit: "个", Enabled: true})
	editing := base.seed(&mechops.SparePart{PartCode: "SP-2001", Name: "想改名的件", Unit: "个", Enabled: true})

	repo := &qaConflictingUpdateRepo{routeSpareMasterRepo: base}
	domain := biz.New(biz.Options{SpareMaster: repo, Types: routeTypeRepo{}, Alerts: routeRuleRepo{}})
	recorder := &auditRowRecorder{}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(recorder, nil)))
	router.Use(withSpareMasterRole("mechops_admin"))
	New(svc.New(domain, nil)).Register(router)
	s := &spareMasterServer{router: router, master: base, audit: recorder}

	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/spare-parts/%d", editing.ID),
		fmt.Sprintf(`{"part_code":%q}`, owner.PartCode))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	code, details := decodeErr(t, rec)
	if code != "mechops.part_code_conflict" {
		t.Fatalf("code = %q, want mechops.part_code_conflict（编辑路径必须走同一份 409）", code)
	}
	var got struct {
		Existing struct {
			ID      uint64 `json:"id"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		} `json:"existing"`
		Actions []struct {
			Action string `json:"action"`
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(details, &got); err != nil {
		t.Fatalf("details 解不出来：%v（details=%s）", err, string(details))
	}
	if got.Existing.ID != owner.ID || got.Existing.Name != "原有的电源" {
		t.Fatalf("details.existing = %+v, want 占用者 id=%d 名称=原有的电源", got.Existing, owner.ID)
	}
	if len(got.Actions) != 2 {
		t.Fatalf("details.actions = %d 条, want 2（改编码 / 改既有那一条）", len(got.Actions))
	}
	// 被拒绝的 PATCH 不能落审计（它什么也没改）。
	if len(s.audit.rows) != 0 {
		t.Fatalf("冲突的 PATCH 不该留审计行，got %d", len(s.audit.rows))
	}
	// 注：这里**不能**断言 fake 里那个结构体的 part_code 没变 ——
	// biz 的 UpdateSparePart 是"读出结构体 → 就地改字段 → 交给存储层"，而 fake
	// 的 GetPart 返回的是 map 里那个指针，所以冲突返回时内存已被改。真实库上
	// 那条 UPDATE 整句失败、库里一行不动，那一点由 store 层的
	// TestVerifyUpdatePartCodeConflict 断言（GetPart 回读仍是原编码）。
}
