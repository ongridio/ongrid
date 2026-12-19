package mechops

// ---------------------------------------------------------------------------
// T-36 / FR-503 故障绑定与替代关系的用例
//
// 这一层做的是"闭集校验 + 组装"，存储里没有一句业务判断。四件事必须在这里
// 做对，因为它们全都无法在 SQL 里表达：
//
//  1. **故障码字典 = 规则模板 code**（设计 §零④ 的裁定）。本仓没有
//     fault_code 字典表，13 条内置规则模板就是闭集（root_cause.go:45 已裁定
//     "fault_code 就是 rule_template.template_code"）。把校验打在两处既有目录上
//     （mechops_resource_types.name + subtype_defs_json、mechops_rule_templates
//     .template_code），**不新建字典表** —— 新建一张与规则模板 90% 重复的字典，
//     第一个后果就是两边不同步而没人发现。
//  2. **设备类型 13 类闭集也来自目录**（mechops_resource_types 的 seed 行），
//     不写成 Go 常量：目录可由运维新增，写死常量会让"新加一类设备"变成一次
//     代码发版，而这正是不建字典表想避免的事。
//  3. **有向关系绝不自动补反向**（R-36-3）。A→B 与 B→A 各自登记、各有备注与
//     兼容级别 —— 兼容性往往不对称（大功率电源能顶小功率，反过来会烧）。
//  4. **替代推荐的"没有"也要说出来**（R-36-5 原文"不留空白"）：无替代时
//     三个分组是**空数组**而不是 null，并带一句明确的 message。返回 `{}` 会让
//     前端把"没有可行方案"渲染成"还没加载完"。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// spareBindingQtyMax 是单次用量上限。
	//
	// 挡的不是恶意，是"多打一个零"：这个数字会被原样预填进领用单，而一次
	// 维修领 999 个摄像机电源没人会当场发现，直到月底盘点。
	spareBindingQtyMax = 999
	// spareRemarkMax 与 mechops_spare_substitutes.remark 的 size:255 对齐。
	spareRemarkMax = 255
	// spareBindingNoteMax 与 mechops_spare_fault_bindings.note 的 size:255 对齐。
	spareBindingNoteMax = 255
	// faultCodePageSize 是读规则模板目录时的单页大小（Page.Normalize 的上限）。
	faultCodePageSize = 200
	// faultCodeMaxPages 是目录分页的硬上限（200 × 50 = 10000 条规则）。
	//
	// 为什么要有上限：目录读到一半失败时不能"没找到就说这个码不存在"。超过
	// 这个量说明规则模板已经多到不该再逐页扫 —— 那时记一条 warn 并跳过校验，
	// 而不是拒绝一次合法的绑定（拒绝比放行更糟：现场直接登记不了）。
	faultCodeMaxPages = 50
)

// ---------------------------------------------------------------------------
// 入参 / 出参
// ---------------------------------------------------------------------------

// BindingInput 是 POST /spare-parts/{id}/bindings 的请求体。
type BindingInput struct {
	ResourceType string `json:"resource_type"`
	Subtype      string `json:"subtype"`
	FaultCode    string `json:"fault_code"`
	QtyPerRepair int    `json:"qty_per_repair"`
	Note         string `json:"note"`
}

// SubstituteInput 是 POST /spare-parts/{id}/substitutes 的请求体。
type SubstituteInput struct {
	AltPartID     uint64 `json:"alt_part_id"`
	Compatibility string `json:"compatibility"`
	Remark        string `json:"remark"`
}

// SubstitutePatch 是 PATCH /spare-parts/{id}/substitutes/{sid} 的请求体。
//
// `part_id` / `alt_part_id` 用 RawMessage 接住：改方向等于换一条记录（历史
// 上"谁因为什么登记了这条替代"会跟着被改写），所以显式 400 而不是静默忽略。
type SubstitutePatch struct {
	PartID        json.RawMessage `json:"part_id"`
	AltPartID     json.RawMessage `json:"alt_part_id"`
	Compatibility *string         `json:"compatibility"`
	Remark        *string         `json:"remark"`
}

// AlternativeRow 是一条替代候选（含"这个库位还剩几个"）。
type AlternativeRow struct {
	AltPartID     uint64 `json:"alt_part_id"`
	AltPartCode   string `json:"alt_part_code"`
	AltPartName   string `json:"alt_part_name"`
	AltPartUnit   string `json:"alt_part_unit"`
	Compatibility string `json:"compatibility"`
	Remark        string `json:"remark"`
	QtyAtLocation int    `json:"qty_at_location"`
	// Enough = 该库位的数量是否够本次需求。前端要据此把"有货"与"也没货"分开
	// 排，否则一个全都没货的清单看起来像是可行方案。
	Enough bool `json:"enough"`
	// NeedConfirm 是"这一级需要谁点头"（R-36-5：需改造需库管确认后才放行）。
	// 只对 adapted 有值（section_leader）；其余留空 —— 用一个空字符串比给每级
	// 编一个角色名更诚实：完全兼容与仅应急的放行条件不是"某个角色"。
	NeedConfirm string `json:"need_confirm,omitempty"`
	// RequiresReplaceBackDate 只对 emergency 为 true：领用时必须登记预计换回
	// 日期（R-36-4）。字段在这里出现是为了让前端**在选件之前**就知道要填日期，
	// 而不是提交后被 400 弹回来。
	RequiresReplaceBackDate bool `json:"requires_replace_back_date,omitempty"`
	// PartEnabled / PartDiscontinued 是**替代件自己的状态**（QA 提出的观察项）。
	//
	// 它们**不参与过滤**：停用 / 停产的替代件照常推荐 —— R-36-1 的验收原文是
	// "停用/停产的备件**仍可被领用**（消耗存量）"，而替代推荐回答的唯一问题是
	// "这个柜里还有什么能顶"。把它们剔掉会让"库里明明有 5 个能顶的件"变成
	// "无可用替代"。
	//
	// 但前端必须能提示"这个替代件也已停产"（运维据此决定是先顶着用、还是催
	// 采购），所以状态要如实带出来，而不是让前端自己再去查一次主数据。
	PartEnabled      bool `json:"alt_enabled"`
	PartDiscontinued bool `json:"alt_discontinued"`
}

// AlternativeGroups 是三级分组的替代候选。
//
// 三个字段都**必须**是空数组而不是 null（R-36-5"不留空白"）：前端把 undefined
// 与"没有候选"渲染成同一行字，于是"确实没有替代"与"接口出错"长得一样。
type AlternativeGroups struct {
	Full      []AlternativeRow `json:"full"`
	Adapted   []AlternativeRow `json:"adapted"`
	Emergency []AlternativeRow `json:"emergency"`
}

// AlternativesView 是 GET /spare-parts/{id}/alternatives 的响应。
type AlternativesView struct {
	PartID     uint64 `json:"part_id"`
	PartCode   string `json:"part_code"`
	LocationID uint64 `json:"location_id"`
	NeedQty    int    `json:"need_qty"`
	// QtyAtLocation 是**目标件**在该库位的数量（不是全局合计）。
	QtyAtLocation int               `json:"qty_at_location"`
	Sufficient    bool              `json:"sufficient"`
	Groups        AlternativeGroups `json:"groups"`
	// Message 永远非空：够用时说"够"，无替代时说"无可用替代"，都不留空白。
	Message string   `json:"message"`
	Notes   []string `json:"notes,omitempty"`
}

// ---------------------------------------------------------------------------
// 故障绑定
// ---------------------------------------------------------------------------

// CreateFaultBinding 把一件备件绑到「设备类型 + 子类型 + 故障码」。
func (s *Service) CreateFaultBinding(ctx context.Context, sc Scope, partID uint64, in *BindingInput) (*mechops.SpareFaultBinding, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, partID)
	if err != nil {
		return nil, err
	}
	resourceType := strings.TrimSpace(in.ResourceType)
	subtype := strings.TrimSpace(in.Subtype)
	faultCode := strings.TrimSpace(in.FaultCode)
	if resourceType == "" {
		return nil, invalid("resource_type is required（绑定是「这类设备的这个故障该换什么件」，缺类型就无处挂）")
	}
	if faultCode == "" {
		return nil, invalid("fault_code is required（它是规则模板 code，见 GET /v1/mechops/rule-templates）")
	}
	if in.QtyPerRepair <= 0 {
		return nil, invalid("qty_per_repair 必须大于 0（当前 %d）：0 表示这次维修不用换件，"+
			"那就不该有一条绑定；负数没有物理含义", in.QtyPerRepair)
	}
	if in.QtyPerRepair > spareBindingQtyMax {
		return nil, invalid("qty_per_repair 不能超过 %d（当前 %d）：它会被原样预填进领用单，"+
			"多一位数就是多领十倍的件", spareBindingQtyMax, in.QtyPerRepair)
	}
	note := strings.TrimSpace(in.Note)
	if len([]rune(note)) > spareBindingNoteMax {
		return nil, invalid("note 最多 %d 个字符", spareBindingNoteMax)
	}
	if err := s.validateBindingTarget(ctx, resourceType, subtype, faultCode); err != nil {
		return nil, err
	}
	binding := &mechops.SpareFaultBinding{
		SparePartID:  part.ID,
		ResourceType: resourceType,
		Subtype:      subtype,
		FaultCode:    faultCode,
		QtyPerRepair: in.QtyPerRepair,
		Note:         note,
		CreatedBy:    sc.UserID,
	}
	if err := s.dep.SpareMaster.CreateBinding(ctx, binding); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, conflict("同一组「备件 + 设备类型 + 子类型 + 故障码」已经登记过（备件 %s / %s / %q / %q）。"+
				"请直接修改那一条的用量或备注：GET /v1/mechops/spare-parts/%d/bindings 找到它，删掉后重新登记；"+
				"一个故障码可以绑**多件不同的备件**，重复登记同一件才是错的",
				part.PartCode, resourceType, subtype, faultCode, part.ID)
		}
		return nil, err
	}
	return binding, nil
}

// DeleteFaultBinding 解除一条绑定（软删）。
func (s *Service) DeleteFaultBinding(ctx context.Context, sc Scope, partID, bindingID uint64) error {
	if err := s.requireSpareMaster(); err != nil {
		return err
	}
	if partID == 0 || bindingID == 0 {
		return invalid("part id and binding id are required")
	}
	return s.dep.SpareMaster.DeleteBinding(ctx, partID, bindingID)
}

// ListBindings 返回一件备件的全部绑定。
//
// 已停用 / 已停产的备件**照常列出**：R-36-1 说的是"不再出现在故障推荐里"
// （那是 ListBindingsByFault 的过滤），而这一屏是用来维护绑定的，把行藏起来
// 等于让人无法清理一条指向停用件的绑定。
//
// 主数据**已软删**的备件同样列出来（QA 验证发现的缺口）：先 GetPart 再列会让
// `GET /spare-parts/{id}/bindings` 直接 404，而 store 层的注释承诺的是"让维护
// 的人看得见、删得掉"—— 孤儿绑定否则既看不见也删不掉，只能改库。
// 判定顺序是"先列、空才回查主数据"：常见路径仍然只有一次查询。
func (s *Service) ListBindings(ctx context.Context, sc Scope, partID uint64) ([]BindingRow, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if partID == 0 {
		return nil, invalid("spare part id is required")
	}
	rows, err := s.dep.SpareMaster.ListBindings(ctx, partID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		// 没有绑定：要么这件备件真的没有绑定（200 + 空），要么 id 根本不存在
		// （404）。用一次点查把两者分开 —— 给一个不存在的 id 回空列表，会让
		// 前端以为"这件备件存在但没配绑定"。
		if _, perr := s.dep.SpareMaster.GetPart(ctx, partID); perr != nil {
			return nil, perr
		}
		return []BindingRow{}, nil
	}
	return rows, nil
}

// ListBindingsByFault 是工单详情的推荐清单（按故障码反查该换哪些件）。
//
// **停用 / 停产 / 已软删的备件在这里被过滤掉**（R-36-1 + R-8 的三态语义）：
// 这条路径的唯一用途是"推荐"，而推荐一个不再有效的主数据等于引导现场去领一件
// 已经下线（甚至按 id 已指认不到）的件。行仍在绑定表里（列表页照常可见），
// 只是不推荐。
func (s *Service) ListBindingsByFault(ctx context.Context, sc Scope, q FaultQuery) ([]BindingRow, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	q.ResourceType = strings.TrimSpace(q.ResourceType)
	q.Subtype = strings.TrimSpace(q.Subtype)
	q.FaultCode = strings.TrimSpace(q.FaultCode)
	if q.ResourceType == "" || q.FaultCode == "" {
		return nil, invalid("resource_type 与 fault_code 都是必填：工单详情按「设备类型 + 故障码」反查该换哪些件，" +
			"缺任一项就只能全表扫（GET /v1/mechops/fault-bindings?resource_type=camera&fault_code=camera_offline）")
	}
	rows, err := s.dep.SpareMaster.ListBindingsByFault(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]BindingRow, 0, len(rows))
	for _, row := range rows {
		// 三个条件缺一不可：软删 = "不可再被引用"，停用 = "不再是有效主数据"，
		// 停产 = "不再采购"。三者都不该进推荐，但**只有软删**会让 GetPart 404
		// —— 另两个仍可被领用（R-36-1"仍可被领用"）。
		if row.PartDeleted || !row.PartEnabled || row.PartDiscontinued {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// validateBindingTarget 校验三处闭集：设备类型、子类型、故障码。
//
// 三个校验的顺序即"先大后小"：类型不对时报类型，类型对了才谈子类型与故障码。
// 一次性把三个都报出来会让人分不清是该改类型还是该改故障码。
func (s *Service) validateBindingTarget(ctx context.Context, resourceType, subtype, faultCode string) error {
	if s.dep.Types == nil {
		// 类型目录没装配 = 装配缺陷（501），**不是**"这个类型不存在"（400）。
		// 报 400 会让调用方去改一个本来正确的值。
		return fmt.Errorf("%w: mechops.types_not_wired", errs.ErrNotWiredYet)
	}
	typ, err := s.dep.Types.GetType(ctx, resourceType)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return invalid("resource_type %q 不在设备类型目录里（GET /v1/mechops/resource-types）。"+
				"请从目录里的 13 类中挑一个，或先由管理员在类型目录里新增这一类", resourceType)
		}
		return err
	}
	if subtype != "" {
		// 子类型闭集来自该类型自己的 subtype_defs_json（不是全局表）。
		// 解析失败时**放行**：一个坏掉的 JSON 不该让绑定登记不了，而子类型只是
		// "更细的筛选"，放行不会产生错误数据（类型与故障码已经校验过）。
		var defs []string
		if err := json.Unmarshal([]byte(typ.SubtypeDefsJSON), &defs); err == nil && len(defs) > 0 {
			if !containsString(defs, subtype) {
				return invalid("subtype %q 不是设备类型 %q 声明过的子类型（该类型可选：%s）。"+
					"若这个子类型确实存在，请先在类型目录里补上", subtype, resourceType, strings.Join(defs, " / "))
			}
		}
	}
	if err := s.validateFaultCode(ctx, faultCode); err != nil {
		return err
	}
	return nil
}

// validateFaultCode 校验故障码在本仓的"故障字典"里 —— 即规则模板 code。
//
// 为什么必须逐页扫而不是 `GetRuleTemplateByCode`：本域的 AlertRepo 只有按 id
// 点查与按 (类型, 级别) 列表，没有按 code 点查的方法。为此给 AlertRepo 加一个
// 方法会动 T-19/T-20 的端口（它们与备件线没有关系）；而模板是十三级的目录，
// 分页扫一遍是最小改动。
func (s *Service) validateFaultCode(ctx context.Context, faultCode string) error {
	if s.dep.Alerts == nil {
		return fmt.Errorf("%w: mechops.alerts_not_wired", errs.ErrNotWiredYet)
	}
	codes := make([]string, 0, 16)
	found := false
	// 扫完了（不是"扫到上限被迫停"）才允许下"这个码不存在"的结论 —— 两者的
	// 区别就是 exhaustive 这一个布尔值。少了它，规则模板一旦超过一页就会把
	// 所有合法的故障码判成 400。
	exhaustive := false
	for page := 1; page <= faultCodeMaxPages; page++ {
		rows, total, err := s.dep.Alerts.ListRuleTemplates(ctx, Page{Page: page, PageSize: faultCodePageSize}, "", "")
		if err != nil {
			return err
		}
		for _, t := range rows {
			if t == nil {
				continue
			}
			codes = append(codes, t.TemplateCode)
			if t.TemplateCode == faultCode {
				found = true
			}
		}
		if found {
			return nil
		}
		if len(rows) == 0 || int64(len(codes)) >= total {
			exhaustive = true
			break
		}
	}
	if !exhaustive {
		// 规则模板多到扫不动：**放行并留痕**。拒绝一次合法的绑定比放过一个
		// 未登记的故障码更糟 —— 前者让现场当场做不了事，后者只影响一条推荐。
		s.log.Warn("mechops: fault code catalog too large, skipping binding validation",
			"fault_code", faultCode, "scanned", len(codes), "pages", faultCodeMaxPages)
		return nil
	}
	sort.Strings(codes)
	return invalid("fault_code %q 不在故障字典里。本仓的故障字典就是规则模板 code（共 %d 条），"+
		"可用 GET /v1/mechops/rule-templates 查，例如：%s",
		faultCode, len(codes), strings.Join(codes, " / "))
}

// ---------------------------------------------------------------------------
// 替代关系
// ---------------------------------------------------------------------------

// CreateSubstitute 登记一条有向替代关系（A 缺件时可用 B）。
//
// 存储层只插一行：**不会**因为登记了 A→B 就产生 B→A（R-36-3）。想两头都顶
// 的人必须各自登记一条，各自写备注与级别 —— 兼容性往往不对称。
func (s *Service) CreateSubstitute(ctx context.Context, sc Scope, partID uint64, in *SubstituteInput) (*mechops.SpareSubstitute, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, invalid("request body is required")
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, partID)
	if err != nil {
		return nil, err
	}
	if in.AltPartID == 0 {
		return nil, invalid("alt_part_id is required")
	}
	if in.AltPartID == part.ID {
		return nil, invalid("备件不能替代自己（part_id == alt_part_id == %d）：自替代不表达任何信息，"+
			"而它会在替代推荐里产生一条永远「够用」的假候选", part.ID)
	}
	compat, err := normalizeCompatibility(in.Compatibility)
	if err != nil {
		return nil, err
	}
	remark := strings.TrimSpace(in.Remark)
	if remark == "" {
		return nil, invalid("remark 是必填：替代关系是现场敢不敢装的依据，" +
			"一条没有理由的「可以替代」在事后追责时等于没登记（例如「同厂 12V/2A，接头一致，已验证」）")
	}
	if len([]rune(remark)) > spareRemarkMax {
		return nil, invalid("remark 最多 %d 个字符", spareRemarkMax)
	}
	alt, err := s.dep.SpareMaster.GetPart(ctx, in.AltPartID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			// 替代件是**请求体的一部分**，不是被寻址的资源 → 400 而不是 404。
			// 404 会让前端以为"这条替代关系没了"。
			return nil, invalid("alt_part_id %d 不存在（或已被删除）。请先用 GET /v1/mechops/spare-parts 找到要替代的备件", in.AltPartID)
		}
		return nil, err
	}
	sub := &mechops.SpareSubstitute{
		PartID:        part.ID,
		AltPartID:     alt.ID,
		Compatibility: compat,
		Remark:        remark,
		CreatedBy:     sc.UserID,
	}
	if err := s.dep.SpareMaster.CreateSubstitute(ctx, sub); err != nil {
		if errors.Is(err, errs.ErrConflict) {
			return nil, conflict("同向替代 %s → %s 已经登记过（级别与备注不复用、不覆盖）。"+
				"请改那一条：PATCH /v1/mechops/spare-parts/%d/substitutes/{id}；"+
				"若你要的是反方向（%s → %s），那需要单独登记一条",
				part.PartCode, alt.PartCode, part.ID, alt.PartCode, part.PartCode)
		}
		return nil, err
	}
	return sub, nil
}

// UpdateSubstitute 改兼容级别与备注（方向不可改）。
func (s *Service) UpdateSubstitute(ctx context.Context, sc Scope, partID, subID uint64, patch SubstitutePatch) (*mechops.SpareSubstitute, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if hasJSONKey(patch.PartID) || hasJSONKey(patch.AltPartID) {
		return nil, invalid("替代关系的方向不能修改（part_id / alt_part_id 不在 PATCH 白名单里）：" +
			"改方向等于换一条记录，而历史上「谁因为什么登记了这条替代」会跟着被改写。" +
			"要换方向请 DELETE 这条再 POST 一条新的")
	}
	sub, err := s.dep.SpareMaster.GetSubstitute(ctx, partID, subID)
	if err != nil {
		return nil, err
	}
	if patch.Compatibility != nil {
		compat, err := normalizeCompatibility(*patch.Compatibility)
		if err != nil {
			return nil, err
		}
		sub.Compatibility = compat
	}
	if patch.Remark != nil {
		remark := strings.TrimSpace(*patch.Remark)
		if remark == "" {
			return nil, invalid("remark 不能改成空：它是这条替代关系唯一的理由记录")
		}
		if len([]rune(remark)) > spareRemarkMax {
			return nil, invalid("remark 最多 %d 个字符", spareRemarkMax)
		}
		sub.Remark = remark
	}
	if err := s.dep.SpareMaster.UpdateSubstitute(ctx, sub); err != nil {
		return nil, err
	}
	return sub, nil
}

// DeleteSubstitute 撤销一条替代关系（软删）。
func (s *Service) DeleteSubstitute(ctx context.Context, sc Scope, partID, subID uint64) error {
	if err := s.requireSpareMaster(); err != nil {
		return err
	}
	if partID == 0 || subID == 0 {
		return invalid("part id and substitute id are required")
	}
	return s.dep.SpareMaster.DeleteSubstitute(ctx, partID, subID)
}

// ListSubstitutes 按方向列出替代关系。
//
// direction 缺省 = out（"这件备件能由谁顶"），因为这是 alternatives 与工单详情
// 都在用的方向；in 是维护视角的补充（"这件备件能顶哪些件"）。
//
// 主数据已软删的备件同样能列出它的关系（与 ListBindings 同一理由：孤儿关系
// 必须看得见才删得掉，QA 验证发现的缺口）。判定顺序同样是"先列、空才回查"。
func (s *Service) ListSubstitutes(ctx context.Context, sc Scope, partID uint64, direction string) ([]SubstituteRow, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	direction = strings.TrimSpace(strings.ToLower(direction))
	if direction == "" {
		direction = DirectionOut
	}
	if !IsValidDirection(direction) {
		return nil, invalid("direction %q 不在闭集里（%s / %s）：out = 这件备件能由谁顶，in = 这件备件能顶哪些件",
			direction, DirectionOut, DirectionIn)
	}
	if partID == 0 {
		return nil, invalid("spare part id is required")
	}
	rows, err := s.dep.SpareMaster.ListSubstitutes(ctx, partID, direction)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		if _, perr := s.dep.SpareMaster.GetPart(ctx, partID); perr != nil {
			return nil, perr
		}
		return []SubstituteRow{}, nil
	}
	return rows, nil
}

// ListAlternatives 是缺件时的替代推荐（R-36-5）。
//
// 语义上是"目标件在该库位**够不够**"，所以 location_id 是必填：没有库位的
// 替代清单回答不了"这个柜还有没有"，而跨库位求和会把别处的库存算成本站有货 ——
// 现场照着走过去也拿不到件。这是本端点唯一不能"善意降级"的输入。
//
// 分级排序（full → adapted → emergency）来自兼容级别的语义（R-36-4），组内再按
// 「有货优先 → 数量多的优先 → 编码」排：同组里先给人能立刻拿到的那几个。
func (s *Service) ListAlternatives(ctx context.Context, sc Scope, partID, locationID uint64, needQty int) (*AlternativesView, error) {
	if err := s.requireSpareMaster(); err != nil {
		return nil, err
	}
	if locationID == 0 {
		return nil, invalid("location_id is required：替代推荐要回答的是「这个库位还有没有」，"+
			"没有库位就只能给关系清单（用 GET /v1/mechops/spare-parts/%d/substitutes）", partID)
	}
	part, err := s.dep.SpareMaster.GetPart(ctx, partID)
	if err != nil {
		return nil, err
	}
	if _, err := s.dep.SpareMaster.GetLocation(ctx, locationID); err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, invalid("location_id %d 不存在（或已停用删除）。请用 GET /v1/mechops/stock-locations 确认库位", locationID)
		}
		return nil, err
	}
	view := &AlternativesView{
		PartID:     part.ID,
		PartCode:   part.PartCode,
		LocationID: locationID,
		NeedQty:    needQty,
		Groups: AlternativeGroups{
			// 三个分组**预置为空切片**：R-36-5 要求"无替代不留空白"，
			// 而 nil 切片会序列化成 null。
			Full:      []AlternativeRow{},
			Adapted:   []AlternativeRow{},
			Emergency: []AlternativeRow{},
		},
	}
	if needQty <= 0 {
		// 缺省按 1 个算，并把这件事写进 notes：静默按 1 算会让"要 5 个"
		// 的调用方以为接口认可了他的数量。
		needQty = 1
		view.NeedQty = needQty
		view.Notes = append(view.Notes,
			"未提供 qty（或 qty<=0），本次按 1 个计算够不够；要判断「够不够 5 个」请显式传 qty=5")
	}
	subs, err := s.dep.SpareMaster.ListSubstitutes(ctx, partID, DirectionOut)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(subs)+1)
	ids = append(ids, part.ID)
	for _, sub := range subs {
		ids = append(ids, sub.AltPartID)
	}
	qty, err := s.dep.SpareMaster.PartQtyAt(ctx, locationID, ids)
	if err != nil {
		return nil, err
	}
	view.QtyAtLocation = qty[part.ID]
	if view.QtyAtLocation >= needQty {
		view.Sufficient = true
		view.Message = fmt.Sprintf("目标备件 %s 在该库位有 %d 个，够本次的 %d 个，不需要替代",
			part.PartCode, view.QtyAtLocation, needQty)
		return view, nil
	}
	if len(subs) == 0 {
		// 明确说出来（R-36-5 原文"无替代→明确显示无可用替代，不留空白"）。
		view.Message = fmt.Sprintf("无可用替代：%s 在该库位只有 %d 个（需要 %d 个），且没有登记任何替代关系。"+
			"下一步：向中心库发起补货，或由库管登记一条替代关系（POST /v1/mechops/spare-parts/%d/substitutes）",
			part.PartCode, view.QtyAtLocation, needQty, part.ID)
		return view, nil
	}
	enoughAny := false
	skippedDeleted := 0
	for _, sub := range subs {
		// 已**软删**的替代件必须排除（QA 验证发现的缺口）：它的 id 在 GetPart
		// 上是 404、在领用侧无法指认，推荐它等于把现场送到一个必然报错的路径上。
		//
		// 反过来，**停用 / 停产**的替代件**照常推荐** —— 这是刻意的，与绑定推荐
		// 的处理相反：R-36-1 说的是"不再进补货建议与故障推荐"（这两条都指向
		// "将来要买什么"），而替代推荐的唯一问题是"这个柜里还有什么能用"。
		// 停用/停产的件**仍可被领用（消耗存量）**是 R-36-1 的验收原文，把它从
		// 缺件方案里剔除，会让"库里明明有 5 个能顶的件"变成"无可用替代"。
		if sub.AltDeleted {
			skippedDeleted++
			continue
		}
		row := AlternativeRow{
			AltPartID:     sub.AltPartID,
			AltPartCode:   sub.AltPartCode,
			AltPartName:   sub.AltPartName,
			AltPartUnit:   sub.AltPartUnit,
			Compatibility: sub.Compatibility,
			Remark:        sub.Remark,
			QtyAtLocation: qty[sub.AltPartID],
			// 只带状态、不参与过滤（见 AlternativeRow 的字段说明）。
			PartEnabled:      sub.AltEnabled,
			PartDiscontinued: sub.AltDiscontinued,
		}
		row.Enough = row.QtyAtLocation >= needQty
		if row.Enough {
			enoughAny = true
		}
		switch sub.Compatibility {
		case mechops.CompatibilityFull:
			view.Groups.Full = append(view.Groups.Full, row)
		case mechops.CompatibilityAdapted:
			row.NeedConfirm = "section_leader"
			view.Groups.Adapted = append(view.Groups.Adapted, row)
		case mechops.CompatibilityEmergency:
			// R-36-4：仅应急的替代被实际领用时必须登记预计换回日期。
			// 这里先把它标出来，领用侧的强制校验属 T-37。
			row.RequiresReplaceBackDate = true
			view.Groups.Emergency = append(view.Groups.Emergency, row)
		default:
			// 未知级别只可能来自脏数据（写路径已校验闭集）。放到 emergency 组
			// 而不是丢掉：丢掉等于"这条替代关系不存在"，而它其实存在、只是
			// 级别不可信 —— 后者必须让人看见并去修。
			row.NeedConfirm = "section_leader"
			row.RequiresReplaceBackDate = true
			view.Groups.Emergency = append(view.Groups.Emergency, row)
		}
	}
	sortAlternatives(view.Groups.Full)
	sortAlternatives(view.Groups.Adapted)
	sortAlternatives(view.Groups.Emergency)
	visible := len(view.Groups.Full) + len(view.Groups.Adapted) + len(view.Groups.Emergency)
	if visible == 0 && skippedDeleted > 0 {
		// 登记的替代关系全都指向已软删的备件：这与"没有登记任何替代"是两件事，
		// 必须分开说 —— 否则运维会去新建一条本来就存在的登记。
		view.Message = fmt.Sprintf("无可用替代：%s 在该库位只有 %d 个（需要 %d 个）；"+
			"已登记的 %d 条替代关系指向的备件都已被删除，请先清理这些关系或重新登记（GET /v1/mechops/spare-parts/%d/substitutes）",
			part.PartCode, view.QtyAtLocation, needQty, skippedDeleted, part.ID)
		return view, nil
	}
	if enoughAny {
		view.Message = fmt.Sprintf("%s 在该库位只有 %d 个（需要 %d 个）；"+
			"下方按「完全兼容 → 需改造 → 仅应急」列出可用替代，请优先选同一分组里靠前的那几个",
			part.PartCode, view.QtyAtLocation, needQty)
	} else {
		view.Message = fmt.Sprintf("%s 在该库位只有 %d 个（需要 %d 个），且已登记的替代件在该库位也不足。"+
			"下一步：向中心库发起补货；应急时可选用「仅应急」的替代，但必须登记预计换回日期",
			part.PartCode, view.QtyAtLocation, needQty)
	}
	return view, nil
}

// sortAlternatives 组内排序：有货 → 数量多 → 编码（最后一级是为了让两次请求
// 的顺序稳定，前端表格不会刷新一次跳一次）。
func sortAlternatives(rows []AlternativeRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Enough != rows[j].Enough {
			return rows[i].Enough
		}
		if rows[i].QtyAtLocation != rows[j].QtyAtLocation {
			return rows[i].QtyAtLocation > rows[j].QtyAtLocation
		}
		if rows[i].AltPartCode != rows[j].AltPartCode {
			return rows[i].AltPartCode < rows[j].AltPartCode
		}
		return rows[i].AltPartID < rows[j].AltPartID
	})
}

// normalizeCompatibility 校验并归一兼容级别。
//
// 空串**不**默认成 full：登记一条替代关系时必须说出它到底有多兼容，而"没说"
// 与"完全兼容"在业务上是两个答案（后者意味着"可以直接装，保修不受影响"）。
func normalizeCompatibility(raw string) (string, error) {
	v := strings.TrimSpace(strings.ToLower(raw))
	if v == "" {
		return "", invalid("compatibility is required（闭集：%s）。"+
			"它决定现场能不能直接用：完全兼容可自助确认，需改造要班组长点头，仅应急必须登记换回日期",
			strings.Join(mechops.AllCompatibilities(), " / "))
	}
	// PRD-001 FR-506 的用词是 partial（中间档）；历史接口/数据用的是 adapted。
	// 写入口接受两个拼写并统一存成 adapted —— 读侧与既有数据不需要任何迁移，
	// 输出的 compatibility 永远是规范值（adapted），避免同一语义两种口径。
	canonical, ok := mechops.CanonicalCompatibility(v)
	if !ok {
		return "", invalid("compatibility %q 不在闭集里（%s；同义别名 %q 会归一为 %s）",
			raw, strings.Join(mechops.AllCompatibilities(), " / "),
			mechops.CompatibilityPartialAlias, mechops.CompatibilityAdapted)
	}
	return canonical, nil
}
