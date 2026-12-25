package store

// ---------------------------------------------------------------------------
// T-32 / FR-403 技术员画像的存储验证（真 SQLite，不是替身）
//
// 六组断言，全部只在这一层能证：
//
//	① **没有 load_score 列**（PRAGMA table_info 自证）—— 这是"派生值不落库"的
//	   唯一硬证据；只在代码里不写它，下一次有人加回来没人拦得住
//	② `uk_tech_user` 是 (user_id, delete_marker) 两列 UNIQUE —— 离职返聘
//	   必须能重新登记，而并发下靠数据库而不是应用层查重
//	③ `CreateTechnician` 撞键 → errs.ErrConflict（**不 upsert**，已有行一字不变）
//	④ 候选查询在 SQL 里硬过滤 `on_duty`，且 INNER JOIN 站点（跨中心根本不出现）
//	⑤ `InFlightCounts` 的 GROUP BY：**resolved 不计入**、软删单不计入、
//	   别的负责人的单不计入
//	⑥ `TouchOnDuty` 只改 on_duty_updated_at（不碰 on_duty，也不碰 updated_at）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// technicianDB 打开一个隔离的内存库并迁移 schema。
func technicianDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// siteFixture 造一棵最小站点树：
//
//	1 SEC-1 / dom-a (section)
//	2 SEC-1 / dom-a (tunnel, parent 1, site_code TUN-A)   ← 订单主设备的站点
//	3 SEC-1 / dom-a (stake, parent 2, site_code STAKE-A)
//	4 SEC-2 / dom-a (tunnel)                              ← 跨中心
//	5 SEC-1 / dom-b (tunnel)                              ← 域不一致
func siteFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	parent := func(v uint64) *uint64 { return &v }
	sites := []*mechops.Site{
		{ID: 1, SiteCode: "SEC-1", NameZh: "一中心", SiteType: mechops.SiteTypeSection, SectionCode: "SEC-1", Dom: "dom-a", Enabled: true, PropsJSON: "{}"},
		{ID: 2, SiteCode: "TUN-A", NameZh: "A 隧道", SiteType: mechops.SiteTypeTunnel, ParentID: parent(1), SectionCode: "SEC-1", Dom: "dom-a", Enabled: true, PropsJSON: "{}"},
		{ID: 3, SiteCode: "STAKE-A", NameZh: "A1 桩号", SiteType: mechops.SiteTypeStake, ParentID: parent(2), SectionCode: "SEC-1", Dom: "dom-a", Enabled: true, PropsJSON: "{}"},
		{ID: 4, SiteCode: "TUN-B", NameZh: "B 隧道", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-2", Dom: "dom-a", Enabled: true, PropsJSON: "{}"},
		{ID: 5, SiteCode: "TUN-C", NameZh: "C 隧道", SiteType: mechops.SiteTypeTunnel, SectionCode: "SEC-1", Dom: "dom-b", Enabled: true, PropsJSON: "{}"},
	}
	for _, s := range sites {
		if err := db.Create(s).Error; err != nil {
			t.Fatalf("seed site %d: %v", s.ID, err)
		}
	}
}

func technicianFixture(t *testing.T, db *gorm.DB) *Repo {
	t.Helper()
	siteFixture(t, db)
	return New(db)
}

func createTech(t *testing.T, repo *Repo, userID uint64, name string, siteID uint64, onDuty bool, skills string) *mechops.Technician {
	t.Helper()
	now := time.Now()
	row := &mechops.Technician{
		UserID: userID, Name: name, TeamCode: "TEAM-1", HomeSiteID: siteID,
		SkillsJSON: skills, OnDuty: onDuty, OnDutyUpdatedAt: &now,
	}
	if err := repo.CreateTechnician(context.Background(), row); err != nil {
		t.Fatalf("create technician %d: %v", userID, err)
	}
	if row.ID == 0 {
		t.Fatalf("CreateTechnician 没回填 id")
	}
	return row
}

// ---------------------------------------------------------------------------
// ① 没有 load_score 列
// ---------------------------------------------------------------------------

func TestTechnicianTableHasNoLoadScoreColumn(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	type columnRow struct {
		Name string `gorm:"column:name"`
	}
	var cols []columnRow
	if err := db.Raw(`SELECT name FROM pragma_table_info('mechops_technicians')`).Scan(&cols).Error; err != nil {
		t.Fatalf("pragma_table_info: %v", err)
	}
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		names = append(names, c.Name)
		if c.Name == "load_score" {
			t.Fatal("mechops_technicians 出现了 load_score 列：负荷是「此刻在途单数」，派生值不落库 —— 它的输入无法冻结，落库必然过期且过期了看不出来（T-32 §2.4）")
		}
	}
	// 七个业务列必须都在（少一列就是实现漏了）。
	for _, want := range []string{
		"id", "user_id", "name", "team_code", "home_site_id",
		"skills_json", "on_duty", "on_duty_updated_at",
		"created_at", "updated_at", "deleted_at", "delete_marker",
	} {
		found := false
		for _, got := range names {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("mechops_technicians 缺列 %q（现有 %v）", want, names)
		}
	}
}

// ---------------------------------------------------------------------------
// ② uk_tech_user 的列序与唯一性
// ---------------------------------------------------------------------------

func TestUKTechUserIncludesDeleteMarker(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	cols, unique, table := indexInfo(t, db, "uk_tech_user")
	want := []string{"user_id", "delete_marker"}
	if table != "mechops_technicians" {
		t.Errorf("uk_tech_user 挂在 %q, want mechops_technicians", table)
	}
	if len(cols) != len(want) {
		t.Fatalf("uk_tech_user 列 = %v, want %v（缺 delete_marker → 软删一个人后他再也登记不回来）", cols, want)
	}
	for i := range want {
		if cols[i] != want[i] {
			t.Fatalf("uk_tech_user 第 %d 列 = %q, want %q（完整列序 %v）", i, cols[i], want[i], cols)
		}
	}
	if !unique {
		t.Fatal("uk_tech_user 不是 UNIQUE 索引 —— 「一个人一行」就只剩应用层查重，并发下会漏")
	}

	// 实证：软删之后同一个 user_id 必须能重新登记（离职返聘）。
	repo := technicianFixture(t, db)
	row := createTech(t, repo, 1001, "张伟", 2, true, "{}")
	if err := db.Delete(&mechops.Technician{}, row.ID).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	again := &mechops.Technician{
		UserID: 1001, Name: "张伟（返聘）", TeamCode: "TEAM-1", HomeSiteID: 2,
		SkillsJSON: "{}", OnDuty: true,
	}
	if err := repo.CreateTechnician(context.Background(), again); err != nil {
		t.Fatalf("软删后同一 user_id 必须能重新登记，got %v", err)
	}
	if again.ID == row.ID {
		t.Fatal("重新登记复用了已软删行的主键")
	}
}

// ---------------------------------------------------------------------------
// ③ 撞键 → ErrConflict，且已有行一字不变
// ---------------------------------------------------------------------------

func TestCreateTechnicianConflictDoesNotOverwrite(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	first := createTech(t, repo, 1001, "张伟", 2, true,
		`{"resource_types":["camera"],"fault_families":["unreachable"]}`)

	dup := &mechops.Technician{
		UserID: 1001, Name: "冒名者", TeamCode: "TEAM-9", HomeSiteID: 3,
		SkillsJSON: `{"resource_types":["server"]}`, OnDuty: false,
	}
	err := repo.CreateTechnician(context.Background(), dup)
	if err == nil {
		t.Fatal("重复 user_id 插入成功了 —— ON CONFLICT DO NOTHING + 影响行数检查没生效")
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want errs.ErrConflict（409）", err)
	}

	// ⚠️ 已有一行不能有一个字节变化（upsert 会覆盖技能，且不可撤销）。
	var after mechops.Technician
	if err := db.Where("id = ?", first.ID).First(&after).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.Name != "张伟" ||
		after.SkillsJSON != `{"resource_types":["camera"],"fault_families":["unreachable"]}` ||
		after.TeamCode != "TEAM-1" || after.HomeSiteID != 2 || !after.OnDuty {
		t.Fatalf("已有行被覆盖了：%+v", after)
	}
	var count int64
	db.Model(&mechops.Technician{}).Count(&count)
	if count != 1 {
		t.Fatalf("行数 = %d, want 1", count)
	}
}

// ---------------------------------------------------------------------------
// ④ 候选查询：on_duty 硬过滤 + INNER JOIN 站点
// ---------------------------------------------------------------------------

func TestListDispatchCandidatesHardFilterAndJoin(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)

	// 同中心当班 2 人；同中心下班 1 人；跨中心 1 人；dom 不一致 1 人。
	createTech(t, repo, 1001, "张伟", 2, true, "{}")
	createTech(t, repo, 1002, "李强", 3, true, "{}")
	createTech(t, repo, 1003, "孙七", 2, false, "{}")
	createTech(t, repo, 1004, "王五", 4, true, "{}") // SEC-2
	createTech(t, repo, 1005, "吴九", 5, true, "{}") // dom-b

	rows, sectionTotal, err := repo.ListDispatchCandidates(context.Background(), biz.DispatchCandidateQuery{
		SectionCode: "SEC-1", Dom: "dom-a",
	})
	if err != nil {
		t.Fatalf("ListDispatchCandidates: %v", err)
	}

	got := map[uint64]bool{}
	for _, row := range rows {
		got[row.UserID] = row.OnDuty
		if !row.OnDuty {
			t.Fatalf("on_duty=false 的人（%d）被取回来了 —— SQL 里的硬过滤没生效", row.UserID)
		}
		if row.SectionCode != "SEC-1" || row.Dom != "dom-a" {
			t.Fatalf("跨中心/跨域的行被取回来了：user %d section %q dom %q", row.UserID, row.SectionCode, row.Dom)
		}
	}
	if !got[1001] || !got[1002] {
		t.Fatalf("同中心当班的两人没取全：%v", got)
	}
	if _, ok := got[1003]; ok {
		t.Fatal("下班的人进了候选")
	}
	if _, ok := got[1004]; ok {
		t.Fatal("跨中心的人进了候选（SEC-2）")
	}
	if _, ok := got[1005]; ok {
		t.Fatal("dom 不一致的人进了候选（dom-b）")
	}
	// sectionTotal 是"在册人数"（不看待班）：SEC-1 + dom-a 有 1001/1002/1003 三人。
	// 它是 no_technicians 与 no_on_duty 的唯一区分依据。
	if sectionTotal != 3 {
		t.Fatalf("sectionTotal = %d, want 3（SEC-1/dom-a 在册 3 人，含 1 人下班）", sectionTotal)
	}

	// 站点行不存在的人不会出现在候选里（INNER JOIN）：这条举动的后果是
	// "他永远不可派"，所以登记时必须校验 home_site_id（见用例层）。
	orphan := createTech(t, repo, 1006, "孤儿", 2, true, "{}")
	if err := db.Model(&mechops.Technician{}).Where("id = ?", orphan.ID).
		UpdateColumn("home_site_id", 999).Error; err != nil {
		t.Fatalf("move orphan: %v", err)
	}
	rows, sectionTotal, err = repo.ListDispatchCandidates(context.Background(), biz.DispatchCandidateQuery{
		SectionCode: "SEC-1", Dom: "dom-a",
	})
	if err != nil {
		t.Fatalf("ListDispatchCandidates: %v", err)
	}
	for _, row := range rows {
		if row.UserID == 1006 {
			t.Fatal("驻地站点不存在的行进了候选（INNER JOIN 应把它挡在外面）")
		}
	}
	if sectionTotal != 3 {
		t.Fatalf("sectionTotal = %d, want 3（孤儿那条没有站点，不计入在册）", sectionTotal)
	}
}

// 花名册用 LEFT JOIN：站点被删的档案仍要出现在名录里（否则永远修不了它）。
func TestListTechniciansKeepsOrphanSiteRow(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	createTech(t, repo, 1001, "张伟", 2, true, "{}")
	orphan := createTech(t, repo, 1002, "孤儿", 3, true, "{}")
	if err := db.Model(&mechops.Technician{}).Where("id = ?", orphan.ID).
		UpdateColumn("home_site_id", 999).Error; err != nil {
		t.Fatalf("move orphan: %v", err)
	}

	rows, total, err := repo.ListTechnicians(context.Background(), biz.TechnicianQuery{
		Page: biz.Page{Page: 1, PageSize: 20},
	})
	if err != nil {
		t.Fatalf("ListTechnicians: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("名录 = %d 行（total %d），want 2（LEFT JOIN 下坏档案仍要可见）", len(rows), total)
	}
	var found bool
	for _, row := range rows {
		if row.UserID == 1002 {
			found = true
			if row.SectionCode != "" || row.HomeSiteCode != "" {
				t.Fatalf("站点缺失时应回显空串（COALESCE），got section=%q site=%q", row.SectionCode, row.HomeSiteCode)
			}
		}
	}
	if !found {
		t.Fatal("驻地站点不存在的档案从名录里消失了 —— 管理员再也修不了它")
	}

	// section 过滤：不存在的 section → 0 行（不是全部）。
	none, noneTotal, err := repo.ListTechnicians(context.Background(), biz.TechnicianQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, SectionCode: "SEC-404",
	})
	if err != nil {
		t.Fatalf("ListTechnicians(SEC-404): %v", err)
	}
	if noneTotal != 0 || len(none) != 0 {
		t.Fatalf("不存在的 section 返回了 %d 行（过滤没下推）", len(none))
	}
}

// ---------------------------------------------------------------------------
// ⑤ InFlightCounts：resolved 不计入、软删单不计入、别人的单不计入
// ---------------------------------------------------------------------------

func TestInFlightCountsExcludesResolved(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	createTech(t, repo, 1001, "张伟", 2, true, "{}")

	assignee := uint64(1001)
	other := uint64(2002)
	orders := []*mechops.WorkOrder{
		{OrderNo: "MO-1", Title: "pending", PrimaryResourceID: 1, Status: mechops.OrderPending, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		{OrderNo: "MO-2", Title: "assigned", PrimaryResourceID: 1, Status: mechops.OrderAssigned, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		{OrderNo: "MO-3", Title: "processing", PrimaryResourceID: 1, Status: mechops.OrderProcessing, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		{OrderNo: "MO-4", Title: "escalated", PrimaryResourceID: 1, Status: mechops.OrderEscalated, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		// resolved **不计入负荷**（"活干完了、等关单"，算进去会让关单慢的人永远排最后）。
		{OrderNo: "MO-5", Title: "resolved", PrimaryResourceID: 1, Status: mechops.OrderResolved, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		{OrderNo: "MO-6", Title: "closed", PrimaryResourceID: 1, Status: mechops.OrderClosed, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		{OrderNo: "MO-7", Title: "cancelled", PrimaryResourceID: 1, Status: mechops.OrderCancelled, AssigneeID: &assignee, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		// 别人的单。
		{OrderNo: "MO-8", Title: "other", PrimaryResourceID: 1, Status: mechops.OrderPending, AssigneeID: &other, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
		// 没有负责人。
		{OrderNo: "MO-9", Title: "unassigned", PrimaryResourceID: 1, Status: mechops.OrderPending, Dom: "dom-a", SectionCode: "SEC-1", LevelCode: mechops.LevelP3, ResourceIDsJSON: "[]", ImpactScopeJSON: "{}", AttachmentsJSON: "[]", PropsJSON: "{}", ReviewJSON: "{}"},
	}
	for _, o := range orders {
		if err := db.Create(o).Error; err != nil {
			t.Fatalf("seed order %s: %v", o.OrderNo, err)
		}
	}
	// 软删一张在途单：它不该继续计入负荷。
	if err := db.Delete(&mechops.WorkOrder{}, "order_no = ?", "MO-3").Error; err != nil {
		t.Fatalf("soft delete order: %v", err)
	}

	counts, err := repo.InFlightCounts(context.Background(), []uint64{1001, 2002, 3003})
	if err != nil {
		t.Fatalf("InFlightCounts: %v", err)
	}
	// 1001：MO-1 pending + MO-2 assigned + MO-4 escalated = 3
	// （MO-3 processing 已软删；MO-5 resolved / MO-6 closed / MO-7 cancelled 都不计）
	if counts[1001] != 3 {
		t.Fatalf("1001 的在途 = %d, want 3（pending+assigned+escalated；resolved/closed/cancelled 与软删单都不计）", counts[1001])
	}
	if counts[2002] != 1 {
		t.Fatalf("2002 的在途 = %d, want 1", counts[2002])
	}
	if _, ok := counts[3003]; ok {
		t.Fatalf("没有单的人不该出现 key（缺 key = 0，这是 InFlightCounts 的契约）：%v", counts)
	}
	// 空入参 → 空 map（不是错误，也别发一条 `IN ()` 的空语句）。
	empty, err := repo.InFlightCounts(context.Background(), nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空入参 = %v / %v", empty, err)
	}
}

// ---------------------------------------------------------------------------
// ⑥ TouchOnDuty 只改时间戳
// ---------------------------------------------------------------------------

func TestTouchOnDutyOnlyWritesTimestamp(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	row := createTech(t, repo, 1001, "张伟", 2, false, `{"resource_types":["camera"]}`)
	before := time.Now().Add(-30 * time.Hour)
	if err := db.Model(&mechops.Technician{}).Where("id = ?", row.ID).
		UpdateColumn("on_duty_updated_at", before).Error; err != nil {
		t.Fatalf("seed timestamp: %v", err)
	}
	var original mechops.Technician
	if err := db.Where("id = ?", row.ID).First(&original).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}

	now := time.Now()
	if err := repo.TouchOnDuty(context.Background(), 1001, now); err != nil {
		t.Fatalf("TouchOnDuty: %v", err)
	}
	var after mechops.Technician
	if err := db.Where("id = ?", row.ID).First(&after).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.OnDutyUpdatedAt == nil || after.OnDutyUpdatedAt.Before(now.Add(-2*time.Second)) {
		t.Fatalf("on_duty_updated_at = %v，没刷新成 now", after.OnDutyUpdatedAt)
	}
	// **不写 on_duty**：排班是人的主观声明，系统不该替他上班（否则"下班没关"
	// 这个真实故障就永远看不见了）。
	if after.OnDuty {
		t.Fatal("TouchOnDuty 把 on_duty 改成 true 了 —— 它只该刷新时间戳")
	}
	// 也不该改 updated_at（那是档案的"被谁改过"时间，混进接活事件会让审计失真）。
	if !after.UpdatedAt.Equal(original.UpdatedAt) {
		t.Fatalf("updated_at 被改了：%v → %v", original.UpdatedAt, after.UpdatedAt)
	}
	if after.SkillsJSON != original.SkillsJSON || after.Name != original.Name {
		t.Fatal("TouchOnDuty 改到了别的列")
	}

	// 找不到行不是错误（技术员未登记是常态）。
	if err := repo.TouchOnDuty(context.Background(), 999999, now); err != nil {
		t.Fatalf("未登记的技术员应静默跳过，got %v", err)
	}
}

// UpdateTechnician 必须把 on_duty 与 on_duty_updated_at 一起写下去
// （分两条语句写时，中间崩溃会留下"布尔新、时间戳旧"的谎）。
func TestUpdateTechnicianWritesDutyPairTogether(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	repo := technicianFixture(t, db)
	old := time.Now().Add(-13 * time.Hour)
	row := createTech(t, repo, 1001, "张伟", 2, true, "{}")
	if err := db.Model(&mechops.Technician{}).Where("id = ?", row.ID).
		UpdateColumn("on_duty_updated_at", old).Error; err != nil {
		t.Fatalf("seed timestamp: %v", err)
	}

	loaded, err := repo.GetTechnician(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("GetTechnician: %v", err)
	}
	now := time.Now()
	loaded.OnDuty = true
	loaded.OnDutyUpdatedAt = &now
	if err := repo.UpdateTechnician(context.Background(), loaded); err != nil {
		t.Fatalf("UpdateTechnician: %v", err)
	}
	after, err := repo.GetTechnician(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.OnDutyUpdatedAt == nil || after.OnDutyUpdatedAt.Before(now.Add(-2*time.Second)) {
		t.Fatalf("on_duty_updated_at = %v，没跟着布尔一起更新", after.OnDutyUpdatedAt)
	}
	if !after.OnDuty {
		t.Fatal("on_duty 没被写下去（Select 白名单漏了它）")
	}

	// 关掉 on_duty 也要真的落成 false（Select + struct 的零值语义）。
	loaded.OnDuty = false
	if err := repo.UpdateTechnician(context.Background(), loaded); err != nil {
		t.Fatalf("UpdateTechnician(off): %v", err)
	}
	after, err = repo.GetTechnician(context.Background(), row.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.OnDuty {
		t.Fatal("on_duty=false 没被写下去 —— Select 白名单或零值处理错了")
	}
}

// 新表必须真的建在库里（与 allModels 的数量断言互补：那条只数个数）。
func TestTechnicianTableExistsAfterMigrate(t *testing.T) {
	t.Parallel()
	db := technicianDB(t)
	if !db.Migrator().HasTable("mechops_technicians") {
		t.Fatal("mechops_technicians 没被 AutoMigrate 建出来")
	}
	for _, idx := range []string{"uk_tech_user", "idx_tech_site"} {
		if !db.Migrator().HasIndex("mechops_technicians", idx) {
			t.Errorf("缺索引 %s（uk_tech_user = 一人一行；idx_tech_site = 按驻地查）", idx)
		}
	}
	// 二次迁移不改 schema（幂等）。
	before := fmt.Sprintf("%v", realMechopsTables(t, db))
	if err := Migrate(db, false); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	after := fmt.Sprintf("%v", realMechopsTables(t, db))
	if before != after {
		t.Fatalf("二次迁移改了表集合：\n%s\n%s", before, after)
	}
}
