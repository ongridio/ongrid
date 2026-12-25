package mechops

// ---------------------------------------------------------------------------
// FR-108 / FR-109 省标编码与编码申请审批的**纯逻辑**
//
// 本文件不依赖 store、不依赖 HTTP、不碰数据库：所有判定都是"给同样的输入，
// 得同样的答案"的纯函数，因此可以整表驱动测（code_request_rule_test.go）。
//
// 三条设计约束：
//
//  1. **口径集中一处**。主码正则、状态迁移表、字典闭集、超时阈值、std_status
//     映射全在这里。S0 评审对 Q16 / Q17 / Q70 改判时只改本文件顶部，别处不用动
//     —— 设计文档 §11 的每一行"默认建议"都对应这里的一个常量。
//  2. **建议稿要能一眼看出来**。凡是"建议稿（待确认）"的取值（Q70 的 2 个自然
//     日）在常量注释里写明，且不作为任何硬断言的一部分。
//  3. **不预埋没定稿的分支**（项目既有纪律）：状态机只有 5 态，没有
//     "reviewing" / "partial" 之类的中间态。
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 一、常量（口径的唯一出处）
// ---------------------------------------------------------------------------

const (
	// ProvinceCodePattern 是省标主码格式（PD-02）：
	// `{system}-{equ_code}-{equ_position_code}-{seq4}`，例如
	// `XT5-SB010-ST-T01-0001`。
	//
	// **过渡期已确认口径（2026-12-18，见 docs/16）**：校验用**并集**，即本常量，
	// `ValidateProvinceCode` 用的是它；前端镜像 web/src/api/mechops.ts 的
	// PROVINCE_CODE_PATTERN 已同式，两边都不要动。
	//
	// ⚠️ 与 Q16 原始建议的**唯一差异**（必须记在这里，别再抄一份到别处）：
	// 建议/目标形态的位置码段是省标 AZ 位置码，而本仓库的待赋码字典（附录 B，
	// 与演示工程 app/src/store/seedCode.ts 逐条一致）用的是站点编码形态
	// `ST-C01 / ST-01 / ST-T01`；演示工程自己的 RESOURCE_CODE_PATTERN 也是
	// `[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*`。两者不一致时，若直接切到 AZ-only，
	// 种子字典产出的主码会**过不了自己的格式校验**（列表里 format_ok 全 false）。
	//
	// 因此这里有两条常量：
	//   - ProvinceCodeAzig6Pattern 是**未来收紧目标形态**：位置段是 `AZ` + **4 位
	//     数字**（共 6 个字符，含 `AZ`；常量名保留 Azig6 指的是含 `AZ` 的总长度）。
	//     依据省标原文「AZ + 2 位一级 + 1 位二级 + 1 位三级（共 6 位，硬性）」
	//     与其示例 AZ0114 / AZ0599 —— 2026-12-19 的 RFC Q-01 裁定确认为 **4 位
	//     数字**（旧表述把位数当成 6 位数字 = 8 字符，与原文自相矛盾，已订正）。
	//     当前不被校验引用，只作为口径锚点保留；
	//   - ProvinceCodePattern 是**并集**（alnum 段天然覆盖 AZ0114 这类目标码），
	//     校验函数 ValidateProvinceCode 用的是它。
	//
	// 收紧（切到 AZ-only）的前置条件见 docs/16 §2.4：C1 位置码字典出 AZ6 位版本
	// 并停用 `ST-xx` → C2 T-66b 全量重赋完成 → C3 标签重打 / 过渡期结束。不设
	// 截止日期。到那时要改的仍然只有这两行 —— 判据集中在此处的意义就是"改一处"。
	ProvinceCodeAzig6Pattern = `^(?:XT[1-5]|XT9)-SB\d{3}-AZ\d{4}-\d{4}$`
	ProvinceCodePattern      = `^(?:XT[1-5]|XT9)-SB\d{3}-[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*-\d{4}$`

	// PendingCodePrefix 是"待赋码"占位主码前缀。占位码**绝不匹配**
	// ProvinceCodePattern —— 这是 R-109-4 的结构性保证：草稿资源不可能被
	// 任何按省标码格式做的校验当成"已赋码"。
	PendingCodePrefix = "PENDING-"

	// ApprovalTimeoutWorkdays 是审批超时阈值（R-109-9，**建议稿 Q70**）。
	//
	// 单位是"自然日"（24h），不跳过周末/节假日：演示工程
	// domain/codeRequest.ts 的 APPROVAL_TIMEOUT_MS = 2 * 24h 也是这个口径，
	// 而 Q70 未冻结前两边必须一致 —— 否则同一个"超时"徽标在 PC 与 H5 上
	// 会差一天。常数名保留 Workdays 是因为 PRD 原文用的是"工作日"，裁定后
	// 改这里（含是否跳过周末）即可。
	ApprovalTimeoutWorkdays = 2

	// MaxRequestQty 是一张申请单最多申请的数量（契约）。
	MaxRequestQty = 50

	// MaxCodeSeq 是 seq4 的上限：四位十进制。
	MaxCodeSeq = 9999

	// MaxPurposeLen / MaxRejectReasonLen / MaxRemarkLen 是三个自由文本的长度上限，
	// 与 建表时的 size:512 对齐（超长 → 400，而不是让 MySQL 报 1406 后 500）。
	MaxPurposeLen      = 512
	MaxRejectReasonLen = 512
	MaxRemarkLen       = 512
)

// 省标编码的四个取值（主码三段各自的形状）。
const (
	// SystemCodePrefix 是系统码前缀（XT1~XT5 / XT9）。
	SystemCodePrefix = "XT"
	// SystemCodeOther 是"其他"（XT9）：闭集里的最后一个，不在 XT1~XT5 的连续段里
	// —— 这就是为什么 ValidSystemCode 是查表而不是范围判断。
	SystemCodeOther = "XT9"
)

// 闭集正则（编译一次，编译失败会 panic —— 这些是字面量，任何语法错都是代码错）。
var (
	provinceCodeRe  = regexp.MustCompile(ProvinceCodePattern)
	pendingCodeRe   = regexp.MustCompile(`^PENDING-[A-Za-z0-9-]+-\d{2}$`)
	equNameCodeRe   = regexp.MustCompile(`^SB\d{3}$`)
	equPositionRe   = regexp.MustCompile(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$`)
	genericDictRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	codeSeqTailRe   = regexp.MustCompile(`^\d{4}$`)
	equPositionMaxL = 16
	// EquPositionMaxLen 是 equ_position 码的长度上限（导出给 biz/store 的校验与
	// 测试共用；原来只在 equ_position 那条正则里出现，T-66c 的 bad_site_code
	// 判定要报"几个字符超了几个"，所以留一个名字）。
	EquPositionMaxLen = equPositionMaxL
)

// SystemCodes 返回系统码闭集（XT1~XT5 为业务系统，XT9 为"其他"）。
//
// 返回副本：这是闭集，调用方拿到后只该读。原表被就地改掉会让"闭集"这个词
// 在下一个调用点变成谎话。
func SystemCodes() []string {
	return []string{"XT1", "XT2", "XT3", "XT4", "XT5", SystemCodeOther}
}

// SystemCodeLabels 是系统码的中文名（与演示工程的 SYSTEM_CODE_LABELS 一致）。
func SystemCodeLabels() map[string]string {
	return map[string]string{
		"XT1":           "监控",
		"XT2":           "收费",
		"XT3":           "通信",
		"XT4":           "供配电",
		"XT5":           "隧道机电",
		SystemCodeOther: "其他",
	}
}

// ValidSystemCode 判断 s 是否属于系统码闭集。
func ValidSystemCode(s string) bool {
	for _, v := range SystemCodes() {
		if v == s {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 二、申请单状态机（R-109-1）
// ---------------------------------------------------------------------------

// 编码申请单的五态闭集。
//
// draft（草稿）/ submitted（待审批）/ approved（已赋码）/ rejected（已驳回）/
// cancelled（已取消）。approved 与 cancelled 是终态。
const (
	CodeRequestDraft     = "draft"
	CodeRequestSubmitted = "submitted"
	CodeRequestApproved  = "approved"
	CodeRequestRejected  = "rejected"
	CodeRequestCancelled = "cancelled"
)

// codeRequestTransitions 是迁移表（数据，不是代码：加一态就加一行）。
var codeRequestTransitions = map[string][]string{
	CodeRequestDraft:     {CodeRequestSubmitted, CodeRequestCancelled},
	CodeRequestSubmitted: {CodeRequestApproved, CodeRequestRejected, CodeRequestCancelled},
	CodeRequestRejected:  {CodeRequestSubmitted, CodeRequestCancelled},
	CodeRequestApproved:  {},
	CodeRequestCancelled: {},
}

// AllCodeRequestStatuses 返回五态闭集（列表筛选与 400 报错文案共用）。
func AllCodeRequestStatuses() []string {
	return []string{
		CodeRequestDraft, CodeRequestSubmitted, CodeRequestApproved,
		CodeRequestRejected, CodeRequestCancelled,
	}
}

// IsValidCodeRequestStatus 判断 s 是否属于五态闭集。
//
// 非法取值一律拒绝而不是"当不过滤"：拼错的 status 静默变成"看全部"，
// 调用方会以为自己在看草稿箱（同 IsKnowledgeStatus 的既有裁定）。
func IsValidCodeRequestStatus(s string) bool {
	_, ok := codeRequestTransitions[s]
	return ok
}

// CanTransitionCodeRequest 判断 from → to 是否合法。
//
// 自环（from == to）**不**合法：这个状态机里每个动作都伴随副作用（建草稿 /
// 赋码 / 删草稿），重放一次等于重做一次副作用。幂等由"先判状态再执行"保证，
// 不靠把自环定义成合法。
func CanTransitionCodeRequest(from, to string) bool {
	for _, v := range codeRequestTransitions[from] {
		if v == to {
			return true
		}
	}
	return false
}

// CodeRequestNextStates 返回 from 的全部合法下一态（409 的 data.allowed 用它）。
func CodeRequestNextStates(from string) []string {
	out := make([]string, 0, len(codeRequestTransitions[from]))
	out = append(out, codeRequestTransitions[from]...)
	return out
}

// CodeRequestStatusesLeadingTo 返回"能迁移到 to 的全部状态"（按 AllCodeRequestStatuses
// 的固定顺序，方便断言与日志）。
//
// 它是状态机的**反向投影**：store 侧的 CAS 谓词要一份"允许从哪些状态出发"的
// 名单，而那份名单不能手写第二份 —— 手写迟早与上面这张表漂开，症状是某个状态
// 忽然不能取消了。所以 biz 算出来传给 store（`CancelCodeRequestAtomic` /
// `UpdateCodeRequestIfStatus` 的 allowedFrom）。
func CodeRequestStatusesLeadingTo(to string) []string {
	out := make([]string, 0, len(codeRequestTransitions))
	for _, from := range AllCodeRequestStatuses() {
		if CanTransitionCodeRequest(from, to) {
			out = append(out, from)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 三、主码 / 占位码
// ---------------------------------------------------------------------------

// ValidateProvinceCode 判断 code 是否符合省标主码格式（见 ProvinceCodePattern）。
func ValidateProvinceCode(code string) bool {
	return provinceCodeRe.MatchString(strings.TrimSpace(code))
}

// PendingCodeOf 生成第 idx 条（1 起）待赋码占位主码：`PENDING-{requestNo}-{NN}`。
//
// NN 两位起、不够补零，序号与申请单内第几条草稿一一对应 —— 它必须在整单内
// 唯一（uk_res_code 兜底）且**与主码格式不相交**（R-109-4 的结构性保证）。
func PendingCodeOf(requestNo string, idx int) string {
	return fmt.Sprintf("%s%s-%02d", PendingCodePrefix, requestNo, idx)
}

// IsPendingCode 判断 code 是不是待赋码占位主码。
func IsPendingCode(code string) bool {
	return pendingCodeRe.MatchString(strings.TrimSpace(code))
}

// IsCodeApproved 判断一条资源是否已获赋码（R-109-4 的判据）。
//
// **空串等于 approved**：加这一列之前的所有存量行读出来是空串（旧库 AutoMigrate
// 补列时是 NOT NULL DEFAULT 'approved'，但测试/迁移路径上仍可能出现空串），
// 把空串当好"未审批"会把整个存量台账判成草稿 —— 一次静默的全量回归。
func IsCodeApproved(r *mechops.Resource) bool {
	if r == nil {
		return true
	}
	if r.CodeState == "" {
		return true
	}
	return r.CodeState == CodeStateApproved
}

// codeRequestIDOf 取出资源上的申请单 id（nil → 0）。
//
// 三个 pending 守卫都要把 request_id 报给前端（"等哪张单"），而 CodeRequestID
// 是可空列 —— 空值不 panic、报 0，前端据此显示"未关联申请单"而不是崩掉。
//
// 导出为 CodeRequestIDOf 是因为 handler（贴标打印那条守卫）也要报同一个值：
// 两处各写一份 nil 判断，迟早在某一处漏掉判空。
func codeRequestIDOf(r *mechops.Resource) uint64 { return CodeRequestIDOf(r) }

// CodeRequestIDOf 是 codeRequestIDOf 的导出版（见上）。
func CodeRequestIDOf(r *mechops.Resource) uint64 {
	if r == nil || r.CodeRequestID == nil {
		return 0
	}
	return *r.CodeRequestID
}

// 赋码状态闭集（只有两态：待审批占位 / 已赋码）。
const (
	// CodeStatePending 待审批赋码：resource_code 是 PENDING- 占位码。
	CodeStatePending = "pending"
	// CodeStateApproved 已赋码（缺省值，存量与新普通新增都是它）。
	CodeStateApproved = "approved"
)

// NextSeq4 由"当前同前缀最大序号"算出下一个序号（R-109-2）。
//
// 超过 9999 返回 400（errs.ErrInvalid）：四位定长装不下就**拒绝**，绝不静默
// 绕回 0001 —— 绕回会让两个不同设备拿到同一个主码，而那正是省标码要避免的事。
func NextSeq4(maxSeq int) (int, error) {
	if maxSeq < 0 {
		maxSeq = 0
	}
	next := maxSeq + 1
	if next > MaxCodeSeq {
		return 0, fmt.Errorf("%w: 省标主码序号已用尽（同前缀已到 %d，上限 %d），该号段没有可用序号",
			errs.ErrInvalid, MaxCodeSeq, MaxCodeSeq)
	}
	return next, nil
}

// CodeSeqOf 从一条主码里取出 seq4（非本格式返回 0, false）。
//
// store 的 MaxResourceCodeSeq 用它扫描同前缀的既有码：**必须精确匹配四位数
// 尾部**，否则 `…-0001A` 这类脏数据会被解析成 1 而把序号判小。
func CodeSeqOf(prefix, code string) (int, bool) {
	if prefix == "" || !strings.HasPrefix(code, prefix) {
		return 0, false
	}
	tail := strings.TrimPrefix(code, prefix)
	if !codeSeqTailRe.MatchString(tail) {
		return 0, false
	}
	n := int(tail[0]-'0')*1000 + int(tail[1]-'0')*100 +
		int(tail[2]-'0')*10 + int(tail[3]-'0')
	return n, true
}

// ---------------------------------------------------------------------------
// 四、审批超时（R-109-9，建议稿 Q70）
// ---------------------------------------------------------------------------

// IsApprovalOverdue 判断一张申请单是否已超过审批时限。
//
// 只有 submitted 且 submitted_at 非空才可能超时：草稿没有"等审批"这回事，
// 已通过/已驳回/已取消的单已经离开了待办队列，给它们挂"待审批超时"徽标
// 只会制造噪声。
func IsApprovalOverdue(submittedAt *time.Time, now time.Time) bool {
	if submittedAt == nil || submittedAt.IsZero() {
		return false
	}
	return now.Sub(*submittedAt) > time.Duration(ApprovalTimeoutWorkdays)*24*time.Hour
}

// ---------------------------------------------------------------------------
// 五、字典（R-109-6 / Q17 建议稿）
// ---------------------------------------------------------------------------

// 字典类型五值闭集（与演示工程 domain/types.ts 的 CodeDictType 一致）。
const (
	DictTypeEquName     = "equ_name"     // 设备名称码（SBxxx）
	DictTypeEquPosition = "equ_position" // 安装位置码（站点/桩号编码）
	DictTypeComponent   = "component"    // 部件码
	DictTypeAttribute   = "attribute"    // 属性码
	DictTypeCoreParam   = "core_param"   // 核心参数码
)

// AllDictTypes 返回五值闭集。
func AllDictTypes() []string {
	return []string{
		DictTypeEquName, DictTypeEquPosition,
		DictTypeComponent, DictTypeAttribute, DictTypeCoreParam,
	}
}

// IsValidDictType 判断 dictType 是否属于五值闭集。
func IsValidDictType(dictType string) bool {
	for _, v := range AllDictTypes() {
		if v == dictType {
			return true
		}
	}
	return false
}

// DictEntry 是一个字典条目（code + 中文名）。它也 added_codes_json 的元素形状。
type DictEntry struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// ValidDictCode 校验一个条目码是否符合该字典类型的形状。
//
// 分型校验而不是一条通配正则：
//
//	equ_name     SB + 3 位数字（省标设备名称码）
//	equ_position 站点/桩号形态（字母数字段，可含单个连字符，≤16）
//	其余三类     通用大写字母数字段（≤32）
//
// 宽度上限来自建表时的 size:16（equipment 两段）与 size:32（dict_type），
// 在进库前挡住比让 MySQL 报 1406 变成 500 好。
func ValidDictCode(dictType, code string) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	switch dictType {
	case DictTypeEquName:
		return equNameCodeRe.MatchString(code)
	case DictTypeEquPosition:
		return len(code) <= equPositionMaxL && equPositionRe.MatchString(code)
	case DictTypeComponent, DictTypeAttribute, DictTypeCoreParam:
		return genericDictRe.MatchString(code)
	default:
		return false
	}
}

// SeededDict 返回内置字典基线（Q17 建议稿）。
//
// equ_name 8 条、equ_position 11 条，**逐条抄自演示工程
// app/src/store/seedCode.ts 的 EQU_NAME_BASELINE / EQU_POSITION_BASELINE** ——
// 两边必须是同一份清单，否则"演示工程能建的申请单在真仓库被 400 挡掉"。
//
// 它是"基础字典"：即使版本表被清空，这些码也仍然可用（DictHasCode 的并集
// 左半边）。版本表里的 v1 基线只是把这份清单落库以便列表可见/可审计。
func SeededDict(dictType string) []DictEntry {
	switch dictType {
	case DictTypeEquName:
		return []DictEntry{
			{Code: "SB002", Name: "车道控制器"},
			{Code: "SB001", Name: "路侧单元（RSU）"},
			{Code: "SB040", Name: "接入交换机"},
			{Code: "SB010", Name: "射流风机"},
			{Code: "SB020", Name: "高清摄像机"},
			{Code: "SB031", Name: "可变情报板"},
			{Code: "SB050", Name: "不间断电源（UPS）"},
			{Code: "SB060", Name: "收费终端"},
		}
	case DictTypeEquPosition:
		return []DictEntry{
			{Code: "ST-C01", Name: "合肥中心"},
			{Code: "ST-01", Name: "合肥西收费站"},
			{Code: "ST-01L1", Name: "1 号车道"},
			{Code: "ST-01L2", Name: "2 号车道"},
			{Code: "ST-01L3", Name: "3 号车道"},
			{Code: "ST-T01", Name: "蜀山隧道"},
			{Code: "ST-T01C", Name: "蜀山隧道 1 号机柜"},
			{Code: "ST-C02", Name: "芜湖中心"},
			{Code: "ST-02", Name: "芜湖长江大桥收费站"},
			{Code: "ST-02L3", Name: "芜湖 3 号车道"},
			{Code: "ST-T02", Name: "大阳垾隧道"},
		}
	default:
		return nil
	}
}

// SeededDictName 返回内置字典里某个码的名称（找不到返回 ""）。
func SeededDictName(dictType, code string) string {
	for _, e := range SeededDict(dictType) {
		if e.Code == code {
			return e.Name
		}
	}
	return ""
}

// ParseUintList 解析 assigned_resource_ids_json 之类的整数数组列（空串 / 脏值 → 空）。
func ParseUintList(raw string) []uint64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []uint64{}
	}
	var out []uint64
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []uint64{}
	}
	if out == nil {
		return []uint64{}
	}
	return out
}

// MarshalUintList 序列化整数数组列（nil → "[]"）。
func MarshalUintList(list []uint64) string {
	if len(list) == 0 {
		return "[]"
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// DictEntriesJSON 把条目列表序列化成 JSON 列的值。nil → "[]"（不是 "null"：
// 下游 ParseDictEntries 对 null 的处理与 [] 不同，写入侧必须给一个确定的空）。
func DictEntriesJSON(entries []DictEntry) string {
	if len(entries) == 0 {
		return "[]"
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ParseDictEntries 解析 added_codes_json。无法解析时返回空切片（不是 panic）：
// 这两列是人手也能改的文本，一行脏数据不该让整个端点 500。
func ParseDictEntries(raw string) []DictEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []DictEntry{}
	}
	var out []DictEntry
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []DictEntry{}
	}
	if out == nil {
		return []DictEntry{}
	}
	return out
}

// ParseStringList 解析 assigned_codes_json 之类的字符串数组列（空串 → 空切片）。
//
// 序列化方向复用 model 的 mechops.MarshalStringList（一个方向只留一份实现，
// 两处各写一份必然在某次改动里漂开）。
func ParseStringList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// DictVersionDeprecatedEntries 读一版的停用集（`deprecated_codes_json`）。
//
// 列是**可空**的（旧行 NULL —— 见 model 上这一列的注释）：nil 指针与 "" 都当
// 空集，走 ParseDictEntries（脏值也不 panic）。所有读停用集的地方都从这里进，
// 不要在别处直接解引用那个指针。
func DictVersionDeprecatedEntries(v *mechops.CodeDictVersion) []DictEntry {
	if v == nil || v.DeprecatedCodesJSON == nil {
		return []DictEntry{}
	}
	return ParseDictEntries(*v.DeprecatedCodesJSON)
}

// DictSets 是一次字典求值的结果（可用集 + 停用集），只读快照。
//
// Available 可按 code 取到名称（展示/审计要 name）；Order 是 DictCandidates 的
// 稳定顺序（**只是可用集的顺序**，停用项已经剔除，见 D5）。
type DictSets struct {
	Available  map[string]DictEntry
	Order      []string
	Deprecated map[string]struct{}
}

// DictSnapshot 求一次字典快照 —— **唯一判定处**（docs/22 §4.2 D1~D5）。
//
//	可用集 = SeededDict ∪ 已生效版本(added) − 停用集
//	停用集 = 已生效版本(deprecated) 的并集
//
// 三条语义钉在这里，改之前先看 docs/22 §4.2：
//
//	**D1 停用优先于基础字典**：`code ∈ 停用集` → 不可用，即使它来自 SeededDict。
//	   equ_position 的 11 条 `ST-*` 与 equ_name 的 8 条基线是**常量**，
//	   只有这条才能停掉它们（"清版本表也清不掉"）。
//	**D2 停用只算已生效版本**（`effective_at <= now`）：未生效版本里的停用不生效
//	   —— 与"未生效版本里的 added 不可用"是同一口径。
//	**D5 顺序不变**：基础字典在前、版本按调用方给的顺序、同码保留先出现的名称。
//
// 边界（与改动前的实现逐条对齐，别在这里"顺手修正"）：
//
//	· 空 effective_at（零值）**算已生效**（脏行不藏起来；DictHasCode 原来就这口径）；
//	· 空 code 的条目直接跳过（SeededDict / 历史上都不可能有）。
func DictSnapshot(dictType string, versions []*mechops.CodeDictVersion, now time.Time) DictSets {
	sets := DictSets{
		Available:  map[string]DictEntry{},
		Order:      make([]string, 0, 16),
		Deprecated: map[string]struct{}{},
	}
	add := func(e DictEntry) {
		if e.Code == "" {
			return
		}
		if _, ok := sets.Available[e.Code]; ok {
			return
		}
		sets.Available[e.Code] = e
		sets.Order = append(sets.Order, e.Code)
	}
	for _, e := range SeededDict(dictType) {
		add(e)
	}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		if !v.EffectiveAt.IsZero() && v.EffectiveAt.After(now) {
			continue
		}
		for _, e := range ParseDictEntries(v.AddedCodesJSON) {
			add(e)
		}
		// 停用集的收集必须在同一趟里（同一批生效版本之间没有先后之分：
		// 停用是集合运算，不是"最后一版说了算"）。
		for _, e := range DictVersionDeprecatedEntries(v) {
			if e.Code == "" {
				continue
			}
			sets.Deprecated[e.Code] = struct{}{}
		}
	}
	if len(sets.Deprecated) == 0 {
		return sets
	}
	// D1：从可用集里剔除停用项。顺序由原 Order 决定（D5），不重排。
	order := make([]string, 0, len(sets.Order))
	for _, code := range sets.Order {
		if _, bad := sets.Deprecated[code]; bad {
			delete(sets.Available, code)
			continue
		}
		order = append(order, code)
	}
	sets.Order = order
	return sets
}

// DictHasCode 判断 code 是否属于该字典类型当前**可用**的条目集合
// （R-109-6 的验收原文：未生效版本里的码不可用）。
//
// 集合 = 基础字典（SeededDict）∪ 已生效版本（effective_at <= now）− 停用集。
// 未来的版本（effective_at > now）**不算** —— 那正是"字典变更走版本、未走流程
// 不可用"这条验收的落点；**已生效版本的停用**同样不算可用（D1：停用优先于
// 基础字典）。实现收在 DictSnapshot 一处（本函数只查 Available）。
func DictHasCode(dictType, code string, versions []*mechops.CodeDictVersion, now time.Time) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	_, ok := DictSnapshot(dictType, versions, now).Available[code]
	return ok
}

// DictCandidates 返回该字典类型当前的候选码清单（400 CODE_DICT_MISSING 的
// data.candidates 用它：只说"这个码不认"，人会去猜是拼错了还是字典没录；
// 把候选一并回带，一次就能改对）。
//
// **只回可用集**：停用项已剔除（DictSnapshot 的 D1），顺序与停用前一致（D5）。
func DictCandidates(dictType string, versions []*mechops.CodeDictVersion, now time.Time) []string {
	return DictSnapshot(dictType, versions, now).Order
}

// DictDeprecated 返回该字典类型**已生效**的停用条目（按版本顺序，同码保留先出现
// 的那条）。给展示与审计用：G3 要求"能看到这个码哪一版被停用的"。
//
// 与 DictDeprecatedSet 的区别：那个只要码（判定用），这个带 name（人看）。
func DictDeprecated(dictType string, versions []*mechops.CodeDictVersion, now time.Time) []DictEntry {
	out := make([]DictEntry, 0, 8)
	seen := map[string]struct{}{}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		if !v.EffectiveAt.IsZero() && v.EffectiveAt.After(now) {
			continue
		}
		for _, e := range DictVersionDeprecatedEntries(v) {
			if e.Code == "" {
				continue
			}
			if _, dup := seen[e.Code]; dup {
				continue
			}
			seen[e.Code] = struct{}{}
			out = append(out, e)
		}
	}
	return out
}

// DictDeprecatedAll 是 DictDeprecated 的"**含未生效版本**"版本，给写入校验用
// （"同一个码只能停一次"必须连未生效版本一起看，否则明天排期生效的那一版停用
// 会被今天再停一次 —— 与 DictCodeExists 看全历史是同一个道理）。
func DictDeprecatedAll(dictType string, versions []*mechops.CodeDictVersion) []DictEntry {
	out := make([]DictEntry, 0, 8)
	seen := map[string]struct{}{}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		for _, e := range DictVersionDeprecatedEntries(v) {
			if e.Code == "" {
				continue
			}
			if _, dup := seen[e.Code]; dup {
				continue
			}
			seen[e.Code] = struct{}{}
			out = append(out, e)
		}
	}
	return out
}

// DictDeprecatedSet 返回**已生效**的停用集（码集合）。
//
// 三处共用同一个来源，不要各写一份：
//
//	① 台账写入的停用拦截（resource_uc.go 的 assertDictCodeUsable，docs/22 §4.9）；
//	② 前端 CodeRequestForm 的 dictOptions 是它的镜像（F1~F3）；
//	③ 判定（DictSnapshot 内部同一次集合运算）。
//
// 未生效版本里的停用**不在这里**（D2）。
func DictDeprecatedSet(dictType string, versions []*mechops.CodeDictVersion, now time.Time) map[string]struct{} {
	return DictSnapshot(dictType, versions, now).Deprecated
}

// DictEntryNameOf 在"基础字典 ∪ 全部版本（含未生效）的 added ∪ 全部版本的
// deprecated"里找一个码的名称（找不到返回 ""）。
//
// 用途：写停用集时可以只给 code —— name 从字典里派生（docs/22 §4.1 要求 name
// 取"停用当时的名称"，那就是库里当前的名字）。
func DictEntryNameOf(dictType, code string, versions []*mechops.CodeDictVersion) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	if name := SeededDictName(dictType, code); name != "" {
		return name
	}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		for _, e := range ParseDictEntries(v.AddedCodesJSON) {
			if e.Code == code {
				return e.Name
			}
		}
	}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		for _, e := range DictVersionDeprecatedEntries(v) {
			if e.Code == code {
				return e.Name
			}
		}
	}
	return ""
}

// DictCodeExists 判断 code 是否已存在于"基础字典 ∪ 全部版本（含未生效、含历史）"
// —— 新增版本的重复校验用它。
//
// 与 DictHasCode 的差别是**故意**的：查重必须连未生效版本一起看，否则今天录了
// 一个"下月生效"的码、明天再录一次同码就能建出第二个条目（两个版本各写一遍
// 同一个码），而"这个码什么时候开始可用"会变成两个答案。查**可用性**看生效
// 时间，查**重复**不看 —— 两条判定不能合并成一个函数。
//
// **D4（docs/22 §4.2）：被停用的码同样算"已存在"**（v.DeprecatedCodesJSON 也看）。
// 不这样，"停用"就会被一行新版本悄悄绕过：今天停掉 `ACC-1216-TUN`（它从此不可
// 用），明天再 added 一次同码 → 它又活了，而停用是不可逆的（D3）。
func DictCodeExists(dictType, code string, versions []*mechops.CodeDictVersion) bool {
	code = strings.TrimSpace(code)
	for _, e := range SeededDict(dictType) {
		if e.Code == code {
			return true
		}
	}
	for _, v := range versions {
		if v == nil || v.DictType != dictType {
			continue
		}
		for _, e := range ParseDictEntries(v.AddedCodesJSON) {
			if e.Code == code {
				return true
			}
		}
		for _, e := range DictVersionDeprecatedEntries(v) {
			if e.Code == code {
				return true
			}
		}
	}
	return false
}

// NextDictVersion 由当前最新版本号算出下一个版本号（"v1" → "v2"）。
//
// 入参为空串（该 dict_type 还没有任何版本）→ "v1"。解析失败同样回落 v1：
// 脏版本号（人手改库）不该让"新增版本"变成永久 500。
func NextDictVersion(current string) string {
	current = strings.TrimSpace(current)
	if current == "" {
		return "v1"
	}
	n := 0
	raw := strings.TrimPrefix(strings.ToLower(current), "v")
	for _, r := range raw {
		if r < '0' || r > '9' {
			return "v1"
		}
		n = n*10 + int(r-'0')
		if n > 1000000 {
			return "v1"
		}
	}
	if n == 0 {
		return "v1"
	}
	return fmt.Sprintf("v%d", n+1)
}

// ---------------------------------------------------------------------------
// 六、std_status 派生（FR-108 R-108-7，只读）
// ---------------------------------------------------------------------------

// 省标状态三值（PRD R-108-7）。
const (
	// StdStatusNormal 正常。
	StdStatusNormal = "1"
	// StdStatusFault 故障。
	StdStatusFault = "2"
	// StdStatusRetired 报废。
	StdStatusRetired = "3"
)

// DeriveStdStatus 把 lifecycle_state + status 映射成省标状态。
//
//	lifecycle_state == retired                    → '3'（报废）
//	lifecycle_state in (planning, purchased)      → '1'（尚未投运，谈不上故障）
//	其余（installed / in_service / maintenance）:
//	    status in (degraded, offline, down)       → '2'
//	    否则                                      → '1'
//
// 这张表是**唯一**的映射处（可测、可改）。它不落库：落库就会有两个状态源，
// 而"设备表中显示正常、状态表显示离线"这类事故修起来最贵（AGENTS.md 禁止
// 维护第二状态源）。'2' 的口径是"运行态非 normal 即故障"（含 unknown 之外
// 的离线/降级），Q17 若收紧，只改这一个 switch。
func DeriveStdStatus(lifecycle, status string) string {
	switch lifecycle {
	case mechops.LifecycleRetired:
		return StdStatusRetired
	case mechops.LifecyclePlanning, mechops.LifecyclePurchased:
		return StdStatusNormal
	}
	switch status {
	case mechops.StatusDegraded, mechops.StatusOffline, "down":
		return StdStatusFault
	}
	return StdStatusNormal
}

// FillStdStatus 把派生值写到一批资源的只读字段上（list / 详情 / 扫码共用）。
func FillStdStatus(rows ...*mechops.Resource) {
	for _, r := range rows {
		if r == nil {
			continue
		}
		r.StdStatus = DeriveStdStatus(r.LifecycleState, r.Status)
	}
}
