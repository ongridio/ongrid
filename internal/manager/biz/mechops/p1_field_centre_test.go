package mechops

// ---------------------------------------------------------------------------
// T-51 P1-4：F 的扫码 ∩ 中心（用例层）
//
// 三条验收（设计 §8.2）：
//
//	① F 在**非授权中心**扫过的设备不可见（last_scanned_by 是跨中心的列）
//	② `out_of_center` 优先于 `out_of_scan_scope`（deny_code 要能分辨
//	   "他在自己中心扫了别人的设备" 与 "他跑到别的中心去了"）
//	③ 混合角色的两条谓词一起乘上去（A 中心 S + B 中心 F）
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// p1FieldRepo 是 FieldVisibilityRepo 的最小替身：**按 Doms 判可见**（与
// store.FieldVisibleResourceID 的 SQL 同语义），否则"F 在别的中心扫过"这条
// 用例在 fake 上永远假绿。
type p1FieldRepo struct {
	ResourceRepo
	StatusRepo
	byID map[uint64]*mechops.Resource
}

func (f *p1FieldRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	if r, ok := f.byID[id]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

func (f *p1FieldRepo) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

func (f *p1FieldRepo) FieldVisibleResourceID(_ context.Context, resourceID uint64, userID string, doms []string) (bool, error) {
	r, ok := f.byID[resourceID]
	if !ok || userID == "" {
		return false, nil
	}
	if doms != nil {
		hit := false
		for _, d := range doms {
			if d != "" && d == r.Dom {
				hit = true
				break
			}
		}
		if !hit {
			return false, nil
		}
	}
	// 本替身只演"我扫过的"那一半（工单那一半由 store 用例覆盖）。
	return r.LastScannedBy == userID, nil
}

func p1FieldService(rows ...*mechops.Resource) *Service {
	repo := &p1FieldRepo{byID: map[uint64]*mechops.Resource{}}
	for _, r := range rows {
		repo.byID[r.ID] = r
	}
	return New(Options{Config: Config{Enabled: true}, Resources: repo, Status: repo})
}

// ① ②：F 在非授权中心扫过的设备 —— 详情必须 403 out_of_center（不是
// out_of_scan_scope，也不是 200）。
func TestP1FieldScannedDeviceInForeignCentreIsOutOfCenter(t *testing.T) {
	ctx := context.Background()
	// 设备在 dom-c；调用者在 A 中心是 F（MechopsRoles 明写，没有单值回落）。
	resC := &mechops.Resource{ID: 31, ResourceCode: "CAM-C", Dom: "dom-c", LastScannedBy: "42"}
	svc := p1FieldService(resC)

	sc := Scope{
		UserID: 42, Domains: []string{"dom-a", "dom-c"},
		MechopsRoles: map[string]string{"dom-a": RoleField, "dom-c": RoleField},
	}
	// 让他只授权 A 中心（dom-c 不在授权范围）。
	sc.Domains = []string{"dom-a"}

	_, err := svc.GetResource(ctx, sc, 31)
	if err == nil {
		t.Fatal("跨中心设备详情必须被拒（他在 C 中心扫过它，但 C 不在授权范围）")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center（不是 out_of_scan_scope："+
			"「他去过别的中心」与「他在自己的中心扫了别人的设备」处置不同）", code)
	}
}

// ② 反面：同中心、但既不在我名下也没扫过 → out_of_scan_scope（不能被
// 中心级那一条抢走，否则 deny_code 的数会全落到 out_of_center）。
func TestP1FieldUnscannedSameCentreIsOutOfScanScope(t *testing.T) {
	ctx := context.Background()
	resA := &mechops.Resource{ID: 32, ResourceCode: "CAM-A", Dom: "dom-a", LastScannedBy: "99"}
	svc := p1FieldService(resA)

	sc := Scope{
		UserID: 42, Domains: []string{"dom-a"},
		MechopsRoles: map[string]string{"dom-a": RoleField},
	}
	_, err := svc.GetResource(ctx, sc, 32)
	if err == nil {
		t.Fatal("同中心但没扫过/不在名下的设备必须被拒")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfScanScope {
		t.Fatalf("deny_code = %q, want out_of_scan_scope", code)
	}
}

// ② 混合角色：A 中心是 S（不受行级约束）、B 中心是 F。
//
//	· A 中心的设备（哪怕不是我扫的）→ 可见（S 无行级）
//	· B 中心的设备：我扫过的可见，别人的 → out_of_scan_scope
//	· C 中心的设备（不在授权范围，即使我扫过）→ out_of_center
func TestP1MixedRoleMergesBothPredicates(t *testing.T) {
	ctx := context.Background()
	aOther := &mechops.Resource{ID: 41, ResourceCode: "CAM-A-1", Dom: "dom-a", LastScannedBy: "99"}
	bMine := &mechops.Resource{ID: 42, ResourceCode: "CAM-B-1", Dom: "dom-b", LastScannedBy: "42"}
	bOther := &mechops.Resource{ID: 43, ResourceCode: "CAM-B-2", Dom: "dom-b", LastScannedBy: "99"}
	cScanned := &mechops.Resource{ID: 44, ResourceCode: "CAM-C-1", Dom: "dom-c", LastScannedBy: "42"}
	svc := p1FieldService(aOther, bMine, bOther, cScanned)

	sc := Scope{
		UserID: 42, Domains: []string{"dom-a", "dom-b"},
		MechopsRoles: map[string]string{"dom-a": RoleSection, "dom-b": RoleField},
	}

	if _, err := svc.GetResource(ctx, sc, 41); err != nil {
		t.Fatalf("A 中心（我是 S）的设备应可见（无行级约束）: %v", err)
	}
	if _, err := svc.GetResource(ctx, sc, 42); err != nil {
		t.Fatalf("B 中心我扫过的设备应可见: %v", err)
	}
	_, err := svc.GetResource(ctx, sc, 43)
	if err == nil {
		t.Fatal("B 中心别人扫的设备必须被拒（我在 B 是 F）")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfScanScope {
		t.Fatalf("deny_code = %q, want out_of_scan_scope", code)
	}
	_, err = svc.GetResource(ctx, sc, 44)
	if err == nil {
		t.Fatal("C 中心的设备必须被拒（不在授权范围，即使我扫过）")
	}
	if code := p1DenyCode(t, err); code != DenyOutOfCenter {
		t.Fatalf("deny_code = %q, want out_of_center", code)
	}
}

// ① 超管 + F：AllDomains 时中心维度不下推（行为与 P1 之前一致），
// 否则 newH5FieldServer(..., true, nil) 那族用例会立刻红（设计 §十 9.3）。
func TestP1SuperuserFieldIgnoresCentreDimension(t *testing.T) {
	ctx := context.Background()
	resC := &mechops.Resource{ID: 51, ResourceCode: "CAM-C", Dom: "dom-c", LastScannedBy: "42"}
	svc := p1FieldService(resC)
	sc := Scope{UserID: 42, IsSuperuser: true, Role: RoleField}
	if _, err := svc.GetResource(ctx, sc, 51); err != nil {
		t.Fatalf("超管 + F 的回落路径不该被中心维度限制: %v", err)
	}
}

// ② 中心级守卫是唯一的兜底：即使某个调用点忘了先调 requireDomain，
// requireResourceVisible 也必须先判中心。
func TestP1RequireResourceVisibleChecksCentreFirst(t *testing.T) {
	ctx := context.Background()
	resC := &mechops.Resource{ID: 61, ResourceCode: "CAM-C", Dom: "dom-c", LastScannedBy: "42"}
	svc := p1FieldService(resC)
	sc := Scope{UserID: 42, Domains: []string{"dom-a"}, MechopsRoles: map[string]string{"dom-a": RoleField}}
	err := svc.requireResourceVisible(ctx, sc, resC, ActionResourceDetailRead)
	if err == nil {
		t.Fatal("requireResourceVisible 必须自己判中心（不能只靠调用点）")
	}
	var de *DenyError
	if !errors.As(err, &de) || de.Code != DenyOutOfCenter {
		t.Fatalf("err = %v, want *DenyError{out_of_center}", err)
	}
}
