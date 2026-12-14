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

// TestT39AddedNoPermissionKeys：T-39 的 6 条 H5 路由**复用**既有键，
// 集合大小必须仍是 36（S1 末：28 + S0 的 4 + T-56/T-24 的 2 + T-34 的 1 +
// T-36 的 1）。加键必须改这个数字，改数字时必须能在评审里说出来是为哪条路由。
func TestT39AddedNoPermissionKeys(t *testing.T) {
	const t39ObjActs = 36
	acts := AllObjActs()
	if len(acts) != t39ObjActs {
		t.Fatalf("AllObjActs() = %d 个键，want %d：T-39 的 6 条 H5 路由应复用既有键"+
			"（h5:use / inspection:write / orders:list / orders:write / resources:list）", len(acts), t39ObjActs)
	}
	// H5 专属键只有一个。多出来的 h5:* 键会让 /permissions/me 与 PC 的回答分叉。
	for _, k := range acts {
		if strings.Contains(k, ":h5:") && k != "mechops:h5:use" {
			t.Fatalf("出现新的 H5 权限键 %q：H5 端点必须与 PC 同键（否则同一账号在两端看到不同按钮）", k)
		}
	}
}
