package mechops

// ---------------------------------------------------------------------------
// 现场端（H5）端点（T-24）
//
//	POST /h5/session                {code}  → 换身份、种 HttpOnly cookie
//	GET  /h5/me                             → 身份 + 权限 + 可办事项（PRD-001 §2.4.2）
//	GET  /h5/devices/{code}                 → 设备卡（F：不在可见范围 → 409 device_unbound）
//	GET  /h5/resources/{code}               → 同上（别名，§2.4.4）
//	POST /h5/reports                        → 现场报修（T-26）：建单并带出同组设备的在途单
//	POST /h5/orders                         → 同上（别名）
//	POST /h5/orders/{id}/result             → 填处置结果（§2.4.3）
//	POST /h5/spare/issue                    → 领件（§2.4.4，请求体整形后落到 IssueParts）
//	POST /h5/sync                           → 离线补传（§2.4.5，逐条回执，恒 200）
//
// T-39（H5 巡检与领件）再挂 6 条。它们**全部是"同一个 biz 用例的第二条路由"**，
// 不是路由复用：`cmd/ongrid/http.go` 只对 H5 组开 `AllowCookie`，企微内嵌浏览器
// 不带 Authorization header，调 PC 端点必然 401。所以"能复用就复用"这件事只在
// 用例层成立，路由层必须各挂一条。
//
// 登录端点本身不要求 bearer（它用 OAuth code 换身份），数据端点走同一条
// 鉴权链，只是 H5 路由组额外允许从 cookie 取 token（见 cmd/ongrid/http.go）。
// ---------------------------------------------------------------------------

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
)

func (h *Handler) h5Session(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code     string `json:"code"`
		DeviceID string `json:"device_id"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	// 终端绑定（DT-C-07）：优先请求头，其次请求体；两者都空 = 不绑定（旧客户端）。
	deviceID := strings.TrimSpace(r.Header.Get(biz.H5DeviceHeader))
	if deviceID == "" {
		deviceID = strings.TrimSpace(in.DeviceID)
	}
	out, err := h.svc.Domain().CreateH5SessionWithDevice(r.Context(), strings.TrimSpace(in.Code), deviceID)
	if err != nil {
		// DT-C2-05：未映射企微身份用专用 code（不是笼统 mechops.forbidden）。
		// 在 handler 层分流而不是改 writeErr：只影响 H5 登录这一条，不动 PC 契约。
		if errors.Is(err, biz.ErrH5IdentityUnmapped) {
			writeJSON(w, http.StatusForbidden, errorBody{
				Error:   err.Error(),
				Message: err.Error(),
				Code:    "h5_identity_unmapped",
			})
			return
		}
		writeErr(w, r, err)
		return
	}
	// HttpOnly + Secure + SameSite=Lax：token 不进 JS 可达的地方。
	// Secure 在本地 http 调试时会让浏览器丢弃这个 cookie —— 这是刻意的，
	// 生产（企微内嵌浏览器）一定是 https。
	http.SetCookie(w, &http.Cookie{
		Name:     biz.H5SessionCookieName,
		Value:    out.Token,
		Path:     "/",
		MaxAge:   biz.H5SessionTTL,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"user_name":    out.Identity.UserName,
		"worker_no":    biz.FieldUserLabel(out.Identity),
		"expires_in":   biz.H5SessionTTL,
		"device_bound": out.Identity != nil && out.Identity.DeviceID != "",
	})
}

func (h *Handler) h5Device(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	res, err := h.svc.Domain().BindH5Device(r.Context(), sc, chi.URLParam(r, "code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	// DT-C2-07：设备卡在 Resource 字段之上追加 fa / recent_orders / knowledge /
	// next_actions 四段；Resource 字段仍平铺在顶层（旧客户端零破坏）。
	writeJSON(w, http.StatusOK, h.svc.Domain().BuildH5DeviceCard(r.Context(), sc, res))
}

// h5SecurityEvent  POST /v1/mechops/h5/security-events
//
// 前端侧截屏/切后台/复制拦截等"可疑外泄动作"的留痕端点（DT-C-07 / FR-805）。
//
// ⚠️ 纯浏览器无法真正阻止系统截屏/拍照/转发 —— 这里只做**可追溯**：把前端
// 捕获到的 PrintScreen 按键、页面进入后台等事件按会话落一条审计，配合水印里的
// 工号+时间+终端号形成追责链。路由挂载由主理人统一加（见交付说明）：
//
//	h.r(r, "POST", "/h5/security-events", "mechops:h5:use", h.h5SecurityEvent)
//
// 未挂载时前端的上报是 best-effort（失败忽略），不影响现场业务。
func (h *Handler) h5SecurityEvent(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Event    string `json:"event"`
		Detail   string `json:"detail"`
		DeviceID string `json:"device_id"`
		At       string `json:"at"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	event := strings.TrimSpace(in.Event)
	if event == "" {
		writeErr(w, r, invalidErr("event is required"))
		return
	}
	if len(event) > 64 {
		writeErr(w, r, invalidErr("event is too long (max 64)"))
		return
	}
	detail := strings.TrimSpace(in.Detail)
	if len(detail) > 255 {
		detail = string([]rune(detail)[:255])
	}
	deviceID := strings.TrimSpace(in.DeviceID)
	if deviceID == "" {
		deviceID = strings.TrimSpace(r.Header.Get(biz.H5DeviceHeader))
	}
	auditSuccess(r, "mechops_h5_security_event", strconv.FormatUint(sc.UserID, 10), "",
		map[string]any{
			"channel": "h5", "event": event, "detail": detail,
			"device_id": deviceID, "client_at": strings.TrimSpace(in.At),
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "event": event, "device_id": deviceID,
	})
}

// h5Report 是现场报修（T-26）。
//
// 返回 201 而不是 200：这条请求**创建了**一条工单，前端据状态码决定是
// "报修成功，单号 MOxxx" 还是"已有同组设备的在途单，要去看看吗"。
func (h *Handler) h5Report(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.FieldReportInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ReportFaultFromField(r.Context(), sc, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// h5ReportPreview 是报修页第一屏的预检：同组设备 24h 内有没有在途单。
func (h *Handler) h5ReportPreview(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().PreviewFieldReport(r.Context(), sc, r.URL.Query().Get("resource_code"))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// T-39 / FR-501 H5 巡检与领件（6 条，复用既有用例，0 个新权限键）
// ---------------------------------------------------------------------------

// h5InspectionTasks  GET /v1/mechops/h5/inspection/tasks
//
// 离线缓存的**唯一数据源**：一次往返给出 plans[]（含 check_items 与 updated_at）
// 与今日 running 的 runs[]（含已有 results）。分成两个端点的话，断网前那次刷新
// 可能只成功一半（拿到计划、没拿到 run），现场就会为一次已在进行的巡检重复建单。
func (h *Handler) h5InspectionTasks(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().ListH5InspectionTasks(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// h5CreateInspectionRun  POST /v1/mechops/h5/inspection/runs
//
// 「服务端没有相应 run，现场自主执行」走这条。与 PC 的 `POST /inspection/runs`
// **同一个用例**，唯一区别是这里**强制 source = h5_offline**。
//
// 为什么不信客户端声明的 source：用例只拒了 `scheduler`（那是 worker 专用），
// `manual` 仍然可以被冒充。而 `source` 是报表区分"计划巡检 vs 现场自主"的
// **唯一依据** —— 让客户端自己选，等于让它自己决定这次算不算完成率的分母。
func (h *Handler) h5CreateInspectionRun(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.InspectionRunInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	in.Source = mechops.InspectionSourceH5Offline
	out, replayed, err := h.svc.Domain().CreateInspectionRun(r.Context(), sc, &in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	payload := map[string]any{
		"plan_id": out.PlanID, "run_code": out.RunCode, "state": out.State,
		"source": out.Source, "dry_run": out.DryRun, "replayed": replayed,
		"results": len(out.Results), "channel": "h5",
	}
	if out.ClientOpID != nil {
		payload["client_op_id"] = *out.ClientOpID
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionRunSubmit,
		strconv.FormatUint(out.ID, 10), out.RunCode, payload)
	writeJSON(w, http.StatusOK, out)
}

// h5MergeInspectionRunResults  POST /v1/mechops/h5/inspection/runs/{id}/results
//
// 「巡检项已被他人完成则跳过不覆盖」的**唯一落点**（T-39 的核心）。
// 响应必须带 skipped_codes：不带的话 H5 会把别人做过的项当成自己做的划掉。
func (h *Handler) h5MergeInspectionRunResults(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.InspectionMergeInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().MergeInspectionRunResults(r.Context(), sc, id, &in)
	if err != nil {
		// 失败也要留痕：合并被拒（终态 / 并发 / 400）是事后复盘"这批为什么没交上"的第一问，
		// 而 409 的 details 只活在响应里。
		auditFailure(r, auditmodel.ActionMechopsInspectionRunSubmit,
			strconv.FormatUint(id, 10), err,
			map[string]any{"verb": "merge", "channel": "h5", "ok": false})
		writeErr(w, r, err)
		return
	}
	auditSuccess(r, auditmodel.ActionMechopsInspectionRunSubmit, strconv.FormatUint(out.RunID, 10), "",
		map[string]any{
			"verb": "merge", "channel": "h5", "state": out.State,
			"applied": out.AppliedCodes, "skipped": out.SkippedCodes,
			"finished_at": formatTimePtr(out.FinishedAt),
		})
	writeJSON(w, http.StatusOK, out)
}

// h5Orders  GET /v1/mechops/h5/orders?status=&page=&page_size=
//
// 领件页的工单来源。**不做 `GET /h5/orders/{id}`**：列表已经够用，多一个端点
// 只是把同一个结构再取一次（多一次断网时可能失败的机会）。
//
// 响应里的 `status` 与 `section_code` 两个字段是领件页的**前置条件**：
// 已取消的单不能领（服务端 409 也拦，但现场不该点进去才知道），
// 库位要与工单同中心（T-37 的 `mechops.stock_cross_section`）。
func (h *Handler) h5Orders(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	q := r.URL.Query()
	items, total, err := h.svc.Domain().ListOrders(r.Context(), sc,
		svc.Page(q.Get("page"), q.Get("page_size")),
		biz.OrderListFilter{
			Status:      q.Get("status"),
			LevelCode:   q.Get("level_code"),
			SectionCode: q.Get("section_code"),
		})
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeItems(w, items, total)
}

// h5PartIssue  POST /v1/mechops/h5/orders/{id}/part-issues
//
// 与 PC 端点**同键同用例**（`orders:write` + `IssueParts`）：领件是"能改工单的
// 人才该能做"的动作，/permissions/me 的回答必须与 PC 一致。多行、原子扣减、
// 409 短缺明细全在 T-37，这里只换鉴权方式。
//
// 审计多一个 `channel: h5`：现场绕过 PC 直接领件这件事，事后要能一眼看出来。
func (h *Handler) h5PartIssue(w http.ResponseWriter, r *http.Request) {
	h.recordPartIssueAt(w, r, "h5")
}

// h5StockLevels  GET /v1/mechops/h5/stock-levels?location_id=
//
// 领件页选件时看余量。**刻意不缓存**（设计 §16.3）：余量随时在变，缓存会让
// 现场白跑一趟 —— 这正是"离线队列不装领件"的同一条理由的另一面。
// 直接复用 PC 的 handler：它的查询参数与响应形状完全一样，另写一份只会分叉。
func (h *Handler) h5StockLevels(w http.ResponseWriter, r *http.Request) {
	h.listStockLevels(w, r)
}

// ---------------------------------------------------------------------------
// PRD-001 §2.4：§6.2 补齐的 4 个新 handler + 3 条路径别名
//
// 六条新路由里有两条是别名（`GET /h5/resources/{code}` 共用 h5Device、
// `POST /h5/orders` 共用 h5Report），所以这里只多 4 个函数。
// ---------------------------------------------------------------------------

// h5Me  GET /v1/mechops/h5/me
//
// 权限键为空（与 `POST /h5/session`、`GET /permissions/me` 同形：身份端点不挂
// obj:act）。H5 用 cookie 鉴权，PC 的 `/permissions/me` 只认 Authorization
// header —— 所以这一条是现场端唯一的"我是谁、我能点什么、我有几件事要办"。
//
// todos 里任一数据源未装配或查询失败 → 该字段是 JSON null（`*int`），不是 0：
// null 是"不知道"，0 是"没有"，两者必须可区分（§2.4.2 的失败降级）。
func (h *Handler) h5Me(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	out, err := h.svc.Domain().H5Me(r.Context(), sc)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// h5OrderResult  POST /v1/mechops/h5/orders/{id}/result
//
// 键：`mechops:orders:write`（与 `POST /orders` / 领件同键）。响应形状与
// `transitionOrder`（`POST /orders/{id}/events`）一致，多一个 `replayed` ——
// 客户端按同一个解构读，只多认一个布尔。
//
// 审计多 `channel: "h5"`（与 `h5CreateInspectionRun` 同形）：现场绕过 PC 填结果
// 这件事，事后要能一眼看出来。
func (h *Handler) h5OrderResult(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in biz.SubmitOrderResultInput
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	detail, replayed, err := h.svc.Domain().SubmitOrderResult(r.Context(), sc, id, in)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	toStatus := strings.TrimSpace(in.ToStatus)
	if toStatus == "" {
		toStatus = mechops.OrderResolved
	}
	auditSuccess(r, auditmodel.ActionMechopsOrderTransition, strconv.FormatUint(id, 10), "",
		map[string]any{
			"to_status":          toStatus,
			"resolution_written": strings.TrimSpace(in.Resolution) != "",
			"replayed":           replayed,
			"channel":            "h5",
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"order":    detail.Order,
		"events":   detail.Events,
		"cost":     detail.Cost,
		"sla":      detail.SLA,
		"review":   detail.Review,
		"replayed": replayed,
	})
}

// h5SpareIssue  POST /v1/mechops/h5/spare/issue
//
// 与 `POST /h5/orders/{id}/part-issues` / `POST /orders/{id}/part-issues` 落到
// **同一个 `IssueParts` 用例**：同事务、同 `ShortageError` 409、同
// `WOEventPartIssued`、同汇总重算。差别只有请求体形状（H5 的领件页手里是
// "件码 + 库位 + 数量"，不是逐行数组）与审计的 `channel`。
//
// 整形规则（每一支都有明确结果，不留悬空）：
//
//	order_id == 0      → 400（"领用必须关联工单"在路由层也有表达）
//	location_id == 0   → 400（不支持 location_code：LocationQuery 没有 code 过滤，
//	                     客户端已有 GET /h5/stock-levels 能拿到 {id, location_code}）
//	part_code / part_id 二者互斥：都给且不一致 → 400；part_code 未命中 → 404
//	两者都没给 → 400（qty 单独没有意义）
func (h *Handler) h5SpareIssue(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		OrderID    uint64 `json:"order_id"`
		PartCode   string `json:"part_code"`
		PartID     uint64 `json:"part_id"`
		Qty        int    `json:"qty"`
		LocationID uint64 `json:"location_id"`
		Note       string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	if in.OrderID == 0 {
		writeErr(w, r, invalidErr("order_id is required"))
		return
	}
	if in.LocationID == 0 {
		writeErr(w, r, invalidErr("location_id is required"))
		return
	}
	partCode := strings.TrimSpace(in.PartCode)
	partID := in.PartID
	switch {
	case partCode != "" && partID != 0:
		// 两个都给：必须指向同一个备件，否则"我到底领了哪个"没有唯一答案。
		resolved, rerr := h.svc.Domain().PartIDByCode(r.Context(), partCode)
		if rerr != nil {
			writeErr(w, r, rerr)
			return
		}
		if resolved != partID {
			writeErr(w, r, invalidErr("part_code and part_id disagree"))
			return
		}
	case partCode != "":
		resolved, rerr := h.svc.Domain().PartIDByCode(r.Context(), partCode)
		if rerr != nil {
			writeErr(w, r, rerr)
			return
		}
		partID = resolved
	case partID != 0:
		// 直接给 id：不校验存在性 —— IssueParts 会判（同一条用例里判一次即可）。
	default:
		writeErr(w, r, invalidErr("part_code or part_id is required"))
		return
	}
	note := strings.TrimSpace(in.Note)
	issueIn := &biz.IssuePartsInput{
		Items: []biz.IssueLineInput{{
			SparePartID: partID,
			LocationID:  in.LocationID,
			Qty:         in.Qty,
			Note:        note,
		}},
		Note: note,
	}
	h.issuePartsAt(w, r, sc, "h5", in.OrderID, issueIn)
}

// ---------------------------------------------------------------------------
// POST /h5/sync：离线补传（PRD-001 §2.4.5）
// ---------------------------------------------------------------------------

// h5SyncItem 是离线队列的一条。前端只有两种（`web/src/lib/offlineQueue.ts`）：
// `QueuedReport` 与 `QueuedInspection`，所以这里把两者的字段并成一个结构而不是
// 用 json.RawMessage 二次解码 —— 未知字段被忽略，两种形状都能解。
//
// 领件**不入队**（扣减是库存变动，离线扣 = 本地扣），所以没有领件的字段；
// 收到那种 kind 逐条回执 `unsupported`。
type h5SyncItem struct {
	Kind       string `json:"kind"`
	ClientOpID string `json:"client_op_id"`
	// ---- report ----
	ResourceCode string            `json:"resource_code"`
	FaultType    string            `json:"fault_type"`
	Description  string            `json:"description"`
	Photos       []biz.ReportPhoto `json:"photos,omitempty"`
	// ---- inspection_run ----
	PlanID    uint64            `json:"plan_id"`
	RunID     uint64            `json:"run_id"`
	StartedAt *time.Time        `json:"started_at"`
	Results   []biz.CheckResult `json:"results"`
	// ---- 公共 ----
	QueuedAt *time.Time `json:"queued_at"`
}

// h5SyncReceipt 是逐条回执。
//
// `state` 闭集 = created | replayed | merged | skipped | conflict | forbidden |
// unsupported | failed（`skipped` 留给"巡检项已被他人完成"的合并语义，来自
// MergeInspectionRunResults 的 skipped_codes）。
type h5SyncReceipt struct {
	ClientOpID string   `json:"client_op_id"`
	Kind       string   `json:"kind"`
	State      string   `json:"state"`
	OrderID    uint64   `json:"order_id,omitempty"`
	OrderNo    string   `json:"order_no,omitempty"`
	RunID      uint64   `json:"run_id,omitempty"`
	Applied    []string `json:"applied,omitempty"`
	Skipped    []string `json:"skipped,omitempty"`
	Code       string   `json:"code,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// h5SyncMaxItems 是单次补传的条数上限（与客户端的队列上限 200 对齐：分片由
// 客户端做）。空批量与超限都是 400 —— 前者通常是客户端 bug，后者要分片。
const h5SyncMaxItems = 200

// h5Sync  POST /v1/mechops/h5/sync
//
// ⚠️ **两层键校验，改的时候两层都要看**（PRD-001 §2.4.5 的 R-5）：
//
//	第一层（路由级）= `mechops:h5:use`（H5 入口键）。
//	第二层（逐条）  = report / order_result → orders:write；
//	                  inspection_run        → inspection:write。
//
// 为什么不能在路由上挂写键：一个批量入口只有一把钥匙，挂 `orders:write` 会让
// "只有 orders:write 没有 inspection:write"的账号丢掉巡检补传。
// 为什么又不能只挂 `h5:use`：V 也持 `h5:use`（M8 的只读入口），只挂它就能让
// 只读角色借 sync 建单。**两层都做才既正确又不越权**。
//
// 响应**恒 200**（除非整批超限/为空）：单条失败绝不让整批失败 —— 现场一次补传
// 十几条，挂一条就要整批重发，而那条会一直失败。逐条结果在 `results[]` 里。
//
// 审计：整批写 **1 条** `mechops_h5_sync`（聚合计数）。批量写没法用单槽
// `auditSuccess` 写 N 条（`WithSlot` 一次请求一条），而"谁在什么时候一次补传了
// 多少条、几条被拒"已经足够可查；逐条明细由各用例自己写的事实日志承载。
func (h *Handler) h5Sync(w http.ResponseWriter, r *http.Request) {
	sc, err := h.svc.Scope(r.Context())
	if err != nil {
		writeErr(w, r, err)
		return
	}
	var in struct {
		Items []h5SyncItem `json:"items"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, r, err)
		return
	}
	if len(in.Items) == 0 {
		writeErr(w, r, invalidErr("items is required (an empty sync batch is a client bug)"))
		return
	}
	if len(in.Items) > h5SyncMaxItems {
		writeErr(w, r, invalidErr(fmt.Sprintf("at most %d items per sync; shard on the client", h5SyncMaxItems)))
		return
	}

	results := make([]h5SyncReceipt, 0, len(in.Items))
	counts := map[string]int{}
	kinds := map[string]int{}
	for _, item := range in.Items {
		receipt := h.syncOne(r, sc, item, kinds)
		counts[receipt.State]++
		results = append(results, receipt)
	}
	// 计数口径（与设计 §2.4.5 的响应样例一致）：
	//   synced     = created + merged + replayed（落库了的，含幂等重放）
	//   duplicated = replayed
	//   failed     = conflict + forbidden + failed
	//   unsupported / skipped 不进这三个数 —— 它们不是"失败"也不是"同步成功"。
	synced := counts["created"] + counts["merged"] + counts["replayed"]
	failed := counts["conflict"] + counts["forbidden"] + counts["failed"]
	auditSuccess(r, auditctx.ActionMechopsH5Sync, "", "",
		map[string]any{
			"channel":     "h5",
			"items":       len(in.Items),
			"synced":      synced,
			"replayed":    counts["replayed"],
			"merged":      counts["merged"],
			"unsupported": counts["unsupported"],
			"conflict":    counts["conflict"],
			"forbidden":   counts["forbidden"],
			"failed":      failed,
			"kinds":       kinds,
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"results":    results,
		"synced":     synced,
		"duplicated": counts["replayed"],
		"failed":     failed,
	})
}

// syncOne 处理一条离线队列项，恒返回一条回执（不返回 error —— 单条失败是
// 回执里的 state，不是整批失败）。
func (h *Handler) syncOne(r *http.Request, sc biz.Scope, item h5SyncItem, kinds map[string]int) h5SyncReceipt {
	ctx := r.Context()
	kind := strings.ToLower(strings.TrimSpace(item.Kind))
	opID := strings.TrimSpace(item.ClientOpID)
	receipt := h5SyncReceipt{ClientOpID: opID, Kind: kind}
	kinds[kind]++

	// 第一层之后是**逐条键校验**（见 h5Sync 的注释：两层缺一不可）。
	// 只有三种 kind 有归属键；其它 kind 直接 unsupported，不去猜它该挂什么键。
	var key string
	switch kind {
	case "report", "order_result":
		key = "mechops:orders:write"
	case "inspection_run":
		key = "mechops:inspection:write"
	default:
		receipt.State = "unsupported"
		receipt.Reason = fmt.Sprintf("unsupported item kind %q", item.Kind)
		return receipt
	}
	if ok, _ := h.svc.Domain().AllowedReason(ctx, sc, key); !ok {
		receipt.State = "forbidden"
		receipt.Code = "mechops.forbidden"
		receipt.Reason = "missing " + key
		return receipt
	}

	switch kind {
	case "report":
		return h.syncReport(r, sc, item, receipt)
	case "inspection_run":
		return h.syncInspectionRun(r, sc, item, receipt)
	default:
		// order_result：键过了，但离线队列里没有这种条目（§2.4.5 实测：
		// offlineQueue.ts 只有 report 与 inspection_run）。**不猜**它的语义 ——
		// 填结果有专门的端点 `POST /h5/orders/{id}/result`，那条在联网时走。
		receipt.State = "unsupported"
		receipt.Reason = "order_result is not accepted from the offline queue"
		return receipt
	}
}

// syncReport 走 ReportFaultFromField（同一条用例，client_op_id 幂等）。
//
// "补传按原时间戳"落在 queued_at → ClientReportedAt：用例侧做窗口校验
// （[now-7d, now+60s]），越界退回 now。
func (h *Handler) syncReport(
	r *http.Request, sc biz.Scope, item h5SyncItem, receipt h5SyncReceipt,
) h5SyncReceipt {
	out, err := h.svc.Domain().ReportFaultFromField(r.Context(), sc, biz.FieldReportInput{
		ResourceCode:     item.ResourceCode,
		FaultType:        item.FaultType,
		Description:      item.Description,
		ClientOpID:       item.ClientOpID,
		ClientReportedAt: item.QueuedAt,
		Photos:           item.Photos,
		// r44 / A11：离线队列回放**恒定 force**。
		//
		// 能进队列的报修要么在设备侧没有在途单、要么用户已在现场勾选确认；回放
		// 阶段被 409 拦下等于把现场那趟活静默丢掉（与 handler_inspection.go 的
		// 「断网补传被拒等于把现场已经提交的工作白干」同一裁定）。
		Force:              true,
		DedupeBypassReason: "offline queue replay",
	})
	if err != nil {
		receipt.State, receipt.Code, receipt.Reason = syncFailure(err)
		return receipt
	}
	receipt.State = "created"
	if out.Replayed {
		receipt.State = "replayed"
	}
	if out.Order != nil {
		receipt.OrderID = out.Order.ID
		receipt.OrderNo = out.Order.OrderNo
	}
	return receipt
}

// syncInspectionRun：`run_id > 0` → 合并到既有 run；`run_id == 0` → 新建。
//
// 新建**强制 Source = h5_offline**（与 `h5CreateInspectionRun` 同一条规矩，不信
// 客户端声明的 source）：source 是报表区分"计划巡检 vs 现场自主"的唯一依据。
func (h *Handler) syncInspectionRun(
	r *http.Request, sc biz.Scope, item h5SyncItem, receipt h5SyncReceipt,
) h5SyncReceipt {
	ctx := r.Context()
	if item.RunID > 0 {
		out, err := h.svc.Domain().MergeInspectionRunResults(ctx, sc, item.RunID,
			&biz.InspectionMergeInput{Results: item.Results})
		if err != nil {
			receipt.State, receipt.Code, receipt.Reason = syncFailure(err)
			return receipt
		}
		receipt.State = "merged"
		receipt.RunID = out.RunID
		receipt.Applied = out.AppliedCodes
		receipt.Skipped = out.SkippedCodes
		return receipt
	}
	opID := strings.TrimSpace(item.ClientOpID)
	in := &biz.InspectionRunInput{
		PlanID:    item.PlanID,
		Source:    mechops.InspectionSourceH5Offline,
		StartedAt: item.StartedAt,
		Results:   item.Results,
	}
	if opID != "" {
		in.ClientOpID = &opID
	}
	out, replayed, err := h.svc.Domain().CreateInspectionRun(ctx, sc, in)
	if err != nil {
		receipt.State, receipt.Code, receipt.Reason = syncFailure(err)
		return receipt
	}
	receipt.State = "created"
	if replayed {
		receipt.State = "replayed"
	}
	receipt.RunID = out.ID
	return receipt
}

// syncFailure 把一条用例的 error 折成回执的 (state, code, reason)。
//
// 只区分三类，因为客户端只有三种处置：**冲突**（这张单/这条 run 的状态变了，
// 去拉到最新再决定）、**权限**（找调度要权限）、**其它失败**（重试或丢弃）。
// 用 mapError 同一个映射取 code —— 回执里的 code 与 HTTP 层的 code 必须是同一
// 个字符串，否则"同一个错误两个名字"。
func syncFailure(err error) (state, code, reason string) {
	status, mapped := mapError(err)
	switch status {
	case http.StatusConflict:
		return "conflict", mapped, err.Error()
	case http.StatusForbidden:
		return "forbidden", "mechops.forbidden", err.Error()
	default:
		return "failed", mapped, err.Error()
	}
}
