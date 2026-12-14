package mechops

// ---------------------------------------------------------------------------
// T-49 绩效五维评价（FR-704）——第 38 张表 + 五维/六指标闭集
//
// 这个文件里**只有**常量、实体与"五维取列"的写死表：没有 IO、没有派生公式。
// 派生（比率 / 平均）在 biz/mechops/performance_uc.go，因为它们要能被表驱动
// 单测、而且必须只有一处实现。
//
// 四条口径写在这里，改之前先读：
//
//  1. **五维是五个各自完备的"责任归属口径"，不是组织层级的五层**。每个维度内
//     部是一个划分（互斥且完备）—— 同一张单在每个维度里恰好落进一个桶；
//     五个维度划的是**同一批工单**。所以「该维度的桶之和 = 总量」是恒等式，
//     而「五个维度的总量逐列相等」是一条可断言的不变量（见 biz 的
//     FiveDimCommonTotal）。**不要把五维当五个层级相加**（那会得出"中心 + 班组
//     + 外委 = 3 倍总量"这种无意义结论）。
//  2. **维度取列写死**（PRD 原文「五维取列写死」）：不允许运行时配置维度、
//     不允许用户自建维度。要加第六维 = 改这个文件 + 改 perfDimColumns。
//  3. **空值进哨兵桶，绝不让空串成为桶键**：空串会让前端出现一个没有名字的行，
//     而 0 会和真实值混在一起（同 order_cost.go 口径 3「NULL = 还不知道」）。
//  4. **必须 LEFT JOIN**。`primary_resource_id` 指向的行可能不存在（台账删除）——
//     INNER JOIN 会让那张单从**所有桶**里消失，于是「之和 = 总量」静默不成立。
//     LEFT JOIN + 哨兵桶把"台账缺行"变成"未登记桶 +1"，看得见。
// ---------------------------------------------------------------------------

import "time"

// ---------------------------------------------------------------------------
// 五维闭集
// ---------------------------------------------------------------------------

const (
	// PerfDimCenter 中心：工单侧取 o.dom，可用率侧取 r.dom。
	PerfDimCenter = "center"
	// PerfDimTeam 班组：**两侧的列不同** —— 工单侧取 o.assignee_team（承接班组），
	// 可用率侧取 r.owner_team（设备所属班组）。
	//
	// 为什么两侧不同：设备不会自己挑班组，"这台设备属于谁"和"这张单是谁去修的"
	// 是两个问题。各自在其数据源内都是划分（不变量在两个数据源上分别成立），
	// 但**同一维度下"工单指标"与"可用率指标"的桶不是同一批对象的桶** ——
	// 不要跨这两类指标相互解释（已写进 biz 的注释，这里再钉一次）。
	PerfDimTeam = "team"
	// PerfDimContractor 外委：两侧都取 r.maintenance_vendor。
	PerfDimContractor = "contractor"
	// PerfDimSupplier 供应商：两侧都取 r.vendor。
	PerfDimSupplier = "supplier"
	// PerfDimManufacturer 制造商：两侧都取 r.manufacturer（FR-704 的键，
	// resources.manufacturer 的注释就是为这一刻写的）。
	PerfDimManufacturer = "manufacturer"
)

// perfDims 是五维的**设计顺序**（响应 / CSV / 快照的桶顺序都按它）。
var perfDims = []string{
	PerfDimCenter, PerfDimTeam, PerfDimContractor, PerfDimSupplier, PerfDimManufacturer,
}

// PerfDims 返回五维闭集的副本。
//
// 返回副本而不是直接暴露切片：调用方 append 一次就会改掉这里，而这份清单是
// 「绩效一共有几个维度」的唯一答案（同 OrderSLAInFlightStatuses 的处理）。
func PerfDims() []string {
	out := make([]string, len(perfDims))
	copy(out, perfDims)
	return out
}

// IsPerfDim 报告 dim 是否属于五维闭集。
//
// handler 用它把拼错的 `?dims=` 挡成 400，**不静默当"全部"**（同 knowledge_uc
// 的闭集纪律：一个拼错的参数变成"给你看全部"是最容易被忽略的越权形状）。
func IsPerfDim(dim string) bool {
	for _, d := range perfDims {
		if d == dim {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 哨兵桶（空值桶）
// ---------------------------------------------------------------------------

const (
	// PerfBucketUnassigned 未归中心 / 未指派班组（`dom` 或 `assignee_team` 为空）。
	PerfBucketUnassigned = "__unassigned__"
	// PerfBucketSelf 自有（`maintenance_vendor` 为空）。
	//
	// **空值在 contractor 维的语义是「自有」而不是「未知」**：这台设备没有外委
	// 维护单位 = 中心自有力量在修，它**是一个真实的责任主体**，不是数据缺口。
	// 当"未知"处理会让这一维变成"未知也算总量"，考核上没意义。
	PerfBucketSelf = "__self__"
	// PerfBucketUnknown 未登记（`vendor` / `manufacturer` 为空）。
	//
	// 与 PerfBucketSelf 相反：主数据没填厂商确实是缺口。所以它进"未知桶"，
	// 并在报表「口径与缺口」段作为**台账质量信号**展示。
	PerfBucketUnknown = "__unknown__"
)

// 哨兵桶的中文展示名（bucket_label）。
const (
	PerfLabelUnassignedCenter    = "未归中心"
	PerfLabelUnassignedTeam      = "未指派班组"
	PerfLabelSelf                = "自有"
	PerfLabelUnknownSupplier     = "未登记供应商"
	PerfLabelUnknownManufacturer = "未登记制造商"
)

// ---------------------------------------------------------------------------
// 六指标闭集（PRD FR-704 原文那六个，不增不减）
// ---------------------------------------------------------------------------

const (
	// PerfMetricReceived ① 接报（它就是总量，没有分母）。
	PerfMetricReceived = "received"
	// PerfMetricTimeliness ② 及时率 = sla_met / sla_judgeable。
	PerfMetricTimeliness = "timeliness"
	// PerfMetricRepair ③ 修复率 = resolved / (received - cancelled)。
	PerfMetricRepair = "repair"
	// PerfMetricRework ④ 返修率 = rework_yes / labeled。
	PerfMetricRework = "rework"
	// PerfMetricHandle ⑤ 平均处置时长 = repair_minutes_sum / resolved。
	PerfMetricHandle = "handle"
	// PerfMetricAvailability ⑥ 可用率 = avail_up_cnt / avail_total_cnt。
	PerfMetricAvailability = "availability"
)

// PerfMetrics 是六指标的标识清单（文档/T-54 渲染用，顺序即 PRD 顺序）。
var PerfMetrics = []string{
	PerfMetricReceived, PerfMetricTimeliness, PerfMetricRepair,
	PerfMetricRework, PerfMetricHandle, PerfMetricAvailability,
}

// ---------------------------------------------------------------------------
// 五维取列（写死的表）
// ---------------------------------------------------------------------------

// PerfDimColumn 描述"某一维度在两侧各取哪一列、空值落进哪个哨兵桶"。
//
// 为什么把列名放进 model：这是 PRD「五维取列写死」的**唯一载体**。放在 store
// 会让"哪五维、每维取哪列"分散在两个文件里，而放在 biz 会让 model 的闭集与
// 实际取数失去对照。放在这里 = 一张表读完五维的全部定义。
//
// 列名是**逻辑列名**（`dom` / `assignee_team` / `maintenance_vendor` / `vendor` /
// `manufacturer` / `owner_team`），由 store 拼到带表别名的 SELECT 里。
type PerfDimColumn struct {
	Dim   string
	Label string
	// OrderColumn 是工单侧的取列（`o.` 前缀由 store 加）。
	OrderColumn string
	// AvailColumn 是可用率侧的取列（`r.` 前缀由 store 加）。
	AvailColumn string
	// EmptyBucket / EmptyLabel 是空值该落进的桶与该桶的中文名。
	EmptyBucket string
	EmptyLabel  string
}

// perfDimColumns 是五维取列表（顺序 = 设计顺序）。
var perfDimColumns = []PerfDimColumn{
	{
		Dim: PerfDimCenter, Label: "中心",
		OrderColumn: "dom", AvailColumn: "dom",
		EmptyBucket: PerfBucketUnassigned, EmptyLabel: PerfLabelUnassignedCenter,
	},
	{
		// ⚠️ 两侧列不同（见 PerfDimTeam 的注释）：工单侧是"谁去修的"，
		// 可用率侧是"设备属于谁"。
		Dim: PerfDimTeam, Label: "班组",
		OrderColumn: "assignee_team", AvailColumn: "owner_team",
		EmptyBucket: PerfBucketUnassigned, EmptyLabel: PerfLabelUnassignedTeam,
	},
	{
		Dim: PerfDimContractor, Label: "外委",
		OrderColumn: "maintenance_vendor", AvailColumn: "maintenance_vendor",
		EmptyBucket: PerfBucketSelf, EmptyLabel: PerfLabelSelf,
	},
	{
		Dim: PerfDimSupplier, Label: "供应商",
		OrderColumn: "vendor", AvailColumn: "vendor",
		EmptyBucket: PerfBucketUnknown, EmptyLabel: PerfLabelUnknownSupplier,
	},
	{
		Dim: PerfDimManufacturer, Label: "制造商",
		OrderColumn: "manufacturer", AvailColumn: "manufacturer",
		EmptyBucket: PerfBucketUnknown, EmptyLabel: PerfLabelUnknownManufacturer,
	},
}

// PerfDimColumns 返回五维取列表的副本（调用方不得改）。
func PerfDimColumns() []PerfDimColumn {
	out := make([]PerfDimColumn, len(perfDimColumns))
	copy(out, perfDimColumns)
	return out
}

// PerfDimColumnOf 按维度取它的取列定义。未知维度 (零值, false) —— 调用方必须
// 把它当闭集违例报错，**不是**当"用 center 兜底"。
func PerfDimColumnOf(dim string) (PerfDimColumn, bool) {
	for _, c := range perfDimColumns {
		if c.Dim == dim {
			return c, true
		}
	}
	return PerfDimColumn{}, false
}

// PerfDimLabel 返回维度的中文名（未知维度返回空串 —— 展示层据此回退原文）。
func PerfDimLabel(dim string) string {
	if c, ok := PerfDimColumnOf(dim); ok {
		return c.Label
	}
	return ""
}

// PerfBucketLabel 返回 (dim, bucket) 的展示名。
//
// 非哨兵桶返回桶值本身（`dom:G3` 这种原值就是它的名字，改成任何"漂亮名字"
// 都会让报表与工单列表对不上号）；哨兵桶返回中文名，因为 `__unknown__` 不能
// 直接给人看。
func PerfBucketLabel(dim, bucket string) string {
	if c, ok := PerfDimColumnOf(dim); ok && bucket == c.EmptyBucket {
		return c.EmptyLabel
	}
	return bucket
}

// ---------------------------------------------------------------------------
// 范围键（scope_key）
// ---------------------------------------------------------------------------

const (
	// PerfScopeAll 全域范围。与 `dom:<中心>` 并列，是 scope_key 的两种取值。
	PerfScopeAll = "all"
	// PerfScopeDomPrefix 中心范围的前缀（值 = mechops_work_orders.dom 原值）。
	PerfScopeDomPrefix = "dom:"
)

// ---------------------------------------------------------------------------
// 表 38：mechops_performance_snapshots
// ---------------------------------------------------------------------------

// PerformanceSnapshot 一行 = 一个周期 × 一个范围 × 一个维度 × 一个桶 的冻结基数。
//
// 三条结构性决定（改任何一条都会让验收不成立）：
//
//  1. **锁 = 一个 `(period_key, scope_key)` 的快照行集**，没有单独的锁头表。
//     「是否已锁」= 存不存在这些行；要不要重入**靠唯一索引撞 409，不靠先查后写**
//     （先查后写有并发窗口：两个 lock 请求都查到 0 行，然后都去 INSERT）。
//  2. **没有"总量"行**。总量 = 五个桶之和 —— 落库就会有两个可能不一致的副本。
//     不落库 → 「五维之和 = 总量」在**结构上**不可能不成立。
//  3. **没有 delete_marker、没有 UPDATE 路径、没有 DELETE 路径**。
//     「锁定后不可改」的兑现方式就是这三件事一起成立 —— 端口只有
//     Insert/Get/List，表里没有删除标记列。项目铁律「唯一索引收尾
//     delete_marker」的例外正是"没有删除动作的表"（migrate.go 对
//     stock_movements 的原话）。
//
// 所有指标列都是**可加基数**（int 计数 / int64 分 / int64 分钟），全链路零 float；
// 五个比率**不落列**（S-2：派生值不落库），由 biz 在读时算一次。
type PerformanceSnapshot struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`

	// PeriodKey 是**按日历格子归一**的周期键：`2026-11`（月）/ `2026-W46`（周）/
	// `2026-11-10`（日）。它**不是** period_from 的字符串形式（同
	// AvailabilityPoint.Bucket 用字符串而不是 time.Time 的裁定）。
	PeriodKey  string    `gorm:"column:period_key;size:32;not null;uniqueIndex:uk_perf_snapshot,priority:1" json:"period_key"`
	PeriodFrom time.Time `gorm:"column:period_from;not null" json:"period_from"`
	PeriodTo   time.Time `gorm:"column:period_to;not null" json:"period_to"`

	// ScopeKey 是 `all` 或 `dom:G3`（= mechops_work_orders.dom 原值）。
	ScopeKey string `gorm:"column:scope_key;size:64;not null;uniqueIndex:uk_perf_snapshot,priority:2" json:"scope_key"`

	// Dim 是五维之一；Bucket 是原始列值或哨兵串；BucketLabel 是中文展示名。
	Dim         string `gorm:"column:dim;size:16;not null;uniqueIndex:uk_perf_snapshot,priority:3" json:"dim"`
	Bucket      string `gorm:"column:bucket;size:128;not null;uniqueIndex:uk_perf_snapshot,priority:4" json:"bucket"`
	BucketLabel string `gorm:"column:bucket_label;size:128;not null;default:''" json:"bucket_label"`

	// ---- 可加基数（14 列，全部整数）----
	//
	// ① 接报 / 取消：received 含取消单（"接报过"是事实），但**所有比率的分母
	//    剔除取消单**（cancelled 永不进分母：取消的含义是这件事不做了）。
	//    两者各自成列 → 两个口径都能验「之和 = 总量」。
	Received  int `gorm:"column:received;not null;default:0" json:"received"`
	Cancelled int `gorm:"column:cancelled;not null;default:0" json:"cancelled"`
	// Resolved 是 resolved_at 非空且未取消的单数（③ 的分母）。
	Resolved int `gorm:"column:resolved;not null;default:0" json:"resolved"`
	// SLAJudgeable / SLAMet 是 ② 的分母与分子。`unknown`（来源不可考 / 级别
	// 查不到）与 `running`（在途未超时）**进不了分母** —— 把 unknown 当
	// breached 会误罚，当 met 会虚高。
	SLAJudgeable int `gorm:"column:sla_judgeable;not null;default:0" json:"sla_judgeable"`
	SLAMet       int `gorm:"column:sla_met;not null;default:0" json:"sla_met"`
	// Labeled / ReworkYes 是 ④ 的分母与分子（有标注行 / 其中 rework=yes）。
	Labeled   int `gorm:"column:labeled;not null;default:0" json:"labeled"`
	ReworkYes int `gorm:"column:rework_yes;not null;default:0" json:"rework_yes"`
	// RepairMinutesSum 是 ⑤ 的分子（已处置单的处置分钟之和，整数分钟）。
	RepairMinutesSum int64 `gorm:"column:repair_minutes_sum;not null;default:0" json:"repair_minutes_sum"`
	// AvailUpCnt / AvailTotalCnt 是 ⑥ 的分子与分母（状态流水样本计数）。
	AvailUpCnt    int64 `gorm:"column:avail_up_cnt;not null;default:0" json:"avail_up_cnt"`
	AvailTotalCnt int64 `gorm:"column:avail_total_cnt;not null;default:0" json:"avail_total_cnt"`
	// ---- T-50 复用的四个成本列 ----
	//
	// 单均成本的主口径（cost_complete 的已关单）与下界口径（全部已关单）各一对。
	// 两者**各有名字**、缺一不可（同 CostSummaryRow 的 avg_cost_cent /
	// avg_cost_lower_bound_cent）。
	CostCompleteN    int   `gorm:"column:cost_complete_n;not null;default:0" json:"cost_complete_n"`
	CostCompleteCent int64 `gorm:"column:cost_complete_cent;not null;default:0" json:"cost_complete_cent"`
	CostClosedN      int   `gorm:"column:cost_closed_n;not null;default:0" json:"cost_closed_n"`
	CostKnownCent    int64 `gorm:"column:cost_known_cent;not null;default:0" json:"cost_known_cent"`

	// ---- 锁信息（同一 `(period, scope)` 全部行同值，由同一个事务写入）----
	//
	// LockedAt / LockedBy 是"谁什么时候锁的"；AsOf 是**数据口径时刻** ——
	// drift 判定与报表的 perf_lock_source 都用它。
	LockedAt time.Time `gorm:"column:locked_at;not null" json:"locked_at"`
	LockedBy uint64    `gorm:"column:locked_by;not null;default:0" json:"locked_by"`
	AsOf     time.Time `gorm:"column:as_of;not null" json:"as_of"`

	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

// TableName pins the physical name: a rename here would make AutoMigrate
// silently create a second table and leave the first one orphaned.
func (PerformanceSnapshot) TableName() string { return "mechops_performance_snapshots" }
