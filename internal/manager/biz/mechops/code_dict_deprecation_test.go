package mechops

// ---------------------------------------------------------------------------
// docs/22（C1-pre）：字典条目「物理停用」模型的**用例层**验证
//
// 六组，对着 docs/22 §6 的验收表逐行写：
//
//	① D1~D5 的判定（停用优先于基础字典 / 只算已生效 / 候选剔除 / 查重仍算已存在）
//	② 写入校验（§4.4 的 ②′/②″/③′/③″/④）
//	③ Q-D：equ_name v3 = added[] + deprecated[8 条基线] 之后候选只剩 v2 的 11 条
//	④ G4：停用不影响主码校验（ValidateProvinceCode 不查字典）
//	⑤ Q-A：台账新建 / 编辑的停用码拦截（§4.9 的 P1/P2/P3 + 不得拦的四条）
//	⑥ Q-A：fail-open（字典读失败 / 端口没装配 → 放行）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// --- 夹具 -------------------------------------------------------------------

// depDictVersion 造一版字典（added / deprecated 都是条目清单）。
//
// DeprecatedCodesJSON 是 `*string`：真实世界里 NULL 只出现在"加列之前写进去的
// 旧行"，新行一律写 DictEntriesJSON（"[]" 或 [{...}]）—— 这里与写侧一致。
func depDictVersion(dictType, version string, effectiveAt time.Time,
	added, deprecated []DictEntry) *mechops.CodeDictVersion {
	return &mechops.CodeDictVersion{
		DictType:            dictType,
		Version:             version,
		AddedCodesJSON:      DictEntriesJSON(added),
		DeprecatedCodesJSON: depJSONPtr(DictEntriesJSON(deprecated)),
		EffectiveAt:         effectiveAt,
		OwnerID:             1,
		Owner:               "admin",
	}
}

func depJSONPtr(raw string) *string { return &raw }

func depCodes(entries []DictEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Code)
	}
	return out
}

func depJoined(xs []string) string { return strings.Join(xs, ",") }

// 47 上 equ_name v2 的 11 条（docs/18 §4.1）—— Q-D 的候选集就是这 11 条。
var depEquNameV2Codes = []string{
	"SB006", "SB039", "SB074", "SB075", "SB096", "SB115",
	"SB158", "SB177", "SB178", "SB179", "SB180",
}

// 47 上 equ_position v2 的 12 条站点码（docs/18 §4.2）。
var depEquPosV2Codes = []string{
	"ACC-A-SITE-MOC", "ACC-A-SITE-ST01", "ACC-A-SITE-TN01", "ACC-A-SITE-LN01",
	"ACC-A-SITE-CAB01", "ACC-A-SITE-STK01", "ACC-B-SEC1", "ACC-B-TUN1",
	"ACC-C-SITE-01", "ACC-D-CROSS-B1", "ACC-1216-SEC", "ACC-1216-TUN",
}

func depEntries(codes []string) []DictEntry {
	out := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		out = append(out, DictEntry{Code: c, Name: "名称" + c})
	}
	return out
}

// --- ① D1~D5 的判定 ---------------------------------------------------------

// TestDictSnapshotDeprecateWins：**D1 停用优先于基础字典**（G2 的落点）。
//
// `ST-C01` / `ST-01` 是 SeededDict 里的**常量** —— 清版本表也清不掉它们，
// 只有"停用优先"这条能让 DictHasCode 真的返回 false。
func TestDictSnapshotDeprecateWins(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquPosition, "v1", now.Add(-48*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		depDictVersion(DictTypeEquPosition, "v3", now.Add(-time.Hour),
			[]DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
			[]DictEntry{{Code: "ST-C01", Name: "合肥中心"}, {Code: "ST-01", Name: "合肥西收费站"}}),
	}
	// D1：基础字典里的码被停用 → 不可用。
	for _, code := range []string{"ST-C01", "ST-01"} {
		if DictHasCode(DictTypeEquPosition, code, versions, now) {
			t.Errorf("DictHasCode(%q) = true, want false（停用优先于基础字典，D1）", code)
		}
	}
	// 没被停用的基线码照常可用；v3 新增的码也可用（同一版里 added 与 deprecated 并存）。
	for _, code := range []string{"ST-02", "ST-T01", "AZ0199"} {
		if !DictHasCode(DictTypeEquPosition, code, versions, now) {
			t.Errorf("DictHasCode(%q) = false, want true", code)
		}
	}
	// D5：候选 = 基线（去掉停用的两条）+ v3 的新增，**顺序不变**。
	cands := DictCandidates(DictTypeEquPosition, versions, now)
	want := make([]string, 0, len(SeededDict(DictTypeEquPosition))+1)
	for _, e := range SeededDict(DictTypeEquPosition) {
		if e.Code == "ST-C01" || e.Code == "ST-01" {
			continue
		}
		want = append(want, e.Code)
	}
	want = append(want, "AZ0199")
	if depJoined(cands) != depJoined(want) {
		t.Errorf("DictCandidates = %v\nwant %v（D5：只剔除停用项，不重排）", cands, want)
	}
	// 停用集本身：DictDeprecated 带 name（展示/审计要），DictDeprecatedSet 只要码。
	if got := depCodes(DictDeprecated(DictTypeEquPosition, versions, now)); depJoined(got) != "ST-C01,ST-01" {
		t.Errorf("DictDeprecated = %v, want [ST-C01 ST-01]", got)
	}
	if got := DictDeprecated(DictTypeEquPosition, versions, now); len(got) != 2 || got[0].Name != "合肥中心" {
		t.Errorf("DictDeprecated 条目 = %+v, want 带 name", got)
	}
	set := DictDeprecatedSet(DictTypeEquPosition, versions, now)
	if len(set) != 2 {
		t.Errorf("DictDeprecatedSet = %v, want 2 个码", set)
	}
	if _, ok := set["ST-02"]; ok {
		t.Error("DictDeprecatedSet 里不该有未被停用的 ST-02")
	}
}

// TestDictSnapshotNotYetEffective：**D2 停用只算已生效版本**。
//
// 未生效版本（effective_at > now）里的停用**不生效**；但 DictDeprecatedAll
// 能看到它（"同一个码只能停一次"要靠它）。
func TestDictSnapshotNotYetEffective(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquPosition, "v1", now.Add(-48*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		depDictVersion(DictTypeEquPosition, "v3", now.Add(time.Hour),
			[]DictEntry{{Code: "AZ0519", Name: "AZ 位置 0519"}},
			[]DictEntry{{Code: "ST-C01", Name: "合肥中心"}}),
	}
	if !DictHasCode(DictTypeEquPosition, "ST-C01", versions, now) {
		t.Error("未生效版本的停用不该生效（D2）：ST-C01 现在仍应可用")
	}
	if DictHasCode(DictTypeEquPosition, "AZ0519", versions, now) {
		t.Error("未生效版本的新增码不该可用（既有口径）")
	}
	if got := DictDeprecated(DictTypeEquPosition, versions, now); len(got) != 0 {
		t.Errorf("DictDeprecated = %v, want 空（未生效不算）", got)
	}
	if got := depCodes(DictDeprecatedAll(DictTypeEquPosition, versions)); depJoined(got) != "ST-C01" {
		t.Errorf("DictDeprecatedAll = %v, want [ST-C01]（含未生效，给写入校验用）", got)
	}
	if len(DictDeprecatedSet(DictTypeEquPosition, versions, now)) != 0 {
		t.Error("DictDeprecatedSet 只算已生效（D2）")
	}
	// 生效时间到了之后立刻生效（不重启、不缓存）。
	later := now.Add(2 * time.Hour)
	if DictHasCode(DictTypeEquPosition, "ST-C01", versions, later) {
		t.Error("版本生效后 ST-C01 应不可用")
	}
	if got := DictCandidates(DictTypeEquPosition, versions, later); strings.Contains(depJoined(got), "ST-C01") {
		t.Errorf("候选里仍有 ST-C01：%v", got)
	}
}

// TestDictCandidatesDropsDeprecated：候选剔除 + 顺序保持（D5），且对"停用码"
// 与"停用未生效码"的边界与 DictHasCode 同口径。
func TestDictCandidatesDropsDeprecated(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquName, "v1", now.Add(-72*time.Hour),
			SeededDict(DictTypeEquName), nil),
		depDictVersion(DictTypeEquName, "v2", now.Add(-48*time.Hour),
			[]DictEntry{{Code: "SB006", Name: "摄像机"}}, nil),
		depDictVersion(DictTypeEquName, "v3", now.Add(-time.Hour), nil,
			[]DictEntry{{Code: "SB002", Name: "车道控制器"}}),
	}
	cands := DictCandidates(DictTypeEquName, versions, now)
	if strings.Contains(depJoined(cands), "SB002") {
		t.Errorf("候选里仍有被停用的 SB002：%v", cands)
	}
	if !strings.Contains(depJoined(cands), "SB006") {
		t.Errorf("候选里丢了 SB006（v2 新增）：%v", cands)
	}
	// 空 versions（版本表被清空）→ 仍回基础字典，但停用集为空 → SB001 可用。
	if got := DictCandidates(DictTypeEquName, nil, now); len(got) != len(SeededDict(DictTypeEquName)) {
		t.Errorf("空 versions 的候选 = %v, want 8 条基线", got)
	}
}

// TestDictCodeExistsIgnoresDeprecation：**D4 停用码仍算"已存在"**。
//
// 不这样，"停用"会被一行新版本悄悄绕过（停掉 → 再 added 一次 → 又活了）。
func TestDictCodeExistsIgnoresDeprecation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquPosition, "v1", now.Add(-72*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		depDictVersion(DictTypeEquPosition, "v2", now.Add(-48*time.Hour),
			depEntries(depEquPosV2Codes), nil),
		depDictVersion(DictTypeEquPosition, "v3", now.Add(-time.Hour),
			[]DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
			append(depEntries([]string{"ST-C01"}), depEntries(depEquPosV2Codes)...)),
	}
	// 停用的站点码 + 停用的基线码：都仍算"已存在"（D4）。
	for _, code := range []string{"ACC-1216-TUN", "ST-C01"} {
		if !DictCodeExists(DictTypeEquPosition, code, versions) {
			t.Errorf("DictCodeExists(%q) = false, want true（停用码仍算已存在，D4）", code)
		}
		if DictHasCode(DictTypeEquPosition, code, versions, now) {
			t.Errorf("DictHasCode(%q) = true, want false（已停用 → 不可用，D1）", code)
		}
	}
	// 没停的仍可用。
	if !DictHasCode(DictTypeEquPosition, "AZ0199", versions, now) {
		t.Error("AZ0199 应可用")
	}
	// 完全不认识的码：两条判定都是 false。
	if DictCodeExists(DictTypeEquPosition, "AZ9999", versions) {
		t.Error("AZ9999 不该算已存在")
	}
}

// TestEquNameBaselinesDeprecated：Q-D / §5.2 —— 落 `equ_name v3`（added=[] +
// deprecated 8 条基线）之后的四条判据。
func TestEquNameBaselinesDeprecated(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	baselines := make([]DictEntry, 0, 8)
	for _, e := range SeededDict(DictTypeEquName) {
		baselines = append(baselines, e)
	}
	if len(baselines) != 8 {
		t.Fatalf("equ_name 基线 = %d 条, want 8", len(baselines))
	}
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquName, "v1", now.Add(-72*time.Hour), baselines, nil),
		depDictVersion(DictTypeEquName, "v2", now.Add(-48*time.Hour), depEntries(depEquNameV2Codes), nil),
		// v3：只停用、不新增（§4.4 的 ②′ 就是为这一版放宽的）。
		depDictVersion(DictTypeEquName, "v3", now.Add(-time.Hour), nil, baselines),
	}
	// ① 候选只剩 v2 的 11 条（顺序不变）。
	got := DictCandidates(DictTypeEquName, versions, now)
	if depJoined(got) != depJoined(depEquNameV2Codes) {
		t.Errorf("DictCandidates(equ_name) = %v\nwant v2 的 11 条 %v", got, depEquNameV2Codes)
	}
	// ② D1：SB002 同时在 SeededDict 里 → 停用后不可用。
	if DictHasCode(DictTypeEquName, "SB002", versions, now) {
		t.Error("DictHasCode(SB002) = true, want false（停用优先于基础字典，D1）")
	}
	// ③ D4：SB002 仍算"已存在"。
	if !DictCodeExists(DictTypeEquName, "SB002", versions) {
		t.Error("DictCodeExists(SB002) = false, want true（D4）")
	}
	// ④ v2 的 11 条一条都不许被停用（存量 133 条主码用的就是它们）。
	for _, code := range depEquNameV2Codes {
		if !DictHasCode(DictTypeEquName, code, versions, now) {
			t.Errorf("DictHasCode(%q) = false —— v2 的 11 条不该被停用", code)
		}
	}
	// 停用集 = 8 条基线（v3 那一版）。
	if got := depCodes(DictDeprecated(DictTypeEquName, versions, now)); len(got) != 8 {
		t.Errorf("DictDeprecated = %v, want 8 条基线", got)
	}
}

// TestValidateProvinceCodeUnaffectedByDeprecation：**G4** —— 主码校验不查字典。
//
// 停用 `ACC-*` 之后，存量 133 条主码的 format_ok 不许翻假（它们本来就不查字典）。
func TestValidateProvinceCodeUnaffectedByDeprecation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquPosition, "v1", now.Add(-72*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		depDictVersion(DictTypeEquPosition, "v2", now.Add(-48*time.Hour),
			depEntries(depEquPosV2Codes), nil),
		depDictVersion(DictTypeEquPosition, "v3", now.Add(-time.Hour),
			[]DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
			depEntries(depEquPosV2Codes)),
		depDictVersion(DictTypeEquName, "v1", now.Add(-72*time.Hour),
			SeededDict(DictTypeEquName), nil),
		depDictVersion(DictTypeEquName, "v2", now.Add(-48*time.Hour), depEntries(depEquNameV2Codes), nil),
	}
	const code = "XT1-SB006-ACC-1216-TUN-0004"
	if !ValidateProvinceCode(code) {
		t.Fatalf("ValidateProvinceCode(%q) = false —— 主码校验不查字典（G4）", code)
	}
	// 先证明这两个码确实"已停用且不可用"，否则上面的断言没有意义。
	if _, stopped := DictDeprecatedSet(DictTypeEquPosition, versions, now)["ACC-1216-TUN"]; !stopped {
		t.Fatal("fixture 有误：ACC-1216-TUN 该在停用集里")
	}
	if DictHasCode(DictTypeEquPosition, "ACC-1216-TUN", versions, now) {
		t.Fatal("ACC-1216-TUN 该已不可用")
	}
	if !ValidateProvinceCode(code) {
		t.Errorf("停用后 ValidateProvinceCode(%q) 翻了 false（G4 破了）", code)
	}
}

// --- ② 写入校验（§4.4） -----------------------------------------------------

// TestAddDictVersionDeprecateValidation 逐条打 §4.4 的 ②′/②″/③′/③″/④。
func TestAddDictVersionDeprecateValidation(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	now := time.Now()
	h.repo.versions = []*mechops.CodeDictVersion{
		depDictVersion(DictTypeEquPosition, "v1", now.Add(-48*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		depDictVersion(DictTypeEquPosition, "v2", now.Add(-24*time.Hour),
			depEntries(depEquPosV2Codes), nil),
	}

	// ②′ 两个清单都空 → 400。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("added/deprecated 都空 → err = %v, want invalid_argument", err)
	}
	// ②′ 条目数上限：added 与 deprecated 各自 ≤200。
	tooMany := make([]DictEntry, 0, 201)
	for i := 0; i < 201; i++ {
		tooMany = append(tooMany, DictEntry{Code: fmt.Sprintf("SB%03d", 900+i), Name: "x"})
	}
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquName, DeprecatedCodes: tooMany,
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("deprecated_codes 201 条 → err = %v, want invalid_argument", err)
	}
	// ②″ 同一个码既新增又停用 → 400。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType:        DictTypeEquPosition,
		AddedCodes:      []DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
		DeprecatedCodes: []DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("同码既增又停 → err = %v, want invalid_argument", err)
	}
	// ③′ 停用一个字典里不存在的码 → 400（它永远不会生效，且不可逆）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "AZ9999"}},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("停用不存在的码 → err = %v, want invalid_argument", err)
	}
	// ③′ 形状不合法 → 400。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "not a code"}},
	}); !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("停用形状不合法的码 → err = %v, want invalid_argument", err)
	}
	// ④ 乐观锁错 → 409 version_conflict（在停用档同样生效）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
		ExpectedVersion: "v1",
	}); !errors.Is(err, ErrCodeDictVersionConflict) {
		t.Errorf("停用档的乐观锁失败 → err = %v, want code_dict_version_conflict", err)
	}

	// 正路径：added=[] + deprecated=[ST-C01] → 追加 v3，停用列落成 JSON（不是 NULL），
	// added 列落 "[]"（写侧纪律）。
	ver, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
		ExpectedVersion: "v2", Remark: "试水停用一条",
	})
	if err != nil {
		t.Fatalf("停用一版（added 为空）：%v", err)
	}
	if ver.Version != "v3" {
		t.Errorf("version = %q, want v3", ver.Version)
	}
	if ver.AddedCodesJSON != "[]" {
		t.Errorf("added_codes_json = %q, want \"[]\"", ver.AddedCodesJSON)
	}
	if ver.DeprecatedCodesJSON == nil || *ver.DeprecatedCodesJSON != `[{"code":"ST-C01","name":"合肥中心"}]` {
		t.Errorf("deprecated_codes_json = %v, want 带 ST-C01 的 JSON（name 从字典派生）",
			ver.DeprecatedCodesJSON)
	}
	// 落库之后判定立刻变：ST-C01 不可用、也不是候选。
	versions, err := h.repo.ListDictVersions(ctx, DictTypeEquPosition)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if DictHasCode(DictTypeEquPosition, "ST-C01", versions, time.Now()) {
		t.Error("停用落库后 ST-C01 仍可用")
	}

	// ③′ 重复停用 → 409 duplicate（**今天刚停过的那条**）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("重复停用 → err = %v, want code_dict_duplicate", err)
	}
	// ③″ 停用后新增同码 → 409 duplicate（D3：停用不可逆，不能靠新版本复活）。
	if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType:   DictTypeEquPosition,
		AddedCodes: []DictEntry{{Code: "ST-C01", Name: "合肥中心"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("停用后新增同码 → err = %v, want code_dict_duplicate", err)
	}
	// ②′ 放宽之后，"只停用不新增"是合法版（v4），"只新增不停用"照旧。
	ver4, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType:   DictTypeEquPosition,
		AddedCodes: []DictEntry{{Code: "AZ0351", Name: "AZ 位置 0351"}},
	})
	if err != nil {
		t.Fatalf("只新增的一版（放宽后）：%v", err)
	}
	if ver4.Version != "v4" || ver4.DeprecatedCodesJSON == nil || *ver4.DeprecatedCodesJSON != "[]" {
		t.Errorf("只新增的一版：version=%q deprecated=%v, want v4/\"[]\"", ver4.Version, ver4.DeprecatedCodesJSON)
	}
}

// TestAddDictVersionDeprecateAcceptsSuppliedName：停用条目**显式给 name** 时按给
// 的落（"停用当时的名称"由调用方认定），不给才从字典派生。
func TestAddDictVersionDeprecateAcceptsSuppliedName(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	ver, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
		DictType:        DictTypeEquPosition,
		DeprecatedCodes: []DictEntry{{Code: "ST-01", Name: "合肥西收费站（原 1 号车道）"}},
	})
	if err != nil {
		t.Fatalf("停用一版：%v", err)
	}
	got := DictVersionDeprecatedEntries(ver)
	if len(got) != 1 || got[0].Code != "ST-01" || got[0].Name != "合肥西收费站（原 1 号车道）" {
		t.Errorf("停用条目 = %+v, want 保留调用方给的 name", got)
	}
}

// TestDictVersionDeprecatedEntriesToleratesNull：`deprecated_codes_json` 是加列，
// 旧行是 NULL（本用例就是它的形状）；NULL 与 "" 都当空集，不 panic（R-6）。
func TestDictVersionDeprecatedEntriesToleratesNull(t *testing.T) {
	if got := DictVersionDeprecatedEntries(nil); len(got) != 0 {
		t.Errorf("nil version → %v, want 空", got)
	}
	old := &mechops.CodeDictVersion{DictType: DictTypeEquName, Version: "v1", AddedCodesJSON: "[]"}
	if got := DictVersionDeprecatedEntries(old); len(got) != 0 {
		t.Errorf("NULL 停用列 → %v, want 空集", got)
	}
	blank := &mechops.CodeDictVersion{DictType: DictTypeEquName, Version: "v1", AddedCodesJSON: "[]",
		DeprecatedCodesJSON: depJSONPtr("")}
	if got := DictVersionDeprecatedEntries(blank); len(got) != 0 {
		t.Errorf("空串停用列 → %v, want 空集", got)
	}
	dirty := &mechops.CodeDictVersion{DictType: DictTypeEquName, Version: "v1", AddedCodesJSON: "[]",
		DeprecatedCodesJSON: depJSONPtr("{not json")}
	if got := DictVersionDeprecatedEntries(dirty); len(got) != 0 {
		t.Errorf("脏值停用列 → %v, want 空集（不 panic）", got)
	}
	// 旧行（NULL）与今天的行为逐条等价：DictHasCode / DictCandidates 与只有 added 时一致。
	now := time.Now()
	versions := []*mechops.CodeDictVersion{old}
	if !DictHasCode(DictTypeEquName, "SB002", versions, now) {
		t.Error("旧行（NULL 停用列）下 SB002 仍应可用（基础字典）")
	}
	if len(DictCandidates(DictTypeEquName, versions, now)) != 8 {
		t.Errorf("旧行下候选 = %v, want 8 条基线", DictCandidates(DictTypeEquName, versions, now))
	}
}

// --- ⑤ Q-A：台账新建 / 编辑的停用码拦截（§4.9） ------------------------------

// depGateResources 是台账写面的替身：ResourceRepo 里**真正实现** CreateResource
// （记账 + 发 id），并在 UpdateResource 上保留父类行为（父类写 byID）。
type depGateResources struct {
	*codeRequestFakeResources
	created   []*mechops.Resource
	createErr error
}

func (f *depGateResources) CreateResource(_ context.Context, r *mechops.Resource) error {
	if f.createErr != nil {
		return f.createErr
	}
	r.ID = uint64(1000 + len(f.created))
	cp := *r
	f.created = append(f.created, &cp)
	f.add(&cp)
	return nil
}

// depGateSites 只实现 GetSite（CreateResource 从站点派生 dom / section / stake）。
type depGateSites struct {
	SiteRepo
	site *mechops.Site
}

func (f *depGateSites) GetSite(_ context.Context, id uint64) (*mechops.Site, error) {
	if f.site != nil && f.site.ID == id {
		return f.site, nil
	}
	return nil, fmt.Errorf("%w: site %d", errs.ErrNotFound, id)
}

// depGateErrRepo 注入 ListDictVersions 的失败（fail-open 用例）。
type depGateErrRepo struct {
	*codeRequestFakeRepo
	listErr error
}

func (f *depGateErrRepo) ListDictVersions(ctx context.Context, dictType string) ([]*mechops.CodeDictVersion, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.codeRequestFakeRepo.ListDictVersions(ctx, dictType)
}

type depGateHarness struct {
	svc  *Service
	repo *codeRequestFakeRepo
	res  *depGateResources
}

// depAdminScope 是"能维护字典的 A"（codeAdminAnywhere 判 Role=admin）。
func depAdminScope() Scope {
	return Scope{UserID: 100, UserName: "管理员", Role: RoleAdmin, Domains: []string{crDomA}}
}

func newDepGateHarness(t *testing.T) *depGateHarness {
	t.Helper()
	repo := newCodeRequestFakeRepo()
	res := &depGateResources{codeRequestFakeResources: newCodeRequestFakeResources()}
	sites := &depGateSites{site: &mechops.Site{
		ID: 11, SiteCode: "ST-T01", NameZh: "蜀山隧道", Dom: crDomA, SectionCode: "SEC-1",
	}}
	types := &fakeTypeRepo{types: map[string]*mechops.ResourceType{
		"camera": {Name: "camera", Enabled: true},
	}}
	svc := New(Options{
		Config: Config{Enabled: true}, CodeRequests: repo, Resources: res,
		Sites: sites, Types: types,
	})
	return &depGateHarness{svc: svc, repo: repo, res: res}
}

// deprecate 落一版"纯停用"的字典版本（走真实用例，顺带证 ②′ 的放宽）。
func (h *depGateHarness) deprecate(t *testing.T, dictType string, codes ...string) {
	t.Helper()
	entries := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		entries = append(entries, DictEntry{Code: c})
	}
	if _, err := h.svc.AddCodeDictVersion(context.Background(), depAdminScope(), CodeDictVersionInput{
		DictType: dictType, DeprecatedCodes: entries,
	}); err != nil {
		t.Fatalf("停用 %s %v: %v", dictType, codes, err)
	}
}

// deprecateAt 落一版"排期生效"的停用（effective_at 在未来 → 现在不生效，D2）。
func (h *depGateHarness) deprecateAt(t *testing.T, dictType string, at time.Time, codes ...string) {
	t.Helper()
	entries := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		entries = append(entries, DictEntry{Code: c})
	}
	when := at
	if _, err := h.svc.AddCodeDictVersion(context.Background(), depAdminScope(), CodeDictVersionInput{
		DictType: dictType, DeprecatedCodes: entries, EffectiveAt: &when,
	}); err != nil {
		t.Fatalf("排期停用 %s %v: %v", dictType, codes, err)
	}
}

func depNewResource(rowCode, name string, pos, equName string) *mechops.Resource {
	return &mechops.Resource{
		ResourceCode: rowCode, Name: name, ResourceType: "camera", SiteID: 11,
		EquipNameCode: equName, EquipPositionCode: pos,
	}
}

// TestCreateResourceRejectsDeprecatedDictCode：**P1** —— 台账新建填停用码 → 400
// `mechops.code_dict_missing`（§4.9.2 的真实错误体形状）。
func TestCreateResourceRejectsDeprecatedDictCode(t *testing.T) {
	h := newDepGateHarness(t)
	ctx := context.Background()
	// seed ACC-1216-TUN（先当新增落一版，再停用）。
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType:   DictTypeEquPosition,
		AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2（12 条站点码）：%v", err)
	}
	h.deprecate(t, DictTypeEquPosition, "ACC-1216-TUN")

	// 位置码命中停用集 → 400 code_dict_missing。
	_, err := h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-1", "停用码设备", "ACC-1216-TUN", "SB006"))
	if err == nil {
		t.Fatal("台账新建带停用位置码被接受了（P1 该拦）")
	}
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("err = %v, want mechops.code_dict_missing", err)
	}
	if !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("err = %v, 也要命中 errs.ErrInvalid（400 兜底）", err)
	}
	var missing *codeDictMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("err = %T, want *codeDictMissingError（复用既有类型，不新增错误码）", err)
	}
	if len(missing.Missing) != 1 {
		t.Fatalf("missing = %+v, want 1 项", missing.Missing)
	}
	m := missing.Missing[0]
	if m.Field != "equip_position_code" || m.Value != "ACC-1216-TUN" {
		t.Errorf("missing[0] = %+v, want field=equip_position_code value=ACC-1216-TUN", m)
	}
	cands := strings.Join(m.Candidates, ",")
	if strings.Contains(cands, "ACC-1216-TUN") {
		t.Errorf("candidates 里还有被停用的码：%v", m.Candidates)
	}
	if !strings.Contains(cands, "ACC-1216-SEC") {
		t.Errorf("candidates 该含未停用的 ACC-1216-SEC：%v", m.Candidates)
	}
	if len(h.res.created) != 0 {
		t.Errorf("被拦的请求不该落库：%d 行", len(h.res.created))
	}
	// 非停用码照常新建（对照组）。
	if _, err := h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-2", "正常设备", "ACC-1216-SEC", "SB006")); err != nil {
		t.Fatalf("非停用码应能新建：%v", err)
	}

	// 名称码同理（equ_name 的基线 SB002 被停用 → 400，field=equip_name_code）。
	h.deprecate(t, DictTypeEquName, "SB002")
	_, err = h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-3", "停用名称码设备", "", "SB002"))
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("停用名称码 → err = %v, want code_dict_missing", err)
	}
	var m2 *codeDictMissingError
	if !errors.As(err, &m2) || len(m2.Missing) != 1 || m2.Missing[0].Field != "equip_name_code" {
		t.Fatalf("missing = %+v, want field=equip_name_code", m2)
	}
	// 两个字段都停用 → 报**第一个**命中的（顺序：equip_name_code 先），不聚合。
	_, err = h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-4", "两个都停用", "ACC-1216-TUN", "SB002"))
	var m3 *codeDictMissingError
	if !errors.As(err, &m3) || len(m3.Missing) != 1 || m3.Missing[0].Field != "equip_name_code" {
		t.Fatalf("两字段都停用时应只报 equip_name_code：%v", err)
	}
}

// TestUpdateResourceBlocksOnlyNewDeprecatedCode：**P2 + N1** —— 编辑只拦"把编码
// 字段改成停用码"；改其他字段、把值写成当前值、改成非停用码都 200。
func TestUpdateResourceBlocksOnlyNewDeprecatedCode(t *testing.T) {
	h := newDepGateHarness(t)
	ctx := context.Background()
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2：%v", err)
	}
	row := h.res.add(&mechops.Resource{
		ResourceCode: "XT5-SB006-ACC-1216-TUN-0001", Name: "存量风机", ResourceType: "camera",
		SiteID: 11, SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: crDomA,
		EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-TUN",
	})

	// 停用行上挂着的那一条（ACC-1216-TUN）：存量行从此"挂着停用码"。
	h.deprecate(t, DictTypeEquPosition, "ACC-1216-TUN")

	// N1：改 ip / owner_team（编码未变）→ 200。PATCH 的白名单拷贝在 patch.X == ""
	// 时根本不进那两个分支。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		IP: "10.0.0.9", OwnerTeam: "机电一队",
	}, []string{}); err != nil {
		t.Fatalf("改其他字段（编码未变）应放行：%v", err)
	}
	if got := h.res.byID[row.ID]; got.IP != "10.0.0.9" || got.EquipPositionCode != "ACC-1216-TUN" {
		t.Fatalf("改其他字段后行 = %+v", got)
	}
	// 把值写成**当前值**（整表提交的表单每次都带两列）→ 200。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-TUN",
	}, []string{}); err != nil {
		t.Fatalf("编码字段写成当前值应放行（patch.X == cur.X）：%v", err)
	}
	// 改成**非停用**码 → 200。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipPositionCode: "ACC-1216-SEC",
	}, []string{}); err != nil {
		t.Fatalf("改成非停用码应放行：%v", err)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "ACC-1216-SEC" {
		t.Fatalf("位置码 = %q, want ACC-1216-SEC", got.EquipPositionCode)
	}
	// 把位置码**改成停用码** → 400 code_dict_missing。
	_, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipPositionCode: "ACC-1216-TUN",
	}, []string{})
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("改成停用码 → err = %v, want code_dict_missing", err)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "ACC-1216-SEC" {
		t.Errorf("被拦的编辑改动了行：%q", got.EquipPositionCode)
	}
	// 名称码同理：SB002 是基线，停用后把它写进台账 → 400。
	h.deprecate(t, DictTypeEquName, "SB002")
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipNameCode: "SB002",
	}, []string{}); !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("名称码改成停用码 → err = %v, want code_dict_missing", err)
	}
}

// TestCreateResourceIgnoresNotYetEffectiveDeprecation：**D2** —— 停用还没生效
// （effective_at > now）→ 放行；版本生效后同一行不再被追溯校验（N1/N4）。
func TestCreateResourceIgnoresNotYetEffectiveDeprecation(t *testing.T) {
	h := newDepGateHarness(t)
	ctx := context.Background()
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2：%v", err)
	}
	h.deprecateAt(t, DictTypeEquPosition, time.Now().Add(time.Hour), "ACC-1216-TUN")

	if _, err := h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-5", "停用未生效", "ACC-1216-TUN", "SB006")); err != nil {
		t.Fatalf("停用未生效时该放行（D2）：%v", err)
	}
	// 但"同一个码不能再停一次"已经生效（DictDeprecatedAll 含未生效版本）。
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ACC-1216-TUN"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("排期停用之后重复停用 → err = %v, want code_dict_duplicate", err)
	}
}

// TestAssertDictCodeUsableFailsOpen：字典读失败 / 编码端口没装配 → **放行**且不 500。
func TestAssertDictCodeUsableFailsOpen(t *testing.T) {
	// ① ListDictVersions 返回错误 → 放行。
	h := newDepGateHarness(t)
	ctx := context.Background()
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2：%v", err)
	}
	h.deprecate(t, DictTypeEquPosition, "ACC-1216-TUN")
	// 换成"读版本一定失败"的替身。
	h.svc.dep.CodeRequests = &depGateErrRepo{
		codeRequestFakeRepo: h.repo,
		listErr:             fmt.Errorf("%w: dict versions unavailable", errs.ErrConflict),
	}
	if _, err := h.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-6", "字典读失败", "ACC-1216-TUN", "SB006")); err != nil {
		t.Fatalf("字典读失败时该 fail-open 放行：%v", err)
	}
	// ② 编码端口没装配（CodeRequests == nil）→ 放行（不能因为字典端口缺失让台账写不进去）。
	h2 := newDepGateHarness(t)
	h2.svc.dep.CodeRequests = nil
	if _, err := h2.svc.CreateResource(ctx, superScope(),
		depNewResource("RES-DEP-7", "端口没装配", "ACC-1216-TUN", "SB006")); err != nil {
		t.Fatalf("编码端口没装配时该 fail-open 放行：%v", err)
	}
}

// TestImportWithDeprecatedCodeIsRowError：**P3** —— CSV 导入不豁免：带停用码的
// 行落进 ImportResult.Errors（Field="row"），其余行照常落库（不整批回滚）。
func TestImportWithDeprecatedCodeIsRowError(t *testing.T) {
	h := newDepGateHarness(t)
	ctx := context.Background()
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2：%v", err)
	}
	h.deprecate(t, DictTypeEquPosition, "ACC-1216-TUN")

	res, err := h.svc.ImportResources(ctx, superScope(), []*mechops.Resource{
		depNewResource("IMP-1", "导入一", "ACC-1216-SEC", "SB006"),
		depNewResource("IMP-2", "导入二（停用码）", "ACC-1216-TUN", "SB006"),
		depNewResource("IMP-3", "导入三", "", "SB006"),
	})
	if err != nil {
		t.Fatalf("ImportResources: %v", err)
	}
	if res.Created != 2 || len(res.Errors) != 1 || res.Skipped != 0 {
		t.Fatalf("导入结果 Created=%d Errors=%d Skipped=%d, want 2/1/0",
			res.Created, len(res.Errors), res.Skipped)
	}
	e := res.Errors[0]
	if e.Row != 2 || e.Field != "row" {
		t.Errorf("出错行 = %+v, want row=2 field=row", e)
	}
	if !strings.Contains(e.Message, "mechops.code_dict_missing") {
		t.Errorf("出错消息 = %q, want 带 mechops.code_dict_missing", e.Message)
	}
	if !strings.Contains(e.Message, "equip_position_code=ACC-1216-TUN") {
		t.Errorf("出错消息没说是哪个字段/值：%q", e.Message)
	}
	// 其余行照常落库。
	created := make([]string, 0, len(h.res.created))
	for _, r := range h.res.created {
		created = append(created, r.ResourceCode)
	}
	if depJoined(created) != "IMP-1,IMP-3" {
		t.Errorf("落库行 = %v, want [IMP-1 IMP-3]（不整批回滚）", created)
	}
}

// TestApproveAndCLIUnaffectedByLedgerGate：**N3 / N5** —— 停用之后，已 submitted
// 的单仍能批完（审批不查字典、赋码是 store 直写）；字典写入的 ValidDictCode 也
// 只校形状。
func TestApproveAndCLIUnaffectedByLedgerGate(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// 先建单 + 提交（用的 SB010 / ST-T01 都是"等会儿会被停用"的码）。
	draft := h.newDraft(t, h.section, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, draft.ID); err != nil {
		t.Fatalf("SubmitCodeRequest: %v", err)
	}
	// 停用这两个码（审批发生在停用**之后**）。
	for _, tc := range []struct{ dictType, code string }{
		{DictTypeEquName, "SB010"}, {DictTypeEquPosition, "ST-T01"},
	} {
		if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
			DictType: tc.dictType, DeprecatedCodes: []DictEntry{{Code: tc.code}},
		}); err != nil {
			t.Fatalf("停用 %s/%s: %v", tc.dictType, tc.code, err)
		}
	}
	// 在途的单照样批得下来（停用不卡审批）。
	appr, err := h.svc.ApproveCodeRequest(ctx, h.admin, draft.ID)
	if err != nil {
		t.Fatalf("停用后审批在途单失败（N3 破了）：%v", err)
	}
	if appr.Status != CodeRequestApproved || len(appr.AssignedCodes) != 1 {
		t.Fatalf("审批结果 = %+v", appr)
	}
	if !strings.Contains(appr.AssignedCodes[0], "SB010") || !strings.Contains(appr.AssignedCodes[0], "ST-T01") {
		t.Errorf("赋出的主码 = %q, want 仍带停用前选定的 SB010 / ST-T01", appr.AssignedCodes[0])
	}
	// N5：字典自身写入的 ValidDictCode 只校形状（不受停用影响）。
	if !ValidDictCode(DictTypeEquPosition, "ST-T01") {
		t.Error("ValidDictCode 不该受停用影响（它只校形状）")
	}
	// 但**新的**申请单再提交同样的码 → 400（这条路径走 DictHasCode）。
	fresh := h.newDraftInDom(t, h.section, crDomA, 1)
	if _, err := h.svc.SubmitCodeRequest(ctx, h.section, fresh.ID); !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("停用后再提交同码 → err = %v, want code_dict_missing", err)
	}
}

// TestSetResourceProvinceFieldsStillWritesDeprecatedCode：N2 的对照 —— 那条
// store 直写路径（无生产调用方）在停用之后仍能写停用码。
//
// 这不是"想要的行为"，而是**事实的记录**：CLI 回填/回滚(C2) 与这条窄更新都
// 绕过了台账拦截；将来若给它接上生产路径，必须复用 assertDictCodeUsable
// （注释已钉在 store.SetResourceProvinceFields 上）。
func TestSetResourceProvinceFieldsStillWritesDeprecatedCode(t *testing.T) {
	h := newDepGateHarness(t)
	ctx := context.Background()
	if _, err := h.svc.AddCodeDictVersion(ctx, depAdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, AddedCodes: depEntries(depEquPosV2Codes),
	}); err != nil {
		t.Fatalf("先落 v2：%v", err)
	}
	h.deprecate(t, DictTypeEquPosition, "ACC-1216-TUN")
	row := &mechops.Resource{
		ID: 1, ResourceCode: "XT5-SB006-ACC-1216-SEC-0002", Name: "存量行", ResourceType: "camera",
		SiteID: 11, Dom: crDomA, EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-SEC",
	}
	h.res.add(row)
	h.repo.resources[row.ID] = row
	// store 直写（store 层方法在替身里就存在，这里通过 CodeRequestRepo 端口打）。
	if err := h.repo.SetResourceProvinceFields(ctx, row.ID, ProvinceFields{
		EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-TUN",
	}); err != nil {
		t.Fatalf("store 直写路径不该被台账拦截碰到（N2）：%v", err)
	}
	if got := h.repo.resources[row.ID]; got == nil || got.EquipPositionCode != "ACC-1216-TUN" {
		t.Fatalf("直写结果 = %+v, want ACC-1216-TUN 已落", h.repo.resources[row.ID])
	}
}
