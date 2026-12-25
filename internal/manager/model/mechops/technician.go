package mechops

import (
	"time"

	"gorm.io/plugin/soft_delete"
)

// ---------------------------------------------------------------------------
// T-32 / FR-403：技术人员画像（第 28 张表 mechops_technicians）
//
// 这张表回答的只有一个问题：**"这张单可以派给谁"**。它不是用户表 —— 平台
// 用户由 iam 管，本表只存"派单需要的那些事实"（会不会修、驻地在哪、在不在
// 班上、哪个班组）。
//
// 三条不能改的口径写在这里，改动前先读 deliverables/T-32-增量设计-v1.0.md：
//
//  1. `user_id` 与 `mechops_work_orders.assignee_id` **同域**（都是平台用户 ID）。
//     派单写入工单的是本表的 `user_id`，**永远不是本表的自增主键**。
//  2. **没有 `load_score` 列**。负荷是"此刻在途单数"，派生值不落库：它的输入
//     无法冻结，落库必然过期，而且过期了看不出来（与 T-30 §5 同一条纪律）。
//  3. `on_duty` 与 `on_duty_updated_at` **必须同一条 UPDATE 写**。只改布尔不写
//     时间戳，`stale` 会读到一个几周前的时间 → 刚点的"上班"立刻被判过期，
//     三态设计整个失效。
// ---------------------------------------------------------------------------

// Technician 是一名现场技术员的**派单画像**（FR-403）。
//
// 一个人没有本表行 = 不可被代派（但他仍然可以自领 —— 自领走
// TransitionOrder 的 pending→assigned 合法边，不查本表）。这条不对称是刻意的：
// 新增一张表不该成为既有能力的开关。
type Technician struct {
	ID uint64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`

	// UserID 是**平台用户 ID**，与 mechops_work_orders.assignee_id 同域。
	//
	// ⚠️ 不能改成"技术员表主键"：F（现场技师）角色的行级隔离是靠
	// `q.AssigneeID = sc.UserID`（field_scope.go）与
	// `WHERE assignee_id = ?` 的子查询做的。一旦两者不同域，"F 只看到自己的单"
	// 会**静默失效** —— SQL 不报错，只是查不到（或查到别人的）。
	UserID uint64 `gorm:"column:user_id;not null;uniqueIndex:uk_tech_user,priority:1" json:"user_id"`

	// Name 是**画像上的名字**（登记时由管理员通过 POST/PATCH /technicians 录入），
	// **不是 IAM display_name 的缓存**。
	//
	// IAM 改名后这里不跟着变，这是刻意的：调度认的是"档案上这个人"，改名不该让
	// 候选列表里的名字突然换掉（否则"昨天派给你的人"和"今天派给你的人"看起来是
	// 两个）。要改名字走 PATCH /technicians/{id}。
	//
	// **不要**在这里加"IAM 改名自动同步"—— 那会把一个静态档案变成需要失效机制
	// 的缓存，且同步失败时静默显示旧名。三条理由见设计 §8.4.3。
	//
	// 空串 = 没录（派单面板显示 #<user_id>）；**不拿 email 冒充姓名**（会把邮箱
	// 泄露到派单面板）。
	//
	// 为什么必须有这一列（而不是"姓名去 IAM 取"）：内网建号流程常常只填 email，
	// display_name 是空的。没有本列时派单面板会**全员显示 `#1007`**，而这是
	// mechops 侧**修不了**的（改 IAM 用户资料不属本域权限）。有档案名，管理员
	// 录一次，面板永远可用 —— 这一列买的是"面板的可读性不依赖别人的数据质量"。
	Name string `gorm:"column:name;size:64;not null;default:''" json:"name"`

	// WeComUserID 是**企微 userid**（企业微信通讯录里的成员帐号），H5 现场端
	// 登录时唯一用来把"企微里的人"落到"平台用户"的凭据（DT-C-03）。
	//
	// 三条不能改的口径：
	//
	//  1. **它是映射，不是猜测**。H5 登录只按本列精确匹配（`H5IdentityDirectory`），
	//     绝不拿 userid 的数字当平台用户 ID（那会让"企微里有个叫 1001 的人"直接
	//     拿到平台 1001 号用户的全部权限，是最容易利用的越权口子 —— 见
	//     service/mechops/h5_auth.go 的注释）。
	//  2. **统一小写存储**（`biz.NormalizeWeComUserID`）。企微 userid 不区分大小写，
	//     而 MySQL 的 `=` 走 collation（不区分）、SQLite 的 `=` 逐字节比较（区分）
	//     —— 不归一化会让同一份数据在两个方言上得出两个结论。归一化在应用层做
	//     （写侧落库前一次、读侧查询前一次，同一个函数）。
	//  3. **空串 = 没配**（这个人还不能从 H5 登录）。默认值是空串而不是 NULL：读侧
	//     少一个 nil 分支，与 name/team_code 同一形状。
	//
	// ⚠️ 本列**不做唯一索引**：MySQL 的唯一索引会让多行 `''` 互相冲突（不可登录
	// 的人有很多），而 NULL 路径要改成本列可空 + 指针，得不偿失。重复值的后果由
	// 查询侧兜住：命中多行时**拒绝登录**并报错（谁能登录这件事不允许"随便挑一个"）。
	WeComUserID string `gorm:"column:wecom_user_id;size:64;not null;default:'';index:idx_tech_wecom" json:"wecom_user_id"`

	// TeamCode 是班组。派单时由本列**复制**进工单的 assignee_team（一期快照）：
	// 工单读路径不 JOIN 本表，历史单不会因为某人调组而显示新班组；T-29 的 409
	// 响应"带 assignee_team"继续成立，语义是"当时那个班组"。
	TeamCode string `gorm:"column:team_code;size:64;not null;default:''" json:"team_code"`

	// HomeSiteID 是**驻地站点**（mechops_sites.id），不是拓扑节点。
	//
	// 为什么不是拓扑：拓扑图的节点是设备（mechops_resources.node_id），技术员
	// **不在那张图里**。用拓扑算"人和故障的距离"是范畴错误 —— 这也是 T-31 之后
	// 最容易顺手写错的一处（T-31 的候选是设备，本任务的候选是人）。距离用站点树
	// 的 LCA 跳数（见 biz/mechops/dispatch.go 的 SiteDistance）。
	HomeSiteID uint64 `gorm:"column:home_site_id;not null;index:idx_tech_site" json:"home_site_id"`

	// SkillsJSON 是技能声明：{"resource_types":[...], "fault_families":[...]}。
	//
	// 两个键都可缺省。**空串 / 空对象 / 坏 JSON 都表示"未登记"，不是"什么都
	// 不会"**：新库第一天的十几个人都没登记，全判 0 会让排序退化成"位置+负荷"，
	// 而读者以为那是技能排序的结果（设计 R-2）。
	//
	// ⚠️ **不写 DB 默认值**：MySQL 8.0 的 TEXT 列不接受字面量 DEFAULT（连
	// `default:''` 都会变成 `DEFAULT ''` → Error 1101，AutoMigrate 失败）。
	// 空状态由写入侧给（MarshalTechnicianSkills 未登记写 "{}"），且
	// ParseTechnicianSkills 对 '' / "{}" / 坏 JSON 都判"未登记"——
	// 与上面那条"未登记 ≠ 什么都不会"的口径一致，去掉 DB 默认不改变语义。
	SkillsJSON string `gorm:"column:skills_json;type:text;not null" json:"skills_json"`

	// OnDuty 是排班开关。`false` = **硬过滤**（验收原文），不出现在候选里。
	OnDuty bool `gorm:"column:on_duty;not null;default:false" json:"on_duty"`

	// OnDutyUpdatedAt 是 on_duty 最后一次被修改的时刻（含"接活自愈"刷新）。
	//
	// 它存在的唯一理由：`on_duty=true` **会过期**。没有排班系统，这个布尔值只能
	// 人工维护，而人下班时不会记得关 —— 12 小时后它就是一条谎。有了时间戳，谎
	// 可以被识别（duty_state=stale），而不是被当真。
	OnDutyUpdatedAt *time.Time `gorm:"column:on_duty_updated_at" json:"on_duty_updated_at,omitempty"`

	CreatedAt time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
	DeletedAt *time.Time `gorm:"column:deleted_at" json:"-"`
	// DeleteMarker 参与唯一键是**全库惯例**（与 uk_order_no / uk_part_code 同形）：
	// 删掉一个人再登记回来（离职返聘）是真实场景，不允许它撞唯一键。
	//
	// 注意：本表**没有 DELETE 端点**（设计 §8.7）。停用由 on_duty=false 与 IAM
	// 账号状态表达，删行会让历史工单的 assignee_id 变成悬空引用。
	DeleteMarker soft_delete.DeletedAt `gorm:"column:delete_marker;not null;default:0;softDelete:milli,DeletedAtField:DeletedAt;uniqueIndex:uk_tech_user,priority:2" json:"-"`
}

func (Technician) TableName() string { return "mechops_technicians" }
