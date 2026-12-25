package mechops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 现场报修（T-26 / FR-106）
//
// ⚠️ 本文件是「现场故障上报」，不是 FR-705 的报表；周期报表在 periodic_report_uc.go。
//
// 与 CreateOrder 的关系要说清楚：那条路径强制要求 incident_id（S-13
// 「本期不自动建单，也不允许无告警的孤儿工单」）。而现场报修的前提恰恰是
// **没有告警** —— 技师走到设备前发现它坏了，采集却没告出来。要求先有告警
// 才能报修，等于把"漏报"变成了"无法上报"。
//
// 所以这里是 S-13 的**受控例外**，用三条约束关住：
//
//	1. 只有 F（H5 会话）能调 —— 非 F 的 scope 直接拒；
//	2. 设备必须在台账里且通过扫码授权判定（与设备卡同一入口：本中心扫到即授权
//	   或已在可见范围内；跨中心仍 409）；
//	3. 工单 props 里显式记 source=field_report 与故障类型 —— 于是
//	   「现场报修里有多少条没有对应告警」是可统计的，它正是漏报率的分子。
//
// 第 3 条是这个例外能被接受的前提。如果现场报修和告警工单在数据上分不开，
// 事后就无法判断告警体系漏了多少 —— 那等于用"允许报修"换掉了唯一能发现
// 漏报的信号。
// ---------------------------------------------------------------------------

// FieldFaultTypes 是现场报修的故障现象封闭集合。
//
// 用封闭集合而不是自由文本：一是报表要按类型聚合，二是自由文本在手机上
// 打不了几个字（现场戴手套）。未知值不拒绝，落 other —— 拦住一条真实报修
// 的代价远大于统计上丢一个分类。
var FieldFaultTypes = map[string]bool{
	"rsu_link":    true, // RSU / 门架通信
	"lane_device": true, // 车道设备（栏杆机、费显、线圈）
	"power":       true, // 供配电
	"network":     true, // 网络与传输
	"camera":      true, // 摄像机 / 视频
	"vms":         true, // 情报板
	"other":       true,
}

// NormalizeFieldFaultType 把入参归一成封闭集合里的键。
func NormalizeFieldFaultType(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" {
		return ""
	}
	if FieldFaultTypes[k] {
		return k
	}
	return "other"
}

// FieldReportInput is the body of POST /h5/reports.
type FieldReportInput struct {
	ResourceCode string `json:"resource_code"`
	FaultType    string `json:"fault_type"`
	Description  string `json:"description"`
	// LevelCode 可选：现场优先用默认 P3（设备坏了但服务还在跑）。真正的
	// 定级由调度在 PC 端按影响面调整，现场不该背这个判断。
	LevelCode string `json:"level_code,omitempty"`
	// ClientOpID 是现场端生成的幂等键（T-27）。断网时先入队、联网后补传；
	// 同一个键重复提交只建一张单。没有它，一次"提交成功但响应丢了"的重试
	// 就会变成两张单，而现场看到的第一张可能已经派人出发了。
	ClientOpID string `json:"client_op_id,omitempty"`
	// ClientReportedAt 是"现场真正遇到这个故障的时刻"（PRD-001 §2.4.5 的"补传
	// 按原时间戳"）。离线队列把 queued_at 带上来，补传时用它写
	// `fault_started_at`，并把原值记进 created 事件 payload。
	//
	// 三条边界（写死，别放宽）：
	//   · 必须落在 [now-7d, now+60s]（与 H5 本地缓存的 24h TTL 相比留足了余量；
	//     60s 允许"手机时钟比服务端快一点"）；越界或缺失 → 退回 now（现行为不变）；
	//   · **不改 created_at**：它是审计与 24h 判重的时间锚（判重窗按 closed_at /
	//     在途状态，不按创建时刻），改它会给"补传一张 6 小时前的单"打开改判重
	//     窗口的口子；
	//   · 只有 `fault_started_at` 是 MTTR / `downtime_minutes` 的分子起点
	//     （order_uc.go 用 `now - fault_started_at`）—— 这才是"原时间戳"的业务
	//     含义：补传不该污染 MTTR。
	ClientReportedAt *time.Time `json:"client_reported_at,omitempty"`
	// Photos 是现场拍照（FR-802：一键报修支持至少拍一张照片）。每张是浏览器
	// 侧压缩后的 data URL（image/jpeg|png|webp;base64,...），最多 3 张、单张
	// data URL 不超过 1.5MB；写入工单 attachments_json（[{"type":"photo",...}]）。
	// 离线队列同样携带该字段，补传时随 /h5/sync 一并落库。
	Photos []ReportPhoto `json:"photos,omitempty"`
	// Force / DedupeBypassReason 是 r44（P2-11 / A7）加的两个可选入参：
	// 409 `mechops.order_duplicate` 的**唯一出口**。
	//
	// 现场流程：先提交 → 命中同设备同类型在途单 → 前端把在途单卡片摆出来 →
	// 用户勾选"确认是新故障" → 带 `force=true` + ≥4 字理由重提。
	//
	// 与 PC 建单（orderCreateBody.Force）用的是**同一个** DedupeBypass 语义：
	// 理由进 created 事件 payload（`force` / `bypass_reason` / `duplicate_of`），
	// 关单门禁一律不放宽。缺省 false = 老客户端行为不变。
	Force              bool   `json:"force,omitempty"`
	DedupeBypassReason string `json:"dedupe_bypass_reason,omitempty"`
}

// ReportPhoto 是现场端上传的一张照片（压缩后的 data URL + 拍摄时刻）。
type ReportPhoto struct {
	DataURL    string `json:"data_url"`
	CapturedAt string `json:"captured_at,omitempty"`
}

// maxReportPhotos / maxReportPhotoDataURL 是照片条数与单张体积上限。
const (
	maxReportPhotos          = 3
	maxReportPhotoDataURLLen = 1_500_000 // ~1.1MB 二进制；浏览器侧压缩后通常 50–250KB
)

// normalizeReportPhotos 校验并规范化照片列表（FR-802）。只接受内联
// image/jpeg、image/png、image/webp 的 base64 data URL；CapturedAt 仅接受
// RFC3339，否则清空（拍摄时刻是辅助信息，不值得为它拒绝一张真实报修照片）。
func normalizeReportPhotos(in []ReportPhoto) ([]map[string]any, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxReportPhotos {
		return nil, invalid("at most %d photos per report", maxReportPhotos)
	}
	out := make([]map[string]any, 0, len(in))
	for i, p := range in {
		raw := strings.TrimSpace(p.DataURL)
		okPrefix := strings.HasPrefix(raw, "data:image/jpeg;base64,") ||
			strings.HasPrefix(raw, "data:image/png;base64,") ||
			strings.HasPrefix(raw, "data:image/webp;base64,")
		if !okPrefix {
			return nil, invalid("photos[%d]: data_url must be a base64 image data URL (jpeg/png/webp)", i)
		}
		if len(raw) > maxReportPhotoDataURLLen {
			return nil, invalid("photos[%d]: photo is too large (max %d bytes of data URL)", i, maxReportPhotoDataURLLen)
		}
		item := map[string]any{"type": "photo", "data_url": raw}
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(p.CapturedAt)); err == nil {
			item["captured_at"] = t.Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out, nil
}

// FieldReportResult carries the created order plus the in-flight orders that
// the field app should show before the technician submits.
type FieldReportResult struct {
	Order *mechops.WorkOrder `json:"order"`
	// ExistingOrders 是最近 24 小时内同一组设备上仍未关闭的工单。
	//
	// 验收原文是「同 FA 同故障 24h 提示既有单」。这条提示是**软提示**（返回
	// 列表给前端展示），与 T-29 的硬 409 判重是两件事：
	//
	//   - T-29 的判重键是 (fa_id, fault_family)，只看"同一功能体的同一故障族"；
	//   - 现场报修单在设备归属功能体时会把主 FA 写进 fa_id（DT-C2-03），但它
	//     的 fault_family 仍可能为空，所以提示仍按「设备 + 其所在 FA 的全部
	//     成员设备」分组 —— 比精确 (fa, family) 更宽，但不会漏掉同组提示，
	//     也不会把软提示升级成门禁。
	//
	// 窗口函数与硬判重共用（orderDedupeWindowStart），避免"预检说没有、提交
	// 说 409"的错位。
	ExistingOrders []*mechops.WorkOrder `json:"existing_orders"`
	// Replayed 表示这次提交命中了 client_op_id 幂等（返回的是既有单）。
	//
	// 为什么用例必须自己回答：`POST /h5/sync` 的逐条回执要区分 created 与
	// replayed（"这条补传是新建还是重放"），而调用方只看响应体是猜不出来的 ——
	// 工单里没有任何一列能证明"这张单是这次的请求建的"。
	Replayed bool `json:"replayed"`
}

// ReportFaultFromField 建一条现场报修工单，并带出同组设备的在途单。
func (s *Service) ReportFaultFromField(ctx context.Context, sc Scope, in FieldReportInput) (*FieldReportResult, error) {
	if !sc.IsFieldScope() {
		// H5 只服务 F。非 F 走到这里说明接线错了，不能让它用"没有隔离"的身份
		// 建单 —— 那会造出一条 assignee 不是现场人的工单，后续谁都不敢改。
		//
		// 身份守卫（T-51 §4.7.1 A 类）：判"这个会话是不是现场会话"，不判行级。
		return nil, errs.ErrForbidden
	}
	if s.dep.Resources == nil || s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: resources or orders are not wired", errs.ErrNotWiredYet)
	}
	code := strings.TrimSpace(in.ResourceCode)
	if code == "" {
		return nil, invalid("resource_code is required")
	}
	faultType := NormalizeFieldFaultType(in.FaultType)
	desc := strings.TrimSpace(in.Description)
	if faultType == "" && desc == "" {
		// 两个都空 = "有人报了个故障但什么都没说"。这种工单派不下去。
		return nil, invalid("fault_type or description is required")
	}
	photos, err := normalizeReportPhotos(in.Photos)
	if err != nil {
		return nil, err
	}
	attachmentsJSON := "[]"
	if len(photos) > 0 {
		attachmentsJSON = marshalJSON(photos)
	}

	res, err := s.dep.Resources.GetResourceByCode(ctx, code)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// 与设备卡同一个 403 口径：对现场来说"不在台账"和"你不能报"是
			// 同一件事 —— 都该找调度，而不是去猜哪个环节错了。
			return nil, conflict("device_unbound: %s is not in the ledger", code)
		}
		return nil, err
	}
	// DT-C2-02 复测裁定：与设备卡同一个扫码授权判定（本中心扫到即授权 +
	// 既有可见范围）；跨中心仍 409 device_unbound。
	authorized, err := s.h5ScanAuthorized(ctx, sc, res)
	if err != nil {
		return nil, err
	}
	if !authorized {
		return nil, conflict("device_unbound: %s is not among your work orders or scans", code)
	}

	// 幂等重放：同一 client_op_id 之前已建过单（补传/超时重试）。
	// 先查再建覆盖绝大多数情况；建单时的唯一索引冲突是并发兜底（见下）。
	opID := strings.TrimSpace(in.ClientOpID)
	if opID != "" {
		if existing, gerr := s.dep.Orders.GetOrderByClientOpID(ctx, opID); gerr == nil && existing != nil {
			if open, oerr := s.existingOpenOrdersFor(ctx, res); oerr == nil {
				s.appendReplayNote(ctx, existing, sc, desc)
				return &FieldReportResult{Order: existing, ExistingOrders: open, Replayed: true}, nil
			}
			s.appendReplayNote(ctx, existing, sc, desc)
			return &FieldReportResult{Order: existing, Replayed: true}, nil
		}
	}

	open, err := s.existingOpenOrdersFor(ctx, res)
	if err != nil {
		return nil, err
	}

	// r44 / P2-11 / D-8：同设备 + 同来源类型（field_report + fault_type）已有
	// 在途单 → 409 mechops.order_duplicate（details.existing_orders[] 给单号
	// 列表），出口是 force + ≥4 字理由。
	//
	// 位置在这里而不是更早：扫码授权（device_unbound 409）与幂等重放
	// （client_op_id 命中直接返回既有单）都排在前面 —— 幂等重放是"这张单已经建
	// 过了"，不该被自己的重复检查拦成 409。
	//
	// 这一条是**硬门禁**：`open`（软提示）只按 FA 分组、不看类型，前端用它渲染
	// "同组设备的在途单"卡片；硬门禁按 (source, type) 精确判，只拦真正重复的
	// 那一种。两者同源但**不同判据**，不要合并。
	bypass := DedupeBypass{Force: in.Force, Reason: in.DedupeBypassReason}
	duplicateOf, err := s.checkResourceOrderDedupe(ctx, res.ID,
		OrderKind{Source: OrderSourceFieldReport, Type: faultType}, bypass)
	if err != nil {
		return nil, err
	}
	duplicateID := uint64(0)
	if duplicateOf != nil {
		duplicateID = duplicateOf.ID
	}

	level := strings.TrimSpace(in.LevelCode)
	if level == "" {
		level = mechops.LevelP3
	}
	if !mechops.IsValidLevelCode(level) {
		return nil, invalid("invalid level_code")
	}

	// FA 归属（DT-C2-03 / FR-802「自动带 FA」）：设备属于某个活跃功能体时，
	// 把主 FA 写进工单 fa_id；无 FA / FA 已停用 / FA 跨中心时保持 NULL（不猜）。
	// 域校验避免把 A 中心设备的单挂到 B 中心的功能体上。
	var faID *uint64
	if fa := s.primaryFAForFieldReport(ctx, res); fa != nil {
		id := fa.ID
		faID = &id
	}

	// "补传按原时间戳"的落点（PRD-001 §2.4.5）：合法窗口内用上报时刻，否则 now。
	// 三个边界见 FieldReportInput.ClientReportedAt 的注释；越界**不报错**（现场
	// 的手机时钟不可信，为了它把一条真实报修打成 400 是更坏的选择）。
	//
	// 时区（DT-C2-04）：DB 存的是本地时间（读取侧按 DSN loc 序列化成 +08:00），
	// 所以创建响应里的 fault_started_at 也用本地时区 —— 与同一张单再读的写法
	// 一致。此前用 time.Now().UTC() 导致创建响应是 `…Z`、再读是 `+08:00`，
	// 前端按字符串截断会差 8 小时。窗口比较用时刻（Instant）不受时区影响。
	now := time.Now()
	faultStartedAt := now
	reportedAt := ""
	if at := in.ClientReportedAt; at != nil && !at.IsZero() {
		local := at.In(time.Local)
		if !local.Before(now.Add(-7*24*time.Hour)) && !local.After(now.Add(60*time.Second)) {
			faultStartedAt = local
			reportedAt = local.Format(time.RFC3339)
		}
	}

	title := res.Name + " · " + faultTypeLabel(faultType)
	order := &mechops.WorkOrder{
		OrderNo:           NewOrderNo(),
		Title:             title,
		PrimaryResourceID: res.ID,
		ResourceIDsJSON:   marshalJSON([]uint64{res.ID}),
		FaID:              faID,
		LevelCode:         level,
		Status:            mechops.OrderPending,
		AssigneeID:        &sc.UserID,
		SectionCode:       res.SectionCode,
		SiteCode:          res.SiteCode,
		Dom:               res.Dom,
		// 现场报修时故障已经在发生，用上报时刻作为故障起点：宁可略微低估
		// 停机时长，也不要留空导致 MTTR 算不出来。
		// 离线补传带了合法的 client_reported_at 时用它（见 FieldReportInput 的
		// 那段边界说明）：这是"补传按原时间戳"的唯一落点。
		FaultStartedAt:  ptrTime(faultStartedAt),
		ImpactScopeJSON: marshalJSON([]uint64{res.ID}),
		AttachmentsJSON: attachmentsJSON,
		PropsJSON: marshalJSON(map[string]any{
			// 这三个键是这个例外的"出口"：有了它们，现场报修才能和告警工单
			// 分开统计，漏报率才有分子。
			"source":       "field_report",
			"fault_type":   faultType,
			"reported_by":  sc.UserID,
			"has_incident": false,
			"description":  desc,
		}),
		ReviewJSON: "{}",
	}
	if opID != "" {
		order.ClientOpID = &opID
	}
	// SLA 冻结（T-30）。现场报修不写 props.fault_started_source（fault_started_at
	// 仍不宣称来自告警），所以这里是 no-op、sla_* 留 NULL → 读侧
	// unknown/source_missing。保留这个调用是为了四条建单路径形状一致。
	s.stampSLAOnCreate(ctx, order)
	ev := &mechops.WorkOrderEvent{
		EventType: mechops.WOEventCreated, ToStatus: mechops.OrderPending,
		ActorID: &sc.UserID, ActorName: sc.UserName, Source: mechops.EventSourceAPI,
		PayloadJSON: createdEventPayload(faultType, reportedAt, bypass, duplicateID),
		Note:        "现场报修",
	}
	if err := s.dep.Orders.CreateOrder(ctx, order, ev); err != nil {
		// 并发兜底：两个补传同时到达时，先查后建会双双漏过检查，唯一索引
		// 挡住第二个。挡住之后按"重放"返回，而不是把约束错误抛给现场——
		// 现场需要的是"这张单已经在了"。
		if opID != "" {
			if existing, gerr := s.dep.Orders.GetOrderByClientOpID(ctx, opID); gerr == nil && existing != nil {
				return &FieldReportResult{Order: existing, ExistingOrders: open, Replayed: true}, nil
			}
		}
		return nil, err
	}
	return &FieldReportResult{Order: order, ExistingOrders: open}, nil
}

// createdEventPayload 是 field_report 建单事件的 payload。
//
// reportedAt 非空时才写 client_reported_at —— 只有"补传带了合法原时间戳"这一
// 种情况才有它，而 null/空串会让读侧分不清"没带"与"带了但值为空"。
//
// r44：bypass 非零时追加 `force` / `bypass_reason` / `duplicate_of`（复用
// orderBypassPayload，与 PC 建单同一个写法）—— 半年后有人问"为什么同一台设备
// 同一类故障有两张在途单"，答案就在这一条里。
func createdEventPayload(faultType, reportedAt string, bypass DedupeBypass, duplicateOf uint64) string {
	payload := map[string]any{"source": "field_report", "fault_type": faultType}
	if reportedAt != "" {
		payload["client_reported_at"] = reportedAt
	}
	for k, v := range orderBypassPayload(bypass, duplicateOf) {
		payload[k] = v
	}
	return marshalJSON(payload)
}

// appendReplayNote 在幂等重放命中一张已关闭的工单时，把这次补传的内容记成
// 一条补充记录。
//
// 为什么不让补传"复活"工单：单子已经结了，说明故障被处理过；把状态改回
// 打开等于否定现场已经完成的工作，MTTR 也会被算成两段。但也不能静默丢弃——
// 现场确实又报了一次，调度需要看见。折中就是"状态不动，内容入事件"。
func (s *Service) appendReplayNote(ctx context.Context, order *mechops.WorkOrder, sc Scope, desc string) {
	switch order.Status {
	case mechops.OrderResolved, mechops.OrderClosed, mechops.OrderCancelled:
	default:
		return // 还在处理中：补传就是重试，不需要留痕
	}
	note := "离线补传：工单已" + order.Status + "，现场再次提交（无补充说明）"
	if strings.TrimSpace(desc) != "" {
		note = "离线补传：工单已" + order.Status + "，本次补充：" + strings.TrimSpace(desc)
	}
	ev := &mechops.WorkOrderEvent{
		OrderID:     order.ID,
		EventType:   mechops.WOEventNote,
		FromStatus:  order.Status,
		ToStatus:    order.Status,
		ActorID:     &sc.UserID,
		ActorName:   sc.UserName,
		Source:      mechops.EventSourceAPI,
		PayloadJSON: marshalJSON(map[string]any{"source": "offline_replay"}),
		Note:        note,
	}
	if err := s.dep.Orders.AppendOrderEvent(ctx, ev); err != nil {
		s.log.Warn("mechops: offline replay note failed", "order", order.ID, "err", err)
	}
}

// existingOpenOrdersFor 查同组设备 24h 内仍未关闭的工单。
//
// 报修与预检（PreviewFieldReport）共用这一处：两边的"什么时候该提示"必须
// 一致，否则会出现"预检说没有、提交后说有一条"的错位。
//
// 窗口用 orderDedupeWindowStart（T-29 把它变成全仓唯一的 24h 定义），与硬
// 409 判重同源。时间基准从 `now.UTC()` 改成 `now`（进程本地）：驱动按 DSN 的
// loc 归一化参数，写读两侧一致，两种写法等价（设计 §12.4 已核查，不要再怀疑
// 一遍）；而"两个函数各写一个 24h"迟早会漂移成 24h 与 23h。
func (s *Service) existingOpenOrdersFor(ctx context.Context, res *mechops.Resource) ([]*mechops.WorkOrder, error) {
	// 同组设备：一台 RSU 报修，同一条隧道里另一台 RSU 的在途单也该提示。
	// 取 FA 的全部成员而不只是报修的这一台 —— 现场"这台也坏了"很常见。
	groupIDs := []uint64{res.ID}
	if s.dep.FA != nil {
		if faIDs, err := s.dep.FA.FAsOfResource(ctx, res.ID); err == nil {
			for _, faID := range faIDs {
				if members, err := s.dep.FA.ListMembers(ctx, faID); err == nil {
					for _, m := range members {
						groupIDs = append(groupIDs, m.ResourceID)
					}
				}
			}
		}
		// FA 查不到不算失败：报修本身不该因为"这台设备还没建模"而失败。
	}
	since := orderDedupeWindowStart(time.Now())
	same, _, err := s.dep.Orders.ListOrders(ctx, ListOrdersQuery{
		Page:               Page{Page: 1, PageSize: 20},
		PrimaryResourceIDs: dedupeIDs(groupIDs),
		CreatedAfter:       &since,
	})
	if err != nil {
		return nil, err
	}
	open := make([]*mechops.WorkOrder, 0, len(same))
	for _, o := range same {
		if isOpenOrderStatus(o.Status) {
			open = append(open, o)
		}
	}
	return open, nil
}

// FieldReportPreview 是报修页打开时的预检结果。
type FieldReportPreview struct {
	ResourceCode   string               `json:"resource_code"`
	DeviceName     string               `json:"device_name"`
	ExistingOrders []*mechops.WorkOrder `json:"existing_orders"`
}

// PreviewFieldReport 让报修页在**提交之前**看到同组设备的在途单。
//
// 为什么需要这个端点：只在提交响应里返回提示，用户是"填完点提交"才知道
// 重复了 —— 那时他要么撤销刚建的单，要么就留着两条。预检把提醒放在第一屏。
func (s *Service) PreviewFieldReport(ctx context.Context, sc Scope, resourceCode string) (*FieldReportPreview, error) {
	if !sc.IsFieldScope() {
		// 身份守卫，与 ReportFaultFromField 同一口径。
		return nil, errs.ErrForbidden
	}
	if s.dep.Resources == nil || s.dep.Orders == nil {
		return nil, fmt.Errorf("%w: resources or orders are not wired", errs.ErrNotWiredYet)
	}
	code := strings.TrimSpace(resourceCode)
	if code == "" {
		return nil, invalid("resource_code is required")
	}
	res, err := s.dep.Resources.GetResourceByCode(ctx, code)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, conflict("device_unbound: %s is not in the ledger", code)
		}
		return nil, err
	}
	// DT-C2-02 复测裁定：与设备卡/报修同一个扫码授权判定。
	authorized, err := s.h5ScanAuthorized(ctx, sc, res)
	if err != nil {
		return nil, err
	}
	if !authorized {
		return nil, conflict("device_unbound: %s is not among your work orders or scans", code)
	}
	open, err := s.existingOpenOrdersFor(ctx, res)
	if err != nil {
		return nil, err
	}
	return &FieldReportPreview{ResourceCode: res.ResourceCode, DeviceName: res.Name, ExistingOrders: open}, nil
}

// primaryFAForFieldReport 解析现场报修设备的主功能体（DT-C2-03）。
//
// 口径：
//   - 无 FA 端口 / 无成员关系 / 查不到 → nil（工单 fa_id 保持 NULL，不猜 0）
//   - 跳过停用 FA 与跨中心 FA（fa.Dom 非空且与设备 Dom 不同）—— 报修单的
//     dom 来自设备，域不一致的 FA 挂上去等于造出跨中心引用
//   - 多归属取 CriticalityWeight 最高者；同权重取 id 最小（与 primaryFAOf
//     的确定性一致）
func (s *Service) primaryFAForFieldReport(ctx context.Context, res *mechops.Resource) *mechops.FunctionalAsset {
	if s.dep.FA == nil || res == nil {
		return nil
	}
	ids, err := s.dep.FA.FAsOfResource(ctx, res.ID)
	if err != nil || len(ids) == 0 {
		return nil
	}
	var best *mechops.FunctionalAsset
	for _, id := range ids {
		fa, gerr := s.dep.FA.GetFA(ctx, id)
		if gerr != nil || fa == nil || !fa.Enabled {
			continue
		}
		if fa.Dom != "" && res.Dom != "" && fa.Dom != res.Dom {
			continue
		}
		if best == nil || fa.CriticalityWeight > best.CriticalityWeight ||
			(fa.CriticalityWeight == best.CriticalityWeight && fa.ID < best.ID) {
			best = fa
		}
	}
	return best
}

func faultTypeLabel(k string) string {
	switch k {
	case "rsu_link":
		return "RSU 通信异常"
	case "lane_device":
		return "车道设备故障"
	case "power":
		return "供电异常"
	case "network":
		return "网络异常"
	case "camera":
		return "视频异常"
	case "vms":
		return "情报板异常"
	default:
		return "现场报修"
	}
}

// isOpenOrderStatus 判断工单是否仍"在途"（提示用）。
//
// resolved 也算在途：修完了但没归档的单，现场再报一次同样的问题时，应该先
// 看到"这条刚修过" —— 那是复查线索，不是噪音。
func isOpenOrderStatus(status string) bool {
	switch status {
	case mechops.OrderPending, mechops.OrderAssigned, mechops.OrderProcessing,
		mechops.OrderEscalated, mechops.OrderResolved:
		return true
	}
	return false
}

func dedupeIDs(ids []uint64) []uint64 {
	seen := make(map[uint64]bool, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func ptrTime(t time.Time) *time.Time { return &t }
