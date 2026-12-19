package mechops

import (
	"context"
	"strings"
	"testing"
	"time"
)

type noiseAlertFake struct {
	AlertRepo
	rows   []NoiseRow
	byRule map[string][]NoiseRow
	daily  map[string]map[string]int
}

func (f *noiseAlertFake) NoiseRows(_ context.Context, from, to time.Time, _ []string) ([]NoiseRow, error) {
	return f.rows, nil
}

func (f *noiseAlertFake) NoiseRowsByRule(_ context.Context, ruleKey string, from, to time.Time) ([]NoiseRow, error) {
	return f.byRule[ruleKey], nil
}

func (f *noiseAlertFake) DailyRuleHits(_ context.Context, ruleKey string, from, to time.Time) (map[string]int, error) {
	return f.daily[ruleKey], nil
}

func TestNoiseBudgetFollowsPRDTable(t *testing.T) {
	cases := []struct {
		resourceType string
		perDay       float64
		ceiling      float64
	}{
		{"camera", 0.5, 0.20},
		{"tunnel_device", 1.0, 0.15},
		{"gantry_device", 1.0, 0.10},
		{"lane_device", 1.0, 0.10},
		{"power_device", 0.5, 0.10},
		{"network_device", 2.0, 0.25},
		{"business_app", 2.0, 0.25},
		// PRD 没写到的类型走默认档，并在 Label 里明示"默认"——
		// 让人看得见这是猜的，而不是假装有依据。
		{"vms", 1.0, 0.20},
		{"service_area_device", 1.0, 0.20},
	}
	for _, tc := range cases {
		got := NoiseBudgetFor(tc.resourceType)
		if got.PerDevicePerDay != tc.perDay || got.FalsePositiveCeiling != tc.ceiling {
			t.Fatalf("%s: got %v/%v, want %v/%v",
				tc.resourceType, got.PerDevicePerDay, got.FalsePositiveCeiling, tc.perDay, tc.ceiling)
		}
	}
	if got := NoiseBudgetFor("vms").Label; !strings.Contains(got, "默认") {
		t.Fatalf("uncovered type must say it is the default tier, got label %q", got)
	}
}

func TestQualityBoardRedAndBlack(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7) // 7 days

	alerts := &noiseAlertFake{rows: []NoiseRow{
		// 10 台摄像机 7 天 70 条 = 1.0/台/日，预算是 0.5 → 2 倍，红榜第一。
		{RuleKey: "rule_noisy", RuleName: "风机振动超限", ResourceType: "camera", Incidents: 70, Devices: 10},
		// 10 台网络设备 7 天 14 条 = 0.2/台/日，预算 2.0 → 安静，进黑榜。
		{RuleKey: "rule_quiet", RuleName: "链路误码", ResourceType: "network_device", Incidents: 14, Devices: 10},
		// 只报过 2 次：噪声低但样本不足，不能进黑榜（那不是跑得好，是没跑起来）。
		{RuleKey: "rule_tiny", RuleName: "电源瞬时中断", ResourceType: "camera", Incidents: 2, Devices: 1},
	}}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)

	board, err := s.QualityBoard(context.Background(), Scope{}, from, to, "rule")
	if err != nil {
		t.Fatalf("QualityBoard: %v", err)
	}
	if board.Days != 7 {
		t.Fatalf("days = %d, want 7", board.Days)
	}
	if len(board.Red) != 1 || board.Red[0].Key != "rule_noisy" {
		t.Fatalf("red = %+v, want only rule_noisy", board.Red)
	}
	if got := board.Red[0].OverBudgetRatio; got != 2 {
		t.Fatalf("over budget ratio = %v, want 2", got)
	}
	if got := board.Red[0].PerDevicePerDay; got != 1 {
		t.Fatalf("per device per day = %v, want 1", got)
	}
	if got := board.Red[0].DeviceDays; got != 70 {
		t.Fatalf("device days = %v, want 70", got)
	}

	if len(board.Black) != 1 || board.Black[0].Key != "rule_quiet" {
		t.Fatalf("black = %+v, want only rule_quiet", board.Black)
	}
	if board.Black[0].FalsePositiveRate != nil {
		t.Fatal("no annotation data must stay nil, not 0")
	}
}

func TestQualityBoardWeightsBudgetByDevices(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)

	// 同一条规则同时盯摄像机和网络设备：预算是按设备数加权，不是取其一。
	alerts := &noiseAlertFake{rows: []NoiseRow{
		{RuleKey: "rule_mixed", RuleName: "混合", ResourceType: "camera", Incidents: 10, Devices: 10},
		{RuleKey: "rule_mixed", RuleName: "混合", ResourceType: "network_device", Incidents: 10, Devices: 10},
	}}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)

	board, err := s.QualityBoard(context.Background(), Scope{}, from, to, "rule")
	if err != nil {
		t.Fatalf("QualityBoard: %v", err)
	}
	if len(board.Red)+len(board.Black) != 1 {
		t.Fatalf("mixed rule must collapse into one row, got red %d black %d", len(board.Red), len(board.Black))
	}
	row := board.Black[0]
	if row.Budget != 1.25 { // (0.5*10 + 2.0*10) / 20
		t.Fatalf("weighted budget = %v, want 1.25", row.Budget)
	}
	if len(row.ResourceTypes) != 2 {
		t.Fatalf("resource types = %v, want both", row.ResourceTypes)
	}
}

func TestQualityBoardSectionDimension(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)

	alerts := &noiseAlertFake{rows: []NoiseRow{
		{RuleKey: "r1", RuleName: "r1", ResourceType: "camera", SectionCode: "SEC-1", Incidents: 40, Devices: 10},
		{RuleKey: "r2", RuleName: "r2", ResourceType: "camera", SectionCode: "SEC-1", Incidents: 40, Devices: 10},
	}}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)

	board, err := s.QualityBoard(context.Background(), Scope{}, from, to, "section")
	if err != nil {
		t.Fatalf("QualityBoard: %v", err)
	}
	if len(board.Red) != 1 || board.Red[0].Key != "SEC-1" {
		t.Fatalf("section board = %+v, want one SEC-1 row", board.Red)
	}
	// 同路段两条规则各 40 条、各 10 台（实际是同一批设备）→ 80/(10*7)
	if got := board.Red[0].Incidents; got != 80 {
		t.Fatalf("incidents = %d, want 80", got)
	}
}

func TestQualityBoardRejectsUnknownDimension(t *testing.T) {
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, &noiseAlertFake{})
	from := time.Now().AddDate(0, 0, -7)
	if _, err := s.QualityBoard(context.Background(), Scope{}, from, time.Now(), "vendor"); err == nil {
		t.Fatal("unknown dimension must be rejected, not silently defaulted")
	}
}

func TestQualityBoardCSVCarriesBothBoards(t *testing.T) {
	board := &QualityBoard{
		From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		Days: 7, Dimension: "rule",
		Red: []BoardRow{{
			Key: "rule_noisy", Name: "风机", Incidents: 70, Devices: 10,
			DeviceDays: 70, PerDevicePerDay: 1, Budget: 0.5,
			OverBudget: true, OverBudgetRatio: 2, FalsePositiveCeiling: 0.2,
		}},
		Black: []BoardRow{{Key: "rule_quiet", Name: "误码", Incidents: 14, Devices: 10}},
	}
	data, name, err := board.CSV()
	if err != nil {
		t.Fatalf("CSV: %v", err)
	}
	if !strings.HasPrefix(name, "alert-quality-board-rule-") {
		t.Fatalf("filename = %q", name)
	}
	text := string(data)
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 3 {
		t.Fatalf("csv lines = %d, want header + 2 rows:\n%s", len(lines), text)
	}
	if !strings.HasPrefix(lines[1], "red,") || !strings.HasPrefix(lines[2], "black,") {
		t.Fatalf("board column must distinguish red/black:\n%s", text)
	}
	// 没有标注数据时误报列留空，而不是写 0。
	if !strings.Contains(lines[1], ",,0.20") {
		t.Fatalf("empty false-positive rate must render as empty field:\n%s", lines[1])
	}
}

func TestBudgetExceededDaysCountsBackFromYesterday(t *testing.T) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	daily := map[string]int{}
	for i := 1; i <= 8; i++ {
		daily[today.AddDate(0, 0, -i).Format("2006-01-02")] = 100
	}
	// 今天故意放 0：当天还在涨，不能把半天当一天算。
	daily[today.Format("2006-01-02")] = 0

	alerts := &noiseAlertFake{
		byRule: map[string][]NoiseRow{
			"rule_hot": {{RuleKey: "rule_hot", ResourceType: "camera", Incidents: 700, Devices: 10}},
		},
		daily: map[string]map[string]int{"rule_hot": daily},
	}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)

	days, err := s.dep.NoiseBudget.BudgetExceededDays(context.Background(), "rule_hot")
	if err != nil {
		t.Fatalf("BudgetExceededDays: %v", err)
	}
	// 预算 = 10 台 × 0.5 = 5 条/日，实际 100 → 连续 7 天（上限就是 7）。
	if days != OverBudgetDemoteDays {
		t.Fatalf("exceeded days = %d, want %d", days, OverBudgetDemoteDays)
	}
}

func TestBudgetExceededDaysStopsAtFirstQuietDay(t *testing.T) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	daily := map[string]int{
		today.AddDate(0, 0, -1).Format("2006-01-02"): 100,
		today.AddDate(0, 0, -2).Format("2006-01-02"): 100,
		today.AddDate(0, 0, -3).Format("2006-01-02"): 0, // 断档
		today.AddDate(0, 0, -4).Format("2006-01-02"): 100,
	}
	alerts := &noiseAlertFake{
		byRule: map[string][]NoiseRow{
			"rule_hot": {{RuleKey: "rule_hot", ResourceType: "camera", Incidents: 400, Devices: 10}},
		},
		daily: map[string]map[string]int{"rule_hot": daily},
	}
	s := newQualityService(t, &qualityStatusFake{}, &qualityCollectFake{}, &qualityResourceFake{}, alerts)

	days, err := s.dep.NoiseBudget.BudgetExceededDays(context.Background(), "rule_hot")
	if err != nil {
		t.Fatalf("BudgetExceededDays: %v", err)
	}
	if days != 2 {
		t.Fatalf("exceeded days = %d, want 2 (stop at the first quiet day)", days)
	}
}
