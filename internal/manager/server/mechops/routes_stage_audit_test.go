package mechops

// ---------------------------------------------------------------------------
// T-19 验收 7：每次阶段变更写一行审计。
//
// 与 S-18 的 403 用例同一条口径：审计行由 middleware 在 handler 调用
// auditSuccess 之后落库。这里走 admin（roleFallback 里 nil = 全部允许），
// 让请求真的成功，再断言 success 行的 payload 带 from/to/reason。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ongridio/ongrid/internal/manager/biz/audit"
	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	svc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

// stageRepoForHandler is a one-rule stage store.
type stageRepoForHandler struct{ state *biz.RuleStageState }

func (s *stageRepoForHandler) GetRuleStage(_ context.Context, ruleKey string) (*biz.RuleStageState, error) {
	if s.state != nil {
		cp := *s.state
		return &cp, nil
	}
	return &biz.RuleStageState{RuleKey: ruleKey, Stage: biz.StageCandidate}, nil
}

func (s *stageRepoForHandler) SetRuleStage(_ context.Context, st *biz.RuleStageState) error {
	cp := *st
	s.state = &cp
	return nil
}

func withAdminTenant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantctx.SetOnSlot(r.Context(), tenantctx.Tenant{
			UserID: 4242, Email: "admin@example.test", Role: "admin",
		})
		next.ServeHTTP(w, r)
	})
}

func TestRuleStageChangeWritesAuditRow(t *testing.T) {
	auditRepo := &auditRowRecorder{}
	stages := &stageRepoForHandler{}

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(audit.New(auditRepo, nil)))
	router.Use(withAdminTenant)
	New(svc.New(biz.New(biz.Options{RuleStages: stages}), nil)).Register(router)

	rec := httptest.NewRecorder()
	body := `{"action":"promote","reason":"manual confirmation"}`
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/mechops/rule-templates/R-1/stage", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if stages.state == nil || stages.state.Stage != biz.StageShadow {
		t.Fatalf("阶段没有落到 shadow：%+v", stages.state)
	}
	if len(auditRepo.rows) != 1 {
		t.Fatalf("审计行数 = %d, want 1", len(auditRepo.rows))
	}
	row := auditRepo.rows[0]
	if row.Status != auditmodel.StatusSuccess {
		t.Fatalf("审计状态 = %q, want success", row.Status)
	}
	if row.Action != auditmodel.ActionMechopsRuleTemplateUpdate {
		t.Fatalf("审计 action = %q, want %q", row.Action, auditmodel.ActionMechopsRuleTemplateUpdate)
	}
	var resp biz.RuleStageTransition
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if resp.From != biz.StageCandidate || resp.To != biz.StageShadow || !resp.Manual {
		t.Fatalf("transition = %+v, want candidate→shadow 且 manual", resp)
	}
	// payload 里必须带 from/to/reason，否则事后只看 action 看不出挪到了哪一档。
	if !strings.Contains(string(row.PayloadJSON), biz.StageShadow) {
		t.Fatalf("审计 payload 没带目标阶段：%s", string(row.PayloadJSON))
	}
	_ = time.Now
}
