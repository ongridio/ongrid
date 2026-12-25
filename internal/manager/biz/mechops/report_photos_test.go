package mechops

import (
	"strings"
	"testing"
)

func TestNormalizeReportPhotos(t *testing.T) {
	ok := "data:image/jpeg;base64," + strings.Repeat("A", 64)
	out, err := normalizeReportPhotos([]ReportPhoto{{DataURL: ok, CapturedAt: "2026-12-16T00:00:00+08:00"}})
	if err != nil || len(out) != 1 {
		t.Fatalf("valid photo rejected: out=%v err=%v", out, err)
	}
	if out[0]["captured_at"] != "2026-12-16T00:00:00+08:00" {
		t.Fatalf("captured_at = %v", out[0]["captured_at"])
	}
	// 非法前缀
	if _, err := normalizeReportPhotos([]ReportPhoto{{DataURL: "http://x/y.jpg"}}); err == nil {
		t.Fatal("non data-url photo should be rejected")
	}
	// 超过 3 张
	four := make([]ReportPhoto, 4)
	for i := range four {
		four[i] = ReportPhoto{DataURL: ok}
	}
	if _, err := normalizeReportPhotos(four); err == nil {
		t.Fatal("4 photos should be rejected")
	}
	// 单张过大
	huge := "data:image/jpeg;base64," + strings.Repeat("A", maxReportPhotoDataURLLen)
	if _, err := normalizeReportPhotos([]ReportPhoto{{DataURL: huge}}); err == nil {
		t.Fatal("oversize photo should be rejected")
	}
	// 非法 captured_at 降级为空而不是拒绝照片
	out, err = normalizeReportPhotos([]ReportPhoto{{DataURL: ok, CapturedAt: "bogus"}})
	if err != nil || len(out) != 1 {
		t.Fatalf("bad captured_at should not reject photo: %v %v", out, err)
	}
	if _, has := out[0]["captured_at"]; has {
		t.Fatal("invalid captured_at should be dropped")
	}
}
