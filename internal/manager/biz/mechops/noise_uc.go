package mechops

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// T-20 噪声预算与红黑榜（FR-304）。
//
// 预算解决的是"多少算吵"，红黑榜解决的是"吵的为什么看不见"。两件事共用
// 一个口径：**每台设备每天的告警条数**（PRD 5.3 写的「症状/台/日」）。
//
// 三处刻意的口径：
//
//  1. **分母是"涉及设备数 × 天数"**，不是"全部设备数 × 天数"。一条只命中
//     收费站的规则，不该拿全网设备数当分母——那样任何规则都"很安静"。
//     代价是：只报一次的规则会因为分母小而显得吵，所以黑榜额外要求样本量
//     下限（见 BlackMinIncidents）。
//  2. **T-18 之前统计的是 incident 数，不是症状数**。症状聚合还没上线，
//     拿 incident 冒充症状会让收敛比虚高；这里如实标注口径，等 T-18 落地
//     换数据源即可（NoiseRow 的字段名用 Incidents 而不是 Symptoms）。
//  3. **误报率来自 T-21，没接就是 nil**。nil 不等于 0：前者是"没数据"，
//     后者是"全部正确"。红黑榜照常出，只是误报列显示 n/a。
//
// 红榜 = 超预算，48 小时内整改（PRD 原文）；黑榜 = 预算内且样本足够的
// 最安静者。两种牌都必须可导出，否则周会上没人看得见。

// NoiseBudget is one row of the PRD 5.3 table.
type NoiseBudget struct {
	ResourceType string
	// PerDevicePerDay 是「症状/台/日」上限。
	PerDevicePerDay float64
	// FalsePositiveCeiling 是该类型允许的误报率上限（0.20 = 20%）。
	FalsePositiveCeiling float64
	Label                string
}

// PRD 5.3 五档 + 一个兜底档。
//
// 兜底档存在的理由：资源类型枚举有 9 个，PRD 只写了 5 档。给没写到的类型
// （vms / service_area_device 等）套最严或最松的一档都是拍脑袋，取中间值
// 并且**在报表里显示"默认档"**，让人能看见它是猜的。
var noiseBudgetTable = []NoiseBudget{
	{ResourceType: "camera", PerDevicePerDay: 0.5, FalsePositiveCeiling: 0.20, Label: "摄像机"},
	{ResourceType: "tunnel_device", PerDevicePerDay: 1.0, FalsePositiveCeiling: 0.15, Label: "隧道风机/照明"},
	{ResourceType: "gantry_device", PerDevicePerDay: 1.0, FalsePositiveCeiling: 0.10, Label: "门架/车道"},
	{ResourceType: "lane_device", PerDevicePerDay: 1.0, FalsePositiveCeiling: 0.10, Label: "门架/车道"},
	{ResourceType: "power_device", PerDevicePerDay: 0.5, FalsePositiveCeiling: 0.10, Label: "供配电"},
	{ResourceType: "network_device", PerDevicePerDay: 2.0, FalsePositiveCeiling: 0.25, Label: "服务器/网络"},
	{ResourceType: "business_app", PerDevicePerDay: 2.0, FalsePositiveCeiling: 0.25, Label: "服务器/网络"},
}

var defaultNoiseBudget = NoiseBudget{
	ResourceType: "", PerDevicePerDay: 1.0, FalsePositiveCeiling: 0.20, Label: "默认档（PRD 未覆盖）",
}

// NoiseBudgetFor returns the budget for a resource type.
func NoiseBudgetFor(resourceType string) NoiseBudget {
	for _, b := range noiseBudgetTable {
		if b.ResourceType == resourceType {
			return b
		}
	}
	return defaultNoiseBudget
}

// NoiseBudgets returns the whole table (for the UI legend / settings page).
func NoiseBudgets() []NoiseBudget {
	out := make([]NoiseBudget, 0, len(noiseBudgetTable)+1)
	out = append(out, noiseBudgetTable...)
	out = append(out, defaultNoiseBudget)
	return out
}

// 黑榜的样本量门槛：只报过一两次的规则"噪声为零"没有意义，那是没跑起来，
// 不是跑得好。红榜不受此限——超预算就是超预算，样本少也一样要改。
const BlackMinIncidents = 3

// BoardRow is one line of the red/black board.
type BoardRow struct {
	Key   string `json:"key"`
	Name  string `json:"name"`
	Label string `json:"label"`

	ResourceTypes []string `json:"resource_types,omitempty"`
	Sections      []string `json:"sections,omitempty"`

	Incidents int `json:"incidents"`
	Devices   int `json:"devices"`
	// DeviceDays 是归一化的分母（设备数 × 天数）。
	DeviceDays float64 `json:"device_days"`

	PerDevicePerDay float64 `json:"per_device_per_day"`
	Budget          float64 `json:"budget"`
	OverBudget      bool    `json:"over_budget"`
	// OverBudgetRatio = 实际 / 预算，1.0 表示刚好压线。
	OverBudgetRatio float64 `json:"over_budget_ratio"`

	// FalsePositiveRate 为 nil 表示还没有标注数据（T-21 未接）。
	FalsePositiveRate    *float64 `json:"false_positive_rate"`
	FalsePositiveCeiling float64  `json:"false_positive_ceiling"`
}

// QualityBoard is the weekly red/black board.
type QualityBoard struct {
	From      time.Time  `json:"from"`
	To        time.Time  `json:"to"`
	Days      int        `json:"days"`
	Dimension string     `json:"dimension"`
	Red       []BoardRow `json:"red"`
	Black     []BoardRow `json:"black"`
	Notes     []string   `json:"notes,omitempty"`
}

// BoardDimensions are the three rankings PRD 5.3 asks for.
var BoardDimensions = []string{"rule", "section", "type"}

// QualityBoard builds the board for one dimension.
func (s *Service) QualityBoard(ctx context.Context, sc Scope, from, to time.Time, dimension string) (*QualityBoard, error) {
	if dimension == "" {
		dimension = "rule"
	}
	if !containsString(BoardDimensions, dimension) {
		return nil, fmt.Errorf("%w: dimension must be one of %v", errs.ErrInvalid, BoardDimensions)
	}
	if !to.After(from) {
		return nil, fmt.Errorf("%w: window must be positive", errs.ErrInvalid)
	}
	days := int(to.Sub(from).Hours() / 24)
	if days < 1 {
		days = 1
	}
	domains, _ := domFilter(sc)
	rows, err := s.dep.Alerts.NoiseRows(ctx, from, to, domains)
	if err != nil {
		return nil, err
	}

	agg := map[string]*boardAccumulator{}
	for _, r := range rows {
		// 预算表在 biz 层，store 只负责数数：聚合前把每行所属类型的预算补上。
		r.Budget = NoiseBudgetFor(r.ResourceType).PerDevicePerDay
		key, name, label := boardKeyOf(dimension, r)
		a := agg[key]
		if a == nil {
			a = &boardAccumulator{row: BoardRow{Key: key, Name: name, Label: label}}
			agg[key] = a
		}
		a.row.Incidents += r.Incidents
		a.row.Devices += r.Devices
		// 每行的预算按设备数加权：一条规则同时覆盖摄像机（0.5）和网络
		// 设备（2.0）时，整条规则的预算是两者按设备数的加权平均，而不是
		// 随便取其一。
		a.budgetWeight += r.Budget * float64(r.Devices)
		a.devicesForBudget += r.Devices
		a.addAxis(r.ResourceType, r.SectionCode)
	}

	out := make([]BoardRow, 0, len(agg))
	for _, a := range agg {
		row := a.row
		row.DeviceDays = round2(float64(a.devicesForBudget) * float64(days))
		if row.Devices == 0 {
			row.Devices = a.devicesForBudget
		}
		if a.devicesForBudget > 0 {
			row.Budget = round2(a.budgetWeight / float64(a.devicesForBudget))
		} else {
			row.Budget = defaultNoiseBudget.PerDevicePerDay
		}
		if row.DeviceDays > 0 {
			row.PerDevicePerDay = round2(float64(row.Incidents) / row.DeviceDays)
		}
		if row.Budget > 0 {
			row.OverBudgetRatio = round2(row.PerDevicePerDay / row.Budget)
			row.OverBudget = row.PerDevicePerDay > row.Budget
		}
		row.FalsePositiveCeiling = NoiseBudgetFor(firstOr(a.resourceTypes, "")).FalsePositiveCeiling
		out = append(out, row)
	}

	red, black := make([]BoardRow, 0), make([]BoardRow, 0)
	for _, r := range out {
		if r.OverBudget {
			red = append(red, r)
			continue
		}
		if r.Incidents >= BlackMinIncidents {
			black = append(black, r)
		}
	}
	sort.Slice(red, func(i, j int) bool {
		if red[i].OverBudgetRatio != red[j].OverBudgetRatio {
			return red[i].OverBudgetRatio > red[j].OverBudgetRatio
		}
		return red[i].Key < red[j].Key
	})
	sort.Slice(black, func(i, j int) bool {
		if black[i].PerDevicePerDay != black[j].PerDevicePerDay {
			return black[i].PerDevicePerDay < black[j].PerDevicePerDay
		}
		return black[i].Key < black[j].Key
	})
	const boardLimit = 50
	if len(red) > boardLimit {
		red = red[:boardLimit]
	}
	if len(black) > boardLimit {
		black = black[:boardLimit]
	}

	notes := []string{
		"噪声口径为 incident/台/日；T-18 症状聚合上线后改为症状数。",
		"分母是「该条目涉及的设备数 × 天数」，不是全网设备数。",
		"按路段/类型聚合时，设备数是各规则去重数之和，同一台设备被两条规则命中会重复计数——这一口径会低估噪声，看规则维度更准。",
		"误报率为空表示还没有标注数据（T-21 未接），不等于 0。",
		"红榜 48 小时内整改（PRD 5.3）。",
	}
	return &QualityBoard{
		From: from, To: to, Days: days, Dimension: dimension,
		Red: red, Black: black, Notes: notes,
	}, nil
}

type boardAccumulator struct {
	row              BoardRow
	budgetWeight     float64
	devicesForBudget int
	resourceTypes    []string
}

func (a *boardAccumulator) addAxis(resourceType, section string) {
	if resourceType != "" && !containsString(a.resourceTypes, resourceType) {
		a.resourceTypes = append(a.resourceTypes, resourceType)
	}
	if section != "" && !containsString(a.row.Sections, section) {
		a.row.Sections = append(a.row.Sections, section)
	}
	a.row.ResourceTypes = a.resourceTypes
}

func boardKeyOf(dimension string, r NoiseRow) (key, name, label string) {
	switch dimension {
	case "section":
		key = r.SectionCode
		if key == "" {
			key, name = "(未挂路段)", "(未挂路段)"
		} else {
			name = key
		}
		return key, name, "路段"
	case "type":
		key = r.ResourceType
		if key == "" {
			key, name = "(无类型)", "(无类型)"
		} else {
			name = r.ResourceType
		}
		return key, name, NoiseBudgetFor(r.ResourceType).Label
	default:
		return r.RuleKey, r.RuleName, "规则"
	}
}

// QualityBoardCSV renders the board as CSV (PRD 5.3: 可导出).
func (b *QualityBoard) CSV() ([]byte, string, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := []string{
		"board", "dimension", "key", "name",
		"incidents", "devices", "device_days",
		"per_device_per_day", "budget", "over_budget", "over_budget_ratio",
		"false_positive_rate", "false_positive_ceiling",
	}
	if err := w.Write(header); err != nil {
		return nil, "", err
	}
	writeRows := func(board string, rows []BoardRow) error {
		for _, r := range rows {
			fp := ""
			if r.FalsePositiveRate != nil {
				fp = strconv.FormatFloat(*r.FalsePositiveRate, 'f', 4, 64)
			}
			rec := []string{
				board, b.Dimension, r.Key, r.Name,
				strconv.Itoa(r.Incidents), strconv.Itoa(r.Devices),
				strconv.FormatFloat(r.DeviceDays, 'f', 2, 64),
				strconv.FormatFloat(r.PerDevicePerDay, 'f', 2, 64),
				strconv.FormatFloat(r.Budget, 'f', 2, 64),
				strconv.FormatBool(r.OverBudget),
				strconv.FormatFloat(r.OverBudgetRatio, 'f', 2, 64),
				fp,
				strconv.FormatFloat(r.FalsePositiveCeiling, 'f', 2, 64),
			}
			if err := w.Write(rec); err != nil {
				return err
			}
		}
		return nil
	}
	if err := writeRows("red", b.Red); err != nil {
		return nil, "", err
	}
	if err := writeRows("black", b.Black); err != nil {
		return nil, "", err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, "", err
	}
	name := fmt.Sprintf("alert-quality-board-%s-%s.csv", b.Dimension, b.From.UTC().Format("20060102"))
	return buf.Bytes(), name, nil
}

// ---------------------------------------------------------------------------
// NoiseBudgetPort 的生产实现（T-19 用它判「连续 7 天超预算」）
// ---------------------------------------------------------------------------

// budgetExceededAdapter 把噪声统计接到 T-19 的端口上。
//
// 只数到**昨天**为止：今天的计数还在涨，把半天当一天会让早上八点就误判
// 「超预算」。连续天数从昨天往回数，遇到第一个没超的日子停。
type budgetExceededAdapter struct {
	svc *Service
}

// BudgetExceededDays implements NoiseBudgetPort.
func (a budgetExceededAdapter) BudgetExceededDays(ctx context.Context, ruleKey string) (int, error) {
	if a.svc == nil || a.svc.dep.Alerts == nil {
		return 0, nil
	}
	now := time.Now().UTC()
	dayStart := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	today := dayStart(now)
	from := today.AddDate(0, 0, -OverBudgetDemoteDays-1)
	days, err := a.svc.dep.Alerts.DailyRuleHits(ctx, ruleKey, from, today)
	if err != nil {
		return 0, err
	}
	// 规则的预算 = 涉及设备数 × 该类型的每台日预算。多类型时取最严的一档：
	// 一条规则同时盯摄像机和网络设备，用网络设备的 2.0 会放过它。
	devices, resourceType, err := a.svc.ruleFootprint(ctx, ruleKey, from, today)
	if err != nil {
		return 0, err
	}
	if devices == 0 {
		return 0, nil
	}
	limit := float64(devices) * NoiseBudgetFor(resourceType).PerDevicePerDay

	consecutive := 0
	for i := 1; i <= OverBudgetDemoteDays; i++ {
		d := today.AddDate(0, 0, -i)
		hits := days[d.Format("2006-01-02")]
		if float64(hits) > limit {
			consecutive++
			continue
		}
		break
	}
	return consecutive, nil
}

func (s *Service) ruleFootprint(ctx context.Context, ruleKey string, from, to time.Time) (int, string, error) {
	rows, err := s.dep.Alerts.NoiseRowsByRule(ctx, ruleKey, from, to)
	if err != nil {
		return 0, "", err
	}
	devices := 0
	strictest := ""
	strictestBudget := 0.0
	for _, r := range rows {
		devices += r.Devices
		b := NoiseBudgetFor(r.ResourceType).PerDevicePerDay
		if strictestBudget == 0 || b < strictestBudget {
			strictestBudget = b
			strictest = r.ResourceType
		}
	}
	return devices, strictest, nil
}

func firstOr(list []string, fallback string) string {
	if len(list) == 0 {
		return fallback
	}
	return list[0]
}
