package mechops

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：§2.2.3 H5 设备卡的"双分支 + 只有 F 写扫码留痕"
//
// 这一条在 HTTP 层的夹具里量不到（route 级 fake 的 TouchScan 是空实现，
// 写没写都看不出来），所以放 biz 层用 spy 量：**非 F 读设备卡必须零次
// TouchScan**。它不是洁癖 —— `last_scanned_by` 是 F 行级隔离的凭据，给非 F
// 写一笔，就把那台设备挂进了他自己"我扫过的设备"集合（见 h5_uc.go:130 的注释）。
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

type qaH5ResRepo struct {
	ResourceRepo
	rows       []*mechops.Resource
	touchCalls int
	touchedBy  []string
}

func (f *qaH5ResRepo) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	for _, r := range f.rows {
		if r.ResourceCode == code {
			return r, nil
		}
	}
	return nil, errNotFoundForQA{}
}

func (f *qaH5ResRepo) TouchScan(_ context.Context, _ uint64, userID string, _ time.Time) error {
	f.touchCalls++
	f.touchedBy = append(f.touchedBy, userID)
	return nil
}

func (f *qaH5ResRepo) ListResources(_ context.Context, q ResourceQuery) ([]*mechops.Resource, int64, error) {
	out := make([]*mechops.Resource, 0, len(f.rows))
	for _, r := range f.rows {
		if q.FieldUserID == "" || q.FieldUserID == r.LastScannedBy {
			out = append(out, r)
		}
	}
	return out, int64(len(out)), nil
}

// errNotFoundForQA 让"设备不在台账里"走 errs.ErrNotFound（bind 的判据）。
type errNotFoundForQA struct{}

func (errNotFoundForQA) Error() string { return "not found" }

// TestQAPRD001H5DeviceCardTouchesScanOnlyForField 是两条相反断言：
//
//	V（非 F）读设备卡 → 200 语义（返回设备）+ **touchCalls == 0**
//	F 读设备卡（在我可见集合里）→ touchCalls == 1，且写入的是自己的 userID 串
func TestQAPRD001H5DeviceCardTouchesScanOnlyForField(t *testing.T) {
	res := &mechops.Resource{
		ID: 5001, ResourceCode: "QA-CAM-9", Name: "QA 摄像机",
		ResourceType: "camera", Subtype: "bullet", Dom: "dom:1",
		SectionCode: "S01", SiteCode: "SITE-1",
	}

	// --- V：非现场会话 ---
	vn := &qaH5ResRepo{rows: []*mechops.Resource{res}}
	vs := newService(Options{Resources: vn})
	got, err := vs.BindH5Device(context.Background(),
		Scope{UserID: 8801, Role: RoleViewer, Domains: []string{"dom:1"}}, "QA-CAM-9")
	if err != nil {
		t.Fatalf("V 读设备卡：%v（非 F 必须可读：§2.4 M8「只读」）", err)
	}
	if got == nil || got.ID != 5001 {
		t.Fatalf("V 读到的设备 = %+v", got)
	}
	if vn.touchCalls != 0 {
		t.Fatalf("V 读设备卡写了 %d 次扫码留痕（%v）—— 非 F 不许写 last_scanned_by",
			vn.touchCalls, vn.touchedBy)
	}

	// --- F：在自己可见集合里（last_scanned_by == 我自己）---
	res.LastScannedBy = "8802"
	fn := &qaH5ResRepo{rows: []*mechops.Resource{res}}
	fs := newService(Options{Resources: fn})
	if _, err := fs.BindH5Device(context.Background(),
		Scope{UserID: 8802, Role: RoleField, Domains: []string{"dom:1"}}, "QA-CAM-9"); err != nil {
		t.Fatalf("F 读设备卡：%v（已在我可见集合里，必须可读）", err)
	}
	if fn.touchCalls != 1 {
		t.Fatalf("F 读设备卡写了 %d 次留痕，want 1", fn.touchCalls)
	}
	if len(fn.touchedBy) != 1 || fn.touchedBy[0] != "8802" {
		t.Fatalf("留痕写入的 userID = %v，want [8802]（FieldUserID 的十进制字符串）", fn.touchedBy)
	}

	// --- F 但设备不在我的可见集合里 → 409 device_unbound，且**不写留痕** ---
	res2 := &mechops.Resource{
		ID: 5002, ResourceCode: "QA-CAM-10", Name: "别人的摄像机",
		ResourceType: "camera", Subtype: "bullet", Dom: "dom:1",
		SectionCode: "S01", SiteCode: "SITE-1", LastScannedBy: "9999",
	}
	fn2 := &qaH5ResRepo{rows: []*mechops.Resource{res2}}
	fs2 := newService(Options{Resources: fn2})
	if _, err := fs2.BindH5Device(context.Background(),
		Scope{UserID: 8802, Role: RoleField, Domains: []string{"dom:1"}}, "QA-CAM-10"); err == nil {
		t.Fatal("F 打开别人的设备卡成功了 —— 行级可见范围没生效")
	}
	if fn2.touchCalls != 0 {
		t.Fatalf("被拒的扫码写了 %d 次留痕 —— 先留痕再判定会让隔离退化成\"扫谁看谁\"", fn2.touchCalls)
	}
}
