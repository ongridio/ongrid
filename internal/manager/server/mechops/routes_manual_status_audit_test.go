package mechops

// D-01 的 handler 层回归：`PATCH /status/manual` 失败时也必须留痕。
//
// 47 上的现场事实：5 次 500 在 `audit_logs` 里**一行都没有**（A 组 SQL 取证），
// 于是"运维什么时候试图手工置过状态、为什么没成"无从追溯。手工置状态是维护
// 窗口里直接改写设备状态的动作，失败也必须留一条 —— 与同文件相邻 handler 的
// auditSuccess/auditFailure 对称（成功那条本来就有）。
//
// 这条用例只钉"失败路径写了什么"，不重复 biz/store 层已经覆盖的成功路径。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// manualStatusFailRepo 让"写快照"这一步必然失败（等价于 47 上那条 1292）。
type manualStatusFailRepo struct {
	biz.StatusRepo
}

func (manualStatusFailRepo) GetCurrent(_ context.Context, resourceID uint64) (*mechops.StatusCurrent, error) {
	return nil, errs.ErrNotFound // 没有快照行 —— 这正是 47 上 100% 复现的前提
}

func (manualStatusFailRepo) ApplyManualStatus(_ context.Context, _ *mechops.StatusCurrent,
	_ int64, _ *mechops.StatusHistory) (bool, error) {
	return false, errors.New("Error 1292 (22007): Incorrect datetime value: '0000-00-00' for column 'observed_at'")
}

// manualStatusResourceRepo 只回答 GetResource（域校验要用）。
type manualStatusResourceRepo struct {
	biz.ResourceRepo
}

func (manualStatusResourceRepo) GetResource(_ context.Context, id uint64) (*mechops.Resource, error) {
	return &mechops.Resource{ID: id, ResourceCode: "D01-CAM-11", Dom: "dom-a"}, nil
}

// withSuperTenant 把一个超管身份塞进租户槽（Scope 从这里取 UserID/Role）。
func withSuperTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
			UserID: 1, Email: "ops@example.test", Role: "admin", IsSuperuser: true,
		})
		next.ServeHTTP(w, r)
	})
}

func TestManualStatusFailureWritesFailureAuditRow(t *testing.T) {
	rows := &auditRowRecorder{}
	handler := New(svc.New(biz.New(biz.Options{
		Status:    manualStatusFailRepo{},
		Resources: manualStatusResourceRepo{},
	}), nil))

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(rows, nil)))
	router.Use(withSuperTenant)
	router.Patch("/v1/mechops/status/manual", handler.manualStatus)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/v1/mechops/status/manual",
		strings.NewReader(`{"resource_id":11,"status":"online","reason":"维护窗口内校正"}`))
	router.ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("写快照失败却返回 200（body=%s）", rec.Body.String())
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v（raw=%s）", err, rec.Body.String())
	}
	if body.Code == "" {
		t.Fatalf("错误信封缺 code：%s", rec.Body.String())
	}

	// 失败也要留痕：一行 status=failure 的 mechops_status_manual 审计，带上
	// 试图写入的状态与原因（不然只知道"失败了"，不知道为什么）。
	var found *auditmodel.Log
	for i := range rows.rows {
		row := rows.rows[i]
		if row.Action == auditmodel.ActionMechopsStatusManual && row.Status == auditmodel.StatusFailure {
			found = &row
			break
		}
	}
	if found == nil {
		t.Fatalf("PATCH /status/manual 失败没有写 failure 审计（共 %d 行）—— 47 上 5 次 500 在 audit_logs 里一行都没有", len(rows.rows))
	}
	if found.ResourceID != "11" {
		t.Fatalf("审计 resource_id = %q, want \"11\"（手工置状态的对象是设备 id）", found.ResourceID)
	}
	if found.ResourceType != auditmodel.ResourceMechops {
		t.Fatalf("审计 resource_type = %q, want %q", found.ResourceType, auditmodel.ResourceMechops)
	}
	if found.ErrorMessage == "" {
		t.Fatal("失败审计没有 error_message：排障时看不出失败原因")
	}
	if !strings.Contains(found.PayloadJSON, "maintenance") && !strings.Contains(found.PayloadJSON, "维护窗口内校正") {
		t.Fatalf("失败审计的 payload 里没有 reason（试图写入什么看不出）：%s", found.PayloadJSON)
	}
	if !strings.Contains(found.PayloadJSON, `"status":"online"`) {
		t.Fatalf("失败审计的 payload 里没有 status：%s", found.PayloadJSON)
	}
}
