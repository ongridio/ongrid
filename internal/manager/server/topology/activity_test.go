package topology_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	biz "github.com/ongridio/ongrid/internal/manager/biz/topology"
	"github.com/ongridio/ongrid/internal/manager/data/topology/store"
	"github.com/ongridio/ongrid/internal/manager/model/device"
	model "github.com/ongridio/ongrid/internal/manager/model/topology"
	server "github.com/ongridio/ongrid/internal/manager/server/topology"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
)

type serviceHosts map[uint64]*device.Device

func (d serviceHosts) GetMany(context.Context, []uint64) (map[uint64]*device.Device, error) {
	return d, nil
}

func TestServiceActivitySnapshot(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, store.Migrate(db))
	ctx := tenantctx.With(t.Context(), tenantctx.Tenant{Role: "viewer", UserID: 11})
	nodes := store.NewNodeRepo(db)
	uc := biz.NewUsecase(nodes, store.NewRelationRepo(db), store.NewRelationTypeRepo(db), store.NewNodeTypeRepo(db), nil)
	router := chi.NewRouter()
	server.NewHandler(uc).Register(router)
	get := func(path string, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/v1/topology/"+path, nil))
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	list := func(path string, total int) []map[string]any {
		t.Helper()
		var page struct {
			Items []map[string]any
			Total int
		}
		require.NoError(t, json.Unmarshal([]byte(get(path, 200)), &page))
		require.Equal(t, total, page.Total, path)
		return page.Items
	}
	get("nodes?service_scope=invalid", 400)
	get("relations?service_scope=invalid", 400)
	host, err := uc.CreateNode(ctx, "device", "host", "")
	require.NoError(t, err)
	manual, err := uc.CreateNode(ctx, "service", "manual", "")
	require.NoError(t, err)
	uc.WithServiceDevices(serviceHosts{1: {ID: 1, NodeID: &host.ID}})
	legacy := &model.Node{Type: "service", Name: "same", PropsJSON: `{"source":"apm","service_name":"same","service_namespace":"shop","environment":"old"}`}
	require.NoError(t, nodes.Create(ctx, legacy))
	require.Contains(t, get("nodes?service_scope=recent", 200), `"service_snapshot":"pending"`)
	list("nodes?service_scope=recent", 3)
	_, err = uc.CreateRelation(ctx, manual.ID, legacy.ID, model.RelDependsOn, "")
	require.NoError(t, err)
	seen := time.Now().UTC().Truncate(time.Millisecond)
	fresh := model.ServiceDeployment{ServiceName: "same", Environment: "live", ServiceNamespace: "shop", LastSeenAt: seen}
	older := fresh
	older.DeviceID, older.LastSeenAt = 999, seen.Add(-time.Minute)
	bound := model.ServiceDeployment{ServiceName: "other", DeviceID: 1, LastSeenAt: seen}
	require.NoError(t, uc.ReconcileServiceDeployments(ctx, []model.ServiceDeployment{fresh, older, bound}))
	require.Contains(t, get("nodes?service_scope=recent", 200), `"service_snapshot":"current"`)
	list("nodes", 5)
	list("nodes?service_scope=all&type=service", 4)
	list("nodes?service_scope=recent", 4)
	require.Contains(t, get("nodes?service_scope=recent&q=same&limit=1", 200), `"hidden_services":1`)
	require.NotContains(t, get("nodes?service_scope=recent&type=device", 200), "hidden_services")
	recent := list("nodes?service_scope=recent&type=service&q=same&limit=1", 1)
	require.Len(t, recent, 1)
	require.Equal(t, true, recent[0]["service_active"])
	require.Equal(t, seen.Format(time.RFC3339Nano), recent[0]["last_seen_at"])
	id := uint64(recent[0]["id"].(float64))
	list("relations?service_scope=recent", 1)
	list("relations", 2)
	list("nodes?service_scope=recent&type=service&limit=1&offset=2", 3)
	require.NoError(t, db.Exec("CREATE TRIGGER reject_snapshot BEFORE UPDATE OF service_active ON nodes BEGIN SELECT RAISE(ABORT, 'activity write failed'); END").Error)
	require.Error(t, uc.ReconcileServiceDeployments(ctx, nil))
	list("relations?service_scope=recent", 1)
	list("nodes?service_scope=recent", 4)
	require.NoError(t, db.Exec("DROP TRIGGER reject_snapshot").Error)
	require.NoError(t, uc.ReconcileServiceDeployments(ctx, nil))
	list("nodes?service_scope=recent", 2)
	list("relations?service_scope=recent", 0)
	list("relations", 1)
	inactive, err := uc.GetNode(ctx, id)
	require.NoError(t, err)
	require.False(t, *inactive.ServiceActive)
	require.True(t, inactive.LastSeenAt.Equal(seen))
	require.NoError(t, uc.ReconcileServiceDeployments(ctx, []model.ServiceDeployment{fresh}))
	revived := list("nodes?service_scope=recent&q=same", 1)
	require.Equal(t, float64(id), revived[0]["id"])
}
