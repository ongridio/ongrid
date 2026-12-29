package tools

import (
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/biz/toolresult"
	"github.com/ongridio/ongrid/internal/pkg/toolcapture"
)

func TestServePageLeavesPrintingToViewer(t *testing.T) {
	tool := NewServePageTool(nil, &toolresult.Usecase{}, nil)
	for _, stored := range []bool{false, true} {
		info, err := tool.Info(toolcapture.WithStorageMode(t.Context(), stored))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(info.Description, "static HTML") || !strings.Contains(info.Description, "viewer handles printing") {
			t.Fatalf("missing hosted page constraints for stored=%v", stored)
		}
	}
}
