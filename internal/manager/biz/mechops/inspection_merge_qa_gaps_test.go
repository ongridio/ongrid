package mechops

// ---------------------------------------------------------------------------
// T-39 QA 补测（两个缺口，均不重写实现者已有的用例）
//
// 缺口一：设计 §16.2 明确要求"整批都已被别人做过 → 不写库"（写库会推高
// 版本号，让别人的 CAS 白落空一次）。已有用例只断言了响应的
// `applied_codes` 为空，**没有任何用例断言"没有落库"** —— 把 early-return
// 删掉、照常写一次同样的 JSON，所有已有用例仍然是绿的。
//
// 缺口二："0 个新增权限键"没有任何红得起来的断言。`AllObjActs()` 的既有用例
// 只做**成员判断**（"这两个键必须在集合里"），加一个新键（例如给 H5 单独开
// 一个 `mechops:h5:inspection:write`）不会有任何测试变红，而 `/permissions/me`
// 的回答就此与 PC 分叉。这里把集合的**大小**钉住。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/mechopsperm"
)

// countingMergeRepo 记录合并写库被调用了几次（"不写库"只能这样证明：
// 结果一样、响应一样，唯一差别是有没有那次 UPDATE）。
type countingMergeRepo struct {
	*fakeInspectionRepo
	writes int
}

func (f *countingMergeRepo) MergeRunResults(ctx context.Context, w MergeRunResultsWrite) (int64, error) {
	f.writes++
	return f.fakeInspectionRepo.MergeRunResults(ctx, w)
}

// TestMergeWritesNothingWhenEveryItemWasAlreadyDone：
// 整批都是别人已有的结论 → 200 + 全量 skipped_codes + applied_codes 是**空数组**
// （不是 null）+ 一次库都不写。
func TestMergeWritesNothingWhenEveryItemWasAlreadyDone(t *testing.T) {
	h := newMergeHarness(t, []CheckItem{manualItem("cam_online", true), manualItem("fan_vibration", false)},
		CheckResult{Code: "cam_online", State: mechops.InspectionResultOK, Detail: "他做的"},
		CheckResult{Code: "fan_vibration", State: mechops.InspectionResultAbnormal, Detail: "他做的"})
	counting := &countingMergeRepo{fakeInspectionRepo: h.insp}
	h.svc.dep.Inspections = counting
	before := h.insp.runs[9].ResultsJSON
	beforeReport := h.insp.runs[9].ReportMd

	out, err := h.svc.MergeInspectionRunResults(context.Background(), superScope(), 9,
		&InspectionMergeInput{Results: []CheckResult{
			{Code: "cam_online", State: mechops.InspectionResultOK, Detail: "我做的"},
			{Code: "fan_vibration", State: mechops.InspectionResultOK, Detail: "我做的"},
		}})
	if err != nil {
		t.Fatalf("整批都被人做过不是错误，应回 200: %v", err)
	}
	if len(out.SkippedCodes) != 2 {
		t.Fatalf("skipped_codes = %v, want 两项都在（H5 要逐条提示「已由他人完成、未覆盖」）", out.SkippedCodes)
	}
	if counting.writes != 0 {
		t.Fatalf("MergeRunResults 被调用了 %d 次，want 0："+
			"整批没有可写内容时落库会把结果版本号推高，让别人的 CAS 白落空一次", counting.writes)
	}
	if h.insp.runs[9].ResultsJSON != before || h.insp.runs[9].ReportMd != beforeReport {
		t.Fatal("整批跳过之后库里被改了")
	}
	// 形状：`applied_codes` 必须是 []，不能是 null（前端 .length 会炸）。
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"applied_codes":[]`) {
		t.Fatalf("响应 = %s，want applied_codes 为 []（null 会让 H5 的 .forEach 直接报错）", raw)
	}
}

// TestT39AddedNoPermissionKeys：T-39 的 6 条 H5 路由**复用**既有键。
//
// 集合大小由 36 变成 44 是 T-51 有意为之（44 键 = 36 + 8 个新键，D-1/D-2 拍板），
// 所以这条断言现在守的是"T-39 自己没加键"这件事的另一半：H5 路由用的键必须
// 落在既有集合里，而不是又造一批 h5:* 键。/permissions/me 与 PC 的回答必须同源。
func TestT39AddedNoPermissionKeys(t *testing.T) {
	// T-51：44 键闭集（KeyCount），不再写 36。
	t51ObjActs := mechopsperm.KeyCount
	acts := AllObjActs()
	if len(acts) != t51ObjActs {
		t.Fatalf("AllObjActs() = %d 个键，want %d（T-51 的 44 键闭集）", len(acts), t51ObjActs)
	}
	// T-39 的 6 条 H5 路由必须仍然复用这 5 个既有键。
	for _, key := range []string{
		"mechops:h5:use", "mechops:inspection:write", "mechops:orders:list",
		"mechops:orders:write", "mechops:resources:list",
	} {
		if !mechopsperm.Has(key) {
			t.Fatalf("T-39 使用的键 %q 不在 44 键闭集内", key)
		}
	}
	// H5 专属键只有一个。多出来的 h5:* 键会让 /permissions/me 与 PC 的回答分叉。
	for _, k := range acts {
		if strings.Contains(k, ":h5:") && k != "mechops:h5:use" {
			t.Fatalf("出现新的 H5 权限键 %q：H5 端点必须与 PC 同键（否则同一账号在两端看到不同按钮）", k)
		}
	}
}
