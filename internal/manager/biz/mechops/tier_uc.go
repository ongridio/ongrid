package mechops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 三档遥测的分档规则（PRD FR-201 / T-15）
//
//	T0  2 分钟心跳，全量 9.5 万台，只保活不采指标
//	T1  60 秒，约 2.2 万台关键设备，采指标
//	T2  按需深采，会话制，≤5 会话/Edge
//
// 分档是**派生值**，不落列：collect_targets 没有 interval/tier 列，采集周期本来
// 就写在 collect_profiles.interval_seconds 上，而 Edge 侧的 mechops 插件读的是
// spec.targets[].interval（见 edgeagent/plugins/mechops/plugin.go 的 runTarget）。
// 也就是说"每台设备多少秒采一次"这条信息在链路上**已经存在**，只是 manager
// 一直统一从 profile 取值。所以这里不加表、不加列，只把命中的档位折算成秒数，
// 在编译 spec 时覆盖掉 profile 的默认值。
//
// 优先级：T2 会话 > FA 级覆盖 > 类型白名单/关键度 > T0 兜底。
// T2 排最前是因为它是"排障中，现在就要"的操作意图，会话结束即恢复；
// FA 级覆盖排在类型规则之前，是因为它是人工对这个功能体的显式决定。
// ---------------------------------------------------------------------------

// 三档的档位标识（存进 Decision、写进日志与预览结果）。
const (
	TierT0 = "T0"
	TierT1 = "T1"
	TierT2 = "T2"
)

// 各档的采集周期（秒）。
//
// T0=120 / T1=60 直接来自 PRD FR-201 的「2 分钟心跳」「60 秒 6 指标」；
// T2=5 来自同一条的「5 秒深采」。这三个数字是 PRD 的原文，不是调优出来的，
// 改它们要先改 PRD。
const (
	TierT0IntervalSeconds = 120
	TierT1IntervalSeconds = 60
	TierT2IntervalSeconds = 5
)

// TierT1Criticality 是「关键度高到必须 T1」的门槛。
//
// 取 4 而不是 3：fa criticality_weight 的默认值就是 3（CreateFA 的默认值），
// 用 3 会把所有没显式设过的功能体都抬进 T1，等于白名单失效。
const TierT1Criticality = 4

// T1TypeWhitelist 是「类型天然需要 60 秒指标」的闭集。
//
// 依据是 PRD FR-201 的 22k 关键设备怎么落到类型上：**不是重要性排序，而是
// 这些类型的 SLO 本身就是分钟级的** ——
//
//	camera          图像可用率 / 在线率，掉线要在一分钟内看见（视频点是最大类）
//	gantry_device   ETC 门架，交易匹配率，直接影响收费
//	tunnel_device   隧道机电的安全类（通风/照明/消防/CO-VI），安全项
//	network_device  承载上层一切，交换机掉线要先于业务告警被发现
//	power_device    供电是底座，UPS/配电故障会连带一片
//	vms             情报板发布成功率，面向公众的信息通道
//
// 其余类型（server/database/middleware/business_app/lane_device/
// datacenter_env/service_area_device）默认走 T0 心跳，除非所属 FA 的
// criticality_weight >= 4 把它抬上来 —— IT 类资源本身有心跳就够用，
// 深采交给 T2 会话。
//
// ⚠️ 22k 是**部署数据**（某次普查的分布），不是代码能算出来的常数：这里写的是
// 规则，实际台数取决于台账里这六类的占比。预览接口会把当前台账的真实分布算给
// 运营看，两者不要混用。
var T1TypeWhitelist = map[string]string{
	"camera":         "视频点：图像可用率/在线率是分钟级 SLO（总量最大的一类）",
	"gantry_device":  "ETC 门架：交易匹配率直接影响收费",
	"tunnel_device":  "隧道机电：通风/照明/消防/CO-VI 属安全项",
	"network_device": "网络设备：承载上层，掉线要先于业务告警被发现",
	"power_device":   "供配电：UPS/配电故障会连带一片",
	"vms":            "情报板：发布成功率面向公众",
}

// Tier reason tokens（预览与日志都用它们，别改字符串）。
const (
	TierReasonSession       = "t2_session"
	TierReasonFAOverride    = "fa_override"
	TierReasonCriticality   = "criticality"
	TierReasonTypeWhitelist = "type_whitelist"
	TierReasonDefault       = "default"
)

// TierInput is everything the classification needs.
//
// 注意 FaCriticality 用 0 表示"这台设备不属于任何功能体"：0 不满足 >= 4，
// 自然落到 T0/白名单，不需要额外的 hasFA 标志。
type TierInput struct {
	Resource        *mechops.Resource
	FaCriticality   int
	FaOverride      string
	T2SessionActive bool
}

// TierDecision is the classification result.
type TierDecision struct {
	Tier            string
	IntervalSeconds int
	Reason          string
	Detail          string
}

// ClassifyTier derives the tier of one resource.
func ClassifyTier(in TierInput) TierDecision {
	// 1. T2 会话：排障中的显式意图，压过一切。
	if in.T2SessionActive {
		return TierDecision{
			Tier: TierT2, IntervalSeconds: TierT2IntervalSeconds, Reason: TierReasonSession,
			Detail: "an on-demand deep-dive session is active for this edge",
		}
	}
	// 2. FA 级覆盖：人工对这个功能体的显式决定。
	if override := normalizeTier(in.FaOverride); override != "" {
		return TierDecision{
			Tier: override, IntervalSeconds: TierIntervalSeconds(override), Reason: TierReasonFAOverride,
			Detail: fmt.Sprintf("the functional asset overrides the type rule to %s", override),
		}
	}
	// 3. 关键度：关键功能体的成员按 T1 采。
	if in.FaCriticality >= TierT1Criticality {
		return TierDecision{
			Tier: TierT1, IntervalSeconds: TierT1IntervalSeconds, Reason: TierReasonCriticality,
			Detail: fmt.Sprintf("member of a functional asset with criticality %d (>= %d)",
				in.FaCriticality, TierT1Criticality),
		}
	}
	// 4. 类型白名单。
	if in.Resource != nil {
		if why, ok := T1TypeWhitelist[in.Resource.ResourceType]; ok {
			return TierDecision{
				Tier: TierT1, IntervalSeconds: TierT1IntervalSeconds, Reason: TierReasonTypeWhitelist,
				Detail: why,
			}
		}
	}
	// 5. 兜底 T0。
	return TierDecision{
		Tier: TierT0, IntervalSeconds: TierT0IntervalSeconds, Reason: TierReasonDefault,
		Detail: "not on the T1 whitelist and not in a critical functional asset",
	}
}

// TierIntervalSeconds maps a tier to its collection interval.
func TierIntervalSeconds(tier string) int {
	switch normalizeTier(tier) {
	case TierT1:
		return TierT1IntervalSeconds
	case TierT2:
		return TierT2IntervalSeconds
	default:
		return TierT0IntervalSeconds
	}
}

// NormalizeCollectTier 是写入口的归一化：把运营可能手填的各种写法收成
// ”/T0/T1/T2。
//
// 三个"清空"的写法（auto / none / -）都归成空串 —— 否则 PATCH 结构体里
// 空串同时表示"别改"和"清掉"，覆盖就永远清不掉。非法值也归成空串：配置类的
// 脏值不应该让采集停摆，也不该把设备推成 5 秒深采。
func NormalizeCollectTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "none", "-", "inherit":
		return ""
	default:
		return normalizeTier(raw)
	}
}

// normalizeTier accepts "t1"/"T1"/" t1 " and rejects anything else (empty =
// no override). 无法识别的值不当作覆盖：宁可回落到既有规则，也不要把一台
// 设备按一个拼错的档位推成 5 秒深采。
func normalizeTier(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case TierT0:
		return TierT0
	case TierT1:
		return TierT1
	case TierT2:
		return TierT2
	default:
		return ""
	}
}

// ---------------------------------------------------------------------------
// 预览与下发（T-15 第二步）
// ---------------------------------------------------------------------------

// TierPreviewQuery is the operator's "what if I configure it like this".
type TierPreviewQuery struct {
	SectionCode  string
	SiteCode     string
	ResourceType string
	// EdgeID 可选：给了就能把"正在深采的会话"算进 T2。不给时 T2 恒为 0
	// （会话是按 Edge 建的，跨 Edge 的预览无法判断）。
	EdgeID uint64
	// Limit bounds how many resources the preview walks. 预览是只读的近似值：
	// 全量 9.5 万台逐台反查功能体要几万个来回，运营要的是"大概分布"，不是
	// 精确台帐。超过上限时把 Truncated 置真，让页面显示"仅统计前 N 台"。
	Limit int
}

// TierPreviewRow is one classified resource.
type TierPreviewRow struct {
	ResourceID   uint64 `json:"resource_id"`
	ResourceCode string `json:"resource_code"`
	ResourceType string `json:"resource_type"`
	// FaCode / FaCriticality 为空/0 表示这台设备不属于任何功能体。
	FaCode          string `json:"fa_code,omitempty"`
	FaCriticality   int    `json:"fa_criticality"`
	Tier            string `json:"tier"`
	IntervalSeconds int    `json:"interval_seconds"`
	Reason          string `json:"reason"`
	Detail          string `json:"detail"`
}

// TierPreview is the read-only answer of GET /collect/tiers/preview.
type TierPreview struct {
	Scanned   int              `json:"scanned"`
	Truncated bool             `json:"truncated"`
	ByTier    map[string]int   `json:"by_tier"`
	Rows      []TierPreviewRow `json:"rows"`
}

// maxTierPreviewResources caps one preview pass.
const maxTierPreviewResources = 2000

// PreviewCollectTiers classifies the ledger without writing anything.
func (s *Service) PreviewCollectTiers(ctx context.Context, sc Scope, q TierPreviewQuery) (*TierPreview, error) {
	if s.dep.Resources == nil || s.dep.FA == nil {
		return nil, fmt.Errorf("%w: resource ledger or functional assets are not wired", errs.ErrNotWiredYet)
	}
	limit := q.Limit
	if limit <= 0 || limit > maxTierPreviewResources {
		limit = maxTierPreviewResources
	}
	domains, _ := domFilter(sc)
	resources, total, err := s.dep.Resources.ListResources(ctx, ResourceQuery{
		Page:         Page{Page: 1, PageSize: limit},
		Domains:      domains,
		ResourceType: q.ResourceType,
		SectionCode:  q.SectionCode,
		SiteCode:     q.SiteCode,
	})
	if err != nil {
		return nil, err
	}

	out := &TierPreview{
		Scanned:   len(resources),
		Truncated: total > int64(len(resources)),
		ByTier:    map[string]int{TierT0: 0, TierT1: 0, TierT2: 0},
		Rows:      make([]TierPreviewRow, 0, len(resources)),
	}
	now := time.Now().UTC()
	for _, res := range resources {
		fa := s.primaryFAOf(ctx, res.ID)
		faCode, criticality, override := "", 0, ""
		var faID uint64
		if fa != nil {
			faCode, criticality, override, faID = fa.FaCode, fa.CriticalityWeight, fa.CollectTierOverride, fa.ID
		}
		decision := ClassifyTier(TierInput{
			Resource:      res,
			FaCriticality: criticality,
			FaOverride:    override,
			// 会话可以覆盖整条 Edge（FaIDs 为空），所以不属于任何功能体的设备
			// 也要查一次 —— 否则"给这台边上全部深采"对没建模的设备不生效。
			T2SessionActive: s.t2ActiveForFA(q.EdgeID, faID, now),
		})
		out.ByTier[decision.Tier]++
		out.Rows = append(out.Rows, TierPreviewRow{
			ResourceID: res.ID, ResourceCode: res.ResourceCode, ResourceType: res.ResourceType,
			FaCode: faCode, FaCriticality: criticality,
			Tier: decision.Tier, IntervalSeconds: decision.IntervalSeconds,
			Reason: decision.Reason, Detail: decision.Detail,
		})
	}
	return out, nil
}

// primaryFAOf returns the functional asset a resource belongs to plus its
// criticality. 一台设备理论上可以属于多个功能体；分档只取**最关键的**那个
// （criticality 最高），因为档位的问题不是"它属于谁"，而是"它有多重要"。
//
// 读失败一律当作"不属于任何功能体"：预览不该因为一条脏数据整页 500。
func (s *Service) primaryFAOf(ctx context.Context, resourceID uint64) *mechops.FunctionalAsset {
	ids, err := s.dep.FA.FAsOfResource(ctx, resourceID)
	if err != nil || len(ids) == 0 {
		return nil
	}
	var best *mechops.FunctionalAsset
	for _, id := range ids {
		fa, err := s.dep.FA.GetFA(ctx, id)
		if err != nil || fa == nil {
			continue
		}
		if best == nil || fa.CriticalityWeight > best.CriticalityWeight {
			best = fa
		}
	}
	return best
}

// ---------------------------------------------------------------------------
// 下发：把档位折算成每台设备的采集周期
//
// 机制完全复用既有的 Dispatch：这里只做两件事 —— 把命中档位写进 target 的
// spec_override_json（已有列，不新增表/列），然后调用 s.Dispatch 走原来的
// 编译-推送-标记链路。generation 仍由 Dispatch 计算（max+1），MarkDispatched
// 只 UPDATE 既有行，所以"重复下发不新增行"是既有行为，不是这里新造的。
// ---------------------------------------------------------------------------

// TierOverrideKey 是 spec_override_json 里承载档位的键。
//
// 放在 spec_override_json 而不是新列：这一列本来就是"这台设备的采集参数覆盖"，
// 而且它的内容会被 buildEdgeSpec 合并进发给 Edge 的 spec —— 但档位与周期是
// manager 侧的概念，不该出现在 Edge 的 spec 对象里，所以 buildEdgeSpec 只读
// 其中的 interval_seconds，不把 tier 透传下去（见该函数的注释）。
const (
	TierOverrideKey         = "tier"
	TierIntervalOverrideKey = "interval_seconds"
)

// ApplyEdgeTiers classifies every target of one edge and pushes them.
//
// 幂等：同一批数据重复调用只会把 spec_override_json 写成同样的值；generation
// 仍然 +1（这是既有语义：每次下发都是一次推送），但行数不变。
func (s *Service) ApplyEdgeTiers(ctx context.Context, edgeID uint64, generation int64) (*DispatchResult, error) {
	if edgeID == 0 {
		return nil, invalid("edge_id is required")
	}
	if s.dep.Collect == nil || s.dep.FA == nil || s.dep.Resources == nil {
		return nil, fmt.Errorf("%w: collection or functional assets are not wired", errs.ErrNotWiredYet)
	}
	targets, err := s.dep.Collect.TargetsByEdge(ctx, edgeID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	for _, t := range targets {
		if t.ResourceID == nil {
			continue
		}
		res, err := s.dep.Resources.GetResource(ctx, *t.ResourceID)
		if err != nil {
			continue
		}
		fa := s.primaryFAOf(ctx, res.ID)
		input := TierInput{Resource: res}
		var faID uint64
		if fa != nil {
			faID = fa.ID
			input.FaCriticality = fa.CriticalityWeight
			input.FaOverride = fa.CollectTierOverride
		}
		// 会话覆盖整条 Edge 时，没建模的设备同样适用（见预览侧的同一句注释）。
		input.T2SessionActive = s.t2ActiveForFA(edgeID, faID, now)
		decision := ClassifyTier(input)
		if err := s.dep.Collect.UpdateTargetTier(ctx, t.ID, decision.Tier, decision.IntervalSeconds); err != nil {
			return nil, err
		}
	}
	// 复用既有下发链路：它负责 generation 递增、spec 编译、凭据暂存与标记。
	return s.Dispatch(ctx, edgeID, generation)
}
