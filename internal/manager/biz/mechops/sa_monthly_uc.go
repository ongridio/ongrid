package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// FR-703 月度关账（mechops_sa_monthly_closings，第 42 张表）
//
// 「月度 SA 与手工复算 ≤0.1pp；可信度 <95% 不参与排名」的计算已在 sa_uc.go 的
// FAAvailability 里；这里补的是**关账语义（快照冻结）**：
//
//   - 按月（服务器本地时区 = 中心时区 +08）切窗口：该月 1 日 00:00:00 到次月
//     1 日 00:00:00；
//   - 作用域键：超管/全中心 `all`，否则排序后逗号拼接的 dom 列表（与
//     domFilter 同一语义；零中心非超管 fail-closed 得到空键，什么都读不到）；
//   - 幂等：同一 (month, scope_key) 已有关账行时直接返回既有快照，不重算、不
//     覆盖（并发插入撞唯一键时回读既有行，同样 already_closed=true）；
//   - 读侧按调用方作用域键点查：非超管读不到别人的关账（404）。
// ---------------------------------------------------------------------------

// SAMonthlyClosingView 是关账 / 查询关账的响应体。
type SAMonthlyClosingView struct {
	Month      string     `json:"month"`
	ScopeKey   string     `json:"scope_key"`
	WindowFrom time.Time  `json:"window_from"`
	WindowTo   time.Time  `json:"window_to"`
	Report     FaSaReport `json:"report"`
	ClosedBy   string     `json:"closed_by"`
	ClosedAt   time.Time  `json:"closed_at"`
	// AlreadyClosed=true 表示这次请求读到的是既有快照（幂等命中），不是本次
	// 新算出来的。
	AlreadyClosed bool `json:"already_closed"`
}

// saMonthlyCloseLimit 是月度关账批量计算的 FA 上限（FAAvailability 的硬上限
// 500）。截断语义仍由 FaSaReport.Truncated 透出，不静默丢功能体。
const saMonthlyCloseLimit = 500

// saScopeKey 生成关账的作用域键。
//
// 与 domFilter 同源：
//   - AllDomains（超管 / 无域绑定的 admin）→ "all"；
//   - 普通调用方 → domFilter 给出的域列表排序后逗号拼接（如 "dom:2,dom:3"）；
//   - 零中心非超管 → domFilter 返回 [""]（fail-closed 匹配不到任何行），排序
//     拼接得到空串 —— 与任何真实中心键都不同，且看不到/写不出任何数据。
func saScopeKey(sc Scope) string {
	doms, filtered := domFilter(sc)
	if !filtered {
		return "all"
	}
	cp := append([]string(nil), doms...)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

// parseSAMonth 严格校验 YYYY-MM 且月份 1..12（"2026-1" / "2026-13" / "26-01"
// 一律 400 invalid，不做宽松补零）。
func parseSAMonth(month string) (int, time.Month, error) {
	if len(month) != 7 || month[4] != '-' {
		return 0, 0, invalid("month must be YYYY-MM")
	}
	ys, ms := month[:4], month[5:]
	if !allASCIIDigits(ys) || !allASCIIDigits(ms) {
		return 0, 0, invalid("month must be YYYY-MM")
	}
	y, err := strconv.Atoi(ys)
	if err != nil || y < 1 {
		return 0, 0, invalid("month must be YYYY-MM")
	}
	m, err := strconv.Atoi(ms)
	if err != nil || m < 1 || m > 12 {
		return 0, 0, invalid("month must be YYYY-MM")
	}
	return y, time.Month(m), nil
}

func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// saMonthWindow 返回某月的半开窗口 [该月 1 日 00:00, 次月 1 日 00:00)，时区取
// 服务器本地时区（部署为中心时区 +08）。
func saMonthWindow(year int, month time.Month) (time.Time, time.Time) {
	from := time.Date(year, month, 1, 0, 0, 0, 0, time.Local)
	to := time.Date(year, month+1, 1, 0, 0, 0, 0, time.Local)
	return from, to
}

// closedByOf 取关账人标识：Scope 没有 Email 字段，优先 UserName，其次数字 id。
func closedByOf(sc Scope) string {
	if name := strings.TrimSpace(sc.UserName); name != "" {
		return name
	}
	if sc.UserID != 0 {
		return strconv.FormatUint(sc.UserID, 10)
	}
	return ""
}

func requireSAMonthly(s *Service) error {
	if s.dep.SAMonthly == nil {
		return fmt.Errorf("%w: mechops.sa_monthly_not_wired", errs.ErrNotWiredYet)
	}
	return nil
}

// samonthlyClosingView 把一行快照还原成响应视图（Report 从 payload 反序列化）。
func samonthlyClosingView(row *mechops.SAMonthlyClosing, alreadyClosed bool) (*SAMonthlyClosingView, error) {
	if row == nil {
		return nil, notFound("sa monthly closing")
	}
	var rep FaSaReport
	if err := json.Unmarshal([]byte(row.Payload), &rep); err != nil {
		return nil, fmt.Errorf("mechops: invalid sa monthly closing payload: %w", err)
	}
	if rep.Items == nil {
		rep.Items = []FAAvailability{}
	}
	if rep.Ranking == nil {
		rep.Ranking = []FAAvailability{}
	}
	return &SAMonthlyClosingView{
		Month:         row.Month,
		ScopeKey:      row.ScopeKey,
		WindowFrom:    row.WindowFrom,
		WindowTo:      row.WindowTo,
		Report:        rep,
		ClosedBy:      row.ClosedBy,
		ClosedAt:      row.ClosedAt,
		AlreadyClosed: alreadyClosed,
	}, nil
}

// CloseMonthlySA 关闭某月 SA（快照冻结）。
//
// 校验顺序：月份格式 → 未来月份 → 端口装配 → 幂等命中 → 计算 → 落库。
// 幂等命中放在计算之前：已关账的月份不重算、不覆盖，也允许在 FA 端口暂时不可
// 用时读回既有快照（关账数字以冻结的那份为准）。
func (s *Service) CloseMonthlySA(ctx context.Context, sc Scope, month string) (*SAMonthlyClosingView, error) {
	y, m, err := parseSAMonth(month)
	if err != nil {
		return nil, err
	}
	from, to := saMonthWindow(y, m)
	// 允许关闭过去月或当月；起点晚于「当前时间 + 1 个月」的月份拒绝（400）。
	if from.After(time.Now().AddDate(0, 1, 0)) {
		return nil, invalid("month %s is too far in the future", month)
	}
	if err := requireSAMonthly(s); err != nil {
		return nil, err
	}
	scopeKey := saScopeKey(sc)

	existing, err := s.dep.SAMonthly.GetSAMonthlyClosing(ctx, month, scopeKey)
	if err == nil && existing != nil {
		return samonthlyClosingView(existing, true)
	}
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}

	rep, err := s.FAAvailability(ctx, sc, FaSaQuery{
		From:  from,
		To:    to,
		Limit: saMonthlyCloseLimit,
	})
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(rep)
	if err != nil {
		return nil, err
	}
	row := &mechops.SAMonthlyClosing{
		Month:      month,
		ScopeKey:   scopeKey,
		WindowFrom: from,
		WindowTo:   to,
		Payload:    string(payload),
		ClosedBy:   closedByOf(sc),
		ClosedAt:   time.Now(),
	}
	if err := s.dep.SAMonthly.CreateSAMonthlyClosing(ctx, row); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			// 并发关账：另一次请求先写入了同一 (month, scope_key)。冻结的快照
			// 以已存在的那份为准（不覆盖），回读返回 already_closed=true。
			if again, gerr := s.dep.SAMonthly.GetSAMonthlyClosing(ctx, month, scopeKey); gerr == nil && again != nil {
				return samonthlyClosingView(again, true)
			}
		}
		return nil, err
	}
	return samonthlyClosingView(row, false)
}

// GetMonthlyClosing 按调用方作用域读取某月关账快照。
//
// 不存在返回 errs.ErrNotFound（404）；非超管只能读到自己 scope_key 的行
// （作用域隔离：dom-a 调用读不到 dom-b 或 all 的关账）。
func (s *Service) GetMonthlyClosing(ctx context.Context, sc Scope, month string) (*SAMonthlyClosingView, error) {
	if _, _, err := parseSAMonth(month); err != nil {
		return nil, err
	}
	if err := requireSAMonthly(s); err != nil {
		return nil, err
	}
	row, err := s.dep.SAMonthly.GetSAMonthlyClosing(ctx, month, saScopeKey(sc))
	if err != nil {
		return nil, err
	}
	return samonthlyClosingView(row, true)
}
