package mechops

// ---------------------------------------------------------------------------
// r7 QA 独立验收：字典条目「物理停用」模型（docs/22 v1.1，方案 A · C1-pre）
//
// 与工程师自测（code_dict_deprecation_test.go）刻意**不共用夹具**：这里的替身、
// 版本构造与断言都是独立的，只复用本包既有的 `codeRequestFakeRepo` /
// `codeRequestFakeResources` / `fakeTypeRepo`（它们本来就是包级共享替身）。
//
// 覆盖 docs/22 §4.2（D1~D5）、§4.4（写入校验）、§4.9（Q-A 台账拦截）、
// §5.2（Q-D equ_name v3）、§6 的边界，重点放在工程师自测里"没钉或钉得松"的地方：
//
//	① D1/D5：停用**优先于 SeededDict**、候选顺序不变、字典类型隔离
//	② D2：effective_at 恰好等于 now（生效）/ 晚 1 秒（不生效）/ 零值脏行（生效）
//	③ 脏输入：nil 版本、坏 JSON、空 code、跨版本重复码（保留先出现的名称）
//	④ Q-D：equ_name v3（added=[] + 8 基线）→ 候选只剩 v2 的 11 条（顺序逐条）
//	⑤ 写入校验：每条拒绝都核"不留半截数据"（版本表行数不变）
//	⑥ Q-A：门禁**只判停用**（形状合法但不在字典里的码照旧放行，不越权收紧）
//	⑦ Q-A：清空白名单不含两列编码（clear_fields 被拒而不是静默清掉）
//	⑧ Q-A：导入的"重复 + 停用码"行落 Errors 而不是 Skipped（§4.9.4 已声明的副作用）
//	⑨ PlanDictEntries（CLI T-66c）仍把停用码当"库里已有"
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

// --- 夹具（独立于工程师自测）------------------------------------------------

func qaR7Ptr(s string) *string { return &s }

// qaR7Version 造一版字典；deprecated 为 nil 时写 "[]"（写侧纪律，与真实写路径
// 一致；NULL 旧行另有专门用例）。
func qaR7Version(dictType, version string, effectiveAt time.Time,
	added, deprecated []DictEntry) *mechops.CodeDictVersion {
	return &mechops.CodeDictVersion{
		DictType:            dictType,
		Version:             version,
		AddedCodesJSON:      DictEntriesJSON(added),
		DeprecatedCodesJSON: qaR7Ptr(DictEntriesJSON(deprecated)),
		EffectiveAt:         effectiveAt,
		OwnerID:             7,
		Owner:               "qa",
	}
}

// qaR7Entries 把码清单摊成条目（名称一律 `名称<code>`，只有断言不需要真名时用）。
func qaR7Entries(codes ...string) []DictEntry {
	out := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		out = append(out, DictEntry{Code: c, Name: "名称" + c})
	}
	return out
}

// qaR7Codes 取回码清单（比较顺序用）。
func qaR7Codes(entries []DictEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Code)
	}
	return out
}

func qaR7Join(xs []string) string { return strings.Join(xs, ",") }

// qaR7Has 是"码是否在清单里"的**逐条相等**判定（不用 strings.Contains：
// `ST-T01` 是 `ST-T01C` 的前缀，包含判定会误报）。
func qaR7Has(list []string, code string) bool {
	for _, c := range list {
		if c == code {
			return true
		}
	}
	return false
}

// qaR7EquNameV2 是 47 上 equ_name v2 的 11 条（docs/18 §4.1）。
var qaR7EquNameV2 = []string{
	"SB006", "SB039", "SB074", "SB075", "SB096", "SB115",
	"SB158", "SB177", "SB178", "SB179", "SB180",
}

// qaR7EquNameBaselines 是 equ_name 的 8 条历史基线（Q-D 要停用的那 8 条）。
var qaR7EquNameBaselines = []string{
	"SB002", "SB001", "SB040", "SB010", "SB020", "SB031", "SB050", "SB060",
}

// qaR7EquPosV2 是 47 上 equ_position v2 的 12 条站点码（docs/18 §4.2）。
var qaR7EquPosV2 = []string{
	"ACC-A-SITE-MOC", "ACC-A-SITE-ST01", "ACC-A-SITE-TN01", "ACC-A-SITE-LN01",
	"ACC-A-SITE-CAB01", "ACC-A-SITE-STK01", "ACC-B-SEC1", "ACC-B-TUN1",
	"ACC-C-SITE-01", "ACC-D-CROSS-B1", "ACC-1216-SEC", "ACC-1216-TUN",
}

// qaR7AdminScope 是能维护字典的 A。
func qaR7AdminScope() Scope {
	return Scope{UserID: 7001, UserName: "QA 管理员", Role: RoleAdmin, Domains: []string{crDomA}}
}

// --- ① D1 / D5 / 类型隔离 ----------------------------------------------------

func TestQAR7DictSnapshotDeprecationRules(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquPosition, "v1", now.Add(-72*time.Hour),
			SeededDict(DictTypeEquPosition), nil),
		qaR7Version(DictTypeEquPosition, "v3", now.Add(-time.Hour),
			[]DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
			[]DictEntry{{Code: "ST-C01", Name: "合肥中心"}}),
	}

	// D1：ST-C01 在 SeededDict 里（常量），停用后必须不可用。
	if DictHasCode(DictTypeEquPosition, "ST-C01", versions, now) {
		t.Error("DictHasCode(ST-C01) = true, want false（D1 停用优先于 SeededDict）")
	}
	// 没被点名的基线码照常可用（停用是**逐条**的，不是整版作废）。
	for _, code := range []string{"ST-01", "ST-01L3", "ST-T02", "ST-02L3", "AZ0199"} {
		if !DictHasCode(DictTypeEquPosition, code, versions, now) {
			t.Errorf("DictHasCode(%q) = false, want true（未被停用）", code)
		}
	}

	// D5：候选 = SeededDict 顺序剔除停用项 + v3 新增，顺序不变。
	want := make([]string, 0, len(SeededDict(DictTypeEquPosition)))
	for _, e := range SeededDict(DictTypeEquPosition) {
		if e.Code != "ST-C01" {
			want = append(want, e.Code)
		}
	}
	want = append(want, "AZ0199")
	if got := DictCandidates(DictTypeEquPosition, versions, now); qaR7Join(got) != qaR7Join(want) {
		t.Errorf("DictCandidates = %v\nwant %v（D5：只剔除，不重排）", got, want)
	}

	// 快照本身：Available 里也没有它（不只是 Order），Deprecated 里有它。
	sets := DictSnapshot(DictTypeEquPosition, versions, now)
	if _, ok := sets.Available["ST-C01"]; ok {
		t.Error("DictSnapshot.Available 仍含 ST-C01（D1 要求从可用集删除）")
	}
	if _, ok := sets.Deprecated["ST-C01"]; !ok {
		t.Error("DictSnapshot.Deprecated 缺 ST-C01")
	}
	if _, bad := DictDeprecatedSet(DictTypeEquPosition, versions, now)["ST-C01"]; !bad {
		t.Error("DictDeprecatedSet 缺 ST-C01（§4.9 台账拦截与前端镜像同源于此）")
	}

	// D4：停用码仍算"已存在" → 不能再 added。
	if !DictCodeExists(DictTypeEquPosition, "ST-C01", versions) {
		t.Error("DictCodeExists(ST-C01) = false, want true（D4）")
	}

	// 带 name 的停用条目（给展示/审计用）。
	dep := DictDeprecated(DictTypeEquPosition, versions, now)
	if len(dep) != 1 || dep[0].Code != "ST-C01" || dep[0].Name != "合肥中心" {
		t.Errorf("DictDeprecated = %+v, want 单条 ST-C01/合肥中心", dep)
	}

	// 类型隔离：equ_position 的停用不影响 equ_name 的候选（仍是 8 条基线）。
	if got := DictCandidates(DictTypeEquName, versions, now); len(got) != 8 {
		t.Errorf("DictCandidates(equ_name) = %v, want 8 条基线（字典类型之间互不影响）", got)
	}
	// 别的 dict_type 的版本行里写同名码，不算 equ_name 的停用。
	cross := append([]*mechops.CodeDictVersion{}, versions...)
	cross = append(cross, qaR7Version(DictTypeComponent, "v1", now.Add(-time.Hour),
		nil, []DictEntry{{Code: "SB002", Name: "车道控制器"}}))
	if !DictHasCode(DictTypeEquName, "SB002", cross, now) {
		t.Error("component 版里的 SB002 停用把 equ_name 的 SB002 也停掉了（DictType 过滤漏了）")
	}
}

// --- ② D2：生效时间边界 ------------------------------------------------------

func TestQAR7DictDeprecationEffectiveAtBoundary(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	stop := []DictEntry{{Code: "ST-C01", Name: "合肥中心"}}

	// 恰好等于 now → 算已生效（后端判据是 `EffectiveAt.After(now)` 才算未生效）。
	atNow := []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquPosition, "v2", now, nil, stop),
	}
	if DictHasCode(DictTypeEquPosition, "ST-C01", atNow, now) {
		t.Error("effective_at == now 应算已生效（D2：<= now）")
	}

	// now + 1s → 未生效：可用、不在停用集、不在候选剔除里，但 DictDeprecatedAll 能看到。
	future := []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquPosition, "v2", now.Add(time.Second), nil, stop),
	}
	if !DictHasCode(DictTypeEquPosition, "ST-C01", future, now) {
		t.Error("未生效版本的停用不该影响当前可用性（D2）")
	}
	if got := DictDeprecatedSet(DictTypeEquPosition, future, now); len(got) != 0 {
		t.Errorf("DictDeprecatedSet = %v, want 空（未生效不算）", got)
	}
	if got := DictDeprecated(DictTypeEquPosition, future, now); len(got) != 0 {
		t.Errorf("DictDeprecated = %+v, want 空（未生效不算）", got)
	}
	if got := DictDeprecatedAll(DictTypeEquPosition, future); len(got) != 1 || got[0].Code != "ST-C01" {
		t.Errorf("DictDeprecatedAll = %+v, want 含 ST-C01（写入校验要看未生效的）", got)
	}
	// 时间过了之后再求一次同样的版本 → 生效。
	later := now.Add(2 * time.Second)
	if DictHasCode(DictTypeEquPosition, "ST-C01", future, later) {
		t.Error("生效时间过了之后 ST-C01 仍可用（D2）")
	}

	// 零值 effective_at（脏行）→ 按已生效（与 DictHasCode 改动前口径一致，不藏脏行）。
	dirty := []*mechops.CodeDictVersion{{
		DictType:            DictTypeEquPosition,
		Version:             "v9",
		AddedCodesJSON:      "[]",
		DeprecatedCodesJSON: qaR7Ptr(DictEntriesJSON(stop)),
	}}
	if DictHasCode(DictTypeEquPosition, "ST-C01", dirty, now) {
		t.Error("零值 effective_at 的版本应算已生效（脏行不藏起来）")
	}
}

// --- ③ 脏输入与顺序 ----------------------------------------------------------

func TestQAR7DictSnapshotToleratesDirtyInput(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		nil, // 版本切片里有 nil：不许 panic
		{
			DictType: DictTypeEquName, Version: "v1",
			AddedCodesJSON: `[{"code":"SB006","name":"第一个名字"}]`,
			EffectiveAt:    now.Add(-2 * time.Hour),
		},
		{
			DictType: DictTypeEquName, Version: "v2",
			AddedCodesJSON: `[{"code":"SB006","name":"第二个名字"},{"code":"SB999","name":"新码"}]`,
			// 空 code 的条目要跳过；SB001 是基线 → 停用。
			DeprecatedCodesJSON: qaR7Ptr(`[{"code":"","name":"空码"},{"code":"SB001","name":"路侧单元（RSU）"}]`),
			EffectiveAt:         now.Add(-time.Hour),
		},
		{
			DictType: DictTypeEquName, Version: "v3",
			AddedCodesJSON:      "{not json", // 脏 JSON → 当空集
			DeprecatedCodesJSON: qaR7Ptr("garbage"),
			EffectiveAt:         now.Add(-time.Hour),
		},
		{
			// 加列之前的旧行：deprecated_codes_json 为 NULL。
			DictType: DictTypeEquName, Version: "v0",
			AddedCodesJSON: "[]",
			EffectiveAt:    now.Add(-3 * time.Hour),
		},
	}

	want := []string{"SB002", "SB040", "SB010", "SB020", "SB031", "SB050", "SB060", "SB006", "SB999"}
	if got := DictCandidates(DictTypeEquName, versions, now); qaR7Join(got) != qaR7Join(want) {
		t.Errorf("DictCandidates = %v\nwant %v", got, want)
	}
	if DictHasCode(DictTypeEquName, "SB001", versions, now) {
		t.Error("SB001 被停用后仍可用")
	}
	// 同码两版都 added → 候选只出现一次，名称保留**先出现**的那个。
	sets := DictSnapshot(DictTypeEquName, versions, now)
	if sets.Available["SB006"].Name != "第一个名字" {
		t.Errorf("SB006 名称 = %q, want 第一个名字（D5：同码保留先出现的名称）", sets.Available["SB006"].Name)
	}
	// DictEntryNameOf：基础字典优先 → 再 added（全版本）→ 再 deprecated。
	if got := DictEntryNameOf(DictTypeEquName, "SB999", versions); got != "新码" {
		t.Errorf("DictEntryNameOf(SB999) = %q, want 新码（来自 added）", got)
	}
	if got := DictEntryNameOf(DictTypeEquName, "SB001", versions); got != "路侧单元（RSU）" {
		t.Errorf("DictEntryNameOf(SB001) = %q, want 基线名（基础字典优先）", got)
	}
	if got := DictEntryNameOf(DictTypeEquName, "", versions); got != "" {
		t.Errorf("DictEntryNameOf(空码) = %q, want 空串", got)
	}
}

// --- ④ Q-D：equ_name v3 ------------------------------------------------------

// TestQAR7EquNameV3DeprecatesBaselines：走**真实写入用例**落 equ_name v3
// （added=[] + deprecated=8 基线），核对 §5.2 的四条判据。
func TestQAR7EquNameV3DeprecatesBaselines(t *testing.T) {
	h := newQAR7Harness(t)
	ctx := context.Background()
	now := time.Now()
	h.repo.versions = []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquName, "v1", now.Add(-72*time.Hour), SeededDict(DictTypeEquName), nil),
		qaR7Version(DictTypeEquName, "v2", now.Add(-48*time.Hour), qaR7Entries(qaR7EquNameV2...), nil),
	}

	// 停用条目只给 code（name 由后端从字典派生：§4.1 的"停用当时的名称"）。
	entries := make([]DictEntry, 0, len(qaR7EquNameBaselines))
	for _, code := range qaR7EquNameBaselines {
		entries = append(entries, DictEntry{Code: code})
	}
	ver, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquName, DeprecatedCodes: entries, ExpectedVersion: "v2",
		Remark: "C1：停用 equ_name 历史基线 8 条",
	})
	if err != nil {
		t.Fatalf("落 equ_name v3：%v", err)
	}
	if ver.Version != "v3" {
		t.Errorf("version = %q, want v3", ver.Version)
	}
	if ver.AddedCodesJSON != "[]" {
		t.Errorf("added_codes_json = %q, want \"[]\"（纯停用的一版）", ver.AddedCodesJSON)
	}
	// 停用清单：条数、顺序（= SeededDict 顺序）、名称（派生自基线）。
	dep := DictVersionDeprecatedEntries(ver)
	if len(dep) != 8 {
		t.Fatalf("deprecated = %d 条, want 8", len(dep))
	}
	for i, e := range dep {
		if i < len(qaR7EquNameBaselines) && e.Code != qaR7EquNameBaselines[i] {
			t.Errorf("deprecated[%d] = %q, want %q（保持 SeededDict 顺序）", i, e.Code, qaR7EquNameBaselines[i])
		}
		if e.Name != SeededDictName(DictTypeEquName, e.Code) {
			t.Errorf("%s 的名称 = %q, want 派生自基线 %q", e.Code, e.Name, SeededDictName(DictTypeEquName, e.Code))
		}
	}

	// 判据①：候选只剩 v2 的 11 条（顺序逐条）。
	versions, err := h.repo.ListDictVersions(ctx, DictTypeEquName)
	if err != nil {
		t.Fatalf("ListDictVersions: %v", err)
	}
	if got := DictCandidates(DictTypeEquName, versions, time.Now()); qaR7Join(got) != qaR7Join(qaR7EquNameV2) {
		t.Errorf("DictCandidates(equ_name) = %v\nwant %v（v2 的 11 条）", got, qaR7EquNameV2)
	}
	// 判据②：SB002 同时在 SeededDict 里 → 停用赢（D1）。
	if DictHasCode(DictTypeEquName, "SB002", versions, time.Now()) {
		t.Error("DictHasCode(SB002) = true, want false（D1）")
	}
	// 判据③：仍算已存在（D4）。
	if !DictCodeExists(DictTypeEquName, "SB002", versions) {
		t.Error("DictCodeExists(SB002) = false, want true（D4）")
	}
	// 判据④：v2 那 11 条都还可用（存量主码不受影响）。
	for _, code := range qaR7EquNameV2 {
		if !DictHasCode(DictTypeEquName, code, versions, time.Now()) {
			t.Errorf("DictHasCode(%q) = false, want true（equ_name v2 的 11 条不停）", code)
		}
	}
}

// --- ⑤ 写入校验：拒绝路径一律不留半截数据 ------------------------------------

func TestQAR7AddDictVersionDeprecateRejections(t *testing.T) {
	h := newQAR7Harness(t)
	ctx := context.Background()
	now := time.Now()
	h.repo.versions = []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquPosition, "v1", now.Add(-72*time.Hour), SeededDict(DictTypeEquPosition), nil),
		qaR7Version(DictTypeEquPosition, "v2", now.Add(-48*time.Hour), qaR7Entries(qaR7EquPosV2...), nil),
	}
	base := len(h.repo.versions)

	// 停一个字典里不存在的码（显式给 name）→ 400 + 消息说清"不存在"。
	_, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType:        DictTypeEquPosition,
		DeprecatedCodes: []DictEntry{{Code: "AZ9999", Name: "查无此码"}},
	})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("停用不存在的码（带 name）→ err = %v, want invalid_argument", err)
	}
	if err != nil && !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("停用不存在的码：消息 = %q, want 说明 does not exist", err.Error())
	}

	// 下面每一条都要么 400 要么 409，且**版本表行数不变**（不留半截数据）。
	cases := []struct {
		name    string
		in      CodeDictVersionInput
		wantErr error
	}{
		{
			name:    "added/deprecated 都空",
			in:      CodeDictVersionInput{DictType: DictTypeEquPosition},
			wantErr: errs.ErrInvalid,
		},
		{
			name: "同一版既新增又停用同一个码",
			in: CodeDictVersionInput{
				DictType:        DictTypeEquPosition,
				AddedCodes:      []DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
				DeprecatedCodes: []DictEntry{{Code: "AZ0199", Name: "AZ 位置 0199"}},
			},
			wantErr: errs.ErrInvalid,
		},
		{
			name: "停用形状不合法的码",
			in: CodeDictVersionInput{
				DictType:        DictTypeEquPosition,
				DeprecatedCodes: []DictEntry{{Code: "not a code", Name: "x"}},
			},
			wantErr: errs.ErrInvalid,
		},
		{
			name: "停用另一个字典里的码（equ_name 的 SB002 不在 equ_position）",
			in: CodeDictVersionInput{
				DictType:        DictTypeEquPosition,
				DeprecatedCodes: []DictEntry{{Code: "SB002", Name: "车道控制器"}},
			},
			wantErr: errs.ErrInvalid,
		},
		{
			name: "乐观锁不匹配（当前 v2，传 v1）",
			in: CodeDictVersionInput{
				DictType:        DictTypeEquPosition,
				DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
				ExpectedVersion: "v1",
			},
			wantErr: ErrCodeDictVersionConflict,
		},
		{
			name: "停用不存在的码（不给 name → 派生不到）",
			in: CodeDictVersionInput{
				DictType:        DictTypeEquPosition,
				DeprecatedCodes: []DictEntry{{Code: "AZ9999"}},
			},
			wantErr: errs.ErrInvalid,
		},
	}
	for _, tc := range cases {
		_, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), tc.in)
		t.Logf("%s → %v", tc.name, err)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s：err = %v, want %v", tc.name, err, tc.wantErr)
		}
		if tc.wantErr == errs.ErrInvalid && !errors.Is(err, errs.ErrInvalid) {
			t.Errorf("%s：也要命中 errs.ErrInvalid（400 兜底）", tc.name)
		}
		if len(h.repo.versions) != base {
			t.Fatalf("%s：被拒的请求落了数据（版本行 %d → %d）", tc.name, base, len(h.repo.versions))
		}
	}

	// 批内重复停用：至少要被拒（实现口径 409 duplicate），且不落库。
	_, err = h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition,
		DeprecatedCodes: []DictEntry{
			{Code: "ST-C01"}, {Code: "ST-C01"},
		},
	})
	if err == nil {
		t.Error("同一版里把同一个码列两次停用 → 被接受了，want 拒绝")
	} else {
		t.Logf("批内重复停用 → %v", err)
	}
	if len(h.repo.versions) != base {
		t.Fatalf("批内重复停用被拒后仍落了数据：%d → %d", base, len(h.repo.versions))
	}

	// 正路径：只停用一版 → v3；随后"重复停用 / 停用后新增"各自 409。
	ver, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
		ExpectedVersion: "v2",
	})
	if err != nil {
		t.Fatalf("停用一版（added=[]）：%v", err)
	}
	if ver.Version != "v3" || ver.AddedCodesJSON != "[]" {
		t.Fatalf("停用版 = v%s added=%q, want v3 / \"[]\"", ver.Version, ver.AddedCodesJSON)
	}
	if ver.DeprecatedCodesJSON == nil || !strings.Contains(*ver.DeprecatedCodesJSON, "ST-C01") {
		t.Fatalf("deprecated_codes_json = %v, want 含 ST-C01 的 JSON（不是 NULL）", ver.DeprecatedCodesJSON)
	}
	afterStop := len(h.repo.versions)
	if _, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType: DictTypeEquPosition, DeprecatedCodes: []DictEntry{{Code: "ST-C01"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("重复停用 → err = %v, want code_dict_duplicate", err)
	}
	if _, err := h.svc.AddCodeDictVersion(ctx, qaR7AdminScope(), CodeDictVersionInput{
		DictType:   DictTypeEquPosition,
		AddedCodes: []DictEntry{{Code: "ST-C01", Name: "合肥中心"}},
	}); !errors.Is(err, ErrCodeDictDuplicate) {
		t.Errorf("停用后再新增同码 → err = %v, want code_dict_duplicate（D3 不可逆）", err)
	}
	if len(h.repo.versions) != afterStop {
		t.Errorf("重复停用/停用后新增被拒后仍落了数据：%d → %d", afterStop, len(h.repo.versions))
	}
}

// --- ⑥ Q-A：台账新建的停用码拦截 --------------------------------------------

// qaR7Resources 是台账写面的替身：CreateResource 记账 + 可选注入"主码已存在"
// （模拟真库唯一键冲突，用于导入行的 Skipped / Errors 分流）。
type qaR7Resources struct {
	*codeRequestFakeResources
	created  []*mechops.Resource
	dupCodes map[string]bool
}

func (f *qaR7Resources) CreateResource(_ context.Context, r *mechops.Resource) error {
	if f.dupCodes[r.ResourceCode] {
		return fmt.Errorf("%w: duplicate resource_code %s", errs.ErrConflict, r.ResourceCode)
	}
	r.ID = uint64(9000 + len(f.created))
	cp := *r
	f.created = append(f.created, &cp)
	f.add(&cp)
	return nil
}

// qaR7Sites 只实现 GetSite（CreateResource 从站点派生 dom / section / stake）。
type qaR7Sites struct {
	SiteRepo
	site *mechops.Site
}

func (f *qaR7Sites) GetSite(_ context.Context, id uint64) (*mechops.Site, error) {
	if f.site != nil && f.site.ID == id {
		return f.site, nil
	}
	return nil, fmt.Errorf("%w: site %d", errs.ErrNotFound, id)
}

type qaR7Harness struct {
	svc  *Service
	repo *codeRequestFakeRepo
	res  *qaR7Resources
}

func newQAR7Harness(t *testing.T) *qaR7Harness {
	t.Helper()
	repo := newCodeRequestFakeRepo()
	res := &qaR7Resources{
		codeRequestFakeResources: newCodeRequestFakeResources(),
		dupCodes:                 map[string]bool{},
	}
	sites := &qaR7Sites{site: &mechops.Site{
		ID: 11, SiteCode: "ST-T01", NameZh: "蜀山隧道", Dom: crDomA, SectionCode: "SEC-1",
	}}
	types := &fakeTypeRepo{types: map[string]*mechops.ResourceType{
		"camera": {Name: "camera", Enabled: true},
	}}
	svc := New(Options{
		Config: Config{Enabled: true}, CodeRequests: repo, Resources: res,
		Sites: sites, Types: types,
	})
	return &qaR7Harness{svc: svc, repo: repo, res: res}
}

// deprecateNow 走真实用例落一版"纯停用"（只给 code，name 由后端派生）。
func (h *qaR7Harness) deprecateNow(t *testing.T, dictType string, codes ...string) {
	t.Helper()
	entries := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		entries = append(entries, DictEntry{Code: c})
	}
	if _, err := h.svc.AddCodeDictVersion(context.Background(), qaR7AdminScope(), CodeDictVersionInput{
		DictType: dictType, DeprecatedCodes: entries,
	}); err != nil {
		t.Fatalf("停用 %s %v: %v", dictType, codes, err)
	}
}

// deprecateAt 落一版"排期生效"的停用（D2：现在不生效）。
func (h *qaR7Harness) deprecateAt(t *testing.T, dictType string, at time.Time, codes ...string) {
	t.Helper()
	entries := make([]DictEntry, 0, len(codes))
	for _, c := range codes {
		entries = append(entries, DictEntry{Code: c})
	}
	when := at
	if _, err := h.svc.AddCodeDictVersion(context.Background(), qaR7AdminScope(), CodeDictVersionInput{
		DictType: dictType, DeprecatedCodes: entries, EffectiveAt: &when,
	}); err != nil {
		t.Fatalf("排期停用 %s %v: %v", dictType, codes, err)
	}
}

func (h *qaR7Harness) addDictVersion(t *testing.T, dictType string, added ...string) {
	t.Helper()
	if _, err := h.svc.AddCodeDictVersion(context.Background(), qaR7AdminScope(), CodeDictVersionInput{
		DictType: dictType, AddedCodes: qaR7Entries(added...),
	}); err != nil {
		t.Fatalf("落 %s 版本 %v: %v", dictType, added, err)
	}
}

func qaR7Resource(code, name, pos, equName string) *mechops.Resource {
	return &mechops.Resource{
		ResourceCode: code, Name: name, ResourceType: "camera", SiteID: 11,
		EquipNameCode: equName, EquipPositionCode: pos,
	}
}

func TestQAR7CreateResourceDeprecatedCodeGate(t *testing.T) {
	h := newQAR7Harness(t)
	ctx := context.Background()
	h.addDictVersion(t, DictTypeEquPosition, qaR7EquPosV2...)
	// 停一条 v2 的码 + 一条 SeededDict 常量（ST-C01），两条都要拦。
	h.deprecateNow(t, DictTypeEquPosition, "ACC-1216-TUN", "ST-C01")
	h.deprecateNow(t, DictTypeEquName, "SB002")

	// ① 位置码停用 → 400 mechops.code_dict_missing，data.missing 带 field/value/candidates。
	_, err := h.svc.CreateResource(ctx, superScope(), qaR7Resource("QA7-R-1", "停用位置码", "ACC-1216-TUN", ""))
	if !errors.Is(err, ErrCodeDictMissing) || !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("停用位置码新建 → err = %v, want code_dict_missing + invalid", err)
	}
	var missing *codeDictMissingError
	if !errors.As(err, &missing) || len(missing.Missing) != 1 {
		t.Fatalf("err = %#v, want *codeDictMissingError 且 missing 1 项", err)
	}
	m := missing.Missing[0]
	if m.Field != "equip_position_code" || m.Value != "ACC-1216-TUN" {
		t.Errorf("missing[0] = %+v, want field=equip_position_code value=ACC-1216-TUN", m)
	}
	// 候选用**逐条相等**判定（字符串包含会踩前缀坑：`ST-T01` 是 `ST-T01C` 的
	// 前缀，包含判定会把"仍在候选里的 ST-T01C"误报成"停用码没剔掉"）。
	if qaR7Has(m.Candidates, "ACC-1216-TUN") {
		t.Errorf("candidates 里还有被停用的 ACC-1216-TUN：%v", m.Candidates)
	}
	if qaR7Has(m.Candidates, "ST-C01") {
		t.Errorf("candidates 里还有被停用的基线 ST-C01：%v", m.Candidates)
	}
	if !qaR7Has(m.Candidates, "ACC-1216-SEC") || !qaR7Has(m.Candidates, "ST-02") {
		t.Errorf("candidates 缺仍可用的码（ACC-1216-SEC / ST-02）：%v", m.Candidates)
	}
	if len(h.res.created) != 0 {
		t.Errorf("被拦的请求不该落库，实际落了 %d 行", len(h.res.created))
	}

	// ② 基线常量 ST-C01 也拦得住（D1 落到台账：G2 的落点）。
	if _, err := h.svc.CreateResource(ctx, superScope(),
		qaR7Resource("QA7-R-2", "停用基线", "ST-C01", "")); !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("SeededDict 基线被停用后仍能写进台账 → err = %v", err)
	}

	// ③ 两个字段都停用 → 只报第一个（equip_name_code 先，§4.9.3）。
	_, err = h.svc.CreateResource(ctx, superScope(),
		qaR7Resource("QA7-R-3", "两个都停用", "ACC-1216-TUN", "SB002"))
	var two *codeDictMissingError
	if !errors.As(err, &two) || len(two.Missing) != 1 || two.Missing[0].Field != "equip_name_code" {
		t.Errorf("两字段都停用应只报 equip_name_code：%v", err)
	}

	// ④ 门禁**只判停用**：形状合法但不在字典里的码照旧放行（不许越权收紧成 !DictHasCode）。
	if _, err := h.svc.CreateResource(ctx, superScope(),
		qaR7Resource("QA7-R-4", "不在字典但形状合法", "AZ0199", "")); err != nil {
		t.Errorf("形状合法但不在字典里的码被拦了（超出 Q-A 授权）：%v", err)
	}
	// ⑤ 未停用的码照常新建。
	if _, err := h.svc.CreateResource(ctx, superScope(),
		qaR7Resource("QA7-R-5", "正常", "ACC-1216-SEC", "")); err != nil {
		t.Errorf("未停用的码应能新建：%v", err)
	}
	if len(h.res.created) != 2 {
		t.Errorf("落库行数 = %d, want 2（QA7-R-4 / QA7-R-5）", len(h.res.created))
	}
}

// --- ⑦ Q-A：台账编辑只拦"改成停用码" ----------------------------------------

func TestQAR7UpdateResourceDeprecatedCodeGate(t *testing.T) {
	h := newQAR7Harness(t)
	ctx := context.Background()
	h.addDictVersion(t, DictTypeEquPosition, qaR7EquPosV2...)
	row := h.res.add(&mechops.Resource{
		ResourceCode: "QA7-U-1", Name: "存量设备", ResourceType: "camera",
		SiteID: 11, SiteCode: "ST-T01", SectionCode: "SEC-1", Dom: crDomA,
		EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-TUN",
	})

	h.deprecateNow(t, DictTypeEquPosition, "ACC-1216-TUN", "ACC-1216-SEC")
	// 排期明天才生效的停用（D2：今天不算停用）。
	h.deprecateAt(t, DictTypeEquPosition, time.Now().Add(24*time.Hour), "ACC-A-SITE-MOC")
	h.deprecateNow(t, DictTypeEquName, "SB002")

	// N1：只改 ip / owner_team（编码字段根本没带）→ 放行。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		IP: "10.1.2.3", OwnerTeam: "机电二队",
	}, nil); err != nil {
		t.Fatalf("改其他字段（编码未变）应放行：%v", err)
	}
	if got := h.res.byID[row.ID]; got.IP != "10.1.2.3" || got.EquipPositionCode != "ACC-1216-TUN" {
		t.Fatalf("改其他字段后行 = %+v", got)
	}

	// 整表提交（把当前值原样带回）→ patch.X == cur.X → 放行。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipNameCode: "SB006", EquipPositionCode: "ACC-1216-TUN",
	}, nil); err != nil {
		t.Fatalf("编码字段写成当前值应放行：%v", err)
	}

	// 把位置码**改成**另一个停用码 → 400，且行不被改。
	_, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipPositionCode: "ACC-1216-SEC",
	}, nil)
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("改成停用码 → err = %v, want code_dict_missing", err)
	}
	var missing *codeDictMissingError
	if !errors.As(err, &missing) || len(missing.Missing) != 1 ||
		missing.Missing[0].Field != "equip_position_code" || missing.Missing[0].Value != "ACC-1216-SEC" {
		t.Errorf("missing = %+v, want field=equip_position_code value=ACC-1216-SEC", missing)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "ACC-1216-TUN" {
		t.Errorf("被拦的编辑改动了行：%q", got.EquipPositionCode)
	}

	// 把名称码改成停用基线 SB002 → 400（field=equip_name_code）。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipNameCode: "SB002",
	}, nil); !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("名称码改成停用码 → err = %v, want code_dict_missing", err)
	}

	// 门禁只判停用：改成"形状合法但不在字典里"的码 → 放行。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipPositionCode: "AZ0199",
	}, nil); err != nil {
		t.Fatalf("改成不在字典里但形状合法的码应放行：%v", err)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "AZ0199" {
		t.Fatalf("位置码 = %q, want AZ0199", got.EquipPositionCode)
	}

	// D2：拆排期（明天生效）的停用码 → 今天放行。
	if _, err := h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{
		EquipPositionCode: "ACC-A-SITE-MOC",
	}, nil); err != nil {
		t.Fatalf("排期未生效的停用码应放行（D2）：%v", err)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "ACC-A-SITE-MOC" {
		t.Fatalf("位置码 = %q, want ACC-A-SITE-MOC", got.EquipPositionCode)
	}

	// §4.9.3：两列编码不在 clear_fields 白名单里 → 清不掉（显式 400，不静默清空）。
	_, err = h.svc.UpdateResourceWithClear(ctx, superScope(), row.ID, &mechops.Resource{}, []string{"equip_position_code"})
	if !errors.Is(err, errs.ErrInvalid) {
		t.Errorf("clear_fields=[equip_position_code] → err = %v, want invalid（白名单不含两列编码）", err)
	}
	if got := h.res.byID[row.ID]; got.EquipPositionCode != "ACC-A-SITE-MOC" {
		t.Errorf("被拒的 clear 改动了行：%q", got.EquipPositionCode)
	}
}

// --- ⑧ Q-A：CSV 导入不豁免（且与"查重 Skipped"的先后关系被钉住）-------------

func TestQAR7ImportDeprecatedCodeRows(t *testing.T) {
	h := newQAR7Harness(t)
	ctx := context.Background()
	h.addDictVersion(t, DictTypeEquPosition, qaR7EquPosV2...)
	h.deprecateNow(t, DictTypeEquPosition, "ACC-1216-TUN")
	// 两条"库里已有主码"的行：一条同时带停用码（→ Errors），一条码正常（→ Skipped）。
	h.res.dupCodes["QA7-IMP-DUP-BAD"] = true
	h.res.dupCodes["QA7-IMP-DUP-OK"] = true

	rows := []*mechops.Resource{
		qaR7Resource("QA7-IMP-1", "正常行一", "ACC-1216-SEC", "SB006"),
		qaR7Resource("QA7-IMP-BAD", "停用码行", "ACC-1216-TUN", "SB006"),
		qaR7Resource("QA7-IMP-2", "正常行二", "", "SB006"),
		qaR7Resource("QA7-IMP-DUP-BAD", "重复且带停用码", "ACC-1216-TUN", "SB006"),
		qaR7Resource("QA7-IMP-DUP-OK", "重复但码正常", "ACC-1216-SEC", "SB006"),
	}
	res, err := h.svc.ImportResources(ctx, superScope(), rows)
	if err != nil {
		t.Fatalf("ImportResources: %v", err)
	}
	// 逐行判定：2 行落库、2 行进 Errors、1 行进 Skipped（不整批回滚）。
	if res.Created != 2 || len(res.Errors) != 2 || res.Skipped != 1 {
		t.Fatalf("导入结果 Created=%d Errors=%d Skipped=%d, want 2/2/1",
			res.Created, len(res.Errors), res.Skipped)
	}
	// 停用码行 → Errors（Field=row），不是 Skipped。
	if res.Errors[0].Row != 2 || res.Errors[0].Field != "row" {
		t.Errorf("Errors[0] = %+v, want row=2 field=row", res.Errors[0])
	}
	if !strings.Contains(res.Errors[0].Message, "mechops.code_dict_missing") ||
		!strings.Contains(res.Errors[0].Message, "equip_position_code=ACC-1216-TUN") {
		t.Errorf("Errors[0].Message = %q, want 带 code_dict_missing 与字段/值", res.Errors[0].Message)
	}
	// §4.9.4 已声明的副作用：**重复 + 停用码**的行在查重之前就被停用门禁拦下 → Errors。
	if res.Errors[1].Row != 4 || !strings.Contains(res.Errors[1].Message, "mechops.code_dict_missing") {
		t.Errorf("重复且带停用码的行 = %+v, want row=4 且落 Errors（不是 Skipped）", res.Errors[1])
	}
	created := make([]string, 0, len(h.res.created))
	for _, r := range h.res.created {
		created = append(created, r.ResourceCode)
	}
	if qaR7Join(created) != "QA7-IMP-1,QA7-IMP-2" {
		t.Errorf("落库行 = %v, want [QA7-IMP-1 QA7-IMP-2]（其余行照常落库）", created)
	}
}

// --- ⑧b 申请单：草稿照旧能建（有意不拦），提交才 400 ---------------------------

// TestQAR7DraftKeepsDeprecatedCodeSubmitBlocked：§4.3 第 1b 行（**有意不拦**）——
// 建/改草稿只校形状（`normalizeCodeRequestFields` 的 `ValidDictCode`），字典可用
// 性留给 submit；否则在途草稿会集体打不开。提交走 `DictHasCode` → 400，且
// `data.missing` 回带的候选里没有停用码。
func TestQAR7DraftKeepsDeprecatedCodeSubmitBlocked(t *testing.T) {
	h := newCodeRequestHarness(t)
	ctx := context.Background()
	// 建单夹具用的就是 SB010 / ST-T01（两条基线），先把它们停用。
	for _, tc := range []struct{ dictType, code string }{
		{DictTypeEquName, "SB010"}, {DictTypeEquPosition, "ST-T01"},
	} {
		if _, err := h.svc.AddCodeDictVersion(ctx, h.admin, CodeDictVersionInput{
			DictType: tc.dictType, DeprecatedCodes: []DictEntry{{Code: tc.code}},
		}); err != nil {
			t.Fatalf("停用 %s/%s: %v", tc.dictType, tc.code, err)
		}
	}

	// ① 建草稿：停用码仍能存（只校形状）。
	draft, err := h.svc.CreateCodeRequest(ctx, h.section, CodeRequestInput{
		Dom: crDomA, SystemCode: "XT5", EquCode: "SB010", EquName: "射流风机",
		EquPositionCode: "ST-T01", Qty: intPtrForQA7(1), Purpose: "隧道通风扩容",
	})
	if err != nil {
		t.Fatalf("停用码建草稿被拦了（§4.3 1b 是有意不拦）：%v", err)
	}
	if draft.Status != CodeRequestDraft {
		t.Fatalf("草稿状态 = %q, want draft", draft.Status)
	}

	// ② 提交：400 code_dict_missing，两个字段都进 missing（聚合，与台账单字段不同）。
	_, err = h.svc.SubmitCodeRequest(ctx, h.section, draft.ID)
	if !errors.Is(err, ErrCodeDictMissing) {
		t.Fatalf("提交带停用码的草稿 → err = %v, want code_dict_missing", err)
	}
	var missing *codeDictMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("err = %T, want *codeDictMissingError", err)
	}
	fields := map[string]CodeDictMissing{}
	for _, m := range missing.Missing {
		fields[m.Field] = m
	}
	for _, field := range []string{"equ_code", "equ_position_code"} {
		if _, ok := fields[field]; !ok {
			t.Errorf("missing 缺 %s（实际 %+v）", field, missing.Missing)
		}
	}
	if qaR7Has(fields["equ_code"].Candidates, "SB010") {
		t.Errorf("equ_code 的 candidates 里还有被停用的 SB010：%v", fields["equ_code"].Candidates)
	}
	if !qaR7Has(fields["equ_code"].Candidates, "SB002") {
		t.Errorf("equ_code 的 candidates 缺仍可用的基线 SB002：%v", fields["equ_code"].Candidates)
	}
	if qaR7Has(fields["equ_position_code"].Candidates, "ST-T01") {
		t.Errorf("equ_position_code 的 candidates 里还有被停用的 ST-T01：%v",
			fields["equ_position_code"].Candidates)
	}
	// 前缀保护：`ST-T01C` 没被停用，必须还在候选里（别把 ST-T01 的剔除做成前缀过滤）。
	if !qaR7Has(fields["equ_position_code"].Candidates, "ST-T01C") {
		t.Errorf("equ_position_code 的 candidates 误删了没被停用的 ST-T01C：%v",
			fields["equ_position_code"].Candidates)
	}
	// 提交被拒后单子仍是草稿（没有半截状态迁移）。
	after, err := h.svc.GetCodeRequest(ctx, h.section, draft.ID)
	if err != nil {
		t.Fatalf("GetCodeRequest: %v", err)
	}
	if after.Status != CodeRequestDraft {
		t.Errorf("提交被拒后状态 = %q, want draft", after.Status)
	}
}

// intPtrForQA7 是 CodeRequestInput.Qty（*int）的字面量助手。
func intPtrForQA7(n int) *int { return &n }

// --- ⑨ CLI T-66c 的 PlanDictEntries 仍把停用码当"库里已有" -------------------

func TestQAR7PlanDictEntriesSeesDeprecatedAsExisting(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	versions := []*mechops.CodeDictVersion{
		qaR7Version(DictTypeEquPosition, "v1", now.Add(-72*time.Hour), SeededDict(DictTypeEquPosition), nil),
		qaR7Version(DictTypeEquPosition, "v2", now.Add(-48*time.Hour), qaR7Entries(qaR7EquPosV2...), nil),
		qaR7Version(DictTypeEquPosition, "v3", now.Add(-time.Hour), nil,
			[]DictEntry{{Code: "ST-C01", Name: "合肥中心"}, {Code: "ACC-1216-TUN", Name: "1216 隧道"}}),
	}
	toAdd, skipped := PlanDictEntries(DictTypeEquPosition, []DictEntry{
		{Code: "ST-C01", Name: "合肥中心"},          // 停用过的基线
		{Code: "ACC-1216-TUN", Name: "1216 隧道"}, // 停用过的 v2 条目
		{Code: "NEW-0001", Name: "全新条目"},        // 从没出现过
	}, versions)
	if got := qaR7Codes(toAdd); qaR7Join(got) != "NEW-0001" {
		t.Errorf("toAdd = %v, want [NEW-0001]（停用码不该被再补一次）", got)
	}
	if got := qaR7Codes(skipped); qaR7Join(got) != "ST-C01,ACC-1216-TUN" {
		t.Errorf("skipped = %v, want [ST-C01 ACC-1216-TUN]（DictCodeExists 连停用码也算已存在）", got)
	}
}
