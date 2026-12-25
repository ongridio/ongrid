package mechops

// ---------------------------------------------------------------------------
// FR-109 编码申请与编码字典版本（第 44、45 张表）
//
// 两张表回答同一个问题的两半：
//
//	mechops_code_requests        "我要 3 个 XT5-SB010-ST-T01 的号" → 审批 → 赋码
//	mechops_code_dict_versions    "系统码/名称码/位置码的字典是什么、什么时候生效"
//
// 本文件只有**结构与存储形状**，没有判定（判定在 biz/mechops/code_request_rule.go，
// 存取在 data/mechops/store/code_request.go）。三条写在这里，因为它们决定了下面
// 每一行的形状：
//
//  1. **两张表都带软删与唯一键收尾 delete_marker**（项目铁律）：申请单号
//     CR-YYYYMMDD-000N 与 (dict_type, version) 被撤销后必须能重新登记回来，
//     否则"撤错了想再建"只能改库。
//  2. **JSON 列不写 DB 默认值**（MySQL 8 的 TEXT 不接受字面量 DEFAULT，会
//     Error 1101 直接把 AutoMigrate 打挂 —— 见 store 的 migrate_text_default_test）。
//     默认值由写入侧给（store 一律 marshal 成 "[]"）。
//  3. **assigned_codes_json 存 []string**（省标主码清单），与 labels_json /
//     props_json 同风格：只在 Go 侧解析，不进 WHERE（AGENTS.md「SQL 里不解析
//     JSON」）。要按码查就用 mechops_resources.resource_code。
// ---------------------------------------------------------------------------

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// CodeRequest 是一张 FR-109 编码申请单。
//
// 状态机（五态，biz.CanTransitionCodeRequest 是唯一判定处）：
//
//	draft ──submit──> submitted ──approve──> approved
//	                      │
//	                      ├──reject──> rejected ──submit──> submitted
//	                      └──cancel──> cancelled
//
// approved / cancelled 没有出边：赋码是终态（改码等于改标签，属另一件事），
// 取消是终态（再来一次就新建一张单）。
type CodeRequest struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	// RequestNo 是人可读单号 CR-YYYYMMDD-000N，由 store 在事务内按日取号
	// （与 entry_code / order_no 同一手法：号单调、不回收）。
	RequestNo string `gorm:"column:request_no;size:32;not null;uniqueIndex:uk_code_req_no,priority:1" json:"request_no"`

	ApplicantID uint64 `gorm:"column:applicant_id;not null;index:idx_code_req_applicant" json:"applicant_id"`
	Applicant   string `gorm:"column:applicant;size:64;not null;default:''" json:"applicant"`
	// SysOrg 是申请人所属组织（本仓库没有 tenant_id，dom 即组织标识；见
	// C-04 的裁定，store 与 biz 都不从它做授权判定）。
	SysOrg string `gorm:"column:sys_org;size:64;not null;default:''" json:"sys_org"`
	// Dom 是申请单的中心归属：写路径用它做中心级复核（S 只能动本域），
	// 也是审批后草稿资源落库时的 dom。
	Dom string `gorm:"column:dom;size:64;not null;index:idx_code_req_dom" json:"dom"`

	// SystemCode / EquCode / EquPositionCode 是省标主码的三段，拼接顺序即
	// `{system}-{equ}-{position}-{seq4}`。三段各自是闭集/字典校验的输入。
	SystemCode      string `gorm:"column:system_code;size:8;not null" json:"system_code"`
	EquCode         string `gorm:"column:equ_code;size:16;not null" json:"equ_code"`
	EquName         string `gorm:"column:equ_name;size:128;not null;default:''" json:"equ_name"`
	EquPositionCode string `gorm:"column:equ_position_code;size:16;not null" json:"equ_position_code"`

	// Qty 是本次要申请的号数量（1~50，biz.MaxRequestQty）。
	Qty int `gorm:"column:qty;not null;default:1" json:"qty"`
	// Purpose 是用途说明（≤512，必填与否由用例判：提交时要求非空）。
	Purpose string `gorm:"column:purpose;size:512;not null;default:''" json:"purpose"`

	Status string `gorm:"column:status;size:16;not null;default:draft;index:idx_code_req_status" json:"status"`

	ApproverID   *uint64    `gorm:"column:approver_id" json:"approver_id,omitempty"`
	Approver     string     `gorm:"column:approver;size:64;not null;default:''" json:"approver"`
	SubmittedAt  *time.Time `gorm:"column:submitted_at" json:"submitted_at,omitempty"`
	ApprovedAt   *time.Time `gorm:"column:approved_at" json:"approved_at,omitempty"`
	RejectReason string     `gorm:"column:reject_reason;size:512;not null;default:''" json:"reject_reason"`
	// AssignedCodesJSON 是审批通过后生成的省标主码数组 `["XT5-SB010-ST-T01-0001"]`。
	// 空数组（草稿期）写 "[]" 而不是 ''：'' 与 '[]' 在 Go 侧的解析结果不同，
	// 而"这一单到底赋了几个码"是列表页要直接读的字段。
	AssignedCodesJSON string `gorm:"column:assigned_codes_json;type:text;not null" json:"assigned_codes_json"`
	// AssignedResourceIDsJSON 是拿到这些码的资源 id 数组 `[101,102]`。
	//
	// ⚠️ **设计文档 §2.2 的列清单里没有这一列**，但 §4.1 的响应契约要求
	// `assigned_resource_ids`，而它**不能**从草稿表派生：赋码之后那些行的
	// `code_state` 就变成 approved 了，"本单的 pending 草稿"这个集合当场为空 ——
	// 也就是说"通过之后回看这张单"永远拿不到 id 清单（只有审批那一刻拿得到）。
	// 一次性的字段不算契约。所以落列：与 assigned_codes_json 同形、同位置、
	// 同一次写入（AssignCodesAndApprove 里）。
	AssignedResourceIDsJSON string `gorm:"column:assigned_resource_ids_json;type:text;not null" json:"assigned_resource_ids_json"`

	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_code_req_no,priority:2" json:"-"`
}

func (CodeRequest) TableName() string { return "mechops_code_requests" }

// CodeDictVersion 是一次编码字典的追加式版本（FR-109 R-109-6）。
//
// 为什么是"版本"而不是"一张字典条目的 CRUD 表"：字典决定**谁能拿到哪个码**，
// 一个字被改掉的含义是"以前批过的码现在不合法了"。追加式版本让"当时按哪一版
// 批的"可以回答，而 R-109-6 的验收原文就是「字典变更走版本，未生效版本不可用」。
// 因此：表里没有 UPDATE 路径（store 只有 Create / List / Max），撤版本 = 软删。
type CodeDictVersion struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	// DictType 是五值闭集（biz.DictTypeEquName / …）。带索引前缀是因为
	// "取某类字典的最新版本"是本表唯一的高频查询。
	DictType string `gorm:"column:dict_type;size:32;not null;uniqueIndex:uk_code_dict_ver,priority:1" json:"dict_type"`
	// Version 形如 v1 / v2（同 dict_type 内单调递增，不复用）。
	Version string `gorm:"column:version;size:16;not null;uniqueIndex:uk_code_dict_ver,priority:2" json:"version"`
	// AddedCodesJSON 是本版**新增**的条目 `[{code,name}]`（不是全量快照：
	// 全量快照会让每一版都抄一遍上一版，而"这一版加了什么"才是评审要看的东西）。
	AddedCodesJSON string `gorm:"column:added_codes_json;type:text;not null" json:"added_codes_json"`
	// DeprecatedCodesJSON 是本版**停用**的条目 `[{code,name}]`（形状与
	// added_codes_json 相同；name 取停用当时的名称，展示/审计不依赖 join）。
	//
	// 为什么**可空**（`*string`，没有 `not null`、也没有 `default:`）：
	//
	//	· MySQL 8 的 TEXT 不接受字面量 DEFAULT（Error 1101 会打挂 AutoMigrate，
	//	  store 的 migrate_text_default_test 守着这条）；
	//	· 这一列是**加列**而不是新建表：上一版进程（滚动发布还没换掉的实例）
	//	  写版本行时根本不认识它 → 那些行该列是 NULL。读侧必须把 NULL / '' 都
	//	  当空集（biz.DictVersionDeprecatedEntries 走 ParseDictEntries，两者都
	//	  回空切片），写侧一律写 `"[]"`（见 biz.AddCodeDictVersion 与 store 的
	//	  EnsureCodeDictEntries / ensureCodeDictV1 —— 三处写版本行的地方都写）。
	//
	// 判定口径（docs/22 §4.2 D1~D5）：停用集**只算已生效版本**，且**优先于基础
	// 字典**（SeededDict 里的 `ST-*` 只有这条才停得掉）；停用不可逆（没有
	// reactivated 列，也没有 UPDATE 路径）。
	DeprecatedCodesJSON *string   `gorm:"column:deprecated_codes_json;type:text" json:"deprecated_codes_json"`
	EffectiveAt         time.Time `gorm:"column:effective_at;not null" json:"effective_at"`
	// OwnerID / Owner 是加这一版的人（只有 A 能加，审查时直接看这一列）。
	OwnerID uint64 `gorm:"column:owner_id;not null" json:"owner_id"`
	Owner   string `gorm:"column:owner;size:64;not null;default:''" json:"owner"`
	Remark  string `gorm:"column:remark;size:512;not null;default:''" json:"remark"`
	// ChangeRequestID 预留给 FR-907 变更单（占位：本期恒为 NULL）。
	ChangeRequestID *uint64 `gorm:"column:change_request_id" json:"change_request_id,omitempty"`

	CreatedAt    time.Time             `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time             `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt    *time.Time            `gorm:"column:deleted_at" json:"-"`
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_code_dict_ver,priority:3" json:"-"`
}

func (CodeDictVersion) TableName() string { return "mechops_code_dict_versions" }
