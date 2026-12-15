package mechops

// ---------------------------------------------------------------------------
// T-24 / DT-C-03：H5 登录的"企微 userid → 平台用户"映射端口 + 归一化
//
// 为什么映射端口在 biz 而不是 service：`service/mechops` 是适配器层（企微 HTTP、
// JWT 签发），它需要的是"一个能把 userid 换成身份的东西"，而不是"一个数据库"。
// 端口定义在 biz 让实现（data/mechops/store）与消费方（service 的 resolver 构造）
// 都只依赖 biz，不需要互相 import。
//
// 为什么不是一个静态 map：静态 map 只能靠源码常量或启动参数喂，运维改一个人要
// 重启进程；而映射本身就是**派单档案的一部分**（谁在现场干活），它已经有一张表
// 和一个运维入口（PATCH /v1/mechops/technicians/{id}）了 —— 再发明一套是第二个真相源。
// ---------------------------------------------------------------------------

import (
	"context"
	"strings"
)

// NormalizeWeComUserID 把企微 userid 归一化：去空白 + 转小写。
//
// 单一定义，**读侧与写侧共用**：
//   - 写侧（CreateTechnician / UpdateTechnician）存归一化后的值；
//   - 读侧（H5IdentityByWeComUserID / resolver）用同一个函数处理入参。
//
// 为什么必须归一化：企微 userid 不区分大小写，而两个方言对 `=` 的处理不同
// （MySQL 走 utf8mb4_unicode_ci 不区分，SQLite 逐字节区分）。不在应用层做一次，
// 同一份数据在本地测试与线上会得出两个结论 —— 这类"本地绿、线上 403"的缺陷在
// 本仓已经发生过（见 deliverables/acc/C-M5-M9.md 的 DT-C-01）。
func NormalizeWeComUserID(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// H5IdentityDirectory 是 H5 登录链上的身份目录。
//
// 三个返回值各是一个契约：
//   - (id, true, nil)   —— 映射到了这个平台用户；
//   - (零值, false, nil) —— 企微这个人没有平台账号（→ 403 h5_identity_unmapped）；
//   - (零值, false, err) —— 查不了（→ 不能伪装成 403，要让调用方报 5xx）。
//
// ⚠️ 实现方**不得**在查不到时返回某个默认用户：现场端拿错身份等于让他看别人的设备。
type H5IdentityDirectory interface {
	H5IdentityByWeComUserID(ctx context.Context, wecomUserID string) (H5Identity, bool, error)
}
