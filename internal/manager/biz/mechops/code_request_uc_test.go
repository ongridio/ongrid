package mechops

// ---------------------------------------------------------------------------
// FR-109 编码申请 / 审批 / 字典 / 查询导出的**用例层**验证（T-63 / T-64）
//
// 覆盖的验收：
//
//	AC-109-1 提交 → 通过 → 赋码草稿（一条申请单从 draft 到 approved 的全链路）
//	AC-109-2 驳回必填原因；rejected 改后重提
//	AC-109-3 未审批草稿不得进在役 / 启采集（asset_change_uc 与 collect_uc 的守卫）
//	AC-109-5 字典版本：重复 409、乐观锁 409、未入字典的码提交 400
//	AC-109-6 查询域过滤、导出留痕、越权 403（V/F 无导出权）
//
// 另加三条"顺序"断言（它们最容易被一次重构改掉）：
//
//	审批先判角色（403）再判状态（409）—— 非 A 拿到的永远是 403
//	四眼（approver == applicant）在状态之前
//	写路径中心复核是 CODE_DOM_FORBIDDEN 而不是通用的 mechops.forbidden
//
// 替身说明：codeRequestFakeRepo 是"内存实现"而不是打桩（它真的做对齐/赋码的
// 记账），所以这些用例同时验证了用例层的判定与它对端口的调用顺序。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// --- 替身 -------------------------------------------------------------------

// codeRequestFakeRepo 实现 CodeRequestRepo 的全部方法（嵌入接口只是为了
// "万一加了新方法"时不至于编译不过，但每个方法这里都真实实现了）。
type codeRequestFakeRepo struct {
	CodeRequestRepo
	requests    map[uint64]*mechops.CodeRequest
	nextReqID   uint64
	reqSeqByDay map[string]int
	versions    []*mechops.CodeDictVersion
	nextVerID   uint64
	resources   map[uint64]*mechops.Resource
	nextResID   uint64
	// maxSeq 是"同前缀最大序号"的替身（真实现扫 resource_code；替身直接记账）。
	maxSeq    map[string]int
	assignErr error
	// lastAssignments 留最后一次赋码的入参（断言"赋了什么码"）。
	lastAssignments []CodeAssignment
	ensureCalls     int
	// createErr / createErrQueue 注入 CreateCodeRequest 的失败（建单取号重试）：
	// 队列非空时先看队首（nil = 这一轮放行），空队列时退回 createErr 的老口径。
	createErr      error
	createErrQueue []error
	// createCalls 是 CreateCodeRequest 被调用的次数（断言"只试了几次"）。
	createCalls int
	// assignErrQueue 是按调用顺序**依次**注入的失败（重试用例）：非空时先看
	// 队首，nil 表示这一轮放行。空队列时退回 assignErr 的老口径。
	assignErrQueue []error
	// assignCalls 是 AssignCodesAndApprove 被调用的次数（断言"只调了一次"）。
	assignCalls int
	// onAssign 在每次 AssignCodesAndApprove 的**开头**被调用（call 从 1 起）。
	// 重试用例用它模拟"另一个请求在这期间抢了号 / 把这张单批了" —— 替身是单
	// 线程的，靠回调注入竞态比开 goroutine 更能钉住"第几轮发生了什么"。
	onAssign func(call int)
	// onEnsure 在每次 EnsureCodeDrafts **返回之前**被调用（call 从 1 起）。
	// 它钉的是 ③（草稿对齐）与 ④（ListCodeDrafts）之间那个窗口：竞争的另一个
	// 请求正好在这一瞬把这张单批完（草稿随单一起 approved）—— 见 QA-R3-01。
	onEnsure func(call int)
	// ensureBefore 在每次 EnsureCodeDrafts 的**开头**被调用（call 从 1 起），
	// 早于"已结束的单"守卫。它钉的是 r52 的孤儿窗口：竞争方在 ① 与 ③ 之间批完
	// → 本请求的 Ensure 就会撞上守卫。
	ensureBefore func(call int)
	// ensureErrQueue 按调用顺序依次注入 EnsureCodeDrafts 的失败（占位码撞键）。
	ensureErrQueue []error
	// cancelAtomicCalls / updateIfStatusCalls / blindUpdateCalls 断言 biz 走的是
	// **带状态谓词**的那条路（CodeRequestStatusWriter），而不是盲写。
	cancelAtomicCalls   int
	updateIfStatusCalls int
	blindUpdateCalls    int
	// beforeCasWrite 在每次带谓词的写入（UpdateCodeRequestIfStatus /
	// CancelCodeRequestAtomic）**判定之前**被调用：模拟"对方在 Get 之后、CAS 之前
	// 把这张单改成了别的状态"。一次性使用（调用方自己决定要不要继续改）。
	beforeCasWrite func()
}

func newCodeRequestFakeRepo() *codeRequestFakeRepo {
	return &codeRequestFakeRepo{
		requests: map[uint64]*mechops.CodeRequest{}, nextReqID: 1,
		reqSeqByDay: map[string]int{}, nextVerID: 1,
		resources: map[uint64]*mechops.Resource{}, nextResID: 1,
		maxSeq: map[string]int{},
	}
}

func (f *codeRequestFakeRepo) CreateCodeRequest(_ context.Context, r *mechops.CodeRequest) error {
	f.createCalls++
	if len(f.createErrQueue) > 0 {
		err := f.createErrQueue[0]
		f.createErrQueue = f.createErrQueue[1:]
		if err != nil {
			return err
		}
	}
	if f.createErr != nil {
		return f.createErr
	}
	// 单号唯一（真库上就是 uk_code_req_no；替身也挡一层，免得重试用例悄悄插出
	// 两张同号单来"通过"）。
	for _, cur := range f.requests {
		if cur.RequestNo == r.RequestNo {
			return fmt.Errorf("%w: duplicate key", errs.ErrConflict)
		}
	}
	r.ID = f.nextReqID
	f.nextReqID++
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

func (f *codeRequestFakeRepo) UpdateCodeRequest(_ context.Context, r *mechops.CodeRequest) error {
	f.blindUpdateCalls++
	if _, ok := f.requests[r.ID]; !ok {
		return fmt.Errorf("%w: code request", errs.ErrNotFound)
	}
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

// UpdateCodeRequestIfStatus 是带状态谓词的那一版（替身同样照抄 CAS 语义：
// 谓词不成立就返回 ErrConflict，绝不盲写）。
func (f *codeRequestFakeRepo) UpdateCodeRequestIfStatus(_ context.Context, r *mechops.CodeRequest, allowedFrom []string) error {
	f.updateIfStatusCalls++
	if f.beforeCasWrite != nil {
		f.beforeCasWrite()
	}
	cur, ok := f.requests[r.ID]
	if !ok {
		return fmt.Errorf("%w: code request", errs.ErrNotFound)
	}
	if !qaFakeInSlice(cur.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %s is %s（不在 %v 里）", errs.ErrConflict, r.RequestNo, cur.Status, allowedFrom)
	}
	cp := *r
	f.requests[r.ID] = &cp
	return nil
}

// CancelCodeRequestAtomic 照抄 store 的语义：**一个"事务"里** CAS 改状态 +
// 软删 pending 草稿；谓词不成立则一律不动（状态不改、草稿不删）。
func (f *codeRequestFakeRepo) CancelCodeRequestAtomic(_ context.Context, id uint64, allowedFrom []string) error {
	f.cancelAtomicCalls++
	if f.beforeCasWrite != nil {
		f.beforeCasWrite()
	}
	cur, ok := f.requests[id]
	if !ok {
		return fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	if !qaFakeInSlice(cur.Status, allowedFrom) {
		return fmt.Errorf("%w: code request %s is %s（不在 %v 里）", errs.ErrConflict, cur.RequestNo, cur.Status, allowedFrom)
	}
	cur.Status = CodeRequestCancelled
	for rid, r := range f.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == id && r.CodeState == CodeStatePending {
			delete(f.resources, rid)
		}
	}
	return nil
}

// qaFakeInSlice 是替身里的"在不在白名单里"。
func qaFakeInSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (f *codeRequestFakeRepo) GetCodeRequest(_ context.Context, id uint64) (*mechops.CodeRequest, error) {
	r, ok := f.requests[id]
	if !ok {
		return nil, fmt.Errorf("%w: code request %d", errs.ErrNotFound, id)
	}
	cp := *r
	return &cp, nil
}

func (f *codeRequestFakeRepo) ListCodeRequests(_ context.Context, q CodeRequestQuery) ([]*mechops.CodeRequest, int64, error) {
	var out []*mechops.CodeRequest
	for _, r := range f.requests {
		if len(q.Domains) > 0 && !containsString(q.Domains, r.Dom) {
			continue
		}
		if q.Status != "" && r.Status != q.Status {
			continue
		}
		if q.Keyword != "" && !strings.Contains(r.RequestNo+r.EquName+r.Purpose+r.Applicant, q.Keyword) {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	return out, int64(len(out)), nil
}

func (f *codeRequestFakeRepo) NextCodeRequestSeq(_ context.Context, dayPrefix string) (int, error) {
	f.reqSeqByDay[dayPrefix]++
	return f.reqSeqByDay[dayPrefix], nil
}

func (f *codeRequestFakeRepo) ListDictVersions(_ context.Context, dictType string) ([]*mechops.CodeDictVersion, error) {
	out := make([]*mechops.CodeDictVersion, 0, len(f.versions))
	for _, v := range f.versions {
		if dictType != "" && v.DictType != dictType {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (f *codeRequestFakeRepo) CreateDictVersion(_ context.Context, v *mechops.CodeDictVersion) error {
	for _, cur := range f.versions {
		if cur.DictType == v.DictType && cur.Version == v.Version {
			return fmt.Errorf("%w: duplicate code dict version", errs.ErrConflict)
		}
	}
	v.ID = f.nextVerID
	f.nextVerID++
	f.versions = append(f.versions, v)
	return nil
}

func (f *codeRequestFakeRepo) MaxDictVersion(_ context.Context, dictType string) (string, error) {
	max := ""
	for _, v := range f.versions {
		if v.DictType != dictType {
			continue
		}
		if max == "" || v.Version > max {
			if NextDictVersion(max) == v.Version || max == "" {
				max = v.Version
			}
		}
	}
	return max, nil
}

func (f *codeRequestFakeRepo) SetResourceProvinceFields(_ context.Context, id uint64, pf ProvinceFields) error {
	r, ok := f.resources[id]
	if !ok {
		return fmt.Errorf("%w: resource %d", errs.ErrNotFound, id)
	}
	r.EquipNameCode, r.EquipPositionCode, r.EquipPosition = pf.EquipNameCode, pf.EquipPositionCode, pf.EquipPosition
	r.Longitude, r.Latitude = pf.Longitude, pf.Latitude
	return nil
}

func (f *codeRequestFakeRepo) AssignCodesAndApprove(_ context.Context, req *mechops.CodeRequest, assignments []CodeAssignment) error {
	f.assignCalls++
	if f.onAssign != nil {
		f.onAssign(f.assignCalls)
	}
	if len(f.assignErrQueue) > 0 {
		err := f.assignErrQueue[0]
		f.assignErrQueue = f.assignErrQueue[1:]
		if err != nil {
			return err
		}
	}
	if f.assignErr != nil {
		return f.assignErr
	}
	f.lastAssignments = append([]CodeAssignment{}, assignments...)
	for _, a := range assignments {
		r, ok := f.resources[a.ResourceID]
		if !ok {
			return fmt.Errorf("%w: resource %d", errs.ErrNotFound, a.ResourceID)
		}
		if r.CodeState != CodeStatePending {
			return fmt.Errorf("%w: draft is not pending", errs.ErrConflict)
		}
		r.ResourceCode, r.CodeState = a.Code, CodeStateApproved
		r.EquipNameCode, r.EquipPositionCode, r.EquipPosition = a.EquipNameCode, a.EquipPositionCode, a.EquipPosition
	}
	cp := *req
	f.requests[req.ID] = &cp
	return nil
}

func (f *codeRequestFakeRepo) EnsureCodeDrafts(_ context.Context, req *mechops.CodeRequest) ([]uint64, []string, error) {
	f.ensureCalls++
	if f.ensureBefore != nil {
		f.ensureBefore(f.ensureCalls)
	}
	// 替身也照着 store 的新守卫走（r52 孤儿草稿）：**已结束的单不造也不删草稿**。
	// 替身不照抄这条，biz 的"撞上守卫怎么收敛"就测不到。
	if cur, ok := f.requests[req.ID]; ok &&
		(cur.Status == CodeRequestApproved || cur.Status == CodeRequestCancelled) {
		return nil, nil, fmt.Errorf("%w: code request %s is already %s", errs.ErrConflict, req.RequestNo, cur.Status)
	}
	if len(f.ensureErrQueue) > 0 {
		err := f.ensureErrQueue[0]
		f.ensureErrQueue = f.ensureErrQueue[1:]
		if err != nil {
			return nil, nil, err
		}
	}
	var existing []*mechops.Resource
	for _, r := range f.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == req.ID && r.CodeState == CodeStatePending {
			existing = append(existing, r)
		}
	}
	sortResourcesByID(existing)
	if len(existing) > req.Qty {
		for _, d := range existing[req.Qty:] {
			delete(f.resources, d.ID)
		}
		existing = existing[:req.Qty]
	}
	ids := make([]uint64, 0, req.Qty)
	codes := make([]string, 0, req.Qty)
	for _, d := range existing {
		ids = append(ids, d.ID)
		codes = append(codes, d.ResourceCode)
	}
	for i := len(existing); i < req.Qty; i++ {
		index := i + 1
		id := f.nextResID
		f.nextResID++
		reqID := req.ID
		f.resources[id] = &mechops.Resource{
			ID: id, ResourceCode: PendingCodeOf(req.RequestNo, index),
			Name:         fmt.Sprintf("%s（待赋码草稿 %d）", req.EquName, index),
			ResourceType: req.EquCode, Dom: req.Dom, LifecycleState: mechops.LifecyclePlanning,
			CodeState: CodeStatePending, CodeRequestID: &reqID,
			EquipNameCode: req.EquCode, EquipPositionCode: req.EquPositionCode,
		}
		ids = append(ids, id)
		codes = append(codes, f.resources[id].ResourceCode)
	}
	if f.onEnsure != nil {
		f.onEnsure(f.ensureCalls)
	}
	return ids, codes, nil
}

func (f *codeRequestFakeRepo) ListCodeDrafts(_ context.Context, reqID uint64) ([]*mechops.Resource, error) {
	var out []*mechops.Resource
	for _, r := range f.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == reqID && r.CodeState == CodeStatePending {
			out = append(out, r)
		}
	}
	sortResourcesByID(out)
	return out, nil
}

func (f *codeRequestFakeRepo) RemovePendingDrafts(_ context.Context, reqID uint64) (int, error) {
	n := 0
	for id, r := range f.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == reqID && r.CodeState == CodeStatePending {
			delete(f.resources, id)
			n++
		}
	}
	return n, nil
}

func (f *codeRequestFakeRepo) MaxResourceCodeSeq(_ context.Context, prefix string) (int, error) {
	return f.maxSeq[prefix], nil
}

func (f *codeRequestFakeRepo) QueryResourcesByCode(_ context.Context, domains []string, keyword string, includeLegacy bool, limit int) ([]*mechops.Resource, error) {
	out := []*mechops.Resource{}
	if strings.TrimSpace(keyword) == "" {
		return out, nil
	}
	low := strings.ToLower(keyword)
	for _, r := range f.resources {
		if len(domains) > 0 && !containsString(domains, r.Dom) {
			continue
		}
		hay := strings.ToLower(r.ResourceCode + " " + r.Name + " " + r.EquipPositionCode)
		if includeLegacy {
			hay += " " + strings.ToLower(r.LegacyCode)
		}
		if strings.Contains(hay, low) {
			out = append(out, r)
		}
	}
	sortResourcesByID(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// sortResourcesByID 让替身的返回顺序确定（真实现按 id asc）。
func sortResourcesByID(rows []*mechops.Resource) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j-1].ID > rows[j].ID; j-- {
			rows[j-1], rows[j] = rows[j], rows[j-1]
		}
	}
}

// codeRequestFakeResources 是 ResourceRepo 的最小替身（只实现守卫用到的方法）。
type codeRequestFakeResources struct {
	ResourceRepo
	byID            map[uint64]*mechops.Resource
	byCode          map[string]*mechops.Resource
	byLegacy        map[string]*mechops.Resource
	lifecycleWrites map[uint64]string
}

func newCodeRequestFakeResources() *codeRequestFakeResources {
	return &codeRequestFakeResources{
		byID: map[uint64]*mechops.Resource{}, byCode: map[string]*mechops.Resource{},
		byLegacy: map[string]*mechops.Resource{}, lifecycleWrites: map[uint64]string{},
	}
}

func (f *codeRequestFakeResources) add(r *mechops.Resource) *mechops.Resource {
	if r.ID == 0 {
		r.ID = uint64(len(f.byID) + 1)
	}
	f.byID[r.ID] = r
	if r.ResourceCode != "" {
		f.byCode[r.ResourceCode] = r
	}
	if r.LegacyCode != "" {
		f.byLegacy[r.LegacyCode] = r
	}
	return r
}

func (f *codeRequestFakeResources) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource %d", errs.ErrNotFound, id)
}

func (f *codeRequestFakeResources) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	if r, ok := f.byCode[code]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource code %s", errs.ErrNotFound, code)
}

// GetResourceByLegacyCode 是过渡期旧码反查（LegacyResourceLookup 可选能力）。
func (f *codeRequestFakeResources) GetResourceByLegacyCode(_ context.Context, code string) (*mechops.Resource, error) {
	if r, ok := f.byLegacy[code]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: legacy code %s", errs.ErrNotFound, code)
}

func (f *codeRequestFakeResources) SetLifecycleState(_ context.Context, id uint64, state string) error {
	r, ok := f.byID[id]
	if !ok {
		return fmt.Errorf("%w: resource %d", errs.ErrNotFound, id)
	}
	r.LifecycleState = state
	f.lifecycleWrites[id] = state
	return nil
}

func (f *codeRequestFakeResources) SetResourceRetired(_ context.Context, id uint64) error {
	if r, ok := f.byID[id]; ok {
		r.Status = mechops.StatusRetired
		r.Enabled = false
	}
	return nil
}

func (f *codeRequestFakeResources) UpdateResource(_ context.Context, r *mechops.Resource) error {
	f.byID[r.ID] = r
	return nil
}

func (f *codeRequestFakeResources) FieldVisibleResourceID(_ context.Context, resourceID uint64, userID string, doms []string) (bool, error) {
	r, ok := f.byID[resourceID]
	if !ok {
		return false, nil
	}
	if doms != nil && !containsString(doms, r.Dom) {
		return false, nil
	}
	if userID == "" {
		return false, nil
	}
	return normalizeScannedBy(r.LastScannedBy) == normalizeScannedBy(userID), nil
}

// codeRequestFakeSites 只实现编码查询要用的 AllSites。
type codeRequestFakeSites struct {
	SiteRepo
	sites []*mechops.Site
}

func (f *codeRequestFakeSites) AllSites(_ context.Context, domains []string) ([]*mechops.Site, error) {
	out := []*mechops.Site{}
	for _, s := range f.sites {
		if len(domains) > 0 && !containsString(domains, s.Dom) {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// codeRequestFakeCollect 是采集端口的替身（只实现 R-109-4 守卫用到的方法）。
type codeRequestFakeCollect struct {
	CollectRepo
	target *mechops.CollectTarget
}

func (f *codeRequestFakeCollect) GetProfile(_ context.Context, id uint64) (*mechops.CollectProfile, error) {
	return &mechops.CollectProfile{ID: id, ResourceType: "camera", Protocol: mechops.ProtocolICMP, IntervalSeconds: 60}, nil
}

func (f *codeRequestFakeCollect) GetTarget(_ context.Context, _ uint64) (*mechops.CollectTarget, error) {
	if f.target != nil {
		return f.target, nil
	}
	return nil, fmt.Errorf("%w: collect target", errs.ErrNotFound)
}

func (f *codeRequestFakeCollect) CreateTarget(_ context.Context, t *mechops.CollectTarget) error {
	f.target = t
	return nil
}

func (f *codeRequestFakeCollect) UpdateTargetEnabled(_ context.Context, _ uint64, _ bool) error {
	return nil
}

func (f *codeRequestFakeCollect) TargetsByResource(_ context.Context, _ uint64) ([]*mechops.CollectTarget, error) {
	return nil, nil
}

// codeRequestStatusFake 让详情里的状态段取不到（biz 已容错，留空即可）。
type codeRequestStatusFake struct{ StatusRepo }

func (f *codeRequestStatusFake) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

// --- 装配 -------------------------------------------------------------------

const (
	crDomA = "dom:1"
	crDomB = "dom:9"
)

// codeRequestHarness 是一套完整的依赖 + 直接可用的 scope 工厂。
type codeRequestHarness struct {
	svc     *Service
	repo    *codeRequestFakeRepo
	res     *codeRequestFakeResources
	admin   Scope
	section Scope
	viewer  Scope
	field   Scope
	other   Scope // 另一个中心的 S
}

func newCodeRequestHarness(t *testing.T) *codeRequestHarness {
	t.Helper()
	repo := newCodeRequestFakeRepo()
	res := newCodeRequestFakeResources()
	sites := &codeRequestFakeSites{sites: []*mechops.Site{
		{ID: 11, SiteCode: "ST-T01", NameZh: "蜀山隧道", Dom: crDomA, SectionCode: "SEC-1"},
		{ID: 12, SiteCode: "ST-T02", NameZh: "大阳垾隧道", Dom: crDomA, SectionCode: "SEC-1"},
	}}
	svc := New(Options{
		Config:       Config{Enabled: true},
		CodeRequests: repo,
		Resources:    res,
		Sites:        sites,
		Status:       &codeRequestStatusFake{},
	})
	return &codeRequestHarness{
		svc: svc, repo: repo, res: res,
		admin:   Scope{UserID: 100, UserName: "管理员", Role: RoleAdmin, Domains: []string{crDomA, crDomB}},
		section: Scope{UserID: 200, UserName: "路段管理员", Role: RoleSection, Domains: []string{crDomA}},
		viewer:  Scope{UserID: 300, UserName: "只读", Role: RoleViewer, Domains: []string{crDomA}},
		field:   Scope{UserID: 400, UserName: "技师", Role: RoleField, Domains: []string{crDomA}},
		other:   Scope{UserID: 500, UserName: "别的中心", Role: RoleSection, Domains: []string{crDomB}},
	}
}

// addResource 把一条资源同时放进两个替身（ResourceRepo 的与 CodeRequestRepo 的）：
// 守卫用例读前者（GetResource / SetLifecycleState），编码查询与旧码反查读后者
// （QueryResourcesByCode / ListCodeDrafts）。只放一个会让"查询命中 0 行"这类
// 假红出现，而那不是逻辑错、是夹具错。
func (h *codeRequestHarness) addResource(r *mechops.Resource) *mechops.Resource {
	if r.ID == 0 {
		r.ID = h.repo.nextResID
		h.repo.nextResID++
	}
	h.repo.resources[r.ID] = r
	return h.res.add(r)
}

// newDraftInDom 建一张指定中心的草稿（多中心 / 超管必须显式传 dom）。
func (h *codeRequestHarness) newDraftInDom(t *testing.T, sc Scope, dom string, qty int) *CodeRequestView {
	t.Helper()
	q := qty
	v, err := h.svc.CreateCodeRequest(context.Background(), sc, CodeRequestInput{
		Dom: dom, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "隧道通风扩容",
	})
	if err != nil {
		t.Fatalf("CreateCodeRequest: %v", err)
	}
	return v
}

// newDraft 建一张草稿（默认 XT5 / SB010 / ST-T01 / qty 条；dom 由 scope 派生）。
func (h *codeRequestHarness) newDraft(t *testing.T, sc Scope, qty int) *CodeRequestView {
	t.Helper()
	return h.newDraftInDom(t, sc, "", qty)
}

// --- AC-109-1：提交 → 通过 → 赋码 -------------------------------------------

func TestCodeRequestHappyPath(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	// ① 草稿：编号 CR-YYYYMMDD-0001，状态 draft，dom 由 scope 派生。
	draft := h.newDraft(t, h.section, 2)
	if draft.Status != CodeRequestDraft {
		t.Fatalf("新建状态 = %q, want draft", draft.Status)
	}
	if draft.Dom != crDomA {
		t.Errorf("dom = %q, want %q（S 只有本域，必须派生）", draft.Dom, crDomA)
	}
	if !strings.HasPrefix(draft.RequestNo, "CR-") || !strings.HasSuffix(draft.RequestNo, "-0001") {
		t.Errorf("单号 = %q, want CR-YYYYMMDD-0001", draft.RequestNo)
	}
	if len(draft.AssignedCodes) != 0 {
		t.Errorf("草稿期不该有赋码：%v", draft.AssignedCodes)
	}

	// ② 提交：建 2 条 pending 草稿。
	sub, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	if sub.Status != CodeRequestSubmitted {
		t.Fatalf("提交后状态 = %q, want submitted", sub.Status)
	}
	if sub.SubmittedAt == nil {
		t.Error("提交必须写 submitted_at（超时徽标的起点）")
	}
	// 提交时 pending 草稿 = qty（assigned_resource_ids 要等审批那一刻才落库：
	// 赋码后草稿不再是 pending，派生的写法在"通过之后回看"时永远拿到空数组）。
	if sub.PendingDrafts != 2 {
		t.Errorf("pending 草稿 = %d, want 2", sub.PendingDrafts)
	}
	if len(sub.AssignedResourceIDs) != 0 {
		t.Errorf("未审批不该有 assigned_resource_ids：%v", sub.AssignedResourceIDs)
	}
	if !containsString(sub.AllowedNext, CodeRequestApproved) {
		t.Errorf("submitted 的 allowed_next = %v，必须含 approved", sub.AllowedNext)
	}

	// ③ 审批：只 A 能批，且不能是申请人自己（这里 A 与 S 是两个人）。
	appr, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err != nil {
		t.Fatalf("ApproveCodeRequest: %v", err)
	}
	if appr.Status != CodeRequestApproved {
		t.Fatalf("审批后状态 = %q, want approved", appr.Status)
	}
	if len(appr.AssignedCodes) != 2 {
		t.Fatalf("赋码清单 = %v, want 2 个", appr.AssignedCodes)
	}
	for i, code := range appr.AssignedCodes {
		if !ValidateProvinceCode(code) {
			t.Errorf("第 %d 个码 %q 不合省标主码格式", i, code)
		}
		if IsPendingCode(code) {
			t.Errorf("赋出的码不该是占位码：%q", code)
		}
	}
	if appr.AssignedCodes[0] != "XT5-SB010-ST-T01-0001" || appr.AssignedCodes[1] != "XT5-SB010-ST-T01-0002" {
		t.Errorf("赋码 = %v, want …-0001/…-0002（同前缀从 1 顺延）", appr.AssignedCodes)
	}
	if appr.ApproverID == nil || *appr.ApproverID != h.admin.UserID {
		t.Errorf("approver_id = %v, want %d", appr.ApproverID, h.admin.UserID)
	}
	if appr.ApprovedAt == nil {
		t.Error("审批必须写 approved_at")
	}
	if len(appr.AssignedResourceIDs) != 2 {
		t.Errorf("assigned_resource_ids = %v, want 2 个（审批那一刻落库的凭据）", appr.AssignedResourceIDs)
	}
	if appr.PendingDrafts != 0 {
		t.Errorf("审批后 pending 草稿 = %d, want 0", appr.PendingDrafts)
	}
	// 草稿行：已赋码、省标字段回填、lifecycle 保持 planning。
	for _, a := range h.repo.lastAssignments {
		r := h.repo.resources[a.ResourceID]
		if r.CodeState != CodeStateApproved {
			t.Errorf("草稿 %d 未转 approved：%q", r.ID, r.CodeState)
		}
		if r.EquipNameCode != "SB010" || r.EquipPositionCode != "ST-T01" {
			t.Errorf("草稿 %d 省标码未回填：%+v", r.ID, r)
		}
		if r.EquipPosition == "" {
			t.Errorf("草稿 %d 的 equip_position（字典名）没回填", r.ID)
		}
		if r.LifecycleState != mechops.LifecyclePlanning {
			t.Errorf("草稿 %d lifecycle = %q, want 保持 planning", r.ID, r.LifecycleState)
		}
	}
	// ④ 已通过的单不能再批（状态机 409）。
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("重复审批 err = %v, want ErrCodeRequestState", err)
	}
}

// TestCodeRequestSequenceContinuesFromExistingCodes 断言 seq4 接在既有最大序号之后。
func TestCodeRequestSequenceContinuesFromExistingCodes(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.repo.maxSeq["XT5-SB010-ST-T01-"] = 41
	draft := h.newDraft(t, h.section, 2)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if want := []string{"XT5-SB010-ST-T01-0042", "XT5-SB010-ST-T01-0043"}; out.AssignedCodes[0] != want[0] || out.AssignedCodes[1] != want[1] {
		t.Errorf("赋码 = %v, want %v", out.AssignedCodes, want)
	}
}

// TestApproveRejectsExhaustedSeq 断言号段用尽 → 400（不绕回 0001）。
func TestApproveRejectsExhaustedSeq(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.repo.maxSeq["XT5-SB010-ST-T01-"] = MaxCodeSeq
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("号段用尽 err = %v, want errs.ErrInvalid（400）", err)
	}
}

// --- AC-109-2：驳回必填原因 + 改后重提 -------------------------------------

func TestCodeRequestRejectAndResubmit(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	// 空原因 → 400。
	if _, err := h.svc.RejectCodeRequest(ctx, h.admin, draft.ID, "   "); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("空原因 err = %v, want errs.ErrInvalid", err)
	}
	out, err := h.svc.RejectCodeRequest(ctx, h.admin, draft.ID, "位置码需按附录 B 核定")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if out.Status != CodeRequestRejected || out.RejectReason == "" {
		t.Fatalf("驳回后 = (%q, %q)", out.Status, out.RejectReason)
	}
	// 草稿保留 pending（不删）：改完重提时就地对齐，不会换号。
	if len(h.repo.resources) != 1 {
		t.Errorf("驳回后草稿被删了：剩 %d 条", len(h.repo.resources))
	}
	// rejected → submitted（改后重提）。
	if out.Status != CodeRequestRejected {
		t.Fatalf("状态不对：%q", out.Status)
	}
	if _, err := h.svc.UpdateCodeRequest(ctx, h.section, draft.ID, CodeRequestInput{Purpose: "按附录 B 改为大阳垾隧道"}); err != nil {
		t.Fatalf("update after reject: %v", err)
	}
	again, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if again.Status != CodeRequestSubmitted {
		t.Errorf("重提后状态 = %q, want submitted", again.Status)
	}
	// 已 submitted 的单不能再改（409）。
	if _, err := h.svc.UpdateCodeRequest(ctx, h.section, draft.ID, CodeRequestInput{Purpose: "偷偷改"}); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("submitted 还允许改：err = %v", err)
	}
}

// --- 四眼原则 / 角色 / 中心（三个 403 各测一条） ------------------------------

func TestApproveSelfApprovalForbidden(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// 申请人自己是 A：建单后由**本人**审批 → 403 CODE_SELF_APPROVAL。
	// A 被授权了两个中心，所以 dom 必须显式传（resolveWriteDom 不猜）。
	draft := h.newDraftInDom(t, h.admin, crDomA, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.admin, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if !errors.Is(err, ErrCodeSelfApproval) {
		t.Fatalf("自审 err = %v, want ErrCodeSelfApproval", err)
	}
	if !errors.Is(err, errs.ErrForbidden) {
		t.Errorf("四眼拒绝必须同时是 errs.ErrForbidden（403），got %v", err)
	}
}

func TestApproveRoleBeforeState(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	// ① 状态是 draft（本来就不允许审批，409）—— 但非 A 必须先拿到 403。
	_, err := h.svc.ApproveCodeRequest(ctx, h.section, draft.ID)
	if !errors.Is(err, ErrCodeApproveForbidden) {
		t.Fatalf("非 A 审批 err = %v, want ErrCodeApproveForbidden（先判角色）", err)
	}
	if errors.Is(err, ErrCodeRequestState) {
		t.Error("非 A 拿到的是状态错（409）—— 顺序写反了：会把他引去查状态而不是权限")
	}
	// ② 驳回同理。
	if _, err := h.svc.RejectCodeRequest(ctx, h.viewer, draft.ID, "x"); !errors.Is(err, ErrCodeApproveForbidden) {
		t.Errorf("非 A 驳回 err = %v, want ErrCodeApproveForbidden", err)
	}
	// ③ 字典版本新增同理（只有 A）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.section, CodeDictVersionInput{
		DictType: DictTypeEquName, AddedCodes: []DictEntry{{Code: "SB900", Name: "新设备"}},
	}); !errors.Is(err, ErrCodeApproveForbidden) {
		t.Errorf("非 A 加字典 err = %v, want ErrCodeApproveForbidden", err)
	}
}

func TestCodeRequestDomForbidden(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1) // 单在 dom:1
	// 另一个中心的 S 改/提交/取消 → 403 CODE_DOM_FORBIDDEN。
	if _, err := h.svc.UpdateCodeRequest(ctx, h.other, draft.ID, CodeRequestInput{Purpose: "越界"}); !errors.Is(err, ErrCodeDomForbidden) {
		t.Errorf("跨中心改 err = %v, want ErrCodeDomForbidden", err)
	}
	if _, err := h.svc.SubmitCodeRequest(ctx, h.other, draft.ID); !errors.Is(err, ErrCodeDomForbidden) {
		t.Errorf("跨中心提交 err = %v, want ErrCodeDomForbidden", err)
	}
	if _, err := h.svc.CancelCodeRequest(ctx, h.other, draft.ID); !errors.Is(err, ErrCodeDomForbidden) {
		t.Errorf("跨中心取消 err = %v, want ErrCodeDomForbidden", err)
	}
	// 读（详情）走既有的 requireDomain：也是 403，但走 audit 的 out_of_center。
	if _, err := h.svc.GetCodeRequest(ctx, h.other, draft.ID); !errors.Is(err, errs.ErrForbidden) {
		t.Errorf("跨中心读 err = %v, want errs.ErrForbidden", err)
	}
	// 列表：跨中心的单根本不在可见集里（不是 403，是空集）。
	if items, total, err := h.svc.ListCodeRequests(ctx, h.other, CodeRequestFilter{}); err != nil || total != 0 || len(items) != 0 {
		t.Errorf("跨中心列表 = (%d, %v), want 空集", total, err)
	}
	// dom 是筛选不是授权：指定别的中心 → 空集。
	if items, total, err := h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{Dom: crDomB}); err != nil || total != 0 || len(items) != 0 {
		t.Errorf("伪造 dom 筛选 = (%d, %v), want 空集", total, err)
	}
}

// --- O-10（UAT-07 B）：建单的 dom 派生 ----------------------------------------
//
// 47 灰度的实测形状：验收 S `acc.section@ongrid.local` 的平台组织被授权**两个**
// 中心（dom:1 = member、dom:2 = mechops_section），而她的 mechops 角色只在前者
// 之外的唯一一个中心上。resolveWriteDom 只认 singleCentre（len(Domains)==1），
// 于是 Web 表单（从不传 dom）建单必 400。
//
// 这组用例把新的派生口径钉住，同时把三条**必须不变**的边界一起钉住：
// 超管 / 多角色中心 / 角色中心越界 —— 三者仍 400，且文案还是 resolveWriteDom
// 那一句（前端按文案兜底提示，不能换字）。

func TestCreateCodeRequestDomResolution(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()

	// 验收 S 的形状：Domains 两个中心，MechopsRoles 只有 dom:9 一个非空角色。
	sectionTwoCentres := Scope{
		UserID: 600, UserName: "验收 S", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomB: RoleSection},
	}
	// 超管：AllDomains（A 的平台 admin）。
	superuser := Scope{
		UserID: 1, UserName: "平台管理员", Role: RoleAdmin,
		Domains: []string{crDomA, crDomB}, IsSuperuser: true,
	}
	// 两个中心都有 mechops 角色（不同角色）→ 派生不出。
	mixedRoles := Scope{
		UserID: 601, UserName: "混合角色", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomA: RoleSection, crDomB: RoleViewer},
	}
	// 角色值为空串 = 没有角色（手工造的 Scope 可能是脏的）。
	emptyRole := Scope{
		UserID: 602, UserName: "空角色", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomA: ""},
	}
	// 唯一的角色中心**不在**授权中心里：domAllowed 那条过滤让它派生不出
	// （否则会派生出一个 requireCodeCentre 必然拒绝的中心 → 400 变 403）。
	roleOutsideDomains := Scope{
		UserID: 603, UserName: "角色中心未授权", Role: "member",
		Domains:      []string{crDomA, crDomB, "dom:10"},
		MechopsRoles: map[string]string{"dom:404": RoleSection},
	}

	cases := []struct {
		name     string
		sc       Scope
		reqDom   string
		wantDom  string
		wantErr  error
		wantText string
	}{
		{
			name: "S 双中心授权但只有一个 mechops 角色中心 → 自动派生该中心",
			sc:   sectionTwoCentres, reqDom: "", wantDom: crDomB,
		},
		{
			// QA-1 之后，显式路径只接受"本组织**且**在该中心有 A/S 角色"的中心。
			// 这条用例钉的是「显式路径不经派生、原样采用」：传 crDomB（它有角色的
			// 那个中心）→ 原样落库，不会被派生逻辑改写成别的值。
			name: "S 显式传有角色的中心 → 原样采用（显式路径一字未改）",
			sc:   sectionTwoCentres, reqDom: crDomB, wantDom: crDomB,
		},
		{
			// QA-1 收紧（docs/15 §2）：「Domains 里在」不等于「能写」。这个人组织上
			// 属于 crDomA（member），但 mechops 角色只在 crDomB —— 显式传 crDomA
			// 现在必须是 403，而不是靠"域内"混进写面。
			name: "S 显式传组织内但无写角色的中心 → 403（QA-1）",
			sc:   sectionTwoCentres, reqDom: crDomA,
			wantErr: errs.ErrForbidden, wantText: "没有机电运维写角色",
		},
		{
			name: "S 显式传越权中心 → 403（不因为没有别的中心就放行）",
			sc:   sectionTwoCentres, reqDom: "dom:404", wantErr: errs.ErrForbidden,
		},
		{
			name: "超管不带 dom → 仍 400（AllDomains 不参与派生）",
			sc:   superuser, reqDom: "", wantErr: errs.ErrInvalid, wantText: "dom is required",
		},
		{
			name: "多角色中心不带 dom → 仍 400（不替人挑一个）",
			sc:   mixedRoles, reqDom: "", wantErr: errs.ErrInvalid, wantText: "dom is required",
		},
		{
			name: "角色值为空串不算角色 → 仍 400",
			sc:   emptyRole, reqDom: "", wantErr: errs.ErrInvalid, wantText: "dom is required",
		},
		{
			name: "唯一角色中心不在授权范围内 → 仍 400（不是 403）",
			sc:   roleOutsideDomains, reqDom: "", wantErr: errs.ErrInvalid, wantText: "dom is required",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := 1
			v, err := h.svc.CreateCodeRequest(ctx, c.sc, CodeRequestInput{
				Dom: c.reqDom, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
				EquPositionCode: "ST-T01", Qty: &q, Purpose: "隧道通风扩容",
			})
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				if c.wantText != "" && !strings.Contains(err.Error(), c.wantText) {
					t.Errorf("err 文案 = %q, 必须仍含 %q（前端按文案兜底提示）", err.Error(), c.wantText)
				}
				if v != nil {
					t.Errorf("失败路径不该返回视图：%+v", v)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateCodeRequest: %v", err)
			}
			if v.Dom != c.wantDom {
				t.Errorf("dom = %q, want %q", v.Dom, c.wantDom)
			}
			// sys_org 缺省跟 dom 走（派生出的中心必须一路写进单子，否则列表按
			// 中心筛不出来）。
			if v.SysOrg != c.wantDom {
				t.Errorf("sys_org = %q, want %q", v.SysOrg, c.wantDom)
			}
		})
	}
}

// TestCreateCodeRequestUpdateKeepsDom 确认"编辑不改中心"：
// PATCH 不读请求体里的 dom（resolveCodeRequestDom 只在建单路径上），
// 所以 S 在双中心组织下编辑自己中心的单不会被 400 拦下。
func TestCreateCodeRequestUpdateKeepsDom(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	sc := Scope{
		UserID: 600, UserName: "验收 S", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomB: RoleSection},
	}
	draft := h.newDraftInDom(t, sc, "", 1) // 不带 dom：由唯一角色中心派生
	if draft.Dom != crDomB {
		t.Fatalf("建单 dom = %q, want %q", draft.Dom, crDomB)
	}
	out, err := h.svc.UpdateCodeRequest(ctx, sc, draft.ID, CodeRequestInput{Purpose: "改用途"})
	if err != nil {
		t.Fatalf("UpdateCodeRequest: %v", err)
	}
	if out.Dom != crDomB {
		t.Errorf("编辑后 dom = %q, want %q（中心是建单时的事实，不随编辑改）", out.Dom, crDomB)
	}
	if out.Purpose != "改用途" {
		t.Errorf("编辑后 purpose = %q", out.Purpose)
	}
}

// --- AC-109-5：字典 ---------------------------------------------------------

func TestSubmitDictMissing(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	q := 1
	// 位置码 ST-XX9 不在字典（也不在基线）里。
	draft, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-XX9", Qty: &q,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("未入字典提交 err = %v, want ErrCodeDictMissing", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("CODE_DICT_MISSING 必须是 400（errs.ErrInvalid），got %v", err)
	}
	// data 里要带候选（只说"这个码不认"会让人去猜是拼错还是字典没录）。
	var missing *codeDictMissingError
	if !errors.As(err, &missing) || len(missing.Missing) != 1 {
		t.Fatalf("err 里没带 missing 明细：%v", err)
	}
	if missing.Missing[0].Field != "equ_position_code" || missing.Missing[0].Value != "ST-XX9" {
		t.Errorf("missing[0] = %+v", missing.Missing[0])
	}
	if !containsString(missing.Missing[0].Candidates, "ST-T01") {
		t.Errorf("candidates 缺基线位置码：%v", missing.Missing[0].Candidates)
	}
	// 失败时状态必须还是 draft（没有半边提交）。
	fresh, _ := h.repo.GetCodeRequest(ctx, draft.ID)
	if fresh.Status != CodeRequestDraft {
		t.Errorf("提交失败后状态 = %q, want draft", fresh.Status)
	}
	// 未生效的字典版本里的码**不可用**（R-109-6）。
	future := time.Now().Add(24 * time.Hour)
	if err := h.repo.CreateDictVersion(ctx, &mechops.CodeDictVersion{
		DictType: DictTypeEquPosition, Version: "v2",
		AddedCodesJSON: DictEntriesJSON([]DictEntry{{Code: "ST-NEW1", Name: "未来站点"}}),
		EffectiveAt:    future,
	}); err != nil {
		t.Fatalf("create version: %v", err)
	}
	draft2, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机", EquPositionCode: "ST-NEW1", Qty: &q,
	})
	if err != nil {
		t.Fatalf("create 2: %v", err)
	}
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft2.ID); !errors.Is(err, ErrCodeDictMissing) {
		t.Errorf("未生效版本里的码被接受了：err = %v", err)
	}
}

func TestAddCodeDictVersionDuplicateAndConflict(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// ① 与基础字典重复 → 409 CODE_DICT_DUPLICATE。
	_, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, AddedCodes: []DictEntry{{Code: "SB010", Name: "重复的"}},
	})
	if !errors.Is(err, ErrCodeDictDuplicate) {
		t.Fatalf("重复条目 err = %v, want ErrCodeDictDuplicate", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("CODE_DICT_DUPLICATE 必须是 409，got %v", err)
	}
	// ② 乐观锁：expected_version 与当前不一致 → 409 CODE_DICT_VERSION_CONFLICT。
	_, err = h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, ExpectedVersion: "v7",
		AddedCodes: []DictEntry{{Code: "SB900", Name: "新增设备"}},
	})
	if !errors.Is(err, ErrCodeDictVersionConflict) {
		t.Fatalf("乐观锁 err = %v, want ErrCodeDictVersionConflict", err)
	}
	var conflict *codeDictVersionConflictError
	if errors.As(err, &conflict) {
		if conflict.Expected != "v7" || conflict.Current != "" {
			t.Errorf("冲突明细 = %+v（data 要带 expected/current）", conflict)
		}
	}
	// ③ 正常追加：v1（没有历史版本 → 从 v1 起）。
	v1, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, AddedCodes: []DictEntry{{Code: "SB900", Name: "新增设备"}},
		Remark: "首次新增",
	})
	if err != nil {
		t.Fatalf("add version: %v", err)
	}
	if v1.Version != "v1" {
		t.Errorf("第一版 = %q, want v1", v1.Version)
	}
	if v1.OwnerID != h.admin.UserID {
		t.Errorf("owner_id = %d, want %d", v1.OwnerID, h.admin.UserID)
	}
	// ④ 第二版：带 expected_version=v1 → v2。
	v2, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, ExpectedVersion: "v1",
		AddedCodes: []DictEntry{{Code: "SB901", Name: "再新增"}},
	})
	if err != nil {
		t.Fatalf("add v2: %v", err)
	}
	if v2.Version != "v2" {
		t.Errorf("第二版 = %q, want v2", v2.Version)
	}
	// ⑤ 与**历史版本**重复也要拒（查重连历史一起看）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, AddedCodes: []DictEntry{{Code: "SB900", Name: "重复历史"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("与历史版本重复 err = %v, want ErrCodeDictDuplicate", err)
	}
	// ⑥ 同一次 payload 内部自重复也要拒。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType:   DictTypeEquName,
		AddedCodes: []DictEntry{{Code: "SB902", Name: "a"}, {Code: "SB902", Name: "b"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("payload 内自重复 err = %v, want ErrCodeDictDuplicate", err)
	}
	// ⑦ 非法 dict_type / 空条目 → 400。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: "equ_unknown", AddedCodes: []DictEntry{{Code: "X1", Name: "x"}},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("非法 dict_type err = %v, want errs.ErrInvalid", err)
	}
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{DictType: DictTypeEquName}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("空 added_codes err = %v, want errs.ErrInvalid", err)
	}
	// ⑧ 列表按 scope 可读（A/D/S/V 都持 types:list）。
	items, err := h.svc.ListCodeDictVersions(ctx, h.viewer, DictTypeEquName)
	if err != nil {
		t.Fatalf("list versions: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("equ_name 版本 = %d 条, want 2", len(items))
	}
}

// --- AC-109-3：pending 草稿的三处守卫 ---------------------------------------

func TestPendingDraftCannotEnterInService(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	reqID := uint64(77)
	pending := h.addResource(&mechops.Resource{
		ResourceCode: PendingCodeOf("CR-20261217-0001", 1), Name: "草稿",
		ResourceType: "SB010", Dom: crDomA, SiteCode: "ST-T01", SectionCode: "SEC-1",
		LifecycleState: mechops.LifecyclePlanning,
		CodeState:      CodeStatePending, CodeRequestID: &reqID,
	})
	// planning → in_service：409 CODE_NOT_APPROVED（判在迁移表之前）。
	_, err := h.svc.SetResourceLifecycle(ctx, h.section, pending.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleInService,
	})
	if !errors.Is(err, ErrCodeNotApproved) {
		t.Fatalf("pending 进在役 err = %v, want ErrCodeNotApproved", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("CODE_NOT_APPROVED 必须是 409，got %v", err)
	}
	var na *codeNotApprovedError
	if errors.As(err, &na) {
		if na.ResourceID != pending.ID || na.RequestID != reqID {
			t.Errorf("守卫明细 = %+v（要带 resource_id 与 request_id）", na)
		}
		if !strings.Contains(na.Error(), CodeNotApprovedMessage) {
			t.Errorf("文案不含固定句：%q", na.Error())
		}
	} else {
		t.Errorf("err 里没带结构化明细：%v", err)
	}
	// planning → purchased **仍然允许**（草稿可以先采购）。
	if _, err := h.svc.SetResourceLifecycle(ctx, h.section, pending.ID, LifecycleInput{
		LifecycleState: mechops.LifecyclePurchased,
	}); err != nil {
		t.Fatalf("planning → purchased 被挡了：%v", err)
	}
	// 已赋码的资源不受这条守卫影响（存量流程零变化）。
	approved := h.addResource(&mechops.Resource{
		ResourceCode: "CAM-701", Name: "老设备", ResourceType: "camera", Dom: crDomA,
		SiteCode: "ST-T01", SectionCode: "SEC-1",
		LifecycleState: mechops.LifecycleInstalled, CodeState: CodeStateApproved,
	})
	if _, err := h.svc.SetResourceLifecycle(ctx, h.section, approved.ID, LifecycleInput{
		LifecycleState: mechops.LifecycleInService,
	}); err != nil {
		t.Fatalf("已赋码资源进在役被挡了：%v", err)
	}
}

func TestPendingDraftCannotCreateCollectTarget(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	reqID := uint64(88)
	pending := h.addResource(&mechops.Resource{
		ResourceCode: PendingCodeOf("CR-20261217-0002", 1), Name: "草稿",
		ResourceType: "camera", Dom: crDomA,
		SiteCode: "ST-T01", SectionCode: "SEC-1",
		LifecycleState: mechops.LifecyclePlanning, CodeState: CodeStatePending, CodeRequestID: &reqID,
	})
	// 采集端口未装配时，CreateCollectTarget 会在取 profile 前就失败 —— 这里只验证
	// "在拿到资源之后、真正建目标之前"这条守卫会拒，所以给一个最小 collect 替身。
	h.svc.dep.Collect = &codeRequestFakeCollect{}
	target := &mechops.CollectTarget{ProfileID: 1, EdgeID: 1, ResourceID: &pending.ID}
	_, err := h.svc.CreateCollectTarget(ctx, h.section, target)
	if !errors.Is(err, ErrCodeNotApproved) {
		t.Fatalf("pending 建采集目标 err = %v, want ErrCodeNotApproved", err)
	}
	// 启用一个指向 pending 资源的目标同样被拒（停用不拒）。
	h.svc.dep.Collect = &codeRequestFakeCollect{target: &mechops.CollectTarget{
		ID: 1, ProfileID: 1, EdgeID: 1, ResourceID: &pending.ID, Enabled: false,
	}}
	if _, err := h.svc.SetCollectTargetEnabled(ctx, h.section, 1, true); !errors.Is(err, ErrCodeNotApproved) {
		t.Errorf("启用 pending 的目标 err = %v, want ErrCodeNotApproved", err)
	}
	// 停用不拒（方向相反：挡住停用会让运维连"先别采"都做不到）。
	if _, err := h.svc.SetCollectTargetEnabled(ctx, h.section, 1, false); err != nil {
		t.Errorf("停用 pending 的目标被误拒：%v", err)
	}
}

// --- AC-109-6：查询与导出 ---------------------------------------------------

func TestQueryCodesDomainFilterAndMiss(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.addResource(&mechops.Resource{
		ID: 11, ResourceCode: "XT5-SB010-ST-T01-0001", Name: "蜀山 1 号风机",
		ResourceType: "fan", Dom: crDomA, SiteID: 11, EquipPositionCode: "ST-T01",
		LifecycleState: mechops.LifecycleInService, Status: mechops.StatusOnline,
		CodeState: CodeStateApproved, LegacyCode: "FAN-001",
	})
	h.addResource(&mechops.Resource{
		ID: 12, ResourceCode: "XT5-SB010-ST-T01-0002", Name: "蜀山 2 号风机",
		ResourceType: "fan", Dom: crDomB, SiteID: 11, EquipPositionCode: "ST-T01",
		LifecycleState: mechops.LifecycleInService, Status: mechops.StatusOffline,
		CodeState: CodeStateApproved,
	})
	// ① 空关键字 → 空列表（不是整张台账）。
	if rows, err := h.svc.QueryCodes(ctx, h.admin, CodeQueryInput{Keyword: "  "}); err != nil || len(rows) != 0 {
		t.Errorf("空关键字 = (%d, %v), want 空", len(rows), err)
	}
	// ② 命中：带 format_ok / exists / 站点名 / std_status。
	rows, err := h.svc.QueryCodes(ctx, h.admin, CodeQueryInput{Keyword: "蜀山"})
	if err != nil {
		t.Fatalf("QueryCodes: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("命中 = %d 行, want 2", len(rows))
	}
	for _, row := range rows {
		if !row.FormatOK || !row.Exists {
			t.Errorf("行 %+v 应为 format_ok + exists", row)
		}
		if row.SiteName != "蜀山隧道" {
			t.Errorf("site_name = %q, want 蜀山隧道", row.SiteName)
		}
		if row.ResourceID == 12 && row.StdStatus != StdStatusFault {
			t.Errorf("离线设备的 std_status = %q, want 2", row.StdStatus)
		}
		if row.ResourceID == 11 && row.StdStatus != StdStatusNormal {
			t.Errorf("在线设备的 std_status = %q, want 1", row.StdStatus)
		}
	}
	// ③ 域过滤：S 只看本域。
	rows, err = h.svc.QueryCodes(ctx, h.section, CodeQueryInput{Keyword: "蜀山"})
	if err != nil {
		t.Fatalf("QueryCodes(section): %v", err)
	}
	if len(rows) != 1 || rows[0].ResourceID != 11 {
		t.Errorf("域过滤后 = %+v, want 只剩 dom:1 那条", rows)
	}
	// ④ 指定的 dom 越权 → 空集（不是 403，也不是忽略）。
	rows, err = h.svc.QueryCodes(ctx, h.section, CodeQueryInput{Keyword: "蜀山", Dom: crDomB})
	if err != nil || len(rows) != 0 {
		t.Errorf("伪造 dom = (%d, %v), want 空集", len(rows), err)
	}
	// ⑤ 无命中 → **单行 exists=false**（不是空列表）。
	rows, err = h.svc.QueryCodes(ctx, h.section, CodeQueryInput{Keyword: "XT5-SB099-ST-T01-0009"})
	if err != nil {
		t.Fatalf("miss query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("无命中 = %d 行, want 恰好 1 行 exists=false", len(rows))
	}
	if rows[0].Exists {
		t.Error("无命中的那一行 exists 必须是 false")
	}
	if !rows[0].FormatOK {
		t.Error("关键字本身是合法主码 → format_ok 必须 true（面板据此提示「格式对但没赋出去」）")
	}
	if rows[0].Name != "—" || rows[0].SiteName != "—" {
		t.Errorf("无命中行的占位 = (%q, %q), want 「—」", rows[0].Name, rows[0].SiteName)
	}
	// ⑥ 旧码：不开 include_legacy 搜不到，开了才搜到，且打 legacy_matched。
	if rows, _ := h.svc.QueryCodes(ctx, h.admin, CodeQueryInput{Keyword: "FAN-001"}); len(rows) != 1 || rows[0].Exists {
		t.Errorf("不开 include_legacy 不该命中旧码：%+v", rows)
	}
	rows, err = h.svc.QueryCodes(ctx, h.admin, CodeQueryInput{Keyword: "FAN-001", IncludeLegacy: true})
	if err != nil || len(rows) != 1 || !rows[0].Exists || !rows[0].LegacyMatched {
		t.Fatalf("include_legacy 命中 = %+v (%v)", rows, err)
	}
}

func TestExportCodesPermission(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// V 与 F 都没有导出权（P0-3.1 同族）。
	for _, sc := range []Scope{h.viewer, h.field} {
		if _, err := h.svc.ExportCodes(ctx, sc, CodeQueryInput{Keyword: "蜀山"}); !errors.Is(err, ErrCodeExportForbidden) {
			t.Errorf("角色 %q 导出 err = %v, want ErrCodeExportForbidden", sc.Role, err)
		}
	}
	// A / S 可以导（路由守卫 resources:export 的第二道）。
	if _, err := h.svc.ExportCodes(ctx, h.admin, CodeQueryInput{Keyword: "蜀山"}); err != nil {
		t.Errorf("管理员导出失败：%v", err)
	}
}

// --- 取消 / 列表派生 --------------------------------------------------------

func TestCancelRemovesPendingDrafts(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if len(h.repo.resources) != 2 {
		t.Fatalf("草稿 = %d 条, want 2", len(h.repo.resources))
	}
	out, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if out.Status != CodeRequestCancelled {
		t.Errorf("取消后状态 = %q, want cancelled", out.Status)
	}
	if len(h.repo.resources) != 0 {
		t.Errorf("取消后仍有 %d 条 pending 草稿（台账里会留僵尸行）", len(h.repo.resources))
	}
	// cancelled 是终态：不能再提交。
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("cancelled 再提交 err = %v, want ErrCodeRequestState", err)
	}
	// 已通过的单不能取消（approved 无出边）。
	draft2 := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft2.ID); err != nil {
		t.Fatalf("submit 2: %v", err)
	}
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft2.ID); err != nil {
		t.Fatalf("approve 2: %v", err)
	}
	if _, err := h.svc.CancelCodeRequest(ctx, h.section, draft2.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("取消已赋码的单 err = %v, want ErrCodeRequestState", err)
	}
}

func TestListCodeRequestsOverdueDerived(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	// 把 submitted_at 挪到 3 天前 → overdue=true（建议稿 Q70：2 个自然日）。
	old := time.Now().Add(-72 * time.Hour)
	h.repo.requests[draft.ID].SubmittedAt = &old
	items, total, err := h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("list = (%d, %v)", total, err)
	}
	if !items[0].Overdue {
		t.Error("submit 3 天的单没有 overdue=true")
	}
	// 刚提交的不超时；已通过的不再挂超时徽标。
	fresh := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, fresh.ID); err != nil {
		t.Fatalf("submit fresh: %v", err)
	}
	items, _, _ = h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{Status: CodeRequestSubmitted})
	for _, it := range items {
		if it.ID == fresh.ID && it.Overdue {
			t.Error("刚提交的单不该 overdue")
		}
	}
	if _, _, err := h.svc.ListCodeRequests(ctx, h.section, CodeRequestFilter{Status: "bogus"}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("非法 status err = %v, want errs.ErrInvalid", err)
	}
}

// --- T-64：旧码反查（扫码双读） ----------------------------------------------

func TestGetResourceByCodeFallsBackToLegacy(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.addResource(&mechops.Resource{
		ID: 21, ResourceCode: "XT5-SB010-ST-T01-0001", LegacyCode: "CAM-701",
		Name: "换了码的摄像机", ResourceType: "camera", Dom: crDomA,
		SiteCode: "ST-T01", SectionCode: "SEC-1",
		LifecycleState: mechops.LifecycleInService, Status: mechops.StatusOnline,
		CodeState: CodeStateApproved,
	})
	// 主码命中：legacy_matched 必须是 false（否则旧码提示会误报）。
	detail, err := h.svc.GetResourceByCode(ctx, h.admin, "XT5-SB010-ST-T01-0001")
	if err != nil {
		t.Fatalf("主码命中失败：%v", err)
	}
	if detail.LegacyMatched {
		t.Error("主码命中被标成 legacy_matched")
	}
	if detail.StdStatus == "" {
		t.Error("详情必须带 std_status（派生只读）")
	}
	if detail.CodeState != CodeStateApproved {
		t.Errorf("详情 code_state = %q", detail.CodeState)
	}
	// 旧码命中：legacy_matched=true，且拿到同一台设备。
	detail, err = h.svc.GetResourceByCode(ctx, h.admin, "CAM-701")
	if err != nil {
		t.Fatalf("旧码反查失败：%v", err)
	}
	if !detail.LegacyMatched {
		t.Error("旧码命中没有标 legacy_matched（前端无法提示「已换码」）")
	}
	if detail.ID != 21 {
		t.Errorf("旧码命中的设备 id = %d, want 21", detail.ID)
	}
	// 两次都没命中 → 404（不是 200 空行）。
	if _, err := h.svc.GetResourceByCode(ctx, h.admin, "NOPE-1"); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("未命中 err = %v, want errs.ErrNotFound", err)
	}
}

// --- 端口未装配 -------------------------------------------------------------

func TestCodeRequestNotWired(t *testing.T) {
	svc := New(Options{Config: Config{Enabled: true}})
	sc := Scope{UserID: 1, Role: RoleAdmin}
	if _, _, err := svc.ListCodeRequests(context.Background(), sc, CodeRequestFilter{}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("未装配 err = %v, want errs.ErrNotWiredYet（501，不是空列表）", err)
	}
	if _, err := svc.QueryCodes(context.Background(), sc, CodeQueryInput{Keyword: "x"}); !errors.Is(err, errs.ErrNotWiredYet) {
		t.Errorf("未装配查询 err = %v, want errs.ErrNotWiredYet", err)
	}
}

// --- QA-1：requireCodeCentre 的两步判据（中心 + 该中心的写角色） ---------------

// TestRequireCodeCentreRoles 是 `requireCodeCentre` 的表驱动四组（docs/15 §2.4）：
//
//	① 越界（不在 Domains 里）        → 403 + out_of_center + 越界文案
//	② 域内但没有 mechops 写角色      → 403 + out_of_center + 「没有写角色」文案
//	③ 域内是 V（只读）               → 403（本轮按主理人裁定取 {A, S}，不留口子）
//	④ 超管 + 有域 S/A                → 通过
//
// 两条 403 文案**必须不同**：越界该"换中心"，无角色该"找该中心管理员要角色"——
// 下一步动作不同，文案就不能合并。错误码与 deny_code 都不新增。
func TestRequireCodeCentreRoles(t *testing.T) {
	// 一个"组织上属于两个中心、mechops 角色只在 dom:9"的 S（47 上的验收形状）。
	sectionOnlyInB := Scope{
		UserID: 600, UserName: "验收 S", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomB: RoleSection},
	}
	// 同一个中心里是 V：有角色、但不能写（QA-1 收紧掉的那一格）。
	viewerInA := Scope{
		UserID: 601, UserName: "混角色", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomA: RoleViewer, crDomB: RoleSection},
	}
	// 单角色回退：MechopsRoles 为空 → RoleIn 回退 Scope.Role（老 scope / H5 令牌）。
	singleRoleA := Scope{UserID: 602, UserName: "单角色 A", Role: RoleAdmin, Domains: []string{crDomA}}

	cases := []struct {
		name     string
		sc       Scope
		dom      string
		wantErr  bool
		wantText string
	}{
		{"① 越界：不在 Domains 里 → 403 越界文案", sectionOnlyInB, "dom:404", true, "只能操作本中心"},
		{"② 域内但无 mechops 写角色 → 403 无角色文案", sectionOnlyInB, crDomA, true, "没有机电运维写角色"},
		{"③ 域内是 V（只读）→ 403（本轮口径 {A, S}）", viewerInA, crDomA, true, "没有机电运维写角色"},
		{"④ 域内是 A → 通过", singleRoleA, crDomA, false, ""},
		{"④ 域内是 S → 通过", sectionOnlyInB, crDomB, false, ""},
		{"④ 域内是 A（显式 MechopsRoles）→ 通过", Scope{
			UserID: 603, Role: "member", Domains: []string{crDomA},
			MechopsRoles: map[string]string{crDomA: RoleAdmin},
		}, crDomA, false, ""},
		{"④ 超管跨域 → 通过（IsSuperuser 豁免）", Scope{
			UserID: 1, UserName: "平台管理员", Role: RoleAdmin,
			Domains: []string{crDomA}, IsSuperuser: true,
		}, crDomB, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := requireCodeCentre(c.sc, c.dom, "12")
			if !c.wantErr {
				if err != nil {
					t.Fatalf("requireCodeCentre = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("requireCodeCentre = nil, want 403")
			}
			if !errors.Is(err, errs.ErrForbidden) {
				t.Errorf("err = %v, want errs.ErrForbidden（403）", err)
			}
			// 复用同一类型与同一个业务码：deny_code 闭集不扩，客户端错误码不新增。
			if !errors.Is(err, ErrCodeDomForbidden) {
				t.Errorf("err = %v, want ErrCodeDomForbidden", err)
			}
			var fe *codeForbiddenError
			if !errors.As(err, &fe) {
				t.Fatalf("err = %v, want *codeForbiddenError", err)
			}
			if fe.Sentinel != ErrCodeDomForbidden {
				t.Errorf("Sentinel = %v, want ErrCodeDomForbidden", fe.Sentinel)
			}
			if fe.Code != DenyOutOfCenter {
				t.Errorf("deny_code = %q, want %q（闭集不扩第 6 值）", fe.Code, DenyOutOfCenter)
			}
			if fe.Center != c.dom {
				t.Errorf("center = %q, want %q", fe.Center, c.dom)
			}
			if fe.TargetType != TargetCodeRequest || fe.TargetID != "12" {
				t.Errorf("target = %s/%s, want %s/12", fe.TargetType, fe.TargetID, TargetCodeRequest)
			}
			if !strings.Contains(fe.Message, c.wantText) {
				t.Errorf("message = %q, 必须含 %q（两分支的下一步动作不同）", fe.Message, c.wantText)
			}
			// Deny() 是审计 8 字段的提取契约。
			info := fe.Deny()
			if info.Code != DenyOutOfCenter || info.Center != c.dom {
				t.Errorf("Deny() = %+v, want out_of_center / center=%s", info, c.dom)
			}
		})
	}
}

// TestCreateCodeRequestDeniesViewerCentre 钉住 QA-1 对**写路径**的端到端效果：
// 在 A 中心是 V、B 中心是 S 的账号，显式在 A 建单必须 403 且一条都没落库。
func TestCreateCodeRequestDeniesViewerCentre(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	sc := Scope{
		UserID: 601, UserName: "混角色", Role: "member",
		Domains:      []string{crDomA, crDomB},
		MechopsRoles: map[string]string{crDomA: RoleViewer, crDomB: RoleSection},
	}
	q := 1
	_, err := h.svc.CreateCodeRequest(ctx, sc, CodeRequestInput{
		Dom: crDomA, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "隧道通风扩容",
	})
	if !errors.Is(err, ErrCodeDomForbidden) {
		t.Fatalf("err = %v, want ErrCodeDomForbidden（V 中心不能建单）", err)
	}
	var fe *codeForbiddenError
	if !errors.As(err, &fe) || fe.Code != DenyOutOfCenter {
		t.Errorf("err = %v, want *codeForbiddenError{out_of_center}", err)
	}
	if len(h.repo.requests) != 0 {
		t.Errorf("403 之后不该有申请单落库，got %d 张", len(h.repo.requests))
	}
	// 同一账号在 B 中心（S）照常能建 —— 收紧的是"A 中心"，不是"这个账号"。
	if _, err := h.svc.CreateCodeRequest(ctx, sc, CodeRequestInput{
		Dom: crDomB, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: &q, Purpose: "隧道通风扩容",
	}); err != nil {
		t.Fatalf("B 中心（S）建单失败：%v", err)
	}
}

// --- 并发重试：取号撞唯一键 → 重取号重试（docs/15 §5.5） ---------------------

// crPrefixOf 是这三张单共用的主码前缀（XT5 / SB010 / ST-T01）。
const crPrefix = "XT5-SB010-ST-T01-"

// TestApproveRetriesOnCodeSeqConflict：撞键一次后成功 —— 重取号，最终码是新一轮的号。
func TestApproveRetriesOnCodeSeqConflict(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2) // 两条草稿
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 第一轮取号前：同前缀已有 0003 → 这一轮会拿 0004/0005。
	h.repo.maxSeq[crPrefix] = 3
	// 第一轮赋值撞键（并发的那张单先落了 0004）。onAssign 模拟"别人抢到号"：
	// 把 maxSeq 推到 7 —— 第二轮必须重新读号拿到 0008/0009，而不是拿旧的 0004。
	h.repo.assignErrQueue = []error{fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)}
	h.repo.onAssign = func(call int) {
		if call == 1 {
			h.repo.maxSeq[crPrefix] = 7
		}
	}

	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err != nil {
		t.Fatalf("ApproveCodeRequest: %v（撞键一次后应重取号成功）", err)
	}
	if h.repo.assignCalls != 2 {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want 2（第一轮撞键 + 第二轮成功）", h.repo.assignCalls)
	}
	want := []string{crPrefix + "0008", crPrefix + "0009"}
	if len(out.AssignedCodes) != 2 || out.AssignedCodes[0] != want[0] || out.AssignedCodes[1] != want[1] {
		t.Errorf("assigned_codes = %v, want %v（必须重取号，不能拿旧号再撞一次）", out.AssignedCodes, want)
	}
	if out.Status != CodeRequestApproved {
		t.Errorf("status = %q, want approved", out.Status)
	}
	// 最后一次落库的入参就是最终那批码（替身的 lastAssignments 只在成功轮被覆盖）。
	if len(h.repo.lastAssignments) != 2 || h.repo.lastAssignments[0].Code != want[0] {
		t.Errorf("lastAssignments = %+v, want 第二轮的两个码", h.repo.lastAssignments)
	}
}

// TestApproveGivesUpAfterMaxAttempts：连续撞键 → 试满 approveAssignAttempts 后
// 返回 ErrCodeSeqConflict（409）。次数从常量读，不写死（r51 定案是 5）。
func TestApproveGivesUpAfterMaxAttempts(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 每一轮都撞键（替身一直返回同一个哨兵）。
	h.repo.assignErr = fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)

	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err == nil {
		t.Fatalf("ApproveCodeRequest = %v, want 重试耗尽后返回错误", out)
	}
	if h.repo.assignCalls != approveAssignAttempts {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want %d（首次 + 重试，常量 approveAssignAttempts）",
			h.repo.assignCalls, approveAssignAttempts)
	}
	// 客户端语义：落到既有的 409 mechops.conflict（不新造错误码）。
	if !errors.Is(err, ErrCodeSeqConflict) {
		t.Errorf("err = %v, want ErrCodeSeqConflict", err)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict（→ 409 mechops.conflict）", err)
	}
	// 重试耗尽后单还是 submitted、草稿还是 pending（重跑能续上）。
	stored := h.repo.requests[draft.ID]
	if stored.Status != CodeRequestSubmitted {
		t.Errorf("单状态 = %q, want submitted（失败必须留成可重跑的样子）", stored.Status)
	}
	if drafts, _ := h.repo.ListCodeDrafts(ctx, draft.ID); len(drafts) != 1 {
		t.Errorf("草稿剩 %d 条, want 1（重试不消耗草稿）", len(drafts))
	}
}

// TestApproveDoesNotRetryOnLostRace：非撞键的 ErrConflict + 单已被别人批过 →
// **只调一次**，返回 409 code_request_state_invalid（不是 mechops.conflict）。
func TestApproveDoesNotRetryOnLostRace(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 第一轮落库时别人已经批过（替身返回"我不是 submitted 了"的 ErrConflict），
	// 同时把那行改成 approved —— 复查就该看到这个状态。
	h.repo.assignErrQueue = []error{fmt.Errorf("%w: code request is no longer submitted", errs.ErrConflict)}
	h.repo.onAssign = func(call int) {
		if call == 1 {
			h.repo.requests[draft.ID].Status = CodeRequestApproved
		}
	}

	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err == nil {
		t.Fatal("ApproveCodeRequest = nil, want 409 状态错")
	}
	if h.repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want 1（输掉竞争不重试）", h.repo.assignCalls)
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Errorf("err = %v, want ErrCodeRequestState（准确的 409 状态错）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *codeRequestStateError", err)
	}
	if se.To != CodeRequestApproved {
		t.Errorf("to = %q, want %q", se.To, CodeRequestApproved)
	}
}

// TestApproveRetryRespectsContext：ctx 已取消 → 立即返回 ctx.Err()，不再重试。
func TestApproveRetryRespectsContext(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	h.repo.assignErr = fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)
	// 建单/提交都用正常 ctx；退避前把 ctx 取消（模拟客户端断开 / 跑批超时）。
	cancel()

	start := time.Now()
	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if h.repo.assignCalls != 1 {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want 1（ctx 取消后不该再打库）", h.repo.assignCalls)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("退避等了 %v：ctx 已取消时必须立刻返回（select 要选 ctx.Done）", elapsed)
	}
}

// TestApproveConcurrentOnlyOneWins：两张同前缀的单"并发"审批 —— 只有一张成功落库，
// 另一张在撞键重读后看到自己被批过 → 409 状态错，且**没有重复码**。
func TestApproveConcurrentOnlyOneWins(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	first := h.newDraft(t, h.section, 1)
	second := h.newDraft(t, h.section, 1)
	for _, id := range []uint64{first.ID, second.ID} {
		if _, err := h.svc.SubmitCodeRequest(ctx, h.section, id); err != nil {
			t.Fatalf("SubmitCodeRequest(%d): %v", id, err)
		}
	}
	// 第一张正常批过 → 拿到 0001。
	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, first.ID); err != nil {
		t.Fatalf("第一张审批失败：%v", err)
	}
	// 第二张：落库时撞键（第一张已经占了 0001），而重读发现"这张单也被批过了"
	// —— 替身里模拟的是"另一个并发请求先把这张单批成 approved"。
	h.repo.assignErrQueue = []error{fmt.Errorf("%w: resource code already taken", ErrCodeSeqConflict)}
	h.repo.onAssign = func(call int) { h.repo.requests[second.ID].Status = CodeRequestApproved }

	if _, err := h.svc.ApproveCodeRequest(ctx, h.admin, second.ID); !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("第二张 err = %v, want ErrCodeRequestState（输了竞争）", err)
	}
	// 无重复码：两张单的落库码集合并起来没有交集。
	seen := map[string]bool{}
	for _, id := range []uint64{first.ID, second.ID} {
		req := h.repo.requests[id]
		for _, code := range ParseStringList(req.AssignedCodesJSON) {
			if seen[code] {
				t.Errorf("主码 %q 被分配了两次", code)
			}
			seen[code] = true
		}
	}
	if len(seen) != 1 {
		t.Errorf("两张单总共落了 %d 个码, want 1（并发下只有一张成功）", len(seen))
	}
}

// --- QA-R3-01：草稿清零的两种成因必须收敛到不同的错误码 -----------------------

// TestApproveDraftGoneRaceConvergesToStateError 钉住 ③`EnsureCodeDrafts` 与
// ④`ListCodeDrafts` 之间的那个窗口：竞争的另一个请求正好在这一瞬把这张单批完了
// （草稿随单一起从 pending 变 approved）→ 本请求看到"没有 pending 草稿"。
//
// 那是**结果**不是**原因**：并发失败方必须收敛成 409 `code_request_state_invalid`
// （docs/15 §5.2 / 压测矩阵 ① 的「其余 7 个 409」）。报 400「没有草稿」会同时说错
// 状态码与文案（单不是没草稿，是已经被别人批完了）。
func TestApproveDraftGoneRaceConvergesToStateError(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 竞争方在 EnsureCodeDrafts 返回之前把单批完：单 → approved、草稿 → approved。
	// 钩子**在提交之后**才挂上：建单与提交也会走 EnsureCodeDrafts，那时改单会
	// 把"提交"这一步本身弄坏（替身是单线程的，靠挂载时机而不是 call 序号来控场）。
	h.repo.onEnsure = func(int) {
		h.repo.requests[draft.ID].Status = CodeRequestApproved
		for _, r := range h.repo.resources {
			if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID {
				r.CodeState = CodeStateApproved
			}
		}
	}

	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err == nil {
		t.Fatalf("ApproveCodeRequest = %v, want 409 状态错", out)
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v：并发失败方被报成 400（invalid_argument），必须收敛成 409", err)
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（409 mechops.code_request_state_invalid）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *codeRequestStateError", err)
	}
	if se.From != CodeRequestApproved {
		t.Errorf("from = %q, want %q（复查到的实际状态）", se.From, CodeRequestApproved)
	}
	if se.To != CodeRequestApproved {
		t.Errorf("to = %q, want %q", se.To, CodeRequestApproved)
	}
	// 没走到赋码：一次都没调 AssignCodesAndApprove（输了就不该再写库）。
	if h.repo.assignCalls != 0 {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want 0", h.repo.assignCalls)
	}
}

// TestApproveNoDraftsIsStillInvalid 是上面那条的对照组：单**仍**是 submitted 而
// 草稿确实只有 0 条 —— 那才是真数据问题，必须仍是 400（不能为了让并发分支收敛
// 而把真正的数据缺陷也说成 409）。
func TestApproveNoDraftsIsStillInvalid(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 草稿被清成 approved，但单还是 submitted（例如运维手改过库）。
	h.repo.onEnsure = func(int) {
		for _, r := range h.repo.resources {
			if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID {
				r.CodeState = CodeStateApproved
			}
		}
	}

	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v, want errs.ErrInvalid（单还是 submitted 且 0 条草稿 = 真数据问题）", err)
	}
	if errors.Is(err, ErrCodeRequestState) {
		t.Errorf("err = %v, 不该被当成状态错（会让排障的人去查状态而不是查草稿）", err)
	}
	if !strings.Contains(err.Error(), "no pending draft") {
		t.Errorf("err = %q, want 含 no pending draft", err.Error())
	}
}

// --- 建单取号撞键 → 有界重试（r50 压测 S2） -----------------------------------

// TestCreateCodeRequestRetriesOnRequestNoConflict：第一轮撞 `uk_code_req_no`（并发
// 建单读出同一个 MAX）→ 第二轮重新取号成功，单号单调。
func TestCreateCodeRequestRetriesOnRequestNoConflict(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// 第一轮插 0001 撞键（"别人先插了 0001"），第二轮取号会拿到 0002。
	h.repo.createErrQueue = []error{fmt.Errorf("%w: duplicate key", errs.ErrConflict)}

	v, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "隧道通风扩容",
	})
	if err != nil {
		t.Fatalf("CreateCodeRequest: %v（撞键一次后应重取号成功）", err)
	}
	if h.repo.createCalls != 2 {
		t.Errorf("CreateCodeRequest 被调 %d 次, want 2（撞键一次 + 成功一次）", h.repo.createCalls)
	}
	if !strings.HasSuffix(v.RequestNo, "-0002") {
		t.Errorf("request_no = %q, want 以 -0002 结尾（重取号，不是拿旧号再撞一次）", v.RequestNo)
	}
	if len(h.repo.requests) != 1 {
		t.Errorf("落库 %d 张单, want 1（失败的那次没写进去）", len(h.repo.requests))
	}
	if v.Status != CodeRequestDraft {
		t.Errorf("status = %q, want draft", v.Status)
	}
	// 接着再建一张（不撞键）：拿到 0003 —— 单调递增。
	second, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "再建一张",
	})
	if err != nil {
		t.Fatalf("第二次 CreateCodeRequest: %v", err)
	}
	if !strings.HasSuffix(second.RequestNo, "-0003") {
		t.Errorf("第二张 request_no = %q, want 以 -0003 结尾", second.RequestNo)
	}
	if second.RequestNo == v.RequestNo {
		t.Errorf("两张单号相同：%q", second.RequestNo)
	}
}

// TestCreateCodeRequestGivesUpAfterAttempts：连续撞键 → 试满常量次数后把最后一次
// 错误原样上抛（落既有的 409 mechops.conflict，不新造错误码）。
func TestCreateCodeRequestGivesUpAfterAttempts(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	h.repo.createErr = fmt.Errorf("%w: duplicate key", errs.ErrConflict)

	start := time.Now()
	_, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "隧道通风扩容",
	})
	if err == nil {
		t.Fatal("CreateCodeRequest = nil, want 重试耗尽后返回错误")
	}
	if h.repo.createCalls != createRequestNoAttempts {
		t.Errorf("CreateCodeRequest 被调 %d 次, want %d（首次 + 重试）",
			h.repo.createCalls, createRequestNoAttempts)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want 命中 errs.ErrConflict（→ 409 mechops.conflict）", err)
	}
	if len(h.repo.requests) != 0 {
		t.Errorf("重试耗尽后不该有单落库，got %d 张", len(h.repo.requests))
	}
	// 退避真的睡了（逐轮变宽，首轮下限就是 createRetryMinDelay）。
	if elapsed := time.Since(start); elapsed < createRetryMinDelay*(createRequestNoAttempts-1) {
		t.Errorf("耗时 %v，退避没有按轮次睡（至少 %v）",
			elapsed, createRetryMinDelay*(createRequestNoAttempts-1))
	}
}

// TestCreateCodeRequestDoesNotRetryNonConflict：非撞键错误**只试一次**。
//
// 校验类错误（400）和权限类错误（403）重试一百次也是同一个答案，而重试会把
// 一次 400 拖成几百毫秒才回。
func TestCreateCodeRequestDoesNotRetryNonConflict(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"DB 挂了（非冲突）", errors.New("database is locked")},
		{"校验类", fmt.Errorf("%w: bad input", errs.ErrInvalid)},
		{"权限类", fmt.Errorf("%w: forbidden", errs.ErrNotFound)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newCodeRequestHarness(t)
			h.repo.createErr = c.err
			if _, err := h.svc.CreateCodeRequest(context.Background(), h.section, CodeRequestInput{
				SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
				EquPositionCode: "ST-T01", Purpose: "隧道通风扩容",
			}); !errors.Is(err, c.err) {
				t.Fatalf("err = %v, want %v 原样上抛", err, c.err)
			}
			if h.repo.createCalls != 1 {
				t.Errorf("CreateCodeRequest 被调 %d 次, want 1（非撞键不重试）", h.repo.createCalls)
			}
		})
	}
}

// TestCreateCodeRequestRetryRespectsContext：ctx 已取消 → 立刻返回 ctx.Err()。
func TestCreateCodeRequestRetryRespectsContext(t *testing.T) {
	h := newCodeRequestHarness(t)
	h.repo.createErr = fmt.Errorf("%w: duplicate key", errs.ErrConflict)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "隧道通风扩容",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if h.repo.createCalls != 1 {
		t.Errorf("CreateCodeRequest 被调 %d 次, want 1（ctx 取消了就别再插）", h.repo.createCalls)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("等了 %v：ctx 已取消时必须立刻返回（select 要选 ctx.Done）", elapsed)
	}
}

// TestCreateCodeRequestBackToBackRaceBothSucceed：两张同号段的单"前后脚"落地 ——
// 第二张第一次撞键、重取号后成功，两张都拿到**不同**的单号（r50 S2 的微缩版：
// 8 并发里除了第一张，其余每张都要走这条重试路径）。
func TestCreateCodeRequestBackToBackRaceBothSucceed(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	first, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "第一张",
	})
	if err != nil {
		t.Fatalf("第一张：%v", err)
	}
	// 第二张：取号拿到的号被别人抢了（替身注入一次撞键）→ 重取号。
	h.repo.createErrQueue = []error{fmt.Errorf("%w: duplicate key", errs.ErrConflict)}
	second, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Purpose: "第二张",
	})
	if err != nil {
		t.Fatalf("第二张：%v（撞键后应重取号成功）", err)
	}
	if first.RequestNo == second.RequestNo {
		t.Errorf("两张单号相同：%q（uk_code_req_no 的意义就是唯一）", first.RequestNo)
	}
	if len(h.repo.requests) != 2 {
		t.Errorf("落库 %d 张, want 2", len(h.repo.requests))
	}
	numbers := map[string]bool{}
	for _, r := range h.repo.requests {
		if numbers[r.RequestNo] {
			t.Errorf("库里有两张同号单：%q", r.RequestNo)
		}
		numbers[r.RequestNo] = true
	}
}

// --- r52 孤儿草稿：EnsureCodeDrafts 撞上"已结束"守卫要收敛成 409 状态错 ---------

// TestApproveEnsureRefusedForFinishedRequestConvergesToStateError 钉住 r52 压测
// 查库查出来的那个孤儿在 biz 侧的收敛：
//
//	① 重读 → submitted
//	   ↓ 竞争方在这一瞬批完（草稿转 approved、单 approved）
//	③ EnsureCodeDrafts → store 的守卫拒绝（已 approved），**不造新草稿**
//	   ↓ 旧行为：这被当成"占位码撞键"→ 白睡 4 轮退避再失败；或更早的版本：
//	     照原逻辑重新造一批 → 孤儿 pending
//
// 期望：立刻（不重试）收敛成 `*codeRequestStateError{From: approved}`，一次赋值调用都没有。
func TestApproveEnsureRefusedForFinishedRequestConvergesToStateError(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	pendingBefore := 0
	for _, r := range h.repo.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
			pendingBefore++
		}
	}
	if pendingBefore != 2 {
		t.Fatalf("提交后 pending 草稿 = %d 条, want 2", pendingBefore)
	}
	// 竞争方在 ①（重读）与 ③（EnsureCodeDrafts）之间批完：单 → approved，
	// 草稿 → approved（占位码换成真码）。
	h.repo.ensureBefore = func(int) {
		h.repo.requests[draft.ID].Status = CodeRequestApproved
		for _, r := range h.repo.resources {
			if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
				r.CodeState = CodeStateApproved
			}
		}
	}

	// 计数要从"进入审批"那一刻起算：建单与提交也各调过一次 EnsureCodeDrafts。
	ensureBeforeApprove := h.repo.ensureCalls
	start := time.Now()
	_, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err == nil {
		t.Fatal("ApproveCodeRequest = nil, want 409 状态错")
	}
	if errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("err = %v：并发失败方被报成 400", err)
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（409 code_request_state_invalid）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *codeRequestStateError", err)
	}
	if se.From != CodeRequestApproved {
		t.Errorf("from = %q, want %q", se.From, CodeRequestApproved)
	}
	// 立刻收敛：只进了 1 轮（Ensure 撞守卫当轮就返回，没有白睡退避）。
	if got := h.repo.ensureCalls - ensureBeforeApprove; got != 1 {
		t.Errorf("审批期间 EnsureCodeDrafts 被调 %d 次, want 1（已结束的守卫该在当轮收敛）", got)
	}
	if elapsed := time.Since(start); elapsed > 2*approveRetryMinDelay {
		t.Errorf("耗时 %v：撞上已结束守卫仍去睡了退避（该立刻返回）", elapsed)
	}
	if h.repo.assignCalls != 0 {
		t.Errorf("AssignCodesAndApprove 被调 %d 次, want 0", h.repo.assignCalls)
	}
	// 无孤儿：一条新的 pending 草稿都没产生。
	pendingAfter := 0
	for _, r := range h.repo.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
			pendingAfter++
		}
	}
	if pendingAfter != 0 {
		t.Errorf("已 approved 的单名下又冒出 %d 条 pending 草稿（r52 的孤儿）", pendingAfter)
	}
}

// TestEnsureConflictWithoutStateChangeStillRetries 是上一条的对照：Ensure 的
// ErrConflict 在"单还是 submitted"时仍然是**可重试**的（占位码被并发的另一单抢了）。
//
// 把两种 ErrConflict 分开的意义就在这一对用例上：一种立刻收敛 409 状态错，
// 另一种重试（有界）。
func TestEnsureConflictWithoutStateChangeStillRetries(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 第一次 Ensure 撞键（单仍 submitted），第二次放行。
	h.repo.ensureErrQueue = []error{fmt.Errorf("%w: duplicate key", errs.ErrConflict)}
	ensureBeforeApprove := h.repo.ensureCalls

	out, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err != nil {
		t.Fatalf("ApproveCodeRequest: %v（占位码撞键应重试成功）", err)
	}
	if got := h.repo.ensureCalls - ensureBeforeApprove; got != 2 {
		t.Errorf("审批期间 EnsureCodeDrafts 被调 %d 次, want 2（撞键一次 + 成功一次）", got)
	}
	if out.Status != CodeRequestApproved {
		t.Errorf("status = %q, want approved", out.Status)
	}
	if len(out.AssignedCodes) != 1 {
		t.Errorf("assigned_codes = %v, want 1 个码", out.AssignedCodes)
	}
}

// TestSubmitEnsureRefusedForCancelledRequestConvergesToStateError 是同一类窗口的
// 对称面（submit vs cancel）：这条单刚被另一个人取消（cancel 先清草稿、再改
// cancelled），本请求的对齐草稿撞上守卫。
//
// 期望：报准确的 409 状态错（From=cancelled），**不是**笼统的 mechops.conflict，
// 更不是"把一张 cancelled 的单写回 submitted"（UpdateCodeRequest 没有状态谓词）。
func TestSubmitEnsureRefusedForCancelledRequestConvergesToStateError(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2)
	// 提交的对齐草稿那一步之前，另一个人把单取消了。
	h.repo.ensureBefore = func(int) {
		h.repo.requests[draft.ID].Status = CodeRequestCancelled
		for id, r := range h.repo.resources {
			if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
				delete(h.repo.resources, id) // cancel 的 RemovePendingDrafts
			}
		}
	}

	_, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err == nil {
		t.Fatal("SubmitCodeRequest = nil, want 409 状态错")
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（409 code_request_state_invalid）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *codeRequestStateError", err)
	}
	if se.From != CodeRequestCancelled || se.To != CodeRequestSubmitted {
		t.Errorf("迁移 = %s → %s, want cancelled → submitted", se.From, se.To)
	}
	// 单没有被写回 submitted（状态错是在改状态之前返回的）。
	if got := h.repo.requests[draft.ID].Status; got != CodeRequestCancelled {
		t.Errorf("库里状态 = %q, want cancelled（不能被失败方复活）", got)
	}
	// 也没造出新草稿。
	for _, r := range h.repo.resources {
		if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
			t.Errorf("已 cancelled 的单名下冒出了 pending 草稿 %q", r.ResourceCode)
		}
	}
}

// --- QA-R3-03：取消是一步（CAS 状态 + 删草稿），提交的状态写入带谓词 -------------

// TestCancelCodeRequestIsAtomicViaCapability：取消走的是 CodeRequestStatusWriter
// 的原子方法（不是"先删草稿、再盲写"），而且三个可取消状态都能取消。
func TestCancelCodeRequestIsAtomicViaCapability(t *testing.T) {
	ctx := context.Background()
	for _, from := range []string{CodeRequestDraft, CodeRequestSubmitted, CodeRequestRejected} {
		t.Run(from, func(t *testing.T) {
			h := newCodeRequestHarness(t)
			draft := h.newDraft(t, h.section, 2)
			if from != CodeRequestDraft {
				// 走到 submitted（提交会造/对齐草稿），再按需要驳回到 rejected。
				if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
					t.Fatalf("SubmitCodeRequest: %v", err)
				}
				if from == CodeRequestRejected {
					if _, err := h.svc.RejectCodeRequest(ctx, h.admin, draft.ID, "位置码待核"); err != nil {
						t.Fatalf("RejectCodeRequest: %v", err)
					}
				}
			}
			if got := h.repo.requests[draft.ID].Status; got != from {
				t.Fatalf("夹具状态 = %q, want %q", got, from)
			}
			blindBefore := h.repo.blindUpdateCalls

			out, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID)
			if err != nil {
				t.Fatalf("CancelCodeRequest(%s): %v", from, err)
			}
			if out.Status != CodeRequestCancelled {
				t.Errorf("status = %q, want cancelled", out.Status)
			}
			if h.repo.cancelAtomicCalls != 1 {
				t.Errorf("CancelCodeRequestAtomic 被调 %d 次, want 1（取消必须走原子方法）", h.repo.cancelAtomicCalls)
			}
			if h.repo.blindUpdateCalls != blindBefore {
				t.Errorf("取消路径出现 %d 次盲写（盲写会把并发取消/审批的结果覆盖掉）",
					h.repo.blindUpdateCalls-blindBefore)
			}
			// 草稿随状态在同一"事务"里删掉了。
			pending := 0
			for _, r := range h.repo.resources {
				if r.CodeRequestID != nil && *r.CodeRequestID == draft.ID && r.CodeState == CodeStatePending {
					pending++
				}
			}
			if pending != 0 {
				t.Errorf("取消后仍挂着 %d 条 pending 草稿", pending)
			}
		})
	}
}

// TestCancelAlreadyFinishedIs409：approved / cancelled 的单不能取消（409 状态错），
// 且一次原子方法都不该调（CanTransition 先挡住）。
func TestCancelAlreadyFinishedIs409(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		status string
	}{
		{"已批准", CodeRequestApproved},
		{"已取消", CodeRequestCancelled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newCodeRequestHarness(t)
			draft := h.newDraft(t, h.section, 1)
			h.repo.requests[draft.ID].Status = c.status
			callsBefore := h.repo.cancelAtomicCalls

			_, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID)
			if !errors.Is(err, ErrCodeRequestState) {
				t.Fatalf("err = %v, want ErrCodeRequestState（409）", err)
			}
			var se *codeRequestStateError
			if !errors.As(err, &se) || se.From != c.status || se.To != CodeRequestCancelled {
				t.Errorf("err = %v, want %s → cancelled", err, c.status)
			}
			if h.repo.cancelAtomicCalls != callsBefore {
				t.Errorf("已结束的单还去调了原子取消（%d 次）", h.repo.cancelAtomicCalls-callsBefore)
			}
			if got := h.repo.requests[draft.ID].Status; got != c.status {
				t.Errorf("状态被改成了 %q（应保持 %q）", got, c.status)
			}
		})
	}
}

// TestCancelLosesRaceToApproveConverges：取消读完之后、CAS 之前被别人批完 →
// 409 状态错（From=approved），不是笼统 mechops.conflict，也没有把 approved 覆盖。
func TestCancelLosesRaceToApproveConverges(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	h.repo.requests[draft.ID].Status = CodeRequestApproved // 竞争方已经批完

	// CanTransition(approved, cancelled) 是 false —— 入口就会挡住（这条是"更快的那条
	// 路"）。为了打到 CAS 落空那一支，直接把状态机允许的名单交给原子方法测（见下）。
	_, err := h.svc.CancelCodeRequest(ctx, h.section, draft.ID)
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState", err)
	}
	// CAS 落空的那一支（状态在 Get 之后、CancelCodeRequestAtomic 之前被改）：
	// 直接调原子方法，模拟"读的时候还是 draft、写的时候已经 approved"。
	err = h.repo.CancelCodeRequestAtomic(ctx, draft.ID,
		CodeRequestStatusesLeadingTo(CodeRequestCancelled))
	if !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("CAS 落空 err = %v, want errs.ErrConflict", err)
	}
	if got := h.repo.requests[draft.ID].Status; got != CodeRequestApproved {
		t.Errorf("状态 = %q, want 保持 approved（原子方法碰不得非可取消状态）", got)
	}
}

// TestSubmitNotResurrectedAfterConcurrentCancel：提交的**状态写入**带谓词 ——
// EnsureCodeDrafts 通过之后、写状态之前单被别人取消，提交不能把 cancelled 复活成
// submitted，而是 409 状态错（cancelled → submitted）。
func TestSubmitNotResurrectedAfterConcurrentCancel(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 2)
	// 在 Ensure 返回之前（对齐已完成、状态还没写）把单取消掉。
	h.repo.onEnsure = func(int) {
		h.repo.requests[draft.ID].Status = CodeRequestCancelled
	}

	_, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if err == nil {
		t.Fatal("SubmitCodeRequest = nil, want 409 状态错")
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（cancelled → submitted）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) || se.From != CodeRequestCancelled || se.To != CodeRequestSubmitted {
		t.Errorf("err = %v, want cancelled → submitted", err)
	}
	if got := h.repo.requests[draft.ID].Status; got != CodeRequestCancelled {
		t.Errorf("状态 = %q, want 保持 cancelled（提交不能把取消掉的单复活）", got)
	}
	// 带谓词的写入确实被调过（证明走的是 CAS，不是盲写）。
	if h.repo.updateIfStatusCalls == 0 {
		t.Error("提交的状态写入没有走 UpdateCodeRequestIfStatus（CAS）")
	}
}

// TestEditNotResurrectAfterConcurrentCancel：PATCH 的状态写入也带谓词 ——
// 读完快照之后单被取消，编辑不能把它写回 draft（把已取消的单复活）。
func TestEditNotResurrectAfterConcurrentCancel(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	h.repo.beforeCasWrite = func() {
		h.repo.requests[draft.ID].Status = CodeRequestCancelled
		h.repo.beforeCasWrite = nil
	}

	_, err := h.svc.UpdateCodeRequest(ctx, h.section, draft.ID, CodeRequestInput{Purpose: "改用途"})
	if err == nil {
		t.Fatal("UpdateCodeRequest = nil, want 409 状态错")
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（409）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) || se.From != CodeRequestCancelled {
		t.Errorf("err = %v, want From=cancelled", err)
	}
	if got := h.repo.requests[draft.ID].Status; got != CodeRequestCancelled {
		t.Errorf("状态 = %q, want 保持 cancelled（编辑不能把取消掉的单写回 draft）", got)
	}
	if got := h.repo.requests[draft.ID].Purpose; got == "改用途" {
		t.Error("CAS 落空却把 purpose 写进去了（谓词不成立时一个字段都不该写）")
	}
}

// TestRejectLosesRaceToApproveConverges：驳回的状态写入带谓词（submitted → rejected）
// —— 并发审批刚批完时不能把 approved 覆盖成 rejected。
func TestRejectLosesRaceToApproveConverges(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	h.repo.beforeCasWrite = func() {
		h.repo.requests[draft.ID].Status = CodeRequestApproved
		h.repo.beforeCasWrite = nil
	}

	_, err := h.svc.RejectCodeRequest(ctx, h.admin, draft.ID, "位置码待核")
	if err == nil {
		t.Fatal("RejectCodeRequest = nil, want 409 状态错")
	}
	if !errors.Is(err, ErrCodeRequestState) {
		t.Fatalf("err = %v, want ErrCodeRequestState（409）", err)
	}
	var se *codeRequestStateError
	if !errors.As(err, &se) || se.From != CodeRequestApproved || se.To != CodeRequestRejected {
		t.Errorf("err = %v, want approved → rejected", err)
	}
	if got := h.repo.requests[draft.ID].Status; got != CodeRequestApproved {
		t.Errorf("状态 = %q, want 保持 approved（驳回不能覆盖已批准）", got)
	}
}
