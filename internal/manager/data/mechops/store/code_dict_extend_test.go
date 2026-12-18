package store

// ---------------------------------------------------------------------------
// T-66c 字典追加（EnsureCodeDictEntries）的**存储层**验证（真 SQLite）
//
// 这一组测的是"只有真库能回答"的东西：
//
//	① 正路径：equ_name v1 → v2（+11 条），effective_at=now、owner/remark 落列
//	② 幂等：重跑 Created=false / 零写入 / 版本号不变
//	③ 已有的码不进新版（含内置基线与历史版本）；混合批只写新的那几条
//	④ 切版：>200 条自动切成 v2(200) + v3(余量)
//	⑤ 并发等价形态：别人先写了一版（含部分码）→ 只补剩下的、不重复写
//	⑥ 整批校验失败（非法码 / 空名 / 超长名）→ errs.ErrInvalid 且一行都不写
//	⑦ 新版本的码对 DictHasCode 立即可用（effective_at 已到）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// codeDictExtendRepo 建一套迁移好的库（v1 基线已种）+ Repo。
func codeDictExtendRepo(t *testing.T) (*Repo, context.Context) {
	t.Helper()
	return New(codeRequestTestDB(t)), context.Background()
}

// codeDictVersionsOf 读某字典类型的全部版本（按 id 升序）。
func codeDictVersionsOf(t *testing.T, r *Repo, dictType string) []mechops.CodeDictVersion {
	t.Helper()
	var rows []mechops.CodeDictVersion
	if err := r.ctx(context.Background()).Where("dict_type = ?", dictType).
		Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("list dict versions: %v", err)
	}
	return rows
}

// ① 正路径：equ_name v1 → v2。
func TestEnsureCodeDictEntriesCreatesNextVersion(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	before := time.Now().Add(-time.Second)

	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 7, "ops@example.test", "T-66c 存量补码")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created {
		t.Fatal("Created = false, want true（库里还没有这 11 条码）")
	}
	if res.Version != "v2" {
		t.Errorf("Version = %q, want v2（v1 是启动迁移种的基线）", res.Version)
	}
	if res.Added != 11 || res.Skipped != 0 {
		t.Errorf("Added=%d Skipped=%d, want 11/0", res.Added, res.Skipped)
	}
	if len(res.Entries) != 11 {
		t.Errorf("Entries = %d 条, want 11", len(res.Entries))
	}
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquName)
	if len(rows) != 2 {
		t.Fatalf("equ_name 版本数 = %d, want 2（v1 + v2）", len(rows))
	}
	v2 := rows[1]
	if v2.Version != "v2" {
		t.Fatalf("最新版本 = %q, want v2", v2.Version)
	}
	got := biz.ParseDictEntries(v2.AddedCodesJSON)
	if len(got) != 11 {
		t.Fatalf("v2 added_codes_json = %d 条, want 11（%s）", len(got), v2.AddedCodesJSON)
	}
	if got[0].Code != "SB006" || got[0].Name != "摄像机" {
		t.Errorf("v2 首条 = %+v, want SB006 摄像机（保持入参顺序）", got[0])
	}
	if v2.OwnerID != 7 || v2.Owner != "ops@example.test" {
		t.Errorf("owner = (%d,%q), want (7,ops@example.test)", v2.OwnerID, v2.Owner)
	}
	if v2.Remark != "T-66c 存量补码" {
		t.Errorf("remark = %q", v2.Remark)
	}
	if v2.EffectiveAt.Before(before) || v2.EffectiveAt.After(time.Now().Add(time.Second)) {
		t.Errorf("effective_at = %v, want ≈ now（立即生效，不排期）", v2.EffectiveAt)
	}
	// v1 基线一个字节都不动（版本是追加式）。
	if n := len(biz.ParseDictEntries(rows[0].AddedCodesJSON)); n != 8 {
		t.Errorf("v1 条目数 = %d, want 8（旧版本不许被改写）", n)
	}
}

// ② 幂等：重跑 Created=false、版本号不变、零写入。
func TestEnsureCodeDictEntriesIsIdempotent(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	if _, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 0, "system", "第一次"); err != nil {
		t.Fatalf("第一次: %v", err)
	}
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 0, "system", "第二次")
	if err != nil {
		t.Fatalf("第二次: %v", err)
	}
	if res.Created {
		t.Error("第二次 Created = true（幂等破了：会建出 v3 而内容与 v2 重复）")
	}
	if res.Version != "v2" {
		t.Errorf("第二次 Version = %q, want v2（最新版本不变）", res.Version)
	}
	if res.Added != 0 || res.Skipped != 11 {
		t.Errorf("第二次 Added=%d Skipped=%d, want 0/11", res.Added, res.Skipped)
	}
	if len(res.Entries) != 0 {
		t.Errorf("第二次 Entries = %d 条, want 0（没写任何东西）", len(res.Entries))
	}
	if rows := codeDictVersionsOf(t, r, biz.DictTypeEquName); len(rows) != 2 {
		t.Errorf("equ_name 版本数 = %d, want 2（幂等：不该多出 v3）", len(rows))
	}
}

// ③ 已有的码不进新版（内置基线 + 历史版本）；混合批只写新的那几条。
func TestEnsureCodeDictEntriesSkipsExistingCodes(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	entries := []biz.DictEntry{
		{Code: "SB002", Name: "车道控制器"},   // 内置 equ_name 基线里已有（v1）
		{Code: "SB006", Name: "摄像机"},     // 新
		{Code: "SB180", Name: "DTU-1"},   // 新
		{Code: "SB006", Name: "摄像机（重复）"}, // 批内重复
	}
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, entries, 0, "system", "混合批")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created || res.Version != "v2" {
		t.Fatalf("Created=%v Version=%q, want true/v2", res.Created, res.Version)
	}
	if res.Added != 2 || res.Skipped != 2 {
		t.Errorf("Added=%d Skipped=%d, want 2/2（基线 1 + 批内重复 1 跳过）", res.Added, res.Skipped)
	}
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquName)
	got := biz.ParseDictEntries(rows[len(rows)-1].AddedCodesJSON)
	if len(got) != 2 || got[0].Code != "SB006" || got[1].Code != "SB180" {
		t.Errorf("v2 条目 = %v, want [SB006 SB180]", got)
	}
	// 内置基线里的码绝不能再写一遍（同一码出现在两版 → "这个码什么时候开始
	// 可用"会有两个答案）。
	for _, e := range got {
		if e.Code == "SB002" {
			t.Error("SB002 被写进了 v2，但它在内置基线里已经有了")
		}
	}
}

// ④ 切版：>200 条自动切成多版（200 条/版上限与 AddCodeDictVersion 一致）。
func TestEnsureCodeDictEntriesSplitsOverPerVersionLimit(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	entries := make([]biz.DictEntry, 0, 250)
	for i := 0; i < 250; i++ {
		// SB300 ~ SB549：都符合 ^SB\d{3}$，且不在内置基线（SB001/002/010/020/031/040/050/060）。
		entries = append(entries, biz.DictEntry{
			Code: fmt.Sprintf("SB%03d", 300+i),
			Name: fmt.Sprintf("测试设备%03d", i+1),
		})
	}
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName, entries, 0, "system", "切版")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created || res.Added != 250 {
		t.Fatalf("Created=%v Added=%d, want true/250", res.Created, res.Added)
	}
	if res.Version != "v3" {
		t.Errorf("Version = %q, want v3（v2 装 200 条 + v3 装 50 条）", res.Version)
	}
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquName)
	if len(rows) != 3 {
		t.Fatalf("equ_name 版本数 = %d, want 3（v1 基线 + v2 + v3）", len(rows))
	}
	if got := len(biz.ParseDictEntries(rows[1].AddedCodesJSON)); got != 200 {
		t.Errorf("v2 条目数 = %d, want 200（单版上限）", got)
	}
	if got := len(biz.ParseDictEntries(rows[2].AddedCodesJSON)); got != 50 {
		t.Errorf("v3 条目数 = %d, want 50（余量）", got)
	}
	// 每条码只在一版里出现（切版不许重复）。
	seen := map[string]int{}
	for _, v := range rows[1:] {
		for _, e := range biz.ParseDictEntries(v.AddedCodesJSON) {
			seen[e.Code]++
		}
	}
	if len(seen) != 250 {
		t.Errorf("切版后不同码数 = %d, want 250", len(seen))
	}
	for code, n := range seen {
		if n != 1 {
			t.Errorf("码 %s 出现了 %d 次（切版重复写）", code, n)
		}
	}
}

// ⑤ 并发等价形态：别人先写了一版（含部分码）→ 只补剩下的、不重复写。
//
// 真并发（两个 backfill-code-meta 同时跑）在 SQLite 上无法稳定复现，但那条路径
// 的**结果**是确定的：第一轮撞 uk_code_dict_ver 后重读版本 → 已有的码进 skipped
// → 只剩缺的写进下一版。这里直接构造那个"别人已经写了一版"的中间状态。
func TestEnsureCodeDictEntriesContinuesAfterPartialConcurrentWrite(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	// 模拟"另一个写入方抢先建了 v2，只写了前 5 条，还顺带写了一个我们没带的码"。
	partial := append([]biz.DictEntry{}, biz.CodeMetaNewEquNameEntries[:5]...)
	partial = append(partial, biz.DictEntry{Code: "SB999", Name: "别人的码"})
	if err := r.CreateDictVersion(ctx, &mechops.CodeDictVersion{
		DictType: biz.DictTypeEquName, Version: "v2",
		AddedCodesJSON: biz.DictEntriesJSON(partial),
		EffectiveAt:    time.Now(), Owner: "other",
	}); err != nil {
		t.Fatalf("预置 v2: %v", err)
	}
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 0, "system", "续写")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	if !res.Created || res.Version != "v3" {
		t.Fatalf("Created=%v Version=%q, want true/v3（v2 被占 → 续到 v3）", res.Created, res.Version)
	}
	if res.Added != 6 || res.Skipped != 5 {
		t.Errorf("Added=%d Skipped=%d, want 6/5（前 5 条已有）", res.Added, res.Skipped)
	}
	rows := codeDictVersionsOf(t, r, biz.DictTypeEquName)
	if len(rows) != 3 {
		t.Fatalf("版本数 = %d, want 3", len(rows))
	}
	// 11 条码在"v1 ∪ v2 ∪ v3"里必须各出现一次（没有重复、没有遗漏）。
	counts := map[string]int{}
	for _, v := range rows {
		for _, e := range biz.ParseDictEntries(v.AddedCodesJSON) {
			counts[e.Code]++
		}
	}
	for _, e := range biz.CodeMetaNewEquNameEntries {
		if counts[e.Code] != 1 {
			t.Errorf("码 %s 在字典里出现 %d 次, want 1（并发续写丢码或重码）", e.Code, counts[e.Code])
		}
	}
	if counts["SB999"] != 1 {
		t.Error("别人写的码 SB999 被改动了（v2 不该被覆盖）")
	}
}

// ⑥ 整批校验失败 → errs.ErrInvalid 且一行都不写。
func TestEnsureCodeDictEntriesRejectsInvalidBatch(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	cases := []struct {
		name    string
		dict    string
		entries []biz.DictEntry
	}{
		{"码形状不对", biz.DictTypeEquName, []biz.DictEntry{{Code: "SB01", Name: "短码"}}},
		{"码为空", biz.DictTypeEquName, []biz.DictEntry{{Code: "", Name: "空码"}}},
		{"缺码名", biz.DictTypeEquName, []biz.DictEntry{{Code: "SB158", Name: "  "}}},
		{"码名超长", biz.DictTypeEquName,
			[]biz.DictEntry{{Code: "SB158", Name: string(make([]byte, 129))}}},
		{"一批里有一个坏的就整批失败", biz.DictTypeEquName, []biz.DictEntry{
			{Code: "SB158", Name: "风机"}, {Code: "XXX", Name: "坏码"},
		}},
		{"位置码超 16 字符", biz.DictTypeEquPosition,
			[]biz.DictEntry{{Code: "ACC-A-SITE-CAB01X", Name: "超长站点码"}}},
		{"字典类型不在闭集", "unknown_dict", []biz.DictEntry{{Code: "X1", Name: "x"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := len(codeDictVersionsOf(t, r, biz.DictTypeEquName))
			if _, err := r.EnsureCodeDictEntries(ctx, c.dict, c.entries, 0, "system", "坏批"); !errors.Is(err, errs.ErrInvalid) {
				t.Fatalf("err = %v, want errors.Is errs.ErrInvalid", err)
			}
			after := len(codeDictVersionsOf(t, r, biz.DictTypeEquName))
			if after != before {
				t.Errorf("坏批写进了 %d 个版本（半个字典比没有字典更难查）", after-before)
			}
		})
	}
}

// ⑥ 附加：空清单是 no-op（不是错误）：返回当前版本号。
func TestEnsureCodeDictEntriesEmptyBatchIsNoop(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	res, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquPosition, nil, 0, "system", "空")
	if err != nil {
		t.Fatalf("EnsureCodeDictEntries(空): %v", err)
	}
	if res.Created || res.Added != 0 {
		t.Errorf("Created=%v Added=%d, want false/0", res.Created, res.Added)
	}
	if res.Version != "v1" {
		t.Errorf("Version = %q, want v1（当前最新版本号）", res.Version)
	}
	if rows := codeDictVersionsOf(t, r, biz.DictTypeEquPosition); len(rows) != 1 {
		t.Errorf("equ_position 版本数 = %d, want 1（没写任何东西）", len(rows))
	}
}

// ⑦ 新版本的码对 DictHasCode 立即可用（effective_at 已到）；equ_position 也走通。
func TestEnsureCodeDictEntriesMakesCodesAvailable(t *testing.T) {
	r, ctx := codeDictExtendRepo(t)
	now := time.Now()
	// 写之前：SB006 不在可用集合里（内置基线是那 8 条，没有 SB006）。
	versions, err := r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if biz.DictHasCode(biz.DictTypeEquName, "SB006", versions, now) {
		t.Fatal("写之前 SB006 就可用（夹具假设不成立）")
	}
	if _, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquName,
		biz.CodeMetaNewEquNameEntries, 0, "system", "T-66c"); err != nil {
		t.Fatalf("EnsureCodeDictEntries: %v", err)
	}
	// 位置码那版：条目由 CLI 从 mechops_sites 现读（这里用站点码形态直接喂）。
	posEntries := []biz.DictEntry{
		{Code: "ACC-A-SITE-MOC", Name: "验收管理中心A"},
		{Code: "ACC-A-SITE-CAB01", Name: "验收隧道机柜"},
	}
	if _, err := r.EnsureCodeDictEntries(ctx, biz.DictTypeEquPosition, posEntries, 0, "system", "T-66c"); err != nil {
		t.Fatalf("EnsureCodeDictEntries(equ_position): %v", err)
	}
	versions, err = r.ListDictVersions(ctx, biz.DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	// "写完之后"的 now 必须**重新取**：`DictHasCode` 会把 effective_at 严格晚于
	// now 的版本当成"未生效"（`v.EffectiveAt.After(now)`），而 Ensure 写的是
	// `effective_at = time.Now()` —— 拿写之前的 now 去查，只要这两次 time.Now()
	// 落在不同的时钟刻度里，刚写进去的版本就会被判"未生效"。这条之前偶发红
	// （单独跑几乎总是同刻度、撞上整包跑就会跨刻度）。
	now = time.Now().Add(time.Second)
	for _, e := range biz.CodeMetaNewEquNameEntries {
		if !biz.DictHasCode(biz.DictTypeEquName, e.Code, versions, now) {
			t.Errorf("码 %s 写完仍不可用（effective_at 没到？补出来的码会判 code_dict_missing）", e.Code)
		}
	}
	posVersions, err := r.ListDictVersions(ctx, biz.DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions(equ_position): %v", err)
	}
	for _, e := range posEntries {
		if !biz.DictHasCode(biz.DictTypeEquPosition, e.Code, posVersions, now) {
			t.Errorf("位置码 %s 写完仍不可用", e.Code)
		}
	}
	// 内置基线仍在（追加式版本不删条目）。
	if !biz.DictHasCode(biz.DictTypeEquName, "SB002", versions, now) {
		t.Error("内置基线 SB002 不见了（追加式版本不该删任何条目）")
	}
}
