package mechops

// ---------------------------------------------------------------------------
// T-32 HTTP 层验收（FR-403）：技术员档案三条路由
//
// 六组断言：
//
//	① `GET /technicians` 200 + {items,total}，section / on_duty 过滤下推
//	② `POST` 撞 user_id → 409 `mechops.technician_exists` + details.technician_id
//	   （**不 upsert**：已有技能一字不变）
//	③ `POST` 未知 user → 400 `mechops.unknown_user`；目录不可用时接受登记
//	④ `PATCH` 只带 on_duty → 200 且 duty_state 变 on（时间戳同写）；
//	   F 改自己 on_duty 200 / 改自己其它字段 403 / 改别人 403 / 建档案 403
//	⑤ 权限：F 读得住（orders:list）、写面只有 on_duty；V 写不住
//	⑥ 诊断标记：`user_missing`（账号已删）与 `skills_invalid`（坏 JSON）在响应里
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// technicianRouteServer 复用 routes_dispatch_test.go 的 site/technician 装配。
type technicianRouteServer struct{ *dispatchRouteServer }

func newTechnicianRouteServer(t *testing.T, role string) *technicianRouteServer {
	t.Helper()
	return &technicianRouteServer{dispatchRouteServer: newDispatchRouteServer(t, role)}
}

// technicianID 按 user_id 取技术员表主键（PATCH 的路径参数是它）。
func (s *technicianRouteServer) technicianID(t *testing.T, userID uint64) uint64 {
	t.Helper()
	for _, row := range s.techs.rows {
		if row.UserID == userID {
			return row.ID
		}
	}
	t.Fatalf("fixture 里没有 user_id %d 的技术员", userID)
	return 0
}

// ---------------------------------------------------------------------------
// ① 名录
// ---------------------------------------------------------------------------

func TestListTechniciansEndpoint(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/technicians?page_size=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []struct {
			ID                 uint64 `json:"id"`
			UserID             uint64 `json:"user_id"`
			Name               string `json:"name"`
			HomeSiteCode       string `json:"home_site_code"`
			SectionCode        string `json:"section_code"`
			DutyState          string `json:"duty_state"`
			UserStatus         string `json:"user_status"`
			UserMissing        bool   `json:"user_missing"`
			SkillsUnregistered bool   `json:"skills_unregistered"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if body.Total == 0 || len(body.Items) == 0 {
		t.Fatal("名录是空的（fixture 里有 5 个人）")
	}
	found := false
	for _, item := range body.Items {
		if item.UserID == routeTechZhang {
			found = true
			if item.Name != "张伟" || item.SectionCode != "SEC-1" || item.HomeSiteCode != "TUN-A" {
				t.Fatalf("张伟的行 = %+v", item)
			}
			if item.DutyState != "on" {
				t.Fatalf("duty_state = %q, want on", item.DutyState)
			}
			if item.UserStatus != "active" {
				t.Fatalf("user_status = %q, want active（目录可用时必须回填账号状态）", item.UserStatus)
			}
		}
	}
	if !found {
		t.Fatal("张伟不在名录里")
	}
}

func TestListTechniciansSectionFilter(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	rec := s.do(t, http.MethodGet, "/v1/mechops/technicians?section_code=SEC-2", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Items []struct {
			UserID      uint64 `json:"user_id"`
			SectionCode string `json:"section_code"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// SEC-2 只有王五一个人：多一行就说明 section 过滤没下推（调度会看到全域的人）。
	if body.Total != 1 || len(body.Items) != 1 || body.Items[0].UserID != routeTechCross {
		t.Fatalf("SEC-2 名录 = %+v（total %d），want 只有王五", body.Items, body.Total)
	}

	// on_duty=false：只看"谁没点上班"（核对排班的真实需求）。
	off := s.do(t, http.MethodGet, "/v1/mechops/technicians?on_duty=0", "")
	if off.Code != http.StatusOK {
		t.Fatalf("status = %d", off.Code)
	}
	var offBody struct {
		Items []struct {
			UserID    uint64 `json:"user_id"`
			DutyState string `json:"duty_state"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal(off.Body.Bytes(), &offBody); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if offBody.Total != 1 || len(offBody.Items) != 1 || offBody.Items[0].UserID != routeTechOff {
		t.Fatalf("下班的人 = %+v（total %d），want 只有孙七", offBody.Items, offBody.Total)
	}
	if offBody.Items[0].DutyState != "off" {
		t.Fatalf("duty_state = %q, want off", offBody.Items[0].DutyState)
	}
}

// ---------------------------------------------------------------------------
// ② POST 撞 user_id → 409，且不覆盖
// ---------------------------------------------------------------------------

func TestCreateTechnicianEndpointConflict(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	before := s.techs.rows[0].SkillsJSON
	rec := s.do(t, http.MethodPost, "/v1/mechops/technicians",
		fmt.Sprintf(`{"user_id":%d,"name":"冒名者","team_code":"TUN-X-9","home_site_id":3,"skills":{"resource_types":["server"]}}`, routeTechZhang))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409（body=%s）", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env.Code != "mechops.technician_exists" {
		t.Fatalf("code = %q, want mechops.technician_exists（拿到 mechops.conflict 说明 mapError 的顺序反了）", env.Code)
	}
	var detail struct {
		TechnicianID uint64 `json:"technician_id"`
		UserID       uint64 `json:"user_id"`
	}
	if err := json.Unmarshal(env.Details, &detail); err != nil {
		t.Fatalf("decode details: %v（raw=%s）", err, env.Details)
	}
	if detail.TechnicianID == 0 || detail.UserID != routeTechZhang {
		t.Fatalf("details = %+v，调用方要靠 technician_id 直接跳去 PATCH", detail)
	}
	// ⚠️ 一列都不能被覆盖。
	if s.techs.rows[0].SkillsJSON != before {
		t.Fatal("409 之后已有技能被覆盖了 —— 这就是禁止 upsert 的理由")
	}
	if s.techs.rows[0].Name != "张伟" {
		t.Fatalf("名字被覆盖成 %q", s.techs.rows[0].Name)
	}
	if len(s.techs.rows) != 5 {
		t.Fatalf("行数 = %d, want 5", len(s.techs.rows))
	}
}

func TestCreateTechnicianEndpointSuccess(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	s.dir.statuses[8001] = "active"
	rec := s.do(t, http.MethodPost, "/v1/mechops/technicians",
		`{"user_id":8001,"name":"新同事","team_code":"TUN-A-3","home_site_id":3,"skills":{"resource_types":["camera"],"fault_families":["unreachable"]},"on_duty":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view struct {
		ID          uint64 `json:"id"`
		UserID      uint64 `json:"user_id"`
		DutyState   string `json:"duty_state"`
		SectionCode string `json:"section_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.ID == 0 || view.UserID != 8001 || view.SectionCode != "SEC-1" {
		t.Fatalf("view = %+v", view)
	}
	if view.DutyState != "on" {
		t.Fatalf("on_duty=true 登记后 duty_state = %q, want on（时间戳必须同写）", view.DutyState)
	}
}

// ---------------------------------------------------------------------------
// ③ 未知 user / 目录不可用
// ---------------------------------------------------------------------------

func TestCreateTechnicianUnknownUser400(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	rec := s.do(t, http.MethodPost, "/v1/mechops/technicians",
		`{"user_id":999999,"name":"查无此人","home_site_id":3}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.unknown_user" {
		t.Fatalf("code = %q, want mechops.unknown_user", env.Code)
	}
}

// ---------------------------------------------------------------------------
// ④ PATCH
// ---------------------------------------------------------------------------

func TestPatchTechnicianOnDutyOnly(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	id := s.technicianID(t, routeTechZhang)
	// 先把张伟弄成 stale（时间戳 30 小时前）。
	old := s.techs.rows[0].OnDutyUpdatedAt
	stale := old.Add(-60 * 60 * 24 * 30)
	s.techs.rows[0].OnDutyUpdatedAt = &stale

	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{"on_duty":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var view struct {
		OnDuty          bool   `json:"on_duty"`
		DutyState       string `json:"duty_state"`
		OnDutyUpdatedAt string `json:"on_duty_updated_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !view.OnDuty {
		t.Fatal("on_duty 没被设成 true")
	}
	// 只改布尔不写时间戳时，这里会是 stale —— 整个三态设计失效。
	if view.DutyState != "on" {
		t.Fatalf("duty_state = %q, want on（on_duty_updated_at 必须同一条 UPDATE 写）", view.DutyState)
	}
	if view.OnDutyUpdatedAt == "" {
		t.Fatal("on_duty_updated_at 没回显")
	}
}

func TestPatchTechnicianNotFound(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	rec := s.do(t, http.MethodPatch, "/v1/mechops/technicians/9999", `{"name":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.technician_not_found" {
		t.Fatalf("code = %q, want mechops.technician_not_found", env.Code)
	}
}

func TestPatchTechnicianInvalidSkill400(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	id := s.technicianID(t, routeTechZhang)
	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id),
		`{"skills":{"fault_families":["not_a_family"]}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env.Code != "mechops.invalid_argument" {
		t.Fatalf("code = %q, want mechops.invalid_argument", env.Code)
	}
}

// ---------------------------------------------------------------------------
// ⑤ F / V 的写面
// ---------------------------------------------------------------------------

func TestTechnicianWritePermissions(t *testing.T) {
	t.Run("F 建档案 403", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "field")
		rec := s.do(t, http.MethodPost, "/v1/mechops/technicians",
			`{"user_id":4242,"name":"我自己","home_site_id":1}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403（F 有 orders:write，照字面实现他能给自己加技能）", rec.Code)
		}
		if len(s.techs.rows) != 5 {
			t.Fatal("403 之后不该新增行")
		}
	})

	t.Run("F 改自己的 on_duty 200", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "field")
		id := s.technicianID(t, routeFieldUserID)
		rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{"on_duty":false}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
		}
	})

	t.Run("F 改自己的其它字段 403", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "field")
		id := s.technicianID(t, routeFieldUserID)
		rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{"name":"我自己改名"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403（F 的写面只有 on_duty）", rec.Code)
		}
	})

	t.Run("F 改别人 403", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "field")
		id := s.technicianID(t, routeTechZhang)
		rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{"on_duty":true}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403（哪怕只有 on_duty）", rec.Code)
		}
	})

	t.Run("F 读名录 200", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "field")
		rec := s.do(t, http.MethodGet, "/v1/mechops/technicians", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200（花名册是派单面板的一部分，F 只读）", rec.Code)
		}
	})

	t.Run("V 写不住", func(t *testing.T) {
		s := newTechnicianRouteServer(t, "viewer")
		id := s.technicianID(t, routeTechZhang)
		if rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{"on_duty":true}`); rec.Code != http.StatusForbidden {
			t.Fatalf("V PATCH status = %d, want 403", rec.Code)
		}
		if rec := s.do(t, http.MethodPost, "/v1/mechops/technicians", `{"user_id":8002,"home_site_id":1}`); rec.Code != http.StatusForbidden {
			t.Fatalf("V POST status = %d, want 403", rec.Code)
		}
	})
}

// ---------------------------------------------------------------------------
// ⑥ 诊断标记
// ---------------------------------------------------------------------------

func TestListTechniciansDiagnosticFlags(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	// 李强：账号从目录里消失 + skills_json 坏掉。
	for _, row := range s.techs.rows {
		if row.UserID == routeTechLi {
			row.SkillsJSON = "{broken"
		}
	}
	delete(s.dir.statuses, routeTechLi)

	rec := s.do(t, http.MethodGet, "/v1/mechops/technicians?page_size=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Items []struct {
			UserID             uint64 `json:"user_id"`
			UserMissing        bool   `json:"user_missing"`
			UserStatus         string `json:"user_status"`
			SkillsInvalid      bool   `json:"skills_invalid"`
			SkillsUnregistered bool   `json:"skills_unregistered"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var found bool
	for _, item := range body.Items {
		if item.UserID != routeTechLi {
			continue
		}
		found = true
		if !item.UserMissing {
			t.Fatal("账号已删的行必须带 user_missing=true")
		}
		if item.UserStatus != "" {
			t.Fatalf("user_status = %q，want 空串（目录里没有这个人，不能写 active 也不能写 unknown）", item.UserStatus)
		}
		if !item.SkillsInvalid {
			t.Fatal("坏 skills_json 必须带 skills_invalid=true（不是 500）")
		}
		if !item.SkillsUnregistered {
			t.Fatal("坏 skills_json 按未登记处理")
		}
	}
	if !found {
		t.Fatal("李强从名录里消失了（坏数据不该让行消失）")
	}
}

// 空 body 的 PATCH → 400（一个可改字段都没带）。
func TestPatchTechnicianEmptyBody400(t *testing.T) {
	s := newTechnicianRouteServer(t, "admin")
	id := s.technicianID(t, routeTechZhang)
	rec := s.do(t, http.MethodPatch, fmt.Sprintf("/v1/mechops/technicians/%d", id), `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（body=%s）", rec.Code, rec.Body.String())
	}
}
