package mechops

// T-18 正式版：症状身份、时机与文案的纯函数测试（T01 验收）。
//
// 覆盖：
//	① SymptomDedupeKey 的格式、长度上限、与设备告警 DedupeKey **集合不相交**
//	② SymptomBucket 的 600s 对齐、半开区间、标签跟随传入的时区
//	③ SymptomReady 的 P1 / 非 P1 两分支（验收 ③"P1 不延迟"的唯一判据）
//	④ SymptomPickAnchor 的确定性（最早证据、同刻取小 id、跳过无 resource 的行）
//	⑤ SymptomLabels 的键集合**封闭**（多一个键就是往 alert 域的 label 里塞新耦合）
//	⑥ FaultFamilyLabel 覆盖全部 6 个封闭族（漏一个会让标题显示英文原值）
//	⑦ SymptomStrongerLevel 只升不降

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

func TestSymptomDedupeKeyFormat(t *testing.T) {
	cases := []struct {
		faID   uint64
		family string
		want   string
	}{
		{12, FaultFamilyUnreachable, "mechops:symptom:fa12:unreachable"},
		{1, FaultFamilyServiceDown, "mechops:symptom:fa1:service_down"},
		{18446744073709551615, FaultFamilyCollectHealth, "mechops:symptom:fa18446744073709551615:collect_health"},
	}
	for _, c := range cases {
		if got := SymptomDedupeKey(c.faID, c.family); got != c.want {
			t.Errorf("SymptomDedupeKey(%d, %q) = %q, want %q", c.faID, c.family, got, c.want)
		}
	}
	// 长度上限：alert_incidents.dedupe_key 是 size:191，超了会触发
	// normalizeAlertDedupeKey 的 sha256 兜底（key 变哈希，排障时认不出来）。
	longest := SymptomDedupeKey(18446744073709551615, FaultFamilyCollectHealth)
	if len(longest) > 191 {
		t.Fatalf("最长症状 key = %d 字符，超过 191（会触发 sha256 兜底）", len(longest))
	}
	// 第二段恒为 symptom：这是"与设备 key 结构上不可交"的锚点。
	if !strings.HasPrefix(longest, "mechops:symptom:") {
		t.Fatalf("症状 key 的第二段必须是 symptom，got %q", longest)
	}
}

// TestSymptomKeySetIsDisjointFromDeviceKeys 是 T01 的硬验收：两套 key **集合不
// 相交**（各取 100 例）。相交意味着一次症状写入会撞上某条设备告警的 dedupe_key
// —— 那会把设备告警行覆盖成症状行。
func TestSymptomKeySetIsDisjointFromDeviceKeys(t *testing.T) {
	templates := []string{
		"server_unreachable", "camera_offline", "vms_comm_lost", "tunnel_plc_offline",
		"network_unreachable", "database_down", "middleware_down", "business_app_down",
		"server_cpu_high", "datacenter_temp_high", "tunnel_fire_alarm",
		"datacenter_water_leak", "collect_health",
	}
	families := AllFaultFamilies()

	device := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		ruleKey := "mechops_" + templates[i%len(templates)]
		device[DedupeKey(ruleKey, uint64(i+1))] = struct{}{}
	}
	symptom := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		symptom[SymptomDedupeKey(uint64(i+1), families[i%len(families)])] = struct{}{}
	}
	for key := range symptom {
		if _, clash := device[key]; clash {
			t.Fatalf("症状 key %q 与设备告警 key 相交：一次症状写入会覆盖设备告警行", key)
		}
	}
	// 反方向自证：设备 key 里确实有 100 个不同值（否则上面的"不相交"是空谈）。
	if len(device) != 100 {
		t.Fatalf("设备 key 只生成了 %d 个不同值，用例失去意义", len(device))
	}
	// 现值钉桩：DedupeKey 一个字符都不许动（dedupe_key_test.go 是主断言，
	// 这里再钉一次是因为 T-18 正式版动了同一个包）。
	if got := DedupeKey("mechops_server_unreachable", 3101); got != "mechops:mechops_server_unreachable:3101" {
		t.Fatalf("DedupeKey 现值被改动：%q", got)
	}
}

func TestSymptomBucketAlignsToTenMinutes(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	at := time.Date(2026, 12, 12, 8, 7, 37, 123, cst)
	got := SymptomBucket(at, cst)
	want := time.Date(2026, 12, 12, 8, 0, 0, 0, cst)
	if !got.Equal(want) {
		t.Fatalf("bucket = %s, want %s", got, want)
	}
	if got.Location() != cst {
		t.Fatalf("bucket 的时区 = %s, want %s（标签必须跟随调用方的基准）",
			got.Location(), cst)
	}
	// 半开区间：桶内任意时刻（含 +599s）落在同一个桶；+600s 落进下一个桶。
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, cst)
	if next := SymptomBucket(base.Add(599*time.Second), cst); !next.Equal(base) {
		t.Fatalf("+599s 的桶 = %s, want %s", next, base)
	}
	if next := SymptomBucket(base.Add(600*time.Second), cst); !next.Equal(base.Add(600 * time.Second)) {
		t.Fatalf("+600s 必须落进下一个桶，got %s", next)
	}
	// 纪元对齐与时区无关：同一个瞬时在任何时区都落在同一个桶起点上。
	if a, b := SymptomBucket(at, cst).Unix(), SymptomBucket(at.UTC(), time.UTC).Unix(); a != b {
		t.Fatalf("桶起点随基准漂移：%d vs %d", a, b)
	}
}

func TestSymptomReadyHonoursP1AndBucketClose(t *testing.T) {
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		hasP1  bool
		now    time.Time
		want   bool
		reason string
	}{
		{"P1 立即", true, base.Add(1 * time.Second), true, "含 P1 不等桶关闭（验收 ③）"},
		{"P1 立即（桶早已过去）", true, base.Add(24 * time.Hour), true, "P1 永不进 deferred"},
		{"非 P1 桶未关", false, base.Add(599 * time.Second), false, "必须等桶关闭再建行"},
		{"非 P1 桶刚关", false, base.Add(600 * time.Second), true, "now >= bucket+600s 即 ready"},
		{"非 P1 桶关很久", false, base.Add(3 * time.Hour), true, ""},
	}
	for _, c := range cases {
		if got := SymptomReady(c.hasP1, base, c.now); got != c.want {
			t.Errorf("%s: SymptomReady = %v, want %v（%s）", c.name, got, c.want, c.reason)
		}
	}
}

func TestSymptomPickAnchorIsDeterministic(t *testing.T) {
	base := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	ev := func(id, resource uint64, offset time.Duration) EvidenceRow {
		return EvidenceRow{IncidentID: id, ResourceID: resource, FirstFiredAt: base.Add(offset)}
	}
	cases := []struct {
		name string
		rows []EvidenceRow
		want uint64
	}{
		{"最早证据的 resource", []EvidenceRow{
			ev(3, 300, 2*time.Minute), ev(1, 100, 0), ev(2, 200, time.Minute),
		}, 100},
		{"同刻取 id 小的", []EvidenceRow{
			ev(9, 900, 0), ev(4, 400, 0),
		}, 400},
		{"跳过没有 resource 的行", []EvidenceRow{
			ev(1, 0, 0), ev(2, 200, time.Minute),
		}, 200},
		{"整组没有 resource", []EvidenceRow{
			ev(1, 0, 0), ev(2, 0, time.Minute),
		}, 0},
		{"空组", nil, 0},
	}
	for _, c := range cases {
		if got := SymptomPickAnchor(c.rows); got != c.want {
			t.Errorf("%s: anchor = %d, want %d", c.name, got, c.want)
		}
	}
	// 与输入顺序无关（同样的集合换顺序结果不变 —— 除了"同刻取小 id"那一条，
	// 它靠的是 id 比较而不是顺序）。
	shuffled := []EvidenceRow{ev(2, 200, time.Minute), ev(1, 100, 0), ev(3, 300, 2*time.Minute)}
	if got := SymptomPickAnchor(shuffled); got != 100 {
		t.Errorf("换顺序后 anchor = %d, want 100（必须与输入顺序无关）", got)
	}
}

// labelKeys 是从 labels_json 里解出来的键集合。
func labelKeys(t *testing.T, labelsJSON string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := json.Unmarshal([]byte(labelsJSON), &out); err != nil {
		t.Fatalf("labels_json 不是合法 JSON 对象：%v（%s）", err, labelsJSON)
	}
	return out
}

// TestSymptomLabelsKeySetIsClosed 是"键集合封闭"的断言。
//
// 前三个键必须与设备告警同形（hitLabels）：incidentResourceID / currentLevel /
// 投影 / 静默匹配只读这三个，少一个症状就打不开、也永远不被投影。
// 后三个是症状的自我描述，**个数有界**（成员 id 列表不进 label —— 那会随时长
// 无界增长，而 label 是 TEXT 列，每次反序列化都要全读）。
func TestSymptomLabelsKeySetIsClosed(t *testing.T) {
	labels := labelKeys(t, SymptomLabels(3101, mechops.LevelP2, 12, FaultFamilyUnreachable, 6))
	want := map[string]string{
		"resource_id":            "3101",
		"mechops_priority":       mechops.LevelP2,
		"mechops_level":          mechops.LevelP2,
		"symptom_fa_id":          "12",
		"symptom_fault_family":   FaultFamilyUnreachable,
		"symptom_evidence_count": "6",
	}
	for k, v := range want {
		got, ok := labels[k]
		if !ok {
			t.Fatalf("labels 缺键 %q（现有：%v）", k, labels)
		}
		if got != v {
			t.Errorf("labels[%q] = %q, want %q", k, got, v)
		}
	}
	if len(labels) != len(want) {
		t.Fatalf("labels 有 %d 个键，want %d（多出来的键是往 alert 域的 label 里塞新耦合）：%v",
			len(labels), len(want), labels)
	}
	// 确定性：同一组输入必须产出**逐字节相同**的串（"未变化则不写"的前提）。
	if a, b := SymptomLabels(3101, mechops.LevelP2, 12, FaultFamilyUnreachable, 6),
		SymptomLabels(3101, mechops.LevelP2, 12, FaultFamilyUnreachable, 6); a != b {
		t.Fatalf("SymptomLabels 非确定性：\n%s\n%s", a, b)
	}
}

func TestSymptomTitleIsDeterministic(t *testing.T) {
	got := SymptomTitle(12, "FA-12", FaultFamilyUnreachable, 6)
	want := "FA-12 · 失联（6 台设备）"
	if got != want {
		t.Fatalf("SymptomTitle = %q, want %q", got, want)
	}
	// faCode 缺失时退回 fa#<id>，不写空串（空 title 会让列表出现一列空白）。
	if got := SymptomTitle(12, "", FaultFamilyOther, 1); got != "fa#12 · 其他故障（1 台设备）" {
		t.Fatalf("SymptomTitle(无 code) = %q", got)
	}
}

// TestFaultFamilyLabelCoversClosedSet 保证 6 个合法族都有中文名 —— 漏一个会让
// 症状标题里出现英文原值（运维看不懂 "collect_health" 是什么）。
func TestFaultFamilyLabelCoversClosedSet(t *testing.T) {
	for _, family := range AllFaultFamilies() {
		label, ok := faultFamilyLabels[family]
		if !ok || label == "" {
			t.Fatalf("族 %q 没有中文名（合上 fault_family.go 的封闭集合）", family)
		}
		if label == family {
			t.Fatalf("族 %q 的中文名与原值相同，等于没翻译", family)
		}
	}
	// 未登记的族退回原值（不吞信息）。
	if got := FaultFamilyLabel("brand_new_family"); got != "brand_new_family" {
		t.Fatalf("未登记族应退回原值，got %q", got)
	}
}

func TestSymptomStrongerLevelNeverLowers(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{mechops.LevelP3, mechops.LevelP1, mechops.LevelP1},
		{mechops.LevelP1, mechops.LevelP3, mechops.LevelP1},
		{mechops.LevelP2, mechops.LevelP2, mechops.LevelP2},
		{"", mechops.LevelP3, mechops.LevelP3},
		{mechops.LevelP4, "", mechops.LevelP4},
	}
	for _, c := range cases {
		if got := SymptomStrongerLevel(c.a, c.b); got != c.want {
			t.Errorf("SymptomStrongerLevel(%q, %q) = %q, want %q", c.a, c.b, got, c.want)
		}
	}
}

// TestSymptomRuleKeyKeepsMechopsPrefix 钉住前缀契约：三条读路径（GetIncident 的
// 前缀校验、增量投影、升级扫描的 LIKE 预筛）都靠它。
func TestSymptomRuleKeyKeepsMechopsPrefix(t *testing.T) {
	if !strings.HasPrefix(SymptomRuleKey, "mechops_") {
		t.Fatalf("SymptomRuleKey = %q 必须以 mechops_ 开头（否则症状详情 403、永远不被投影）",
			SymptomRuleKey)
	}
	if SymptomScopeTypeFA != "fa" {
		t.Fatalf("SymptomScopeTypeFA = %q, want fa（它是全部读侧隔离的唯一判据）", SymptomScopeTypeFA)
	}
}
