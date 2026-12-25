package mechops

// T-18 正式版：症状聚合（Pass A 绑定）与状态收敛（B/C 的 biz 侧）。
//
// 一句话：把"同一功能体 (fa_id) + 同一种故障 (fault_family)"的一批设备级证据
// 聚成**一条**症状行，并把证据行的 parent_id 指过去。
//
// 三个 pass 全部由独立 worker（RunSymptomLoop，30s）驱动，evaluator 不参与：
//
//	A 绑定（本文件 AggregateSymptomsOnce）
//	    输入：未绑定证据（parent_id IS NULL 且 status<>'resolved' 且
//	          fa_id/fault_family 都有值）
//	    判定：ready = hasP1 || 桶已关（SymptomReady）
//	    写入：upsert 症状行 + 绑定 parent_id
//	B 空症状收敛（store.ReconcileSymptoms）  无活跃子行 → resolved
//	C 证据增量重开（store.ReconcileSymptoms）有新证据晚于 resolved_at → open
//
// ★ **Pass A 永不写 status**。用户 ack / silence 过的症状不能被聚合打回 open；
// reopen 只发生在 Pass C，且判据是"新证据的 first_fired_at 晚于 resolved_at"
// （所以人工 resolve 也不会被旧证据打回来）。
//
// ★ **窗口只决定"何时首次建行"，不决定身份**。dedupe_key 不含时间桶
// （SymptomDedupeKey），所以跨窗口、跨重启、跨 reopen 都是同一行 —— 这是
// "6 条聚成 1 条"能在**持续故障**下也成立的唯一原因（含桶的 key 会让 1 小时的
// 故障产生 6 条症状，行数不降反升）。

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// AggregateResult 是 Pass A 一轮的结果。计数都是**实际发生的事**（来自
// RowsAffected），不是"打算做的事"。
type AggregateResult struct {
	// EvidenceScanned 是本拍读到的未绑定证据条数。
	EvidenceScanned int
	// Truncated 表示这一批被读满（SymptomEvidenceLimit），剩下的下一拍继续。
	Truncated bool
	// Groups 是本拍形成的 (fa_id, fault_family) 组数。
	Groups int
	// Ready 是本拍已经可以建/更新症状的组数（P1 或桶已关）。
	Ready int
	// Deferred 是"桶还没关且不含 P1"而被推迟的组数。这是 P1 不延迟的对照组。
	Deferred int
	// Created / Updated 是新建 / 更新的症状行数。
	Created int
	Updated int
	// Bound 是本拍实际绑定的证据条数（含已归属而被跳过的重复绑定计数差异）。
	Bound int
	// SkippedNoAnchor 是整组定位不到 resource_id 而**不建**症状的组数。
	SkippedNoAnchor int
}

// symptomGroup 是一个 (fa_id, fault_family) 组（**不含时间桶** —— 见文件头）。
type symptomGroup struct {
	faID     uint64
	family   string
	faCode   string
	rows     []EvidenceRow
	earliest time.Time
	bucket   time.Time
	hasP1    bool
	level    string
}

// key 是这一组的症状 dedupe_key。
func (g *symptomGroup) key() string { return SymptomDedupeKey(g.faID, g.family) }

// groupEvidence 把证据行按 (fa_id, fault_family) 分组。
//
// **复用降级版的分类口径**（不另写一套）：
//   - fa_id 或 fault_family 为空的行**根本不进来** —— ListUnboundEvidence 已经在
//     SQL 里过滤掉了（正式版比降级版更保守：降级版让它们"逐条成组"，正式版
//     直接不聚合，保持设备级行）；
//   - 分组键不含时间桶：桶只用于 ready 判定（取组内最早证据的桶）。
//
// 同时把两件事做掉（都是"只在 biz 层能做的事"）：
//  1. level 兜底解析（投影表没 level_code 时读 labels_json）；
//  2. resource_id 兜底解析（投影积压时 scope 行的 primary_resource_id 为 0，
//     用 labels_json 的 resource_id）—— 不兜底的话整组锚点会变成 0、当拍不建症状。
//
// 返回值按 (fa_id, family) 升序，让"哪一拍建了哪些症状"可复现。
func groupEvidence(rows []EvidenceRow) []*symptomGroup {
	index := make(map[string]*symptomGroup, len(rows))
	groups := make([]*symptomGroup, 0, len(rows))
	for _, row := range rows {
		if row.FaID == 0 || row.FaultFamily == "" {
			// SQL 已过滤，这里是第二道：宁可少聚合，也不要造一条没有立足点的症状。
			continue
		}
		level, known := SymptomLevelOf(row.LevelCode, row.LabelsJSON)
		row.ResourceID = SymptomResourceIDOf(row.ResourceID, row.LabelsJSON)
		key := rawSymptomKey(row.FaID, row.FaultFamily)
		cur, ok := index[key]
		if !ok {
			cur = &symptomGroup{faID: row.FaID, family: row.FaultFamily, earliest: row.FirstFiredAt}
			index[key] = cur
			groups = append(groups, cur)
		}
		cur.rows = append(cur.rows, row)
		if cur.faCode == "" && row.FaCode != "" {
			cur.faCode = row.FaCode
		}
		if row.FirstFiredAt.Before(cur.earliest) || cur.earliest.IsZero() {
			cur.earliest = row.FirstFiredAt
		}
		if known && level == "P1" {
			cur.hasP1 = true
		}
		if known {
			cur.level = SymptomStrongerLevel(cur.level, level)
		}
	}
	for _, g := range groups {
		// 桶起点用**组内最早证据**的时间，且按本地基准打标签（与 first_fired_at
		// 的写入基准一致；纪元整除本身与时区无关）。
		g.bucket = SymptomBucket(g.earliest, g.earliest.Location())
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].faID != groups[j].faID {
			return groups[i].faID < groups[j].faID
		}
		return groups[i].family < groups[j].family
	})
	return groups
}

// rawSymptomKey 是分组用的天然键（与 SymptomDedupeKey 同构但**不**是它的替代：
// dedupe_key 是对外身份，这里只是 map 键）。用 \x00 分隔避免 family 里出现 ":"
// 时两个不同的 (fa, family) 折叠成同一个键。
func rawSymptomKey(faID uint64, family string) string {
	return uitoa(faID) + "\x00" + family
}

// AggregateSymptomsOnce 是 Pass A：建/更新症状行并绑定证据。
//
// now 由调用方给（测试用固定时刻驱动，不必等真时钟）。它与证据行的
// first_fired_at 必须同基准（默认都是进程本地时区）。
//
// 开关：`Config.SymptomWrite=false` 时**直接返回空结果、一条查询都不发**。
// 这是发布顺序第 3 步的"新代码完全惰性"。
func (s *Service) AggregateSymptomsOnce(ctx context.Context, now time.Time) (AggregateResult, error) {
	var out AggregateResult
	if !s.cfg.SymptomWrite {
		return out, nil
	}
	if err := s.requireSymptomWrite(); err != nil {
		return out, err
	}
	rows, err := s.dep.Symptoms.ListUnboundEvidence(ctx, SymptomEvidenceLimit)
	if err != nil {
		return out, err
	}
	out.EvidenceScanned = len(rows)
	// 读满即视为被截断：剩下的证据下一拍继续（30s 之后又是一批）。
	out.Truncated = len(rows) >= SymptomEvidenceLimit
	if out.Truncated {
		IncSymptomSkipped(symptomSkipTruncated)
	}
	if len(rows) == 0 {
		s.refreshSymptomOpenGauge(ctx)
		return out, nil
	}

	groups := groupEvidence(rows)
	out.Groups = len(groups)

	// ---- 1. 先筛出本拍要写的组（ready），并批量读既有症状行 ----
	ready := make([]*symptomGroup, 0, len(groups))
	keys := make([]string, 0, len(groups))
	for _, g := range groups {
		if !SymptomReady(g.hasP1, g.bucket, now) {
			out.Deferred++
			continue
		}
		out.Ready++
		ready = append(ready, g)
		keys = append(keys, g.key())
	}
	if len(ready) == 0 {
		s.refreshSymptomOpenGauge(ctx)
		return out, nil
	}
	existing, err := s.dep.Symptoms.ListSymptomsByKeys(ctx, keys)
	if err != nil {
		return out, err
	}

	// ---- 2. 组装 upsert 批 ----
	batch := make([]SymptomUpsert, 0, len(ready))
	meta := make([]symptomWriteMeta, 0, len(ready))
	for _, g := range ready {
		anchor := SymptomPickAnchor(g.rows)
		if anchor == 0 {
			// 整组定位不到锚点 → 不建症状，计入 no_anchor。
			// 不猜、也不退回 FA 级：没有锚点的症状在 /alerts 的 INNER JOIN 里
			// 完全不可见（fail-closed），"建了等于没建"。
			out.SkippedNoAnchor++
			IncSymptomSkipped(symptomSkipNoAnchor)
			s.log.Debug("mechops: symptom skipped, no anchor resource",
				"fa_id", g.faID, "fault_family", g.family, "evidence", len(g.rows))
			continue
		}
		ids := make([]uint64, 0, len(g.rows))
		var lastFired time.Time
		for _, row := range g.rows {
			ids = append(ids, row.IncidentID)
			if row.LastFiredAt.After(lastFired) {
				lastFired = row.LastFiredAt
			}
		}
		cur := existing[g.key()]
		level := SymptomStrongerLevel(cur.LevelCode, g.level)
		total := int(cur.EventCount) + len(ids)
		if total < 1 {
			total = 1
		}
		batch = append(batch, SymptomUpsert{
			DedupeKey:        g.key(),
			FaID:             g.faID,
			FaultFamily:      g.family,
			LevelCode:        level,
			Severity:         severityOfLevel(level),
			AnchorResourceID: anchor,
			Title:            SymptomTitle(g.faID, g.faCode, g.family, total),
			Summary:          symptomSummary(g, anchor, total),
			LabelsJSON:       SymptomLabels(anchor, level, g.faID, g.family, total),
			// first_fired_at 直接**拷贝证据行的值**，不重新 time.Now()：
			// 否则症状与证据会分属两个桶，报表切窗时会漏掉一端。
			FirstFiredAt: g.earliest,
			LastFiredAt:  lastFired,
			EventCount:   uint64(len(ids)),
			EvidenceIDs:  ids,
		})
		meta = append(meta, symptomWriteMeta{group: g, existed: cur.ID != 0, delay: now.Sub(g.earliest)})
	}
	if len(batch) == 0 {
		s.refreshSymptomOpenGauge(ctx)
		return out, nil
	}

	// ---- 3. 写（一个事务：症状行 + parent_id 绑定 + 唯一键冲突重试都在 store 里）----
	writes, err := s.dep.Symptoms.UpsertSymptoms(ctx, batch)
	if err != nil {
		return out, err
	}
	for _, w := range writes {
		out.Bound += w.Bound
		if w.Created {
			out.Created++
			continue
		}
		out.Updated++
	}
	// 日志与计数按批次的顺序对齐（store 保证返回顺序与入参一致）。
	for i, w := range writes {
		if i >= len(meta) {
			break
		}
		m := meta[i]
		if w.Created {
			// 只有**新建**才进这个 counter：它的分母是验收 ③"P1 组 T+0 建行"
			// 的样本，把 UPDATE 也算进来会让 p1 占比虚高。
			if m.group.hasP1 {
				IncSymptomCreated(symptomPriorityP1)
			} else {
				IncSymptomCreated(symptomPriorityOther)
			}
		}
		// delay_seconds 是验收 ③ 的证据：P1 组应在 < 30s，非 P1 组应在
		// (0, 630s]。它同时是"窗口到底延迟了多久"的唯一实测数字（不用直方图：
		// 本包现有指标全是无 label/counter/gauge 风格，加 histogram 属新引入
		// 指标类型，收益不抵一致性代价）。
		s.log.Info("mechops: symptom upserted",
			"symptom_id", w.ID, "fa_id", m.group.faID, "family", m.group.family,
			"evidence", len(m.group.rows), "bound", w.Bound,
			"has_p1", m.group.hasP1, "created", w.Created,
			"delay_seconds", int(m.delay.Seconds()))
	}
	s.refreshSymptomOpenGauge(ctx)
	return out, nil
}

// symptomWriteMeta 是批次里一组的下标元数据（只为日志与计数）。
type symptomWriteMeta struct {
	group   *symptomGroup
	existed bool
	delay   time.Duration
}

// ReconcileSymptomsOnce 是 Pass B + Pass C。
//
// **不受 Config.SymptomWrite 影响**（设计 §12-9）：开关只 gate Pass A。停掉 B/C
// 之后残留的 open 症状永远不收敛 —— 那会让"回滚"这件事本身制造一批挂死的行。
func (s *Service) ReconcileSymptomsOnce(ctx context.Context) (SymptomReconcile, error) {
	if err := s.requireSymptomWrite(); err != nil {
		return SymptomReconcile{}, err
	}
	res, err := s.dep.Symptoms.ReconcileSymptoms(ctx, SymptomReconcileLimit)
	if err != nil {
		return SymptomReconcile{}, err
	}
	if res.Resolved > 0 || res.Reopened > 0 {
		s.log.Info("mechops: symptoms reconciled",
			"resolved", res.Resolved, "reopened", res.Reopened, "truncated", res.Truncated)
	}
	return res, nil
}

// refreshSymptomOpenGauge 刷新"当前未恢复的症状数"这个 gauge。
//
// 失败只打 Debug：gauge 是观测手段，不许因为它读失败就让一拍的聚合报错（那会
// 让一次 COUNT 的超时变成"症状不建了"）。
func (s *Service) refreshSymptomOpenGauge(ctx context.Context) {
	if s.dep.Symptoms == nil {
		return
	}
	n, err := s.dep.Symptoms.CountOpenSymptoms(ctx)
	if err != nil {
		s.log.Debug("mechops: symptom open count failed", "err", err)
		return
	}
	SetSymptomOpenCount(n)
}

// severityOfLevel 是 model/mechops 的映射，包一层只是为了在这份文件里读得顺。
func severityOfLevel(level string) string {
	return mechops.SeverityForLevel(level)
}

// symptomSummary 是症状的确定性摘要：
//
//	"功能体 <fa_code> 出现 <族中文> 类故障，涉及 N 台设备：<前 3 个 device_code>…"
//
// 确定性要求（R-10）：设备按 (first_fired_at, incident_id) 升序（就是 g.rows 的
// 顺序，来自 SQL 的 ORDER BY），所以同一组证据永远产出同一串文本 —— 否则
// "未变化则不写"失效，6 条长挂告警会让症状每拍写一次。
//
// 设备用 resource_code（台账编码）；没有编码时退回 `#<resource_id>`，不写空串
// （空串会让摘要出现 "：、、…" 这种看起来像 bug 的形状）。
func symptomSummary(g *symptomGroup, anchor uint64, evidenceCount int) string {
	codes := make([]string, 0, symptomPreviewResources)
	seen := make(map[string]struct{}, len(g.rows))
	for _, row := range g.rows {
		code := row.ResourceCode
		if code == "" {
			code = "#" + uitoa(row.ResourceID)
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		if len(codes) >= symptomPreviewResources {
			break
		}
		codes = append(codes, code)
	}
	faCode := g.faCode
	if faCode == "" {
		faCode = "fa#" + uitoa(g.faID)
	}
	var b strings.Builder
	b.WriteString("功能体 ")
	b.WriteString(faCode)
	b.WriteString(" 出现 ")
	b.WriteString(FaultFamilyLabel(g.family))
	b.WriteString(" 类故障，涉及 ")
	b.WriteString(uitoa(uint64(evidenceCount)))
	b.WriteString(" 台设备：")
	b.WriteString(strings.Join(codes, "、"))
	if len(seen) > len(codes) {
		b.WriteString("…")
	}
	_ = anchor // 锚点已写进 labels，摘要里不再重复（摘要的读者关心"哪批设备"）
	return b.String()
}
