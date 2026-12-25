package mechops

// ---------------------------------------------------------------------------
// r44 增量（设备台账优化）· biz 层验收（T01~T04）
//
// 四组：
//
//	A. T01 健康条聚合（A1）：端口未装配 → 501；装了就收到**只有作用域**的查询。
//	B. T02 FA 成员生命周期（A4/A5）+ 退役设备禁止入成员 + 一次性修复（A6）。
//	C. T03 同设备同来源类型 409（A7/A8）+ force 出口 + 老门禁不回归。
//	D. T04 可用率窗口裁剪（A9）+ 抽检列表判定率（A10）。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// A. T01 健康条聚合
// ---------------------------------------------------------------------------

// r44OpsResourceRepo 在既有 fakeResourceRepo 上多实现一个**可选能力**接口。
func r44OpsResourceRepo() (*r44OpsRepo, *fakeResourceRepo) {
	base := newFakeResourceRepo()
	return &r44OpsRepo{fakeResourceRepo: base}, base
}

type r44OpsRepo struct {
	*fakeResourceRepo
	calls []ResourceQuery
}

func (r *r44OpsRepo) ResourceOpsSummary(_ context.Context, q ResourceQuery) (*ResourceOpsSummary, error) {
	r.calls = append(r.calls, q)
	return &ResourceOpsSummary{Total: 161, Retired: 5, Collecting: 13,
		CollectFailed: 21, CollectUnbound: 122, CollectBound: 34, NotInFA: 68,
		HasOpenOrder: 8, HasOpenAlert: 21}, nil
}

// TestResourceOpsSummaryNotWired：端口未装配 → 501（errs.ErrNotWiredYet），
// **不是**一份全 0 的健康条。
func TestResourceOpsSummaryNotWired(t *testing.T) {
	svc := New(Options{Resources: newFakeResourceRepo()})
	out, err := svc.ResourceOpsSummary(context.Background(), superScope())
	if out != nil {
		t.Fatalf("未装配却返回了 %+v，want nil", out)
	}
	if !errors.Is(err, errs.ErrNotWiredYet) {
		t.Fatalf("err = %v, want errs.ErrNotWiredYet（501 mechops.not_wired）", err)
	}
}

// TestResourceOpsSummaryScopeOnly：装配了就走通，且传给仓储的是**只有作用域**
// 的查询（Domains / FieldUserID / FieldDoms，纵向筛选一个都不带）。
func TestResourceOpsSummaryScopeOnly(t *testing.T) {
	repo, _ := r44OpsResourceRepo()
	svc := New(Options{Resources: repo})
	out, err := svc.ResourceOpsSummary(context.Background(), superScope())
	if err != nil {
		t.Fatalf("ResourceOpsSummary: %v", err)
	}
	if out.Total != 161 || out.CollectUnbound != 122 || out.Retired != 5 {
		t.Fatalf("聚合值 = %+v，want total=161 / unbound=122 / retired=5", out)
	}
	if len(repo.calls) != 1 {
		t.Fatalf("聚合被调 %d 次，want 1（一次请求替代原来 3 个 page_size=1）", len(repo.calls))
	}
	q := repo.calls[0]
	if q.CollectState != "" || q.ResourceType != "" || q.Keyword != "" || q.InFA != nil {
		t.Fatalf("聚合收到了纵向筛选（%+v）：健康条回答的是「我这个域里一共多少台」，"+
			"带了类型/点位筛选会让 13+21+122+5=161 当场失效", q)
	}

	// F：行级谓词必须带上（与列表同一批行）。
	repoF, _ := r44OpsResourceRepo()
	svcF := New(Options{Resources: repoF})
	if _, err := svcF.ResourceOpsSummary(context.Background(), fieldScope(fieldUserID)); err != nil {
		t.Fatalf("F 的聚合：%v", err)
	}
	if got := repoF.calls[0].FieldUserID; got != FieldUserID(fieldScope(fieldUserID)) {
		t.Fatalf("F 的聚合查询 FieldUserID = %q，want %q（行级隔离必须下推）",
			got, FieldUserID(fieldScope(fieldUserID)))
	}
}

// ---------------------------------------------------------------------------
// B. T02 FA 成员生命周期 / 退役守卫 / 一次性修复
// ---------------------------------------------------------------------------

// r44FaRepo 是 purge 用例的 FA 仓储替身：记录删除与状态回写次数。
type r44FaRepo struct {
	FaRepo
	fas         map[uint64]*mechops.FunctionalAsset
	members     []*mechops.FaMember
	deletes     int
	transitions int
	lastQuery   FaQuery
}

func newR44FaRepo(fas ...*mechops.FunctionalAsset) *r44FaRepo {
	out := &r44FaRepo{fas: map[uint64]*mechops.FunctionalAsset{}}
	for _, fa := range fas {
		out.fas[fa.ID] = fa
	}
	return out
}

func (f *r44FaRepo) GetFA(_ context.Context, id uint64) (*mechops.FunctionalAsset, error) {
	if fa, ok := f.fas[id]; ok {
		return fa, nil
	}
	return nil, errs.ErrNotFound
}

func (f *r44FaRepo) ListFAs(_ context.Context, q FaQuery) ([]*mechops.FunctionalAsset, int64, error) {
	f.lastQuery = q
	all := make([]*mechops.FunctionalAsset, 0, len(f.fas))
	for _, fa := range f.fas {
		all = append(all, fa)
	}
	// 按 id 排序（map 迭代无序，断言要可复现）。
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ID < all[j-1].ID; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	// 遵守分页：purge 靠"返回数 < PageSize"判断扫完，忽略分页会让它原地打转
	// 直到 maxPages 上限（真实的翻页缺陷会因此变成"什么都没删"）。
	size := q.PageSize
	if size <= 0 {
		size = 20
	}
	start := q.Offset()
	if start > len(all) {
		return []*mechops.FunctionalAsset{}, int64(len(all)), nil
	}
	end := start + size
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], int64(len(all)), nil
}

func (f *r44FaRepo) CountChildFAs(_ context.Context, id uint64) (int64, error) {
	var n int64
	for _, fa := range f.fas {
		if fa.ParentFaID != nil && *fa.ParentFaID == id {
			n++
		}
	}
	return n, nil
}

func (f *r44FaRepo) ListMembers(_ context.Context, faID uint64) ([]*mechops.FaMember, error) {
	out := []*mechops.FaMember{}
	for _, m := range f.members {
		if m.FaID == faID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *r44FaRepo) CountMembers(_ context.Context, faID uint64) (int64, error) {
	var n int64
	for _, m := range f.members {
		if m.FaID == faID {
			n++
		}
	}
	return n, nil
}

func (f *r44FaRepo) DeleteMember(_ context.Context, faID, resourceID uint64) error {
	for i, m := range f.members {
		if m.FaID == faID && m.ResourceID == resourceID {
			f.members = append(f.members[:i], f.members[i+1:]...)
			f.deletes++
			return nil
		}
	}
	return errs.ErrNotFound
}

func (f *r44FaRepo) GetMember(_ context.Context, faID, resourceID uint64) (*mechops.FaMember, error) {
	for _, m := range f.members {
		if m.FaID == faID && m.ResourceID == resourceID {
			return m, nil
		}
	}
	return nil, errs.ErrNotFound
}

func (f *r44FaRepo) ApplyFAStateTransition(_ context.Context, faID uint64, tr FAStateTransition) error {
	f.transitions++
	if fa := f.fas[faID]; fa != nil {
		fa.State = tr.State
		fa.StateReason = tr.StateReason
	}
	return nil
}

// r44Feed 把"当前成员"翻译成状态推导的实时输入：全部 required + normal。
type r44Feed struct {
	FAStateFeed
	fa *r44FaRepo
	at time.Time
}

func (f *r44Feed) LoadLiveState(_ context.Context, faID uint64) (*FALiveState, error) {
	live := &FALiveState{}
	for _, m := range f.fa.members {
		if m.FaID != faID {
			continue
		}
		live.Members = append(live.Members, FAMemberSnapshot{
			ResourceID: m.ResourceID, Role: m.MemberRole, State: mechops.FaStateNormal,
			ObservedAt: f.at,
		})
	}
	return live, nil
}

// r44PurgeFixture 造一台挂 6 个成员（1 台已退役）的功能体，state=down。
//
//	FA 7（min_required=2）· 6 个成员 · 其中 ACC-A-FAN-03 已退役
//	→ 6-1=5 ≥ 2 → will_detach=true → 状态从 down 重算成 normal
func r44PurgeFixture(t *testing.T, memberCount int, minRequired int) (*Service, *r44FaRepo, *fakeResourceRepo, *mechops.FunctionalAsset, *mechops.Resource) {
	t.Helper()
	res := newFakeResourceRepo()
	fa := &mechops.FunctionalAsset{
		ID: 7, FaCode: "ACC-A-FA-VENT2", FaType: "tunnel_fan", Pattern: mechops.FaPatternChannel,
		Dom: "dom-a", MinRequired: minRequired, Enabled: true,
		State: mechops.FaStateDown, StateReason: "required_unavailable",
		RedundancyRulesJSON: "{}",
	}
	faRepo := newR44FaRepo(fa)

	retired := res.add(&mechops.Resource{
		ResourceCode: "ACC-A-FAN-03", Name: "验收射流风机03",
		ResourceType: "fan", Dom: "dom-a", SectionCode: "SEC-1", SiteCode: "SITE-1",
	}, mechops.LifecycleRetired)
	faRepo.members = append(faRepo.members, &mechops.FaMember{
		ID: 31, FaID: fa.ID, ResourceID: retired.ID, MemberRole: mechops.FaMemberRequired, Weight: 1,
	})
	for i := 1; i < memberCount; i++ {
		live := res.add(&mechops.Resource{
			ResourceCode: "ACC-A-FAN-L" + itoa(i), Name: "在役射流风机",
			ResourceType: "fan", Dom: "dom-a", SectionCode: "SEC-1", SiteCode: "SITE-1",
		}, mechops.LifecycleInService)
		faRepo.members = append(faRepo.members, &mechops.FaMember{
			ID: uint64(31 + i), FaID: fa.ID, ResourceID: live.ID,
			MemberRole: mechops.FaMemberRequired, Weight: 1,
		})
	}
	svc := New(Options{
		Resources: res, FA: faRepo,
		FAState: &r44Feed{fa: faRepo, at: time.Now()},
	})
	return svc, faRepo, res, fa, retired
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}

// TestFAMembersCarryLifecycleState：FA 详情与成员列表都带 lifecycle_state /
// resource_code / resource_name（A4/A5 同一个投影）。
func TestFAMembersCarryLifecycleState(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	retired := res.add(&mechops.Resource{
		ResourceCode: "ACC-A-FAN-03", Name: "验收射流风机03", ResourceType: "fan", Dom: "dom-a",
	}, mechops.LifecycleRetired)
	live := res.add(&mechops.Resource{
		ResourceCode: "ACC-A-FAN-01", Name: "验收射流风机01", ResourceType: "fan", Dom: "dom-a",
	}, mechops.LifecycleInService)

	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{FaCode: "FA-LC", FaType: "tunnel_fan", Pattern: mechops.FaPatternChannel,
		Dom: "dom-a", MinRequired: 2, Enabled: true}
	if err := faRepo.CreateFA(ctx, fa); err != nil {
		t.Fatal(err)
	}
	for _, rid := range []uint64{retired.ID, live.ID} {
		if err := faRepo.AddMember(ctx, &mechops.FaMember{
			FaID: fa.ID, ResourceID: rid, MemberRole: mechops.FaMemberRequired,
		}); err != nil {
			t.Fatal(err)
		}
	}
	svc := New(Options{Resources: res, FA: faRepo})

	detail, err := svc.GetFA(ctx, superScope(), fa.ID)
	if err != nil {
		t.Fatalf("GetFA: %v", err)
	}
	if len(detail.Members) != 2 {
		t.Fatalf("成员数 = %d, want 2", len(detail.Members))
	}
	byCode := map[string]*FAMemberView{}
	for _, m := range detail.Members {
		byCode[m.ResourceCode] = m
	}
	if m := byCode["ACC-A-FAN-03"]; m == nil || m.LifecycleState != mechops.LifecycleRetired {
		t.Fatalf("退役成员的生命周期 = %+v, want retired", m)
	} else if m.ResourceName != "验收射流风机03" {
		t.Fatalf("成员 resource_name = %q, want 验收射流风机03", m.ResourceName)
	}
	if m := byCode["ACC-A-FAN-01"]; m == nil || m.LifecycleState != mechops.LifecycleInService {
		t.Fatalf("在役成员的生命周期 = %+v, want in_service", m)
	}
	// JSON 形状：嵌入指针必须与 FaMember 的键**展平**（§2.1.3）——旧客户端要能
	// 继续按 id/fa_id/resource_id 读到值，新前端多读三个键。
	raw, jerr := json.Marshal(detail.Members[0])
	if jerr != nil {
		t.Fatalf("成员序列化失败：%v", jerr)
	}
	var flat map[string]any
	if jerr := json.Unmarshal(raw, &flat); jerr != nil {
		t.Fatalf("成员 JSON 解不出：%v", jerr)
	}
	for _, want := range []string{"id", "fa_id", "resource_id", "member_role", "weight", "lifecycle_state"} {
		if _, ok := flat[want]; !ok {
			t.Fatalf("成员的 JSON 缺键 %q（拿到 %v）", want, flat)
		}
	}
	// A5：成员列表与详情同一投影（两处不能说法不同）。
	views, err := svc.ListFAMembers(ctx, superScope(), fa.ID)
	if err != nil {
		t.Fatalf("ListFAMembers: %v", err)
	}
	if len(views) != 2 || views[0].LifecycleState == "" {
		t.Fatalf("成员列表 = %+v, want 2 条且带生命周期", views)
	}

	// Resources 端口为 nil → 退化成"没有生命周期"，**不报错**（FA 页不该因为
	// 台账读不到而整页 500）。
	bare := New(Options{FA: faRepo})
	if d, err := bare.GetFA(ctx, superScope(), fa.ID); err != nil {
		t.Fatalf("Resources 未装配时 GetFA 报错：%v（want 退化而不是 500）", err)
	} else if len(d.Members) != 2 || d.Members[0].LifecycleState != "" {
		t.Fatalf("退化后的成员 = %+v, want 2 条 / 空生命周期", d.Members)
	}
}

// TestAddRetiredResourceToFARejected：退役设备不得成为成员 → 400
// （errs.ErrInvalid，不是 409：请求本身不该被接受）。
func TestAddRetiredResourceToFARejected(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	retired := res.add(&mechops.Resource{
		ResourceCode: "ACC-A-FAN-03", Name: "验收射流风机03", ResourceType: "fan", Dom: "dom-a",
	}, mechops.LifecycleRetired)
	faRepo := newFakeFaRepo()
	fa := &mechops.FunctionalAsset{FaCode: "FA-GUARD", FaType: "tunnel_fan",
		Pattern: mechops.FaPatternChannel, Dom: "dom-a", MinRequired: 1, Enabled: true}
	if err := faRepo.CreateFA(ctx, fa); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Resources: res, FA: faRepo})

	_, err := svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: retired.ID})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want errs.ErrInvalid（400：退役设备不能入功能体）", err)
	}
	if len(faRepo.members) != 0 {
		t.Fatalf("被拒的请求却写进了 %d 行成员", len(faRepo.members))
	}
	// 在役设备照旧可加（别把守卫写成"谁都不能加"）。
	live := res.add(&mechops.Resource{
		ResourceCode: "ACC-A-FAN-01", Name: "验收射流风机01", ResourceType: "fan", Dom: "dom-a",
	}, mechops.LifecycleInService)
	if _, err := svc.AddFAMember(ctx, superScope(), fa.ID, &mechops.FaMember{ResourceID: live.ID}); err != nil {
		t.Fatalf("在役设备被挡住：%v", err)
	}
}

// TestPurgeRetiredFAMembersDryRun：dry-run 只回候选与判据，**一行都不写**。
func TestPurgeRetiredFAMembersDryRun(t *testing.T) {
	svc, faRepo, _, fa, retired := r44PurgeFixture(t, 6, 2)
	out, err := svc.PurgeRetiredFAMembers(context.Background(), superScope(), true, "r44 P1-03 存量退役成员清理")
	if err != nil {
		t.Fatalf("PurgeRetiredFAMembers: %v", err)
	}
	if !out.DryRun {
		t.Fatal("dry_run = false，want true")
	}
	if out.Detached != 0 {
		t.Fatalf("dry-run detached = %d, want 0", out.Detached)
	}
	if out.Scanned != 6 {
		t.Fatalf("scanned = %d, want 6（参与扫描的活成员行）", out.Scanned)
	}
	if len(out.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want 1 行", out.Candidates)
	}
	c := out.Candidates[0]
	if !c.WillDetach {
		t.Fatalf("will_detach = false，want true（6-1=5 ≥ min_required 2）")
	}
	if c.FaID != fa.ID || c.ResourceID != retired.ID || c.LifecycleState != mechops.LifecycleRetired {
		t.Fatalf("候选 = %+v，want fa=%d / resource=%d / retired", c, fa.ID, retired.ID)
	}
	if c.MemberCount != 6 || c.MinRequired != 2 {
		t.Fatalf("member_count/min_required = %d/%d, want 6/2", c.MemberCount, c.MinRequired)
	}
	if c.StateBefore != mechops.FaStateDown || c.StateReasonBefore != "required_unavailable" {
		t.Fatalf("state_before = %q/%q，want down/required_unavailable", c.StateBefore, c.StateReasonBefore)
	}
	if c.StateAfter != "" || c.StateReasonAfter != "" {
		t.Fatalf("dry-run 不该回填 state_after（拿到 %q/%q）：那会让 dry-run 与 apply 看不出区别",
			c.StateAfter, c.StateReasonAfter)
	}
	// 一行都不写。
	if faRepo.deletes != 0 || faRepo.transitions != 0 {
		t.Fatalf("dry-run 写了库：deletes=%d transitions=%d", faRepo.deletes, faRepo.transitions)
	}
	if len(faRepo.members) != 6 {
		t.Fatalf("dry-run 后成员数 = %d, want 6", len(faRepo.members))
	}
}

// TestPurgeRetiredFAMembersApply：apply 删 1 行、重算 1 次、回填 state_after。
func TestPurgeRetiredFAMembersApply(t *testing.T) {
	svc, faRepo, _, fa, retired := r44PurgeFixture(t, 6, 2)
	out, err := svc.PurgeRetiredFAMembers(context.Background(), superScope(), false, "r44 P1-03 存量退役成员清理")
	if err != nil {
		t.Fatalf("PurgeRetiredFAMembers: %v", err)
	}
	if out.Detached != 1 {
		t.Fatalf("detached = %d, want 1", out.Detached)
	}
	if faRepo.deletes != 1 {
		t.Fatalf("DeleteMember 被调 %d 次, want 1", faRepo.deletes)
	}
	if faRepo.transitions != 1 {
		t.Fatalf("ApplyFAStateTransition 被调 %d 次, want 1（状态必须由 DeriveFAState 重算，永不直写）",
			faRepo.transitions)
	}
	if len(faRepo.members) != 5 {
		t.Fatalf("剩余成员 = %d, want 5（6 → 5）", len(faRepo.members))
	}
	for _, m := range faRepo.members {
		if m.ResourceID == retired.ID {
			t.Fatal("退役成员还在成员表里")
		}
	}
	c := out.Candidates[0]
	if c.StateAfter == "" {
		t.Fatal("apply 后 state_after 为空（PRD 断言 ④ 要「重算后记录」）")
	}
	if fa.State != c.StateAfter {
		t.Fatalf("回填的 state_after = %q 与功能体当前状态 %q 不一致", c.StateAfter, fa.State)
	}
	if c.StateAfter == mechops.FaStateDown {
		t.Fatalf("移出退役成员后状态仍是 %q（重算没发生或没生效）", c.StateAfter)
	}
}

// TestPurgeSkipsBelowMinRequired：count-1 < min_required → 不移出 + warning。
func TestPurgeSkipsBelowMinRequired(t *testing.T) {
	// 6 个成员、min_required=6 → 6-1=5 < 6 → 不能移出。
	svc, faRepo, _, _, _ := r44PurgeFixture(t, 6, 6)
	out, err := svc.PurgeRetiredFAMembers(context.Background(), superScope(), false, "r44 拒绝越界")
	if err != nil {
		t.Fatalf("PurgeRetiredFAMembers: %v", err)
	}
	if out.Detached != 0 || faRepo.deletes != 0 {
		t.Fatalf("detached=%d deletes=%d，want 0/0（低于下限不许删）", out.Detached, faRepo.deletes)
	}
	if out.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1", out.Skipped)
	}
	if len(out.Warnings) == 0 {
		t.Fatal("warnings 为空：被跳过的候选必须说清为什么")
	}
	if len(out.Candidates) != 1 || out.Candidates[0].WillDetach {
		t.Fatalf("候选 = %+v，want 1 行且 will_detach=false", out.Candidates)
	}
	if len(faRepo.members) != 6 {
		t.Fatalf("成员数 = %d, want 6（一行都不该少）", len(faRepo.members))
	}
}

// TestPurgeIsIdempotent：连跑两次 apply，第二次 detached=0 / 没有候选。
func TestPurgeIsIdempotent(t *testing.T) {
	svc, faRepo, _, _, _ := r44PurgeFixture(t, 6, 2)
	ctx := context.Background()
	first, err := svc.PurgeRetiredFAMembers(ctx, superScope(), false, "第一次")
	if err != nil {
		t.Fatalf("第一次 apply：%v", err)
	}
	if first.Detached != 1 {
		t.Fatalf("第一次 detached = %d, want 1", first.Detached)
	}
	second, err := svc.PurgeRetiredFAMembers(ctx, superScope(), false, "第二次")
	if err != nil {
		t.Fatalf("第二次 apply：%v", err)
	}
	if second.Detached != 0 || len(second.Candidates) != 0 {
		t.Fatalf("第二次 detached=%d candidates=%d，want 0/0（幂等）",
			second.Detached, len(second.Candidates))
	}
	if second.Scanned != first.Scanned-1 {
		t.Fatalf("第二次 scanned = %d, want %d（少了一行已软删的成员）",
			second.Scanned, first.Scanned-1)
	}
	if faRepo.deletes != 1 {
		t.Fatalf("DeleteMember 累计 %d 次, want 1", faRepo.deletes)
	}
}

// ---------------------------------------------------------------------------
// C. T03 同设备同来源类型 409
// ---------------------------------------------------------------------------

// r44OrderRepo 是报修/建单用例的工单替身：**记录事件**（判 409 的 details 与
// created 事件的 duplicate_of 都要看它），并按 store 的谓词过滤 ListOrders。
type r44OrderRepo struct {
	OrderRepo
	orders map[uint64]*mechops.WorkOrder
	events []*mechops.WorkOrderEvent
	nextID uint64
}

func newR44OrderRepo() *r44OrderRepo {
	return &r44OrderRepo{orders: map[uint64]*mechops.WorkOrder{}}
}

func (f *r44OrderRepo) GetOrder(_ context.Context, id uint64) (*mechops.WorkOrder, error) {
	if o, ok := f.orders[id]; ok {
		return o, nil
	}
	return nil, errs.ErrNotFound
}

func (f *r44OrderRepo) GetOrderByClientOpID(_ context.Context, opID string) (*mechops.WorkOrder, error) {
	for _, o := range f.orders {
		if o.ClientOpID != nil && *o.ClientOpID == opID {
			return o, nil
		}
	}
	return nil, errs.ErrNotFound
}

func (f *r44OrderRepo) CreateOrder(_ context.Context, o *mechops.WorkOrder, ev *mechops.WorkOrderEvent) error {
	f.nextID++
	o.ID = f.nextID
	f.orders[o.ID] = o
	if ev != nil {
		ev.OrderID = o.ID
		f.events = append(f.events, ev)
	}
	return nil
}

func (f *r44OrderRepo) AppendOrderEvent(_ context.Context, ev *mechops.WorkOrderEvent) error {
	f.events = append(f.events, ev)
	return nil
}

func (f *r44OrderRepo) ListOrders(_ context.Context, q ListOrdersQuery) ([]*mechops.WorkOrder, int64, error) {
	out := make([]*mechops.WorkOrder, 0, len(f.orders))
	for _, o := range f.orders {
		if len(q.PrimaryResourceIDs) > 0 {
			hit := false
			for _, id := range q.PrimaryResourceIDs {
				if o.PrimaryResourceID == id {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		if q.CreatedAfter != nil && !o.CreatedAt.After(*q.CreatedAfter) {
			continue
		}
		if q.FaID > 0 && (o.FaID == nil || *o.FaID != q.FaID) {
			continue
		}
		if q.FaultFamily != "" && o.FaultFamily != q.FaultFamily {
			continue
		}
		// LiveSince：与 store/order.go 同口径 `status NOT IN (cancelled, closed)`
		// （S-01 / S-02b：closed 永不占位，不再冷却 24h）。
		if q.LiveSince != nil {
			if o.Status == mechops.OrderCancelled || o.Status == mechops.OrderClosed {
				continue
			}
		}
		out = append(out, o)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID < out[j-1].ID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	rows := out
	if q.Page.PageSize > 0 && len(rows) > q.Page.PageSize {
		rows = rows[:q.Page.PageSize]
	}
	return rows, int64(len(out)), nil
}

// r44FieldReportFixture 造一台设备 + N 张同类型（camera / field_report）的在途单。
func r44FieldReportFixture(t *testing.T, openOrders int) (*Service, *fakeResourceRepo, *r44OrderRepo, *mechops.Resource) {
	t.Helper()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "RSU-QA-1", Name: "K12 车道摄像机", ResourceType: "camera",
		Dom: "dom-a", SectionCode: "G3", SiteCode: "HF-K12",
	}, mechops.LifecycleInService)
	res.byID[cam.ID].LastScannedBy = FieldUserID(fieldScope(fieldUserID))

	orders := newR44OrderRepo()
	for i := 0; i < openOrders; i++ {
		orders.nextID++
		orders.orders[orders.nextID] = &mechops.WorkOrder{
			ID: orders.nextID, OrderNo: "MO-R44-" + itoa(int(orders.nextID)),
			Title: "同设备同类在途单", PrimaryResourceID: cam.ID,
			Status: mechops.OrderPending, LevelCode: mechops.LevelP3,
			Dom: "dom-a", SectionCode: "G3", SiteCode: "HF-K12",
			PropsJSON: `{"source":"field_report","fault_type":"camera"}`,
			CreatedAt: time.Now().Add(-time.Duration(i) * time.Minute),
		}
	}
	svc := New(Options{Resources: res, FA: newFakeFaRepo(), Orders: orders})
	return svc, res, orders, cam
}

// TestFieldReportDuplicate409：同设备同 fault_type 已有在途单 → 409。
//
//	related_count = 29（**全量**命中，含被截断的）
//	details.existing_orders 截到 10 条（按 id DESC）
func TestFieldReportDuplicate409(t *testing.T) {
	svc, _, _, _ := r44FieldReportFixture(t, 29)
	_, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "RSU-QA-1", FaultType: "camera", Description: "画面全黑",
	})
	if err == nil {
		t.Fatal("29 张同类型在途单在库，却建出了第 30 张")
	}
	if !errors.Is(err, ErrOrderDuplicate) || !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("err = %v, want 同时命中 ErrOrderDuplicate（给错误码）与 errs.ErrConflict（给 409）", err)
	}
	var conflictErr *OrderConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("err = %T, want *OrderConflictError", err)
	}
	if conflictErr.RelatedCount != 29 {
		t.Fatalf("related_count = %d, want 29（全量命中数）", conflictErr.RelatedCount)
	}
	if len(conflictErr.RelatedOrders) != 29 {
		t.Fatalf("RelatedOrders = %d 条, want 29", len(conflictErr.RelatedOrders))
	}
	detail, ok := conflictErr.ErrorDetail().(OrderConflictDetail)
	if !ok {
		t.Fatalf("ErrorDetail() 类型 = %T, want OrderConflictDetail", conflictErr.ErrorDetail())
	}
	if len(detail.ExistingOrders) != conflictOrdersPreviewLimit {
		t.Fatalf("details.existing_orders = %d 条, want %d（W-3 的截断）",
			len(detail.ExistingOrders), conflictOrdersPreviewLimit)
	}
	if detail.RelatedCount != 29 || !detail.AcceptForce {
		t.Fatalf("details = %+v, want related_count=29 / accept_force=true", detail)
	}
	// 最新在前（id DESC）。
	for i := 1; i < len(detail.ExistingOrders); i++ {
		if detail.ExistingOrders[i-1].ID < detail.ExistingOrders[i].ID {
			t.Fatalf("existing_orders 未按 id DESC 排：%d 在 %d 之前",
				detail.ExistingOrders[i-1].ID, detail.ExistingOrders[i].ID)
		}
	}
	if detail.ExistingOrder.OrderNo == "" || detail.ExistingOrders[0].OrderNo == "" {
		t.Fatal("details 缺单号（P2-11 ① 的验收就是「要给在途单号列表」）")
	}
}

// TestFieldReportForceCreates：force + ≥4 字理由 → 建单成功，且 created 事件
// 的 payload 留下 force / bypass_reason / duplicate_of。
func TestFieldReportForceCreates(t *testing.T) {
	svc, _, orders, _ := r44FieldReportFixture(t, 3)
	out, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "RSU-QA-1", FaultType: "camera", Description: "又是一台新故障",
		Force: true, DedupeBypassReason: "现场已核实在途单，确认为新故障",
	})
	if err != nil {
		t.Fatalf("带 force + 理由却建不出来：%v", err)
	}
	if out.Order == nil || out.Order.ID == 0 {
		t.Fatalf("没有建出工单: %+v", out.Order)
	}
	var created *mechops.WorkOrderEvent
	for _, ev := range orders.events {
		if ev.EventType == mechops.WOEventCreated && ev.OrderID == out.Order.ID {
			created = ev
		}
	}
	if created == nil {
		t.Fatal("没有 created 事件")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(created.PayloadJSON), &payload); err != nil {
		t.Fatalf("created payload 不是 JSON：%v", err)
	}
	if payload["force"] != true {
		t.Fatalf("payload.force = %v, want true", payload["force"])
	}
	if payload["bypass_reason"] == "" || payload["bypass_reason"] == nil {
		t.Fatalf("payload.bypass_reason = %v, want 非空（force 必须留痕）", payload["bypass_reason"])
	}
	if payload["duplicate_of"] == nil {
		t.Fatalf("payload.duplicate_of = nil, want 既有单 id（半年后要能回答「为什么有两张单」）")
	}
}

// TestFieldReportForceNeedsReason：force 但理由 3 个字 → 400。
func TestFieldReportForceNeedsReason(t *testing.T) {
	svc, _, _, _ := r44FieldReportFixture(t, 1)
	_, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "RSU-QA-1", FaultType: "camera",
		Force: true, DedupeBypassReason: "核实了",
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want errs.ErrInvalid（force 的理由 < 4 字符）", err)
	}
}

// TestFieldReportDifferentFaultTypeNotBlocked 是 D-8 选项 A 的核心：
// "这台还有别的问题"绝不能被判成重复（退化成选项 B 会让现场报不了第二个故障）。
func TestFieldReportDifferentFaultTypeNotBlocked(t *testing.T) {
	svc, _, _, _ := r44FieldReportFixture(t, 5) // 5 张 camera 在途单
	out, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "RSU-QA-1", FaultType: "power", Description: "这台设备的供电也有问题",
	})
	if err != nil {
		t.Fatalf("不同故障类型被拦：%v（D-8 选项 A 的误伤）", err)
	}
	if out.Order == nil || out.Order.ID == 0 {
		t.Fatalf("没有建出工单: %+v", out.Order)
	}
	// 同一个 fault_type 的下一张仍然要拦（门禁没被削弱）。
	if _, err := svc.ReportFaultFromField(context.Background(), fieldScope(fieldUserID), FieldReportInput{
		ResourceCode: "RSU-QA-1", FaultType: "power", Description: "同一台同一类再报一次",
	}); !errors.Is(err, ErrOrderDuplicate) {
		t.Fatalf("同类型第二张没被拦：err = %v", err)
	}
}

// TestCreateOrderFallsBackToDeviceGate：PC 建单的落点（§3.3 路径 B）。
//
//	fa_id==0 或 fault_family==""  → 既有 (fa,family) 门禁判不了 → 设备级门禁生效
//	fa_id≠0 且 family≠""         → **仍走**既有 24h 门禁（老语义一字不变）
func TestCreateOrderFallsBackToDeviceGate(t *testing.T) {
	ctx := context.Background()

	t.Run("fa_id_null", func(t *testing.T) {
		h := newDedupeHarness(t)
		inc := h.incident(9301, 0, FaultFamilyUnreachable, "dom-a")
		resID := incidentResourceID(inc)
		existing := h.order(mechops.OrderProcessing, 0, FaultFamilyUnreachable, nil)
		existing.PrimaryResourceID = resID
		existing.PropsJSON = `{"source":"alert"}`

		_, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc.ID, Title: "同设备同类在途单", LevelCode: mechops.LevelP3,
		}, DedupeBypass{})
		if !errors.Is(err, ErrOrderDuplicate) {
			t.Fatalf("fa_id 为 0 时设备级门禁没生效：err = %v, want ErrOrderDuplicate", err)
		}
		// 出口开了（force + 理由）就建得出来。
		if _, ferr := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc.ID, Title: "同设备同类在途单", LevelCode: mechops.LevelP3,
		}, DedupeBypass{Force: true, Reason: "换班交接，两个班组各留一张单"}); ferr != nil {
			t.Fatalf("带 force + 理由仍建不出来：%v", ferr)
		}
	})

	t.Run("fault_family_empty", func(t *testing.T) {
		h := newDedupeHarness(t)
		inc := h.incident(9302, 4242, "", "dom-a")
		resID := incidentResourceID(inc)
		existing := h.order(mechops.OrderProcessing, 4242, "", nil)
		existing.PrimaryResourceID = resID
		existing.PropsJSON = `{"source":"alert"}`

		if _, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc.ID, Title: "空故障族的第二张单", LevelCode: mechops.LevelP3,
		}, DedupeBypass{}); !errors.Is(err, ErrOrderDuplicate) {
			t.Fatalf("fault_family 为空串时设备级门禁没生效：err = %v", err)
		}
	})

	t.Run("complete_key_keeps_old_gate", func(t *testing.T) {
		h := newDedupeHarness(t)
		inc := h.incident(9303, 4242, FaultFamilyUnreachable, "dom-a")
		resID := incidentResourceID(inc)
		// 同设备同族的在途单：老的 (fa, family) 门禁**自己**就会拦住它。
		existing := h.order(mechops.OrderProcessing, 4242, FaultFamilyUnreachable, nil)
		existing.PrimaryResourceID = resID
		existing.PropsJSON = `{"source":"alert"}`

		_, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc.ID, Title: "老门禁的命中", LevelCode: mechops.LevelP3,
		}, DedupeBypass{})
		var conflictErr *OrderConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("err = %v, want *OrderConflictError", err)
		}
		// 老门禁的 related_count 仍按它自己的口径（命中数），文案写 fa，不写
		// device-level —— 说明拦它的是老门禁，不是新门禁（老语义没被替换）。
		if conflictErr.Key.FaID != 4242 {
			t.Fatalf("Key.FaID = %d, want 4242（老的 (fa,family) 门禁）", conflictErr.Key.FaID)
		}
		// 同设备**不同族**：老门禁按族、新门禁按 kind，两者都不该命中
		// （"这台还有别的问题"不许被判成重复）。
		//
		// 判重键是从告警继承的（不反查），所以"不同族"要靠**另一条告警**来表达：
		// 同一个 resource_id、family=overheat。
		inc2 := h.incident(9304, 4242, "overheat", "dom-a")
		inc2.LabelsJSON = `{"resource_id":"` + itoa(int(resID)) + `"}`
		if _, err := h.svc.CreateOrder(ctx, superScope(), &mechops.WorkOrder{
			IncidentID: &inc2.ID, Title: "同设备另一个故障", LevelCode: mechops.LevelP3,
		}, DedupeBypass{}); err != nil {
			t.Fatalf("同设备不同故障族被拦：%v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// D. T04 可用率窗口裁剪 + 抽检列表判定率
// ---------------------------------------------------------------------------

func r44FA(createdAt time.Time) *mechops.FunctionalAsset {
	return &mechops.FunctionalAsset{
		ID: 9, FaCode: "FA-R44-SA", FaType: "tunnel_fan", CreatedAt: createdAt,
	}
}

// TestComputeFAAvailabilityClampsToCreatedAt：30 天窗口里，一台 24.8h 前才建档
// 的 FA，应知时长按 24.8h 算（不是 720h）。
func TestComputeFAAvailabilityClampsToCreatedAt(t *testing.T) {
	to := time.Date(2026, 12, 16, 16, 54, 0, 0, time.FixedZone("CST", 8*3600))
	from := to.Add(-30 * 24 * time.Hour)
	createdAt := to.Add(-(24*time.Hour + 48*time.Minute)) // 24.8h 前建档
	fa := r44FA(createdAt)
	// 历史：从建档那一刻起就是 normal（一条迁移足够）。
	hist := []*mechops.FaStateHistory{
		{FunctionalAssetID: fa.ID, FromState: "", ToState: mechops.FaStateNormal, OccurredAt: createdAt},
	}
	out := ComputeFAAvailability(fa, hist, from, to)

	if !out.EffectiveFrom.Equal(createdAt) {
		t.Fatalf("effective_from = %s, want created_at %s", out.EffectiveFrom, createdAt)
	}
	if !out.WindowFrom.Equal(from) {
		t.Fatalf("window_from = %s, want 传参的 from %s（D-r44-5：窗口语义不改）", out.WindowFrom, from)
	}
	want := 24.8 * 3600
	if diff := out.ShouldKnowSeconds - want; diff > 1 || diff < -1 {
		t.Fatalf("should_know_seconds = %v, want ≈%v（24.8h；不裁剪时是 720h）",
			out.ShouldKnowSeconds, want)
	}
	if out.Accumulating {
		t.Fatal("accumulating = true, want false（24.8h ≥ 24h）")
	}
	if out.DataTrustPct == nil || *out.DataTrustPct < 99 {
		t.Fatalf("data_trust_pct = %v, want ≈100（不再被 29 天无数据拉到 3.44%%）", out.DataTrustPct)
	}
}

// TestComputeFAAvailabilityAccumulating：**建档不到 24h** → accumulating=true。
//
// r44 修复轮 D-2：判据从「有效窗口 < 24h」改成「to − created_at < 24h」。
// 差别在老设备查一个短窗口的那一格（见本用例最后一段）：那是"这次只查了 1 小时"，
// 不是"这台设备刚装好"，把它标成数据积累中会让一个真的 0% 可用的老设备看起来
// 只是"还没数据"。
func TestComputeFAAvailabilityAccumulating(t *testing.T) {
	to := time.Date(2026, 12, 16, 16, 54, 0, 0, time.UTC)
	from := to.Add(-30 * 24 * time.Hour)
	createdAt := to.Add(-2 * time.Hour) // 2 小时前建档
	fa := r44FA(createdAt)
	out := ComputeFAAvailability(fa, nil, from, to)
	if !out.Accumulating {
		t.Fatalf("accumulating = false, want true（to − created_at = 2h < 24h）")
	}
	if !out.EffectiveFrom.Equal(createdAt) {
		t.Fatalf("effective_from = %s, want %s", out.EffectiveFrom, createdAt)
	}
	// 恰好 24h：按 `< 24h` 的判据不算积累中（边界取严，别把老设备也标成新装）。
	exact := r44FA(to.Add(-24 * time.Hour))
	if out24 := ComputeFAAvailability(exact, nil, from, to); out24.Accumulating {
		t.Fatalf("恰好 24h 被判成 accumulating=true")
	}
	// D-2 的关键一格：90 天前建档的老设备 + 只查 1 小时。
	// 旧判据（to − effective_from = 1h < 24h）会误判成"数据积累中"。
	old := r44FA(to.Add(-90 * 24 * time.Hour))
	short := ComputeFAAvailability(old, nil, to.Add(-time.Hour), to)
	if short.Accumulating {
		t.Fatal("老设备查 1 小时窗口被判成 accumulating=true（D-2 的原始缺陷）")
	}
	if !short.EffectiveFrom.Equal(to.Add(-time.Hour)) {
		t.Fatalf("effective_from = %s, want 窗口起点（老设备不裁剪）", short.EffectiveFrom)
	}
	// created_at 零值（老数据 / 测试替身）→ 不当成新装。
	if zero := ComputeFAAvailability(&mechops.FunctionalAsset{ID: 9, FaCode: "FA-ZERO"}, nil, to.Add(-time.Hour), to); zero.Accumulating {
		t.Fatal("created_at 为零值时被判成 accumulating=true（不知道建档时间 ≠ 刚建档）")
	}
}

// TestComputeFAAvailabilityLongLivedUnchanged：建档早于窗口起点 → 不裁剪，
// 数值与改动前**逐字节相同**（P2-09 ③）。
func TestComputeFAAvailabilityLongLivedUnchanged(t *testing.T) {
	to := time.Date(2026, 12, 16, 16, 54, 0, 0, time.UTC)
	from := to.Add(-30 * 24 * time.Hour)
	fa := r44FA(from.Add(-90 * 24 * time.Hour)) // 90 天前建档
	hist := []*mechops.FaStateHistory{
		{FunctionalAssetID: fa.ID, FromState: "", ToState: mechops.FaStateNormal, OccurredAt: from},
		{FunctionalAssetID: fa.ID, FromState: mechops.FaStateNormal, ToState: mechops.FaStateDown,
			OccurredAt: from.Add(15 * 24 * time.Hour)},
	}
	out := ComputeFAAvailability(fa, hist, from, to)
	if !out.EffectiveFrom.Equal(from) {
		t.Fatalf("effective_from = %s, want from %s（长在役设备不裁剪）", out.EffectiveFrom, from)
	}
	if diff := out.ShouldKnowSeconds - 30*24*3600; diff > 1 || diff < -1 {
		t.Fatalf("should_know_seconds = %v, want 30d（数值必须与改动前一致）", out.ShouldKnowSeconds)
	}
	if out.Accumulating {
		t.Fatal("accumulating = true, want false")
	}
	if out.AvailabilityPct == nil || *out.AvailabilityPct < 49 || *out.AvailabilityPct > 51 {
		t.Fatalf("availability_pct = %v, want ≈50（15 天 normal + 15 天 down）", out.AvailabilityPct)
	}
	// created_at 零值（测试替身 / 老数据）→ 不裁剪，等于改动前行为。
	zero := ComputeFAAvailability(&mechops.FunctionalAsset{ID: 11, FaCode: "FA-ZERO"}, hist, from, to)
	if !zero.EffectiveFrom.Equal(from) {
		t.Fatalf("created_at 为零值时 effective_from = %s, want from（兼容 fake）", zero.EffectiveFrom)
	}
	// created_at 晚于窗口末尾 → 夹到 to（有效时长为 0，不 panic、不算负）。
	future := ComputeFAAvailability(r44FA(to.Add(24*time.Hour)), nil, from, to)
	if !future.EffectiveFrom.Equal(to) {
		t.Fatalf("created_at 晚于 to 时 effective_from = %s, want to %s", future.EffectiveFrom, to)
	}
	if future.CountedSec != 0 {
		t.Fatalf("空窗 counted_seconds = %v, want 0", future.CountedSec)
	}
}

// r44LedgerRepo 让抽检列表用例可以按需"关掉"批量能力（测回落路径）。
type r44LedgerRepo struct {
	*fakeLedgerRepo
	checks    []*mechops.LedgerCheck
	results   map[uint64]map[string]int64
	batchHits int
	perCheck  int
}

func (r *r44LedgerRepo) ListChecks(_ context.Context, _ Page, _, _ string, _ []string) ([]*mechops.LedgerCheck, int64, error) {
	return r.checks, int64(len(r.checks)), nil
}

func (r *r44LedgerRepo) CountItemsByResult(_ context.Context, checkID uint64) (map[string]int64, error) {
	r.perCheck++
	return r.results[checkID], nil
}

func (r *r44LedgerRepo) CountItemsByResultFor(_ context.Context, ids []uint64) (map[uint64]map[string]int64, error) {
	r.batchHits++
	out := map[uint64]map[string]int64{}
	for _, id := range ids {
		if v, ok := r.results[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

// r44LedgerOnlyRepo 是同一个替身但**不实现** LedgerItemStatsRepo（测回落路径）。
//
// 关键：它**嵌入接口** LedgerRepo（而不是嵌入 *r44LedgerRepo）。嵌入接口只
// 提升接口自己的方法，可选能力（CountItemsByResultFor）不会被带进来 —— 这正是
// "老替身没有批量计数"的生产形态。
type r44LedgerOnlyRepo struct {
	LedgerRepo
	inner *r44LedgerRepo
}

func (r *r44LedgerOnlyRepo) ListChecks(ctx context.Context, p Page, period, state string, domains []string) ([]*mechops.LedgerCheck, int64, error) {
	return r.inner.ListChecks(ctx, p, period, state, domains)
}

func (r *r44LedgerOnlyRepo) CountItemsByResult(ctx context.Context, checkID uint64) (map[string]int64, error) {
	return r.inner.CountItemsByResult(ctx, checkID)
}

// TestListLedgerChecksStats：列表项带 stats（判定率 / 暂定），批量与逐条等值。
func TestListLedgerChecksStats(t *testing.T) {
	ctx := context.Background()
	mk := func(id uint64, correct, wrong, pending int64) (uint64, map[string]int64) {
		return id, map[string]int64{
			mechops.LedgerItemCorrect: correct,
			mechops.LedgerItemWrong:   wrong,
			mechops.LedgerItemPending: pending,
		}
	}
	idLow, countsLow := mk(12, 1, 1, 109)  // 2/111 ≈ 0.018 → 暂定
	idMid, countsMid := mk(13, 2, 0, 72)   // 2/74 ≈ 0.027 → 暂定
	idHigh, countsHigh := mk(14, 96, 4, 0) // 100/100 = 1.0 → 不打暂定

	base := &fakeLedgerRepo{}
	repo := &r44LedgerRepo{
		fakeLedgerRepo: base,
		checks: []*mechops.LedgerCheck{
			{ID: idLow, CheckCode: "LC-1216", Period: "2026-12"},
			{ID: idMid, CheckCode: "LC-1217", Period: "2026-12"},
			{ID: idHigh, CheckCode: "LC-1218", Period: "2026-12"},
		},
		results: map[uint64]map[string]int64{idLow: countsLow, idMid: countsMid, idHigh: countsHigh},
	}
	svc := New(Options{Ledger: repo})
	items, total, err := svc.ListLedgerChecks(ctx, superScope(), Page{}, "2026-12", "")
	if err != nil {
		t.Fatalf("ListLedgerChecks: %v", err)
	}
	if total != 3 || len(items) != 3 {
		t.Fatalf("列表 = %d/%d, want 3/3", len(items), total)
	}
	if repo.batchHits != 1 || repo.perCheck != 0 {
		t.Fatalf("批量被调 %d 次、逐条被调 %d 次，want 1/0（一次往返）",
			repo.batchHits, repo.perCheck)
	}
	byID := map[uint64]LedgerCheckStats{}
	for _, it := range items {
		byID[it.ID] = it.Stats
	}
	// JSON 形状（§2.1.4）：抽检单的键照旧铺平，只多一个同层的 `stats`。
	raw, jerr := json.Marshal(items[0])
	if jerr != nil {
		t.Fatalf("列表项序列化失败：%v", jerr)
	}
	var flat map[string]any
	if jerr := json.Unmarshal(raw, &flat); jerr != nil {
		t.Fatalf("列表项 JSON 解不出：%v", jerr)
	}
	for _, want := range []string{"id", "check_code", "period", "state", "stats"} {
		if _, ok := flat[want]; !ok {
			t.Fatalf("列表项的 JSON 缺键 %q（拿到 %v）", want, flat)
		}
	}
	stats, ok := flat["stats"].(map[string]any)
	if !ok {
		t.Fatalf("stats 不是对象：%v", flat["stats"])
	}
	for _, want := range []string{"correct", "wrong", "pending", "decided", "accuracy",
		"accuracy_set", "total", "judged_rate", "provisional"} {
		if _, ok := stats[want]; !ok {
			t.Fatalf("stats 缺键 %q（拿到 %v）", want, stats)
		}
	}
	low := byID[idLow]
	if low.Total != 111 || low.Decided != 2 || low.Correct != 1 || low.Wrong != 1 || low.Pending != 109 {
		t.Fatalf("低判定率那张的 stats = %+v", low)
	}
	if diff := low.JudgedRate - 0.018; diff > 0.0005 || diff < -0.0005 {
		t.Fatalf("judged_rate = %v, want ≈0.018（2/111）", low.JudgedRate)
	}
	if !low.Provisional {
		t.Fatal("判定率 1.8% 却没标 provisional")
	}
	if !low.AccuracySet || low.Accuracy != 50 {
		t.Fatalf("accuracy = %v (set=%v), want 50（1 正 1 错）", low.Accuracy, low.AccuracySet)
	}
	if mid := byID[idMid]; mid.Total != 74 || mid.Provisional == false {
		t.Fatalf("2/74 那张的 stats = %+v, want total=74 且 provisional", mid)
	}
	if high := byID[idHigh]; high.Provisional || high.JudgedRate != 1 {
		t.Fatalf("判定率 100%% 那张 = %+v, want provisional=false / judged_rate=1", high)
	}

	// 回落路径：仓储没实现批量接口 → 逐条计数，**结论必须一致**。
	fallback := &r44LedgerOnlyRepo{inner: repo}
	repo.perCheck, repo.batchHits = 0, 0
	svcFB := New(Options{Ledger: fallback})
	fbItems, _, err := svcFB.ListLedgerChecks(ctx, superScope(), Page{}, "2026-12", "")
	if err != nil {
		t.Fatalf("回落路径 ListLedgerChecks: %v", err)
	}
	if repo.perCheck != 3 || repo.batchHits != 0 {
		t.Fatalf("回落路径逐条被调 %d 次 → 3 次 CountItemsByResult", repo.perCheck)
	}
	for _, it := range fbItems {
		if it.Stats != byID[it.ID] {
			t.Fatalf("回落与批量的 stats 不同：%+v vs %+v", it.Stats, byID[it.ID])
		}
	}
}

// TestLedgerCheckStatsNoItems：一条明细都没有的单 → total=0 / judged_rate=0，
// 且**不 panic**（新建的 draft 单就是这样）。
func TestLedgerCheckStatsNoItems(t *testing.T) {
	st := ledgerStatsFromCounts(nil)
	if st.Total != 0 || st.JudgedRate != 0 {
		t.Fatalf("空明细 stats = %+v, want total=0 / judged_rate=0", st)
	}
	if st.AccuracySet {
		t.Fatal("空明细却 accuracy_set=true（0% 会被读成「全错」）")
	}
	if !st.Provisional {
		t.Fatal("空明细的判定率 0 → 必须标 provisional")
	}
}

// ---------------------------------------------------------------------------
// A §1.3 口径自洽：台账列表与健康条对 F 下推**同一句**行级谓词
// ---------------------------------------------------------------------------

// r44ScopedResourceRepo 记下列表收到的作用域参数（与 ops-summary 的调用点对测）。
type r44ScopedResourceRepo struct {
	*fakeResourceRepo
	listed []ResourceQuery
}

func (r *r44ScopedResourceRepo) ListResources(ctx context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	r.listed = append(r.listed, q)
	return r.fakeResourceRepo.ListResources(ctx, q)
}

// TestListResourcesFieldScopedLikeOpsSummary：F 的 `GET /resources` 必须带
// `ResourceQueryForField` 同款谓词 —— 否则同一个页面上"健康条 3 台、列表 40 行"，
// 而且 F 能借 `resources:list` 看到全中心的台账（此前只有中心维度挡着）。
//
// 非 F 的路径一个字都不能变（`FieldUserID`/`FieldDoms` 恒空）。
func TestListResourcesFieldScopedLikeOpsSummary(t *testing.T) {
	ctx := context.Background()
	fBase := newFakeResourceRepo()
	scanned := fBase.add(&mechops.Resource{
		ResourceCode: "CAM-SCAN", Name: "扫过的", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	fBase.add(&mechops.Resource{
		ResourceCode: "CAM-OTHER", Name: "别人的", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	fBase.byID[scanned.ID].LastScannedBy = FieldUserID(fieldScope(fieldUserID))

	repo := &r44ScopedResourceRepo{fakeResourceRepo: fBase}
	svc := New(Options{Resources: repo})

	rows, total, err := svc.ListResources(ctx, fieldScope(fieldUserID), ResourceQuery{})
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].ResourceCode != "CAM-SCAN" {
		t.Fatalf("F 的台账列表 = %d/%d 行（第一个 %+v），want 只有扫过的那台", len(rows), total, rows)
	}
	if len(repo.listed) != 1 || repo.listed[0].FieldUserID != FieldUserID(fieldScope(fieldUserID)) {
		t.Fatalf("列表查询没带 FieldUserID：%+v", repo.listed)
	}
	// 混合角色（A 中心 S + B 中心 F）：FieldDoms 也要下推（与 ops-summary 同一句）。
	mixed := Scope{
		UserID: fieldUserID, Role: RoleSection,
		Domains:      []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": "mechops_section", "dom-b": "mechops_field"},
	}
	mixedRepo := &r44ScopedResourceRepo{fakeResourceRepo: newFakeResourceRepo()}
	mixedSvc := New(Options{Resources: mixedRepo})
	if _, _, err := mixedSvc.ListResources(ctx, mixed, ResourceQuery{}); err != nil {
		t.Fatalf("混合角色 ListResources: %v", err)
	}
	if len(mixedRepo.listed) != 1 || mixedRepo.listed[0].FieldUserID == "" || len(mixedRepo.listed[0].FieldDoms) == 0 {
		t.Fatalf("混合角色的列表查询没带 FieldUserID/FieldDoms：%+v", mixedRepo.listed)
	}
	// 非 F（S / 超管）：两颗字段恒空 → SQL 与改动前逐字节相同。
	plainRepo := &r44ScopedResourceRepo{fakeResourceRepo: newFakeResourceRepo()}
	plainSvc := New(Options{Resources: plainRepo})
	if _, _, err := plainSvc.ListResources(ctx, superScope(), ResourceQuery{}); err != nil {
		t.Fatalf("超管 ListResources: %v", err)
	}
	if q := plainRepo.listed[0]; q.FieldUserID != "" || len(q.FieldDoms) != 0 {
		t.Fatalf("超管的列表查询被加了行级谓词：%+v", q)
	}
}

// TestExportResourcesFieldScopedLikeList 是 r44 修复轮 D-1 的回归：
// **导出的可见集必须等于列表的可见集**（不能是超集）。
//
// 为什么这条值得单独立一个用例：r44 给 `ListResources` 补行级谓词时漏了
// `ExportResources`，于是 F 在页面上看到 1 台、点导出拿到 2 行（QA 实测），
// 混合角色（A 中心 S + B 中心 F）更是导出了整个中心 —— 导出是最容易漏掉
// "再走一遍同一句谓词"的那条旁路。
func TestExportResourcesFieldScopedLikeList(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	scanned := res.add(&mechops.Resource{
		ResourceCode: "CAM-EXPORT-1", Name: "扫过的", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	res.add(&mechops.Resource{
		ResourceCode: "CAM-EXPORT-2", Name: "别人的", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	res.byID[scanned.ID].LastScannedBy = FieldUserID(fieldScope(fieldUserID))
	svc := New(Options{Resources: res})

	// F：列表 1 行，导出必须也只有 1 行（且就是那台扫过的）。
	listRows, listTotal, err := svc.ListResources(ctx, fieldScope(fieldUserID), ResourceQuery{})
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	rows, err := svc.ExportResources(ctx, fieldScope(fieldUserID), ResourceQuery{})
	if err != nil {
		t.Fatalf("ExportResources: %v", err)
	}
	if int64(len(rows)) != listTotal || len(rows) != len(listRows) {
		t.Fatalf("F 的导出 %d 行 / 列表 %d 行（total=%d）——两次口径不一致",
			len(rows), len(listRows), listTotal)
	}
	if len(rows) != 1 || rows[0].ResourceCode != "CAM-EXPORT-1" {
		t.Fatalf("F 的导出行 = %+v, want 只有扫过的那台", rows)
	}

	// 混合角色（dom-a=S / dom-b=F）：导出同样要带 FieldUserID/FieldDoms。
	scoped := newFakeResourceRepo()
	scopedRes := scoped.add(&mechops.Resource{
		ResourceCode: "CAM-MIX-1", Name: "混合可见", ResourceType: "camera", Dom: "dom-b",
	}, mechops.LifecycleInService)
	scoped.add(&mechops.Resource{
		ResourceCode: "CAM-MIX-2", Name: "混合不可见", ResourceType: "camera", Dom: "dom-b",
	}, mechops.LifecycleInService)
	scoped.byID[scopedRes.ID].LastScannedBy = FieldUserID(Scope{UserID: fieldUserID})
	mixed := Scope{
		UserID: fieldUserID, Role: RoleSection,
		Domains:      []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": "mechops_section", "dom-b": "mechops_field"},
	}
	mixedSvc := New(Options{Resources: scoped})
	mixedRows, err := mixedSvc.ExportResources(ctx, mixed, ResourceQuery{})
	if err != nil {
		t.Fatalf("混合角色 ExportResources: %v", err)
	}
	if len(mixedRows) != 1 || mixedRows[0].ResourceCode != "CAM-MIX-1" {
		t.Fatalf("混合角色导出行 = %+v, want 只有它扫过的那台", mixedRows)
	}

	// 非 F（超管）：两条都不加谓词 → 导出 == 全部。
	allRepo := newFakeResourceRepo()
	allRepo.add(&mechops.Resource{ResourceCode: "CAM-ALL-1", Name: "a", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	allRepo.add(&mechops.Resource{ResourceCode: "CAM-ALL-2", Name: "b", ResourceType: "camera", Dom: "dom-a"}, mechops.LifecycleInService)
	allSvc := New(Options{Resources: allRepo})
	if rows, err := allSvc.ExportResources(ctx, superScope(), ResourceQuery{}); err != nil {
		t.Fatalf("超管 ExportResources: %v", err)
	} else if len(rows) != 2 {
		t.Fatalf("超管导出 = %d 行, want 2（非 F 路径一个字没变）", len(rows))
	}
}
