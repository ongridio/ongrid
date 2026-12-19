package mechops

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

type scanResourceFake struct {
	ResourceRepo
	byCode map[string]*mechops.Resource
}

func (f *scanResourceFake) GetResourceByCode(_ context.Context, code string) (*mechops.Resource, error) {
	if r, ok := f.byCode[code]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("%w: resource", errs.ErrNotFound)
}

type scanStatusFake struct{ StatusRepo }

func (f *scanStatusFake) GetCurrent(_ context.Context, _ uint64) (*mechops.StatusCurrent, error) {
	return nil, fmt.Errorf("%w: status", errs.ErrNotFound)
}

// T-28：扫码未命中必须是 404，不能落到一台"看起来相近"的设备上。
func TestGetResourceByCode(t *testing.T) {
	res := &mechops.Resource{
		ID: 7, ResourceCode: "G3-CAM-0007", Name: "K12 摄像机", Dom: "dom-a",
		ResourceType: "camera", Status: mechops.StatusOnline,
	}
	s := New(Options{
		Config:    Config{Enabled: true},
		Resources: &scanResourceFake{byCode: map[string]*mechops.Resource{"G3-CAM-0007": res}},
		Status:    &scanStatusFake{},
	})

	sc := Scope{IsSuperuser: true}
	got, err := s.GetResourceByCode(context.Background(), sc, " G3-CAM-0007 ")
	if err != nil {
		t.Fatalf("GetResourceByCode: %v", err)
	}
	if got.Resource.ID != 7 {
		t.Fatalf("resource = %+v", got.Resource)
	}
	// 状态取不到时返回资源本身而不是报错：扫码首先要能打开设备卡。
	if got.Status != nil {
		t.Fatalf("status = %+v, want nil", got.Status)
	}

	if _, err := s.GetResourceByCode(context.Background(), sc, "  "); !errors.Is(err, errs.ErrInvalid) {
		t.Fatalf("empty code err = %v, want invalid", err)
	}
	if _, err := s.GetResourceByCode(context.Background(), sc, "NOT-EXIST"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unknown code err = %v, want not found (404)", err)
	}

	// 跨域扫码：资源不属于调用者的 dom，按 403 处理，不能回退成"随便看"。
	narrow := Scope{Domains: []string{"dom-b"}}
	if _, err := s.GetResourceByCode(context.Background(), narrow, "G3-CAM-0007"); err == nil {
		t.Fatal("cross-domain scan must be rejected")
	}
}
