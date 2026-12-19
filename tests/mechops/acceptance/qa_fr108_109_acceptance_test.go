package acceptance

// ---------------------------------------------------------------------------
// FR-108 / FR-109 独立验收（QA）
//
// 与工程师的用例互补：他们各层各用一份 fake（biz 用内存替身、server 用内存
// 替身），本文件**只走真实链**——真实 SQLite + 真实 store + 真实 biz + 真实
// chi 路由 + 真实审计中间件——把"缝"同时穿过。断言尽量落在数据库行与 JSON
// 响应上（而不是调 biz 的判定函数自证），正则也在本文件里独立写一份：如果
// 实现把格式放宽了，这里的独立正则才会红。
//
// 覆盖：
//
//	AC-109-1 提交 → 通过 → 赋码：码唯一、格式、草稿转 approved、省标回填、
//	         lifecycle 仍 planning、assigned_resource_ids 可回读（落列）
//	AC-109-2 驳回必填原因、rejected 改后重提、草稿少补多删无孤儿、状态不可改
//	AC-109-3 pending 草稿三处守卫（进在役 / 建采集目标 / 贴标打印）+ 迁移表仍通
//	AC-109-4 旧码反查 + legacy_matched（含"主码优先"）
//	AC-109-5 字典版本：未入字典 400 + 候选、v2 生效可用、重复 409、乐观锁 409、
//	         未来生效版本不算、非 A 403
//	AC-109-6 编码查询（格式校验 / 空关键字 / 无命中 / 域过滤）与导出留痕
//	FR-108   legacy_code 回填幂等、std_status 派生、系统维护字段不可被 PATCH 覆盖
// ---------------------------------------------------------------------------

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// ---------------------------------------------------------------------------
// 夹具：任意身份的第二个 HTTP 入口
// ---------------------------------------------------------------------------

// qaRoleCaller 是一个可注册的调用者名字（走 X-Test-Caller 头）。
type qaRoleCaller struct{ name string }

// qaRoleStack 是同一套真实依赖上的第二个路由树：它把身份从内存表里取（而不是
// harness 那个按名字硬编码的 switch），因为四眼与"跨中心的 S"需要同一批端点
// 上有好几个不同 userID 的角色 —— 而 harness 的调用者集合是固定的 6 个。
type qaRoleStack struct {
	h      *harness
	srv    *httptest.Server
	byName map[string]tenantctx.Tenant
}

func newQARoleStack(t *testing.T, h *harness) *qaRoleStack {
	t.Helper()
	s := &qaRoleStack{h: h, byName: map[string]tenantctx.Tenant{}}
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(h.Audit))
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tn, ok := s.byName[r.Header.Get(callerSelector)]; ok {
				tenantctx.SetOnSlot(r.Context(), tn)
				r = r.WithContext(tenantctx.With(r.Context(), tn))
			}
			next.ServeHTTP(w, r)
		})
	})
	mechopsserver.New(h.Svc).Register(router)
	s.srv = httptest.NewServer(router)
	t.Cleanup(s.srv.Close)
	return s
}

// add 注册一个调用者（同时把它绑到给定的中心上，IAM 的域集合同步写入）。
func (s *qaRoleStack) add(name string, userID uint64, role string, isSuper bool, doms ...string) qaRoleCaller {
	s.byName[name] = tenantctx.Tenant{
		UserID: userID, Email: name + "@example.test", Role: role, IsSuperuser: isSuper,
	}
	s.h.IAM.DomainsByUser[userID] = append([]string(nil), doms...)
	return qaRoleCaller{name: name}
}

func (s *qaRoleStack) do(t *testing.T, method, path string, body any, as qaRoleCaller) response {
	t.Helper()
	raw := marshalBody(t, body)
	resp, err := qaDoHTTP(method, s.srv.URL+path, raw, as.name)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// qaDoHTTP 发一次请求并读回完整响应（与 harness.do 同形，但调用者名字由参数给）。
func qaDoHTTP(method, url string, body []byte, callerName string) (response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return response{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if callerName != "" {
		req.Header.Set(callerSelector, callerName)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return response{}, err
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// qaAuditRow 是审计行的最小读面（action / payload 两列就够本文件断言）。
type qaAuditRow = auditmodel.Log

// ---------------------------------------------------------------------------
// 断言助手
// ---------------------------------------------------------------------------

// qaCodeRe 是本文件独立写的一份省标主码格式（不引用实现的常量）：
// `{XTn}-{SBnnn}-{位置段}-{4 位序号}`。
var qaCodeRe = regexp.MustCompile(`^(?:XT[1-5]|XT9)-SB\d{3}-[A-Z0-9]+(?:-[A-Z0-9]+)*-\d{4}$`)

// qaReqView 是 CodeRequestView 的读面（服务端契约见设计 §4.1）。
type qaReqView struct {
	ID                  uint64     `json:"id"`
	RequestNo           string     `json:"request_no"`
	Status              string     `json:"status"`
	Dom                 string     `json:"dom"`
	Qty                 int        `json:"qty"`
	SystemCode          string     `json:"system_code"`
	EquCode             string     `json:"equ_code"`
	EquName             string     `json:"equ_name"`
	EquPositionCode     string     `json:"equ_position_code"`
	ApplicantID         uint64     `json:"applicant_id"`
	ApproverID          *uint64    `json:"approver_id"`
	RejectReason        string     `json:"reject_reason"`
	SubmittedAt         *time.Time `json:"submitted_at"`
	ApprovedAt          *time.Time `json:"approved_at"`
	AssignedCodes       []string   `json:"assigned_codes"`
	AssignedResourceIDs []uint64   `json:"assigned_resource_ids"`
	PendingDrafts       int        `json:"pending_drafts"`
	AllowedNext         []string   `json:"allowed_next"`
	Overdue             bool       `json:"overdue"`
}

// qaItems 是 {items,total} 信封。
type qaItems struct {
	Items []json.RawMessage `json:"items"`
	Total int64             `json:"total"`
}

// qaErr 解出错误体（本仓库既有 errorBody：code/message/error/data）。
func qaErr(t *testing.T, resp response) (code string, data map[string]any) {
	t.Helper()
	var body struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatalf("decode error body %q: %v", resp.Body, err)
	}
	return body.Code, body.Data
}

// qaMustStatus 断言状态码并把不满意的响应体连出来。
func qaMustStatus(t *testing.T, resp response, want int, what string) {
	t.Helper()
	if resp.Status != want {
		t.Fatalf("%s: status = %d, want %d (body %.400s)", what, resp.Status, want, resp.Body)
	}
}

// qaResource 直接读一行资源（delete_marker 显式写：本仓库的软删是插件实现的，
// 断言必须自己带上过滤条件，不能依赖默认 scope）。
func qaResource(t *testing.T, h *harness, id uint64) mechops.Resource {
	t.Helper()
	var out mechops.Resource
	if err := h.DB.Where("id = ? AND delete_marker = 0", id).First(&out).Error; err != nil {
		t.Fatalf("read resource %d: %v", id, err)
	}
	return out
}

// qaLiveDrafts 返回一张申请单当前仍然 pending 的草稿（id 升序）。
func qaLiveDrafts(t *testing.T, h *harness, reqID uint64) []mechops.Resource {
	t.Helper()
	var out []mechops.Resource
	if err := h.DB.Where("code_request_id = ? AND code_state = ? AND delete_marker = 0",
		reqID, "pending").Order("id asc").Find(&out).Error; err != nil {
		t.Fatalf("read drafts of request %d: %v", reqID, err)
	}
	return out
}

// seedQARequest 按真实接口建一张草稿申请单并返回它的视图。
func seedQARequest(t *testing.T, h *harness, as caller, dom, equCode string, qty int) qaReqView {
	t.Helper()
	resp := h.do(http.MethodPost, "/v1/mechops/code-requests", map[string]any{
		"dom": dom, "system_code": "XT5", "equ_code": equCode, "equ_name": "射流风机",
		"equ_position_code": "ST-T01", "qty": qty, "purpose": "隧道通风扩容",
	}, as)
	qaMustStatus(t, resp, http.StatusCreated, "create code request")
	var v qaReqView
	resp.JSON(t, &v)
	if v.ID == 0 || v.RequestNo == "" {
		t.Fatalf("create code request: 返回缺 id/request_no: %.300s", resp.Body)
	}
	return v
}

// submitQARequest 提交并断言返回 submitted。
func submitQARequest(t *testing.T, h *harness, as caller, id uint64) qaReqView {
	t.Helper()
	resp := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", id), nil, as)
	qaMustStatus(t, resp, http.StatusOK, "submit code request")
	var v qaReqView
	resp.JSON(t, &v)
	if v.Status != "submitted" {
		t.Fatalf("submit: status = %q, want submitted", v.Status)
	}
	return v
}

// ---------------------------------------------------------------------------
// AC-109-1：提交 → 通过 → 赋码（唯一 / 格式 / 回填 / 回读）
// ---------------------------------------------------------------------------

func TestQA109_1_SubmitApproveAssignsUniqueCodesAndReadsBackIDs(t *testing.T) {
	h := newHarness(t)

	draft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 2)
	if draft.Status != "draft" || draft.Dom != fixtures.DomA {
		t.Fatalf("draft = (%q, %q), want (draft, %q)", draft.Status, draft.Dom, fixtures.DomA)
	}
	if len(draft.AssignedCodes) != 0 {
		t.Errorf("草稿期不该有赋码：%v", draft.AssignedCodes)
	}

	sub := submitQARequest(t, h, sectionAdmin, draft.ID)
	if sub.SubmittedAt == nil {
		t.Error("提交必须写 submitted_at")
	}
	if sub.PendingDrafts != 2 {
		t.Errorf("提交后 pending 草稿 = %d, want 2", sub.PendingDrafts)
	}

	// ① 草稿行：planning + code_state=pending + 占位码 PENDING-…，且两行码不同。
	drafts := qaLiveDrafts(t, h, draft.ID)
	if len(drafts) != 2 {
		t.Fatalf("提交后 pending 草稿 = %d 行, want 2", len(drafts))
	}
	seenPending := map[string]bool{}
	for _, d := range drafts {
		if d.CodeState != "pending" {
			t.Errorf("草稿 %d code_state = %q, want pending", d.ID, d.CodeState)
		}
		if !strings.HasPrefix(d.ResourceCode, "PENDING-") {
			t.Errorf("草稿 %d 占位码 = %q, want PENDING- 前缀", d.ID, d.ResourceCode)
		}
		if qaCodeRe.MatchString(d.ResourceCode) {
			t.Errorf("占位码 %q 竟然匹配省标主码格式（R-109-4 的结构性保证失效）", d.ResourceCode)
		}
		if d.LifecycleState != mechops.LifecyclePlanning {
			t.Errorf("草稿 %d lifecycle = %q, want planning", d.ID, d.LifecycleState)
		}
		if d.CodeRequestID == nil || *d.CodeRequestID != draft.ID {
			t.Errorf("草稿 %d 未挂 code_request_id（got %v）", d.ID, d.CodeRequestID)
		}
		if seenPending[d.ResourceCode] {
			t.Errorf("占位码重复：%q", d.ResourceCode)
		}
		seenPending[d.ResourceCode] = true
	}

	// ② 通过：只 A 能批（super 是超管），赋 2 个码。
	appr := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft.ID), nil, super)
	qaMustStatus(t, appr, http.StatusOK, "approve code request")
	var av qaReqView
	appr.JSON(t, &av)
	if av.Status != "approved" {
		t.Fatalf("审批后 status = %q, want approved", av.Status)
	}
	if len(av.AssignedCodes) != 2 {
		t.Fatalf("assigned_codes = %v, want 2 个", av.AssignedCodes)
	}
	if len(av.AssignedResourceIDs) != 2 {
		t.Fatalf("assigned_resource_ids = %v, want 2 个", av.AssignedResourceIDs)
	}
	if av.ApproverID == nil || av.ApprovedAt == nil {
		t.Errorf("审批必须写 approver_id / approved_at：%v / %v", av.ApproverID, av.ApprovedAt)
	}
	if av.PendingDrafts != 0 {
		t.Errorf("审批后 pending 草稿 = %d, want 0", av.PendingDrafts)
	}

	// ③ 码格式 + 同前缀顺延 + 全局唯一（独立正则 + 数据库全表校验）。
	for _, c := range av.AssignedCodes {
		if !qaCodeRe.MatchString(c) {
			t.Errorf("赋码 %q 不合省标主码格式（独立正则）", c)
		}
		if !strings.HasPrefix(c, "XT5-SB010-ST-T01-") {
			t.Errorf("赋码 %q 前缀不对（应为 system-equ-position）", c)
		}
	}
	if av.AssignedCodes[0] == av.AssignedCodes[1] {
		t.Errorf("两个草稿拿到同一个码：%v", av.AssignedCodes)
	}
	for _, c := range av.AssignedCodes {
		var n int64
		h.DB.Unscoped().Model(&mechops.Resource{}).Where("resource_code = ?", c).Count(&n)
		if n != 1 {
			t.Errorf("主码 %q 在库里出现 %d 次, want 1（唯一）", c, n)
		}
	}

	// ④ 草稿行转 approved：主码替换、省标字段回填、lifecycle 仍 planning、
	//    legacy_code 为空（新设备本来没有旧码）。
	for i, id := range av.AssignedResourceIDs {
		r := qaResource(t, h, id)
		if r.CodeState != "approved" {
			t.Errorf("草稿 %d code_state = %q, want approved", id, r.CodeState)
		}
		if r.ResourceCode != av.AssignedCodes[i] {
			t.Errorf("草稿 %d resource_code = %q, want %q", id, r.ResourceCode, av.AssignedCodes[i])
		}
		if r.LifecycleState != mechops.LifecyclePlanning {
			t.Errorf("赋码后 lifecycle = %q, want 仍 planning（投运走正常迁移）", r.LifecycleState)
		}
		if r.EquipNameCode != "SB010" || r.EquipPositionCode != "ST-T01" {
			t.Errorf("省标码未回填：equip_name_code=%q equip_position_code=%q", r.EquipNameCode, r.EquipPositionCode)
		}
		if r.EquipPosition == "" {
			t.Error("equip_position（位置码的字典名）未回填")
		}
		if r.LegacyCode != "" {
			t.Errorf("新设备 legacy_code 应为空，got %q", r.LegacyCode)
		}
	}

	// ⑤ 回读：assigned_resource_ids 在**通过之后**仍要能读到（这正是落
	//    assigned_resource_ids_json 列的原因 —— 派生写法在赋码后集合为空）。
	detail := h.do(http.MethodGet, fmt.Sprintf("/v1/mechops/code-requests/%d", draft.ID), nil, sectionAdmin)
	qaMustStatus(t, detail, http.StatusOK, "get code request detail")
	var dv qaReqView
	detail.JSON(t, &dv)
	if len(dv.AssignedResourceIDs) != 2 {
		t.Fatalf("详情回读 assigned_resource_ids = %v, want 2 个（列必须落库）", dv.AssignedResourceIDs)
	}
	for i, id := range av.AssignedResourceIDs {
		if dv.AssignedResourceIDs[i] != id {
			t.Errorf("回读 id[%d] = %d, want %d", i, dv.AssignedResourceIDs[i], id)
		}
	}
	if len(dv.AssignedCodes) != 2 || dv.AssignedCodes[0] != av.AssignedCodes[0] {
		t.Errorf("回读 assigned_codes = %v, want %v", dv.AssignedCodes, av.AssignedCodes)
	}
	var rawIDs string
	h.DB.Model(&mechops.CodeRequest{}).Where("id = ?", draft.ID).
		Select("assigned_resource_ids_json").Scan(&rawIDs)
	if !strings.Contains(rawIDs, fmt.Sprint(av.AssignedResourceIDs[0])) {
		t.Errorf("assigned_resource_ids_json 列为空或未落库：%q", rawIDs)
	}

	// ⑥ 第二张同前缀的单接着顺延（seq4 单调、不复用）。
	draft2 := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 2)
	submitQARequest(t, h, sectionAdmin, draft2.ID)
	appr2 := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft2.ID), nil, super)
	qaMustStatus(t, appr2, http.StatusOK, "approve second code request")
	var av2 qaReqView
	appr2.JSON(t, &av2)
	if av2.AssignedCodes[0] != "XT5-SB010-ST-T01-0003" || av2.AssignedCodes[1] != "XT5-SB010-ST-T01-0004" {
		t.Errorf("第二张单的赋码 = %v, want …-0003/…-0004", av2.AssignedCodes)
	}
	// 已通过的单不能再批（409 CODE_REQUEST_STATE_INVALID）。
	again := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft.ID), nil, super)
	qaMustStatus(t, again, http.StatusConflict, "re-approve")
	if code, _ := qaErr(t, again); code != "mechops.code_request_state_invalid" {
		t.Errorf("重复审批 code = %q, want mechops.code_request_state_invalid", code)
	}
}

// ---------------------------------------------------------------------------
// AC-109-2：驳回必填原因 + 改后重提 + 草稿对齐
// ---------------------------------------------------------------------------

func TestQA109_2_RejectReasonAndResubmitAlignsDrafts(t *testing.T) {
	h := newHarness(t)
	draft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 3)
	submitQARequest(t, h, sectionAdmin, draft.ID)
	if got := len(qaLiveDrafts(t, h, draft.ID)); got != 3 {
		t.Fatalf("提交后草稿 = %d, want 3", got)
	}

	// ① 空原因驳回 → 400（不是 409、也不是静默成功）。
	empty := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/reject", draft.ID),
		map[string]any{"reason": "   "}, super)
	qaMustStatus(t, empty, http.StatusBadRequest, "reject with blank reason")
	if code, _ := qaErr(t, empty); code != "mechops.invalid_argument" {
		t.Errorf("空原因 code = %q, want mechops.invalid_argument", code)
	}

	// ② 有原因 → rejected，草稿保留 pending（不删）。
	rej := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/reject", draft.ID),
		map[string]any{"reason": "位置码需按附录 B 核定"}, super)
	qaMustStatus(t, rej, http.StatusOK, "reject code request")
	var rv qaReqView
	rej.JSON(t, &rv)
	if rv.Status != "rejected" || rv.RejectReason != "位置码需按附录 B 核定" {
		t.Fatalf("驳回后 = (%q, %q)", rv.Status, rv.RejectReason)
	}
	if got := len(qaLiveDrafts(t, h, draft.ID)); got != 3 {
		t.Errorf("驳回后 pending 草稿 = %d, want 3（驳回不删草稿）", got)
	}

	// ③ 申请人改（qty 3 → 1）→ 重提：草稿少补多删。
	upd := h.do(http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", draft.ID), map[string]any{
		"qty": 1, "purpose": "改为 1 个号",
	}, sectionAdmin)
	qaMustStatus(t, upd, http.StatusOK, "update rejected request")
	var uv qaReqView
	upd.JSON(t, &uv)
	if uv.Qty != 1 || uv.Status != "rejected" {
		t.Fatalf("改后 = (qty %d, %q), want (1, rejected)", uv.Qty, uv.Status)
	}

	resub := submitQARequest(t, h, sectionAdmin, draft.ID)
	if resub.PendingDrafts != 1 {
		t.Fatalf("重提后 pending 草稿 = %d, want 1（多删）", resub.PendingDrafts)
	}
	live := qaLiveDrafts(t, h, draft.ID)
	if len(live) != 1 {
		t.Fatalf("重提后库内 pending 草稿 = %d 行, want 1", len(live))
	}
	if !strings.HasSuffix(live[0].ResourceCode, "-01") {
		t.Errorf("存活草稿占位码 = %q, want …-01（序号不跳）", live[0].ResourceCode)
	}
	// 被删掉的两行是软删（可查），不是硬删；它们都不再是 pending 的有效行。
	// Unscoped 是必须的：软删插件会给所有读加回 delete_marker = 0。
	var softDeleted int64
	h.DB.Unscoped().Model(&mechops.Resource{}).
		Where("code_request_id = ? AND delete_marker <> 0", draft.ID).Count(&softDeleted)
	if softDeleted != 2 {
		t.Errorf("软删草稿 = %d, want 2（多删走软删，可查）", softDeleted)
	}

	// ④ 无孤儿：本单之外的 pending 草稿为 0。
	var orphans int64
	h.DB.Model(&mechops.Resource{}).
		Where("code_state = ? AND (code_request_id IS NULL OR code_request_id <> ?)",
			"pending", draft.ID).Count(&orphans)
	if orphans != 0 {
		t.Errorf("存在无主 pending 草稿 %d 行（孤儿）", orphans)
	}

	// ⑤ submitted 不可再改：409（且带 from）。
	blocked := h.do(http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", draft.ID),
		map[string]any{"purpose": "审批中改单"}, sectionAdmin)
	qaMustStatus(t, blocked, http.StatusConflict, "patch while submitted")
	if code, data := qaErr(t, blocked); code != "mechops.code_request_state_invalid" || data["from"] != "submitted" {
		t.Errorf("submitted 改单 = (%q, from=%v), want (code_request_state_invalid, submitted)", code, data["from"])
	}

	// ⑥ 再驳回一次 → 改回 qty 3 → 重提：补 2 条，占位码不重复（旧的 -02/-03
	//    已软删，(resource_code, delete_marker) 唯一键因此不冲突）。
	rej2 := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/reject", draft.ID),
		map[string]any{"reason": "再核一次数量"}, super)
	qaMustStatus(t, rej2, http.StatusOK, "reject again")
	upd2 := h.do(http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", draft.ID),
		map[string]any{"qty": 3}, sectionAdmin)
	qaMustStatus(t, upd2, http.StatusOK, "update qty back to 3")
	resub2 := submitQARequest(t, h, sectionAdmin, draft.ID)
	if resub2.PendingDrafts != 3 {
		t.Fatalf("加回后 pending 草稿 = %d, want 3", resub2.PendingDrafts)
	}
	live = qaLiveDrafts(t, h, draft.ID)
	if len(live) != 3 {
		t.Fatalf("加回后 pending 草稿 = %d 行, want 3", len(live))
	}
	codes := map[string]bool{}
	for _, d := range live {
		if codes[d.ResourceCode] {
			t.Errorf("占位码重复：%q", d.ResourceCode)
		}
		codes[d.ResourceCode] = true
	}
	if len(codes) != 3 {
		t.Errorf("存活占位码去重后 = %d, want 3", len(codes))
	}

	// ⑦ 已通过的单不可改（409）。
	appr := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft.ID), nil, super)
	qaMustStatus(t, appr, http.StatusOK, "approve after resubmit")
	afterApprove := h.do(http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", draft.ID),
		map[string]any{"purpose": "已赋码还想改"}, sectionAdmin)
	qaMustStatus(t, afterApprove, http.StatusConflict, "patch while approved")
}

// ---------------------------------------------------------------------------
// AC-109-3：pending 草稿的三处守卫
// ---------------------------------------------------------------------------

func TestQA109_3_PendingDraftGuards(t *testing.T) {
	h := newHarness(t)
	draft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 1)
	submitQARequest(t, h, sectionAdmin, draft.ID)
	live := qaLiveDrafts(t, h, draft.ID)
	if len(live) != 1 {
		t.Fatalf("pending 草稿 = %d, want 1", len(live))
	}
	resID := live[0].ID
	lifecyclePath := fmt.Sprintf("/v1/mechops/resources/%d/lifecycle", resID)

	// ① 直跳 in_service → 409 CODE_NOT_APPROVED（带 request_id / resource_id）。
	jump := h.do(http.MethodPatch, lifecyclePath, map[string]any{"lifecycle_state": "in_service"}, sectionAdmin)
	qaMustStatus(t, jump, http.StatusConflict, "pending draft -> in_service")
	if code, data := qaErr(t, jump); code != "mechops.code_not_approved" {
		t.Fatalf("code = %q, want mechops.code_not_approved", code)
	} else {
		if got := uint64(data["request_id"].(float64)); got != draft.ID {
			t.Errorf("data.request_id = %d, want %d", got, draft.ID)
		}
		if got := uint64(data["resource_id"].(float64)); got != resID {
			t.Errorf("data.resource_id = %d, want %d", got, resID)
		}
	}

	// ② planning → purchased 仍允许（草稿可以先采购/装机，只是不能投运）。
	buy := h.do(http.MethodPatch, lifecyclePath, map[string]any{"lifecycle_state": "purchased"}, sectionAdmin)
	qaMustStatus(t, buy, http.StatusOK, "pending draft -> purchased")

	// ③ 建采集目标 → 409（先挡在建目标，而不是只在下发时跳）。
	profileID := uint64(0)
	if len(h.DS.CollectTargets) > 0 && h.DS.CollectTargets[0] != nil {
		profileID = h.DS.CollectTargets[0].ProfileID
	}
	if profileID == 0 {
		t.Fatal("夹具里没有采集模板，无法验证采集目标守卫")
	}
	target := h.do(http.MethodPost, "/v1/mechops/collect/targets", map[string]any{
		"edge_id": h.DS.EdgeID, "profile_id": profileID, "resource_id": resID,
	}, sectionAdmin)
	qaMustStatus(t, target, http.StatusConflict, "create collect target on pending draft")
	if code, _ := qaErr(t, target); code != "mechops.code_not_approved" {
		t.Errorf("采集目标守卫 code = %q, want mechops.code_not_approved", code)
	}

	// ④ 贴标打印 → 409（不生成二维码载荷）。
	qr := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/resources/%d/qrcode-print", resID), nil, sectionAdmin)
	qaMustStatus(t, qr, http.StatusConflict, "print qr for pending draft")
	if code, _ := qaErr(t, qr); code != "mechops.code_not_approved" {
		t.Errorf("贴标守卫 code = %q, want mechops.code_not_approved", code)
	}

	// ⑤ Dispatch 跳过 pending 而不是整次失败：把一台**已在采集**的资源翻成
	//    pending（历史数据/手工改库的形态），下发一次看它进 skipped。
	if len(h.DS.CollectTargets) == 0 || h.DS.CollectTargets[0].ResourceID == nil {
		t.Fatal("夹具里没有采集目标，无法验证 Dispatch 跳过")
	}
	victim := *h.DS.CollectTargets[0].ResourceID
	var victimCode string
	h.DB.Model(&mechops.Resource{}).Where("id = ?", victim).Select("resource_code").Scan(&victimCode)
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", victim).
		UpdateColumn("code_state", "pending").Error; err != nil {
		t.Fatalf("flip victim to pending: %v", err)
	}
	disp := h.do(http.MethodPost, "/v1/mechops/collect/dispatch", map[string]any{"edge_id": h.DS.EdgeID}, super)
	qaMustStatus(t, disp, http.StatusOK, "dispatch with one pending target")
	var dres struct {
		Dispatched int      `json:"dispatched"`
		Applied    int      `json:"applied"`
		Skipped    []string `json:"skipped"`
	}
	disp.JSON(t, &dres)
	found := false
	for _, c := range dres.Skipped {
		if c == victimCode {
			found = true
		}
	}
	if !found {
		t.Errorf("skipped = %v, want 含 %q（跳过而非静默推送）", dres.Skipped, victimCode)
	}
	if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", victim).
		UpdateColumn("code_state", "approved").Error; err != nil {
		t.Fatalf("restore victim: %v", err)
	}

	// ⑥ 审批通过后：迁移表 planning→purchased→installed→in_service 全程可通，
	//    贴标打印恢复可用（守卫只针对 pending）。
	appr := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", draft.ID), nil, super)
	qaMustStatus(t, appr, http.StatusOK, "approve the draft")
	for _, next := range []string{"installed", "in_service"} {
		step := h.do(http.MethodPatch, lifecyclePath, map[string]any{"lifecycle_state": next}, sectionAdmin)
		qaMustStatus(t, step, http.StatusOK, "approved draft -> "+next)
	}
	got := qaResource(t, h, resID)
	if got.LifecycleState != mechops.LifecycleInService {
		t.Errorf("lifecycle = %q, want in_service", got.LifecycleState)
	}
	if got.CodeState != "approved" || !qaCodeRe.MatchString(got.ResourceCode) {
		t.Errorf("通过后资源 = (code_state %q, code %q)", got.CodeState, got.ResourceCode)
	}
	qr2 := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/resources/%d/qrcode-print", resID), nil, sectionAdmin)
	qaMustStatus(t, qr2, http.StatusOK, "print qr after approval")
}

// ---------------------------------------------------------------------------
// 四眼 / 角色 / 中心 / 导出权
// ---------------------------------------------------------------------------

func TestQA109_4_FourEyesRolesAndCentres(t *testing.T) {
	h := newHarness(t)
	s := newQARoleStack(t, h)

	// 一个在本中心是 A 的普通账号（非超管）：用来自建自审。
	adminA := s.add("qa-admin-a", 2101, "mechops_admin", false, fixtures.DomA)
	// 另一个中心的 S（dom B）：用来验证跨中心写被拒。
	sectionB := s.add("qa-section-b", 9002, "mechops_section", false, fixtures.DomB)

	// ① 四眼：A 建单 → A 自己批 → 403 CODE_SELF_APPROVAL（不是 409）。
	create := s.do(t, http.MethodPost, "/v1/mechops/code-requests", map[string]any{
		"dom": fixtures.DomA, "system_code": "XT5", "equ_code": "SB010",
		"equ_position_code": "ST-T01", "qty": 1, "purpose": "四眼验证",
	}, adminA)
	qaMustStatus(t, create, http.StatusCreated, "A creates own request")
	var selfView qaReqView
	create.JSON(t, &selfView)
	sub := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", selfView.ID), nil, adminA)
	qaMustStatus(t, sub, http.StatusOK, "A submits own request")
	selfApprove := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", selfView.ID), nil, adminA)
	qaMustStatus(t, selfApprove, http.StatusForbidden, "self approval")
	if code, _ := qaErr(t, selfApprove); code != "mechops.code_self_approval" {
		t.Errorf("自建自审 code = %q, want mechops.code_self_approval", code)
	}
	// 换一个人（超管）批同一张单 → 通过（四眼只挡同一人）。
	other := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", selfView.ID), nil, super)
	qaMustStatus(t, other, http.StatusOK, "another approver")

	// ② S 对 draft 调用审批：先判角色 → 403，**不是** 409（状态提示会把人引去查状态）。
	sDraft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 1)
	sApprove := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", sDraft.ID), nil, sectionAdmin)
	qaMustStatus(t, sApprove, http.StatusForbidden, "S approves a draft")
	if code, _ := qaErr(t, sApprove); code == "mechops.code_request_state_invalid" {
		t.Errorf("S 审批 draft 拿到了 409 状态码错误（应先判角色）：%q", code)
	}
	sReject := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/reject", sDraft.ID),
		map[string]any{"reason": "越权驳回"}, sectionAdmin)
	qaMustStatus(t, sReject, http.StatusForbidden, "S rejects")
	// D（值班员）同样被挡。
	dApprove := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", sDraft.ID), nil, dispatcher)
	qaMustStatus(t, dApprove, http.StatusForbidden, "D approves")

	// ③ S 操作**他域**的申请单 → 403 CODE_DOM_FORBIDDEN（写路径按中心复核）。
	xPatch := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/code-requests/%d", sDraft.ID),
		map[string]any{"purpose": "跨中心改单"}, sectionB)
	qaMustStatus(t, xPatch, http.StatusForbidden, "S of dom B patches dom A request")
	if code, _ := qaErr(t, xPatch); code != "mechops.code_dom_forbidden" {
		t.Errorf("跨中心改单 code = %q, want mechops.code_dom_forbidden", code)
	}
	xSubmit := s.do(t, http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", sDraft.ID), nil, sectionB)
	qaMustStatus(t, xSubmit, http.StatusForbidden, "S of dom B submits dom A request")
	if code, _ := qaErr(t, xSubmit); code != "mechops.code_dom_forbidden" {
		t.Errorf("跨中心提交 code = %q, want mechops.code_dom_forbidden", code)
	}
	// 列表同样不泄露他域的申请单（域过滤是数据级隔离）。
	list := s.do(t, http.MethodGet, "/v1/mechops/code-requests", nil, sectionB)
	qaMustStatus(t, list, http.StatusOK, "list as S of dom B")
	var items qaItems
	list.JSON(t, &items)
	for _, raw := range items.Items {
		var v qaReqView
		if err := json.Unmarshal(raw, &v); err == nil && v.Dom == fixtures.DomA {
			t.Errorf("dom B 的 S 看到了 dom A 的申请单 %s", v.RequestNo)
		}
	}

	// ④ V / F 无导出权：403（路由守卫 resources:export 先挡）。
	vExport := h.do(http.MethodGet, "/v1/mechops/code-query/export?keyword=XT5", nil, viewer)
	qaMustStatus(t, vExport, http.StatusForbidden, "V exports code query")
	vQuery := h.do(http.MethodGet, "/v1/mechops/code-query?keyword=XT5", nil, viewer)
	qaMustStatus(t, vQuery, http.StatusOK, "V reads code query")

	field := s.add("qa-field", 4004, "mechops_field", false, fixtures.DomA)
	fExport := s.do(t, http.MethodGet, "/v1/mechops/code-query/export?keyword=XT5", nil, field)
	qaMustStatus(t, fExport, http.StatusForbidden, "F exports code query")
	fQuery := s.do(t, http.MethodGet, "/v1/mechops/code-query?keyword=XT5", nil, field)
	qaMustStatus(t, fQuery, http.StatusOK, "F reads code query")

	// 用例层的第二道：直接用 F 的 Scope 调导出用例 → CODE_EXPORT_FORBIDDEN。
	fScope := bizmechops.Scope{
		UserID: 4004, UserName: "技师", Role: bizmechops.RoleField, Domains: []string{fixtures.DomA},
	}
	if _, err := h.Domain.ExportCodes(context.Background(), fScope,
		bizmechops.CodeQueryInput{Keyword: "XT5"}); !errors.Is(err, bizmechops.ErrCodeExportForbidden) {
		t.Errorf("F 调 ExportCodes err = %v, want ErrCodeExportForbidden", err)
	}

	// ⑤ 字典写只有 A：S 被拒 403。
	dictByS := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
		"dict_type": "equ_name", "added_codes": []map[string]any{{"code": "SB910", "name": "越权新增"}},
	}, sectionAdmin)
	qaMustStatus(t, dictByS, http.StatusForbidden, "S adds dict version")
	// 字典读：V 有 types:list → 200。
	dictRead := h.do(http.MethodGet, "/v1/mechops/code-dict/versions", nil, viewer)
	qaMustStatus(t, dictRead, http.StatusOK, "V reads dict versions")
}

// ---------------------------------------------------------------------------
// AC-109-5：字典版本
// ---------------------------------------------------------------------------

func TestQA109_5_DictVersionGatesSubmission(t *testing.T) {
	h := newHarness(t)

	// ① 未入字典的名称码：提交 → 400 CODE_DICT_MISSING，data 带候选。
	draft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB900", 1)
	missing := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", draft.ID), nil, sectionAdmin)
	qaMustStatus(t, missing, http.StatusBadRequest, "submit with unknown equ_code")
	code, data := qaErr(t, missing)
	if code != "mechops.code_dict_missing" {
		t.Fatalf("code = %q, want mechops.code_dict_missing", code)
	}
	list, _ := data["missing"].([]any)
	if len(list) == 0 {
		t.Fatalf("data.missing 为空：%v", data)
	}
	first, _ := list[0].(map[string]any)
	if first["field"] != "equ_code" || first["value"] != "SB900" {
		t.Errorf("missing[0] = %v, want {field:equ_code, value:SB900}", first)
	}
	if cands, _ := first["candidates"].([]any); len(cands) == 0 {
		t.Errorf("missing[0].candidates 为空（回带候选才让人一次改对）")
	}
	// 提交失败不能留下草稿（先建草稿再改状态的顺序反向保证了这一点）。
	if got := len(qaLiveDrafts(t, h, draft.ID)); got != 0 {
		t.Errorf("提交失败却建了 %d 条草稿", got)
	}

	// ② A 追加 v2（新增 SB900）→ 该码立刻可用于提交。
	add := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
		"dict_type": "equ_name", "expected_version": "v1",
		"added_codes": []map[string]any{{"code": "SB900", "name": "新增设备"}},
		"remark":      "验收新增",
	}, super)
	qaMustStatus(t, add, http.StatusCreated, "append dict version")
	var ver struct {
		DictType       string `json:"dict_type"`
		Version        string `json:"version"`
		AddedCodesJSON string `json:"added_codes_json"`
	}
	add.JSON(t, &ver)
	if ver.Version != "v2" {
		t.Errorf("新版本号 = %q, want v2", ver.Version)
	}
	resubmit := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", draft.ID), nil, sectionAdmin)
	qaMustStatus(t, resubmit, http.StatusOK, "submit after dict v2")

	// ③ 重复码（对已存在版本 / 对内置基线）→ 409 CODE_DICT_DUPLICATE。
	for _, dup := range []map[string]any{
		{"code": "SB900", "name": "再录一次"},
		{"code": "SB010", "name": "撞内置基线"},
	} {
		dupResp := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
			"dict_type": "equ_name", "expected_version": "v2",
			"added_codes": []map[string]any{dup},
		}, super)
		qaMustStatus(t, dupResp, http.StatusConflict, fmt.Sprintf("duplicate dict code %v", dup["code"]))
		if c, _ := qaErr(t, dupResp); c != "mechops.code_dict_duplicate" {
			t.Errorf("重复码 code = %q, want mechops.code_dict_duplicate", c)
		}
	}

	// ④ 乐观锁：expected_version 与当前最新不一致 → 409 CODE_DICT_VERSION_CONFLICT。
	stale := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
		"dict_type": "equ_name", "expected_version": "v1",
		"added_codes": []map[string]any{{"code": "SB901", "name": "版本冲突"}},
	}, super)
	qaMustStatus(t, stale, http.StatusConflict, "stale expected_version")
	if c, d := qaErr(t, stale); c != "mechops.code_dict_version_conflict" || d["current"] != "v2" {
		t.Errorf("乐观锁 = (%q, current=%v), want (code_dict_version_conflict, v2)", c, d["current"])
	}

	// ⑤ 未来生效的版本不算可用（R-109-6 的验收原文）。
	future := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
		"dict_type": "equ_name", "expected_version": "v2",
		"added_codes":  []map[string]any{{"code": "SB902", "name": "下月生效"}},
		"effective_at": time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339),
	}, super)
	qaMustStatus(t, future, http.StatusCreated, "append future dict version")
	futDraft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB902", 1)
	futSubmit := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/submit", futDraft.ID), nil, sectionAdmin)
	qaMustStatus(t, futSubmit, http.StatusBadRequest, "submit with not-yet-effective code")
	if c, _ := qaErr(t, futSubmit); c != "mechops.code_dict_missing" {
		t.Errorf("未生效版本 code = %q, want mechops.code_dict_missing", c)
	}

	// ⑥ 非 A 新增字典版本 → 403（路由守卫 types:write）。
	byS := h.do(http.MethodPost, "/v1/mechops/code-dict/versions", map[string]any{
		"dict_type": "equ_name", "added_codes": []map[string]any{{"code": "SB950", "name": "越权"}},
	}, sectionAdmin)
	qaMustStatus(t, byS, http.StatusForbidden, "S appends dict version")
}

// ---------------------------------------------------------------------------
// AC-109-6：编码查询与导出留痕
// ---------------------------------------------------------------------------

func TestQA109_6_CodeQueryAndExport(t *testing.T) {
	h := newHarness(t)
	repo := qaRepo(h)

	// 造三种目标：一张已赋码的单（dom A）、一张 pending 草稿、一台他域设备。
	approved := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 1)
	submitQARequest(t, h, sectionAdmin, approved.ID)
	appr := h.do(http.MethodPost, fmt.Sprintf("/v1/mechops/code-requests/%d/approve", approved.ID), nil, super)
	qaMustStatus(t, appr, http.StatusOK, "approve for query fixture")
	var av qaReqView
	appr.JSON(t, &av)
	code := av.AssignedCodes[0]

	pending := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB020", 1)
	submitQARequest(t, h, sectionAdmin, pending.ID)

	foreign := &mechops.Resource{
		ResourceCode: "XT5-SB010-ST-T02-0001", Name: "他域设备", ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-B", SectionCode: fixtures.SectionB, Dom: fixtures.DomB,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), foreign); err != nil {
		t.Fatalf("create foreign resource: %v", err)
	}

	query := func(q string) []map[string]any {
		t.Helper()
		resp := h.do(http.MethodGet, "/v1/mechops/code-query?"+q, nil, sectionAdmin)
		qaMustStatus(t, resp, http.StatusOK, "code-query?"+q)
		var items qaItems
		resp.JSON(t, &items)
		out := make([]map[string]any, 0, len(items.Items))
		for _, raw := range items.Items {
			var row map[string]any
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatalf("decode query row: %v", err)
			}
			out = append(out, row)
		}
		return out
	}

	// ① 空关键字 → 空列表（不是全表）。
	if rows := query("keyword="); len(rows) != 0 {
		t.Errorf("空关键字返回 %d 行，want 0", len(rows))
	}

	// ② 命中已赋码主码：format_ok=true、exists=true。
	rows := query("keyword=" + code)
	if len(rows) != 1 {
		t.Fatalf("按主码查询 = %d 行, want 1", len(rows))
	}
	row := rows[0]
	if row["code"] != code || row["format_ok"] != true || row["exists"] != true {
		t.Errorf("命中行 = %v（want code=%s format_ok=true exists=true）", row, code)
	}
	if row["code_state"] != "approved" || row["lifecycle_state"] != "planning" {
		t.Errorf("命中行 = (code_state %v, lifecycle %v), want (approved, planning)",
			row["code_state"], row["lifecycle_state"])
	}

	// ③ 占位码：exists=true 但 format_ok=false（占位码不是省标主码）。
	pendingRows := query("keyword=PENDING-")
	if len(pendingRows) == 0 {
		t.Fatal("按 PENDING- 查询应有命中（本单草稿）")
	}
	for _, r := range pendingRows {
		if r["format_ok"] == true {
			t.Errorf("占位码 %v 的 format_ok=true（R-109-4 的结构性保证失效）", r["code"])
		}
	}

	// ④ 无命中的合法主码 → 单行 exists=false、format_ok=true。
	miss := query("keyword=XT5-SB010-ST-T01-9999")
	if len(miss) != 1 || miss[0]["exists"] != false || miss[0]["format_ok"] != true {
		t.Errorf("无命中 = %v, want 单行 exists=false format_ok=true", miss)
	}

	// ⑤ 非法码 → 单行 exists=false、format_ok=false。
	bad := query("keyword=%40%40not-a-code")
	if len(bad) != 1 || bad[0]["exists"] != false || bad[0]["format_ok"] != false {
		t.Errorf("非法码 = %v, want 单行 exists=false format_ok=false", bad)
	}

	// ⑥ 按名称 / 位置码也能查（匹配面不止主码）。
	if got := query("keyword=" + "射流风机"); len(got) == 0 {
		t.Error("按名称查询无命中（匹配面应含 name）")
	}
	if got := query("keyword=ST-T01"); len(got) == 0 {
		t.Error("按位置码查询无命中（匹配面应含 equip_position_code）")
	}

	// ⑦ 域隔离：他域设备不泄露（命中不了 → 落回"无命中"单行）。
	leak := query("keyword=XT5-SB010-ST-T02-0001")
	for _, r := range leak {
		if r["exists"] == true {
			t.Errorf("dom A 的查询命中了 dom B 的设备：%v", r)
		}
	}
	// 显式传域外 dom：空集（不是 403、也不是全量）。
	outDom := query("keyword=XT5&dom=" + fixtures.DomB)
	if len(outDom) != 0 {
		t.Errorf("传域外 dom 返回 %d 行, want 0", len(outDom))
	}

	// ⑧ 导出留痕：CSV 表头 13 列 + 一条 mechops_code_export 审计。
	exp := h.do(http.MethodGet, "/v1/mechops/code-query/export?keyword="+code, nil, sectionAdmin)
	qaMustStatus(t, exp, http.StatusOK, "export code query")
	if ct := exp.Header.Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}
	if cd := exp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("Content-Disposition = %q, want attachment", cd)
	}
	records := qaReadCSV(t, exp.Body)
	if len(records) != 2 {
		t.Fatalf("导出 = %d 行（含表头）, want 2", len(records))
	}
	wantHeader := []string{
		"code", "format_ok", "exists", "legacy_matched", "resource_id", "name",
		"type_code", "dom", "lifecycle_state", "code_state", "site_name", "std_status", "legacy_code",
	}
	if len(records[0]) != len(wantHeader) {
		t.Fatalf("导出表头 %d 列, want %d：%v", len(records[0]), len(wantHeader), records[0])
	}
	for i, col := range wantHeader {
		if records[0][i] != col {
			t.Errorf("表头第 %d 列 = %q, want %q", i+1, records[0][i], col)
		}
	}
	if records[1][0] != code || records[1][1] != "true" || records[1][2] != "true" {
		t.Errorf("导出行 = %v, want 含 %s 且 format_ok/exists 为 true", records[1], code)
	}

	var auditRows int64
	h.DB.Model(&qaAuditRow{}).Where("action = ?", "mechops_code_export").Count(&auditRows)
	if auditRows == 0 {
		t.Error("导出未留痕：audit_logs 里没有 action=mechops_code_export 的行")
	}
	// 审计 payload 应带导出行数（只写"谁导了"而不写"导走多少"等于没记录影响面）。
	var payload string
	h.DB.Model(&qaAuditRow{}).Where("action = ?", "mechops_code_export").
		Order("id desc").Limit(1).Pluck("payload_json", &payload)
	if !strings.Contains(payload, "rows") {
		t.Errorf("导出审计 payload 未带条数：%q", payload)
	}
}

// ---------------------------------------------------------------------------
// FR-108：legacy_code 回填幂等 / 旧码反查 / std_status / 系统字段不可覆盖
// ---------------------------------------------------------------------------

func TestQA108_LegacyBackfillAndReverseLookup(t *testing.T) {
	h := newHarness(t)
	repo := qaRepo(h)

	// 三行存量：普通旧码、占位码、已经有 legacy_code 的行。
	plain := &mechops.Resource{
		ResourceCode: "QA-OLD-1", Name: "存量设备", ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-A", SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), plain); err != nil {
		t.Fatalf("create plain: %v", err)
	}
	pendingRes := &mechops.Resource{
		ResourceCode: "PENDING-CR-20261218-9999-01", Name: "占位草稿", ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-A", SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), pendingRes); err != nil {
		t.Fatalf("create pending: %v", err)
	}
	preset := &mechops.Resource{
		ResourceCode: "QA-NEW-1", LegacyCode: "QA-LEGACY-EXISTING", Name: "已有旧码", ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-A", SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), preset); err != nil {
		t.Fatalf("create preset: %v", err)
	}

	// ① 跑一次迁移：普通行填上、占位行跳过、已有旧码的行一个字节都不改。
	if err := mechopsdata.Migrate(h.DB, true); err != nil {
		t.Fatalf("Migrate #1: %v", err)
	}
	if got := qaResource(t, h, plain.ID); got.LegacyCode != "QA-OLD-1" {
		t.Errorf("回填后 legacy_code = %q, want QA-OLD-1", got.LegacyCode)
	}
	if got := qaResource(t, h, pendingRes.ID); got.LegacyCode != "" {
		t.Errorf("占位码行被回填了 legacy_code = %q（应跳过 PENDING-）", got.LegacyCode)
	}
	if got := qaResource(t, h, preset.ID); got.LegacyCode != "QA-LEGACY-EXISTING" {
		t.Errorf("已有 legacy_code 被覆盖：%q", got.LegacyCode)
	}
	if got := qaResource(t, h, plain.ID); got.ResourceCode != "QA-OLD-1" {
		t.Errorf("回填改了 resource_code：%q（PD-02 的改主码是独立变更）", got.ResourceCode)
	}

	// ② 再跑一次：可回填的行数归零（幂等，重复执行 0 变更）。
	var remaining int64
	h.DB.Model(&mechops.Resource{}).
		Where("legacy_code = '' AND resource_code <> '' AND resource_code NOT LIKE ? AND delete_marker = 0",
			"PENDING-%").Count(&remaining)
	if remaining != 0 {
		t.Errorf("第一次回填后仍有 %d 行待回填（幂等性不成立）", remaining)
	}
	if err := mechopsdata.Migrate(h.DB, true); err != nil {
		t.Fatalf("Migrate #2: %v", err)
	}
	var after int64
	h.DB.Model(&mechops.Resource{}).
		Where("legacy_code = '' AND resource_code <> '' AND resource_code NOT LIKE ? AND delete_marker = 0",
			"PENDING-%").Count(&after)
	if after != 0 {
		t.Errorf("第二次回填改动了 %d 行, want 0", after)
	}
	if got := qaResource(t, h, preset.ID); got.LegacyCode != "QA-LEGACY-EXISTING" {
		t.Errorf("第二次回填覆盖了已有 legacy_code：%q", got.LegacyCode)
	}

	// ③ 旧码反查：scan 主码未命中 → 落到 legacy_code，响应带 legacy_matched。
	scanLegacy := h.do(http.MethodGet, "/v1/mechops/scan/QA-LEGACY-EXISTING", nil, super)
	qaMustStatus(t, scanLegacy, http.StatusOK, "scan by legacy code")
	var detail struct {
		Resource      *mechops.Resource `json:"resource"`
		LegacyMatched bool              `json:"legacy_matched"`
		ID            uint64            `json:"id"`
	}
	scanLegacy.JSON(t, &detail)
	matchedID := detail.ID
	if matchedID == 0 && detail.Resource != nil {
		matchedID = detail.Resource.ID
	}
	if matchedID != preset.ID {
		t.Errorf("旧码命中 = %d, want %d", matchedID, preset.ID)
	}
	if !detail.LegacyMatched {
		t.Error("scan 旧码命中时 legacy_matched 应为 true")
	}

	// ④ 主码命中不带 legacy_matched（响应结构与改动前一致）。
	scanMain := h.do(http.MethodGet, "/v1/mechops/scan/QA-NEW-1", nil, super)
	qaMustStatus(t, scanMain, http.StatusOK, "scan by main code")
	var mainDetail struct {
		LegacyMatched bool `json:"legacy_matched"`
	}
	scanMain.JSON(t, &mainDetail)
	if mainDetail.LegacyMatched {
		t.Error("主码命中时 legacy_matched 不该为 true")
	}

	// ⑤ 主码优先：另一台设备的 legacy_code 恰好等于这台的主码 → 命中的是主码那台。
	collide := &mechops.Resource{
		ResourceCode: "QA-COLLIDE-9", LegacyCode: "QA-NEW-1", Name: "撞码设备", ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-A", SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), collide); err != nil {
		t.Fatalf("create collide: %v", err)
	}
	scanBoth := h.do(http.MethodGet, "/v1/mechops/scan/QA-NEW-1", nil, super)
	qaMustStatus(t, scanBoth, http.StatusOK, "scan ambiguous code")
	var bothDetail struct {
		ID            uint64 `json:"id"`
		LegacyMatched bool   `json:"legacy_matched"`
	}
	scanBoth.JSON(t, &bothDetail)
	if bothDetail.ID != preset.ID || bothDetail.LegacyMatched {
		t.Errorf("主码/旧码同时命中 = (id %d, legacy_matched %v), want (id %d, false)",
			bothDetail.ID, bothDetail.LegacyMatched, preset.ID)
	}
}

func TestQA108_StdStatusDerivationAndSystemFields(t *testing.T) {
	h := newHarness(t)
	repo := qaRepo(h)

	cases := []struct {
		name      string
		lifecycle string
		status    string
		want      string
	}{
		{"planning", mechops.LifecyclePlanning, mechops.StatusUnknown, "1"},
		{"purchased", mechops.LifecyclePurchased, mechops.StatusOffline, "1"},
		{"in_service_normal", mechops.LifecycleInService, mechops.StatusOnline, "1"},
		{"in_service_degraded", mechops.LifecycleInService, mechops.StatusDegraded, "2"},
		{"installed_offline", mechops.LifecycleInstalled, mechops.StatusOffline, "2"},
		{"retired", mechops.LifecycleRetired, mechops.StatusOnline, "3"},
	}
	for i, tc := range cases {
		res := &mechops.Resource{
			ResourceCode: fmt.Sprintf("QA-STD-%d", i+1), Name: tc.name, ResourceType: "switch",
			SiteID: 1, SiteCode: "SITE-A", SectionCode: fixtures.SectionA, Dom: fixtures.DomA,
			Status: tc.status, Reachability: mechops.ReachabilityUnknown,
			Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
			LifecycleState: tc.lifecycle, LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
		}
		if err := repo.CreateResource(context.Background(), res); err != nil {
			t.Fatalf("create %s: %v", tc.name, err)
		}
		resp := h.do(http.MethodGet, fmt.Sprintf("/v1/mechops/resources/%d", res.ID), nil, super)
		qaMustStatus(t, resp, http.StatusOK, "get resource "+tc.name)
		var got struct {
			StdStatus string `json:"std_status"`
		}
		resp.JSON(t, &got)
		if got.StdStatus != tc.want {
			t.Errorf("%s（%s/%s）std_status = %q, want %q", tc.name, tc.lifecycle, tc.status, got.StdStatus, tc.want)
		}
	}

	// 系统维护字段不可被页面 PATCH 覆盖：code_state / legacy_code / code_request_id
	// 都不在可写白名单里（否则 R-109-4 的守卫会被一次 PATCH 静默解掉）。
	draft := seedQARequest(t, h, sectionAdmin, fixtures.DomA, "SB010", 1)
	submitQARequest(t, h, sectionAdmin, draft.ID)
	live := qaLiveDrafts(t, h, draft.ID)
	resID := live[0].ID
	patch := h.do(http.MethodPatch, fmt.Sprintf("/v1/mechops/resources/%d", resID), map[string]any{
		"name":            "被改名（这一项应当生效）",
		"code_state":      "approved",
		"legacy_code":     "HACK-LEGACY",
		"code_request_id": 999999,
	}, sectionAdmin)
	qaMustStatus(t, patch, http.StatusOK, "patch pending draft with system fields")
	got := qaResource(t, h, resID)
	if got.CodeState != "pending" {
		t.Errorf("PATCH 把 code_state 改成了 %q（系统维护字段必须忽略）", got.CodeState)
	}
	if got.LegacyCode != "" {
		t.Errorf("PATCH 写入了 legacy_code = %q", got.LegacyCode)
	}
	if got.CodeRequestID == nil || *got.CodeRequestID != draft.ID {
		t.Errorf("PATCH 改动了 code_request_id（got %v）", got.CodeRequestID)
	}
	if got.Name != "被改名（这一项应当生效）" {
		t.Errorf("普通字段 name 没生效：%q（PATCH 没走到）", got.Name)
	}
}

// ---------------------------------------------------------------------------
// CSV 解析助手
// ---------------------------------------------------------------------------

func qaReadCSV(t *testing.T, body []byte) [][]string {
	t.Helper()
	text := strings.TrimPrefix(string(body), "\ufeff")
	rd := csv.NewReader(strings.NewReader(text))
	rd.FieldsPerRecord = -1
	rows, err := rd.ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v (raw=%.200s)", err, text)
	}
	return rows
}
