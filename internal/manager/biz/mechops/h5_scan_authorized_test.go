package mechops

// ---------------------------------------------------------------------------
// DT-C2-02 复测裁定：H5 冷启动「本中心/路段扫码即授权」
//
// 本中心（Domains 内）扫到无工单、无扫码历史的设备 → 允许并写入 last_scanned_by；
// 跨中心（不在 Domains）→ 仍 409 device_unbound 且不写留痕；Domains 为空的旧
// 严格 Scope（FieldScopeFor 构造）保持原严格判定。报修/预检与设备卡同一入口。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestBindH5DeviceScanAuthorizesOwnCentreColdStart(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	cam := res.add(&mechops.Resource{
		ResourceCode: "CAM-COLD", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	svc := New(Options{Resources: res})
	// 生产形态：Scope 同时带 Domains 与 per-中心 MechopsRoles。
	sc := Scope{
		UserID: 42, Role: RoleField, Domains: []string{"dom-a"},
		MechopsRoles: map[string]string{"dom-a": RoleField},
	}

	if _, err := svc.BindH5Device(ctx, sc, "CAM-COLD"); err != nil {
		t.Fatalf("本中心首次扫码被拒：%v（应扫到即授权）", err)
	}
	got := res.byID[cam.ID]
	if got.LastScannedBy != "42" {
		t.Fatalf("last_scanned_by = %q, want \"42\"", got.LastScannedBy)
	}
	if got.LastScannedAt == nil || got.LastScannedAt.IsZero() {
		t.Fatal("授权通过后 last_scanned_at 未写入")
	}

	// 授权通过后写入的留痕使后续「我扫过的设备」可见；再次扫码仍成功。
	if _, err := svc.BindH5Device(ctx, sc, "CAM-COLD"); err != nil {
		t.Fatalf("二次扫码失败：%v", err)
	}
}

func TestBindH5DeviceRejectsForeignCentreAndEmptyDomainScope(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	foreign := res.add(&mechops.Resource{
		ResourceCode: "CAM-FOREIGN", ResourceType: "camera", Dom: "dom-b",
	}, mechops.LifecycleInService)
	own := res.add(&mechops.Resource{
		ResourceCode: "CAM-OWN", ResourceType: "camera", Dom: "dom-a",
	}, mechops.LifecycleInService)
	svc := New(Options{Resources: res})
	sc := Scope{UserID: 42, Role: RoleField, Domains: []string{"dom-a"}}

	_, err := svc.BindH5Device(ctx, sc, "CAM-FOREIGN")
	if !errors.Is(err, errs.ErrConflict) || !strings.Contains(err.Error(), "device_unbound") {
		t.Fatalf("跨中心扫码返回 %v, want 409 device_unbound", err)
	}
	if foreign.LastScannedBy != "" || foreign.LastScannedAt != nil {
		t.Fatalf("跨中心被拒扫码写了留痕：by=%q at=%v", foreign.LastScannedBy, foreign.LastScannedAt)
	}

	// Domains 为空的旧严格 Scope（FieldScopeFor 构造）：本中心也不自动授权，
	// 保证既有严格隔离语义不破。
	strict := FieldScopeFor(&H5Identity{UserID: 42})
	_, err = svc.BindH5Device(ctx, strict, "CAM-OWN")
	if !errors.Is(err, errs.ErrConflict) || !strings.Contains(err.Error(), "device_unbound") {
		t.Fatalf("Domains 为空的严格 Scope 返回 %v, want 409 device_unbound", err)
	}
	if own.LastScannedBy != "" || own.LastScannedAt != nil {
		t.Fatalf("严格拒绝的扫码写了留痕：by=%q at=%v", own.LastScannedBy, own.LastScannedAt)
	}
}

func TestFieldReportScanAuthorizesOwnCentreAndRejectsForeign(t *testing.T) {
	ctx := context.Background()
	res := newFakeResourceRepo()
	own := res.add(&mechops.Resource{
		ResourceCode: "CAM-IN", Name: "本中心摄像机", ResourceType: "camera",
		Dom: "dom-a", SectionCode: "SEC-A", SiteCode: "SITE-A",
	}, mechops.LifecycleInService)
	foreign := res.add(&mechops.Resource{
		ResourceCode: "CAM-OUT", Name: "外中心摄像机", ResourceType: "camera",
		Dom: "dom-b", SectionCode: "SEC-B", SiteCode: "SITE-B",
	}, mechops.LifecycleInService)
	orders := newFakeOrderRepo()
	svc := New(Options{Resources: res, Orders: orders, FA: newFakeFaRepo()})
	sc := Scope{
		UserID: 42, Role: RoleField, Domains: []string{"dom-a"},
		MechopsRoles: map[string]string{"dom-a": RoleField},
	}

	// 本中心冷启动预检与报修均放行。
	pv, err := svc.PreviewFieldReport(ctx, sc, "CAM-IN")
	if err != nil {
		t.Fatalf("本中心报修预检被拒：%v", err)
	}
	if pv.DeviceName != "本中心摄像机" {
		t.Fatalf("preview device_name = %q, want 本中心摄像机", pv.DeviceName)
	}
	out, err := svc.ReportFaultFromField(ctx, sc, FieldReportInput{ResourceCode: "CAM-IN", FaultType: "camera"})
	if err != nil {
		t.Fatalf("本中心现场报修被拒：%v", err)
	}
	if out.Order == nil || out.Order.PrimaryResourceID != own.ID {
		t.Fatalf("报修工单 = %+v, want primary resource %d", out.Order, own.ID)
	}

	// 跨中心预检与报修仍 409 device_unbound。
	if _, err := svc.PreviewFieldReport(ctx, sc, "CAM-OUT"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("跨中心预检返回 %v, want conflict", err)
	}
	if _, err := svc.ReportFaultFromField(ctx, sc, FieldReportInput{ResourceCode: "CAM-OUT", FaultType: "camera"}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("跨中心报修返回 %v, want conflict", err)
	}
	if foreign.LastScannedBy != "" {
		t.Fatalf("跨中心资源被写留痕：%q", foreign.LastScannedBy)
	}

	// Domains 为空的旧严格 Scope 保持原判定（本中心不可报/不可预检）。
	strict := FieldScopeFor(&H5Identity{UserID: 42})
	if _, err := svc.PreviewFieldReport(ctx, strict, "CAM-IN"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("严格 Scope 预检返回 %v, want conflict", err)
	}
	if _, err := svc.ReportFaultFromField(ctx, strict, FieldReportInput{ResourceCode: "CAM-IN", FaultType: "camera"}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("严格 Scope 报修返回 %v, want conflict", err)
	}
}
