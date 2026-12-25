package mechops

// T-18 正式版：症状行的身份、时机与文案（**纯函数，零依赖**）。
//
// 症状仍然是 alert_incidents 的**一行**（ADR §1.3），不是第 28 张表：
//
//	scope       = "mechops"          ← 与设备级 mechops 告警同域（否则报表看不见它）
//	scope_type  = "fa"               ← 症状行的唯一标记（SymptomScopeTypeFA）
//	rule        = "mechops_symptom"  ← **必须以 mechops_ 开头**（见下）
//	fa_id       = 组内 fa_id（非 NULL）
//	fault_family= 组内故障族（非空）
//	parent_id   = NULL               ← 症状是父，不是证据
//
// ⚠️ 三条读路径依赖 `rule` 的 `mechops_` 前缀（GetIncident 的前缀校验、
// ListUnprojectedIncidents 的增量投影、ListUnackedIncidents 的 LIKE 预筛）。
// 绕开前缀会让症状详情 403、永远不被投影（`/alerts` 的 INNER JOIN 让它彻底
// 不可见）。代价是**四条 mechops 读路径必须显式排除 scope_type='fa'**：
//
//	store.ActiveIncidentsByPrefix  ← 最严重：不清掉会让"每次重启静默关掉全场症状"
//	store.ListUnackedIncidents     ← 症状会被自动升级，且 escalateIncident 整列覆写 labels
//	store.noiseRows                ← 红黑榜第一名会变成一条不存在的规则
//	store.ScanShadow               ← 分子分母同时 +1，收敛比自己判自己不达标
//
// **共享知识**：任何新增的、以 `scope='mechops'` 为前提的统计类 SQL，默认都要加
// `COALESCE(scope_type,'') <> 'fa'`，除非它明确要统计症状（如标注率报表）。

import (
	"strconv"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

const (
	// SymptomRuleKey 是症状行的 rule 取值。
	//
	// **必须以 `mechops_` 开头** —— 文件头注释列了三条依赖它的读路径。改这个
	// 字符串之前，先把那四处排除过滤读一遍：它们是这个前缀的代价。
	SymptomRuleKey = "mechops_symptom"
	// SymptomRuleName 是症状行的展示名（/alerts 列表与通知文案会展示；空串会让
	// 列表多出一列空白）。
	SymptomRuleName = "功能体症状"
	// SymptomScopeTypeFA 是症状行的 scope_type 取值。它同时是全部读侧隔离的
	// 判据，所以只允许出现在这里。
	SymptomScopeTypeFA = "fa"

	// SymptomAggregateTick 是 Pass A/B/C 的驱动周期（30s）。
	//
	// 比 evaluator 的 10s 慢三倍是刻意的：症状是聚合结果，晚 30s 看到不影响
	// 处置（子告警已经各自通知过），但把三倍的空查询省下来。比影子 worker 的
	// 1 小时快得多：它是状态收敛，不是报表。
	SymptomAggregateTick = 30 * time.Second
	// SymptomEvidenceLimit 是 Pass A 单拍读取的未绑定证据上限（取 limit+1 行
	// 识别截断）。2000 条证据 ≈ 3~7 个满组，一拍处理完；超出的部分下一拍继续。
	SymptomEvidenceLimit = 2000
	// SymptomReconcileLimit 是 Pass B / Pass C 单拍各自处理的上限。
	SymptomReconcileLimit = 500
	// symptomPreviewResources 是 summary 里列出的设备个数上限。
	symptomPreviewResources = 3
)

// symptomPriorityClass 是 MechopsSymptomCreatedTotal 的 label 闭集（2 个值）。
const (
	symptomPriorityP1    = "p1"
	symptomPriorityOther = "other"
)

// symptomSkipReason 是 MechopsSymptomSkippedTotal 的 label 闭集（2 个值）。
const (
	// symptomSkipNoAnchor：整组证据都定位不到 resource_id → 不建症状。
	// 不猜、也不退回 FA 级：症状必须有一个能投影的锚点，否则它在 `/alerts`
	// 的 INNER JOIN 里完全不可见（fail-closed），"建了等于没建"。
	symptomSkipNoAnchor = "no_anchor"
	// symptomSkipTruncated：单拍证据扫描被截断，当拍只处理前 N 条。
	symptomSkipTruncated = "truncated"
)

// faultFamilyLabels 是故障族的中文名（症状 title/summary 用）。
//
// 与 fault_family.go 的 6 个封闭取值一一对应；新增族必须同时在这里登记，
// symptom_keys_test.go 会断言"每个合法族都有中文名"（漏登记会让症状标题
// 出现英文原值，运维看不懂）。
var faultFamilyLabels = map[string]string{
	FaultFamilyUnreachable:   "失联",
	FaultFamilyServiceDown:   "服务不可用",
	FaultFamilyPerformance:   "性能劣化",
	FaultFamilyAlarmInput:    "报警输入",
	FaultFamilyCollectHealth: "采集异常",
	FaultFamilyOther:         "其他故障",
}

// FaultFamilyLabel 返回故障族的中文名。未登记 → 原值（不吞掉信息，宁可显示
// 英文也不显示"未知"，否则排障时看不出到底是哪个族）。
func FaultFamilyLabel(family string) string {
	if label, ok := faultFamilyLabels[family]; ok {
		return label
	}
	return family
}

// SymptomDedupeKey 是症状行的全局唯一身份。
//
// 格式：`mechops:symptom:fa<faID>:<faultFamily>`
//
//   - 与设备告警 key（`mechops:<ruleKey>:<resourceID>`）**结构上不可交**：
//     设备 key 的第二段永远以 `mechops_` 开头（如 mechops_server_unreachable），
//     症状 key 的第二段恒为 `symptom`。
//   - **不含时间桶**，这是本设计最容易走错的一步：
//     key 含桶（`…:fa12:unreachable:1765500000`）会让"同一故障持续 1 小时"
//     产生 6 条症状行（每窗一条），运维看到的行数不降反升；而"6→1"只在单窗口
//     内成立。key 不含桶则一个 (FA, 族) 至多一条症状行，持续故障 = 同一行
//     last_fired_at 前推、event_count 累加，恢复后 reopen 复用同一行。
//     窗口因此从"身份问题"降级成"时机问题"。
//   - 长度：`mechops:symptom:fa18446744073709551615:collect_health` = 53 字符，
//     远低于 alertDedupeKeyLimit=191，不会触发 normalizeAlertDedupeKey 的
//     sha256 兜底（兜底会把 key 变成不可读的哈希，排障时认不出来）。
//   - `dedupe_key` 是**单列唯一索引**（与 fa_id/fault_family 同一轮 DDL 之前
//     就有的形态），所以"一个 (FA, 族) 至多一条症状行"是数据库层保证，不是
//     应用层的君子协定；并发插入撞键走 uniqueViolation → 重读 → UPDATE。
func SymptomDedupeKey(faID uint64, faultFamily string) string {
	return "mechops:symptom:fa" + uitoa(faID) + ":" + faultFamily
}

// SymptomBucket 把时间落到 600s 对齐翻滚窗的起点，并按 loc 打标签。
//
// **刻意委托 shadowBucket**（symptom_uc.go）而不是重写一遍纪元整除：降级版那
// 份实现带着时区基准的裁决注释（R-13：first_fired_at 存的是进程本地时区，不是
// UTC），两份实现迟早会漂移，而漂移的后果是"影子口径算 6 组、正式口径算 5 组"
// 这种没人能解释的差异。
func SymptomBucket(t time.Time, loc *time.Location) time.Time {
	return shadowBucket(t, loc)
}

// SymptomReady 判定一组证据是否已经可以建/更新症状行。
//
//	ready = hasP1 || now >= bucketOf(earliestFirstFiredAt) + 600s
//
// **"P1 不延迟" = 建行时机不等待窗口关闭；≠ 不参与合并。** 若 P1 不参与合并，
// 一次 P1 故障（6 台设备都 P1）会裂成 6 条症状 —— 验收 ①"6 条聚成 1 条"直接挂。
// P1 的紧迫性是"尽快让人看见症状"，不是"一条设备一条症状"。
//
// 参数 bucketStart 是组内**最早证据**的桶起点（由 SymptomBucket 算好）；now
// 与它必须同基准（默认都是进程本地时区）。
func SymptomReady(hasP1 bool, bucketStart, now time.Time) bool {
	if hasP1 {
		return true
	}
	return !now.Before(bucketStart.Add(SymptomWindowSeconds * time.Second))
}

// SymptomStrongerLevel 返回两个级别里更严重的那个（未知级别不参与比较）。
//
// 症状的级别**只升不降**：子告警后续被 escalation 升到 P1，下一拍症状跟着升；
// 反过来永不发生 —— 与 escalation.go 的 "escalation must not lower the level"
// 是同一条口径（症状的级别是派生量，不该因为某个子告警恢复就掉下来）。
//
// 导出给 store 用：UpsertSymptoms 在事务里重读过既有行之后，必须**自己**再比较
// 一次（biz 手里的既有行可能已经过期 —— 两个实例同时聚合同一组时）。
func SymptomStrongerLevel(a, b string) string {
	if levelRank(b) > levelRank(a) {
		return b
	}
	if levelRank(a) > 0 {
		return a
	}
	return b
}

// SymptomPickAnchor 选症状的锚点资源：组内 first_fired_at 最早、同刻 id 最小的
// **有 resource_id 的**证据行的 resource_id；全组都定位不到 → 0（调用方据此
// 不建症状，计入 symptom_skipped_no_anchor）。
//
// 为什么是"最早证据行"而不是 S1 §4.2 的"首个 required 成员"（Q-3 的裁定）：
//
//  1. **可解析**：它是真实在响的资源，必然已有 mechops_alert_scope 与
//     mechops_resources 行 → 投影一次成功。required 成员可能是一台已删除/已
//     退役的资源，GetResource 失败 → 症状永远投影不上 → `/alerts` 的 INNER
//     JOIN 让它完全不可见（fail-closed），症状"建了等于没建"。
//  2. **域过滤一致**：锚点设备的 dom/section 就是这批告警的域，运营在自己的域
//     里能看到自己的症状。required 成员可能在别的路段（跨路段成员目前不禁止）。
//  3. **零额外查询**：证据行是 Pass A 已经读到的数据；required 成员要额外打
//     ListMembersByFAIDs。
//
// 代价：同一 FA 的不同故障族锚点可能不同（各自最早坏的那台）—— 这正是想要的
// 效果："代表设备"是"最先坏的那台"。
func SymptomPickAnchor(rows []EvidenceRow) uint64 {
	var bestID uint64
	var bestAt time.Time
	var anchor uint64
	for _, row := range rows {
		if row.ResourceID == 0 {
			continue
		}
		if anchor != 0 {
			// 已选出一个锚点：只有更早（或同刻但 id 更小）才替换。
			if row.FirstFiredAt.After(bestAt) {
				continue
			}
			if row.FirstFiredAt.Equal(bestAt) && row.IncidentID >= bestID {
				continue
			}
		}
		anchor = row.ResourceID
		bestAt = row.FirstFiredAt
		bestID = row.IncidentID
	}
	return anchor
}

// SymptomLabels 构造症状行的 labels_json。
//
// 前三个键**必须**与设备告警同形（hitLabels）：incidentResourceID /
// currentLevel / 投影 / 静默匹配全部只读这三个键，少一个症状就打不开、
// 也永远不被投影。
//
// 后三个键是症状的自我描述，**个数有界**（不含成员 id 列表 —— 成员关系靠
// parent_id 表达；把成员 id 写进 label 会随故障时长无界增长，而 label 是
// TEXT 列，每次反序列化都要全读）。
//
// 用 map[string]string + json.Marshal 而不是手拼字符串：encoding/json 保证
// map 键按字典序输出，所以同一组输入永远产出同一串字节 —— title/summary/
// labels 的确定性是"未变化则不写"的前提（R-10）。
func SymptomLabels(anchorResourceID uint64, level string, faID uint64, faultFamily string, evidenceCount int) string {
	return marshalJSON(map[string]string{
		"resource_id":            strconv.FormatUint(anchorResourceID, 10),
		"mechops_priority":       level,
		"mechops_level":          level,
		"symptom_fa_id":          strconv.FormatUint(faID, 10),
		"symptom_fault_family":   faultFamily,
		"symptom_evidence_count": strconv.Itoa(evidenceCount),
	})
}

// SymptomTitle 是症状行的确定性标题：`<fa_code> · <族中文>（N 台设备）`。
//
// N 是"累计绑定的证据条数"（与 event_count 同口径），不是"当前活跃数"。
// faCode 为空时退回 `fa#<id>`：不给空串（空 title 会让列表出现一列空白，
// 也让"未变化则不写"的判定失去意义）。
func SymptomTitle(faID uint64, faCode, faultFamily string, evidenceCount int) string {
	if faCode == "" {
		faCode = "fa#" + uitoa(faID)
	}
	return faCode + " · " + FaultFamilyLabel(faultFamily) + "（" + strconv.Itoa(evidenceCount) + " 台设备）"
}

// SymptomLevelOf 解析一行告警的级别：先看投影表（权威），再用 labels_json 的
// mechops_level 兜底（未被投影到的行），都解析不出 → ("", false)。
//
// **未知不判 P1**（不猜）：把未知道成 P1 会让 p1_groups 虚高，把未知道成非 P1
// 会让"P1 不延迟"的验收看起来更好。
//
// 导出而不是包内私有：store 侧算正式收敛比的 P1 症状数时要用同一套口径
// （ScanSymptomConvergence 的聚合在 store 里做，见 symptom_convergence.go）。
func SymptomLevelOf(levelCode, labelsJSON string) (string, bool) {
	if mechops.IsValidLevelCode(levelCode) {
		return levelCode, true
	}
	if raw, ok := LabelsFromJSON(labelsJSON)["mechops_level"]; ok && mechops.IsValidLevelCode(raw) {
		return raw, true
	}
	return "", false
}

// SymptomResourceIDOf 解析一行告警的 resource_id：优先取投影表的
// primary_resource_id，为 0 时用 labels_json 的 resource_id 兜底。
//
// 兜底不是可有可无：投影是 2s 拍、聚合是 30s 拍，正常情况下 scope 行已经在了；
// 但一次投影积压就会让整组证据的锚点变成 0，症状当拍不建（跳过）。有兜底之后，
// "证据行自己是完整可解析的"这件事不依赖投影进度。
func SymptomResourceIDOf(scopeResourceID uint64, labelsJSON string) uint64 {
	if scopeResourceID != 0 {
		return scopeResourceID
	}
	raw, ok := LabelsFromJSON(labelsJSON)["resource_id"]
	if !ok || raw == "" {
		return 0
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
