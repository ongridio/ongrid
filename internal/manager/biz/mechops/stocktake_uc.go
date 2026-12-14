package mechops

// ---------------------------------------------------------------------------
// T-38 / FR-505 盘点的用例（建单冻结、分批录入、盘盈、提交对账、重开、台账）
//
// 这个切片有**三条一旦做错就再也补不回来的口径**，全部写在最前面：
//
//  1. **未录入 ≠ 盘为 0**（R-38-2）。草稿行的状态是三值（未录 / 已录 / 已排除），
//     由 `actual_qty` 的可空性驱动。用 0 表达"没盘"会让每一张草稿单在提交时
//     凭空多出一批盘亏行 —— 而盘亏是要追责的。
//  2. **提交时逐行比对、整单判定**（R-38-6）。任一 `book_qty != 当前 qty` 就
//     整单 409，**不逐行接受**。逐行接受的后果是一张单里的账面数分属两个时刻，
//     事后没人解释得清"这行为什么是 3、那行为什么是 5"。
//  3. **草稿阶段库存变动 0 条**（R-38-7）。录数、加盘盈行、排除，三个动作都
//     只改明细；改库存只发生在提交那一刻，且与状态变更同一个事务。
//
// 事务都在 store 的四个复合方法里（CreateStocktakeTx / PatchItems /
// SubmitStocktakeTx / ReopenStocktakeTx）。本文件不出现 gorm。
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
	// stocktakeAllConfirmRows 是全库盘点的规模闸（设计 R-6）。
	//
	// 500 个柜的全库盘点会生成数万行，误点一次能让库卡住半天。超过这个行数
	// 必须显式 `confirm_all:true` —— 不是防恶意，是防"手滑点了全库"。
	stocktakeAllConfirmRows = 20000
	// stocktakeNoteMax 与 mechops_stocktake_items.note 的 size:255 对齐。
	stocktakeNoteMax = 255
	// stocktakeItemPatchMax 是一次批量保存的行数上限。
	//
	// 800 与前端"一屏 50 行 × 分页"的实际调用量级一致；上限定在这里是为了
	// 让"一次保存整张单的 30000 行"这种请求在 biz 就被挡住，而不是让 store
	// 拼一条 3 万个 SET 的语句。
	stocktakeItemPatchMax = 800
)

// 盘点相关的哨兵。每个都对应一个可区分的 HTTP code（见 server 的 mapError）：
// 前端据此决定"弹哪个表单"（补录 / 重开 / 换范围）。
var (
	// ErrStocktakeUnentered 还有未盘行（400）。提交被拦，但数据一个字没动。
	ErrStocktakeUnentered = errors.New("mechops.stocktake_unentered")
	// ErrStocktakeBookChanged 账面已变动（409）。整单拒绝，带两个动作。
	ErrStocktakeBookChanged = errors.New("mechops.stocktake_book_changed")
	// ErrStocktakeReasonRequired 有差异但未填原因（400）。
	ErrStocktakeReasonRequired = errors.New("mechops.stocktake_reason_required")
	// ErrStocktakeReasonDirection 原因与差异方向不符（400）。
	ErrStocktakeReasonDirection = errors.New("mechops.stocktake_reason_direction")
	// ErrStocktakeInProgress 盘点进行中，暂不可领件（409，设计 §5.4④）。
	ErrStocktakeInProgress = errors.New("mechops.stocktake_in_progress")
)

// StocktakeUnenteredLine 是一条"还没盘"的行（400 的 details 里给出）。
type StocktakeUnenteredLine struct {
	ItemID       uint64 `json:"item_id"`
	PartCode     string `json:"part_code"`
	LocationCode string `json:"location_code"`
	BookQty      int    `json:"book_qty"`
}

// StocktakeUnenteredDetail 是 400 body 的 details 段。
//
// **没有 actions 字段**（P2）：能对这个 400 做的动作是"逐行排除"，而每一行的
// item_id 不同 —— 一个 `actions[].path` 表达不了 N 次排除。强行给一条带
// `{item_id}` 模板的路径，前端照着点必然打到 `/items/%7Bitem_id%7D/exclude`。
// 所以这里只给**数据**（每行真实 item_id），动作由前端逐行发起。
type StocktakeUnenteredDetail struct {
	UnenteredCount int                      `json:"unentered_count"`
	Lines          []StocktakeUnenteredLine `json:"lines"`
}

// UnenteredError 是"还有未盘行，不能提交"的 400。
//
// **由 store 构造**（判定发生在事务里）—— 与 ShortageError 同一分工。它同时
// Is(ErrStocktakeUnentered) 与 Is(errs.ErrInvalid)：mapError 那条分支必须排在
// errs.ErrInvalid 之前，否则前端只看到通用参数错误，拿不到"还剩几行、是哪几行"。
type UnenteredError struct {
	StocktakeID uint64
	TakeCode    string
	Lines       []StocktakeUnenteredLine
}

// Error 说清"还差几行 + 下一步怎么做"（R-C-3）。
func (e *UnenteredError) Error() string {
	if e == nil {
		return ErrStocktakeUnentered.Error()
	}
	// 只念前几条：一张单可能有几百行未盘，错误文本要能进聊天窗口。
	sample := make([]string, 0, 3)
	for i, l := range e.Lines {
		if i >= 3 {
			break
		}
		sample = append(sample, fmt.Sprintf("%s@%s", l.PartCode, l.LocationCode))
	}
	more := ""
	if len(e.Lines) > len(sample) {
		more = fmt.Sprintf(" 等 %d 行", len(e.Lines))
	}
	return fmt.Sprintf("%s: 盘点单 %s 还有 %d 行没盘（%s%s）。"+
		"下一步：把剩下的行录完再提交；确实不盘的行请显式标记「未盘并排除」，它不计入相符率分母",
		ErrStocktakeUnentered.Error(), e.TakeCode, len(e.Lines), strings.Join(sample, "、"), more)
}

// Is 同时命中专属哨兵与 errs.ErrInvalid（400 兜底）。
func (e *UnenteredError) Is(target error) bool {
	return target == ErrStocktakeUnentered || target == errs.ErrInvalid
}

// ErrorDetail 返回 400 body 的 details 段。
//
// ⚠️ **这里刻意不给 actions**（P2）。原先给过一条
//
//	POST /v1/mechops/stocktakes/{id}/items/{item_id}/exclude
//
// 而 `{item_id}` 是**模板占位符**，不是能展开的值：一张单里有 N 行未盘，就有
// N 个不同的 item_id，一个动作表达不了 N 次排除。前端照着渲染的结果是请求打到
// `/items/%7Bitem_id%7D/exclude`，一按必失败 —— 一条点下去必然报错的按钮，
// 比没有按钮更糟（用户会以为"系统坏了"，而不是"这一步得逐行做"）。
//
// 正确做法：details.lines 里每行都带 **真实 item_id**，由前端逐行调
// `POST .../items/{item_id}/exclude`（它本来就有这个接口）。"整单动作"只有
// 一个语义上成立的候选 —— 放弃本单（DELETE /stocktakes/{id}）—— 但那是 409
// 的出口，不是"还有行没盘"的出口：因为还没盘就把整单扔掉，等于把这半天的
// 录入也扔掉，而用户只差几行。
func (e *UnenteredError) ErrorDetail() any {
	return StocktakeUnenteredDetail{UnenteredCount: len(e.Lines), Lines: e.Lines}
}

// BookChangedLine 是一行"账面已变"的事实。
type BookChangedLine struct {
	ItemID       uint64 `json:"item_id"`
	PartID       uint64 `json:"part_id"`
	PartCode     string `json:"part_code"`
	LocationID   uint64 `json:"location_id"`
	LocationCode string `json:"location_code"`
	BookQty      int    `json:"book_qty"`
	CurrentQty   int    `json:"current_qty"`
	// Delta 是"当前 − 冻结"：正数说明你盘的过程中有人补货进来，负数说明被领走了。
	Delta int `json:"delta"`
}

// BookChangedDetail 是 409 body 的 details 段（R-38-6 要求给清单 + 两个动作）。
type BookChangedDetail struct {
	Lines   []BookChangedLine `json:"items"`
	Actions []ErrorAction     `json:"actions"`
}

// BookChangedError 是"账面已变动，整单拒绝"的 409。
//
// 两个动作**必须都给**（R-38-6 的验收原文："只报错不给动作不算通过"）：
//
//	reopen   按当前账面重开一张新单并**保留已录的实盘数**
//	abandon  放弃本单（再次盘点需重新建单）
//
// 为什么 reopen 要保留实盘数：不保留就退化成"重新盘一次"，用户半天的录入白做，
// 而他正是为了不白做才点这个按钮。
type BookChangedError struct {
	StocktakeID uint64
	TakeCode    string
	Lines       []BookChangedLine
}

// Error 输出"哪几行变了、变了多少 + 两个出口"。
func (e *BookChangedError) Error() string {
	if e == nil {
		return ErrStocktakeBookChanged.Error()
	}
	sample := make([]string, 0, 3)
	for i, l := range e.Lines {
		if i >= 3 {
			break
		}
		sample = append(sample, fmt.Sprintf("%s@%s 账面 %d → %d", l.PartCode, l.LocationCode, l.BookQty, l.CurrentQty))
	}
	more := ""
	if len(e.Lines) > len(sample) {
		more = fmt.Sprintf(" 等 %d 行", len(e.Lines))
	}
	return fmt.Sprintf("%s: 盘点单 %s 提交时账面已变动（%s%s）：你盘点期间这些库位发生了领用或补货。"+
		"整单未生效，原单没有任何改动。下一步：①「按当前账面重开」——保留你已录的实盘数、只刷新账面；"+
		"②放弃本单。没有第三条路：逐行接受会让一张单里的账面数分属两个时刻",
		ErrStocktakeBookChanged.Error(), e.TakeCode, strings.Join(sample, "；"), more)
}

// Is 同时命中专属哨兵与 errs.ErrConflict（409 兜底）。
func (e *BookChangedError) Is(target error) bool {
	return target == ErrStocktakeBookChanged || target == errs.ErrConflict
}

// ErrorDetail 返回 409 body 的 details 段（清单 + reopen / abandon 两个动作）。
func (e *BookChangedError) ErrorDetail() any {
	return BookChangedDetail{Lines: e.Lines, Actions: stocktakeBookChangedActions(e.StocktakeID)}
}

// stocktakeBookChangedActions 是 R-38-6 的两个可行动作。
//
// 路径里的 `{id}` 直接展开成真实 id：前端不该为了拼一个按钮再解析一次路径模板
// （而模板解析写错的表现是"按钮点了没反应"）。
func stocktakeBookChangedActions(id uint64) []ErrorAction {
	if id == 0 {
		return nil
	}
	return []ErrorAction{
		{
			Action: "reopen",
			Label:  "按当前账面重开（保留已录实盘数）",
			Method: "POST",
			Path:   fmt.Sprintf("/v1/mechops/stocktakes/%d/reopen", id),
		},
		{
			Action: "abandon",
			Label:  "放弃本单（再次盘点需重新建单）",
			Method: "DELETE",
			Path:   fmt.Sprintf("/v1/mechops/stocktakes/%d", id),
		},
	}
}

// ---------------------------------------------------------------------------
// 入参 / 出参
// ---------------------------------------------------------------------------

// StocktakeScopeInput 是范围入参（JSON 里的 `scope`）。
//
// 三个选择是**或**关系（design §2.2 的 scope_json 形状）：给了 location_ids 就
// 盘这些库位下的所有件，给了 part_ids 就盘这些件在所有库位，all 就是全库。
// 同时给 location_ids 与 part_ids = 两者的交集（"这些库位里的这些件"）。
type StocktakeScopeInput struct {
	LocationIDs []uint64 `json:"location_ids,omitempty"`
	PartIDs     []uint64 `json:"part_ids,omitempty"`
	All         bool     `json:"all,omitempty"`
}

// toScope 把入参翻译成存储层的范围（补上 section_code 过滤）。
func (in StocktakeScopeInput) toScope(sectionCode string) StocktakeScope {
	return StocktakeScope{
		LocationIDs: in.LocationIDs,
		PartIDs:     in.PartIDs,
		All:         in.All,
		SectionCode: strings.TrimSpace(sectionCode),
	}
}

// CreateStocktakeInput 是 POST /stocktakes 的请求体。
type CreateStocktakeInput struct {
	Scope StocktakeScopeInput `json:"scope"`
	// SectionCode 是额外的中心过滤（列表与台账按它分组）。空串 = 不限。
	SectionCode string `json:"section_code,omitempty"`
	// ConfirmAll 是"我确实要盘全库"的显式确认（设计 R-6）。
	ConfirmAll bool `json:"confirm_all,omitempty"`
}

// StocktakePreview 是 GET /stocktakes/preview 的响应。
type StocktakePreview struct {
	EstimatedRows         int  `json:"estimated_rows"`
	RequiresDoubleConfirm bool `json:"requires_double_confirm"`
	AllConfirmThreshold   int  `json:"all_confirm_threshold"`
	ScopeAll              bool `json:"scope_all"`
}

// StocktakeItemPatchInput 是一行的草稿修改（指针语义：缺键 = 不动）。
type StocktakeItemPatchInput struct {
	ItemID     uint64  `json:"item_id"`
	ActualQty  *int    `json:"actual_qty,omitempty"`
	DiffReason *string `json:"diff_reason,omitempty"`
	Note       *string `json:"note,omitempty"`
}

// PatchStocktakeItemsInput 是 PATCH /stocktakes/{id}/items 的请求体。
type PatchStocktakeItemsInput struct {
	Items []StocktakeItemPatchInput `json:"items"`
}

// CreateStocktakeItemInput 是 POST /stocktakes/{id}/items 的请求体（盘盈行）。
//
// `note` 与 `diff_reason` **至少给一个**（ISSUE-T38-04）。原因见
// CreateStocktakeItem 的长注释：盘盈行的方向恒为"盘盈"，所以它不需要走那套
// 6 类原因的**强制**校验（基线盘点用 note 写「系统上线基线（YYYY-MM-DD）」，
// 强行要求 6 类里选一个会逼他瞎选）；但"这条差异凭什么成立"必须留下人的判断，
// 否则台账里就是一行没有解释的凭空多出来的量。
type CreateStocktakeItemInput struct {
	PartID     uint64  `json:"part_id"`
	LocationID uint64  `json:"location_id"`
	ActualQty  int     `json:"actual_qty"`
	DiffReason *string `json:"diff_reason,omitempty"`
	Note       string  `json:"note,omitempty"`
}

// GET /stocktakes 与 /stocktakes/summary 的过滤集定义在 ports.go（StocktakeFilter /
// StocktakeSummaryFilter），与它们各自的存储查询（StocktakeQuery / StocktakeSummaryQuery）
// 放在一起 —— 两层分离的可读性要求"Filter 与 Query 并排"，分在两个字文件里
// 会让人只改一处。

// ---------------------------------------------------------------------------
// 装配断言
// ---------------------------------------------------------------------------

// requireStocktakes 是 T-38 端口的装配断言。
func (s *Service) requireStocktakes() error {
	if s.dep.Stocktakes == nil {
		return fmt.Errorf("%w: mechops.stocktakes_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 范围预览与建单（R-38-1 / R-6）
// ---------------------------------------------------------------------------

// PreviewStocktake 先告诉用户"这个范围会生成多少行"，再让他决定要不要建单。
//
// 为什么这不是可选优化：500 个柜的全库盘点会生成数万行明细，误点一次能让库
// 卡住半天。`estimated_rows` 是用户唯一能据以判断"我是不是点错了"的数字。
func (s *Service) PreviewStocktake(ctx context.Context, sc Scope, in StocktakeScopeInput, sectionCode string) (*StocktakePreview, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	scope := in.toScope(sectionCode)
	if scope.IsEmpty() {
		return nil, invalid("盘点范围为空：至少要选库位（location_ids）、备件（part_ids）或全库（all=true）之一")
	}
	if err := validateScopeIDs(scope); err != nil {
		return nil, err
	}
	n, err := s.dep.Stocktakes.CountStocktakeRows(ctx, scope)
	if err != nil {
		return nil, err
	}
	return &StocktakePreview{
		EstimatedRows:         n,
		RequiresDoubleConfirm: scope.All && n > stocktakeAllConfirmRows,
		AllConfirmThreshold:   stocktakeAllConfirmRows,
		ScopeAll:              scope.All,
	}, nil
}

// CreateStocktake 建单并冻结账面（R-38-1）。
func (s *Service) CreateStocktake(ctx context.Context, sc Scope, in *CreateStocktakeInput) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	scope := in.Scope.toScope(in.SectionCode)
	if scope.IsEmpty() {
		return nil, invalid("盘点范围为空：至少要选库位（location_ids）、备件（part_ids）或全库（all=true）之一。" +
			"一张什么都不盘的单没有任何意义")
	}
	if err := validateScopeIDs(scope); err != nil {
		return nil, err
	}
	// 规模闸：全库且行数超阈值时必须显式确认（设计 R-6）。
	//
	// 为什么在 biz 再数一次而不是信任前端传来的 estimated_rows：那个数字是
	// 预览时的快照，而"预览 120 行 → 建单 30000 行"正是这条闸要防的情形。
	n, err := s.dep.Stocktakes.CountStocktakeRows(ctx, scope)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, invalid("该范围内没有任何库存行（0 行），无法建单。请先确认这些库位里已经配了水位")
	}
	if scope.All && n > stocktakeAllConfirmRows && !in.ConfirmAll {
		return nil, invalid("全库盘点会生成 %d 行明细（超过 %d 行的阈值），必须先看预览并显式确认。"+
			"请在请求体里带上 confirm_all=true；或缩小范围（location_ids / part_ids）",
			n, stocktakeAllConfirmRows)
	}
	detail, err := s.dep.Stocktakes.CreateStocktakeTx(ctx, CreateStocktakeWrite{
		TakeCode:  newStocktakeCode(),
		Scope:     scope,
		ScopeJSON: marshalJSON(scopeJSON(scope)),
		CreatedBy: sc.UserID,
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

// validateScopeIDs 做范围入参的形状校验（0 与重复都挡掉）。
//
// 0 不是合法 id（它会被当成"无限定"或被 SQL 忽略，两种都是一次静默的错误盘点）；
// 重复 id 不会造出错账（IN 会去重），但会让"预计行数"与用户选的库位数对不上。
func validateScopeIDs(scope StocktakeScope) error {
	for _, id := range scope.LocationIDs {
		if id == 0 {
			return invalid("location_ids 里不能有 0（它不是合法库位 id）")
		}
	}
	for _, id := range scope.PartIDs {
		if id == 0 {
			return invalid("part_ids 里不能有 0（它不是合法备件 id）")
		}
	}
	if len(scope.LocationIDs) > 500 || len(scope.PartIDs) > 5000 {
		return invalid("范围太大：location_ids 最多 500 个、part_ids 最多 5000 个。" +
			"要盘更多请用 all=true（并接受二次确认）或分成多张单")
	}
	return nil
}

// scopeJSON 是 scope_json 列的形状（展示与追溯用，不参与 SQL 判断）。
func scopeJSON(scope StocktakeScope) map[string]any {
	return map[string]any{
		"location_ids": scope.LocationIDs,
		"part_ids":     scope.PartIDs,
		"all":          scope.All,
	}
}

// ---------------------------------------------------------------------------
// 读
// ---------------------------------------------------------------------------

// ListStocktakes 是 GET /stocktakes。
func (s *Service) ListStocktakes(ctx context.Context, sc Scope, f StocktakeFilter) ([]StocktakeRow, int64, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, 0, err
	}
	state := strings.TrimSpace(strings.ToLower(f.State))
	if state != "" && !mechops.IsValidStocktakeState(state) {
		return nil, 0, invalid("state %q 不在闭集里（%s）", f.State,
			strings.Join(mechops.AllStocktakeStates(), " / "))
	}
	// 分页参数**不能静默忽略**：接口文档上写了 `?page=`，忽略它会让前端翻页
	// 永远拿到第一页，而调用方看不出是被忽略还是"没有更多数据"。
	f.Page.Normalize()
	// 时间段必须有序：反过来的区间会查出 0 行，看起来像"这段时间没盘过"。
	if f.From != nil && f.To != nil && f.From.After(*f.To) {
		return nil, 0, invalid("from 不能晚于 to（%s > %s）",
			f.From.Format(time.RFC3339), f.To.Format(time.RFC3339))
	}
	// 两层分离（T-51 P1-2）：state 的规范化留在用例（它是业务闭集校验），
	// Doms 由 StocktakeQueryFor 注入（handler 传不进来）。
	q := StocktakeQueryFor(sc, f)
	q.State = state
	return s.dep.Stocktakes.ListStocktakes(ctx, q)
}

// GetStocktake 读单据详情（含统计与相符率）。
//
// T-51 P1-2：跨中心详情 **403** out_of_center（不是 404）。单据没有自己的
// dom 列，中心从**明细行的库位**派生（与列表同一个口径）—— 所以这里问一次
// "这张单有没有一条明细落在我的中心里"。没有明细则不可见（fail-closed）。
func (s *Service) GetStocktake(ctx context.Context, sc Scope, id uint64) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	if err := s.requireStocktakeInCentre(ctx, sc, id); err != nil {
		return nil, err
	}
	return s.dep.Stocktakes.GetStocktake(ctx, id)
}

// ListStocktakeItems 是 GET /stocktakes/{id}/items。
func (s *Service) ListStocktakeItems(ctx context.Context, sc Scope, id uint64, state string, page Page) ([]StocktakeItemRow, int64, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, 0, err
	}
	state = strings.TrimSpace(strings.ToLower(state))
	if state != "" && !mechops.IsValidStocktakeItemState(state) {
		return nil, 0, invalid("state %q 不在闭集里（%s）", state,
			strings.Join(mechops.AllStocktakeItemStates(), " / "))
	}
	// 明细是单据的子资源：单据看不见，明细一条也不能给（否则"详情 403、
	// 明细 200"等于把整张单摊开）。同一判据、同一个 403。
	if err := s.requireStocktakeInCentre(ctx, sc, id); err != nil {
		return nil, 0, err
	}
	return s.dep.Stocktakes.ListStocktakeItems(ctx, StocktakeItemQuery{
		Page: page, StocktakeID: id, State: state,
	})
}

// requireStocktakeInCentre 是盘点单（及其明细）的**单行**中心判定。
//
// 判据与列表的派生谓词逐条对应：这张单有明细落在我的中心里吗？
// 用量明细分页接口答这个问题（PageSize=1 的 total）：比分页读整单便宜，
// 而且不需要给端口加方法。
//
// 超管也受"未归属不可见"约束吗？—— 这里的答案是**不受**：盘点单没有 dom 列，
// 派生集合为空（没有明细 / 明细都在未归属库位）在超管眼里就是"一张还没录明细
// 的草稿单"，把它 403 掉会让"建完单立刻看详情"对管理员也失败。受限调用者
// 才被派生集合挡住（那是唯一有隔离意义的一侧）。
func (s *Service) requireStocktakeInCentre(ctx context.Context, sc Scope, id uint64) error {
	if sc.AllDomains() {
		return nil
	}
	_, total, err := s.dep.Stocktakes.ListStocktakeItems(ctx, StocktakeItemQuery{
		Page: Page{Page: 1, PageSize: 1}, StocktakeID: id,
		Doms: domPushdown(sc),
	})
	if err != nil {
		return err
	}
	if total > 0 {
		return nil
	}
	return newDeny(DenyOutOfCenter, ActionStocktakeRead, "", TargetStocktake, uitoa(id))
}

// ---------------------------------------------------------------------------
// 草稿录入（R-38-2 / R-38-3 / R-38-4，库存 0 变动）
// ---------------------------------------------------------------------------

// PatchStocktakeItems 批量保存草稿：可反复保存、中途退出再进不丢（R-38-2）。
//
// 校验分两层，两层都要有：
//
//	① **形状**（这里）：actual_qty ≥ 0、原因在闭集、note 长度、行数上限；
//	② **方向与必填**（这里，但需要"录完之后这一行长什么样"）：有差异必须填
//	   原因、原因必须与方向一致、无差异不许填原因。
//
// 方向校验必须按"**合并之后**的状态"判（这一行库里可能已有 actual_qty，本次
// 只补 reason）。只按本次入参判的话，"先录数、再补原因"这条最自然的分两次保存
// 的路径会被判成"有差异未填原因" —— 而那是用户正在做的事。
func (s *Service) PatchStocktakeItems(ctx context.Context, sc Scope, id uint64, in *PatchStocktakeItemsInput) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	if in == nil || len(in.Items) == 0 {
		return nil, invalid("items 不能为空：一次至少保存一行")
	}
	if len(in.Items) > stocktakeItemPatchMax {
		return nil, invalid("一次最多保存 %d 行（当前 %d）：再多请分批保存", stocktakeItemPatchMax, len(in.Items))
	}
	// 先取现状，才能判"合并之后"的方向与必填。
	current, err := s.stocktakeItemsByID(ctx, id)
	if err != nil {
		return nil, err
	}
	patches := make([]StocktakeItemPatch, 0, len(in.Items))
	seen := make(map[uint64]struct{}, len(in.Items))
	for i, item := range in.Items {
		if item.ItemID == 0 {
			return nil, invalid("第 %d 行缺 item_id", i+1)
		}
		if _, dup := seen[item.ItemID]; dup {
			// 同一行在同一个请求里出现两次：后者的语义是"覆盖前者"，而用户
			// 以为自己改了两行。报错比猜更安全。
			return nil, invalid("item_id %d 在本次请求里出现了两次（同一行只能提交一次）", item.ItemID)
		}
		seen[item.ItemID] = struct{}{}
		row, ok := current[item.ItemID]
		if !ok {
			return nil, notFound(fmt.Sprintf("stocktake item %d（不属于这张盘点单）", item.ItemID))
		}
		if item.ActualQty != nil && *item.ActualQty < 0 {
			return nil, invalid("第 %d 行的 actual_qty 不能为负（当前 %d）：实盘数是数出来的，不是算出来的",
				i+1, *item.ActualQty)
		}
		var reason *string
		if item.DiffReason != nil {
			r := strings.TrimSpace(strings.ToLower(*item.DiffReason))
			if r != "" && !mechops.IsValidDiffReason(r) {
				return nil, invalid("第 %d 行的 diff_reason %q 不在闭集里（%s）",
					i+1, *item.DiffReason, strings.Join(mechops.AllDiffReasons(), " / "))
			}
			reason = &r
		}
		if item.Note != nil && len([]rune(*item.Note)) > stocktakeNoteMax {
			return nil, invalid("第 %d 行的 note 最多 %d 个字符", i+1, stocktakeNoteMax)
		}
		if err := validateItemDiff(i+1, row, item.ActualQty, reason); err != nil {
			return nil, err
		}
		// DEFECT-T38-02：合并之后这一行**无差异**时，必须显式把原因收回去。
		//
		// validateItemDiff 判的是"你这次填的"（无差异不许填原因），它判得对；
		// 但 store 的 PatchItems 只写 `patch.DiffReason != nil` 的列，于是
		// 「先录 3（盘亏 2，原因=领用未登记）→ 发现数错了改成 5（= 账面）」
		// 这条最正常的操作会把那条旧原因留在库里，造出一行"无差异但带原因"。
		//
		// 后果不是显示难看，而是台账说谎：R-38-9 的按原因过滤走
		// `EXISTS(... diff_reason = ?)`，这张 0 条盘亏的单会被计入「领用未登记」。
		//
		// 为什么是"收回"而不是"拒绝保存"：改错数是最常见的操作（数两遍、第二遍
		// 对上了），拦下来等于逼用户先手填一个"清空原因"的动作 —— 而他能填的
		// 只有空值，这个动作没有任何信息量。收回去是我们能替他做的唯一正确决定。
		if act := mergedActual(row, item.ActualQty); act != nil && *act == row.BookQty {
			reason = strPtr("")
		}
		patches = append(patches, StocktakeItemPatch{
			ItemID: item.ItemID, ActualQty: item.ActualQty, DiffReason: reason, Note: item.Note,
		})
	}
	return s.dep.Stocktakes.PatchItems(ctx, PatchItemsWrite{
		StocktakeID: id, Items: patches, ActorID: sc.UserID,
	})
}

// validateItemDiff 是 R-38-5 的全部内容：必填、方向、无差异不许填。
//
// 入参是"这一行合并之后的样子"：`actual` 为 nil 表示本次没改实盘数，于是沿用
// 库里已有的值（`row`）—— 这就是"先录数、再补原因"能分两次保存的原因。
func validateItemDiff(lineNo int, row StocktakeItemRow, actual *int, reason *string) error {
	// 排除行不参与差异校验：本单不管它（它的 actual 已被清空）。
	if row.State == mechops.StocktakeItemExcluded && actual == nil {
		if reason != nil && *reason != "" {
			return invalid("第 %d 行已被排除（本单不盘它），不要再填差异原因；"+
				"如果要盘它，请先把实盘数录进来", lineNo)
		}
		return nil
	}
	var effective = mergedActual(row, actual)
	if effective == nil {
		// 还没录数：这条路径允许只改 note（"这一行我明天再盘"）。
		// 原因可以提前填，但**不能**在没录数时断言有差异 —— 方向还不知道。
		return nil
	}
	diff := *effective - row.BookQty
	if diff == 0 {
		if reason != nil && *reason != "" {
			// R-38-5 原文："无差异行不允许填原因"。
			return invalid("第 %d 行实盘数等于账面数（%d），没有差异就不能填差异原因 —— "+
				"原因解释的是差异，无差异行填原因会让台账里出现没有差异的『原因』",
				lineNo, row.BookQty)
		}
		return nil
	}
	// P3：**还有差异却把原因清空** → 400，不落到下面的"沿用库里原因"兜底。
	//
	// 兜底那条本来是为了"录数时忘了带原因、但上一次已经填过"（`reason == nil`），
	// 而显式传空串是另一件事：调用方在说"我要把这条原因去掉"。此时若放行，
	// store 会真的把 diff_reason 写成空串（它按 `patch.DiffReason != nil` 落值），
	// 于是库里留下一行「有差异、无原因」—— 提交时会按差额调账，而差异台账按
	// 原因聚合永远看不到它。前端那一侧的"清空输入框"曾经正是这么触发的。
	//
	// 为什么是 400 而不是"顺手补一个默认原因"：补一个默认原因等于替用户编了一个
	// 解释，而这一行到底为什么少 3 个，只有他知道。撤销整行盘点的正确出口是
	// 「未盘并排除」，那条路径会连带把 actual 清掉。
	if reason != nil && *reason == "" && row.DiffReason != "" {
		return &stocktakeReasonError{
			sentinel: ErrStocktakeReasonRequired,
			msg: fmt.Sprintf("第 %d 行仍有差异（实盘 %d / 账面 %d，%s %d 个），不能把差异原因清空 —— "+
				"要撤销这一行的盘点请用「未盘并排除」，那会连同实盘数一起清掉",
				lineNo, *effective, row.BookQty, directionLabel(diff), abs(diff)),
		}
	}
	var picked string
	if reason != nil {
		picked = *reason
	}
	if picked == "" {
		// 沿用库里已填的原因（允许"先填原因、后录数"以及"录数时忘了带原因、
		// 但上一次已经填过"）。
		picked = row.DiffReason
	}
	if picked == "" {
		return &stocktakeReasonError{
			sentinel: ErrStocktakeReasonRequired,
			msg: fmt.Sprintf("第 %d 行实盘 %d、账面 %d（%s %d 个），必须填差异原因。可用：%s",
				lineNo, *effective, row.BookQty, directionLabel(diff), abs(diff),
				strings.Join(mechops.AllDiffReasons(), " / ")),
		}
	}
	direction := mechops.DiffDirectionBetween(row.BookQty, *effective)
	if !mechops.DiffReasonAllowsDirection(picked, direction) {
		allowed := mechops.DiffReasonDirection(picked)
		return &stocktakeReasonError{
			sentinel: ErrStocktakeReasonDirection,
			msg: fmt.Sprintf("第 %d 行是%s（实盘 %d / 账面 %d），而原因 %q 只允许%s。"+
				"方向不符的原因等于给差异编了一个解释",
				lineNo, directionLabel(diff), *effective, row.BookQty, picked,
				strings.Join(directionLabels(allowed), " 或 ")),
			detail: map[string]any{
				"reason":  picked,
				"allowed": directionLabels(allowed),
				"actual":  direction,
			},
		}
	}
	return nil
}

// mergedActual 返回"这一行保存之后"的实盘数（本次没给就沿用库里的）。
//
// 单独一个函数是因为**两处**都要用同一个合并口径：validateItemDiff 用它判
// 方向与必填，PatchStocktakeItems 用它判"diff 归零、要不要收回原因"
// （DEFECT-T38-02）。两处各写一遍 if/else 的话，日后改其中一处就会让
// "校验说无差异、写入说还有差异"这种分裂重新出现 —— 而它的表现正是这条缺陷。
func mergedActual(row StocktakeItemRow, actual *int) *int {
	if actual != nil {
		return actual
	}
	return row.ActualQty
}

// stocktakeReasonError 是两类"原因不成立"的 400（必填 / 方向不符）。
//
// 与 D-7 同一个思路：把**规则**与**是哪一条规则**分开带出去 —— 前端要据此
// 决定高亮哪个字段（"还没选原因" vs "选错了方向"是完全不同的提示）。
type stocktakeReasonError struct {
	sentinel error
	msg      string
	detail   any
}

func (e *stocktakeReasonError) Error() string {
	if e.sentinel == nil {
		return e.msg
	}
	return e.sentinel.Error() + ": " + e.msg
}

func (e *stocktakeReasonError) Is(target error) bool {
	return target == e.sentinel || target == errs.ErrInvalid
}

func (e *stocktakeReasonError) ErrorDetail() any { return e.detail }

// directionLabel 把 diff 的符号翻成"盘亏/盘盈"。
func directionLabel(diff int) string {
	if diff < 0 {
		return "盘亏"
	}
	if diff > 0 {
		return "盘盈"
	}
	return "无差异"
}

// reasonsAllowingDirection 返回闭集里所有允许该方向的原因（按展示顺序）。
//
// 不用 `AllDiffReasons()` 手抄一份：往闭集里加第 7 类原因时，这份清单必须自动
// 跟着变，否则错误文案会开始骗人（提示里漏掉刚刚新增的那个合法选项）。
func reasonsAllowingDirection(direction string) []string {
	out := make([]string, 0, len(mechops.AllDiffReasons()))
	for _, r := range mechops.AllDiffReasons() {
		if mechops.DiffReasonAllowsDirection(r, direction) {
			out = append(out, r)
		}
	}
	return out
}

// directionLabels 把方向闭集翻成中文（错误文案用）。
func directionLabels(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		switch d {
		case mechops.DiffDirectionShortage:
			out = append(out, "盘亏")
		case mechops.DiffDirectionSurplus:
			out = append(out, "盘盈")
		}
	}
	return out
}

// abs 是整数绝对值（Go 1.x 的 math.Abs 要 float，转来转去会让文案里出现 .0）。
func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// stocktakeItemsByID 取本单全部明细，按 id 索引（供方向校验判"合并之后"）。
func (s *Service) stocktakeItemsByID(ctx context.Context, id uint64) (map[uint64]StocktakeItemRow, error) {
	out := make(map[uint64]StocktakeItemRow, 64)
	page := Page{Page: 1, PageSize: 200}
	for {
		rows, total, err := s.dep.Stocktakes.ListStocktakeItems(ctx, StocktakeItemQuery{
			Page: page, StocktakeID: id,
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ID] = row
		}
		if int64(len(out)) >= total || len(rows) == 0 {
			break
		}
		page.Page++
	}
	return out, nil
}

// CreateStocktakeItem 建盘盈行（R-38-3）。
func (s *Service) CreateStocktakeItem(ctx context.Context, sc Scope, id uint64, in *CreateStocktakeItemInput) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	if in.PartID == 0 {
		return nil, invalid("part_id is required（盘盈行要指明盘出来的是哪一件）")
	}
	if in.LocationID == 0 {
		return nil, invalid("location_id is required（盘盈行要指明在哪个库位盘出来的）")
	}
	if in.ActualQty <= 0 {
		// 0 个的"盘盈行"不是盘盈 —— 它要么该用常规行、要么根本不该存在。
		return nil, invalid("actual_qty 必须大于 0（当前 %d）：盘盈行表达的是「账上没有、实物有」，"+
			"0 个不构成盘盈", in.ActualQty)
	}
	if len([]rune(in.Note)) > stocktakeNoteMax {
		return nil, invalid("note 最多 %d 个字符", stocktakeNoteMax)
	}
	// 盘盈行的归因校验（ISSUE-T38-04）：**note 或 diff_reason 至少有一个非空**。
	//
	// 为什么不强制 6 类原因（与"有差异必须有原因"的常规行不同）：
	// 盘盈行的方向恒为"盘盈"，而 6 类里允许盘盈的只有 `logged_not_shipped`
	// （登记未出库）、`wrong_location`（归错库位）、`legacy_mismatch`（仅首次
	// 基线）。首次基线盘点一次会加几百行盘盈（历史上账没建全的件），那时的
	// 正确答案是**同一句 note**「系统上线基线（2026-07-01）」，逼他从三选一里
	// 逐行挑一个就是在训练他瞎选 —— 而瞎选出来的原因比没有原因更坏，它看起来
	// 像有人判断过。
	//
	// 但也**不能什么都不留**：盘盈行是"账上没有、实物有"，它凭空给账面加量。
	// 一行没有任何归因的加量，事后谁也不知道是盘出来的、还是点错了行 ——
	// 台账（R-38-9）里它就是一行无法解释的数字。
	//
	// 所以规则是"至少要有一个人的判断"，形式不限：写一句话，或选一个原因。
	reason := ""
	if in.DiffReason != nil {
		reason = strings.TrimSpace(strings.ToLower(*in.DiffReason))
		if reason != "" {
			if !mechops.IsValidDiffReason(reason) {
				return nil, invalid("diff_reason %q 不在闭集里（%s）",
					*in.DiffReason, strings.Join(mechops.AllDiffReasons(), " / "))
			}
			// 方向校验不是可选项：盘盈行填一个只允许盘亏的原因（如 lost），
			// 等于给"多出来的东西"编了一个"丢了"的解释 —— 这正是 R-38-5 要防的。
			if !mechops.DiffReasonAllowsDirection(reason, mechops.DiffDirectionSurplus) {
				return nil, &stocktakeReasonError{
					sentinel: ErrStocktakeReasonDirection,
					msg: fmt.Sprintf("盘盈行填的原因 %q 只允许%s，而这一行是盘盈（账面 0、实盘 %d）。"+
						"允许盘盈的原因：%s；也可以改用 note 写清这批件是怎么冒出来的",
						reason,
						strings.Join(directionLabels(mechops.DiffReasonDirection(reason)), " 或 "),
						in.ActualQty,
						strings.Join(reasonsAllowingDirection(mechops.DiffDirectionSurplus), " / ")),
					detail: map[string]any{
						"reason":  reason,
						"allowed": reasonsAllowingDirection(mechops.DiffDirectionSurplus),
						"actual":  mechops.DiffDirectionSurplus,
					},
				}
			}
		}
	}
	note := strings.TrimSpace(in.Note)
	if note == "" && reason == "" {
		return nil, invalid("盘盈行必须留下归因：note 与 diff_reason 至少填一个。" +
			"盘盈行是「账上没有、实物有」，它凭空给账面加量 —— 一行没有归因的加量，" +
			"事后谁也分不清是盘出来的还是点错了行。写一句话（如「系统上线基线 2026-07-01」）或选一个原因即可")
	}
	return s.dep.Stocktakes.CreateItem(ctx, CreateItemWrite{
		StocktakeID: id, PartID: in.PartID, LocationID: in.LocationID,
		ActualQty: in.ActualQty, DiffReason: reason, Note: note,
	})
}

// ExcludeStocktakeItem 把一行标记"未盘并排除"（R-38-4）。
//
// 它是 R-38-4 的唯一出口：提交时有未盘行会被 400 拦住，而用户需要一条
// "这些我这轮确实不盘"的显式路径 —— 否则他只能把没盘的行随便填个 0 蒙过去，
// 而那会造出一批假盘亏。
func (s *Service) ExcludeStocktakeItem(ctx context.Context, sc Scope, id, itemID uint64) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	if itemID == 0 {
		return nil, invalid("item id is required")
	}
	return s.dep.Stocktakes.SetItemState(ctx, ItemStateWrite{
		StocktakeID: id, ItemID: itemID, State: mechops.StocktakeItemExcluded,
	})
}

// ---------------------------------------------------------------------------
// 提交（R-38-4 / R-38-6 / R-38-7 / R-38-10）
// ---------------------------------------------------------------------------

// SubmitStocktake 提交盘点单。
//
// 四道前置全部在 store 的那个事务里（因为它们是"提交那一刻"的事实，biz 先查
// 一遍只会多一个 TOCTOU 窗口）：
//
//	① 单据必须是 draft 且未被取代     → 409
//	② 不能有 unentered 行              → 400 StocktakeUnentered
//	③ 逐行 book_qty == 当前 qty        → 409 StocktakeBookChanged（整单）
//	④ 全部相等 → 同事务调库存 + 置 submitted
func (s *Service) SubmitStocktake(ctx context.Context, sc Scope, id uint64) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	return s.dep.Stocktakes.SubmitStocktakeTx(ctx, SubmitStocktakeWrite{
		StocktakeID: id, SubmittedBy: sc.UserID, Now: time.Now(),
	})
}

// ReopenStocktake 是 409 之后的动作①：按当前账面重开、保留已录实盘数。
func (s *Service) ReopenStocktake(ctx context.Context, sc Scope, id uint64) (*StocktakeDetail, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	return s.dep.Stocktakes.ReopenStocktakeTx(ctx, ReopenStocktakeWrite{
		StocktakeID: id, TakeCode: newStocktakeCode(), CreatedBy: sc.UserID, Now: time.Now(),
	})
}

// DeleteStocktake 是 409 之后的动作②（仅 draft）。
func (s *Service) DeleteStocktake(ctx context.Context, sc Scope, id uint64) error {
	if err := s.requireStocktakes(); err != nil {
		return err
	}
	return s.dep.Stocktakes.DeleteStocktake(ctx, id)
}

// StocktakeSummary 是差异台账（R-38-9）。
func (s *Service) StocktakeSummary(ctx context.Context, sc Scope, in StocktakeSummaryFilter) ([]StocktakeSummaryRow, error) {
	if err := s.requireStocktakes(); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(strings.ToLower(in.Reason))
	if reason != "" && !mechops.IsValidDiffReason(reason) {
		return nil, invalid("reason %q 不在闭集里（%s）", in.Reason, strings.Join(mechops.AllDiffReasons(), " / "))
	}
	if in.From != nil && in.To != nil && in.From.After(*in.To) {
		return nil, invalid("from 不能晚于 to")
	}
	// 两层分离（T-51 P1-2）：Doms 按 Scope 注入，与 ListStocktakes 同一个派生口径。
	q := StocktakeSummaryQueryFor(sc, in)
	q.Reason = reason
	return s.dep.Stocktakes.StocktakeSummary(ctx, q)
}

// newStocktakeCode 生成盘点单号（"ST" + 秒级时间 + 8 位随机）。
//
// 与补货单号同一条路（见 newReplenishmentCode 的说明）：只需要唯一、不在乎顺序，
// 所以走"时间戳 + 足够宽的随机"，而不是进程内自增序号（多副本会退化成靠运气）。
func newStocktakeCode() string {
	var b [4]byte
	_, _ = cryptorand.Read(b[:])
	return "ST" + time.Now().Format("20060102150405") + strings.ToUpper(hex.EncodeToString(b[:]))
}

// ---------------------------------------------------------------------------
// 领用门禁（设计 §5.4④）
// ---------------------------------------------------------------------------

// checkNoOpenStocktake 是 IssueParts 的第 ⑧ 条前置校验。
//
// 命中一张进行中的盘点（**全库**的，或与本次领用**同中心**的）→ 409
// `mechops.stocktake_in_progress`。
//
// 为什么这条是产品要求而不是工程洁癖：方案 B 的基线盘点在切换窗口内若继续
// 领件，基线会把上线后的新领用一起吸进去 —— 那个中心的账从此永远差一截，
// 而且事后无法分辨"哪些是基线前的、哪些是基线后的"（PRD §4.3 第 3 步）。
//
// **为什么不止 `scope_all=1`（G-1：对设计 §5.4④ 的刻意收窄）**
//
// 只封全库单是设计字面的一半，漏掉的两类损失都是静默的：
//
//	① 局部盘点也冻结 book_qty。录入期间从被盘的柜领走 2 个，提交必 409，
//	   用户白盘一遍；
//	② `excluded` 行与盘盈行**不参与对账**，它们的库存被领走连 409 都不会有 ——
//	   盘点结论与实物不符，且没有告警。
//
// 收窄维度选 section_code：它是盘点单唯一能在 SQL 里等值过滤的作用域维度。
// 按库位收窄会漏掉 `part_ids=[某件]`（覆盖全库库位）的单；按中心收窄只会
// 在同中心内多封一点，不会漏封。多封的代价是明确的（等人提交，或让库管放弃
// 那张单），漏封的代价是一次谁也不知道的错账。
func (s *Service) checkNoOpenStocktake(ctx context.Context, sectionCodes []string) error {
	if s.dep.SpareStock == nil {
		return nil
	}
	ref, err := s.dep.SpareStock.HasOpenStocktake(ctx, sectionCodes)
	if err != nil {
		// 查不了必须上抛：吞成"没有在盘"会让门禁在 DB 抖动时静默失效，
		// 而那正是最不该发生的时刻（基线切换窗口）。
		return fmt.Errorf("mechops: check open stocktake: %w", err)
	}
	if ref == nil {
		return nil
	}
	return &stocktakeInProgressError{Ref: ref}
}

// stocktakeInProgressError 是"盘点进行中"的 409。
type stocktakeInProgressError struct {
	Ref *OpenStocktakeRef
}

func (e *stocktakeInProgressError) Error() string {
	code := ""
	createdAt := ""
	var id uint64
	if e != nil && e.Ref != nil {
		code, id = e.Ref.TakeCode, e.Ref.ID
		createdAt = e.Ref.CreatedAt.Format("2006-01-02 15:04")
	}
	return fmt.Sprintf("%s: 盘点进行中，这些库位的备件暂不可领件 —— 盘点单 %s（#%d，%s 发起）正在录入。"+
		"下一步：等盘点提交后再领件；确需紧急领用请先让库管提交或放弃该盘点单",
		ErrStocktakeInProgress.Error(), code, id, createdAt)
}

func (e *stocktakeInProgressError) Is(target error) bool {
	return target == ErrStocktakeInProgress || target == errs.ErrConflict
}

func (e *stocktakeInProgressError) ErrorDetail() any {
	detail := map[string]any{}
	if e != nil && e.Ref != nil {
		detail["stocktake_id"] = e.Ref.ID
		detail["take_code"] = e.Ref.TakeCode
		detail["actions"] = []ErrorAction{
			{
				Action: "wait_for_submit",
				Label:  "等盘点提交后再领件",
				Method: "POST",
				Path:   fmt.Sprintf("/v1/mechops/stocktakes/%d/submit", e.Ref.ID),
			},
			{
				Action: "abandon_stocktake",
				Label:  "放弃该盘点单（由库管执行；再次盘点需重新建单）",
				Method: "DELETE",
				Path:   fmt.Sprintf("/v1/mechops/stocktakes/%d", e.Ref.ID),
			},
		}
	}
	return detail
}
