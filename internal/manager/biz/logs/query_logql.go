package logs

import (
	"context"
	"errors"
	"fmt"

	"github.com/ongridio/ongrid/internal/pkg/logquery"
)

type lokiRangeQuerier interface {
	QueryRange(context.Context, logquery.QueryRangeOptions) (*logquery.QueryRangeResult, error)
}

// QueryLogQL routes the stable query_logql input through the currently selected
// backend. Loki receives the original expression and returns QueryRangeResult;
// Elasticsearch receives the safe log-search subset and returns SearchResult.
func (s *Service) QueryLogQL(ctx context.Context, opts logquery.QueryRangeOptions) (logquery.QueryLogQLResult, error) {
	backend, err := s.selectedBackend(ctx)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		querier, ok := s.loki.(lokiRangeQuerier)
		if !ok || querier == nil {
			return nil, errors.New("current Loki backend does not support LogQL range queries")
		}
		return querier.QueryRange(ctx, opts)
	}

	req, err := logquery.CompileLogQLSearch(opts)
	if err != nil {
		return nil, err
	}
	searcher, err := s.elasticsearchClient(ctx, backend)
	if err != nil {
		return nil, err
	}
	desired := opts.Limit
	if desired <= 0 {
		desired = logquery.MaxSearchLimit
	}
	combined, err := searchLogQLPages(ctx, searcher, req, desired)
	if err != nil {
		return nil, err
	}
	return combined, nil
}

func searchLogQLPages(ctx context.Context, searcher logquery.Searcher, req logquery.SearchRequest, desired int) (*logquery.SearchResult, error) {
	result, err := searchElasticsearchPages(ctx, searcher, req, desired)
	if err != nil {
		return nil, err
	}
	// Unlike structured search, query_logql cannot hand a cursor to its caller.
	if err := logquery.CloseCursor(context.WithoutCancel(ctx), searcher, result.NextCursor); err != nil {
		return nil, fmt.Errorf("close Elasticsearch search cursor: %w", err)
	}
	result.NextCursor = ""
	return result, nil
}
