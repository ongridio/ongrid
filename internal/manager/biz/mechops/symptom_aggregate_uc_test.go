package mechops

// T-18 正式版：Pass A（症状聚合）与 B/C 的 biz 侧用例。
//
// 用 fake SymptomRepo 只量 biz 的判定逻辑（P1 立即 / 等桶 / 锚点 / 级别只升不降 /
// 开关），真正"落没落库"由 store 侧的三层贯通用例（symptom_formal_e2e_test.go）
// 与 symptom_write_test.go 负责 —— 两层分开测的理由：fake 永远证明不了 SQL 写对。

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// aggregateRepo 是 Pass A 的 fake。
//
// upsertSymptoms 的语义照抄真 store 的公开契约（建/更新、绑定、level 只升不降），
// 因为 biz 依赖它：如果 fake 不实现"绑定后证据不再出现"，下一个用例会看到已经被
// 认领的证据又被聚合一次 —— 那种假红最难解释。
type aggregateRepo struct {
	SymptomRepo
	evidence  []EvidenceRow
	symptoms  map[string]SymptomRow
	upserts   []SymptomUpsert
	listErr   error
	upsertErr error
	listCalls int

	reconcile      SymptomReconcile
	reconcileErr   error
	reconcileCalls int

	openCount     int
	openCalls     int
	nextSymptomID uint64
}

func newAggregateRepo(evidence ...EvidenceRow) *aggregateRepo {
	return &aggregateRepo{
		evidence: evidence, symptoms: map[string]SymptomRow{},
		nextSymptomID: 1000, openCount: 0,
	}
}

func (f *aggregateRepo) ListUnboundEvidence(_ context.Context, limit int) ([]EvidenceRow, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := f.evidence
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return append([]EvidenceRow(nil), out...), nil
}

func (f *aggregateRepo) ListSymptomsByKeys(_ context.Context, keys []string) (map[string]SymptomRow, error) {
	out := map[string]SymptomRow{}
	for _, key := range keys {
		if row, ok := f.symptoms[key]; ok {
			out[key] = row
		}
	}
	return out, nil
}

func (f *aggregateRepo) UpsertSymptoms(_ context.Context, batch []SymptomUpsert) ([]SymptomWrite, error) {
	if f.upsertErr != nil {
		return nil, f.upsertErr
	}
	f.upserts = append(f.upserts, batch...)
	out := make([]SymptomWrite, 0, len(batch))
	claimed := map[uint64]struct{}{}
	for _, b := range batch {
		cur, existed := f.symptoms[b.DedupeKey]
		if !existed {
			f.nextSymptomID++
			cur = SymptomRow{
				ID: f.nextSymptomID, DedupeKey: b.DedupeKey, Status: "open",
				LevelCode: b.LevelCode, EventCount: b.EventCount,
				FirstFiredAt: b.FirstFiredAt, LastFiredAt: b.LastFiredAt,
				FaID: b.FaID, FaultFamily: b.FaultFamily, LabelsJSON: b.LabelsJSON,
			}
		} else {
			level := SymptomStrongerLevel(cur.LevelCode, b.LevelCode)
			cur.LevelCode = level
			cur.EventCount += b.EventCount
			cur.LabelsJSON = SymptomLabels(b.AnchorResourceID, level, b.FaID, b.FaultFamily, int(cur.EventCount))
			cur.LastFiredAt = b.LastFiredAt
		}
		f.symptoms[b.DedupeKey] = cur
		for _, id := range b.EvidenceIDs {
			claimed[id] = struct{}{}
		}
		out = append(out, SymptomWrite{ID: cur.ID, Created: !existed, Bound: len(b.EvidenceIDs)})
	}
	// 已认领的证据不再出现在下一拍的输入里（真 store 靠 parent_id 做到）。
	rest := make([]EvidenceRow, 0, len(f.evidence))
	for _, row := range f.evidence {
		if _, ok := claimed[row.IncidentID]; ok {
			continue
		}
		rest = append(rest, row)
	}
	f.evidence = rest
	return out, nil
}

func (f *aggregateRepo) ReconcileSymptoms(_ context.Context, _ int) (SymptomReconcile, error) {
	f.reconcileCalls++
	if f.reconcileErr != nil {
		return SymptomReconcile{}, f.reconcileErr
	}
	return f.reconcile, nil
}

func (f *aggregateRepo) CountOpenSymptoms(_ context.Context) (int, error) {
	f.openCalls++
	return f.openCount, nil
}

// newAggregateService 造一个开了开关的服务（默认关，用例显式打开）。
func newAggregateService(repo SymptomRepo, write bool, log *slog.Logger) *Service {
	return New(Options{
		Config:   Config{SymptomWrite: write},
		Symptoms: repo,
		Log:      log,
	})
}

// evRow 造一条证据行。faID/family 是分组键；level 走投影表那条路径。
func evRow(id, faID, resource uint64, family, level string, at time.Time) EvidenceRow {
	return EvidenceRow{
		IncidentID: id, ResourceID: resource, FaID: faID, FaultFamily: family,
		LevelCode: level, FirstFiredAt: at, LastFiredAt: at,
		ResourceCode: "DEV-" + uitoa(id), FaCode: "FA-" + uitoa(faID),
	}
}

var aggregateBase = time.Date(2026, 12, 12, 8, 3, 0, 0, time.UTC)

// TestAggregateSymptomsSixToOne 是验收 ① 的核心断言：同 FA 同族的 6 条设备告警
// → **1 条**症状行，6 个证据 id 全部绑定。
func TestAggregateSymptomsSixToOne(t *testing.T) {
	rows := make([]EvidenceRow, 0, 6)
	for i := uint64(1); i <= 6; i++ {
		// 全 P1：本拍立刻建行（否则要等桶关闭，用例还得推进时钟）。
		rows = append(rows, evRow(i, 12, 3100+i, FaultFamilyUnreachable, mechops.LevelP1,
			aggregateBase.Add(time.Duration(i)*time.Second)))
	}
	repo := newAggregateRepo(rows...)
	svc := newAggregateService(repo, true, nil)

	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Groups != 1 || res.Created != 1 {
		t.Fatalf("groups=%d created=%d, want 1/1（6 条同 FA 同族必须聚成 1 条）", res.Groups, res.Created)
	}
	if len(repo.upserts) != 1 {
		t.Fatalf("upsert 批 = %d 条, want 1", len(repo.upserts))
	}
	up := repo.upserts[0]
	if got := len(up.EvidenceIDs); got != 6 {
		t.Fatalf("EvidenceIDs = %d 条, want 6", got)
	}
	if up.DedupeKey != SymptomDedupeKey(12, FaultFamilyUnreachable) {
		t.Fatalf("dedupe_key = %q", up.DedupeKey)
	}
	if up.AnchorResourceID != 3101 {
		t.Fatalf("锚点 = %d, want 3101（最早证据行的 resource）", up.AnchorResourceID)
	}
	if res.Bound != 6 {
		t.Fatalf("bound = %d, want 6", res.Bound)
	}
	if !strings.Contains(up.Title, "6 台设备") {
		t.Fatalf("title = %q，应带证据条数", up.Title)
	}
	// first_fired_at 必须**拷贝**证据行的最早值（不重新 time.Now()），否则症状与
	// 证据会分属两个桶。
	if !up.FirstFiredAt.Equal(aggregateBase.Add(time.Second)) {
		t.Fatalf("first_fired_at = %s, want %s", up.FirstFiredAt, aggregateBase.Add(time.Second))
	}
}

// TestAggregateSymptomsDoesNotMergeAcrossFA 是验收 ②：跨 FA 不合并。
func TestAggregateSymptomsDoesNotMergeAcrossFA(t *testing.T) {
	repo := newAggregateRepo(
		evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
		evRow(2, 12, 3102, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
		evRow(3, 13, 3201, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
	)
	svc := newAggregateService(repo, true, nil)
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Created != 2 {
		t.Fatalf("created = %d, want 2（不同 FA 必须各一条症状）", res.Created)
	}
	keys := map[string]bool{}
	for _, up := range repo.upserts {
		keys[up.DedupeKey] = true
	}
	if !keys[SymptomDedupeKey(12, FaultFamilyUnreachable)] || !keys[SymptomDedupeKey(13, FaultFamilyUnreachable)] {
		t.Fatalf("症状 key 集合 = %v，缺 FA12 或 FA13", keys)
	}
}

// TestAggregateSymptomsP1IsImmediateButOthersWait 是验收 ③/④/⑤ 的对照：
// 同一个"桶还没关"的时刻，含 P1 的组当拍就建，不含 P1 的组继续等。
func TestAggregateSymptomsP1IsImmediateButOthersWait(t *testing.T) {
	// 两条 P1（FA12）+ 两条 P3（FA13），都落在同一个未关闭的桶里。
	rows := []EvidenceRow{
		evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
		evRow(2, 12, 3102, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase.Add(time.Second)),
		evRow(3, 13, 3201, FaultFamilyPerformance, mechops.LevelP3, aggregateBase),
		evRow(4, 13, 3202, FaultFamilyPerformance, mechops.LevelP3, aggregateBase.Add(time.Second)),
	}
	repo := newAggregateRepo(rows...)
	svc := newAggregateService(repo, true, nil)

	// 桶起点 = 08:02:00（08:03 落在 [08:02, 08:12)），现在 08:03:30 → 桶未关。
	now := aggregateBase.Add(30 * time.Second)
	res, err := svc.AggregateSymptomsOnce(context.Background(), now)
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Groups != 2 {
		t.Fatalf("groups = %d, want 2", res.Groups)
	}
	if res.Created != 1 {
		t.Fatalf("created = %d, want 1（只有含 P1 的组当拍建行）", res.Created)
	}
	if res.Deferred != 1 {
		t.Fatalf("deferred = %d, want 1（非 P1 组必须等桶关闭）", res.Deferred)
	}
	if got := repo.upserts[0].DedupeKey; got != SymptomDedupeKey(12, FaultFamilyUnreachable) {
		t.Fatalf("当拍建行的是 %q，want FA12 的 P1 组", got)
	}

	// 桶关闭之后（08:12:00）：非 P1 组也能建。
	res, err = svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(9*time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce(桶关): %v", err)
	}
	if res.Created != 1 || res.Deferred != 0 {
		t.Fatalf("桶关闭后 created=%d deferred=%d, want 1/0", res.Created, res.Deferred)
	}
	if got := repo.upserts[1].DedupeKey; got != SymptomDedupeKey(13, FaultFamilyPerformance) {
		t.Fatalf("桶关闭后建行的是 %q，want FA13 的 P3 组", got)
	}
}

// TestAggregateSymptomsUpdatesExistingRow 是"同一 (FA, 族) 至多一条症状"：
// 第二批证据进来是 UPDATE，不是新建第二条。
func TestAggregateSymptomsUpdatesExistingRow(t *testing.T) {
	repo := newAggregateRepo(
		evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP2, aggregateBase),
	)
	svc := newAggregateService(repo, true, nil)
	if _, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(10*time.Minute)); err != nil {
		t.Fatalf("第一拍: %v", err)
	}
	// 第二拍：同一组又来两条证据。
	repo.evidence = []EvidenceRow{
		evRow(2, 12, 3102, FaultFamilyUnreachable, mechops.LevelP2, aggregateBase.Add(11*time.Minute)),
		evRow(3, 12, 3103, FaultFamilyUnreachable, mechops.LevelP2, aggregateBase.Add(12*time.Minute)),
	}
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("第二拍: %v", err)
	}
	if res.Created != 0 || res.Updated != 1 {
		t.Fatalf("第二拍 created=%d updated=%d, want 0/1（同一 key 只能更新）", res.Created, res.Updated)
	}
	if len(repo.symptoms) != 1 {
		t.Fatalf("症状行数 = %d, want 1（不得因跨窗产生第二条）", len(repo.symptoms))
	}
	row := repo.symptoms[SymptomDedupeKey(12, FaultFamilyUnreachable)]
	if row.EventCount != 3 {
		t.Fatalf("event_count = %d, want 3（累计绑定的证据条数）", row.EventCount)
	}
}

// TestAggregateSymptomsLevelOnlyRises：子告警级别被 escalation 升到 P1 之后，
// 症状跟着升；反过来（P1 症状遇到一条 P3 证据）不许降。
func TestAggregateSymptomsLevelOnlyRises(t *testing.T) {
	key := SymptomDedupeKey(12, FaultFamilyUnreachable)
	repo := newAggregateRepo(
		evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
	)
	svc := newAggregateService(repo, true, nil)
	if _, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute)); err != nil {
		t.Fatalf("第一拍: %v", err)
	}
	if got := repo.symptoms[key].LevelCode; got != mechops.LevelP1 {
		t.Fatalf("level = %q, want P1", got)
	}
	// 第二拍来一条 P3 的证据：症状必须保持 P1。
	// 注意这一拍的桶还没关（08:05 的证据落在 [08:00,08:10)），所以要把 now 推到
	// 桶关闭之后 —— 症状**已存在**不影响 ready 判定：ready 只看这一组证据的级别
	// 与桶（否则"P1 组立刻建行"会退化成"P1 组每拍都写一次"）。
	repo.evidence = []EvidenceRow{
		evRow(2, 12, 3102, FaultFamilyUnreachable, mechops.LevelP3, aggregateBase.Add(2*time.Minute)),
	}
	if _, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(15*time.Minute)); err != nil {
		t.Fatalf("第二拍: %v", err)
	}
	if got := repo.symptoms[key].LevelCode; got != mechops.LevelP1 {
		t.Fatalf("level 被降到 %q，want P1（只升不降）", got)
	}
	// severity 必须跟着最终级别走（前端颜色/排序靠它）。
	if got := repo.upserts[1].Severity; got != mechops.SeverityForLevel(mechops.LevelP1) {
		t.Fatalf("severity = %q, want %q", got, mechops.SeverityForLevel(mechops.LevelP1))
	}
	// labels 里的 mechops_level 也必须是 P1（投影与 escalation 只读它）。
	labels := map[string]string{}
	if err := json.Unmarshal([]byte(repo.upserts[1].LabelsJSON), &labels); err != nil {
		t.Fatalf("labels json: %v", err)
	}
	if labels["mechops_level"] != mechops.LevelP1 {
		t.Fatalf("labels.mechops_level = %q, want P1", labels["mechops_level"])
	}
}

// TestAggregateSymptomsSkipsGroupWithoutAnchor：整组定位不到 resource_id 就不建症状
// （不猜、也不退回 FA 级 —— 没有锚点的症状在 /alerts 的 INNER JOIN 里不可见）。
func TestAggregateSymptomsSkipsGroupWithoutAnchor(t *testing.T) {
	repo := newAggregateRepo(
		evRow(1, 12, 0, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
		evRow(2, 12, 0, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
	)
	svc := newAggregateService(repo, true, nil)
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if len(repo.upserts) != 0 {
		t.Fatalf("upsert = %d 条, want 0", len(repo.upserts))
	}
	if res.SkippedNoAnchor != 1 {
		t.Fatalf("SkippedNoAnchor = %d, want 1", res.SkippedNoAnchor)
	}
	if res.Created != 0 {
		t.Fatalf("created = %d, want 0", res.Created)
	}
}

// TestAggregateSymptomsFallsBackToLabels：投影积压（scope 行还没写）时，锚点与级别
// 都要能从 labels_json 兜底解析出来，否则一次投影抖动就会让整组不建症状。
func TestAggregateSymptomsFallsBackToLabels(t *testing.T) {
	row := evRow(1, 12, 0, FaultFamilyUnreachable, "", aggregateBase)
	row.LabelsJSON = `{"resource_id":"3101","mechops_level":"P1"}`
	repo := newAggregateRepo(row)
	svc := newAggregateService(repo, true, nil)
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	if res.Created != 1 {
		t.Fatalf("created = %d, want 1（labels 必须能兜底出级别与锚点）", res.Created)
	}
	if got := repo.upserts[0].AnchorResourceID; got != 3101 {
		t.Fatalf("锚点 = %d, want 3101（来自 labels_json.resource_id）", got)
	}
	if got := repo.upserts[0].LevelCode; got != mechops.LevelP1 {
		t.Fatalf("level = %q, want P1（来自 labels_json.mechops_level）", got)
	}
}

// TestAggregateSymptomsSwitchOffIssuesNoQuery 是发布顺序第 3 步的断言：
// 开关关掉时 Pass A **一条查询都不发**（新代码完全惰性）。
func TestAggregateSymptomsSwitchOffIssuesNoQuery(t *testing.T) {
	repo := newAggregateRepo(evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase))
	svc := newAggregateService(repo, false, nil)
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(time.Minute))
	if err != nil {
		t.Fatalf("关开关时不该报错: %v", err)
	}
	if repo.listCalls != 0 {
		t.Fatalf("ListUnboundEvidence 被调用 %d 次，want 0（开关关掉时不发查询）", repo.listCalls)
	}
	if res.Created != 0 || len(repo.upserts) != 0 {
		t.Fatalf("关开关时仍写了 %d 条", len(repo.upserts))
	}
}

// TestReconcileSymptomsRunsEvenWhenWriteSwitchIsOff：开关**只 gate Pass A**。
// 停掉 B/C 之后残留的 open 症状永远不收敛 —— 那会让"回滚"制造一批挂死的行。
func TestReconcileSymptomsRunsEvenWhenWriteSwitchIsOff(t *testing.T) {
	repo := newAggregateRepo()
	repo.reconcile = SymptomReconcile{Resolved: 2, Reopened: 1}
	svc := newAggregateService(repo, false, nil)
	res, err := svc.ReconcileSymptomsOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileSymptomsOnce: %v", err)
	}
	if repo.reconcileCalls != 1 {
		t.Fatalf("ReconcileSymptoms 调用 %d 次，want 1（开关不该停 B/C）", repo.reconcileCalls)
	}
	if res.Resolved != 2 || res.Reopened != 1 {
		t.Fatalf("resolved=%d reopened=%d, want 2/1", res.Resolved, res.Reopened)
	}
}

// TestAggregateSymptomsEmptyInput：没有待聚合的证据是正常状态，不是错误。
func TestAggregateSymptomsEmptyInput(t *testing.T) {
	repo := newAggregateRepo()
	svc := newAggregateService(repo, true, nil)
	res, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase)
	if err != nil {
		t.Fatalf("空输入不该报错: %v", err)
	}
	if res.Groups != 0 || res.Created != 0 {
		t.Fatalf("空输入 groups=%d created=%d, want 0/0", res.Groups, res.Created)
	}
	// gauge 仍要刷新（否则"症状全恢复"之后读数会一直停在旧值）。
	if repo.openCalls != 1 {
		t.Fatalf("CountOpenSymptoms 调用 %d 次, want 1", repo.openCalls)
	}
}

// TestAggregateSymptomsLogsDelaySeconds 是验收 ③ 的可观测性断言：
// 每条 upsert 必须打一条带 delay_seconds / has_p1 的结构化日志 —— 那两个数字
// 就是"P1 不延迟"在生产上的唯一证据。
func TestAggregateSymptomsLogsDelaySeconds(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	repo := newAggregateRepo(
		evRow(1, 12, 3101, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase),
		evRow(2, 12, 3102, FaultFamilyUnreachable, mechops.LevelP1, aggregateBase.Add(time.Second)),
	)
	svc := newAggregateService(repo, true, logger)
	if _, err := svc.AggregateSymptomsOnce(context.Background(), aggregateBase.Add(20*time.Second)); err != nil {
		t.Fatalf("AggregateSymptomsOnce: %v", err)
	}
	out := buf.String()
	for _, field := range []string{"delay_seconds", "has_p1", "symptom_id", "evidence"} {
		if !strings.Contains(out, field) {
			t.Fatalf("日志缺字段 %q：\n%s", field, out)
		}
	}
	// P1 组的 delay_seconds 必须 < 30s（本拍 20s 后落库）。
	if !strings.Contains(out, "delay_seconds=20") {
		t.Fatalf("delay_seconds 不是实测差值：\n%s", out)
	}
}

// TestGroupEvidenceDropsRowsWithoutGroupKeys：fa_id 或 fault_family 为空的行不参与
// 分组（正式版比降级版更保守：降级版让它们逐条成组，正式版直接不聚合）。
func TestGroupEvidenceDropsRowsWithoutGroupKeys(t *testing.T) {
	groups := groupEvidence([]EvidenceRow{
		evRow(1, 0, 3101, FaultFamilyUnreachable, mechops.LevelP2, aggregateBase),
		evRow(2, 12, 3101, "", mechops.LevelP2, aggregateBase),
		evRow(3, 12, 3101, FaultFamilyUnreachable, mechops.LevelP2, aggregateBase),
	})
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1（缺分组键的行必须被丢掉）", len(groups))
	}
	if len(groups[0].rows) != 1 || groups[0].rows[0].IncidentID != 3 {
		t.Fatalf("组内证据 = %+v, want 只有 incident 3", groups[0].rows)
	}
}
