package mechops

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// T-18 症状聚合（降级版）：影子统计。
//
// 本期**不建症状行、不合并告警、不改任何 incident 的 status/level/severity**。
// 唯一产出是"如果按 (fa_id, fault_family) 在 10 分钟翻滚窗里聚合，会发生什么"
// 的读模型 —— 报表本身就是交付物，用它跑两周攒收敛比。
//
// 三处口径写死在这里，改之前先想清楚：
//
//  1. **对齐的翻滚窗，不是滑动窗**。滑动窗会让同一条告警出现在多个窗口里（重复
//     计数，收敛比的分母被放大），也让同一份数据在不同时刻跑出不同结果。影子期
//     要的是"可复现的数字"，不是最好看的数字。
//  2. **两个收敛比都要出**。fa_scoped_ratio 是验收口径（≥5:1），overall_ratio 是
//     对外诚实披露：归因率 20% 的时候 overall 最高只能到 5:1，看起来"刚好达标"，
//     实际一条都没并。只报一个必然被误读，所以两个都出，外加 fa_id_null_ratio。
//  3. **空 fa_id / 空 fault_family 的告警逐条成组**。没有功能体归属就没有"同一
//     设施"的立足点；把"我们不知道"当成"它们一样"，就是虚构收敛比。

const (
	// SymptomWindowSeconds 是翻滚窗宽度（10 分钟）。写死而不是配置项：影子期跑
	// 两周要的是可复现的数字，不是每人一套窗口。
	SymptomWindowSeconds = 600
	// ShadowScanLimit 是单次扫描的行数硬上限（store 侧用 LIMIT 50001 识别截断）。
	ShadowScanLimit = 50000
	// ShadowMaxWindow 是报告窗口上限（7 天），超了 400。
	ShadowMaxWindow = 7 * 24 * time.Hour
	// ShadowDefaultWindow 是默认报告窗口（最近 24h）。
	ShadowDefaultWindow = 24 * time.Hour
	// ConvergenceTarget 是验收口径（收敛比 ≥5:1）。
	ConvergenceTarget = 5.0
	// symptomPreviewGroups / symptomPreviewIDs 是 top_groups 的两级条数上限。
	symptomPreviewGroups = 20
	symptomPreviewIDs    = 10
)

// 分组种类。空串 = 正常进 (fa_id, family, bucket) 组。
const (
	// groupKindUnassignedFa：fa_id 为 NULL 的行，逐条自成一组。
	groupKindUnassignedFa = "unassigned_fa"
	// groupKindUnclassifiedFamily：fault_family 为 ''（未归类，只可能来自存量行）
	// 的行，逐条自成一组。
	groupKindUnclassifiedFamily = "unclassified_family"
)

// ShadowReport 是 GET /symptoms/shadow 的响应体。**是报表结构，不是
// {items,total}**（与 GET /alerts/quality-board 的 QualityBoard 同形状）：套上
// 列表信封会让前端把 convergence / p1 整段漏掉。
type ShadowReport struct {
	Window      ShadowWindow `json:"window"`
	Convergence Convergence  `json:"convergence"`
	P1          P1Summary    `json:"p1"`
	// Formal 是**正式口径**（事实口径）：真的落库的症状行 ÷ 它们绑定的证据行。
	// 与 Convergence（影子 / 预测口径）并列而不是嵌套：两者互不为输入，谁也不是
	// 谁的上位。读报表的人必须能一眼分出"哪个是预测、哪个是事实"。
	Formal     FormalConvergence `json:"formal"`
	ByWindow   []WindowBucketRow `json:"by_window"`
	ByFA       []FaGroupRow      `json:"by_fa"`
	ByFamily   []FamilyGroupRow  `json:"by_family"`
	TopGroups  []GroupPreview    `json:"top_groups"`
	Unassigned Unassigned        `json:"unassigned"`
	GoLive     GoLiveReadiness   `json:"go_live"`
	Truncated  bool              `json:"truncated"`
	Notes      []string          `json:"notes"`
}

// FormalConvergence 是正式口径的收敛比。
//
// Ratio 是 ***float64**（不是 float64）：`symptoms == 0` 时必须序列化成 JSON
// null，而不是 0。0 会被读成"一条都没并"，而真相是"窗口内还没有症状行"
// （正式版刚上线、或开关还没打开）—— 这与 fa_scoped_ratio 的 null 是**同一条
// 口径**（类型上与设计类图的 float64 有差异，理由就是这条验收要求）。
type FormalConvergence struct {
	Symptoms     int              `json:"symptoms"`
	Evidence     int              `json:"evidence"`
	Ratio        *float64         `json:"ratio"`
	OpenSymptoms int              `json:"open_symptoms"`
	P1Symptoms   int              `json:"p1_symptoms"`
	ByFamily     []ConvergenceRow `json:"by_family"`
	// Basis 写死口径说明：这两个数字是**事实**（真的落库的行），不是影子的预测。
	Basis string `json:"basis"`
}

// ShadowWindow 回显窗口与量级。**窗口沿用调用方的时间基准（通常是进程本地
// 时区）**，因为 first_fired_at 是按本地写入的；半开区间 [from, to)。bucket_start
// 用同一基准打标签，所以它与 from/to 的写法一致。
type ShadowWindow struct {
	From             time.Time `json:"from"`
	To               time.Time `json:"to"`
	BucketSeconds    int       `json:"bucket_seconds"`
	ScannedIncidents int       `json:"scanned_incidents"`
	ScannedGroups    int       `json:"scanned_groups"`
	Limit            int       `json:"limit"`
	Truncated        bool      `json:"truncated"`
}

// Convergence 是收敛比与它的两个口径。
type Convergence struct {
	OverallRatio   float64  `json:"overall_ratio"`
	FaScopedRatio  *float64 `json:"fa_scoped_ratio"`
	Incidents      int      `json:"incidents"`
	Groups         int      `json:"groups"`
	FaAttributed   int      `json:"fa_attributed"`
	FaUnattributed int      `json:"fa_unattributed"`
	FaIDNullRatio  float64  `json:"fa_id_null_ratio"`
	Target         float64  `json:"target"`
	MeetsTarget    bool     `json:"meets_target"`
}

// P1Summary 本期只标注、不延迟（没有症状行可延）。
type P1Summary struct {
	GroupsWithP1    int    `json:"groups_with_p1"`
	IncidentsWithP1 int    `json:"incidents_with_p1"`
	LevelUnknown    int    `json:"level_unknown"`
	Deferred        bool   `json:"deferred"`
	FormalBehavior  string `json:"formal_behavior"`
}

// WindowBucketRow 是一个 10 分钟窗的收敛情况。
type WindowBucketRow struct {
	BucketStart time.Time `json:"bucket_start"`
	Incidents   int       `json:"incidents"`
	Groups      int       `json:"groups"`
	Ratio       float64   `json:"ratio"`
	P1Groups    int       `json:"p1_groups"`
	// Unassigned 是这个窗口里逐条成组的条数（无归属 + 未归类）。它让"某个窗口
	// 收敛比突然变差"能立刻分辨是聚合算法还是归因率的问题。
	Unassigned int `json:"unassigned"`
}

// FaGroupRow 是一个功能体的收敛情况（只含可归属的告警）。
type FaGroupRow struct {
	FaID      uint64   `json:"fa_id"`
	FaCode    string   `json:"fa_code"`
	Incidents int      `json:"incidents"`
	Groups    int      `json:"groups"`
	Ratio     float64  `json:"ratio"`
	Families  []string `json:"families"`
	P1Groups  int      `json:"p1_groups"`
}

// FamilyGroupRow 是一个故障族的收敛情况（只含已归类的告警）。
type FamilyGroupRow struct {
	FaultFamily string  `json:"fault_family"`
	Incidents   int     `json:"incidents"`
	Groups      int     `json:"groups"`
	Ratio       float64 `json:"ratio"`
	FaCount     int     `json:"fa_count"`
}

// GroupPreview 是一组的明细。**本期这就是"6 条聚成 1 条"的可验证形式**：
// 不真的合并，而是把该组的 incident id 列出来。
type GroupPreview struct {
	FaID        uint64    `json:"fa_id"`
	FaCode      string    `json:"fa_code"`
	FaultFamily string    `json:"fault_family"`
	BucketStart time.Time `json:"bucket_start"`
	Incidents   int       `json:"incidents"`
	IncidentIDs []uint64  `json:"incident_ids"`
	LevelMax    string    `json:"level_max"`
	HasP1       bool      `json:"has_p1"`
	// GroupKind 非空表示这一组是"逐条成组"（unassigned_fa /
	// unclassified_family），它的收敛比不具参考性。
	GroupKind string `json:"group_kind,omitempty"`
	// TruncatedIDs 表示 incident_ids 被截到 symptomPreviewIDs 条。
	TruncatedIDs bool `json:"truncated_ids,omitempty"`
}

// Unassigned 是"不进 fa_scoped 口径"的那部分。
type Unassigned struct {
	Incidents int `json:"incidents"`
	Groups    int `json:"groups"`
	// FaIDNullIncidents 与 UnclassifiedIncidents 是两件独立的事（一条告警可以
	// 同时占两者），分开给，才能看出到底缺的是建模还是映射。
	FaIDNullIncidents     int     `json:"fa_id_null_incidents"`
	UnclassifiedIncidents int     `json:"unclassified_incidents"`
	Ratio                 float64 `json:"ratio"`
	Note                  string  `json:"note"`
}

// GoLiveReadiness 是"能不能进正式版"的一句话判断。放在报表里而不是让人自己
// 比对数字：验收口径是 fa_scoped_ratio，而它可能为 null（没有可归因样本）。
type GoLiveReadiness struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason"`
}

// ---------------------------------------------------------------------------
// 分组
// ---------------------------------------------------------------------------

// groupKey 是 (fa_id, family, bucket) 的可比较形式。
type groupKey struct {
	faID   uint64
	family string
	bucket time.Time
}

// shadowGroup 是聚合中的一组。
type shadowGroup struct {
	faID     uint64
	faCode   string
	family   string
	bucket   time.Time
	kind     string
	ids      []uint64
	hasP1    bool
	levelMax string
}

// add 把一条告警并入组。
func (g *shadowGroup) add(row ShadowRow, level string, isP1 bool) {
	g.ids = append(g.ids, row.IncidentID)
	if g.faCode == "" && row.FaCode != "" {
		g.faCode = row.FaCode
	}
	if isP1 {
		g.hasP1 = true
	}
	if levelRank(level) > levelRank(g.levelMax) || g.levelMax == "" {
		if level != "" {
			g.levelMax = level
		}
	}
}

// shadowBucket 把时间落到 600s 翻滚窗的起点，**并按窗口的时区基准打标签**。
//
// 对齐用纪元整除而不是 time.Truncate：前者一眼可验算（Unix(t/600*600)），后者
// 依赖零值时间的偏移语义；纪元对齐与时区无关（任何真实时区的偏移都是 10 分钟
// 的整数倍，所以本地刻度上同样是整 10 分钟）。
//
// loc 只决定**标签**，不改变瞬时：窗口是本地基准（见 SymptomShadowReport），
// 若这里把 bucket_start 打成 UTC，报表上会出现"窗口 00:00+08:00、桶 16:00Z"这种
// 同一瞬时两个写法，读的人第一反应是哪里算错了。loc 为 nil 时落到 time.Local。
func shadowBucket(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	return time.Unix(t.Unix()/SymptomWindowSeconds*SymptomWindowSeconds, 0).In(loc)
}

// levelRank 用于取"组内最高级别"（P1 最高）。0 = 未知。
func levelRank(level string) int {
	switch level {
	case mechops.LevelP1:
		return 4
	case mechops.LevelP2:
		return 3
	case mechops.LevelP3:
		return 2
	case mechops.LevelP4:
		return 1
	}
	return 0
}

// shadowRowLevel 解析一条告警的级别。
//
// 优先级：mechops_alert_scope.level_code（投影表，权威）→ labels_json 的
// mechops_level（未被投影到的行）→ 未知。**未知不判 P1**（不猜）：把未知道成 P1
// 会让 p1_groups 虚高，把未知道成非 P1 会让 P1 组延迟的验收看起来更好。
func shadowRowLevel(row ShadowRow) (string, bool) {
	return rowLevelOf(row.LevelCode, row.LabelsJSON)
}

// rowLevelOf 是"级别投影"的口径本体（T-18 的影子行与 T-46 的归并行共用）。
//
// 为什么抽出来：T-46 的 `MergeRow` 与 T-18 的 `ShadowRow` 是两个读模型（一个要
// title+rule，一个要 section/resource），但**级别的解析口径必须逐字相同** ——
// 两处各写一遍的后果是"同一批告警在影子报表里 level_unknown=3、在归并报表里
// level_unknown=11"，而没有任何报错告诉你是哪一边错了。
func rowLevelOf(levelCode, labelsJSON string) (string, bool) {
	if mechops.IsValidLevelCode(levelCode) {
		return levelCode, true
	}
	if raw, ok := LabelsFromJSON(labelsJSON)["mechops_level"]; ok && mechops.IsValidLevelCode(raw) {
		return raw, true
	}
	return "", false
}

// SymptomShadowReport 计算影子报表。纯计算 + 一次端口调用（ScanShadow）。
//
// ⚠️ **窗口基准 = 调用方传入的那个时区，本函数不做任何 UTC 归一化。**
//
// 事实（以代码为准）：`alert_incidents.first_fired_at` 由 evaluator 用
// `time.Now()` 写入（evaluator.go 的 EvaluateOnce），是**进程本地时区**，不是
// UTC。设计文档 §1.4.1 原写"first_fired_at 存的是 UTC"与实际不符，已同步更正。
//
// 后果是硬的，不是风格问题：SQLite 把 time 存成带偏移的字符串
// （`2026-12-12 13:43:18+08:00`），窗口与数据两侧的偏移写法不一致时比较会失配
// —— QA 实测同一份数据本地区间扫到 3 行、`.UTC()` 区间扫到 **0 行**，影子期
// 第一天的报表会凭空少掉最近 8 小时。因此切窗必须与写入同一基准，与域内既有的
// `parseWindow`（handler_collect_status.go）保持一致。
//
// 写入侧的统一时间基准（`first_fired_at` 改存 UTC）属 alert 域行为，不在本轮
// 边界内，另立 ISSUE 跟踪（与 T-55 的 ISSUE-17 同根因）。
func (s *Service) SymptomShadowReport(ctx context.Context, sc Scope, q ShadowQuery) (*ShadowReport, error) {
	if s.dep.Symptoms == nil {
		return nil, fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	// 窗口：默认最近 24h，上限 7 天。handler 也校验一次（400 要早于查询），
	// 这里是第二道 —— biz 是唯一能被程序直接调用的入口。
	to := q.To
	if to.IsZero() {
		to = time.Now()
	}
	from := q.From
	if from.IsZero() {
		from = to.Add(-ShadowDefaultWindow)
	}
	if !to.After(from) {
		return nil, invalid("to must be after from")
	}
	if to.Sub(from) > ShadowMaxWindow {
		return nil, invalid("window must not exceed %s", ShadowMaxWindow)
	}
	q.From, q.To = from, to
	if q.Limit <= 0 || q.Limit > ShadowScanLimit {
		q.Limit = ShadowScanLimit
	}
	if q.PreviewLimit <= 0 {
		q.PreviewLimit = symptomPreviewGroups
	}
	if q.PreviewLimit > 50 {
		q.PreviewLimit = 50
	}
	// fail-closed：非超级用户且 dom 集合为空时用 [""] 表达"什么都看不见"
	// （与 NoiseRows 同口径）。
	if domains, filtered := domFilter(sc); filtered {
		q.Domains = domains
	}

	rows, total, err := s.dep.Symptoms.ScanShadow(ctx, q)
	if err != nil {
		return nil, err
	}
	truncated := total > int64(len(rows))

	// ---- 分组 ----
	groups := make([]*shadowGroup, 0, len(rows))
	index := make(map[groupKey]int, len(rows))
	faNullIncidents, unclassifiedIncidents, levelUnknown := 0, 0, 0
	incidentsWithP1 := 0
	// 桶标签跟随窗口的时区基准（对齐本身是纪元整除，与时区无关）。
	bucketLoc := from.Location()
	for _, row := range rows {
		bucket := shadowBucket(row.FirstFiredAt, bucketLoc)
		level, known := shadowRowLevel(row)
		if !known {
			levelUnknown++
		}
		isP1 := known && level == mechops.LevelP1
		if isP1 {
			incidentsWithP1++
		}
		if row.FaID == 0 {
			faNullIncidents++
		}
		if row.FaultFamily == "" {
			unclassifiedIncidents++
		}
		kind := ""
		switch {
		case row.FaID == 0:
			// 没有功能体归属就没有"同一设施"的立足点：逐条成组。按
			// (NULL, family) 聚在一起等于断言"全路段所有未建模设备的失联告警
			// 是同一个故障"。
			kind = groupKindUnassignedFa
		case row.FaultFamily == "":
			kind = groupKindUnclassifiedFamily
		}
		if kind == "" {
			key := groupKey{faID: row.FaID, family: row.FaultFamily, bucket: bucket}
			if i, ok := index[key]; ok {
				groups[i].add(row, level, isP1)
				continue
			}
			g := &shadowGroup{faID: row.FaID, family: row.FaultFamily, bucket: bucket}
			g.add(row, level, isP1)
			index[key] = len(groups)
			groups = append(groups, g)
			continue
		}
		// 逐条成组：不走 index，也就不会与任何其他行合并。
		g := &shadowGroup{faID: row.FaID, family: row.FaultFamily, bucket: bucket, kind: kind}
		g.add(row, level, isP1)
		groups = append(groups, g)
	}

	// ---- 收敛比 ----
	incidents := len(rows)
	faScopedIncidents, faScopedGroups := 0, 0
	unassignedGroups := 0
	for _, g := range groups {
		if g.kind == "" {
			faScopedIncidents += len(g.ids)
			faScopedGroups++
			continue
		}
		// 逐条成组的组不进 fa_scoped 口径，也不可能是 P1 组（P1 组的定义是
		// "可归属且含 P1"，未归属的告警即便 P1 也不该被算成"症状能收敛"）。
		unassignedGroups++
	}

	report := &ShadowReport{
		Window: ShadowWindow{
			From: from, To: to, BucketSeconds: SymptomWindowSeconds,
			ScannedIncidents: incidents, ScannedGroups: len(groups),
			Limit: q.Limit, Truncated: truncated,
		},
		Truncated: truncated,
	}
	report.Convergence = Convergence{
		OverallRatio:   ratioOf(incidents, len(groups)),
		FaScopedRatio:  faScopedRatioOf(faScopedIncidents, faScopedGroups),
		Incidents:      incidents,
		Groups:         len(groups),
		FaAttributed:   incidents - faNullIncidents,
		FaUnattributed: faNullIncidents,
		FaIDNullRatio:  ratioOf(faNullIncidents, incidents),
		Target:         ConvergenceTarget,
	}
	report.Convergence.MeetsTarget = report.Convergence.FaScopedRatio != nil &&
		*report.Convergence.FaScopedRatio >= ConvergenceTarget

	p1Groups := 0
	for _, g := range groups {
		if g.kind != "" || !g.hasP1 {
			continue
		}
		p1Groups++
	}
	report.P1 = P1Summary{
		GroupsWithP1:    p1Groups,
		IncidentsWithP1: incidentsWithP1,
		LevelUnknown:    levelUnknown,
		// 影子不做任何延迟：本期不建症状行，没有可延迟的对象。
		Deferred: false,
		FormalBehavior: "含 P1 的组 T+0 立刻建症状行（不等 10 分钟窗关闭），其余组等窗口关闭；" +
			"因此 P1 组的最终证据条数多于本期按窗算出的条数 —— 本期 P1 收敛比是**下界**，不能当最终值用。",
	}
	report.Unassigned = Unassigned{
		Incidents:             unassignedGroups,
		Groups:                unassignedGroups,
		FaIDNullIncidents:     faNullIncidents,
		UnclassifiedIncidents: unclassifiedIncidents,
		Ratio:                 ratioOf(unassignedGroups, incidents),
		Note: "fa_id 为空或 fault_family 为空的告警逐条成组，不与其他告警合并；" +
			"它们不进 fa_scoped 口径，也不进 P1 组统计。归因率低时正确的动作是补建模（T-05~T-08），不是改聚合算法。",
	}

	report.ByWindow, report.ByFA, report.ByFamily = buildViews(groups)
	// group_by 只决定回哪一个视图，不影响分组与收敛比的计算（那三个数字与
	// 视图无关，永远都要出）。未选中的视图给**空切片**而不是 nil：JSON 里
	// null 会让前端直接崩，而 [] 是"这个视图没要"的诚实表达。
	switch q.GroupBy {
	case "window":
		report.ByFA, report.ByFamily = []FaGroupRow{}, []FamilyGroupRow{}
	case "fa":
		report.ByWindow, report.ByFamily = []WindowBucketRow{}, []FamilyGroupRow{}
	case "family":
		report.ByWindow, report.ByFA = []WindowBucketRow{}, []FaGroupRow{}
	}
	report.TopGroups = buildTopGroups(groups, q.PreviewLimit)
	report.GoLive = goLiveReadiness(report.Convergence, truncated, faNullIncidents, incidents, q.Limit)
	report.Notes = shadowNotes(q.FaID > 0)
	// 正式口径（事实）。**与上面全部数字互不为输入**：它扫的是症状行，上面的
	// 都是设备级行。放在最后算是因为它多一次查询，前面的分支不该被它拖慢。
	formal, err := s.SymptomFormalConvergence(ctx, q)
	if err != nil {
		// 不返回空 formal 段：那样看起来像"还没有症状行"，而真相是"查不到"。
		return nil, err
	}
	report.Formal = formal
	return report, nil
}

// SymptomFormalConvergence 算**正式口径**：窗口内症状行数 ÷ 它们绑定的证据行数。
//
// 三个必须说清的口径：
//
//  1. **分母是症状行，分子是它们绑定的证据行**。不是"窗口内的证据行 ÷ 窗口内的
//     症状行"：那会出现"证据在窗内、症状在窗外"，分子分母对不上。
//  2. **ratio 为 null 当且仅当 symptoms == 0**（与 fa_scoped_ratio 同口径）：
//     0 会被读成"一条都没并"，而真相是"还没有症状行"。
//  3. **它不受 group_by 影响**：group_by 只裁剪影子报表的三个视图，正式口径是
//     独立的一段，永远都出。
//
// 窗口与域过滤复用调用方已经解析好的那份（q.From / q.To / q.Domains），不重新
// 取 now：两次取 now 会让影子与正式两个口径落在不同的窗口上，报表读者会以为
// 差的那两条是算法问题。
func (s *Service) SymptomFormalConvergence(ctx context.Context, q ShadowQuery) (FormalConvergence, error) {
	out := FormalConvergence{
		ByFamily: []ConvergenceRow{},
		Basis: "症状行 ÷ 它们绑定的证据行（真实落库的聚合结果，不是影子的预测）；" +
			"窗口切在症状行的 first_fired_at 上，ratio 为 null 表示窗口内还没有症状行。",
	}
	if s.dep.Symptoms == nil {
		return out, fmt.Errorf("%w: mechops.symptom_not_wired", errs.ErrNotWiredYet)
	}
	rows, err := s.dep.Symptoms.ScanSymptomConvergence(ctx, ConvergenceQuery{
		From: q.From, To: q.To, Domains: q.Domains, FaID: q.FaID,
		GroupBy: "family",
	})
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		out.Symptoms += row.Symptoms
		out.Evidence += row.Evidence
		out.OpenSymptoms += row.OpenSymptoms
		out.P1Symptoms += row.P1Symptoms
	}
	out.ByFamily = rows
	if out.ByFamily == nil {
		out.ByFamily = []ConvergenceRow{}
	}
	out.Ratio = formalRatioOf(out.Evidence, out.Symptoms)
	return out, nil
}

// formalRatioOf 在分母为 0 时返回 nil（JSON null），不是 0 —— 与 faScopedRatioOf
// 同一条口径：0 会被读成"一条都没并"，null 才是"没有样本"。
func formalRatioOf(evidence, symptoms int) *float64 {
	if symptoms <= 0 {
		return nil
	}
	v := round2(float64(evidence) / float64(symptoms))
	return &v
}

// ratioOf 返回 incidents/groups，分母为 0 时返回 0（不是 NaN）。
// 两位小数复用 ledger_uc.go 的 round2（同一套取整口径，报表之间的数字才可比）。
func ratioOf(incidents, groups int) float64 {
	if groups <= 0 {
		return 0
	}
	return round2(float64(incidents) / float64(groups))
}

// faScopedRatioOf 在没有可归因样本时返回 **nil**（JSON null），不是 0：
// 0 会被读成"一条都没并"，而真相是"没有可归因的样本"。
func faScopedRatioOf(incidents, groups int) *float64 {
	if groups <= 0 {
		return nil
	}
	v := round2(float64(incidents) / float64(groups))
	return &v
}

// buildViews 生成 by_window / by_fa / by_family 三个视图。
func buildViews(groups []*shadowGroup) ([]WindowBucketRow, []FaGroupRow, []FamilyGroupRow) {
	type windowAgg struct {
		incidents, groups, p1Groups, unassigned int
	}
	windows := map[time.Time]*windowAgg{}
	type faAgg struct {
		incidents, groups, p1Groups int
		families                    map[string]struct{}
		codes                       map[string]struct{}
	}
	fas := map[uint64]*faAgg{}
	type familyAgg struct {
		incidents, groups int
		fas               map[uint64]struct{}
	}
	families := map[string]*familyAgg{}

	for _, g := range groups {
		w := windows[g.bucket]
		if w == nil {
			w = &windowAgg{}
			windows[g.bucket] = w
		}
		w.incidents += len(g.ids)
		w.groups++
		if g.kind != "" {
			w.unassigned += len(g.ids)
		}
		if g.kind == "" && g.hasP1 {
			w.p1Groups++
		}
		if g.kind != "" {
			continue // 逐条成组的行不进 by_fa / by_family（它们没有可比的维度）
		}
		fa := fas[g.faID]
		if fa == nil {
			fa = &faAgg{families: map[string]struct{}{}, codes: map[string]struct{}{}}
			fas[g.faID] = fa
		}
		fa.incidents += len(g.ids)
		fa.groups++
		if g.hasP1 {
			fa.p1Groups++
		}
		fa.families[g.family] = struct{}{}
		if g.faCode != "" {
			fa.codes[g.faCode] = struct{}{}
		}
		fam := families[g.family]
		if fam == nil {
			fam = &familyAgg{fas: map[uint64]struct{}{}}
			families[g.family] = fam
		}
		fam.incidents += len(g.ids)
		fam.groups++
		fam.fas[g.faID] = struct{}{}
	}

	outWindows := make([]WindowBucketRow, 0, len(windows))
	for bucket, w := range windows {
		outWindows = append(outWindows, WindowBucketRow{
			BucketStart: bucket, Incidents: w.incidents, Groups: w.groups,
			Ratio: ratioOf(w.incidents, w.groups), P1Groups: w.p1Groups, Unassigned: w.unassigned,
		})
	}
	sort.Slice(outWindows, func(i, j int) bool { return outWindows[i].BucketStart.Before(outWindows[j].BucketStart) })

	outFAs := make([]FaGroupRow, 0, len(fas))
	for faID, fa := range fas {
		row := FaGroupRow{
			FaID: faID, Incidents: fa.incidents, Groups: fa.groups,
			Ratio: ratioOf(fa.incidents, fa.groups), Families: sortedKeys(fa.families),
			P1Groups: fa.p1Groups,
		}
		for code := range fa.codes {
			row.FaCode = code
			break
		}
		outFAs = append(outFAs, row)
	}
	sort.Slice(outFAs, func(i, j int) bool {
		if outFAs[i].Incidents != outFAs[j].Incidents {
			return outFAs[i].Incidents > outFAs[j].Incidents
		}
		return outFAs[i].FaID < outFAs[j].FaID
	})

	outFamilies := make([]FamilyGroupRow, 0, len(families))
	for family, fam := range families {
		outFamilies = append(outFamilies, FamilyGroupRow{
			FaultFamily: family, Incidents: fam.incidents, Groups: fam.groups,
			Ratio: ratioOf(fam.incidents, fam.groups), FaCount: len(fam.fas),
		})
	}
	sort.Slice(outFamilies, func(i, j int) bool {
		if outFamilies[i].Incidents != outFamilies[j].Incidents {
			return outFamilies[i].Incidents > outFamilies[j].Incidents
		}
		return outFamilies[i].FaultFamily < outFamilies[j].FaultFamily
	})
	return outWindows, outFAs, outFamilies
}

// buildTopGroups 取收敛效果最好的若干组（组内条数多的先），每组列出 ≤10 个
// incident id。这就是"6 条聚成 1 条"的可验证形式：不合并，但能一眼核对。
func buildTopGroups(groups []*shadowGroup, limit int) []GroupPreview {
	ordered := make([]*shadowGroup, 0, len(groups))
	ordered = append(ordered, groups...)
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i].ids) != len(ordered[j].ids) {
			return len(ordered[i].ids) > len(ordered[j].ids)
		}
		if !ordered[i].bucket.Equal(ordered[j].bucket) {
			return ordered[i].bucket.Before(ordered[j].bucket)
		}
		if ordered[i].faID != ordered[j].faID {
			return ordered[i].faID < ordered[j].faID
		}
		return ordered[i].family < ordered[j].family
	})
	if limit > 0 && len(ordered) > limit {
		ordered = ordered[:limit]
	}
	out := make([]GroupPreview, 0, len(ordered))
	for _, g := range ordered {
		ids := g.ids
		truncatedIDs := false
		if len(ids) > symptomPreviewIDs {
			ids = ids[:symptomPreviewIDs]
			truncatedIDs = true
		}
		out = append(out, GroupPreview{
			FaID: g.faID, FaCode: g.faCode, FaultFamily: g.family, BucketStart: g.bucket,
			Incidents: len(g.ids), IncidentIDs: append([]uint64(nil), ids...),
			LevelMax: g.levelMax, HasP1: g.hasP1, GroupKind: g.kind, TruncatedIDs: truncatedIDs,
		})
	}
	return out
}

// goLiveReadiness 把"能不能进正式版"写成一句话。
//
// limit 是**本次真正生效**的扫描上限（调用方传进来的 q.Limit，已在
// SymptomShadowReport 里被钳到 (0, ShadowScanLimit]，见本文件上方）。
// 不要在这里改回读 ShadowScanLimit 常量：调用方可以显式传更小的 Limit
// （它是上限而不是定值），那时消息里的数字必须是生效值 —— 一条在排查时
// 撒谎的消息比没有消息更贵，因为读的人会相信它。
func goLiveReadiness(c Convergence, truncated bool, faNull, incidents, limit int) GoLiveReadiness {
	switch {
	case truncated:
		return GoLiveReadiness{Ready: false, Reason: fmt.Sprintf(
			"本次扫描被截断（上限 %d 行），比率有偏；先缩窗口再评估", limit)}
	case incidents == 0:
		return GoLiveReadiness{Ready: false, Reason: "窗口内没有 mechops 告警，没有可评估的样本"}
	case c.FaScopedRatio == nil:
		return GoLiveReadiness{Ready: false, Reason: fmt.Sprintf(
			"没有可归属的告警（fa_id 为空的占 %d/%d），收敛比无法计算；先补建模", faNull, incidents)}
	case !c.MeetsTarget:
		return GoLiveReadiness{Ready: false, Reason: fmt.Sprintf(
			"fa_scoped 收敛比 %.2f 未达验收口径 %.1f:1", *c.FaScopedRatio, ConvergenceTarget)}
	}
	return GoLiveReadiness{Ready: true, Reason: fmt.Sprintf(
		"fa_scoped 收敛比 %.2f 达到验收口径 %.1f:1", *c.FaScopedRatio, ConvergenceTarget)}
}

// shadowNotes 是报表必须自带的口径声明。前端不读它也要有 —— 导出成 CSV、
// 贴进周会纪要之后，口径声明是唯一还在的东西。
func shadowNotes(faFiltered bool) []string {
	notes := []string{
		"收敛比 = 原始条数 ÷ 聚合组数；验收口径以 fa_scoped_ratio 为准，overall_ratio 含未归属告警（逐条成组）。",
		"本期为影子统计：不建症状行、不改任何 incident 的状态或级别、不改 DedupeKey。",
		"fault_family 由规则模板 code 推导（biz/mechops/fault_family.go），未知模板落 other；空串只出现在降级版上线前的存量行。",
		"窗口是半开区间 [from, to)，基准与 first_fired_at 的写入基准一致（进程本地时区），分桶 600s 对齐翻滚窗；不做滑动窗（同一条告警会在多个窗口里重复计数）。",
		"fa_id 为空或 fault_family 为空的告警逐条自成一组，不进 fa_scoped 口径 —— 把「我们不知道」当成「它们一样」就是虚构收敛。",
		"含 P1 的组在正式版 T+0 建症状行（不等窗口关闭），所以本期 P1 收敛比是下界。",
		"formal 段是**正式口径**（事实）：真的落库的症状行数与它们绑定的证据行数；它是附加字段，与 group_by 无关，与上面 convergence 的影子口径互不为输入。",
		`症状行（scope_type='fa'）不计入 convergence 的分子分母 —— 它是聚合的产出，不是输入；把它数进去会让收敛比凭空掉三成，看起来像「聚合上线后指标崩了」。`,
	}
	if faFiltered {
		notes = append(notes, "本次带了 fa_id 过滤：未归属（fa_id 为空）的告警不在结果里，unassigned 段会偏小。")
	}
	return notes
}

// sortedKeys 返回排好序的字符串集合（map 遍历顺序不确定，报表列必须稳定）。
func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
