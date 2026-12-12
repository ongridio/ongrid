package mechops

// T-23 独立验证（QA 自建，server 侧）：GET /v1/mechops/symptoms 的边界。
//
// 只钉三条"错了会静默害人"的 HTTP 面行为，与既有 routes_symptom_list_test.go
// 互补（那边是回归基线，这里是边界与形状）：
//
//	① page_size=101 → 400 mechops.invalid_argument（**不是**静默截断成 100）
//	② 空结果 → 200 + items:[] + total:0（**不是** 404、不是 null）
//	③ status 查询参数是闭集 open|resolved（ack/silenced 不是查询参数取值 → 400）
//
// 复用同包的 withSymptomRole / auditRowRecorder / listSymptomRepo / errorBody。

import (
	"encoding/json"
	"net/http"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// TestVerifySymptomListPageSizeBoundary 覆盖 ①：上限是**硬拒绝**，不是夹紧。
func TestVerifySymptomListPageSizeBoundary(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)

	// 101（上限 +1）必须 400，且不得落到底层查询。
	rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12&page_size=101")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("page_size=101 → %d, want 400（body=%s）。静默截断成 100 是错的",
			rec.Code, rec.Body.String())
	}
	var body errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Code != "mechops.invalid_argument" {
		t.Fatalf("page_size=101 code = %q, want mechops.invalid_argument", body.Code)
	}
	if repo.calls != 0 {
		t.Fatalf("page_size=101 仍查了库（%d 次）：400 必须早于任何查询", repo.calls)
	}

	// 上限值 100 本身必须合法（否则就成了"上限 99"）。
	rec = getJSON(t, router, "/v1/mechops/symptoms?fa_id=12&page_size=100")
	if rec.Code != http.StatusOK {
		t.Fatalf("page_size=100 → %d, want 200（上限值是合法请求）", rec.Code)
	}
	if repo.lastQ.Page.PageSize != 100 {
		t.Fatalf("page_size=100 透传成 %d, want 100", repo.lastQ.Page.PageSize)
	}
}

// TestVerifySymptomListEmptyShape 覆盖 ②：空列表是 200 + []，不是 404/null。
func TestVerifySymptomListEmptyShape(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)

	rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=999")
	if rec.Code != http.StatusOK {
		t.Fatalf("空结果 → %d, want 200（body=%s）。没有症状是正常状态，不是 404",
			rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v（body=%s）", err, rec.Body.String())
	}
	if string(raw["items"]) != "[]" {
		t.Fatalf("items = %s, want []（不是 null）", string(raw["items"]))
	}
	if _, ok := raw["total"]; !ok {
		t.Fatal("响应必须带 total 字段（列表信封 {items,total}）")
	}
	var totalNum float64
	if err := json.Unmarshal(raw["total"], &totalNum); err != nil || totalNum != 0 {
		t.Fatalf("total = %s, want 0", string(raw["total"]))
	}
}

// TestVerifySymptomListStatusClosedSet 覆盖 ③：查询参数的 status 只认 open|resolved，
// ack / silenced 是**列值**不是**参数值**，传进来必须 400。
func TestVerifySymptomListStatusClosedSet(t *testing.T) {
	repo := &listSymptomRepo{rows: []biz.SymptomListRow{}, total: 0}
	router := newSymptomListServer(t, "admin", repo)

	for _, bad := range []string{"ack", "acknowledged", "silenced", "bogus"} {
		rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12&status="+bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status=%s → %d, want 400（ack/silenced 是列值不是查询参数）", bad, rec.Code)
		}
	}
	if repo.calls != 0 {
		t.Fatalf("非法 status 仍查了库（%d 次）：400 必须早于任何查询", repo.calls)
	}

	// 合法值：open / resolved 都要 200，且原样透传。
	for _, good := range []string{biz.SymptomStatusOpen, biz.SymptomStatusResolved} {
		rec := getJSON(t, router, "/v1/mechops/symptoms?fa_id=12&status="+good)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%s → %d, want 200", good, rec.Code)
		}
		if repo.lastQ.Status != good {
			t.Fatalf("status=%s 透传成 %q", good, repo.lastQ.Status)
		}
	}
}
