package mechops

// ---------------------------------------------------------------------------
// r6 / Q-01 的独立 QA 复核（纯逻辑）：省标 AZ 位置码的**目标形态位数**
//
// 2026-12-19 的 RFC Q-01 裁定：省标 AZ 位置码 = `AZ` + **4 位数字**（共 6 个字符，
// 含 `AZ`），依据省标原文「AZ + 2 位一级 + 1 位二级 + 1 位三级（共 6 位，硬性）」
// 与示例 AZ0114 / AZ0599。订正前的常量把位数写成了 6 位数字（8 字符），与原文
// 自相矛盾 —— 本文件因此刻意不把那个错误形态写进注释，避免旧口径被再抄一遍。
//
// 这条为什么值得独立钉：`ProvinceCodeAzig6Pattern` **当前不被任何校验引用**
// （ValidateProvinceCode 走的是并集 ProvinceCodePattern），所以它写错的后果不会
// 在今天暴露 —— 而是等「切 AZ-only」那天，一批已经印在标签上的合法 AZ0114 码
// 突然被判 format_ok=false。也就是说，这里只能靠单测提前把位数钉死。
//
// 本文件只断言口径，不重复工程师用例的逐条表格：
//
//	① 省标示例 AZ0114 / AZ0599 命中目标形态，且命中的位置段**恰好 6 字符**；
//	② 旧口径 AZ + 6 位数字（8 字符）不命中，相邻的 3 位 / 5 位也不命中；
//	③ 过渡期真正生效的并集口径两侧都接受（AZ 目标码 + 旧站点码 ST-T01），
//	   且目标形态是并集的**子集**（收紧不会让已赋的 AZ 码变非法）；
//	④ 两个常量不能退化成同一个：并集接受 ≠ 目标形态接受。
// ---------------------------------------------------------------------------

import (
	"regexp"
	"strings"
	"testing"
)

// TestQAR6AzigTargetPatternIsSixCharPosition 钉住"AZ + 4 位数字 = 6 字符"。
func TestQAR6AzigTargetPatternIsSixCharPosition(t *testing.T) {
	targetRe := regexp.MustCompile(ProvinceCodeAzig6Pattern)
	unionRe := regexp.MustCompile(ProvinceCodePattern)

	// ① 省标原文的两个示例（一级 01/05 + 二级 1/9 + 三级 4/9）。
	for _, code := range []string{
		"XT1-SB001-AZ0114-0001",
		"XT9-SB001-AZ0599-0001",
	} {
		if !targetRe.MatchString(code) {
			t.Errorf("目标形态 %q 不匹配 %q（Q-01：AZ + 4 位数字）", code, ProvinceCodeAzig6Pattern)
			continue
		}
		// 常量名里的 "6" 指的是**含 AZ 的总长**：位置段必须恰好 6 个字符，
		// 这样"名字 6 / 实际 8"的自相矛盾就不会再溜回来。
		parts := strings.Split(code, "-")
		if len(parts) != 4 {
			t.Fatalf("样例 %q 不是 4 段（system-equ-position-seq）", code)
		}
		if pos := parts[2]; len(pos) != 6 || !strings.HasPrefix(pos, "AZ") {
			t.Errorf("位置段 = %q（长度 %d），want `AZ` + 4 位数字共 6 字符", pos, len(pos))
		}
	}

	// ② 旧口径（AZ + 6 位数字 = 8 字符）必须**不**命中。
	for _, code := range []string{
		"XT1-SB001-AZ011401-0001",
		"XT9-SB001-AZ059999-0001",
	} {
		if targetRe.MatchString(code) {
			t.Errorf("旧口径码 %q 命中了目标形态 %q（8 字符位置段必须被拒）", code, ProvinceCodeAzig6Pattern)
		}
	}
	// 相邻边界：3 位 / 5 位数字也不命中 —— 只钉 8 字符那条的话，写成 `AZ\d{3,}`
	// 这类"看起来也对"的实现会被漏过。
	for _, code := range []string{
		"XT1-SB001-AZ011-0001",
		"XT1-SB001-AZ01145-0001",
	} {
		if targetRe.MatchString(code) {
			t.Errorf("非 4 位数字的 %q 命中了目标形态 %q（必须精确 4 位）", code, ProvinceCodeAzig6Pattern)
		}
	}

	// ③ 过渡期真正生效的并集口径：AZ 目标码与旧站点码形态都要接受。
	for _, code := range []string{
		"XT1-SB001-AZ0114-0001",
		"XT9-SB001-AZ0599-0001",
		"XT5-SB010-ST-T01-0001",
		"XT1-SB001-ACC-1216-TUN-0001",
	} {
		if !unionRe.MatchString(code) {
			t.Errorf("并集 %q 不接受 %q（过渡期会把存量码判成非法）", ProvinceCodePattern, code)
			continue
		}
		if !ValidateProvinceCode(code) {
			t.Errorf("ValidateProvinceCode(%q) = false, want true", code)
		}
	}

	// 目标形态必须是并集的子集：只要目标形态收，并集就一定要收。否则"先按目标
	// 形态赋码、再按并集校验"会在收紧当天把整批 AZ 码判非法。
	for _, code := range []string{
		"XT1-SB001-AZ0114-0001",
		"XT9-SB001-AZ0599-0001",
		"XT2-SB177-AZ0000-0042",
	} {
		if targetRe.MatchString(code) && !unionRe.MatchString(code) {
			t.Errorf("%q 命中目标形态却不命中并集（目标形态必须是并集的子集）", code)
		}
	}

	// ④ 两个常量不能退化成同一个：并集收站点码形态，目标形态收不了。
	// （否则"收紧"这件事本身就没有判据了。）
	if !unionRe.MatchString("XT5-SB010-ST-T01-0001") {
		t.Error("并集必须接受存量站点码形态 XT5-SB010-ST-T01-0001")
	}
	if targetRe.MatchString("XT5-SB010-ST-T01-0001") {
		t.Errorf("目标形态 %q 命中了站点码形态 XT5-SB010-ST-T01-0001（收紧目标只收 AZ 位置码）",
			ProvinceCodeAzig6Pattern)
	}
}
