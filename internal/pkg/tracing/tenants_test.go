package tracing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestTenantOTLPExport(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		var out collector.ExportTraceServiceRequest
		if err != nil || proto.Unmarshal(data, &out) != nil {
			t.Error("invalid OTLP request")
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, rs := range out.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					if _, ok := got[s.Name]; ok {
						t.Errorf("duplicate %q", s.Name)
					}
					got[s.Name] = r.Header.Get(TenantHeader)
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	ctx := context.Background()
	opts := []otlptracehttp.Option{otlptracehttp.WithEndpoint(srv.Listener.Addr().String()), otlptracehttp.WithInsecure()}
	exp, err := newExporter(ctx, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	samples := []struct{ name, scope, key, tenant string }{
		{"api", "http", "http.method", BusinessTenant},
		{"session", "custom", "ongrid.agent.session.id", AgentTenant},
		{"unfinished", "external", "gen_ai.operation.name", AgentTenant},
		{"callback", "eino", "langfuse.observation.input", AgentTenant},
		{"tool", "github.com/ongridio/ongrid/internal/manager/biz/aiops/runtime/v2/graph", "", AgentTenant},
		{"model", "github.com/ongridio/ongrid/internal/pkg/llm", "", AgentTenant},
	}
	var batch []sdktrace.ReadOnlySpan
	for _, tc := range samples {
		span := tracetest.SpanStub{Name: tc.name, InstrumentationScope: instrumentation.Scope{Name: tc.scope}}
		if tc.key != "" {
			span.Attributes = []attribute.KeyValue{attribute.String(tc.key, "fixture")}
		}
		batch = append(batch, span.Snapshot())
	}
	if err := exp.ExportSpans(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := exp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	legacy, err := newExporter(ctx, false, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.ExportSpans(ctx, []sdktrace.ReadOnlySpan{tracetest.SpanStub{Name: "legacy"}.Snapshot()}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, tc := range samples {
		if got[tc.name] != tc.tenant {
			t.Errorf("%s sent to %q", tc.name, got[tc.name])
		}
	}
	if header, ok := got["legacy"]; !ok || header != "" {
		t.Errorf("unexpected legacy export %q", header)
	}
}

type failingExporter struct{ tracetest.NoopExporter }

func (*failingExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return errors.New("unavailable")
}

func TestPrivateExportDoesNotFallBack(t *testing.T) {
	business := tracetest.NewInMemoryExporter()
	e := tenantExporter{business: business, agent: &failingExporter{}}
	span := tracetest.SpanStub{Attributes: []attribute.KeyValue{attribute.String("ongrid.agent.session.id", "x")}}
	if err := e.ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{span.Snapshot()}); err == nil || len(business.GetSpans()) != 0 {
		t.Fatal("private export must fail closed")
	}
}
