package mechops

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
)

// T-18 症状收敛影子报表：GET /v1/mechops/symptoms/shadow?...
//
// 这个 handler 没有业务规则：解析参数、校验闭集与窗口上限、转发给
// Service.SymptomShadowReport、原样写出报表结构。
//
// **响应是报表结构体，不是 {items,total}**（对齐 GET /alerts/quality-board 的
// QualityBoard）：套上列表信封会让客户端把 convergence / p1 / unassigned 整段
// 漏掉，而这三段正是这个端点的全部意义。
//
// 权限键复用 mechops:alerts:list 而不是新建 mechops:symptoms:list：影子报表读的
// 是 alert_incidents 的聚合结果，与 /alerts 同源同敏感级。新增一个键会在
// /permissions/me 里多出一个**没有页面能加载**的可见项 —— permissions_uc.go 的
// 注释点明要避免这个形状，而本期明确不开前端入口。
//
// 两个收敛比的口径差异（写在这里，避免前端把 overall 当验收数字）：
//   - overall_ratio  = 全部 incident ÷ 全部组（空 fa_id 逐条成组，会把比率压低）
//   - fa_scoped_ratio = 可归属 incident ÷ 可归属组，**验收口径**
//   - fa_scoped_ratio 为 null 表示"没有可归因的样本"，不是"一条都没并"（那会是 0）
func (h *Handler) symptomShadow(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseShadowQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	report, err := h.svc.Domain().SymptomShadowReport(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// T-23 下钻：GET /v1/mechops/symptoms?fa_id=&site_code=&status=&page=&page_size=
//
// "点一个功能体，看它聚合出了哪些症状"的**只读**列表端点，服务大屏的 FA 下钻。
//
// 响应是**列表信封** `{items,total}`（用 writeItems，对齐域内全部列表端点），
// 与 /symptoms/shadow 的报表结构刻意不同：那个端点回的是整段报表（convergence /
// p1 / formal 缺一段就读不出来），这个是列表。
//
// 权限键复用 mechops:alerts:list，不新增：读的是同一批 incident 的聚合结果，
// 与 /alerts、/symptoms/shadow 同源同敏感级。新增一个键会在 /permissions/me
// 里多出一个语义重复的可见项（permissions_uc.go 的注释点明要避免这个形状）。
//
// 空结果 **200 + `items: []` + `total: 0`**，不是 404：没有症状是正常状态
// （新功能体、或者还没坏过），404 会把前端的"还没有症状"文案逼成"加载失败"。
func (h *Handler) symptomList(w http.ResponseWriter, r *http.Request) {
	sc, _ := h.svc.Scope(r.Context())
	q, err := parseSymptomListQuery(r)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	items, total, err := h.svc.Domain().ListSymptoms(r.Context(), sc, q)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// parseSymptomListQuery 把请求参数变成 SymptomQuery。
//
// 校验（400 早于任何查询）：
//   - fa_id / page / page_size 必须是整数，page_size ∈ 1..100；
//   - status ∈ open|resolved（空串按 open，见 biz.SymptomQuery.Status 的两态说明）。
//
// 全部参数可选：不带 fa_id 时列出可见域内的全部症状（排障核对时会这么用），
// 但 fa_id 是大屏下钻的唯一入口。
func parseSymptomListQuery(r *http.Request) (biz.SymptomQuery, error) {
	raw := r.URL.Query()
	q := biz.SymptomQuery{
		SiteCode: strings.TrimSpace(raw.Get("site_code")),
		Status:   strings.ToLower(strings.TrimSpace(raw.Get("status"))),
		Page: biz.Page{
			Page:     1,
			PageSize: biz.SymptomListDefaultPageSize,
		},
	}
	if v := strings.TrimSpace(raw.Get("fa_id")); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return q, invalidErr("fa_id must be a non-negative integer")
		}
		q.FaID = parsed
	}
	if q.Status != "" && !containsValue([]string{biz.SymptomStatusOpen, biz.SymptomStatusResolved}, q.Status) {
		return q, invalidErr("status must be one of open|resolved")
	}
	if v := strings.TrimSpace(raw.Get("page")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return q, invalidErr("page must be a positive integer")
		}
		if parsed < 1 {
			return q, invalidErr("page must be a positive integer")
		}
		q.Page.Page = parsed
	}
	if v := strings.TrimSpace(raw.Get("page_size")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return q, invalidErr("page_size must be an integer")
		}
		if parsed < 1 || parsed > biz.SymptomListMaxPageSize {
			return q, invalidErr(fmt.Sprintf("page_size must be within 1..%d", biz.SymptomListMaxPageSize))
		}
		q.Page.PageSize = parsed
	}
	return q, nil
}

// shadowGroupByValues 是 group_by 的闭集。空串按 all 处理（见下）。
var shadowGroupByValues = []string{"window", "fa", "family", "all"}

// shadowDefaultPreview = top_groups 的默认条数。
const shadowDefaultPreview = 20

// parseShadowQuery 把请求参数变成 ShadowQuery。
//
// 三处校验必须有（400 早于任何查询）：
//   - to > from，且跨度 ≤ 168h（与 parseWindow 的默认回看一致；更长的窗口必然
//     撞上 5 万行硬上限，截断后的比率有偏，报错比给个错的数字好）；
//   - group_by 闭集；
//   - limit 1..50。
//
// ⚠️ **不做 UTC 归一化**（这是刻意的，不是漏了）：`first_fired_at` 由 evaluator
// 用 time.Now() 写入，是进程本地时区；报表窗口必须与写入同基准，否则 SQLite 下
// 的字符串比较会失配（实测本地区间扫到 3 行、UTC 区间扫到 0 行）。默认 to 用
// `time.Now()`，与 handler_collect_status.go 的 parseWindow 完全一致。RFC3339 带
// 偏移的入参（如 `...+08:00`）**原样保留**偏移，即调用方显式给了基准就用它给的。
func parseShadowQuery(r *http.Request) (biz.ShadowQuery, error) {
	raw := r.URL.Query()
	now := time.Now()
	to := now
	if v := strings.TrimSpace(raw.Get("to")); v != "" {
		parsed, err := svc.Time(v)
		if err != nil {
			return biz.ShadowQuery{}, err
		}
		if parsed != nil {
			to = *parsed
		}
	}
	from := to.Add(-biz.ShadowDefaultWindow)
	if v := strings.TrimSpace(raw.Get("from")); v != "" {
		parsed, err := svc.Time(v)
		if err != nil {
			return biz.ShadowQuery{}, err
		}
		if parsed != nil {
			from = *parsed
		}
	}
	if !to.After(from) {
		return biz.ShadowQuery{}, invalidErr("to must be after from")
	}
	if to.Sub(from) > biz.ShadowMaxWindow {
		return biz.ShadowQuery{}, invalidErr("window must not exceed 168h (7 days)")
	}

	groupBy := strings.ToLower(strings.TrimSpace(raw.Get("group_by")))
	if groupBy == "" {
		// 默认 all：报表是整段消费的（convergence / p1 / top_groups 与视图无关），
		// 只回一个视图会让设计里给出的响应样例无法复现。
		groupBy = "all"
	}
	if !containsValue(shadowGroupByValues, groupBy) {
		return biz.ShadowQuery{}, invalidErr("group_by must be one of window|fa|family|all")
	}

	faID := uint64(0)
	if v := strings.TrimSpace(raw.Get("fa_id")); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return biz.ShadowQuery{}, invalidErr("fa_id must be a non-negative integer")
		}
		faID = parsed
	}

	limit := shadowDefaultPreview
	if v := strings.TrimSpace(raw.Get("limit")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil {
			return biz.ShadowQuery{}, invalidErr("limit must be an integer")
		}
		if parsed < 1 || parsed > 50 {
			return biz.ShadowQuery{}, invalidErr("limit must be within 1..50")
		}
		limit = parsed
	}

	return biz.ShadowQuery{
		From:         from,
		To:           to,
		FaID:         faID,
		SectionCode:  strings.TrimSpace(raw.Get("section_code")),
		GroupBy:      groupBy,
		PreviewLimit: limit,
	}, nil
}

func containsValue(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}
