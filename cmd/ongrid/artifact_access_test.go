package main

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools"
	"github.com/ongridio/ongrid/internal/manager/biz/aiops/tools/basetool"
	"github.com/ongridio/ongrid/internal/manager/biz/artifact"
	pc "github.com/ongridio/ongrid/internal/manager/biz/packetcapture"
	report "github.com/ongridio/ongrid/internal/manager/biz/report"
	flowstore "github.com/ongridio/ongrid/internal/manager/data/flow/store"
	pcstore "github.com/ongridio/ongrid/internal/manager/data/packetcapture/store"
	pages "github.com/ongridio/ongrid/internal/manager/data/pages"
	reportstore "github.com/ongridio/ongrid/internal/manager/data/report/store"
	fm "github.com/ongridio/ongrid/internal/manager/model/flow"
	pm "github.com/ongridio/ongrid/internal/manager/model/packetcapture"
	rm "github.com/ongridio/ongrid/internal/manager/model/report"
	"github.com/ongridio/ongrid/internal/manager/server/middleware"
	pch "github.com/ongridio/ongrid/internal/manager/server/packetcapture"
	ph "github.com/ongridio/ongrid/internal/manager/server/pages"
	rh "github.com/ongridio/ongrid/internal/manager/server/report"
	"github.com/ongridio/ongrid/internal/pkg/auth"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestArtifactOwnership(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	require.NoError(t, db.AutoMigrate(&rm.Report{}, &rm.Task{}, &rm.ReportSchedule{}, &pm.Session{}, &pm.Capture{}, &fm.FlowRun{}, &fm.FlowRunNode{}))
	ctx := t.Context()
	owner := artifact.WithActor(ctx, 11)
	other := artifact.WithActor(ctx, 22)
	store := pages.FileStore{Dir: t.TempDir()}
	pageID, path, err := store.SavePage(owner, "alice", "<p>alice</p>")
	require.NoError(t, err)
	_, legacy, err := store.SavePage(context.Background(), "legacy", "<p>legacy</p>")
	require.NoError(t, err)
	require.NoError(t, db.Create(&rm.Report{ID: "a", Title: "alice", CreatedBy: 11, Status: "ready", ContentJSON: "{}"}).Error)
	require.NoError(t, db.Create(&rm.Report{ID: "b", Title: "bob", CreatedBy: 22, Status: "ready"}).Error)
	require.NoError(t, db.Create(&rm.Task{ID: "job", Title: "alice", CreatedBy: 11}).Error)
	require.NoError(t, db.Create(&rm.ReportSchedule{ID: 1, Name: "alice", CreatedBy: 11}).Error)
	require.NoError(t, db.Create(&pm.Session{ID: 1, PublicID: "session-a", CreatedBy: 11, Title: "alice", AnalysisJSON: "{}"}).Error)
	raw, err := pc.NewLocalRawStore(t.TempDir())
	require.NoError(t, err)
	key, sum, size, err := raw.Save(ctx, 1, []byte("alice"))
	require.NoError(t, err)
	const aid = "pcap-3efefa8b-f8eb-48b6-a3d5-d6f0376a7240"
	require.NoError(t, db.Create(&pm.Capture{ID: 1, SessionID: 1, CreatedBy: 11, Title: "alice", State: pm.StateReady, ArtifactID: aid, RawObjectKey: key, RawSHA256: sum, CapturedBytes: size, RequestIdempotencyKey: "fixture", ParsedJSON: "{}"}).Error)
	pr := pcstore.New(db)
	uc := pc.New(pr, nil, nil, nil)
	uc.SetRawStore(raw)
	rr := reportstore.NewRepo(db)
	const secret = "artifact-test-fixture"
	signer := auth.NewSigner(secret, time.Hour, time.Hour)
	router := chi.NewRouter()
	router.Route("/api", func(r chi.Router) {
		r.Use(auth.Middleware(signer), middleware.ArtifactAccess(map[uint64]bool{22: true, 44: true}))
		ph.NewHandler(store, secret).RegisterProtected(r)
		rh.NewHandler(report.NewUsecase(rr, nil, func() string { return "r" }).WithReadRepo(rr)).Register(r)
		pch.NewHandler(uc).Register(r)
	})
	request := func(id uint64, role, method, url string) *httptest.ResponseRecorder {
		t.Helper()
		token, err := signer.SignAccess(auth.Claims{UserID: id, Role: role})
		require.NoError(t, err)
		req := httptest.NewRequest(method, url, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	for _, url := range []string{"/api/v1/pages", "/api/v1/reports", "/api/v1/packet-capture-sessions", "/api/v1/packet-captures", "/api/v1/tasks", "/api/v1/report-schedules"} {
		require.Contains(t, request(11, "user", "GET", url).Body.String(), "alice", url)
		for _, role := range []string{"viewer", "user"} {
			w := request(22, role, "GET", url)
			require.Equal(t, 200, w.Code, url)
			require.NotContains(t, w.Body.String(), "alice", url)
		}
	}
	require.Contains(t, request(11, "user", "GET", "/api/v1/reports?limit=1").Body.String(), `"total":1`)
	for _, url := range []string{path, "/api/v1/reports/a", "/api/v1/packet-capture-sessions/session-a", "/api/v1/packet-captures/1", "/api/v1/packet-captures/artifacts/" + aid, "/api/v1/packet-captures/1/download", "/api/v1/report-schedules/1", "/api/v1/tasks/oneoff:job"} {
		require.Equal(t, 200, request(11, "user", "GET", url).Code, url)
		require.Equal(t, 404, request(22, "viewer", "GET", url).Code, url)
		require.Equal(t, 404, request(33, "admin", "GET", url).Code, url)
		require.Equal(t, 200, request(44, "admin", "GET", url).Code, url)
	}
	require.Equal(t, 404, request(33, "admin", "GET", legacy).Code)
	require.Equal(t, 200, request(44, "admin", "GET", legacy).Code)
	for _, url := range []string{"/api/v1/pages/" + pageID, "/api/v1/reports/a"} {
		require.Equal(t, 404, request(22, "user", "POST", url+"/share").Code)
		require.Equal(t, 404, request(22, "user", "DELETE", url).Code)
		require.Equal(t, 200, request(11, "user", "POST", url+"/share").Code)
	}
	_, err = pr.GetByIdempotencyKey(other, "fixture")
	require.ErrorIs(t, err, errs.ErrNotFound)
	tool := tools.NewGetPacketCaptureSessionTool(uc)
	for _, id := range []uint64{0, 22, 11} {
		_, err = tool.InvokableRun(ctx, `{"session_id":"session-a"}`, basetool.WithUserID(id))
		if id == 11 {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, errs.ErrNotFound)
		}
	}
	runs := flowstore.NewRunRepo(db)
	uid := uint64(11)
	require.NoError(t, runs.CreateRun(ctx, &fm.FlowRun{ID: "run", FlowID: 1, CreatedBy: &uid}))
	require.NoError(t, runs.CreateNode(ctx, &fm.FlowRunNode{RunID: "run", NodeID: "node", OutputJSON: "{}"}))
	_, err = runs.GetRun(other, "run")
	require.ErrorIs(t, err, errs.ErrNotFound)
	rows, err := runs.ListRuns(other, 1, 1)
	require.NoError(t, err)
	require.Empty(t, rows)
	nodes, err := runs.ListNodes(other, "run")
	require.NoError(t, err)
	require.Empty(t, nodes)
	nodes, err = runs.ListNodes(owner, "run")
	require.NoError(t, err)
	require.Len(t, nodes, 1)
}
