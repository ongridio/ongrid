package store

import (
	"context"

	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// T-21 的标注读写在同包的 alert_label.go（一个文件一个关注点，理由见文件头）。
//
// T-18 影子统计的读取侧（降级版）。
//
// 三件事在这里定死，改之前先看 biz/mechops/symptom_uc.go 的报表说明：
//
//  1. **不落库**：影子报表实时扫 alert_incidents。本期不允许新增表（26 张不变），
//     也没有合适的既有表可借（mechops_alert_scope 是 1:1 投影表，塞聚合结果会
//     破坏 uk_scope_incident 的语义；mechops_status_summary 的维度完全不同）。
//     影子期要的是"随时算得出"，不是"每一拍都留痕"——趋势靠 worker 每小时一行
//     结构化日志 + 两个无 label 的 gauge。
//  2. **SQL 里没有日期函数、没有 JSON 函数**：分桶在 Go 侧做（Unix(t/600*600)）。
//     下推到 SQL 会变成 MySQL 的 FROM_UNIXTIME(FLOOR(...)) 与 SQLite 的
//     strftime('%s',...)，两个方言不通 —— 这是上一轮 T-55 踩过的坑。
//  3. **单次扫描硬上限**：LIMIT 50000+1，用"是否取到 50001 行"区分"刚好 5 万"
//     与"被截断"。报表必须把 truncated 如实透出：按 first_fired_at 升序截断
//     意味着晚段的样本丢失，比率有偏。
//  4. **症状行（scope_type='fa'）不是影子的输入，是它的产出**（T-18 正式版）。
//     不排除的话分子分母同时 +1：24h 窗口内 incidents=1800、groups=187+300，
//     overall_ratio 从 ~6.4 掉到 ~3.7、meets_target=false —— **上线当天验收
//     指标自己判自己不达标**，而真相是把产出数进了输入。
//
// 需要重新评估"要不要物化"的触发条件（写进代码，不留口头约定）：
//   - ① 7 天窗口频繁 truncated；
//   - ② 单次 p95 > 2s；
//   - ③ 需要"每一拍都留痕"的趋势（那是 T-49 经营报表的事，用 mechops_report_runs）。

// shadowScanLimit 是单次影子扫描的行数上限（设计 1.5「单次扫描硬上限」）。
const shadowScanLimit = 50000

// applyDeviceIncidentScope 是"设备级 mechops 告警"的三条输入谓词（**唯一一处
// 定义**）。
//
//	scope = 'mechops'                    本域告警（与设备级 mechops 告警同域）
//	deleted_at IS NULL                   软删的告警不是输入
//	COALESCE(scope_type,'') <> 'fa'      症状行是 T-18 的**产出**，不是输入
//
// 第三条是这条函数存在的全部理由。`mechops/symptom_keys.go` 的文件头记着实测
// 后果：漏掉它会让分子分母同时 +1（24h 窗口 incidents=1800、groups=187+300），
// 收敛比从 ~6.4 掉到 ~3.7、`meets_target=false` —— **上线当天验收指标自己判
// 自己不达标**，而真相是把产出数进了输入。
//
// 为什么抽成函数而不是再写一遍三条 Where：T-46 的归并输入/T-47 的质量样本与
// T-18 的影子扫描**必须**是同一批行。两处各写一遍的后果不是报错，而是"归并
// 压缩比 542‰、症状收敛比 3.7"这种谁也解释不了的差异（口径不可比）。这正是
// shadowFaMembershipSubquery 已经在用的手法：把"注释里的君子协定"换成"一个函数"。
//
// ⚠️ 调用方必须已经把 `Table("alert_incidents i")` 挂在 db 上（别名的 `i.` 前缀
// 在谓词里写死了）。本函数**不加 From/Table/Select**，只追加 Where —— 所以它
// 生成的 SQL 与抽取之前**逐字相同**（T-18 的影子测试是这条的回归网）。
func applyDeviceIncidentScope(db *gorm.DB) *gorm.DB {
	return db.
		Where("i.scope = ? AND i.deleted_at IS NULL", "mechops").
		// T-18 正式版读侧隔离 M4：症状行是影子的**产出**，不是输入。
		// 分子分母同时 +1 会让收敛比从 6.4 掉到 3.7（见本文件头第 4 条）。
		Where("COALESCE(i.scope_type, '') <> ?", biz.SymptomScopeTypeFA)
}

// shadowFaMembershipSubquery 是「资源 → 归属功能体」的派生表，用于给**存量行**
// 兜底（i.fa_id 还没被写入时的归属）。
//
// ⚠️ 口径必须与 FaIDsOfResources（store/fa.go）**逐字一致**：
//
//	JOIN mechops_functional_assets f ON f.id = m.fa_id AND f.delete_marker = 0 AND f.enabled = 1
//	WHERE m.delete_marker = 0
//	MIN(m.fa_id) GROUP BY m.resource_id
//
// 改一处必须改另一处。不一致的后果不是报错，而是"写侧回填数"和"报表归因数"
// 对不上 —— 排查时会先怀疑代码再怀疑数据，浪费两天。
//
// 量级：FA 数 × ≤50 成员，通常数百到数千行，代价可忽略。若 fa_members 涨到
// 5 万行以上，改为两步（先取 fa_id 集合再 IN 查）。
const shadowFaMembershipSubquery = `(
	SELECT m.resource_id AS resource_id, MIN(m.fa_id) AS fa_id
	  FROM mechops_fa_members m
	  JOIN mechops_functional_assets f
	    ON f.id = m.fa_id AND f.delete_marker = 0 AND f.enabled = 1
	 WHERE m.delete_marker = 0
	 GROUP BY m.resource_id
) fm`

// ScanShadow implements biz.SymptomRepo. 窗口是半开区间 [From, To)：
// 右边界不计入，否则同一条告警会同时属于相邻两个报告窗口（重复计数，收敛比
// 的分母被放大），而影子期要的是可复现的数字。
//
// **窗口的时区基准完全由调用方决定，这里不做任何转换。** 原因：first_fired_at
// 由 evaluator 用 time.Now() 写入（进程本地时区）。SQLite 把 time 存成带偏移的
// 字符串，绑定参数的偏移写法与存储值不一致时比较会失配 —— 实测同一份数据本地
// 区间扫到 3 行、UTC 区间扫到 0 行。biz 层因此不再强制 UTC，本函数把 From/To
// 原样绑定。
func (r *Repo) ScanShadow(ctx context.Context, q biz.ShadowQuery) ([]biz.ShadowRow, int64, error) {
	limit := q.Limit
	if limit <= 0 || limit > shadowScanLimit {
		limit = shadowScanLimit
	}
	db := applyDeviceIncidentScope(r.ctx(ctx).Table("alert_incidents i")).
		Select(`i.id AS incident_id,
			COALESCE(i.fa_id, fm.fa_id, 0) AS fa_id,
			COALESCE(i.fault_family, '') AS fault_family,
			i.first_fired_at AS first_fired_at,
			COALESCE(s.level_code, '') AS level_code,
			CASE WHEN COALESCE(s.level_code, '') = '' THEN i.labels_json ELSE '' END AS labels_json,
			COALESCE(s.section_code, '') AS section_code,
			COALESCE(s.primary_resource_id, 0) AS resource_id,
			COALESCE(fa.fa_code, '') AS fa_code`).
		Joins("LEFT JOIN mechops_alert_scope s ON s.incident_id = i.id").
		Joins("LEFT JOIN "+shadowFaMembershipSubquery+" ON fm.resource_id = s.primary_resource_id").
		Joins("LEFT JOIN mechops_functional_assets fa ON fa.id = COALESCE(i.fa_id, fm.fa_id)").
		Where("i.first_fired_at >= ? AND i.first_fired_at < ?", q.From, q.To)
	// 可选谓词在 Go 里拼（与 noiseRows 同一做法）：不要用 `(? = 0 OR ...)`
	// 的占位符技巧，它会让绑定参数个数依赖分支，容易错位。
	if q.FaID > 0 {
		// 注意：过滤后看不到未归属行（fa_id 为 NULL），报表会显式提示。
		db = db.Where("COALESCE(i.fa_id, fm.fa_id) = ?", q.FaID)
	}
	if q.SectionCode != "" {
		db = db.Where("s.section_code = ?", q.SectionCode)
	}
	if len(q.Domains) > 0 {
		db = db.Where("s.dom IN ?", q.Domains)
	}
	var rows []biz.ShadowRow
	if err := db.Order("i.first_fired_at ASC").Order("i.id ASC").
		Limit(limit + 1). // +1 只为了识别截断，不返回给调用方
		Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	total := int64(len(rows))
	if len(rows) > limit {
		rows = rows[:limit]
	}
	// 空表返回 (nil, 0, nil) —— 不报错。空窗口是正常状态，不是故障。
	return rows, total, nil
}

// ListFaIDMissing / SetIncidentFaIDs（存量补写）在 symptom_backfill.go：
// 一个文件一个关注点 —— 这里是"读报表"，那里是"写回填"。

// 编译期保证 *Repo 仍然实现新端口（bootstrap 把同一个 *Repo 交给所有消费方，
// 少一个方法只会在打二进制时才暴露 —— 而 manager 二进制在没装 cgo 的机器上
// 根本打不出来）。
var _ biz.SymptomRepo = (*Repo)(nil)
