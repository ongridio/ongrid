package mechops

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 台账质量抽检（FR-107 / T-07 + T-08）
//
// 抽检的四个口径全部落在这里，不散落到 handler：
//
//  1. 分层：`类型 × 管理中心`。管理中心用 section_code 承载（点位树里
//     management_office 的 section_code 会被子站点与资源继承，FR-103「路段降为
//     属性」），所以一个 (resource_type, section_code) 就是一个抽样层。
//  2. 每层 30 条、单次 ≤300：层内取 min(30, 层大小)，全局按层键排序累计到 300。
//  3. 同 random_seed 复现同一批：每层独立 RNG，种子 = f(seed, 层键)。层内先按
//     resource_id 排序再洗牌，因此结果与输入顺序、map 遍历顺序都无关 —— 换台机器、
//     换一次查询顺序，同种子取到的还是同一批。
//  4. 未判定不入分母：准确率 = correct ÷ (correct + wrong)，pending 不参与。
// ---------------------------------------------------------------------------

// LedgerAccuracy is the computed accuracy of one check.
type LedgerAccuracy struct {
	Correct  int64   `json:"correct"`
	Wrong    int64   `json:"wrong"`
	Pending  int64   `json:"pending"`
	Decided  int64   `json:"decided"`
	Accuracy float64 `json:"accuracy"`
	// AccuracySet is false when nothing has been judged yet: the caller must
	// report "未判定" rather than 0%, because a 0% would be read as "all wrong".
	AccuracySet bool `json:"accuracy_set"`
}

// LedgerProvisionalJudgedRate 是"准确率只能算暂定"的判定率阈值（r44 / P1-05 / A10）。
//
// 判定率 = decided / total（0~1）。低于 80% 时准确率只是"已判定那部分"的结果，
// 前端要挂「暂定」徽标并说明"基于已判定 N 项 / 覆盖率 x%"。
//
// 阈值放 biz 而不是让前端自己写 0.8：一个数字两处写，改一处就漂（这就是
// `orderDedupeWindowStart` 那份注释在防的事）。
const LedgerProvisionalJudgedRate = 0.80

// LedgerCheckStats 是列表项里的判定率汇总（r44 / A10 / §2.1.4）。
//
// 与顶层的 `accuracy` 同名不同层，**故意如此**：顶层是**存储列**（旧字段，
// 草稿为 null），这里是**现算值**（由明细重算）。旧客户端继续读原来的数，
// 新前端读 `stats`。
type LedgerCheckStats struct {
	LedgerAccuracy
	// Total 是明细总数（correct + wrong + pending）。
	Total int64 `json:"total"`
	// JudgedRate = decided / total（0~1，total==0 时 0）。
	JudgedRate float64 `json:"judged_rate"`
	// Provisional = JudgedRate < LedgerProvisionalJudgedRate。
	Provisional bool `json:"provisional"`
}

// LedgerCheckListItem 是 GET /ledger-checks 的列表项：抽检单本身 + 同层 stats。
//
// 嵌入指针 → JSON 展平（id / check_code / period / state / accuracy 一个不少），
// 新增的只有 `stats` 这一个键。
type LedgerCheckListItem struct {
	*mechops.LedgerCheck
	Stats LedgerCheckStats `json:"stats"`
}

// LedgerDetail is GET /ledger-checks/{id}: the check, its items and the live
// accuracy (recomputed from the items, never read from the stored column).
type LedgerDetail struct {
	Check    *mechops.LedgerCheck       `json:"check"`
	Items    []*mechops.LedgerCheckItem `json:"items"`
	Accuracy LedgerAccuracy             `json:"accuracy"`
}

// CreateLedgerCheckInput is the body of POST /ledger-checks.
type CreateLedgerCheckInput struct {
	Period string `json:"period"`
	// RandomSeed 0 means "derive one from the period" — still reproducible,
	// because the derivation is a pure function of the period string.
	RandomSeed int64  `json:"random_seed"`
	CheckCode  string `json:"check_code"`
}

// ListLedgerChecks returns the check page.
//
// r44 / P1-05 / A10：每个列表项多一个同层的 `stats`（判定率 / 暂定），于是
// 抽检列表**一次请求给全**（前端 0 次详情请求）。
//
// 计数走可选的 LedgerItemStatsRepo 批量接口（1 次往返）；没有它则回落到逐条
// CountItemsByResult —— 与 CollectRepo.TargetsByResourceIDs 同款回落，老替身
// 不会因为"多了一个展示增强"而编译失败。
func (s *Service) ListLedgerChecks(ctx context.Context, sc Scope, p Page, period, state string) ([]*LedgerCheckListItem, int64, error) {
	if err := s.requireLedger(); err != nil {
		return nil, 0, err
	}
	p.Normalize()
	if state != "" && !mechops.IsValidLedgerCheckState(state) {
		return nil, 0, invalid("state must be one of draft / submitted")
	}
	domains, _ := domFilter(sc)
	checks, total, err := s.dep.Ledger.ListChecks(ctx, p, period, state, domains)
	if err != nil {
		return nil, 0, err
	}
	stats, err := s.ledgerStatsFor(ctx, checks)
	if err != nil {
		return nil, 0, err
	}
	items := make([]*LedgerCheckListItem, 0, len(checks))
	for _, c := range checks {
		if c == nil {
			continue
		}
		items = append(items, &LedgerCheckListItem{LedgerCheck: c, Stats: stats[c.ID]})
	}
	return items, total, nil
}

// ledgerStatsFor 批量算一批抽检单的判定率（checkID → stats）。
//
// 空输入直接返回空 map：不为了零行去发一次 `IN ()` 的查询。
func (s *Service) ledgerStatsFor(ctx context.Context, checks []*mechops.LedgerCheck) (map[uint64]LedgerCheckStats, error) {
	out := make(map[uint64]LedgerCheckStats, len(checks))
	if len(checks) == 0 {
		return out, nil
	}
	ids := make([]uint64, 0, len(checks))
	for _, c := range checks {
		if c != nil && c.ID != 0 {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	if batch, ok := s.dep.Ledger.(LedgerItemStatsRepo); ok {
		raw, err := batch.CountItemsByResultFor(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out[id] = ledgerStatsFromCounts(raw[id])
		}
		return out, nil
	}
	// 回落：逐条 CountItemsByResult（老替身 / 老实现）。结论与批量路径逐字相同。
	for _, id := range ids {
		counts, err := s.dep.Ledger.CountItemsByResult(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = ledgerStatsFromCounts(counts)
	}
	return out, nil
}

// ledgerStatsFromCounts 是"result → count"到判定率汇总的唯一换算。
//
// 准确率那一半与 ledgerAccuracy 同一个公式（同一份实现：ledgerAccuracy 也调它），
// 所以**列表与详情不会给出两个准确率** —— 那是 P1-05 报的原始缺陷。
func ledgerStatsFromCounts(counts map[string]int64) LedgerCheckStats {
	acc := LedgerAccuracy{
		Correct: counts[mechops.LedgerItemCorrect],
		Wrong:   counts[mechops.LedgerItemWrong],
		Pending: counts[mechops.LedgerItemPending],
	}
	acc.Decided = acc.Correct + acc.Wrong
	if acc.Decided > 0 {
		acc.AccuracySet = true
		acc.Accuracy = round2(float64(acc.Correct) / float64(acc.Decided) * 100)
	}
	total := acc.Correct + acc.Wrong + acc.Pending
	rate := 0.0
	if total > 0 {
		// 保留 4 位：0.018018… 显示成 0.018 就够了，而再多一位只会让 JSON
		// 里出现 18 位小数（前端还要自己 toFixed）。
		rate = math.Round(float64(acc.Decided)/float64(total)*10000) / 10000
	}
	return LedgerCheckStats{
		LedgerAccuracy: acc,
		Total:          total,
		JudgedRate:     rate,
		Provisional:    rate < LedgerProvisionalJudgedRate,
	}
}

// GetLedgerCheck returns one check with its items and live accuracy.
func (s *Service) GetLedgerCheck(ctx context.Context, sc Scope, id uint64) (*LedgerDetail, error) {
	if err := s.requireLedger(); err != nil {
		return nil, err
	}
	check, err := s.dep.Ledger.GetCheck(ctx, id)
	if err != nil {
		return nil, err
	}
	items, err := s.dep.Ledger.ListItems(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.requireCheckScope(ctx, sc, id); err != nil {
		return nil, err
	}
	acc, err := s.ledgerAccuracy(ctx, id)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []*mechops.LedgerCheckItem{}
	}
	s.enrichLedgerItems(ctx, items)
	return &LedgerDetail{Check: check, Items: items, Accuracy: acc}, nil
}

// enrichLedgerItems joins resource_code / name / site_code onto sample items
// (R-04). Auditors used to see only "资源 #128", which is not enough to know
// which asset on site they are looking at.
func (s *Service) enrichLedgerItems(ctx context.Context, items []*mechops.LedgerCheckItem) {
	if s.dep.Resources == nil || len(items) == 0 {
		return
	}
	const chunkSize = 150 // Page.Normalize caps PageSize at 200
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		ids := make([]uint64, 0, end-start)
		for _, it := range items[start:end] {
			if it != nil {
				ids = append(ids, it.ResourceID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		rows, _, err := s.dep.Resources.ListResources(ctx, ResourceQuery{IDs: ids, Page: Page{Page: 1, PageSize: len(ids)}})
		if err != nil {
			continue
		}
		byID := make(map[uint64]*mechops.Resource, len(rows))
		for _, r := range rows {
			if r != nil {
				byID[r.ID] = r
			}
		}
		for _, it := range items[start:end] {
			if it == nil {
				continue
			}
			if r := byID[it.ResourceID]; r != nil {
				it.ResourceCode = r.ResourceCode
				it.ResourceName = r.Name
				it.SiteCode = r.SiteCode
			}
		}
	}
}

// normalizeLedgerPeriod validates the quarter format (YYYY-Q1..Q4) and folds
// the historical YYYYQn spelling into it (R-09: one period format, no drift).
func normalizeLedgerPeriod(raw string) (string, error) {
	p := strings.ToUpper(strings.TrimSpace(raw))
	if p == "" {
		return "", nil
	}
	if len(p) == 6 && p[4] == 'Q' {
		p = p[:4] + "-" + p[4:]
	}
	if len(p) != 7 || p[4] != '-' || p[5] != 'Q' || p[6] < '1' || p[6] > '4' {
		return "", invalid("period must look like 2026-Q4 (YYYY-Q1..Q4)")
	}
	for i := 0; i < 4; i++ {
		if p[i] < '0' || p[i] > '9' {
			return "", invalid("period must look like 2026-Q4 (YYYY-Q1..Q4)")
		}
	}
	return p, nil
}

// DeleteLedgerCheck removes one draft check and its items (R-09 cleanup).
// Submitted checks are immutable and refused with 409.
func (s *Service) DeleteLedgerCheck(ctx context.Context, sc Scope, checkID uint64) error {
	if err := s.requireLedger(); err != nil {
		return err
	}
	check, err := s.dep.Ledger.GetCheck(ctx, checkID)
	if err != nil {
		return err
	}
	if err := s.requireCheckScope(ctx, sc, checkID); err != nil {
		return err
	}
	if check.State != mechops.LedgerCheckDraft {
		return conflict("ledger check %s is %s and cannot be deleted; only draft checks can be removed",
			check.CheckCode, check.State)
	}
	return s.dep.Ledger.DeleteCheck(ctx, checkID)
}

// CreateLedgerCheck draws one stratified sample and stores it as a draft.
func (s *Service) CreateLedgerCheck(ctx context.Context, sc Scope, in *CreateLedgerCheckInput) (*LedgerDetail, error) {
	if err := s.requireLedger(); err != nil {
		return nil, err
	}
	if in == nil {
		in = &CreateLedgerCheckInput{}
	}
	period := strings.TrimSpace(in.Period)
	if period == "" {
		period = defaultPeriod(time.Now())
	}
	normalized, err := normalizeLedgerPeriod(period)
	if err != nil {
		return nil, err
	}
	period = normalized
	seed := in.RandomSeed
	if seed == 0 {
		seed = seedFromString(period)
	}
	code := strings.TrimSpace(in.CheckCode)
	if code == "" {
		code = fmt.Sprintf("LC-%s-%d", period, seed%100000)
	}
	if existing, err := s.dep.Ledger.GetCheckByCode(ctx, code); err == nil && existing != nil {
		return nil, conflict("ledger check %q already exists", code)
	}
	domains, _ := domFilter(sc)
	candidates, err := s.dep.Ledger.SamplingCandidates(ctx, domains)
	if err != nil {
		return nil, err
	}
	picked := sampleStratified(candidates, seed)
	if len(picked) == 0 {
		return nil, invalid("no asset is eligible for sampling; check the lifecycle states and the caller's domains")
	}
	items := make([]*mechops.LedgerCheckItem, 0, len(picked))
	strata := map[string]int{}
	for _, p := range picked {
		key := stratumKey(p.candidate.ResourceType, p.candidate.SectionCode)
		strata[key]++
		items = append(items, &mechops.LedgerCheckItem{
			ResourceID: p.candidate.ResourceID,
			Stratum:    key,
			Result:     mechops.LedgerItemPending,
		})
	}
	check := &mechops.LedgerCheck{
		CheckCode:   code,
		Period:      period,
		RandomSeed:  seed,
		StratumJSON: marshalJSON(strata),
		State:       mechops.LedgerCheckDraft,
		CreatedBy:   sc.UserID,
	}
	if err := s.dep.Ledger.CreateCheck(ctx, check, items); err != nil {
		return nil, err
	}
	return s.GetLedgerCheck(ctx, sc, check.ID)
}

// pickedRow is one sampled asset plus the stratum it came from.
type pickedRow struct {
	candidate SamplingCandidate
}

// sampleStratified draws the sample: per-stratum seeded shuffle, 30 per
// stratum, 300 overall. Deterministic for a given (candidates, seed).
func sampleStratified(candidates []SamplingCandidate, seed int64) []pickedRow {
	groups := map[string][]SamplingCandidate{}
	for _, c := range candidates {
		key := stratumKey(c.ResourceType, c.SectionCode)
		groups[key] = append(groups[key], c)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]pickedRow, 0, mechops.LedgerMaxItems)
	for _, key := range keys {
		if len(out) >= mechops.LedgerMaxItems {
			break
		}
		group := groups[key]
		// Sort by resource id so the shuffle input does not depend on the
		// database's row order.
		sort.Slice(group, func(i, j int) bool { return group[i].ResourceID < group[j].ResourceID })
		rng := rand.New(rand.NewSource(seed ^ seedFromString(key)))
		rng.Shuffle(len(group), func(i, j int) { group[i], group[j] = group[j], group[i] })
		n := len(group)
		if n > mechops.LedgerStratumSize {
			n = mechops.LedgerStratumSize
		}
		for i := 0; i < n && len(out) < mechops.LedgerMaxItems; i++ {
			out = append(out, pickedRow{candidate: group[i]})
		}
	}
	return out
}

// defaultPeriod formats the current quarter as "YYYY-Qn". A Go time layout
// cannot express "Q1" (the "1" is the month token, which is how "2006-Q1"
// silently produced "2026-Q12"), so the quarter is computed by hand.
func defaultPeriod(now time.Time) string {
	return fmt.Sprintf("%d-Q%d", now.Year(), (int(now.Month())-1)/3+1)
}

// stratumKey is the sampling stratum: 类型 × 管理中心（section_code）.
func stratumKey(resourceType, sectionCode string) string {
	section := sectionCode
	if section == "" {
		section = "unknown"
	}
	return resourceType + "|" + section
}

// seedFromString derives a stable int64 from an arbitrary string.
func seedFromString(v string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(v))
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

// UpdateLedgerItemInput is the body of PATCH /ledger-checks/{id}/items/{itemId}.
//
// OrderID links an existing remediation order; CreateOrder asks the use case to
// open a new 整改工单 for this item and store its id. Both are optional.
type UpdateLedgerItemInput struct {
	Result           string  `json:"result"`
	ErrorType        string  `json:"error_type"`
	Note             string  `json:"note"`
	OrderID          *uint64 `json:"order_id,omitempty"`
	CreateOrder      bool    `json:"create_order,omitempty"`
	RemediationTitle string  `json:"remediation_title,omitempty"`
}

// UpdateLedgerItem judges one sampled asset (T-08: draft only).
func (s *Service) UpdateLedgerItem(ctx context.Context, sc Scope, checkID, itemID uint64, in *UpdateLedgerItemInput) (*mechops.LedgerCheckItem, error) {
	if err := s.requireLedger(); err != nil {
		return nil, err
	}
	check, err := s.dep.Ledger.GetCheck(ctx, checkID)
	if err != nil {
		return nil, err
	}
	// 提交后不可改（FR-107）：整单锁定，不只锁 accuracy。
	if check.State != mechops.LedgerCheckDraft {
		return nil, conflict("ledger check %s is %s and can no longer be modified", check.CheckCode, check.State)
	}
	item, err := s.dep.Ledger.GetItem(ctx, checkID, itemID)
	if err != nil {
		return nil, err
	}
	res, err := s.dep.Resources.GetResource(ctx, item.ResourceID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, res.Dom); err != nil {
		return nil, err
	}
	result := strings.ToLower(strings.TrimSpace(in.Result))
	if result == "" {
		result = item.Result
	}
	if !mechops.IsValidLedgerItemResult(result) {
		return nil, invalid("result must be one of %v",
			[]string{mechops.LedgerItemPending, mechops.LedgerItemCorrect, mechops.LedgerItemWrong})
	}
	errorType := strings.ToLower(strings.TrimSpace(in.ErrorType))
	switch {
	case result == mechops.LedgerItemWrong:
		// 判错必须归类：6 类之外不收，否则整改单无法聚合。
		if !mechops.IsValidLedgerErrorType(errorType) {
			return nil, invalid("error_type must be one of %v when the item is judged wrong",
				mechops.AllLedgerErrorTypes())
		}
	case errorType != "" && !mechops.IsValidLedgerErrorType(errorType):
		return nil, invalid("error_type must be one of %v", mechops.AllLedgerErrorTypes())
	case result != mechops.LedgerItemWrong && errorType != "":
		// 判对/未判定却带错误类，说明前端状态错乱，直接拒绝而不是静默清空。
		return nil, invalid("error_type is only allowed when result is %q", mechops.LedgerItemWrong)
	}
	item.Result = result
	item.ErrorType = errorType
	item.Note = strings.TrimSpace(in.Note)
	if in.OrderID != nil && *in.OrderID != 0 {
		if _, err := s.dep.Orders.GetOrder(ctx, *in.OrderID); err != nil {
			return nil, err
		}
		item.OrderID = in.OrderID
	}
	if in.CreateOrder {
		if result != mechops.LedgerItemWrong {
			return nil, invalid("a remediation order can only be opened for an item judged %q", mechops.LedgerItemWrong)
		}
		order, err := s.createRemediationOrder(ctx, sc, check, item, res, in.RemediationTitle)
		if err != nil {
			return nil, err
		}
		item.OrderID = &order.ID
	}
	if err := s.dep.Ledger.UpdateItem(ctx, item); err != nil {
		return nil, err
	}
	return item, nil
}

// SubmitLedgerCheck locks the check (T-08).
//
// The lock is a single UPDATE guarded by state='draft', so two concurrent
// submits cannot both succeed; the loser gets 409.
func (s *Service) SubmitLedgerCheck(ctx context.Context, sc Scope, checkID uint64) (*LedgerDetail, error) {
	if err := s.requireLedger(); err != nil {
		return nil, err
	}
	check, err := s.dep.Ledger.GetCheck(ctx, checkID)
	if err != nil {
		return nil, err
	}
	items, err := s.dep.Ledger.ListItems(ctx, checkID)
	if err != nil {
		return nil, err
	}
	if err := s.requireCheckScope(ctx, sc, checkID); err != nil {
		return nil, err
	}
	if check.State != mechops.LedgerCheckDraft {
		return nil, conflict("ledger check %s is already submitted", check.CheckCode)
	}
	// 存在未关闭整改单时不得提交（FR-107）：整改没关就关账，等于把已知错误
	// 计进准确率。
	open, err := s.openRemediationOrders(ctx, items)
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		return nil, conflict(
			"%d remediation order(s) are still open (%s); close them before submitting",
			len(open), strings.Join(open, ", "))
	}
	acc, err := s.ledgerAccuracy(ctx, checkID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	check.State = mechops.LedgerCheckSubmitted
	check.SubmittedAt = &now
	if acc.AccuracySet {
		check.Accuracy = &acc.Accuracy
	}
	if err := s.dep.Ledger.SubmitCheck(ctx, check); err != nil {
		return nil, err
	}
	return s.GetLedgerCheck(ctx, sc, checkID)
}

// openRemediationOrders returns the order numbers of still-open remediation
// orders attached to one check's items.
func (s *Service) openRemediationOrders(ctx context.Context, items []*mechops.LedgerCheckItem) ([]string, error) {
	if s.dep.Orders == nil {
		return nil, nil
	}
	out := []string{}
	for _, item := range items {
		if item.OrderID == nil {
			continue
		}
		order, err := s.dep.Orders.GetOrder(ctx, *item.OrderID)
		if err != nil {
			return nil, err
		}
		if !isClosedOrderStatus(order.Status) {
			out = append(out, order.OrderNo)
		}
	}
	return out, nil
}

// isClosedOrderStatus reports whether an order no longer blocks the submit.
// cancelled counts as closed: the整改 was withdrawn, which is a decision.
func isClosedOrderStatus(status string) bool {
	return status == mechops.OrderClosed || status == mechops.OrderCancelled
}

// createRemediationOrder opens the 整改工单 for one wrong item.
//
// It deliberately does NOT go through Service.CreateOrder: that path is the
// alert-driven one and requires an incident (FR-401 "工单从告警来"). A ledger
// remediation has no alert by nature, so it is a second, minimal creation path:
// one repo write plus its created event. T-29/T-32 should unify the two when
// the order module grows a proper "source" dimension.
func (s *Service) createRemediationOrder(ctx context.Context, sc Scope, check *mechops.LedgerCheck, item *mechops.LedgerCheckItem, res *mechops.Resource, title string) (*mechops.WorkOrder, error) {
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: work orders are not wired", errs.ErrNotWiredYet)
	}
	if title == "" {
		title = fmt.Sprintf("台账整改：%s（%s）", res.ResourceCode, item.ErrorType)
	}
	order := &mechops.WorkOrder{
		OrderNo:           fmt.Sprintf("RL%s-%d", time.Now().Format("20060102150405"), item.ID),
		Title:             title,
		PrimaryResourceID: res.ID,
		ResourceIDsJSON:   marshalJSON([]uint64{res.ID}),
		LevelCode:         mechops.LevelP3,
		Status:            mechops.OrderPending,
		Dom:               res.Dom,
		SectionCode:       res.SectionCode,
		SiteCode:          res.SiteCode,
		ImpactScopeJSON:   "{}",
		AttachmentsJSON:   "[]",
		PropsJSON:         marshalJSON(map[string]any{"source": "ledger_check", "check_code": check.CheckCode}),
		ReviewJSON:        "{}",
	}
	// SLA 冻结（T-30）。台账整改单**不写** fault_started_at（没有"故障发了多久"
	// 这个概念），所以这是 no-op、sla_* 留 NULL → unknown/source_missing。
	// 与另外三条建单路径保持同一个形状：一个函数、一个 early-return。
	s.stampSLAOnCreate(ctx, order)
	ev := &mechops.WorkOrderEvent{
		EventType:   mechops.WOEventCreated,
		ToStatus:    mechops.OrderPending,
		ActorID:     &sc.UserID,
		ActorName:   sc.UserName,
		Source:      mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(map[string]any{"ledger_check_id": check.ID, "ledger_item_id": item.ID}),
		Note:        "台账抽检整改单",
	}
	if err := s.dep.Orders.CreateOrder(ctx, order, ev); err != nil {
		return nil, err
	}
	return order, nil
}

// ledgerAccuracy computes 正确 ÷ 已判定 from the stored items.
//
// r44：换算搬到 ledgerStatsFromCounts（列表项也要同一份），这里只留"取数 +
// 转一次"。**不是**新写一遍公式 —— 列表与详情的准确率必须是同一个数。
func (s *Service) ledgerAccuracy(ctx context.Context, checkID uint64) (LedgerAccuracy, error) {
	counts, err := s.dep.Ledger.CountItemsByResult(ctx, checkID)
	if err != nil {
		return LedgerAccuracy{}, err
	}
	return ledgerStatsFromCounts(counts).LedgerAccuracy, nil
}

// requireCheckScope rejects a cross-domain read of one check: at least one
// sampled asset must be inside the caller's domains, otherwise the check leaks
// the existence of foreign assets (and its accuracy) to another section.
//
// One aggregate query instead of a per-item lookup: a check can hold 300 items
// and this guard runs on every read.
func (s *Service) requireCheckScope(ctx context.Context, sc Scope, checkID uint64) error {
	domains, filtered := domFilter(sc)
	if !filtered {
		return nil
	}
	n, err := s.dep.Ledger.CountItemsInDomains(ctx, checkID, domains)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmtErrorf(errs.ErrForbidden, "mechops.forbidden")
	}
	return nil
}

// round2 rounds to two decimals (percentage points) the same way the
// availability query does.
func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
