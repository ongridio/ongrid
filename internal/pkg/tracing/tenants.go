package tracing

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// These are storage partitions, independent of Ongrid users and organizations.
const (
	TenantHeader   = "X-Scope-OrgID"
	BusinessTenant = "business"
	AgentTenant    = "agent"
	LegacyTenant   = "single-tenant"
)

// Keep the write classifier and the legacy read checks in sync. A child
// span may be exported well before its root or in a different batch.
func AgentScope(name string) bool {
	return strings.HasPrefix(name, "github.com/ongridio/ongrid/internal/manager/biz/aiops/") || name == "github.com/ongridio/ongrid/internal/pkg/llm"
}

func AgentAttribute(key string, manager bool) bool {
	return key == "ongrid.agent.session.id" || manager && (strings.HasPrefix(key, "gen_ai.") || strings.HasPrefix(key, "langfuse."))
}

func agentSpan(s sdktrace.ReadOnlySpan) bool {
	if AgentScope(s.InstrumentationScope().Name) {
		return true
	}
	for _, a := range s.Attributes() {
		if AgentAttribute(string(a.Key), true) {
			return true
		}
	}
	return false
}

func newExporter(ctx context.Context, split bool, opts []otlptracehttp.Option) (sdktrace.SpanExporter, error) {
	if !split {
		return otlptracehttp.New(ctx, opts...)
	}
	build := func(tenant string) (sdktrace.SpanExporter, error) {
		return otlptracehttp.New(ctx, append(opts, otlptracehttp.WithHeaders(map[string]string{TenantHeader: tenant}))...)
	}
	business, err := build(BusinessTenant)
	if err != nil {
		return nil, err
	}
	agent, err := build(AgentTenant)
	if err != nil {
		return nil, errors.Join(err, business.Shutdown(ctx))
	}
	return &tenantExporter{business: business, agent: agent}, nil
}

type tenantExporter struct{ business, agent sdktrace.SpanExporter }

func (e *tenantExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	var public, private []sdktrace.ReadOnlySpan
	for _, s := range spans {
		if agentSpan(s) {
			private = append(private, s)
		} else {
			public = append(public, s)
		}
	}
	// A failed export must never retry against the other tenant.
	var err error
	if len(public) > 0 {
		err = e.business.ExportSpans(ctx, public)
	}
	if len(private) > 0 {
		err = errors.Join(err, e.agent.ExportSpans(ctx, private))
	}
	return err
}

func (e *tenantExporter) Shutdown(ctx context.Context) error {
	return errors.Join(e.business.Shutdown(ctx), e.agent.Shutdown(ctx))
}
