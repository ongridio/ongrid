package agenttrace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/tracequery"
	"github.com/ongridio/ongrid/internal/pkg/tracing"
)

// TenantQueries provides separate entry points for generic observability
// (including APM and AI query tools) and the Agent run inspector.
type TenantQueries struct {
	business *tracequery.Client
	agent    *ScopedQuerier // only set on the Agent surface
	history  []*ScopedQuerier
}

func NewTenantQueries(client *tracequery.Client, sessions SessionReader) (ordinary, runs *TenantQueries) {
	business := client.ForTenant(tracing.BusinessTenant)
	private := NewScopedQuerier(client.ForTenant(tracing.AgentTenant), sessions)
	private.agentOnly = true
	ordinary = &TenantQueries{business: business}
	runs = &TenantQueries{business: business, agent: private}
	// Old ingress sends "ongrid" between the Tempo and gateway restarts.
	// Both generations of history require the original per-trace checks.
	for _, tenant := range []string{"ongrid", tracing.LegacyTenant} {
		legacy := client.ForTenant(tenant)
		publicHistory := NewScopedQuerier(legacy, nil)
		publicHistory.businessOnly = true
		history := NewScopedQuerier(legacy, sessions)
		publicHistory.reads, history.reads = private.reads, private.reads
		ordinary.history = append(ordinary.history, publicHistory)
		runs.history = append(runs.history, history)
	}
	return ordinary, runs
}

func (q *TenantQueries) GetTrace(ctx context.Context, id string) (*tracequery.TraceResult, error) {
	if err := q.business.RequireTenancy(ctx); err != nil {
		return nil, err
	}
	// Never merge bodies across partitions, even for identical trace IDs.
	if q.agent != nil {
		result, err := q.agent.GetTrace(ctx, id)
		if !errors.Is(err, errs.ErrNotFound) {
			return result, err
		}
	}
	result, err := q.business.GetTrace(ctx, id)
	for _, history := range q.history {
		if !errors.Is(err, errs.ErrNotFound) {
			break
		}
		result, err = history.GetTrace(ctx, id)
	}
	return result, err
}

// Suggestions are derived from the business dictionary only. The old global
// dictionary cannot establish which trace contributed a particular value.
func (q *TenantQueries) TagValues(ctx context.Context, tag string) ([]string, error) {
	if err := q.business.RequireTenancy(ctx); err != nil {
		return nil, err
	}
	return q.business.TagValues(ctx, tag)
}

func (q *TenantQueries) SearchTraces(ctx context.Context, opts tracequery.SearchOptions) (*tracequery.SearchResult, error) {
	if err := q.business.RequireTenancy(ctx); err != nil {
		return nil, err
	}
	result, err := q.business.SearchTraces(ctx, opts)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	var rows []json.RawMessage
	if len(result.Traces) > 0 {
		if err := json.Unmarshal(result.Traces, &rows); err != nil {
			return nil, fmt.Errorf("tracequery: business summaries: %w", err)
		}
	}
	// A full current page needs no scans of the pre-upgrade store. Legacy
	// writes stop at cutover. Sparse or historical windows keep their fallback.
	if q.agent == nil && len(rows) >= limit {
		return result, nil
	}
	merged := summaryPage{seen: make(map[string]bool)}
	if q.agent != nil {
		// External SDK runs remain in the business tenant. Give a built-in run
		// precedence on ID collisions, in the same order as GetTrace.
		private, err := q.agent.SearchTraces(ctx, opts)
		if err != nil {
			return nil, err
		}
		if err := merged.appendResult(private); err != nil {
			return nil, err
		}
	}
	if err := merged.appendRows(rows); err != nil {
		return nil, err
	}
	for _, history := range q.history {
		if len(merged.rows) >= limit {
			break
		}
		historical, err := history.SearchTraces(ctx, opts)
		if err != nil {
			return nil, err
		}
		if err := merged.appendResult(historical); err != nil {
			return nil, err
		}
	}
	if !merged.extra {
		result.Partial = result.Partial || merged.partial
		return result, nil
	}
	sort.SliceStable(merged.rows, func(i, j int) bool { return merged.rows[i].start > merged.rows[j].start })
	result.Partial = result.Partial || merged.partial || len(merged.rows) >= limit
	rows = nil
	for _, r := range merged.rows[:min(limit, len(merged.rows))] {
		rows = append(rows, r.raw)
	}
	result.Traces, err = json.Marshal(rows)
	return result, err
}

type timedSummary struct {
	start uint64
	raw   json.RawMessage
}
type summaryPage struct {
	seen           map[string]bool
	rows           []timedSummary
	partial, extra bool
}

func (p *summaryPage) appendResult(r *tracequery.SearchResult) error {
	p.partial = p.partial || r.Partial
	if len(r.Traces) == 0 {
		return nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(r.Traces, &rows); err != nil {
		return fmt.Errorf("tracequery: tenant summaries: %w", err)
	}
	p.extra = p.extra || len(rows) > 0
	return p.appendRows(rows)
}

func (p *summaryPage) appendRows(rows []json.RawMessage) error {
	for _, raw := range rows {
		var head struct {
			ID    string      `json:"traceID"`
			Start json.Number `json:"startTimeUnixNano"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return fmt.Errorf("tracequery: summary: %w", err)
		}
		key := strings.TrimLeft(strings.ToLower(head.ID), "0")
		if key == "" || p.seen[key] {
			continue
		}
		p.seen[key] = true
		start, _ := strconv.ParseUint(head.Start.String(), 10, 64)
		p.rows = append(p.rows, timedSummary{start, raw})
	}
	return nil
}
