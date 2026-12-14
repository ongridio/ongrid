package mechops

// ---------------------------------------------------------------------------
// T-36 / FR-503 备件主数据的用例（新增 / 编辑 / 停用 / 停产 / 列表 / 详情）
//
// 三条贯穿本切片的纪律：
//
//  1. **三种"不能用"必须分开**（设计 R-8）：`enabled=false`（不再是有效主数据）、
//     `discontinued_at≠NULL`（不再采购）、软删（编码可复用）。前两者**仍可被
//     领用**，所以它们不能走软删；而"停用"也不等于"停产"，因为它们的业务后果
//     不同（停产要影响面预览 + 红标签，停用只是不再进推荐）。
//  2. **汇总库存只读**（R-37-9）。写路径里没有 stock，也没有"顺手把它调平"的
//     分支；唯一的改变途径是按明细重算（store.RecountPartStock）。
//  3. **409 必须带得出"是哪一件、现在什么状态"**（R-36-1 原文"不能只说重复"）。
//     所以编码冲突在 biz 侧回查既有行、拼 details 与可执行动作，而不是把驱动
//     的 duplicate entry 直接透给前端。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// sparePartCodeMax 与 mechops_spare_parts.part_code 的 size:64 对齐。
	sparePartCodeMax = 64
	// sparePartNameMax / sparePartVendorMax 与列宽对齐（name 128、vendor/model 64）。
	sparePartNameMax   = 128
	sparePartVendorMax = 64
	sparePartModelMax  = 64
	sparePartUnitMax   = 16
	// spareNoteMax 是停产说明的上限。表里**没有** note 列（设计只允许加 enabled
	// 一列），所以它只落在审计 payload 里 —— 见 DiscontinueSparePart 的说明。
	spareNoteMax = 255
)

// ErrPartCodeConflict 是"编码已被一件在用的备件占用"的哨兵
// （409 mechops.part_code_conflict）。
//
// 它同时 Is(errs.ErrConflict)（兜底 409，防 mapError 漏配变 500）——
// 与 labelRequiredError / OrderConflictError / costRateError 同一手法，所以
// mapError 里这条分支**必须排在 errs.ErrConflict 之前**。
var ErrPartCodeConflict = errors.New("mechops.part_code_conflict")

// PartRef 是 409 里"占用了这个编码的那一件"。
//
// 必须带 name 与两个状态位：R-36-1 的验收原文是「响应须带冲突备件的名称与状态
// （不能只说"重复"）」。少了状态位，调用方没法判断"我是不是该去把那一件改成
// 停产/停用再重建"。
type PartRef struct {
	ID             uint64     `json:"id"`
	PartCode       string     `json:"part_code"`
	Name           string     `json:"name"`
	Enabled        bool       `json:"enabled"`
	Discontinued   bool       `json:"discontinued"`
	DiscontinuedAt *time.Time `json:"discontinued_at,omitempty"`
}

// ErrorAction 是 409/400 里"下一步能做什么"的一条（R-C-3：只报错不给动作
// 不算通过）。
//
// ⚠️ 这个类型是本切片的**公共形状**，T-37（库存不足 / 跨中心）与 T-38
// （账面变动 / 未盘行）的 details 也用它 —— **不要各自再声明一份**，否则
// 前端要按错误码分别解析三种同形不同名的结构。
type ErrorAction struct {
	Action string `json:"action"`
	Label  string `json:"label"`
	Method string `json:"method"`
	Path   string `json:"path"`
}

// PartCodeConflictDetail 是 409 body 的 details 段。
type PartCodeConflictDetail struct {
	Existing PartRef       `json:"existing"`
	Actions  []ErrorAction `json:"actions"`
}

// partCodeConflictError 是"编码重复"的 409（携带既有件的名称与状态）。
type partCodeConflictError struct {
	Code     string
	Existing *PartRef
}

// Error 输出"发生了什么 + 下一步能做什么"。三句话之内必须给出：编码、占用者、
// 以及两个可选动作（改编码 / 改那一条）。
func (e *partCodeConflictError) Error() string {
	if e == nil {
		return ErrPartCodeConflict.Error()
	}
	if e.Existing == nil {
		// 回查失败（并发下那一行刚好被删）：仍然给出同一个 code 与下一步，
		// 但不编造名称 —— 编一个名字比不给更糟，运维会照着它去找一件不存在的件。
		return ErrPartCodeConflict.Error() + ": 编码 " + e.Code +
			" 已被一件在用的备件占用（读取占用者详情失败，可能是并发删除）。请换一个编码，或先在 GET /v1/mechops/spare-parts?q=" +
			e.Code + " 里确认现状"
	}
	var state string
	switch {
	case e.Existing.Discontinued:
		state = "已停产（仍可领用存量，不再采购）"
	case !e.Existing.Enabled:
		state = "已停用（仍可领用存量，不再进推荐）"
	default:
		state = "在用"
	}
	return ErrPartCodeConflict.Error() + ": 编码 " + e.Code + " 已被「" + e.Existing.Name +
		"」（id=" + strconv.FormatUint(e.Existing.ID, 10) + "，" + state + "）占用。" +
		"请改用另一个编码，或直接修改既有那一条：" +
		"PATCH /v1/mechops/spare-parts/" + strconv.FormatUint(e.Existing.ID, 10)
}

// Is 同时命中 ErrPartCodeConflict（可区分的 code）与 errs.ErrConflict（409 兜底）。
func (e *partCodeConflictError) Is(target error) bool {
	return target == ErrPartCodeConflict || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段。
func (e *partCodeConflictError) ErrorDetail() any {
	detail := PartCodeConflictDetail{Actions: partCodeConflictActions(e)}
	if e != nil && e.Existing != nil {
		detail.Existing = *e.Existing
	}
	return detail
}

// partCodeConflictActions 给出两个可执行动作。
//
// 为什么是两条而不是一条：调用方可能是"想新建一件新东西"（改编码），也可能
// 是"以为这件还没进系统"（该去改那一条）。只给一条会让第二种人多建一件重复
// 主数据 —— 而这正是编码唯一约束想避免的事。
func partCodeConflictActions(e *partCodeConflictError) []ErrorAction {
	actions := []ErrorAction{{
		Action: "change_part_code",
		Label:  "换一个编码后重新提交",
		Method: "POST",
		Path:   "/v1/mechops/spare-parts",
	}}
	if e != nil && e.Existing != nil {
		actions = append(actions, ErrorAction{
			Action: "update_existing",
			Label:  "修改既有那一件（名称 / 单位 / 状态）",
			Method: "PATCH",
			Path:   "/v1/mechops/spare-parts/" + strconv.FormatUint(e.Existing.ID, 10),
		})
	}
	return actions
}

// ---------------------------------------------------------------------------
// 入参 / 出参
// ---------------------------------------------------------------------------

// SparePartInput 是 POST /spare-parts 的请求体。
//
// `enabled` 用指针：缺省 true 与显式 false 是两件事，零值表达不了（同
// InspectionPlanCreateInput 的做法 —— 默认值由用例给，不由 DTO 零值给）。
type SparePartInput struct {
	PartCode string `json:"part_code"`
	Name     string `json:"name"`
	Unit     string `json:"unit"`
	Vendor   string `json:"vendor"`
	Model    string `json:"model"`
	Enabled  *bool  `json:"enabled"`
}

// SparePartPatch 是 PATCH /spare-parts/{id} 的请求体（指针语义：缺键 = 不动）。
//
// `stock` 与 `discontinued_at` 用 RawMessage 接住：**不是**为了改它们，而是为了
// 在它们出现时给出 400 + 该去哪改，而不是被"结构体里没有所以静默忽略"吞掉。
// 静默忽略会让调用方以为自己改成功了 —— 与 InspectionPlanPatch 对
// last_scheduled_at 的处理同一个理由。
type SparePartPatch struct {
	PartCode       *string         `json:"part_code"`
	Name           *string         `json:"name"`
	Unit           *string         `json:"unit"`
	Vendor         *string         `json:"vendor"`
	Model          *string         `json:"model"`
	Enabled        *bool           `json:"enabled"`
	Stock          json.RawMessage `json:"stock"`
	DiscontinuedAt json.RawMessage `json:"discontinued_at"`
}

// SparePartView 是一件备件的可读形态（含三个派生字段）。
//
// 三个库存数字同屏给出而不是只给一个：
//
//	stock          实时 SUM（事实源）
//	stock_cached   主数据列上的缓存值
//	stock_mismatch 两者之差（非 0 = 账已经漂了，该按明细重算）
//
// 只给一个的话，"汇总漂了"这件事只能靠人去对两张表；而同屏给三个数字的成本
// 是零（一次 GROUP BY 已经做了）。
type SparePartView struct {
	ID             uint64     `json:"id"`
	PartCode       string     `json:"part_code"`
	Name           string     `json:"name"`
	Vendor         string     `json:"vendor"`
	Model          string     `json:"model"`
	Unit           string     `json:"unit"`
	Enabled        bool       `json:"enabled"`
	Discontinued   bool       `json:"discontinued"`
	DiscontinuedAt *time.Time `json:"discontinued_at,omitempty"`
	// Stock 是实时合计；StockCached 是列值；StockMismatch = Stock - StockCached。
	Stock             int       `json:"stock"`
	StockCached       int       `json:"stock_cached"`
	StockMismatch     int       `json:"stock_mismatch"`
	LowStockLocations int       `json:"low_stock_locations"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// DiscontinueInput 是 POST /spare-parts/{id}/discontinue 的请求体。
type DiscontinueInput struct {
	// Confirm=false（缺省）= 只算影响面、不写（R-36-6 的预览）。
	Confirm bool `json:"confirm"`
	// DueNote 是停产说明。**表里没有 note 列**（设计 §2.3 只允许加 enabled），
	// 所以它只进审计 payload —— 这一点写在响应里（Applied=true 时也会带
	// note_recorded="audit"）而不是悄悄丢掉。
	DueNote string `json:"due_note"`
}

// DiscontinueImpact 是停产的影响面（预览与结果共用同一个形状）。
//
// Applied 区分"这是预览"与"已经写了"：只靠 HTTP 200 分不出来，而前端要据此
// 决定是弹确认框还是弹成功提示。
type DiscontinueImpact struct {
	PartID     uint64 `json:"part_id"`
	PartCode   string `json:"part_code"`
	Name       string `json:"name"`
	StockTotal int    `json:"stock_total"`
	Bindings   int    `json:"bindings"`
	OpenOrders int    `json:"open_orders"`
	// OpenOrdersTruncated=true 表示"至少这么多"：影响面扫描有上界，扫满就
	// 如实上报（见 store.OpenOrderRefs）。
	OpenOrdersTruncated bool          `json:"open_orders_truncated"`
	Applied             bool          `json:"applied"`
	AlreadyDiscontinued bool          `json:"already_discontinued"`
	DiscontinuedAt      *time.Time    `json:"discontinued_at,omitempty"`
	Message             string        `json:"message"`
	NoteField           string        `json:"note_field,omitempty"`
	Actions             []ErrorAction `json:"actions,omitempty"`
}

// Recount 是"按明细重算汇总"的结果（端点属 T-37，本切片只提供用例）。
type Recount struct {
	PartID  uint64 `json:"part_id"`
	Before  int    `json:"before"`
	After   int    `json:"after"`
	Changed bool   `json:"changed"`
}

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// requireSpareMaster 是 T-36 端口的装配断言。
//
// nil 时报 not-wired（501）而不是返回空列表：空列表长得像"主数据还没录"，
// 而真正的装配缺陷会被当成"运维还没开始用"，两者的处置完全不同。
func (s *Service) requireSpareMaster() error {
	if s.dep.SpareMaster == nil {
		return fmt.Errorf("%w: mechops.spare_master_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ListSpareParts 返回备件主数据分页列表（每项带实时库存与低水位库位数）。
//
// 库存与低水位**一次批量查**（两个 GROUP BY），不按行查：一页 20 条就是 40 次
// 往返，而列表页是运维最常刷的一屏。
func (s *Service) ListSpareParts(ctx context.Context, sc Scope, f SparePartFilter) ([]SparePartView, int64, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, 0, err
	}
	f.Page.Normalize()
	// 两层分离（T-51 P1-2）：handler 只能填 SparePartFilter，中心维度在这里注入。
	q := SparePartQueryFor(sc, f)
	parts, total, err := s.dep.SpareMaster.ListParts(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	ids := make([]uint64, 0, len(parts))
	for _, p := range parts {
		if p != nil {
			ids = append(ids, p.ID)
		}
	}
	stock, low, err := s.spareStockSummary(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	out := make([]SparePartView, 0, len(parts))
	for _, p := range parts {
		if p == nil {
			continue
		}
		out = append(out, sparePartView(p, stock[p.ID], low[p.ID]))
	}
	return out, total, nil
}

// GetSparePart 返回单件详情（含 stock / stock_cached / stock_mismatch）。
//
// T-51 P1-2：详情不能漏数据 —— 跨中心的备件给 403 out_of_center（不是 404：
// 把越界说成"不存在"会让运维以为主数据被删了）。判据与列表**同一个派生口径**
// （requireSparePartInCentre），只是换成单行形态。
func (s *Service) GetSparePart(ctx context.Context, sc Scope, id uint64) (*SparePartView, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.requireSparePartInCentre(ctx, sc, part.ID, ActionSparePartRead); err != nil {
		return nil, err
	}
	stock, low, err := s.spareStockSummary(ctx, []uint64{part.ID})
	if err != nil {
		return nil, err
	}
	v := sparePartView(part, stock[part.ID], low[part.ID])
	return &v, nil
}

// requireSparePartInCentre 是备件主数据的**单行**中心判定。
//
// 判据与 ListParts 的派生谓词逐条对应（一个口径两处用）：
//
//	备件属于哪些中心 = 它在哪些中心的库位上有水位行
//
// 超管（AllDomains）直接放行 —— 主数据是全局目录，超管看全部；受限调用者
// 必须"这件在我授权的某个中心里有货"，否则 403 out_of_center。
//
// 为什么用 ListLevels 的 total 而不是新加一个端口方法：加方法要改所有替身
// （store + 三个 fake），而"一页一条的水位是否存在"这个问题既有端口已经能答，
// 答案与列表谓词逐条一致（同一个 withDomScopeSubquery）。
func (s *Service) requireSparePartInCentre(ctx context.Context, sc Scope, partID uint64, business string) error {
	if sc.AllDomains() {
		return nil
	}
	if s.dep.SpareStock == nil {
		// 端口没装：判不了中心就必须拒（不能因为缺端口放行）。
		return fmt.Errorf("%w: mechops.spare_stock_not_wired", errs.ErrNotWiredYet)
	}
	_, total, err := s.dep.SpareStock.ListLevels(ctx, LevelQuery{
		Page: Page{Page: 1, PageSize: 1}, PartID: partID, Doms: domPushdown(sc),
	})
	if err != nil {
		return err
	}
	if total > 0 {
		return nil
	}
	return newDeny(DenyOutOfCenter, business, "", TargetSparePart, uitoa(partID))
}

// spareStockSummary 批量取 (实时合计, 低水位库位数)。
func (s *Service) spareStockSummary(ctx context.Context, partIDs []uint64) (map[uint64]int, map[uint64]int, error) {
	stock, err := s.dep.SpareMaster.StockTotal(ctx, partIDs)
	if err != nil {
		return nil, nil, err
	}
	low, err := s.dep.SpareMaster.LowStockLocations(ctx, partIDs)
	if err != nil {
		return nil, nil, err
	}
	return stock, low, nil
}

// sparePartView 把一行主数据渲染成视图。
//
// stock_mismatch 可能是负数（明细比汇总少）：照实输出，不取绝对值 ——
// 方向本身就是线索（负 = 有人手工改过汇总或扣减漏写；正 = 领用写了明细没写汇总）。
func sparePartView(p *mechops.SparePart, stock, low int) SparePartView {
	return SparePartView{
		ID:                p.ID,
		PartCode:          p.PartCode,
		Name:              p.Name,
		Vendor:            p.Vendor,
		Model:             p.Model,
		Unit:              p.Unit,
		Enabled:           p.Enabled,
		Discontinued:      p.DiscontinuedAt != nil,
		DiscontinuedAt:    p.DiscontinuedAt,
		Stock:             stock,
		StockCached:       p.Stock,
		StockMismatch:     stock - p.Stock,
		LowStockLocations: low,
		CreatedAt:         p.CreatedAt,
		UpdatedAt:         p.UpdatedAt,
	}
}

// CreateSparePart 新建一件备件主数据。
//
// 校验顺序即状态码顺序：名称/单位/编码缺失或超长 → 400；编码撞活行 → 409。
// 编码**曾被软删**时不需要特殊分支：uk_part_code 的末列是 delete_marker，所以
// 同编码重建在存储层就是合法的（R-36-1 的"允许重建"）。
func (s *Service) CreateSparePart(ctx context.Context, sc Scope, in *SparePartInput) (*SparePartView, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	code := strings.TrimSpace(in.PartCode)
	name := strings.TrimSpace(in.Name)
	unit := strings.TrimSpace(in.Unit)
	if code == "" {
		return nil, invalid("part_code is required（备件编码是唯一可读的业务键，缺了它这件备件在领用单里无法指认）")
	}
	if len(code) > sparePartCodeMax {
		return nil, invalid("part_code 最多 %d 个字符（当前 %d）", sparePartCodeMax, len(code))
	}
	if name == "" {
		return nil, invalid("name is required（领用与补货页面都按名称展示，空名称会让现场对着编码猜件）")
	}
	if len([]rune(name)) > sparePartNameMax {
		return nil, invalid("name 最多 %d 个字符", sparePartNameMax)
	}
	if unit == "" {
		return nil, invalid("unit is required（数量没有单位时，\"2\" 到底是 2 个还是 2 箱说不清）")
	}
	vendor := strings.TrimSpace(in.Vendor)
	model := strings.TrimSpace(in.Model)
	if len(vendor) > sparePartVendorMax {
		return nil, invalid("vendor 最多 %d 个字符", sparePartVendorMax)
	}
	if len(model) > sparePartModelMax {
		return nil, invalid("model 最多 %d 个字符", sparePartModelMax)
	}
	// 默认 true：新建一件备件的常态是"马上要用"。要建"先别用"的件必须显式
	// 传 enabled=false（指针语义），否则缺省与显式 false 就无法区分。
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	part := &mechops.SparePart{
		PartCode: code, Name: name, Unit: unit, Vendor: vendor, Model: model,
		Enabled:   enabled,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := s.dep.SpareMaster.CreatePart(ctx, part); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, s.partCodeConflict(ctx, code)
		}
		return nil, err
	}
	v := sparePartView(part, 0, 0)
	return &v, nil
}

// UpdateSparePart 改主数据的白名单列。
//
// 两条"看起来该能改、其实不能"的列：
//
//	stock           汇总只读（R-37-9），只能按明细重算
//	discontinued_at 停产有自己的端点（R-36-6 要求先给影响面再生效）
//
// 两者都用 RawMessage 接住并显式 400 —— 静默忽略会让调用方以为改成功了。
func (s *Service) UpdateSparePart(ctx context.Context, sc Scope, id uint64, patch SparePartPatch) (*SparePartView, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, invalid("spare part id is required")
	}
	if hasJSONKey(patch.Stock) {
		return nil, invalid("stock 是只读的汇总列（R-37-9）：它恒等于各库位明细之和，"+
			"要修正请用 POST /v1/mechops/spare-parts/%d/stock-recount 按明细重算", id)
	}
	if hasJSONKey(patch.DiscontinuedAt) {
		return nil, invalid("discontinued_at 不能直接改：停产要先看影响面再确认，"+
			"请用 POST /v1/mechops/spare-parts/%d/discontinue（confirm=false 只返回影响面）", id)
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, id)
	if err != nil {
		return nil, err
	}
	codeChanged := false
	if patch.PartCode != nil {
		code := strings.TrimSpace(*patch.PartCode)
		if code == "" {
			return nil, invalid("part_code cannot be empty")
		}
		if len(code) > sparePartCodeMax {
			return nil, invalid("part_code 最多 %d 个字符", sparePartCodeMax)
		}
		codeChanged = code != part.PartCode
		part.PartCode = code
	}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, invalid("name cannot be empty（改成空字符串会让领用页无法指认这件备件）")
		}
		if len([]rune(name)) > sparePartNameMax {
			return nil, invalid("name 最多 %d 个字符", sparePartNameMax)
		}
		part.Name = name
	}
	if patch.Unit != nil {
		unit := strings.TrimSpace(*patch.Unit)
		if unit == "" {
			return nil, invalid("unit cannot be empty（数量失去单位后无法解释）")
		}
		part.Unit = unit
	}
	if patch.Vendor != nil {
		vendor := strings.TrimSpace(*patch.Vendor)
		if len(vendor) > sparePartVendorMax {
			return nil, invalid("vendor 最多 %d 个字符", sparePartVendorMax)
		}
		part.Vendor = vendor
	}
	if patch.Model != nil {
		model := strings.TrimSpace(*patch.Model)
		if len(model) > sparePartModelMax {
			return nil, invalid("model 最多 %d 个字符", sparePartModelMax)
		}
		part.Model = model
	}
	if patch.Enabled != nil {
		// 停用**不动历史引用**：已领用的记录仍指向这件备件（R-36-1 要求停用件
		// 仍可被领用存量）。这里只改这一个标志，不级联任何行。
		part.Enabled = *patch.Enabled
	}
	if err := s.dep.SpareMaster.UpdatePart(ctx, part); err != nil {
		if errors.Is(err, errs.ErrConflict) && codeChanged {
			return nil, s.partCodeConflict(ctx, part.PartCode)
		}
		return nil, err
	}
	// 回读一次：updated_at 由存储层写（`time.Now()` 在 SQL 那一侧），拿内存里的
	// 结构体去渲染会让响应里的 updated_at 与库里差一次往返。PATCH 是低频动作，
	// 多一次点查换"响应 = 库里现状"是值得的。
	if refreshed, gerr := s.dep.SpareMaster.GetPart(ctx, part.ID); gerr == nil && refreshed != nil {
		part = refreshed
	}
	stock, low, err := s.spareStockSummary(ctx, []uint64{part.ID})
	if err != nil {
		return nil, err
	}
	v := sparePartView(part, stock[part.ID], low[part.ID])
	return &v, nil
}

// DiscontinueSparePart 标记停产：confirm=false 只算影响面，confirm=true 才写。
//
// 为什么必须有"预览"这一步（R-36-6）：停产之后这件件不再进补货建议，而"在库
// 还有 40 个、被 6 个故障绑定、3 张在途单正要用它"这件事如果不先说出来，运维
// 会在下一次补货会上才发现。预览与执行返回同一个结构，前端只需要把
// applied=false 的那次渲染成确认框。
//
// ⚠️ **R-36-6 的"批量"停产（多选一次标记、一次给出总影响面）本期不做**。
// 这是设计 §9 风险表 ①的**预授权降级**（P2 项，砍在四条降级清单的第一位），
// 不是遗漏：单条预览 + 单条生效已经覆盖了"给一个件标停产"的全部后果，而批量
// 只省点击次数、不产生新的业务事实。要补的时候落点在这里（新用例
// `DiscontinueSpareParts(ctx, sc, ids []uint64, in)`，复用同一个
// spareDiscontinueImpact，把每个件的 stock/bindings/open_orders 求和后返回）。
// 前面那句"先给影响面"就是批量版也必须遵守的顺序。
func (s *Service) DiscontinueSparePart(ctx context.Context, sc Scope, id uint64, in *DiscontinueInput) (*DiscontinueImpact, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if in == nil {
		in = &DiscontinueInput{}
	}
	if len([]rune(in.DueNote)) > spareNoteMax {
		return nil, invalid("due_note 最多 %d 个字符", spareNoteMax)
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, id)
	if err != nil {
		return nil, err
	}
	impact, err := s.spareDiscontinueImpact(ctx, part)
	if err != nil {
		return nil, err
	}
	if part.DiscontinuedAt != nil {
		// 幂等（R-36-1：已停产 → 200）。**不改日期**：改了之后"这个件哪一天
		// 停产的"就再也答不对了，而这个日期是采购与报表在用的东西。
		impact.Applied = false
		impact.AlreadyDiscontinued = true
		impact.DiscontinuedAt = part.DiscontinuedAt
		impact.Message = "该备件已于 " + part.DiscontinuedAt.Format("2006-01-02") +
			" 标记停产，本次未改动（停产是不可回退的主数据决定；如需恢复采购，请新登记一件备件）"
		return impact, nil
	}
	if !in.Confirm {
		impact.Applied = false
		impact.Message = "预览：确认后该备件将被标记为停产 —— 不再进入补货建议，但在库的 " +
			strconv.Itoa(impact.StockTotal) + " 个仍可被领用（消耗存量）；" +
			"已有的故障绑定与在途工单不会因此改变"
		impact.Actions = []ErrorAction{{
			Action: "confirm_discontinue",
			Label:  "确认停产（请求体 {\"confirm\":true}）",
			Method: "POST",
			Path:   "/v1/mechops/spare-parts/" + strconv.FormatUint(part.ID, 10) + "/discontinue",
		}}
		return impact, nil
	}
	now := time.Now()
	changed, err := s.dep.SpareMaster.DiscontinuePart(ctx, part.ID, now)
	if err != nil {
		return nil, err
	}
	impact.Applied = changed
	if changed {
		at := now
		impact.DiscontinuedAt = &at
		impact.Message = "已标记停产。在库的 " + strconv.Itoa(impact.StockTotal) +
			" 个仍可被领用；补货建议与故障推荐里不再出现该备件"
	} else {
		// 并发下别人先写了：读回真实日期，别把"我这次写的 now"报成生效时间。
		if refreshed, gerr := s.dep.SpareMaster.GetPart(ctx, part.ID); gerr == nil && refreshed != nil {
			impact.DiscontinuedAt = refreshed.DiscontinuedAt
			impact.AlreadyDiscontinued = true
		}
		impact.Message = "该备件已被（并发请求）标记停产，本次未改动"
	}
	if in.DueNote != "" {
		// 表里没有 note 列（设计只允许加 enabled），所以说明只进审计 payload。
		// 在响应里写出来是为了让人知道它到底存到了哪里，而不是悄悄丢掉。
		impact.NoteField = "audit"
	}
	return impact, nil
}

// spareDiscontinueImpact 算影响面（在库数量 / 绑定的故障数 / 在途工单数）。
func (s *Service) spareDiscontinueImpact(ctx context.Context, part *mechops.SparePart) (*DiscontinueImpact, error) {
	stock, err := s.dep.SpareMaster.StockTotal(ctx, []uint64{part.ID})
	if err != nil {
		return nil, err
	}
	bindings, err := s.dep.SpareMaster.CountBindings(ctx, part.ID)
	if err != nil {
		return nil, err
	}
	openOrders, truncated, err := s.dep.SpareMaster.OpenOrderRefs(ctx, part.ID, 0)
	if err != nil {
		return nil, err
	}
	return &DiscontinueImpact{
		PartID:              part.ID,
		PartCode:            part.PartCode,
		Name:                part.Name,
		StockTotal:          stock[part.ID],
		Bindings:            bindings,
		OpenOrders:          openOrders,
		OpenOrdersTruncated: truncated,
	}, nil
}

// RecountSparePartStock 按明细重算汇总（端点属 T-37，用例先立住）。
//
// 为什么归 T-37 的端点却在本切片写用例：设计 §7.1 的 T36-2 文件清单要求
// store.RecountPartStock 与主数据一起交付（它与 stock 列的读写路径是同一件事），
// 而 §3.2 把**端点**（POST /spare-parts/{id}/stock-recount）排在 T-37 的库存
// 面里。用例就着存储方法一起写完，T-37 只需挂路由，不必再碰主数据文件。
func (s *Service) RecountSparePartStock(ctx context.Context, sc Scope, id uint64) (*Recount, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	before, after, err := s.dep.SpareMaster.RecountPartStock(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Recount{PartID: id, Before: before, After: after, Changed: before != after}, nil
}

// partCodeConflict 回查占用这个编码的活行，拼出可执行 409。
func (s *Service) partCodeConflict(ctx context.Context, code string) error {
	out := &partCodeConflictError{Code: code}
	existing, err := s.dep.SpareMaster.GetPartByCode(ctx, code)
	switch {
	case err == nil && existing != nil:
		out.Existing = &PartRef{
			ID:             existing.ID,
			PartCode:       existing.PartCode,
			Name:           existing.Name,
			Enabled:        existing.Enabled,
			Discontinued:   existing.DiscontinuedAt != nil,
			DiscontinuedAt: existing.DiscontinuedAt,
		}
	case err != nil && !errors.Is(err, errs.ErrNotFound):
		// 回查自己失败（DB 抖动）：**不把内部错误吞层成 409 的 details**，
		// 也不编造名称。文案里已经给了"去哪儿确认现状"这一步。
		s.log.Warn("mechops: part code conflict lookup failed", "code", code, "err", err)
	}
	return out
}

// hasJSONKey 报告一个 RawMessage 字段是否"真的带了值"（null 与缺键都算没带）。
//
// 为什么要区分 `null`：前端把整个表单序列化回来时常常带 `"stock": null`，
// 那不是"想改 stock"，直接 400 会逼着每个客户端自己剔除空字段。
func hasJSONKey(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}
