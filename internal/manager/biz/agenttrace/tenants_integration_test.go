package agenttrace

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	otelattr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tracequery"
	"github.com/ongridio/ongrid/internal/pkg/tracing"
)

// Run against the isolated Tempo in scripts/apm-test/run.sh. The shared ID
// proves that filtering the root service alone would be insufficient.
func TestTempoMixedTraceIsolation(t *testing.T) {
	endpoint := os.Getenv("APM_TEST_OTLP")
	base := os.Getenv("APM_TEST_TEMPO")
	if endpoint == "" || base == "" {
		t.Skip("run scripts/apm-test/run.sh with isolated Tempo")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		t.Fatal("invalid test endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	defer otel.SetTextMapPropagator(otel.GetTextMapPropagator())
	stop, err := tracing.Init(ctx, tracing.Config{Endpoint: u.Host, ServiceName: "ongrid-manager", Insecure: true, SamplingRatio: 1, SplitTenants: true})
	if err != nil {
		t.Fatal(err)
	}
	parent, root := otel.Tracer("shop").Start(ctx, "order")
	_, child := otel.Tracer("chat").Start(parent, "test-agent-run", trace.WithAttributes(
		otelattr.String("ongrid.agent.session.id", "test-session"),
		otelattr.String("gen_ai.operation.name", "invoke_agent"),
		otelattr.String("input.value", "private-fixture"),
	))
	child.End()
	root.End()
	if err := stop(ctx); err != nil {
		t.Fatal(err)
	}
	id := root.SpanContext().TraceID().String()
	backend := tracequery.New(base, nil)
	ordinary, runs := NewTenantQueries(backend, accessSessions{owners: map[string]uint64{"test-session": 1}})
	owner, other := accessContext(1), accessContext(2)
	// Wait for both exported fragments to become available before testing denial.
	for _, tenant := range []string{tracing.AgentTenant, tracing.BusinessTenant} {
		client := backend.ForTenant(tenant)
		for {
			_, err := client.GetTrace(ctx, id)
			if err == nil {
				break
			}
			if !errors.Is(err, errs.ErrNotFound) || ctx.Err() != nil {
				t.Fatalf("read %s: %v", tenant, err)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	for _, caller := range []context.Context{owner, other} {
		public, err := ordinary.GetTrace(caller, id)
		if err != nil {
			t.Fatal(err)
		}
		body := string(public.Body)
		if !strings.Contains(body, "order") || strings.Contains(body, "private-fixture") || strings.Contains(body, "test-agent-run") {
			t.Fatal("incorrect business fragment")
		}
	}
	owned, err := runs.GetTrace(owner, id)
	if err != nil || !strings.Contains(string(owned.Body), "private-fixture") {
		t.Fatalf("owner lost the private fragment: %v", err)
	}
	unowned, err := runs.GetTrace(other, id)
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		t.Fatal(err)
	}
	if unowned != nil && strings.Contains(string(unowned.Body), "private-fixture") {
		t.Fatal("private fragment visible across sessions")
	}
}
