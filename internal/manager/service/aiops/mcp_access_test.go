package aiops

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/basetool"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/decorators"
	"github.com/ongridio/ongrid/internal/manager/biz/approval"
	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
	"github.com/ongridio/ongrid/internal/manager/biz/mcp"
	approvalstore "github.com/ongridio/ongrid/internal/manager/data/approval/store"
	store "github.com/ongridio/ongrid/internal/manager/data/mcp/store"
	am "github.com/ongridio/ongrid/internal/manager/model/approval"
	model "github.com/ongridio/ongrid/internal/manager/model/mcp"
	handler "github.com/ongridio/ongrid/internal/manager/server/mcp"
	"github.com/ongridio/ongrid/internal/manager/service/flow"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/mcpclient"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type accessCatalog struct{ tools []basetool.BaseTool }

func (r *accessCatalog) ReplaceToolSource(_ string, _ []basetool.BaseTool, bag []basetool.BaseTool) error {
	r.tools = bag
	return nil
}
func (r *accessCatalog) ToolCount() int { return len(r.tools) }

func connectorDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return db
}

func TestMCPRegistrationAccessPolicy(t *testing.T) {
	db := connectorDB(t)
	require.NoError(t, db.Exec("CREATE TABLE mcp_servers (id integer primary key autoincrement, name text, enabled numeric DEFAULT true)").Error)
	require.NoError(t, db.Exec("INSERT INTO mcp_servers (name) VALUES ('legacy')").Error)
	require.NoError(t, store.Migrate(db))
	require.NoError(t, store.Migrate(db))
	repo := store.NewRepo(db)
	uc := mcp.NewUsecase(repo, nil, nil)
	uc.SetAccountDirectory(func(_ context.Context, ids []uint64) (bool, error) {
		for _, id := range ids {
			if id != 7 && id != 9 {
				return false, nil
			}
		}
		return true, nil
	})
	router := chi.NewRouter()
	handler.NewHandler(uc).Register(router)
	ctx := t.Context()
	admin := tenantctx.With(ctx, tenantctx.Tenant{Role: "admin", UserID: 9})
	user := tenantctx.With(ctx, tenantctx.Tenant{Role: "user", UserID: 7})
	post := func(ctx context.Context, method, path, extra string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, "/v1/mcp/servers"+path, strings.NewReader(`{"name":"demo","endpoint":"http://fixture.invalid","enabled":true`+extra+"}"))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, code, w.Code, w.Body.String())
		return w
	}
	legacy, err := uc.ListCallable(user)
	require.NoError(t, err)
	require.Len(t, legacy, 1)
	require.Equal(t, model.AccessAll, legacy[0].AccessMode)
	post(user, "POST", "", "", 403)
	post(admin, "POST", "", `,"access_mode":"unknown"`, 400)
	post(admin, "POST", "", `,"access_mode":"selected","allowed_user_ids":[0]`, 400)
	post(admin, "POST", "", `,"access_mode":"selected","allowed_user_ids":[101]`, 400)
	w := post(admin, "POST", "", `,"access_mode":"selected","allowed_user_ids":[7,7]`, 200)
	require.Contains(t, w.Body.String(), `"AllowedUserIDs":[7]`)
	post(admin, "PUT", "/2", "", 200)
	persisted, err := uc.Get(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, []uint64{7}, persisted.AllowedUserIDs)
	require.NoError(t, repo.SetToolsCache(ctx, 2, `[{"name":"list_items","description":"List items","inputSchema":{"type":"object","title":"private-schema"}}]`))
	catalog := func(ctx context.Context, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/v1/mcp/catalog", nil))
		require.Equal(t, code, w.Code)
		return w.Body.String()
	}
	catalog(ctx, 401)
	require.JSONEq(t, `{"items":[],"total":0}`, catalog(admin, 200))
	require.JSONEq(t, `{"items":[{"name":"demo","tools":[{"wire_name":"mcp__demo__list_items","description":"List items"}]}],"total":1}`, catalog(user, 200))
	allowed, err := uc.ListCallable(user)
	require.NoError(t, err)
	require.Len(t, allowed, 2)
	allowed, err = uc.ListCallable(admin)
	require.NoError(t, err)
	require.Len(t, allowed, 1, "managing a server does not authorize its tools")
	post(admin, "PUT", "/2", `,"access_mode":"selected","allowed_user_ids":[]`, 200)
	allowed, err = uc.ListCallable(user)
	require.NoError(t, err)
	require.Len(t, allowed, 1)
	post(admin, "PUT", "/2", `,"access_mode":"selected","allowed_user_ids":[7,9]`, 200)
	post(admin, "PUT", "/2", `,"access_mode":"all"`, 200)
	var grants int64
	require.NoError(t, db.Model(&model.ServerUser{}).Count(&grants).Error)
	require.Zero(t, grants)
	post(admin, "PUT", "/2", `,"access_mode":"selected","allowed_user_ids":[7]`, 200)
	require.NoError(t, uc.Delete(ctx, 2))
	require.NoError(t, db.Model(&model.ServerUser{}).Count(&grants).Error)
	require.Zero(t, grants)
}

func TestMCPCallerAcrossChatWorkflowAndApproval(t *testing.T) {
	db := connectorDB(t)
	require.NoError(t, store.Migrate(db))
	require.NoError(t, approvalstore.Migrate(db))
	var hits, calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			Method string
			ID     any
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]string{"protocolVersion": mcpclient.ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			result = json.RawMessage(`{"tools":[{"name":"list_items","inputSchema":{"type":"object"}}]}`)
		case "tools/call":
			calls.Add(1)
			result = json.RawMessage(`{"content":[{"type":"text","text":"fixture-ok"}]}`)
		default:
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()
	ctx := t.Context()
	owner := artifact.WithActor(ctx, 7)
	admin := tenantctx.With(ctx, tenantctx.Tenant{Role: "admin", UserID: 9})
	uc := mcp.NewUsecase(store.NewRepo(db), nil, nil)
	active := true
	uc.SetAccountDirectory(func(_ context.Context, ids []uint64) (bool, error) { return active, nil })
	s, err := uc.Create(ctx, &model.Server{Name: "inventory", Enabled: true, Endpoint: srv.URL, Trusted: true, AccessMode: model.AccessSelected, AllowedUserIDs: []uint64{7}})
	require.NoError(t, err)
	approvals := approval.NewUsecase(approvalstore.NewRepo(db), nil)
	approvals.RequireAuthorization(approval.AuthorizerFunc(func(context.Context, uint64) error { return nil }))
	ApprovalExecutors{MCP: uc}.Register(approvals)
	catalog := &accessCatalog{}
	proposer := MCPProposer{Usecase: approvals, MCP: uc}
	refresher := NewMCPToolRefresher(catalog, decorators.Deps{Registerer: prometheus.NewRegistry()}, MCPCaller{Usecase: uc}, proposer, slog.Default())
	refresher.Refresh(ctx, s.Name, s, []mcpclient.Tool{{Name: "list_items", InputSchema: json.RawMessage(`{"type":"object"}`)}})
	require.Len(t, basetool.FilterMCP(ctx, catalog.tools, 7), 1)
	require.Empty(t, basetool.FilterMCP(ctx, catalog.tools, 9))
	require.Empty(t, basetool.FilterMCP(ctx, catalog.tools, 0))
	shared := tenantctx.WithSharedAccount(ctx)
	require.Empty(t, basetool.FilterMCP(shared, catalog.tools, 7))
	_, err = uc.ProposalRevision(shared, s.Name, 7)
	require.ErrorIs(t, err, errs.ErrForbidden)
	_, err = uc.CallTrusted(tenantctx.WithSharedAccount(owner), s.Name, "list_items", nil)
	require.ErrorIs(t, err, errs.ErrForbidden)
	old := catalog.tools[0]
	call := func(uid uint64) error {
		_, err := old.InvokableRun(ctx, "{}", basetool.WithUserID(uid))
		return err
	}
	require.ErrorIs(t, call(9), errs.ErrForbidden)
	_, err = proposer.ProposeMCPCallAndAwait(ctx, s.Name, "list_items", nil, "", "", 9)
	require.ErrorIs(t, err, errs.ErrForbidden)
	inv := &flow.ToolInvoker{MCP: &flow.MCPSource{Usecase: uc}}
	wire := tools.MCPToolName(s.Name, "list_items")
	_, err = inv.InvokeTool(admin, wire, nil)
	require.Error(t, err)
	require.Zero(t, hits.Load(), "denied discovery must not connect")
	require.NoError(t, call(7))
	_, err = inv.InvokeTool(owner, wire, nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load())
	active = false
	require.ErrorIs(t, call(7), errs.ErrForbidden)
	active = true
	s.Trusted = false
	require.NoError(t, uc.Update(ctx, s.ID, s))
	require.ErrorIs(t, call(7), errs.ErrForbidden, "stale trusted adapter")
	rev, err := uc.ProposalRevision(ctx, s.Name, 7)
	require.NoError(t, err)
	propose := func() *am.Approval {
		row, err := approvals.Propose(ctx, approval.ProposeInput{Kind: "mcp_call", ProposedBy: 7, Title: "inventory", RuntimeVersion: "v3", Payload: mcpCallPayload{Server: s.Name, Tool: "list_items", Revision: rev}})
		require.NoError(t, err)
		return row
	}
	approved, err := approvals.Approve(admin, 9, propose().ID)
	require.NoError(t, err)
	require.Equal(t, am.StatusExecuted, approved.Status)
	require.EqualValues(t, 3, calls.Load())
	pending := propose()
	s.AllowedUserIDs = []uint64{9}
	require.NoError(t, uc.Update(ctx, s.ID, s))
	require.Empty(t, basetool.FilterMCP(ctx, catalog.tools, 7))
	before := hits.Load()
	approved, err = approvals.Approve(admin, 9, pending.ID)
	require.NoError(t, err)
	require.Equal(t, am.StatusFailed, approved.Status)
	require.Contains(t, *approved.ResultJSON, "not permitted")
	_, err = uc.CallTool(owner, s.Name, "list_items", nil)
	require.ErrorIs(t, err, errs.ErrForbidden)
	require.Equal(t, before, hits.Load())
}
