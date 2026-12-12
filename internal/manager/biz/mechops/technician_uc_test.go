package mechops

// ---------------------------------------------------------------------------
// T-32 / FR-403 技术员档案用例的矩阵验证（名录 / 登记 / 修改）
//
// 五组断言，每一条都对应一个"会静默坏事"的具体后果：
//
//	① `POST` 撞 user_id → **409 且不覆盖已有技能**（不是 upsert）
//	② `PATCH` 只带 on_duty → on_duty_updated_at ≈ now（**同一条 UPDATE** 的不变量）
//	③ `PATCH` 的指针语义：缺键 = 不动（技能清空用显式空数组，不用"缺键"表达）
//	④ F 的写面：建档案 403 / 改他人 403 / 改自己非 on_duty 403 / 改自己 on_duty 200
//	⑤ 校验：未知 resource_type / 非法 fault_family / home_site 不存在 / user 不在目录
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// technicianHarness 用的是与派单同一套 fixture（站点 / 技术员 / 目录），
// 只额外提供"一个还没有档案的 user_id"与"一个录错的 user_id"。
type technicianHarness struct {
	*dispatchHarness
}

func newTechnicianHarness(t *testing.T) *technicianHarness {
	t.Helper()
	h := newDispatchHarness(t)
	// 目录里再多两个账号：techNew 没档案（可登记），techGhost 不在目录里（录错）。
	h.dir.statuses[2001] = "active"
	h.dir.statuses[2002] = "active"
	return &technicianHarness{dispatchHarness: h}
}

// createInput 是一份合法的最小登记请求。
func createInput(userID uint64) TechnicianCreateInput {
	return TechnicianCreateInput{
		UserID: userID, Name: "新同事", TeamCode: "TUN-A-3", HomeSiteID: 30,
		Skills: TechnicianSkills{
			ResourceTypes: []string{"camera"},
			FaultFamilies: []string{FaultFamilyUnreachable},
		},
		OnDuty: true,
	}
}

// ---------------------------------------------------------------------------
// ① POST 撞 user_id → 409，且不覆盖已有技能
// ---------------------------------------------------------------------------

func TestCreateTechnicianDuplicateUserIDIsConflictAndKeepsOldSkills(t *testing.T) {
	h := newTechnicianHarness(t)
	before, err := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	oldSkills := before.SkillsJSON
	oldName := before.Name
	oldSite := before.HomeSiteID

	_, err = h.svc.CreateTechnician(context.Background(), superScope(), createInput(techZhang))
	if err == nil {
		t.Fatal("重复 user_id 被接受了")
	}
	if !errors.Is(err, ErrTechnicianExists) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want ErrTechnicianExists + errs.ErrConflict（409）", err)
	}
	// details 必须带 technician_id：调用方直接跳去 PATCH，不用再查一遍。
	var detailed interface{ ErrorDetail() any }
	if !errors.As(err, &detailed) {
		t.Fatalf("409 必须带 details（technician_id），err=%v", err)
	}
	// ⚠️ 最关键的一条：**一行都不能被覆盖**。upsert 会用新人的技能覆盖老人的，
	// 而技能是手工录的、没有历史版本，不可撤销。
	after, gerr := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	if gerr != nil {
		t.Fatalf("existing row disappeared: %v", gerr)
	}
	if after.SkillsJSON != oldSkills || after.Name != oldName || after.HomeSiteID != oldSite {
		t.Fatalf("已有档案被覆盖了：skills %q→%q, name %q→%q, site %d→%d",
			oldSkills, after.SkillsJSON, oldName, after.Name, oldSite, after.HomeSiteID)
	}
	if len(h.techs.rows) != 8 {
		t.Fatalf("行数变成 %d，want 8（重复登记不得新增行）", len(h.techs.rows))
	}
}

func TestCreateTechnicianSucceeds(t *testing.T) {
	h := newTechnicianHarness(t)
	view, err := h.svc.CreateTechnician(context.Background(), superScope(), createInput(2001))
	if err != nil {
		t.Fatalf("CreateTechnician: %v", err)
	}
	if view.UserID != 2001 || view.TeamCode != "TUN-A-3" {
		t.Fatalf("view = %+v", view)
	}
	if view.SectionCode != "SEC-1" || view.HomeSiteCode != "TUN-A" {
		t.Fatalf("驻地站点没回显：%+v", view)
	}
	if view.DutyState != DutyStateOn {
		// 登记即当班必须盖时间戳，否则刚登记的人一出现在候选里就是 stale。
		t.Fatalf("on_duty=true 登记后 duty_state = %q, want on（on_duty_updated_at 必须同写）", view.DutyState)
	}
	if view.OnDutyUpdatedAt == nil {
		t.Fatal("on_duty=true 时 on_duty_updated_at 不能为空")
	}
	if view.SkillsUnregistered {
		t.Fatal("登记了技能却标成未登记")
	}
}

// ---------------------------------------------------------------------------
// ② PATCH 只带 on_duty → 时间戳同步更新（不变量）
// ---------------------------------------------------------------------------

func TestPatchOnDutyWritesTimestampInSameUpdate(t *testing.T) {
	h := newTechnicianHarness(t)
	// 先把张伟改成 stale（13 小时前确认过）。
	old := time.Now().Add(-13 * time.Hour)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	tech.OnDuty = true
	tech.OnDutyUpdatedAt = &old
	if DeriveDutyState(tech.OnDuty, tech.OnDutyUpdatedAt, time.Now()) != DutyStateStale {
		t.Fatal("前置条件不成立：应当先是 stale")
	}

	onDuty := true
	before := time.Now()
	view, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{OnDuty: &onDuty})
	if err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	// 只改布尔不写时间戳时，这里会读到 13 小时前的值 → 立刻被判 stale，
	// 整个三态设计失效。所以这条断言是那个 bug 的唯一探针。
	if view.OnDutyUpdatedAt == nil {
		t.Fatal("PATCH on_duty 之后 on_duty_updated_at 仍为空")
	}
	if view.OnDutyUpdatedAt.Before(before.Add(-2 * time.Second)) {
		t.Fatalf("on_duty_updated_at = %v，没有随本次 PATCH 刷新（读到的是旧值 %v）", *view.OnDutyUpdatedAt, old)
	}
	if view.DutyState != DutyStateOn {
		t.Fatalf("duty_state = %q, want on（时间戳与布尔必须同写）", view.DutyState)
	}

	// 反向：关掉 on_duty 同样要盖时间戳（否则下次打开时会读到很久以前的值）。
	off := false
	view, err = h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{OnDuty: &off})
	if err != nil {
		t.Fatalf("UpdateTechnician(off): %v", err)
	}
	if view.OnDuty {
		t.Fatal("on_duty 没被关掉")
	}
	if view.DutyState != DutyStateOff {
		t.Fatalf("duty_state = %q, want off", view.DutyState)
	}
	if view.OnDutyUpdatedAt == nil || view.OnDutyUpdatedAt.Before(before.Add(-2*time.Second)) {
		t.Fatalf("关掉 on_duty 时也必须刷新时间戳，got %v", view.OnDutyUpdatedAt)
	}
}

// ---------------------------------------------------------------------------
// ③ 指针语义：缺键 = 不动
// ---------------------------------------------------------------------------

func TestPatchPointerSemantics(t *testing.T) {
	h := newTechnicianHarness(t)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	oldSkills := tech.SkillsJSON
	oldTeam := tech.TeamCode
	oldSite := tech.HomeSiteID
	oldOnDuty := tech.OnDuty

	name := "张伟（借调）"
	view, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{Name: &name})
	if err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	if view.Name != name {
		t.Fatalf("name = %q, want %q", view.Name, name)
	}
	// 缺键的字段一个都不能变 —— 尤其 skills（用"缺键"表达清空会让人误删技能）。
	if view.TeamCode != oldTeam || view.HomeSiteID != oldSite || view.OnDuty != oldOnDuty {
		t.Fatalf("未提及的字段被改了：team %q→%q, site %d→%d, on_duty %v→%v",
			oldTeam, view.TeamCode, oldSite, view.HomeSiteID, oldOnDuty, view.OnDuty)
	}
	// 技能没被写空（store 的 Update 会把 skills_json 整列写回，读到的必须是原值）。
	if view.SkillsUnregistered {
		t.Fatalf("未提及 skills 却把技能清空了（原值 %q）", oldSkills)
	}

	// 清空技能用**显式空数组**：结果是"未登记"（技能分中性 50），不是 0。
	empty := TechnicianSkills{}
	view, err = h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{Skills: &empty})
	if err != nil {
		t.Fatalf("clear skills: %v", err)
	}
	if !view.SkillsUnregistered {
		t.Fatal("显式清空技能后应标成 skills_unregistered")
	}
	if view.Name != name {
		t.Fatalf("清空技能不该改名字，got %q", view.Name)
	}
}

func TestPatchEmptyBodyIsInvalid(t *testing.T) {
	h := newTechnicianHarness(t)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	_, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空 body err = %v, want 400（一个可改字段都没带）", err)
	}
}

func TestPatchUnknownTechnicianIsNotFound(t *testing.T) {
	h := newTechnicianHarness(t)
	name := "x"
	_, err := h.svc.UpdateTechnician(context.Background(), superScope(), 999999, TechnicianPatch{Name: &name})
	if !errors.Is(err, ErrTechnicianNotFound) || !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("err = %v, want ErrTechnicianNotFound + errs.ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// ④ F 的写面
// ---------------------------------------------------------------------------

func TestFieldCannotCreateTechnician(t *testing.T) {
	h := newTechnicianHarness(t)
	_, err := h.svc.CreateTechnician(context.Background(), fieldAs(2001), createInput(2001))
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 建档案 err = %v, want 403（照字面实现等于让 F 给自己加技能）", err)
	}
	if len(h.techs.rows) != 8 {
		t.Fatal("403 之后不该新增行")
	}
}

func TestFieldCannotPatchOthers(t *testing.T) {
	h := newTechnicianHarness(t)
	other, _ := h.techs.GetTechnicianByUser(context.Background(), techLi)
	onDuty := true
	_, err := h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), other.ID, TechnicianPatch{OnDuty: &onDuty})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 改他人 err = %v, want 403（哪怕只有 on_duty）", err)
	}
}

func TestFieldCannotPatchOwnNonDutyFields(t *testing.T) {
	h := newTechnicianHarness(t)
	self, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	name := "我自己改个名"
	_, err := h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), self.ID, TechnicianPatch{Name: &name})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 改自己姓名 err = %v, want 403（F 的写面只有 on_duty）", err)
	}
	// 混着带也不行：只要出现 on_duty 之外的键就整体拒绝（不是"忽略其它键"）。
	onDuty := true
	skills := TechnicianSkills{ResourceTypes: []string{"camera"}}
	_, err = h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), self.ID,
		TechnicianPatch{OnDuty: &onDuty, Skills: &skills})
	if !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("F 同时带 skills err = %v, want 403（不能靠「混着带」给自己加技能）", err)
	}
}

func TestFieldCanPatchOwnOnDuty(t *testing.T) {
	h := newTechnicianHarness(t)
	self, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	off := false
	view, err := h.svc.UpdateTechnician(context.Background(), fieldAs(techZhang), self.ID, TechnicianPatch{OnDuty: &off})
	if err != nil {
		t.Fatalf("F 改自己 on_duty: %v", err)
	}
	if view.OnDuty {
		t.Fatal("on_duty 没被改掉")
	}
}

// ---------------------------------------------------------------------------
// ⑤ 校验
// ---------------------------------------------------------------------------

func TestCreateTechnicianValidation(t *testing.T) {
	cases := []struct {
		name  string
		in    TechnicianCreateInput
		check func(error) bool
		why   string
	}{
		{
			name:  "缺 user_id",
			in:    TechnicianCreateInput{HomeSiteID: 30},
			check: func(e error) bool { return errors.Is(e, errs.ErrInvalid) },
			why:   "user_id 是唯一键的一半，缺了等于登记一个 0 号用户",
		},
		{
			name:  "缺 home_site_id",
			in:    TechnicianCreateInput{UserID: 2001},
			check: func(e error) bool { return errors.Is(e, errs.ErrInvalid) },
			why:   "驻地决定 section / dom，缺了这个人永远进不了候选",
		},
		{
			name:  "home_site 不存在",
			in:    func() TechnicianCreateInput { i := createInput(2001); i.HomeSiteID = 424242; return i }(),
			check: func(e error) bool { return errors.Is(e, errs.ErrInvalid) },
			why:   "悬空的 home_site_id 会让这条档案永远不进候选，而且没有任何报错",
		},
		{
			name: "非法 fault_family",
			in: func() TechnicianCreateInput {
				i := createInput(2001)
				i.Skills.FaultFamilies = []string{"no_such_family"}
				return i
			}(),
			check: func(e error) bool { return errors.Is(e, errs.ErrInvalid) },
			why:   "闭集外的值必须 400，不能静默丢弃（否则管理员看不出为什么没生效）",
		},
		{
			name: "未知 resource_type",
			in: func() TechnicianCreateInput {
				i := createInput(2001)
				i.Skills.ResourceTypes = []string{"quantum_router"}
				return i
			}(),
			check: func(e error) bool { return errors.Is(e, errs.ErrInvalid) },
			why:   "类型目录里没有它（EP-1 可扩充，但扩充要走目录而不是随手写）",
		},
	}
	for _, c := range cases {
		h := newTechnicianHarness(t)
		_, err := h.svc.CreateTechnician(context.Background(), superScope(), c.in)
		if err == nil {
			t.Errorf("%s: 被接受了（%s）", c.name, c.why)
			continue
		}
		if !c.check(err) {
			t.Errorf("%s: err = %v，状态码不对（%s）", c.name, err, c.why)
		}
		if len(h.techs.rows) != 8 {
			t.Errorf("%s: 校验失败却写了行", c.name)
		}
	}
}

// 目录可用但 user_id 不在里面 → 400 unknown_user（不是静默接受）。
func TestCreateTechnicianUnknownUser(t *testing.T) {
	h := newTechnicianHarness(t)
	_, err := h.svc.CreateTechnician(context.Background(), superScope(), createInput(999999))
	if !errors.Is(err, ErrUnknownUser) || !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want ErrUnknownUser + errs.ErrInvalid（400）", err)
	}
	if len(h.techs.rows) != 8 {
		t.Fatal("未知用户不该落库（那是一条永远不进候选的死行）")
	}
}

// 目录不可用时**接受**登记：配置动作不能被一个读依赖阻断；死行由名录的
// user_missing 暴露并修正（设计 R-10）。
func TestCreateTechnicianAcceptedWhenDirectoryUnavailable(t *testing.T) {
	h := newTechnicianHarness(t)
	h.dir.err = errors.New("iam unreachable")
	view, err := h.svc.CreateTechnician(context.Background(), superScope(), createInput(999999))
	if err != nil {
		t.Fatalf("目录不可用时应当接受登记，got %v", err)
	}
	if view.UserMissing {
		t.Fatal("目录不可用时不能把 user_missing 标成 true（那是「查不了」，不是「没有」）")
	}
}

// ---------------------------------------------------------------------------
// 名录：section 过滤 + 诊断标记
// ---------------------------------------------------------------------------

func TestListTechniciansSectionFilterAndDiagnostics(t *testing.T) {
	h := newTechnicianHarness(t)
	// 让 2002 在目录里消失（账号已删）+ 一条坏技能，用来验证两个诊断标记。
	techs, _, err := h.svc.ListTechnicians(context.Background(), superScope(), TechnicianListFilter{})
	if err != nil {
		t.Fatalf("ListTechnicians: %v", err)
	}
	if len(techs) != 8 {
		t.Fatalf("名录 = %d 行, want 8（全路段）", len(techs))
	}

	// section 过滤：SEC-2 只有王五（fixture 里唯一一个跨中心的）。
	sec2, _, err := h.svc.ListTechnicians(context.Background(), superScope(),
		TechnicianListFilter{SectionCode: "SEC-2"})
	if err != nil {
		t.Fatalf("ListTechnicians(SEC-2): %v", err)
	}
	if len(sec2) != 1 || sec2[0].UserID != techWang {
		t.Fatalf("SEC-2 名录 = %+v, want 只有王五", sec2)
	}
	// 不存在的 section → 空（不是全部）—— 这是"过滤真的下推了"的证据。
	none, _, err := h.svc.ListTechnicians(context.Background(), superScope(),
		TechnicianListFilter{SectionCode: "SEC-404"})
	if err != nil {
		t.Fatalf("ListTechnicians(SEC-404): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("不存在的 section 返回了 %d 行（过滤没生效）", len(none))
	}

	// on_duty 过滤：显式 false 是**有意义的**过滤值。
	off, _, err := h.svc.ListTechnicians(context.Background(), superScope(),
		TechnicianListFilter{OnDuty: boolPtr(false)})
	if err != nil {
		t.Fatalf("ListTechnicians(on_duty=false): %v", err)
	}
	if len(off) != 1 || off[0].UserID != techOff {
		t.Fatalf("只看到班的人 = %+v, want 只有孙七", off)
	}

	// 诊断标记：账号被删 → user_missing；坏技能 → skills_invalid。
	missing, _ := h.svc.dep.Technicians.GetTechnicianByUser(context.Background(), techLi)
	missing.SkillsJSON = "{broken"
	delete(h.dir.statuses, techLi)
	rows, _, err := h.svc.ListTechnicians(context.Background(), superScope(),
		TechnicianListFilter{SectionCode: "SEC-1"})
	if err != nil {
		t.Fatalf("ListTechnicians: %v", err)
	}
	var li *TechnicianView
	for i := range rows {
		if rows[i].UserID == techLi {
			li = &rows[i]
		}
	}
	if li == nil {
		t.Fatal("李强不在名录里（坏技能/停用账号都不该让行消失）")
	}
	if !li.UserMissing {
		t.Fatal("账号已删的行必须带 user_missing=true（这是唯一能看见死行的入口）")
	}
	if !li.SkillsInvalid {
		t.Fatal("坏 skills_json 必须带 skills_invalid=true（不是 500，也不是假装没登记）")
	}
	if !li.SkillsUnregistered {
		t.Fatal("坏 skills_json 按未登记处理（技能分中性 50）")
	}
}

func boolPtr(v bool) *bool { return &v }

// 名录也要 dom 过滤：非超管只看自己域的人（与其它列表端点同一口径）。
func TestListTechniciansRespectsDomains(t *testing.T) {
	h := newTechnicianHarness(t)
	// 一个只有 dom-b 的调用者：dom-a 的人一个都不该看见。
	sc := Scope{UserID: 55, Role: RoleSection, Domains: []string{"dom-b"}}
	rows, total, err := h.svc.ListTechnicians(context.Background(), sc, TechnicianListFilter{})
	if err != nil {
		t.Fatalf("ListTechnicians: %v", err)
	}
	// dom-b 只有吴九（fixture 里唯一一个驻地在 dom-b 站点的人），
	// 其余 7 个人在 dom-a —— 多出来任何一行都说明域过滤没下推。
	if total != 1 || len(rows) != 1 || rows[0].UserID != techDomMis {
		t.Fatalf("dom-b 的调用者看到了 %d 行（%+v），want 只有吴九：域过滤没下推", len(rows), rows)
	}
	// fail-closed：域集合为空的非超管什么都看不到。
	empty := Scope{UserID: 56, Role: RoleSection}
	rows, _, err = h.svc.ListTechnicians(context.Background(), empty, TechnicianListFilter{})
	if err != nil {
		t.Fatalf("ListTechnicians(empty scope): %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("空域集合看到了 %d 行，want 0（fail-closed）", len(rows))
	}
}

// 派单后 F 的行级隔离必须成立：assignee_id 写的是 user_id，所以
// OrderListQuery(sc) 的 AssigneeID 谓词能查到这张单。
func TestAssignedOrderVisibleToFieldOwner(t *testing.T) {
	h := newTechnicianHarness(t)
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, ""); err != nil {
		t.Fatalf("AssignOrder: %v", err)
	}
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	q := OrderListQuery(fieldAs(techZhang), Page{Page: 1, PageSize: 20}, OrderListFilter{})
	if q.AssigneeID != tech.UserID {
		t.Fatalf("F 的 assignee 谓词 = %d，与 technician.user_id %d 不同域 —— 行级隔离会静默失效", q.AssigneeID, tech.UserID)
	}
}

// 接活自愈：`assigned→processing` 刷新 on_duty_updated_at（且只在这一条边）。
func TestTransitionToProcessingTouchesOnDuty(t *testing.T) {
	h := newTechnicianHarness(t)
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, ""); err != nil {
		t.Fatalf("AssignOrder: %v", err)
	}
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	old := time.Now().Add(-20 * time.Hour)
	tech.OnDutyUpdatedAt = &old
	h.techs.touched = nil

	if _, err := h.svc.TransitionOrder(context.Background(), superScope(), h.order.ID, mechops.OrderProcessing, "开工"); err != nil {
		t.Fatalf("TransitionOrder: %v", err)
	}
	if len(h.techs.touched) != 1 || h.techs.touched[0] != techZhang {
		t.Fatalf("接活时没有刷新 on_duty_updated_at（touched=%v）", h.techs.touched)
	}
	if tech.OnDutyUpdatedAt == nil || tech.OnDutyUpdatedAt.Before(time.Now().Add(-time.Minute)) {
		t.Fatalf("on_duty_updated_at 没被刷新：%v", tech.OnDutyUpdatedAt)
	}
	// 自愈**不写 on_duty=true**：排班是人的主观声明，系统不替他上班。
	if !tech.OnDuty {
		t.Fatal("fixture 前置条件被改坏了")
	}
}

// 接活自愈失败（技术员未登记）不能阻断工单流转。
func TestTransitionToProcessingWithoutTechnicianRowStillWorks(t *testing.T) {
	h := newTechnicianHarness(t)
	// 订单派给一个没有技术员档案的人（模拟历史数据），再开工。
	stranger := uint64(8888)
	h.order.Status = mechops.OrderAssigned
	h.order.AssigneeID = &stranger
	detail, err := h.svc.TransitionOrder(context.Background(), superScope(), h.order.ID, mechops.OrderProcessing, "开工")
	if err != nil {
		t.Fatalf("画像缺失不该阻断工单流转：%v", err)
	}
	if detail.Order.Status != mechops.OrderProcessing {
		t.Fatalf("status = %q", detail.Order.Status)
	}
}

// 其它边不刷新时间戳（只有接活那一条）。
func TestOtherTransitionsDoNotTouchOnDuty(t *testing.T) {
	h := newTechnicianHarness(t)
	if _, err := h.svc.AssignOrder(context.Background(), superScope(), h.order.ID, techZhang, ""); err != nil {
		t.Fatalf("AssignOrder: %v", err)
	}
	h.techs.touched = nil
	// assigned→cancelled（不是接活）。
	if _, err := h.svc.TransitionOrder(context.Background(), superScope(), h.order.ID, mechops.OrderCancelled, "误报"); err != nil {
		t.Fatalf("TransitionOrder(cancel): %v", err)
	}
	if len(h.techs.touched) != 0 {
		t.Fatalf("取消不该被当成「人在干活」（touched=%v）", h.techs.touched)
	}
}

// 跨域登记必须被拒：驻地站点决定档案的域，跨域写会让一个自己看不到的人
// 出现在别人域的候选里（而写他的人既管不着他、也删不掉他，因为本表没有 DELETE）。
func TestCreateTechnicianCrossDomainForbidden(t *testing.T) {
	h := newTechnicianHarness(t)
	in := createInput(2001)
	in.HomeSiteID = 30 // SEC-1 / dom-a
	sc := Scope{UserID: 77, Role: RoleSection, Domains: []string{"dom-b"}}
	if _, err := h.svc.CreateTechnician(context.Background(), sc, in); !errors.Is(err, errs.ErrForbidden) {
		t.Fatalf("跨域登记 err = %v, want 403", err)
	}
	if len(h.techs.rows) != 8 {
		t.Fatal("被拒绝的登记不该写行")
	}
	// 同域的 S 可以登记（否则这条守卫就成了"谁都登记不了"）。
	okScope := Scope{UserID: 78, Role: RoleSection, Domains: []string{"dom-a"}}
	if _, err := h.svc.CreateTechnician(context.Background(), okScope, in); err != nil {
		t.Fatalf("同域登记应当成功，got %v", err)
	}
}

// 不变量 ①：**POST 之后 on_duty_updated_at 恒非空**，on_duty=true / false 都算。
//
// 只给 true 盖时间戳的实现会漏掉 false 那一支，而那一支的两个洞都不报错：
//   - 读到 on_duty=false + NULL，"这条 false 是什么时候写的"没有答案；
//   - 任何按时间戳派生新状态的地方都会先经过一次 NULL（"新建即 true"的人
//     一上线就被判 stale）。
//
// 断言写成表驱动而不是两条 if：将来若加第三种初始状态，加一行就够，不会再漏。
func TestCreateTechnicianAlwaysStampsOnDutyTimestamp(t *testing.T) {
	for _, onDuty := range []bool{true, false} {
		h := newTechnicianHarness(t)
		in := createInput(2001)
		in.OnDuty = onDuty
		before := time.Now()
		view, err := h.svc.CreateTechnician(context.Background(), superScope(), in)
		if err != nil {
			t.Fatalf("on_duty=%v: CreateTechnician: %v", onDuty, err)
		}
		if view.OnDutyUpdatedAt == nil {
			t.Fatalf("on_duty=%v 登记后 on_duty_updated_at 仍为 NULL（这一列记录的是「最后一次声明的时刻」，登记就是一次声明）", onDuty)
		}
		if view.OnDutyUpdatedAt.Before(before.Add(-2 * time.Second)) {
			t.Fatalf("on_duty=%v 的时间戳不是本次登记时刻：%v", onDuty, *view.OnDutyUpdatedAt)
		}
		// 派生状态必须与 on_duty 一致：true→on、false→off（都不是 stale）。
		want := DutyStateOff
		if onDuty {
			want = DutyStateOn
		}
		if view.DutyState != want {
			t.Fatalf("on_duty=%v 登记后 duty_state = %q, want %q（新录的人不该一上线就显示「状态可疑」）",
				onDuty, view.DutyState, want)
		}
	}
}

// 不变量 ②：**PATCH 只带 {"on_duty":true} 时时间戳 ≈ now**。
//
// 这是同一条不变量在修改路径上的镜像：两条路径任一漏写，三态都会在真数据上错一次。
// （与 TestPatchOnDutyWritesTimestampInSameUpdate 的区别：那条从 stale 出发，
// 这条从一个**没有时间戳**的老行出发 —— 手工改库 / 上一版本留下的 NULL。）
func TestPatchOnDutyStampsWhenTimestampWasNull(t *testing.T) {
	h := newTechnicianHarness(t)
	tech, _ := h.techs.GetTechnicianByUser(context.Background(), techZhang)
	tech.OnDuty = false
	tech.OnDutyUpdatedAt = nil // 模拟老数据：布尔有值、时间戳 NULL
	if DeriveDutyState(tech.OnDuty, tech.OnDutyUpdatedAt, time.Now()) != DutyStateOff {
		t.Fatal("前置条件不成立")
	}

	onDuty := true
	before := time.Now()
	view, err := h.svc.UpdateTechnician(context.Background(), superScope(), tech.ID, TechnicianPatch{OnDuty: &onDuty})
	if err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	if view.OnDutyUpdatedAt == nil {
		t.Fatal("PATCH on_duty=true 之后时间戳仍为 NULL")
	}
	if view.OnDutyUpdatedAt.Before(before.Add(-2 * time.Second)) {
		t.Fatalf("时间戳 = %v，没有随本次 PATCH 刷新", *view.OnDutyUpdatedAt)
	}
	if view.DutyState != DutyStateOn {
		t.Fatalf("duty_state = %q, want on", view.DutyState)
	}
}
