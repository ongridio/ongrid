package mechops

// T-32 / FR-403：技术员**档案**的三个用例（名录 / 登记 / 修改）。
//
// 这一组端点不是"顺手加的"：mechops_technicians 是本任务新建的表，若没有写入口，
// 候选列表每次都会返回 `no_technicians`，而提示文案还写着"先登记人员" —— 那个
// 登记入口不存在。任务书 §7.2 本就有 GET/POST/PATCH /technicians。
//
// 三条裁定写死在这里：
//
//  1. **POST 撞 user_id → 409，禁止 upsert**。upsert 会用新人的技能覆盖老人的，
//     而技能是手工录的、没有历史版本，不可撤销。
//  2. **没有 DELETE**（与 T-21「不提供删除接口」同一条理由）：停用由
//     on_duty=false 与 IAM 账号状态表达；删行会让历史工单的 assignee_id 悬空。
//  3. **PATCH 的 on_duty 必与 on_duty_updated_at 同一条 UPDATE**，否则 stale
//     判定会读到一个几周前的时间戳，三态设计整个失效。
//
// F（现场技师）的写面只有一条缝：`PATCH` 自己的 `on_duty`。理由见
// TechnicianPatch.touchesAnythingButOnDuty 与 UpdateTechnician 的守卫。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 档案用例的四个哨兵。**必须是独立哨兵而不是复用 errs.ErrConflict/ErrNotFound**：
// 前端要靠 code 分开提示（"这个人已经有档案了，去改他" vs "这个人不存在"），
// 而 mapError 是顺序 switch —— 它们同时 wrap errs.ErrConflict，所以必须排在
// errs.ErrConflict 之前判定（T-21 踩过同一个坑）。
var (
	// ErrTechnicianExists 该 user_id 已有档案（uk_tech_user）。
	ErrTechnicianExists = errors.New("mechops.technician_exists")
	// ErrTechnicianNotFound 该 user_id / id 没有技术员档案。
	ErrTechnicianNotFound = errors.New("mechops.technician_not_found")
	// ErrUnknownUser 目录可用但 user_id 不在里面（登记一个不存在的账号等于当场
	// 造一条孤儿档案）。
	ErrUnknownUser = errors.New("mechops.unknown_user")
)

// technicianExistsError 带 `details{technician_id}`：调用方可以直接跳去 PATCH，
// 不用先查一遍"那我该改哪一条"。
type technicianExistsError struct {
	TechnicianID uint64
	UserID       uint64
}

func (e *technicianExistsError) Error() string {
	return fmt.Sprintf("mechops.technician_exists: user_id %d 已有技术员档案（technician_id=%d），请改用 PATCH /v1/mechops/technicians/%d",
		e.UserID, e.TechnicianID, e.TechnicianID)
}

func (e *technicianExistsError) Is(target error) bool {
	return target == ErrTechnicianExists || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 `details` 段。
func (e *technicianExistsError) ErrorDetail() any {
	return map[string]any{"technician_id": e.TechnicianID, "user_id": e.UserID}
}

// technicianNotFoundError 让 404 的 code 与"工单不存在"分开。
type technicianNotFoundError struct {
	UserID       uint64
	TechnicianID uint64
}

func (e *technicianNotFoundError) Error() string {
	if e.UserID != 0 {
		return fmt.Sprintf("mechops.technician_not_found: user_id %d 没有技术员档案", e.UserID)
	}
	return fmt.Sprintf("mechops.technician_not_found: technician %d", e.TechnicianID)
}

func (e *technicianNotFoundError) Is(target error) bool {
	return target == ErrTechnicianNotFound || target == errs.ErrNotFound
}

// unknownUserError 是 400（请求本身写错了），不是 404：被引用的账号不存在，
// 但"登记一个不存在的账号"是请求内容的错误。
type unknownUserError struct{ UserID uint64 }

func (e *unknownUserError) Error() string {
	return fmt.Sprintf("mechops.unknown_user: user_id %d 不在账号目录里，请确认这个人已经建号", e.UserID)
}

func (e *unknownUserError) Is(target error) bool {
	return target == ErrUnknownUser || target == errs.ErrInvalid
}

// ---------------------------------------------------------------------------
// 入参 / 视图
// ---------------------------------------------------------------------------

// TechnicianCreateInput 是 POST /technicians 的请求体。
//
// 技能用结构体而不是裸 JSON 串：**非法值要 400，不能静默丢弃**（静默丢弃会让
// "我明明选了摄像机"变成没选，而管理员看不出为什么）。
type TechnicianCreateInput struct {
	UserID uint64 `json:"user_id"`
	// Name 是档案名（登记时录入）。**不是 IAM display_name 的缓存**：IAM 改名后
	// 这里不跟着变是特性不是 bug（设计 §8.4.3）。空串 = 没录（面板显示 #<user_id>）。
	Name string `json:"name"`
	// WeComUserID 是企微 userid（H5 现场端登录的身份映射，DT-C-03）。空串 = 这个人
	// 暂不能从 H5 登录。登记时填一次，之后要改走 PATCH（映射就是"谁能从 H5 登录"，
	// 所以它和档案放在同一张表、同一个运维入口）。
	WeComUserID string `json:"wecom_user_id"`
	TeamCode    string `json:"team_code"`
	HomeSiteID  uint64 `json:"home_site_id"`
	// Skills 缺省 = 未登记（中性 50 分，不是 0）。
	Skills TechnicianSkills `json:"skills"`
	// OnDuty 为 true 时顺带写 on_duty_updated_at（否则一登记就是 stale）。
	OnDuty bool `json:"on_duty"`
}

// TechnicianPatch 是 PATCH /technicians/{id} 的请求体。
//
// 全部字段用**指针**：缺键 = 不动，与 T-30 的 CostPatch 同形。不给"清空"语义
// （技能清空用 `{"skills":{"resource_types":[]}}`）。
type TechnicianPatch struct {
	Name       *string           `json:"name"`
	TeamCode   *string           `json:"team_code"`
	HomeSiteID *uint64           `json:"home_site_id"`
	Skills     *TechnicianSkills `json:"skills"`
	OnDuty     *bool             `json:"on_duty"`
	// WeComUserID 是企微 userid（H5 登录映射，DT-C-03）。传空串 = 解除绑定
	// （这个人从此不能从 H5 登录），缺键 = 不动。
	WeComUserID *string `json:"wecom_user_id"`
}

// IsEmpty 报告这次 PATCH 一个可改字段都没带。
func (p TechnicianPatch) IsEmpty() bool {
	return p.Name == nil && p.TeamCode == nil && p.HomeSiteID == nil &&
		p.Skills == nil && p.OnDuty == nil && p.WeComUserID == nil
}

// touchesAnythingButOnDuty 是 F 写面守卫的判据。
//
// 为什么 F 能改 on_duty 但别的字段一律 403：on_duty 的核心故障是"人下班没人去
// 关"。若只有 S 能改，一个路段几十号人的班次全靠管理员点 —— 实际上没人会点，
// stale 会变成常态，三态与降权全部落空。而"我此刻在不在班上"是人自己最清楚的
// 事实，F 的角色定义正是"只做执行与上报"。
//
// 反过来说，**不加权限键**：这与 field_scope.go 用 RoleIn(dom) 判"我在这个中心
// 是不是 F"是同一个概念在读面与写面的两次使用（T-51 若要拆独立键，只换 guard
// 字符串）。
//
// ⚠️ WeComUserID 必须算在"on_duty 以外的字段"里（DT-C-03 加的列）：它决定
// **谁能从 H5 登录成这个人**。若 F 能自己写它，一个现场账号就能把别人的企微
// userid 挂到自己档案上 —— 对方下次从 H5 登录拿到的是他的身份（反过来也能
// 把自己挂到别人的档案上，直接拿到别人的可见范围）。身份映射只能由管理员配。
func (p TechnicianPatch) touchesAnythingButOnDuty() bool {
	return p.Name != nil || p.TeamCode != nil || p.HomeSiteID != nil || p.Skills != nil ||
		p.WeComUserID != nil
}

// TechnicianListFilter 是 GET /technicians 的查询维度。
//
// SectionCode 必须支持：只加 dom 不加 section，调度会看到一个跨路段的花名册
// （候选列表强制同中心，花名册允许按需浏览 —— 两者是不同的东西）。
type TechnicianListFilter struct {
	SectionCode string
	TeamCode    string
	OnDuty      *bool
	Page        Page
}

// TechnicianView 是花名册 / 单条档案的响应形状。
type TechnicianView struct {
	ID     uint64 `json:"id"`
	UserID uint64 `json:"user_id"`
	Name   string `json:"name"`
	// WeComUserID 是企微 userid（H5 登录映射）。**必须能在读面看见**：它是
	// "这个人为什么能从 H5 登录 / 为什么登不上"的唯一答案，藏起来会让现场
	// 403 h5_identity_unmapped 变成一个只能查库才能回答的问题。
	WeComUserID  string `json:"wecom_user_id"`
	TeamCode     string `json:"team_code"`
	HomeSiteID   uint64 `json:"home_site_id"`
	HomeSiteCode string `json:"home_site_code"`
	SectionCode  string `json:"section_code"`
	Dom          string `json:"dom"`
	// Skills 是解析后的技能声明（坏 JSON 时为空对象 + skills_invalid=true）。
	Skills TechnicianSkills `json:"skills"`
	// SkillsUnregistered 为 true 时技能分是中性 50 —— **未登记 ≠ 什么都不会**。
	SkillsUnregistered bool `json:"skills_unregistered"`
	// SkillsInvalid 标记 skills_json 解析失败（按未登记处理，但要让管理员看见）。
	SkillsInvalid   bool       `json:"skills_invalid"`
	OnDuty          bool       `json:"on_duty"`
	OnDutyUpdatedAt *time.Time `json:"on_duty_updated_at,omitempty"`
	DutyState       string     `json:"duty_state"`
	// UserStatus 来自账号目录；目录不可用时为空串（**不写 "unknown"**：空串是
	// "没查"，unknown 会让读者以为查过了）。
	UserStatus string `json:"user_status"`
	// UserMissing 为 true 表示目录里没有这个 user_id（账号已删）。管理员据此
	// 修正录错的 user_id（设计 R-10）—— 这是唯一能看见死行的入口。
	UserMissing bool      `json:"user_missing"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// technicianRowToView 是"一行投影 → 视图"的唯一转换点。
func technicianRowToView(row TechnicianRow, now time.Time, statuses map[uint64]string, directoryAvailable bool) TechnicianView {
	skills, registered, invalid := ParseTechnicianSkills(row.SkillsJSON)
	view := TechnicianView{
		ID: row.ID, UserID: row.UserID, Name: row.Name, WeComUserID: row.WeComUserID,
		TeamCode:   row.TeamCode,
		HomeSiteID: row.HomeSiteID, HomeSiteCode: row.HomeSiteCode,
		SectionCode: row.SectionCode, Dom: row.Dom,
		Skills: skills, SkillsUnregistered: !registered, SkillsInvalid: invalid,
		OnDuty: row.OnDuty, OnDutyUpdatedAt: row.OnDutyUpdatedAt,
		DutyState: DeriveDutyState(row.OnDuty, row.OnDutyUpdatedAt, now),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if directoryAvailable {
		status, ok := statuses[row.UserID]
		if ok {
			view.UserStatus = status
		} else {
			// 目录可用但快照里没有 → 账号已删。**不写回 on_duty**（只读判定）。
			view.UserMissing = true
		}
	}
	return view
}

// requireTechnicians 是装配断言。
func (s *Service) requireTechnicians() error {
	if s.dep.Technicians == nil {
		return fmt.Errorf("%w: mechops.technician_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// userStatuses 读账号目录，并把"未装配"与"查不了"区分开。
//
// 两条纪律（与 T-31 的 knowledge 端口一致）：
//   - 未装配（nil）→ available=false，**不记 degraded、不 log.Warn**（未装配不是故障）；
//   - 查不了（error）→ available=false + log.Warn（装配了却拿不到数据才是故障）。
//
// 两条都**不返回错误**：过滤依据缺失不能变成 5xx，更不能让候选变空。
func (s *Service) userStatuses(ctx context.Context) (map[uint64]string, bool) {
	if s.dep.Users == nil {
		return nil, false
	}
	statuses, err := s.dep.Users.Statuses(ctx)
	if err != nil {
		s.log.Warn("mechops: user directory unavailable; inactive accounts are NOT filtered", "err", err)
		return nil, false
	}
	if statuses == nil {
		// nil map 也是"拿不到"：一个空 map 会被读成"所有账号都已删除"。
		return nil, false
	}
	return statuses, true
}

// ListTechnicians 返回花名册（GET /technicians）。
func (s *Service) ListTechnicians(ctx context.Context, sc Scope, f TechnicianListFilter) ([]TechnicianView, int64, error) {
	if err := s.requireTechnicians(); err != nil {
		return nil, 0, err
	}
	f.Page.Normalize()
	q := TechnicianQuery{
		Page: f.Page, SectionCode: strings.TrimSpace(f.SectionCode),
		TeamCode: strings.TrimSpace(f.TeamCode), OnDuty: f.OnDuty,
	}
	// 恒加 dom 谓词：非超管只看自己的域（与其它列表端点同一口径）。
	q.Domains, _ = domFilter(sc)
	rows, total, err := s.dep.Technicians.ListTechnicians(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	statuses, available := s.userStatuses(ctx)
	now := time.Now()
	items := make([]TechnicianView, 0, len(rows))
	for _, row := range rows {
		items = append(items, technicianRowToView(row, now, statuses, available))
	}
	return items, total, nil
}

// CreateTechnician 登记一名技术员（POST /technicians）。
func (s *Service) CreateTechnician(ctx context.Context, sc Scope, in TechnicianCreateInput) (*TechnicianView, error) {
	if err := s.requireTechnicians(); err != nil {
		return nil, err
	}
	// F 不能建档案：照字面实现（F 有 orders:write）等于让 F 给自己加技能、
	// 给自己开在岗。缺档案的正确路径是找路段管理员（Q-8）。
	//
	// 两道守卫，各管一件事（T-51 §4.7.1 #10）：
	//   ① 这里：纯现场会话一律 403。放在最前面，**保持既有测试的错误码优先级
	//      不变** —— 纯 F 仍然先拿到 403，而不是先被 user_id / home_site 校验
	//      拒掉（那会让错误码从 403 变成 400）。
	//   ② requireDomain 之后：我在**这个站点所属中心**是不是 F。混合角色的
	//      F 中心也要拦，否则"在 A 是 S、在 B 是 F"的人能在 B 建档案。
	if sc.IsFieldScope() {
		return nil, fmtForbidden()
	}
	if in.UserID == 0 {
		return nil, invalid("user_id is required")
	}
	site, err := s.requireHomeSite(ctx, in.HomeSiteID)
	if err != nil {
		return nil, err
	}
	// 域校验：驻地站点决定这条档案的域。跨域登记会让一个自己看不到的人出现
	// 在别人域的候选里（而写他的人既管不着他、也删不掉他）。与 UpdateTechnician
	// 同一口径 —— 读面下推了域过滤，写面也必须拦。
	if err := requireDomain(sc, site.Dom); err != nil {
		return nil, err
	}
	// ② per-中心守卫：档案的域由驻地站点决定，所以这里天然拿得到 dom。
	// 与 UpdateTechnician 的判据同一口径。
	if sc.RoleIn(site.Dom) == RoleField {
		return nil, fmtForbidden()
	}
	skills := NormalizeTechnicianSkills(in.Skills)
	if err := s.validateTechnicianSkills(ctx, skills); err != nil {
		return nil, err
	}
	// 目录可用时校验账号存在：登记一个不存在的账号等于当场造一条孤儿（永远不进
	// 候选，而且没人知道为什么）。**目录不可用时接受** —— 配置动作不能被一个读
	// 依赖阻断，死行由 GET /technicians 的 user_missing 暴露并修正。
	if statuses, available := s.userStatuses(ctx); available {
		if _, ok := statuses[in.UserID]; !ok {
			return nil, &unknownUserError{UserID: in.UserID}
		}
	}
	now := time.Now()
	tech := &mechops.Technician{
		UserID: in.UserID, Name: strings.TrimSpace(in.Name),
		// 归一化后落库（见 NormalizeWeComUserID 的理由）：写侧归一化、读侧再归一化
		// 一次，两边都用同一个函数。
		WeComUserID: NormalizeWeComUserID(in.WeComUserID),
		TeamCode:    strings.TrimSpace(in.TeamCode), HomeSiteID: in.HomeSiteID,
		SkillsJSON: MarshalTechnicianSkills(skills), OnDuty: in.OnDuty,
		// ⚠️ **无条件盖时间戳，哪怕 on_duty=false**。
		//
		// 这一列的含义是"on_duty 最后一次被声明的时刻"，而登记**就是**一次声明：
		// 管理员说"这个人现在不当班"也是一条有主的事实，不是"没说过"。
		//
		// 只给 true 盖时间戳会留下两个洞：
		//   ① 读到 on_duty=false + NULL 的行，"这条 false 是什么时候写的"没有答案，
		//      T-49 做排班核对时无法判断它是不是三个月前的僵尸行；
		//   ② 更糟的是**将来任何按时间戳派生新状态的人**（比如"多久没动过"），
		//      都会先经过一次 NULL，于是"新建即 true"的人一上线就被判
		//      `stale` —— 三态设计在新数据上先错一次。
		//
		// 不变量由两条测试守着：POST 后时间戳恒非空（true / false 各一条）、
		// PATCH 只带 {"on_duty":true} 时时间戳 ≈ now。
		OnDutyUpdatedAt: &now,
	}
	if err := s.dep.Technicians.CreateTechnician(ctx, tech); err != nil {
		// **不 upsert**：撞 uk_tech_user 时补一次点查把 technician_id 带给调用方，
		// 但不覆盖任何已有列。
		if errors.Is(err, errs.ErrConflict) {
			existingID := uint64(0)
			if existing, gerr := s.dep.Technicians.GetTechnicianByUser(ctx, in.UserID); gerr == nil && existing != nil {
				existingID = existing.ID
			}
			return nil, &technicianExistsError{TechnicianID: existingID, UserID: in.UserID}
		}
		return nil, err
	}
	statuses, available := s.userStatuses(ctx)
	row := TechnicianRow{
		ID: tech.ID, UserID: tech.UserID, Name: tech.Name, WeComUserID: tech.WeComUserID,
		TeamCode:   tech.TeamCode,
		HomeSiteID: tech.HomeSiteID, SkillsJSON: tech.SkillsJSON, OnDuty: tech.OnDuty,
		OnDutyUpdatedAt: tech.OnDutyUpdatedAt, CreatedAt: tech.CreatedAt, UpdatedAt: tech.UpdatedAt,
		HomeSiteCode: site.SiteCode, SectionCode: site.SectionCode, Dom: site.Dom,
	}
	view := technicianRowToView(row, now, statuses, available)
	return &view, nil
}

// UpdateTechnician 修改档案（PATCH /technicians/{id}）。
func (s *Service) UpdateTechnician(ctx context.Context, sc Scope, id uint64, patch TechnicianPatch) (*TechnicianView, error) {
	if err := s.requireTechnicians(); err != nil {
		return nil, err
	}
	tech, err := s.dep.Technicians.GetTechnician(ctx, id)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, &technicianNotFoundError{TechnicianID: id}
		}
		return nil, err
	}
	// 域校验：技术员的域由驻地站点决定（本表没有 dom 列，这是刻意的 —— 存一份
	// 会造出第二个真相源）。
	site, err := s.requireHomeSite(ctx, tech.HomeSiteID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, site.Dom); err != nil {
		return nil, err
	}
	if patch.IsEmpty() {
		return nil, invalid("no updatable field in the request body")
	}
	// F 的写面守卫：只能改**自己**的 on_duty，其余一律 403。
	//
	// 与 field_scope.go 的 RoleIn(dom) 同源：读面隔离了，写面不拦等于没有隔离
	// （F 有 orders:write，照字面实现他能给自己加技能、给别人改班组、给比自己
	// 级别高的人开在岗）。
	//
	// 判据用 RoleIn(site.Dom) 而不是 IsFieldScope()（T-51 §4.7.1 #11）：档案的域
	// 由驻地站点决定，而 `site` 在 requireDomain 那里已经取到了，所以这里天然
	// 拿得到 dom —— 也就天然不该用"整个会话是不是 F"这种粗判据。
	if sc.RoleIn(site.Dom) == RoleField {
		if tech.UserID != sc.UserID || patch.touchesAnythingButOnDuty() {
			return nil, fmtForbidden()
		}
	}
	now := time.Now()
	if patch.Name != nil {
		tech.Name = strings.TrimSpace(*patch.Name)
	}
	if patch.TeamCode != nil {
		tech.TeamCode = strings.TrimSpace(*patch.TeamCode)
	}
	if patch.HomeSiteID != nil {
		next, serr := s.requireHomeSite(ctx, *patch.HomeSiteID)
		if serr != nil {
			return nil, serr
		}
		tech.HomeSiteID = next.ID
		site = next
	}
	if patch.Skills != nil {
		skills := NormalizeTechnicianSkills(*patch.Skills)
		if verr := s.validateTechnicianSkills(ctx, skills); verr != nil {
			return nil, verr
		}
		tech.SkillsJSON = MarshalTechnicianSkills(skills)
	}
	if patch.OnDuty != nil {
		// ⚠️ 这两行必须在**同一次写入**里（同一条 UPDATE）：只改布尔不写时间戳，
		// stale 判定会读到一个几周前的时间 → 刚点的"上班"立刻被判 stale。
		tech.OnDuty = *patch.OnDuty
		tech.OnDutyUpdatedAt = &now
	}
	if patch.WeComUserID != nil {
		// 传空串 = 解除绑定（此人从此不能从 H5 登录）。归一化口径与登记一致。
		tech.WeComUserID = NormalizeWeComUserID(*patch.WeComUserID)
	}
	if err := s.dep.Technicians.UpdateTechnician(ctx, tech); err != nil {
		return nil, err
	}
	statuses, available := s.userStatuses(ctx)
	row := TechnicianRow{
		ID: tech.ID, UserID: tech.UserID, Name: tech.Name, WeComUserID: tech.WeComUserID,
		TeamCode:   tech.TeamCode,
		HomeSiteID: tech.HomeSiteID, SkillsJSON: tech.SkillsJSON, OnDuty: tech.OnDuty,
		OnDutyUpdatedAt: tech.OnDutyUpdatedAt, CreatedAt: tech.CreatedAt, UpdatedAt: tech.UpdatedAt,
		HomeSiteCode: site.SiteCode, SectionCode: site.SectionCode, Dom: site.Dom,
	}
	view := technicianRowToView(row, now, statuses, available)
	return &view, nil
}

// requireHomeSite 校验驻地站点存在，并返回站点行（取 section_code / dom）。
//
// 为什么必须校验而不是"存进去就行"：候选查询 INNER JOIN mechops_sites，
// 一个悬空的 home_site_id 会让这条档案**永远不进候选**，而且没有任何报错
// —— 与 R-10（录错 user_id 造出死行）同一类静默故障。
func (s *Service) requireHomeSite(ctx context.Context, siteID uint64) (*mechops.Site, error) {
	if siteID == 0 {
		return nil, invalid("home_site_id is required")
	}
	if s.dep.Sites == nil {
		// 站点端口没装配（只可能在极简测试里）：不做存在性校验，返回一个只带
		// id 的空站点。此时 dom 未知 → 非超管的登记/修改会被 requireDomain 拒
		// 绝（fail-closed），这比"猜一个域"安全。
		return &mechops.Site{ID: siteID}, nil
	}
	site, err := s.dep.Sites.GetSite(ctx, siteID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, invalid("home_site_id %d does not exist", siteID)
		}
		return nil, err
	}
	return site, nil
}

// validateTechnicianSkills 校验技能闭集。
//
// resource_type 走类型目录（`mechops_resource_types`，EP-1 可扩充），
// fault_family 走 6 值闭集（T-18）。
//
// **非法值一律 400，不静默丢弃**：静默丢弃会让"我明明选了摄像机"变成没选，
// 而管理员看不出为什么（设计 §3.1）。
func (s *Service) validateTechnicianSkills(ctx context.Context, skills TechnicianSkills) error {
	if s.dep.Types != nil {
		for _, rt := range skills.ResourceTypes {
			if _, err := s.dep.Types.GetType(ctx, rt); err != nil {
				if errors.Is(err, errs.ErrNotFound) {
					return invalid("unknown resource_type %q", rt)
				}
				return err
			}
		}
	}
	for _, family := range skills.FaultFamilies {
		if !IsFaultFamily(family) {
			return invalid("unknown fault_family %q (want one of %v)", family, AllFaultFamilies())
		}
	}
	return nil
}
