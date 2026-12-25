package mechops

// ---------------------------------------------------------------------------
// T-51 P1：两条中心维度（备件库位 / 巡检计划）的**唯一**读过滤口径
//
// 为什么不能直接用 domFilter（service.go）
//
//	domFilter 的超管分支返回 (nil, false) = "不下推 dom"；空中心分支返回
//	([]string{""}, true) = `dom IN ('')`。两条对**旧表**都对（列永不为空），
//	但对 P1 的两张新表都不对：
//
//	  ① 超管：`dom=''` 是「未归属」，D-6 要求**对任何人不可见（含超管）**。
//	     直接用 domFilter 会让灰度期所有存量行以"全局可见"的姿态漏给超管；
//	  ② 零中心的非超管：`dom IN ('')` 会把**未归属行**正好匹配出来。
//
// 所以 P1 的读过滤写成 `dom <> '' [AND dom IN (?)]`，并从这里统一产出：
//
//	domPushdown(sc) == nil        → 不限中心（超管），store 仍加 `dom <> ''`
//	domPushdown(sc) == 非 nil 切片 → `dom <> '' AND dom IN (...)`
//	                                  （**空切片** = 匹配不到任何行，fail-closed）
//
// nil 切片表达"不限"、非 nil 空切片表达"匹配不到"是 Go 里唯一不引入新字段
// 就能区分三态的写法；方向也是安全的那个 —— 误把"匹配不到"写成 nil 的那条路
// 由 `dom <> ''` 兜住（未归属行仍然看不见），而误把 nil 写成空切片只是少看几行。
// ---------------------------------------------------------------------------

// domPushdown returns the centre set to push down on a P1 `dom` column.
//
// nil  = 不限中心（AllDomains：超管，或"无 Domains 的 admin"）；
// 非 nil（含空切片）= 只允许这些中心。
//
// 无论哪一种，调用方/存储层都必须再加 `dom <> ''`：未归属的行对任何人不可见。
func domPushdown(sc Scope) []string {
	if sc.AllDomains() {
		return nil
	}
	// 非 nil：空切片表示"一个中心都没有" → 匹配不到任何行（fail-closed）。
	doms := make([]string, 0, len(sc.Domains))
	for _, d := range sc.Domains {
		if d == "" {
			// 空串不是中心：让它进 IN 列表等于把"未归属"重新放出来。
			continue
		}
		doms = append(doms, d)
	}
	return doms
}

// singleCentre reports the caller's only centre, or "" when it cannot be
// derived (superuser / multi-centre / no centre).
//
// P1 的写路径用它做"请求体没带 dom 时的派生"（设计 §3.4 原文）：能派生的只有
// 一种形态 —— 非超管且恰好授权了一个中心。其余一律 400，不做"猜一个最近的"
// 或"默认为空"的降级：空 dom 落库就是一条对所有人都看不见的库位/计划，
// 那种"建成功但再也看不见"比 400 难查一百倍。
func singleCentre(sc Scope) string {
	if sc.AllDomains() {
		return ""
	}
	if len(sc.Domains) != 1 {
		return ""
	}
	return sc.Domains[0]
}

// resolveWriteDom 解析一次写（建库位 / 改库位 / 建计划 / 改计划）要落库的 dom。
//
// 三种输入，三条结果（设计 §3.4 + §8.2 的验收原文）：
//
//	① 请求体给了 dom：必须在调用者的授权范围内，否则 403 out_of_center
//	   （走 requireDomain，deny_code 与其它跨中心拒绝同一个语义）；
//	② 请求体没给、调用者恰好一个中心：自动派生为该中心；
//	③ 请求体没给、多中心 / 无中心 / 超管：400（派生不出，让人显式写）。
//
// **PATCH 也走同一个函数**：改 dom 等于把一条资产从一个中心搬到另一个中心，
// 允许改，但必须重新过 ①/② 的校验（既不能写成别人的中心，也不能留空）。
func resolveWriteDom(sc Scope, requested string) (string, error) {
	dom := trimSpaceASCII(requested)
	if dom != "" {
		if err := requireDomain(sc, dom); err != nil {
			return "", err
		}
		return dom, nil
	}
	if derived := singleCentre(sc); derived != "" {
		return derived, nil
	}
	return "", invalid("dom is required（库位/计划必须有中心归属：它决定这条资产" +
		"在哪些中心的读面上可见。你被授权了多个中心（或没有唯一中心），" +
		"请显式传 dom）")
}

// requireCentreVisible 是 P1 里**自带 dom 列**的对象（库位 / 计划）的单行中心判定。
//
// 两条都要拒，且都落 out_of_center（deny_code 闭集里"这个对象不归我能看的
// 中心"只有一个码）：
//
//	dom == ''       → 未归属：对**任何人**不可见，含超管（D-6）
//	!domAllowed(sc) → 别人的中心
//
// 为什么与 requireDomain 分开而不是复用它：requireDomain 对超管恒放行
// （AllDomains → domAllowed true），而 D-6 要的是"未归属行连超管也不可见"。
// 那一条是 P1 独有的口径（老表的 dom 永不为空，所以既有调用点不受影响）。
func requireCentreVisible(sc Scope, dom, business, targetType, targetID string) error {
	if dom == "" || !domAllowed(sc, dom) {
		return newDeny(DenyOutOfCenter, business, dom, targetType, targetID)
	}
	return nil
}

// requireDerivedCentreVisible 是**派生中心**的对象（备件 / 补货单 / 盘点单 /
// 巡检 run）的单行中心判定。
//
// 与 requireCentreVisible 的差别只有一条：超管直接放行。因为这些对象的中心不
// 是它自己的一列（是从库位 / 计划派生出来的），P1 的读侧对超管也不加派生的
// 中心谓词 —— 单行判定必须与列表同一个口径，否则就会出现"列表里有、详情 403"
// 或者反过来（后者更糟：详情能打开但永不出现在任何列表里）。
func requireDerivedCentreVisible(sc Scope, dom, business, targetType, targetID string) error {
	if sc.AllDomains() {
		return nil
	}
	if dom == "" || !domAllowed(sc, dom) {
		return newDeny(DenyOutOfCenter, business, dom, targetType, targetID)
	}
	return nil
}

// trimSpaceASCII 只剥两端空白，不做大小写归一。
//
// 为什么不用 strings.TrimSpace：dom 的取值形如 `dom:<orgID>`，orgID 是 IAM
// 那边的标识，大小写有意义；这里只去掉请求体里最常见的"复制粘贴带空格"。
func trimSpaceASCII(s string) string {
	start, end := 0, len(s)
	for start < end && isSpaceByte(s[start]) {
		start++
	}
	for end > start && isSpaceByte(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
