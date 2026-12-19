package mechops

// ---------------------------------------------------------------------------
// T-32 / FR-403 打分与口径的矩阵验证（纯函数层，零 IO）
//
// 六组断言，对应设计 §三~§五 的每一张表：
//
//	① 技能 6 档（类型是门槛、族是精调、未登记=中性 50）
//	② 位置 6 桶（站点树 LCA 距离，**不是**拓扑跳数）
//	③ 负荷 6 档（在途 0..≥5）
//	④ 总分算式 + `Σ factors×weight == score` 的可复算不变式
//	⑤ duty_state 三态（12h 阈值、时间戳为空也是 stale）
//	⑥ 五维 tiebreak 的确定性（同一份数据连排两次逐项相同）
// ---------------------------------------------------------------------------

import (
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// ① 技能 6 档。
func TestSkillScoreMatrix(t *testing.T) {
	cameraFault := TechnicianSkills{
		ResourceTypes: []string{"camera", "vms"},
		FaultFamilies: []string{FaultFamilyUnreachable},
	}
	cases := []struct {
		name       string
		skills     TechnicianSkills
		registered bool
		needType   string
		needFamily string
		want       int
		why        string
	}{
		{
			name: "类型命中 + 族命中", skills: cameraFault, registered: true,
			needType: "camera", needFamily: "unreachable", want: 100,
			why: "最匹配",
		},
		{
			name: "类型命中 + 族未声明", skills: TechnicianSkills{ResourceTypes: []string{"camera"}},
			registered: true, needType: "camera", needFamily: "unreachable", want: 70,
			why: "会这类设备，但没说擅长这类故障 —— 不能因此判他不行",
		},
		{
			name: "类型命中 + 族声明了但未命中", skills: cameraFault, registered: true,
			needType: "camera", needFamily: "performance", want: 70,
			why: "族是加分项不是减分项，否则声明得越细越吃亏",
		},
		{
			name: "类型未命中", skills: cameraFault, registered: true,
			needType: "power_device", needFamily: "unreachable", want: 0,
			why: "类型是门槛",
		},
		{
			name: "类型未命中但族命中", skills: cameraFault, registered: true,
			needType: "server", needFamily: "unreachable", want: 0,
			why: "族不越过类型给分 —— 这是「类型是门槛」的定义",
		},
		{
			name: "技能未登记", skills: TechnicianSkills{}, registered: false,
			needType: "camera", needFamily: "unreachable", want: 50,
			why: "未登记 ≠ 什么都不会；新库第一天全员 0 分会让排序退化成位置+负荷",
		},
		{
			name: "需求类型未知", skills: cameraFault, registered: true,
			needType: "", want: 50,
			why: "不知道需要什么与不需要是两件事，判 0 等于凭空惩罚所有人",
		},
	}
	for _, c := range cases {
		if got := SkillScore(c.skills, c.registered, c.needType, c.needFamily); got != c.want {
			t.Errorf("%s: SkillScore = %d, want %d（%s）", c.name, got, c.want, c.why)
		}
	}
}

// ② 位置 6 桶。
func TestLocationScoreBuckets(t *testing.T) {
	cases := []struct {
		distance int
		want     int
	}{
		{0, 100}, {1, 80}, {2, 60}, {3, 40}, {4, 20}, {9, 20},
		{DistanceUnknown, 50},
	}
	for _, c := range cases {
		if got := LocationScore(c.distance); got != c.want {
			t.Errorf("LocationScore(%d) = %d, want %d", c.distance, got, c.want)
		}
	}
}

// ③ 负荷 6 档。
func TestLoadScoreMatrix(t *testing.T) {
	cases := []struct{ inFlight, want int }{
		{0, 100}, {1, 80}, {2, 60}, {3, 40}, {4, 20}, {5, 0}, {12, 0}, {-3, 100},
	}
	for _, c := range cases {
		if got := LoadScore(c.inFlight); got != c.want {
			t.Errorf("LoadScore(%d) = %d, want %d", c.inFlight, got, c.want)
		}
	}
}

// ②b 站点树 LCA 距离（**不是**拓扑跳数）。
//
// 树（设计 §5.1 的层级）：
//
//	section(10) → office(20) → tunnel(30) → stake(40)
//	                          → station(50)
//	           → office2(60) → station2(70)
func testSiteTree() map[uint64]*uint64 {
	id := func(v uint64) *uint64 { return &v }
	return map[uint64]*uint64{
		10: nil,
		20: id(10), 60: id(10),
		30: id(20), 50: id(20),
		40: id(30),
		70: id(60),
	}
}

func TestSiteDistanceLCA(t *testing.T) {
	tree := testSiteTree()
	cases := []struct {
		name     string
		from, to uint64
		want     int
	}{
		{"同一站点", 30, 30, 0},
		{"父子（隧道↔桩号）", 30, 40, 1},
		{"同管理处下不同站点（隧道↔收费站）", 30, 50, 2},
		{"同路段下不同管理处（隧道↔另一个管理处的收费站）", 40, 70, 5},
		{"同一父节点的两个子节点", 20, 60, 2},
		{"根与最深节点", 10, 40, 3},
		{"站点 id 为 0", 0, 40, DistanceUnknown},
		{"未知站点", 999, 40, DistanceUnknown},
	}
	for _, c := range cases {
		if got := SiteDistance(tree, c.from, c.to); got != c.want {
			t.Errorf("%s: SiteDistance(%d,%d) = %d, want %d", c.name, c.from, c.to, got, c.want)
		}
	}
	// 对称性：距离与参数顺序无关（LCA 定义的本意）。写错成"向上走的总步数"
	// 时这一条会挂。
	for _, c := range cases {
		if got, rev := SiteDistance(tree, c.from, c.to), SiteDistance(tree, c.to, c.from); got != rev {
			t.Errorf("不对称：%d→%d = %d，反向 = %d", c.from, c.to, got, rev)
		}
	}
}

// 环检测：站点树的 parent_id 是人工维护的（PATCH /sites/{id}），一次误操作就能
// 在库里留下环。这里跑在派单面板的每次点击上 —— 死循环的表现是接口挂住。
func TestSiteDistanceCycleIsUnknownNotHang(t *testing.T) {
	a, b := uint64(1), uint64(2)
	cyclic := map[uint64]*uint64{1: &b, 2: &a}
	if got := SiteDistance(cyclic, 1, 2); got != DistanceUnknown {
		t.Fatalf("带环的树必须返回 DistanceUnknown，got %d", got)
	}
}

// ④ 总分算式与可复算不变式。
func TestDispatchScoreAndFactorsInvariant(t *testing.T) {
	cases := []struct{ skill, location, load int }{
		{100, 100, 100}, {100, 80, 100}, {70, 60, 40}, {50, 50, 50}, {0, 20, 0}, {0, 0, 0},
	}
	for _, c := range cases {
		score := DispatchScore(c.skill, c.location, c.load)
		if score < 0 || score > MaxDispatchScore {
			t.Fatalf("score %d 越界（0..%d）", score, MaxDispatchScore)
		}
		factors := DispatchFactors(c.skill, c.location, c.load)
		if len(factors) != 3 {
			t.Fatalf("factors 必须恒为三个（缺一个读者就无法把 score 拆开），got %d", len(factors))
		}
		// 这是接口存在于文档里的那条等式：Σ(因子 × 权重) == score。
		if recomputed := RecomputeDispatchScore(factors); recomputed != score {
			t.Fatalf("Σ factors×weight = %d, want score %d（factors=%v）", recomputed, score, factors)
		}
	}
	// 满分必须是 1000（MaxDispatchScore 与三个权重的一致性）。
	if got := DispatchScore(100, 100, 100); got != MaxDispatchScore {
		t.Fatalf("满分 = %d, want %d", got, MaxDispatchScore)
	}
}

// ⑤ duty_state 三态。
func TestDutyStateThreeValues(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)
	recent := now.Add(-1 * time.Hour)
	old := now.Add(-13 * time.Hour)
	justOver := now.Add(-DutyStaleAfter - time.Second)

	cases := []struct {
		name      string
		onDuty    bool
		updatedAt *time.Time
		want      string
	}{
		{"下班", false, &recent, DutyStateOff},
		{"下班且时间戳很旧", false, &old, DutyStateOff},
		{"上班且刚确认", true, &recent, DutyStateOn},
		{"上班但 13h 没确认", true, &old, DutyStateStale},
		{"上班但刚好超过一个班次", true, &justOver, DutyStateStale},
		{"上班但没有时间戳", true, nil, DutyStateStale},
	}
	for _, c := range cases {
		if got := DeriveDutyState(c.onDuty, c.updatedAt, now); got != c.want {
			t.Errorf("%s: DeriveDutyState = %q, want %q", c.name, got, c.want)
		}
	}
	// 三态是**闭集**：任何输入都只能落到这三个值之一（少一个会让前端染色漏一格）。
	for _, c := range cases {
		got := DeriveDutyState(c.onDuty, c.updatedAt, now)
		if got != DutyStateOn && got != DutyStateOff && got != DutyStateStale {
			t.Fatalf("duty_state 落在闭集外：%q", got)
		}
	}
}

// ⑥ 五维 tiebreak 的确定性。
func TestSortDispatchCandidatesFiveDimensions(t *testing.T) {
	base := func(userID uint64, score int, duty string, inFlight, distance int) DispatchCandidate {
		return DispatchCandidate{
			UserID: userID, Score: score, DutyState: duty,
			InFlight: inFlight, Distance: distance, MaxScore: MaxDispatchScore,
		}
	}
	items := []DispatchCandidate{
		base(5, 900, DutyStateStale, 0, 0), // 同分但 stale，排在同分 on 之后
		base(3, 900, DutyStateOn, 2, 0),    // 同分同状态，负荷大 → 后
		base(2, 900, DutyStateOn, 1, 0),
		base(9, 1000, DutyStateOn, 5, -1), // 分最高，恒第一
		base(2, 900, DutyStateOn, 1, 3),   // 与 2 号同分同状态同负荷 → 距离决胜
		base(1, 900, DutyStateOn, 1, 0),
	}
	SortDispatchCandidates(items)

	want := []uint64{9, 1, 2, 2, 3, 5}
	for i, w := range want {
		if items[i].UserID != w {
			got := make([]uint64, 0, len(items))
			for _, it := range items {
				got = append(got, it.UserID)
			}
			t.Fatalf("第 %d 项 = user %d, want %d（完整序列 %v，want %v）", i, items[i].UserID, w, got, want)
		}
	}
	// 最后一维必须是 user_id：把它删掉之后，两个完全同分的行会按输入顺序排，
	// 于是"同一份数据两次请求顺序不同"就变成可能（这正是要防的那条）。
	tie := []DispatchCandidate{
		base(7, 500, DutyStateOn, 1, 2),
		base(4, 500, DutyStateOn, 1, 2),
	}
	SortDispatchCandidates(tie)
	if tie[0].UserID != 4 || tie[1].UserID != 7 {
		t.Fatalf("完全并列时必须按 user_id 升序，got %d,%d", tie[0].UserID, tie[1].UserID)
	}
}

// skills_json 的解析：坏 JSON 是"未登记 + invalid"，不是 500。
func TestParseTechnicianSkills(t *testing.T) {
	cases := []struct {
		name           string
		raw            string
		wantRegistered bool
		wantInvalid    bool
		wantTypes      int
	}{
		{"空串 = 未登记", "", false, false, 0},
		{"空对象 = 未登记", "{}", false, false, 0},
		{"坏 JSON = 未登记 + invalid", "{not json", false, true, 0},
		{"正常", `{"resource_types":["camera"],"fault_families":["unreachable"]}`, true, false, 1},
		{"只有族也算登记", `{"fault_families":["performance"]}`, true, false, 0},
		{"显式空数组 = 未登记（清空的语义）", `{"resource_types":[],"fault_families":[]}`, false, false, 0},
	}
	for _, c := range cases {
		skills, registered, invalid := ParseTechnicianSkills(c.raw)
		if registered != c.wantRegistered || invalid != c.wantInvalid {
			t.Errorf("%s: registered=%v invalid=%v, want %v/%v", c.name, registered, invalid, c.wantRegistered, c.wantInvalid)
		}
		if len(skills.ResourceTypes) != c.wantTypes {
			t.Errorf("%s: resource_types = %v, want %d 项", c.name, skills.ResourceTypes, c.wantTypes)
		}
	}
	// 归一：去重、trim、小写（管理员手输 "Camera " 不该变成第二个类型）。
	normalized := NormalizeTechnicianSkills(TechnicianSkills{
		ResourceTypes: []string{"Camera", " camera ", "VMS", ""},
		FaultFamilies: []string{"UNREACHABLE", "unreachable"},
	})
	if len(normalized.ResourceTypes) != 2 || normalized.ResourceTypes[0] != "camera" || normalized.ResourceTypes[1] != "vms" {
		t.Fatalf("resource_types 归一 = %v, want [camera vms]", normalized.ResourceTypes)
	}
	if len(normalized.FaultFamilies) != 1 || normalized.FaultFamilies[0] != "unreachable" {
		t.Fatalf("fault_families 归一 = %v, want [unreachable]", normalized.FaultFamilies)
	}
}

// 负荷集合与 T-29 判重集合**必须不同**（resolved 计占位、不计负荷）。
//
// 这条测试是给"顺手统一两个集合"的人看的：合并之后这条会红，而红的原因写在
// 断言消息里。
func TestDispatchInFlightStatusesExcludeResolved(t *testing.T) {
	statuses := DispatchInFlightStatuses()
	if containsString(statuses, mechops.OrderResolved) {
		t.Fatal("resolved 不能计入负荷：它是「活干完了、等关单」，算进负荷会让关单慢的人永远排最后（注意 T-29 的判重占位**包含** resolved，两个集合不同是刻意的）")
	}
	for _, want := range []string{mechops.OrderPending, mechops.OrderAssigned, mechops.OrderProcessing, mechops.OrderEscalated} {
		if !containsString(statuses, want) {
			t.Fatalf("在途集合缺 %q（当前 %v）", want, statuses)
		}
	}
	copyOf := DispatchInFlightStatuses()
	copyOf[0] = "mutated"
	if DispatchInFlightStatuses()[0] == "mutated" {
		t.Fatal("DispatchInFlightStatuses 必须返回副本（共享切片会让调用方改到包级状态）")
	}
}
