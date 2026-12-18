// Package mechops is the HTTP adapter of the highway operations domain: chi
// routes, DTO binding, {items,total} envelopes and error-code mapping. It
// contains no business rules.
package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// forbiddenAction is the audit action recorded when a 403 reaches writeErr
// without an obj:act on the request context (i.e. the handler was mounted
// outside the guard). Keeps the audit row canonical instead of blank.
const forbiddenAction = "mechops.forbidden"

// objActKey carries the route's required obj:act from guard down into
// writeErr, so a service-level 403 (requireDomain returning
// errs.ErrForbidden) is audited with the same identifier the permission
// check used (S-18).
type objActKey struct{}

// objActFrom returns the obj:act stashed by guard, or "" when absent.
func objActFrom(ctx context.Context) string {
	v, _ := ctx.Value(objActKey{}).(string)
	return v
}

// Handler bundles the mechops routes.
type Handler struct {
	svc *svc.Service
}

// New builds the handler.
func New(s *svc.Service) *Handler { return &Handler{svc: s} }

const basePath = "/v1/mechops"

// Register attaches every PC-side mechops endpoint to the protected router.
// Every route is wrapped with its own obj:act guard; there is no catch-all.
//
// 端点数不要写死在这个注释里：它会漂（T-51 开工时注释写 115，实际 `h.r(`
// 调用 128 处）。要数字就数代码（`grep -c 'h.r(' routes.go`），或者读
// RouteKeys() —— 那个集合是注册期记下来的，不可能和路由表不一致。
//
// PRD-001 之后的**真实**注册数（按 `grep -c $'^\th\.r(r,'` 数）：
// PC 组 211 条 + H5 组 16 条 = **227** 条端点。
//
// ⚠️ 别把这两个数字抄进注释的第二处 —— 上面那句"要数字就数代码"就是为它写的。
// 还要写清两种口径的差额：按注释 52-53 行给的那个 `grep -c` 模式数，会**多算 2 处**
// （那两行注释里就带着这个模式本身的字面量），所以那条命令给的是 229；真实注册行
// 是 227。设计文档 §0 的 229 用的是 grep 口径（含注释），对着 227 读会以为少了两条。
// 因此：**任何新注释都不要把这个模式原样抄进来**，否则计数会被自己抬高。
func (h *Handler) Register(r chi.Router) {
	// A. resource catalog & ledger
	h.r(r, "GET", "/resource-types", "mechops:types:list", h.listResourceTypes)
	h.r(r, "POST", "/resource-types", "mechops:types:write", h.createResourceType)
	h.r(r, "GET", "/resource-types/{name}", "mechops:types:list", h.getResourceType)
	h.r(r, "PATCH", "/resource-types/{name}", "mechops:types:write", h.updateResourceType)
	h.r(r, "POST", "/resource-types/validate", "mechops:types:write", h.validateResourceType)
	h.r(r, "GET", "/metric-defs", "mechops:types:list", h.listMetricDefs)
	h.r(r, "POST", "/metric-defs", "mechops:types:write", h.createMetricDef)

	h.r(r, "GET", "/sites", "mechops:sites:list", h.listSites)
	h.r(r, "GET", "/sites/tree", "mechops:sites:list", h.siteTree)
	h.r(r, "POST", "/sites", "mechops:sites:write", h.createSite)
	h.r(r, "PATCH", "/sites/{id}", "mechops:sites:write", h.updateSite)
	h.r(r, "DELETE", "/sites/{id}", "mechops:sites:write", h.deleteSite)

	h.r(r, "GET", "/resources", "mechops:resources:list", h.listResources)
	h.r(r, "POST", "/resources", "mechops:resources:write", h.createResource)
	h.r(r, "GET", "/resources/{id}", "mechops:resources:list", h.getResource)
	h.r(r, "PATCH", "/resources/{id}", "mechops:resources:write", h.updateResource)
	h.r(r, "DELETE", "/resources/{id}", "mechops:resources:write", h.deleteResource)
	// v1.1: completeness roll-up, 360° drawer context and lifecycle impact preview.
	h.r(r, "GET", "/resources/completeness", "mechops:resources:list", h.resourceCompleteness)
	// r44 / P1-02 / D-7：健康条的一次性聚合（在役口径 + 未入功能体 + 在途单 /
	// 未关闭告警 / 已过保）。**复用 resources:list**（只读台账口径），不新增
	// 权限键 —— 45 键闭集被 routes_t51_gate_test.go 的 RouteKeys 计数钉死。
	h.r(r, "GET", "/resources/ops-summary", "mechops:resources:list", h.resourceOpsSummary)
	h.r(r, "GET", "/resources/{id}/context", "mechops:resources:list", h.resourceContext)
	h.r(r, "GET", "/resources/{id}/lifecycle-impact", "mechops:resources:list", h.lifecycleImpact)
	// T-28 二维码：打印留痕（写操作，但只记审计不改资产，因此用 write 键）。
	// 扫码入口放在 /scan 下而不是 /resources/code/{code}：现场设备上印的
	// 就是这个码，路径越短，手抄/手输的出错面越小。
	h.r(r, "POST", "/resources/{id}/qrcode-print", "mechops:resources:write", h.printResourceQR)
	h.r(r, "GET", "/scan/{code}", "mechops:resources:list", h.scanResource)
	h.r(r, "POST", "/resources/import", "mechops:resources:write", h.importResources)
	h.r(r, "GET", "/resources/export", "mechops:resources:export", h.exportResources)
	// PRD-001 §2.3.1（裁决③）：`GET /discovery/candidates` 与
	// `POST /discovery/candidates/{id}/promote` 两条**已删除**。
	//
	// 说明书全文没有 discovery 概念（FR-102 只写"变更后自动验证可达性 / 点表 diff
	// / 冒烟"），而平台侧的网络发现（`/network-discovery/candidates*`、
	// `internal/manager/*/device/network_discovery*`）一行没动 —— 删的是机电台账
	// 里那条"把发现候选转成台账资源"的越界链路。
	//
	// 审计常量 `auditctx.ActionMechopsResourcePromote` **保留**（历史 audit_logs
	// 行里已有该 action 字符串，删常量会让审计查询的取值集合对不上）。
	// FR-102 生命周期与变更事件。GET 用 resources:list，写用 resources:write：
	// 生命周期是台账的一部分，不该要一个新键才能看。
	h.r(r, "PATCH", "/resources/{id}/lifecycle", "mechops:resources:write", h.setResourceLifecycle)
	h.r(r, "GET", "/resources/{id}/changes", "mechops:resources:list", h.listResourceChanges)
	h.r(r, "POST", "/resources/{id}/changes", "mechops:resources:write", h.createResourceChange)

	// A1b. FR-109 编码申请与审批（T-65）。十二条路由，**零新增权限键**（方案 A）：
	//
	//	读（列表/详情/编码查询）   resources:list   （A/D/S/V 持有，F 无）
	//	写（建/改/提交/取消）      resources:write  （A/S 持有；D/V 没有）
	//	审批/驳回/字典写           types:write      （roles.go 里**只有 A**持）
	//	字典读                     types:list       （A/D/S/V）
	//	导出                       resources:export （A/D/S；V/F 没有 —— P0-3.1 同族）
	//
	// 为什么"仅 A"能靠 types:write 而不新开键：那个键的语义是"配置治理"，
	// 而"批准一个省标主码"与"批准一个资源类型/数据契约"是同一类治理动作；代价
	// 是两个语义耦合在一把钥匙上（Q47 冻结后再拆，方案 B 的机械迁移见设计 §5.2）。
	// 好处是 45 键闭集、5 处矩阵断言、casbin 的 130 条 p 行一个字节都不动。
	//
	// 段数：/code-requests（1 段）、/code-requests/{id}（2 段）、
	// /code-requests/{id}/submit（3 段）各层不同，chi 按整段匹配，不存在被通配段
	// 吃掉的情形；/code-dict/versions 与 /code-query[/export] 都是静态段。
	h.r(r, "GET", "/code-requests", "mechops:resources:list", h.listCodeRequests)
	h.r(r, "POST", "/code-requests", "mechops:resources:write", h.createCodeRequest)
	h.r(r, "GET", "/code-requests/{id}", "mechops:resources:list", h.getCodeRequest)
	h.r(r, "PATCH", "/code-requests/{id}", "mechops:resources:write", h.updateCodeRequest)
	h.r(r, "POST", "/code-requests/{id}/submit", "mechops:resources:write", h.submitCodeRequest)
	h.r(r, "POST", "/code-requests/{id}/cancel", "mechops:resources:write", h.cancelCodeRequest)
	h.r(r, "POST", "/code-requests/{id}/approve", "mechops:types:write", h.approveCodeRequest)
	h.r(r, "POST", "/code-requests/{id}/reject", "mechops:types:write", h.rejectCodeRequest)
	h.r(r, "GET", "/code-dict/versions", "mechops:types:list", h.listCodeDictVersions)
	h.r(r, "POST", "/code-dict/versions", "mechops:types:write", h.addCodeDictVersion)
	h.r(r, "GET", "/code-query", "mechops:resources:list", h.queryCodes)
	h.r(r, "GET", "/code-query/export", "mechops:resources:export", h.exportCodeQuery)

	// A2. data contracts (FR-101). 读用 types:list（契约是类型目录的延伸），
	// 写用 contracts:write（A 独有）。
	h.r(r, "GET", "/data-contracts", "mechops:types:list", h.listDataContracts)
	h.r(r, "POST", "/data-contracts", "mechops:contracts:write", h.createDataContract)
	h.r(r, "GET", "/data-contracts/{id}", "mechops:types:list", h.getDataContract)
	h.r(r, "PATCH", "/data-contracts/{id}", "mechops:contracts:write", h.updateDataContract)
	h.r(r, "POST", "/data-contracts/{id}/test", "mechops:contracts:write", h.testDataContract)

	// A3. functional assets (FR-104).
	h.r(r, "GET", "/fa", "mechops:fa:list", h.listFA)
	// /fa/availability 必须注册在 /fa/{id} 之前：chi 静态段本身优先，但把它
	// 摆在前面能让"这条不是详情页"在路由表上一眼可见。
	h.r(r, "GET", "/fa/availability", "mechops:fa:list", h.faAvailability)
	h.r(r, "POST", "/fa/availability/monthly-close", "mechops:fa:list", h.faMonthlyClose)
	h.r(r, "GET", "/fa/availability/monthly-closing", "mechops:fa:list", h.faMonthlyClosing)
	h.r(r, "POST", "/fa", "mechops:fa:write", h.createFA)
	h.r(r, "GET", "/fa/{id}", "mechops:fa:list", h.getFA)
	h.r(r, "PATCH", "/fa/{id}", "mechops:fa:write", h.updateFA)
	h.r(r, "DELETE", "/fa/{id}", "mechops:fa:write", h.deleteFA)
	h.r(r, "GET", "/fa/{id}/members", "mechops:fa:list", h.listFAMembers)
	h.r(r, "GET", "/fa/{id}/state-history", "mechops:fa:list", h.listFAStateHistory)
	h.r(r, "POST", "/fa/{id}/members", "mechops:fa:write", h.addFAMember)
	h.r(r, "DELETE", "/fa/{id}/members/{resourceId}", "mechops:fa:write", h.removeFAMember)
	h.r(r, "POST", "/fa/{id}/confirm", "mechops:fa:write", h.confirmFA)
	// r44 / P1-03（§六）：一次性移出"已退役却仍是活成员"的设备（dry-run / apply）。
	// 写的是 mechops_fa_members，因此复用 `mechops:fa:write`（与
	// DELETE /fa/{id}/members/{resourceId} 同键），不新增权限键。
	// 段数（2）与 `/fa/{id}/members` 同层但第二段字面不同，chi 不会互相吃掉。
	h.r(r, "POST", "/fa/members/purge-retired", "mechops:fa:write", h.purgeRetiredFAMembers)
	// FR-104 模板（PRD 附录 B 的 18 类），只读目录 + 实例化。
	h.r(r, "GET", "/fa/templates", "mechops:fa:list", h.listFaTemplates)
	h.r(r, "GET", "/fa/templates/{code}", "mechops:fa:list", h.getFaTemplate)
	h.r(r, "POST", "/fa/templates/{code}/instantiate", "mechops:fa:write", h.instantiateFaTemplate)

	// A4. 台账质量抽检（FR-107）。读用 resources:list（抽检读的是台账），
	// 写用 T-01 已登记的 ledger:write。
	h.r(r, "GET", "/ledger-checks", "mechops:resources:list", h.listLedgerChecks)
	h.r(r, "POST", "/ledger-checks", "mechops:ledger:write", h.createLedgerCheck)
	h.r(r, "GET", "/ledger-checks/{id}", "mechops:resources:list", h.getLedgerCheck)
	h.r(r, "PATCH", "/ledger-checks/{id}/items/{itemId}", "mechops:ledger:write", h.updateLedgerItem)
	h.r(r, "POST", "/ledger-checks/{id}/submit", "mechops:ledger:write", h.submitLedgerCheck)
	h.r(r, "DELETE", "/ledger-checks/{id}", "mechops:ledger:write", h.deleteLedgerCheck)

	// A5. **`GET /spare-forecasts` 已按 PRD-001 §2.3.3（裁决③）删除**。
	//
	// 三条理由（写在这里，因为"为什么留表不留端点"半年后一定会被再问一次）：
	//   ① 表 `mechops_spare_forecasts` 在说明书 §5.1 的 40 张表内，属一期范围内的
	//      数据对象 —— 保留表、model、store 与 T-55 的月度累积 worker；
	//   ② 累积是**时间函数**：`months_required = 12` 只有"从今天开始逐月攒"才可能
	//      达标，删 worker 等于把 FR-606 的二期前置条件永久推后 12 个月；
	//   ③ 被删的是**对外查询入口**（FR-606 标 P2/二期），且前端零调用。
	// 键 `mechops:spare:list` 仍被 18 条备件读路由使用，RouteKeys 不受影响。

	// A6. 备件主数据、故障绑定与替代（T-36 / FR-503）。
	//
	// 十四条路由，**新增一个权限键** `mechops:stock:write`（A/S 持有）。
	//
	// 三条规矩：
	//   ① 读用 `spare:list`、写用 `stock:write`（T51-07 重挂：此前读借的是
	//      `resources:list`）。为什么不复用 `resources:write`：备件主数据是
	//      **台账**，库存是**物账**，44 键的行级过滤必须能把两者分开授 ——
	//      合并之后"只让他管台账、不让他动库存"这件事就再也表达不出来。
	//      五角色都持 `spare:list`，所以重挂对内置角色是零行为变化；它换来的
	//      是"备件页的入口键 == 它的读端点键"（菜单 spare 的 obj_act 同步改成
	//      spare:list，否则入口可见而页面 403）。
	//   ② `/fault-bindings` 是**顶层段**，不在 `/spare-parts` 下面：工单详情手里
	//      只有「设备类型 + 故障码」，没有备件 id。段数（1 段）与 `/spare-parts`
	//      （1 段）同级但字面不同，chi 按整段字面匹配，不冲突。
	//   ③ 全部子资源路径都 ≥3 段（`/spare-parts/{id}/bindings`），与
	//      `/spare-parts/{id}`（2 段）不同段数，不存在"被通配段吃掉"的问题。
	h.r(r, "GET", "/spare-parts", "mechops:spare:list", h.listSpareParts)
	h.r(r, "POST", "/spare-parts", "mechops:stock:write", h.createSparePart)
	h.r(r, "GET", "/spare-parts/{id}", "mechops:spare:list", h.getSparePart)
	h.r(r, "PATCH", "/spare-parts/{id}", "mechops:stock:write", h.updateSparePart)
	// 停产的两步（先预览影响面、再确认）共用这一个端点：`confirm` 是请求体里
	// 的一个布尔值，而不是两条路由。两条路由会让"预览"与"执行"变成两个不同的
	// 权限面，而它们要表达的是同一件事的两个阶段。
	h.r(r, "POST", "/spare-parts/{id}/discontinue", "mechops:stock:write", h.discontinueSparePart)
	h.r(r, "GET", "/spare-parts/{id}/bindings", "mechops:spare:list", h.listSpareBindings)
	h.r(r, "POST", "/spare-parts/{id}/bindings", "mechops:stock:write", h.createSpareBinding)
	h.r(r, "DELETE", "/spare-parts/{id}/bindings/{bid}", "mechops:stock:write", h.deleteSpareBinding)
	h.r(r, "GET", "/fault-bindings", "mechops:spare:list", h.listFaultBindings)
	h.r(r, "GET", "/spare-parts/{id}/substitutes", "mechops:spare:list", h.listSpareSubstitutes)
	h.r(r, "POST", "/spare-parts/{id}/substitutes", "mechops:stock:write", h.createSpareSubstitute)
	h.r(r, "PATCH", "/spare-parts/{id}/substitutes/{sid}", "mechops:stock:write", h.updateSpareSubstitute)
	h.r(r, "DELETE", "/spare-parts/{id}/substitutes/{sid}", "mechops:stock:write", h.deleteSpareSubstitute)
	// 缺件替代推荐（R-36-5）。读键：它不改任何东西，只是把"还有没有别的选择"
	// 算出来 —— 而现场技师（F）恰恰是最需要看这一屏的人，他没有 stock:write。
	h.r(r, "GET", "/spare-parts/{id}/alternatives", "mechops:spare:list", h.spareAlternatives)

	// A7. 两级库存、看板、补货与领用（T-37 / FR-504）。十四条路由。
	//
	// 四条规矩：
	//   ① 读用 `spare:list`、写用 `stock:write`（与 T-36 同一对键；T51-07 重挂）。
	//      **唯一例外是 replace-back**：它用 `orders:write`，因为写它的人是
	//      现场把件换回去的技师（F 有 orders:write，刻意没有 stock:write）。
	//      用错键的后果是"件换回来了但标记不了 → 这张单永远关不掉"（门禁死锁）。
	//   ② `/stock-levels/{id}/empty-scans` 是**动作型子资源**（4 段），与
	//      `/stock-levels/{id}`（3 段）不同段数，不存在被通配段吃掉的问题。
	//   ③ `/stock-movements/{id}/replace-back` 同理。
	//   ④ 扫码空箱返回 **200**（不是 201）：幂等接口的两种结果（新建 / 命中既有）
	//      用同一个状态码 + 一个 `existing` 布尔位，前端不必按两个分支渲染。
	h.r(r, "GET", "/stock-locations", "mechops:spare:list", h.listStockLocations)
	h.r(r, "POST", "/stock-locations", "mechops:stock:write", h.createStockLocation)
	h.r(r, "PATCH", "/stock-locations/{id}", "mechops:stock:write", h.updateStockLocation)
	h.r(r, "GET", "/stock-levels", "mechops:spare:list", h.listStockLevels)
	h.r(r, "POST", "/stock-levels", "mechops:stock:write", h.createStockLevel)
	h.r(r, "PATCH", "/stock-levels/{id}", "mechops:stock:write", h.updateStockLevel)
	h.r(r, "POST", "/stock-levels/{id}/empty-scans", "mechops:stock:write", h.scanEmptyLevel)
	h.r(r, "GET", "/replenishments", "mechops:spare:list", h.listReplenishments)
	h.r(r, "POST", "/replenishments", "mechops:stock:write", h.createReplenishment)
	h.r(r, "GET", "/replenishments/{id}", "mechops:spare:list", h.getReplenishment)
	h.r(r, "POST", "/replenishments/{id}/receipts", "mechops:stock:write", h.receiveReplenishment)
	h.r(r, "GET", "/stock-movements", "mechops:spare:list", h.listStockMovements)
	h.r(r, "POST", "/stock-movements/{id}/replace-back", "mechops:orders:write", h.markReplacedBack)
	// 汇总重算（R-37-11）。端点属 T-37、存储方法由 T-36 交付 —— 这里只是挂路由。
	h.r(r, "POST", "/spare-parts/{id}/stock-recount", "mechops:stock:write", h.recountPartStock)

	// A8. 盘点与账面变动 409（T-38 / FR-505）。十二条路由。
	//
	// 三条规矩：
	//   ① **两个静态段必须排在 `/stocktakes/{id}` 之前**：`preview` 与 `summary`
	//      都是 2 段静态路径，而 chi 按整段字面匹配 —— 放后面会被 `{id}` 吃掉，
	//      表现为"预览接口报 404 说找不到 id=preview 的盘点单"。
	//   ② 读用 `spare:list`、写用 `stock:write`（与前两片同一对键；T51-07 重挂）。
	//      建单/提交按 R-38-10 只该给库管角色，而 `stock:write` 正是 A/S 持有、
	//      O/V/F 没有的那个键 —— 不需要新的权限键。
	//   ③ `POST /{id}/items/{itemId}/exclude` 是 5 段动作型子资源，与
	//      `/{id}/items`（4 段）不同段数，不存在被通配段吃掉的问题。
	h.r(r, "GET", "/stocktakes", "mechops:spare:list", h.listStocktakes)
	h.r(r, "GET", "/stocktakes/preview", "mechops:spare:list", h.previewStocktake)
	h.r(r, "GET", "/stocktakes/summary", "mechops:spare:list", h.stocktakeSummary)
	h.r(r, "POST", "/stocktakes", "mechops:stock:write", h.createStocktake)
	h.r(r, "GET", "/stocktakes/{id}", "mechops:spare:list", h.getStocktake)
	h.r(r, "DELETE", "/stocktakes/{id}", "mechops:stock:write", h.deleteStocktake)
	h.r(r, "GET", "/stocktakes/{id}/items", "mechops:spare:list", h.listStocktakeItems)
	h.r(r, "PATCH", "/stocktakes/{id}/items", "mechops:stock:write", h.patchStocktakeItems)
	h.r(r, "POST", "/stocktakes/{id}/items", "mechops:stock:write", h.createStocktakeItem)
	h.r(r, "POST", "/stocktakes/{id}/items/{itemId}/exclude", "mechops:stock:write", h.excludeStocktakeItem)
	h.r(r, "POST", "/stocktakes/{id}/submit", "mechops:stock:write", h.submitStocktake)
	h.r(r, "POST", "/stocktakes/{id}/reopen", "mechops:stock:write", h.reopenStocktake)

	// B. collection
	h.r(r, "GET", "/collect/profiles", "mechops:collect:list", h.listProfiles)
	h.r(r, "POST", "/collect/profiles", "mechops:collect:write", h.createProfile)
	h.r(r, "PATCH", "/collect/profiles/{id}", "mechops:collect:write", h.updateProfile)
	h.r(r, "DELETE", "/collect/profiles/{id}", "mechops:collect:write", h.deleteProfile)
	h.r(r, "GET", "/collect/targets", "mechops:collect:list", h.listTargets)
	h.r(r, "POST", "/collect/targets", "mechops:collect:write", h.createTarget)
	h.r(r, "DELETE", "/collect/targets/{id}", "mechops:collect:write", h.deleteTarget)
	h.r(r, "PATCH", "/collect/targets/{id}", "mechops:collect:write", h.patchTarget)
	h.r(r, "POST", "/collect/targets/{id}/test", "mechops:collect:test", h.testTarget)
	h.r(r, "POST", "/collect/dispatch", "mechops:collect:dispatch", h.dispatch)
	// T-15 三档遥测：预览只读；应用复用 dispatch 的 generation 语义。
	h.r(r, "GET", "/collect/tiers/preview", "mechops:collect:list", h.previewTiers)
	h.r(r, "POST", "/collect/tiers/apply", "mechops:collect:dispatch", h.applyTiers)
	h.r(r, "GET", "/collect/adapters", "mechops:collect:list", h.listAdapters)

	// T-16 / FR-207 按需深采（会话制，FR-201 的 B-3 裁决）。三条端点，
	// **0 个新权限键**：全部挂 mechops:collect:test（A/D 持有），理由见
	// handler_deepdive.go 文件头 ①。
	//
	// 段数：POST /collect/deep（2 段）、GET /collect/deep（2 段）、
	// POST /collect/deep/{id}/stop（4 段）与既有的 /collect/tiers/*、
	// /collect/targets/* 按整段字面匹配，互不冲突。
	h.r(r, "GET", "/collect/deep", "mechops:collect:test", h.listDeepDives)
	h.r(r, "POST", "/collect/deep", "mechops:collect:test", h.startDeepDive)
	h.r(r, "POST", "/collect/deep/{id}/stop", "mechops:collect:test", h.stopDeepDive)

	h.r(r, "GET", "/collect/health", "mechops:collect:list", h.collectHealth)
	// T-17 时序质量：四值原因分布 + 归一完整度（FR-206）。
	h.r(r, "GET", "/collect/quality", "mechops:status:list", h.collectQuality)

	// C. status
	h.r(r, "GET", "/status/current", "mechops:status:list", h.listStatusCurrent)
	h.r(r, "GET", "/status/current/{resourceId}", "mechops:status:list", h.getStatusCurrent)
	h.r(r, "GET", "/status/history", "mechops:status:list", h.listStatusHistory)
	h.r(r, "GET", "/status/metrics", "mechops:status:list", h.queryMetrics)
	h.r(r, "GET", "/status/overview", "mechops:status:list", h.overview)
	h.r(r, "GET", "/availability", "mechops:status:list", h.availability)
	h.r(r, "GET", "/availability/export", "mechops:status:export", h.exportAvailability)
	h.r(r, "PATCH", "/status/manual", "mechops:status:manual", h.manualStatus)

	// D. alerts
	h.r(r, "GET", "/alert-levels", "mechops:alerts:list", h.listAlertLevels)
	h.r(r, "GET", "/rule-templates", "mechops:alerts:list", h.listRuleTemplates)
	h.r(r, "POST", "/rule-templates", "mechops:alerts:write", h.createRuleTemplate)
	h.r(r, "PATCH", "/rule-templates/{id}", "mechops:alerts:write", h.updateRuleTemplate)
	h.r(r, "DELETE", "/rule-templates/{id}", "mechops:alerts:write", h.deleteRuleTemplate)
	h.r(r, "POST", "/rule-templates/{id}/preview", "mechops:alerts:write", h.previewRuleTemplate)
	h.r(r, "POST", "/rule-templates/{id}/instantiate", "mechops:alerts:write", h.instantiateRuleTemplate)
	// T-19：规则生命周期。四种动作一个端点（promote/demote/retire/evaluate）。
	//
	// T51-07：键从借用的 `alerts:write` 改成自有的 **mechops:governance:write**。
	// 为什么必须分开：`alerts:write` 是"改这条规则的内容"（阈值、窗口、静默策略），
	// 而 `governance:write` 是"批准这条规则上线/下线"—— 后者是治理动作，
	// 让同一个人既写又批等于把发布评审变成自审。矩阵里只有 A（运维管理员）持
	// 该键，S/D/V/F 都不持 —— 与今天"只有 A 能 stage"的事实逐字节相同，
	// 变的只是键名，所以对内置角色零行为变化。
	h.r(r, "POST", "/rule-templates/{code}/stage", "mechops:governance:write", h.ruleStage)
	h.r(r, "GET", "/alerts", "mechops:alerts:list", h.listAlerts)
	// T-20 红黑榜。放在 /alerts/{id} 之前：静态段优先，不依赖路由库的匹配顺序。
	h.r(r, "GET", "/alerts/quality-board", "mechops:alerts:list", h.alertQualityBoard)
	h.r(r, "GET", "/alerts/quality-board/export", "mechops:alerts:export", h.exportAlertQualityBoard)
	// T-21 标注闭环（FR-305）。三条规矩：
	//   ① 静态段 /alerts/labels/* 排在通配段 /alerts/{id} 之前（同 quality-board）；
	//   ② 单条标注读写用 **orders 域键**，不用 alerts 域键 —— F（现场技师）有
	//      orders:write/list、刻意没有 alerts:*，而关单门禁挂在 orders:write 上；
	//      用 alerts 会让 F 陷入"必须先标注才能关单、但没有标注权限"的死锁。
	//   ③ 聚合用 alerts:list，**导出用自有的 alerts:export**（P0-3.1）。
	//      T-51 之前这两条导出借 alerts:list，而 V 持 alerts:list —— 于是 V
	//      能拿到 200 CSV，"V 不能把数据带走"在这两个端点上不成立。改成自有键
	//      后 A/D/S 持（都是本来就能导出的角色），V/F 不持。
	h.r(r, "GET", "/alerts/labels/rate", "mechops:alerts:list", h.labelRate)
	h.r(r, "GET", "/alerts/labels/export", "mechops:alerts:export", h.exportLabels)
	h.r(r, "GET", "/alerts/{id}", "mechops:alerts:list", h.getAlert)
	h.r(r, "GET", "/alerts/{id}/label", "mechops:orders:list", h.getAlertLabel)
	h.r(r, "POST", "/alerts/{id}/label", "mechops:orders:write", h.putAlertLabel)
	h.r(r, "POST", "/alerts/{id}/ack", "mechops:alerts:ack", h.ackAlert)
	h.r(r, "POST", "/alerts/{id}/silence", "mechops:alerts:ack", h.silenceAlert)
	h.r(r, "POST", "/alerts/{id}/escalate", "mechops:alerts:escalate", h.escalateAlert)
	h.r(r, "POST", "/alerts/{id}/resolve", "mechops:alerts:ack", h.resolveAlert)
	h.r(r, "GET", "/alert-events", "mechops:alerts:list", h.listAlertEvents)
	h.r(r, "GET", "/notifications/deliveries", "mechops:alerts:list", h.listDeliveries)
	// T-18 症状收敛影子报表。**放在 /alerts/{id} 之外的新前缀段**：将来加
	// /symptoms/{id} 时静态段仍要排在通配段前面（同 /alerts/quality-board 的
	// 规矩）。权限键复用 mechops:alerts:list —— 读的是同一批 incident 的聚合，
	// 且本期不开前端入口，新键会变成 /permissions/me 里一个没有页面能加载的
	// 可见项。
	// T-23 下钻：GET /symptoms（点一个功能体看它的症状）。
	// 静态段 /symptoms/shadow 已在下面单独注册，两段不冲突（chi 按整段匹配）。
	h.r(r, "GET", "/symptoms", "mechops:alerts:list", h.symptomList)
	h.r(r, "GET", "/symptoms/shadow", "mechops:alerts:list", h.symptomShadow)
	// T-29 症状转单：把一条症状变成一张待派工单。
	//
	// 权限键复用 **mechops:orders:write**（不是 alerts:write）：建单动作属于
	// orders 域，与 POST /orders 同键；而 F（现场技师）有 orders:write、刻意没有
	// alerts:write，用 alerts 会让"最该派单的那几条症状"只有调度能转。
	// 读症状用 alerts:list（T-23 已定），不需要新键。
	//
	// 路径段数与 /symptoms/shadow 不同（3 段 vs 2 段），chi 按段匹配，不冲突；
	// 但 `{id}` 段仍然只吃 GET 之外的这一条 POST，不会抢走 /symptoms/shadow。
	h.r(r, "POST", "/symptoms/{id}/orders", "mechops:orders:write", h.createSymptomOrder)

	// E. diagnosis & work orders
	h.r(r, "GET", "/diagnosis/topology", "mechops:diagnosis:list", h.diagnosisTopology)
	h.r(r, "GET", "/diagnosis/impact", "mechops:diagnosis:list", h.diagnosisImpact)
	h.r(r, "GET", "/diagnosis/investigation/{incidentId}", "mechops:diagnosis:list", h.investigation)
	// T-31 根因候选 Top-5。
	//
	// 与 /diagnosis/investigation/{incidentId} **并列而不是嵌套**：前者是快照
	// （AI 报告，可缓存），后者是实时重算（拓扑 + 活跃告警 + 历史，不可缓存）。
	// 两条路由都是静态段，与既有 {incidentId} 通配段不冲突（chi 按整段匹配）。
	//
	// 权限键复用 mechops:diagnosis:list —— 读的是同一批诊断数据；新键会变成
	// /permissions/me 里一个没有页面能加载的可见项（同 /symptoms 的先例）。
	h.r(r, "GET", "/diagnosis/root-causes", "mechops:diagnosis:list", h.rootCauses)
	// T-46 / T-47 诊断线（AI 线）的两条**只读**报表端点。
	//
	// 权限键**复用既有的两个**（零新增键，键面 45 冻结）：
	//   merge/shadow      ← alerts:list   （数据源是 alert_incidents 的设备级聚合，
	//                                      与 /alerts、/symptoms、/symptoms/shadow
	//                                      同源同敏感级；handler_symptom.go:55
	//                                      已经为"复用 alerts:list 而不新建键"
	//                                      写过原话）
	//   root-cause/quality ← diagnosis:list（它质询的是上面这条 /diagnosis/root-causes）
	// 两个键的持有者集合完全相同（A/D/S/V），所以这次选择不改变任何授权面。
	// 路由段数都是 4 段且全静态，与 /diagnosis/{incidentId}、/symptoms/shadow
	// 按段匹配，不冲突。
	h.r(r, "GET", "/ai-eval/merge/shadow", "mechops:alerts:list", h.mergeShadow)
	h.r(r, "GET", "/ai-eval/root-cause/quality", "mechops:diagnosis:list", h.rootCauseQuality)
	// T-48 评测台（金标集 / 证据卡 / 一键回退）：6 条端点，**0 个新权限键**。
	//
	// 为什么这 6 条的写端点也挂 `mechops:governance:write`（第 46 键没有开）：
	//   · 语义一致：`governance:write` 本来就是"批准上线/下线"（见上面 T51-07 的
	//     那段原话），"批准一个 AI 模型上线"是同一件事；
	//   · 授权面一致：矩阵里只有 A 持该键 ⇒ 评测台"看得到（A/D/S/V 都能读）、
	//     批得只有 A 能批"，与知识发布、规则 stage 的分权同源；
	//   · 代价：扩第 46 键要动 KeyCount × 5 处矩阵 + casbin 种子 + 126 条 p 行 +
	//     9 处测试字面量，而这不是收益 —— 就是把同一把钥匙换个名字。
	// 绝不用 `alerts:list` 承载写：V 持 `alerts:list`，那会让只读角色拿到"批准
	// AI 模型上线"的能力（同 T-51 P0-3.1 为"V 能取走 CSV"专门开一个键的先例）。
	//
	// 读端点沿用既有两个读键（合并/金标面 → alerts:list，证据卡面 →
	// diagnosis:list），两个键的持有者集合完全相同（A/D/S/V）⇒ 授权面零变化。
	// 六条全部是静态段或 4 段路径，与 /ai-eval/merge/shadow 等 3 段路径按段匹配，
	// 不冲突。
	h.r(r, "GET", "/ai-eval/golden-cases", "mechops:alerts:list", h.goldenCases)
	h.r(r, "POST", "/ai-eval/golden-cases", "mechops:governance:write", h.importGoldenCases)
	h.r(r, "GET", "/ai-eval/models", "mechops:alerts:list", h.anomalyModels)
	h.r(r, "POST", "/ai-eval/models/{code}/evidence-cards", "mechops:governance:write", h.issueEvidenceCard)
	h.r(r, "GET", "/ai-eval/models/{code}/evidence-cards", "mechops:diagnosis:list", h.evidenceCards)
	h.r(r, "POST", "/ai-eval/models/{code}/stage", "mechops:governance:write", h.moveModelStage)
	h.r(r, "GET", "/orders", "mechops:orders:list", h.listOrders)
	h.r(r, "POST", "/orders", "mechops:orders:write", h.createOrder)
	// T-30 单均成本。**必须排在 `/orders/{id}` 之前**：`cost-summary` 是静态段，
	// 排在通配段之后会被 `{id}` 吃掉（与 `/alerts/quality-board` 同一规矩）。
	h.r(r, "GET", "/orders/cost-summary", "mechops:orders:list", h.orderCostSummary)
	h.r(r, "GET", "/orders/review-rate", "mechops:orders:list", h.orderReviewRate)
	h.r(r, "GET", "/orders/{id}", "mechops:orders:list", h.getOrder)
	// T-30 成本补录（工时 / 备件金额 / 外委金额）。复用 orders:write ——
	// F（现场技师）有这个键，现场能填工时与备件金额是必须的，否则成本永远
	// 填不上；零新增权限键。
	h.r(r, "PATCH", "/orders/{id}/cost", "mechops:orders:write", h.updateOrderCost)
	// T-32 成本读面（任务书 §7.2 列了 GET /orders/{id}/cost，T-30 只落了 PATCH
	// 与 /orders/cost-summary）。**薄端点**：返回的对象与 `GET /orders/{id}` 响应
	// 里 `cost` 段逐字段相同，不新增任何计算逻辑。
	//
	// 段数（3 段）与 `/orders/{id}`（2 段）不同，chi 按整段匹配，所以不存在
	// "被通配段吃掉"的问题 —— 与 cost-summary 那种静态 2 段的情形不同。
	h.r(r, "GET", "/orders/{id}/cost", "mechops:orders:list", h.getOrderCost)
	// T-32 派单候选与代派。
	//
	// 为什么候选是订单的**只读子资源**而不是 `POST /dispatch/candidates`：
	// 候选是"这张单"的派生视图，只读、幂等；POST 会暗示副作用，而写入是下一条
	// 路由的事（"只出候选，人工选定才写工单"）。
	//
	// 权限：候选复用 orders:list（读的是"谁可以接这张单"，属于订单读面；
	// V 只读不写正合适），代派复用 orders:write（与 POST /orders 同键）。
	// **不用 orders:action** —— 那是处置动作（O 专属），而 S（路段管理员）没有
	// 该键，排班与派单恰恰是路段管理员的日常。零新增权限键。
	h.r(r, "GET", "/orders/{id}/assign-candidates", "mechops:orders:list", h.assignCandidates)
	h.r(r, "POST", "/orders/{id}/assign", "mechops:orders:write", h.assignOrder)
	h.r(r, "POST", "/orders/{id}/events", "mechops:orders:write", h.transitionOrder)
	h.r(r, "POST", "/orders/{id}/review", "mechops:orders:write", h.reviewOrder)
	// PRD-001 §2.3.2（裁决③）：`POST /orders/{id}/actions` 已删除（FR-404 标
	// P2/二期，PRD 的阅读指引写明"凡二期能力不得计入一期验收"）。
	//
	// 连带删掉：handler `orderAction`、biz `RunOrderAction`、以及同一批下线的
	// `GET /extension-points/skills`（见下）。
	// **保留**：审计常量 `mechops_order_action` 与工单事件类型 `action`
	// （`mechops_work_order_events` 是 append-only 事实日志，历史行必须仍被
	// 判为合法）；权限键 `mechops:orders:action` 保留在 45 键闭集内并记进
	// `mechopsperm.PendingEndpoints`（欠账 2 / Max 2）—— S 仍按 §2.4 M4
	// 「域内读写」持有它，端点由二期交付。
	// T-55 备件领用：写在工单下（领用必须关联工单），用 orders:write。
	// V 没有该键 —— 与"V 不能改工单"的既有语义一致。T-37 的
	// POST /spare-issues（带库存原子扣减）落地时复用同一个 biz 用例。
	h.r(r, "POST", "/orders/{id}/part-issues", "mechops:orders:write", h.recordPartIssue)

	// E2. 技术员画像（T-32 / FR-403）。
	//
	// 三条路由，**零新增权限键**；三条都不是通配段，`/technicians` 不会被
	// `/orders/{id}` 之类吃掉（chi 按整段字面匹配，`technicians` 是静态段）。
	//
	// 三条规矩：
	//   ① 读用 orders:list（花名册是派单面板的一部分，A/O/S/F 全有该键；
	//      F 只读且仍然过 dom 过滤）；
	//   ② 写用 orders:write，但 **F 的写面只有自己的 on_duty**（用例里判：
	//      `sc.RoleIn(site.Dom)` + `patch.touchesAnythingButOnDuty()`）。照字面
	//      实现会让 F 给自己加技能、给别人改班组、给比自己级别高的人开在岗；
	//   ③ **没有 DELETE** —— 停用由 on_duty=false 与 IAM 账号状态表达，
	//      删行会让历史工单的 assignee_id 变悬空（与 T-21 同一条理由）。
	h.r(r, "GET", "/technicians", "mechops:orders:list", h.listTechnicians)
	h.r(r, "POST", "/technicians", "mechops:orders:write", h.createTechnician)
	h.r(r, "PATCH", "/technicians/{id}", "mechops:orders:write", h.updateTechnician)

	// E3. 巡检计划与执行（T-34 / FR-501）。
	//
	// 六条路由，**新增一个权限键**（`mechops:inspection:list`）。
	//
	// 三条规矩：
	//   ① 读用 `inspection:list`；**写面在 T51-07 拆成两个键**：
	//        `inspection:plan`  —— 编计划 / 启停（POST·PATCH /inspection/plans）
	//        `inspection:write` —— 执行与补传（POST /inspection/runs、H5 两条）
	//      为什么必须拆：`write` 从 T-24 起就给了 F，于是 F 能编计划、能改别人的
	//      巡检范围 —— 那是 P0-1.2 明确不许的（现场执行计划、从不编写计划）。
	//      拆的方向是"执行留 write（F 持有）、编计划改 plan（A/S 持有）"，
	//      **H5 已用 write 的两条路由不许动**（那是现场端执行）。
	//      对内置角色的净变化只有一条：F 失去"编计划"（这正是目的），
	//      其余角色的可见键集合一个都没变。
	//   ② `/inspection/runs/{id}/report` 是 4 段静态后缀，与 `/inspection/runs`
	//      （3 段）不冲突 —— chi 按整段匹配。它排在 `/inspection/runs` 之后注册，
	//      与 `/orders/cost-summary` 排在 `/orders/{id}` 之前那种"静态段必须抢先"
	//      的情形不同（段数不同，不存在被通配段吃掉的可能）。
	//   ③ POST /inspection/runs 同时是 T-39 的补传入口。它**不在 H5 组**：
	//      补传用的是 F 已有的 `inspection:write`，H5 组的 cookie 鉴权只服务
	//      企微内嵌浏览器，而补传可能来自 PC 或后台同步。
	h.r(r, "GET", "/inspection/plans", "mechops:inspection:list", h.listInspectionPlans)
	h.r(r, "POST", "/inspection/plans", "mechops:inspection:plan", h.createInspectionPlan)
	h.r(r, "PATCH", "/inspection/plans/{id}", "mechops:inspection:plan", h.updateInspectionPlan)
	h.r(r, "GET", "/inspection/runs", "mechops:inspection:list", h.listInspectionRuns)
	h.r(r, "POST", "/inspection/runs", "mechops:inspection:write", h.createInspectionRun)
	h.r(r, "GET", "/inspection/runs/{id}/report", "mechops:inspection:list", h.inspectionRunReport)
	// T-35 失败项转单。用 **orders:write** 而不是 inspection:write：它建出来的
	// 是一张工单，能改工单的人才该能造工单。F（现场技师）两个键都有，现场
	// 也能转；V 两个都没有。
	h.r(r, "POST", "/inspection/runs/{id}/orders", "mechops:orders:write", h.createInspectionRunOrder)

	// F. audit
	h.r(r, "GET", "/audit", "mechops:audit:list", h.listAudit)
	h.r(r, "GET", "/audit/export", "mechops:audit:export", h.exportAudit)
	h.r(r, "GET", "/audit/resource/{resourceId}", "mechops:audit:list", h.auditByResource)

	// G. permissions
	h.r(r, "GET", "/permissions/me", "", h.permissionsMe)
	h.r(r, "GET", "/permissions/domains", "mechops:iam:list", h.permissionsDomains)
	h.r(r, "POST", "/permissions/check", "mechops:iam:list", h.permissionsCheck)

	// H. 系统设置（T-52 / T-53）
	//
	// **四个端点共用 mechops:settings:write**，因为 T-52 只带来了这一个键
	// （T-51 的 D-2 拍板：键面冻结在 45，settings 域没有读键）。这不是"借用"：
	// settings:write 的 owner 任务就是本任务，本任务交付的就是它的端点。
	//
	// 为什么不拆一个读键出来：AddOneKey 会让 KeyCount 从 45 变 46，进而让
	// T-51 的 `45 − 5 = 40` 与 QA 的 `KeyCount != 45` 两条门禁同时变红。而这一页
	// **没有任何"能读不能写"的角色**（只有 mechops_admin 持 settings:write），
	// 所以拆键买不到任何授权精度。理由与登记见 permissions_uc.go 的
	// menuWriteKeyAsReadKey。
	h.r(r, "GET", "/settings", "mechops:settings:write", h.getOpsSettings)
	h.r(r, "PATCH", "/settings", "mechops:settings:write", h.updateOpsSettings)
	// 测试消息不是"发一条告警"：它是**配置验证**动作，所以挂 settings:write
	// 而不是 alerts:write（后者是"改告警"，D/S 也持有，不该让它们给全员发测试消息）。
	h.r(r, "POST", "/notifications/test", "mechops:settings:write", h.testNotification)
	// 保留期现状（过期行计数）。它是"清理后过期数据为 0"的验收观测点，
	// 挂同一个键：能改保留期的人才需要看它现在删干净了没有。
	h.r(r, "GET", "/retention/status", "mechops:settings:write", h.getRetentionStatus)
	h.r(r, "GET", "/retention/archive", "mechops:settings:write", h.listRetentionArchive)
	h.r(r, "POST", "/retention/run", "mechops:settings:write", h.runRetention)

	// H. screen & views
	h.r(r, "GET", "/views/templates", "mechops:views:list", h.listViews)
	h.r(r, "POST", "/views/templates", "mechops:views:write", h.createView)
	h.r(r, "PATCH", "/views/templates/{id}", "mechops:views:write", h.updateView)
	h.r(r, "GET", "/views/screen", "mechops:screen:view", h.screen)
	// T-22 FA 层：三类示意图与下钻的数据源。静态段必须在 /views/screen 之后
	// 也仍然命中自己，路由库按段匹配，不冲突。
	h.r(r, "GET", "/views/screen/fas", "mechops:screen:view", h.screenFAs)
	h.r(r, "GET", "/views/overview", "mechops:views:list", h.viewsOverview)
	h.r(r, "GET", "/views/panels", "mechops:views:list", h.panels)

	// J. 知识库（T-44 / T-45，FR-601/602）。十二条路由，**零新增权限键**。
	//
	// 四条规矩：
	//
	//  ① 读用 `knowledge:list`（五角色全给）、写用 `knowledge:write`
	//     （**只有 A** —— roles.go 里 D/S/V/F 都只有 list）。这条事实决定了
	//     「发布需审核」在单管理员部署里只能靠**自审留痕**（note 必填 +
	//     self_reviewed=1 + 审计带该标记），硬性四眼原则会让发布功能直接不可用。
	//  ② **两个静态段必须排在 `{code}` 通配段之前**：`/knowledge/candidates` 与
	//     `/knowledge/search` 都是 2 段静态路径，而 `/knowledge/entries/{code}`
	//     是 3 段 —— 段数不同，chi 按整段匹配不冲突。但把 `search` / `candidates`
	//     写成 `/knowledge/entries/search` 就会被 `{code}` 吃掉（那就是"检索
	//     接口报 404 说找不到 code=search 的知识"）。设计上它们**不在** entries
	//     下面，正是为了连这种可能都不存在。
	//  ③ `POST .../hits` 用 **list** 而不是 write：语义是"我读了这条"，任何能读
	//     的人都能触发。用 write 会把它变成"只有管理员能承认自己读过"。
	//  ④ 十二条里有 **1 条 GET 带"副作用"争议**：`GET /knowledge/search` 不写库
	//     （`hit_count` 由 `/hits` 端点累加），所以它仍然是纯读。
	//
	// 权限销账：`knowledge:list` 与 `knowledge:write` 此前在
	// mechopsperm.PendingEndpoints 里（T-51 的 D-2 记账），本任务落端点后
	// 两行同时删除，欠账 4 → 2、RouteKeys 41 → 43 —— 一个提交里做完，否则
	// TestPendingEndpointsAreHonest 会红（"已挂路由但仍在欠账表里"）。
	h.r(r, "GET", "/knowledge/entries", "mechops:knowledge:list", h.listKnowledgeEntries)
	h.r(r, "POST", "/knowledge/entries", "mechops:knowledge:write", h.createKnowledgeEntry)
	h.r(r, "GET", "/knowledge/entries/{code}", "mechops:knowledge:list", h.getKnowledgeEntry)
	h.r(r, "PATCH", "/knowledge/entries/{code}", "mechops:knowledge:write", h.updateKnowledgeEntry)
	h.r(r, "DELETE", "/knowledge/entries/{code}", "mechops:knowledge:write", h.deleteKnowledgeEntry)
	h.r(r, "POST", "/knowledge/entries/{code}/publish", "mechops:knowledge:write", h.publishKnowledgeEntry)
	h.r(r, "POST", "/knowledge/entries/{code}/archive", "mechops:knowledge:write", h.archiveKnowledgeEntry)
	h.r(r, "POST", "/knowledge/entries/{code}/restore", "mechops:knowledge:write", h.restoreKnowledgeEntry)
	h.r(r, "POST", "/knowledge/entries/{code}/reindex", "mechops:knowledge:write", h.reindexKnowledgeEntry)
	// 引用被点开时累加（读语义，用 list 键）。
	h.r(r, "POST", "/knowledge/entries/{code}/hits", "mechops:knowledge:list", h.incKnowledgeHit)
	// T-48：从知识条目录一条问答金标（300 条知识问答的单个录入入口）。
	// 键用 **governance:write**（不是 knowledge:write）：金标集决定"模型能不能
	// 上线"，那是治理动作（与录根因金标、出证据卡同族）；两个键都只发 A，所以
	// 授权面零变化。
	h.r(r, "POST", "/knowledge/entries/{code}/eval-cases", "mechops:governance:write", h.createKnowledgeEvalCase)
	// 审核队列：读工单的 review_json（候选不是行，解析在 Go 侧）。
	h.r(r, "GET", "/knowledge/candidates", "mechops:knowledge:list", h.listKnowledgeCandidates)
	// 检索：`retrieval_mode` + `degraded` + 拒答 + 引用（§6.1）。拒答也是 200。
	h.r(r, "GET", "/knowledge/search", "mechops:knowledge:list", h.searchKnowledge)

	// K. 绩效与周期报表（T-49 / T-50，FR-704 / FR-705）。十三条路由，**零新增
	// 权限键**，全部挂既有的 `mechops:performance:list`。
	//
	// 四条规矩：
	//
	//  ① **为什么 5 条写路由能挂在一个"读键"上**：键面冻结（D-1 锁定 45 键，
	//     里面没有 performance:write），而 `performance:list` 事实上是 A/S 专属键
	//     （D/V/F 都没有，`roles.go` 三段逐一核过）—— 所以"读键承载写路由"不扩大
	//     任何授权面。真正要保的是 **V 不能看绩效、不能导出**（P0-3.1/3.2）：
	//     V 没有这个键 → 键级 403 + 一条 denied 审计。代价登记为 R-1。
	//  ② **`/performance/locks` 必须排在 `/performance` 之后注册不影响匹配**
	//     （chi 按整段字面匹配，`/performance` 只有 1 段），但两条路都是静态段，
	//     不存在被通配段吃掉的风险。
	//  ③ **`/reports/runs` 与 `/reports/schedules` 是 2 段静态段**，与
	//     `/reports/runs/{id}`（3 段）、`/reports/cost-analysis`（2 段静态）都不
	//     冲突：chi 按整段匹配，`cost-analysis` 与 `runs` 是不同的字面。
	//  ④ **权限销账**：`mechops:performance:list` 此前在
	//     mechopsperm.PendingEndpoints 里（T-51 的 D-2 记账），这十三条路由落地后
	//     该行删除，欠账 2 → 1、RouteKeys 43 → 44 —— **一个提交里做完**，否则
	//     TestPendingEndpointsAreHonest 会红（"已挂路由但仍在欠账表里"）。
	//     注意 `RouteKeys` 记的是"守卫键集合"不是"路由条数"：13 条路由只新增
	//     1 个键，所以它只长 1（43 → 44），不是 +13。
	h.r(r, "GET", "/performance", "mechops:performance:list", h.getPerformance)
	h.r(r, "GET", "/performance/locks", "mechops:performance:list", h.listPerformanceLocks)
	h.r(r, "POST", "/performance/locks", "mechops:performance:list", h.lockPerformance)
	// 导出留痕（FR-704 验收原文）：这条路由的**每一次**调用都要留一条
	// mechops_performance_export 审计，包括未锁时的实时数。
	h.r(r, "GET", "/performance/export", "mechops:performance:list", h.exportPerformance)

	h.r(r, "GET", "/reports/schedules", "mechops:performance:list", h.listReportSchedules)
	h.r(r, "POST", "/reports/schedules", "mechops:performance:list", h.createReportSchedule)
	h.r(r, "PATCH", "/reports/schedules/{id}", "mechops:performance:list", h.updateReportSchedule)
	h.r(r, "POST", "/reports/schedules/{id}/run-now", "mechops:performance:list", h.runReportScheduleNow)
	h.r(r, "POST", "/reports/runs", "mechops:performance:list", h.triggerReportRun)
	h.r(r, "GET", "/reports/runs", "mechops:performance:list", h.listReportRuns)
	h.r(r, "GET", "/reports/runs/{id}", "mechops:performance:list", h.getReportRun)
	h.r(r, "POST", "/reports/runs/{id}/redeliver", "mechops:performance:list", h.redeliverReportRun)
	h.r(r, "GET", "/reports/cost-analysis", "mechops:performance:list", h.costAnalysis)

	// I. extension points
	//
	// `GET /extension-points`（FR-906，非二期）保留；`GET /extension-points/skills`
	// 按 PRD-001 §2.3.2 删除（它是 FR-404 的技能清单，二期能力的前置）。
	h.r(r, "GET", "/extension-points", "mechops:types:list", h.extensionPoints)
}

// RegisterH5 mounts the field (H5) endpoints —— **16 条**（PRD-001 §2.4.1）。
//
// 单独一个入口而不是并进 Register：H5 路由组要**额外允许 cookie 鉴权**
// （企微内嵌浏览器拿不到 Authorization header），而 PC 组必须保持"只认
// header"。两组用不同的中间件实例，注册入口分开才不会被误并。
//
// 三条规矩（沿用 T-39 定下的、PRD-001 §2.4 之后仍然成立的三条）：
//
//	① 每条都是"同一个 biz 用例的第二条路由"：复用发生在用例层，不在路由层
//	   （H5 组要 AllowCookie，PC 组不能开）。
//	② **权限键与 PC 完全同键**，只有 `h5:use` 是 H5 专有的入口键。否则
//	   `/permissions/me` 会给同一个账号两个答案，现场看到的按钮与 PC 不一致。
//	③ 段数不冲突：`/h5/inspection/runs/{id}/results` 是 5 段（与 3 段的
//	   `/h5/inspection/runs` 不同）；`/h5/orders/{id}/result` 与
//	   `/h5/orders/{id}/part-issues` 同级但字面不同（chi 按整段匹配）。
//
// PRD-001 §2.2.3 的**键重挂**（`h5:use` 回归"H5 入口/只读面"语义）：
//
//	POST /h5/reports            h5:use  → orders:write     （与 POST /orders 同键）
//	GET  /h5/reports/preview    h5:use  → orders:list      （与 GET /orders 同键）
//	GET  /h5/inspection/tasks   h5:use  → inspection:list  （与 GET /inspection/* 同键）
//
// 为什么必须重挂：`h5:use` 的 act 桶是 **read**，而它原来同时承载
// `POST /h5/reports`（写）。V 在 §2.4 M8 里是"只读"—— 给她 h5:use 让她能进 H5、
// 能扫码看设备卡，可只要写路由还挂在同一个键上，她立刻就能建单。重挂之后
// `h5:use` 只留在**纯读/入口**路由（devices / resources / sync）与空键的
// 身份端点（session / me）上，V 的写面全部 403（键级短路 + denied 审计）。
//
// `GET /h5/me` 与 `POST /h5/session` 用**空键**：身份端点不挂 obj:act
// （与 `GET /permissions/me` 同形，见 Register 里的那条先例）。
func (h *Handler) RegisterH5(r chi.Router) {
	// ---- 身份（空键）----
	// 登录端点用 OAuth code 换身份，调用者此时还没有任何权限。
	// H5 登录端点：匿名可达（用企微 OAuth code 换会话 cookie），**不能套 h.r/guard**——
	// guard 的第一步就是 Scope()，而匿名请求没有 tenantctx → 401 mechops.unauthenticated
	// （47 上配好企微后实测；RegisterH5 的其余路由仍走 guard）。它也是 H5 组里唯一列入
	// auth.Options.PublicPaths 的路由（cmd/ongrid/http.go）。
	r.Post(basePath+"/h5/session", h.h5Session)
	// PRD-001 §2.4.2：H5 用 cookie，PC 的 /permissions/me 只认 header，所以现场端
	// 必须自带一份"我是谁 / 我能点什么 / 我有几件事要办"。
	h.r(r, "GET", "/h5/me", "", h.h5Me)

	// ---- 设备卡（h5:use = 只读入口）----
	// 两条路径共用同一个 handler：`/h5/resources/{code}` 是 §6.2 的措辞，
	// `/h5/devices/{code}` 是已有的措辞，**两条都留**（旧路径不许断）。
	// 非 F 走 GetResourceByCode + requireDomain，不写 last_scanned_by（§2.2.3）。
	h.r(r, "GET", "/h5/devices/{code}", "mechops:h5:use", h.h5Device)
	h.r(r, "GET", "/h5/resources/{code}", "mechops:h5:use", h.h5Device)

	// ---- 现场报修 ----
	// 重挂到 orders:write（原来借 h5:use）。`POST /h5/orders` 是别名，同一个
	// handler；`GET /h5/orders`（列表）已存在，方法不同不冲突。
	// 方法内部还会再校验一次 IsFieldScope —— 路由键被误授时那一层是最后一道。
	h.r(r, "POST", "/h5/reports", "mechops:orders:write", h.h5Report)
	h.r(r, "POST", "/h5/orders", "mechops:orders:write", h.h5Report)

	// ---- 填处置结果（PRD-001 §2.4.3）----
	// 只放 processing / resolved，关单与取消是 PC 的责任面（关单门禁挂在 PC 上）。
	h.r(r, "POST", "/h5/orders/{id}/result", "mechops:orders:write", h.h5OrderResult)

	// ---- 报修页预检 ----
	// 单独一条 GET 而不是塞进设备卡响应：设备卡会被离线缓存 7 天，而"在途单"
	// 必须是最新的 —— 缓存里带着一条已关闭的单会误导现场。
	// 键改成 orders:list（读的是"在途工单"，与 GET /orders 同键）。
	h.r(r, "GET", "/h5/reports/preview", "mechops:orders:list", h.h5ReportPreview)

	// ---- T-39：H5 巡检与领件 ----
	// `/h5/inspection/tasks` 重挂 inspection:list（与 PC 的 GET /inspection/* 同键；
	// V 有该键，与 §2.4 M5「读」一致）。
	h.r(r, "GET", "/h5/inspection/tasks", "mechops:inspection:list", h.h5InspectionTasks)
	h.r(r, "POST", "/h5/inspection/runs", "mechops:inspection:write", h.h5CreateInspectionRun)
	h.r(r, "POST", "/h5/inspection/runs/{id}/results", "mechops:inspection:write", h.h5MergeInspectionRunResults)
	h.r(r, "GET", "/h5/orders", "mechops:orders:list", h.h5Orders)
	h.r(r, "POST", "/h5/orders/{id}/part-issues", "mechops:orders:write", h.h5PartIssue)
	// 领件的第二条别名（§2.4.4）：请求体整形后落到同一个 IssueParts 用例。
	h.r(r, "POST", "/h5/spare/issue", "mechops:orders:write", h.h5SpareIssue)
	// 库存读在两边都是 spare:list（与 PC 的 18 条备件读同批重挂）。
	h.r(r, "GET", "/h5/stock-levels", "mechops:spare:list", h.h5StockLevels)

	// ---- 离线补传（PRD-001 §2.4.5）----
	//
	// ⚠️ **这一条是两层键校验，改它之前先读完这段**（R-5，最容易被人"顺手简化"）。
	//
	// 路由级只挂 `mechops:h5:use`（H5 入口键）。**逐条**按 item 的归属键再判一次：
	//
	//	report / order_result → mechops:orders:write
	//	inspection_run        → mechops:inspection:write
	//
	// 为什么不在路由上挂写键：一个批量入口只有一把钥匙。挂 `orders:write` 会让
	// "只有 orders:write 没有 inspection:write"的账号丢掉巡检补传（而现场补传
	// 最常失败的恰恰是巡检批）。为什么又不能只挂 `h5:use`：V 也持 `h5:use`
	// （§2.4 M8 的只读入口），只挂它就能让只读角色借 sync 建单。
	//
	// 两层都做才既正确又不越权。`h5Sync`（handler_h5.go）里的逐条判定与这里的
	// 路由键缺一不可；`routes_h5_spec62_test.go` 有一条"viewer 用 sync 提交
	// report → 该条 forbidden"的用例把这个不变量钉住。
	h.r(r, "POST", "/h5/sync", "mechops:h5:use", h.h5Sync)
	h.r(r, "POST", "/h5/security-events", "mechops:h5:use", h.h5SecurityEvent)
}

// routeKeyLog records every guard key registered through h.r.
//
// T-51 §3.3.1: the "keys with no endpoint" gate needs the set of keys the route
// table actually uses, and h.r is the table's single entry point — recording here
// is the one place that cannot miss a route. The assembly layer (cmd/ongrid) hands
// this set to internal/pkg/mechopsperm right after Register, which is when the
// whole table has been walked.
var (
	routeKeyMu  sync.Mutex
	routeKeyLog []string
)

// RouteKeys returns the guard keys registered so far, deduplicated.
func RouteKeys() []string {
	routeKeyMu.Lock()
	defer routeKeyMu.Unlock()
	seen := make(map[string]struct{}, len(routeKeyLog))
	out := make([]string, 0, len(routeKeyLog))
	for _, k := range routeKeyLog {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

func (h *Handler) r(r chi.Router, method, path, objAct string, fn http.HandlerFunc) {
	routeKeyMu.Lock()
	routeKeyLog = append(routeKeyLog, objAct)
	routeKeyMu.Unlock()
	wrapped := h.guard(objAct, fn)
	switch method {
	case "GET":
		r.Get(basePath+path, wrapped)
	case "POST":
		r.Post(basePath+path, wrapped)
	case "PATCH":
		r.Patch(basePath+path, wrapped)
	case "DELETE":
		r.Delete(basePath+path, wrapped)
	}
}

// guard authenticates the caller, evaluates obj:act, and records a denied
// audit event unconditionally when refusing (S-18 / VP-1..VP-8).
//
// T51-12：判定换成 `AllowedReason`（它多答一个"为什么"），并把原因码一路带到
// 审计行。**判定语义没变**：所有档案（off/shadow/enforce）的布尔答案与只调
// Allowed 时逐字节相同 —— Allowed 本来就是 AllowedReason 的薄包装。
//
// 两个入口互斥这件事必须在结构上成立，不能靠纪律：
//
//	键级拒绝 → h.denied(...) 然后 **return**，handler 一次都不会进；
//	行级拒绝 → handler 里 writeErr(...) 的 403 分支。
//
// 两者都只往**同一个请求级单槽**（auditctx.WithSlot）写一次，中间件在请求末尾
// Emit 一次。所以"一次 403 恰好一条审计"由槽的形状保证：多写只会覆盖，不会多行。
func (h *Handler) guard(objAct string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc, err := h.svc.Scope(r.Context())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		if objAct != "" {
			ok, code := h.svc.Domain().AllowedReason(r.Context(), sc, objAct)
			if !ok {
				h.denied(w, r, objAct, code)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), objActKey{}, objAct)))
	}
}

// denied emits the KEY-level 403 (the request never reaches the handler).
//
// 8 字段里这一层能填 6 个：actor（中间件从租户槽填）、obj_act（= action 列）、
// deny_code、path/method（payload）、status；target_type 固定 mechops、
// target_id 为空（键级拒绝没有对象）；center 为空 —— 键级拒绝没有"哪个中心"，
// 这是 PRD 允许的唯一一种空值，且只有这一种。
func (h *Handler) denied(w http.ResponseWriter, r *http.Request, objAct string, code biz.DenyCode) {
	auditmw.SetAuditEvent(r, auditctx.Event{
		Action: objAct, ResourceType: auditctx.ResourceMechops, Status: auditctx.StatusDenied,
		ErrorMessage: "mechops.forbidden",
		// 闭集外的/空的码一律兜底成 role_unresolved：审计里留空串与"没有这一行"
		// 无法区分（P0-6.3）。
		DenyCode: string(biz.DenyCodeOrFallback(code)),
		Payload:  deniedPayload(r.URL.Path, r.Method),
	})
	writeJSON(w, http.StatusForbidden, errorBody{Error: "forbidden", Message: "forbidden", Code: "mechops.forbidden"})
}

// deniedPayload is the two request-shape fields of the 8-field trail
// (payload.path / payload.method). No secret can travel here: the body is
// deliberately not read.
func deniedPayload(path, method string) map[string]any {
	return map[string]any{"path": path, "method": method}
}

// auditSuccess records one successful mutation or export (D-4). Read paths
// deliberately do not call it — audit_logs stays a curated trail of
// user-meaningful operations, matching the rest of the manager.
func auditSuccess(r *http.Request, action, resourceID, resourceName string, payload map[string]any) {
	auditmw.SetAuditEvent(r, auditctx.Event{
		Action:       action,
		ResourceType: auditctx.ResourceMechops,
		ResourceID:   resourceID,
		ResourceName: resourceName,
		Status:       auditctx.StatusSuccess,
		Payload:      payload,
	})
}

// auditFailure 记一条"动作失败"的审计（与 auditSuccess 对称）。
//
// 为什么失败也要留痕：审计在 auditmw、事务之外，事务回滚带不走它。而 409/400
// 的 details 只活在响应里 —— 没有这一条，"这张单在什么时候提交失败过、为什么"
// 在日志里毫无痕迹（T-37 的领用失败审计是同一理由，这里抽成共享助手）。
func auditFailure(r *http.Request, action, resourceID string, err error, payload map[string]any) {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["ok"] = false
	auditmw.SetAuditEvent(r, auditctx.Event{
		Action:       action,
		ResourceType: auditctx.ResourceMechops,
		ResourceID:   resourceID,
		Status:       auditctx.StatusFailure,
		ErrorCode:    errorCodeOf(err),
		ErrorMessage: err.Error(),
		Payload:      payload,
	})
}

// --- shared responses ---

// errorBody is the error envelope shared by every mechops endpoint (HLD 6.5).
//
// Details 是 T-29 加的**唯一**新字段，且 omitempty：只有带结构化补充信息的
// 两类 409 会填它（`mechops.order_duplicate` 的既有单、关单门禁的 blockers
// 全集）。其余端点的响应字节与改动前完全一致 —— 这是"局部修复不改响应结构"
// 那条规则的做法：只增字段，旧客户端忽略即兼容。
// errorBody 是 mechops 的错误响应体。
//
// PRD-001 §6.6 约定的形状是 {code, message, data}；本域历史契约是
// {error, code, details}（前端与大量单测按 error 字段解析）。两边不能二选一
// 硬切：直接把 error 改名会让所有既有调用方读不到文案。因此这里做成**超集**：
// message 与 error 同值，data 与 details 同值（均为同一内容），旧键原样保留。
// 新代码读 message/data，旧代码读 error/details，语义一致、不破坏兼容。
type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// PRD-001 §6.6 接口约定：错误体固定含 code / message / data 三个键。
	// data 无结构化补充时输出 null（不能 omitempty 丢键，否则客户端按
	// code/message/data 解析会拿不到契约字段）；details 仍只在结构化补充
	// 存在时出现；error 保留作为 message 的兼容别名。
	Data    any    `json:"data"`
	Error   string `json:"error"`
	Details any    `json:"details,omitempty"`
}

// detailedError 是"这个错误要在 409 body 里带 details"的契约。
//
// 实现它的有：order_guards.go 的 OrderConflictError / CloseGateError /
// EmergencyUnreplacedError（T-37 的未换回门禁）、spare_master_uc.go 的
// partCodeConflictError（T-36 的编码冲突）与 spare_stock_uc.go 的
// ShortageError / ruleError（T-37 的库存不足 / 跨中心 / 方向 / 点位冲突）。
// 400、403、404、500 里只有 ruleError 走 400 时**可能**带 details（方向类的
// 400 会带上"按哪条规则判的"），前端已按"400 可能没有 details"写了通用提示。
type detailedError interface{ ErrorDetail() any }

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if body == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func writeItems(w http.ResponseWriter, items any, total int64) {
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

func writeOK(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeErr maps sentinel errors onto the 12-row error table of HLD 6.5 and
// records a denied audit row for every 403 it emits (S-18). The request is
// needed for the audit slot; the guard's own refusal path (h.denied) sets
// the same slot one level up and returns before reaching here, so a single
// 403 still produces exactly one audit row.
//
// T51-12：行级拒绝在这一层补齐"拒的是哪个对象"。biz 抛的 *biz.DenyError 带
// Code / Business / Center / TargetType / TargetID，这里用 errors.As 取出来
// 填进 8 字段。**响应体一个字都不改**（DenyError.Error() 与改动前逐字节相同，
// code 仍是 mechops.forbidden）—— 细分只走 audit_logs 的两列新列。
func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	status, code := mapError(err)
	if status == http.StatusForbidden {
		// FR-109：403 的 code 不再一律改写成 mechops.forbidden —— 四个业务码
		// （code_self_approval / code_approve_forbidden / code_dom_forbidden /
		// code_export_forbidden）必须能被前端区分：它们的下一步动作完全不同
		// （换人审批 / 找管理员要权限 / 换本中心的单 / 无导出权）。
		//
		// 通用 403 仍然是 mechops.forbidden：mapError 对 ErrForbidden /
		// ErrTenantMismatch / DenyError 都返回它，所以既有响应体一个字节没变。
		// 审计行也跟着用同一个 code —— 那一列记录的是"客户端看到的码"，
		// 越界原因的细分仍走 deny_code（闭集 5 值）。
		action := objActFrom(r.Context())
		if action == "" {
			action = forbiddenAction
		}
		ev := auditctx.Event{
			Action:       action,
			ResourceType: auditctx.ResourceMechops,
			Status:       auditctx.StatusDenied,
			ErrorCode:    code,
			ErrorMessage: err.Error(),
			Payload:      deniedPayload(r.URL.Path, r.Method),
		}
		var deny interface {
			Deny() biz.DenyInfo
		}
		if errors.As(err, &deny) {
			info := deny.Deny()
			// 键级/行级共用 action 列（obj_act 保持今天的语义，routes_audit_test
			// 已断言）。路由没带 obj:act（装配缺陷）时保留 forbiddenAction。
			if info.ObjAct != "" {
				ev.Action = info.ObjAct
			}
			ev.Center = info.Center
			ev.DenyCode = string(biz.DenyCodeOrFallback(info.Code))
			if info.TargetType != "" {
				ev.ResourceType = info.TargetType
			}
			if info.TargetID != "" {
				ev.ResourceID = info.TargetID
			}
			// 业务动作进 payload.action（8 字段里的"action"）。只增一个键：
			// path/method 已经在里面了。
			payload := deniedPayload(r.URL.Path, r.Method)
			if info.Business != "" {
				payload["action"] = info.Business
			}
			ev.Payload = payload
		} else {
			// 不是 DenyError 的 403（裸 errs.ErrForbidden / TenantMismatch）。
			// 仍然要给出闭集内的原因码：留空等于让审计行看起来"不是拒绝"。
			ev.DenyCode = string(biz.DenyCodeOrFallback(""))
		}
		auditmw.SetAuditEvent(r, ev)
	}
	// mechops.internal 的错误**不回原文**（DT-C-01 的现场证据就是从响应体里读出了
	// `Error 1064 (42000): … near 'lines, COALESCE(SUM(CASE WHEN …'`）：那是一条
	// 未分类错误，原文里通常就是驱动的 SQL 片段 —— 表名、列名、别名全在里面，
	// 对调用方既没用（他改不了我们的 SQL），又是白送的结构泄露。
	//
	// 原始错误照旧进服务端日志（GORM 的 logger 会打 SQL 错误，这里再补一条带
	// path/method 的错误日志），排障靠日志、不靠把 SQL 甩给浏览器。
	//
	// 只压 mechops.internal 这一档：`mechops.performance_invariant_broken` 也是
	// 500，但它的文案与 details 是给人看的诊断（不变量破了），不能被这里吞掉。
	if code == "mechops.internal" {
		slog.Error("mechops: internal error",
			slog.String("method", r.Method), slog.String("path", r.URL.Path),
			slog.Any("err", err))
		msg := "mechops.internal: 服务端内部错误（原始原因已写服务端日志）"
		det := errorDetails(err)
		writeJSON(w, status, errorBody{
			Error: msg, Message: msg, Code: code,
			Details: det, Data: det,
		})
		return
	}
	msg, det := err.Error(), errorDetails(err)
	writeJSON(w, status, errorBody{Error: msg, Message: msg, Code: code, Details: det, Data: det})
}

// errorDetails 取出 409 的结构化补充信息（没有就返回 nil → 字段被 omitempty
// 丢掉，响应字节与改动前一致）。
func errorDetails(err error) any {
	var detailed detailedError
	if errors.As(err, &detailed) {
		return detailed.ErrorDetail()
	}
	return nil
}

func mapError(err error) (int, string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case errors.Is(err, errs.ErrUnauthorized):
		return http.StatusUnauthorized, "mechops.unauthenticated"
	// ---- FR-109 编码申请与审批（T-65）----
	//
	// 这九条**必须排在最前段**（在 errs.ErrForbidden / errs.ErrConflict /
	// errs.ErrInvalid 之前）：每个业务错误类型都同时命中专属哨兵与一个通用
	// 兜底哨兵（mapError 是顺序 switch）。写反了前端永远只看到
	// mechops.conflict / mechops.invalid_argument，拿不到 data 里的
	// {from,to,allowed} / {missing} / {expected,current} —— 而那几个字段正是
	// 这条错误唯一的出口（T-21/T-29/T-44/T-48 各踩过一次）。
	case errors.Is(err, biz.ErrCodeSelfApproval):
		return http.StatusForbidden, "mechops.code_self_approval"
	case errors.Is(err, biz.ErrCodeApproveForbidden):
		return http.StatusForbidden, "mechops.code_approve_forbidden"
	case errors.Is(err, biz.ErrCodeDomForbidden):
		return http.StatusForbidden, "mechops.code_dom_forbidden"
	case errors.Is(err, biz.ErrCodeExportForbidden):
		return http.StatusForbidden, "mechops.code_export_forbidden"
	case errors.Is(err, biz.ErrCodeRequestState):
		return http.StatusConflict, "mechops.code_request_state_invalid"
	case errors.Is(err, biz.ErrCodeDictDuplicate):
		return http.StatusConflict, "mechops.code_dict_duplicate"
	case errors.Is(err, biz.ErrCodeDictVersionConflict):
		return http.StatusConflict, "mechops.code_dict_version_conflict"
	case errors.Is(err, biz.ErrCodeNotApproved):
		// R-109-4 的三处守卫（进在役 / 启采集 / 贴标打印）。409 而不是 403：
		// 调用方有权限，错的是**这张单还没批** —— 能改的是时序（等审批）。
		return http.StatusConflict, "mechops.code_not_approved"
	case errors.Is(err, biz.ErrCodeDictMissing):
		// 400 而不是 409：请求内容错了（码不在字典里），能改的是请求本身。
		return http.StatusBadRequest, "mechops.code_dict_missing"
	case errors.Is(err, errs.ErrForbidden), errors.Is(err, errs.ErrTenantMismatch):
		return http.StatusForbidden, "mechops.forbidden"
	case errors.Is(err, biz.ErrTechnicianNotFound):
		// T-32：该 user_id 没有技术员档案。**必须排在 errs.ErrNotFound 之前**
		// （technicianNotFoundError.Is 同时命中两个哨兵，mapError 是顺序 switch）：
		// 排反了前端只看到 mechops.not_found，就没法把"这个人没登记，去名录里加"
		// 与"订单不存在"分开。
		return http.StatusNotFound, "mechops.technician_not_found"
	case errors.Is(err, errs.ErrNotFound):
		return http.StatusNotFound, "mechops.not_found"
	case errors.Is(err, biz.ErrNoContract):
		// FR-101: a non-icmp collection channel without an active contract.
		return http.StatusConflict, "mechops.no_contract"
	case errors.Is(err, biz.ErrContractConflict):
		// FR-101: (resource_type, vendor, model, version) already exists.
		return http.StatusConflict, "mechops.contract_conflict"
	case errors.Is(err, biz.ErrLabelRequired):
		// T-21 关单门禁。**必须排在 errs.ErrConflict 之前**：labelRequiredError
		// 同时 wrap 了 errs.ErrConflict，mapError 是顺序 switch，先命中的赢。
		// 写反了前端永远只看到 mechops.conflict，无法把它与"非法流转""复盘未
		// 提交"区分开，关单三问的弹窗就没有触发条件。
		return http.StatusConflict, "mechops.label_required"
	case errors.Is(err, biz.ErrOrderDuplicate):
		// T-29 判重（同 FA 同族已有在途单）。它与 mechops.conflict 同为 409，
		// 但客户端要据此弹"已有单 #345 正在处理（张三），仍然新建？"并提供
		// 理由输入框 —— 与"非法操作"是两个完全不同的分支。
		// **同样必须排在 errs.ErrConflict 之前**（OrderConflictError.Is 同时
		// 命中两个哨兵），这是 T-21 踩过的同一个坑。
		return http.StatusConflict, "mechops.order_duplicate"
	case errors.Is(err, biz.ErrResolutionRequired):
		// T-29 关单门禁的第一道（未填处置措施）。它也是全量条件，排在标注
		// （label_required）与复盘（conflict）之前；三者由 checkCloseGates
		// 一次收集，code 只报第一个。
		return http.StatusConflict, "mechops.resolution_required"
	case errors.Is(err, biz.ErrCostRateMissing):
		// T-30 成本费率未配置 / 配错了。**必须排在 errs.ErrConflict 之前**
		// （costRateError.Is 同时命中两个哨兵，mapError 是顺序 switch）：
		// 写反了前端只看到 mechops.conflict，就没法把"请先去系统设置配费率"
		// 这条可操作的提示与"非法操作"区分开。
		return http.StatusConflict, "mechops.cost_rate_missing"
	case errors.Is(err, biz.ErrTechnicianExists):
		// T-32 档案已存在（uk_tech_user）。**同样必须排在 errs.ErrConflict
		// 之前**：它不是"操作非法"，而是"这个人已经有档案了，去改他"
		// （details 直接给 technician_id）。
		return http.StatusConflict, "mechops.technician_exists"
	case errors.Is(err, biz.ErrDispatchCrossSection):
		// T-32 跨中心。用 409 而不是 403：调用方明明有 orders:write，403 会让
		// 他去求权限、找管理员，而真正的问题是"这个人不在你的路段" ——
		// **能改的是请求本身**（与 T-29 用 409 表达"同故障已有在途单"同一用法）。
		return http.StatusConflict, "mechops.dispatch_cross_section"
	case errors.Is(err, biz.ErrDispatchNotAllowed):
		// T-32 该状态不允许派单（processing 及之后：人已在干，改派等于抢活）。
		return http.StatusConflict, "mechops.dispatch_not_allowed"
	case errors.Is(err, biz.ErrPartCodeConflict):
		// T-36 备件编码重复（uk_part_code 命中活行）。**必须排在 errs.ErrConflict
		// 之前**（partCodeConflictError.Is 同时命中两个哨兵，mapError 是顺序
		// switch）：写反了前端只看到 mechops.conflict，拿不到 details 里的
		// 「占用者名称 + 状态 + 两个可执行动作」，而 R-36-1 的验收原文就是
		// 「不能只说重复」。
		return http.StatusConflict, "mechops.part_code_conflict"
	case errors.Is(err, biz.ErrEmergencyUnreplaced):
		// T-37 关单第四道门禁：领了「仅应急」的替代件还没换回（R-36-4）。
		// **必须排在 errs.ErrConflict 之前**（EmergencyUnreplacedError.Is 同时
		// 命中两个哨兵）：写反了前端只看到 mechops.conflict，就没法把"去登记
		// 换回"这个动作与"非法流转"分开，而 details 里正是待换回的逐条清单。
		return http.StatusConflict, "mechops.emergency_unreplaced"
	case errors.Is(err, biz.ErrStockShortage):
		// T-37 库存不足（整单未生效）。同上必须排在 errs.ErrConflict 之前：
		// 前端要靠这个 code 弹"逐行短缺"的表，而 mechops.conflict 是通用提示。
		return http.StatusConflict, "mechops.stock_shortage"
	case errors.Is(err, biz.ErrStockCrossSection):
		// T-37 跨中心（领用库位与工单不同中心 / 跨中心横向调拨）。409 而不是
		// 403：调用方明明有权限，能改的是请求本身（同 T-32 dispatch 的裁定）。
		return http.StatusConflict, "mechops.stock_cross_section"
	case errors.Is(err, biz.ErrLocationSiteConflict):
		// T-37 同一点位已有在用的站级柜（R-37-1）。它也不是"操作非法"，而是
		// "这个点位已经有一个柜子了，去用它"。
		return http.StatusConflict, "mechops.location_site_conflict"
	case errors.Is(err, biz.ErrStocktakeInProgress):
		// T-38 盘点进行中不可领件（设计 §5.4④）。**必须排在 errs.ErrConflict
		// 之前**（双哨兵）：写反了前端只看到通用冲突，拿不到"哪张单在盘、
		// 该找谁提交或放弃"。
		return http.StatusConflict, "mechops.stocktake_in_progress"
	case errors.Is(err, biz.ErrStocktakeBookChanged):
		// T-38 账面已变动（R-38-6）：整单拒绝 + reopen/abandon 两个动作。
		// 同样必须排在 errs.ErrConflict 之前 —— details 里的两个动作是这条
		// 错误唯一的出口（"只报错不给动作不算通过"）。
		return http.StatusConflict, "mechops.stocktake_book_changed"
	case errors.Is(err, biz.ErrReplenishmentClosed):
		// T-37 补货单已关闭（只有 open 的单能登记到货）。
		return http.StatusConflict, "mechops.replenishment_closed"
	case errors.Is(err, biz.ErrUnknownUser):
		// T-32 登记一个不存在的账号（目录可用时才判）。400 而不是 404：
		// 被引用的账号不存在，但**请求内容**写错了。
		return http.StatusBadRequest, "mechops.unknown_user"
	case errors.Is(err, biz.ErrInspectionConcurrentSubmit):
		// T-39 合并两次 CAS 落空。**必须排在 errs.ErrConflict 之前**（它同时
		// Is(errs.ErrConflict)）：前端要靠这个码区分"等一下重试"与"这条 run
		// 已经交不进去了、改为新建一条"。
		return http.StatusConflict, "mechops.inspection_concurrent_submit"
	case errors.Is(err, biz.ErrInspectionCrossSection):
		// T-51 P1-3：计划的 scope 解析出的设备跨了中心。**必须排在
		// errs.ErrConflict 之前**（conflictRule 同时命中两个哨兵，mapError 是
		// 顺序 switch）：写反了前端只看到 mechops.conflict，拿不到
		// details 里的 {dom, resource_ids, actions} —— 而"收窄 scope 还是
		// 换中心"正是这条错误的两个出口。
		return http.StatusConflict, "mechops.inspection_cross_section"
	case errors.Is(err, biz.ErrKnowledgeNotDraft):
		// T-44 状态机：对非 draft 条目做了只允许 draft 的动作（发布 / 重建索引）。
		// **必须排在 errs.ErrConflict 之前**（*NotDraftError.Is 同时命中两个哨兵，
		// mapError 是顺序 switch）：写反了前端只看到 mechops.conflict，拿不到
		// details 里的 {status, actions} —— 而"现在是什么状态、能做什么"正是
		// 这条错误唯一的出口。
		return http.StatusConflict, "mechops.knowledge_not_draft"
	case errors.Is(err, biz.ErrKnowledgeNotPublished):
		// 归档一个非 published 条目。排在 ErrConflict 之前（同一理由）。
		return http.StatusConflict, "mechops.knowledge_not_published"
	case errors.Is(err, biz.ErrKnowledgePublished):
		// 直接删一条已发布的知识。details 给 archive 动作 —— 已发布的知识可能
		// 正被别的工单的根因候选引用（引用带 entry_code + version），删掉之后
		// 那些引用指向空气。
		return http.StatusConflict, "mechops.knowledge_published"
	case errors.Is(err, biz.ErrKnowledgeOrderTaken):
		// 同一工单最多 1 条（uk_kb_source）。details 给既有 entry_code：
		// 只说"重复"会让人去翻列表，而他要的动作是**去改那一条**。
		return http.StatusConflict, "mechops.knowledge_order_taken"
	case errors.Is(err, biz.ErrKnowledgeSourceNotReviewed):
		// 来源工单还没复盘。409 而不是 400：请求内容没错，错的是**时序**
		// （先复盘再投稿），而人能做的只有"先去把复盘交掉"。
		return http.StatusConflict, "mechops.knowledge_source_not_reviewed"
	case errors.Is(err, biz.ErrKnowledgeCandidateStale):
		// 复盘被修订过，候选 title 已变（候选没有 ID，位置就是身份）。
		// details 回带**当前**候选列表，让人当场重新选。
		return http.StatusConflict, "mechops.knowledge_candidate_stale"
	case errors.Is(err, biz.ErrPeriodLocked):
		// T-49 重复锁（周期已锁）。**必须排在 errs.ErrConflict 之前**
		// （*PeriodLockedError.Is 同时命中两个哨兵）：写反了前端只看到
		// mechops.conflict，拿不到 details 里的 {locked_at, locked_by, as_of} ——
		// 而"谁什么时候锁的"正是用户唯一的下一步动作（同 ErrOrderDuplicate）。
		return http.StatusConflict, "mechops.period_locked"
	case errors.Is(err, biz.ErrPerfInvariantBroken):
		// T-49 「五维之和 = 总量」在**锁定时**被证明不成立 → 拒绝锁定。
		// details 给 {dim, field, sum_of_buckets, total}（哪一维的哪一列少了多少）。
		return http.StatusConflict, "mechops.performance_invariant_broken"
	case errors.Is(err, biz.ErrReportPeriodDuplicate):
		// T-50 同周期已有跑批。幂等命中走的是 200 existing=true，走到这里说明
		// 调用绕过了幂等分支 —— details 给既有 run id/status。
		return http.StatusConflict, "mechops.report_period_duplicate"
	case errors.Is(err, biz.ErrReportScheduleDuplicate):
		// T-50 同 type + 同 scope 已有启用排期。details 给既有 id：只说重复会让人
		// 去列表里翻，而他要的动作是**去改那一条**。
		return http.StatusConflict, "mechops.report_schedule_duplicate"
	case errors.Is(err, biz.ErrReportRedeliverExhausted):
		// T-50 重发次数用尽（上限 3，D-3）。**排在 errs.ErrConflict 之前**。
		return http.StatusConflict, "mechops.report_redeliver_exhausted"
	case errors.Is(err, biz.ErrReportNotReady):
		// T-50 重发一份还没有产物的跑批（status 不是 ready 或 report_id 为空）。
		// 409 而不是 400：请求没错，错的是**时序**（内容还没生成出来）。
		return http.StatusConflict, "mechops.report_not_ready"
	case errors.Is(err, biz.ErrEvidenceCardRequired):
		// T-48 证据卡门禁。**必须排在 errs.ErrConflict 之前**（该错误同时 wrap
		// 了 errs.ErrConflict，mapError 是顺序 switch）：写反了前端只看到
		// mechops.conflict，拿不到 details 里的 {block_reason, next_step} ——
		// 而"卡在哪 + 下一步做什么"正是这条门禁唯一的出口。
		//
		// 409 而不是 403：调用方明明持 mechops:governance:write（A），403 会让
		// 他去求权限、找管理员，而真正的问题是**状态不满足**（同 dispatch 的
		// 跨中心 409）。
		return http.StatusConflict, "mechops.evidence_card_required"
	case errors.Is(err, biz.ErrModelStageTerminal):
		// retired 是终态（任何迁移都不成立）。排在 ErrConflict 之前（双哨兵）。
		return http.StatusConflict, "mechops.stage_terminal"
	case errors.Is(err, biz.ErrModelStageTransition):
		// 非法迁移（跳级 / 目标与阶段不匹配 / 候选需人工确认）。同上排在
		// ErrConflict 之前 —— details 带 {from,to,allowed_from,reason,detail}。
		return http.StatusConflict, "mechops.stage_transition_invalid"
	case errors.Is(err, errs.ErrConflict):
		return http.StatusConflict, "mechops.conflict"
	case errors.Is(err, biz.ErrInvalidCron):
		// T-34 巡检计划：cron 表达式不可用（语法错，或语法合法但永不触发）。
		// **必须排在 errs.ErrInvalid 之前**：它同时 wrap 了 errs.ErrInvalid，而
		// mapError 是顺序 switch —— 写反了前端永远只看到公共码
		// mechops.invalid_argument，拿不到"去改 cron_spec"这条可操作的提示。
		return http.StatusBadRequest, "mechops.invalid_cron"
	case errors.Is(err, biz.ErrStocktakeUnentered):
		// T-38 还有未盘行（R-38-4）。**必须排在 errs.ErrInvalid 之前**：
		// 前端要靠它弹"还剩 N 行 + 一键排除"的清单。
		return http.StatusBadRequest, "mechops.stocktake_unentered"
	case errors.Is(err, biz.ErrStocktakeReasonRequired):
		// T-38 有差异未填原因（R-38-5）。
		return http.StatusBadRequest, "mechops.stocktake_reason_required"
	case errors.Is(err, biz.ErrStocktakeReasonDirection):
		// T-38 原因与方向不符（R-38-5）：details 带 {reason, allowed, actual}。
		return http.StatusBadRequest, "mechops.stocktake_reason_direction"
	case errors.Is(err, biz.ErrReplenishDirection):
		// T-37 补货方向非法（跨级 / 逆向 / 去向是集团库 / 停用件不进补货建议）。
		// **必须排在 errs.ErrInvalid 之前**（ruleError.Is 同时命中两个哨兵）。
		// 400 而不是 409：用户有权限，改的是请求本身（换成合法的上级库位）。
		return http.StatusBadRequest, "mechops.replenish_direction"
	case errors.Is(err, biz.ErrAdaptedConfirmRequired):
		// T-37 「需改造」的替代件缺班组长确认（R-36-5）。
		return http.StatusBadRequest, "mechops.adapted_confirm_required"
	case errors.Is(err, biz.ErrReplaceBackRequired):
		// T-37 「仅应急」的替代件缺预计换回日期（R-36-4）。
		return http.StatusBadRequest, "mechops.replace_back_required"
	case errors.Is(err, biz.ErrWindowTooLarge):
		// T-49 同期群超过上限（20000 张单）。400 而不是 413：能改的是**请求**
		// （缩小 period 或按中心分次看），而 413 会让客户端去研究上传体积。
		// **不截断**：截断会给出一个看起来正常、实际漏了单的结论。
		return http.StatusBadRequest, "mechops.window_too_large"
	case errors.Is(err, biz.ErrNothingToLock):
		// T-49 空窗口不能锁：0 个桶 = 0 行，「已锁」就没有载体（第二次锁会再
		// 成功一次，"锁定后不可改"消失）。details 给 period/scope 让人核对是否
		// 选错了周期。
		return http.StatusBadRequest, "mechops.performance_nothing_to_lock"
	case errors.Is(err, biz.ErrReportWindowTooWide):
		// T-50 ad_hoc 窗口超过 366 天（与 T-30 的成本窗口上限同一个常量）。
		return http.StatusBadRequest, "mechops.report_window_too_wide"
	case errors.Is(err, biz.ErrReportNoChannels):
		// T-50 没有可用渠道（ad_hoc 无排期 → 无渠道；或排期没配渠道）。
		// 400：请求要补的是一个**配置**（先配渠道、或改用排期），不是重试。
		return http.StatusBadRequest, "mechops.report_no_channels"
	case errors.Is(err, biz.ErrCanarySitesTooMany):
		// T-48 灰度中心数超上限（CanaryMaxSites=2）。**必须排在 errs.ErrInvalid
		// 之前**（它同时 wrap 了 errs.ErrInvalid）：400 而不是 409 —— 能改的是
		// **请求**（砍到 ≤2 个中心），details 带 {field, canary_sites, max}。
		return http.StatusBadRequest, "mechops.canary_sites_too_many"
	case errors.Is(err, errs.ErrInvalid):
		return http.StatusBadRequest, "mechops.invalid_argument"
	case errors.Is(err, errs.ErrTooManyAttempts), errors.Is(err, errs.ErrBudgetExceeded):
		return http.StatusTooManyRequests, "mechops.rate_limited"
	case errors.Is(err, biz.ErrH5Upstream):
		// T-24：企微侧不可达（超时 / 5xx / access_token 拿不到）。
		// 与"code 无效"分开：前者该告警运维、该重试；后者是用户重开页面的事。
		return http.StatusBadGateway, "mechops.h5_upstream_unavailable"
	case errors.Is(err, errs.ErrEdgeOffline):
		// HLD 6.5 / SRS 5.3 name the 503 code `mechops.dependency_unavailable`
		// (Edge 离线 / Prometheus 不可用 / 采集通道拥塞 share it).
		return http.StatusServiceUnavailable, "mechops.dependency_unavailable"
	case errors.Is(err, errs.ErrNotWiredYet):
		return http.StatusNotImplemented, "mechops.not_wired"
	case errors.Is(err, biz.ErrPerfInvariantOnRead):
		// T-49 「五维之和 = 总量」在**读**路径上不成立 → 500。
		//
		// 为什么是 500 而不是 409：这个不变量破了说明**代码错了**（两个维度漏了
		// 同一批行），不是"这次请求不允许"。静默取一边会让错的那边永远发现不了
		// （同 T-31「无出处结论不生成」的立场）。
		//
		// 同一个 code 字符串（`mechops.performance_invariant_broken`）与锁定时的
		// 409 一致：对客户端来说这是同一件事，只是一个"拒绝"、一个"我们算错了"。
		// 排在 default 之前：default 会给 mechops.internal，那会把这个可诊断的
		// 信号退化成一句"内部错误"。
		return http.StatusInternalServerError, "mechops.performance_invariant_broken"
	default:
		if errors.Is(err, biz.ErrStaleVersion) {
			return http.StatusConflict, "mechops.stale_version"
		}
		return http.StatusInternalServerError, "mechops.internal"
	}
}
