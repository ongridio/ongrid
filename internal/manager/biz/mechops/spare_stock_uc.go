package mechops

// ---------------------------------------------------------------------------
// T-37 / FR-504 两级库存、看板与领用的用例
//
// 这一层做的是"闭集校验 + 方向判定 + 组装"，存储层没有一句业务判断；而
// **所有事务都在 store 层的一个复合方法里**（IssueParts / OpenReplenishment /
// CreateTransfer / ReceiveReplenishment）。本文件里不出现 gorm、不出现
// Transaction —— 这是分层的可检查之处。
//
// 六条必须写清楚的口径：
//
//  1. **库存的唯一事实源是「某件在某库位有多少」**（分地点明细）。备件上的
//     stock 是缓存，只有"按明细重算"能纠正它（R-37-9 / R-37-11）。
//  2. **领用不看备件的 enabled / discontinued，只看库位是否停用**（D-3 裁定）：
//     R-36-1 的验收原文是"停用/停产的备件**仍可被领用**（消耗现有库存）"，
//     所以领用路径上唯一的"不能用"是「库位已停用」（R-37-1）。
//     反过来，**补货建议**（扫码空箱 / open 补货单列表）必须排除这两类件 ——
//     它们是"不再是有效主数据 / 不再采购"，不该出现在"该补什么"里。
//  3. **补货方向恒为自上而下**（R-37-2）：站级柜 ← 本中心库、中心库 ← 集团库、
//     车载 ← 所属中心库。跨级/逆向导出的不是 403 而是 **400 + "请先调拨到
//     上级/下级库位"**：用户有权限，改的是请求本身。
//  4. **跨中心是 409 不是 403**（沿用 dispatch_uc.go:15 的既有裁定）：403 会让
//     用户去求权限，而他有权限；真正的问题是"这个库位不在你的路段"。
//  5. **"仅应急"必须带换回日期，"需改造"必须带班组长确认**（R-36-4 / R-36-5）。
//     两条都落在**领用行**上（替代关系的后果只在被实际领用时才产生），
//     缺一 → 400，且文案要说出缺什么、怎么补。
//  6. **失败一次说清**（R-C-3）：所有 4xx 都带"发生了什么 + 下一步能做什么"。
//     只有错误码的 409 视为未完成。
// ---------------------------------------------------------------------------

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// issueLineMax 是一次领用的行数上限（R-37-4：1–20 行）。
	//
	// 上限挡的不是"批量领用"，是"一次误提交把整柜搬空"：20 行已经覆盖
	// "换一整套设备"的极端场景，再多就该拆成多次领用（每次一行流水，
	// 事后追责才追得清）。
	issueLineMax = 20
	// locationCodeMax 与 mechops_stock_locations.location_code 的 size:64 对齐。
	locationCodeMax = 64
	// locationNameMax 与 name 的 size:128 对齐。
	locationNameMax = 128
	// stockNoteMax 与 mechops_replenishments.note 的 size:255 对齐。
	stockNoteMax = 255
	// stockQtyMax 是单次补货/到货的数量上限。
	//
	// 与 spareBindingQtyMax 同一理由：挡"多打两个零"。一个站级柜的备件
	// 数量量级是个位到几十，999 已经是极端值。
	stockQtyMax = 999
)

// ---------------------------------------------------------------------------
// 错误形状
// ---------------------------------------------------------------------------

// 库存相关的哨兵。每一个都对应一个可区分的 HTTP code（见 server 的 mapError），
// 而**不是**都退化成 mechops.conflict / mechops.invalid_argument：
// 前端要据此决定弹哪个表单（改数量 / 换库位 / 补货 / 填日期 / 找人确认）。
var (
	// ErrStockShortage 库存不足（409）：整单拒绝，details 带逐行短缺。
	ErrStockShortage = errors.New("mechops.stock_shortage")
	// ErrStockCrossSection 跨中心（409）：库位与工单/去向库位不在同一中心。
	ErrStockCrossSection = errors.New("mechops.stock_cross_section")
	// ErrReplenishDirection 补货方向非法（400）：跨级 / 逆向 / 集团库没有上级。
	ErrReplenishDirection = errors.New("mechops.replenish_direction")
	// ErrLocationSiteConflict 同一点位已有在用的站级柜（409）。
	ErrLocationSiteConflict = errors.New("mechops.location_site_conflict")
	// ErrAdaptedConfirmRequired 「需改造」的替代件缺班组长确认（400）。
	ErrAdaptedConfirmRequired = errors.New("mechops.adapted_confirm_required")
	// ErrReplaceBackRequired 「仅应急」的替代件缺预计换回日期（400）。
	ErrReplaceBackRequired = errors.New("mechops.replace_back_required")
	// ErrReplenishmentClosed 补货单已关闭（409）。
	ErrReplenishmentClosed = errors.New("mechops.replenishment_closed")
)

// ShortageLine 是一行"要几个、只剩几个、差几个"。
//
// 三个数字缺一不可：只给"不足"用户得自己算；只给"只剩 1 个"用户不知道自己要
// 几个（一行可能是别的行改过的数量）；只给"差 2 个"用户不知道该把数量改成几。
type ShortageLine struct {
	LineNo       int    `json:"line_no"`
	SparePartID  uint64 `json:"spare_part_id"`
	PartCode     string `json:"part_code"`
	LocationID   uint64 `json:"location_id"`
	LocationCode string `json:"location_code"`
	QtyRequested int    `json:"requested"`
	QtyAvailable int    `json:"available"`
	QtyShortage  int    `json:"shortage"`
}

// ShortageDetail 是 409 body 的 details 段。
type ShortageDetail struct {
	Lines   []ShortageLine `json:"lines"`
	Actions []ErrorAction  `json:"actions"`
}

// ShortageError 是"库存不足，整单未生效"的 409。
//
// **由 store 构造**（判定发生在事务里，见 store.spare_stock.go 的 IssueParts），
// biz 只负责往上透传 —— 这也是它必须导出的唯一理由。它同时 Is(ErrStockShortage)
// 与 Is(errs.ErrConflict)：mapError 里那条分支必须排在 errs.ErrConflict 之前，
// 否则前端只看到 mechops.conflict，拿不到逐行短缺。
type ShortageError struct {
	// Title 区分场景（领用失败 / 调拨失败 / 盘点失败），让同一个错误码在
	// 三条路径上都说得出"是哪件事没成"。
	Title string
	Lines []ShortageLine
}

// Error 输出"缺哪几行、各缺多少 + 下一步能做什么"。
func (e *ShortageError) Error() string {
	if e == nil {
		return ErrStockShortage.Error()
	}
	title := e.Title
	if title == "" {
		title = "库存不足，整单未生效"
	}
	if len(e.Lines) == 0 {
		return ErrStockShortage.Error() + ": " + title
	}
	parts := make([]string, 0, len(e.Lines))
	for _, l := range e.Lines {
		ref := l.PartCode
		if ref == "" {
			ref = fmt.Sprintf("#%d", l.SparePartID)
		}
		loc := l.LocationCode
		if loc == "" {
			loc = fmt.Sprintf("#%d", l.LocationID)
		}
		parts = append(parts, fmt.Sprintf("第 %d 行「%s」在「%s」要 %d 个、只剩 %d 个（差 %d 个）",
			l.LineNo, ref, loc, l.QtyRequested, l.QtyAvailable, l.QtyShortage))
	}
	return ErrStockShortage.Error() + ": " + title + "：" + strings.Join(parts, "；") +
		"。下一步：把数量改到不超过剩余量、换一个够货的库位，或先向该库位补货" +
		"（POST /v1/mechops/replenishments 或对该水位扫码空箱）"
}

// Is 同时命中 ErrStockShortage（可区分的 code）与 errs.ErrConflict（409 兜底）。
func (e *ShortageError) Is(target error) bool {
	return target == ErrStockShortage || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段。
//
// 两个可执行动作**恒在**（R-C-3「只报错不给动作不算通过」），**不随明细是否为空
// 变化**：
//
//	reduce_qty   改数量后重提
//	replenish    对缺货的库位发起补货
//
// 为什么"即使 lines 为空也要给动作"：明细为空说明实现没能定位到具体行，而那时
// 用户更需要下一步该干什么 —— 一个 `{"lines":[],"actions":[]}` 的 409 是纯粹
// 的死路（QA 的 D-1 正是这个形状）。所以动作与明细解耦：明细尽力而为，
// 动作无条件给出。
func (e *ShortageError) ErrorDetail() any {
	return ShortageDetail{
		Lines: e.Lines,
		Actions: []ErrorAction{
			{
				Action: "reduce_qty",
				Label:  "把数量改成不超过剩余量后重新提交",
				Method: "POST",
				Path:   "/v1/mechops/orders/{order_id}/part-issues",
			},
			{
				Action: "replenish",
				Label:  "向缺货的库位补货（或对该水位扫码空箱生成补货需求）",
				Method: "POST",
				Path:   "/v1/mechops/replenishments",
			},
		},
	}
}

// ruleError 是本切片里除 ShortageError 之外所有"带 slug 的 4xx"的统一载体。
//
// 为什么不再声明七个近乎同形的类型（crossSectionError / directionError /
// siteConflictError / adaptedError / replaceBackError / closedError ...）：
// 它们的差别只有三处 —— slug、状态码、details，而声明七个类型会让这条差别
// 反而看不出来（T-36 的 partCodeConflictError 之所以单独成类型，是因为它的
// Error() 里有一段"根据既有件状态分支"的逻辑，这里没有）。
// `Is` 同时命中专属哨兵与状态码哨兵，所以 mapError 漏配也只会退化成
// 409/400 而不是 500。
type ruleError struct {
	sentinel error
	kind     error
	msg      string
	detail   any
}

func (e *ruleError) Error() string {
	if e == nil {
		return "mechops.rule"
	}
	if e.sentinel == nil {
		return e.msg
	}
	return e.sentinel.Error() + ": " + e.msg
}

func (e *ruleError) Is(target error) bool {
	return target == e.sentinel || target == e.kind
}

func (e *ruleError) ErrorDetail() any { return e.detail }

// conflictRule 造一个 409 的 ruleError。
func conflictRule(sentinel error, detail any, format string, args ...any) error {
	return &ruleError{sentinel: sentinel, kind: errs.ErrConflict,
		msg: fmt.Sprintf(format, args...), detail: detail}
}

// invalidRule 造一个 400 的 ruleError。
func invalidRule(sentinel error, format string, args ...any) error {
	return &ruleError{sentinel: sentinel, kind: errs.ErrInvalid, msg: fmt.Sprintf(format, args...)}
}

// ---------------------------------------------------------------------------
// 入参 / 出参
// ---------------------------------------------------------------------------

// LocationInput 是 POST /stock-locations 的请求体。
//
// Enabled 用指针：缺省 true 与显式 false 是两件事（同 SparePartInput）。
type LocationInput struct {
	LocationCode string  `json:"location_code"`
	LocationType string  `json:"location_type"`
	SectionCode  string  `json:"section_code"`
	Name         string  `json:"name"`
	SiteID       *uint64 `json:"site_id,omitempty"`
	Enabled      *bool   `json:"enabled,omitempty"`
	// Dom 是库位的中心归属（T-51 P1-1）。**必填**，但"必填"由用例判定：
	// 调用者只有唯一中心时可以省略（自动派生），多中心/无中心必须显式传，
	// 传了就必须在自己授权范围内。三条规则见 resolveWriteDom。
	Dom string `json:"dom,omitempty"`
}

// LocationPatch 是 PATCH /stock-locations/{id} 的请求体（指针语义：缺键 = 不动）。
//
// Dom 用指针：缺键 = 不改中心（绝不能把"没传"当成"改成空串"—— 那会把一条
// 库位变成未归属，而它的水位/流水会跟着所有人一起消失）。
type LocationPatch struct {
	LocationCode *string `json:"location_code,omitempty"`
	LocationType *string `json:"location_type,omitempty"`
	SectionCode  *string `json:"section_code,omitempty"`
	Name         *string `json:"name,omitempty"`
	SiteID       *uint64 `json:"site_id,omitempty"`
	Enabled      *bool   `json:"enabled,omitempty"`
	Dom          *string `json:"dom,omitempty"`
}

// LocationView 是库位的可读形态。
//
// ParentLocationID 是**推导值，不落库**（设计 §四）：库位的层级完全由
// location_type 决定（station/vehicle → center、center → group），存一列
// parent_id 就会造出"两套层级"并在某天互相矛盾。
type LocationView struct {
	ID               uint64    `json:"id"`
	LocationCode     string    `json:"location_code"`
	LocationType     string    `json:"location_type"`
	SectionCode      string    `json:"section_code"`
	Name             string    `json:"name"`
	SiteID           *uint64   `json:"site_id,omitempty"`
	Enabled          bool      `json:"enabled"`
	// Dom 是中心归属（T-51 P1-1）。列表/详情都带出去：前端要能解释"这条库位
	// 属于哪个中心"，而只有后端知道派生结果。
	Dom              string    `json:"dom"`
	ParentLocationID uint64    `json:"parent_location_id"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// LevelInput 是 POST /stock-levels 的请求体（建水位）。
type LevelInput struct {
	PartID       uint64 `json:"part_id"`
	LocationID   uint64 `json:"location_id"`
	MinQty       int    `json:"min_qty"`
	MaxQty       int    `json:"max_qty"`
	ReorderPoint int    `json:"reorder_point"`
	KanbanState  string `json:"kanban_state"`
}

// LevelPatch 是 PATCH /stock-levels/{id} 的请求体。
//
// **没有 qty**：数量只有三条路径能变（领用 / 补货 / 盘点），一条 PATCH 顺手
// 改数量等于绕过全部三条路径的流水与审计。这里用指针表达"缺键 = 不动"，
// 而 qty 根本不出现 —— 带上它会被 decode 忽略还是报错取决于 tag，所以
// 显式用一个 RawMessage 拒掉（见 UpdateStockLevel）。
type LevelPatch struct {
	MinQty       *int    `json:"min_qty,omitempty"`
	MaxQty       *int    `json:"max_qty,omitempty"`
	ReorderPoint *int    `json:"reorder_point,omitempty"`
	KanbanState  *string `json:"kanban_state,omitempty"`
	Qty          *int    `json:"qty,omitempty"`
}

// ScanEmptyResult 是扫码空箱 / 补货单的响应。
type ScanEmptyResult struct {
	ReplenishmentRow
	// Existing=true 表示"本次扫码命中了已有的未完成需求"（R-37-7 的幂等）。
	// 前端据此把提示从"已生成补货需求"换成"这个柜子已经有一条待补货需求"。
	Existing bool `json:"existing"`
	// Message 永远非空：说清"发生了什么、货会从哪来"。
	Message string `json:"message"`
}

// TransferInput 是 POST /replenishments 的请求体（人工调拨 / 入库登记）。
type TransferInput struct {
	PartID         uint64 `json:"part_id"`
	ToLocationID   uint64 `json:"to_location_id"`
	FromLocationID uint64 `json:"from_location_id,omitempty"`
	Qty            int    `json:"qty"`
	Note           string `json:"note,omitempty"`
}

// ReceiveInput 是 POST /replenishments/{id}/receipts 的请求体。
type ReceiveInput struct {
	Qty  int    `json:"qty"`
	Note string `json:"note,omitempty"`
}

// ReplacementInput 是 POST /stock-movements/{id}/replace-back 的请求体。
type ReplacementInput struct {
	ReplacedAt *time.Time `json:"replaced_back_at,omitempty"`
	Note       string     `json:"note,omitempty"`
}

// IssueLineInput 是一条领用行。
//
// 五个字段里三个必填（spare_part_id / location_id / qty），另外两个只在
// "用替代件"时出现：
//
//	SubstituteForPartID  本该用哪个件（被领的件顶替了它）
//	ReplaceBackDueAt     「仅应急」的预计换回日期（R-36-4 必填）
//	ConfirmAdapted       「需改造」的班组长确认（R-36-5 必填）
type IssueLineInput struct {
	SparePartID         uint64     `json:"spare_part_id"`
	LocationID          uint64     `json:"location_id"`
	Qty                 int        `json:"qty"`
	SubstituteForPartID uint64     `json:"substitute_for_part_id,omitempty"`
	ReplaceBackDueAt    *time.Time `json:"replace_back_due_at,omitempty"`
	ConfirmAdapted      bool       `json:"confirm_adapted,omitempty"`
	Note                string     `json:"note,omitempty"`

	// PartCode / LocationCode 是**校验过程中填上的展示列**，不来自请求
	// （`json:"-"` 保证它们不会被调用方伪造）。带着它们走完整条链路是因为
	// 409 的 details 要用：那时事务已在回滚路径上，再回查主数据既慢又可能
	// 查不到（并发软删），而"第 2 行「SP-0007」在「LOC-S01-C」不够"这句话
	// 必须说得出来。
	PartCode     string `json:"-"`
	LocationCode string `json:"-"`
}

// IssuePartsInput 是 POST /orders/{id}/part-issues 的请求体。
//
// **两套字段并存**（设计 §四：旧字段只增不删）：
//
//	items[]                              T-37 的多行形态（1–20 行）
//	spare_part_id / qty / location_id     T-55 的单行形态
//
// 同时出现 → 400。为什么不允许"单行字段当作 items 的第一行"：调用方会以为
// 自己提交了两行（一行在 items、一行在外面），而服务端静默合并成一行，
// 结果是"我明明领了两样，只扣了一样"——这种猜测不该由服务端做。
type IssuePartsInput struct {
	Items []IssueLineInput `json:"items,omitempty"`
	Note  string           `json:"note,omitempty"`

	// 旧单行字段（T-55 兼容，只增不删）。
	SparePartID uint64  `json:"spare_part_id,omitempty"`
	Qty         int     `json:"qty,omitempty"`
	LocationID  *uint64 `json:"location_id,omitempty"`
}

// IssuePartsResult 是一次成功领用的响应。
//
// `events` 是 T-37 的新字段，`event` 是 T-55 的旧字段（只在恰好 1 行时给）。
// 两者同时存在不是冗余：旧客户端读 `event`，新客户端读 `events`，删掉任何
// 一个都会让一边静默拿到空。
type IssuePartsResult struct {
	OrderID uint64                    `json:"order_id"`
	Events  []*mechops.WorkOrderEvent `json:"events"`
	Event   *mechops.WorkOrderEvent   `json:"event,omitempty"`
	// Lines 是逐行的扣减结果（IssueLineResult 定义在 ports.go：它是端口契约的
	// 一部分，store 要按同一形状回填 qty_after / movement_id）。
	Lines []IssueLineResult `json:"lines"`
	// StockMismatch 是本次涉及的各备件"汇总列 − 明细之和"的实时差额。
	// 成功路径上它必须恒为 0（R-37-6 的可断言项），所以这里如实给出来 ——
	// 不为 0 就说明有人绕过写路径改过 stock，而不是本次领用算错了。
	StockMismatch map[uint64]int `json:"stock_mismatch,omitempty"`
}

// ---------------------------------------------------------------------------
// 装配断言
// ---------------------------------------------------------------------------

// requireSpareStock 是 T-37 端口的装配断言。
func (s *Service) requireSpareStock() error {
	if s.dep.SpareStock == nil {
		return fmt.Errorf("%w: mechops.spare_stock_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 库位（R-37-1）
// ---------------------------------------------------------------------------

// upstreamTypeOf 是 R-37-2 的**唯一**层级定义：
//
//	station / vehicle → center
//	center            → group
//	group             → ""（没有上级）
//
// 只写一处：库位树的 parent 推导、补货方向校验、扫码找上级三处都调它。
// 三处各写一份 switch 的后果是某天有一处忘了加新类型，而那表现为"某个库位
// 的补货单永远建不出来"，没人会想到是层级表漏了一行。
func upstreamTypeOf(locationType string) string {
	switch locationType {
	case mechops.LocationTypeStation, mechops.LocationTypeVehicle:
		return mechops.LocationTypeCenter
	case mechops.LocationTypeCenter:
		return mechops.LocationTypeGroup
	}
	return ""
}

// CreateStockLocation 新建一个库位。
func (s *Service) CreateStockLocation(ctx context.Context, sc Scope, in *LocationInput) (*LocationView, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	code := strings.TrimSpace(in.LocationCode)
	name := strings.TrimSpace(in.Name)
	locType := strings.TrimSpace(strings.ToLower(in.LocationType))
	if code == "" {
		return nil, invalid("location_code is required（库位编码是唯一的业务键，扫码与领用都按它指认库位）")
	}
	if len(code) > locationCodeMax {
		return nil, invalid("location_code 最多 %d 个字符（当前 %d）", locationCodeMax, len(code))
	}
	if !mechops.IsValidLocationType(locType) {
		return nil, invalid("location_type %q 不在闭集里（%s）：集团库 → 中心库 → 站级柜/车载，四级构成补货链条",
			in.LocationType, strings.Join(mechops.AllLocationTypes(), " / "))
	}
	if name == "" {
		return nil, invalid("name is required（补货建议与领用页面都按名称展示，空名称会让现场对着编码猜柜子）")
	}
	if len([]rune(name)) > locationNameMax {
		return nil, invalid("name 最多 %d 个字符", locationNameMax)
	}
	if err := s.checkSiteBinding(ctx, locType, in.SiteID, 0); err != nil {
		return nil, err
	}
	// T-51 P1-1：新写入**必须**有 dom（未归属的库位落库后对所有人都不可见，
	// 那种"建成功但再也看不见"是最难查的失败形态，所以在写入口就拒）。
	dom, err := resolveWriteDom(sc, in.Dom)
	if err != nil {
		return nil, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	loc := &mechops.StockLocation{
		LocationCode: code,
		LocationType: locType,
		SectionCode:  strings.TrimSpace(in.SectionCode),
		Dom:          dom,
		Name:         name,
		SiteID:       normalizeSiteID(in.SiteID),
		Enabled:      enabled,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := s.dep.SpareStock.CreateLocation(ctx, loc); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, conflictRule(nil, map[string]any{
				"location_code": code,
				"actions": []ErrorAction{{
					Action: "update_existing", Label: "修改既有那个库位（名称 / 点位 / 启停）",
					Method: "PATCH", Path: "/v1/mechops/stock-locations",
				}},
			}, "库位编码 %q 已被占用。请换一个编码，或直接修改既有那一个："+
				"PATCH /v1/mechops/stock-locations/{id}（先用 GET /v1/mechops/stock-locations?section_code=%s 找到它）",
				code, loc.SectionCode)
		}
		return nil, err
	}
	v := locationView(loc, nil)
	return &v, nil
}

// UpdateStockLocation 改库位的白名单列。
func (s *Service) UpdateStockLocation(ctx context.Context, sc Scope, id uint64, patch LocationPatch) (*LocationView, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, invalid("stock location id is required")
	}
	cur, err := s.mustLocation(ctx, id)
	if err != nil {
		return nil, err
	}
	// T-51 P1-1：改一个我看不见的库位要拒（老行可能是 dom='' 的未归属行 ——
	// 那对任何人都不可见，所以连超管也拒，与 D-6 同一条口径）。
	if err := requireCentreVisible(sc, cur.Dom, ActionSparePartRead, TargetStockLevel, uitoa(cur.ID)); err != nil {
		return nil, err
	}
	loc := *cur
	if patch.LocationCode != nil {
		code := strings.TrimSpace(*patch.LocationCode)
		if code == "" {
			return nil, invalid("location_code cannot be empty")
		}
		if len(code) > locationCodeMax {
			return nil, invalid("location_code 最多 %d 个字符", locationCodeMax)
		}
		loc.LocationCode = code
	}
	if patch.LocationType != nil {
		locType := strings.TrimSpace(strings.ToLower(*patch.LocationType))
		if !mechops.IsValidLocationType(locType) {
			return nil, invalid("location_type %q 不在闭集里（%s）",
				*patch.LocationType, strings.Join(mechops.AllLocationTypes(), " / "))
		}
		loc.LocationType = locType
	}
	if patch.SectionCode != nil {
		loc.SectionCode = strings.TrimSpace(*patch.SectionCode)
	}
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, invalid("name cannot be empty")
		}
		if len([]rune(name)) > locationNameMax {
			return nil, invalid("name 最多 %d 个字符", locationNameMax)
		}
		loc.Name = name
	}
	if patch.SiteID != nil {
		loc.SiteID = normalizeSiteID(patch.SiteID)
	}
	if patch.Enabled != nil {
		// 停用不动历史：既有领用/补货记录仍指向这个库位（R-37-1 原文
		// "历史记录仍正常显示"），这里只改这一个标志。
		loc.Enabled = *patch.Enabled
	}
	if patch.Dom != nil {
		// T-51 P1-1：**允许**改中心归属（库位搬迁/建错中心是真实运维动作），
		// 但必须重新过一遍写侧的三条校验：新 dom 要在授权范围内（否则 403），
		// 留空则按"唯一中心派生"处理（派生不出 → 400）。改完这条库位连带
		// 它的水位/流水/补货/盘点明细一起换中心 —— 那些行没有自己的 dom 列，
		// 全部经由 location_id 派生，所以不改它们才是正确的一致性。
		dom, err := resolveWriteDom(sc, *patch.Dom)
		if err != nil {
			return nil, err
		}
		loc.Dom = dom
	}
	if err := s.checkSiteBinding(ctx, loc.LocationType, loc.SiteID, loc.ID); err != nil {
		return nil, err
	}
	if err := s.dep.SpareStock.UpdateLocation(ctx, &loc); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, conflictRule(nil, nil, "库位编码 %q 已被另一个库位占用，请换一个编码", loc.LocationCode)
		}
		return nil, err
	}
	refreshed, err := s.mustLocation(ctx, id)
	if err != nil {
		return nil, err
	}
	parents := s.locationParents(ctx, sc, refreshed.SectionCode)
	v := locationView(refreshed, parents)
	return &v, nil
}

// ListStockLocations 返回库位列表（含推导出的 parent_location_id）。
func (s *Service) ListStockLocations(ctx context.Context, sc Scope, f StockLocationFilter) ([]LocationView, int64, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-2）：handler 只传 StockLocationFilter，Doms 在这里注入。
	q := StockLocationQueryFor(sc, f)
	q.Page.Normalize()
	if q.Type != "" && !mechops.IsValidLocationType(strings.ToLower(q.Type)) {
		return nil, 0, invalid("type %q 不在闭集里（%s）", q.Type, strings.Join(mechops.AllLocationTypes(), " / "))
	}
	q.Type = strings.ToLower(q.Type)
	locs, total, err := s.dep.SpareStock.ListLocations(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	// 父节点在一次响应内自洽：用**本次返回的集合**推导，而不是再查一次库。
	// 只有一个例外：分页可能把父节点切到别的页，那时 parent 会缺失 ——
	// 所以这里按 section 再补一次"最小 id 的上级候选"，代价是一条轻查询。
	parents := s.locationParents(ctx, sc, q.SectionCode)
	out := make([]LocationView, 0, len(locs))
	for _, l := range locs {
		out = append(out, locationView(l, parents))
	}
	return out, total, nil
}

// locationParents 返回"上级库位"的候选索引：section → 类型 → 最小 id。
//
// 空 section 的查询（列表未按中心过滤）只索引 group（集团库是全域的）。
func (s *Service) locationParents(ctx context.Context, sc Scope, sectionCode string) map[string]uint64 {
	out := make(map[string]uint64, 4)
	// 中心维度：父节点索引也要按 Scope 收窄 —— 否则"父节点是别的中心的库位"
	// 会让列表里的 parent_location_id 指向一条自己看不到的行（T-51 P1-2）。
	doms := domPushdown(sc)
	// 两次查询而不是一次：集团库是**全域**的（section_code 常为空串），
	// 一次只按 center 过滤的查询会让"中心库的上级"永远是 0，于是库位树在
	// 中心库这一层断掉 —— 而页面上表现为"集团库下面什么都没有"。
	queries := []LocationQuery{
		{Page: Page{Page: 1, PageSize: 200}, SectionCode: sectionCode, Doms: doms},
		{Page: Page{Page: 1, PageSize: 200}, Type: mechops.LocationTypeGroup, Doms: doms},
	}
	for _, q := range queries {
		locs, _, err := s.dep.SpareStock.ListLocations(ctx, q)
		if err != nil {
			// 推导父节点失败不该让列表 500：parent 是展示辅助，缺了只是树形
			// 展开少一层。如实留 0（前端把 0 当根节点），原因留日志。
			s.log.Warn("mechops: stock location parents unavailable",
				"section", sectionCode, "type", q.Type, "err", err)
			continue
		}
		for _, l := range locs {
			if l == nil || !l.Enabled {
				continue
			}
			if cur, ok := out[l.LocationType]; !ok || l.ID < cur {
				out[l.LocationType] = l.ID
			}
		}
	}
	return out
}

// locationView 渲染一个库位，parents 为空时 parent 留 0。
func locationView(l *mechops.StockLocation, parents map[string]uint64) LocationView {
	v := LocationView{
		ID: l.ID, LocationCode: l.LocationCode, LocationType: l.LocationType,
		SectionCode: l.SectionCode, Name: l.Name, SiteID: l.SiteID,
		Enabled: l.Enabled, Dom: l.Dom, CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt,
	}
	if parentType := upstreamTypeOf(l.LocationType); parentType != "" && parents != nil {
		v.ParentLocationID = parents[parentType]
		// 自己不能是自己的父节点（同类型同 section 时会发生：两个中心库
		// 互为候选）。这不该让 parent 变成一个环。
		if v.ParentLocationID == l.ID {
			v.ParentLocationID = 0
		}
	}
	return v
}

// checkSiteBinding 校验 R-37-1 的"同一点位只能有一个在用的站级柜"。
//
// 只对**在用的站级柜**生效：车载/中心库/集团库可以绑点位（点位是物理位置，
// 一个中心库也可以落在某个点位上）；而停用的站级柜不占位 —— 否则"先把旧柜
// 停用、再建新柜"这条唯一的换柜路径会被自己挡住。
func (s *Service) checkSiteBinding(ctx context.Context, locationType string, siteID *uint64, excludeID uint64) error {
	if siteID == nil || *siteID == 0 || locationType != mechops.LocationTypeStation {
		return nil
	}
	n, err := s.dep.SpareStock.ActiveStationAtSite(ctx, *siteID, excludeID)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return conflictRule(ErrLocationSiteConflict, map[string]any{
		"site_id": *siteID,
		"actions": []ErrorAction{{
			Action: "reuse_existing", Label: "改用已绑定该点位的那个站级柜（GET /v1/mechops/stock-locations 按点位查）",
			Method: "GET", Path: "/v1/mechops/stock-locations",
		}},
	}, "点位 %d 上已经有一个在用的站级柜（R-37-1：同一点位只能有一个）。"+
		"一个点位挂两个柜子会让补货与盘点都说不清「该去哪个柜子拿」。"+
		"下一步：改用既有那个柜子；若确实要换柜，请先把旧柜停用（PATCH enabled=false）再建新柜", *siteID)
}

// normalizeSiteID 把"显式传 0"当成 nil。
//
// 0 不是合法点位 id，而前端把整个表单序列化回来时常带 `"site_id": 0`。
// 落库成 0 会让 ActiveStationAtSite 的 `site_id = 0` 匹配到一堆无主行。
func normalizeSiteID(v *uint64) *uint64 {
	if v == nil || *v == 0 {
		return nil
	}
	out := *v
	return &out
}

// mustLocation 点查库位。
//
// 走 SpareMaster.GetLocation 而不是在 SpareStockRepo 上再声明一个点查：库位的
// 「存在」只有一处定义（T-36 已经落过），两个端口各给一个 GetLocation 会让
// "软删的库位算不算存在"这件事出现两种答案。
//
// 端口没装配 → 501（不是 404）：那是部署缺陷，不是"这个库位不存在"。
func (s *Service) mustLocation(ctx context.Context, id uint64) (*mechops.StockLocation, error) {
	if s.dep.SpareMaster == nil {
		return nil, fmt.Errorf("%w: mechops.spare_master_not_wired", errs.ErrNotWiredYet)
	}
	if id == 0 {
		return nil, invalid("stock location id is required")
	}
	return s.dep.SpareMaster.GetLocation(ctx, id)
}

// ---------------------------------------------------------------------------
// 分地点水位（R-37-3）
// ---------------------------------------------------------------------------

// UpsertStockLevel 建一条分地点水位。
//
// 四条校验（顺序即状态码顺序）：`0 ≤ 下限 ≤ 上限`、备件与库位都存在、
// kanban 三值闭集、(part, location) 唯一（uk_ssl 兜底 → 409）。
func (s *Service) UpsertStockLevel(ctx context.Context, sc Scope, in *LevelInput) (*LevelRow, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if in.PartID == 0 {
		return nil, invalid("part_id is required")
	}
	if in.LocationID == 0 {
		return nil, invalid("location_id is required（水位是「某件在某库位」的下限与上限，缺库位就没有意义）")
	}
	if err := validateLevelBounds(in.MinQty, in.MaxQty); err != nil {
		return nil, err
	}
	kanban := strings.TrimSpace(strings.ToLower(in.KanbanState))
	if kanban == "" {
		kanban = mechops.KanbanStateFull
	}
	if !mechops.IsValidKanbanState(kanban) {
		return nil, invalid("kanban_state %q 不在闭集里（%s）",
			in.KanbanState, strings.Join(mechops.AllKanbanStates(), " / "))
	}
	if _, err := s.mustPartExists(ctx, in.PartID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// 备件 id 是**请求体的一部分**，不是被寻址的资源 → 400（同
			// IssueParts 对库位的处理）。404 会让前端以为"这个水位没了"。
			return nil, invalid("part_id %d 不存在（或已删除）。请用 GET /v1/mechops/spare-parts 找到备件", in.PartID)
		}
		return nil, err
	}
	if _, err := s.mustLocation(ctx, in.LocationID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, invalid("location_id %d 不存在（或已删除）。请用 GET /v1/mechops/stock-locations 找到库位", in.LocationID)
		}
		return nil, err
	}
	level := &mechops.SpareStockLevel{
		PartID: in.PartID, LocationID: in.LocationID,
		MinQty: in.MinQty, MaxQty: in.MaxQty, ReorderPoint: in.ReorderPoint,
		KanbanState: kanban,
		CreatedAt:   time.Now(), UpdatedAt: time.Now(),
	}
	if err := s.dep.SpareStock.CreateLevel(ctx, level); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, conflictRule(nil, map[string]any{
				"part_id": in.PartID, "location_id": in.LocationID,
				"actions": []ErrorAction{{
					Action: "update_existing", Label: "改那一条水位的下限/上限（PATCH）",
					Method: "PATCH", Path: "/v1/mechops/stock-levels",
				}},
			}, "这个备件在这个库位已经有一条水位记录了（同一 (备件, 库位) 只能有一条）。"+
				"请用 PATCH /v1/mechops/stock-levels/{id} 改它的下限/上限，"+
				"或用 GET /v1/mechops/stock-levels?part_id=%d&location_id=%d 找到它", in.PartID, in.LocationID)
		}
		return nil, err
	}
	return s.loadLevelRow(ctx, level.ID)
}

// UpdateStockLevel 改水位的 min/max/reorder_point/kanban。
func (s *Service) UpdateStockLevel(ctx context.Context, sc Scope, id uint64, patch LevelPatch) (*LevelRow, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, invalid("stock level id is required")
	}
	if patch.Qty != nil {
		// R-37-9：任何接口都不能直接写数量。这里显式 400 而不是"结构体里
		// 没有所以静默忽略"—— 静默忽略会让调用方以为改成功了（同
		// SparePartPatch 对 stock 的处理）。
		return nil, invalid("qty 不能通过 PATCH 修改：库存数量只有三条路径能变（领用扣减 / 补货出入 / 盘点提交），" +
			"每条都会留流水。要修正账实差异请走盘点（POST /v1/mechops/stocktakes），" +
			"要确认汇总与明细是否一致请用 POST /v1/mechops/spare-parts/{id}/stock-recount")
	}
	cur, err := s.dep.SpareStock.GetLevel(ctx, id)
	if err != nil {
		return nil, err
	}
	minQty, maxQty := cur.MinQty, cur.MaxQty
	if patch.MinQty != nil {
		minQty = *patch.MinQty
	}
	if patch.MaxQty != nil {
		maxQty = *patch.MaxQty
	}
	if err := validateLevelBounds(minQty, maxQty); err != nil {
		return nil, err
	}
	level := *cur
	level.MinQty, level.MaxQty = minQty, maxQty
	if patch.ReorderPoint != nil {
		level.ReorderPoint = *patch.ReorderPoint
	}
	if patch.KanbanState != nil {
		kanban := strings.TrimSpace(strings.ToLower(*patch.KanbanState))
		if !mechops.IsValidKanbanState(kanban) {
			return nil, invalid("kanban_state %q 不在闭集里（%s）",
				*patch.KanbanState, strings.Join(mechops.AllKanbanStates(), " / "))
		}
		level.KanbanState = kanban
	}
	if err := s.dep.SpareStock.UpdateLevel(ctx, &level); err != nil {
		return nil, err
	}
	return s.loadLevelRow(ctx, id)
}

// ListStockLevels 是 GET /stock-levels（分地点明细）。
func (s *Service) ListStockLevels(ctx context.Context, sc Scope, f StockLevelFilter) ([]LevelRow, int64, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-2）：Doms 在这里注入，handler 传不进来。
	q := StockLevelQueryFor(sc, f)
	q.Page.Normalize()
	rows, total, err := s.dep.SpareStock.ListLevels(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	// Low 在这里统一填：判定只有一处（LevelRow.ComputeLow），列表/详情/看板
	// 不会各写一遍而其中一处漏掉 `min_qty > 0`。
	for i := range rows {
		rows[i].Low = rows[i].ComputeLow()
	}
	return rows, total, nil
}

// SetKanbanState 只改看板三态（人报：满 / 半 / 空）。
func (s *Service) SetKanbanState(ctx context.Context, sc Scope, levelID uint64, state string) (*LevelRow, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	v := strings.TrimSpace(strings.ToLower(state))
	if !mechops.IsValidKanbanState(v) {
		return nil, invalid("state %q 不在闭集里（%s）", state, strings.Join(mechops.AllKanbanStates(), " / "))
	}
	if err := s.dep.SpareStock.SetKanban(ctx, levelID, v); err != nil {
		return nil, err
	}
	return s.loadLevelRow(ctx, levelID)
}

// validateLevelBounds 校验 R-37-3 的 `0 ≤ 下限 ≤ 上限`。
func validateLevelBounds(minQty, maxQty int) error {
	if minQty < 0 || maxQty < 0 {
		return invalid("min_qty 与 max_qty 都必须 ≥ 0（当前 %d / %d）：负的下限没有物理含义", minQty, maxQty)
	}
	if maxQty > 0 && minQty > maxQty {
		return invalid("下限不能大于上限（当前 min_qty=%d、max_qty=%d）："+
			"下限是「该补货了」，上限是「补到多少」，反过来的话这个库位永远同时「低于下限」与「超过上限」",
			minQty, maxQty)
	}
	return nil
}

// loadLevelRow 回读一条水位的展示投影。
func (s *Service) loadLevelRow(ctx context.Context, id uint64) (*LevelRow, error) {
	cur, err := s.dep.SpareStock.GetLevel(ctx, id)
	if err != nil {
		return nil, err
	}
	rows, _, err := s.dep.SpareStock.ListLevels(ctx, LevelQuery{
		Page: Page{Page: 1, PageSize: 1}, PartID: cur.PartID, LocationID: cur.LocationID,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFound("stock level")
	}
	rows[0].Low = rows[0].ComputeLow()
	return &rows[0], nil
}

// ---------------------------------------------------------------------------
// 扫码空箱（R-37-7）
// ---------------------------------------------------------------------------

// ScanEmpty 是"扫码空箱 → 生成一条补货需求"。
//
// 三件必须成立的事：
//
//	① **不动任何库存数字**（R-37-7 原文）。这里没有一句写 qty 的代码。
//	② 同一 (件, 柜) 已有未完成需求 → 返回既有那一条（200 幂等，不是 409，
//	   也不产生第二条）。
//	③ 补货去向恒为**上级**库位（R-37-2 的边表），集团库没有上级 → 400。
//
// D-3 的口径在这里落地：**停用 / 停产的件不出现在补货建议里**。它们是"不再是
// 有效主数据 / 不再采购"，而补货建议回答的是"该买/该调什么"—— 让它们进来
// 等于让运维去补一件不再用的东西。（注意：领用路径**不看**这两个标志，
// 见 IssueParts。）
func (s *Service) ScanEmpty(ctx context.Context, sc Scope, levelID uint64) (*ScanEmptyResult, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	level, err := s.dep.SpareStock.GetLevel(ctx, levelID)
	if err != nil {
		return nil, err
	}
	part, err := s.mustPartExists(ctx, level.PartID)
	if err != nil {
		return nil, err
	}
	if part.DiscontinuedAt != nil {
		// 数量用**这个水位所在的库位**的 qty，不是编一个 0，也不是跨库位求和：
		// 这条提示是回给"正在扫这个柜子的人"的，他要判断的是"这个柜子还能顶多久"，
		// 而跨库位合计会让他以为柜子里还有货（QA 的 P3 观察：早期版本这里写死 0）。
		return nil, invalidRule(ErrReplenishDirection,
			"备件 %s 已停产（%s）：停产件不再采购，因此不进补货建议（R-36-1）。"+
				"本库位还有 %d 个仍可被领用，用完后请改用替代件或新登记一件备件",
			part.PartCode, part.DiscontinuedAt.Format("2006-01-02"), level.Qty)
	}
	if !part.Enabled {
		return nil, invalidRule(ErrReplenishDirection,
			"备件 %s 已停用（不再是有效主数据）：停用件不进补货建议（R-36-1）。"+
				"在库的余量仍可被领用；若确实需要继续补货，请先启用这件备件（PATCH /v1/mechops/spare-parts/%d）",
			part.PartCode, part.ID)
	}
	loc, err := s.mustLocation(ctx, level.LocationID)
	if err != nil {
		return nil, err
	}
	if !loc.Enabled {
		return nil, invalid("库位 %s 已停用：停用的库位不发起补货（R-37-1）。请先启用该库位", loc.LocationCode)
	}
	upstream, err := s.upstreamFor(ctx, loc)
	if err != nil {
		return nil, err
	}
	requested := level.MaxQty
	extraNote := ""
	if requested <= 0 {
		// 没配上限时需求量恒为 1：M 必须冻结（否则"已到 N/M"没有分母），
		// 而 1 是扫码空箱最保守的解读 —— "先送一箱来"。这句话必须说出来，
		// 否则用户会以为系统知道要补多少。
		requested = 1
		extraNote = "（该库位未配置上限 max_qty，需求量按 1 冻结；建议补上水位后再扫码）"
	}
	row, existing, err := s.dep.SpareStock.OpenReplenishment(ctx, OpenReplenishmentWrite{
		ReplCode:       newReplenishmentCode("RP"),
		PartID:         part.ID,
		PartCode:       part.PartCode,
		ToLocationID:   loc.ID,
		FromLocationID: upstream.ID,
		RequestedQty:   requested,
		LevelID:        level.ID,
		Source:         mechops.ReplenishmentSourceKanbanScan,
		Note:           "扫码空箱",
		CreatedBy:      sc.UserID,
		ActorName:      sc.UserName,
	})
	if err != nil {
		return nil, err
	}
	out := &ScanEmptyResult{ReplenishmentRow: *row, Existing: existing}
	if existing {
		out.Message = fmt.Sprintf("这个柜子已经有一条待补货需求（%s，已到 %s），本次扫码没有新建。"+
			"货会从「%s」发出；到货后请在补货单上登记到货", row.ReplCode, row.Progress(), row.FromLocationCode)
	} else {
		out.Message = fmt.Sprintf("已生成补货需求 %s：%s 从「%s」补 %d 个到「%s」%s。"+
			"库存数字没有任何变化（R-37-7），看板已置为空；到货后请登记到货",
			row.ReplCode, row.PartCode, row.FromLocationCode, requested, row.ToLocationCode, extraNote)
	}
	return out, nil
}

// upstreamFor 取一个库位的上级库位，并按 R-37-2 报出"为什么没有"。
func (s *Service) upstreamFor(ctx context.Context, loc *mechops.StockLocation) (*mechops.StockLocation, error) {
	parentType := upstreamTypeOf(loc.LocationType)
	if parentType == "" {
		return nil, invalidRule(ErrReplenishDirection,
			"库位「%s」是%s，没有上级库位：补货方向恒为自上而下（站级柜/车载 ← 中心库 ← 集团库），"+
				"集团库的货只能通过采购入库，本平台不管采购（PRD §1.2）",
			loc.LocationCode, locationTypeLabel(loc.LocationType))
	}
	up, err := s.dep.SpareStock.UpstreamLocation(ctx, loc.SectionCode, parentType)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, invalidRule(ErrReplenishDirection,
				"库位「%s」在中心 %q 下找不到可用的%s：补货方向恒为自上而下，跨级或逆向的补货没有路径。"+
					"请先建好上级库位（POST /v1/mechops/stock-locations），或先调拨到上级/下级库位",
				loc.LocationCode, loc.SectionCode, locationTypeLabel(parentType))
		}
		return nil, err
	}
	return up, nil
}

// locationTypeLabel 把四类库位翻译成人话（错误文案用）。
func locationTypeLabel(t string) string {
	switch t {
	case mechops.LocationTypeGroup:
		return "集团库"
	case mechops.LocationTypeCenter:
		return "中心库"
	case mechops.LocationTypeStation:
		return "站级柜"
	case mechops.LocationTypeVehicle:
		return "车载库"
	}
	return "库位（未知类型 " + t + "）"
}

// ---------------------------------------------------------------------------
// 补货入库 / 调拨登记（R-37-8）
// ---------------------------------------------------------------------------

// CreateReplenishment 登记一次人工调拨/入库（一次成交，state=fulfilled）。
//
// 方向校验（R-37-2）三条：
//
//	① 去向不能是集团库（它没有上级，只能采购入库）
//	② 来源必须是去向的**直接上级类型**（站级柜/车载 ← 中心库、中心库 ← 集团库）
//	③ 同中心（集团库不受限）—— 跨中心横向调拨 → 409（Q-3：跨中心会让成本
//	   归集错乱，且 B 中心库管失去对实物掌控）
func (s *Service) CreateReplenishment(ctx context.Context, sc Scope, in *TransferInput) (*ScanEmptyResult, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if in.PartID == 0 {
		return nil, invalid("part_id is required")
	}
	if in.ToLocationID == 0 {
		return nil, invalid("to_location_id is required（货要补到哪个库位）")
	}
	if in.Qty <= 0 {
		return nil, invalid("qty 必须大于 0（当前 %d）：0 个的调拨没有意义，负数没有物理含义", in.Qty)
	}
	if in.Qty > stockQtyMax {
		return nil, invalid("qty 不能超过 %d（当前 %d）：它会被原样当成一次搬运量，多一位数就是十倍的货", stockQtyMax, in.Qty)
	}
	note := strings.TrimSpace(in.Note)
	if len([]rune(note)) > stockNoteMax {
		return nil, invalid("note 最多 %d 个字符", stockNoteMax)
	}
	part, err := s.mustPartExists(ctx, in.PartID)
	if err != nil {
		return nil, err
	}
	to, err := s.mustLocation(ctx, in.ToLocationID)
	if err != nil {
		return nil, err
	}
	if !to.Enabled {
		return nil, invalid("去向库位 %s 已停用：停用的库位不入库（R-37-1）", to.LocationCode)
	}
	var from *mechops.StockLocation
	if in.FromLocationID != 0 {
		if from, err = s.mustLocation(ctx, in.FromLocationID); err != nil {
			return nil, err
		}
	} else if from, err = s.upstreamFor(ctx, to); err != nil {
		return nil, err
	}
	if err := validateTransferDirection(ctx, s, from, to); err != nil {
		return nil, err
	}
	row, err := s.dep.SpareStock.CreateTransfer(ctx, TransferWrite{
		ReplCode:       newReplenishmentCode("TR"),
		PartID:         part.ID,
		PartCode:       part.PartCode,
		FromLocationID: from.ID,
		FromCode:       from.LocationCode,
		ToLocationID:   to.ID,
		ToCode:         to.LocationCode,
		Qty:            in.Qty,
		Note:           note,
		CreatedBy:      sc.UserID,
		ActorName:      sc.UserName,
	})
	if err != nil {
		return nil, err
	}
	return &ScanEmptyResult{
		ReplenishmentRow: *row,
		Message: fmt.Sprintf("已登记 %s：%s 从「%s」调 %d 个到「%s」（一次成交，库存已同步）。"+
			"去库位减少、来库位增加，两条流水挂在同一张补货单上，可追",
			row.ReplCode, row.PartCode, row.FromLocationCode, row.RequestedQty, row.ToLocationCode),
	}, nil
}

// validateTransferDirection 是 R-37-2 的唯一实现（跨级 / 逆向 / 跨中心）。
func validateTransferDirection(ctx context.Context, s *Service, from, to *mechops.StockLocation) error {
	parentType := upstreamTypeOf(to.LocationType)
	if parentType == "" {
		return invalidRule(ErrReplenishDirection,
			"去向库位「%s」是%s，没有上级：货不可能「从上级补进来」。集团库的入库只能通过采购（PRD §1.2 不做采购）",
			to.LocationCode, locationTypeLabel(to.LocationType))
	}
	if from.LocationType != parentType {
		return invalidRule(ErrReplenishDirection,
			"补货方向非法：%s「%s」的上级只能是%s，而来源是%s「%s」。"+
				"方向恒为自上而下（站级柜/车载 ← 本中心库 ← 集团库），跨级或逆向的补货会让中间那一级的账永远对不上。"+
				"请先调拨到上级/下级库位：站级柜之间调货要先经过中心库",
			locationTypeLabel(to.LocationType), to.LocationCode,
			locationTypeLabel(parentType),
			locationTypeLabel(from.LocationType), from.LocationCode)
	}
	if !from.Enabled {
		return invalid("来源库位 %s 已停用：停用的库位不出库（R-37-1）", from.LocationCode)
	}
	// 集团库是全域的，不受 section 约束；其余两侧必须同中心（Q-3）。
	if from.LocationType != mechops.LocationTypeGroup &&
		from.SectionCode != "" && to.SectionCode != "" &&
		from.SectionCode != to.SectionCode {
		return conflictRule(ErrStockCrossSection, map[string]any{
			"from_location_id": from.ID, "from_section": from.SectionCode,
			"to_location_id": to.ID, "to_section": to.SectionCode,
			"actions": []ErrorAction{{
				Action: "transfer_via_section", Label: "先在各自中心内部调拨（跨中心需走正式调拨流程）",
				Method: "POST", Path: "/v1/mechops/replenishments",
			}},
		}, "不允许跨中心横向调拨：来源「%s」属中心 %q，去向「%s」属中心 %q。"+
			"跨中心调拨会让成本归集错乱，并让来源中心的库管失去对实物的掌控（Q-3）。"+
			"下一步：先在各自中心内部调拨，跨中心的需求请走正式调拨流程",
			from.LocationCode, from.SectionCode, to.LocationCode, to.SectionCode)
	}
	return nil
}

// ReceiveReplenishment 登记一次到货（部分入库 → 需求保留并显示"已到 N/M"）。
func (s *Service) ReceiveReplenishment(ctx context.Context, sc Scope, replID uint64, in *ReceiveInput) (*ScanEmptyResult, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if in.Qty <= 0 {
		return nil, invalid("qty 必须大于 0（当前 %d）", in.Qty)
	}
	if in.Qty > stockQtyMax {
		return nil, invalid("qty 不能超过 %d（当前 %d）", stockQtyMax, in.Qty)
	}
	row, err := s.dep.SpareStock.ReceiveReplenishment(ctx, ReceiveWrite{
		ReplenishmentID: replID, Qty: in.Qty, ActorName: sc.UserName, Note: in.Note,
	})
	if err != nil {
		return nil, err
	}
	out := &ScanEmptyResult{ReplenishmentRow: *row}
	if row.State == mechops.ReplenishmentStateOpen {
		out.Message = fmt.Sprintf("已到 %s：%s 还差 %d 个（需求保留，达到 %d 个后自动关闭）",
			row.Progress(), row.ReplCode, row.RequestedQty-row.ReceivedQty, row.RequestedQty)
	} else {
		out.Message = fmt.Sprintf("已到 %s：%s 已满足需求量，补货单已自动关闭。"+
			"若这条需求是扫码产生的，现在可以对那个水位重新扫码来开启下一轮（open_key 已释放）",
			row.Progress(), row.ReplCode)
	}
	return out, nil
}

// ListReplenishments 是 GET /replenishments。
//
// 只看 open 时**排除停用/停产的件**（D-3：补货建议列表的口径），历史单据
// 照常返回 —— 停用/停产件的既有补货记录仍然是真实的履约事实。
func (s *Service) ListReplenishments(ctx context.Context, sc Scope, f ReplenishmentFilter) ([]ReplenishmentRow, int64, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-2）：Doms 由这里注入。
	q := ReplenishmentQueryFor(sc, f)
	q.Page.Normalize()
	state := strings.TrimSpace(strings.ToLower(q.State))
	if state != "" && !mechops.IsValidReplenishmentState(state) {
		return nil, 0, invalid("state %q 不在闭集里（%s / %s / %s）",
			q.State, mechops.ReplenishmentStateOpen,
			mechops.ReplenishmentStateFulfilled, mechops.ReplenishmentStateCancelled)
	}
	q.State = state
	q.ExcludeRetiredParts = state == mechops.ReplenishmentStateOpen
	return s.dep.SpareStock.ListReplenishments(ctx, q)
}

// GetReplenishment 点查一条补货单。
//
// T-51 P1-2：详情不能漏数据。中心从**去向库位**取（与列表同一个口径），
// 跨中心 403 out_of_center；去向库位是未归属（dom=''）时同样 403 —— 对任何人
// 都不可见（含超管，D-6）。
func (s *Service) GetReplenishment(ctx context.Context, sc Scope, id uint64) (*ReplenishmentRow, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	row, err := s.dep.SpareStock.GetReplenishment(ctx, id)
	if err != nil {
		return nil, err
	}
	loc, err := s.mustLocation(ctx, row.ToLocationID)
	if err != nil {
		return nil, err
	}
	if err := requireDerivedCentreVisible(sc, loc.Dom, ActionReplenishmentRd, TargetReplenishment, uitoa(row.ID)); err != nil {
		return nil, err
	}
	return row, nil
}

// ---------------------------------------------------------------------------
// 流水与待换回（R-37-10 / R-36-4）
// ---------------------------------------------------------------------------

// ListStockMovements 是 GET /stock-movements。
func (s *Service) ListStockMovements(ctx context.Context, sc Scope, f MovementFilter) ([]MovementRow, int64, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, 0, err
	}
	// 两层分离（T-51 P1-2）：Doms 在这里注入。
	q := MovementQueryFor(sc, f)
	q.Page.Normalize()
	if q.MovementType != "" && !mechops.IsValidMovementType(strings.ToLower(q.MovementType)) {
		return nil, 0, invalid("movement_type %q 不在闭集里（%s）",
			q.MovementType, strings.Join(mechops.AllMovementTypes(), " / "))
	}
	q.MovementType = strings.ToLower(q.MovementType)
	if q.From != nil && q.To != nil && q.From.After(*q.To) {
		return nil, 0, invalid("from 不能晚于 to（%s > %s）",
			q.From.Format(time.RFC3339), q.To.Format(time.RFC3339))
	}
	return s.dep.SpareStock.ListStockMovements(ctx, q)
}

// MarkReplacedBack 登记"应急替代件已换回原型号"。
//
// 它是 R-36-4 那条门禁的**唯一出口**：没有它，领过应急替代件的工单永久关不掉。
// 幂等（已换回再点一次返回现状），理由见 store.MarkReplacedBack。
func (s *Service) MarkReplacedBack(ctx context.Context, sc Scope, movementID uint64, in *ReplacementInput) (*MovementRow, error) {
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	at := time.Now()
	if in != nil && in.ReplacedAt != nil {
		at = *in.ReplacedAt
	}
	if at.After(time.Now().Add(time.Minute)) {
		// 允许一分钟的时钟漂移：现场设备时间常不准，但"未来一小时换回的"
		// 一定是填错了，而它会污染"是否逾期"的判断。
		return nil, invalid("replaced_back_at 不能是未来时间（%s）：换回是已发生的事", at.Format(time.RFC3339))
	}
	// D-6：它是关单门禁的**唯一出口**，所以不能"谁都能点"。
	//
	// 写之前先按 id 读回这条流水，拿到它挂的那张工单，再走与领用**同一层**的
	// requireDomain（跨中心 → 403）。不校验的后果是：任何持 orders:write 的人
	// 都能把别人中心的一张单的欠账抹掉，而关单门禁读的正是这一列。
	mv, err := s.movementByID(ctx, movementID)
	if err != nil {
		return nil, err
	}
	if err := s.requireMovementAccess(ctx, sc, mv); err != nil {
		return nil, err
	}
	return s.dep.SpareStock.MarkReplacedBack(ctx, movementID, at)
}

// movementByID 点查一条流水（走 `SpareStockRepo.Movement`，一次读就是一次点查）。
func (s *Service) movementByID(ctx context.Context, id uint64) (*MovementRow, error) {
	return s.dep.SpareStock.Movement(ctx, id)
}

// requireMovementAccess 校验调用者对"这条流水所属的那张工单"有没有数据权限。
//
// 四条口径（D-6：这是关单门禁的**唯一出口**，一个没有归属校验的出口等于
// "任何持 orders:write 的人都能替别的中心销账"）：
//
//	① 只对**工单来源**的流水校验 —— 调拨/盘点的流水没有所属中心，谈不上 dom。
//	   （`replace-back` 只可能落在 issue 流水上，这一条是防御性分支。）
//	② 与领用同一条 `requireDomain`（跨 dom → 403），不另造一套判断。
//	③ **找不到工单 → 404，不 fail-open**：查不到归属就说明"这条流水指向一张
//	   不存在的单"，那是数据问题，不能当成"放行"。fail-open 的后果是这条校验
//	   在脏数据上静默失效，而调用方看不出差别。
//	④ **不做 F 的 assignee 校验**（领用那边做了）：换回是"件装好了就登记"的
//	   事后动作，换班之后的接手人、班组长都可以登记。dom 是硬边界，assignee 是
//	   软归属 —— 后者拿来卡这个动作只会让人去改数据库。
//
// 工单端口未装配 → 501：既然这一步是**门禁**（而不是"可选的展示辅助"），
// 就绝不能因为装配缺失而静默放行（同 requireSpareStock 的口径）。
func (s *Service) requireMovementAccess(ctx context.Context, sc Scope, mv *MovementRow) error {
	if mv == nil || mv.SourceType != mechops.MovementSourceWorkOrder {
		return nil
	}
	if s.dep.Orders == nil {
		return fmt.Errorf("%w: mechops.orders_not_wired", errs.ErrNotWiredYet)
	}
	order, err := s.dep.Orders.GetOrder(ctx, mv.SourceID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return notFound(fmt.Sprintf("work order %d（流水 #%d 指向的通单不存在，无法校验归属）",
				mv.SourceID, mv.ID))
		}
		return err
	}
	return requireDomain(sc, order.Dom)
}

// ---------------------------------------------------------------------------
// 领用（R-37-4 / R-37-5 / R-37-6）
// ---------------------------------------------------------------------------

// IssueParts 是一次领用（1–20 行）的用例。
//
// 校验顺序即状态码顺序（设计 §3.2）：
//
//	① 行数 1..20、每行 part_id>0 且 qty>0                → 400
//	② 工单存在                                            → 404
//	③ 跨 dom                                             → 403
//	④ F 只能在自己的单上领件                              → 403
//	⑤ 工单已取消                                          → 409
//	⑥ 每行备件存在                                        → 404
//	⑦ 每行库位必填且存在（库位是入参，不是资源路径）      → 400
//	⑧ 库位 section == 工单 section                        → 409（Q-3 / 设计 §零⑤）
//	⑨ 库位停用 → 400（R-37-1）；备件的 enabled/discontinued **不看**（D-3）
//	⑩ 替代件的兼容级别后果（换回日期 / 班组长确认）       → 400
//
// 为什么 ⑥⑦ 排在 ⑤ 之后：先回答"这张单能不能动"，再回答"你填的东西对不对"。
// 反过来的话，一张已取消的单配一个填错的库位会报 400，用户改完库位才看到
// 409 —— 白改一次。
func (s *Service) IssueParts(ctx context.Context, sc Scope, orderID uint64, in *IssuePartsInput) (*IssuePartsResult, error) {
	// 入参形状先判，再判端口：`qty=0` 是一个**请求错误**（400），不该因为
	// 某个端口没装配而变成 501 —— 501 是部署问题，让用户看到它等于把系统
	// 的配置错误报成"你填错了"（反过来的顺序则是把请求错误报成部署错误）。
	lines, err := normalizeIssueInput(in)
	if err != nil {
		return nil, err
	}
	if len([]rune(in.Note)) > spareNoteMaxRunes {
		return nil, invalid("note 最多 %d 个字符（当前 %d）：它会原样写进工单事件，超长会被库拒绝",
			spareNoteMaxRunes, len([]rune(in.Note)))
	}
	if s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: mechops.orders_not_wired", errs.ErrNotWiredYet)
	}
	order, err := s.dep.Orders.GetOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if err := requireDomain(sc, order.Dom); err != nil {
		return nil, err
	}
	if err := checkIssueActor(sc, order); err != nil {
		return nil, err
	}
	if order.Status == mechops.OrderCancelled {
		return nil, conflict("order %s is cancelled（已取消的单不能再领件：领用会挂到一张永远不会被结算的工单上）", order.OrderNo)
	}
	if err := s.requireSpareStock(); err != nil {
		return nil, err
	}
	partIDs := make([]uint64, 0, len(lines))
	locationIDs := make([]uint64, 0, len(lines))
	for _, l := range lines {
		partIDs = append(partIDs, l.SparePartID)
		if l.LocationID != 0 {
			locationIDs = append(locationIDs, l.LocationID)
		}
	}
	ictx, err := s.dep.SpareStock.LoadIssueContext(ctx, partIDs, locationIDs)
	if err != nil {
		return nil, err
	}
	// gateSections 是本次领用涉及的**中心**集合（去重），喂给 ⑧ 的盘点门禁。
	//
	// 为什么按 section_code 而不是 location_id 收窄（G-1）：门禁的作用域必须
	// 与"盘点单能表达的作用域"对齐，而盘点单的 section_code 是它唯一能在 SQL
	// 里被等值过滤的维度。按库位收窄会漏掉 `part_ids=[某件]` 这种"不指定库位、
	// 覆盖全库"的单；按中心收窄只会多封（同中心别的柜），不会漏封。
	// 空串（库位未指派中心）剔除：`IN ('')` 会命中全部"跨中心"盘点单，把无关的
	// 领用一起封掉，而空中心库位本来就游离在中心账之外（见 store 側的长注释）。
	gateSections := make([]string, 0, len(lines))
	gateSeen := make(map[string]struct{}, len(lines))
	for i := range lines {
		line := &lines[i]
		no := i + 1
		part, ok := ictx.Parts[line.SparePartID]
		if !ok {
			return nil, notFound(fmt.Sprintf("spare part %d（第 %d 行）", line.SparePartID, no))
		}
		line.PartCode = part.PartCode
		// ⑦ 库位必填：它排在"备件存在"之后，因为缺库位是**这一行写漏了**，
		// 而备件不存在是"这件件根本没进系统"—— 后者更该先报（否则用户会去
		// 找一个库位，而真正的问题是这件件不在主数据里）。
		if line.LocationID == 0 {
			return nil, invalid("第 %d 行缺 location_id：领用扣减是**按库位**记账的，"+
				"没有库位就不知道该扣哪个柜子（R-37-4）。请用 GET /v1/mechops/stock-levels?part_id=%d 看这个件在哪些库位有货",
				no, line.SparePartID)
		}
		loc, ok := ictx.Locations[line.LocationID]
		if !ok {
			// 库位是请求体的一部分，不是被寻址的资源 → 400 而不是 404。
			// 404 会让前端把"库位填错了"当成"工单没了"。
			return nil, invalid("第 %d 行的 location_id %d 不存在（或已删除）。请用 GET /v1/mechops/stock-locations 确认库位",
				no, line.LocationID)
		}
		line.LocationCode = loc.LocationCode
		// 收集本行库位所属中心（供 ⑧ 的盘点门禁做 IN 过滤）。放在这里而不是
		// 循环外：loc 是本轮刚解析出来的，再查一次就是多一批点查。
		if code := strings.TrimSpace(loc.SectionCode); code != "" {
			if _, dup := gateSeen[code]; !dup {
				gateSeen[code] = struct{}{}
				gateSections = append(gateSections, code)
			}
		}
		if order.SectionCode != "" && loc.SectionCode != "" && loc.SectionCode != order.SectionCode {
			return nil, conflictRule(ErrStockCrossSection, map[string]any{
				"line_no": no, "location_id": loc.ID, "location_section": loc.SectionCode,
				"order_id": order.ID, "order_section": order.SectionCode,
				"actions": []ErrorAction{{
					Action: "use_own_section_location", Label: "改用本中心库位的备件",
					Method: "GET", Path: "/v1/mechops/stock-levels?section_code=" + order.SectionCode,
				}},
			}, "第 %d 行的库位「%s」属中心 %q，而工单 %s 属中心 %q：不允许跨中心领用（Q-3，会让成本归集错乱，"+
				"且那个中心的库管失去对实物的掌控）。下一步：改用本中心的库位，跨中心的需求走调拨",
				no, loc.LocationCode, loc.SectionCode, order.OrderNo, order.SectionCode)
		}
		if !loc.Enabled {
			return nil, invalid("第 %d 行的库位「%s」已停用：停用的库位不可新领用（R-37-1），"+
				"历史领用记录仍会正常显示。请改用其他库位，或先启用该库位", no, loc.LocationCode)
		}
		// ⑩ 替代件的业务后果（R-36-4 / R-36-5）。
		if err := s.checkIssueSubstitute(ctx, line, no); err != nil {
			return nil, err
		}
	}

	// ⑧ 盘点进行中不可领件（设计 §5.4④，G-1 收窄到"本中心"）。放在逐行校验
	// 之后、写库之前：前面的校验是"你填的东西对不对"（用户能就地改），这一条
	// 是"现在这个时刻能不能领"（用户改不了，只能等）—— 让前者先报，别让人
	// 改完库位才发现整件事此刻做不了。
	if err := s.checkNoOpenStocktake(ctx, gateSections); err != nil {
		return nil, err
	}
	written := make([]IssueLine, 0, len(lines))
	for i, l := range lines {
		written = append(written, IssueLine{
			LineNo: i + 1, PartID: l.SparePartID, PartCode: l.PartCode,
			LocationID: l.LocationID, LocationCode: l.LocationCode, Qty: l.Qty,
			SubstituteForPartID: l.SubstituteForPartID,
			ReplaceBackDueAt:    l.ReplaceBackDueAt,
			// ConfirmAdapted 必须传到存储层：只有它知道"确认过了"，而留痕的
			// 落点是事件 Note（R-36-5「工单内须留改造记录」，不新增列）。
			ConfirmAdapted: l.ConfirmAdapted,
			Note:           l.Note,
		})
	}
	out, err := s.dep.SpareStock.IssueParts(ctx, IssueWrite{
		OrderID: order.ID, OrderNo: order.OrderNo, OrderStatus: order.Status,
		ActorID: sc.UserID, ActorName: sc.UserName,
		Note: strings.TrimSpace(in.Note), Lines: written,
	})
	if err != nil {
		return nil, err
	}
	res := &IssuePartsResult{
		OrderID: order.ID,
		Events:  out.Events,
		Lines:   out.Lines,
	}
	if len(out.Events) == 1 {
		// 旧字段：T-55 的客户端读 `event`，不能因为加了 `events` 就让它拿到 nil。
		res.Event = out.Events[0]
	}
	// R-37-6 的可断言项：成功后"汇总 − 明细之和"必须为 0。这个值由**存储层在
	// 同一个事务里**算出来（它刚写完 stock，读的是同一份快照），biz 不回查 ——
	// 回查会多一次跨端口往返，而两次读之间别人的领用会让差额不为 0，于是
	// "账漂了"与"刚好赶上并发"这两件事再也分不开。
	res.StockMismatch = out.StockMismatch
	return res, nil
}

// checkIssueActor 是设计 §零⑥ 补的缺口：F（现场技师）只能在自己的单上领件。
//
// 既有实现只做 requireDomain，于是 F 能在别人的工单上领件 —— 领用直接扣库存，
// 而"谁拿走了件"是要追责的。这里补一条，用 403（不是 409）：他有 orders:write，
// 缺的是"这张单是不是他的"。
//
// T-51 §4.7.1 #9（D-4 的两处实质新增之一）：**两条条件各管一件事**。
//
//	① 纯现场会话（IsFieldScope）：整会话一律只认自己的单。身份判据，与今天等价。
//	② 这张单所在中心我是 F（RoleIn(order.Dom)）：混合角色必须按中心判 ——
//	   "A 中心 S + B 中心 F"的人在 A 的单上可以领件（他是那段的管理员），
//	   在 B 的单上只能领自己的。少了这条，D-4 之后 B 中心的件谁都能领。
//
// 顺序有意义：① 先短路，纯 F 的行为与今天逐字节相同（包括 order == nil 的
// 早退）；② 只对"不是纯 F 但有 F 中心"的会话生效。
//
// T51-11：错误体换成 *DenyError（Code=out_of_assignee，带对象）。响应字节
// **一个都没变**（DenyError.Error() 就是原来那句 "forbidden: mechops.forbidden"），
// 变的只是审计行里多了 deny_code / center / target 三样东西 —— 从此"谁想在哪张
// 别人的单上领件"在 audit_logs 里可以按 out_of_assignee 数出来。
func checkIssueActor(sc Scope, order *mechops.WorkOrder) error {
	if order == nil {
		return nil
	}
	if !sc.IsFieldScope() && sc.RoleIn(order.Dom) != RoleField {
		return nil
	}
	if sc.UserID != 0 && order.AssigneeID != nil && *order.AssigneeID == sc.UserID {
		return nil
	}
	return newDeny(DenyOutOfAssignee, ActionStockIssueWrite, order.Dom, TargetWorkOrder, uitoa(order.ID))
}

// normalizeIssueInput 把两套字段归一成行列表（同时出现 → 400）。
//
// 归一之后所有下游代码只见 []IssueLineInput：两条形态各走一遍校验的后果是
// 某天只改了其中一条（通常是新的 items 那条），而老客户端静默绕过新校验。
func normalizeIssueInput(in *IssuePartsInput) ([]IssueLineInput, error) {
	if in == nil {
		return nil, invalid("request body is required")
	}
	legacy := in.SparePartID != 0 || in.Qty != 0 || in.LocationID != nil
	if len(in.Items) > 0 && legacy {
		return nil, invalid("items 与单行字段（spare_part_id / qty / location_id）不能同时出现：" +
			"请二选一。服务端不会替你合并成一行 —— 那会让你以为领了两样、实际只扣了一样")
	}
	var lines []IssueLineInput
	switch {
	case len(in.Items) > 0:
		lines = in.Items
	case legacy:
		line := IssueLineInput{SparePartID: in.SparePartID, Qty: in.Qty}
		if in.LocationID != nil {
			line.LocationID = *in.LocationID
		}
		lines = []IssueLineInput{line}
	default:
		return nil, invalid("items 不能为空：一次领用至少一行（每行「备件 + 库位 + 数量」）")
	}
	if len(lines) > issueLineMax {
		return nil, invalid("一次领用最多 %d 行（当前 %d）：再多请拆成多次领用，"+
			"每次一行流水，事后才追得清哪一次拿了什么", issueLineMax, len(lines))
	}
	for i := range lines {
		line := &lines[i]
		if line.SparePartID == 0 {
			return nil, invalid("第 %d 行缺 spare_part_id", i+1)
		}
		if line.Qty <= 0 {
			return nil, invalid("第 %d 行的 qty 必须大于 0（当前 %d）：0 表示这次不用换件，"+
				"那就不该有这一行；负数没有物理含义", i+1, line.Qty)
		}
		if strings.TrimSpace(line.Note) != "" && len([]rune(line.Note)) > spareNoteMaxRunes {
			return nil, invalid("第 %d 行的 note 最多 %d 个字符", i+1, spareNoteMaxRunes)
		}
	}
	return lines, nil
}

// checkIssueSubstitute 校验替代件领用的两条业务后果。
//
// 只有 `substitute_for_part_id` 非空时才走这里：普通领用不查替代关系。
//
// 三级后果（R-36-4 / R-36-5）：
//
//	full       直接放行
//	adapted    必须显式带 confirm_adapted（班组长确认后放行）
//	emergency  必须带 replace_back_due_at（并落成一条"待换回"事实）
//
// 关系不存在 → 400：不允许"自称替代"。否则任何件都能被声明成任何件的替代，
// 而替代关系的全部价值就在于"谁批准过它可以顶"。
func (s *Service) checkIssueSubstitute(ctx context.Context, line *IssueLineInput, lineNo int) error {
	if line.SubstituteForPartID == 0 {
		// D-7：`confirm_adapted` 是"这次改造由班组长点头了"的**声明**，没有替代
		// 关系时它没有任何被确认的对象 —— 而它会同时写进事件 Note 与审计
		// payload，两处都是合规记录。静默丢掉等于让客户端以为自己的声明被记下了；
		// 静默接受则是更糟的一头：库里留下一句不成立的"改造记录"。
		// 所以这一类**分类错误**用 400 明确拒绝（同 SparePartPatch 对 `stock`
		// 的处理：不能靠 PATCH 改的字段一律显式报错，不静默忽略）。
		if line.ConfirmAdapted {
			return invalid("第 %d 行：confirm_adapted 只对「需改造」的替代件有意义"+
				"（这一行不是替代领用，没有可确认的改造）。请去掉该字段，"+
				"或补上 substitute_for_part_id 指向它本该顶替的那件备件", lineNo)
		}
		// 同一个口子的另一半：`replace_back_due_at` 是"这个件将来到期要换回"
		// 的声明。非替代行带上它之后，流水会挂上一个换回日期 →
		// `HasUnreplacedEmergency` 命中 → **这张单永远关不掉**，而门禁文案会
		// 指着一行根本不是应急件的领用说"没换回"。比 confirm_adapted 那半更重：
		// 那半是假记录，这半是真实的功能死锁。
		if line.ReplaceBackDueAt != nil {
			return invalid("第 %d 行：replace_back_due_at 只对「仅应急」的替代件有意义"+
				"（这一行不是替代领用，没有要换回的东西）。请去掉该字段；"+
				"若确实领的是应急替代件，请补上 substitute_for_part_id —— "+
				"否则这条换回日期会点亮关单门禁，而那一行并不是应急件", lineNo)
		}
		return nil
	}
	if line.SubstituteForPartID == line.SparePartID {
		return invalid("第 %d 行：备件不能替代自己（spare_part_id == substitute_for_part_id == %d）",
			lineNo, line.SparePartID)
	}
	if s.dep.SpareMaster == nil {
		return fmt.Errorf("%w: mechops.spare_master_not_wired", errs.ErrNotWiredYet)
	}
	sub, err := s.dep.SpareMaster.GetSubstituteEdge(ctx, line.SubstituteForPartID, line.SparePartID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return invalid("第 %d 行：备件 #%d 与 #%d 之间没有登记替代关系，不能按替代件领用。"+
				"替代关系必须由库管登记（POST /v1/mechops/spare-parts/%d/substitutes），"+
				"它记录的是「谁因为什么批准了它可以顶」",
				lineNo, line.SubstituteForPartID, line.SparePartID, line.SubstituteForPartID)
		}
		return err
	}
	// 下面每个分支都**按关系的级别决定"这一行需要哪一条事实"**，并把不需要的
	// 那一个字段归一成零值（D-7）。为什么不只是"不写"而要归一：值已经进了
	// `IssueLine`，存储层会照抄进流水/事件 —— 归一在这里是唯一能保证"记录与
	// 级别一致"的地方。
	//
	// 归一 vs 400 的界线：**分类错误**（普通行带改造确认）→ 400；**级别不匹配**
	// （完全兼容的替代件顺手带了 confirm_adapted）→ 归一。理由：前者说明客户端
	// 理解错了这个字段（不让它以为记下了），后者常常是表单原样回传，打回去只会
	// 逼每个客户端自己剔除字段，而"没有改造要确认"这件事本来就能由级别推出。
	switch sub.Compatibility {
	case mechops.CompatibilityAdapted:
		if !line.ConfirmAdapted {
			return invalidRule(ErrAdaptedConfirmRequired,
				"第 %d 行用的是「需改造」的替代件（%s）：必须由班组长及以上确认后才能放行（R-36-5）。"+
					"确认后请在请求里带上 confirm_adapted=true，并在工单里留改造记录",
				lineNo, sub.Remark)
		}
		// 「需改造」不产生"待换回"事实：改造件装上就是长期方案，没有换回一说。
		line.ReplaceBackDueAt = nil
	case mechops.CompatibilityEmergency:
		// 「仅应急」不产生"改造确认"：它要的是换回日期，不是一个点头。
		line.ConfirmAdapted = false
		if line.ReplaceBackDueAt == nil {
			return invalidRule(ErrReplaceBackRequired,
				"第 %d 行用的是「仅应急」的替代件（%s）：必须同时登记「预计换回日期」（R-36-4）。"+
					"请在请求行里带上 replace_back_due_at（RFC3339，例如 %s）。"+
					"未换回之前这张工单不允许关单",
				lineNo, sub.Remark, time.Now().AddDate(0, 0, 7).Format(time.RFC3339))
		}
	default:
		// 完全兼容：既不需要确认，也不需要换回 —— 两个字段都归零，否则一行
		// "完全兼容"的领用会带着 待换回 日期进库，把关单门禁永久点亮（那正是
		// 一条由客户端自报、却无人能解释的欠账）。
		line.ConfirmAdapted = false
		if sub.Compatibility == mechops.CompatibilityFull {
			line.ReplaceBackDueAt = nil
			return nil
		}
		// 未知级别（开关里加不进来的值）：按「仅应急」处理 —— 按 full 放行会让
		// 一条脏数据变成"随意的替代"，而多要一个日期只是让现场多填一格。
		if line.ReplaceBackDueAt == nil {
			return invalidRule(ErrReplaceBackRequired,
				"第 %d 行的替代关系兼容级别 %q 不在闭集里（数据可能被改坏）：按「仅应急」处理，"+
					"必须带 replace_back_due_at。同时请库管修正这条替代关系（PATCH /v1/mechops/spare-parts/%d/substitutes/%d）",
				lineNo, sub.Compatibility, line.SubstituteForPartID, sub.ID)
		}
	}
	return nil
}

// mustPartExists 点查备件（缺少 SpareMaster 端口时按未装配报 501）。
func (s *Service) mustPartExists(ctx context.Context, id uint64) (*mechops.SparePart, error) {
	if id == 0 {
		return nil, invalid("spare part id is required")
	}
	if s.dep.SpareMaster == nil {
		return nil, fmt.Errorf("%w: mechops.spare_master_not_wired", errs.ErrNotWiredYet)
	}
	return s.dep.SpareMaster.GetPart(ctx, id)
}

// newReplenishmentCode 生成补货单号（"RP"/"TR" + 秒级时间 + 8 位随机）。
//
// 与 NewOrderNo 的两条路一致（见 helpers.go 的裁定）：补货单号只需要**唯一**、
// 不在乎顺序，所以走"时间戳 + 足够宽的随机"这条路，而不是进程内自增序号 ——
// 后者在多副本部署下会退化成"靠运气不撞"。
//
// 8 位十六进制 = 4 字节随机：同一秒内要撞需要 2^32 分之一的巧合，而补货单的
// 量级是每个中心每天个位数。
func newReplenishmentCode(prefix string) string {
	var b [4]byte
	// crypto/rand.Read 在本 Go 版本不返回错误（失败即 panic），所以不存在
	// "读到全零因而撞号"的静默降级路径（同 helpers.go 的 orderProcTag）。
	_, _ = cryptorand.Read(b[:])
	return prefix + time.Now().Format("20060102150405") + strings.ToUpper(hex.EncodeToString(b[:]))
}
