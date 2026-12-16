package agenttrace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tenantctx"
	"github.com/ongridio/ongrid/internal/pkg/tracequery"
	"github.com/ongridio/ongrid/internal/pkg/tracing"
)

func TestBusinessSearchDoesNotFetchCandidateDetails(t *testing.T) {
	var probes, searches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Header.Get(tracing.TenantHeader)
		switch {
		case tenant == "":
			probes.Add(1)
			http.Error(w, "no org id", 401)
		case tenant == "business" && r.URL.Path == "/api/search":
			searches.Add(1)
			fmt.Fprint(w, `{"traces":[{"traceID":"01","extension":42}],"metrics":{"totalJobs":3}}`)
		case tenant == "business" && strings.Contains(r.URL.Path, "/tag/"):
			fmt.Fprint(w, `{"tagValues":["shop"]}`)
		default:
			t.Errorf("unexpected %q request %s", tenant, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	ordinary, _ := NewTenantQueries(tracequery.New(srv.URL, nil), nil)
	ctx := tenantctx.With(context.Background(), tenantctx.Tenant{Role: "viewer", UserID: 1})
	out, err := ordinary.SearchTraces(ctx, tracequery.SearchOptions{Query: "{}", Limit: 1})
	if err != nil || string(out.Traces) != `[{"traceID":"01","extension":42}]` || string(out.Metrics) != `{"totalJobs":3}` {
		t.Fatalf("business search: %+v %v", out, err)
	}
	if tags, err := ordinary.TagValues(ctx, "name"); err != nil || len(tags) != 1 || tags[0] != "shop" {
		t.Fatalf("tags: %+v %v", tags, err)
	}
	if probes.Load() != 2 || searches.Load() != 1 {
		t.Fatal("expected guarded, single business query")
	}
}

func TestTenantQueriesFailClosedOnLegacyTempo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(tracing.TenantHeader) != "" {
			t.Error("unguarded request")
		}
		fmt.Fprint(w, `{"traces":[{"traceID":"private"}]}`)
	}))
	defer srv.Close()
	ordinary, runs := NewTenantQueries(tracequery.New(srv.URL, nil), nil)
	for _, q := range []*TenantQueries{ordinary, runs} {
		if _, err := q.SearchTraces(accessContext(1), tracequery.SearchOptions{}); err == nil {
			t.Error("unguarded search")
		}
		if _, err := q.GetTrace(accessContext(1), fixtureTraceID); err == nil {
			t.Error("unguarded detail")
		}
		if _, err := q.TagValues(accessContext(1), "name"); err == nil {
			t.Error("unguarded tags")
		}
	}
}

func TestTenantHistoryAndPrivateRuns(t *testing.T) {
	private := testBody(t, testSpan(1, 0, map[string]any{"ongrid.agent.session.id": "owned", "input.value": "privileged"}))
	public := testBody(t, testSpan(1, 0, map[string]any{"http.method": "GET"}))
	var privateReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Header.Get(tracing.TenantHeader)
		if tenant == "" {
			http.Error(w, "no org id", 401)
			return
		}
		if tenant == "agent" {
			privateReads.Add(1)
		}
		if r.URL.Path == "/api/search" {
			switch tenant {
			case "agent":
				fmt.Fprint(w, `{"traces":[{"traceID":"a","startTimeUnixNano":"3","name":"private"}]}`)
			case "business":
				fmt.Fprint(w, `{"traces":[{"traceID":"b","startTimeUnixNano":"2","name":"new"}]}`)
			case "ongrid":
				fmt.Fprint(w, `{"traces":[{"traceID":"e","startTimeUnixNano":"2","name":"cutover"}]}`)
			case "single-tenant":
				fmt.Fprint(w, `{"traces":[{"traceID":"c","startTimeUnixNano":"1","name":"old"},{"traceID":"d","name":"private-old"}]}`)
			default:
				t.Errorf("bad tenant %s", tenant)
			}
			return
		}
		id := strings.TrimLeft(strings.TrimPrefix(r.URL.Path, "/api/traces/"), "0")
		switch tenant + id {
		case "agenta", "single-tenantd":
			w.Write(private)
		case "businessb", "single-tenantc", "ongride":
			w.Write(public)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ordinary, runs := NewTenantQueries(tracequery.New(srv.URL, nil), accessSessions{owners: map[string]uint64{"owned": 1}})
	owner, other := accessContext(1), accessContext(2)
	admin := tenantctx.With(context.Background(), tenantctx.Tenant{Role: "admin", UserID: 3})
	for _, ctx := range []context.Context{owner, other, admin} {
		out, err := ordinary.SearchTraces(ctx, tracequery.SearchOptions{Limit: 5})
		if err != nil || strings.Contains(string(out.Traces), "private") || !strings.Contains(string(out.Traces), "new") || !strings.Contains(string(out.Traces), "old") {
			t.Fatalf("history %+v %v", out, err)
		}
		if !strings.Contains(string(out.Traces), "cutover") {
			t.Fatal("lost rolling upgrade data")
		}
		if _, err := ordinary.GetTrace(ctx, "e"); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "d"} {
			if _, err := ordinary.GetTrace(ctx, id); !errors.Is(err, errs.ErrNotFound) {
				t.Fatalf("generic access %q: %v", id, err)
			}
		}
	}
	if privateReads.Load() != 0 {
		t.Fatal("generic API queried private tenant")
	}
	for _, tc := range []struct {
		ctx     context.Context
		allowed bool
	}{{owner, true}, {other, false}, {admin, true}} {
		out, err := runs.SearchTraces(tc.ctx, tracequery.SearchOptions{Limit: 6})
		if err != nil || strings.Contains(string(out.Traces), "private") != tc.allowed || !strings.Contains(string(out.Traces), "new") {
			t.Fatalf("runs %+v %v", out, err)
		}
		for _, id := range []string{"a", "d"} {
			if _, err := runs.GetTrace(tc.ctx, id); (err == nil) != tc.allowed {
				t.Fatalf("agent access %q: %v", id, err)
			}
		}
	}
}
